// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/scylladb/gocqlx/v3/table"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

var (
	scyllaAddr          string
	scyllaKeyspace      string
	ownedKeyspaces      = make(map[string]bool)
	keyspacesMu         sync.Mutex
	sharedMigrationMu   sync.Mutex
	sharedMigrationDone bool
)

func TestMain(m *testing.M) {
	probeSelection := ""
	for i, arg := range os.Args {
		for _, name := range []string{"^TestProductStateProbe$", "^TestProductStateProbeUnit$"} {
			if arg == "-test.run="+name || (arg == "-test.run" && i+1 < len(os.Args) && os.Args[i+1] == name) {
				probeSelection = name
			}
		}
	}
	if os.Getenv("GITSTORE_PRODUCT_STATE_PROBE_RUN") == "1" && probeSelection != "^TestProductStateProbe$" {
		fmt.Fprintln(os.Stderr, "Product state probe requires exact test selection")
		os.Exit(2)
	}
	if probeSelection != "" {
		os.Exit(m.Run())
	}
	if os.Getenv("GITSTORE_PRODUCT_PENDING_INTENT_GENERATOR_RUN") == "1" {
		if err := configureOwnedProductPendingGenerator(); err != nil {
			fmt.Fprintln(os.Stderr, "owned Product pending-intent generator refused:", err)
			os.Exit(2)
		}
		os.Exit(m.Run())
	}
	scyllaAddr = os.Getenv("GITSTORE_TEST_SCYLLA_ADDR")
	if scyllaAddr == "" {
		scyllaAddr = "127.0.0.1:9042"
	}
	scyllaKeyspace = "gs_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]

	provisionKeyspace(scyllaAddr, scyllaKeyspace)
	session, err := openRootSession(scyllaAddr)
	if err != nil {
		panic("TestMain: open Scylla session for build identification: " + err.Error())
	}
	var releaseVersion string
	if err := session.Query("SELECT release_version FROM system.local").Scan(&releaseVersion); err != nil {
		session.Close()
		panic("TestMain: read Scylla release version: " + err.Error())
	}
	fmt.Fprintf(os.Stderr, "Scylla integration server release_version=%s keyspace=%s\n", releaseVersion, scyllaKeyspace)
	session.Close()

	code := runWithKeyspaceCleanup(m.Run, func() error {
		return dropKeyspace(scyllaAddr, scyllaKeyspace)
	}, func(err error) {
		fmt.Fprintf(os.Stderr, "drop test keyspace %s: %v\n", scyllaKeyspace, err)
	})
	os.Exit(code)
}

// contactPointTranslator returns an AddressTranslator that redirects all peer
// addresses to the original contact point. This is needed when Scylla runs in
// a Docker container — its rpc_address is an internal Docker IP, but the host
// connects via a forwarded port on the contact-point address.
func contactPointTranslator(contactHost string, contactPort int) gocql.AddressTranslator {
	contactIP := net.ParseIP(contactHost)
	return gocql.AddressTranslatorFunc(func(_ net.IP, port int) (net.IP, int) {
		if contactPort > 0 {
			port = contactPort
		}
		return contactIP, port
	})
}

// provisionKeyspace creates the keyspace using a temporary no-keyspace session.
// This mirrors what the compose scylla-init service does for local/CI stacks.
// Retries for up to 30 s because ScyllaDB logs "Starting listening for CQL clients"
// slightly before it actually accepts connections.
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
		`CREATE KEYSPACE %s `+
			`WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'} `+
			`AND durable_writes = true`,
		keyspace,
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = createTestKeyspace(
		func() error {
			if err := session.Query(stmt).WithContext(ctx).SetRequestTimeout(30 * time.Second).
				RetryPolicy(&gocql.SimpleRetryPolicy{NumRetries: 0}).Exec(); err != nil {
				return err
			}
			keyspacesMu.Lock()
			ownedKeyspaces[addr+"/"+keyspace] = true
			keyspacesMu.Unlock()
			return nil
		},
		func() error { return session.AwaitSchemaAgreement(ctx) },
		func() error {
			if err := dropKeyspace(addr, keyspace); err != nil {
				return fmt.Errorf("%s: %w", keyspace, err)
			}
			return nil
		},
	)
	if err != nil {
		panic("provisionKeyspace: " + err.Error())
	}
}

func dropKeyspace(addr, keyspace string) error {
	keyspacesMu.Lock()
	defer keyspacesMu.Unlock()
	ownerKey := addr + "/" + keyspace
	if !ownedKeyspaces[ownerKey] {
		return nil
	}
	session, err := openRootSession(addr)
	if err != nil {
		return err
	}
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := session.Query(fmt.Sprintf(`DROP KEYSPACE IF EXISTS %s`, keyspace)).
		WithContext(ctx).SetRequestTimeout(30 * time.Second).Exec(); err != nil {
		return err
	}
	delete(ownedKeyspaces, ownerKey)
	return nil
}

func registerKeyspaceCleanup(t *testing.T, addr, keyspace string) {
	t.Helper()
	t.Cleanup(func() {
		reportKeyspaceCleanup(func() error { return dropKeyspace(addr, keyspace) }, func(err error) {
			t.Errorf("drop test keyspace %s: %v", keyspace, err)
		})
	})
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
	cluster.Timeout = 30 * time.Second
	cluster.DisableShardAwarePort = true
	cluster.IgnorePeerAddr = true
	cluster.AddressTranslator = contactPointTranslator(host, port)
	return cluster.CreateSession()
}

func newTestStore(t *testing.T) datastore.Datastore {
	return newTestStoreWithWatchBucket(t, 0)
}

func newTestStoreWithWatchBucket(t *testing.T, watchBucketSize int) datastore.Datastore {
	t.Helper()
	store, err := scylla.New(testScyllaConfigWithoutAutoMigrate(t), zap.NewNop(), watchBucketSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ensureCategoryTaxonomyLocatorTestReadiness(t, store)
	return store
}

func ensureCategoryTaxonomyLocatorTestReadiness(t *testing.T, store datastore.Datastore) {
	t.Helper()
	maintenance := store.(datastore.CategoryTaxonomyLocatorMaintenanceCapable).CategoryTaxonomyLocatorMaintenanceStore()
	readiness := store.(datastore.CategoryTaxonomyLocatorReadiness)
	for range 10000 {
		ready, err := readiness.CategoryTaxonomyLocatorsReady(t.Context())
		require.NoError(t, err)
		if ready {
			return
		}
		_, err = maintenance.MaintainCategoryTaxonomyLocators(t.Context(), 256)
		require.NoError(t, err)
	}
	t.Fatal("CategoryTaxonomy locator recovery did not reach ready state")
}

func insertCategoryTaxonomyIdentityClaims(
	t *testing.T,
	session *gocql.Session,
	namespace, name string,
	uid gocql.UUID,
	creationTimestamp time.Time,
) {
	t.Helper()
	require.NoError(t, session.Query(
		"INSERT INTO category_taxonomy_name_claims_by_key (namespace,name,uid,creation_timestamp,seen_epoch) VALUES (?,?,?,?,?)",
		namespace, name, uid, creationTimestamp, "fixture",
	).Exec())
	require.NoError(t, session.Query(
		"INSERT INTO category_taxonomy_uid_claims_by_uid (uid,namespace,creation_timestamp,seen_epoch) VALUES (?,?,?,?)",
		uid, namespace, creationTimestamp, "fixture",
	).Exec())
}

func testScyllaConfig(t *testing.T) config.ScyllaConfig {
	t.Helper()
	return testScyllaConfigForKeyspace(scyllaKeyspace)
}

func testScyllaConfigForKeyspace(keyspace string) config.ScyllaConfig {
	host, portStr, splitErr := net.SplitHostPort(scyllaAddr)
	if splitErr != nil {
		host = scyllaAddr
		portStr = "9042"
	}
	port, _ := strconv.Atoi(portStr)
	return config.ScyllaConfig{
		AutoMigrate:           true,
		Hosts:                 []string{scyllaAddr},
		Keyspace:              keyspace,
		DisableShardAwarePort: true,
		IgnorePeerAddr:        true,
		AddressTranslator:     contactPointTranslator(host, port),
	}
}

func testScyllaConfigWithoutAutoMigrate(t *testing.T) config.ScyllaConfig {
	t.Helper()
	ensureSharedTestSchema(t)
	cfg := testScyllaConfig(t)
	cfg.AutoMigrate = false
	return cfg
}

func ensureSharedTestSchema(t *testing.T) {
	t.Helper()
	sharedMigrationMu.Lock()
	var err error
	if !sharedMigrationDone {
		err = scylla.Migrate(context.Background(), testScyllaConfigForKeyspace(scyllaKeyspace), zap.NewNop())
		sharedMigrationDone = err == nil
	}
	sharedMigrationMu.Unlock()
	require.NoError(t, err)
}

func newTestStores(t *testing.T) (datastore.Datastore, datastore.Datastore) {
	t.Helper()
	return newTestStore(t), newTestStore(t)
}

func newIsolatedTestStores(t *testing.T) (datastore.Datastore, datastore.Datastore, *gocql.Session) {
	t.Helper()
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	cfg.AutoMigrate = false
	open := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		ensureCategoryTaxonomyLocatorTestReadiness(t, store)
		return store
	}
	return open(), open(), newRawSessionForKeyspace(t, cfg.Keyspace)
}

func TestRBACOriginFactsBatchAcrossReplicas(t *testing.T) {
	writer, reader := newTestStores(t)
	read := reader.(datastore.RBACOriginFactsCapable).RBACOriginFactsReader()
	ctx := t.Context()
	lookups := make([]datastore.RBACOriginLookup, datastore.MaxRBACOriginLookups)
	for i := range lookups {
		created := time.Now().UTC().Truncate(time.Millisecond)
		namespace := &datastore.Namespace{UID: newID(), Name: "origin-" + newID(),
			ResourceVersion: "1", CreationTimestamp: created}
		repository := &datastore.Repository{UID: newID(), Namespace: namespace.Name, Name: "gitstore-system", DefaultBranch: "main",
			ResourceVersion: "1", CreationTimestamp: created}
		require.NoError(t, writer.CreateNamespace(ctx, namespace))
		require.NoError(t, writer.CreateRepository(ctx, repository))
		require.NoError(t, writer.CreateNamespaceMapping(ctx, &datastore.NamespaceMapping{
			Namespace: namespace.Name, Name: repository.Name, RepositoryID: repository.UID,
		}))
		lookups[i] = datastore.RBACOriginLookup{NamespaceUID: namespace.UID, Namespace: namespace.Name, RepositoryID: repository.UID}
	}
	assertFacts := func() []datastore.RBACOriginFacts {
		t.Helper()
		facts, err := read(ctx, lookups)
		require.NoError(t, err)
		require.Len(t, facts, len(lookups))
		for i, fact := range facts {
			namespace, err := reader.GetNamespace(ctx, lookups[i].NamespaceUID)
			require.NoError(t, err)
			mapping, err := reader.LookupRepository(ctx, lookups[i].Namespace, "gitstore-system")
			require.NoError(t, err)
			repository, err := reader.GetRepository(ctx, lookups[i].RepositoryID)
			require.NoError(t, err)
			require.Equal(t, namespace, fact.Namespace)
			require.Equal(t, mapping, fact.Mapping)
			require.Equal(t, repository, fact.Repository)
		}
		return facts
	}
	assertFacts()
	lookups[0], lookups[len(lookups)-1] = lookups[len(lookups)-1], lookups[0]
	assertFacts()
	namespace, err := writer.GetNamespace(ctx, lookups[0].NamespaceUID)
	require.NoError(t, err)
	before := namespace.ResourceVersion
	namespace.Annotations = map[string]string{"changed": "true"}
	namespace.ResourceVersion = "2"
	require.NoError(t, writer.UpdateNamespace(ctx, namespace, before))
	require.Equal(t, "2", assertFacts()[0].Namespace.ResourceVersion, "another replica's metadata must never be cached")
	raw, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	namespaceID, err := gocql.ParseUUID(lookups[0].NamespaceUID)
	require.NoError(t, err)
	repositoryID, err := gocql.ParseUUID(lookups[0].RepositoryID)
	require.NoError(t, err)
	for _, mutation := range []struct {
		name    string
		query   string
		args    []any
		restore string
	}{
		{"uncommitted Namespace", "UPDATE %s.namespaces_by_uid SET watch_committed=false WHERE uid=?", []any{namespaceID},
			"UPDATE %s.namespaces_by_uid SET watch_committed=true WHERE uid=?"},
		{"missing reverse mapping", "DELETE FROM %s.namespace_mappings_by_repository WHERE repository_id=?", []any{repositoryID},
			"INSERT INTO %s.namespace_mappings_by_repository (repository_id,namespace,name) VALUES (?, '" + lookups[0].Namespace + "', 'gitstore-system')"},
		{"stale reverse mapping", "UPDATE %s.namespace_mappings_by_repository SET namespace='other' WHERE repository_id=?", []any{repositoryID},
			"UPDATE %s.namespace_mappings_by_repository SET namespace='" + lookups[0].Namespace + "' WHERE repository_id=?"},
	} {
		t.Run(mutation.name, func(t *testing.T) {
			require.NoError(t, raw.Query(fmt.Sprintf(mutation.query, scyllaKeyspace), mutation.args...).Exec())
			facts, err := read(ctx, lookups)
			require.NoError(t, err)
			require.Empty(t, facts[0], "saga-incomplete facts must not authorize a Git proof")
			for _, fact := range facts[1:] {
				require.NotNil(t, fact.Namespace, "one invalid identity must not erase unrelated live facts")
			}
			require.NoError(t, raw.Query(fmt.Sprintf(mutation.restore, scyllaKeyspace), mutation.args...).Exec())
			assertFacts()
		})
	}
	for _, invalid := range [][]datastore.RBACOriginLookup{
		nil, append(append([]datastore.RBACOriginLookup{}, lookups...), lookups[0]),
		{{NamespaceUID: "invalid", Namespace: "shop", RepositoryID: lookups[0].RepositoryID}},
	} {
		_, err := read(ctx, invalid)
		require.ErrorIs(t, err, datastore.ErrRBACInvalid)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = read(canceled, lookups)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRBACStatusUpdatesDoNotRepairUnchangedIdentityIndexes(t *testing.T) {
	for _, kind := range []rbac.Kind{rbac.Role, rbac.RoleBinding} {
		t.Run(string(kind), func(t *testing.T) {
			keyspace := "gitstore_rbac_status_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			provisionKeyspace(scyllaAddr, keyspace)
			registerKeyspaceCleanup(t, scyllaAddr, keyspace)
			cfg := testScyllaConfig(t)
			cfg.Keyspace = keyspace
			ds, err := scylla.New(cfg, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, ds.Close()) })
			store := ds.(datastore.RBACCapable).RBACStore()
			tier, roleUID := uuid.NewString(), uuid.NewString()
			role := &rbac.Resource{APIVersion: rbac.APIVersion, Kind: rbac.Role, NamespaceUID: tier,
				Metadata: rbac.Metadata{Name: "reader", Namespace: "shop", UID: roleUID},
				Spec:     json.RawMessage(`{"rules":[]}`)}
			var state rbac.TierState
			state.Projection.RepositoryID = uuid.NewString()
			state.Projection.GitRef = "refs/heads/main"
			state.Projection.GitRevision = "main@sha1:" + strings.Repeat("a", 40)
			state.Projection.TreeDigest = strings.Repeat("b", 64)
			state.Projection.Actor = "test"
			changes := []rbac.Change{{Resource: role}}
			key := rbac.ResourceKey{TierID: tier, Kind: kind, Name: "reader"}
			if kind == rbac.RoleBinding {
				binding := &rbac.Resource{APIVersion: rbac.APIVersion, Kind: kind, NamespaceUID: tier,
					Metadata: rbac.Metadata{Name: "reader", Namespace: "shop", UID: uuid.NewString()},
					Spec:     json.RawMessage(`{"roleRef":{"kind":"Role","name":"reader"},"subjects":[{"kind":"User","name":"alice"}]}`)}
				changes = append(changes, rbac.Change{Resource: binding})
			}
			_, err = store.ApplyRBAC(t.Context(), rbac.TierWrite{
				TierID: tier, Projection: &state.Projection, Changes: changes,
			})
			require.NoError(t, err)
			current, err := store.GetRBAC(t.Context(), key)
			require.NoError(t, err)
			if kind == rbac.RoleBinding {
				current, err = (rbac.References{Store: store}).Resolve(t.Context(), key,
					current.Metadata.UID, current.Metadata.ResourceVersion)
				require.NoError(t, err)
				resolved, err := rbac.ResolvedRoleUID(current)
				require.NoError(t, err)
				require.Equal(t, roleUID, resolved)
			}
			raw, err := openRootSession(scyllaAddr)
			require.NoError(t, err)
			t.Cleanup(raw.Close)
			require.NoError(t, raw.Query("DROP TABLE "+keyspace+".rbac_resources_by_id").Exec())
			uid, version := current.Metadata.UID, current.Metadata.ResourceVersion
			status := map[string]json.RawMessage{}
			if len(current.Status) > 0 {
				require.NoError(t, json.Unmarshal(current.Status, &status))
			}
			status["observedGeneration"] = json.RawMessage(`1`)
			current.Status, err = json.Marshal(status)
			require.NoError(t, err)
			state, err = store.ReadRBACTier(t.Context(), tier)
			require.NoError(t, err)
			after, err := store.ApplyRBAC(t.Context(), rbac.TierWrite{
				TierID: tier, ExpectedRevision: state.Revision,
				Changes: []rbac.Change{{Resource: current, ExpectedUID: uid, ExpectedResourceVersion: version}},
			})
			require.NoError(t, err, "status must not depend on an unchanged identity index")
			require.False(t, after.ProjectionPending)
			current, err = store.GetRBAC(t.Context(), key)
			require.NoError(t, err)
			require.Equal(t, uid, current.Metadata.UID)
			require.Contains(t, string(current.Status), `"observedGeneration":1`)
			projection := after.Projection
			projection.GitRevision = "main@sha1:" + strings.Repeat("c", 40)
			created := &rbac.Resource{APIVersion: rbac.APIVersion, Kind: rbac.Role, NamespaceUID: tier,
				Metadata: rbac.Metadata{Name: "new-reader", Namespace: "shop", UID: uuid.NewString()},
				Spec:     json.RawMessage(`{"rules":[]}`)}
			pending, err := store.ApplyRBAC(t.Context(), rbac.TierWrite{
				TierID: tier, ExpectedRevision: after.Revision, ExpectedGitRevision: after.Projection.GitRevision,
				Projection: &projection, Changes: []rbac.Change{{Resource: created}},
			})
			require.Error(t, err, "a new identity still requires its index repair")
			require.True(t, pending.ProjectionPending)
		})
	}
}

