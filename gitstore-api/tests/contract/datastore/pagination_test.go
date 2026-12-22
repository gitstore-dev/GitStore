// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Pagination contract tests — verify keyset cursor-based pagination works
// correctly for all connection types (products, categories, collections,
// namespaces, repositories).

package datastore_contract_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"sort"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// encodeCursor creates an opaque keyset cursor for non-Product resources.
func encodeCursor(createdAt time.Time, id string) string {
	payload := fmt.Sprintf("keyset|%s|%s", createdAt.Format(time.RFC3339Nano), id)
	return base64.StdEncoding.EncodeToString([]byte(payload))
}

func productPaginationNamespace(t *testing.T, ds datastore.Datastore) *datastore.Namespace {
	t.Helper()
	namespace := newNamespace(datastore.NamespaceTierUser)
	require.NoError(t, ds.CreateNamespace(t.Context(), namespace))
	return namespace
}

func productPaginationCursor(t *testing.T, ds datastore.Datastore, namespace *datastore.Namespace, page *datastore.PageResult[datastore.Product], edge int) string {
	t.Helper()
	provider, ok := ds.(datastore.ProductCursorKeyProvider)
	require.True(t, ok)
	key, err := provider.ProductCursorKey(t.Context())
	require.NoError(t, err)
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)
	connection, err := resolver.BuildProductConnection(page, codec, datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     namespace.UID,
	})
	require.NoError(t, err)
	require.Greater(t, len(connection.Edges), edge)
	return connection.Edges[edge].Cursor
}

