// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

// migration_test.go shares the TestMain / scyllaAddr from backend_test.go.

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newRawSession(t *testing.T) *gocql.Session {
	return newRawSessionForKeyspace(t, scyllaKeyspace)
}

func newRawSessionForKeyspace(t *testing.T, keyspace string) *gocql.Session {
	t.Helper()
	host, portStr, err := net.SplitHostPort(scyllaAddr)
	if err != nil {
		host = scyllaAddr
		portStr = "9042"
	}
	port, _ := strconv.Atoi(portStr)
	cluster := gocql.NewCluster(host)
	if port > 0 {
		cluster.Port = port
	}
	cluster.Keyspace = keyspace
	cluster.Consistency = gocql.Quorum
	// Fault writes follow LWTs; use the server clock rather than the test host's.
	cluster.DefaultTimestamp = false
	cluster.DisableShardAwarePort = true
	cluster.IgnorePeerAddr = true
	cluster.AddressTranslator = contactPointTranslator(host, port)
	session, sessErr := cluster.CreateSession()
	require.NoError(t, sessErr)
	t.Cleanup(session.Close)
	return session
}

func TestRunMigrations_AppliesSchema(t *testing.T) {
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	session := newRawSessionForKeyspace(t, keyspace)
	log := zap.NewNop()

	err := scylla.RunMigrations(context.Background(), session, keyspace, uuid.New().String(), log)
	require.NoError(t, err)

	// Verify keyspace exists.
	var ksName string
	err = session.Query(`SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?`, keyspace).Scan(&ksName)
	require.NoError(t, err)
	assert.Equal(t, keyspace, ksName)

	// Verify representative lookup tables exist.
	expectedTables := []string{
		"products_by_key",
		"products_by_identity",
		"products_by_namespace_shard",
		"namespace_catalog_fences_by_uid",
		"products_by_uid",
		"category_taxonomies_by_uid",
		"namespaces_by_uid",
		"repositories_by_uid",
		"repositories_by_namespace",
		"repositories_by_bucket",
		"namespace_mappings_by_repository",
		"service_account_assertion_replays",
		"service_accounts_by_cluster_bucket",
		"category_ancestor_index",
		"category_ancestor_index_recovery_by_id",
		"category_taxonomy_name_claims_by_key",
		"category_taxonomy_uid_claims_by_uid",
		"category_taxonomy_locator_recovery_by_id",
		"translations_by_key",
		"repair_checkpoints_by_family",
		"translations_by_name",
		"translations_by_uid",
		"translations_by_namespace",
		"translation_bindings_by_uid",
		"translation_dependents_by_target_name",
		"translation_dependents_by_target_uid",
		"translation_index_heads_by_shard",
		"translation_index_reservations_by_token",
		"translation_maintenance_by_bucket",
		"translation_target_fences_by_name",
	}
	iter := session.Query(
		`SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?`,
		keyspace,
	).Iter()
	foundTables := make(map[string]struct{}, len(expectedTables))
	var tableName string
	for iter.Scan(&tableName) {
		foundTables[tableName] = struct{}{}
	}
	require.NoError(t, iter.Close())

	for _, expectedTable := range expectedTables {
		assert.Contains(t, foundTables, expectedTable, "expected table %s to exist", expectedTable)
	}
}

func TestRunMigrations_RepairCheckpointContract(t *testing.T) {
	session := newRawSession(t)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), zap.NewNop()))

	for _, tc := range []struct {
		column, columnType, kind string
	}{
		{"family", "text", "partition_key"},
		{"version", "bigint", "regular"},
		{"fence", "bigint", "regular"},
		{"lease_holder", "text", "regular"},
		{"lease_expires", "timestamp", "regular"},
		{"checkpoint", "blob", "regular"},
		{"updated_at", "timestamp", "regular"},
	} {
		t.Run(tc.column, func(t *testing.T) {
			var columnType, kind string
			require.NoError(t, session.Query(
				`SELECT type, kind FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ? AND column_name = ?`,
				scyllaKeyspace, "repair_checkpoints_by_family", tc.column,
			).Scan(&columnType, &kind))
			assert.Equal(t, tc.columnType, columnType)
			assert.Equal(t, tc.kind, kind)
		})
	}

	var defaultTTL int
	require.NoError(t, session.Query(
		`SELECT default_time_to_live FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ?`,
		scyllaKeyspace, "repair_checkpoints_by_family",
	).Scan(&defaultTTL))
	assert.Zero(t, defaultTTL, "authoritative progress and leases must not expire")
}

