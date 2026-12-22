// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productNameFenceModel struct {
	snapshot productNameSnapshot
	loseAck  bool
}

func (m *productNameFenceModel) read(context.Context, *productRow) (productNameSnapshot, error) {
	result := m.snapshot
	if result.Raw != nil {
		fence, err := decodeProductNameFence(*result.Raw)
		if err != nil {
			return result, err
		}
		result.Fence = &fence
	}
	return result, nil
}

func (m *productNameFenceModel) compareAndSwap(_ context.Context, _ *productRow, previous productNameSnapshot, next productNameFence, uid gocql.UUID, created time.Time) (bool, error) {
	if previous.Exists != m.snapshot.Exists || previous.UID != m.snapshot.UID ||
		!scyllaTimestampEqual(previous.Created, m.snapshot.Created) ||
		(previous.Raw == nil) != (m.snapshot.Raw == nil) ||
		(previous.Raw != nil && *previous.Raw != *m.snapshot.Raw) {
		return false, nil
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	value := string(raw)
	m.snapshot = productNameSnapshot{Exists: true, UID: uid, Created: created, Raw: &value}
	if m.loseAck {
		m.loseAck = false
		return false, errors.New("lost acknowledgement")
	}
	return true, nil
}

func TestProductNameFenceTakeoverAndRetirement(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	intent.NameClaimGeneration = 1
	store := &productNameFenceModel{loseAck: true}
	require.Error(t, prepareProductNameFence(t.Context(), store, intent, &image.productRow))
	require.NoError(t, prepareProductNameFence(t.Context(), store, intent, &image.productRow))
	old, err := store.read(t.Context(), &image.productRow)
	require.NoError(t, err)
	owner := "22222222-2222-4222-8222-222222222222"
	takeover := intent
	takeover.LeaseEpoch, takeover.LeaseOwner = 1, &owner
	require.NoError(t, prepareProductNameFence(t.Context(), store, takeover, &image.productRow))
	stale := *old.Fence
	stale.State = productListingLive
	applied, err := store.compareAndSwap(t.Context(), &image.productRow, old, stale, old.UID, old.Created)
	require.NoError(t, err)
	require.False(t, applied)
	_, err = changeProductNameFence(t.Context(), store, intent, &image.productRow, productListingLive)
	require.ErrorIs(t, err, datastore.ErrConflict)
	store.loseAck = true
	_, err = changeProductNameFence(t.Context(), store, takeover, &image.productRow, productListingLive)
	require.Error(t, err)
	_, err = changeProductNameFence(t.Context(), store, takeover, &image.productRow, productListingLive)
	require.NoError(t, err)
	store.loseAck = true
	_, err = changeProductNameFence(t.Context(), store, takeover, &image.productRow, productListingRetired)
	require.Error(t, err)
	_, err = changeProductNameFence(t.Context(), store, takeover, &image.productRow, productListingRetired)
	require.NoError(t, err)
	_, err = changeProductNameFence(t.Context(), store, takeover, &image.productRow, productListingLive)
	require.ErrorIs(t, err, datastore.ErrConflict)
}

func TestProductCanonicalWriteFenceRejectsStaleOwner(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	intent.UIDClaimGeneration = 1
	store := &productNameFenceModel{}
	require.NoError(t, prepareProductCanonicalFence(t.Context(), store, intent, &image.productRow))
	ctx := productIntentContext(t.Context(), intent)
	original, err := productCanonicalWriteFence(ctx, store, &image.productRow)
	require.NoError(t, err)

	owner := "22222222-2222-4222-8222-222222222222"
	takeover := intent
	takeover.LeaseEpoch, takeover.LeaseOwner = 1, &owner
	require.NoError(t, prepareProductCanonicalFence(t.Context(), store, takeover, &image.productRow))
	_, err = productCanonicalWriteFence(ctx, store, &image.productRow)
	require.ErrorIs(t, err, datastore.ErrConflict)
	current, err := productCanonicalWriteFence(productIntentContext(t.Context(), takeover), store, &image.productRow)
	require.NoError(t, err)
	require.NotEqual(t, original, current)
}

func TestDeletedProductClaimsWaitForCanonicalRetirement(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	intent.Operation = "delete"
	intent.UIDClaimGeneration = 1
	store := &productNameFenceModel{}
	ctx := t.Context()
	require.NoError(t, prepareProductCanonicalFence(ctx, store, intent, &image.productRow))
	old, err := store.read(ctx, &image.productRow)
	require.NoError(t, err)

	released := false
	release := func() error {
		released = true
		return nil
	}
	store.loseAck = true
	require.Error(t, releaseDeletedProductClaims(ctx, store, intent, &image.productRow, release))
	require.False(t, released, "an uncertain retirement must not release the claims")
	require.NoError(t, releaseDeletedProductClaims(ctx, store, intent, &image.productRow, release))
	require.True(t, released)

	delayed := *old.Fence
	delayed.State = productListingLive
	applied, err := store.compareAndSwap(ctx, &image.productRow, old, delayed, old.UID, old.Created)
	require.NoError(t, err)
	require.False(t, applied, "a delayed pre-retirement write must not revive the projection")
	_, err = changeProductNameFence(ctx, store, productUIDFenceIntent(intent), &image.productRow, productListingLive)
	require.ErrorIs(t, err, datastore.ErrConflict)
}

func TestProductNameFenceRejectsMultipleDelayedOperations(t *testing.T) {
	image, first := productRegistryCreateRecoveryFixture(t)
	first.NameClaimGeneration = 1
	store := &productNameFenceModel{}
	require.NoError(t, prepareProductNameFence(t.Context(), store, first, &image.productRow))
	_, err := changeProductNameFence(t.Context(), store, first, &image.productRow, productListingRetired)
	require.NoError(t, err)
	loserA := first
	loserA.NameClaimGeneration = 2
	loserA.OperationID = "22222222-2222-4222-8222-222222222222"
	loserB := loserA
	loserB.OperationID = "33333333-3333-4333-8333-333333333333"
	winner := loserA
	winner.OperationID = "44444444-4444-4444-8444-444444444444"
	before, err := store.read(t.Context(), &image.productRow)
	require.NoError(t, err)
	require.NoError(t, rejectProductNameFence(t.Context(), store, loserA, &image.productRow))
	require.NoError(t, rejectProductNameFence(t.Context(), store, loserB, &image.productRow))
	delayed := *before.Fence
	delayed.Generation, delayed.Operation, delayed.State = 2, loserA.OperationID, productListingReserved
	applied, err := store.compareAndSwap(t.Context(), &image.productRow, before, delayed, before.UID, before.Created)
	require.NoError(t, err)
	require.False(t, applied)
	require.ErrorIs(t, prepareProductNameFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
	require.ErrorIs(t, prepareProductNameFence(t.Context(), store, loserB, &image.productRow), datastore.ErrConflict)
	require.NoError(t, prepareProductNameFence(t.Context(), store, winner, &image.productRow))
	require.ErrorIs(t, prepareProductNameFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
}

func TestProductNameFencePreventsRetiredNamespaceReturn(t *testing.T) {
	image, old := productRegistryCreateRecoveryFixture(t)
	old.NameClaimGeneration = 1
	store := &productNameFenceModel{}
	require.NoError(t, prepareProductNameFence(t.Context(), store, old, &image.productRow))
	_, err := changeProductNameFence(t.Context(), store, old, &image.productRow, productListingRetired)
	require.NoError(t, err)
	replacement := image.productRow
	replacement.NamespaceUID = gocql.UUID{1, 2, 3}
	replacement.UID = gocql.UUID{4, 5, 6}
	next := old
	next.NamespaceUID, next.ProductUID = replacement.NamespaceUID, replacement.UID
	next.OperationID = "22222222-2222-4222-8222-222222222222"
	require.NoError(t, prepareProductNameFence(t.Context(), store, next, &replacement))
	require.ErrorIs(t, prepareProductNameFence(t.Context(), store, old, &image.productRow), datastore.ErrConflict)
}

func TestRejectedProductCreateHidesOnlyItsOwnPublication(t *testing.T) {
	image, loser := productRegistryCreateRecoveryFixture(t)
	loser.NameClaimGeneration = 1
	store := &productNameFenceModel{}
	require.NoError(t, prepareProductNameFence(t.Context(), store, loser, &image.productRow))
	_, err := changeProductNameFence(t.Context(), store, loser, &image.productRow, productListingLive)
	require.NoError(t, err)
	require.NoError(t, rejectProductNameFence(t.Context(), store, loser, &image.productRow))
	snapshot, err := store.read(t.Context(), &image.productRow)
	require.NoError(t, err)
	require.Equal(t, productListingReserved, snapshot.Fence.State)

	winnerRow := image.productRow
	winnerRow.UID = gocql.UUID{4, 5, 6}
	winner := loser
	winner.ProductUID = winnerRow.UID
	winner.OperationID = "22222222-2222-4222-8222-222222222222"
	require.NoError(t, prepareProductNameFence(t.Context(), store, winner, &winnerRow))
	_, err = changeProductNameFence(t.Context(), store, loser, &image.productRow, productListingLive)
	require.ErrorIs(t, err, datastore.ErrConflict)

	legacy := &productNameFenceModel{snapshot: productNameSnapshot{
		Exists: true, UID: image.UID, Created: image.CreationTimestamp,
	}}
	require.NoError(t, prepareProductNameFence(t.Context(), legacy, loser, &image.productRow))
	require.NoError(t, rejectProductNameFence(t.Context(), legacy, loser, &image.productRow))
	snapshot, err = legacy.read(t.Context(), &image.productRow)
	require.NoError(t, err)
	require.Equal(t, productListingLive, snapshot.Fence.State)
}
