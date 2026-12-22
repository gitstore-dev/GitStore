// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

type productListingFenceModel struct {
	fence   *productListingFence
	exists  bool
	loseAck bool
}

func (m *productListingFenceModel) read(context.Context, *productRow) (*productListingFence, bool, error) {
	if m.fence == nil {
		return nil, m.exists, nil
	}
	copy := *m.fence
	return &copy, m.exists, nil
}

func (m *productListingFenceModel) compareAndSwap(_ context.Context, _ *productRow, previous *productListingFence, exists bool, next productListingFence) (bool, error) {
	if m.exists != exists || (m.fence == nil) != (previous == nil) ||
		(m.fence != nil && *m.fence != *previous) {
		return false, nil
	}
	copy := next
	m.fence, m.exists = &copy, true
	if m.loseAck {
		m.loseAck = false
		return false, errors.New("lost acknowledgement")
	}
	return true, nil
}

func TestProductListingFenceRecoveryAndDelayedWorkers(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	intent.UIDClaimGeneration = 1
	store := &productListingFenceModel{loseAck: true}
	require.Error(t, prepareProductListingFence(t.Context(), store, intent, &image.productRow))
	require.NoError(t, prepareProductListingFence(t.Context(), store, intent, &image.productRow))
	old, exists, err := store.read(t.Context(), &image.productRow)
	require.NoError(t, err)

	owner := "22222222-2222-4222-8222-222222222222"
	recovered := intent
	recovered.LeaseEpoch, recovered.LeaseOwner = 1, &owner
	require.NoError(t, prepareProductListingFence(t.Context(), store, recovered, &image.productRow))
	require.NoError(t, verifyProductListingFence(t.Context(), store, recovered, &image.productRow))
	require.ErrorIs(t, verifyProductListingFence(t.Context(), store, intent, &image.productRow), datastore.ErrConflict)
	delayed := *old
	delayed.State = productListingLive
	applied, err := store.compareAndSwap(t.Context(), &image.productRow, old, exists, delayed)
	require.NoError(t, err)
	require.False(t, applied)
	_, err = changeProductListingFence(t.Context(), store, intent, &image.productRow, productListingLive)
	require.ErrorIs(t, err, datastore.ErrConflict)

	store.loseAck = true
	_, err = changeProductListingFence(t.Context(), store, recovered, &image.productRow, productListingLive)
	require.Error(t, err)
	changed, err := changeProductListingFence(t.Context(), store, recovered, &image.productRow, productListingLive)
	require.NoError(t, err)
	require.False(t, changed)
	live, exists, err := store.read(t.Context(), &image.productRow)
	require.NoError(t, err)
	changed, err = changeProductListingFence(t.Context(), store, recovered, &image.productRow, productListingRetired)
	require.NoError(t, err)
	require.True(t, changed)
	applied, err = store.compareAndSwap(t.Context(), &image.productRow, live, exists, *live)
	require.NoError(t, err)
	require.False(t, applied)
	_, err = changeProductListingFence(t.Context(), store, recovered, &image.productRow, productListingLive)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.ErrorIs(t, prepareProductListingFence(t.Context(), store, intent, &image.productRow), datastore.ErrConflict)
}

func TestProductListingFenceCompetingTakeovers(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	intent.UIDClaimGeneration = 1
	store := &productListingFenceModel{}
	require.NoError(t, prepareProductListingFence(t.Context(), store, intent, &image.productRow))
	first, exists, err := store.read(t.Context(), &image.productRow)
	require.NoError(t, err)
	owner := "22222222-2222-4222-8222-222222222222"
	second := intent
	second.LeaseEpoch, second.LeaseOwner = 1, &owner
	require.NoError(t, prepareProductListingFence(t.Context(), store, second, &image.productRow))
	competitor := *first
	competitor.Epoch, competitor.Owner = 1, "33333333-3333-4333-8333-333333333333"
	applied, err := store.compareAndSwap(t.Context(), &image.productRow, first, exists, competitor)
	require.NoError(t, err)
	require.False(t, applied)
	secondOwner := "44444444-4444-4444-8444-444444444444"
	third := second
	third.LeaseEpoch, third.LeaseOwner = 2, &secondOwner
	require.NoError(t, prepareProductListingFence(t.Context(), store, third, &image.productRow))
	require.ErrorIs(t, verifyProductListingFence(t.Context(), store, second, &image.productRow), datastore.ErrConflict)
	_, err = changeProductListingFence(t.Context(), store, second, &image.productRow, productListingLive)
	require.ErrorIs(t, err, datastore.ErrConflict)
}