// RunPaginationSuite exercises keyset pagination across all list operations.
// ds is the datastore under test. Each sub-test uses a unique namespace so
// sub-tests are isolated against a shared backend (ScyllaDB) and do not
// require a fresh in-memory store per run.
func RunPaginationSuite(t *testing.T, ds datastore.Datastore) {
	t.Helper()

	t.Run("Products/BoundedPagination", func(t *testing.T) {
		namespace := productPaginationNamespace(t, ds)
		ns := namespace.Name
		created := time.Now().UTC().Truncate(time.Millisecond)
		for i := range datastore.MaxProductPageSize + 1 {
			product := newProductInNS(ns)
			product.NamespaceUID = namespace.UID
			product.CreationTimestamp = created.Add(time.Duration(i) * time.Millisecond)
			require.NoError(t, ds.CreateProduct(t.Context(), product))
		}
		for _, size := range []int{datastore.MaxProductPageSize, datastore.MaxProductPageSize + 1, math.MaxInt32, math.MaxInt} {
			for _, backward := range []bool{false, true} {
				t.Run(fmt.Sprintf("size=%d/backward=%t", size, backward), func(t *testing.T) {
					page := datastore.PageParams{First: size}
					if backward {
						page = datastore.PageParams{Last: size}
					}
					result, err := ds.ListProducts(t.Context(), ns, page)
					require.NoError(t, err)
					require.Len(t, result.Items, datastore.MaxProductPageSize)
					assert.Equal(t, !backward, result.HasNext)
					assert.Equal(t, backward, result.HasPrevious)
				})
			}
		}
		for _, size := range []int{-1, math.MinInt32, math.MinInt} {
			for _, page := range []datastore.PageParams{{First: size}, {Last: size}, {First: size, Last: 1}, {First: 1, Last: size}} {
				_, err := ds.ListProducts(t.Context(), ns, page)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			}
		}
		result, err := ds.ListProducts(t.Context(), ns, datastore.PageParams{})
		require.NoError(t, err)
		require.Len(t, result.Items, datastore.DefaultPageSize)
		assert.True(t, result.HasNext)
	})

	t.Run("Products/ForwardPagination", func(t *testing.T) {
		ctx := context.Background()
		namespace := productPaginationNamespace(t, ds)
		ns := namespace.Name

		products := make([]*datastore.Product, 5)
		for i := range 5 {
			products[i] = newProductInNS(ns)
			products[i].NamespaceUID = namespace.UID
			products[i].CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateProduct(ctx, products[i]))
		}

		page1, err := ds.ListProducts(ctx, ns, datastore.PageParams{First: 2})
		require.NoError(t, err)
		require.Len(t, page1.Items, 2)
		assert.True(t, page1.HasNext)
		assert.False(t, page1.HasPrevious)
		assert.Equal(t, []string{products[4].UID, products[3].UID}, []string{page1.Items[0].UID, page1.Items[1].UID})

		assert.True(t, page1.Items[0].CreationTimestamp.After(page1.Items[1].CreationTimestamp) ||
			page1.Items[0].CreationTimestamp.Equal(page1.Items[1].CreationTimestamp))

		cursor := productPaginationCursor(t, ds, namespace, page1, 1)
		page2, err := ds.ListProducts(ctx, ns, datastore.PageParams{First: 2, After: cursor})
		require.NoError(t, err)
		require.Len(t, page2.Items, 2)
		assert.True(t, page2.HasNext)
		assert.True(t, page2.HasPrevious)
		assert.Equal(t, []string{products[2].UID, products[1].UID}, []string{page2.Items[0].UID, page2.Items[1].UID})

		assert.True(t, page1.Items[1].CreationTimestamp.After(page2.Items[0].CreationTimestamp) ||
			(page1.Items[1].CreationTimestamp.Equal(page2.Items[0].CreationTimestamp) &&
				page1.Items[1].UID > page2.Items[0].UID))

		cursor2 := productPaginationCursor(t, ds, namespace, page2, 1)
		page3, err := ds.ListProducts(ctx, ns, datastore.PageParams{First: 2, After: cursor2})
		require.NoError(t, err)
		require.Len(t, page3.Items, 1)
		assert.Equal(t, products[0].UID, page3.Items[0].UID)
		assert.False(t, page3.HasNext)
		assert.True(t, page3.HasPrevious)

		backwardCursor := productPaginationCursor(t, ds, namespace, page2, 0)
		backward, err := ds.ListProducts(ctx, ns, datastore.PageParams{Last: 2, Before: backwardCursor})
		require.NoError(t, err)
		require.Len(t, backward.Items, 2)
		assert.Equal(t, []string{products[4].UID, products[3].UID}, []string{backward.Items[0].UID, backward.Items[1].UID})
		reverseCursor := productPaginationCursor(t, ds, namespace, backward, 1)
		forward, err := ds.ListProducts(ctx, ns, datastore.PageParams{First: 2, After: reverseCursor})
		require.NoError(t, err)
		require.Len(t, forward.Items, 2)
		assert.Equal(t, []string{products[2].UID, products[1].UID}, []string{forward.Items[0].UID, forward.Items[1].UID})
	})

	t.Run("Products/BackwardPagination", func(t *testing.T) {
		ctx := context.Background()
		namespace := productPaginationNamespace(t, ds)
		ns := namespace.Name

		for i := range 5 {
			p := newProductInNS(ns)
			p.NamespaceUID = namespace.UID
			p.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateProduct(ctx, p))
		}

		result, err := ds.ListProducts(ctx, ns, datastore.PageParams{Last: 2})
		require.NoError(t, err)
		require.Len(t, result.Items, 2)
		assert.False(t, result.HasNext)
		assert.True(t, result.HasPrevious)

		assert.True(t, result.Items[0].CreationTimestamp.After(result.Items[1].CreationTimestamp) ||
			result.Items[0].CreationTimestamp.Equal(result.Items[1].CreationTimestamp))
	})

	t.Run("Products/BackwardWithBefore", func(t *testing.T) {
		ctx := context.Background()
		namespace := productPaginationNamespace(t, ds)
		ns := namespace.Name

		for i := range 5 {
			p := newProductInNS(ns)
			p.NamespaceUID = namespace.UID
			p.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateProduct(ctx, p))
		}

		page1, err := ds.ListProducts(ctx, ns, datastore.PageParams{First: 3})
		require.NoError(t, err)
		require.Len(t, page1.Items, 3)

		startCursor := productPaginationCursor(t, ds, namespace, page1, 2)
		backward, err := ds.ListProducts(ctx, ns, datastore.PageParams{Last: 2, Before: startCursor})
		require.NoError(t, err)
		require.Len(t, backward.Items, 2)
		assert.Equal(t, []string{page1.Items[0].UID, page1.Items[1].UID}, []string{backward.Items[0].UID, backward.Items[1].UID})
		assert.True(t, backward.HasNext)
	})

	t.Run("CategoryTaxonomies/ForwardPagination", func(t *testing.T) {
		ctx := context.Background()
		ns := "test-" + newID()[:8]

		for i := range 4 {
			c := newCategoryTaxonomyInNS(ns)
			c.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))
		}

		page1, err := ds.ListCategoryTaxonomies(ctx, ns, datastore.PageParams{First: 2})
		require.NoError(t, err)
		assert.Len(t, page1.Items, 2)
		assert.True(t, page1.HasNext)
		assert.False(t, page1.HasPrevious)

		cursor := encodeCursor(page1.Items[1].CreationTimestamp, page1.Items[1].UID)
		page2, err := ds.ListCategoryTaxonomies(ctx, ns, datastore.PageParams{First: 2, After: cursor})
		require.NoError(t, err)
		assert.Len(t, page2.Items, 2)
		assert.False(t, page2.HasNext)
		assert.True(t, page2.HasPrevious)
	})

	t.Run("CategoryTaxonomies/BackwardPagination", func(t *testing.T) {
		ctx := context.Background()
		ns := "test-" + newID()[:8]

		for i := range 4 {
			c := newCategoryTaxonomyInNS(ns)
			c.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))
		}

		result, err := ds.ListCategoryTaxonomies(ctx, ns, datastore.PageParams{Last: 2})
		require.NoError(t, err)
		assert.Len(t, result.Items, 2)
		assert.False(t, result.HasNext)
		assert.True(t, result.HasPrevious)
	})

	t.Run("CategoryTaxonomies/BackwardWithBefore", func(t *testing.T) {
		ctx := context.Background()
		ns := "test-" + newID()[:8]

		for i := range 5 {
			c := newCategoryTaxonomyInNS(ns)
			c.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))
		}

		page1, err := ds.ListCategoryTaxonomies(ctx, ns, datastore.PageParams{First: 3})
		require.NoError(t, err)
		require.Len(t, page1.Items, 3)

		beforeCursor := encodeCursor(page1.Items[2].CreationTimestamp, page1.Items[2].UID)
		backward, err := ds.ListCategoryTaxonomies(ctx, ns, datastore.PageParams{Last: 2, Before: beforeCursor})
		require.NoError(t, err)
		assert.Len(t, backward.Items, 2)
		assert.True(t, backward.HasNext)
	})

	t.Run("CategoryTaxonomies/EmptyResult", func(t *testing.T) {
		ctx := context.Background()
		ns := "test-" + newID()[:8]

		result, err := ds.ListCategoryTaxonomies(ctx, ns, datastore.PageParams{First: 10})
		require.NoError(t, err)
		assert.Empty(t, result.Items)
		assert.False(t, result.HasNext)
		assert.False(t, result.HasPrevious)
	})

	t.Run("Collections/ForwardPagination", func(t *testing.T) {
		ctx := context.Background()
		ns := "pag-coll-" + newID()[:8]

		base := time.Now().Add(24 * time.Hour)
		items := make([]*datastore.Collection, 4)
		for i := range 4 {
			items[i] = newCollection()
			items[i].Namespace = ns
			items[i].CreationTimestamp = base.Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateCollection(ctx, items[i]))
		}

		cursor := encodeCursor(items[2].CreationTimestamp, items[2].UID)
		page2, err := ds.ListCollections(ctx, ns, datastore.PageParams{First: 10, After: cursor})
		require.NoError(t, err)
		assert.True(t, page2.HasPrevious)
		ids := make(map[string]bool, len(page2.Items))
		for _, it := range page2.Items {
			ids[it.UID] = true
		}
		assert.True(t, ids[items[1].UID], "expected items[1] in page")
		assert.True(t, ids[items[0].UID], "expected items[0] in page")
	})

	t.Run("Collections/BackwardPagination", func(t *testing.T) {
		ctx := context.Background()
		ns := "pag-coll-bwd-" + newID()[:8]

		for i := range 4 {
			c := newCollection()
			c.Namespace = ns
			c.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateCollection(ctx, c))
		}

		result, err := ds.ListCollections(ctx, ns, datastore.PageParams{Last: 2})
		require.NoError(t, err)
		assert.Len(t, result.Items, 2)
		assert.False(t, result.HasNext)
		assert.True(t, result.HasPrevious)
	})

	t.Run("Namespaces/ForwardPagination", func(t *testing.T) {
		ctx := context.Background()

		base := time.Now().Add(24 * time.Hour)
		nss := make([]*datastore.Namespace, 4)
		for i := range 4 {
			nss[i] = newNamespace(datastore.NamespaceTierUser)
			nss[i].CreationTimestamp = base.Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateNamespace(ctx, nss[i]))
		}

		// Cursor at nss[2] (third-newest): verify nss[1] and nss[0] appear in the page.
		// Global-table tests share state across -count runs, so we check membership by ID
		// rather than exact length to avoid counting pre-existing rows from earlier runs.
		cursor := encodeCursor(nss[2].CreationTimestamp, nss[2].UID)
		page2, err := ds.ListNamespaces(ctx, datastore.PageParams{First: 10, After: cursor})
		require.NoError(t, err)
		assert.True(t, page2.HasPrevious)
		ids := make(map[string]bool, len(page2.Items))
		for _, ns := range page2.Items {
			ids[ns.UID] = true
		}
		assert.True(t, ids[nss[1].UID], "expected nss[1] in page")
		assert.True(t, ids[nss[0].UID], "expected nss[0] in page")
	})

	t.Run("Namespaces/BackwardPagination", func(t *testing.T) {
		ctx := context.Background()

		for i := range 4 {
			ns := newNamespace(datastore.NamespaceTierUser)
			ns.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateNamespace(ctx, ns))
		}

		result, err := ds.ListNamespaces(ctx, datastore.PageParams{Last: 2})
		require.NoError(t, err)
		assert.Len(t, result.Items, 2)
		assert.False(t, result.HasNext)
		assert.True(t, result.HasPrevious)
	})

	t.Run("Namespaces/CrossBucketPagination", func(t *testing.T) {
		ctx := context.Background()
		nss := []*datastore.Namespace{
			newNamespace(datastore.NamespaceTierUser),
			newNamespace(datastore.NamespaceTierUser),
			newNamespace(datastore.NamespaceTierUser),
		}
		nss[0].CreationTimestamp = time.Date(2026, time.January, 15, 12, 0, 0, 0, time.UTC)
		nss[1].CreationTimestamp = time.Date(2026, time.February, 15, 12, 0, 0, 0, time.UTC)
		nss[2].CreationTimestamp = time.Date(2026, time.March, 15, 12, 0, 0, 0, time.UTC)
		for _, namespace := range nss {
			namespace.UpdateTimestamp = namespace.CreationTimestamp
			require.NoError(t, ds.CreateNamespace(ctx, namespace))
		}

		afterMarch := encodeCursor(nss[2].CreationTimestamp, nss[2].UID)
		forward, err := ds.ListNamespaces(ctx, datastore.PageParams{First: 100, After: afterMarch})
		require.NoError(t, err)
		forwardIDs := make(map[string]bool, len(forward.Items))
		for _, namespace := range forward.Items {
			forwardIDs[namespace.UID] = true
		}
		assert.True(t, forwardIDs[nss[1].UID], "expected February namespace after March cursor")
		assert.True(t, forwardIDs[nss[0].UID], "expected January namespace after March cursor")

		beforeJanuary := encodeCursor(nss[0].CreationTimestamp, nss[0].UID)
		backward, err := ds.ListNamespaces(ctx, datastore.PageParams{Last: 100, Before: beforeJanuary})
		require.NoError(t, err)
		backwardIDs := make(map[string]bool, len(backward.Items))
		for _, namespace := range backward.Items {
			backwardIDs[namespace.UID] = true
		}
		assert.True(t, backwardIDs[nss[1].UID], "expected February namespace before January cursor")
		assert.True(t, backwardIDs[nss[2].UID], "expected March namespace before January cursor")
	})

	t.Run("Namespaces/ThreeMonthForwardBackwardWithEmptyBucket", func(t *testing.T) {
		ctx := context.Background()
		timestamps := threeMonthPaginationTimestamps()
		namespaces := make([]*datastore.Namespace, len(timestamps))
		for i, timestamp := range timestamps {
			namespaces[i] = newNamespace(datastore.NamespaceTierUser)
			namespaces[i].CreationTimestamp = timestamp
			namespaces[i].UpdateTimestamp = timestamp
			require.NoError(t, ds.CreateNamespace(ctx, namespaces[i]))
		}
		expected := sortedNamespaceIDs(namespaces)

		forward, err := ds.ListNamespaces(ctx, datastore.PageParams{
			First: 100,
			After: encodeCursor(namespaces[0].CreationTimestamp, namespaces[0].UID),
		})
		require.NoError(t, err)
		assert.Equal(t, expected[1:], namespaceTargetIDs(forward.Items, expected))

		oldest := namespaces[len(namespaces)-1]
		backward, err := ds.ListNamespaces(ctx, datastore.PageParams{
			Last:   100,
			Before: encodeCursor(oldest.CreationTimestamp, oldest.UID),
		})
		require.NoError(t, err)
		assert.Equal(t, expected[:len(expected)-1], namespaceTargetIDs(backward.Items, expected))
	})

	t.Run("Repositories/ForwardPagination", func(t *testing.T) {
		ctx := context.Background()

		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		for i := range 5 {
			r := newRepository(ns.Name)
			r.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateRepository(ctx, r))
		}

		page1, err := ds.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{First: 2})
		require.NoError(t, err)
		assert.Len(t, page1.Items, 2)
		assert.True(t, page1.HasNext)
		assert.False(t, page1.HasPrevious)

		// Results should be newest first
		assert.True(t, page1.Items[0].CreationTimestamp.After(page1.Items[1].CreationTimestamp) ||
			page1.Items[0].CreationTimestamp.Equal(page1.Items[1].CreationTimestamp))

		cursor := encodeCursor(page1.Items[1].CreationTimestamp, page1.Items[1].UID)
		page2, err := ds.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{First: 2, After: cursor})
		require.NoError(t, err)
		assert.Len(t, page2.Items, 2)
		assert.True(t, page2.HasNext)
		assert.True(t, page2.HasPrevious)

		cursor2 := encodeCursor(page2.Items[1].CreationTimestamp, page2.Items[1].UID)
		page3, err := ds.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{First: 2, After: cursor2})
		require.NoError(t, err)
		assert.Len(t, page3.Items, 1)
		assert.False(t, page3.HasNext)
		assert.True(t, page3.HasPrevious)
	})

	t.Run("Repositories/BackwardPagination", func(t *testing.T) {
		ctx := context.Background()

		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		for i := range 5 {
			r := newRepository(ns.Name)
			r.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateRepository(ctx, r))
		}

		// last:2 without before — oldest 2
		result, err := ds.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{Last: 2})
		require.NoError(t, err)
		assert.Len(t, result.Items, 2)
		assert.False(t, result.HasNext)
		assert.True(t, result.HasPrevious)
	})

	t.Run("Repositories/BackwardWithBefore", func(t *testing.T) {
		ctx := context.Background()

		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		repos := make([]*datastore.Repository, 5)
		for i := range 5 {
			repos[i] = newRepository(ns.Name)
			repos[i].CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateRepository(ctx, repos[i]))
		}

		// Get page to find a mid-point cursor
		page1, err := ds.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{First: 3})
		require.NoError(t, err)
		require.Len(t, page1.Items, 3)

		// Go backward from the 3rd item
		beforeCursor := encodeCursor(page1.Items[2].CreationTimestamp, page1.Items[2].UID)
		backward, err := ds.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{Last: 2, Before: beforeCursor})
		require.NoError(t, err)
		assert.Len(t, backward.Items, 2)
		assert.True(t, backward.HasNext) // items exist after the before cursor
	})

	t.Run("Repositories/IsolatedByNamespace", func(t *testing.T) {
		ctx := context.Background()

		ns1 := newNamespace(datastore.NamespaceTierUser)
		ns2 := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns1))
		require.NoError(t, ds.CreateNamespace(ctx, ns2))

		// 3 repos in ns1, 2 in ns2
		for range 3 {
			require.NoError(t, ds.CreateRepository(ctx, newRepository(ns1.Name)))
		}
		for range 2 {
			require.NoError(t, ds.CreateRepository(ctx, newRepository(ns2.Name)))
		}

		r1, err := ds.ListRepositoriesByNamespace(ctx, ns1.Name, datastore.PageParams{})
		require.NoError(t, err)
		assert.Len(t, r1.Items, 3)

		r2, err := ds.ListRepositoriesByNamespace(ctx, ns2.Name, datastore.PageParams{})
		require.NoError(t, err)
		assert.Len(t, r2.Items, 2)
	})

	t.Run("Repositories/ThreeMonthNamespaceScopedForwardBackwardWithEmptyBucket", func(t *testing.T) {
		ctx := context.Background()
		namespace := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, namespace))

		timestamps := threeMonthPaginationTimestamps()
		repositories := make([]*datastore.Repository, len(timestamps))
		for i, timestamp := range timestamps {
			repositories[i] = newRepository(namespace.Name)
			repositories[i].CreationTimestamp = timestamp
			repositories[i].UpdateTimestamp = timestamp
			require.NoError(t, ds.CreateRepository(ctx, repositories[i]))
		}
		expected := sortedRepositoryIDs(repositories)

		forward, err := ds.ListRepositoriesByNamespace(ctx, namespace.Name, datastore.PageParams{
			First: 100,
			After: encodeCursor(repositories[0].CreationTimestamp, repositories[0].UID),
		})
		require.NoError(t, err)
		assert.Equal(t, expected[1:], repositoryTargetIDs(forward.Items, expected))

		oldest := repositories[len(repositories)-1]
		backward, err := ds.ListRepositoriesByNamespace(ctx, namespace.Name, datastore.PageParams{
			Last:   100,
			Before: encodeCursor(oldest.CreationTimestamp, oldest.UID),
		})
		require.NoError(t, err)
		assert.Equal(t, expected[:len(expected)-1], repositoryTargetIDs(backward.Items, expected))
	})

	t.Run("Repositories/ThreeMonthGlobalForwardBackwardWithEmptyBucket", func(t *testing.T) {
		ctx := context.Background()
		global, ok := ds.(datastore.GlobalRepositoryLister)
		require.True(t, ok, "%T must implement datastore.GlobalRepositoryLister", ds)

		namespace := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, namespace))
		timestamps := threeMonthPaginationTimestamps()
		repositories := make([]*datastore.Repository, len(timestamps))
		for i, timestamp := range timestamps {
			repositories[i] = newRepository(namespace.Name)
			repositories[i].CreationTimestamp = timestamp
			repositories[i].UpdateTimestamp = timestamp
			require.NoError(t, ds.CreateRepository(ctx, repositories[i]))
		}
		expected := sortedRepositoryIDs(repositories)

		forward, err := global.ListRepositories(ctx, datastore.PageParams{
			First: 100,
			After: encodeCursor(repositories[0].CreationTimestamp, repositories[0].UID),
		})
		require.NoError(t, err)
		assert.Equal(t, expected[1:], repositoryTargetIDs(forward.Items, expected))

		oldest := repositories[len(repositories)-1]
		backward, err := global.ListRepositories(ctx, datastore.PageParams{
			Last:   100,
			Before: encodeCursor(oldest.CreationTimestamp, oldest.UID),
		})
		require.NoError(t, err)
		assert.Equal(t, expected[:len(expected)-1], repositoryTargetIDs(backward.Items, expected))
	})

	t.Run("EmptyResult/Products", func(t *testing.T) {
		ns := productPaginationNamespace(t, ds).Name
		result, err := ds.ListProducts(context.Background(), ns, datastore.PageParams{First: 10})
		require.NoError(t, err)
		assert.Empty(t, result.Items)
		assert.False(t, result.HasNext)
		assert.False(t, result.HasPrevious)
	})

	t.Run("EmptyResult/Repositories", func(t *testing.T) {
		ctx := context.Background()
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		result, err := ds.ListRepositoriesByNamespace(ctx, ns.Name, datastore.PageParams{First: 10})
		require.NoError(t, err)
		assert.Empty(t, result.Items)
		assert.False(t, result.HasNext)
		assert.False(t, result.HasPrevious)
	})

	t.Run("Ordering/NewestFirst", func(t *testing.T) {
		ctx := context.Background()
		namespace := productPaginationNamespace(t, ds)
		ns := namespace.Name

		for i := range 5 {
			p := newProductInNS(ns)
			p.NamespaceUID = namespace.UID
			p.CreationTimestamp = time.Now().Add(time.Duration(i) * time.Second)
			require.NoError(t, ds.CreateProduct(ctx, p))
		}

		result, err := ds.ListProducts(ctx, ns, datastore.PageParams{})
		require.NoError(t, err)
		require.Len(t, result.Items, 5)

		for i := 0; i < len(result.Items)-1; i++ {
			assert.True(t,
				result.Items[i].CreationTimestamp.After(result.Items[i+1].CreationTimestamp) ||
					result.Items[i].CreationTimestamp.Equal(result.Items[i+1].CreationTimestamp),
				"items[%d].CreationTimestamp (%v) should be >= items[%d].CreationTimestamp (%v)",
				i, result.Items[i].CreationTimestamp, i+1, result.Items[i+1].CreationTimestamp,
			)
		}
	})

	t.Run("ServiceAccounts/CursorPagination", func(t *testing.T) {
		ctx := context.Background()
		base := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Millisecond)
		accounts := make([]*datastore.ServiceAccount, 5)
		for i := range accounts {
			accounts[i] = newServiceAccount()
			accounts[i].CreationTimestamp = base.Add(time.Duration(i) * time.Second)
			accounts[i].UpdateTimestamp = accounts[i].CreationTimestamp
			require.NoError(t, ds.CreateServiceAccount(ctx, accounts[i]))
		}

		page1, err := ds.ListServiceAccounts(ctx, datastore.PageParams{First: 2})
		require.NoError(t, err)
		require.Len(t, page1.Items, 2)
		assert.Equal(t, accounts[4].UID, page1.Items[0].UID)
		assert.Equal(t, accounts[3].UID, page1.Items[1].UID)
		assert.True(t, page1.HasNext)
		assert.False(t, page1.HasPrevious)

		page2, err := ds.ListServiceAccounts(ctx, datastore.PageParams{
			First: 2,
			After: encodeCursor(page1.Items[1].CreationTimestamp, page1.Items[1].UID),
		})
		require.NoError(t, err)
		require.Len(t, page2.Items, 2)
		assert.Equal(t, accounts[2].UID, page2.Items[0].UID)
		assert.Equal(t, accounts[1].UID, page2.Items[1].UID)
		assert.True(t, page2.HasNext)
		assert.True(t, page2.HasPrevious)

		page3, err := ds.ListServiceAccounts(ctx, datastore.PageParams{
			First: 2,
			After: encodeCursor(page2.Items[1].CreationTimestamp, page2.Items[1].UID),
		})
		require.NoError(t, err)
		require.Len(t, page3.Items, 1)
		assert.Equal(t, accounts[0].UID, page3.Items[0].UID)
		assert.False(t, page3.HasNext)
		assert.True(t, page3.HasPrevious)

		backward, err := ds.ListServiceAccounts(ctx, datastore.PageParams{Last: 2})
		require.NoError(t, err)
		require.Len(t, backward.Items, 2)
		assert.Equal(t, accounts[1].UID, backward.Items[0].UID)
		assert.Equal(t, accounts[0].UID, backward.Items[1].UID)
		assert.False(t, backward.HasNext)
		assert.True(t, backward.HasPrevious)

		before, err := ds.ListServiceAccounts(ctx, datastore.PageParams{
			Last:   2,
			Before: encodeCursor(page2.Items[0].CreationTimestamp, page2.Items[0].UID),
		})
		require.NoError(t, err)
		require.Len(t, before.Items, 2)
		assert.Equal(t, accounts[4].UID, before.Items[0].UID)
		assert.Equal(t, accounts[3].UID, before.Items[1].UID)
		assert.True(t, before.HasNext)
		assert.False(t, before.HasPrevious)
	})

	t.Run("CategoryAncestorIndex", func(t *testing.T) {
		runCategoryAncestorIndexPagination(t, ds)
	})
}

