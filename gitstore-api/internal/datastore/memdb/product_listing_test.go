// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func createProductNamespace(t *testing.T, store datastore.Datastore, name, uid string) {
	t.Helper()
	require.NoError(t, store.CreateNamespace(context.Background(), &datastore.Namespace{
		UID: uid, Name: name, CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}))
}

func TestProductMutationRequiresCurrentNamespaceIdentity(t *testing.T) {
	store, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	const namespaceUID = "11111111-1111-4111-8111-111111111111"
	createProductNamespace(t, store, "shop", namespaceUID)
	product := &datastore.Product{
		UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop",
		NamespaceUID: "22222222-2222-4222-8222-222222222222", Name: "product",
		ResourceVersion: "1",
	}
	require.ErrorIs(t, store.CreateProduct(t.Context(), product), datastore.ErrConflict)

	product.NamespaceUID = namespaceUID
	require.NoError(t, store.CreateProduct(t.Context(), product))
	update := *product
	update.NamespaceUID = ""
	update.ResourceVersion = "2"
	require.NoError(t, store.UpdateProduct(t.Context(), &update, product.ResourceVersion))
	require.Empty(t, update.NamespaceUID, "an update must not mutate the caller")
	stored, err := store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, namespaceUID, stored.NamespaceUID)
	require.Equal(t, update.ResourceVersion, stored.ResourceVersion)
	update.NamespaceUID = "22222222-2222-4222-8222-222222222222"
	update.ResourceVersion = "3"
	require.ErrorIs(t, store.UpdateProduct(t.Context(), &update, stored.ResourceVersion), datastore.ErrConflict)
}

func productCursor(t *testing.T, store datastore.Datastore, product *datastore.Product) string {
	t.Helper()
	return productCursorWithScope(t, store, product, product.NamespaceUID)
}

func productCursorWithScope(t *testing.T, store datastore.Datastore, product *datastore.Product, namespaceUID string) string {
	t.Helper()
	provider, ok := store.(datastore.ProductCursorKeyProvider)
	require.True(t, ok)
	key, err := provider.ProductCursorKey(context.Background())
	require.NoError(t, err)
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)
	positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
	for shard := range positions {
		positions[shard] = datastore.ProductShardPosition{
			Shard: uint8(shard), CreationTimestamp: product.CreationTimestamp, UID: product.UID,
		}
	}
	return encodeProductPositions(t, codec, datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     namespaceUID,
	}, positions)
}

func encodeProductPositions(t *testing.T, codec *datastore.ProductCursorCodec, scope datastore.ProductCursorScope, positions []datastore.ProductShardPosition) string {
	t.Helper()
	cursor, err := codec.Encode(scope, positions)
	require.NoError(t, err)
	return cursor
}

func TestProductCursorKeyIsStablePerDatastoreInstance(t *testing.T) {
	first, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	second, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })

	firstProvider := first.(datastore.ProductCursorKeyProvider)
	key, err := firstProvider.ProductCursorKey(context.Background())
	require.NoError(t, err)
	require.Len(t, key, 32)
	expected := append([]byte(nil), key...)
	key[0] ^= 0xff
	again, err := firstProvider.ProductCursorKey(context.Background())
	require.NoError(t, err)
	require.Len(t, again, 32)
	require.Equal(t, expected, again)

	secondKey, err := second.(datastore.ProductCursorKeyProvider).ProductCursorKey(context.Background())
	require.NoError(t, err)
	require.NotEqual(t, again, secondKey)
}

