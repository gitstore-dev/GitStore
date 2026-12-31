// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package app

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestServiceAccountProjectionMaintenanceNativeWorker(t *testing.T) {
	addr := os.Getenv("GITSTORE_TEST_SCYLLA_ADDR")
	if addr == "" {
		t.Skip("GITSTORE_TEST_SCYLLA_ADDR must point to a test-owned Scylla fixture")
	}
	cluster := testutil.ScyllaFixtureCluster(addr)
	cluster.Consistency = gocql.Quorum
	cluster.ConnectTimeout = 5 * time.Second
	cluster.Timeout = 5 * time.Second
	raw, err := cluster.CreateSession()
	require.NoError(t, err)
	t.Cleanup(raw.Close)
	translations, err := testutil.ScyllaFixtureTranslations(raw, addr)
	require.NoError(t, err)

	keyspace := "sa_worker_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	require.NoError(t, raw.Query(fmt.Sprintf(
		"CREATE KEYSPACE %s WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'} AND durable_writes = true", keyspace,
	)).WithContext(ctx).Exec())
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		require.NoError(t, raw.Query("DROP KEYSPACE "+keyspace).WithContext(cleanupCtx).Exec())
		require.NoError(t, raw.AwaitSchemaAgreement(cleanupCtx))
	})
	require.NoError(t, raw.AwaitSchemaAgreement(ctx))

	started := time.Now()
	store, err := scylla.New(config.ScyllaConfig{
		AutoMigrate: true, Hosts: []string{addr}, Keyspace: keyspace,
		DisableShardAwarePort: true, AddressTranslations: translations,
	}, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Logf("native worker fixture: keyspace=%s migrations_and_store_open=%s", keyspace, time.Since(started))
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "worker-" + uuid.NewString(), Generation: 1,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateServiceAccount(t.Context(), account))
	uid, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	bucket := account.CreationTimestamp.Format("2006-01")
	listingQuery := "SELECT name FROM " + keyspace + ".service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?"
	var listing string
	require.NoError(t, raw.Query(listingQuery, bucket, account.CreationTimestamp, uid).Scan(&listing))
	require.Equal(t, account.Name, listing)
	require.NoError(t, raw.Query("DELETE FROM "+keyspace+".service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		bucket, account.CreationTimestamp, uid).Exec())
	require.ErrorIs(t, raw.Query(listingQuery, bucket, account.CreationTimestamp, uid).Scan(&listing), gocql.ErrNotFound)

	capable, ok := store.(datastore.ServiceAccountProjectionMaintenanceCapable)
	require.True(t, ok)
	workerCtx, workerCancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	core, observed := observer.New(zap.InfoLevel)
	go func() {
		defer close(done)
		runServiceAccountProjectionMaintenance(workerCtx, capable.ServiceAccountProjectionMaintenanceStore(), zap.New(core))
	}()
	t.Cleanup(func() {
		workerCancel()
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Error("native maintenance worker did not stop")
		}
	})
	require.Eventually(t, func() bool {
		return observed.FilterMessage("ServiceAccount projection maintenance sweep complete; repeating discovery from the first page").Len() > 0
	}, 15*time.Second, 50*time.Millisecond, "native worker did not complete its sweep")
	entry := observed.FilterMessage("ServiceAccount projection maintenance sweep complete; repeating discovery from the first page").All()[0]
	require.EqualValues(t, 1, entry.ContextMap()["scanned"])
	require.EqualValues(t, 1, entry.ContextMap()["repaired"])
	require.Equal(t, true, entry.ContextMap()["progress_saved"])
	require.NoError(t, raw.Query(listingQuery, bucket, account.CreationTimestamp, uid).Scan(&listing))
	require.Equal(t, account.Name, listing)

	workerCancel()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("native maintenance worker ignored cancellation")
	}
}
