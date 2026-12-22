// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"errors"
	"hash/fnv"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCategoryProductRecoveryResumesAndRepairsBothIndexes(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, cfg.Keyspace) })

	openStore := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		ensureCategoryTaxonomyLocatorTestReadiness(t, store)
		return store
	}
	store := openStore()
	t.Cleanup(func() { _ = store.Close() })
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)
	namespace := "category-products-" + uuid.NewString()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}))

	root := newCategoryTaxonomy(namespace, "root-"+uuid.NewString()[:8])
	root.Status = json.RawMessage(`{"resolved":{"path":["` + root.Name + `"]}}`)
	child := newCategoryTaxonomy(namespace, "child-"+uuid.NewString()[:8])
	child.Status = json.RawMessage(`{"resolved":{"path":["` + root.Name + `","` + child.Name + `"]}}`)
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), root))
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), child))

	created := time.Now().UTC().Truncate(time.Millisecond)
	products := []*datastore.Product{
		{
			UID: uuid.NewString(), Namespace: namespace, Name: "one", ResourceVersion: "1",
			CreationTimestamp: created, Spec: json.RawMessage(`{"categoryRef":{"name":"` + child.Name + `"}}`),
			Status: json.RawMessage(`{"resolved":{"category":{"name":"` + child.Name + `","path":["` + root.Name + `","` + child.Name + `"]}}}`),
		},
		{
			UID: uuid.NewString(), Namespace: namespace, Name: "two", ResourceVersion: "1",
			CreationTimestamp: created.Add(time.Millisecond), Spec: json.RawMessage(`{"categoryRef":{"name":"` + child.Name + `"}}`),
			Status: json.RawMessage(`{"resolved":{"category":{"name":"` + child.Name + `","path":["` + root.Name + `","` + child.Name + `"]}}}`),
		},
	}
	for _, product := range products {
		require.NoError(t, store.CreateProduct(t.Context(), product))
	}

	readiness := store.(datastore.CategoryProductIndexReadiness)
	_, err := readiness.BeginCategoryProductRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	maintenance := store.(datastore.CategoryProductProjectionMaintenanceCapable).CategoryProductProjectionMaintenanceStore()
	_, err = maintenance.MaintainCategoryProductIndex(t.Context(), 1)
	require.NoError(t, err)
	_, err = maintenance.MaintainCategoryProductIndex(t.Context(), 1)
	require.NoError(t, err)

	var phase string
	var progress []byte
	require.NoError(t, raw.Query(
		"SELECT phase,paging_state FROM category_product_index_recovery_by_id WHERE id=?",
		"namespace:"+namespace,
	).WithContext(t.Context()).Scan(&phase, &progress))
	require.Equal(t, "products", phase)
	require.NotEmpty(t, progress, "Product authority paging state must be durable")

	require.NoError(t, store.Close())
	store = openStore()
	readiness = store.(datastore.CategoryProductIndexReadiness)
	_, err = readiness.BeginCategoryProductRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	maintenance = store.(datastore.CategoryProductProjectionMaintenanceCapable).CategoryProductProjectionMaintenanceStore()
	runCategoryProductRecoveryUntilSweepDone(t, maintenance)

	index := store.(datastore.CategoryProductIndex)
	page, err := index.ListCategoryProducts(t.Context(), namespace, root.UID, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	page, err = index.ListCategoryProducts(t.Context(), namespace, child.UID, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)

	product, err := store.GetProduct(t.Context(), products[0].UID)
	require.NoError(t, err)
	productUID, err := gocql.ParseUUID(product.UID)
	require.NoError(t, err)
	namespaceUID, err := gocql.ParseUUID(product.NamespaceUID)
	require.NoError(t, err)
	shard := testCategoryProductShard(product.UID)
	var scopeToken string
	require.NoError(t, raw.Query(
		"SELECT scope_token FROM category_product_fences_by_category WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=?",
		namespace, child.UID, shard, product.CreationTimestamp, productUID,
	).WithContext(t.Context()).Scan(&scopeToken))
	require.NotEmpty(t, scopeToken)
	// Drift only the material, leaving the permanent ACTIVE guard intact.
	require.NoError(t, raw.Query(
		"UPDATE category_product_fences_by_category SET resource_version='0' WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='LIVE' AND creation_timestamp=? AND product_uid=? AND scope_token=?",
		namespace, child.UID, shard, product.CreationTimestamp, productUID, scopeToken,
	).WithContext(t.Context()).Exec())
	require.NoError(t, raw.Query(
		"UPDATE category_product_material_by_product SET resource_version='0' WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=?",
		namespaceUID, productUID, scopeToken, child.UID,
	).WithContext(t.Context()).Exec())

	staleCategoryUID := "stale-" + uuid.NewString()
	retiredCategoryUID := "retired-" + uuid.NewString()
	retiredToken := "retired-" + uuid.NewString()
	for _, drift := range []struct {
		category, token, state string
	}{
		{staleCategoryUID, scopeToken, "ACTIVE"},
		{retiredCategoryUID, retiredToken, "RETIRED"},
	} {
		batch := raw.NewBatch(gocql.LoggedBatch).WithContext(t.Context())
		batch.Cons = gocql.Quorum
		revision := uuid.NewString()
		for _, rowKind := range []string{"GUARD", "LIVE"} {
			state := drift.state
			if rowKind == "LIVE" {
				state = "ACTIVE"
			}
			batch.Query(
				"INSERT INTO category_product_fences_by_category (namespace,category_uid,shard,row_kind,creation_timestamp,product_uid,namespace_uid,scope_token,state,resource_version,recovery_epoch,revision) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
				namespace, drift.category, shard, rowKind, product.CreationTimestamp, productUID,
				namespaceUID, drift.token, state, product.ResourceVersion, "stale-epoch", revision,
			)
		}
		require.NoError(t, raw.ExecuteBatch(batch))
		require.NoError(t, raw.Query(
			"INSERT INTO category_product_material_by_product (namespace_uid,product_uid,scope_token,category_uid,creation_timestamp,shard,state,resource_version,recovery_epoch) VALUES (?,?,?,?,?,?,?,?,?)",
			namespaceUID, productUID, drift.token, drift.category, product.CreationTimestamp, shard,
			drift.state, product.ResourceVersion, "stale-epoch",
		).WithContext(t.Context()).Exec())
	}

	_, err = maintenance.MaintainCategoryProductIndex(t.Context(), 1)
	require.NoError(t, err)
	_, err = readiness.BeginCategoryProductRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a new sweep must fail closed")
	runCategoryProductRecoveryUntilSweepDone(t, maintenance)

	page, err = index.ListCategoryProducts(t.Context(), namespace, child.UID, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	for _, recovered := range []struct {
		category, token, state string
	}{
		{child.UID, scopeToken, "ACTIVE"},
		{staleCategoryUID, scopeToken, "ABSENT"},
		{retiredCategoryUID, retiredToken, "RETIRED"},
	} {
		var state, version string
		require.NoError(t, raw.Query(
			"SELECT state,resource_version FROM category_product_material_by_product WHERE namespace_uid=? AND product_uid=? AND scope_token=? AND category_uid=?",
			namespaceUID, productUID, recovered.token, recovered.category,
		).WithContext(t.Context()).Consistency(gocql.Quorum).Scan(&state, &version))
		require.Equal(t, recovered.state, state)
		require.Equal(t, product.ResourceVersion, version)
		// One partition read checks the atomic GUARD/LIVE invariant after repair.
		iter := raw.Query(
			"SELECT row_kind,state,namespace_uid,resource_version,revision FROM category_product_fences_by_category WHERE namespace=? AND category_uid=? AND shard=? AND creation_timestamp=? AND product_uid=? AND scope_token=? ALLOW FILTERING",
			namespace, recovered.category, shard, product.CreationTimestamp, productUID, recovered.token,
		).WithContext(t.Context()).Consistency(gocql.Quorum).Iter()
		type materialRow struct {
			state, version, revision string
			namespaceUID             gocql.UUID
		}
		rows := make(map[string]materialRow)
		var rowKind string
		var row materialRow
		for iter.Scan(&rowKind, &row.state, &row.namespaceUID, &row.version, &row.revision) {
			require.NotContains(t, rows, rowKind)
			rows[rowKind] = row
		}
		require.NoError(t, iter.Close())
		require.Equal(t, recovered.state, rows["GUARD"].state)
		require.Equal(t, namespaceUID, rows["GUARD"].namespaceUID)
		require.NotEmpty(t, rows["GUARD"].revision)
		if recovered.state == "ACTIVE" {
			require.Len(t, rows, 2)
			require.Equal(t, product.ResourceVersion, rows["LIVE"].version)
			require.Equal(t, rows["GUARD"], rows["LIVE"], "ACTIVE guard and LIVE material must be one atomic revision")
		} else {
			require.Len(t, rows, 1, "ABSENT/RETIRED guards must survive without LIVE material")
			page, err = index.ListCategoryProducts(t.Context(), namespace, recovered.category, datastore.PageParams{First: 10})
			require.NoError(t, err)
			require.Empty(t, page.Items)
			require.False(t, page.HasNext)
			require.False(t, page.HasPrevious)
			require.Nil(t, page.StartCursor)
			require.Nil(t, page.EndCursor)
		}
	}

	mismatchedStatus := json.RawMessage(`{"resolved":{"category":{"name":"` + child.Name + `","path":["wrong-root","` + child.Name + `"]}}}`)
	require.NoError(t, raw.Query(
		"UPDATE products_by_namespace_uid_shard SET status=? WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		string(mismatchedStatus), namespaceUID, productNamespaceShardForTest(product.UID), product.CreationTimestamp, productUID,
	).WithContext(t.Context()).Exec())
	_, err = maintenance.MaintainCategoryProductIndex(t.Context(), 1)
	require.NoError(t, err)
	foundConflict := false
	for range 128 {
		_, err = maintenance.MaintainCategoryProductIndex(t.Context(), 1)
		if errors.Is(err, datastore.ErrConflict) {
			foundConflict = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, foundConflict, "stale Product category path must stop recovery")
	_, err = readiness.BeginCategoryProductRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query(
		"UPDATE products_by_namespace_uid_shard SET status=? WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		string(product.Status), namespaceUID, productNamespaceShardForTest(product.UID), product.CreationTimestamp, productUID,
	).WithContext(t.Context()).Exec())
	runCategoryProductRecoveryUntilSweepDone(t, maintenance)
}

func runCategoryProductRecoveryUntilSweepDone(
	t *testing.T,
	maintenance datastore.CategoryProductProjectionMaintenanceStore,
) {
	t.Helper()
	for range 512 {
		result, err := maintenance.MaintainCategoryProductIndex(t.Context(), 1)
		require.NoError(t, err)
		if result.SweepDone {
			return
		}
	}
	t.Fatal("category product recovery did not complete")
}

func testCategoryProductShard(uid string) int8 {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(uid))
	return int8(hash.Sum32() % 32)
}
