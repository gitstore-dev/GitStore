// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductRepositoryFenceOrdersOwnershipAndRetirement(t *testing.T) {
	first := productRepositoryFence{
		Generation: 1, Operation: uuid.NewString(), NamespaceUID: uuid.NewString(),
		CreatedMillis: 1000, State: productRepositoryLive,
	}
	require.NoError(t, validateProductRepositoryFence(first))
	encoded, err := encodeProductRepositoryFence(first)
	require.NoError(t, err)
	decoded, err := decodeProductRepositoryFence(encoded)
	require.NoError(t, err)
	require.Equal(t, first, decoded)

	retired := first
	retired.State = productRepositoryRetired
	require.NoError(t, compareProductRepositoryFence(&first, retired))
	require.ErrorIs(t, compareProductRepositoryFence(&retired, first), datastore.ErrConflict)

	takeover := first
	takeover.LeaseEpoch = 1
	takeover.LeaseOwner = uuid.NewString()
	require.NoError(t, compareProductRepositoryFence(&first, takeover))
	require.ErrorIs(t, compareProductRepositoryFence(&takeover, first), datastore.ErrConflict)
	foreignOwner := takeover
	foreignOwner.LeaseOwner = uuid.NewString()
	require.ErrorIs(t, compareProductRepositoryFence(&takeover, foreignOwner), datastore.ErrConflict)

	replacement := first
	replacement.Generation++
	replacement.Operation = uuid.NewString()
	replacement.NamespaceUID = uuid.NewString()
	require.NoError(t, compareProductRepositoryFence(&retired, replacement))
	require.ErrorIs(t, compareProductRepositoryFence(&replacement, first), datastore.ErrConflict)

	foreign := first
	foreign.Operation = uuid.NewString()
	require.ErrorIs(t, compareProductRepositoryFence(&first, foreign), datastore.ErrConflict)
	foreign = first
	foreign.NamespaceUID = uuid.NewString()
	require.ErrorIs(t, compareProductRepositoryFence(&first, foreign), datastore.ErrConflict)
	foreign.LeaseEpoch = 1
	foreign.LeaseOwner = uuid.NewString()
	require.ErrorIs(t, compareProductRepositoryFence(&first, foreign), datastore.ErrConflict)
}

func TestProductRepositoryFenceRejectsMalformedMarkers(t *testing.T) {
	for _, value := range []string{"", "{}", `{"generation":1} trailing`, `{"extra":true}`} {
		_, err := decodeProductRepositoryFence(value)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

type productRepositoryTestStore struct {
	marker  *string
	live    bool
	loseAck bool
}

func (s *productRepositoryTestStore) read(context.Context, *productRow, int8) (*string, error) {
	if s.marker == nil {
		return nil, nil
	}
	copy := *s.marker
	return &copy, nil
}

func (s *productRepositoryTestStore) compareAndSwap(_ context.Context, _ *productRow, _ int8, before *string, next, state string) (bool, error) {
	if (before == nil) != (s.marker == nil) || before != nil && *before != *s.marker {
		return false, nil
	}
	fence, err := decodeProductRepositoryFence(next)
	if err != nil {
		return false, err
	}
	if fence.State != state {
		return false, errors.New("marker and membership states differ")
	}
	s.marker = &next
	if state != productRepositoryReserved {
		s.live = state == productRepositoryLive
	}
	if s.loseAck {
		s.loseAck = false
		return false, errors.New("lost acknowledgement")
	}
	return true, nil
}

func TestProductRepositoryRetirementSurvivesRecoveryTakeover(t *testing.T) {
	namespace := gocql.UUID{1}
	uid := gocql.UUID{2}
	repository := gocql.UUID{3}
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	row := &productRow{NamespaceUID: namespace, UID: uid, RepositoryID: &repository,
		Namespace: "shop", Name: "product", CreationTimestamp: created}
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductUID: uid, CreationTimestamp: created,
		UIDClaimGeneration: 1, OperationID: uuid.NewString(),
	}
	store := &productRepositoryTestStore{}
	ctx := t.Context()
	require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryLive))
	oldMarker, err := store.read(ctx, row, 0)
	require.NoError(t, err)
	require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryRetired))
	require.False(t, store.live)

	staleApplied, err := store.compareAndSwap(ctx, row, 0, oldMarker, *oldMarker, productRepositoryLive)
	require.NoError(t, err)
	require.False(t, staleApplied, "a delayed pre-retirement write must fail its CAS")

	owner := uuid.NewString()
	recovery := intent
	recovery.LeaseEpoch, recovery.LeaseOwner = 1, &owner
	store.loseAck = true
	require.Error(t, changeProductRepositoryMembership(ctx, store, recovery, row, productRepositoryReserved))
	require.NoError(t, changeProductRepositoryMembership(ctx, store, recovery, row, productRepositoryReserved))
	fence, err := decodeProductRepositoryFence(*store.marker)
	require.NoError(t, err)
	require.Equal(t, productRepositoryRetired, fence.State)
	require.EqualValues(t, 1, fence.LeaseEpoch)
	require.False(t, store.live)
	require.ErrorIs(t, changeProductRepositoryMembership(ctx, store, recovery, row, productRepositoryLive), datastore.ErrConflict)

	next := intent
	next.UIDClaimGeneration++
	next.OperationID = uuid.NewString()
	require.NoError(t, changeProductRepositoryMembership(ctx, store, next, row, productRepositoryLive))
	require.True(t, store.live)
	require.ErrorIs(t, changeProductRepositoryMembership(ctx, store, recovery, row, productRepositoryRetired), datastore.ErrConflict)
	require.True(t, store.live)
}

