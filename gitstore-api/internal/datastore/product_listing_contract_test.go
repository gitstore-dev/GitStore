// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"context"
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

const (
	productListingNamespaceUID      = "11111111-1111-4111-8111-111111111111"
	productListingOtherNamespaceUID = "22222222-2222-4222-8222-222222222222"
)

func createProductListingNamespace(t *testing.T, store datastore.Datastore, name, uid string) {
	t.Helper()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uid, Name: name, CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}))
}

func productListCursor(t *testing.T, store datastore.Datastore, product *datastore.Product, namespaceUID string) string {
	return productListPageCursor(t, store, &datastore.PageCursor{CreatedAt: product.CreationTimestamp, ID: product.UID}, namespaceUID)
}

func productListPageCursor(t *testing.T, store datastore.Datastore, position *datastore.PageCursor, namespaceUID string) string {
	t.Helper()
	provider, ok := store.(datastore.ProductCursorKeyProvider)
	require.True(t, ok, "datastore must provide Product cursor signing keys")
	key, err := provider.ProductCursorKey(t.Context())
	require.NoError(t, err)
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)
	positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
	for shard := range positions {
		positions[shard] = datastore.ProductShardPosition{
			Shard: uint8(shard), CreationTimestamp: position.CreatedAt, UID: position.ID, Inclusive: position.Inclusive,
		}
	}
	cursor, err := codec.Encode(datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     namespaceUID,
	}, positions)
	require.NoError(t, err)
	return cursor
}

