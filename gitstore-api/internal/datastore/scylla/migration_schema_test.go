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

func TestProductRegistryShadowSchema(t *testing.T) {
	const file = "014_product_registry.cql"
	schema := strings.Join(strings.Fields(createStatement(t, file, "product_registry_by_key")), " ")
	for _, field := range []string{
		"primary key ((registry_id), entry_kind, entry_key)", "version bigint",
		"payload blob", "tombstone boolean", "fence_generation bigint",
		"fence_owner uuid", "fence_phase text",
	} {
		assert.Contains(t, schema, field)
	}
	assert.NotContains(t, schema, "cdc =")
	assert.NotContains(t, schema, "default_time_to_live")
}

func TestCategoryProductFenceMigrationIsAdditiveAndPermanent(t *testing.T) {
	const file = "013_category_product_fences.cql"
	targets := strings.Join(strings.Fields(createStatement(t, file, "category_product_targets_by_product")), " ")
	fences := strings.Join(strings.Fields(createStatement(t, file, "category_product_fences_by_category")), " ")
	material := strings.Join(strings.Fields(createStatement(t, file, "category_product_material_by_product")), " ")
	assert.Contains(t, targets, "primary key ((namespace_uid, product_uid), category_uid, lifetime)")
	assert.Contains(t, fences, "primary key ((namespace, category_uid, shard), row_kind, creation_timestamp, product_uid, scope_token)")
	assert.Contains(t, material, "primary key ((namespace_uid, product_uid), scope_token, category_uid)")
	for _, field := range []string{"scope_token text", "state text", "registration_revision text", "claim_generation bigint", "creation_timestamp timestamp", "name text", "cursor_category text", "cursor_lifetime text", "shard tinyint", "resource_version text", "recovery_epoch text", "categories set<text>"} {
		assert.Contains(t, targets, field)
	}
	for _, field := range []string{"namespace_uid uuid", "row_kind text", "scope_token text", "state text", "resource_version text", "recovery_epoch text", "revision text"} {
		assert.Contains(t, fences, field)
	}
	for _, field := range []string{"namespace_uid uuid", "product_uid uuid", "scope_token text", "category_uid text", "creation_timestamp timestamp", "shard tinyint", "state text", "resource_version text", "recovery_epoch text"} {
		assert.Contains(t, material, field)
	}
	raw, err := migrations.Files.ReadFile(file)
	require.NoError(t, err)
	cql := strings.ToLower(string(raw))
	for _, forbidden := range []string{"alter ", "drop ", "truncate ", "delete ", "default_time_to_live", "using ttl", "category_products_by_"} {
		assert.NotContains(t, cql, forbidden)
	}
}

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