func TestRBACConcurrentStatusConflictsDoNotCommit(t *testing.T) {
	first, second := newTestStores(t)
	stores := []rbac.Store{
		first.(datastore.RBACCapable).RBACStore(),
		second.(datastore.RBACCapable).RBACStore(),
	}
	tier := uuid.NewString()
	changes := make([]rbac.Change, 4)
	for index := range changes {
		changes[index].Resource = &rbac.Resource{APIVersion: rbac.APIVersion, Kind: rbac.Role, NamespaceUID: tier,
			Metadata: rbac.Metadata{Name: fmt.Sprintf("status-%d", index), Namespace: "shop", UID: uuid.NewString()},
			Spec:     json.RawMessage(`{"rules":[]}`)}
	}
	projection := rbac.ProjectionIdentity{RepositoryID: uuid.NewString(), GitRef: "refs/heads/main",
		GitRevision: "main@sha1:" + strings.Repeat("a", 40), TreeDigest: strings.Repeat("b", 64), Actor: "test"}
	_, err := stores[0].ApplyRBAC(t.Context(), rbac.TierWrite{TierID: tier, Projection: &projection, Changes: changes})
	require.NoError(t, err)
	var workers sync.WaitGroup
	for index, change := range changes {
		workers.Go(func() {
			store := stores[index%len(stores)]
			key := rbac.ResourceKey{TierID: tier, Kind: rbac.Role, Name: change.Resource.Metadata.Name}
			for range 16 {
				current, err := store.GetRBAC(t.Context(), key)
				require.NoError(t, err)
				state, err := store.ReadRBACTier(t.Context(), tier)
				require.NoError(t, err)
				version := current.Metadata.ResourceVersion
				current.Status = json.RawMessage(`{"observedGeneration":1}`)
				_, err = store.ApplyRBAC(t.Context(), rbac.TierWrite{
					TierID: tier, ExpectedRevision: state.Revision,
					Changes: []rbac.Change{{Resource: current, ExpectedUID: current.Metadata.UID, ExpectedResourceVersion: version}},
				})
				if err != nil {
					require.ErrorIs(t, err, rbac.ErrConflict)
					after, err := store.GetRBAC(t.Context(), key)
					require.NoError(t, err)
					require.Equal(t, version, after.Metadata.ResourceVersion,
						"a post-commit repair read must not misreport an unrelated tier advance as a failed status CAS")
				}
			}
		})
	}
	workers.Wait()
}

func TestServiceAccountClusterConcurrentIdentityAndRepair(t *testing.T) {
	cfg, first, second, raw := newCoordinatedRepairStores(t)
	ctx := t.Context()
	for _, sameUID := range []bool{false, true} {
		name, uid := "sa-"+newID(), newID()
		var wg sync.WaitGroup
		results := make(chan error, 12)
		for i := range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				n, u := name, newID()
				if sameUID {
					n, u = "sa-"+newID(), uid
				}
				store := first
				if i%2 != 0 {
					store = second
				}
				results <- store.CreateServiceAccount(ctx, &datastore.ServiceAccount{UID: u, Name: n, ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)})
			}()
		}
		wg.Wait()
		close(results)
		winners := 0
		for err := range results {
			if err == nil {
				winners++
			} else {
				require.ErrorIs(t, err, datastore.ErrAlreadyExists)
			}
		}
		require.Equal(t, 1, winners, "exactly one API may reserve a global name or UID")
	}
	name, uid := "interrupted-"+newID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, raw.Query("INSERT INTO service_accounts_by_cluster_name (name,uid,creation_timestamp,resource_version,public_keys,enrollment_complete) VALUES (?,?,?,?,?,?)", name, uid, created, "1", "[]", false).Exec())
	_, err := first.GetServiceAccountBySubject(ctx, name)
	require.ErrorIs(t, err, datastore.ErrNotFound, "incomplete create must not authenticate")
	repair, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	defer repair.Close()
	plan, err := repair.Audit(ctx)
	require.NoError(t, err)
	require.Len(t, plan.ServiceAccountEnrollments, 1)
	_, err = repair.Apply(ctx, plan)
	require.NoError(t, err)
	account, err := second.GetServiceAccountByUID(ctx, uid.String())
	require.NoError(t, err)
	require.Equal(t, name, account.Name)
	// An interrupted delete leaves projections behind, but neither can authenticate.
	require.NoError(t, raw.Query("DELETE FROM service_accounts_by_cluster_name WHERE name=?", name).Exec())
	_, err = second.GetServiceAccountByUID(ctx, uid.String())
	require.ErrorIs(t, err, datastore.ErrNotFound)
	replacement := &datastore.ServiceAccount{UID: newID(), Name: name, ResourceVersion: "1", CreationTimestamp: created.Add(time.Second)}
	require.NoError(t, first.CreateServiceAccount(ctx, replacement))
	plan, err = repair.Audit(ctx)
	require.NoError(t, err)
	_, err = repair.Apply(ctx, plan)
	require.NoError(t, err)
	_, err = second.GetServiceAccountByUID(ctx, uid.String())
	require.ErrorIs(t, err, datastore.ErrNotFound)
	got, err := second.GetServiceAccountByUID(ctx, replacement.UID)
	require.NoError(t, err)
	require.Equal(t, name, got.Name)
	// Stale listing rows must not turn a nonempty collection into an empty page.
	listed := &datastore.ServiceAccount{UID: newID(), Name: "listed-" + newID(), ResourceVersion: "1", CreationTimestamp: created.Add(2 * time.Hour)}
	require.NoError(t, first.CreateServiceAccount(ctx, listed))
	for i := range 4 {
		ts := listed.CreationTimestamp.Add(time.Duration(i+1) * time.Second)
		require.NoError(t, raw.Query("INSERT INTO service_accounts_by_cluster_bucket (bucket,creation_timestamp,uid,name) VALUES (?,?,?,?)", ts.Format("2006-01"), ts, gocql.TimeUUID(), "dangling").Exec())
	}
	page, err := second.ListServiceAccounts(ctx, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, listed.UID, page.Items[0].UID)
}

type sessionRevocationStore interface {
	RevokeSession(context.Context, string, time.Time) error
	IsSessionRevoked(context.Context, string) (bool, error)
	ConsumeSession(context.Context, string, time.Time) (bool, error)
}

func TestSessionRevocationsAreSharedAcrossReplicas(t *testing.T) {
	firstStore, secondStore := newTestStores(t)
	first := firstStore.(sessionRevocationStore)
	second := secondStore.(sessionRevocationStore)
	ctx := context.Background()
	jti := "logout-" + newID()
	require.NoError(t, first.RevokeSession(ctx, jti, time.Now().Add(time.Hour)))
	revoked, err := second.IsSessionRevoked(ctx, jti)
	require.NoError(t, err)
	assert.True(t, revoked)

	refreshJTI := "refresh-" + newID()
	consumed, err := first.ConsumeSession(ctx, refreshJTI, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, consumed)
	consumed, err = second.ConsumeSession(ctx, refreshJTI, time.Now().Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, consumed)
}

func newID() string { return uuid.New().String() }

func newProduct(namespace, name string) *datastore.Product {
	return &datastore.Product{
		UID:               newID(),
		Namespace:         namespace,
		Name:              name,
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "Product",
		ResourceVersion:   "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
}

func newCollection(namespace, name string) *datastore.Collection {
	return &datastore.Collection{
		UID:               newID(),
		Namespace:         namespace,
		Name:              name,
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "Collection",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
}

func newProductVariant(namespace, name, sku, productRefName string) *datastore.ProductVariant {
	return &datastore.ProductVariant{
		UID:               newID(),
		Namespace:         namespace,
		Name:              name,
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "ProductVariant",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		SKU:               sku,
		ProductRefName:    productRefName,
	}
}

func newRepository() *datastore.Repository {
	now := time.Now().UTC().Truncate(time.Millisecond)
	uid := newID()
	namespace := "namespace-" + newID()[:8]
	return &datastore.Repository{
		UID:               uid,
		ID:                uid,
		Namespace:         namespace,
		NamespaceID:       namespace,
		Name:              "repo-" + newID()[:8],
		DefaultBranch:     "main",
		StorageClass:      "default",
		CreationTimestamp: now,
		CreationActor:     "test",
		UpdateTimestamp:   now,
		UpdateActor:       "test",
	}
}

func setRepositoryContractFields(
	t *testing.T,
	repository *datastore.Repository,
	generation int64,
	resourceVersion string,
	status json.RawMessage,
) {
	t.Helper()
	value := reflect.ValueOf(repository).Elem()

	generationField := value.FieldByName("Generation")
	if !generationField.IsValid() {
		t.Fatal("datastore.Repository is missing Generation")
	}
	require.Equal(t, reflect.Int64, generationField.Kind())
	generationField.SetInt(generation)

	resourceVersionField := value.FieldByName("ResourceVersion")
	if !resourceVersionField.IsValid() {
		t.Fatal("datastore.Repository is missing ResourceVersion")
	}
	require.Equal(t, reflect.String, resourceVersionField.Kind())
	resourceVersionField.SetString(resourceVersion)

	statusField := value.FieldByName("Status")
	if !statusField.IsValid() {
		t.Fatal("datastore.Repository is missing Status")
	}
	require.Equal(t, reflect.TypeOf(json.RawMessage{}), statusField.Type())
	statusField.Set(reflect.ValueOf(status))
}

func repositoryContractFields(t *testing.T, repository *datastore.Repository) (int64, string, json.RawMessage) {
	t.Helper()
	value := reflect.ValueOf(repository).Elem()

	generationField := value.FieldByName("Generation")
	if !generationField.IsValid() {
		t.Fatal("datastore.Repository is missing Generation")
	}
	require.Equal(t, reflect.Int64, generationField.Kind())

	resourceVersionField := value.FieldByName("ResourceVersion")
	if !resourceVersionField.IsValid() {
		t.Fatal("datastore.Repository is missing ResourceVersion")
	}
	require.Equal(t, reflect.String, resourceVersionField.Kind())

	statusField := value.FieldByName("Status")
	if !statusField.IsValid() {
		t.Fatal("datastore.Repository is missing Status")
	}
	require.Equal(t, reflect.TypeOf(json.RawMessage{}), statusField.Type())

	return generationField.Int(), resourceVersionField.String(), statusField.Interface().(json.RawMessage)
}

// ── Repository ───────────────────────────────────────────────────────────────

func TestScylla_RepositoryResourceContractRoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	repository := newRepository()
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: newID(), Name: repository.Namespace}))
	initialStatus := json.RawMessage(`{
		"observedGeneration": 4,
		"lastAppliedRevision": "abc123",
		"conditions": [{
			"type": "Ready",
			"status": "True",
			"reason": "Reconciled",
			"message": "repository is ready",
			"lastTransitionTime": "2026-08-16T20:00:00Z",
			"observedGeneration": 4
		}]
	}`)
	setRepositoryContractFields(t, repository, 5, "12", initialStatus)

	require.NoError(t, store.CreateRepository(ctx, repository))

	created, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	generation, resourceVersion, status := repositoryContractFields(t, created)
	assert.Equal(t, int64(5), generation)
	assert.Equal(t, "12", resourceVersion)
	assert.JSONEq(t, string(initialStatus), string(status))

	updatedStatus := json.RawMessage(`{
		"observedGeneration": 6,
		"lastAppliedRevision": "def456",
		"conditions": [{
			"type": "Ready",
			"status": "False",
			"reason": "Reconciling",
			"message": "repository update is pending",
			"lastTransitionTime": "2026-08-16T20:30:00Z",
			"observedGeneration": 6
		}]
	}`)
	setRepositoryContractFields(t, created, 6, "13", updatedStatus)
	require.NoError(t, store.UpdateRepository(ctx, created, "12"))

	updated, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	generation, resourceVersion, status = repositoryContractFields(t, updated)
	assert.Equal(t, int64(6), generation)
	assert.Equal(t, "13", resourceVersion)
	assert.JSONEq(t, string(updatedStatus), string(status))
}