func runCategoryAncestorIndexPagination(t *testing.T, ds datastore.Datastore) {
	ctx := context.Background()
	index := categoryIndex(t, ds)
	ns := "idx-" + newID()[:8]
	require.NoError(t, ds.CreateNamespace(ctx, &datastore.Namespace{
		UID: newID(), Name: ns, ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
	}))
	seedCategory(t, ds, ns, "root", "root")
	for _, name := range []string{"a", "b", "c"} {
		seedCategory(t, ds, ns, name, "root", name)
	}
	for _, name := range []string{"a1", "a2"} {
		seedCategory(t, ds, ns, name, "root", "a", name)
	}
	if readiness, ok := ds.(datastore.CategoryAncestorIndexReadiness); ok {
		maintenance, supported := ds.(datastore.CategoryAncestorProjectionMaintenanceCapable)
		require.True(t, supported, "readiness requires bounded recovery maintenance")
		for range 1000 {
			_, err := readiness.BeginCategoryAncestorRead(ctx, ns)
			if err == nil {
				break
			}
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			_, err = maintenance.CategoryAncestorProjectionMaintenanceStore().MaintainCategoryAncestorIndex(ctx, 1)
			require.NoError(t, err)
		}
		_, err := readiness.BeginCategoryAncestorRead(ctx, ns)
		require.NoError(t, err, "CategoryTaxonomy ancestor projection should be ready before pagination")
	}
	query := func(page datastore.PageParams) *datastore.PageResult[datastore.CategoryDescendant] {
		t.Helper()
		result, err := index.ListCategoryDescendants(ctx, datastore.CategoryDescendantQuery{
			Namespace: ns, Ancestor: "root", IncludeSelf: true, Page: page,
		})
		require.NoError(t, err)
		return result
	}
	names := func(items []*datastore.CategoryDescendant) []string {
		out := make([]string, 0, len(items))
		for _, item := range items {
			out = append(out, item.Name)
		}
		return out
	}
	cursorOf := func(item *datastore.CategoryDescendant) string {
		return datastore.EncodeClosureCursor(item.Depth, item.Name)
	}
	full := []string{"root", "a", "b", "c", "a1", "a2"}

	t.Run("ForwardRoundTrip", func(t *testing.T) {
		var got []string
		page := query(datastore.PageParams{First: 2})
		require.Len(t, page.Items, 2)
		assert.True(t, page.HasNext)
		assert.False(t, page.HasPrevious)
		for {
			got = append(got, names(page.Items)...)
			if !page.HasNext {
				break
			}
			page = query(datastore.PageParams{First: 2, After: cursorOf(page.Items[len(page.Items)-1])})
			assert.True(t, page.HasPrevious)
		}
		assert.Equal(t, full, got)
	})

	t.Run("CursorAcrossDepthBoundary", func(t *testing.T) {
		page := query(datastore.PageParams{First: 10, After: datastore.EncodeClosureCursor(1, "c")})
		assert.Equal(t, []string{"a1", "a2"}, names(page.Items))
		assert.False(t, page.HasNext)
		page = query(datastore.PageParams{First: 10, After: datastore.EncodeClosureCursor(2, "a2")})
		assert.Empty(t, page.Items)
	})

	t.Run("Backward", func(t *testing.T) {
		page := query(datastore.PageParams{Last: 2})
		assert.Equal(t, []string{"a1", "a2"}, names(page.Items))
		assert.True(t, page.HasPrevious)
		page = query(datastore.PageParams{Last: 3, Before: cursorOf(page.Items[0])})
		assert.Equal(t, []string{"a", "b", "c"}, names(page.Items))
		assert.True(t, page.HasPrevious)
		assert.True(t, page.HasNext)
		page = query(datastore.PageParams{Last: 3, Before: cursorOf(page.Items[0])})
		assert.Equal(t, []string{"root"}, names(page.Items))
		assert.False(t, page.HasPrevious)
	})

	t.Run("KeysetCursorRejected", func(t *testing.T) {
		keyset := encodeCursor(time.Now(), newID())
		for _, page := range []datastore.PageParams{{First: 2, After: keyset}, {Last: 2, Before: keyset}} {
			_, err := index.ListCategoryDescendants(ctx, datastore.CategoryDescendantQuery{
				Namespace: ns, Ancestor: "root", Page: page,
			})
			assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		}
	})

	t.Run("ClosureCursorRejectedByKeysetList", func(t *testing.T) {
		closure := datastore.EncodeClosureCursor(1, "a")
		for _, page := range []datastore.PageParams{{First: 2, After: closure}, {Last: 2, Before: closure}} {
			_, err := ds.ListCategoryTaxonomies(ctx, ns, page)
			assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		}
	})
}

