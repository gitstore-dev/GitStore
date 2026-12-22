// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productDirtyRetentionTestStore struct {
	state    productDirtyRetentionState
	rows     []int64
	failAt   int64
	conflict bool
}

func (s *productDirtyRetentionTestStore) load(context.Context, int8) (productDirtyRetentionState, error) {
	return s.state, nil
}

func (s *productDirtyRetentionTestStore) page(_ context.Context, _ int8, state productDirtyRetentionState, through int64, limit int) ([]int64, error) {
	var page []int64
	for _, row := range s.rows {
		if row > state.retired && row <= through && len(page) < limit {
			page = append(page, row)
		}
	}
	return page, nil
}

func (s *productDirtyRetentionTestStore) remove(_ context.Context, _ int8, _ gocql.UUID, revision int64) error {
	if revision == s.failAt {
		return errors.New("delete interrupted")
	}
	for i, row := range s.rows {
		if row == revision {
			s.rows = append(s.rows[:i], s.rows[i+1:]...)
			break
		}
	}
	return nil
}

func (s *productDirtyRetentionTestStore) advance(_ context.Context, _ int8, _ productDirtyRetentionState, next int64) (bool, error) {
	if s.conflict {
		return false, nil
	}
	s.state.retired = next
	return true, nil
}

func TestProductDirtyRetentionDeletesBeforeMovingWatermark(t *testing.T) {
	generation := gocql.TimeUUID()
	store := &productDirtyRetentionTestStore{
		state: productDirtyRetentionState{generation: generation, enabled: true, retired: 1},
		rows:  []int64{2, 4, 5, 7},
	}
	certified := productCoverageEvidence{generation: generation, revision: 5}
	store.failAt = 4
	_, err := advanceProductDirtyRetention(t.Context(), store, 2, certified, 2)
	require.Error(t, err)
	require.EqualValues(t, 1, store.state.retired)
	require.Equal(t, []int64{4, 5, 7}, store.rows)
	store.failAt = 0
	done, err := advanceProductDirtyRetention(t.Context(), store, 2, certified, 2)
	require.NoError(t, err)
	require.True(t, done)
	require.EqualValues(t, 5, store.state.retired)
	require.Equal(t, []int64{7}, store.rows)
}

func TestProductDirtyRetentionRetryAndGenerationFence(t *testing.T) {
	generation := gocql.TimeUUID()
	store := &productDirtyRetentionTestStore{
		state:    productDirtyRetentionState{generation: generation, enabled: true, retired: 1},
		rows:     []int64{2, 3, 5},
		conflict: true,
	}
	certified := productCoverageEvidence{generation: generation, revision: 4}
	_, err := advanceProductDirtyRetention(t.Context(), store, 0, certified, 2)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.EqualValues(t, 1, store.state.retired)
	require.Equal(t, []int64{5}, store.rows)
	store.conflict = false
	done, err := advanceProductDirtyRetention(t.Context(), store, 0, certified, 2)
	require.NoError(t, err)
	require.True(t, done)
	require.EqualValues(t, 4, store.state.retired)
	require.Equal(t, []int64{5}, store.rows)
	store.state.generation = gocql.TimeUUID()
	_, err = advanceProductDirtyRetention(t.Context(), store, 0, certified, 2)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

type productDirtyRetentionShardsTestStore [productNamespaceShardCount]*productDirtyRetentionTestStore

func (s *productDirtyRetentionShardsTestStore) load(ctx context.Context, shard int8) (productDirtyRetentionState, error) {
	return s[shard].load(ctx, shard)
}

func (s *productDirtyRetentionShardsTestStore) page(ctx context.Context, shard int8, state productDirtyRetentionState, through int64, limit int) ([]int64, error) {
	return s[shard].page(ctx, shard, state, through, limit)
}

func (s *productDirtyRetentionShardsTestStore) remove(ctx context.Context, shard int8, generation gocql.UUID, revision int64) error {
	return s[shard].remove(ctx, shard, generation, revision)
}

func (s *productDirtyRetentionShardsTestStore) advance(ctx context.Context, shard int8, state productDirtyRetentionState, next int64) (bool, error) {
	return s[shard].advance(ctx, shard, state, next)
}

func TestProductDirtyRetentionRoundVisitsPopulatedShardsFairly(t *testing.T) {
	var store productDirtyRetentionShardsTestStore
	var through productCoverageSnapshot
	for shard := range store {
		generation := gocql.TimeUUID()
		store[shard] = &productDirtyRetentionTestStore{
			state: productDirtyRetentionState{generation: generation, enabled: true},
		}
		through[shard] = productCoverageEvidence{generation: generation}
	}
	for _, shard := range []int{0, productNamespaceShardCount - 1} {
		for revision := int64(1); revision <= 2*productDriftPageSize+1; revision++ {
			store[shard].rows = append(store[shard].rows, revision)
		}
		through[shard].revision = 2*productDriftPageSize + 1
	}

	for turn := 0; turn < 3; turn++ {
		for _, shard := range []int8{0, productNamespaceShardCount - 1} {
			done, err := advanceProductDirtyRetentionRound(t.Context(), &store, through, shard)
			require.NoError(t, err)
			require.Equal(t, turn == 2 && shard == productNamespaceShardCount-1, done)
		}
		want := min(int64((turn+1)*productDriftPageSize), int64(2*productDriftPageSize+1))
		require.Equal(t, want, store[0].state.retired)
		require.Equal(t, want, store[productNamespaceShardCount-1].state.retired)
	}
}