func TestProductNamespaceUIDOrderIndexScopesAndOrders(t *testing.T) {
	store, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	products := []*datastore.Product{
		{UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop", NamespaceUID: "active", Name: "active-old", CreationTimestamp: created},
		{UID: "00000000-0000-0000-0000-000000000003", Namespace: "shop", NamespaceUID: "active", Name: "active-new", CreationTimestamp: created},
		{UID: "00000000-0000-0000-0000-000000000002", Namespace: "shop", NamespaceUID: "retired", Name: "retired", CreationTimestamp: created.Add(time.Second)},
	}
	for _, product := range products {
		require.NoError(t, store.CreateProduct(context.Background(), product))
	}

	txn := store.(*memdbDatastore).db.Txn(false)
	defer txn.Abort()
	it, err := txn.LowerBound("product", "namespace_uid_order", "shop", "active")
	require.NoError(t, err)
	var got []string
	for obj := it.Next(); obj != nil; obj = it.Next() {
		product := obj.(*datastore.Product)
		if product.Namespace != "shop" || product.NamespaceUID != "active" {
			break
		}
		got = append(got, product.UID)
	}
	require.Equal(t, []string{
		"00000000-0000-0000-0000-000000000003",
		"00000000-0000-0000-0000-000000000001",
	}, got)
}

func TestListProductsRequiresNamespace(t *testing.T) {
	store, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	product := &datastore.Product{
		UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop",
		NamespaceUID: "11111111-1111-4111-8111-111111111111", Name: "product", CreationTimestamp: created,
	}
	createProductNamespace(t, store, product.Namespace, product.NamespaceUID)
	require.NoError(t, store.CreateProduct(context.Background(), product))
	cursor := productCursor(t, store, product)
	for _, page := range []datastore.PageParams{
		{},
		{First: 1},
		{Last: 1, NamespaceUID: product.NamespaceUID},
		{First: 1, After: cursor},
		{Last: 1, Before: cursor},
	} {
		_, err = store.ListProducts(context.Background(), "", page)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	globalCursor := productCursorWithScope(t, store, product, "")
	_, err = store.ListProducts(context.Background(), product.Namespace, datastore.PageParams{First: 1, After: globalCursor})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestListProductsNamespaceUIDPaginationAndStaleCursor(t *testing.T) {
	store, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	activeNamespaceUID := "11111111-1111-4111-8111-111111111111"
	retiredNamespaceUID := "22222222-2222-4222-8222-222222222222"
	recreatedNamespaceUID := "33333333-3333-4333-8333-333333333333"
	retired := &datastore.Product{UID: "00000000-0000-0000-0000-000000000004", Namespace: "shop", NamespaceUID: retiredNamespaceUID, Name: "retired-new", CreationTimestamp: created.Add(time.Second)}
	createProductNamespace(t, store, "shop", retiredNamespaceUID)
	require.NoError(t, store.CreateProduct(context.Background(), retired))
	require.NoError(t, store.DeleteNamespace(context.Background(), retiredNamespaceUID))
	createProductNamespace(t, store, "shop", activeNamespaceUID)
	active := []*datastore.Product{
		{UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop", NamespaceUID: activeNamespaceUID, Name: "active-old", CreationTimestamp: created},
		{UID: "00000000-0000-0000-0000-000000000003", Namespace: "shop", NamespaceUID: activeNamespaceUID, Name: "active-new", CreationTimestamp: created},
		{UID: "00000000-0000-0000-0000-000000000002", Namespace: "shop", NamespaceUID: activeNamespaceUID, Name: "active-middle", CreationTimestamp: created},
	}
	for _, product := range active {
		require.NoError(t, store.CreateProduct(context.Background(), product))
	}

	first, err := store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 2, NamespaceUID: activeNamespaceUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{active[1], active[2]}, first.Items)
	require.True(t, first.HasNext)

	cursor := productCursor(t, store, active[2])
	_, err = store.ListProducts(context.Background(), "missing", datastore.PageParams{
		First: 1, NamespaceUID: activeNamespaceUID,
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = store.ListProducts(context.Background(), "missing", datastore.PageParams{
		First: 1, After: cursor,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	next, err := store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 2, After: cursor, NamespaceUID: activeNamespaceUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{active[0]}, next.Items)
	require.True(t, next.HasPrevious)
	require.False(t, next.HasNext)

	previous, err := store.ListProducts(context.Background(), "shop", datastore.PageParams{
		Last: 2, Before: productCursor(t, store, active[0]), NamespaceUID: activeNamespaceUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{active[1], active[2]}, previous.Items)
	require.True(t, previous.HasNext)
	require.False(t, previous.HasPrevious)

	_, err = store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 1, After: productCursorWithScope(t, store, active[2], recreatedNamespaceUID), NamespaceUID: activeNamespaceUID,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	_, err = store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 1, After: "not-a-cursor", NamespaceUID: activeNamespaceUID,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	legacy := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(
		"keyset|%s|%s|%s",
		activeNamespaceUID, active[2].CreationTimestamp.Format(time.RFC3339Nano), active[2].UID,
	)))
	_, err = store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 1, After: legacy, NamespaceUID: activeNamespaceUID,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	reverse, err := store.ListProducts(context.Background(), "shop", datastore.PageParams{
		Last: 1, Before: cursor, NamespaceUID: activeNamespaceUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{active[1]}, reverse.Items)
	require.True(t, reverse.HasNext)

	forward, err := store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 1, After: cursor, NamespaceUID: activeNamespaceUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{active[0]}, forward.Items)
	require.True(t, forward.HasPrevious)

	provider := store.(datastore.ProductCursorKeyProvider)
	key, err := provider.ProductCursorKey(context.Background())
	require.NoError(t, err)
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)
	positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
	for shard := range positions {
		positions[shard] = datastore.ProductShardPosition{
			Shard: uint8(shard), CreationTimestamp: active[2].CreationTimestamp, UID: active[2].UID,
		}
	}
	scope := datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     activeNamespaceUID,
	}
	shortCursor := encodeProductPositions(t, codec, scope, positions[:datastore.ProductCursorShardCount-1])
	_, err = store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 1, After: shortCursor, NamespaceUID: activeNamespaceUID,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	positions[datastore.ProductCursorShardCount-1].CreationTimestamp = positions[datastore.ProductCursorShardCount-1].CreationTimestamp.Add(time.Second)
	inconsistentCursor := encodeProductPositions(t, codec, scope, positions)
	_, err = store.ListProducts(context.Background(), "shop", datastore.PageParams{
		First: 1, After: inconsistentCursor, NamespaceUID: activeNamespaceUID,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}
