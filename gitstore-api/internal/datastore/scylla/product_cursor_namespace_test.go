// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductListingPageResultDirectionalCursors(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	uid, err := gocql.ParseUUID("11111111-1111-4111-8111-111111111111")
	require.NoError(t, err)
	bound := &categoryProductRow{CreationTimestamp: created, ProductUID: uid}
	exists := func(_ context.Context, position *categoryProductRow, relation string) (bool, error) {
		require.Equal(t, bound, position)
		require.Contains(t, []string{">=", "<="}, relation)
		return true, nil
	}
	for _, backward := range []bool{false, true} {
		t.Run(map[bool]string{false: "after", true: "before"}[backward], func(t *testing.T) {
			page := datastore.PageParams{First: 1}
			bounds := productListingBounds{after: bound}
			if backward {
				page = datastore.PageParams{Last: 1}
				bounds = productListingBounds{before: bound}
			}
			result, err := productListingPageResult(t.Context(), nil, page, bounds, exists)
			require.NoError(t, err)
			require.Empty(t, result.Items)
			cursor := result.StartCursor
			if backward {
				require.True(t, result.HasNext)
				cursor = result.EndCursor
			} else {
				require.True(t, result.HasPrevious)
			}
			require.Equal(t, &datastore.PageCursor{CreatedAt: created, ID: uid.String(), Inclusive: true}, cursor)
		})
	}

	items := []*datastore.Product{
		{UID: uid.String(), CreationTimestamp: created},
		{UID: "22222222-2222-4222-8222-222222222222", CreationTimestamp: created.Add(-time.Millisecond)},
	}
	result, err := productListingPageResult(t.Context(), items, datastore.PageParams{First: 1}, productListingBounds{}, exists)
	require.NoError(t, err)
	require.True(t, result.HasNext)
	require.Equal(t, &datastore.PageCursor{CreatedAt: created, ID: uid.String()}, result.EndCursor)
	require.Equal(t, result.EndCursor, result.StartCursor)
}
