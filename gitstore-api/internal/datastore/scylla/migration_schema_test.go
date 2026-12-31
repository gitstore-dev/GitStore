// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla/migrations"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fullImageCDC = "cdc = {'enabled': 'true', 'preimage': 'full', 'postimage': 'true', 'ttl': '1209600'}"

func TestServiceAccountFreshSchemaIsClusterScoped(t *testing.T) {
	const file = "009_service_account.cql"
	name := strings.Join(strings.Fields(createStatement(t, file, "service_accounts_by_cluster_name")), " ")
	assert.Contains(t, name, "primary key ((name))")
	assert.Contains(t, name, "enrollment_complete boolean")
	uid := strings.Join(strings.Fields(createStatement(t, file, "service_accounts_by_cluster_uid")), " ")
	assert.Contains(t, uid, "primary key ((uid))")
	assert.Contains(t, uid, "name text")
	bucket := strings.Join(strings.Fields(createStatement(t, file, "service_accounts_by_cluster_bucket")), " ")
	assert.Contains(t, bucket, "primary key ((bucket), creation_timestamp, uid)")
	assert.Contains(t, bucket, "name text")
	raw, err := migrations.Files.ReadFile(file)
	require.NoError(t, err)
	for _, legacy := range []string{"namespace", "service_accounts_by_name", "service_accounts_by_uid", "service_accounts_by_bucket"} {
		assert.NotContains(t, string(raw), legacy)
	}
	assert.Contains(t, string(raw), "service_account_assertion_replays")
}

func TestServiceAccountCDCIsAuthoritativeOnly(t *testing.T) {
	require.Contains(t, createStatement(t, "009_service_account.cql", "service_accounts_by_cluster_name"), fullImageCDC)
	for _, table := range []string{"service_accounts_by_cluster_uid", "service_accounts_by_cluster_bucket", "service_account_assertion_replays"} {
		require.NotContains(t, createStatement(t, "009_service_account.cql", table), "cdc")
	}
}

// createStatement returns the CREATE TABLE statement for table, up to its
// terminating semicolon.
func createStatement(t *testing.T, file, table string) string {
	t.Helper()
	raw, err := migrations.Files.ReadFile(file)
	require.NoError(t, err)
	cql := strings.ToLower(string(raw))
	start := strings.Index(cql, "create table if not exists "+table+" (")
	require.GreaterOrEqualf(t, start, 0, "%s must create %s", file, table)
	end := strings.Index(cql[start:], ";")
	require.Greater(t, end, 0)
	return cql[start : start+end]
}

func TestWatchedKindsEnableAuthoritativeFullImageCDC(t *testing.T) {
	for _, tc := range []struct{ file, table string }{
		{"002_namespace.cql", "namespaces_by_uid"},
		{"003_repository.cql", "repositories_by_uid"},
		{"004_category_taxonomy.cql", "category_taxonomies_by_namespace"},
		{"005_product.cql", "products_by_key"},
		{"008_file.cql", "files_by_namespace"},
		{"009_service_account.cql", "service_accounts_by_cluster_name"},
		{"010_rbac.cql", "rbac_resources_by_scope"},
		{"011_translation.cql", "translations_by_key"},
		{"006_product_variant.cql", "product_variants_by_key"},
		{"007_collection.cql", "collections_by_namespace"},
		{"012_admission_report.cql", "admission_reports_by_uid"},
	} {
		assert.Containsf(t, createStatement(t, tc.file, tc.table), fullImageCDC, "%s CDC", tc.table)
	}
}

func TestOnlyWatchedAuthoritativeTablesEnableCDC(t *testing.T) {
	entries, err := fs.ReadDir(migrations.Files, ".")
	require.NoError(t, err)
	count := 0
	for _, entry := range entries {
		raw, err := migrations.Files.ReadFile(entry.Name())
		require.NoError(t, err)
		count += strings.Count(strings.ToLower(string(raw)), "cdc = {")
	}
	assert.Equal(t, 11, count, "only authoritative tables and the internal ServiceAccount source enable CDC")
}

