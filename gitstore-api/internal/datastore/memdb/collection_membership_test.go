// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

// A removed row expires on its own after the retention window, like a Scylla
// TTL: pinned readers inside the window still see it, later ones do not, and
// no sweep is involved.
func TestCollectionMembershipRemovedRowsExpireWithoutASweep(t *testing.T) {
	store, err := New()
	require.NoError(t, err)
	m := store.(*memdbDatastore)
	now := time.Unix(1_700_000_000, 0)
	m.membershipNow = func() time.Time { return now }
	const collection, product = "c1", "p1"
	apply := func(evaluation int64, add, remove []string) {
		_, err := m.ApplyCollectionMembership(t.Context(), datastore.CollectionMembershipBatch{
			CollectionUID: collection, Evaluation: evaluation, Published: evaluation - 1, Add: add, Remove: remove,
		})
		require.NoError(t, err)
	}
	members := func(evaluation int64) []string {
		page, err := m.ListCollectionMembership(t.Context(), collection, evaluation, "", 10)
		require.NoError(t, err)
		return page.ProductUIDs
	}
	apply(1, []string{product}, nil)
	apply(2, nil, []string{product})
	require.Equal(t, []string{product}, members(1))

	now = now.Add(datastore.CollectionMembershipRetention - time.Second)
	require.Equal(t, []string{product}, members(1), "inside the retention window")
	now = now.Add(2 * time.Second)
	require.Empty(t, members(1), "after the retention window the row is gone")
	require.Empty(t, m.collectionMembership[collection], "expired rows are released")

	apply(3, []string{product}, nil)
	require.Equal(t, []string{product}, members(3), "a Product can be re-added after its old row expired")
}