func TestRunMigrations_TranslationStorageContract(t *testing.T) {
	session := newRawSession(t)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), zap.NewNop()))

	for _, tc := range []struct {
		table, column, columnType, kind string
	}{
		{"translations_by_key", "namespace_uid", "uuid", "partition_key"},
		{"translations_by_key", "creation_timestamp", "timestamp", "partition_key"},
		{"translations_by_key", "uid", "uuid", "partition_key"},
		{"translations_by_key", "source_blob_oid", "text", "regular"},
		{"translations_by_key", "source_digest", "text", "regular"},
		{"translations_by_key", "raw_source", "blob", "regular"},
		{"translations_by_key", "reference_epoch", "text", "regular"},
		{"translations_by_key", "maintenance_intent", "text", "regular"},
		{"translations_by_namespace", "segment", "bigint", "partition_key"},
		{"translation_dependents_by_target_name", "segment", "bigint", "partition_key"},
		{"translation_dependents_by_target_uid", "segment", "bigint", "partition_key"},
		{"translation_index_reservations_by_token", "reservation_token", "uuid", "partition_key"},
		{"translation_index_reservations_by_token", "creation_timestamp", "timestamp", "regular"},
		{"translation_index_reservations_by_token", "expected_head_version", "text", "regular"},
		{"translation_index_reservations_by_token", "allocation_version", "text", "regular"},
		{"translation_index_reservations_by_token", "reserved_bytes", "bigint", "regular"},
		{"translation_index_heads_by_shard", "pending_token", "uuid", "regular"},
		{"translations_by_key", "coordination_version", "text", "regular"},
		{"translations_by_key", "phase", "text", "regular"},
		{"translations_by_key", "binding_snapshot", "text", "regular"},
		{"translations_by_uid", "expected_name_token", "uuid", "regular"},
		{"translations_by_namespace", "retired", "boolean", "regular"},
		{"translation_dependents_by_target_name", "retired", "boolean", "regular"},
		{"translation_dependents_by_target_name", "creation_timestamp", "timestamp", "regular"},
		{"translation_dependents_by_target_uid", "retired", "boolean", "regular"},
		{"translation_dependents_by_target_uid", "creation_timestamp", "timestamp", "regular"},
		{"translation_target_fences_by_name", "fence_token", "text", "regular"},
	} {
		t.Run(tc.table+"/"+tc.column, func(t *testing.T) {
			var columnType, kind string
			require.NoError(t, session.Query(
				`SELECT type, kind FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ? AND column_name = ?`,
				scyllaKeyspace, tc.table, tc.column,
			).Scan(&columnType, &kind))
			assert.Equal(t, tc.columnType, columnType)
			assert.Equal(t, tc.kind, kind)
		})
	}
}

func TestRunMigrations_RepositoryResourceContractColumns(t *testing.T) {
	session := newRawSession(t)
	log := zap.NewNop()

	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), log))

	expectedColumns := map[string]string{
		"api_version":         "text",
		"kind":                "text",
		"namespace":           "text",
		"uid":                 "uuid",
		"name":                "text",
		"creation_timestamp":  "timestamp",
		"creation_actor":      "text",
		"generation":          "bigint",
		"resource_version":    "text",
		"revision":            "text",
		"labels":              "map<text, text>",
		"annotations":         "map<text, text>",
		"owner_references":    "text",
		"finalizers":          "list<text>",
		"deletion_timestamp":  "timestamp",
		"repository_id":       "uuid",
		"source_path":         "text",
		"git_commit_sha":      "text",
		"git_ref":             "text",
		"spec":                "text",
		"body":                "text",
		"status":              "text",
		"update_timestamp":    "timestamp",
		"update_actor":        "text",
		"max_pack_size_bytes": "bigint",
		"max_file_size_bytes": "bigint",
	}

	for column, expectedType := range expectedColumns {
		t.Run(column, func(t *testing.T) {
			var columnName, columnType string
			err := session.Query(
				`SELECT column_name, type FROM system_schema.columns
				 WHERE keyspace_name = ? AND table_name = 'repositories_by_uid' AND column_name = ?`,
				scyllaKeyspace, column,
			).Scan(&columnName, &columnType)
			require.NoError(t, err, "expected repositories_by_uid.%s to exist", column)
			assert.Equal(t, column, columnName)
			assert.Equal(t, expectedType, columnType)
		})
	}
}

