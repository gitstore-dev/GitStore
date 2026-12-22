// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"math"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestCategoryProductSameVersionOperationReactivation(t *testing.T) {
	head := categoryProductHead{State: "LIVE", ScopeToken: "birth", ResourceVersion: "7"}
	var material *categoryProductMaterial
	var first, removal categoryProductOperation
	for step, categories := range [][]string{{"a"}, {"b"}, {"a"}} {
		next, err := categoryProductNextOperation(head, "7", categories, "")
		require.NoError(t, err)
		require.Equal(t, int64(step+1), next)
		head.Categories, head.OperationRevision = categories, next
		operation := categoryProductOperation{Head: head}
		state := "ACTIVE"
		if step == 1 {
			state, removal = "ABSENT", operation
		}
		require.NoError(t, categoryProductOperationAllows(operation, head, "a", state))
		require.NoError(t, categoryProductTransitionAllowed(material, next, state, "7", ""))
		material = &categoryProductMaterial{State: state, ResourceVersion: "7", ScopeToken: "birth", OperationRevision: next}
		if step == 0 {
			first = operation
		}
	}
	require.Equal(t, "ACTIVE", material.State)
	require.ErrorIs(t, categoryProductOperationAllows(removal, head, "a", "ABSENT"), datastore.ErrConflict)
	require.ErrorIs(t, categoryProductTransitionAllowed(material, removal.Head.OperationRevision, "ABSENT", "7", ""), datastore.ErrConflict)
	require.ErrorIs(t, categoryProductOperationAllows(first, head, "a", "ACTIVE"), datastore.ErrConflict)
	require.ErrorIs(t, categoryProductTransitionAllowed(material, first.Head.OperationRevision, "ACTIVE", "7", ""), datastore.ErrConflict)

	// An interrupted publication resumes its accepted operation, not a new grant.
	replay, err := categoryProductNextOperation(head, "7", []string{"a"}, "")
	require.NoError(t, err)
	require.Equal(t, head.OperationRevision, replay)
	require.NoError(t, categoryProductTransitionAllowed(material, replay, "ACTIVE", "7", ""))
	head.RegistrationRevision = "another-registration"
	replay, err = categoryProductNextOperation(head, "7", []string{"a"}, "")
	require.NoError(t, err)
	require.Equal(t, int64(3), replay)
}

func TestCategoryProductEarlierOperationRejectedBeforeStorage(t *testing.T) {
	namespaceUID, uid := gocql.UUID{1}, gocql.UUID{2}
	store := &scyllaDatastore{}
	for _, state := range []string{"ACTIVE", "ABSENT"} {
		t.Run(state, func(t *testing.T) {
			operation := categoryProductOperation{NamespaceUID: namespaceUID, ProductUID: uid,
				Head: categoryProductHead{ScopeToken: "birth", OperationRevision: 2}}
			ctx := context.WithValue(t.Context(), categoryProductOperationKey{}, operation)
			current := &categoryProductMaterial{NamespaceUID: namespaceUID, ScopeToken: "birth",
				State: "ACTIVE", ResourceVersion: "7", Revision: "newer-cas", OperationRevision: 3}
			applied, err := store.writeCategoryProductForward(ctx, &datastore.Product{}, uid, "a", 0,
				namespaceUID, "birth", state, "7", "", current)
			require.False(t, applied)
			require.ErrorIs(t, err, datastore.ErrConflict)
		})
	}
}

