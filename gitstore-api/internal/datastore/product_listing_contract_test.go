// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/stretchr/testify/require"
)

func productListCursor(product *datastore.Product) string {
	payload := fmt.Sprintf("keyset|%s|%s", product.CreationTimestamp.Format(time.RFC3339Nano), product.UID)
	if product.NamespaceUID != "" {
		payload = fmt.Sprintf("keyset|%s|%s|%s", product.NamespaceUID, product.CreationTimestamp.Format(time.RFC3339Nano), product.UID)
	}
	return base64.StdEncoding.EncodeToString([]byte(payload))
}

func TestProductListingOrderAndPaginationContract(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	// Most rows land in one production listing shard; the remainder span shards.
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var expected []*datastore.Product
	for candidate := 1; len(expected) < 80; candidate++ {
		uid := fmt.Sprintf("00000000-0000-0000-0000-%012x", candidate)
		hash := fnv.New32a()
		_, _ = hash.Write([]byte(uid))
		if len(expected) < 50 && hash.Sum32()%64 != 0 {
			continue
		}
		product := &datastore.Product{
			UID: uid, Namespace: "shop", Name: fmt.Sprintf("product-%d", candidate),
			CreationTimestamp: created.Add(time.Duration(len(expected)%4) * time.Millisecond),
			Spec:              json.RawMessage(`{"payload":"` + strings.Repeat("x", 64<<10) + `"}`),
		}
		require.NoError(t, store.CreateProduct(t.Context(), product))
		expected = append(expected, product)
	}
	other := &datastore.Product{
		UID: "ffffffff-ffff-ffff-ffff-ffffffffffff", Namespace: "shop-other",
		Name: "other", CreationTimestamp: created.Add(3 * time.Millisecond),
	}
	require.NoError(t, store.CreateProduct(t.Context(), other))
	sort.Slice(expected, func(i, j int) bool {
		if !expected[i].CreationTimestamp.Equal(expected[j].CreationTimestamp) {
			return expected[i].CreationTimestamp.After(expected[j].CreationTimestamp)
		}
		return expected[i].UID > expected[j].UID
	})

	t.Run("forward", func(t *testing.T) {
		var got []*datastore.Product
		cursor := ""
		for {
			page, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{First: 7, After: cursor})
			require.NoError(t, err)
			require.Equal(t, len(got) > 0, page.HasPrevious)
			got = append(got, page.Items...)
			if !page.HasNext {
				break
			}
			require.Len(t, page.Items, 7)
			cursor = productListCursor(page.Items[len(page.Items)-1])
		}
		require.Equal(t, expected, got)
	})

	t.Run("backward", func(t *testing.T) {
		var got []*datastore.Product
		cursor := ""
		for {
			page, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{Last: 7, Before: cursor})
			require.NoError(t, err)
			require.Equal(t, len(got) > 0, page.HasNext)
			got = append(page.Items, got...)
			if !page.HasPrevious {
				break
			}
			require.Len(t, page.Items, 7)
			cursor = productListCursor(page.Items[0])
		}
		require.Equal(t, expected, got)
	})

	t.Run("global pagination across namespaces", func(t *testing.T) {
		globalExpected := append([]*datastore.Product{other}, expected...)
		for _, backward := range []bool{false, true} {
			var got []*datastore.Product
			cursor := ""
			for {
				params := datastore.PageParams{First: 7, After: cursor}
				if backward {
					params = datastore.PageParams{Last: 7, Before: cursor}
				}
				page, err := store.ListProducts(t.Context(), "", params)
				require.NoError(t, err)
				require.NotEmpty(t, page.Items)
				if backward {
					require.Equal(t, len(got) > 0, page.HasNext)
					got = append(page.Items, got...)
					if !page.HasPrevious {
						break
					}
					require.Len(t, page.Items, 7)
					cursor = productListCursor(page.Items[0])
				} else {
					require.Equal(t, len(got) > 0, page.HasPrevious)
					got = append(got, page.Items...)
					if !page.HasNext {
						break
					}

					require.Len(t, page.Items, 7)
					cursor = productListCursor(page.Items[len(page.Items)-1])
				}
			}
			require.Equal(t, globalExpected, got)
		}
	})

	t.Run("missing namespace and cursor validation", func(t *testing.T) {
		page, err := store.ListProducts(t.Context(), "missing", datastore.PageParams{First: 1})
		require.NoError(t, err)
		require.Empty(t, page.Items)
		require.False(t, page.HasNext)
		require.False(t, page.HasPrevious)
		for _, params := range []datastore.PageParams{
			{First: 1, After: productListCursor(expected[0])},
			{Last: 1, Before: productListCursor(expected[0])},
		} {
			page, err := store.ListProducts(t.Context(), "missing", params)
			require.NoError(t, err)
			require.Empty(t, page.Items)
			require.False(t, page.HasNext)
			require.False(t, page.HasPrevious)
		}
		for _, namespace := range []string{"", "shop", "missing"} {
			for _, params := range []datastore.PageParams{{After: "invalid"}, {Last: 1, Before: "invalid"}, {First: -1}, {Last: -1}} {
				_, err := store.ListProducts(t.Context(), namespace, params)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := store.ListProducts(ctx, namespace, datastore.PageParams{})
			require.ErrorIs(t, err, context.Canceled)
		}
	})

	t.Run("bounded hydration", func(t *testing.T) {
		result := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				_, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{First: 1})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
		require.Less(t, result.AllocedBytesPerOp(), int64(256<<10))
	})

	t.Run("resume after cursor row deletion", func(t *testing.T) {
		cursor := productListCursor(expected[10])
		require.NoError(t, store.DeleteProduct(t.Context(), expected[10].UID))
		for _, namespace := range []string{"", "shop"} {
			forward, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{First: 3, After: cursor})
			require.NoError(t, err)
			require.Equal(t, expected[11:14], forward.Items)
			backward, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{Last: 3, Before: cursor})
			require.NoError(t, err)
			require.Equal(t, expected[7:10], backward.Items)
		}
	})
}

