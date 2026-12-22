// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrationNumericPrefixOrder(t *testing.T) {
	entries, err := migrations.Files.ReadDir(".")
	require.NoError(t, err)

	previous := -1
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".cql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		require.True(t, ok, "migration has no numeric prefix: %s", entry.Name())
		require.Len(t, prefix, 3, "migration prefix must be three digits: %s", entry.Name())
		for _, digit := range prefix {
			require.True(t, digit >= '0' && digit <= '9', "invalid migration prefix: %s", entry.Name())
		}
		number, err := strconv.Atoi(prefix)
		require.NoError(t, err, "invalid migration prefix: %s", entry.Name())
		require.Greater(t, number, previous, "duplicate or out-of-order migration prefix: %s", entry.Name())
		previous = number
	}
}

func TestNamespaceTablesMatchQueryAccessPatterns(t *testing.T) {
	assert.Equal(t, []string{"uid"}, NamespaceByUID.Metadata().PartKey)
	assert.Empty(t, NamespaceByUID.Metadata().SortKey)
	assert.Equal(t, []string{"name"}, NamespaceByName.Metadata().PartKey)
	assert.Equal(t, []string{"bucket"}, NamespaceByBucket.Metadata().PartKey)
	assert.Equal(t, []string{"creation_timestamp", "uid"}, NamespaceByBucket.Metadata().SortKey)
	assert.Equal(t, []string{"uid"}, RepositoryByUID.Metadata().PartKey)
	assert.Equal(t, []string{"namespace", "bucket"}, RepositoryByNamespace.Metadata().PartKey)
	assert.Equal(t, []string{"creation_timestamp", "uid"}, RepositoryByNamespace.Metadata().SortKey)
	assert.Equal(t, []string{"bucket"}, RepositoryByBucket.Metadata().PartKey)
	assert.Equal(t, []string{"creation_timestamp", "uid"}, RepositoryByBucket.Metadata().SortKey)
	assert.Equal(t, []string{"bucket"}, ServiceAccountByBucket.Metadata().PartKey)
	assert.Equal(t, []string{"creation_timestamp", "uid"}, ServiceAccountByBucket.Metadata().SortKey)
}

func TestAuthoritativeTablesUseCanonicalResourceEnvelope(t *testing.T) {
	required := []string{
		"api_version",
		"kind",
		"uid",
		"name",
		"generation",
		"resource_version",
		"revision",
		"creation_timestamp",
		"creation_actor",
		"update_timestamp",
		"update_actor",
		"labels",
		"annotations",
		"owner_references",
		"finalizers",
		"deletion_timestamp",
		"source_path",
		"git_commit_sha",
		"git_ref",
		"spec",
		"body",
		"status",
	}

	for name, metadata := range map[string][]string{
		"Namespace":        NamespaceByUID.Metadata().Columns,
		"Repository":       RepositoryByUID.Metadata().Columns,
		"Product":          ProductByNamespace.Metadata().Columns,
		"ProductVariant":   ProductVariantByNamespace.Metadata().Columns,
		"Collection":       Collection.Metadata().Columns,
		"CategoryTaxonomy": CategoryTaxonomy.Metadata().Columns,
		"File":             FileByNamespace.Metadata().Columns,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Subset(t, metadata, required)
			if name != "Namespace" {
				assert.Contains(t, metadata, "namespace")
				assert.Contains(t, metadata, "repository_id")
			} else {
				assert.NotContains(t, metadata, "namespace")
				assert.NotContains(t, metadata, "repository_id")
				assert.Contains(t, metadata, "repository_creation_epoch")
				assert.Contains(t, metadata, "pending_repository_creations")
			}
		})
	}
}

