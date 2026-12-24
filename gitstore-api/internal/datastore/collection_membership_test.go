// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	colUID  = "00000000-0000-0000-0000-000000000001"
	colUID2 = "00000000-0000-0000-0000-000000000002"
)

func membershipFixture(t *testing.T) (datastore.Datastore, datastore.CollectionMembershipStore, *datastore.Collection) {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	membership, ok := store.(datastore.CollectionMembershipStore)
	require.True(t, ok, "development/contract backend implements the membership contract")
	collection := &datastore.Collection{UID: colUID, Namespace: "acme", Name: "summer", ResourceVersion: "1", Generation: 2}
	require.NoError(t, store.CreateCollection(t.Context(), collection))
	return store, membership, collection
}

func evaluation(id string, generation int64, watermark uint64, products ...string) datastore.CollectionMembershipInput {
	return datastore.CollectionMembershipInput{
		ID: id, CollectionUID: colUID, Generation: generation, ProductWatermark: watermark,
		CompletedAt: time.Unix(1700000000, 0).UTC(), ProductUIDs: products,
	}
}

// Count and member set come from one evaluation, so they cannot disagree.
func TestCollectionMembershipPublishesCompleteSetAndCountTogether(t *testing.T) {
	_, membership, _ := membershipFixture(t)
	_, err := membership.GetCollectionMembership(t.Context(), colUID)
	require.ErrorIs(t, err, datastore.ErrNotFound, "no resolved count before the first complete evaluation")

	published, err := membership.PublishCollectionMembership(t.Context(), evaluation("e1", 2, 10, "p2", "p1", "p2"))
	require.NoError(t, err)
	assert.EqualValues(t, 2, published.MemberCount, "duplicate inputs are one member")

	current, err := membership.GetCollectionMembership(t.Context(), colUID)
	require.NoError(t, err)
	assert.Equal(t, "e1", current.Evaluation.ID)
	assert.EqualValues(t, 2, current.Evaluation.MemberCount)
	assert.Equal(t, datastore.CollectionMembershipCurrent, current.Freshness)
	members, err := membership.ListCollectionMembershipProductUIDs(t.Context(), colUID, "e1")
	require.NoError(t, err)
	assert.Equal(t, []string{"p1", "p2"}, members)
}

func TestCollectionMembershipValidZeroResultIsComplete(t *testing.T) {
	_, membership, _ := membershipFixture(t)
	_, err := membership.PublishCollectionMembership(t.Context(), evaluation("e1", 2, 10))
	require.NoError(t, err)
	current, err := membership.GetCollectionMembership(t.Context(), colUID)
	require.NoError(t, err)
	assert.EqualValues(t, 0, current.Evaluation.MemberCount)
}

func TestCollectionMembershipStaleOrReplayedResultsCannotRegressNewerOnes(t *testing.T) {
	_, membership, _ := membershipFixture(t)
	_, err := membership.PublishCollectionMembership(t.Context(), evaluation("e2", 2, 20, "p1", "p2", "p3"))
	require.NoError(t, err)

	for name, stale := range map[string]datastore.CollectionMembershipInput{
		"older watermark":  evaluation("e1", 2, 10, "p1"),
		"older generation": evaluation("e0", 1, 99, "p1"),
		"same boundary":    evaluation("other", 2, 20, "p9"),
	} {
		_, err := membership.PublishCollectionMembership(t.Context(), stale)
		require.ErrorIs(t, err, datastore.ErrStaleEvaluation, name)
	}
	replay, err := membership.PublishCollectionMembership(t.Context(), evaluation("e2", 2, 20, "p1", "p2", "p3"))
	require.NoError(t, err, "replaying the same evaluation is idempotent")
	assert.EqualValues(t, 3, replay.MemberCount)
	current, err := membership.GetCollectionMembership(t.Context(), colUID)
	require.NoError(t, err)
	assert.Equal(t, "e2", current.Evaluation.ID)
}

// After a selector change the older evaluation is served only as stale.
func TestCollectionMembershipIsStaleAfterSpecGenerationAdvances(t *testing.T) {
	store, membership, collection := membershipFixture(t)
	_, err := membership.PublishCollectionMembership(t.Context(), evaluation("e1", 2, 10, "p1"))
	require.NoError(t, err)
	collection.Generation, collection.ResourceVersion = 3, "2"
	require.NoError(t, store.UpdateCollection(t.Context(), collection, "1"))

	current, err := membership.GetCollectionMembership(t.Context(), colUID)
	require.NoError(t, err)
	assert.Equal(t, datastore.CollectionMembershipStale, current.Freshness)
	assert.EqualValues(t, 2, current.Evaluation.Generation)
}

func TestCollectionMembershipRejectsUnknownRemovedAndFutureCollections(t *testing.T) {
	store, membership, _ := membershipFixture(t)
	missing := evaluation("e1", 1, 1)
	missing.CollectionUID = "00000000-0000-0000-0000-00000000dead"
	_, err := membership.PublishCollectionMembership(t.Context(), missing)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	_, err = membership.PublishCollectionMembership(t.Context(), evaluation("e1", 3, 1))
	require.ErrorIs(t, err, datastore.ErrInvalidArgument, "an evaluation cannot be of a generation that does not exist yet")
	_, err = membership.PublishCollectionMembership(t.Context(), evaluation("", 2, 1))
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	_, err = membership.PublishCollectionMembership(t.Context(), evaluation("e1", 2, 1, "p1"))
	require.NoError(t, err)
	require.NoError(t, store.DeleteCollection(t.Context(), colUID))
	_, err = membership.GetCollectionMembership(t.Context(), colUID)
	require.ErrorIs(t, err, datastore.ErrNotFound, "removal drops the derived state")
	_, err = membership.PublishCollectionMembership(t.Context(), evaluation("e2", 2, 2, "p1"))
	require.ErrorIs(t, err, datastore.ErrNotFound, "a stale evaluation cannot resurrect a removed UID")

	reused := &datastore.Collection{UID: colUID2, Namespace: "acme", Name: "summer", ResourceVersion: "1", Generation: 1}
	require.NoError(t, store.CreateCollection(t.Context(), reused))
	_, err = membership.GetCollectionMembership(t.Context(), colUID2)
	require.ErrorIs(t, err, datastore.ErrNotFound, "a reused name starts without the old identity's membership")
}

func TestCollectionMembershipConcurrentPublishersConvergeOnTheNewestBoundary(t *testing.T) {
	_, membership, _ := membershipFixture(t)
	var wg sync.WaitGroup
	for i := 1; i <= 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			products := make([]string, i)
			for j := range products {
				products[j] = fmt.Sprintf("p%02d", j)
			}
			_, err := membership.PublishCollectionMembership(t.Context(), evaluation(fmt.Sprintf("e%d", i), 2, uint64(i), products...))
			if err != nil {
				assert.ErrorIs(t, err, datastore.ErrStaleEvaluation)
			}
		}()
	}
	wg.Wait()
	current, err := membership.GetCollectionMembership(t.Context(), colUID)
	require.NoError(t, err)
	assert.Equal(t, "e32", current.Evaluation.ID)
	members, err := membership.ListCollectionMembershipProductUIDs(t.Context(), colUID, "e32")
	require.NoError(t, err)
	assert.Len(t, members, 32)
	assert.EqualValues(t, 32, current.Evaluation.MemberCount)
}