func TestProductRepositoryRepairWaitsForRetirementAndFencesNewWriter(t *testing.T) {
	namespace, uid, repository, other := gocql.UUID{1}, gocql.UUID{2}, gocql.UUID{3}, gocql.UUID{4}
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	row := &productRow{NamespaceUID: namespace, UID: uid, RepositoryID: &repository,
		Namespace: "shop", Name: "product", CreationTimestamp: created}
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductUID: uid, CreationTimestamp: created,
		UIDClaimGeneration: 1, OperationID: uuid.NewString(),
	}
	projection := ProjectionRecord{Table: repositoryResourcesTable, Kind: "Product", UID: uid.String(),
		RepositoryID: repository.String(), Namespace: row.Namespace, Name: row.Name,
		CreationTimestamp: created, Shard: categoryProductShard(uid.String())}
	action := RepairAction{Type: RepairDelete, Kind: "Product", UID: uid.String(),
		ExpectedResourceVersion: "1", Before: &projection}
	store := &productRepositoryTestStore{}
	ctx := t.Context()
	require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryLive))

	authorityReads := 0
	var concurrent func()
	ops := productRepositoryRepairOps{
		read: func(ctx context.Context, _ ProjectionRecord) (*string, error) {
			return store.read(ctx, row, projection.Shard)
		},
		authority: func(context.Context, string) (*AuthoritativeResource, error) {
			authorityReads++
			if concurrent != nil {
				concurrent()
			}
			return &AuthoritativeResource{Kind: "Product", UID: uid.String(), ResourceVersion: "1",
				RepositoryID: other.String()}, nil
		},
		apply: func(ctx context.Context, _ RepairAction, marker *string) (bool, error) {
			return store.compareAndSwap(ctx, row, projection.Shard, marker, *marker, productRepositoryRetired)
		},
	}
	applied, err := repairProductRepository(ctx, action, ops)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.False(t, applied)
	require.Equal(t, 0, authorityReads)
	require.True(t, store.live, "prepublished membership must protect its repository")

	require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryRetired))
	store.live = true // A retained dangling projection discovered by an audit.
	applied, err = repairProductRepository(ctx, action, ops)
	require.NoError(t, err)
	require.True(t, applied)
	require.False(t, store.live)

	store.live = true
	next := intent
	next.UIDClaimGeneration++
	next.OperationID = uuid.NewString()
	concurrent = func() {
		require.NoError(t, changeProductRepositoryMembership(ctx, store, next, row, productRepositoryLive))
	}
	applied, err = repairProductRepository(ctx, action, ops)
	require.NoError(t, err)
	require.False(t, applied, "a new writer must invalidate the repair CAS")
	require.True(t, store.live)
}