func TestScylla_RepositoryResourceContractLegacyNormalization(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	legacyRepository := newRepository()

	require.NoError(t, store.CreateRepository(ctx, legacyRepository))

	got, err := store.GetRepository(ctx, legacyRepository.ID)
	require.NoError(t, err)
	generation, resourceVersion, status := repositoryContractFields(t, got)
	assert.Equal(t, int64(1), generation)
	assert.Equal(t, "1", resourceVersion)
	assert.JSONEq(t, `{"observedGeneration":0,"conditions":[]}`, string(status))
}

func TestScylla_RepositoryVersionTransitionsPersist(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	repository := newRepository()
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: newID(), Name: repository.Namespace}))
	require.NoError(t, store.CreateRepository(ctx, repository))

	expectedResourceVersion := repository.ResourceVersion
	datastore.AdvanceRepositorySpecVersion(repository)
	require.NoError(t, store.UpdateRepository(ctx, repository, expectedResourceVersion))

	afterSpec, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), afterSpec.Generation)
	assert.Equal(t, "2", afterSpec.ResourceVersion)
	assert.JSONEq(t, `{"observedGeneration":0,"conditions":[]}`, string(afterSpec.Status))

	afterSpec.Status = json.RawMessage(`{
		"observedGeneration": 2,
		"lastAppliedRevision": "main@sha1:abc",
		"conditions": [{
			"type": "Ready",
			"status": "True",
			"observedGeneration": 2,
			"lastTransitionTime": "2026-08-16T20:00:00Z"
		}]
	}`)
	expectedResourceVersion = afterSpec.ResourceVersion
	datastore.AdvanceRepositorySystemVersion(afterSpec)
	require.NoError(t, store.UpdateRepository(ctx, afterSpec, expectedResourceVersion))

	afterSystem, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), afterSystem.Generation)
	assert.Equal(t, "3", afterSystem.ResourceVersion)
	assert.JSONEq(t, string(afterSpec.Status), string(afterSystem.Status))
}

func TestScylla_RepositoryPushPolicyRoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	repository := newRepository()
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: newID(), Name: repository.Namespace}))
	repository.MaxPackSizeBytes = 64 * 1024 * 1024
	repository.MaxFileSizeBytes = 8 * 1024 * 1024
	require.NoError(t, store.CreateRepository(ctx, repository))

	created, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	assert.Equal(t, repository.MaxPackSizeBytes, created.MaxPackSizeBytes)
	assert.Equal(t, repository.MaxFileSizeBytes, created.MaxFileSizeBytes)

	expectedResourceVersion := created.ResourceVersion
	created.MaxPackSizeBytes *= 2
	created.MaxFileSizeBytes *= 2
	datastore.AdvanceRepositorySpecVersion(created)
	require.NoError(t, store.UpdateRepository(ctx, created, expectedResourceVersion))

	updated, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	assert.Equal(t, created.MaxPackSizeBytes, updated.MaxPackSizeBytes)
	assert.Equal(t, created.MaxFileSizeBytes, updated.MaxFileSizeBytes)
}

func TestScylla_UpdateRepositoryRejectsStaleResourceVersion(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	repository := newRepository()
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: newID(), Name: repository.Namespace}))
	require.NoError(t, store.CreateRepository(ctx, repository))

	first, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	stale, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)

	first.Name = "first-writer"
	datastore.AdvanceRepositorySpecVersion(first)
	require.NoError(t, store.UpdateRepository(ctx, first, "1"))

	stale.Name = "stale-writer"
	datastore.AdvanceRepositorySpecVersion(stale)
	require.ErrorIs(t, store.UpdateRepository(ctx, stale, "1"), datastore.ErrConflict)

	got, err := store.GetRepository(ctx, repository.ID)
	require.NoError(t, err)
	assert.Equal(t, "first-writer", got.Name)
	assert.Equal(t, "2", got.ResourceVersion)
}

func TestScylla_FileRoundTripAndIndexedLookup(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	file := &datastore.File{
		UID: newID(), Namespace: "test-ns", Name: "hero-" + newID()[:8],
		APIVersion: "storage.gitstore.dev/v1beta1", Kind: "File",
		Generation: 1, ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
		Spec: json.RawMessage(`{"ContentType":"image/jpeg","Provider":"s3","Source":{"URI":"s3://bucket/hero"}}`),
		Body: "alt text", OwnerReferences: json.RawMessage(`[{"kind":"Repository","name":"repo","uid":"owner"}]`),
		Status: json.RawMessage(`{"conditions":[]}`),
	}
	require.NoError(t, store.CreateFile(ctx, file))
	got, err := store.GetFileByName(ctx, file.Namespace, file.Name)
	require.NoError(t, err)
	assert.Equal(t, file.UID, got.UID)
	assert.JSONEq(t, string(file.Spec), string(got.Spec))
	assert.JSONEq(t, string(file.OwnerReferences), string(got.OwnerReferences))
	assert.Equal(t, file.Body, got.Body)
}

func TestScylla_FileOwnerReferenceProjectionUsesOwnerRepositoryScope(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	file := &datastore.File{
		UID: newID(), Namespace: "file-owner-" + newID()[:8], Name: "owned-" + newID()[:8],
		APIVersion: "storage.gitstore.dev/v1beta1", Kind: "File",
		Generation: 1, ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
		RepositoryID:    newID(),
		OwnerReferences: json.RawMessage(`[{"kind":"Repository","uid":"owner","repositoryID":"00000000-0000-0000-0000-000000000003","blockOwnerDeletion":true}]`),
	}
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: newID(), Name: file.Namespace}))
	require.NoError(t, store.CreateRepository(ctx, &datastore.Repository{UID: file.RepositoryID, Namespace: file.Namespace, Name: "source"}))
	require.NoError(t, store.CreateFile(ctx, file))
	owners := store.(datastore.OwnerReferenceStore)
	blocked, err := owners.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{Namespace: file.Namespace, RepositoryID: "00000000-0000-0000-0000-000000000003"}, "owner")
	require.NoError(t, err)
	assert.True(t, blocked)
}

// ── Product ───────────────────────────────────────────────────────────────────

func createProductTestNamespace(t *testing.T, store datastore.Datastore, name string) {
	t.Helper()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: newID(), Name: name}))
}

func TestScylla_CreateProduct_DuplicateUID(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	ns := "product-test-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, "dup-uid-"+newID()[:8])
	p.ResourceVersion, p.Generation = "1", 1
	require.NoError(t, store.CreateProduct(ctx, p))
	err := store.CreateProduct(ctx, p)
	require.ErrorIs(t, err, datastore.ErrAlreadyExists)
}

func TestScylla_CreateProduct_DuplicateName(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	name := "dup-name-" + newID()[:8]
	ns := "product-test-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p1 := newProduct(ns, name)
	p1.ResourceVersion, p1.Generation = "1", 1
	require.NoError(t, store.CreateProduct(ctx, p1))
	p2 := newProduct(ns, name)
	p2.ResourceVersion, p2.Generation = "1", 1
	err := store.CreateProduct(ctx, p2)
	require.ErrorIs(t, err, datastore.ErrAlreadyExists)
}

func TestScylla_GetProductByName(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	name := "findable-" + newID()[:8]
	ns := "product-test-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, name)
	p.ResourceVersion, p.Generation = "1", 1
	require.NoError(t, store.CreateProduct(ctx, p))

	got, err := store.GetProductByName(ctx, ns, name)
	require.NoError(t, err)
	assert.Equal(t, p.UID, got.UID)
}

func TestScylla_GetProductByName_NotFound(t *testing.T) {
	store := newTestStore(t)
	_, err := store.GetProductByName(context.Background(), "test-ns", "no-such-product-"+newID()[:8])
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestScylla_ListProducts(t *testing.T) {
	store, _, _ := newCoordinatedAlphaTestStores(t)
	ctx := context.Background()

	ns := "list-ns-" + newID()[:8]
	namespaceUID := newID()
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{
		UID: namespaceUID, Name: ns,
		Tier: datastore.NamespaceTierUser, CreationTimestamp: time.Now().UTC(),
	}))
	p1 := newProduct(ns, "p1-"+newID()[:8])
	p2 := newProduct(ns, "p2-"+newID()[:8])
	p3 := newProduct(ns, "p3-"+newID()[:8])
	p1.UID = "00000000-0000-4000-8000-000000000001"
	p2.UID = "00000000-0000-4000-8000-000000000002"
	p3.UID = "00000000-0000-4000-8000-000000000003"
	p1.ResourceVersion, p2.ResourceVersion, p3.ResourceVersion = "1", "1", "1"
	p1.NamespaceUID, p2.NamespaceUID, p3.NamespaceUID = namespaceUID, namespaceUID, namespaceUID
	gotNamespace, namespaceErr := store.GetNamespace(ctx, namespaceUID)
	require.NoErrorf(t, namespaceErr, "namespace read namespace=%s uid=%s", ns, namespaceUID)
	require.Equal(t, ns, gotNamespace.Name)

	require.NoErrorf(t, store.CreateProduct(ctx, p1), "create p1 namespace=%s namespaceUID=%s uid=%s", ns, namespaceUID, p1.UID)
	require.NoError(t, store.CreateProduct(ctx, p2))
	require.NoError(t, store.CreateProduct(ctx, p3))

	_, err := store.ListProducts(ctx, ns, datastore.PageParams{First: 100, NamespaceUID: namespaceUID})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	ensureCertifiedProductCoverage(t, store)
	result, err := store.ListProducts(ctx, ns, datastore.PageParams{First: 100, NamespaceUID: namespaceUID})
	require.NoErrorf(t, err, "namespace=%s namespaceUID=%s", ns, namespaceUID)
	require.Len(t, result.Items, 3)
	var actualUIDs []string
	for _, product := range result.Items {
		actualUIDs = append(actualUIDs, product.UID)
		assert.Equal(t, namespaceUID, product.NamespaceUID)
		assert.Equal(t, ns, product.Namespace)
	}
	assert.ElementsMatch(t, []string{p1.UID, p2.UID, p3.UID}, actualUIDs)
}

func TestScylla_UpdateProductVariant_AssignedSKUIsImmutable(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	ns := "variant-ns-" + newID()[:8]
	name := "variant-" + newID()[:8]
	oldSKU := "sku-old-" + newID()[:8]
	newSKU := "sku-new-" + newID()[:8]

	v := newProductVariant(ns, name, oldSKU, "product-a")
	v.ResourceVersion = "1"
	require.NoError(t, store.CreateProductVariant(ctx, v))

	v.SKU = newSKU
	v.Generation = 2
	v.ResourceVersion = "2"
	require.ErrorIs(t, store.UpdateProductVariant(ctx, v, "1"), datastore.ErrConflict)

	got, err := store.GetProductVariantBySKU(ctx, ns, oldSKU)
	require.NoError(t, err)
	assert.Equal(t, oldSKU, got.SKU)
	assert.Equal(t, "1", got.ResourceVersion)

	_, err = store.GetProductVariantBySKU(ctx, ns, newSKU)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	v.SKU = ""
	require.ErrorIs(t, store.UpdateProductVariant(ctx, v, "1"), datastore.ErrConflict)
}

func TestScylla_OrdinaryVariantUpdateRejectsRetainedTermination(t *testing.T) {
	store := newTestStore(t)
	for _, change := range []string{"edit content", "clear termination"} {
		t.Run(change, func(t *testing.T) {
			variant := newProductVariant("retained-"+newID()[:8], "retained", "sku-"+newID(), "product-a")
			when := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
			variant.DeletionTimestamp = &when
			variant.Finalizers = []string{datastore.ProductVariantForegroundDeletionFinalizer}
			variant.ResourceVersion = "1"
			require.NoError(t, store.CreateProductVariant(t.Context(), variant))
			before, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			candidate := *before
			candidate.ResourceVersion = "2"
			if change == "edit content" {
				candidate.Body = "late author"
			} else {
				candidate.DeletionTimestamp, candidate.Finalizers = nil, nil
			}
			require.ErrorIs(t, store.UpdateProductVariant(t.Context(), &candidate, "1"), datastore.ErrConflict)
			retained, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			require.Equal(t, before, retained)
			claimed, err := store.GetProductVariantBySKU(t.Context(), before.Namespace, before.SKU)
			require.NoError(t, err)
			require.Equal(t, before.UID, claimed.UID)
		})
	}
}

