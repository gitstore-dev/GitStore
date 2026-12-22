// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"fmt"
	"hash/fnv"
	"sort"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestScyllaProductListingReadsNamespaceUIDAuthorityAcrossAllShards(t *testing.T) {
	store, secondStore, session := newCoordinatedAlphaTestStores(t)
	namespaceUID := gocql.UUID(uuid.New())
	namespace := "authority-list-" + newID()[:8]
	created := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: namespaceUID.String(), Name: namespace,
	}))

	for shard := int8(0); shard < 64; shard++ {
		require.NoError(t, session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace_state='ACTIVE', fence_generation=1
			 WHERE namespace_uid=? AND shard=?`,
		).Bind(namespaceUID, shard).Exec())
	}

	type expectedProduct struct {
		uid  uuid.UUID
		name string
	}
	expected := make([]expectedProduct, 0, 64)
	for index := 0; index < 65; index++ {
		shard := int8(index % 64)
		var uid uuid.UUID
		for candidate := 0; ; candidate++ {
			uid = uuid.New()
			hash := fnv.New32a()
			_, _ = hash.Write([]byte(uid.String()))
			if int8(hash.Sum32()%64) == shard {
				break
			}
			require.Less(t, candidate, 10000, "failed to find a Product UID for shard %d", shard)
		}
		name := fmt.Sprintf("product-%02d", index)
		product := newProduct(namespace, name)
		product.UID, product.CreationTimestamp = uid.String(), created
		product.Generation, product.ResourceVersion, product.Body = 1, "1", name
		require.NoError(t, store.CreateProduct(t.Context(), product))
		expected = append(expected, expectedProduct{uid: uid, name: name})
	}
	ensureCertifiedProductCoverage(t, store, secondStore)
	sort.Slice(expected, func(i, j int) bool { return expected[i].uid.String() > expected[j].uid.String() })

	shards := make([]int8, 64)
	for shard := range shards {
		shards[shard] = int8(shard)
	}
	iter := session.Query(
		`SELECT DISTINCT namespace_uid,shard,namespace_state,fence_generation,lifecycle_operation_id
		 FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard IN ?`,
	).Bind(namespaceUID, shards).Iter()
	var fenceUID gocql.UUID
	var fenceShard int8
	var fenceState, fenceOperation string
	var fenceGeneration int64
	fenceCount := 0
	for iter.Scan(&fenceUID, &fenceShard, &fenceState, &fenceGeneration, &fenceOperation) {
		fenceCount++
	}
	require.NoError(t, iter.Close())
	require.Equal(t, 64, fenceCount, "fence reads must return one row per shard even when a shard has multiple Products")

	key, err := store.(datastore.ProductCursorKeyProvider).ProductCursorKey(t.Context())
	require.NoError(t, err)
	secondKey, err := secondStore.(datastore.ProductCursorKeyProvider).ProductCursorKey(t.Context())
	require.NoError(t, err)
	require.Equal(t, key, secondKey, "datastore instances must share cursor signing material")
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)
	scope := datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     namespaceUID.String(),
	}
	positionsAt := func(uid string, timestamp time.Time) []datastore.ProductShardPosition {
		positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
		for shard := range positions {
			positions[shard] = datastore.ProductShardPosition{
				Shard: uint8(shard), CreationTimestamp: timestamp, UID: uid,
			}
		}
		return positions
	}
	seen := make(map[string]bool, len(expected))
	actual := make([]string, 0, len(expected))
	cursor := ""
	for {
		page, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{
			First: 17, After: cursor, NamespaceUID: namespaceUID.String(),
		})
		require.NoError(t, err)
		for _, product := range page.Items {
			require.False(t, seen[product.UID], "duplicate Product %s", product.UID)
			require.Equal(t, namespaceUID.String(), product.NamespaceUID)
			seen[product.UID] = true
			actual = append(actual, product.UID)
		}
		if !page.HasNext {
			break
		}
		require.NotEmpty(t, page.Items)
		last := page.Items[len(page.Items)-1]
		cursor, err = codec.Encode(scope, positionsAt(last.UID, last.CreationTimestamp))
		require.NoError(t, err)
	}

	require.Len(t, seen, len(expected))
	for _, product := range expected {
		require.True(t, seen[product.uid.String()], "missing Product %s", product.uid)
	}
	expectedUIDs := make([]string, len(expected))
	for i, product := range expected {
		expectedUIDs[i] = product.uid.String()
	}
	require.Equal(t, expectedUIDs, actual, "listing must preserve timestamp/UID ordering")

	backwardSeen := make(map[string]bool, len(expected))
	backwardActual := make([]string, 0, len(expected))
	cursor = ""
	for {
		page, err := secondStore.ListProducts(t.Context(), namespace, datastore.PageParams{
			Last: 17, Before: cursor, NamespaceUID: namespaceUID.String(),
		})
		require.NoError(t, err)
		require.NotEmpty(t, page.Items)
		pageUIDs := make([]string, 0, len(page.Items))
		for _, product := range page.Items {
			require.False(t, backwardSeen[product.UID], "duplicate Product %s", product.UID)
			require.Equal(t, namespaceUID.String(), product.NamespaceUID)
			backwardSeen[product.UID] = true
			pageUIDs = append(pageUIDs, product.UID)
		}
		backwardActual = append(pageUIDs, backwardActual...)
		require.LessOrEqual(t, len(backwardActual), len(expected))
		if !page.HasPrevious {
			break
		}
		first := page.Items[0]
		cursor, err = codec.Encode(scope, positionsAt(first.UID, first.CreationTimestamp))
		require.NoError(t, err)
	}
	require.Equal(t, expectedUIDs, backwardActual, "backward pages must reconstruct exact listing order")
	require.Len(t, backwardSeen, len(expected))

	anchor := positionsAt(expectedUIDs[0], created)
	validCursor, err := codec.Encode(scope, anchor)
	require.NoError(t, err)
	continued, err := secondStore.ListProducts(t.Context(), namespace, datastore.PageParams{
		First: 1, After: validCursor, NamespaceUID: namespaceUID.String(),
	})
	require.NoError(t, err)
	require.Len(t, continued.Items, 1)
	require.Equal(t, expectedUIDs[1], continued.Items[0].UID)
	anchorCursor, err := codec.Encode(scope, positionsAt(expectedUIDs[32], created))
	require.NoError(t, err)
	for _, tc := range []struct {
		page datastore.PageParams
		want string
	}{
		{datastore.PageParams{First: 1, After: anchorCursor, NamespaceUID: namespaceUID.String()}, expectedUIDs[33]},
		{datastore.PageParams{Last: 1, Before: anchorCursor, NamespaceUID: namespaceUID.String()}, expectedUIDs[31]},
	} {
		page, err := secondStore.ListProducts(t.Context(), namespace, tc.page)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		require.Equal(t, tc.want, page.Items[0].UID)
	}

	wrongNamespace := scope
	wrongNamespace.NamespaceUID = uuid.NewString()
	wrongGeneration := scope
	wrongGeneration.SchemaGeneration++
	otherKey := append([]byte(nil), key...)
	otherKey[0] ^= 1
	otherCodec, err := datastore.NewProductCursorCodec(otherKey)
	require.NoError(t, err)
	wrongSignature, err := otherCodec.Encode(scope, anchor)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		scope  datastore.ProductCursorScope
		cursor string
	}{
		{name: "wrong namespace UID", scope: wrongNamespace},
		{name: "wrong generation", scope: wrongGeneration},
		{name: "malformed", cursor: "not-a-valid-cursor"},
		{name: "invalid signature", cursor: wrongSignature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			badCursor := tc.cursor
			if badCursor == "" {
				badCursor, err = codec.Encode(tc.scope, anchor)
				require.NoError(t, err)
			}
			_, err := secondStore.ListProducts(t.Context(), namespace, datastore.PageParams{
				First: 1, After: badCursor, NamespaceUID: namespaceUID.String(),
			})
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		})
	}

	implicitScope, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Equal(t, expectedUIDs[0], implicitScope.Items[0].UID,
		"namespace-name callers must still route through UID-scoped authority")
}

func TestScyllaProductListingRequiresNamespace(t *testing.T) {
	store, _, _ := newIsolatedTestStores(t)
	for _, page := range []datastore.PageParams{
		{First: 1}, {Last: 1}, {First: 1, NamespaceUID: uuid.NewString()},
	} {
		result, err := store.ListProducts(t.Context(), "", page)
		require.Nil(t, result)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}

func TestScyllaProductListingRejectsIncompleteNamespaceFences(t *testing.T) {
	store, _, session := newCoordinatedAlphaTestStores(t)
	namespaceUID := gocql.UUID(uuid.New())
	namespace := "authority-incomplete-" + newID()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: namespaceUID.String(), Name: namespace,
	}))
	ensureCertifiedProductCoverage(t, store)
	_, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{
		First: 1, NamespaceUID: namespaceUID.String(),
	})
	require.NoError(t, err)
	require.NoError(t, session.Query(
		`UPDATE products_by_namespace_uid_shard
		 SET namespace_state='RETIRING'
		 WHERE namespace_uid=? AND shard=?`,
	).Bind(namespaceUID, int8(63)).Exec())

	_, err = store.ListProducts(t.Context(), namespace, datastore.PageParams{
		First: 1, NamespaceUID: namespaceUID.String(),
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestScyllaProductListingAllowsIndependentNamespaceFenceGenerations(t *testing.T) {
	store, _, session := newCoordinatedAlphaTestStores(t)
	namespaceUID := gocql.UUID(uuid.New())
	namespace := "authority-generation-" + newID()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: namespaceUID.String(), Name: namespace,
	}))
	for shard := int8(0); shard < 64; shard++ {
		generation := int64(1)
		if shard == 63 {
			generation = 2
		}
		require.NoError(t, session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace_state='ACTIVE', fence_generation=?
			 WHERE namespace_uid=? AND shard=?`,
		).Bind(generation, namespaceUID, shard).Exec())
	}

	ensureCertifiedProductCoverage(t, store)
	_, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{
		First: 1, NamespaceUID: namespaceUID.String(),
	})
	require.NoError(t, err)
}