func TestProductListingCursorBoundaryFlags(t *testing.T) {
	tests := []struct {
		name        string
		cursor      int
		deleted     bool
		backward    bool
		limit       int
		want        []int
		hasNext     bool
		hasPrevious bool
	}{
		{name: "after newest", cursor: 0, want: []int{1, 2}, hasPrevious: true},
		{name: "after oldest", cursor: 2, hasPrevious: true},
		{name: "before newest", cursor: 0, backward: true, hasNext: true},
		{name: "before oldest", cursor: 2, backward: true, want: []int{0, 1}, hasNext: true},
		{name: "forward extra row", cursor: 0, limit: 1, want: []int{1}, hasNext: true, hasPrevious: true},
		{name: "backward extra row", cursor: 2, backward: true, limit: 1, want: []int{1}, hasNext: true, hasPrevious: true},
		{name: "after deleted newest", cursor: 0, deleted: true, want: []int{1, 2}},
		{name: "before deleted newest", cursor: 0, deleted: true, backward: true, hasNext: true},
		{name: "after deleted oldest", cursor: 2, deleted: true, hasPrevious: true},
		{name: "before deleted oldest", cursor: 2, deleted: true, backward: true, want: []int{0, 1}},
		{name: "after deleted interior", cursor: 1, deleted: true, want: []int{2}, hasPrevious: true},
		{name: "before deleted interior", cursor: 1, deleted: true, backward: true, want: []int{0}, hasNext: true},
	}

	for _, global := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("global=%t/%s", global, tt.name), func(t *testing.T) {
				store, err := memdb.New()
				require.NoError(t, err)
				t.Cleanup(func() { _ = store.Close() })
				created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				products := make([]*datastore.Product, 3)
				for i := range products {
					products[i] = &datastore.Product{
						UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
						Namespace: "shop", Name: fmt.Sprintf("product-%d", i),
						CreationTimestamp: created,
					}
					require.NoError(t, store.CreateProduct(t.Context(), products[i]))
				}
				if !global {
					require.NoError(t, store.CreateProduct(t.Context(), &datastore.Product{
						UID: "ffffffff-ffff-ffff-ffff-ffffffffffff", Namespace: "shop-other",
						Name: "other", CreationTimestamp: created,
					}))
				}
				cursor := productListCursor(products[tt.cursor])
				if tt.deleted {
					require.NoError(t, store.DeleteProduct(t.Context(), products[tt.cursor].UID))
				}
				limit := tt.limit
				if limit == 0 {
					limit = 2
				}
				params := datastore.PageParams{First: limit, After: cursor}
				if tt.backward {
					params = datastore.PageParams{Last: limit, Before: cursor}
				}
				namespace := "shop"
				if global {
					namespace = ""
				}
				page, err := store.ListProducts(t.Context(), namespace, params)
				require.NoError(t, err)
				var want []*datastore.Product
				for _, i := range tt.want {
					want = append(want, products[i])
				}
				require.Equal(t, want, append([]*datastore.Product(nil), page.Items...))
				require.Equal(t, tt.hasNext, page.HasNext, "HasNext")
				require.Equal(t, tt.hasPrevious, page.HasPrevious, "HasPrevious")
			})
		}
	}
}