func TestServiceAccountCDCIsInFreshBaseline(t *testing.T) {
	raw, err := migrations.Files.ReadFile("009_service_account.cql")
	require.NoError(t, err)
	cql := strings.ToLower(string(raw))
	require.Contains(t, createStatement(t, "009_service_account.cql", "service_accounts_by_cluster_name"), fullImageCDC)
	require.Equal(t, 1, strings.Count(cql, "cdc = {"))
	require.NotContains(t, cql, "drop ")
	require.NotContains(t, cql, "truncate")
	require.NotContains(t, cql, "alter table")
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

type migrationInventory struct {
	tables  map[string]struct{}
	views   map[string]struct{}
	cdc     map[string]struct{}
	columns int
}

func inventoryForMigrations(t *testing.T, files ...string) migrationInventory {
	t.Helper()
	inventory := migrationInventory{
		tables: make(map[string]struct{}),
		views:  make(map[string]struct{}),
		cdc:    make(map[string]struct{}),
	}
	for _, file := range files {
		raw, err := migrations.Files.ReadFile(file)
		require.NoError(t, err)
		cql := strings.ToLower(string(raw))
		require.NotContainsf(t, cql, "alter table", "%s must be a self-contained baseline", file)
		for _, rawStatement := range strings.Split(cql, ";") {
			statement := strings.TrimSpace(rawStatement)
			if statement == "" || strings.HasPrefix(statement, "--") {
				continue
			}
			switch {
			case strings.HasPrefix(statement, "create table if not exists "):
				name := ddlObjectName(t, statement, "create table if not exists ")
				require.NotContainsf(t, inventory.tables, name, "%s creates duplicate table %s", file, name)
				inventory.tables[name] = struct{}{}
				inventory.columns += ddlColumnCount(t, statement)
				if strings.Contains(statement, fullImageCDC) {
					inventory.cdc[name] = struct{}{}
				}
			case strings.HasPrefix(statement, "create materialized view if not exists "):
				name := ddlObjectName(t, statement, "create materialized view if not exists ")
				require.NotContainsf(t, inventory.views, name, "%s creates duplicate view %s", file, name)
				inventory.views[name] = struct{}{}
			default:
				t.Fatalf("%s contains unsupported or incremental DDL: %q", file, statement)
			}
		}
	}
	return inventory
}

func ddlObjectName(t *testing.T, statement, prefix string) string {
	t.Helper()
	remaining := strings.TrimSpace(strings.TrimPrefix(statement, prefix))
	end := strings.IndexAny(remaining, " \t\r\n(")
	if end < 0 {
		return remaining
	}
	return remaining[:end]
}

func ddlColumnCount(t *testing.T, statement string) int {
	t.Helper()
	start := strings.Index(statement, "(")
	require.GreaterOrEqual(t, start, 0)
	depth := 1
	angleDepth := 0
	end := -1
	for i := start + 1; i < len(statement); i++ {
		switch statement[i] {
		case '<':
			angleDepth++
		case '>':
			angleDepth--
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	require.Greater(t, end, start)
	body := statement[start+1 : end]
	depth, angleDepth = 0, 0
	count, itemStart := 0, 0
	for i := 0; i <= len(body); i++ {
		if i < len(body) {
			switch body[i] {
			case '<':
				angleDepth++
			case '>':
				angleDepth--
			case '(':
				depth++
			case ')':
				depth--
			}
		}
		if i == len(body) || body[i] == ',' && depth == 0 && angleDepth == 0 {
			item := strings.TrimSpace(body[itemStart:i])
			if item != "" && !strings.HasPrefix(item, "primary key") {
				count++
			}
			itemStart = i + 1
		}
	}
	return count
}

func inventoryNames(items map[string]struct{}) []string {
	names := make([]string, 0, len(items))
	for name := range items {
		names = append(names, name)
	}
	return names
}

func TestSettledMigrationBundlePreservesGroupInventoryAndEffectiveDDL(t *testing.T) {
	core := inventoryForMigrations(t,
		"001_infra.cql",
		"002_namespace.cql",
		"003_repository.cql",
		"004_category_taxonomy.cql",
		"005_product.cql",
		"006_product_variant.cql",
		"007_collection.cql",
		"008_file.cql",
	)
	policy := inventoryForMigrations(t,
		"009_service_account.cql",
		"010_rbac.cql",
		"011_translation.cql",
		"012_admission_report.cql",
	)

	wantCoreTables := strings.Fields(`
		auth_session_revocations category_ancestor_index category_ancestor_index_recovery_by_id
		category_mutation_fences_by_namespace category_product_index_recovery_by_id category_product_projection_state
		category_products_by_category category_products_by_product category_taxonomies_by_name
		category_taxonomies_by_namespace category_taxonomies_by_uid category_taxonomy_locator_recovery_by_id
		category_taxonomy_name_claims_by_key category_taxonomy_uid_claims_by_uid collections_by_name
		collections_by_namespace collections_by_uid files_by_name files_by_namespace files_by_uid
		namespace_bucket_projection_states_by_id namespace_catalog_fences_by_uid namespace_mappings
		namespace_mappings_by_repository namespace_retirement_closures_by_operation namespaces_by_bucket
		namespaces_by_name namespaces_by_uid owner_reference_dependents product_listing_deferred_by_job
		product_listing_projection_states_by_id product_listing_repair_operations_by_job product_mutation_intents_by_shard
		product_mutation_recovery_cursors_by_shard product_name_claims_by_key product_namespace_lifecycle_gate_by_id
		product_uid_claims_by_uid product_variant_combinations_by_key product_variant_names_by_key
		product_variant_relation_heads_by_product product_variant_skus_by_key product_variants_by_key
		product_variants_by_name product_variants_by_namespace product_variants_by_product_ref
		product_variants_by_sku product_variants_by_uid products_by_identity products_by_key
		products_by_namespace_shard products_by_namespace_uid_shard products_by_uid repositories_by_bucket
		repositories_by_namespace repositories_by_uid repository_catalog_projection_state resource_watch_clock
		resource_watch_events resources_by_repository
	`)
	wantPolicyTables := strings.Fields(`
		admission_discovery_states_by_id admission_report_diagnostics_by_uid admission_reports_by_discovery
		admission_reports_by_uid rbac_bindings_by_role rbac_namespace_cleanups_by_bucket
		rbac_resources_by_id rbac_resources_by_scope rbac_role_guards_by_id
		service_account_assertion_replays service_account_projection_discovery_by_id
		service_accounts_by_cluster_bucket service_accounts_by_cluster_name service_accounts_by_cluster_uid
		translation_audit_progress_by_namespace translation_bindings_by_uid
		translation_dependents_by_target_name translation_dependents_by_target_uid
		translation_index_heads_by_shard translation_index_repair_discovery_by_id
		translation_index_reservations_by_token translation_maintenance_by_bucket
		translation_target_audits_by_namespace_uid translation_target_fences_by_name
		translation_target_maintenance_by_segment translation_target_maintenance_cursors_by_namespace
		translation_target_mutations_by_namespace translation_target_tombstones_by_uid
		translation_target_write_intents_by_id translations_by_key translations_by_name
		translations_by_namespace translations_by_uid
	`)
	assert.Len(t, core.tables, 59)
	assert.ElementsMatch(t, wantCoreTables, inventoryNames(core.tables))
	assert.Len(t, policy.tables, 33)
	assert.ElementsMatch(t, wantPolicyTables, inventoryNames(policy.tables))
	assert.Equal(t, 92, len(core.tables)+len(policy.tables))
	assert.Equal(t, 583, core.columns, "core table columns must match the pre-rebaseline inventory")

	wantViews := strings.Fields(`
		product_variant_combinations_by_bucket product_variant_names_by_bucket
		product_variant_relation_heads_by_pending product_variant_skus_by_bucket
		product_variants_by_global product_variants_by_namespace_v2 product_variants_by_parent_name
		product_variants_by_pending product_variants_by_product_uid
	`)
	assert.Len(t, core.views, 9)
	assert.ElementsMatch(t, wantViews, inventoryNames(core.views))
	assert.Empty(t, policy.views)

	wantCoreCDC := strings.Fields(`
		category_taxonomies_by_namespace collections_by_namespace files_by_namespace namespaces_by_uid
		product_variants_by_key product_variants_by_namespace products_by_namespace_uid_shard repositories_by_uid
	`)
	wantPolicyCDC := strings.Fields(`
		admission_reports_by_uid rbac_resources_by_scope service_accounts_by_cluster_name translations_by_key
	`)
	assert.Len(t, core.cdc, 8)
	assert.ElementsMatch(t, wantCoreCDC, inventoryNames(core.cdc))
	assert.Len(t, policy.cdc, 4)
	assert.ElementsMatch(t, wantPolicyCDC, inventoryNames(policy.cdc))
}

func TestWatchedKindsEnableAuthoritativeFullImageCDC(t *testing.T) {
	for _, tc := range []struct{ file, table string }{
		{"002_namespace.cql", "namespaces_by_uid"},
		{"003_repository.cql", "repositories_by_uid"},
		{"004_category_taxonomy.cql", "category_taxonomies_by_namespace"},
		{"005_product.cql", "products_by_namespace_uid_shard"},
		{"006_product_variant.cql", "product_variants_by_key"},
		{"006_product_variant.cql", "product_variants_by_namespace"},
		{"007_collection.cql", "collections_by_namespace"},
		{"008_file.cql", "files_by_namespace"},
		{"009_service_account.cql", "service_accounts_by_cluster_name"},
		{"010_rbac.cql", "rbac_resources_by_scope"},
		{"011_translation.cql", "translations_by_key"},
		{"012_admission_report.cql", "admission_reports_by_uid"},
	} {
		assert.Containsf(t, createStatement(t, tc.file, tc.table), fullImageCDC, "%s CDC", tc.table)
	}
	assert.NotContains(t, createStatement(t, "005_product.cql", "products_by_key"), "cdc")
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
	assert.Equal(t, 12, count, "only active/shadow authoritative tables and the internal ServiceAccount source enable CDC")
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
	assert.Contains(t, listing, "repair_owner_operation uuid static")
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
	require.NotContains(t, createStatement(t, "012_admission_report.cql", "admission_reports_by_discovery"), "payload")
	require.NotContains(t, cql, "drop ")
	require.NotContains(t, cql, "truncate")
	require.NotContains(t, cql, "alter table")
}
