// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func seedAndRecoverProductCreate(
	t *testing.T, writer, recovery datastore.Datastore, raw *gocql.Session, product *datastore.Product,
) {
	t.Helper()
	ctx := t.Context()
	operation, err := scylla.SeedInterruptedProductCreateForTest(ctx, writer, product)
	require.NoError(t, err)
	create, err := scylla.CaptureProductRegistryCreateForTest(ctx, writer, product, operation)
	require.NoError(t, err)
	_, err = scylla.CommitProductRegistryBirthForTest(ctx, writer, create)
	require.NoError(t, err)
	for range 128 {
		_, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 256)
		require.NoError(t, err)
		var phase string
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), operation).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) {
			return
		}
		require.NoError(t, err)
	}
	t.Fatal("committed Product intent did not recover")
}

func TestProductDirtyRoundReplaysAndRetiresConcurrentWrite(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "dirty-round-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	for turn := 0; turn < 16; turn++ {
		store := first
		if turn%2 != 0 {
			store = second
		}
		require.NoError(t, scylla.EnableProductDirtyForTest(ctx, store, 4))
	}
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))
	var workers sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, store := range []datastore.Datastore{first, second} {
		workers.Go(func() {
			<-start
			results <- scylla.AdvanceProductDirtyRoundForTest(ctx, store)
		})
	}
	close(start)
	workers.Wait()
	close(results)
	for err := range results {
		require.True(t, err == nil || errors.Is(err, datastore.ErrProjectionNotReady), "%v", err)
	}

	product := newProduct(namespace.Name, "dirty-round")
	product.NamespaceUID, product.ResourceVersion, product.Generation = namespace.UID, "1", 1
	require.ErrorIs(t, second.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
	seedAndRecoverProductCreate(t, second, first, raw, product)
	shard := productNamespaceShardForTest(product.UID)
	var generation gocql.UUID
	var revision, retired int64
	require.NoError(t, raw.Query(
		"SELECT coverage_generation,coverage_revision,dirty_retired_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
	).Scan(&generation, &revision, &retired))
	require.Greater(t, revision, retired)
	key := fmt.Sprintf("~drift/%s/%020d", generation, revision)
	var found string
	require.NoError(t, raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, key,
	).Scan(&found))
	require.NoError(t, second.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))

	certified := false
	for turn := 0; turn < 12 && !certified; turn++ {
		store := first
		if turn%2 != 0 {
			store = second
		}
		require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, store))
		var err error
		certified, err = scylla.ProductDirtyRoundCertifiedForTest(ctx, store)
		require.NoError(t, err)
	}
	require.True(t, certified)
	require.NoError(t, scylla.ProductDirtyCertificateForTest(ctx, second))
	retireThrough := func(shard int8, target int64) {
		t.Helper()
		for turn := 0; turn < 128; turn++ {
			require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, first))
			var retired int64
			require.NoError(t, raw.Query(
				"SELECT dirty_retired_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
			).Scan(&retired))
			if retired >= target {
				return
			}
		}
		t.Fatal("dirty retention did not reach the target")
	}
	retireThrough(shard, revision)
	require.ErrorIs(t, raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, key,
	).Scan(&found), gocql.ErrNotFound)
	require.NoError(t, raw.Query(
		"SELECT dirty_retired_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
	).Scan(&retired))
	require.Equal(t, revision, retired)

	nextProduct := newProduct(namespace.Name, "dirty-round-next")
	nextProduct.NamespaceUID, nextProduct.ResourceVersion, nextProduct.Generation = namespace.UID, "1", 1
	require.ErrorIs(t, first.CreateProduct(ctx, nextProduct), datastore.ErrProjectionNotReady)
	seedAndRecoverProductCreate(t, first, second, raw, nextProduct)
	nextShard := productNamespaceShardForTest(nextProduct.UID)
	var nextRevision int64
	require.NoError(t, raw.Query(
		"SELECT coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", nextShard,
	).Scan(&nextRevision))
	require.ErrorIs(t, scylla.ProductDirtyCertificateForTest(ctx, second), datastore.ErrProjectionNotReady)
	require.NoError(t, second.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))
	require.ErrorIs(t, scylla.ProductDirtyCertificateForTest(ctx, second), datastore.ErrProjectionNotReady)
	require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, second))
	certified = false
	for turn := 0; turn < 8 && !certified; turn++ {
		require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, first))
		var err error
		certified, err = scylla.ProductDirtyRoundCertifiedForTest(ctx, first)
		require.NoError(t, err)
	}
	require.True(t, certified)
	require.NoError(t, scylla.ProductDirtyCertificateForTest(ctx, second))
	retireThrough(nextShard, nextRevision)

	require.NoError(t, raw.Query(
		"SELECT coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
	).Scan(&revision))
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET coverage_revision=? WHERE queue_shard=? AND operation_id=''", revision+1, shard,
	).Exec())
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))
	require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, first))
	require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, second))
	require.ErrorIs(t, scylla.ProductDirtyCertificateForTest(ctx, first), datastore.ErrProjectionNotReady)
	certified = false
	for turn := 0; turn < 8 && !certified; turn++ {
		require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, first))
		var err error
		certified, err = scylla.ProductDirtyRoundCertifiedForTest(ctx, first)
		require.NoError(t, err)
	}
	require.True(t, certified)
	require.NoError(t, scylla.ProductDirtyCertificateForTest(ctx, second))

	require.NoError(t, scylla.ExpireProductDirtyRoundForTest(ctx, first))
	require.NoError(t, scylla.ProductDirtyCertificateForTest(ctx, second))
	require.NoError(t, raw.Query(
		"DELETE FROM product_uid_claims_by_uid WHERE uid=?", mustProductUUID(t, product.UID),
	).Exec())
	require.NoError(t, scylla.AdvanceProductDirtyRoundForTest(ctx, second))
	var driftErr error
	for turn := 0; turn < 16 && driftErr == nil; turn++ {
		driftErr = scylla.AdvanceProductDirtyRoundForTest(ctx, first)
	}
	require.ErrorIs(t, driftErr, datastore.ErrRepairRequired)
	require.ErrorIs(t, scylla.ProductDirtyCertificateForTest(ctx, second), datastore.ErrProjectionNotReady)
}