func TestProductListingBothCursorBounds(t *testing.T) {
	tests := []struct {
		name                 string
		first, last          int
		after, before        int
		deleteIndex          int
		want                 []int
		hasNext, hasPrevious bool
	}{
		{name: "first before", first: 2, after: -1, before: 1, deleteIndex: -1, want: []int{0}},
		{name: "last after", last: 2, after: 1, before: -1, deleteIndex: -1, want: []int{2}, hasPrevious: true},
		{name: "forward both", first: 2, after: 0, before: 2, deleteIndex: -1, want: []int{1}, hasPrevious: true},
		{name: "backward both", last: 2, after: 0, before: 2, deleteIndex: -1, want: []int{1}, hasNext: true, hasPrevious: true},
		{name: "forward equal", first: 2, after: 1, before: 1, deleteIndex: -1, hasPrevious: true},
		{name: "backward equal", last: 2, after: 1, before: 1, deleteIndex: -1, hasNext: true, hasPrevious: true},
		{name: "forward reversed", first: 2, after: 2, before: 0, deleteIndex: -1, hasPrevious: true},
		{name: "backward reversed", last: 2, after: 2, before: 0, deleteIndex: -1, hasNext: true, hasPrevious: true},
		{name: "forward truncated", first: 1, after: -1, before: 2, deleteIndex: -1, want: []int{0}, hasNext: true},
		{name: "backward truncated", last: 1, after: 0, before: -1, deleteIndex: -1, want: []int{2}, hasPrevious: true},
		{name: "deleted after newest", last: 2, after: 0, before: -1, deleteIndex: 0, want: []int{1, 2}},
		{name: "deleted after newest in window", last: 2, after: 0, before: 2, deleteIndex: 0, want: []int{1}, hasNext: true},
		{name: "deleted after oldest", first: 2, after: 2, before: 0, deleteIndex: 2, hasPrevious: true},
		{name: "deleted before oldest in window", last: 2, after: 0, before: 2, deleteIndex: 2, want: []int{1}, hasPrevious: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := memdb.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			products := make([]*datastore.Product, 3)
			for i := range products {
				products[i] = &datastore.Product{
					UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
					Namespace: "shop", Name: fmt.Sprintf("product-%d", i),
					CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				}
				require.NoError(t, store.CreateProduct(t.Context(), products[i]))
			}
			params := datastore.PageParams{First: tt.first, Last: tt.last}
			if tt.after >= 0 {
				params.After = productListCursor(products[tt.after])
			}
			if tt.before >= 0 {
				params.Before = productListCursor(products[tt.before])
			}
			if tt.deleteIndex >= 0 {
				require.NoError(t, store.DeleteProduct(t.Context(), products[tt.deleteIndex].UID))
			}
			page, err := store.ListProducts(t.Context(), "shop", params)
			require.NoError(t, err)
			var want []*datastore.Product
			for _, i := range tt.want {
				want = append(want, products[i])
			}
			require.Equal(t, want, append([]*datastore.Product(nil), page.Items...))
			require.Equal(t, tt.hasNext, page.HasNext, "HasNext")
			require.Equal(t, tt.hasPrevious, page.HasPrevious, "HasPrevious")
		})
	}
}