func TestScyllaProductCreateStoresAndPointReadsUseNamespaceUIDAuthority(t *testing.T) {
	store, _, session := newCoordinatedAlphaTestStores(t)
	namespaceUID := uuid.New()
	namespace := "authority-create-" + newID()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: namespaceUID.String(), Name: namespace,
	}))
	activateProductNamespaceFences(t, session, gocql.UUID(namespaceUID))

	product := newProduct(namespace, "authority-product")
	product.Generation = 1
	product.ResourceVersion = "1"
	product.Body = `{"source":"namespace-uid-authority"}`
	require.NoError(t, store.CreateProduct(t.Context(), product))

	shard := productNamespaceShardForTest(product.UID)
	var authority struct {
		NamespaceUID      gocql.UUID `db:"namespace_uid"`
		Shard             int8       `db:"shard"`
		Namespace         string     `db:"namespace"`
		CreationTimestamp time.Time  `db:"creation_timestamp"`
		UID               gocql.UUID `db:"uid"`
		Name              string     `db:"name"`
		ResourceVersion   string     `db:"resource_version"`
		Body              string     `db:"body"`
	}
	require.NoError(t, session.Query(
		`SELECT namespace_uid,shard,namespace,creation_timestamp,uid,name,resource_version,body
		 FROM products_by_namespace_uid_shard
		 WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?`,
	).Bind(namespaceUID, shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(
		&authority.NamespaceUID, &authority.Shard, &authority.Namespace, &authority.CreationTimestamp,
		&authority.UID, &authority.Name, &authority.ResourceVersion, &authority.Body,
	))
	require.Equal(t, namespaceUID.String(), authority.NamespaceUID.String())
	require.Equal(t, shard, authority.Shard)
	require.Equal(t, namespace, authority.Namespace)
	require.Equal(t, product.UID, authority.UID.String())
	require.Equal(t, product.Name, authority.Name)
	require.Equal(t, product.ResourceVersion, authority.ResourceVersion)
	require.Equal(t, product.Body, authority.Body)

	got, err := store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, product.Body, got.Body)
	require.Equal(t, namespaceUID.String(), got.NamespaceUID)
	updated := *got
	updated.Generation = 2
	updated.ResourceVersion = "2"
	updated.Body = `{"source":"updated-namespace-uid-authority"}`
	require.NoError(t, store.UpdateProduct(t.Context(), &updated, got.ResourceVersion))
	product = &updated
	got, err = store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, product.ResourceVersion, got.ResourceVersion)
	require.Equal(t, product.Body, got.Body)
	require.NoError(t, session.Query(
		`UPDATE products_by_namespace_uid_shard SET namespace_state='RETIRING'
		 WHERE namespace_uid=? AND shard=?`,
	).Bind(namespaceUID, shard).Exec())
	_, err = store.GetProduct(t.Context(), product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"point reads must fail closed while their Namespace shard fence is inactive")
	require.NoError(t, session.Query(
		`UPDATE products_by_namespace_uid_shard SET namespace_state='ACTIVE'
		 WHERE namespace_uid=? AND shard=?`,
	).Bind(namespaceUID, shard).Exec())

	byName, err := store.GetProductByName(t.Context(), namespace, product.Name)
	require.NoError(t, err)
	require.Equal(t, product.UID, byName.UID)

	for _, mismatch := range []struct {
		column string
		value  string
	}{
		{column: "name", value: "different-product"},
		{column: "namespace", value: "different-namespace"},
	} {
		t.Run("mismatched "+mismatch.column, func(t *testing.T) {
			original := product.Name
			if mismatch.column == "namespace" {
				original = namespace
			}
			statement := `UPDATE products_by_namespace_uid_shard SET ` + mismatch.column + `=?
				WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?`
			require.NoError(t, session.Query(statement).Bind(
				mismatch.value, namespaceUID, shard, product.CreationTimestamp, mustProductUUID(t, product.UID),
			).Exec())
			t.Cleanup(func() {
				require.NoError(t, session.Query(statement).Bind(
					original, namespaceUID, shard, product.CreationTimestamp, mustProductUUID(t, product.UID),
				).Exec())
			})

			_, err := store.GetProductByName(t.Context(), namespace, product.Name)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.NotErrorIs(t, err, datastore.ErrNotFound)
		})
	}

	for shard := int8(0); shard < 64; shard++ {
		require.NoError(t, session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace_state='ACTIVE',fence_generation=1
			 WHERE namespace_uid=? AND shard=?`,
		).Bind(namespaceUID, shard).Exec())
	}
	ensureCertifiedProductCoverage(t, store)
	page, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{
		First: 1, NamespaceUID: namespaceUID.String(),
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)
	require.Equal(t, product.ResourceVersion, page.Items[0].ResourceVersion)
	require.Equal(t, product.Body, page.Items[0].Body)

	applied, err := session.Query(
		`DELETE FROM products_by_namespace_uid_shard
		 WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?
		 IF resource_version=?`,
	).Bind(namespaceUID, shard, product.CreationTimestamp, mustProductUUID(t, product.UID), product.ResourceVersion).
		MapScanCAS(make(map[string]interface{}))
	require.NoError(t, err)
	require.True(t, applied)

	_, err = store.GetProduct(t.Context(), product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = store.GetProductByName(t.Context(), namespace, product.Name)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func productNamespaceShardForTest(uid string) int8 {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(uid))
	return int8(hash.Sum32() % 64)
}

func activateProductNamespaceFences(t *testing.T, session *gocql.Session, namespaceUID gocql.UUID) {
	t.Helper()
	for shard := int8(0); shard < 64; shard++ {
		require.NoError(t, session.Query(
			`UPDATE products_by_namespace_uid_shard SET namespace_state='ACTIVE',fence_generation=1
			 WHERE namespace_uid=? AND shard=?`,
		).Bind(namespaceUID, shard).Exec())
	}
}

func mustProductUUID(t *testing.T, value string) gocql.UUID {
	t.Helper()
	parsed, err := gocql.ParseUUID(value)
	require.NoError(t, err)
	return parsed
}
