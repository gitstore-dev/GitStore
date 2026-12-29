// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package app

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestConfiguredServiceAccountDeletionAndReplacementScylla(t *testing.T) {
	addr := os.Getenv("GITSTORE_TEST_SCYLLA_ADDR")
	if addr == "" {
		addr = "127.0.0.1:9042"
	}
	host, portText, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	translator := gocql.AddressTranslatorFunc(func(_ net.IP, _ int) (net.IP, int) {
		return net.ParseIP(host), port
	})
	cluster := gocql.NewCluster(host)
	cluster.Port, cluster.DisableShardAwarePort, cluster.IgnorePeerAddr = port, true, true
	cluster.AddressTranslator = translator
	session, err := cluster.CreateSession()
	require.NoError(t, err)
	defer session.Close()
	keyspace := "gitstore_auth_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	require.NoError(t, session.Query(fmt.Sprintf(
		"CREATE KEYSPACE %s WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}", keyspace,
	)).Exec())
	defer func() { require.NoError(t, session.Query("DROP KEYSPACE "+keyspace).Exec()) }()
	cfg := config.ScyllaConfig{
		Hosts: []string{addr}, Keyspace: keyspace, DisableShardAwarePort: true,
		IgnorePeerAddr: true, AddressTranslator: translator,
	}
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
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