func TestProductListingRejectsEitherInvalidCursor(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	valid := productListCursor(&datastore.Product{
		UID: "00000000-0000-0000-0000-000000000001", CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	badID := productListCursor(&datastore.Product{UID: "not-a-uuid", CreationTimestamp: time.Now()})
	for _, namespace := range []string{"shop", ""} {
		for _, params := range []datastore.PageParams{
			{First: 1, Before: "invalid"},
			{Last: 1, After: "invalid"},
			{First: 1, After: valid, Before: badID},
			{Last: 1, After: badID, Before: valid},
		} {
			_, err := store.ListProducts(t.Context(), namespace, params)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		}
	}
}

func TestProductListingBoundedWindowTruncation(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	products := make([]*datastore.Product, 5)
	for i := range products {
		products[i] = &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1),
			Namespace: "shop", Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 5-i, 0, time.UTC),
		}
		require.NoError(t, store.CreateProduct(t.Context(), products[i]))
	}
	for _, tt := range []struct {
		params datastore.PageParams
		want   int
	}{
		{datastore.PageParams{First: 1}, 1},
		{datastore.PageParams{Last: 1}, 3},
	} {
		tt.params.After = productListCursor(products[0])
		tt.params.Before = productListCursor(products[4])
		page, err := store.ListProducts(t.Context(), "shop", tt.params)
		require.NoError(t, err)
		require.Equal(t, []*datastore.Product{products[tt.want]}, page.Items)
		require.True(t, page.HasNext)
		require.True(t, page.HasPrevious)
	}
}

func TestProductNamespaceUIDAndMutationOperationIdentity(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	product := &datastore.Product{
		UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop", NamespaceUID: "namespace-incarnation-1",
		Name: "laptop", ResourceVersion: "1", MutationOperationID: "operation-create",
	}
	require.NoError(t, store.CreateProduct(t.Context(), product))

	stored, err := store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, product.NamespaceUID, stored.NamespaceUID)
	require.Equal(t, product.MutationOperationID, stored.MutationOperationID)

	update := *stored
	update.Body = "updated"
	update.ResourceVersion = "2"
	update.MutationOperationID = "operation-update"
	require.NoError(t, store.UpdateProduct(t.Context(), &update, stored.ResourceVersion))

	stored, err = store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, "namespace-incarnation-1", stored.NamespaceUID)
	require.Equal(t, "operation-update", stored.MutationOperationID)

	replay := *stored
	replay.Body = "conflicting replay"
	replay.ResourceVersion = "3"
	require.ErrorIs(t, store.UpdateProduct(t.Context(), &replay, stored.ResourceVersion), datastore.ErrConflict)

	rebound := *stored
	rebound.NamespaceUID = "namespace-incarnation-2"
	rebound.ResourceVersion = "3"
	rebound.MutationOperationID = "operation-rebind"
	require.ErrorIs(t, store.UpdateProduct(t.Context(), &rebound, stored.ResourceVersion), datastore.ErrConflict)

	storedAfterRejections, err := store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, stored, storedAfterRejections)
}

func TestProductListingBindsNamespaceUIDAndCursor(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	oldUID := "namespace-incarnation-1"
	newUID := "namespace-incarnation-2"
	products := []*datastore.Product{
		{UID: "00000000-0000-0000-0000-000000000003", Namespace: "shop", NamespaceUID: oldUID, Name: "old-newest", CreationTimestamp: created.Add(2 * time.Second)},
		{UID: "00000000-0000-0000-0000-000000000002", Namespace: "shop", NamespaceUID: oldUID, Name: "old-older", CreationTimestamp: created.Add(time.Second)},
		{UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop", NamespaceUID: newUID, Name: "new-only", CreationTimestamp: created.Add(3 * time.Second)},
	}
	for _, product := range products {
		require.NoError(t, store.CreateProduct(t.Context(), product))
	}

	oldPage, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, NamespaceUID: oldUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{products[0]}, oldPage.Items)
	require.True(t, oldPage.HasNext)

	cursor := productListCursor(oldPage.Items[0])
	resumed, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, After: cursor, NamespaceUID: oldUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{products[1]}, resumed.Items)

	_, err = store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, After: cursor, NamespaceUID: newUID,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	newPage, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, NamespaceUID: newUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{products[2]}, newPage.Items)
	require.False(t, newPage.HasNext)
}
