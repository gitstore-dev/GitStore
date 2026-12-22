// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newProductRecoveryNativeFixture(t *testing.T) (datastore.Datastore, *gocql.Session, string, *datastore.Product) {
	t.Helper()
	addr := os.Getenv("GITSTORE_TEST_SCYLLA_ADDR")
	if addr == "" {
		t.Skip("GITSTORE_TEST_SCYLLA_ADDR must point to a test-owned Scylla fixture")
	}
	host, portText, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	ip := net.ParseIP(host)
	require.NotNil(t, ip)
	translator := gocql.AddressTranslatorFunc(func(net.IP, int) (net.IP, int) { return ip, port })
	cluster := gocql.NewCluster(host)
	cluster.Port, cluster.Consistency = port, gocql.Quorum
	cluster.DisableShardAwarePort, cluster.IgnorePeerAddr, cluster.AddressTranslator = true, true, translator
	cluster.ConnectTimeout, cluster.Timeout = 5*time.Second, 45*time.Second
	raw, err := cluster.CreateSession()
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	keyspace := "product_worker_" + uuid.NewString()[:8]
	t.Logf("owned Scylla keyspace: %s", keyspace)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, raw.Query(fmt.Sprintf(
		"CREATE KEYSPACE %s WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'} AND durable_writes = true", keyspace,
	)).WithContext(ctx).Exec())
	require.NoError(t, raw.AwaitSchemaAgreement(ctx))
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Minute)
		defer stop()
		var cleanupErr error
		for range 3 {
			cleanupErr = raw.Query("DROP KEYSPACE IF EXISTS " + keyspace).WithContext(cleanup).Exec()
			if cleanupErr == nil {
				cleanupErr = raw.AwaitSchemaAgreement(cleanup)
			}
			if cleanupErr == nil {
				return
			}
		}
		t.Errorf("drop owned keyspace %s: %v", keyspace, cleanupErr)
	})
	store, err := scylla.New(config.ScyllaConfig{
		AutoMigrate: true, Hosts: []string{addr}, Keyspace: keyspace,
		DisableShardAwarePort: true, IgnorePeerAddr: true, AddressTranslator: translator,
	}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "worker-" + uuid.NewString()}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "worker-product",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		ResourceVersion: "1", Generation: 1, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	_, err = store.GetProduct(t.Context(), product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	recoverer := store.(productMutationIntentRecoverer)
	dirty := store.(productMutationDirtyAdvancer)
	readiness := &productMutationRecoveryReadiness{check: dirty.CheckProductMutationDirtyRecovery}
	worker, stopWorker := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runProductMutationRecovery(worker, recoverer, readiness, zap.NewNop())
	}()
	t.Cleanup(func() {
		stopWorker()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("Product recovery worker did not stop")
		}
	})
	require.Eventually(t, func() bool {
		check, cancelCheck := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancelCheck()
		_, err := store.GetProduct(check, product.UID)
		return errors.Is(err, datastore.ErrNotFound)
	}, 5*time.Minute, time.Second)
	require.NoError(t, store.CreateProduct(t.Context(), product))
	require.Eventually(t, func() bool {
		check, cancelCheck := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancelCheck()
		got, err := store.GetProduct(check, product.UID)
		return err == nil && got.UID == product.UID
	}, 5*time.Minute, time.Second)
	return store, raw, keyspace, product
}

func TestProductRecoveryNativeAutomaticStartup(t *testing.T) {
	store, _, _, product := newProductRecoveryNativeFixture(t)
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		page, err := store.ListProducts(check, product.Namespace, datastore.PageParams{First: 10})
		return err == nil && len(page.Items) == 1 && page.Items[0].UID == product.UID
	}, 5*time.Minute, time.Second)
}

func TestProductRecoveryNativeDetectsClaimDrift(t *testing.T) {
	store, raw, keyspace, product := newProductRecoveryNativeFixture(t)
	dirty := store.(productMutationDirtyAdvancer)

	require.NoError(t, raw.Query("DELETE FROM "+keyspace+".product_uid_claims_by_uid WHERE uid=?", gocql.UUID(uuid.MustParse(product.UID))).Exec())
	require.Eventually(t, func() bool {
		check, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		return errors.Is(dirty.CheckProductMutationDirtyRecovery(check), datastore.ErrProjectionNotReady)
	}, 5*time.Minute, time.Second)
	_, err := store.ListProducts(t.Context(), product.Namespace, datastore.PageParams{First: 10})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}
