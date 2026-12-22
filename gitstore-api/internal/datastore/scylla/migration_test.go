// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

// migration_test.go shares the TestMain / scyllaAddr from backend_test.go.

import (
	"context"
	"encoding/json"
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
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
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
		"products_by_namespace_uid_shard",
		"product_name_claims_by_key",
		"product_uid_claims_by_uid",
		"product_mutation_intents_by_shard",
		"namespace_catalog_fences_by_uid",
		"products_by_uid",
		"category_taxonomies_by_uid",
		"namespaces_by_uid",
		"repositories_by_uid",
		"repositories_by_namespace",
		"repositories_by_bucket",
		"namespace_mappings_by_repository",
		"namespace_bucket_projection_states_by_id",
		"translation_index_repair_discovery_by_id",
		"category_mutation_fences_by_namespace",
		"service_account_assertion_replays",
		"service_accounts_by_cluster_bucket",
		"category_ancestor_index",
		"category_ancestor_index_recovery_by_id",
		"category_taxonomy_name_claims_by_key",
		"category_taxonomy_uid_claims_by_uid",
		"category_taxonomy_locator_recovery_by_id",
		"translations_by_key",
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

	for _, tc := range []struct {
		table, column, columnType, kind string
	}{
		{"products_by_namespace_uid_shard", "namespace_uid", "uuid", "partition_key"},
		{"products_by_namespace_uid_shard", "shard", "tinyint", "partition_key"},
		{"products_by_namespace_uid_shard", "creation_timestamp", "timestamp", "clustering"},
		{"products_by_namespace_uid_shard", "uid", "uuid", "clustering"},
		{"products_by_namespace_uid_shard", "namespace_state", "text", "static"},
		{"products_by_namespace_uid_shard", "fence_generation", "bigint", "static"},
		{"products_by_namespace_uid_shard", "body", "text", "regular"},
		{"products_by_namespace_uid_shard", "mutation_operation_id", "text", "regular"},
		{"products_by_namespace_shard", "repair_owner_operation", "uuid", "static"},
		{"product_name_claims_by_key", "generation", "bigint", "regular"},
		{"product_uid_claims_by_uid", "uid", "uuid", "partition_key"},
		{"product_uid_claims_by_uid", "namespace_uid", "uuid", "regular"},
		{"product_uid_claims_by_uid", "generation", "bigint", "regular"},
		{"product_uid_claims_by_uid", "birth_projection_identity", "text", "regular"},
		{"product_uid_claims_by_uid", "birth_projection_version", "text", "regular"},
		{"product_mutation_intents_by_shard", "queue_shard", "tinyint", "partition_key"},
		{"product_mutation_intents_by_shard", "operation_id", "text", "clustering"},
		{"product_mutation_intents_by_shard", "phase", "text", "regular"},
		{"product_mutation_intents_by_shard", "intent_payload", "text", "regular"},
		{"product_mutation_intents_by_shard", "lease_owner", "text", "regular"},
		{"product_mutation_intents_by_shard", "lease_expires_at", "timestamp", "regular"},
		{"owner_reference_dependents", "product_claim_generation", "bigint", "regular"},
		{"owner_reference_dependents", "product_projection_retired", "boolean", "regular"},
		{"translation_target_fences_by_name", "product_retirement_identity", "text", "regular"},
		{"translation_target_tombstones_by_uid", "product_retirement_owner", "text", "regular"},
		{"namespace_catalog_fences_by_uid", "owner_operation", "text", "regular"},
		{"product_variants_by_namespace", "translation_retired", "boolean", "regular"},
		{"product_variants_by_uid", "initial_write_fence", "text", "regular"},
	} {
		t.Run(tc.table+"/"+tc.column, func(t *testing.T) {
			var columnType, kind string
			require.NoError(t, session.Query(
				`SELECT type, kind FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ? AND column_name = ?`,
				keyspace, tc.table, tc.column,
			).Scan(&columnType, &kind))
			assert.Equal(t, tc.columnType, columnType)
			assert.Equal(t, tc.kind, kind)
		})
	}
}

