// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func membershipUIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = uuid.NewString()
	}
	return out
}

func tryPublish(t *testing.T, r *Resolver, store datastore.Datastore, collection *datastore.Collection, evaluation, count int32) error {
	t.Helper()
	current, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	_, err = r.Mutation().UpdateCollectionStatus(t.Context(), model.UpdateCollectionStatusInput{
		Namespace: "acme", Name: "summer", ResourceVersion: current.ResourceVersion,
		Resolved: &model.ResolvedCollectionStatusInput{MemberCount: count, Evaluation: &evaluation},
	})
	return err
}

func latestMembers(t *testing.T, store datastore.Datastore, collection *datastore.Collection) []string {
	t.Helper()
	members := store.(datastore.CollectionMembershipCapable).CollectionMembership()
	var all []string
	after := ""
	for range 100 {
		page, err := members.ListCollectionMembership(t.Context(), collection.UID, datastore.CollectionMembershipLatest, after, datastore.CollectionMembershipPageMax)
		require.NoError(t, err)
		all = append(all, page.ProductUIDs...)
		if page.Next == "" {
			return all
		}
		after = page.Next
	}
	t.Fatal("traversal did not terminate")
	return nil
}

// An attempt that never published leaves rows above the published evaluation.
// The next attempt's first batch rolls them back server-side, so the table
// holds exactly the published members plus the new attempt's changes, and the
// controller never reads unpublished rows.
func TestApplyCollectionMembershipRollsBackAnAbandonedAttempt(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	p := membershipUIDs(3)

	allocateAttempt(t, r, store, collection, 1)
	_, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, p, nil))
	require.NoError(t, err)
	publishEvaluation(t, r, store, collection, 1, 3)

	// Attempt 2 adds one Product and removes another, then the controller dies.
	extra := membershipUIDs(1)
	allocateAttempt(t, r, store, collection, 2)
	_, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 2, extra, p[:1]))
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{p[1], p[2], extra[0]}, latestMembers(t, store, collection))

	// Attempt 3 is allocated; an empty batch is enough to start the rollback.
	allocateAttempt(t, r, store, collection, 3)
	payload, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 3, nil, nil))
	require.NoError(t, err)
	assert.EqualValues(t, 2, payload.RowsWritten, "one abandoned add deleted and one abandoned removal reopened")
	assert.ElementsMatch(t, p, latestMembers(t, store, collection), "the new attempt starts from the published state")

	// The rollback is complete and recorded, so replays change nothing and the
	// attempt can be published.
	payload, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 3, nil, nil))
	require.NoError(t, err)
	assert.Zero(t, payload.RowsWritten)
	require.NoError(t, tryPublish(t, r, store, collection, 3, 3))
}

// Publishing an attempt above abandoned ones is refused until the rollback has
// finished, and applying further batches of the same attempt finishes it in
// bounded steps.
func TestUpdateCollectionStatusRefusesToPublishBeforeTheRollbackIsComplete(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	kept := membershipUIDs(2)
	allocateAttempt(t, r, store, collection, 1)
	_, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, kept, nil))
	require.NoError(t, err)
	publishEvaluation(t, r, store, collection, 1, 2)

	allocateAttempt(t, r, store, collection, 2)
	abandoned := membershipUIDs(3 * datastore.CollectionMembershipPageMax)
	for start := 0; start < len(abandoned); start += datastore.CollectionMembershipPageMax {
		_, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 2, abandoned[start:start+datastore.CollectionMembershipPageMax], nil))
		require.NoError(t, err)
	}
	allocateAttempt(t, r, store, collection, 3)

	err = tryPublish(t, r, store, collection, 3, 2)
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "FAILED_PRECONDITION", gqlErr.Extensions["code"])
	assert.Equal(t, "MEMBERSHIP_ROLLBACK_PENDING", gqlErr.Extensions["reason"])
	require.Error(t, tryPublish(t, r, store, collection, 2, 2), "an abandoned attempt can no longer be published once a newer one is allocated")

	changed, calls := 0, 0
	for tryPublish(t, r, store, collection, 3, 2) != nil {
		payload, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 3, nil, nil))
		require.NoError(t, err)
		changed += int(payload.RowsWritten)
		calls++
		require.Less(t, calls, 50, "the rollback converges")
	}
	assert.Equal(t, len(abandoned), changed)
	assert.Greater(t, calls, 1, "the rollback is spread over several bounded batches")
	assert.ElementsMatch(t, kept, latestMembers(t, store, collection))
}

// The common path allocates the attempt right after the published one: no
// rows can lie between them, so nothing is scanned or recorded.
func TestApplyCollectionMembershipSkipsRollbackWhenNothingWasAbandoned(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	allocateAttempt(t, r, store, collection, 1)
	_, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, membershipUIDs(2), nil))
	require.NoError(t, err)
	require.NoError(t, tryPublish(t, r, store, collection, 1, 2))
	allocateAttempt(t, r, store, collection, 2)
	_, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 2, membershipUIDs(1), nil))
	require.NoError(t, err)

	current, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	assert.NotContains(t, string(current.Status), "membershipRollback")
	require.NoError(t, tryPublish(t, r, store, collection, 2, 3))
}

// A stale controller's batch for a superseded attempt is rejected, so it can
// neither write rows nor interleave with the newer attempt's rollback.
func TestApplyCollectionMembershipRejectsASupersededAttemptDuringRollback(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	allocateAttempt(t, r, store, collection, 1)
	allocateAttempt(t, r, store, collection, 2)
	_, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 2, membershipUIDs(1), nil))
	require.NoError(t, err)
	_, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, membershipUIDs(1), nil))
	assert.Equal(t, "CONFLICT", gqlCode(t, err))
	assert.Len(t, latestMembers(t, store, collection), 1)
}