func TestProductListingOrderAndPaginationContract(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	createProductListingNamespace(t, store, "shop-other", productListingOtherNamespaceUID)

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
			UID: uid, Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", candidate),
			CreationTimestamp: created.Add(time.Duration(len(expected)%4) * time.Millisecond),
			Spec:              json.RawMessage(`{"payload":"` + strings.Repeat("x", 64<<10) + `"}`),
		}
		require.NoError(t, store.CreateProduct(t.Context(), product))
		expected = append(expected, product)
	}
	other := &datastore.Product{
		UID: "ffffffff-ffff-ffff-ffff-ffffffffffff", Namespace: "shop-other", NamespaceUID: productListingOtherNamespaceUID,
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
			page, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
				First: 7, After: cursor, NamespaceUID: productListingNamespaceUID,
			})
			require.NoError(t, err)
			require.Equal(t, len(got) > 0, page.HasPrevious)
			got = append(got, page.Items...)
			if !page.HasNext {
				break
			}
			require.Len(t, page.Items, 7)
			cursor = productListCursor(t, store, page.Items[len(page.Items)-1], productListingNamespaceUID)
		}
		require.Equal(t, expected, got)
	})

	t.Run("backward", func(t *testing.T) {
		var got []*datastore.Product
		cursor := ""
		for {
			page, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
				Last: 7, Before: cursor, NamespaceUID: productListingNamespaceUID,
			})
			require.NoError(t, err)
			require.Equal(t, len(got) > 0, page.HasNext)
			got = append(page.Items, got...)
			if !page.HasPrevious {
				break
			}
			require.Len(t, page.Items, 7)
			cursor = productListCursor(t, store, page.Items[0], productListingNamespaceUID)
		}
		require.Equal(t, expected, got)
	})

	t.Run("namespace required", func(t *testing.T) {
		for _, params := range []datastore.PageParams{
			{First: 1}, {Last: 1}, {First: 1, NamespaceUID: productListingNamespaceUID},
		} {
			page, err := store.ListProducts(t.Context(), "", params)
			require.Nil(t, page)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		}
	})

	t.Run("missing namespace and cursor validation", func(t *testing.T) {
		t.Run("empty", func(t *testing.T) {
			page, err := store.ListProducts(t.Context(), "missing", datastore.PageParams{First: 1})
			require.NoError(t, err)
			require.Empty(t, page.Items)
			require.False(t, page.HasNext)
			require.False(t, page.HasPrevious)
		})
		t.Run("wrong namespace scope", func(t *testing.T) {
			for _, params := range []datastore.PageParams{
				{First: 1, After: productListCursor(t, store, expected[0], productListingNamespaceUID)},
				{Last: 1, Before: productListCursor(t, store, expected[0], productListingNamespaceUID)},
			} {
				page, err := store.ListProducts(t.Context(), "missing", params)
				require.Nil(t, page)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			}
		})
		for _, namespace := range []string{"shop", "missing"} {
			t.Run(fmt.Sprintf("namespace=%q", namespace), func(t *testing.T) {
				for _, params := range []datastore.PageParams{{After: "invalid"}, {Last: 1, Before: "invalid"}, {First: -1}, {Last: -1}} {
					t.Run(fmt.Sprintf("invalid=%+v", params), func(t *testing.T) {
						_, err := store.ListProducts(t.Context(), namespace, params)
						require.ErrorIs(t, err, datastore.ErrInvalidArgument)
					})
				}
				t.Run("canceled", func(t *testing.T) {
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					_, err := store.ListProducts(ctx, namespace, datastore.PageParams{})
					require.ErrorIs(t, err, context.Canceled)
				})
			})
		}
	})

	t.Run("bounded hydration", func(t *testing.T) {
		result := testing.Benchmark(func(b *testing.B) {
			for b.Loop() {
				_, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
					First: 1, NamespaceUID: productListingNamespaceUID,
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
		require.Less(t, result.AllocedBytesPerOp(), int64(256<<10))
	})

	t.Run("resume after cursor row deletion", func(t *testing.T) {
		cursor := productListCursor(t, store, expected[10], productListingNamespaceUID)
		require.NoError(t, store.DeleteProduct(t.Context(), expected[10].UID))
		forward, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
			First: 3, After: cursor, NamespaceUID: productListingNamespaceUID,
		})
		require.NoError(t, err)
		require.Equal(t, expected[11:14], forward.Items)
		backward, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
			Last: 3, Before: cursor, NamespaceUID: productListingNamespaceUID,
		})
		require.NoError(t, err)
		require.Equal(t, expected[7:10], backward.Items)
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

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, err := memdb.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
			created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			products := make([]*datastore.Product, 3)
			for i := range products {
				products[i] = &datastore.Product{
					UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
					Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
					CreationTimestamp: created,
				}
				require.NoError(t, store.CreateProduct(t.Context(), products[i]))
			}
			createProductListingNamespace(t, store, "shop-other", productListingOtherNamespaceUID)
			require.NoError(t, store.CreateProduct(t.Context(), &datastore.Product{
				UID: "ffffffff-ffff-ffff-ffff-ffffffffffff", Namespace: "shop-other",
				NamespaceUID: productListingOtherNamespaceUID, Name: "other", CreationTimestamp: created,
			}))
			namespace, namespaceUID := "shop", productListingNamespaceUID
			cursor := productListCursor(t, store, products[tt.cursor], namespaceUID)
			if tt.deleted {
				require.NoError(t, store.DeleteProduct(t.Context(), products[tt.cursor].UID))
			}
			limit := tt.limit
			if limit == 0 {
				limit = 2
			}
			params := datastore.PageParams{
				First: limit, After: cursor, NamespaceUID: namespaceUID,
			}
			if tt.backward {
				params = datastore.PageParams{
					Last: limit, Before: cursor, NamespaceUID: namespaceUID,
				}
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
			if page.HasPrevious {
				require.NotNil(t, page.StartCursor)
			}
			if page.HasNext {
				require.NotNil(t, page.EndCursor)
			}
			if len(page.Items) == 0 && (page.HasNext || page.HasPrevious) {
				boundary := page.StartCursor
				resume := datastore.PageParams{Last: 1, NamespaceUID: namespaceUID}
				if tt.backward {
					boundary = page.EndCursor
					resume = datastore.PageParams{First: 1, NamespaceUID: namespaceUID}
				}
				resumeCursor := productListPageCursor(t, store, boundary, namespaceUID)
				if tt.backward {
					resume.After = resumeCursor
				} else {
					resume.Before = resumeCursor
				}
				resumed, err := store.ListProducts(t.Context(), namespace, resume)
				require.NoError(t, err)
				require.Len(t, resumed.Items, 1)
				// The resumed page must return the original live bound, or the
				// nearest live neighbour when the bound itself was deleted.
				wantUID := products[tt.cursor].UID
				if tt.deleted {
					wantUID = products[1].UID
				}
				require.Equal(t, wantUID, resumed.Items[0].UID)
			}
		})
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
			createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
			products := make([]*datastore.Product, 3)
			for i := range products {
				products[i] = &datastore.Product{
					UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
					Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
					CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				}
				require.NoError(t, store.CreateProduct(t.Context(), products[i]))
			}
			params := datastore.PageParams{First: tt.first, Last: tt.last, NamespaceUID: productListingNamespaceUID}
			if tt.after >= 0 {
				params.After = productListCursor(t, store, products[tt.after], productListingNamespaceUID)
			}
			if tt.before >= 0 {
				params.Before = productListCursor(t, store, products[tt.before], productListingNamespaceUID)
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
			if page.HasPrevious {
				require.NotNil(t, page.StartCursor)
			}
			if page.HasNext {
				require.NotNil(t, page.EndCursor)
			}
		})
	}
}

