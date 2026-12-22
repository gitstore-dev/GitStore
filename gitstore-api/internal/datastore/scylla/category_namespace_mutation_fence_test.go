// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCategoryNamespaceMutationFenceInterruption(t *testing.T) {
	first, second := newTestStores(t)
	a := first.(scylla.CategoryNamespaceMutationFenceStore)
	b := second.(scylla.CategoryNamespaceMutationFenceStore)
	ctx := t.Context()
	ns, owner, other := uuid.NewString(), uuid.NewString(), uuid.NewString()

	_, err := a.ReadCategoryNamespaceMutationFence(ctx, ns)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	_, err = a.AcquireCategoryNamespaceMutationFence(ctx, ns, 0, owner)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, a.InitializeCategoryNamespaceMutationFence(ctx, ns))
	state, err := a.ReadCategoryNamespaceMutationFence(ctx, ns)
	require.NoError(t, err)
	require.Equal(t, scylla.CategoryNamespaceMutationFence{}, state)

	// Discard the successful response as if it were lost, then retry on a
	// replacement replica. Nothing clears the durable busy state on restart.
	_, err = a.AcquireCategoryNamespaceMutationFence(ctx, ns, 0, owner)
	require.NoError(t, err)
	require.NoError(t, b.InitializeCategoryNamespaceMutationFence(ctx, ns))
	state, err = b.ReadCategoryNamespaceMutationFence(ctx, ns)
	require.NoError(t, err)
	require.Equal(t, scylla.CategoryNamespaceMutationFence{Epoch: 1, Busy: true, Owner: owner}, state)
	_, err = b.AcquireCategoryNamespaceMutationFence(ctx, ns, 0, other)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.ErrorIs(t, b.CompleteCategoryNamespaceMutationFence(ctx, ns, 1, other), datastore.ErrConflict)
	retry, err := b.AcquireCategoryNamespaceMutationFence(ctx, ns, 0, owner)
	require.NoError(t, err)
	require.Equal(t, state, retry)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, b.CompleteCategoryNamespaceMutationFence(canceled, ns, 1, owner))
	state, err = a.ReadCategoryNamespaceMutationFence(ctx, ns)
	require.NoError(t, err)
	require.True(t, state.Busy)
	require.NoError(t, b.CompleteCategoryNamespaceMutationFence(ctx, ns, 1, owner))
	require.NoError(t, a.CompleteCategoryNamespaceMutationFence(ctx, ns, 1, owner))
	_, err = a.AcquireCategoryNamespaceMutationFence(ctx, ns, 0, owner)
	require.ErrorIs(t, err, datastore.ErrConflict)

	// Even a reused UUID cannot make a late completion release a newer epoch.
	next, err := a.AcquireCategoryNamespaceMutationFence(ctx, ns, 1, owner)
	require.NoError(t, err)
	require.EqualValues(t, 2, next.Epoch)
	require.ErrorIs(t, b.CompleteCategoryNamespaceMutationFence(ctx, ns, 1, owner), datastore.ErrConflict)
	state, err = b.ReadCategoryNamespaceMutationFence(ctx, ns)
	require.NoError(t, err)
	require.Equal(t, next, state)
	require.NoError(t, a.CompleteCategoryNamespaceMutationFence(ctx, ns, 2, owner))
}

func TestCategoryNamespaceMutationFenceConcurrentOwners(t *testing.T) {
	first, second := newTestStores(t)
	stores := []scylla.CategoryNamespaceMutationFenceStore{
		first.(scylla.CategoryNamespaceMutationFenceStore),
		second.(scylla.CategoryNamespaceMutationFenceStore),
	}
	ctx := t.Context()
	ns := uuid.NewString()
	require.NoError(t, stores[0].InitializeCategoryNamespaceMutationFence(ctx, ns))

	type result struct {
		owner string
		err   error
	}
	const contenders = 12
	results := make(chan result, contenders)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range contenders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			owner := uuid.NewString()
			<-start
			_, err := stores[i%len(stores)].AcquireCategoryNamespaceMutationFence(ctx, ns, 0, owner)
			results <- result{owner, err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	var winner string
	for result := range results {
		if result.err == nil {
			require.Empty(t, winner)
			winner = result.owner
		} else {
			require.ErrorIs(t, result.err, datastore.ErrConflict)
		}
	}
	require.NotEmpty(t, winner)
	state, err := stores[1].ReadCategoryNamespaceMutationFence(ctx, ns)
	require.NoError(t, err)
	require.Equal(t, scylla.CategoryNamespaceMutationFence{Epoch: 1, Busy: true, Owner: winner}, state)
	require.NoError(t, stores[0].CompleteCategoryNamespaceMutationFence(ctx, ns, 1, winner))
}

func TestCategoryNamespaceMutationFenceFailsClosed(t *testing.T) {
	first := newTestStore(t)
	fence := first.(scylla.CategoryNamespaceMutationFenceStore)
	raw := newRawSession(t)
	ctx := t.Context()
	owner, ns := uuid.NewString(), uuid.NewString()
	_, err := fence.AcquireCategoryNamespaceMutationFence(ctx, ns, math.MaxInt64, owner)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	_, err = fence.AcquireCategoryNamespaceMutationFence(ctx, "", 0, owner)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	_, err = fence.AcquireCategoryNamespaceMutationFence(ctx, ns, 0, "bad-owner")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	require.NoError(t, raw.Query(
		"INSERT INTO category_mutation_fences_by_namespace (namespace,epoch,phase,owner) VALUES (?,1,'busy',null)", ns,
	).WithContext(ctx).Consistency(gocql.Quorum).Exec())
	_, err = fence.ReadCategoryNamespaceMutationFence(ctx, ns)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, fence.InitializeCategoryNamespaceMutationFence(ctx, ns), datastore.ErrRepairRequired)
	_, err = fence.AcquireCategoryNamespaceMutationFence(ctx, ns, 1, owner)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, fence.CompleteCategoryNamespaceMutationFence(ctx, ns, 1, owner), datastore.ErrRepairRequired)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = fence.ReadCategoryNamespaceMutationFence(canceled, ns)
	require.True(t, errors.Is(err, context.Canceled))
}