func TestScylla_UnassignedVariantsDoNotCreateEmptySKUClaims(t *testing.T) {
	store := newTestStore(t)
	ctx := t.Context()
	ns := "variant-ns-" + newID()[:8]
	first := newProductVariant(ns, "unassigned-a", "", "product-a")
	second := newProductVariant(ns, "unassigned-b", "", "product-a")
	first.ResourceVersion, second.ResourceVersion = "1", "1"
	require.NoError(t, store.CreateProductVariant(ctx, first))
	require.NoError(t, store.CreateProductVariant(ctx, second))
	_, err := store.GetProductVariantBySKU(ctx, ns, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	first.SKU, first.ResourceVersion, first.Generation = "first-"+newID(), "2", 2
	require.NoError(t, store.UpdateProductVariant(ctx, first, "1"),
		"first assignment reserves the namespace SKU before publishing")
	got, err := store.GetProductVariant(ctx, first.UID)
	require.NoError(t, err)
	require.Equal(t, first.SKU, got.SKU)
	require.Equal(t, "2", got.ResourceVersion)
	owner, err := store.GetProductVariantBySKU(ctx, ns, first.SKU)
	require.NoError(t, err)
	require.Equal(t, first.UID, owner.UID)
	// The unassigned sibling still holds no claim.
	untouched, err := store.GetProductVariant(ctx, second.UID)
	require.NoError(t, err)
	require.Empty(t, untouched.SKU)
}

func TestScylla_UpdateProduct(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	ns := "product-test-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, "upd-"+newID()[:8])
	p.ResourceVersion, p.Generation = "1", 1
	require.NoError(t, store.CreateProduct(ctx, p))
	p.GitRef = "main"
	expected := p.ResourceVersion
	datastore.AdvanceProductSystemVersion(p)
	require.NoError(t, store.UpdateProduct(ctx, p, expected))

	got, err := store.GetProduct(ctx, p.UID)
	require.NoError(t, err)
	assert.Equal(t, "main", got.GitRef)
}

func TestScylla_UpdateProduct_NotFound(t *testing.T) {
	store := newTestStore(t)
	ns := "product-test-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, "ghost-"+newID()[:8])
	p.ResourceVersion, p.Generation = "2", 1
	p.UID = newID() // does not exist
	err := store.UpdateProduct(context.Background(), p, "1")
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestScylla_UpdateProduct_MissingClaimedAuthorityFailsClosed(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ns := "product-claimed-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	namespace, err := store.GetNamespaceByName(ctx, ns)
	require.NoError(t, err)
	p := newProduct(ns, "missing-"+newID()[:8])
	p.ResourceVersion, p.Generation = "2", 1
	raw := newRawSessionForKeyspace(t, testScyllaConfigWithoutAutoMigrate(t).Keyspace)
	t.Cleanup(raw.Close)
	require.NoError(t, raw.Query(
		"INSERT INTO product_uid_claims_by_uid (uid,namespace_uid,name,creation_timestamp,generation,state) VALUES (?,?,?,?,1,'LIVE')",
		mustProductUUID(t, p.UID), mustProductUUID(t, namespace.UID), p.Name, p.CreationTimestamp,
	).Exec())
	require.ErrorIs(t, store.UpdateProduct(ctx, p, "1"), datastore.ErrProjectionNotReady)
}

func TestScylla_DeleteProduct(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	ns := "product-test-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, "del-"+newID()[:8])
	p.ResourceVersion, p.Generation = "1", 1
	require.NoError(t, store.CreateProduct(ctx, p))
	require.NoError(t, store.DeleteProduct(ctx, p.UID))

	_, err := store.GetProduct(ctx, p.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestScylla_DeleteProduct_NotFound(t *testing.T) {
	store := newTestStore(t)
	err := store.DeleteProduct(context.Background(), newID())
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

// ── CategoryTaxonomy ──────────────────────────────────────────────────────────

func newCategoryTaxonomy(ns, name string) *datastore.CategoryTaxonomy {
	return &datastore.CategoryTaxonomy{
		UID:             newID(),
		Namespace:       ns,
		Name:            name,
		APIVersion:      "catalog.gitstore.dev/v1beta1",
		Kind:            "CategoryTaxonomy",
		Generation:      1,
		ResourceVersion: "1",
	}
}

func TestScylla_CreateGetCategoryTaxonomy(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	c := newCategoryTaxonomy("test-ns", "cat-"+newID()[:8])
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, c))

	got, err := store.GetCategoryTaxonomyByName(ctx, c.Namespace, c.Name)
	require.NoError(t, err)
	assert.Equal(t, c.UID, got.UID)

	gotByUID, err := store.GetCategoryTaxonomy(ctx, c.UID)
	require.NoError(t, err)
	assert.Equal(t, c.Name, gotByUID.Name)
}

func TestScylla_CreateCategoryTaxonomy_DuplicateName(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	name := "dup-cat-" + newID()[:8]
	c1 := newCategoryTaxonomy("test-ns", name)
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, c1))
	c2 := newCategoryTaxonomy("test-ns", name)
	err := store.CreateCategoryTaxonomy(ctx, c2)
	require.ErrorIs(t, err, datastore.ErrAlreadyExists)
}

func TestScylla_GetCategoryTaxonomy_NotFound(t *testing.T) {
	store := newTestStore(t)
	_, err := store.GetCategoryTaxonomyByName(context.Background(), "test-ns", "no-such-cat-"+newID()[:8])
	require.ErrorIs(t, err, datastore.ErrNotFound)

	_, err = store.GetCategoryTaxonomy(context.Background(), newID())
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestScylla_ListCategoryTaxonomies(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	before, err := store.ListCategoryTaxonomies(ctx, "test-ns", datastore.PageParams{First: 100})
	require.NoError(t, err)

	c1 := newCategoryTaxonomy("test-ns", "catls1-"+newID()[:8])
	c2 := newCategoryTaxonomy("test-ns", "catls2-"+newID()[:8])
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, c1))
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, c2))

	after, err := store.ListCategoryTaxonomies(ctx, "test-ns", datastore.PageParams{First: 100})
	require.NoError(t, err)
	assert.Equal(t, len(before.Items)+2, len(after.Items))
}

func TestScylla_UpdateCategoryTaxonomy(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	c := newCategoryTaxonomy("test-ns", "upd-cat-"+newID()[:8])
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, c))
	c.AncestorPath = "electronics"
	expected := c.ResourceVersion
	datastore.AdvanceCategoryTaxonomySystemVersion(c)
	require.NoError(t, store.UpdateCategoryTaxonomy(ctx, c, expected))

	got, err := store.GetCategoryTaxonomyByName(ctx, c.Namespace, c.Name)
	require.NoError(t, err)
	assert.Equal(t, "electronics", got.AncestorPath)
}

func TestScylla_UpdateCategoryTaxonomy_NotFound(t *testing.T) {
	store := newTestStore(t)
	c := newCategoryTaxonomy("test-ns", "ghost-cat-"+newID()[:8])
	err := store.UpdateCategoryTaxonomy(context.Background(), c, "1")
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

// ── Collection ────────────────────────────────────────────────────────────────

func TestScylla_CreateGetCollection(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	c := newCollection("test-ns", "col-"+newID()[:8])
	require.NoError(t, store.CreateCollection(ctx, c))

	got, err := store.GetCollection(ctx, c.UID)
	require.NoError(t, err)
	assert.Equal(t, c.UID, got.UID)
	assert.Equal(t, c.Name, got.Name)
	assert.Equal(t, c.Namespace, got.Namespace)
}

func TestScylla_CreateCollection_DuplicateUID(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	c := newCollection("test-ns", "dup-uid-"+newID()[:8])
	require.NoError(t, store.CreateCollection(ctx, c))
	err := store.CreateCollection(ctx, c)
	require.ErrorIs(t, err, datastore.ErrAlreadyExists)
}

func TestScylla_CreateCollection_DuplicateName(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	name := "dup-col-" + newID()[:8]
	c1 := newCollection("test-ns", name)
	require.NoError(t, store.CreateCollection(ctx, c1))
	c2 := newCollection("test-ns", name)
	err := store.CreateCollection(ctx, c2)
	require.ErrorIs(t, err, datastore.ErrAlreadyExists)
}

func TestScylla_GetCollection_NotFound(t *testing.T) {
	store := newTestStore(t)
	_, err := store.GetCollection(context.Background(), newID())
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestScylla_GetCollectionByName(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	name := "find-col-" + newID()[:8]
	c := newCollection("test-ns", name)
	require.NoError(t, store.CreateCollection(ctx, c))

	got, err := store.GetCollectionByName(ctx, "test-ns", name)
	require.NoError(t, err)
	assert.Equal(t, c.UID, got.UID)
}

func TestScylla_GetCollectionByName_NotFound(t *testing.T) {
	store := newTestStore(t)
	_, err := store.GetCollectionByName(context.Background(), "test-ns", "no-col-"+newID()[:8])
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestScylla_ListCollections(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	before, err := store.ListCollections(ctx, "test-ns", datastore.PageParams{First: 100})
	require.NoError(t, err)

	c1 := newCollection("test-ns", "colls1-"+newID()[:8])
	c2 := newCollection("test-ns", "colls2-"+newID()[:8])
	require.NoError(t, store.CreateCollection(ctx, c1))
	require.NoError(t, store.CreateCollection(ctx, c2))

	after, err := store.ListCollections(ctx, "test-ns", datastore.PageParams{First: 100})
	require.NoError(t, err)
	assert.Equal(t, len(before.Items)+2, len(after.Items))
}

func TestScylla_UpdateCollection(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	c := newCollection("test-ns", "upd-col-"+newID()[:8])
	c.Body = "Before"
	require.NoError(t, store.CreateCollection(ctx, c))
	c.Body = "After"
	expected := c.ResourceVersion
	datastore.AdvanceCollectionSystemVersion(c)
	require.NoError(t, store.UpdateCollection(ctx, c, expected))

	got, err := store.GetCollection(ctx, c.UID)
	require.NoError(t, err)
	assert.Equal(t, "After", got.Body)
}

func TestScylla_UpdateCollection_NotFound(t *testing.T) {
	store := newTestStore(t)
	err := store.UpdateCollection(context.Background(), newCollection("test-ns", "ghost-col-"+newID()[:8]), "1")
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

// ── Product: three-table schema tests (016-product-spec-hydration) ────────────

func productCursor(t *testing.T, store datastore.Datastore, p *datastore.Product) string {
	t.Helper()
	provider, ok := store.(datastore.ProductCursorKeyProvider)
	require.True(t, ok)
	key, err := provider.ProductCursorKey(t.Context())
	require.NoError(t, err)
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)
	positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
	for shard := range positions {
		positions[shard] = datastore.ProductShardPosition{
			Shard: uint8(shard), CreationTimestamp: p.CreationTimestamp, UID: p.UID,
		}
	}
	cursor, err := codec.Encode(datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     p.NamespaceUID,
	}, positions)
	require.NoError(t, err)
	return cursor
}

func base64Encode(s string) string {
	const enc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	src := []byte(s)
	dst := make([]byte, (len(src)+2)/3*4)
	n := 0
	for i := 0; i < len(src); i += 3 {
		var b [3]byte
		b[0] = src[i]
		if i+1 < len(src) {
			b[1] = src[i+1]
		}
		if i+2 < len(src) {
			b[2] = src[i+2]
		}
		remaining := len(src) - i
		dst[n] = enc[(b[0]>>2)&0x3f]
		dst[n+1] = enc[((b[0]&0x03)<<4)|((b[1]>>4)&0x0f)]
		if remaining > 1 {
			dst[n+2] = enc[((b[1]&0x0f)<<2)|((b[2]>>6)&0x03)]
		} else {
			dst[n+2] = '='
		}
		if remaining > 2 {
			dst[n+3] = enc[b[2]&0x3f]
		} else {
			dst[n+3] = '='
		}
		n += 4
	}
	return string(dst[:n])
}

func TestScylla_GetProductByName_RoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	ns := "rt-ns-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, "findable-"+newID()[:8])
	p.ResourceVersion, p.Generation = "1", 1
	require.NoError(t, store.CreateProduct(ctx, p))

	got, err := store.GetProductByName(ctx, ns, p.Name)
	require.NoError(t, err)
	assert.Equal(t, p.UID, got.UID)
	assert.Equal(t, p.Name, got.Name)
	assert.Equal(t, ns, got.Namespace)
}

func TestScylla_GetProductByUID_RoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	ns := "uid-rt-ns-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	namespace, err := store.GetNamespaceByName(ctx, ns)
	require.NoError(t, err)
	raw := newRawSessionForKeyspace(t, testScyllaConfigWithoutAutoMigrate(t).Keyspace)
	t.Cleanup(raw.Close)
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	p := newProduct(ns, "uid-rt-"+newID()[:8])
	p.NamespaceUID = namespace.UID
	p.ResourceVersion = "1"
	require.NoError(t, store.CreateProduct(ctx, p))

	got, err := store.GetProduct(ctx, p.UID)
	require.NoError(t, err)
	assert.Equal(t, p.UID, got.UID)
	assert.Equal(t, p.Name, got.Name)
	assert.Equal(t, ns, got.Namespace)
}

func TestScylla_UpdateProduct_BatchFanOut(t *testing.T) {
	store, _, _ := newCoordinatedAlphaTestStores(t)
	ctx := context.Background()

	ns := "upd-fan-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	namespace, err := store.GetNamespaceByName(ctx, ns)
	require.NoError(t, err)
	p := newProduct(ns, "widget-"+newID()[:8])
	p.NamespaceUID = namespace.UID
	p.ResourceVersion = "1"
	require.NoError(t, store.CreateProduct(ctx, p))

	p.GitRef = "main"
	p.GitCommitSHA = "abc123"
	expected := p.ResourceVersion
	datastore.AdvanceProductSystemVersion(p)
	require.NoError(t, store.UpdateProduct(ctx, p, expected))

	byUID, err := store.GetProduct(ctx, p.UID)
	require.NoError(t, err)
	assert.Equal(t, "main", byUID.GitRef)
	assert.Equal(t, "abc123", byUID.GitCommitSHA)

	byName, err := store.GetProductByName(ctx, ns, p.Name)
	require.NoError(t, err)
	assert.Equal(t, "main", byName.GitRef)

	ensureCertifiedProductCoverage(t, store)
	page, err := store.ListProducts(ctx, ns, datastore.PageParams{First: 100})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, "main", page.Items[0].GitRef)
}

func TestScylla_DeleteProduct_BatchFanOut(t *testing.T) {
	store, _, _ := newCoordinatedAlphaTestStores(t)
	ctx := context.Background()

	ns := "del-fan-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, "del-widget-"+newID()[:8])
	p.ResourceVersion, p.Generation = "1", 1
	require.NoError(t, store.CreateProduct(ctx, p))
	require.NoError(t, store.DeleteProduct(ctx, p.UID))

	_, errUID := store.GetProduct(ctx, p.UID)
	assert.ErrorIs(t, errUID, datastore.ErrNotFound)

	_, errName := store.GetProductByName(ctx, ns, p.Name)
	assert.ErrorIs(t, errName, datastore.ErrNotFound)

	ensureCertifiedProductCoverage(t, store)
	page, err := store.ListProducts(ctx, ns, datastore.PageParams{First: 100})
	require.NoError(t, err)
	assert.Empty(t, page.Items)
}

func TestScylla_Product_SpecStatus_RoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()

	ns := "spec-rt-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	p := newProduct(ns, "spec-"+newID()[:8])
	p.ResourceVersion, p.Generation = "1", 1
	p.Spec = []byte(`{"title":"Widget Pro","tags":["sale"]}`)
	p.Status = []byte(`{"observedGeneration":1,"conditions":[{"type":"READY","status":"TRUE","lastTransitionTime":"2026-01-01T00:00:00Z"}]}`)
	require.NoError(t, store.CreateProduct(ctx, p))

	got, err := store.GetProduct(ctx, p.UID)
	require.NoError(t, err)
	assert.Equal(t, string(p.Spec), string(got.Spec))
	assert.Equal(t, string(p.Status), string(got.Status))
}