func TestProductListingCursorUsableInBothDirections(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	products := make([]*datastore.Product, 3)
	for i := range products {
		products[i] = &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
			Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		require.NoError(t, store.CreateProduct(t.Context(), products[i]))
	}
	for _, scope := range []struct {
		namespace, uid string
	}{
		{namespace: "shop", uid: productListingNamespaceUID},
	} {
		t.Run(fmt.Sprintf("namespace=%q", scope.namespace), func(t *testing.T) {
			edgePage, err := store.ListProducts(t.Context(), scope.namespace, datastore.PageParams{First: 2, NamespaceUID: scope.uid})
			require.NoError(t, err)
			require.Equal(t, products[:2], edgePage.Items)
			cursor := productListCursor(t, store, edgePage.Items[1], scope.uid)
			after, err := store.ListProducts(t.Context(), scope.namespace, datastore.PageParams{First: 1, After: cursor, NamespaceUID: scope.uid})
			require.NoError(t, err)
			require.Equal(t, products[2:], after.Items)
			before, err := store.ListProducts(t.Context(), scope.namespace, datastore.PageParams{Last: 1, Before: cursor, NamespaceUID: scope.uid})
			require.NoError(t, err)
			require.Equal(t, products[:1], before.Items)
		})
	}
}

func TestProductListingTerminalCursorResumesIncludingBound(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	created := time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
	products := make([]*datastore.Product, 3)
	for i := range products {
		products[i] = &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
			Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: created,
		}
		require.NoError(t, store.CreateProduct(t.Context(), products[i]))
	}
	encode := func(c *datastore.PageCursor) string {
		return productListPageCursor(t, store, c, productListingNamespaceUID)
	}
	for i, product := range products {
		cursor := productListCursor(t, store, product, productListingNamespaceUID)
		forward, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{First: 3, After: cursor, NamespaceUID: productListingNamespaceUID})
		require.NoError(t, err)
		if len(forward.Items) == 0 {
			require.True(t, forward.HasPrevious)
			back, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{Last: 1, Before: encode(forward.StartCursor), NamespaceUID: productListingNamespaceUID})
			require.NoError(t, err)
			require.Equal(t, products[i:i+1], back.Items)
			require.True(t, back.HasPrevious == (i > 0))
		}
		backward, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{Last: 3, Before: cursor, NamespaceUID: productListingNamespaceUID})
		require.NoError(t, err)
		if len(backward.Items) == 0 {
			require.True(t, backward.HasNext)
			next, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{First: 1, After: encode(backward.EndCursor), NamespaceUID: productListingNamespaceUID})
			require.NoError(t, err)
			require.Equal(t, products[i:i+1], next.Items)
		}
	}
}

