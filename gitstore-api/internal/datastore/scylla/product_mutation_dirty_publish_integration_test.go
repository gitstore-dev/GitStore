// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductIntentPublicationDoesNotAppendRetiredDirtyJournal(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespaceA, namespaceB := gocql.TimeUUID(), gocql.TimeUUID()
	product := gocql.TimeUUID()
	shard := productNamespaceShardForTest(product.String())
	pending := newID()

	applied, err := scylla.InsertProductDirtyIntentForTest(ctx, first, namespaceA, product, pending)
	require.NoError(t, err)
	require.True(t, applied)
	enabled, err := scylla.EnableProductDirtyWriterForTest(ctx, first, shard)
	require.NoError(t, err)
	require.True(t, enabled)

	var generation gocql.UUID
	require.NoError(t, raw.Query("SELECT coverage_generation FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard).Scan(&generation))
	historicalKey := fmt.Sprintf("~drift/%s/%020d", generation, 1)
	require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,intent_payload) VALUES (?,?,?)", shard, historicalKey, "retained").Exec())
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET coverage_revision=9997,dirty_retired_revision=0 WHERE queue_shard=? AND operation_id=''", shard).Exec())

	for range 4 {
		operation := newID()
		applied, err = scylla.InsertProductDirtyIntentForTest(ctx, second, namespaceB, product, operation)
		require.NoError(t, err)
		require.True(t, applied)
		var marker string
		require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard,
			"~namespace-mutation/"+namespaceB.String()+"/"+operation).Scan(&marker))
		require.NoError(t, scylla.RemoveProductDirtyIntentForTest(ctx, second, shard, operation))
	}

	var revision int64
	require.NoError(t, raw.Query("SELECT coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard).Scan(&revision))
	require.Equal(t, int64(10001), revision)
	var operation, payload string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, pending).Scan(&operation))
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard,
		"~namespace-mutation/"+namespaceA.String()+"/"+pending).Scan(&operation))
	for _, store := range []datastore.Datastore{first, second} {
		worker := store.(interface {
			AdvanceProductMutationDirtyRecovery(context.Context, int, int) error
		})
		require.ErrorIs(t, worker.AdvanceProductMutationDirtyRecovery(ctx, 4, 16), datastore.ErrProjectionNotReady)
	}
	require.NoError(t, raw.Query("SELECT intent_payload FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, historicalKey).Scan(&payload))
	require.Equal(t, "retained", payload)
	require.ErrorIs(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ? AND operation_id < '~drift0' LIMIT 1", shard, historicalKey).Scan(&operation), gocql.ErrNotFound)
}
