// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"fmt"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductDirtyReplayCursorFencesRoundsAndPages(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	generation := gocql.TimeUUID()
	round := newID()
	init := func(backend datastore.Datastore, id string, epoch int64, after int64) error {
		return scylla.InitializeProductDirtyReplayForTest(ctx, backend, id, epoch, 2, generation, after, 5)
	}

	require.NoError(t, init(first, round, 1, 0))
	require.NoError(t, init(second, round, 1, 0))
	require.NoError(t, raw.Query(
		"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,coverage_generation,dirty_enabled,dirty_retired_revision) VALUES (?,?,?,?,?)",
		int8(2), "", generation, true, int64(0),
	).Exec())
	product := newID()
	for productNamespaceShardForTest(product) != 2 {
		product = newID()
	}
	for _, revision := range []int{1, 3, 5} {
		key := fmt.Sprintf("~drift/%s/%020d", generation, revision)
		payload := fmt.Sprintf(`{"namespace_uid":%q,"product_uid":%q,"operation_id":%q,"created":"2025-01-01T00:00:00Z","names":["example"]}`, newID(), product, newID())
		require.NoError(t, raw.Query(
			"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,intent_payload) VALUES (?,?,?)",
			int8(2), key, payload,
		).Exec())
	}
	revisions, err := scylla.PageProductDirtyReplayForTest(ctx, first, 2, 2)
	require.NoError(t, err)
	require.Equal(t, []int64{1, 3}, revisions)
	stale, err := scylla.ReadProductDirtyReplayCheckpointForTest(ctx, first, 2)
	require.NoError(t, err)
	next := newID()
	require.NoError(t, init(second, next, 2, 3))
	applied, err := scylla.SaveProductDirtyReplayCheckpointForTest(ctx, first, stale, 3)
	require.NoError(t, err)
	require.False(t, applied, "a prior epoch must not replace the new checkpoint")
	require.ErrorIs(t, init(first, round, 1, 0), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, init(first, newID(), 2, 3), datastore.ErrRepairRequired)
	epoch, after, through, err := scylla.LoadProductDirtyReplayForTest(ctx, first, 2)
	require.NoError(t, err)
	require.EqualValues(t, 2, epoch)
	require.EqualValues(t, 3, after)
	require.EqualValues(t, 5, through)
	revisions, err = scylla.PageProductDirtyReplayForTest(ctx, second, 2, 2)
	require.NoError(t, err)
	require.Equal(t, []int64{5}, revisions)
	other := newID()
	for productNamespaceShardForTest(other) == 2 {
		other = newID()
	}
	invalid := fmt.Sprintf(`{"namespace_uid":%q,"product_uid":%q,"operation_id":%q,"created":"2025-01-01T00:00:00Z","names":["example"]}`, newID(), other, newID())
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET intent_payload=? WHERE queue_shard=? AND operation_id=?",
		invalid, int8(2), fmt.Sprintf("~drift/%s/%020d", generation, 5),
	).Exec())
	_, err = scylla.PageProductDirtyReplayForTest(ctx, second, 2, 2)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}