func TestRunMigrations_NamespaceRepositoryFenceColumns(t *testing.T) {
	session := newRawSession(t)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), zap.NewNop()))

	for _, column := range []string{"repository_creation_epoch", "pending_repository_creations"} {
		var columnName, columnType string
		err := session.Query(
			`SELECT column_name, type FROM system_schema.columns
			 WHERE keyspace_name = ? AND table_name = 'namespaces_by_uid' AND column_name = ?`,
			scyllaKeyspace,
			column,
		).Scan(&columnName, &columnType)
		require.NoError(t, err)
		assert.Equal(t, column, columnName)
		assert.Equal(t, "bigint", columnType)
	}
}

func TestRunMigrations_CanonicalEnvelopeColumnsMatch(t *testing.T) {
	session := newRawSession(t)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), zap.NewNop()))

	tables := []string{
		"products_by_key",
		"translations_by_key",
		"product_variants_by_key",
		"collections_by_namespace",
		"category_taxonomies_by_namespace",
		"repositories_by_uid",
	}
	columns := []string{
		"api_version", "kind", "namespace", "uid", "name", "generation",
		"resource_version", "revision", "creation_timestamp", "creation_actor",
		"update_timestamp", "update_actor", "labels", "annotations",
		"owner_references", "finalizers", "deletion_timestamp", "repository_id",
		"source_path", "git_commit_sha", "git_ref", "spec", "body", "status",
	}
	for _, tableName := range tables {
		for _, column := range columns {
			t.Run(tableName+"/"+column, func(t *testing.T) {
				var got string
				err := session.Query(
					`SELECT column_name FROM system_schema.columns
					 WHERE keyspace_name = ? AND table_name = ? AND column_name = ?`,
					scyllaKeyspace, tableName, column,
				).Scan(&got)
				require.NoError(t, err)
				assert.Equal(t, column, got)
			})
		}
	}
}

// TestRunMigrations_ServiceAccountSchemaMatchesEnvelopeConventions asserts
// service_accounts_* use canonical envelope column names/types
// (creation_timestamp/update_timestamp/deletion_timestamp,
// creation_actor/update_actor, generation bigint, resource_version text, and
// uid typed uuid rather than text).
func TestRunMigrations_ServiceAccountSchemaMatchesEnvelopeConventions(t *testing.T) {
	session := newRawSession(t)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), zap.NewNop()))

	wantColumnTypes := map[string]string{
		"creation_timestamp": "timestamp",
		"update_timestamp":   "timestamp",
		"deletion_timestamp": "timestamp",
		"creation_actor":     "text",
		"update_actor":       "text",
		"generation":         "bigint",
		"resource_version":   "text",
		"uid":                "uuid",
	}

	iter := session.Query(
		`SELECT column_name, type FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ?`,
		scyllaKeyspace, "service_accounts_by_cluster_name",
	).Iter()
	var columnName, columnType string
	seen := map[string]string{}
	for iter.Scan(&columnName, &columnType) {
		seen[columnName] = columnType
	}
	require.NoError(t, iter.Close())

	for column, wantType := range wantColumnTypes {
		gotType, ok := seen[column]
		require.Truef(t, ok, "expected column %q on service_accounts_by_cluster_name", column)
		assert.Equalf(t, wantType, gotType, "column %q type mismatch", column)
	}
}

func TestRunMigrations_DoesNotMaterializeProductLabelSelectors(t *testing.T) {
	session := newRawSession(t)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), zap.NewNop()))

	iter := session.Query(
		`SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?`,
		scyllaKeyspace,
	).Iter()
	var tableName string
	for iter.Scan(&tableName) {
		assert.NotContains(t, tableName, "product_label")
		assert.NotContains(t, tableName, "product_selector")
	}
	require.NoError(t, iter.Close())

	iter = session.Query(
		`SELECT index_name FROM system_schema.indexes WHERE keyspace_name = ?`,
		scyllaKeyspace,
	).Iter()
	var indexName string
	for iter.Scan(&indexName) {
		assert.NotContains(t, indexName, "product_label")
		assert.NotContains(t, indexName, "product_selector")
	}
	require.NoError(t, iter.Close())
}

func TestRunMigrations_UsesTenDayGCGrace(t *testing.T) {
	session := newRawSession(t)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, scyllaKeyspace, uuid.New().String(), zap.NewNop()))

	iter := session.Query(
		`SELECT table_name, gc_grace_seconds FROM system_schema.tables WHERE keyspace_name = ?`,
		scyllaKeyspace,
	).Iter()
	var tableName string
	var gcGraceSeconds int
	for iter.Scan(&tableName, &gcGraceSeconds) {
		if strings.HasSuffix(tableName, "$paxos") || strings.HasPrefix(tableName, "schema_migrations") {
			continue
		}
		if strings.HasSuffix(tableName, "_scylla_cdc_log") {
			assert.Equalf(t, 0, gcGraceSeconds, "Scylla-managed CDC log %s", tableName)
			continue
		}
		assert.Equalf(t, 864000, gcGraceSeconds, "table %s", tableName)
	}
	require.NoError(t, iter.Close())
}

