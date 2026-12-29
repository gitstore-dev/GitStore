// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

// Wires the contract suite against an externally managed ScyllaDB instance.

package datastore_contract_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/diagnostic"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

var (
	scyllaAddr             string
	scyllaKeyspaceSequence atomic.Uint64

	// sharedKeyspace is created, migrated and made ready once per test process.
	// Suites that scope every key to their own unique namespace or UID use it,
	// so the migration and projection readiness cost is paid once instead of
	// per test. Suites that read keyspace-global state or need exact CDC and
	// raw-capture contents keep a private keyspace (newScyllaTestKeyspace).
	sharedKeyspace     string
	sharedKeyspaceOnce sync.Once
)

func TestMain(m *testing.M) {
	scyllaAddr = os.Getenv("GITSTORE_TEST_SCYLLA_ADDR")
	if scyllaAddr == "" {
		scyllaAddr = "127.0.0.1:9042"
	}
	code := m.Run()
	if sharedKeyspace != "" {
		dropKeyspace(scyllaAddr, sharedKeyspace)
	}
	os.Exit(code)
}

// contactPointTranslator redirects all peer addresses to the contact point,
// needed when Scylla runs behind Docker NAT where rpc_address is an internal IP.
func contactPointTranslator(contactHost string, contactPort int) gocql.AddressTranslator {
	contactIP := net.ParseIP(contactHost)
	return gocql.AddressTranslatorFunc(func(_ net.IP, port int) (net.IP, int) {
		if contactPort > 0 {
			port = contactPort
		}
		return contactIP, port
	})
}

func provisionKeyspace(addr, keyspace string) {
	host, portStr, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		host = addr
		portStr = "9042"
	}
	port, _ := strconv.Atoi(portStr)
	cluster := gocql.NewCluster(host)
	if port > 0 {
		cluster.Port = port
	}
	cluster.Consistency = gocql.Quorum
	cluster.ConnectTimeout = 5 * time.Second
	cluster.Timeout = 5 * time.Second
	cluster.DisableShardAwarePort = true
	cluster.IgnorePeerAddr = true
	cluster.AddressTranslator = contactPointTranslator(host, port)

	var session *gocql.Session
	var err error
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		session, err = cluster.CreateSession()
		if err == nil {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if err != nil {
		panic("provisionKeyspace: open session: " + err.Error())
	}
	defer session.Close()

	stmt := fmt.Sprintf(
		`CREATE KEYSPACE IF NOT EXISTS %s `+
			`WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'} `+
			`AND durable_writes = true`,
		keyspace,
	)
	// DDL can queue behind the previous package's DROP KEYSPACE on the shared node, so the 5 s
	// session default is too short here; the scylla package's helper uses the same 30 s budget.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := session.Query(stmt).WithContext(ctx).SetRequestTimeout(30 * time.Second).Exec(); err != nil {
		panic("provisionKeyspace: create keyspace: " + err.Error())
	}
	if err := session.AwaitSchemaAgreement(ctx); err != nil {
		panic("provisionKeyspace: await schema agreement: " + err.Error())
	}
}

func dropKeyspace(addr, keyspace string) {
	session, err := openRootSession(addr)
	if err != nil {
		return
	}
	defer session.Close()
	_ = session.Query(fmt.Sprintf(`DROP KEYSPACE IF EXISTS %s`, keyspace)).Exec()
}

func openRootSession(addr string) (*gocql.Session, error) {
	host, portStr, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		host = addr
		portStr = "9042"
	}
	port, _ := strconv.Atoi(portStr)
	cluster := gocql.NewCluster(host)
	if port > 0 {
		cluster.Port = port
	}
	cluster.Consistency = gocql.Quorum
	cluster.ConnectTimeout = 5 * time.Second
	cluster.Timeout = 5 * time.Second
	cluster.DisableShardAwarePort = true
	cluster.IgnorePeerAddr = true
	cluster.AddressTranslator = contactPointTranslator(host, port)
	return cluster.CreateSession()
}

func scyllaTestConfig(keyspace string, autoMigrate bool) config.ScyllaConfig {
	host, portStr, splitErr := net.SplitHostPort(scyllaAddr)
	if splitErr != nil {
		host = scyllaAddr
		portStr = "9042"
	}
	port, _ := strconv.Atoi(portStr)
	return config.ScyllaConfig{
		AutoMigrate:           autoMigrate,
		Hosts:                 []string{scyllaAddr},
		Keyspace:              keyspace,
		DisableShardAwarePort: true,
		IgnorePeerAddr:        true,
		AddressTranslator:     contactPointTranslator(host, port),
	}
}

// sharedScyllaKeyspace returns the process-wide migrated keyspace. TestMain
// drops it after the run.
func sharedScyllaKeyspace(t *testing.T) string {
	t.Helper()
	sharedKeyspaceOnce.Do(func() {
		keyspace := fmt.Sprintf("gitstore_contract_shared_%d", os.Getpid())
		provisionKeyspace(scyllaAddr, keyspace)
		sharedKeyspace = keyspace
		if err := scylla.Migrate(context.Background(), scyllaTestConfig(keyspace, true), zap.NewNop()); err != nil {
			panic("sharedScyllaKeyspace: migrate: " + err.Error())
		}
	})
	return sharedKeyspace
}

// newScyllaDatastore opens a store on the shared keyspace. Use it only from
// suites whose keys are unique per test (random namespaces, UIDs, collections).
func newScyllaDatastore(t *testing.T) datastore.Datastore {
	t.Helper()
	return newScyllaDatastoreWithMigration(t, sharedScyllaKeyspace(t), false)
}

