// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package app

import (
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestConfiguredServiceAccountDeletionAndReplacementScylla(t *testing.T) {
	addr := os.Getenv("GITSTORE_TEST_SCYLLA_ADDR")
	if addr == "" {
		addr = "127.0.0.1:9042"
	}
	session, err := testutil.ScyllaFixtureCluster(addr).CreateSession()
	require.NoError(t, err)
	defer session.Close()
	translations, err := testutil.ScyllaFixtureTranslations(session, addr)
	require.NoError(t, err)
	unavailable, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	unavailableAddr := unavailable.Addr().String()
	require.NoError(t, unavailable.Close())

	keyspace := "gitstore_auth_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, session.Query(fmt.Sprintf(
		"CREATE KEYSPACE %s WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}", keyspace,
	)).Exec())
	defer func() { require.NoError(t, session.Query("DROP KEYSPACE "+keyspace).Exec()) }()
	cfg := config.ScyllaConfig{
		Hosts: []string{addr, unavailableAddr}, Keyspace: keyspace, DisableShardAwarePort: true,
		AddressTranslations: translations,
	}
	// This fixture exercises cold ServiceAccount writes, not catalog admission.
	// Install the production schema without creating unrelated Paxos tables.
	cluster := testutil.ScyllaFixtureCluster(addr)
	cluster.Keyspace = keyspace
	migrationSession, err := cluster.CreateSession()
	require.NoError(t, err)
	defer migrationSession.Close()
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), migrationSession, keyspace, uuid.NewString(), zap.NewNop(), migrations.Files))
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	exerciseConfiguredServiceAccountDeletionAndReplacement(t, store, func() datastore.Datastore {
		require.NoError(t, store.Close())
		store, err = scylla.New(cfg, zap.NewNop())
		require.NoError(t, err)
		return store
	})
}
