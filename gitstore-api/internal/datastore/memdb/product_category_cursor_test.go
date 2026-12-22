// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestCategoryProductCursorParity(t *testing.T) {
	ds, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ds.Close() })
	index := ds.(datastore.CategoryProductIndex)
	created := time.Date(2026, 12, 1, 0, 0, 0, 123000000, time.UTC)
	uid := func(i int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", i) }
	for i := 1; i <= 4; i++ {
		p := &datastore.Product{UID: uid(i), Namespace: "shop", Name: fmt.Sprint(i), CreationTimestamp: created}
		require.NoError(t, ds.CreateProduct(t.Context(), p))
		require.NoError(t, index.ReplaceCategoryProductMembership(t.Context(), p, []string{"category"}))
	}
	cursor := func(id string) string {
		return datastore.EncodeCategoryProductPosition(&datastore.PageCursor{CreatedAt: created, ID: id})
	}
	for _, suffix := range []string{"|"} {
		t.Run("suffix="+suffix, func(t *testing.T) {
			after, err := index.ListCategoryProducts(t.Context(), "shop", "category", datastore.PageParams{First: 1, After: cursor(uid(3) + suffix)})
			require.NoError(t, err)
			require.Len(t, after.Items, 1)
			require.Equal(t, uid(2), after.Items[0].UID)
			before, err := index.ListCategoryProducts(t.Context(), "shop", "category", datastore.PageParams{Last: 1, Before: cursor(uid(3) + suffix)})
			require.NoError(t, err)
			require.Len(t, before.Items, 1)
			require.Equal(t, uid(4), before.Items[0].UID)
			empty, err := index.ListCategoryProducts(t.Context(), "shop", "category", datastore.PageParams{First: 1, After: cursor(uid(1) + suffix)})
			require.NoError(t, err)
			require.Empty(t, empty.Items)
			require.False(t, empty.HasPrevious)
			require.Nil(t, empty.StartCursor)
			require.Nil(t, empty.EndCursor)
			empty, err = index.ListCategoryProducts(t.Context(), "shop", "category", datastore.PageParams{Last: 1, Before: cursor(uid(4) + suffix)})
			require.NoError(t, err)
			require.Empty(t, empty.Items)
			require.False(t, empty.HasNext)
			require.Nil(t, empty.StartCursor)
			require.Nil(t, empty.EndCursor)
		})
	}
	namespaced := base64.StdEncoding.EncodeToString([]byte("keyset|" + uid(9) + "|" + created.Format(time.RFC3339Nano) + "|" + uid(3) + "|scope-token"))
	for _, invalid := range []string{namespaced, cursor(uid(3)), "invalid"} {
		_, err := index.ListCategoryProducts(t.Context(), "shop", "category", datastore.PageParams{First: 1, After: invalid})
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}

func TestCategoryProductScopedBoundsAndResume(t *testing.T) {
	ds, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ds.Close() })
	index := ds.(datastore.CategoryProductIndex)
	created := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	uid := func(i int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", i) }
	for i := 1; i <= 4; i++ {
		p := &datastore.Product{UID: uid(i), Namespace: "shop", Name: fmt.Sprint(i), CreationTimestamp: created}
		require.NoError(t, ds.CreateProduct(t.Context(), p))
		require.NoError(t, index.ReplaceCategoryProductMembership(t.Context(), p, []string{"category"}))
	}

	cursor := func(i int, scope string, inclusive bool) string {
		return datastore.EncodeCategoryProductPosition(&datastore.PageCursor{
			CreatedAt: created, ID: uid(i) + "|" + scope, Inclusive: inclusive,
		})
	}
	list := func(params datastore.PageParams, want ...int) *datastore.PageResult[datastore.Product] {
		t.Helper()
		result, err := index.ListCategoryProducts(t.Context(), "shop", "category", params)
		require.NoError(t, err)
		require.Len(t, result.Items, len(want))
		for i, id := range want {
			require.Equal(t, uid(id), result.Items[i].UID)
		}
		return result
	}
	for _, inclusive := range []bool{false} {
		t.Run(fmt.Sprintf("inclusive=%t", inclusive), func(t *testing.T) {
			scoped := cursor(3, "scope|token", inclusive)
			forward := list(datastore.PageParams{First: 1, After: scoped}, 3)
			require.Equal(t, uid(3)+"|", forward.EndCursor.ID)
			list(datastore.PageParams{First: 1, After: datastore.EncodeCategoryProductPosition(forward.EndCursor)}, 2)
			backward := list(datastore.PageParams{Last: 1, Before: scoped}, 4)
			require.Equal(t, uid(4)+"|", backward.StartCursor.ID)
			list(datastore.PageParams{Last: 1, Before: datastore.EncodeCategoryProductPosition(backward.StartCursor)})

			list(datastore.PageParams{First: 1, After: cursor(3, "", inclusive)}, 2)
			list(datastore.PageParams{Last: 1, Before: cursor(3, "", inclusive)}, 4)
			list(datastore.PageParams{First: 2, After: scoped, Before: cursor(1, "", false)}, 3, 2)
			mixedForward := list(datastore.PageParams{First: 1, After: scoped, Before: cursor(1, "", false)}, 3)
			list(datastore.PageParams{First: 1, After: datastore.EncodeCategoryProductPosition(mixedForward.EndCursor), Before: cursor(1, "", false)}, 2)
			mixedBackward := list(datastore.PageParams{Last: 1, After: scoped, Before: cursor(1, "", false)}, 2)
			list(datastore.PageParams{Last: 1, After: scoped, Before: datastore.EncodeCategoryProductPosition(mixedBackward.StartCursor)}, 3)
		})
	}

	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed-empty-backward=%t", backward), func(t *testing.T) {
			params := datastore.PageParams{First: 1, After: cursor(3, "", false), Before: cursor(3, "scope", false)}
			if backward {
				params.First, params.Last = 0, 1
			}
			empty := list(params)
			require.False(t, empty.HasPrevious)
			require.False(t, empty.HasNext)
			require.Nil(t, empty.StartCursor)
			require.Nil(t, empty.EndCursor)
		})
	}
	_, err = index.ListCategoryProducts(t.Context(), "shop", "category", datastore.PageParams{First: 1, After: cursor(3, "", true)})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestCategoryProductMissingMembershipFailsClosed(t *testing.T) {
	ds, err := New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ds.Close() })
	m := ds.(*memdbDatastore)
	m.categoryProducts[categoryProductKey("shop", "category")] = map[string]struct{}{
		"00000000-0000-0000-0000-000000000001": {},
	}
	_, err = m.ListCategoryProducts(t.Context(), "shop", "category", datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}