func TestProductVariantHasOneAuthoritativeEnvelopeAndCDC(t *testing.T) {
	const file = "006_product_variant.cql"
	authority := strings.Join(strings.Fields(createStatement(t, file, "product_variants_by_key")), " ")
	assert.Contains(t, authority, "primary key ((namespace, creation_timestamp, uid))")
	assert.Contains(t, authority, fullImageCDC)
	raw, err := migrations.Files.ReadFile(file)
	require.NoError(t, err)
	cql := strings.ToLower(string(raw))
	for _, legacy := range []string{"product_variants_by_namespace", "product_variants_by_name", "product_variants_by_sku", "product_variants_by_product_ref"} {
		assert.NotContains(t, cql, "create table if not exists "+legacy+" (", "name and SKU are owned claims")
	}
	assert.Equal(t, 1, strings.Count(cql, "cdc = {"))
}

func TestCategoryTaxonomyClaimsAreSeparateFromLookupLocators(t *testing.T) {
	const file = "004_category_taxonomy.cql"
	name := strings.Join(strings.Fields(createStatement(t, file, "category_taxonomy_name_claims_by_key")), " ")
	assert.Contains(t, name, "primary key ((namespace), name)")
	assert.Contains(t, name, "uid uuid")
	assert.Contains(t, name, "creation_timestamp timestamp")
	uid := strings.Join(strings.Fields(createStatement(t, file, "category_taxonomy_uid_claims_by_uid")), " ")
	assert.Contains(t, uid, "uid uuid primary key")
	assert.Contains(t, uid, "namespace text")
	recovery := strings.Join(strings.Fields(createStatement(t, file, "category_taxonomy_locator_recovery_by_id")), " ")
	assert.Contains(t, recovery, "id text primary key")
	assert.Contains(t, recovery, "paging_state blob")

	raw, err := migrations.Files.ReadFile(file)
	require.NoError(t, err)
	assert.NotContains(t, strings.ToLower(string(raw)), "drop ")
	assert.NotContains(t, strings.ToLower(string(raw)), "truncate")
	assert.NotContains(t, strings.ToLower(string(raw)), "alter table category_taxonomies_by_")
}

func TestRBACMigrationKeepsTransactionsWithinOnePartition(t *testing.T) {
	authority := strings.Join(strings.Fields(createStatement(t, "010_rbac.cql", "rbac_resources_by_scope")), " ")
	assert.Contains(t, authority, "primary key ((tier), entry)")
	assert.Contains(t, authority, "namespace_retired boolean")
	for _, column := range []string{"creation_timestamp timestamp", "creation_actor text", "update_timestamp timestamp", "update_actor text"} {
		assert.Contains(t, authority, column)
	}
	cleanup := createStatement(t, "010_rbac.cql", "rbac_namespace_cleanups_by_bucket")
	assert.Contains(t, strings.Join(strings.Fields(cleanup), " "), "primary key ((bucket), namespace_uid)")
	assert.NotContains(t, cleanup, "cdc")
	guard := strings.Join(strings.Fields(createStatement(t, "010_rbac.cql", "rbac_role_guards_by_id")), " ")
	assert.Contains(t, guard, "primary key ((role_uid), entry)")
	for _, table := range []string{"rbac_resources_by_id", "rbac_bindings_by_role", "rbac_role_guards_by_id"} {
		assert.NotContains(t, createStatement(t, "010_rbac.cql", table), "cdc")
	}
}

func TestProductPartitionsSeparateEnvelopesNamesAndListings(t *testing.T) {
	const file = "005_product.cql"
	authority := strings.Join(strings.Fields(createStatement(t, file, "products_by_key")), " ")
	assert.Contains(t, authority, "primary key ((namespace, creation_timestamp, uid))")
	name := strings.Join(strings.Fields(createStatement(t, file, "products_by_identity")), " ")
	assert.Contains(t, name, "primary key ((namespace, name))")
	listing := strings.Join(strings.Fields(createStatement(t, file, "products_by_namespace_shard")), " ")
	assert.Contains(t, listing, "primary key ((namespace, shard), creation_timestamp, uid)")
	assert.Contains(t, listing, "shard tinyint")
	assert.NotContains(t, listing, "status")
	assert.NotContains(t, listing, "spec")
	assert.NotContains(t, listing, "cdc")
}