func newProductInNS(ns string) *datastore.Product {
	return &datastore.Product{
		UID:               newID(),
		Namespace:         ns,
		Name:              "product-" + newID()[:8],
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "Product",
		Generation:        1,
		ResourceVersion:   "1",
		CreationTimestamp: time.Now(),
	}
}

func newCategoryTaxonomyInNS(ns string) *datastore.CategoryTaxonomy {
	now := time.Now()
	return &datastore.CategoryTaxonomy{
		UID:               newID(),
		Namespace:         ns,
		Name:              "cat-" + newID()[:8],
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "CategoryTaxonomy",
		Generation:        1,
		ResourceVersion:   "1",
		CreationTimestamp: now,
	}
}

func newRepository(namespace string) *datastore.Repository {
	now := time.Now()
	return &datastore.Repository{
		UID:               newID(),
		Namespace:         namespace,
		Name:              "repo-" + newID()[:8],
		DefaultBranch:     "main",
		StorageClass:      "local",
		CreationTimestamp: now,
		CreationActor:     "test-user",
		UpdateTimestamp:   now,
		UpdateActor:       "test-user",
	}
}

func threeMonthPaginationTimestamps() []time.Time {
	now := time.Now().UTC()
	currentMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	middleMonth := currentMonth.AddDate(0, -2, 0)
	oldestMonth := currentMonth.AddDate(0, -3, 0)
	return []time.Time{
		currentMonth.AddDate(0, 1, 0).Add(-time.Millisecond),
		middleMonth.AddDate(0, 0, 15),
		middleMonth.AddDate(0, 0, 15),
		oldestMonth.AddDate(0, 0, 10),
	}
}