func TestProductListingFenceTakeoverBeforeFirstWriter(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	intent.UIDClaimGeneration = 1
	store := &productListingFenceModel{}
	before, exists, err := store.read(t.Context(), &image.productRow)
	require.NoError(t, err)
	delayed, err := productListingFenceForIntent(intent, &image.productRow)
	require.NoError(t, err)
	owner := "22222222-2222-4222-8222-222222222222"
	takeover := intent
	takeover.LeaseEpoch, takeover.LeaseOwner = 1, &owner
	require.NoError(t, prepareProductListingFence(t.Context(), store, takeover, &image.productRow))
	_, err = changeProductListingFence(t.Context(), store, takeover, &image.productRow, productListingRetired)
	require.NoError(t, err)
	applied, err := store.compareAndSwap(t.Context(), &image.productRow, before, exists, delayed)
	require.NoError(t, err)
	require.False(t, applied)
	require.ErrorIs(t, prepareProductListingFence(t.Context(), store, intent, &image.productRow), datastore.ErrConflict)
}

func TestRejectedProductListingFenceDoesNotStrandWinner(t *testing.T) {
	image, loser := productRegistryCreateRecoveryFixture(t)
	loser.UIDClaimGeneration = 1
	owner := "22222222-2222-4222-8222-222222222222"
	loser.LeaseEpoch, loser.LeaseOwner = 1, &owner
	winner := loser
	winner.OperationID = "33333333-3333-4333-8333-333333333333"
	winner.LeaseEpoch, winner.LeaseOwner = 0, nil

	for _, scenario := range []struct {
		name     string
		exists   bool
		prepared bool
		expected string
	}{
		{name: "not yet fenced", expected: productListingReserved},
		{name: "existing listing", exists: true, expected: productListingLive},
		{name: "loss discovered after fencing", prepared: true, expected: productListingReserved},
		{name: "existing listing already fenced", exists: true, prepared: true, expected: productListingLive},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			store := &productListingFenceModel{exists: scenario.exists}
			if scenario.prepared {
				require.NoError(t, prepareProductListingFence(t.Context(), store, loser, &image.productRow))
			}
			delayed, existed, err := store.read(t.Context(), &image.productRow)
			require.NoError(t, err)
			delayedWrite, err := productListingFenceForIntent(loser, &image.productRow)
			require.NoError(t, err)

			// A crash or lost response after the marker CAS must be resumable.
			store.loseAck = true
			require.Error(t, releaseRejectedProductListingFence(t.Context(), store, loser, &image.productRow))
			require.NoError(t, releaseRejectedProductListingFence(t.Context(), store, loser, &image.productRow))
			require.Equal(t, scenario.expected, store.fence.State)
			applied, err := store.compareAndSwap(t.Context(), &image.productRow, delayed, existed, delayedWrite)
			require.NoError(t, err)
			require.False(t, applied, "a delayed losing CAS must not restore its fence")
			require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loser, &image.productRow), datastore.ErrConflict)
			later := loser
			later.LeaseEpoch++
			require.ErrorIs(t, prepareProductListingFence(t.Context(), store, later, &image.productRow), datastore.ErrConflict)
			require.NoError(t, prepareProductListingFence(t.Context(), store, winner, &image.productRow))
			require.Equal(t, winner.OperationID, store.fence.Operation)
			require.Equal(t, scenario.expected, store.fence.State)
			require.NoError(t, releaseRejectedProductListingFence(t.Context(), store, loser, &image.productRow))
			require.Equal(t, winner.OperationID, store.fence.Operation, "cleanup must not modify the winner")
		})
	}
}

