// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductDirtyRetentionConcurrentReplicasDoNotDeletePastCertificate(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	generation := gocql.TimeUUID()
	const shard int8 = 2
	require.NoError(t, raw.Query(
		"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision) VALUES (?,?,?,?,?,?)",
		shard, "", generation, int64(5), true, int64(0),
	).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,attempt,last_error_class,intent_payload) VALUES (?,?,?,?,?)",
		shard, newID(), 2, "conflict", "{}",
	).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id) VALUES (?,?)",
		shard, "!namespace/blocker",
	).Exec())
	for revision := 1; revision <= 5; revision++ {
		require.NoError(t, raw.Query(
			"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,intent_payload) VALUES (?,?,?)",
			shard, fmt.Sprintf("~drift/%s/%020d", generation, revision), "{}",
		).Exec())
	}
	sampler := first.(interface {
		SampleProductMutationRecovery(context.Context, int, int) (datastore.ProductMutationRecoverySample, error)
	})
	sample, err := sampler.SampleProductMutationRecovery(ctx, int(shard), 32)
	require.NoError(t, err)
	require.EqualValues(t, 1, sample.Pending)
	require.EqualValues(t, 1, sample.Retried)
	require.EqualValues(t, 1, sample.Conflicts)
	require.EqualValues(t, 1, sample.Aged)
	require.GreaterOrEqual(t, sample.OldestAge, 0.0)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, store := range []datastore.Datastore{first, second} {
		workers.Go(func() {
			<-start
			_, err := scylla.AdvanceProductDirtyRetentionForTest(ctx, store, shard, generation, 4, 2)
			results <- err
		})
	}
	close(start)
	workers.Wait()
	close(results)
	for err := range results {
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
	}
	done := false
	for turn := 0; turn < 4 && !done; turn++ {
		var err error
		done, err = scylla.AdvanceProductDirtyRetentionForTest(ctx, first, shard, generation, 4, 2)
		require.NoError(t, err)
	}
	require.True(t, done)
	var retired int64
	require.NoError(t, raw.Query(
		"SELECT dirty_retired_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
	).Scan(&retired))
	require.EqualValues(t, 4, retired)
	for revision := 1; revision <= 5; revision++ {
		var key string
		err := raw.Query(
			"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, fmt.Sprintf("~drift/%s/%020d", generation, revision),
		).Scan(&key)
		if revision <= 4 {
			require.ErrorIs(t, err, gocql.ErrNotFound)
		} else {
			require.NoError(t, err)
		}
	}
}
