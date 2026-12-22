// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type migrationPreflightSnapshot struct {
	tables  []string
	columns []string
	ledger  []string
}

func requireAuthorizedMigrationScylla(t *testing.T) {
	t.Helper()
	if scyllaAddr != "127.0.0.1:19079" {
		t.Skipf("migration preflight tests require the owned fixture at 127.0.0.1:19079 (got %q)", scyllaAddr)
	}
}

func snapshotMigrationPreflightState(t *testing.T, session *gocql.Session, keyspace string) migrationPreflightSnapshot {
	t.Helper()
	var result migrationPreflightSnapshot

	tables := session.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=?",
		keyspace).WithContext(t.Context()).Iter()
	var table string
	for tables.Scan(&table) {
		result.tables = append(result.tables, table)
	}
	require.NoError(t, tables.Close())
	slices.Sort(result.tables)

	columns := session.Query(`SELECT table_name, column_name, type, kind
		FROM system_schema.columns WHERE keyspace_name=?`, keyspace).WithContext(t.Context()).Iter()
	var tableName, columnName, columnType, kind string
	for columns.Scan(&tableName, &columnName, &columnType, &kind) {
		result.columns = append(result.columns, fmt.Sprintf("%s.%s:%s:%s", tableName, columnName, columnType, kind))
	}
	require.NoError(t, columns.Close())
	slices.Sort(result.columns)

	var migrationName, checksum string
	var done int
	var endTime time.Time
	ledger := session.Query("SELECT name, checksum, done, end_time FROM gocqlx_migrate").
		WithContext(t.Context()).Iter()
	for ledger.Scan(&migrationName, &checksum, &done, &endTime) {
		result.ledger = append(result.ledger, fmt.Sprintf("%s:%s:%d:%s", migrationName, checksum, done, endTime.UTC().Format(time.RFC3339Nano)))
	}
	require.NoError(t, ledger.Close())
	slices.Sort(result.ledger)
	return result
}

func previousMigrationBundle(t *testing.T) fstest.MapFS {
	t.Helper()
	names := []string{
		"001_infra.cql",
		"002_namespace.cql",
		"003_repository.cql",
		"004_category_taxonomy.cql",
		"005_product.cql",
		"006_product_variant.cql",
		"007_collection.cql",
		"008_file.cql",
		"009_service_account.cql",
		"010_category_ancestor_index.cql",
		"011_category_product_index.cql",
		"012_repository_resource_membership.cql",
		"013_service_account_cdc.cql",
		"014_rbac.cql",
		"015_translation.cql",
		"016_admission_report.cql",
	}
	files := make(fstest.MapFS, len(names))
	for i, name := range names {
		files[name] = &fstest.MapFile{Data: []byte(fmt.Sprintf(
			"CREATE TABLE previous_schema_%02d (id text PRIMARY KEY);", i+1,
		))}
	}
	return files
}

func TestMigrationStartupPreflightRefusesLegacy014016HistoryWithoutWrites(t *testing.T) {
	requireAuthorizedMigrationScylla(t)
	keyspace := "gitstore_preflight_" + uuid.NewString()[:8]
	t.Logf("test-owned keyspace=%s", keyspace)
	provisionKeyspace(scyllaAddr, keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, keyspace)
	session := newRawSessionForKeyspace(t, keyspace)

	previous := previousMigrationBundle(t)
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), previous))
	legacyChecksums := map[string]string{
		"014_rbac.cql":             "2b864392c09236ed0bb1d76a1d363395",
		"015_translation.cql":      "7b8ac601ae6556060081610a5993e732",
		"016_admission_report.cql": "582fd4bfeb22965dba985916b1ebc85f",
	}
	for name, checksum := range legacyChecksums {
		require.NoError(t, session.Query("UPDATE gocqlx_migrate SET checksum=? WHERE name=?", checksum, name).
			WithContext(t.Context()).Exec())
	}
	before := snapshotMigrationPreflightState(t, session, keyspace)
	for name, checksum := range legacyChecksums {
		require.True(t, slices.ContainsFunc(before.ledger, func(entry string) bool {
			return strings.HasPrefix(entry, name+":"+checksum+":")
		}))
	}

	err := scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop())
	require.ErrorContains(t, err, "migration preflight failed before schema writes")
	require.ErrorContains(t, err, "fresh compatible keyspace")
	require.ErrorContains(t, err, "select a fresh compatible keyspace")
	require.Equal(t, before, snapshotMigrationPreflightState(t, session, keyspace),
		"the prior applied history must be refused without changing checksums, ledger, or schema inventory")
}

func TestMigrationStartupPreflightAllowsFreshExplicitKeyspace(t *testing.T) {
	requireAuthorizedMigrationScylla(t)
	keyspace := "gitstore_preflight_fresh_" + uuid.NewString()[:8]
	t.Logf("test-owned keyspace=%s", keyspace)
	provisionKeyspace(scyllaAddr, keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, keyspace)

	cfg := testScyllaConfigForKeyspace(keyspace)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	session := newRawSessionForKeyspace(t, keyspace)
	var table string
	require.NoError(t, session.Query(`SELECT table_name FROM system_schema.tables
		WHERE keyspace_name=? AND table_name=?`, keyspace, "products_by_key").
		WithContext(t.Context()).Scan(&table))
	require.Equal(t, "products_by_key", table)
	require.NoError(t, scylla.ValidateSchema(t.Context(), session))
}