func TestNamespaceBucketsForPage(t *testing.T) {
	now := time.Date(2026, time.April, 18, 0, 0, 0, 0, time.UTC)
	cursor := encodeKeysetCursor(
		time.Date(2026, time.February, 10, 0, 0, 0, 0, time.UTC),
		"00000000-0000-7000-8000-000000000001",
	)

	assert.Equal(t, []string{"2026-04", "2026-03", "2026-02", "2026-01"}, namespaceBucketsForPage(datastore.PageParams{First: 10}, now))
	assert.Equal(t, []string{"2026-01", "2026-02", "2026-03", "2026-04"}, namespaceBucketsForPage(datastore.PageParams{Last: 10}, now))
	assert.Equal(t, []string{"2026-02", "2026-01"}, namespaceBucketsForPage(datastore.PageParams{First: 10, After: cursor}, now))
	assert.Equal(t, []string{"2026-02", "2026-03", "2026-04"}, namespaceBucketsForPage(datastore.PageParams{Last: 10, Before: cursor}, now))
	assert.True(t, cursorInNamespaceBucket(cursor, "2026-02"))
	assert.False(t, cursorInNamespaceBucket(cursor, "2026-03"))
}

func TestServiceAccountBucketsForPage(t *testing.T) {
	now := time.Date(2026, time.April, 18, 0, 0, 0, 0, time.UTC)
	cursor := encodeKeysetCursor(
		time.Date(2026, time.February, 10, 0, 0, 0, 0, time.UTC),
		"00000000-0000-7000-8000-000000000001",
	)

	assert.Equal(t,
		[]string{"2026-05", "2026-04", "2026-03", "2026-02", "2026-01"},
		serviceAccountBucketsForPage(datastore.PageParams{First: 10}, now),
	)
	assert.Equal(t,
		[]string{"2026-02", "2026-03", "2026-04", "2026-05"},
		serviceAccountBucketsForPage(datastore.PageParams{Last: 10, Before: cursor}, now),
	)
}

func TestServiceAccountListingUsesBoundedCursorQuery(t *testing.T) {
	cursor := encodeKeysetCursor(
		time.Date(2026, time.February, 10, 0, 0, 0, 0, time.UTC),
		"00000000-0000-7000-8000-000000000001",
	)
	query := buildPaginatedSelect(
		ServiceAccountByBucket,
		datastore.PageParams{First: 2, After: cursor},
		"bucket",
		"2026-02",
		serviceAccountClusterKeys,
		nil,
		nil,
	)

	assert.Contains(t, query.Stmt, "FROM service_accounts_by_cluster_bucket")
	assert.Contains(t, query.Stmt, "bucket = ?")
	assert.Contains(t, query.Stmt, "(creation_timestamp, uid) < (?, ?)")
	assert.Contains(t, query.Stmt, "ORDER BY creation_timestamp DESC, uid DESC LIMIT 3")
	assert.NotContains(t, query.Stmt, "ALLOW FILTERING")
	assert.Len(t, query.Args, 3)
}

func TestNamespaceMigrationUsesQueryFirstNamespaceTables(t *testing.T) {
	content, err := migrations.Files.ReadFile("002_namespace.cql")
	require.NoError(t, err)
	schema := string(content)

	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS namespaces_by_uid")
	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS namespaces_by_name")
	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS namespaces_by_bucket")
	assert.Contains(t, schema, "api_version          text")
	assert.Contains(t, schema, "owner_references     text")
	assert.Contains(t, schema, "body                 text")
	assert.Contains(t, schema, "creation_actor       text")
	assert.Contains(t, schema, "update_timestamp     timestamp")
	assert.Contains(t, schema, "update_actor         text")
	assert.Contains(t, schema, "PRIMARY KEY ((bucket), creation_timestamp, uid)")
	assert.NotContains(t, schema, "CREATE TABLE IF NOT EXISTS namespaces (")
	assert.NotContains(t, schema, "namespaces_by_id")
	assert.NotContains(t, schema, "ALTER TABLE")
	assert.NotContains(t, schema, "identifier")
	assert.NotContains(t, schema, "display_name")
	assert.NotContains(t, schema, "'all'")
	assert.Equal(t,
		strings.Count(schema, "CREATE TABLE IF NOT EXISTS")-1,
		strings.Count(schema, "gc_grace_seconds = 864000"),
		"namespace retirement closure table uses the Scylla default GC grace",
	)
	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS namespace_retirement_closures_by_operation")
	assert.NotContains(t, schema, "TimeWindowCompactionStrategy")
}