func TestProductRepositoryRepairPreservesCurrentAuthority(t *testing.T) {
	uid, repository := gocql.UUID{2}, gocql.UUID{3}
	projection := ProjectionRecord{Table: repositoryResourcesTable, Kind: "Product", UID: uid.String(),
		RepositoryID: repository.String(), Shard: categoryProductShard(uid.String())}
	action := RepairAction{Type: RepairDelete, Kind: "Product", UID: uid.String(),
		ExpectedResourceVersion: "1", Before: &projection}
	fence := productRepositoryFence{Generation: 1, Operation: uuid.NewString(), NamespaceUID: uuid.NewString(),
		State: productRepositoryRetired}
	marker, err := encodeProductRepositoryFence(fence)
	require.NoError(t, err)
	ops := productRepositoryRepairOps{
		read: func(context.Context, ProjectionRecord) (*string, error) { return &marker, nil },
		authority: func(context.Context, string) (*AuthoritativeResource, error) {
			return &AuthoritativeResource{ResourceVersion: "1", RepositoryID: repository.String()}, nil
		},
		apply: func(context.Context, RepairAction, *string) (bool, error) {
			t.Fatal("repair must not remove current authority's membership")
			return false, nil
		},
	}
	applied, err := repairProductRepository(t.Context(), action, ops)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, applied)
}

func TestProductRepositoryRepairRestoresLiveMembershipOnlyForCurrentAuthority(t *testing.T) {
	namespace, uid, repository, other := gocql.UUID{1}, gocql.UUID{2}, gocql.UUID{3}, gocql.UUID{4}
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	row := &productRow{NamespaceUID: namespace, UID: uid, RepositoryID: &repository,
		Namespace: "shop", Name: "product", CreationTimestamp: created}
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductUID: uid, CreationTimestamp: created,
		UIDClaimGeneration: 1, OperationID: uuid.NewString(),
	}
	projection := ProjectionRecord{Table: repositoryResourcesTable, Kind: "Product", UID: uid.String(),
		RepositoryID: repository.String(), Namespace: row.Namespace, Name: row.Name,
		CreationTimestamp: created, Shard: categoryProductShard(uid.String())}
	action := RepairAction{Type: RepairInsert, Kind: "Product", UID: uid.String(),
		ExpectedResourceVersion: "1", After: &projection}
	store := &productRepositoryTestStore{}
	ctx := t.Context()
	require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryLive))
	store.live = false
	authority := &AuthoritativeResource{Kind: "Product", UID: uid.String(), ResourceVersion: "1",
		RepositoryID: other.String(), Namespace: row.Namespace, Name: row.Name, CreationTimestamp: created}
	var concurrent func()
	ops := productRepositoryRepairOps{
		read: func(ctx context.Context, _ ProjectionRecord) (*string, error) {
			return store.read(ctx, row, projection.Shard)
		},
		authority: func(context.Context, string) (*AuthoritativeResource, error) {
			if concurrent != nil {
				concurrent()
			}
			return authority, nil
		},
		apply: func(ctx context.Context, _ RepairAction, marker *string) (bool, error) {
			return store.compareAndSwap(ctx, row, projection.Shard, marker, *marker, productRepositoryLive)
		},
	}
	applied, err := repairProductRepository(ctx, action, ops)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, applied)
	require.False(t, store.live)

	authority.RepositoryID = repository.String()
	applied, err = repairProductRepository(ctx, action, ops)
	require.NoError(t, err)
	require.True(t, applied)
	require.True(t, store.live)

	stale := projection
	stale.Name = "stale"
	update := RepairAction{Type: RepairUpdate, Kind: "Product", UID: uid.String(),
		ExpectedResourceVersion: "1", Before: &stale, After: &projection}
	applied, err = repairProductRepository(ctx, update, ops)
	require.NoError(t, err)
	require.True(t, applied)

	store.live = false
	concurrent = func() {
		require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryRetired))
	}
	applied, err = repairProductRepository(ctx, action, ops)
	require.NoError(t, err)
	require.False(t, applied, "retirement must invalidate a delayed repair")
	require.False(t, store.live)
}