func TestCategoryProductOperationRetirementAndSourceFences(t *testing.T) {
	current := &categoryProductMaterial{State: "RETIRED", ResourceVersion: "7", OperationRevision: 2}
	require.ErrorIs(t, categoryProductTransitionAllowed(current, 3, "ACTIVE", "7", ""), datastore.ErrConflict)
	current.State = "ABSENT"
	require.NoError(t, categoryProductTransitionAllowed(current, 3, "ACTIVE", "7", ""))
	require.ErrorIs(t, categoryProductTransitionAllowed(current, 3, "ACTIVE", "6", ""), datastore.ErrConflict)
	operation := categoryProductOperation{Head: categoryProductHead{State: "LIVE", ScopeToken: "birth",
		OperationRevision: 3, Categories: []string{"a"}}}
	closing := operation.Head
	closing.State = "CLOSING"
	require.ErrorIs(t, categoryProductOperationAllows(operation, closing, "a", "ACTIVE"), datastore.ErrConflict)
	require.NoError(t, categoryProductOperationAllows(operation, closing, "a", "RETIRED"))
	replacement := operation.Head
	replacement.ScopeToken = "replacement"
	require.ErrorIs(t, categoryProductOperationAllows(operation, replacement, "a", "ACTIVE"), datastore.ErrConflict)
	_, err := categoryProductNextOperation(categoryProductHead{OperationRevision: math.MaxInt64}, "7", []string{"a"}, "")
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestCategoryProductDelayedRetirementDoesNotRewriteGuard(t *testing.T) {
	namespaceUID, uid := gocql.UUID{1}, gocql.UUID{2}
	operation := categoryProductOperation{NamespaceUID: namespaceUID, ProductUID: uid,
		Head: categoryProductHead{State: "CLOSING", ScopeToken: "birth", OperationRevision: 3}}
	ctx := context.WithValue(t.Context(), categoryProductOperationKey{}, operation)
	retired := categoryProductMaterial{NamespaceUID: namespaceUID, ScopeToken: "birth",
		State: "RETIRED", ResourceVersion: "7", Revision: "retired-revision", OperationRevision: 3}

	// A successor can close the head after this worker observed the guard. A
	// nil session ensures the production path performs no additional write.
	store := &scyllaDatastore{}
	applied, err := store.writeCategoryProductForward(ctx, &datastore.Product{}, uid, "a", 0,
		namespaceUID, "birth", "RETIRED", "7", "", &retired)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, "retired-revision", retired.Revision)

	stale := operation
	stale.Head.OperationRevision--
	staleCtx := context.WithValue(t.Context(), categoryProductOperationKey{}, stale)
	applied, err = store.writeCategoryProductForward(staleCtx, &datastore.Product{}, uid, "a", 0,
		namespaceUID, "birth", "RETIRED", "7", "", &retired)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrConflict)

	live := operation
	live.Head.State = "LIVE"
	liveCtx := context.WithValue(t.Context(), categoryProductOperationKey{}, live)
	applied, err = store.writeCategoryProductForward(liveCtx, &datastore.Product{}, uid, "a", 0,
		namespaceUID, "birth", "RETIRED", "7", "", &retired)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrConflict)

	retired.NamespaceUID = gocql.UUID{3}
	applied, err = store.writeCategoryProductForward(ctx, &datastore.Product{}, uid, "a", 0,
		namespaceUID, "birth", "RETIRED", "7", "", &retired)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestCategoryProductStaleEpochRejectedBeforeStorage(t *testing.T) {
	namespaceUID, uid := gocql.UUID{1}, gocql.UUID{2}
	epoch := "F"
	staleEpoch := "E"
	operation := categoryProductOperation{NamespaceUID: namespaceUID, ProductUID: uid,
		Head: categoryProductHead{State: "LIVE", ScopeToken: "birth", OperationRevision: 4, Categories: []string{"a"}, RecoveryEpoch: &staleEpoch}}
	ctx := context.WithValue(t.Context(), categoryProductOperationKey{}, operation)
	current := &categoryProductMaterial{NamespaceUID: namespaceUID, ScopeToken: "birth",
		State: "ACTIVE", ResourceVersion: "7", Revision: "newer-cas", OperationRevision: 4, RecoveryEpoch: &epoch}
	store := &scyllaDatastore{}
	applied, err := store.writeCategoryProductForward(ctx, &datastore.Product{}, uid, "a", 0,
		namespaceUID, "birth", "ACTIVE", "7", "E", current)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrConflict)
}

func TestCategoryProductEpochTransitionGetsDistinctGrant(t *testing.T) {
	// Epoch identities are opaque; their lexical order is irrelevant.
	earlier, later := "zzz-earlier", "aaa-later"
	head := categoryProductHead{State: "LIVE", ScopeToken: "birth", ResourceVersion: "7",
		Categories: []string{"a"}, OperationRevision: 3, RecoveryEpoch: &earlier}
	stale := categoryProductOperation{Head: head}
	revision, err := categoryProductNextOperation(head, "7", head.Categories, later)
	require.NoError(t, err)
	require.Equal(t, int64(4), revision)
	head.OperationRevision, head.RecoveryEpoch = revision, &later
	current := &categoryProductMaterial{State: "ACTIVE", ResourceVersion: "7", OperationRevision: 3, RecoveryEpoch: &earlier}
	require.NoError(t, categoryProductTransitionAllowed(current, revision, "ACTIVE", "7", later))
	current.OperationRevision, current.RecoveryEpoch = revision, &later
	require.ErrorIs(t, categoryProductOperationAllows(stale, head, "a", "ACTIVE"), datastore.ErrConflict)
	require.ErrorIs(t, categoryProductTransitionAllowed(current, stale.Head.OperationRevision, "ACTIVE", "7", earlier), datastore.ErrConflict)
	require.ErrorIs(t, categoryProductTransitionAllowed(current, revision, "ACTIVE", "7", earlier), datastore.ErrConflict,
		"even an aliased operation revision cannot overwrite the epoch")
	stale.Head.OperationRevision = revision
	require.ErrorIs(t, categoryProductOperationAllows(stale, head, "a", "ABSENT"), datastore.ErrConflict)

	operation := categoryProductOperation{Head: head}
	epoch, err := categoryProductPinnedEpoch(operation, "")
	require.NoError(t, err)
	require.Equal(t, later, epoch, "an ordinary writer must not clear a recovery epoch")
	_, err = categoryProductPinnedEpoch(operation, earlier)
	require.ErrorIs(t, err, datastore.ErrConflict)
	replay, err := categoryProductNextOperation(head, "7", head.Categories, later)
	require.NoError(t, err)
	require.Equal(t, revision, replay, "an interrupted worker retains its epoch grant")
	require.NoError(t, categoryProductTransitionAllowed(current, replay, "ACTIVE", "7", later))
}