func TestRunMigrations_Idempotent(t *testing.T) {
	session := newRawSession(t)
	log := zap.NewNop()
	ctx := context.Background()

	// Running migrations twice must not return an error.
	require.NoError(t, scylla.RunMigrations(ctx, session, scyllaKeyspace, uuid.New().String(), log))
	require.NoError(t, scylla.RunMigrations(ctx, session, scyllaKeyspace, uuid.New().String(), log))
}

func TestRebaselineRejectsIncompatibleHistoryAndPreservesData(t *testing.T) {
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	session := newRawSessionForKeyspace(t, keyspace)
	legacy := fstest.MapFS{
		"001_infra.cql": &fstest.MapFile{Data: []byte("CREATE TABLE retained_authority (id text PRIMARY KEY, value text);")},
	}
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), legacy))
	require.NoError(t, session.Query("INSERT INTO retained_authority (id,value) VALUES (?,?)", "key", "retained").Exec())
	var beforeChecksum, afterChecksum string
	var beforeDone, afterDone int
	var beforeWrite, afterWrite int64
	require.NoError(t, session.Query("SELECT checksum,done,writetime(done) FROM gocqlx_migrate WHERE name=?",
		"001_infra.cql").Scan(&beforeChecksum, &beforeDone, &beforeWrite))

	require.ErrorContains(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()), "checksum")
	require.ErrorContains(t, scylla.ValidateSchema(t.Context(), session), "incompatible schema")
	require.NoError(t, session.Query("SELECT checksum,done,writetime(done) FROM gocqlx_migrate WHERE name=?",
		"001_infra.cql").Scan(&afterChecksum, &afterDone, &afterWrite))
	require.Equal(t, beforeChecksum, afterChecksum)
	require.Equal(t, beforeDone, afterDone)
	require.Equal(t, beforeWrite, afterWrite)
	var value string
	require.NoError(t, session.Query("SELECT value FROM retained_authority WHERE id=?", "key").Scan(&value))
	require.Equal(t, "retained", value)
}

func TestRebaselineRejectsUntrackedTables(t *testing.T) {
	for _, emptyLedger := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty-ledger-%t", emptyLedger), func(t *testing.T) {
			keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
			provisionKeyspace(scyllaAddr, keyspace)
			t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
			session := newRawSessionForKeyspace(t, keyspace)
			require.NoError(t, session.Query("CREATE TABLE retained_authority (id text PRIMARY KEY, value text)").Exec())
			require.NoError(t, session.Query("INSERT INTO retained_authority (id,value) VALUES (?,?)", "key", "retained").Exec())
			if emptyLedger {
				require.NoError(t, session.Query("CREATE TABLE gocqlx_migrate (name text PRIMARY KEY)").Exec())
			}
			require.NoError(t, session.AwaitSchemaAgreement(t.Context()))
			require.ErrorContains(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()),
				"without recorded migration history")
			var value string
			require.NoError(t, session.Query("SELECT value FROM retained_authority WHERE id=?", "key").Scan(&value))
			require.Equal(t, "retained", value)
		})
	}
}

func TestSchemaValidationDoesNotWriteOrIgnorePartialMigrations(t *testing.T) {
	session := newRawSession(t)
	cfg := testScyllaConfig(t)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	cfg.AutoMigrate = false
	readWrites := func() map[string]int64 {
		result := make(map[string]int64)
		iter := session.Query("SELECT name, writetime(done) FROM gocqlx_migrate").Iter()
		var name string
		var written int64
		for iter.Scan(&name, &written) {
			result[name] = written
		}
		require.NoError(t, iter.Close())
		return result
	}
	before := readWrites()
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.Equal(t, before, readWrites(), "disabled auto-migration must not rewrite the ledger")

	const name = "009_service_account.cql"
	var done int
	require.NoError(t, session.Query("SELECT done FROM gocqlx_migrate WHERE name=?", name).Scan(&done))
	require.NoError(t, session.Query("UPDATE gocqlx_migrate SET done=? WHERE name=?", done-1, name).Exec())
	t.Cleanup(func() {
		assert.NoError(t, session.Query("UPDATE gocqlx_migrate SET done=? WHERE name=?", done, name).Exec())
	})
	store, err = scylla.New(cfg, zap.NewNop())
	require.ErrorContains(t, err, "incompatible schema")
	require.Nil(t, store)
}