func TestTranslationStorageSeparatesAuthorityAndSegmentedThinIndexes(t *testing.T) {
	const file = "011_translation.cql"
	authority := strings.Join(strings.Fields(createStatement(t, file, "translations_by_key")), " ")
	assert.Contains(t, authority, "primary key ((namespace_uid, creation_timestamp, uid))")
	assert.Contains(t, authority, fullImageCDC)
	for _, column := range []string{
		"namespace_uid uuid", "resource_version text", "raw_source blob", "source_blob_oid text",
		"source_digest text", "reference_epoch text", "maintenance_intent text", "spec text", "body text", "status text",
	} {
		assert.Contains(t, authority, column)
	}
	for _, table := range []string{
		"translations_by_namespace", "translation_dependents_by_target_name", "translation_dependents_by_target_uid",
		"translation_target_maintenance_by_segment",
	} {
		thin := strings.Join(strings.Fields(createStatement(t, file, table)), " ")
		for _, column := range []string{
			"namespace_uid uuid", "shard tinyint", "segment bigint", "uid uuid", "source_version text",
			"reservation_token uuid", "retired boolean", "creation_timestamp timestamp",
		} {
			assert.Contains(t, thin, column)
		}
		assert.Contains(t, thin, "segment),")
		for _, forbidden := range []string{"spec ", "body ", "status ", "raw_source ", "cdc"} {
			assert.NotContains(t, thin, forbidden)
		}
	}
	name := strings.Join(strings.Fields(createStatement(t, file, "translations_by_name")), " ")
	assert.Contains(t, name, "primary key ((namespace_uid, name))")
	assert.NotContains(t, name, "raw_source")
	binding := strings.Join(strings.Fields(createStatement(t, file, "translation_bindings_by_uid")), " ")
	assert.Contains(t, binding, "primary key ((uid))")
	assert.Contains(t, binding, "resource_version text")
	assert.Contains(t, binding, "epochs text")
	fence := strings.Join(strings.Fields(createStatement(t, file, "translation_target_fences_by_name")), " ")
	assert.Contains(t, fence, "primary key ((namespace_uid, api_version, kind, name))")
	for _, column := range []string{"fence_token text", "phase text", "evidence text", "write_intent text", "target_creation_timestamp timestamp"} {
		assert.Contains(t, fence, column)
	}
	reservation := strings.Join(strings.Fields(createStatement(t, file, "translation_index_reservations_by_token")), " ")
	assert.Contains(t, reservation, "primary key ((reservation_token))")
	for _, table := range []string{
		"translations_by_uid", "translations_by_name", "translation_bindings_by_uid",
		"translation_target_fences_by_name", "translation_index_heads_by_shard",
		"translation_index_reservations_by_token", "translation_maintenance_by_bucket",
		"translation_target_write_intents_by_id", "translation_target_maintenance_by_segment",
		"translation_target_maintenance_cursors_by_namespace",
	} {
		assert.NotContains(t, createStatement(t, file, table), "cdc")
	}
	head := strings.Join(strings.Fields(createStatement(t, file, "translation_index_heads_by_shard")), " ")
	for _, column := range []string{"resource_version text", "segment bigint", "next_slot int", "reserved_bytes bigint"} {
		assert.Contains(t, head, column)
	}
	assert.NotContains(t, head, "list<")
	assert.NotContains(t, head, "map<")
	intents := strings.Join(strings.Fields(createStatement(t, file, "translation_target_write_intents_by_id")), " ")
	assert.Contains(t, intents, "primary key ((id))")
	assert.Contains(t, intents, "closed boolean")
	cursors := strings.Join(strings.Fields(createStatement(t, file, "translation_target_maintenance_cursors_by_namespace")), " ")
	assert.Contains(t, cursors, "primary key ((scope, namespace_uid))")
	for _, table := range []string{"translation_target_write_intents_by_id", "translation_target_maintenance_by_segment", "translation_target_maintenance_cursors_by_namespace"} {
		assert.NotContains(t, createStatement(t, file, table), "default_time_to_live")
	}
}

