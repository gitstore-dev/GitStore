// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func variantPageNames(items []*datastore.ProductVariant) []string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = item.Name
	}
	return names
}

// RunProductVariantPagesContract verifies the bounded page reads every backend
// must serve: newest-first keyset order, stable scoped cursors, scope isolation
// and Product-UID pages that list only variants bound to that incarnation.
func RunProductVariantPagesContract(t *testing.T, ds datastore.Datastore) {
	pages, ok := ds.(datastore.ProductVariantPageStore)
	require.True(t, ok, "the backend must implement ProductVariantPageStore")
	f := newResolutionFixture(t, ds, 5)
	ns, parent := f.parent.Namespace, f.parent.Name
	newest := []string{"variant-e", "variant-d", "variant-c", "variant-b", "variant-a"}

	t.Run("parent-name pages walk the family newest first without repeats", func(t *testing.T) {
		first, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent, datastore.PageParams{First: 2})
		require.NoError(t, err)
		assert.Equal(t, newest[:2], variantPageNames(first.Items))
		assert.True(t, first.HasNext)
		assert.False(t, first.HasPrevious)
		require.NotEmpty(t, first.NextCursor)
		for _, item := range first.Items {
			assert.NotEmpty(t, first.ItemCursors[item.UID])
		}

		second, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent, datastore.PageParams{First: 2, After: first.NextCursor})
		require.NoError(t, err)
		assert.Equal(t, newest[2:4], variantPageNames(second.Items))
		assert.True(t, second.HasNext)
		assert.True(t, second.HasPrevious)

		third, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent, datastore.PageParams{First: 2, After: second.NextCursor})
		require.NoError(t, err)
		assert.Equal(t, newest[4:], variantPageNames(third.Items))
		assert.False(t, third.HasNext)
		assert.Empty(t, third.NextCursor)
	})

	t.Run("an item cursor resumes after exactly that item", func(t *testing.T) {
		all, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent, datastore.PageParams{First: 5})
		require.NoError(t, err)
		require.Len(t, all.Items, 5)
		resumed, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent,
			datastore.PageParams{First: 5, After: all.ItemCursors[all.Items[1].UID]})
		require.NoError(t, err)
		assert.Equal(t, newest[2:], variantPageNames(resumed.Items))
	})

	t.Run("backward pages return the newer neighbours in display order", func(t *testing.T) {
		all, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent, datastore.PageParams{First: 5})
		require.NoError(t, err)
		before, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent,
			datastore.PageParams{Last: 2, Before: all.ItemCursors[all.Items[3].UID]})
		require.NoError(t, err)
		assert.Equal(t, newest[1:3], variantPageNames(before.Items))
	})

	t.Run("cursors are bound to their scope", func(t *testing.T) {
		first, err := pages.ListProductVariantsByParentName(t.Context(), ns, parent, datastore.PageParams{First: 1})
		require.NoError(t, err)
		_, err = pages.ListProductVariantMetadata(t.Context(), ns, datastore.PageParams{First: 1, After: first.NextCursor})
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		_, err = pages.ListProductVariantsByParentName(t.Context(), ns, "other-parent", datastore.PageParams{First: 1, After: first.NextCursor})
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
	})

	t.Run("metadata pages carry identity without the authored envelope", func(t *testing.T) {
		page, err := pages.ListProductVariantMetadata(t.Context(), ns, datastore.PageParams{First: 3})
		require.NoError(t, err)
		require.Len(t, page.Items, 3)
		assert.True(t, page.HasNext)
		for i, item := range page.Items {
			assert.Equal(t, newest[i], item.Name)
			assert.Equal(t, parent, item.ProductRefName)
			assert.Empty(t, item.ResolvedProductUID, "variants are stored unbound until the first positive observation")
			assert.NotEmpty(t, page.ItemCursors[item.UID])
		}
	})

	t.Run("product-uid pages list only variants bound to that Product incarnation", func(t *testing.T) {
		lifecycle, ok := ds.(datastore.ProductVariantLifecycleStore)
		require.True(t, ok)
		empty, err := pages.ListProductVariantsByProductUID(t.Context(), ns, f.parent.UID, datastore.PageParams{First: 10})
		require.NoError(t, err)
		assert.Empty(t, empty.Items, "nothing is bound before an observation")

		target := f.variants[2]
		_, err = lifecycle.UpdateProductVariantStatus(t.Context(), target.Namespace, target.Name, target.UID, f.patch(target, true))
		require.NoError(t, err)
		bound, err := pages.ListProductVariantsByProductUID(t.Context(), ns, f.parent.UID, datastore.PageParams{First: 10})
		require.NoError(t, err)
		assert.Equal(t, []string{target.Name}, variantPageNames(bound.Items))
		meta, err := pages.ListProductVariantMetadata(t.Context(), ns, datastore.PageParams{First: 10})
		require.NoError(t, err)
		for _, item := range meta.Items {
			if item.UID == target.UID {
				assert.Equal(t, f.parent.UID, item.ResolvedProductUID)
			}
		}

		other, err := pages.ListProductVariantsByProductUID(t.Context(), ns, uuid.NewString(), datastore.PageParams{First: 10})
		require.NoError(t, err)
		assert.Empty(t, other.Items, "an unknown Product has no bound variants")
	})

	t.Run("invalid arguments are rejected", func(t *testing.T) {
		_, err := pages.ListProductVariantsByParentName(t.Context(), "", parent, datastore.PageParams{First: 1})
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		_, err = pages.ListProductVariantsByProductUID(t.Context(), ns, "not-a-uuid", datastore.PageParams{First: 1})
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		_, err = pages.ListProductVariantsByParentName(t.Context(), ns, parent, datastore.PageParams{First: 1, Last: 1})
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
	})
}
