// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A removed row carries the retention TTL on every cell and an open row has
// none, so removed rows expire on their own and members never do.
func TestCollectionMembershipRemovedRowsExpireWholeAndOpenRowsNever(t *testing.T) {
	db := newTestStore(t)
	store := db.(datastore.CollectionMembershipStore)
	session := newRawSession(t)
	collection, kept, removed := uuid.NewString(), uuid.NewString(), uuid.NewString()
	t.Cleanup(func() { _ = store.DeleteCollectionMembership(t.Context(), collection) })
	_, err := store.ApplyCollectionMembership(t.Context(), datastore.CollectionMembershipBatch{CollectionUID: collection, Evaluation: 1, Add: []string{kept, removed}})
	require.NoError(t, err)
	_, err = store.ApplyCollectionMembership(t.Context(), datastore.CollectionMembershipBatch{CollectionUID: collection, Evaluation: 2, Published: 1, Remove: []string{removed}})
	require.NoError(t, err)

	ttl := func(uid string) (until *int, count int) {
		bucket := int16(datastore.CollectionMembershipBucket(uid))
		iter := session.Query(`SELECT TTL(until) FROM collection_members_by_collection WHERE collection_uid=? AND bucket=? AND product_uid=?`, collection, bucket, uid).Iter()
		var value *int
		for iter.Scan(&value) {
			until = value
			count++
		}
		require.NoError(t, iter.Close())
		return until, count
	}
	openTTL, openRows := ttl(kept)
	require.Equal(t, 1, openRows)
	require.Nil(t, openTTL, "an open row has no TTL")
	closedTTL, closedRows := ttl(removed)
	require.Equal(t, 1, closedRows)
	require.NotNil(t, closedTTL)
	require.InDelta(t, datastore.CollectionMembershipRetention.Seconds(), *closedTTL, 30)

	// Accelerate expiry with the same whole-row write the store uses: no
	// INSERT row liveness may survive the cells it was written with.
	bucket := int16(datastore.CollectionMembershipBucket(removed))
	require.NoError(t, session.Query(`INSERT INTO collection_members_by_collection (collection_uid,bucket,product_uid,since,until) VALUES (?,?,?,?,?) USING TTL 1`,
		collection, bucket, removed, int64(1), int64(2)).Exec())
	require.Eventually(t, func() bool {
		var count int
		err := session.Query(`SELECT count(*) FROM collection_members_by_collection WHERE collection_uid=? AND bucket=? AND product_uid=?`, collection, bucket, removed).Scan(&count)
		return err == nil && count == 0
	}, 20*time.Second, 250*time.Millisecond, "the removed row disappears entirely")
	page, err := store.ListCollectionMembership(t.Context(), collection, 1, "", 10)
	require.NoError(t, err)
	require.Equal(t, []string{kept}, page.ProductUIDs)
}

// Deleting a Collection drops its derived rows after the delete, and a delete
// that conflicts keeps them: the unchanged status still publishes those rows.
func TestDeleteCollectionDropsMembershipOnlyWhenTheDeleteHappens(t *testing.T) {
	store := newTestStore(t)
	members := store.(datastore.CollectionMembershipStore)
	ctx := t.Context()
	namespace, repositoryID := "collection-members-"+newID()[:8], newID()
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: newID(), Name: namespace, CreationTimestamp: now}))
	require.NoError(t, store.CreateRepositoryInActiveNamespace(ctx, &datastore.Repository{
		UID: repositoryID, Namespace: namespace, Name: "catalog", CreationTimestamp: now,
	}))
	collection := &datastore.Collection{
		UID: newID(), Namespace: namespace, RepositoryID: repositoryID, Name: "sale", ResourceVersion: "1", CreationTimestamp: now,
	}
	require.NoError(t, store.CreateCollection(ctx, collection))
	_, err := members.ApplyCollectionMembership(ctx, datastore.CollectionMembershipBatch{
		CollectionUID: collection.UID, Evaluation: 1, Add: []string{uuid.NewString(), uuid.NewString()},
	})
	require.NoError(t, err)
	count := func() int {
		page, err := members.ListCollectionMembership(ctx, collection.UID, datastore.CollectionMembershipLatest, "", 10)
		require.NoError(t, err)
		return len(page.ProductUIDs)
	}

	require.ErrorIs(t, store.DeleteCollectionWithResourceVersion(ctx, collection.UID, "stale"), datastore.ErrConflict)
	require.Equal(t, 2, count(), "a conflicted delete keeps the rows")

	require.NoError(t, store.DeleteCollection(ctx, collection.UID))
	require.Zero(t, count())
}