func TestNamespaceCatalogFenceIsNotAWatchedResource(t *testing.T) {
	statement := strings.Join(strings.Fields(createStatement(t, "002_namespace.cql", "namespace_catalog_fences_by_uid")), " ")
	assert.Contains(t, statement, "uid uuid primary key")
	assert.Contains(t, statement, "epoch bigint")
	assert.Contains(t, statement, "pending bigint")
	assert.NotContains(t, statement, "cdc")
	assert.NotContains(t, statement, "default_time_to_live")
}

func TestTranslationReservationRecoverySchema(t *testing.T) {
	const file = "011_translation.cql"
	head := strings.Join(strings.Fields(createStatement(t, file, "translation_index_heads_by_shard")), " ")
	assert.Contains(t, head, "pending_token uuid")
	assert.NotContains(t, head, "cdc")
	reservation := strings.Join(strings.Fields(createStatement(t, file, "translation_index_reservations_by_token")), " ")
	for _, column := range []string{
		"creation_timestamp timestamp", "expected_head_version text", "allocation_version text", "reserved_bytes bigint",
	} {
		assert.Contains(t, reservation, column)
	}
	assert.NotContains(t, reservation, "cdc")
}

func TestResourceWatchJournalIsSharedAcrossKinds(t *testing.T) {
	events := createStatement(t, "001_infra.cql", "resource_watch_events")
	for _, column := range []string{"kind text", "namespace text", "labels map<text, text>", "previous_labels map<text, text>", "event_timestamp timestamp"} {
		assert.Contains(t, events, column)
	}
	assert.Contains(t, events, "default_time_to_live = 604800")

	clock := createStatement(t, "001_infra.cql", "resource_watch_clock")
	for _, column := range []string{
		"lease_holder text static", "fencing_token bigint static", "bucket_size bigint static",
		"update_timestamp timestamp static", "bookmark_timestamp timestamp static",
		"cdc_progress_timestamp timestamp static", "lease_expiration_timestamp timestamp static",
		"progress_update_timestamp timestamp", "position blob",
	} {
		assert.Contains(t, clock, column)
	}

	entries, err := fs.ReadDir(migrations.Files, ".")
	require.NoError(t, err)
	for _, entry := range entries {
		raw, err := migrations.Files.ReadFile(entry.Name())
		require.NoError(t, err)
		cql := strings.ToLower(string(raw))
		assert.NotRegexpf(t, `\b[a-z_]+_watch_(events|clock)\b`, strings.ReplaceAll(cql, "resource_watch_", ""),
			"%s: every kind must reuse the shared resource journal", entry.Name())
	}
}

func TestRepairCheckpointIsNonExpiringAuthoritativeProgress(t *testing.T) {
	checkpoint := strings.Join(strings.Fields(createStatement(t, "001_infra.cql", "repair_checkpoints_by_family")), " ")
	assert.Contains(t, checkpoint, "primary key (family)")
	for _, column := range []string{
		"version bigint", "fence bigint", "lease_holder text", "lease_expires timestamp",
		"checkpoint blob", "updated_at timestamp",
	} {
		assert.Contains(t, checkpoint, column)
	}
	assert.NotContains(t, checkpoint, "default_time_to_live")
	assert.NotContains(t, checkpoint, "cdc")
}

// gocqlx/migrate splits each file on ';' and silently skips any statement
// that starts with "--". A comment directly above a statement must therefore
// end with ';' to become its own skipped statement, and comments must not
// carry ';' mid-line.
func TestMigrationStatementsSurviveGocqlxSplitting(t *testing.T) {
	entries, err := fs.ReadDir(migrations.Files, ".")
	require.NoError(t, err)
	for _, entry := range entries {
		raw, err := migrations.Files.ReadFile(entry.Name())
		require.NoError(t, err)
		cql := strings.ToUpper(string(raw))
		assert.NotContainsf(t, cql, "DROP ", "%s", entry.Name())
		assert.NotContainsf(t, cql, "TRUNCATE", "%s", entry.Name())
		for _, statement := range strings.Split(string(raw), ";") {
			statement = strings.TrimSpace(statement)
			if statement == "" {
				continue
			}
			for _, line := range strings.Split(statement, "\n") {
				if strings.HasPrefix(statement, "--") {
					assert.Truef(t, strings.HasPrefix(strings.TrimSpace(line), "--") || strings.TrimSpace(line) == "",
						"%s: statement after comment would be skipped: %q", entry.Name(), statement)
				} else {
					assert.NotContainsf(t, line, "--", "%s: inline comment inside statement", entry.Name())
				}
			}
		}
	}
}

