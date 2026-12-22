// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestProductAlphaStartupAutomaticallyMigratesPopulatedCompatiblePrefix(t *testing.T) {
	requireAuthorizedMigrationScylla(t)
	keyspace := "gs_alpha_preflight_" + uuid.NewString()[:8]
	t.Logf("test-owned keyspace=%s", keyspace)
	provisionKeyspace(scyllaAddr, keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, keyspace)
	raw := newRawSessionForKeyspace(t, keyspace)
	prefix := fstest.MapFS{}
	for _, name := range []string{"001_infra.cql", "002_namespace.cql"} {
		data, err := fs.ReadFile(migrations.Files, name)
		require.NoError(t, err)
		prefix[name] = &fstest.MapFile{Data: data}
	}
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), raw, keyspace, uuid.NewString(), zap.NewNop(), prefix))
	uid := uuid.New()
	require.NoError(t, raw.Query("INSERT INTO namespaces_by_uid (uid,name) VALUES (?,?)", uid, "preserved").Exec())
	before := snapshotMigrationPreflightState(t, raw, keyspace)
	require.Len(t, before.ledger, 2)
	cfg := testScyllaConfigForKeyspace(keyspace)
	cfg.AutoMigrate = true
	store, err := scylla.New(cfg, zap.NewNop())
	if store != nil {
		require.NoError(t, store.Close())
	}
	require.NoError(t, err)
	after := snapshotMigrationPreflightState(t, raw, keyspace)
	require.Greater(t, len(after.ledger), len(before.ledger), "automatic startup should apply the pending compatible migrations")
	require.NotEqual(t, before, after, "startup should extend the schema and migration ledger")
	var name string
	require.NoError(t, raw.Query("SELECT name FROM namespaces_by_uid WHERE uid=?", uid).Scan(&name))
	require.Equal(t, "preserved", name, "existing application rows must remain unchanged")
}

func TestProductAlphaStartupPreflightAllowsUninitializedFreshAndRestart(t *testing.T) {
	requireAuthorizedMigrationScylla(t)
	keyspace := "gs_alpha_fresh_" + uuid.NewString()[:8]
	t.Logf("test-owned keyspace=%s", keyspace)
	provisionKeyspace(scyllaAddr, keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, keyspace)
	raw := newRawSessionForKeyspace(t, keyspace)
	var tables int
	require.NoError(t, raw.Query("SELECT count(*) FROM system_schema.tables WHERE keyspace_name=?", keyspace).Scan(&tables))
	require.Zero(t, tables)
	cfg := testScyllaConfigForKeyspace(keyspace)
	cfg.AutoMigrate = true
	first, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, first.Close())
	require.NoError(t, scylla.ValidateSchema(t.Context(), raw))
	uid := uuid.New()
	require.NoError(t, raw.Query("INSERT INTO namespaces_by_uid (uid,name) VALUES (?,?)", uid, "activated").Exec())
	second, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err, "matching marker must allow restart with active data")
	require.NoError(t, second.Close())
}

func TestProductAlphaStartupPreflightAllowsConcurrentPreparedActivation(t *testing.T) {
	requireAuthorizedMigrationScylla(t)
	keyspace := "gs_alpha_concurrent_" + uuid.NewString()[:8]
	t.Logf("test-owned keyspace=%s", keyspace)
	provisionKeyspace(scyllaAddr, keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, keyspace)
	cfg := testScyllaConfigForKeyspace(keyspace)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	cfg.AutoMigrate = false
	results := make(chan error, 2)
	for range 2 {
		go func() {
			store, err := scylla.New(cfg, zap.NewNop())
			if err == nil {
				err = store.Close()
			}
			results <- err
		}()
	}
	for range 2 {
		require.NoError(t, <-results, "concurrent first activation must allow both replicas")
	}
}