func TestServiceAccountBaselinePreservesDataAndMigrationHistory(t *testing.T) {
	root, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(root.Close)
	keyspace := "gitstore_scylla_test_cdc_" + strings.ReplaceAll(uuid.New().String(), "-", "")
	require.NoError(t, root.Query("CREATE KEYSPACE "+keyspace+
		" WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}").Exec())
	t.Cleanup(func() {
		assert.NoError(t, root.Query("DROP KEYSPACE "+keyspace).Exec())
	})
	session := newRawSessionForKeyspace(t, keyspace)
	baseline := migrationSetThrough(t, "009_service_account.cql")
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))

	type ledgerEntry struct {
		checksum string
		done     int
		written  int64
	}

	readHistory := func() map[string]ledgerEntry {
		history := make(map[string]ledgerEntry)
		iter := session.Query("SELECT name, checksum, done, writetime(done) FROM gocqlx_migrate").Iter()
		var name string
		var entry ledgerEntry
		for iter.Scan(&name, &entry.checksum, &entry.done, &entry.written) {
			history[name] = entry
		}
		require.NoError(t, iter.Close())
		return history
	}
	before := readHistory()
	require.Len(t, before, embeddedMigrationCount(t))
	uid := gocql.TimeUUID()
	require.NoError(t, session.Query(`INSERT INTO service_accounts_by_cluster_name
		(name, uid, generation, resource_version, enrollment_complete, public_keys)
		VALUES (?, ?, ?, ?, ?, ?)`, "existing-ci-bot", uid, int64(1), "1", true, "[]").Exec())
	require.NoError(t, scylla.ValidateSchema(t.Context(), session))
	require.Equal(t, before, readHistory(), "read-only validation must not change the ledger")

	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	after := readHistory()
	require.Len(t, after, embeddedMigrationCount(t))
	for name, entry := range before {
		require.Equal(t, entry, after[name], "upgrade must preserve the applied ledger for %s", name)
	}
	require.Contains(t, after, "009_service_account.cql")
	require.Contains(t, after, "010_rbac.cql")
	var retained gocql.UUID
	require.NoError(t, session.Query("SELECT uid FROM service_accounts_by_cluster_name WHERE name=?", "existing-ci-bot").Scan(&retained))
	require.Equal(t, uid, retained, "enabling CDC must not replace existing identities")
	var logTable string
	require.NoError(t, session.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
		keyspace, "service_accounts_by_cluster_name_scylla_cdc_log").Scan(&logTable))

	cfg := testScyllaConfig(t)
	cfg.Keyspace, cfg.AutoMigrate = keyspace, false
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	require.NoError(t, store.Close())
	require.Equal(t, after, readHistory(), "read-only startup must not rewrite migration history")
	require.ErrorContains(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), baseline),
		"database is ahead")
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	require.Equal(t, after, readHistory(), "rerunning the forward bundle must preserve applied history")
}