func TestProductAuthorityShardLifecycleFenceLWT(t *testing.T) {
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrations(context.Background(), session, keyspace, uuid.NewString(), zap.NewNop()))

	namespaceUID := gocql.UUID(uuid.New())
	require.NoError(t, session.Query(
		`UPDATE products_by_namespace_uid_shard
		 SET namespace_state='ACTIVE', fence_generation=1
		 WHERE namespace_uid=? AND shard=?`,
	).Bind(namespaceUID, int8(0)).Exec())

	insert := func(uid uuid.UUID, name string) (bool, error) {
		applied, err := session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace=?,name=?
			 WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?
			 IF namespace_state='ACTIVE'`,
		).Bind("shop", name, namespaceUID, int8(0), time.Now().UTC(), gocql.UUID(uid)).MapScanCAS(make(map[string]interface{}))
		return applied, err
	}
	applied, err := insert(uuid.New(), "before-retirement")
	require.NoError(t, err)
	require.True(t, applied)

	applied, err = session.Query(
		`UPDATE products_by_namespace_uid_shard
		 SET namespace_state='RETIRED', fence_generation=2
		 WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=1`,
	).Bind(namespaceUID, int8(0)).MapScanCAS(make(map[string]interface{}))
	require.NoError(t, err)
	require.True(t, applied)

	applied, err = insert(uuid.New(), "after-retirement")
	require.NoError(t, err)
	require.False(t, applied, "a retired Namespace shard must reject delayed Product writes")
}

func TestProductAuthorityMigrationLeavesRetainedKeyspaceUntouched(t *testing.T) {
	retainedKeyspace := scyllaKeyspace + "_retained_" + uuid.NewString()[:8]
	activeKeyspace := scyllaKeyspace + "_active_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, retainedKeyspace)
	provisionKeyspace(scyllaAddr, activeKeyspace)
	t.Cleanup(func() {
		dropKeyspace(scyllaAddr, activeKeyspace)
		dropKeyspace(scyllaAddr, retainedKeyspace)
	})

	retainedSession := newRawSessionForKeyspace(t, retainedKeyspace)
	require.NoError(t, retainedSession.Query(
		`CREATE TABLE products_by_key (
			namespace text, creation_timestamp timestamp, uid uuid, body text,
			PRIMARY KEY ((namespace, creation_timestamp, uid))
		)`,
	).Exec())
	legacyUID := gocql.UUID(uuid.New())
	legacyCreated := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, retainedSession.Query(
		`INSERT INTO products_by_key (namespace, creation_timestamp, uid, body) VALUES (?, ?, ?, ?)`,
		"retained-namespace", legacyCreated, legacyUID, "prior-alpha-product",
	).Exec())
	var retainedBody string
	var retainedWrite int64
	require.NoError(t, retainedSession.Query(
		`SELECT body, writetime(body) FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		"retained-namespace", legacyCreated, legacyUID,
	).Scan(&retainedBody, &retainedWrite))

	retainedTables := func() map[string]struct{} {
		iter := retainedSession.Query(
			`SELECT table_name FROM system_schema.tables WHERE keyspace_name=?`,
			retainedKeyspace,
		).Iter()
		tables := make(map[string]struct{})
		var tableName string
		for iter.Scan(&tableName) {
			tables[tableName] = struct{}{}
		}
		require.NoError(t, iter.Close())
		return tables
	}
	tablesBeforeActivation := retainedTables()
	activeSession := newRawSessionForKeyspace(t, activeKeyspace)
	cfg := testScyllaConfigForKeyspace(activeKeyspace)
	activeStore, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, activeStore.Close()) })

	journal := activeStore.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	lease, acquired, err := journal.AcquireLease(t.Context(), "activation-isolation", time.Now().UTC(), 5*time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	readerCtx, cancelReader := context.WithCancel(t.Context())
	readerReady, readerDone := make(chan struct{}, 1), make(chan error, 1)
	go func() {
		readerDone <- activeStore.(catalogCDCTestRunner).RunCatalogCDC(readerCtx, "Product",
			watchjournal.NewMaterializer(journal, watchjournal.MaterializerConfig{EventTTL: time.Hour}),
			lease, 14*24*time.Hour, 500*time.Millisecond, func() { readerReady <- struct{}{} })
	}()
	t.Cleanup(func() {
		cancelReader()
		select {
		case err := <-readerDone:
			if err != nil {
				require.ErrorIs(t, err, context.Canceled)
			}
		case <-time.After(10 * time.Second):
			t.Error("Product CDC reader did not stop")
		}
		require.NoError(t, journal.ReleaseLease(context.Background(), lease))
	})
	select {
	case <-readerReady:
	case err := <-readerDone:
		readerDone <- err
		t.Fatalf("Product CDC startup failed: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("Product CDC reader did not become ready")
	}

	namespace := &datastore.Namespace{UID: newID(), Name: "retained-namespace"}
	require.NoError(t, activeStore.CreateNamespace(t.Context(), namespace))
	ensureCertifiedProductCoverage(t, activeStore)
	page, err := activeStore.ListProducts(t.Context(), namespace.Name, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Empty(t, page.Items, "active reads must not import retained Products")
	product := newProduct(namespace.Name, "active-product")
	product.Generation, product.ResourceVersion = 1, "1"
	require.NoError(t, activeStore.CreateProduct(t.Context(), product))
	ensureCertifiedProductCoverage(t, activeStore)
	page, err = activeStore.ListProducts(t.Context(), namespace.Name, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)
	recoverer, ok := activeStore.(interface {
		RecoverProductMutationIntents(context.Context, int) (int, error)
	})
	require.True(t, ok)
	_, err = recoverer.RecoverProductMutationIntents(t.Context(), 64)
	require.NoError(t, err)
	bounds, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	cursor := datastore.ResourceWatchCursor{Epoch: bounds.Epoch}
	if bounds.Oldest > 0 {
		cursor.Sequence = bounds.Oldest - 1
	}
	require.Eventually(t, func() bool {
		events, err := journal.ReadAfter(t.Context(), cursor, 256)
		require.NoError(t, err)
		found := false
		for _, event := range events {
			cursor.Sequence = event.Sequence
			if event.Kind != "Product" {
				continue
			}
			if event.Type == datastore.ResourceWatchAdded || event.Type == datastore.ResourceWatchModified {
				var observed datastore.Product
				require.NoError(t, json.Unmarshal(event.Payload, &observed))
				require.NotEqual(t, legacyUID.String(), observed.UID, "retained Product must not enter active CDC")
				found = found || observed.UID == product.UID && event.Type == datastore.ResourceWatchAdded
			}
		}
		return found
	}, 75*time.Second, 100*time.Millisecond)

	hasAuthorityTable := func(keyspace string) bool {
		iter := activeSession.Query(
			`SELECT table_name FROM system_schema.tables
			 WHERE keyspace_name=? AND table_name='products_by_namespace_uid_shard'`,
			keyspace,
		).Iter()
		var tableName string
		found := iter.Scan(&tableName)
		require.NoError(t, iter.Close())
		return found
	}
	assert.False(t, hasAuthorityTable(retainedKeyspace), "the fresh-keyspace migration must not modify the retained keyspace")
	assert.True(t, hasAuthorityTable(activeKeyspace))
	require.Equal(t, tablesBeforeActivation, retainedTables(), "activation must not create or alter retained-keyspace tables")
	var retainedBodyAfter string
	var retainedWriteAfter int64
	require.NoError(t, retainedSession.Query(
		`SELECT body, writetime(body) FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		"retained-namespace", legacyCreated, legacyUID,
	).Scan(&retainedBodyAfter, &retainedWriteAfter))
	require.Equal(t, retainedBody, retainedBodyAfter)
	require.Equal(t, retainedWrite, retainedWriteAfter, "activation must not write prior-alpha Product authority")
}

func TestIncompatibleKeyspaceMigrationDoesNotWrite(t *testing.T) {
	for _, tc := range []struct {
		name        string
		ledger      bool
		historyName string
		lock        bool
	}{
		{name: "missing ledger"},
		{name: "empty ledger", ledger: true},
		{name: "incompatible history", ledger: true, historyName: "001_old_schema.cql"},
		{name: "incompatible checksum", ledger: true, historyName: "001_infra.cql"},
		{name: "incompatible history with lock", ledger: true, historyName: "001_old_schema.cql", lock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
			provisionKeyspace(scyllaAddr, keyspace)
			registerKeyspaceCleanup(t, scyllaAddr, keyspace)
			session := newRawSessionForKeyspace(t, keyspace)
			require.NoError(t, session.Query(`CREATE TABLE retained_authority (id text PRIMARY KEY, body text)`).Exec())
			require.NoError(t, session.Query(`INSERT INTO retained_authority (id, body) VALUES ('old', 'retained')`).Exec())
			var ledgerWrite int64
			if tc.ledger {
				require.NoError(t, session.Query(`CREATE TABLE gocqlx_migrate (
					name text PRIMARY KEY, checksum text, done int, start_time timestamp, end_time timestamp
				)`).Exec())
				if tc.historyName != "" {
					require.NoError(t, session.Query(`INSERT INTO gocqlx_migrate
						(name, checksum, done, start_time, end_time) VALUES (?, ?, ?, ?, ?)`,
						tc.historyName, "old-checksum", 1, time.Now(), time.Now()).Exec())
					require.NoError(t, session.Query(`SELECT writetime(checksum) FROM gocqlx_migrate WHERE name=?`,
						tc.historyName).Scan(&ledgerWrite))
				}
			}
			var lockWrite int64
			if tc.lock {
				require.NoError(t, session.Query(`CREATE TABLE schema_migrations_lock (
					lock_key text PRIMARY KEY, holder text, acquired_at timestamp
				)`).Exec())
				require.NoError(t, session.Query(`INSERT INTO schema_migrations_lock (lock_key, holder) VALUES ('migration', 'retained')`).Exec())
				require.NoError(t, session.Query(`SELECT writetime(holder) FROM schema_migrations_lock WHERE lock_key='migration'`).Scan(&lockWrite))
			}
			var body string
			var beforeWrite int64
			require.NoError(t, session.Query(`SELECT body, writetime(body) FROM retained_authority WHERE id='old'`).Scan(&body, &beforeWrite))
			require.Equal(t, "retained", body)
			tableNames := func() map[string]bool {
				t.Helper()
				result := make(map[string]bool)
				iter := session.Query(`SELECT table_name FROM system_schema.tables WHERE keyspace_name=?`, keyspace).Iter()
				var table string
				for iter.Scan(&table) {
					result[table] = true
				}
				require.NoError(t, iter.Close())
				return result
			}
			beforeTables := tableNames()

			cfg := testScyllaConfigForKeyspace(keyspace)
			store, err := scylla.New(cfg, zap.NewNop())
			require.Error(t, err)
			require.Nil(t, store)
			require.Error(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))

			var table string
			err = session.Query(`SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
				keyspace, "schema_migrations_lock").Scan(&table)
			if tc.lock {
				require.NoError(t, err)
				var holder string
				var afterLockWrite int64
				require.NoError(t, session.Query(`SELECT holder, writetime(holder) FROM schema_migrations_lock WHERE lock_key='migration'`).Scan(&holder, &afterLockWrite))
				require.Equal(t, "retained", holder)
				require.Equal(t, lockWrite, afterLockWrite, "incompatible history must not acquire or release a lock")
			} else {
				require.ErrorIs(t, err, gocql.ErrNotFound, "incompatible history must not create a lock table")
			}
			var afterWrite int64
			require.NoError(t, session.Query(`SELECT body, writetime(body) FROM retained_authority WHERE id='old'`).Scan(&body, &afterWrite))
			require.Equal(t, "retained", body)
			require.Equal(t, beforeWrite, afterWrite)
			require.Equal(t, beforeTables, tableNames(), "incompatible history must not change keyspace tables")
			if tc.historyName != "" {
				var checksum string
				var afterLedgerWrite int64
				require.NoError(t, session.Query(`SELECT checksum, writetime(checksum) FROM gocqlx_migrate WHERE name=?`,
					tc.historyName).Scan(&checksum, &afterLedgerWrite))
				require.Equal(t, "old-checksum", checksum)
				require.Equal(t, ledgerWrite, afterLedgerWrite, "incompatible history must not be rewritten")
			}
		})
	}
}