func TestProductListingMixedBoundsResumeExactTuple(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	products := make([]*datastore.Product, 3)
	for i := range products {
		products[i] = &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
			Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		require.NoError(t, store.CreateProduct(t.Context(), products[i]))
	}
	for _, backward := range []bool{false, true} {
		for _, offset := range []int{0, 1} {
			t.Run(fmt.Sprintf("backward=%t/offset=%d", backward, offset), func(t *testing.T) {
				params := datastore.PageParams{
					First: 1, NamespaceUID: productListingNamespaceUID,
					After:  productListCursor(t, store, products[offset], productListingNamespaceUID),
					Before: productListCursor(t, store, products[offset+1], productListingNamespaceUID),
				}
				if backward {
					params.First, params.Last = 0, 1
				}
				page, err := store.ListProducts(t.Context(), "shop", params)
				require.NoError(t, err)
				require.Empty(t, page.Items)
				require.True(t, page.HasPrevious)
				require.Equal(t, backward, page.HasNext)
				require.NotNil(t, page.StartCursor)
				for _, direction := range []struct {
					cursor *datastore.PageCursor
					more   bool
					older  bool
					want   *datastore.Product
				}{
					{page.StartCursor, page.HasPrevious, false, products[offset]},
					{page.EndCursor, page.HasNext, true, products[offset+1]},
				} {
					if !direction.more {
						continue
					}
					require.NotNil(t, direction.cursor)
					encoded := productListPageCursor(t, store, direction.cursor, productListingNamespaceUID)
					next := datastore.PageParams{Last: 1, Before: encoded, NamespaceUID: productListingNamespaceUID}
					if direction.older {
						next = datastore.PageParams{First: 1, After: encoded, NamespaceUID: productListingNamespaceUID}
					}
					resumed, err := store.ListProducts(t.Context(), "shop", next)
					require.NoError(t, err)
					require.Equal(t, []*datastore.Product{direction.want}, resumed.Items)
				}
			})
		}
	}
}

func TestProductListingLastWinsOverFirst(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	products := make([]*datastore.Product, 3)
	for i := range products {
		products[i] = &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i),
			Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		}
		require.NoError(t, store.CreateProduct(t.Context(), products[i]))
	}
	page, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, Last: 2, NamespaceUID: productListingNamespaceUID,
	})
	require.NoError(t, err)
	require.Equal(t, products[1:], page.Items)
	require.False(t, page.HasNext)
	require.True(t, page.HasPrevious)
}

func TestProductListingRejectsEitherInvalidCursor(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	product := &datastore.Product{
		UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop", NamespaceUID: productListingNamespaceUID,
		CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	for _, scope := range []struct {
		namespace, uid string
	}{
		{namespace: "shop", uid: productListingNamespaceUID},
	} {
		t.Run(fmt.Sprintf("namespace=%q", scope.namespace), func(t *testing.T) {
			cursor := productListCursor(t, store, product, scope.uid)
			for _, params := range []datastore.PageParams{
				{First: 1, Before: "invalid"},
				{Last: 1, After: "invalid"},
				{First: 1, After: cursor, Before: "invalid"},
				{Last: 1, After: "invalid", Before: cursor},
			} {
				params.NamespaceUID = scope.uid
				_, err := store.ListProducts(t.Context(), scope.namespace, params)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			}
		})
	}
}

func TestProductListingBoundedWindowTruncation(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	products := make([]*datastore.Product, 5)
	for i := range products {
		products[i] = &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1),
			Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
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
		tt.params.NamespaceUID = productListingNamespaceUID
		tt.params.After = productListCursor(t, store, products[0], productListingNamespaceUID)
		tt.params.Before = productListCursor(t, store, products[4], productListingNamespaceUID)
		page, err := store.ListProducts(t.Context(), "shop", tt.params)
		require.NoError(t, err)
		require.Equal(t, []*datastore.Product{products[tt.want]}, page.Items)
		require.True(t, page.HasNext)
		require.True(t, page.HasPrevious)
	}
}