func TestMigrationResumesUnrecordedAddColumn(t *testing.T) {
	root, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(root.Close)
	keyspace := "gitstore_scylla_test_translation_upgrade_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Logf("isolated upgrade keyspace: %s", keyspace)
	require.NoError(t, root.Query("CREATE KEYSPACE "+keyspace+
		" WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}").Exec())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		assert.NoError(t, root.Query("DROP KEYSPACE "+keyspace).WithContext(ctx).SetRequestTimeout(30*time.Second).Exec())
	})
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))

	readHistory := func() map[string]struct {
		Checksum string
		Done     int
		Written  int64
	} {
		history := make(map[string]struct {
			Checksum string
			Done     int
			Written  int64
		})
		iter := session.Query("SELECT name, checksum, done, writetime(done) FROM gocqlx_migrate").Iter()
		var name string
		var entry struct {
			Checksum string
			Done     int
			Written  int64
		}
		for iter.Scan(&name, &entry.Checksum, &entry.Done, &entry.Written) {
			history[name] = entry
		}
		require.NoError(t, iter.Close())
		return history
	}
	before := readHistory()
	uid, created := gocql.TimeUUID(), time.Now().UTC().Truncate(time.Millisecond)
	const namespace, body, revision = "upgrade-fixture", "retained product body\n", "original-git-revision"
	require.NoError(t, session.Query(`INSERT INTO products_by_key
		(namespace, creation_timestamp, uid, name, generation, resource_version, revision, body)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, namespace, created, uid, "retained-product", int64(3), "7", revision, body).Exec())

	// Resume tests append a synthetic migration after the latest embedded one.
	const name = "015_test_add_column.cql"
	const statement = "ALTER TABLE products_by_key ADD rebaseline_test_retained boolean"
	content := []byte(statement + ";")
	bundle := migrationSetThrough(t, "014_serviceaccount_enrollment_token.cql")
	bundle[name] = &fstest.MapFile{Data: content, Mode: 0o444}
	require.NoError(t, session.Query(statement).Exec())
	require.NoError(t, session.AwaitSchemaAgreement(t.Context()))
	// The DDL committed, but the runner died before recording that statement.
	require.NoError(t, session.Query(`INSERT INTO gocqlx_migrate (name, checksum, done, start_time)
		VALUES (?, ?, ?, ?)`, name, fmt.Sprintf("%x", md5.Sum(content)), 0, created).Exec())
	require.ErrorContains(t, scylla.ValidateSchema(t.Context(), session), "incompatible schema")
	partial := readHistory()
	changed := migrationSetThrough(t, "014_serviceaccount_enrollment_token.cql")
	changed[name] = &fstest.MapFile{Data: append(append([]byte(nil), content...), []byte("\n-- changed;\n")...), Mode: 0o444}
	require.ErrorContains(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), changed), "checksum")
	require.Equal(t, partial, readHistory(), "changed migration bytes cannot authorize progress recovery")
	incompatible := migrationSetThrough(t, "014_serviceaccount_enrollment_token.cql")
	incompatible[name] = &fstest.MapFile{Data: []byte(strings.Replace(string(content),
		"ADD rebaseline_test_retained boolean", "ADD rebaseline_test_retained text", 1)), Mode: 0o444}
	require.NoError(t, session.Query("UPDATE gocqlx_migrate SET checksum=? WHERE name=?",
		fmt.Sprintf("%x", md5.Sum(incompatible[name].Data)), name).Exec())
	beforeIncompatible := readHistory()
	require.ErrorContains(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), incompatible),
		"incompatible existing column")
	require.Equal(t, beforeIncompatible, readHistory(), "a matching checksum cannot authorize the wrong column type")
	require.NoError(t, session.Query("UPDATE gocqlx_migrate SET checksum=? WHERE name=?",
		fmt.Sprintf("%x", md5.Sum(content)), name).Exec())
	inconsistent := migrationSetThrough(t, "014_serviceaccount_enrollment_token.cql")
	inconsistent[name] = bundle[name]
	inconsistent["010_z_incompatible.cql"] = inconsistent["010_rbac.cql"]
	delete(inconsistent, "010_rbac.cql")
	require.ErrorContains(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), inconsistent),
		"inconsistent migrations")
	require.Equal(t, partial, readHistory(), "inconsistent history cannot authorize any progress recovery")
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), bundle))
	require.ErrorContains(t, scylla.ValidateSchema(t.Context(), session), "incompatible schema")
	after := readHistory()
	for name, entry := range before {
		require.Equal(t, entry, after[name], "resume must not rewrite completed migration %s", name)
	}
	var retainedUID gocql.UUID
	var retainedBody, retainedRevision, retainedVersion string
	var retainedGeneration int64
	require.NoError(t, session.Query(`SELECT uid, body, revision, resource_version, generation FROM products_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, created, uid).
		Scan(&retainedUID, &retainedBody, &retainedRevision, &retainedVersion, &retainedGeneration))
	require.Equal(t, uid, retainedUID)
	require.Equal(t, body, retainedBody)
	require.Equal(t, revision, retainedRevision)
	require.Equal(t, "7", retainedVersion)
	require.Equal(t, int64(3), retainedGeneration)
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), bundle))
	require.Equal(t, after, readHistory(), "a completed resume must be idempotent")
}