func newScyllaTestKeyspace(t *testing.T) string {
	t.Helper()
	keyspace := fmt.Sprintf("gitstore_contract_test_%d_%d", os.Getpid(), scyllaKeyspaceSequence.Add(1))
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	return keyspace
}

func newScyllaDatastoreInKeyspace(t *testing.T, keyspace string) datastore.Datastore {
	t.Helper()
	return newScyllaDatastoreWithMigration(t, keyspace, true)
}

func newScyllaDatastoreWithMigration(t *testing.T, keyspace string, autoMigrate bool) datastore.Datastore {
	return newScyllaDatastoreWithMigrationAndLogger(t, keyspace, autoMigrate, zap.NewNop())
}

func newScyllaDatastoreWithMigrationAndLogger(t *testing.T, keyspace string, autoMigrate bool, logger *zap.Logger) datastore.Datastore {
	t.Helper()
	store, err := scylla.New(scyllaTestConfig(keyspace, autoMigrate), logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	maintenance := store.(datastore.CategoryTaxonomyLocatorMaintenanceCapable).CategoryTaxonomyLocatorMaintenanceStore()
	readiness := store.(datastore.CategoryTaxonomyLocatorReadiness)
	for range 10000 {
		ready, readinessErr := readiness.CategoryTaxonomyLocatorsReady(t.Context())
		require.NoError(t, readinessErr)
		if ready {
			break
		}
		_, maintenanceErr := maintenance.MaintainCategoryTaxonomyLocators(t.Context(), 256)
		require.NoError(t, maintenanceErr)
	}
	ready, err := readiness.CategoryTaxonomyLocatorsReady(t.Context())
	require.NoError(t, err)
	require.True(t, ready, "CategoryTaxonomy locator recovery should finish before contract tests")
	// Owned ProductVariant writes need the serving projection generation the
	// application's translation-target maintenance loop establishes.
	turns := store.(datastore.TranslationTargetMaintenanceStore)
	projection := store.(datastore.ProductVariantProjectionReadiness)
	for range 1000 {
		ready, err = projection.ProductVariantProjectionReady(t.Context())
		require.NoError(t, err)
		if ready {
			break
		}
		_ = turns.RecoverTranslationTargetMaintenanceTurn(t.Context())
	}
	require.True(t, ready, "ProductVariant projection generation should serve before contract tests")
	return store
}

// newIsolatedScyllaDatastore opens a store on a private keyspace, for suites
// that list or count keyspace-global state such as Namespaces.
func newIsolatedScyllaDatastore(t *testing.T) datastore.Datastore {
	t.Helper()
	return newScyllaDatastoreInKeyspace(t, newScyllaTestKeyspace(t))
}

// newScyllaDatastores opens two stores on the shared keyspace, as two replicas.
func newScyllaDatastores(t *testing.T) (datastore.Datastore, datastore.Datastore) {
	t.Helper()
	keyspace := sharedScyllaKeyspace(t)
	return newScyllaDatastoreWithMigration(t, keyspace, false), newScyllaDatastoreWithMigration(t, keyspace, false)
}

// newScyllaDatastoreWithRepair serves guarded ProductVariant reads, such as
// variant pages and Namespace deletion's child check, through the server's
// repair runtime, which runs on its own connection.
func newScyllaDatastoreWithRepair(t *testing.T) datastore.Datastore {
	t.Helper()
	keyspace := newScyllaTestKeyspace(t)
	store := newScyllaDatastoreInKeyspace(t, keyspace)
	runtime := testutil.StartRepairRuntime(t, newScyllaDatastoreWithMigration(t, keyspace, false), "ProductVariant")
	t.Cleanup(runtime.Stop)
	runtime.Guard(store)
	return store
}

func TestContractScylla(t *testing.T) {
	RunContractSuiteWithoutInstrumentation(t, newScyllaDatastoreWithRepair(t))
}

func TestPaginationScylla(t *testing.T) {
	RunPaginationSuite(t, newIsolatedScyllaDatastore(t))
}

func TestProductVariantSKUScylla(t *testing.T) {
	logger := diagnostic.NewProductVariantSourceReadBudgetTestLogger(zapcore.Lock(os.Stderr))
	RunProductVariantSKUContract(t, newScyllaDatastoreWithMigrationAndLogger(t, sharedScyllaKeyspace(t), false, logger))
}

func TestProductVariantMutationSKUScylla(t *testing.T) {
	logger := diagnostic.NewProductVariantSourceReadBudgetTestLogger(zapcore.Lock(os.Stderr))
	RunProductVariantMutationSKUContract(t, newScyllaDatastoreWithMigrationAndLogger(t, sharedScyllaKeyspace(t), false, logger))
}

func TestProductVariantClaimRaceScylla(t *testing.T) {
	RunProductVariantClaimRaceContract(t, newScyllaDatastore(t))
}

func TestProductVariantParentResolutionScylla(t *testing.T) {
	RunProductVariantParentResolutionContract(t, newScyllaDatastore(t))
}

func TestProductVariantStatusScylla(t *testing.T) {
	RunProductVariantStatusContract(t, newScyllaDatastore(t))
}

func TestAdmissionReportScylla(t *testing.T) {
	a, b := newScyllaDatastores(t)
	RunAdmissionReportContract(t, a, b)
}

func TestProductVariantPagesScylla(t *testing.T) {
	RunProductVariantPagesContract(t, newScyllaDatastoreWithRepair(t))
}

func TestCollectionMembershipScylla(t *testing.T) {
	RunCollectionMembershipContract(t, newScyllaDatastore(t))
}

func TestAdmissionDiagnosticsScylla(t *testing.T) {
	a, b := newScyllaDatastores(t)
	RunAdmissionDiagnosticContract(t, a, b)
}