func TestCategoryAncestorIndexIsKeyedByNamespaceAndAncestor(t *testing.T) {
	stmt := strings.Join(strings.Fields(createStatement(t, "004_category_taxonomy.cql", "category_ancestor_index")), " ")
	assert.Contains(t, stmt, "primary key ((namespace, ancestor), depth, descendant)")
	assert.Contains(t, stmt, "clustering order by (depth asc, descendant asc)")
	for _, column := range []string{"depth tinyint", "descendant_uid uuid", "resource_version text"} {
		assert.Contains(t, stmt, column)
	}
	assert.NotContains(t, stmt, "cdc", "the ancestor index is a derived projection, not a watch source")
}

func TestCategoryAncestorRecoveryProgressIsDurableAndFenced(t *testing.T) {
	stmt := strings.Join(strings.Fields(createStatement(
		t, "004_category_taxonomy.cql", "category_ancestor_index_recovery_by_id",
	)), " ")
	assert.Contains(t, stmt, "id text primary key")
	for _, column := range []string{
		"namespace text",
		"namespace_uid uuid",
		"epoch text",
		"revision text",
		"phase text",
		"paging_state blob",
		"ready boolean",
	} {
		assert.Contains(t, stmt, column)
	}
	assert.NotContains(t, stmt, "default_time_to_live")
	assert.NotContains(t, stmt, "cdc")
}

func TestAdmissionReportDiscoveryUsesThinIndexesAndSummaryCDC(t *testing.T) {
	raw, err := migrations.Files.ReadFile("012_admission_report.cql")
	require.NoError(t, err)
	cql := strings.ToLower(string(raw))
	require.Contains(t, createStatement(t, "012_admission_report.cql", "admission_reports_by_uid"), fullImageCDC)
	require.Equal(t, 1, strings.Count(cql, "cdc = {"))
	require.NotContains(t, createStatement(t, "012_admission_report.cql", "admission_reports_by_discovery"), "payload")
	require.NotContains(t, cql, "drop ")
	require.NotContains(t, cql, "truncate")
}

func TestCollectionMembershipTableIsBucketedVersionedAndDerivedOnly(t *testing.T) {
	const file = "013_collection_membership.cql"
	table := strings.Join(strings.Fields(createStatement(t, file, "collection_members_by_collection")), " ")
	assert.Contains(t, table, "primary key ((collection_uid, bucket), product_uid, since)",
		"a bounded bucket partition holds every version of a member next to each other")
	assert.Contains(t, table, "until bigint")
	assert.NotContains(t, table, "cdc", "membership is derived state, not a watched resource")
	assert.NotContains(t, table, "default_time_to_live", "only removed rows expire; open rows are permanent")
	raw, err := migrations.Files.ReadFile(file)
	require.NoError(t, err)
	for _, locator := range []string{"collections_by_namespace", "collections_by_name", "collections_by_uid"} {
		assert.NotContains(t, string(raw), locator, "the Collection locator tables are untouched")
	}
}

func TestServiceAccountEnrollmentTokenMigrationFencesBothAuthorities(t *testing.T) {
	raw, err := migrations.Files.ReadFile("014_serviceaccount_enrollment_token.cql")
	require.NoError(t, err)
	cql := strings.ToLower(string(raw))
	require.Contains(t, cql, "alter table service_accounts_by_cluster_name add enrollment_token uuid")
	require.Contains(t, cql, "alter table service_accounts_by_cluster_uid add enrollment_token uuid")
}