// The migration bundle is fixed and ordered; new schema changes append a migration.
func TestScyllaSchemaUsesSettledMigrationBundle(t *testing.T) {
	entries, err := migrations.Files.ReadDir(".")
	require.NoError(t, err)

	var names []string
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}

	assert.Equal(t, []string{
		"001_infra.cql",
		"002_namespace.cql",
		"003_repository.cql",
		"004_category_taxonomy.cql",
		"005_product.cql",
		"006_product_variant.cql",
		"007_collection.cql",
		"008_file.cql",
		"009_service_account.cql",
		"010_rbac.cql",
		"011_translation.cql",
		"012_admission_report.cql",
		"013_category_product_fences.cql",
		"014_product_registry.cql",
		"015_product_listing_fence.cql",
		"016_product_name_fence.cql",
		"017_product_uid_fence.cql",
		"018_product_canonical_fence.cql",
	}, names)
}

func TestRepositoryMigrationDefinesSharedTables(t *testing.T) {
	content, err := migrations.Files.ReadFile("003_repository.cql")
	require.NoError(t, err)
	schema := string(content)
	assert.Equal(t, 5, strings.Count(schema, "CREATE TABLE"))
	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS repositories_by_uid (")
	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS repositories_by_namespace (")
	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS resources_by_repository (")
	assert.Contains(t, schema, "PRIMARY KEY ((repository_id, shard), kind, uid)")
	assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS repository_catalog_projection_state (")
	assert.Contains(t, schema, "membership_ready boolean")
	assert.NotContains(t, schema, "ALTER TABLE")
}

func TestInfraMigrationDefinesSharedTables(t *testing.T) {
	content, err := migrations.Files.ReadFile("001_infra.cql")
	require.NoError(t, err)
	schema := string(content)
	for _, table := range []string{"resource_watch_clock", "resource_watch_events", "owner_reference_dependents", "auth_session_revocations"} {
		assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS "+table+" (")
	}
	assert.Contains(t, schema, "jti text PRIMARY KEY")
	assert.Contains(t, schema, "expires_at timestamp")
	assert.NotContains(t, schema, "namespace_watch_")
}

func TestNamespaceMigrationIncludesRepositoryFenceColumns(t *testing.T) {
	content, err := migrations.Files.ReadFile("002_namespace.cql")
	require.NoError(t, err)
	assert.Contains(t, string(content), "repository_creation_epoch    bigint")
	assert.Contains(t, string(content), "pending_repository_creations bigint")
	assert.Contains(t, NamespaceByUID.Metadata().Columns, "repository_creation_epoch")
	assert.Contains(t, NamespaceByUID.Metadata().Columns, "pending_repository_creations")
}

func TestFileMigrationDefinesAuthoritativeAndLookupTables(t *testing.T) {
	content, err := migrations.Files.ReadFile("008_file.cql")
	require.NoError(t, err)
	schema := string(content)
	for _, tableName := range []string{"files_by_namespace", "files_by_name", "files_by_uid"} {
		assert.Contains(t, schema, "CREATE TABLE IF NOT EXISTS "+tableName)
	}
	for _, column := range []string{"api_version", "kind", "namespace", "uid", "name", "resource_version", "repository_id", "spec", "body", "status"} {
		assert.Contains(t, schema, column)
	}
	assert.Contains(t, schema, "PRIMARY KEY ((namespace), creation_timestamp, uid)")
}