func TestProductListingSingleBoundWindowTruncation(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	createProductListingNamespace(t, store, "shop", productListingNamespaceUID)
	products := make([]*datastore.Product, 5)
	for i := range products {
		products[i] = &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1),
			Namespace: "shop", NamespaceUID: productListingNamespaceUID, Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 5-i, 0, time.UTC),
		}
		require.NoError(t, store.CreateProduct(t.Context(), products[i]))
	}
	for _, tt := range []struct {
		name        string
		params      datastore.PageParams
		cursor      *datastore.Product
		want        *datastore.Product
		hasNext     bool
		hasPrevious bool
	}{
		{
			name: "forward truncation", params: datastore.PageParams{First: 1},
			cursor: products[0], want: products[1],
			hasNext: true, hasPrevious: true,
		},
		{
			name: "backward truncation", params: datastore.PageParams{Last: 1},
			cursor: products[4], want: products[3],
			hasNext: true, hasPrevious: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.params.Last > 0 {
				tt.params.Before = productListCursor(t, store, tt.cursor, productListingNamespaceUID)
			} else {
				tt.params.After = productListCursor(t, store, tt.cursor, productListingNamespaceUID)
			}
			tt.params.NamespaceUID = productListingNamespaceUID
			page, err := store.ListProducts(t.Context(), "shop", tt.params)
			require.NoError(t, err)
			require.Equal(t, []*datastore.Product{tt.want}, page.Items)
			require.Equal(t, tt.hasNext, page.HasNext)
			require.Equal(t, tt.hasPrevious, page.HasPrevious)
		})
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
	oldUID := productListingNamespaceUID
	newUID := productListingOtherNamespaceUID
	createProductListingNamespace(t, store, "shop", oldUID)
	products := []*datastore.Product{
		{UID: "00000000-0000-0000-0000-000000000003", Namespace: "shop", NamespaceUID: oldUID, Name: "old-newest", CreationTimestamp: created.Add(2 * time.Second)},
		{UID: "00000000-0000-0000-0000-000000000002", Namespace: "shop", NamespaceUID: oldUID, Name: "old-older", CreationTimestamp: created.Add(time.Second)},
		{UID: "00000000-0000-0000-0000-000000000001", Namespace: "shop", NamespaceUID: newUID, Name: "new-only", CreationTimestamp: created.Add(3 * time.Second)},
	}
	for _, product := range products[:2] {
		require.NoError(t, store.CreateProduct(t.Context(), product))
	}

	oldPage, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, NamespaceUID: oldUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{products[0]}, oldPage.Items)
	require.True(t, oldPage.HasNext)

	cursor := productListCursor(t, store, oldPage.Items[0], oldUID)
	resumed, err := store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, After: cursor, NamespaceUID: oldUID,
	})
	require.NoError(t, err)
	require.Equal(t, []*datastore.Product{products[1]}, resumed.Items)

	newIncarnationCursor := productListCursor(t, store, products[2], newUID)
	_, err = store.ListProducts(t.Context(), "shop", datastore.PageParams{
		First: 1, After: newIncarnationCursor, NamespaceUID: oldUID,
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	require.NoError(t, store.DeleteNamespace(t.Context(), oldUID))
	createProductListingNamespace(t, store, "shop", newUID)
	require.NoError(t, store.CreateProduct(t.Context(), products[2]))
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