func TestScylla_ListProducts_ThreePageForwardCursor(t *testing.T) {
	store, _, _ := newCoordinatedAlphaTestStores(t)
	ctx := context.Background()

	ns := "paginate-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	namespace, err := store.GetNamespaceByName(ctx, ns)
	require.NoError(t, err)
	total := 25
	for i := 0; i < total; i++ {
		p := newProduct(ns, fmt.Sprintf("item-%03d-%s", i, newID()[:6]))
		p.CreationTimestamp = time.Now().UTC().Add(time.Duration(i) * time.Millisecond).Truncate(time.Millisecond)
		p.NamespaceUID = namespace.UID
		p.ResourceVersion = "1"
		require.NoError(t, store.CreateProduct(ctx, p))
	}

	const pageSize = 10
	seen := make(map[string]bool)

	ensureCertifiedProductCoverage(t, store)
	r1, err := store.ListProducts(ctx, ns, datastore.PageParams{First: pageSize, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, r1.Items, 10)
	assert.True(t, r1.HasNext)
	for _, p := range r1.Items {
		require.False(t, seen[p.UID], "duplicate on page 1: %s", p.UID)
		seen[p.UID] = true
	}

	cursor1 := productCursor(t, store, r1.Items[len(r1.Items)-1])
	r2, err := store.ListProducts(ctx, ns, datastore.PageParams{First: pageSize, After: cursor1, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, r2.Items, 10)
	assert.True(t, r2.HasNext)
	for _, p := range r2.Items {
		require.False(t, seen[p.UID], "duplicate on page 2: %s", p.UID)
		seen[p.UID] = true
	}

	cursor2 := productCursor(t, store, r2.Items[len(r2.Items)-1])
	r3, err := store.ListProducts(ctx, ns, datastore.PageParams{First: pageSize, After: cursor2, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, r3.Items, 5)
	assert.False(t, r3.HasNext)
	for _, p := range r3.Items {
		require.False(t, seen[p.UID], "duplicate on page 3: %s", p.UID)
		seen[p.UID] = true
	}

	assert.Len(t, seen, total)
}

func TestScylla_ListProducts_BackwardCursor(t *testing.T) {
	store, _, _ := newCoordinatedAlphaTestStores(t)
	ctx := context.Background()

	ns := "back-page-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	namespace, err := store.GetNamespaceByName(ctx, ns)
	require.NoError(t, err)
	for i := 0; i < 15; i++ {
		p := newProduct(ns, fmt.Sprintf("bitem-%03d-%s", i, newID()[:6]))
		p.CreationTimestamp = time.Now().UTC().Add(time.Duration(i) * time.Millisecond).Truncate(time.Millisecond)
		p.NamespaceUID = namespace.UID
		p.ResourceVersion = "1"
		require.NoError(t, store.CreateProduct(ctx, p))
	}

	ensureCertifiedProductCoverage(t, store)
	r1, err := store.ListProducts(ctx, ns, datastore.PageParams{Last: 5, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, r1.Items, 5)
	assert.True(t, r1.HasPrevious)

	seen := make(map[string]bool)
	for _, p := range r1.Items {
		seen[p.UID] = true
	}

	cursorBefore := productCursor(t, store, r1.Items[0])
	r2, err := store.ListProducts(ctx, ns, datastore.PageParams{Last: 5, Before: cursorBefore, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, r2.Items, 5)
	for _, p := range r2.Items {
		require.False(t, seen[p.UID], "duplicate on backward page 2: %s", p.UID)
		seen[p.UID] = true
	}
}

func TestScylla_ListProducts_AfterLastCursor_ReturnsEmpty(t *testing.T) {
	store, _, _ := newCoordinatedAlphaTestStores(t)
	ctx := context.Background()

	ns := "empty-page-" + newID()[:8]
	createProductTestNamespace(t, store, ns)
	namespace, err := store.GetNamespaceByName(ctx, ns)
	require.NoError(t, err)
	for i := 0; i < 3; i++ {
		p := newProduct(ns, fmt.Sprintf("ep-%03d-%s", i, newID()[:6]))
		p.CreationTimestamp = time.Now().UTC().Add(time.Duration(i) * time.Millisecond).Truncate(time.Millisecond)
		p.NamespaceUID, p.ResourceVersion = namespace.UID, "1"
		require.NoError(t, store.CreateProduct(ctx, p))
	}

	ensureCertifiedProductCoverage(t, store)
	r1, err := store.ListProducts(ctx, ns, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, r1.Items, 3)
	assert.False(t, r1.HasNext)

	lastCursor := productCursor(t, store, r1.Items[len(r1.Items)-1])
	r2, err := store.ListProducts(ctx, ns, datastore.PageParams{First: 10, After: lastCursor, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	assert.Empty(t, r2.Items)
	assert.False(t, r2.HasNext)
}

func TestScylla_NamespaceDirectUID_FullEnvelopeAndBodyRoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	deletedAt := now.Add(time.Hour)
	uid := newID()
	namespace := &datastore.Namespace{
		APIVersion:        "gitstore.dev/v1beta1",
		Kind:              "Namespace",
		UID:               uid,
		ID:                uid,
		Name:              "namespace-envelope-" + newID()[:8],
		Generation:        7,
		ResourceVersion:   "11",
		Revision:          "main@sha1:namespace",
		CreationTimestamp: now,
		CreationActor:     "alice",
		UpdateTimestamp:   now.Add(time.Minute),
		UpdateActor:       "bob",
		Labels:            map[string]string{"team": "catalog"},
		Annotations:       map[string]string{"gitstore.dev/note": "namespace"},
		OwnerReferences:   json.RawMessage(`[{"apiVersion":"gitstore.dev/v1beta1","kind":"Namespace","name":"owner","uid":"00000000-0000-0000-0000-000000000001"}]`),
		Finalizers:        []string{"gitstore.dev/test"},
		DeletionTimestamp: &deletedAt,
		SourcePath:        "namespaces/example.md",
		GitCommitSHA:      "namespace-sha",
		GitRef:            "refs/heads/main",
		Spec:              json.RawMessage(`{"title":"Canonical namespace","tier":"USER"}`),
		Body:              "# Namespace\n\nRaw **Markdown** body.\n",
		Status:            json.RawMessage(`{"observedGeneration":7,"conditions":[]}`),
		Title:             "Canonical namespace",
		Tier:              datastore.NamespaceTierUser,
	}

	require.NoError(t, store.CreateNamespace(ctx, namespace))

	got, err := store.GetNamespace(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, namespace, got)

	byName, err := store.GetNamespaceByName(ctx, namespace.Name)
	require.NoError(t, err)
	assert.Equal(t, namespace, byName)
	assert.Equal(t, uid, got.UID)
	assert.Equal(t, namespace.Body, got.Body)
	assert.JSONEq(t, string(namespace.OwnerReferences), string(got.OwnerReferences))
}

func TestScylla_RepositoryCatalogProjectionUpgradeRepair(t *testing.T) {
	ctx := context.Background()
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_catalog_repair"
	cfg = coordinatedRepairConfig(cfg)
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ns := &datastore.Namespace{UID: newID(), Name: "upgrade", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	require.NoError(t, store.CreateNamespace(ctx, ns))
	repository := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "catalog", CreationTimestamp: ns.CreationTimestamp}
	require.NoError(t, store.CreateRepository(ctx, repository))
	product := newProduct(ns.Name, "product")
	product.RepositoryID, product.ResourceVersion = repository.UID, "1"
	require.NoError(t, store.CreateProduct(ctx, product))
	session, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(session.Close)
	repositoryUID, err := gocql.ParseUUID(repository.UID)
	require.NoError(t, err)
	for shard := int8(0); shard < 32; shard++ {
		require.NoError(t, session.Query("DELETE FROM "+cfg.Keyspace+".resources_by_repository WHERE repository_id=? AND shard=?", repositoryUID, shard).Exec())
	}
	require.NoError(t, session.Query("DELETE FROM "+cfg.Keyspace+".repository_catalog_projection_state WHERE repository_id=?", repositoryUID).Exec())
	_, err = store.HasCatalogResources(ctx, repository.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	repair, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	t.Cleanup(repair.Close)
	plan, err := repair.Audit(ctx)
	require.NoError(t, err)
	require.Len(t, plan.Actions, 1)
	_, err = repair.Apply(ctx, plan)
	require.NoError(t, err)
	blocked, err := store.HasCatalogResources(ctx, repository.UID)
	require.NoError(t, err)
	require.True(t, blocked)
	require.NoError(t, store.DeleteProduct(ctx, product.UID))
	blocked, err = store.HasCatalogResources(ctx, repository.UID)
	require.NoError(t, err)
	require.False(t, blocked)
}

func TestScylla_RepositoryMembershipDoesNotEnumerateKinds(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	ns := &datastore.Namespace{UID: newID(), Name: "future-kinds-" + newID()[:8], CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	require.NoError(t, store.CreateNamespace(ctx, ns))
	repo := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "catalog", CreationTimestamp: ns.CreationTimestamp}
	require.NoError(t, store.CreateRepositoryInActiveNamespace(ctx, repo))
	session, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(session.Close)
	repoUID, err := gocql.ParseUUID(repo.UID)
	require.NoError(t, err)
	memberUID, err := gocql.ParseUUID(newID())
	require.NoError(t, err)
	// Distinct future kinds may share a UID without colliding in this index.
	for i := range 40 {
		require.NoError(t, session.Query("INSERT INTO "+scyllaKeyspace+".resources_by_repository (repository_id,shard,kind,uid) VALUES (?,?,?,?)",
			repoUID, int8(31), fmt.Sprintf("FutureKind%d", i), memberUID).Exec())
	}
	blocked, err := store.HasCatalogResources(ctx, repo.UID)
	require.NoError(t, err)
	require.True(t, blocked)
	for i := range 39 {
		require.NoError(t, session.Query("DELETE FROM "+scyllaKeyspace+".resources_by_repository WHERE repository_id=? AND shard=? AND kind=? AND uid=?",
			repoUID, int8(31), fmt.Sprintf("FutureKind%d", i), memberUID).Exec())
	}
	blocked, err = store.HasCatalogResources(ctx, repo.UID)
	require.NoError(t, err)
	require.True(t, blocked, "an unregistered kind must still block deletion")
	require.NoError(t, session.Query("DELETE FROM "+scyllaKeyspace+".resources_by_repository WHERE repository_id=? AND shard=? AND kind=? AND uid=?",
		repoUID, int8(31), "FutureKind39", memberUID).Exec())
	blocked, err = store.HasCatalogResources(ctx, repo.UID)
	require.NoError(t, err)
	require.False(t, blocked)
}

func TestScylla_CatalogAdmissionsWaitForNamespaceFence(t *testing.T) {
	storeA, storeB, session := newCoordinatedAlphaTestStores(t)
	ctx := context.Background()
	ns := &datastore.Namespace{UID: newID(), Name: "catalog-wait-" + newID()[:8]}
	require.NoError(t, storeA.CreateNamespace(ctx, ns))
	repo := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "catalog"}
	require.NoError(t, storeA.CreateRepositoryInActiveNamespace(ctx, repo))
	nsUID, err := gocql.ParseUUID(ns.UID)
	require.NoError(t, err)
	setPending := func(pending int64) {
		t.Helper()
		require.NoError(t, session.Query("UPDATE namespace_catalog_fences_by_uid SET pending=? WHERE uid=?", pending, nsUID).Exec())
	}
	setPending(1)
	t.Cleanup(func() { setPending(0) })

	newAdmission := func(name string) *datastore.Product {
		product := newProduct(ns.Name, name)
		product.NamespaceUID, product.RepositoryID = ns.UID, repo.UID
		product.ResourceVersion, product.Generation = "1", 1
		return product
	}
	retryAdmission := func(ctx context.Context, store datastore.Datastore, product *datastore.Product) error {
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			err := store.CreateProduct(ctx, product)
			if !errors.Is(err, datastore.ErrConflict) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	canceled := newAdmission("canceled")
	require.ErrorIs(t, storeB.CreateProduct(ctx, canceled), datastore.ErrConflict)
	canceledCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	canceledErr := retryAdmission(canceledCtx, storeB, canceled)
	require.ErrorIs(t, canceledErr, context.DeadlineExceeded)
	_, err = storeA.GetProductByName(ctx, ns.Name, "canceled")
	require.ErrorIs(t, err, datastore.ErrNotFound)

	const writers = 8
	type admissionResult struct {
		index int
		err   error
	}
	results := make(chan admissionResult, writers)
	blocked := make(chan error, writers)
	released := make(chan struct{})
	products := make([]*datastore.Product, writers)
	writerCtx, stopWriters := context.WithTimeout(ctx, 30*time.Second)
	var workers sync.WaitGroup
	defer func() {
		stopWriters()
		workers.Wait()
	}()
	for i := range writers {
		products[i] = newAdmission(fmt.Sprintf("product-%d", i))
		workers.Go(func() {
			writer := storeA
			if i%2 == 0 {
				writer = storeB
			}
			blocked <- writer.CreateProduct(writerCtx, products[i])
			select {
			case <-writerCtx.Done():
				results <- admissionResult{i, writerCtx.Err()}
			case <-released:
				results <- admissionResult{i, writer.CreateProduct(writerCtx, products[i])}
			}
		})
	}
	for range writers {
		require.ErrorIs(t, <-blocked, datastore.ErrConflict)
	}
	select {
	case err := <-results:
		t.Fatalf("admission returned before reservation release: %v", err)
	case <-time.After(120 * time.Millisecond):
	}
	setPending(0)
	close(released)
	admissions := make([]error, writers)
	successes := 0
	for range writers {
		result := <-results
		admissions[result.index] = result.err
		require.True(t, result.err == nil || errors.Is(result.err, datastore.ErrConflict), "%v", result.err)
		if result.err == nil {
			successes++
			got, err := storeA.GetProduct(ctx, products[result.index].UID)
			require.NoError(t, err, "an acknowledged admission must already be readable")
			require.Equal(t, products[result.index].Name, got.Name)
		}
	}
	require.Positive(t, successes, "releasing the fence must admit a real concurrent writer")
	authoritative := make([]bool, writers)
	for index, product := range products {
		var uid gocql.UUID
		err := session.Query(
			"SELECT uid FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
			nsUID, productNamespaceShardForTest(product.UID), product.CreationTimestamp, mustProductUUID(t, product.UID),
		).Scan(&uid)
		if errors.Is(err, gocql.ErrNotFound) {
			continue
		}
		require.NoError(t, err)
		authoritative[index] = true
	}
	// Contended admissions can leave an intent. Recovery must preserve
	// acknowledged writes without inventing another create attempt.
	recoverer := storeA.(productMutationIntentRecoverer)
	for range 8 {
		_, err := recoverer.RecoverProductMutationIntents(ctx, 64)
		require.NoError(t, err)
	}
	var expectedUIDs []string
	for index, product := range products {
		got, err := storeA.GetProduct(ctx, product.UID)
		if !authoritative[index] {
			require.ErrorIs(t, err, datastore.ErrNotFound, "recovery must not invent uncommitted create authority")
			require.ErrorIs(t, admissions[index], datastore.ErrConflict, "only a rejected admission may remain absent")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, product.Name, got.Name)
		expectedUIDs = append(expectedUIDs, product.UID)
	}
	ensureCertifiedProductCoverage(t, storeA, storeB)
	page, err := storeB.ListProducts(ctx, ns.Name, datastore.PageParams{First: writers + 1, NamespaceUID: ns.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, len(expectedUIDs))
	var actualUIDs []string
	for _, product := range page.Items {
		actualUIDs = append(actualUIDs, product.UID)
	}
	require.ElementsMatch(t, expectedUIDs, actualUIDs)
}

func TestScylla_RepositoryCompletionRestoresAllLookups(t *testing.T) {
	storeA, storeB := newTestStores(t)
	ctx := context.Background()
	for _, stage := range []struct {
		name  string
		step  string
		after bool
	}{
		{"partial-cleanup", "complete-repository-projections", true},
		{"before-authoritative-delete", "complete-repository-authoritative", false},
		{"lost-authoritative-response", "complete-repository-authoritative", true},
	} {
		t.Run(stage.name, func(t *testing.T) {
			ns := &datastore.Namespace{UID: newID(), Name: "completion-" + newID()[:8], CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
			require.NoError(t, storeA.CreateNamespace(ctx, ns))
			repo := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "catalog", CreationTimestamp: ns.CreationTimestamp}
			require.NoError(t, storeA.CreateRepositoryInActiveNamespace(ctx, repo))
			require.NoError(t, storeA.CreateNamespaceMapping(ctx, &datastore.NamespaceMapping{Namespace: ns.Name, Name: repo.Name, RepositoryID: repo.UID}))
			previous := repo.ResourceVersion
			now := time.Now().UTC().Truncate(time.Millisecond)
			repo.DeletionTimestamp = &now
			repo.Finalizers = []string{datastore.RepositoryForegroundDeletionFinalizer}
			datastore.AdvanceRepositorySystemVersion(repo)
			require.NoError(t, storeA.UpdateRepository(ctx, repo, previous))
			restoreInjector := scylla.InjectRepositoryCompletionFailureForTest(storeA, stage.step, stage.after)
			t.Cleanup(restoreInjector)
			err := storeA.(datastore.RepositoryDeletionStore).CompleteRepositoryDeletion(ctx, repo.UID, repo.ResourceVersion)
			if stage.name != "lost-authoritative-response" {
				require.Error(t, err)
				current, err := storeB.GetRepository(ctx, repo.UID)
				require.NoError(t, err)
				require.Equal(t, repo.ResourceVersion, current.ResourceVersion)
				mapping, err := storeB.LookupRepository(ctx, ns.Name, repo.Name)
				require.NoError(t, err)
				require.Equal(t, repo.UID, mapping.RepositoryID)
				reverse, err := storeB.LookupNamespaceByRepoID(ctx, repo.UID)
				require.NoError(t, err)
				require.Equal(t, repo.Name, reverse.Name)
				list, err := storeB.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{First: 2})
				require.NoError(t, err)
				require.Len(t, list.Items, 1)
				require.Equal(t, repo.UID, list.Items[0].UID)
				require.NoError(t, storeB.(datastore.RepositoryDeletionStore).CompleteRepositoryDeletion(ctx, repo.UID, repo.ResourceVersion))
			} else {
				require.NoError(t, err)
			}
			_, err = storeB.GetRepository(ctx, repo.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			_, err = storeB.LookupRepository(ctx, ns.Name, repo.Name)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			_, err = storeB.LookupNamespaceByRepoID(ctx, repo.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestScylla_CatalogAdmissionRacesDeletionIntentAcrossReplicas(t *testing.T) {
	storeA, storeB := newTestStores(t)
	ctx := context.Background()
	for _, namespaceIntent := range []bool{false, true} {
		for round := 0; round < 4; round++ {
			ns := &datastore.Namespace{UID: newID(), Name: "catalog-race-" + newID()[:8], CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
			require.NoError(t, storeA.CreateNamespace(ctx, ns))
			repo := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "gitstore-system", CreationTimestamp: ns.CreationTimestamp}
			repo.RepositoryID = repo.UID
			require.NoError(t, storeA.CreateRepositoryInActiveNamespace(ctx, repo))
			product := &datastore.Product{UID: newID(), Namespace: ns.Name, Name: "product", RepositoryID: repo.UID, ResourceVersion: "1"}
			start := make(chan struct{})
			create := func() error { return storeB.CreateProduct(ctx, product) }
			remove := func() error { return storeB.DeleteProduct(ctx, product.UID) }
			if round%2 != 0 {
				file := &datastore.File{UID: product.UID, Namespace: ns.Name, Name: "file", RepositoryID: repo.UID, ResourceVersion: "1"}
				create = func() error { return storeB.CreateFile(ctx, file) }
				remove = func() error { return storeB.DeleteFile(ctx, file.UID) }
			}
			createResult, intentResult := make(chan error, 1), make(chan error, 1)
			go func() {
				<-start
				createResult <- create()
			}()
			go func() {
				<-start
				intent := json.RawMessage(`{"deletionIntent":{"uid":"intent"},"conditions":[{"type":"DeletionPending","status":"True"}]}`)
				if namespaceIntent {
					expected := ns.ResourceVersion
					ns.Status = intent
					datastore.AdvanceNamespaceSystemVersion(ns)
					intentResult <- storeA.UpdateNamespace(ctx, ns, expected)
				} else {
					expected := repo.ResourceVersion
					repo.Status = intent
					datastore.AdvanceRepositorySystemVersion(repo)
					intentResult <- storeA.UpdateRepository(ctx, repo, expected)
				}
			}()
			close(start)
			createErr, intentErr := <-createResult, <-intentResult
			require.True(t, createErr == nil || intentErr == nil, "both operations failed: create=%v intent=%v", createErr, intentErr)
			require.False(t, createErr == nil && intentErr == nil, "child admission and empty-to-intent transition cannot both commit")
			if createErr == nil {
				blocked, err := storeA.HasCatalogResources(ctx, repo.UID)
				require.NoError(t, err)
				require.True(t, blocked)
				require.NoError(t, remove())
				blocked, err = storeA.HasCatalogResources(ctx, repo.UID)
				require.NoError(t, err)
				require.False(t, blocked)
			}
			if intentErr == nil {
				require.Error(t, create())
			}
		}
	}
}

func TestScylla_DeletionIntentAndGuardedCompletionAcrossReplicas(t *testing.T) {
	storeA, storeB := newTestStores(t)
	ctx := context.Background()
	ns := &datastore.Namespace{UID: newID(), Name: "deletion-" + newID()[:8], CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	require.NoError(t, storeA.CreateNamespace(ctx, ns))
	repo := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "gitstore-system", CreationTimestamp: ns.CreationTimestamp}
	repo.RepositoryID = repo.UID
	require.NoError(t, storeB.CreateRepositoryInActiveNamespace(ctx, repo))
	require.NoError(t, storeB.CreateNamespaceMapping(ctx, &datastore.NamespaceMapping{Namespace: ns.Name, Name: repo.Name, RepositoryID: repo.UID}))
	blocked, err := datastore.NamespaceDeletionBlocked(ctx, storeA, ns)
	require.NoError(t, err)
	require.False(t, blocked)
	ns.Status = json.RawMessage(`{"deletionIntent":{"uid":"intent"},"conditions":[{"type":"DeletionPending","status":"True"}]}`)
	previous := ns.ResourceVersion
	datastore.AdvanceNamespaceSystemVersion(ns)
	require.NoError(t, storeA.UpdateNamespace(ctx, ns, previous))
	late := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "late"}
	require.ErrorIs(t, storeB.CreateRepositoryInActiveNamespace(ctx, late), datastore.ErrNamespaceNotActive)
	require.ErrorIs(t, storeB.CreateProduct(ctx, &datastore.Product{UID: newID(), Namespace: ns.Name, Name: "late", RepositoryID: repo.UID}), datastore.ErrNamespaceNotActive)
	now := time.Now().UTC().Truncate(time.Millisecond)
	previous = ns.ResourceVersion
	ns.DeletionTimestamp = &now
	datastore.AdvanceNamespaceSystemVersion(ns)
	require.NoError(t, storeA.MarkNamespaceDeletion(ctx, ns, previous))
	staleNamespaceVersion := ns.ResourceVersion
	require.ErrorIs(t, storeB.DeleteNamespaceWithResourceVersion(ctx, ns.UID, ns.ResourceVersion), datastore.ErrNamespaceNotEmpty)
	ns, err = storeA.GetNamespace(ctx, ns.UID)
	require.NoError(t, err)
	require.NotEqual(t, staleNamespaceVersion, ns.ResourceVersion, "aborted retirement fences the attempted deletion version")
	require.ErrorIs(t, storeB.DeleteNamespaceWithResourceVersion(ctx, ns.UID, staleNamespaceVersion), datastore.ErrConflict)
	repo.DeletionTimestamp = &now
	repo.Finalizers = []string{datastore.RepositoryForegroundDeletionFinalizer, "other/finalizer"}
	previous = repo.ResourceVersion
	datastore.AdvanceRepositorySystemVersion(repo)
	require.NoError(t, storeA.UpdateRepository(ctx, repo, previous))
	completion := storeB.(datastore.RepositoryDeletionStore)
	require.ErrorIs(t, completion.CompleteRepositoryDeletion(ctx, repo.UID, previous), datastore.ErrConflict)
	require.ErrorIs(t, completion.CompleteRepositoryDeletion(ctx, repo.UID, repo.ResourceVersion), datastore.ErrConflict)
	previous = repo.ResourceVersion
	repo.Finalizers = []string{datastore.RepositoryForegroundDeletionFinalizer}
	datastore.AdvanceRepositorySystemVersion(repo)
	require.NoError(t, storeA.UpdateRepository(ctx, repo, previous))
	require.NoError(t, completion.CompleteRepositoryDeletion(ctx, repo.UID, repo.ResourceVersion))
	_, err = storeA.LookupRepository(ctx, ns.Name, repo.Name)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, storeB.DeleteNamespaceWithResourceVersion(ctx, ns.UID, ns.ResourceVersion))
}

func TestScylla_ConcurrentNamespaceFinalizationDoesNotRestoreDeletedIndexes(t *testing.T) {
	storeA, storeB := newTestStores(t)
	raw := newRawSession(t)
	defer raw.Close()
	ctx := t.Context()
	for range 8 {
		now := time.Now().UTC().Truncate(time.Millisecond)
		namespace := &datastore.Namespace{
			UID: newID(), Name: "finalization-" + newID()[:8], CreationTimestamp: now,
		}
		require.NoError(t, storeA.CreateNamespace(ctx, namespace))
		expected := namespace.ResourceVersion
		namespace.DeletionTimestamp = &now
		datastore.AdvanceNamespaceSystemVersion(namespace)
		require.NoError(t, storeA.MarkNamespaceDeletion(ctx, namespace, expected))
		start, results := make(chan struct{}), make(chan error, 2)
		for _, store := range []datastore.Datastore{storeA, storeB} {
			go func() {
				<-start
				results <- store.DeleteNamespaceWithResourceVersion(ctx, namespace.UID, namespace.ResourceVersion)
			}()
		}
		close(start)
		for range 2 {
			err := <-results
			require.True(t, err == nil || errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrNotFound), "%v", err)
		}
		_, err := storeA.GetNamespace(ctx, namespace.UID)
		require.ErrorIs(t, err, datastore.ErrNotFound)
		var found gocql.UUID
		require.ErrorIs(t, raw.Query("SELECT uid FROM namespaces_by_name WHERE name=?", namespace.Name).Scan(&found), gocql.ErrNotFound)
		uid, err := gocql.ParseUUID(namespace.UID)
		require.NoError(t, err)
		require.ErrorIs(t, raw.Query(
			"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
			now.Format("2006-01"), now, uid).Scan(&found), gocql.ErrNotFound)
	}
}

func TestScylla_NamespaceRepositoryLifecycleCoordinationAcrossReplicas(t *testing.T) {
	storeA, storeB := newTestStores(t)
	ctx := context.Background()
	namespace := &datastore.Namespace{
		UID:               newID(),
		Name:              "repository-lifecycle-" + newID()[:8],
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, storeA.CreateNamespace(ctx, namespace))
	repository := &datastore.Repository{
		UID:               newID(),
		Namespace:         namespace.Name,
		Name:              "catalog",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}

	require.NoError(t, storeB.CreateRepositoryInActiveNamespace(ctx, repository))
	current, err := storeA.GetNamespace(ctx, namespace.UID)
	require.NoError(t, err)
	deletedAt := time.Now().UTC().Truncate(time.Millisecond)
	expectedResourceVersion := current.ResourceVersion
	current.DeletionTimestamp = &deletedAt
	datastore.AdvanceNamespaceSystemVersion(current)
	require.ErrorIs(t, storeA.MarkNamespaceDeletion(ctx, current, expectedResourceVersion), datastore.ErrNamespaceNotEmpty)

	require.NoError(t, storeB.DeleteRepository(ctx, repository.UID))
	current, err = storeA.GetNamespace(ctx, namespace.UID)
	require.NoError(t, err)
	expectedResourceVersion = current.ResourceVersion
	current.DeletionTimestamp = &deletedAt
	datastore.AdvanceNamespaceSystemVersion(current)
	require.NoError(t, storeA.MarkNamespaceDeletion(ctx, current, expectedResourceVersion))

	late := *repository
	late.UID = newID()
	late.Name = "late"
	require.ErrorIs(t, storeB.CreateRepositoryInActiveNamespace(ctx, &late), datastore.ErrNamespaceNotActive)
}

func TestScylla_NamespaceRepositoryLifecycleRejectsUninitializedFence(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	namespace := &datastore.Namespace{
		UID:               newID(),
		Name:              "legacy-fence-" + newID()[:8],
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	clearNamespaceRepositoryFence(t, namespace.UID)

	repository := &datastore.Repository{
		UID:               newID(),
		Namespace:         namespace.Name,
		Name:              "catalog",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.ErrorIs(t, store.CreateRepositoryInActiveNamespace(ctx, repository), datastore.ErrRepairRequired)
	_, err := store.GetRepository(ctx, repository.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound, "an invalid fence cannot admit a repository")

	current, err := store.GetNamespace(ctx, namespace.UID)
	require.NoError(t, err)
	expectedResourceVersion := current.ResourceVersion
	deletedAt := time.Now().UTC().Truncate(time.Millisecond)
	current.DeletionTimestamp = &deletedAt
	datastore.AdvanceNamespaceSystemVersion(current)
	require.ErrorIs(t, store.MarkNamespaceDeletion(ctx, current, expectedResourceVersion), datastore.ErrRepairRequired)
	current, err = store.GetNamespace(ctx, namespace.UID)
	require.NoError(t, err)
	require.Nil(t, current.DeletionTimestamp, "an invalid fence cannot start termination")
}

func clearNamespaceRepositoryFence(t *testing.T, namespaceUID string) {
	t.Helper()
	session := newRawSession(t)
	uid, err := gocql.ParseUUID(namespaceUID)
	require.NoError(t, err)
	require.NoError(t, session.Query(
		"UPDATE namespaces_by_uid SET repository_creation_epoch=null, pending_repository_creations=null WHERE uid=?",
		uid,
	).Exec())
	var epoch, pending *int64
	require.NoError(t, session.Query(
		"SELECT repository_creation_epoch,pending_repository_creations FROM namespaces_by_uid WHERE uid=?", uid,
	).Consistency(gocql.Serial).Scan(&epoch, &pending))
	require.Nil(t, epoch)
	require.Nil(t, pending)
}

func TestScylla_RepositoryDirectUIDPathReversePath_FullEnvelopeAndBodyRoundTrip(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	deletedAt := now.Add(time.Hour)
	uid := newID()
	namespace := "repository-envelope-" + newID()[:8]
	repository := &datastore.Repository{
		APIVersion:        "gitstore.dev/v1beta1",
		Kind:              "Repository",
		UID:               uid,
		ID:                uid,
		Namespace:         namespace,
		NamespaceID:       namespace,
		Name:              "canonical-" + newID()[:8],
		Generation:        9,
		ResourceVersion:   "13",
		Revision:          "main@sha1:repository",
		CreationTimestamp: now,
		CreationActor:     "alice",
		UpdateTimestamp:   now.Add(time.Minute),
		UpdateActor:       "bob",
		Labels:            map[string]string{"team": "catalog"},
		Annotations:       map[string]string{"gitstore.dev/note": "repository"},
		OwnerReferences:   json.RawMessage(`[{"apiVersion":"gitstore.dev/v1beta1","kind":"Namespace","name":"owner","uid":"00000000-0000-0000-0000-000000000001"}]`),
		Finalizers:        []string{"gitstore.dev/test"},
		DeletionTimestamp: &deletedAt,
		RepositoryID:      uid,
		SourcePath:        "repositories/canonical.md",
		GitCommitSHA:      "repository-sha",
		GitRef:            "refs/heads/main",
		Spec:              json.RawMessage(`{"defaultBranch":"main","visibility":"PRIVATE"}`),
		Body:              "# Repository\n\nRaw **Markdown** body.\n",
		Status:            json.RawMessage(`{"observedGeneration":9,"conditions":[]}`),
		DefaultBranch:     "main",
		StorageClass:      "default",
		MaxPackSizeBytes:  64 * 1024 * 1024,
		MaxFileSizeBytes:  8 * 1024 * 1024,
	}
	mapping := &datastore.NamespaceMapping{
		Namespace:    namespace,
		NamespaceID:  namespace,
		Name:         repository.Name,
		RepositoryID: uid,
		RepoID:       uid,
	}

	require.NoError(t, store.CreateRepository(ctx, repository))
	require.NoError(t, store.CreateNamespaceMapping(ctx, mapping))

	got, err := store.GetRepository(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, repository, got)
	assert.Equal(t, uid, got.UID)
	assert.Equal(t, namespace, got.Namespace)
	assert.Equal(t, uid, got.RepositoryID)
	assert.Equal(t, repository.Body, got.Body)
	assert.JSONEq(t, string(repository.OwnerReferences), string(got.OwnerReferences))

	byPath, err := store.LookupRepository(ctx, namespace, repository.Name)
	require.NoError(t, err)
	assert.Equal(t, mapping, byPath)

	reverse, err := store.LookupNamespaceByRepoID(ctx, uid)
	require.NoError(t, err)
	assert.Equal(t, mapping, reverse)
}

func TestScylla_NamespaceRepositoryQueryShapeMetadata(t *testing.T) {
	tests := []struct {
		name  string
		table interface {
			Metadata() table.Metadata
			Get(...string) (string, []string)
		}
		partKey  []string
		sortKey  []string
		whereKey string
	}{
		{"namespace UID", scylla.NamespaceByUID, []string{"uid"}, nil, "uid"},
		{"namespace name", scylla.NamespaceByName, []string{"name"}, nil, "name"},
		{"repository UID", scylla.RepositoryByUID, []string{"uid"}, nil, "uid"},
		{"repository path", scylla.NamespaceMapping, []string{"namespace"}, []string{"name"}, "namespace"},
		{"repository reverse path", scylla.NamespaceMappingByRepository, []string{"repository_id"}, nil, "repository_id"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadata := tt.table.Metadata()
			assert.Equal(t, tt.partKey, metadata.PartKey)
			assert.Equal(t, tt.sortKey, metadata.SortKey)

			statement, _ := tt.table.Get()
			lower := strings.ToLower(statement)
			assert.Contains(t, lower, "where "+tt.whereKey+"=")
			assert.NotContains(t, lower, "allow filtering")
			assert.NotContains(t, lower, " index ")
		})
	}

	store := newTestStore(t)
	require.NotNil(t, store)
	session := newRawSession(t)
	iter := session.Query(
		`SELECT index_name FROM system_schema.indexes WHERE keyspace_name = ?`,
		scyllaKeyspace,
	).Iter()
	var indexName string
	for iter.Scan(&indexName) {
		lower := strings.ToLower(indexName)
		assert.NotContains(t, lower, "repository")
		assert.NotContains(t, lower, "namespace_mapping")
	}
	require.NoError(t, iter.Close())
}

func TestScyllaProductPartitionedListingAndReplicaCAS(t *testing.T) {
	first, second, _ := newCoordinatedAlphaTestStores(t)
	namespace := "product-partitions-" + newID()
	createProductTestNamespace(t, first, namespace)
	created := time.Now().UTC().Truncate(time.Millisecond)
	want := make(map[string]bool)
	var products []*datastore.Product
	for i := range 70 {
		product := newProduct(namespace, fmt.Sprintf("product-%03d", i))
		product.CreationTimestamp = created.Add(time.Duration(i/3) * time.Millisecond)
		product.ResourceVersion = "1"
		product.Spec = json.RawMessage(`{"title":"Partitioned Product"}`)
		require.NoError(t, first.CreateProduct(t.Context(), product))
		want[product.UID] = true
		products = append(products, product)
	}
	ensureCertifiedProductCoverage(t, first, second)
	verify := func(store datastore.Datastore, backward bool) {
		t.Helper()
		seen := make(map[string]bool)
		cursor := ""
		for {
			page := datastore.PageParams{First: 11, After: cursor}
			if backward {
				page = datastore.PageParams{Last: 11, Before: cursor}
			}
			got, err := store.ListProducts(t.Context(), namespace, page)
			require.NoError(t, err)
			for _, product := range got.Items {
				require.True(t, want[product.UID])
				require.False(t, seen[product.UID])
				seen[product.UID] = true
			}
			more := got.HasNext
			if backward {
				more = got.HasPrevious
			}
			if !more {
				break
			}
			require.NotEmpty(t, got.Items)
			last := got.Items[len(got.Items)-1]
			if backward {
				last = got.Items[0]
			}
			cursor = productCursor(t, store, last)
		}
		require.Equal(t, want, seen)
	}
	verify(first, false)
	verify(second, true)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i, store := range []datastore.Datastore{first, second} {
		wg.Go(func() {
			product, err := store.GetProduct(t.Context(), products[0].UID)
			if err == nil {
				product.ResourceVersion = strconv.Itoa(i + 2)
				err = store.UpdateProduct(t.Context(), product, "1")
			}
			results <- err
		})
	}
	wg.Wait()
	close(results)
	successes, conflicts := 0, 0
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, datastore.ErrConflict):
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 1, conflicts)
	for _, product := range products {
		require.NoError(t, second.DeleteProduct(t.Context(), product.UID))
	}
	ensureCertifiedProductCoverage(t, first, second)
	page, err := first.ListProducts(t.Context(), namespace, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Empty(t, page.Items)
}

func TestScyllaProductPartitionRepairUsesAuthoritativeKey(t *testing.T) {
	ctx := t.Context()
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_product_repair"
	cfg = coordinatedRepairConfig(cfg)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	namespace := &datastore.Namespace{
		UID: newID(), Name: "repair-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product")
	product.ResourceVersion = "1"
	require.NoError(t, store.CreateProduct(ctx, product))
	raw, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	uid := uuid.MustParse(product.UID)
	listing := cfg.Keyspace + ".products_by_namespace_shard"
	var shard int8
	require.NoError(t, raw.Query("SELECT shard FROM "+listing+" LIMIT 1").Scan(&shard))
	require.NoError(t, raw.Query("DELETE FROM "+listing+" WHERE namespace=? AND shard=? AND creation_timestamp=? AND uid=?",
		product.Namespace, shard, product.CreationTimestamp, uid).Exec())
	require.NoError(t, raw.Query("INSERT INTO "+listing+" (namespace,shard,creation_timestamp,uid) VALUES (?,?,?,?)",
		product.Namespace, shard, product.CreationTimestamp.Add(time.Hour), uid).Exec())
	var originalUIDFence string
	require.NoError(t, raw.Query("SELECT product_uid_fence FROM "+cfg.Keyspace+".products_by_uid WHERE uid=?", uid).Scan(&originalUIDFence))
	require.NoError(t, raw.Query("DELETE FROM "+cfg.Keyspace+".products_by_uid WHERE uid=?", uid).Exec())
	require.NoError(t, raw.Query("INSERT INTO "+cfg.Keyspace+".category_products_by_product (namespace,product_uid,category_uid,shard,resource_version) VALUES (?,?,?,?,?)",
		product.Namespace, uid, newID(), shard, "1").Exec())
	repair, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	t.Cleanup(repair.Close)
	plan, err := repair.Audit(ctx)
	require.NoError(t, err)
	require.Len(t, plan.Actions, 1)
	for _, action := range plan.Actions {
		require.Equal(t, product.CreationTimestamp, action.ResourceCreationTimestamp)
		switch action.Type {
		case scylla.RepairDelete:
			require.Equal(t, "category_products_by_product", action.Before.Table)
		default:
			t.Fatalf("unexpected action: %+v", action)
		}
	}
	require.Len(t, plan.Findings, 4)
	result, err := repair.Apply(ctx, plan)
	require.ErrorIs(t, err, scylla.ErrProjectionRepairBlocked)
	require.Zero(t, result.AppliedActions)
	require.Len(t, result.BlockedFindings, 3)
	require.Len(t, result.BlockedActions, 1)
	for _, finding := range result.BlockedFindings {
		require.Contains(t, []string{"products_by_namespace_shard", "products_by_uid"}, finding.Table)
		require.False(t, finding.Repairable)
	}
	var persistedUID uuid.UUID
	err = raw.Query("SELECT uid FROM "+listing+" WHERE namespace=? AND shard=? AND creation_timestamp=? AND uid=?",
		product.Namespace, shard, product.CreationTimestamp.Add(time.Hour), uid).Scan(&persistedUID)
	require.NoError(t, err)
	require.Equal(t, uid, persistedUID)
	require.NoError(t, raw.Query("DELETE FROM "+listing+" WHERE namespace=? AND shard=? AND creation_timestamp=? AND uid=?",
		product.Namespace, shard, product.CreationTimestamp.Add(time.Hour), uid).Exec())
	require.NoError(t, raw.Query("INSERT INTO "+listing+" (namespace,shard,creation_timestamp,uid) VALUES (?,?,?,?)",
		product.Namespace, shard, product.CreationTimestamp, uid).Exec())
	require.NoError(t, raw.Query("INSERT INTO "+cfg.Keyspace+".products_by_uid (uid,namespace,creation_timestamp,product_uid_fence) VALUES (?,?,?,?)",
		uid, product.Namespace, product.CreationTimestamp, originalUIDFence).Exec())
	plan, err = repair.Audit(ctx)
	require.NoError(t, err)
	require.Len(t, plan.Actions, 1)
	for _, action := range plan.Actions {
		require.Equal(t, product.CreationTimestamp, action.ResourceCreationTimestamp)
	}
	result, err = repair.Apply(ctx, plan)
	require.NoError(t, err)
	require.Equal(t, 1, result.AppliedActions)
	reopened, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	ensureCertifiedProductCoverage(t, reopened)
	page, err := reopened.ListProducts(ctx, product.Namespace, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)
	got, err := reopened.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, product.ResourceVersion, got.ResourceVersion)
	plan, err = repair.Audit(ctx)
	require.NoError(t, err)
	require.Empty(t, plan.Findings)
}

type categoryProductTestGuard struct {
	product      *datastore.Product
	uid          gocql.UUID
	namespaceUID gocql.UUID
	categoryUID  string
	lifetime     string
	shard        int8
}

func categoryProductGuardForTest(t *testing.T, raw *gocql.Session, product *datastore.Product, categoryUID string) categoryProductTestGuard {
	t.Helper()
	guard := categoryProductTestGuard{
		product: product, uid: mustProductUUID(t, product.UID),
		namespaceUID: mustProductUUID(t, product.NamespaceUID), categoryUID: categoryUID,
	}
	require.NoError(t, raw.Query("SELECT scope_token FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''",
		guard.namespaceUID, guard.uid).Scan(&guard.lifetime))
	require.NotEmpty(t, guard.lifetime)
	require.NoError(t, raw.Query("SELECT shard FROM category_product_material_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=?",
		guard.namespaceUID, guard.uid, guard.lifetime, categoryUID).Scan(&guard.shard))
	return guard
}

func (g categoryProductTestGuard) forward(raw *gocql.Session, statement string, args ...any) *gocql.Query {
	args = append(args, g.product.Namespace, g.categoryUID, g.shard, g.product.CreationTimestamp, g.uid, g.lifetime)
	return raw.Query(statement+" WHERE namespace=? AND category_uid=? AND shard=? AND creation_timestamp=? AND product_uid=? AND scope_token=?", args...)
}

func (g categoryProductTestGuard) reverse(raw *gocql.Session, statement string, args ...any) *gocql.Query {
	args = append(args, g.namespaceUID, g.uid, g.lifetime, g.categoryUID)
	return raw.Query(statement+" WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=?", args...)
}

func (g categoryProductTestGuard) assertRetired(t *testing.T, raw *gocql.Session) {
	t.Helper()
	var state, version string
	require.NoError(t, g.forward(raw, "SELECT state,resource_version FROM category_product_fences_by_category").Scan(&state, &version))
	require.Equal(t, "RETIRED", state)
	require.Equal(t, g.product.ResourceVersion, version)
	require.NoError(t, g.reverse(raw, "SELECT state,resource_version FROM category_product_material_by_product").Scan(&state, &version))
	require.Equal(t, "RETIRED", state)
	require.Equal(t, g.product.ResourceVersion, version)
	var lifetime string
	require.NoError(t, raw.Query("SELECT state,scope_token FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''",
		g.namespaceUID, g.uid).Scan(&state, &lifetime))
	require.Equal(t, "CLOSED", state)
	require.Equal(t, g.lifetime, lifetime)
	require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", g.uid).Scan(&state))
	require.Equal(t, "RELEASED", state)
}

func TestCategoryProductMembershipRetryRepairsInterruptedForwardWrite(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	product := newProduct("membership-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	firstIndex := first.(datastore.CategoryProductIndex)
	secondIndex := second.(datastore.CategoryProductIndex)
	product.ResourceVersion = "1"
	product.Status = json.RawMessage(`{}`)
	require.NoError(t, first.CreateProduct(ctx, product))
	product, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	categoryUID := newID()
	require.NoError(t, firstIndex.ReplaceCategoryProductMembership(ctx, product, []string{categoryUID}))
	guard := categoryProductGuardForTest(t, raw, product, categoryUID)
	require.NoError(t, guard.forward(raw, "DELETE FROM category_product_fences_by_category").Exec())
	var state, version string
	require.ErrorIs(t, guard.forward(raw, "SELECT state FROM category_product_fences_by_category").Scan(&state), gocql.ErrNotFound)

	// A second replica retries the same version after the reverse write survived.
	require.NoError(t, secondIndex.ReplaceCategoryProductMembership(ctx, product, []string{categoryUID}))
	require.NoError(t, guard.forward(raw, "SELECT state,resource_version FROM category_product_fences_by_category").Scan(&state, &version),
		"same-version retry must complete the interrupted forward write")
	require.Equal(t, "ACTIVE", state)
	require.Equal(t, product.ResourceVersion, version)

	require.NoError(t, guard.reverse(raw, "UPDATE category_product_material_by_product SET resource_version=?", "2").Exec())
	require.NoError(t, guard.reverse(raw, "SELECT resource_version FROM category_product_material_by_product").Scan(&version))
	require.Equal(t, "2", version)
	require.NoError(t, guard.forward(raw, "DELETE FROM category_product_fences_by_category").Exec())
	require.ErrorIs(t, guard.forward(raw, "SELECT state FROM category_product_fences_by_category").Scan(&state), gocql.ErrNotFound)
	require.NoError(t, firstIndex.ReplaceCategoryProductMembership(ctx, product, []string{categoryUID}))
	require.ErrorIs(t, guard.forward(raw, "SELECT resource_version FROM category_product_fences_by_category").Scan(&version),
		gocql.ErrNotFound, "older retries must not restore superseded membership")
	require.NoError(t, guard.reverse(raw, "SELECT state,resource_version FROM category_product_material_by_product").Scan(&state, &version))
	require.Equal(t, "ACTIVE", state)
	require.Equal(t, "2", version)
}

func TestCategoryProductDeletionCleansBothDirectionsAndFencesStaleRetry(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	product := newProduct("membership-deletion-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	product.ResourceVersion = "1"
	product.Status = json.RawMessage(`{}`)
	categoryUID := newID()
	index := first.(datastore.CategoryProductIndex)
	require.NoError(t, first.CreateProduct(ctx, product))
	product, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.NoError(t, index.ReplaceCategoryProductMembership(ctx, product, []string{categoryUID}))
	guard := categoryProductGuardForTest(t, raw, product, categoryUID)
	require.NoError(t, second.DeleteProductWithResourceVersion(ctx, product.UID, product.ResourceVersion))
	guard.assertRetired(t, raw)
	var generation int64
	var state string
	require.NoError(t, raw.Query("SELECT generation,state FROM product_uid_claims_by_uid WHERE uid=?",
		mustProductUUID(t, product.UID)).Scan(&generation, &state))
	require.Positive(t, generation)
	require.Equal(t, "RELEASED", state)
	results := make(chan error, 8)
	var retries sync.WaitGroup
	for range 8 {
		retries.Go(func() {
			results <- index.ReplaceCategoryProductMembership(ctx, product, []string{categoryUID})
		})
	}
	retries.Wait()
	for range 8 {
		require.NoError(t, <-results)
	}
	guard.assertRetired(t, raw)
	var afterGeneration int64
	require.NoError(t, raw.Query("SELECT generation,state FROM product_uid_claims_by_uid WHERE uid=?",
		mustProductUUID(t, product.UID)).Scan(&afterGeneration, &state))
	require.Equal(t, generation, afterGeneration)
	require.Equal(t, "RELEASED", state)
	wrongBirth := *product
	wrongBirth.CreationTimestamp = product.CreationTimestamp.Add(time.Millisecond)
	require.ErrorIs(t, index.ReplaceCategoryProductMembership(ctx, &wrongBirth, []string{categoryUID}), datastore.ErrConflict)
	guard.assertRetired(t, raw)
}

func TestCategoryProductMembershipMissingLiveAuthorityFailsClosed(t *testing.T) {
	first, _, raw := newCoordinatedAlphaTestStores(t)
	product := newProduct("membership-missing-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(t.Context(), product))
	product, err := first.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	namespaceUID := mustProductUUID(t, product.NamespaceUID)
	uid := mustProductUUID(t, product.UID)
	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, raw.Query(
		"DELETE FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, shard, product.CreationTimestamp, uid,
	).Exec())
	var found gocql.UUID
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, shard, product.CreationTimestamp, uid,
	).Scan(&found), gocql.ErrNotFound)
	require.ErrorIs(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(
		t.Context(), product, []string{newID()},
	), datastore.ErrProjectionNotReady)
}

func TestCategoryProductRetiredClaimIgnoresStaleLegacyMembership(t *testing.T) {
	first, _, raw := newCoordinatedAlphaTestStores(t)
	for _, material := range []string{"both", "reverse", "forward"} {
		t.Run(material, func(t *testing.T) {
			namespace := "membership-retired-" + material + "-" + newID()
			createProductTestNamespace(t, first, namespace)
			product := newProduct(namespace, material)
			uid := mustProductUUID(t, product.UID)
			categoryUID := newID()
			index := first.(datastore.CategoryProductIndex)
			require.NoError(t, first.CreateProduct(t.Context(), product))
			product, err := first.GetProduct(t.Context(), product.UID)
			require.NoError(t, err)
			require.NoError(t, index.ReplaceCategoryProductMembership(t.Context(), product, []string{categoryUID}))
			guard := categoryProductGuardForTest(t, raw, product, categoryUID)
			require.NoError(t, first.DeleteProduct(t.Context(), product.UID))
			guard.assertRetired(t, raw)
			if material != "forward" {
				require.NoError(t, raw.Query(
					"INSERT INTO category_products_by_product (namespace,product_uid,category_uid,shard,resource_version) VALUES (?,?,?,?,?)",
					namespace, uid, categoryUID, guard.shard, product.ResourceVersion,
				).Exec())
			}
			if material != "reverse" {
				require.NoError(t, raw.Query(
					"INSERT INTO category_products_by_category (namespace,category_uid,shard,creation_timestamp,product_uid,resource_version) VALUES (?,?,?,?,?,?)",
					namespace, categoryUID, guard.shard, product.CreationTimestamp, uid, product.ResourceVersion,
				).Exec())
			}
			require.NoError(t, index.ReplaceCategoryProductMembership(t.Context(), product, []string{categoryUID}))
			require.NoError(t, index.ReplaceCategoryProductMembership(t.Context(), product, nil))
			guard.assertRetired(t, raw)
			_, err = first.GetProduct(t.Context(), product.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			var version string
			if material != "forward" {
				require.NoError(t, raw.Query(
					"SELECT resource_version FROM category_products_by_product WHERE namespace=? AND product_uid=? AND category_uid=?",
					namespace, uid, categoryUID,
				).Scan(&version))
				require.Equal(t, product.ResourceVersion, version)
			}
			if material != "reverse" {
				require.NoError(t, raw.Query(
					"SELECT resource_version FROM category_products_by_category WHERE namespace=? AND category_uid=? AND shard=? AND creation_timestamp=? AND product_uid=?",
					namespace, categoryUID, guard.shard, product.CreationTimestamp, uid,
				).Scan(&version))
				require.Equal(t, product.ResourceVersion, version)
			}
		})
	}
}

func TestCategoryProductDeletionDoesNotReleaseClaimsBeforeMembershipCleanup(t *testing.T) {
	first, _, raw := newCoordinatedAlphaTestStores(t)
	product := newProduct("membership-ahead-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	uid := mustProductUUID(t, product.UID)
	categoryUID := newID()
	require.NoError(t, first.CreateProduct(t.Context(), product))
	product, err := first.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(t.Context(), product, []string{categoryUID}))
	guard := categoryProductGuardForTest(t, raw, product, categoryUID)
	require.NoError(t, guard.forward(raw, "UPDATE category_product_fences_by_category SET resource_version=?", "2").Exec())
	var state, version string
	require.NoError(t, guard.forward(raw, "SELECT state,resource_version FROM category_product_fences_by_category").Scan(&state, &version))
	require.Equal(t, "ACTIVE", state)
	require.Equal(t, "2", version)
	require.ErrorIs(t, first.DeleteProduct(t.Context(), product.UID), datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&state))
	require.NotEqual(t, "RELEASED", state)
	require.NoError(t, raw.Query("SELECT state FROM product_name_claims_by_key WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		guard.namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Scan(&state))
	require.NotEqual(t, "RELEASED", state)
	require.NoError(t, guard.reverse(raw, "SELECT state,resource_version FROM category_product_material_by_product").Scan(&state, &version))
	require.Equal(t, "ACTIVE", state)
	require.Equal(t, product.ResourceVersion, version)
	require.NoError(t, guard.forward(raw, "SELECT state,resource_version FROM category_product_fences_by_category").Scan(&state, &version))
	require.Equal(t, "ACTIVE", state)
	require.Equal(t, "2", version)
}

func TestCategoryProductZeroMembershipDeletionSurvivesRestart(t *testing.T) {
	first, raw, reopen := restartableCoordinatedAlphaTestStores(t)
	namespace := &datastore.Namespace{UID: newID(), Name: "zero-membership-" + newID()}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	product := newProduct(namespace.Name, "product")
	require.NoError(t, first.CreateProduct(t.Context(), product))
	product, err := first.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.NoError(t, first.DeleteProduct(t.Context(), product.UID))
	uid := mustProductUUID(t, product.UID)
	var authorityUID gocql.UUID
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp, uid,
	).Scan(&authorityUID), gocql.ErrNotFound)
	require.NoError(t, first.Close())
	restarted := reopen()
	_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(t.Context(), 64)
	require.NoError(t, err)
	var state, operation string
	require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&state))
	require.Equal(t, "RELEASED", state)
	var lifetime string
	require.NoError(t, raw.Query("SELECT state,scope_token FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''",
		mustProductUUID(t, product.NamespaceUID), uid).Scan(&state, &lifetime))
	require.Equal(t, "CLOSED", state)
	require.NotEmpty(t, lifetime)
	require.NoError(t, restarted.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(t.Context(), product, nil))
	var afterState, afterLifetime string
	require.NoError(t, raw.Query("SELECT state,scope_token FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''",
		mustProductUUID(t, product.NamespaceUID), uid).Scan(&afterState, &afterLifetime))
	require.Equal(t, "CLOSED", afterState)
	require.Equal(t, lifetime, afterLifetime)
	require.ErrorIs(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''",
		productNamespaceShardForTest(product.UID)).Scan(&operation), gocql.ErrNotFound)
	_, err = restarted.GetProduct(t.Context(), product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestScylla_CatalogMutationsDoNotWriteNamespaceCDC(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_catalog_cdc"
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	first, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	second, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "catalog-cdc-" + newID()}
	require.NoError(t, first.CreateNamespace(t.Context(), ns))
	repo := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "catalog"}
	require.NoError(t, first.CreateRepositoryInActiveNamespace(t.Context(), repo))
	raw, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	count := func() int64 {
		t.Helper()
		var rows int64
		require.NoError(t, raw.Query("SELECT count(*) FROM "+cfg.Keyspace+".namespaces_by_uid_scylla_cdc_log").Scan(&rows))
		return rows
	}
	before := count()
	require.Positive(t, before, "the watched Namespace must actually produce CDC")
	var tableName string
	err = raw.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
		cfg.Keyspace, "namespace_catalog_fences_by_uid_scylla_cdc_log").Scan(&tableName)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	product := newProduct(ns.Name, "product")
	product.RepositoryID = repo.UID
	require.NoError(t, first.CreateProduct(ctx, product))
	file := &datastore.File{UID: newID(), Namespace: ns.Name, Name: "file", RepositoryID: repo.UID,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	require.NoError(t, second.CreateFile(ctx, file))
	product.Annotations = map[string]string{"changed": "true"}
	expected := product.ResourceVersion
	datastore.AdvanceProductSystemVersion(product)
	require.NoError(t, second.UpdateProduct(ctx, product, expected))
	file.Annotations = map[string]string{"changed": "true"}
	expected = file.ResourceVersion
	file.ResourceVersion = "2"
	require.NoError(t, first.UpdateFile(ctx, file, expected))
	require.NoError(t, second.DeleteProduct(ctx, product.UID))
	require.NoError(t, first.DeleteFile(ctx, file.UID))
	require.Equal(t, before, count(), "child create/update/delete must not append full Namespace images")
	t.Logf("Namespace CDC rows before/after catalog lifecycle: %d/%d", before, count())
}

func TestScylla_CatalogFenceRepairSurvivesReopenAndRejectsStaleOwners(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_catalog_repair"
	cfg = coordinatedRepairConfig(cfg)
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	first, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	ns := &datastore.Namespace{UID: newID(), Name: "catalog-repair-" + newID(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	ctx := t.Context()
	require.NoError(t, first.CreateNamespace(ctx, ns))
	err = scylla.WithNamespaceCatalogFenceForTest(ctx, first, ns.Name, func(context.Context) error {
		return datastore.NewRepairRequiredError(datastore.MutationStep{Operation: "test"}, errors.New("ambiguous mutation"), nil)
	})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.NoError(t, first.Close())
	reopened, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	short, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	err = scylla.WithNamespaceCatalogFenceForTest(short, reopened, ns.Name, func(context.Context) error {
		t.Error("reopening must not clear a retained reservation")
		return nil
	})
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	repair, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	t.Cleanup(repair.Close)
	plan, err := repair.Audit(ctx)
	require.NoError(t, err)
	require.Len(t, plan.NamespaceRepositoryFences, 1)
	fence := plan.NamespaceRepositoryFences[0]
	require.True(t, fence.Catalog)
	result, err := repair.Apply(ctx, plan)
	require.NoError(t, err, "quiescent repair must clear the exact audited reservation")
	require.Equal(t, 1, result.CompletedRepositoryFences)
	require.NoError(t, scylla.WithNamespaceCatalogFenceForTest(ctx, reopened, ns.Name, func(context.Context) error {
		require.NoError(t, scylla.ReleaseNamespaceCatalogForTest(ctx, reopened, ns.UID, fence.RepositoryCreationEpoch),
			"a delayed release may confirm its obsolete epoch but must not decrement a newer holder")
		// Deliberately violate the maintenance prerequisite to prove the CAS guard.
		_, err := repair.Apply(ctx, plan)
		require.ErrorIs(t, err, datastore.ErrConflict, "a stale repair plan must not clear a newer holder")
		raw, err := openRootSession(scyllaAddr)
		require.NoError(t, err)
		defer raw.Close()
		var epoch, pending int64
		require.NoError(t, raw.Query("SELECT epoch,pending FROM "+cfg.Keyspace+".namespace_catalog_fences_by_uid WHERE uid=?", ns.UID).Scan(&epoch, &pending))
		require.Greater(t, epoch, fence.RepositoryCreationEpoch)
		require.EqualValues(t, 1, pending)
		return nil
	}))
	require.NoError(t, reopened.DeleteNamespace(ctx, ns.UID))
	raw, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	defer raw.Close()
	require.NoError(t, raw.Query("UPDATE "+cfg.Keyspace+".namespace_catalog_fences_by_uid SET pending=? WHERE uid=?", int64(1), ns.UID).Exec())
	plan, err = repair.Audit(ctx)
	require.NoError(t, err, "a held fence must remain auditable when the Namespace is absent")
	require.Len(t, plan.NamespaceRepositoryFences, 1)
	_, err = repair.Apply(ctx, plan)
	require.NoError(t, err)
}