func TestUntrackedKeyspaceTypeIsNotModified(t *testing.T) {
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, keyspace)
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, session.Query(`CREATE TYPE retained_token (value text)`).Exec())

	require.Error(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	var name string
	require.NoError(t, session.Query(`SELECT type_name FROM system_schema.types WHERE keyspace_name=? AND type_name=?`,
		keyspace, "retained_token").Scan(&name))
	require.Equal(t, "retained_token", name)
	err := session.Query(`SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
		keyspace, "schema_migrations_lock").Scan(&name)
	require.ErrorIs(t, err, gocql.ErrNotFound)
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
		"product_variants_by_namespace",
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

func TestMigrationStartupRefusesLegacyRBACHistoryAndPreservesPayload(t *testing.T) {
	requireAuthorizedMigrationScylla(t)
	keyspace := "gitstore_legacy_rbac_" + uuid.NewString()[:8]
	t.Logf("test-owned keyspace=%s", keyspace)
	provisionKeyspace(scyllaAddr, keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, keyspace)
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrationsWithFS(t.Context(), session, keyspace, uuid.NewString(),
		zap.NewNop(), previousMigrationBundle(t)))
	for name, checksum := range map[string]string{
		"014_rbac.cql":             "2b864392c09236ed0bb1d76a1d363395",
		"015_translation.cql":      "7b8ac601ae6556060081610a5993e732",
		"016_admission_report.cql": "582fd4bfeb22965dba985916b1ebc85f",
	} {
		require.NoError(t, session.Query("UPDATE gocqlx_migrate SET checksum=? WHERE name=?", checksum, name).Exec())
	}
	require.NoError(t, session.Query(`CREATE TABLE rbac_resources_by_scope (
		tier text, entry text, uid text, payload blob, revision bigint,
		role_count int, binding_count int, payload_bytes bigint, projection blob,
		PRIMARY KEY (tier, entry))`).Exec())
	payload := []byte("retained historical RBAC audit payload")
	require.NoError(t, session.Query(`INSERT INTO rbac_resources_by_scope
		(tier, entry, uid, payload, revision) VALUES (?, ?, ?, ?, ?)`,
		"legacy-tier", "Role/legacy", uuid.NewString(), payload, int64(1)).Exec())

	before := snapshotMigrationPreflightState(t, session, keyspace)
	err := scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop())
	require.ErrorContains(t, err, "migration preflight failed before schema writes")
	require.ErrorContains(t, err, "fresh compatible keyspace")
	require.Equal(t, before, snapshotMigrationPreflightState(t, session, keyspace),
		"legacy migration refusal must preserve schema and the entire historical ledger")
	var retained []byte
	require.NoError(t, session.Query("SELECT payload FROM rbac_resources_by_scope WHERE tier=? AND entry=?",
		"legacy-tier", "Role/legacy").Scan(&retained))
	require.Equal(t, payload, retained)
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