func TestMigrationResumesPartialFileWithRecordedEndTime(t *testing.T) {
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	const name = "015_test_partial.cql"
	const statement = "ALTER TABLE products_by_key ADD rebaseline_test_partial boolean"
	content := []byte("-- First recorded statement;\n" + statement + ";")
	bundle := migrationSetThrough(t, "014_serviceaccount_enrollment_token.cql")
	bundle[name] = &fstest.MapFile{Data: content, Mode: 0o444}
	require.NoError(t, session.Query(statement).Exec())
	require.NoError(t, session.AwaitSchemaAgreement(t.Context()))
	recorded := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, session.Query(`INSERT INTO gocqlx_migrate (name,checksum,done,start_time,end_time)
		VALUES (?,?,?,?,?)`, name, fmt.Sprintf("%x", md5.Sum(content)), 1, recorded, recorded).Exec())

	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), bundle))
	var done int
	var completed time.Time
	require.NoError(t, session.Query("SELECT done,end_time FROM gocqlx_migrate WHERE name=?", name).Scan(&done, &completed))
	require.Equal(t, 2, done)
	require.False(t, completed.IsZero())
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop(), bundle))
}

func TestRBACMigrationRetainsLegacyAuditPayloadAndLedger(t *testing.T) {
	root, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(root.Close)
	keyspace := "gitstore_scylla_test_audit_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, root.Query("CREATE KEYSPACE "+keyspace+
		" WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}").Exec())
	t.Cleanup(func() {
		assert.NoError(t, root.Query("DROP KEYSPACE "+keyspace).SetRequestTimeout(30*time.Second).Exec())
	})
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	readLedger := func() map[string]string {
		result := map[string]string{}
		iter := session.Query("SELECT name,checksum,writetime(done) FROM gocqlx_migrate").Iter()
		var name, checksum string
		var written int64
		for iter.Scan(&name, &checksum, &written) {
			result[name] = fmt.Sprintf("%s/%d", checksum, written)
		}
		require.NoError(t, iter.Close())
		return result
	}
	before := readLedger()
	require.Len(t, before, embeddedMigrationCount(t))
	tier, uid := uuid.NewString(), uuid.NewString()
	created := time.Unix(1_700_000_000, 0).UTC()
	resource := &rbac.Resource{APIVersion: rbac.APIVersion, Kind: rbac.Role, NamespaceUID: tier,
		Metadata: rbac.Metadata{Name: "legacy", Namespace: "contract", UID: uid,
			Generation: 1, ResourceVersion: "1", CreationTimestamp: &created},
		Spec: json.RawMessage(`{"rules":[]}`)}
	payload, err := json.Marshal(resource)
	require.NoError(t, err)
	require.NoError(t, session.Query(`INSERT INTO rbac_resources_by_scope
		(tier,entry,uid,payload,revision) VALUES (?,?,?,?,?)`, tier, "Role/legacy", uid, payload, int64(1)).Exec())
	require.NoError(t, session.Query(`INSERT INTO rbac_resources_by_scope
		(tier,entry,revision,role_count,binding_count,payload_bytes,projection) VALUES (?,?,?,?,?,?,?)`,
		tier, "", int64(1), 1, 0, int64(len(payload)), []byte(`{}`)).Exec())
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	after := readLedger()
	require.Len(t, after, embeddedMigrationCount(t))
	for name, entry := range before {
		require.Equal(t, entry, after[name], "applied migration ledger must remain untouched")
	}
	var retained []byte
	require.NoError(t, session.Query("SELECT payload FROM rbac_resources_by_scope WHERE tier=? AND entry=?",
		tier, "Role/legacy").Scan(&retained))
	require.Equal(t, payload, retained, "migration replay must not backfill or invent audit")
	cfg := testScyllaConfig(t)
	cfg.Keyspace, cfg.AutoMigrate = keyspace, false
	ds, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ds.Close()) })
	store := ds.(datastore.RBACCapable).RBACStore()
	key := rbac.ResourceKey{TierID: tier, Kind: rbac.Role, Name: "legacy"}
	current, err := store.GetRBAC(t.Context(), key)
	require.NoError(t, err)
	require.Empty(t, current.Metadata.CreationActor)
	require.Nil(t, current.Metadata.UpdateTimestamp)
	current.Status = json.RawMessage(`{"observedGeneration":1}`)
	_, err = store.ApplyRBAC(datastore.ContextWithRBACAuditActor(t.Context(), "upgrade-controller"), rbac.TierWrite{
		TierID: tier, ExpectedRevision: 1,
		Changes: []rbac.Change{{Resource: current, ExpectedUID: uid, ExpectedResourceVersion: "1"}},
	})
	require.NoError(t, err)
	current, err = store.GetRBAC(t.Context(), key)
	require.NoError(t, err)
	require.Empty(t, current.Metadata.CreationActor)
	require.Equal(t, &created, current.Metadata.CreationTimestamp)
	require.Equal(t, "upgrade-controller", current.Metadata.UpdateActor)
	require.NotNil(t, current.Metadata.UpdateTimestamp)
	require.NoError(t, scylla.ValidateSchema(t.Context(), session))
	require.Equal(t, after, readLedger())
}