func TestRejectedProductListingCleanupRespectsOtherOwners(t *testing.T) {
	image, loser := productRegistryCreateRecoveryFixture(t)
	loser.UIDClaimGeneration = 1
	owner := "22222222-2222-4222-8222-222222222222"
	loser.LeaseEpoch, loser.LeaseOwner = 1, &owner
	winner := loser
	winner.OperationID = "33333333-3333-4333-8333-333333333333"
	store := &productListingFenceModel{}
	require.NoError(t, prepareProductListingFence(t.Context(), store, winner, &image.productRow))
	require.NoError(t, releaseRejectedProductListingFence(t.Context(), store, loser, &image.productRow))
	require.Equal(t, winner.OperationID, store.fence.Operation)

	store = &productListingFenceModel{}
	newer := loser
	newer.LeaseEpoch++
	require.NoError(t, prepareProductListingFence(t.Context(), store, newer, &image.productRow))
	require.ErrorIs(t, releaseRejectedProductListingFence(t.Context(), store, loser, &image.productRow), datastore.ErrConflict)
	require.Equal(t, newer.LeaseEpoch, store.fence.Epoch)
}

func TestRejectedProductListingFencesPersistAcrossLosers(t *testing.T) {
	image, old := productRegistryCreateRecoveryFixture(t)
	old.UIDClaimGeneration = 1
	loserA := old
	loserA.UIDClaimGeneration = 2
	loserA.OperationID = "22222222-2222-4222-8222-222222222222"
	loserB := loserA
	loserB.OperationID = "33333333-3333-4333-8333-333333333333"
	winner := loserA
	winner.OperationID = "44444444-4444-4444-8444-444444444444"

	t.Run("older generation", func(t *testing.T) {
		store := &productListingFenceModel{}
		require.NoError(t, prepareProductListingFence(t.Context(), store, old, &image.productRow))
		before, exists, err := store.read(t.Context(), &image.productRow)
		require.NoError(t, err)
		delayed, err := productListingFenceForIntent(loserA, &image.productRow)
		require.NoError(t, err)
		require.NoError(t, releaseRejectedProductListingFence(t.Context(), store, loserA, &image.productRow))
		applied, err := store.compareAndSwap(t.Context(), &image.productRow, before, exists, delayed)
		require.NoError(t, err)
		require.False(t, applied)
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
		require.NoError(t, prepareProductListingFence(t.Context(), store, winner, &image.productRow))
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
	})

	t.Run("two losers", func(t *testing.T) {
		store := &productListingFenceModel{}
		require.NoError(t, releaseRejectedProductListingFence(t.Context(), store, loserA, &image.productRow))
		before, exists, err := store.read(t.Context(), &image.productRow)
		require.NoError(t, err)
		delayed, err := productListingFenceForIntent(loserB, &image.productRow)
		require.NoError(t, err)
		require.NoError(t, releaseRejectedProductListingFence(t.Context(), store, loserB, &image.productRow))
		applied, err := store.compareAndSwap(t.Context(), &image.productRow, before, exists, delayed)
		require.NoError(t, err)
		require.False(t, applied)
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserB, &image.productRow), datastore.ErrConflict)
		require.NoError(t, prepareProductListingFence(t.Context(), store, winner, &image.productRow))
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserB, &image.productRow), datastore.ErrConflict)
		successor := winner
		successor.UIDClaimGeneration = 3
		successor.OperationID = "55555555-5555-4555-8555-555555555555"
		require.NoError(t, prepareProductListingFence(t.Context(), store, successor, &image.productRow))
		require.Empty(t, store.fence.Rejected)
		require.NoError(t, releaseRejectedProductListingFence(t.Context(), store, loserA, &image.productRow))
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
	})

	t.Run("legacy marker survives transfer", func(t *testing.T) {
		fence, err := productListingFenceForIntent(loserA, &image.productRow)
		require.NoError(t, err)
		fence.Operation = productListingRejected + loserA.OperationID
		store := &productListingFenceModel{fence: &fence, exists: true}
		require.NoError(t, prepareProductListingFence(t.Context(), store, winner, &image.productRow))
		require.ErrorIs(t, prepareProductListingFence(t.Context(), store, loserA, &image.productRow), datastore.ErrConflict)
	})
}