func TestProductRepositoryRepairWithMissingMarker(t *testing.T) {
	namespace, uid, repository := gocql.UUID{1}, gocql.UUID{2}, gocql.UUID{3}
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	row := &productRow{NamespaceUID: namespace, UID: uid, RepositoryID: &repository,
		Namespace: "shop", Name: "product", CreationTimestamp: created}
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductUID: uid, CreationTimestamp: created,
		UIDClaimGeneration: 1, OperationID: uuid.NewString(),
	}
	projection := ProjectionRecord{Table: repositoryResourcesTable, Kind: "Product", UID: uid.String(),
		RepositoryID: repository.String(), Namespace: row.Namespace, Name: row.Name,
		CreationTimestamp: created, Shard: categoryProductShard(uid.String())}
	insert := RepairAction{Type: RepairInsert, Kind: "Product", UID: uid.String(),
		ExpectedResourceVersion: "1", After: &projection}
	remove := RepairAction{Type: RepairDelete, Kind: "Product", UID: uid.String(),
		RequireAbsentResource: true, Before: &projection}
	current := &AuthoritativeResource{Kind: "Product", UID: uid.String(), ResourceVersion: "1",
		RepositoryID: repository.String(), Namespace: row.Namespace, Name: row.Name, CreationTimestamp: created}
	store := &productRepositoryTestStore{}
	var concurrent func()
	ops := productRepositoryRepairOps{
		read: func(ctx context.Context, _ ProjectionRecord) (*string, error) {
			return store.read(ctx, row, projection.Shard)
		},
		authority: func(context.Context, string) (*AuthoritativeResource, error) {
			if concurrent != nil {
				concurrent()
			}
			return current, nil
		},
		apply: func(_ context.Context, action RepairAction, before *string) (bool, error) {
			if (before == nil) != (store.marker == nil) || before != nil && *before != *store.marker {
				return false, nil
			}
			store.live = action.Type != RepairDelete
			return true, nil
		},
	}
	ctx := t.Context()
	applied, err := repairProductRepository(ctx, insert, ops)
	require.NoError(t, err)
	require.True(t, applied)
	require.True(t, store.live)
	require.Nil(t, store.marker)

	stale := projection
	stale.Name = "stale"
	update := RepairAction{Type: RepairUpdate, Kind: "Product", UID: uid.String(),
		ExpectedResourceVersion: "1", Before: &stale, After: &projection}
	applied, err = repairProductRepository(ctx, update, ops)
	require.NoError(t, err)
	require.True(t, applied)

	current = nil
	applied, err = repairProductRepository(ctx, remove, ops)
	require.NoError(t, err)
	require.True(t, applied)
	require.False(t, store.live)
	require.Nil(t, store.marker)

	current = &AuthoritativeResource{Kind: "Product", UID: uid.String(), ResourceVersion: "1",
		RepositoryID: repository.String(), Namespace: row.Namespace, Name: row.Name, CreationTimestamp: created}
	concurrent = func() {
		require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryRetired))
	}
	applied, err = repairProductRepository(ctx, insert, ops)
	require.NoError(t, err)
	require.False(t, applied, "retirement must invalidate a null-marker insertion")
	require.False(t, store.live)

	store = &productRepositoryTestStore{}
	current = nil
	store.live = true
	concurrent = func() {
		require.NoError(t, changeProductRepositoryMembership(ctx, store, intent, row, productRepositoryLive))
	}
	applied, err = repairProductRepository(ctx, remove, ops)
	require.NoError(t, err)
	require.False(t, applied, "a writer's reservation must invalidate a null-marker repair")
	require.True(t, store.live, "repair must not remove prepublished membership")
}
