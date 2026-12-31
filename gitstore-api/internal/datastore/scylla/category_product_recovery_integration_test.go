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

	product := products[0]
	productUID, err := gocql.ParseUUID(product.UID)
	require.NoError(t, err)
	shard := testCategoryProductShard(product.UID)
	require.NoError(t, raw.Query(
		"DELETE FROM category_products_by_category WHERE namespace=? AND category_uid=? AND shard=? AND creation_timestamp=? AND product_uid=?",
		namespace, child.UID, shard, product.CreationTimestamp, productUID,
	).WithContext(t.Context()).Exec())

	staleCategoryUID := "stale-" + uuid.NewString()
	require.NoError(t, raw.Query(
		"INSERT INTO category_products_by_product (namespace,product_uid,category_uid,shard,resource_version,recovery_epoch) VALUES (?,?,?,?,?,?)",
		namespace, productUID, staleCategoryUID, shard, product.ResourceVersion, "stale-epoch",
	).WithContext(t.Context()).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO category_products_by_category (namespace,category_uid,shard,creation_timestamp,product_uid,resource_version,recovery_epoch) VALUES (?,?,?,?,?,?,?)",
		namespace, staleCategoryUID, shard, product.CreationTimestamp, productUID, product.ResourceVersion, "stale-epoch",
	).WithContext(t.Context()).Exec())

	_, err = maintenance.MaintainCategoryProductIndex(t.Context(), 1)
	require.NoError(t, err)
	_, err = readiness.BeginCategoryProductRead(t.Context(), namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a new sweep must fail closed")
	runCategoryProductRecoveryUntilSweepDone(t, maintenance)

	page, err = index.ListCategoryProducts(t.Context(), namespace, child.UID, datastore.PageParams{First: 10})
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	require.NoError(t, raw.Query(
		"SELECT product_uid FROM category_products_by_category WHERE namespace=? AND category_uid=? AND shard=? AND creation_timestamp=? AND product_uid=?",
		namespace, child.UID, shard, product.CreationTimestamp, productUID,
	).WithContext(t.Context()).Scan(&productUID))
	err = raw.Query(
		"SELECT product_uid FROM category_products_by_product WHERE namespace=? AND product_uid=? AND category_uid=?",
		namespace, productUID, staleCategoryUID,
	).WithContext(t.Context()).Scan(&productUID)
	require.ErrorIs(t, err, gocql.ErrNotFound, "stale reverse membership must be removed")

	mismatchedStatus := json.RawMessage(`{"resolved":{"category":{"name":"` + child.Name + `","path":["wrong-root","` + child.Name + `"]}}}`)
	require.NoError(t, raw.Query(
		"UPDATE products_by_key SET status=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		string(mismatchedStatus), namespace, product.CreationTimestamp, productUID,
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
		"UPDATE products_by_key SET status=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		string(product.Status), namespace, product.CreationTimestamp, productUID,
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
