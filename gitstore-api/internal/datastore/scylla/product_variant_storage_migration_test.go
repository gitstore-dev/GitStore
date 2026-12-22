// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestProductVariantProjectionContractMatchesMigratedAndRestoredViews(t *testing.T) {
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	session := newRawSessionForKeyspace(t, keyspace)
	ctx := t.Context()
	require.NoError(t, scylla.RunMigrations(ctx, session, keyspace, uuid.NewString(), zap.NewNop()))
	require.NoError(t, scylla.CheckProductVariantProjectionSchemasForTest(ctx, session, keyspace))

	namespaceUID, productUID, variantUID := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
		(namespace,creation_timestamp,uid,namespace_bucket,global_bucket,parent_name_bucket,parent_uid_bucket,pending_bucket)
		VALUES (?,?,?,?,?,?,?,?)`, "contract", created, variantUID, "ns", "global", "parent-name", "parent-uid", "pending").Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variant_names_by_key
		(namespace,name,claim_bucket) VALUES (?,?,?)`, "contract", "name", "names").Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variant_skus_by_key
		(namespace,sku,claim_bucket) VALUES (?,?,?)`, "contract", "sku", "skus").Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variant_combinations_by_key
		(namespace_uid,product_uid,combination_hash,claim_bucket) VALUES (?,?,?,?)`,
		namespaceUID, productUID, "combination", "combinations").Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variant_relation_heads_by_product
		(namespace_uid,product_uid,pending_bucket,epoch,operation_id) VALUES (?,?,?,?,?)`,
		namespaceUID, productUID, "relations", int64(7), "operation").Exec())

	fixtures := map[string]struct{ column, bucket string }{
		"product_variants_by_namespace_v2":          {"namespace_bucket", "ns"},
		"product_variants_by_global":                {"global_bucket", "global"},
		"product_variants_by_parent_name":           {"parent_name_bucket", "parent-name"},
		"product_variants_by_product_uid":           {"parent_uid_bucket", "parent-uid"},
		"product_variants_by_pending":               {"pending_bucket", "pending"},
		"product_variant_names_by_bucket":           {"claim_bucket", "names"},
		"product_variant_skus_by_bucket":            {"claim_bucket", "skus"},
		"product_variant_combinations_by_bucket":    {"claim_bucket", "combinations"},
		"product_variant_relation_heads_by_pending": {"pending_bucket", "relations"},
	}
	statements, err := scylla.ProductVariantProjectionViewStatementsForTest()
	require.NoError(t, err)
	require.Len(t, statements, len(fixtures))
	for view, fixture := range fixtures {
		t.Run(view, func(t *testing.T) {
			statement, ok := statements[view]
			require.True(t, ok)
			require.NoError(t, session.Query("DROP MATERIALIZED VIEW "+view).Exec())
			require.NoError(t, session.AwaitSchemaAgreement(ctx))
			require.ErrorIs(t, scylla.CheckProductVariantProjectionSchemasForTest(ctx, session, keyspace), datastore.ErrProjectionNotReady)
			if view == "product_variant_names_by_bucket" {
				wrong := strings.Replace(statement, "name ASC", "name DESC", 1)
				require.NotEqual(t, statement, wrong)
				require.NoError(t, session.Query(wrong).Exec())
				require.NoError(t, session.AwaitSchemaAgreement(ctx))
				require.ErrorIs(t, scylla.CheckProductVariantProjectionSchemasForTest(ctx, session, keyspace), datastore.ErrProjectionNotReady)
				require.NoError(t, session.Query("DROP MATERIALIZED VIEW "+view).Exec())
				require.NoError(t, session.AwaitSchemaAgreement(ctx))
			}
			require.NoError(t, scylla.RestoreProductVariantProjectionViewForTest(ctx, session, keyspace, view))
			require.NoError(t, session.AwaitSchemaAgreement(ctx))
			require.NoError(t, scylla.CheckProductVariantProjectionSchemasForTest(ctx, session, keyspace))
			require.EventuallyWithT(t, func(check *assert.CollectT) {
				var count int64
				err := session.Query(fmt.Sprintf("SELECT count(*) FROM %s WHERE %s=?", view, fixture.column), fixture.bucket).Scan(&count)
				require.NoError(check, err)
				require.EqualValues(check, 1, count)
			}, 30*time.Second, 100*time.Millisecond)
		})
	}
}

func TestProductVariantNativeLegacyWriteIngressWithoutHandoff(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := "ingress-" + uuid.NewString()
	require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
	}))
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: namespace, Name: "legacy-ingress", ResourceVersion: "1",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Spec: json.RawMessage(`{}`),
	}
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	variant.ResourceVersion = "2"
	require.NoError(t, second.UpdateProductVariant(t.Context(), variant, "1"))
	require.NoError(t, second.DeleteProductVariantWithResourceVersion(t.Context(), variant.UID, "2"))
	variant.UID, variant.Name, variant.ResourceVersion = uuid.NewString(), "unversioned-ingress", "1"
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	require.NoError(t, second.DeleteProductVariant(t.Context(), variant.UID))
}

func TestProductVariantBaselineRetainsAuthorityAndHistory(t *testing.T) {
	root, err := openRootSession(scyllaAddr)
	require.NoError(t, err)
	t.Cleanup(root.Close)
	keyspace := "gitstore_scylla_test_pv_upgrade_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	require.NoError(t, root.Query("CREATE KEYSPACE "+keyspace+
		" WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'}").Exec())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		assert.NoError(t, root.Query("DROP KEYSPACE "+keyspace).
			WithContext(ctx).SetRequestTimeout(30*time.Second).Exec())
	})
	session := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	history := func() map[string]map[string]any {
		rows, err := session.Query("SELECT name,checksum,done,writetime(done) FROM gocqlx_migrate").Iter().SliceMap()
		require.NoError(t, err)
		entries := make(map[string]map[string]any, len(rows))
		for _, row := range rows {
			entries[row["name"].(string)] = row
		}
		return entries
	}
	before := history()
	uid, created := gocql.TimeUUID(), time.Now().UTC().Truncate(time.Millisecond)
	spec := `{"productRef":{"name":"shirt"},"options":[{"option":"Color","value":"Blue"}]}`
	status := `{"foreign":{"count":9007199254740993}}`
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
		(namespace,creation_timestamp,uid,name,generation,resource_version,spec,body,status)
		VALUES (?,?,?,?,?,?,?,?,?)`, "retained", created, uid, "blue", int64(3), "7", spec, "retained body", status).Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp) VALUES (?,?,?)`, uid, "retained", created).Exec())

	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	after := history()
	for name, entry := range before {
		require.Equal(t, entry, after[name], "retained migration history must not change")
	}
	require.Contains(t, after, "006_product_variant.cql")
	require.Len(t, after, embeddedMigrationCount(t), "re-entry must not rewrite applied history")
	var retainedNamespaceUID *gocql.UUID
	var retainedName, retainedOperation, retainedFence *string
	require.NoError(t, session.Query(`SELECT namespace_uid,initial_name,initial_operation_id,initial_write_fence
		FROM product_variants_by_uid WHERE uid=?`, uid).Scan(&retainedNamespaceUID, &retainedName, &retainedOperation, &retainedFence))
	require.Nil(t, retainedNamespaceUID)
	require.Nil(t, retainedName)
	require.Nil(t, retainedOperation)
	require.Nil(t, retainedFence, "forward DDL cannot invent ownership for a retained UID locator")
	cfg := testScyllaConfig(t)
	cfg.Keyspace, cfg.AutoMigrate = keyspace, false
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, store.Close()) })
	retained, err := store.GetProductVariant(t.Context(), uid.String())
	require.NoError(t, err)
	assert.Equal(t, spec, string(retained.Spec), "migration must not synthesize keys or rewrite authored source")
	assert.Equal(t, status, string(retained.Status))
	assert.Equal(t, "retained body", retained.Body)
	assert.Equal(t, "7", retained.ResourceVersion)
	assert.Equal(t, int64(3), retained.Generation)
	var copied gocql.UUID
	assert.ErrorIs(t, session.Query("SELECT uid FROM product_variants_by_key LIMIT 1").Scan(&copied), gocql.ErrNotFound,
		"DDL alone must not convert or activate a new authority")
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
		(namespace,creation_timestamp,uid,name,resource_version,spec,body)
		VALUES (?,?,?,?,?,?,?)`, "retained", created, uid, "blue", "999", "{}", "unverified shadow").Exec())
	stillRetained, err := store.GetProductVariant(t.Context(), uid.String())
	require.NoError(t, err)
	assert.Equal(t, "7", stillRetained.ResourceVersion, "shadow existence is not verified cutover")
	assert.Equal(t, "retained body", stillRetained.Body)
	initialUID := gocql.UUID(uuid.New())
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
		VALUES (?,?,?,?,?,?,?)`, initialUID, "initial", created, gocql.UUID(uuid.New()), "candidate", uuid.NewString(), uuid.NewString()).Exec())
	snapshot, err := scylla.ReadGenericProjectionSnapshotForTest(t.Context(), store)
	require.NoError(t, err)
	foundRetained := false
	for _, projection := range snapshot.Projections {
		if projection.Table == "product_variants_by_uid" {
			require.NotEqual(t, initialUID.String(), projection.UID, "allocation ownership cannot be classified as a generic orphan projection")
			foundRetained = foundRetained || projection.UID == uid.String()
		}
	}
	require.True(t, foundRetained, "generic audit must preserve ordinary unowned legacy UID discovery")
	require.NoError(t, scylla.RunMigrations(t.Context(), session, keyspace, uuid.NewString(), zap.NewNop()))
	assert.Equal(t, after, history(), "forward re-entry must preserve all recorded checksums and completion times")

	for _, column := range []string{"namespace", "creation_timestamp", "uid"} {
		var kind string
		require.NoError(t, session.Query("SELECT kind FROM system_schema.columns WHERE keyspace_name=? AND table_name=? AND column_name=?",
			keyspace, "product_variants_by_key", column).Scan(&kind))
		assert.Equal(t, "partition_key", kind, "each resource has its own authority partition")
	}
	for _, view := range []string{
		"product_variants_by_namespace_v2", "product_variants_by_parent_name",
		"product_variants_by_product_uid", "product_variants_by_pending", "product_variants_by_global",
	} {
		var base string
		require.NoError(t, session.Query("SELECT base_table_name FROM system_schema.views WHERE keyspace_name=? AND view_name=?",
			keyspace, view).Scan(&base))
		assert.Equal(t, "product_variants_by_key", base)
	}
	var base string
	require.NoError(t, session.Query("SELECT base_table_name FROM system_schema.views WHERE keyspace_name=? AND view_name=?",
		keyspace, "product_variant_relation_heads_by_pending").Scan(&base))
	assert.Equal(t, "product_variant_relation_heads_by_product", base)
	for view, table := range map[string]string{
		"product_variant_names_by_bucket":        "product_variant_names_by_key",
		"product_variant_skus_by_bucket":         "product_variant_skus_by_key",
		"product_variant_combinations_by_bucket": "product_variant_combinations_by_key",
	} {
		require.NoError(t, session.Query("SELECT base_table_name FROM system_schema.views WHERE keyspace_name=? AND view_name=?",
			keyspace, view).Scan(&base))
		assert.Equal(t, table, base)
	}
}
