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
	"go.uber.org/zap"
)

// allocateAttempt performs the status CAS that hands the controller an
// evaluation number, as the reconciler does before writing rows.
func allocateAttempt(t *testing.T, r *Resolver, store datastore.Datastore, collection *datastore.Collection, attempt int) {
	t.Helper()
	current, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	_, err = r.Mutation().UpdateCollectionStatus(t.Context(), model.UpdateCollectionStatusInput{
		Namespace: "acme", Name: "summer", ResourceVersion: current.ResourceVersion, MembershipAttempt: ptr(int32(attempt)),
	})
	require.NoError(t, err)
}

// publishEvaluation publishes an allocated attempt the way the controller does.
func publishEvaluation(t *testing.T, r *Resolver, store datastore.Datastore, collection *datastore.Collection, evaluation, count int32) {
	t.Helper()
	current, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	_, err = r.Mutation().UpdateCollectionStatus(t.Context(), model.UpdateCollectionStatusInput{
		Namespace: "acme", Name: "summer", ResourceVersion: current.ResourceVersion,
		Resolved: &model.ResolvedCollectionStatusInput{MemberCount: count, Evaluation: &evaluation},
	})
	require.NoError(t, err)
}

// applyInput builds a mutation input from raw Product UIDs; clients only hold
// Relay Node IDs, so they are encoded the way the API serves them.
func applyInput(collection *datastore.Collection, evaluation int32, add, remove []string) model.ApplyCollectionMembershipInput {
	return model.ApplyCollectionMembershipInput{
		Namespace: "acme", Name: "summer", UID: mustEncodeNodeID(nodeKindCollection, collection.UID), Evaluation: evaluation,
		Add: encodeProductIDs(add), Remove: encodeProductIDs(remove),
	}
}

func encodeProductIDs(uids []string) []string {
	ids := make([]string, len(uids))
	for i, uid := range uids {
		if uid != "" {
			ids[i] = mustEncodeNodeID(nodeKindProduct, uid)
		}
	}
	return ids
}

func gqlCode(t *testing.T, err error) string {
	t.Helper()
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	code, _ := gqlErr.Extensions["code"].(string)
	return code
}

func TestApplyCollectionMembershipWritesRowsOfTheAllocatedAttemptAndReportsRowsWritten(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	members := store.(datastore.CollectionMembershipCapable).CollectionMembership()
	allocateAttempt(t, r, store, collection, 1)
	p := []string{uuid.NewString(), uuid.NewString(), uuid.NewString()}

	payload, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, p, nil))
	require.NoError(t, err)
	assert.EqualValues(t, 3, payload.RowsWritten)
	page, err := members.ListCollectionMembership(t.Context(), collection.UID, datastore.CollectionMembershipLatest, "", 10)
	require.NoError(t, err)
	assert.ElementsMatch(t, p, page.ProductUIDs)

	payload, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, p, nil))
	require.NoError(t, err)
	assert.Zero(t, payload.RowsWritten, "replaying a batch writes nothing")

	publishEvaluation(t, r, store, collection, 1, 3)
	allocateAttempt(t, r, store, collection, 2)
	payload, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 2, nil, p[:1]))
	require.NoError(t, err)
	assert.EqualValues(t, 1, payload.RowsWritten)
	page, err = members.ListCollectionMembership(t.Context(), collection.UID, 1, "", 10)
	require.NoError(t, err)
	assert.ElementsMatch(t, p, page.ProductUIDs, "the published evaluation still reads its members")
}

// Only the attempt allocated by the status CAS may write, so a superseded or
// invented number can neither interleave with a newer derivation nor write
// rows no publication will ever reference.
func TestApplyCollectionMembershipRejectsAnUnallocatedOrSupersededEvaluation(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	members := store.(datastore.CollectionMembershipCapable).CollectionMembership()
	product := []string{uuid.NewString()}

	_, err := r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, product, nil))
	assert.Equal(t, "CONFLICT", gqlCode(t, err), "no attempt has been allocated")

	allocateAttempt(t, r, store, collection, 1)
	allocateAttempt(t, r, store, collection, 2)
	_, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, product, nil))
	assert.Equal(t, "CONFLICT", gqlCode(t, err), "attempt 1 was superseded")
	_, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 3, product, nil))
	assert.Equal(t, "CONFLICT", gqlCode(t, err), "attempt 3 was never allocated")

	page, err := members.ListCollectionMembership(t.Context(), collection.UID, datastore.CollectionMembershipLatest, "", 10)
	require.NoError(t, err)
	assert.Empty(t, page.ProductUIDs, "rejected batches write nothing")
}

func TestApplyCollectionMembershipRejectsUnknownReusedAndInvalidInput(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	allocateAttempt(t, r, store, collection, 1)

	missing := applyInput(collection, 1, []string{uuid.NewString()}, nil)
	missing.Name = "gone"
	_, err := r.Mutation().ApplyCollectionMembership(t.Context(), missing)
	assert.Equal(t, "NOT_FOUND", gqlCode(t, err))

	// A Collection recreated under the same name has a new UID; the old
	// controller's batch must not write rows for it.
	reused := applyInput(collection, 1, []string{uuid.NewString()}, nil)
	reused.UID = mustEncodeNodeID(nodeKindCollection, uuid.NewString())
	_, err = r.Mutation().ApplyCollectionMembership(t.Context(), reused)
	assert.Equal(t, "NOT_FOUND", gqlCode(t, err))

	oversized := make([]string, datastore.CollectionMembershipPageMax+1)
	for i := range oversized {
		oversized[i] = uuid.NewString()
	}
	for name, input := range map[string]model.ApplyCollectionMembershipInput{
		"oversized batch":    applyInput(collection, 1, oversized, nil),
		"overlap":            applyInput(collection, 1, oversized[:1], oversized[:1]),
		"empty product uid":  applyInput(collection, 1, []string{""}, nil),
		"evaluation zero":    applyInput(collection, 0, oversized[:1], nil),
		"raw product uid":    {Namespace: "acme", Name: "summer", UID: mustEncodeNodeID(nodeKindCollection, collection.UID), Evaluation: 1, Add: []string{uuid.NewString()}},
		"raw collection uid": {Namespace: "acme", Name: "summer", UID: collection.UID, Evaluation: 1},
		"wrong product kind": {Namespace: "acme", Name: "summer", UID: mustEncodeNodeID(nodeKindCollection, collection.UID), Evaluation: 1, Add: []string{mustEncodeNodeID(nodeKindCategory, uuid.NewString())}},
	} {
		_, err = r.Mutation().ApplyCollectionMembership(t.Context(), input)
		assert.Equal(t, "BAD_USER_INPUT", gqlCode(t, err), name)
	}
}

func TestApplyCollectionMembershipFailsClosedWithoutTheTable(t *testing.T) {
	_, store, collection := collectionStatusFixture(t)
	r, err := NewResolver(ResolverDeps{Store: noMembershipTable{store}, Logger: zap.NewNop()})
	require.NoError(t, err)
	_, err = r.Mutation().ApplyCollectionMembership(t.Context(), applyInput(collection, 1, []string{uuid.NewString()}, nil))
	require.Error(t, err)
	assert.Equal(t, "SERVICE_UNAVAILABLE", gqlCode(t, err))
}

// noMembershipTable hides the optional capability of the wrapped store.
type noMembershipTable struct{ datastore.Datastore }