// Ownership is additive, including interrupted DDL before its ledger update.
func TestNamespaceCatalogOwnershipUpgradePreservesLegacyFencesAndLedger(t *testing.T) {
	root, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(root.Close)
	keyspace := "gitstore_scylla_test_owner_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, root.Query("CREATE KEYSPACE "+keyspace+
		" WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}").Exec())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		assert.NoError(t, root.Query("DROP KEYSPACE "+keyspace).WithContext(ctx).SetRequestTimeout(30*time.Second).Exec())
	})
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	type ledgerEntry struct {
		checksum string
		done     int
		written  int64
	}
	readHistory := func() map[string]ledgerEntry {
		history := make(map[string]ledgerEntry)
		iter := session.Query("SELECT name,checksum,done,writetime(done) FROM gocqlx_migrate").Iter()
		var name string
		var entry ledgerEntry
		for iter.Scan(&name, &entry.checksum, &entry.done, &entry.written) {
			history[name] = entry
		}
		require.NoError(t, iter.Close())
		return history
	}
	before := readHistory()
	require.Len(t, before, embeddedMigrationCount(t))
	uid := gocql.UUID(uuid.New())
	require.NoError(t, session.Query("INSERT INTO namespace_catalog_fences_by_uid (uid,epoch,pending) VALUES (?,?,?)",
		uid, int64(41), int64(1)).Exec())
	require.NoError(t, scylla.ValidateSchema(t.Context(), session))
	require.Equal(t, before, readHistory())
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	after := readHistory()
	require.Len(t, after, embeddedMigrationCount(t))
	for name, entry := range before {
		require.Equal(t, entry, after[name], "adding ownership cannot rewrite the retained migration %s", name)
	}
	var epoch, pending int64
	var owner *string
	require.NoError(t, session.Query("SELECT epoch,pending,owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", uid).
		Scan(&epoch, &pending, &owner))
	require.Equal(t, int64(41), epoch)
	require.Equal(t, int64(1), pending, "unknown legacy ownership must remain held, not be guessed away")
	require.Nil(t, owner)
	require.NoError(t, scylla.ValidateSchema(t.Context(), session))
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	require.Equal(t, after, readHistory())
}

// Older migration prefixes cannot downgrade a newer keyspace.
func TestRunMigrations_BaselinePrefixRefusesNewerKeyspace(t *testing.T) {
	session := newRawSession(t)
	ctx := context.Background()
	log := zap.NewNop()

	require.NoError(t, scylla.RunMigrations(ctx, session, scyllaKeyspace, uuid.New().String(), log))

	err := scylla.RunMigrationsWithFS(ctx, session, scyllaKeyspace, uuid.New().String(), log,
		migrationSetThrough(t, "009_service_account.cql"))
	require.ErrorContains(t, err, "database is ahead")

	require.NoError(t, scylla.RunMigrationsWithFS(ctx, session, scyllaKeyspace, uuid.New().String(), log,
		migrations.Files))
}

func embeddedMigrationCount(t *testing.T) int {
	t.Helper()
	files, err := fs.Glob(migrations.Files, "*.cql")
	require.NoError(t, err)
	return len(files)
}

func migrationSetThrough(t *testing.T, last string) fstest.MapFS {
	t.Helper()
	entries, err := fs.ReadDir(migrations.Files, ".")
	require.NoError(t, err)
	files := make(fstest.MapFS)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".cql") || entry.Name() > last {
			continue
		}
		content, readErr := fs.ReadFile(migrations.Files, entry.Name())
		require.NoError(t, readErr)
		files[entry.Name()] = &fstest.MapFile{Data: content, Mode: 0o444}
	}
	require.Contains(t, files, last)
	return files
}

func TestRunMigrations_LockReleasedAfterSuccess(t *testing.T) {
	session := newRawSession(t)
	log := zap.NewNop()
	ctx := context.Background()

	require.NoError(t, scylla.RunMigrations(ctx, session, scyllaKeyspace, uuid.New().String(), log))

	// After success the lock row must be gone (deleted by releaseLock).
	var holder string
	err := session.Query(
		`SELECT holder FROM schema_migrations_lock WHERE lock_key = 'migration'`,
	).Scan(&holder)
	// ErrNotFound means the row was deleted, which is what we want.
	assert.ErrorIs(t, err, gocql.ErrNotFound)
}
