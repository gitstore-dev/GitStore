// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Both time-ordered and random UIDs spread evenly, so partitions stay bounded.
func TestCollectionMembershipBucketsAreStableAndEven(t *testing.T) {
	const n = 100_000
	counts := make([]int, datastore.CollectionMembershipBuckets)
	for range n {
		uid := uuid.Must(uuid.NewV7()).String()
		bucket := datastore.CollectionMembershipBucket(uid)
		require.Equal(t, bucket, datastore.CollectionMembershipBucket(uid))
		require.GreaterOrEqual(t, bucket, 0)
		require.Less(t, bucket, datastore.CollectionMembershipBuckets)
		counts[bucket]++
	}
	mean := n / datastore.CollectionMembershipBuckets
	for bucket, count := range counts {
		assert.InDelta(t, mean, count, float64(mean)/3, "bucket %d", bucket)
	}
}

func TestCollectionMembershipTraversalOrderIsBucketThenUID(t *testing.T) {
	a, b := "a", "b"
	for datastore.CollectionMembershipBucket(a) == datastore.CollectionMembershipBucket(b) {
		b += "x"
	}
	first, second := a, b
	if datastore.CollectionMembershipBucket(a) > datastore.CollectionMembershipBucket(b) {
		first, second = b, a
	}
	assert.True(t, datastore.CollectionMembershipBefore(first, second))
	assert.False(t, datastore.CollectionMembershipBefore(second, first))
	assert.False(t, datastore.CollectionMembershipBefore(first, first))
}

func TestCollectionMembershipPlannersSkipReplaysAndNewerAttempts(t *testing.T) {
	open := func(since int64) datastore.CollectionMembershipVersion {
		return datastore.CollectionMembershipVersion{Since: since}
	}
	closed := func(since, until int64) datastore.CollectionMembershipVersion {
		return datastore.CollectionMembershipVersion{Since: since, Until: until}
	}
	// Add writes only when every live version ended at or before the attempt.
	assert.True(t, datastore.PlanCollectionMembershipAdd(nil, 3))
	assert.True(t, datastore.PlanCollectionMembershipAdd([]datastore.CollectionMembershipVersion{closed(1, 2)}, 3))
	assert.True(t, datastore.PlanCollectionMembershipAdd([]datastore.CollectionMembershipVersion{closed(1, 3)}, 3), "removed and re-added in one attempt")
	assert.False(t, datastore.PlanCollectionMembershipAdd([]datastore.CollectionMembershipVersion{open(1)}, 3), "already a member")
	assert.False(t, datastore.PlanCollectionMembershipAdd([]datastore.CollectionMembershipVersion{open(3)}, 3), "replay")
	assert.False(t, datastore.PlanCollectionMembershipAdd([]datastore.CollectionMembershipVersion{closed(2, 5)}, 3), "a newer attempt removed it")
	assert.False(t, datastore.PlanCollectionMembershipAdd([]datastore.CollectionMembershipVersion{closed(4, 5)}, 3), "a newer attempt added it")

	since, ok := datastore.PlanCollectionMembershipRemove([]datastore.CollectionMembershipVersion{closed(1, 2), open(3)}, 4)
	assert.True(t, ok)
	assert.EqualValues(t, 3, since)
	_, ok = datastore.PlanCollectionMembershipRemove([]datastore.CollectionMembershipVersion{closed(1, 2)}, 4)
	assert.False(t, ok, "not a member")
	_, ok = datastore.PlanCollectionMembershipRemove([]datastore.CollectionMembershipVersion{open(5)}, 4)
	assert.False(t, ok, "a newer attempt added it")
}