func sortedNamespaceIDs(items []*datastore.Namespace) []string {
	sorted := append([]*datastore.Namespace(nil), items...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].CreationTimestamp.Equal(sorted[j].CreationTimestamp) {
			return sorted[i].UID > sorted[j].UID
		}
		return sorted[i].CreationTimestamp.After(sorted[j].CreationTimestamp)
	})
	ids := make([]string, len(sorted))
	for i, item := range sorted {
		ids[i] = item.UID
	}
	return ids
}

func sortedRepositoryIDs(items []*datastore.Repository) []string {
	sorted := append([]*datastore.Repository(nil), items...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].CreationTimestamp.Equal(sorted[j].CreationTimestamp) {
			return sorted[i].UID > sorted[j].UID
		}
		return sorted[i].CreationTimestamp.After(sorted[j].CreationTimestamp)
	})
	ids := make([]string, len(sorted))
	for i, item := range sorted {
		ids[i] = item.UID
	}
	return ids
}

func namespaceTargetIDs(items []*datastore.Namespace, targetIDs []string) []string {
	targets := make(map[string]struct{}, len(targetIDs))
	for _, id := range targetIDs {
		targets[id] = struct{}{}
	}
	var ids []string
	for _, item := range items {
		if _, ok := targets[item.UID]; ok {
			ids = append(ids, item.UID)
		}
	}
	return ids
}

func repositoryTargetIDs(items []*datastore.Repository, targetIDs []string) []string {
	targets := make(map[string]struct{}, len(targetIDs))
	for _, id := range targetIDs {
		targets[id] = struct{}{}
	}
	var ids []string
	for _, item := range items {
		if _, ok := targets[item.UID]; ok {
			ids = append(ids, item.UID)
		}
	}
	return ids
}
