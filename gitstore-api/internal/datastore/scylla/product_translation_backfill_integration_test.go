// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductBackfillRecoveryAfterRestart(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(map[bool]string{false: "aborted", true: "committed"}[committed], func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "backfill-recovery-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			activateProductRegistryForCreateRace(t, raw)
			product := newProduct(namespace.Name, "product-"+newID())
			product.NamespaceUID, product.Generation = namespace.UID, 1
			product.Spec = json.RawMessage(`{"name":"product"}`)
			require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
			mutation, err := scylla.SeedInterruptedProductBackfillForTest(ctx, writer, product)
			require.NoError(t, err)
			id := scylla.ProductRegistryMutationOperationForTest(mutation)
			if committed {
				require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation))
			} else {
				decision, err := scylla.ResolveProductRegistryMutationForTest(ctx, writer, mutation)
				require.NoError(t, err)
				require.False(t, decision)
			}
			require.NoError(t, writer.Close())
			restarted := open()
			done := false
			for range 64 {
				_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
				require.NoError(t, err)
				var phase string
				err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
					productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
				if errors.Is(err, gocql.ErrNotFound) {
					done = true
					break
				}
				require.NoError(t, err)
			}
			require.True(t, done, "the durable backfill intent must finish")
			decision, err := scylla.ResolveProductRegistryMutationForTest(ctx, restarted, mutation)
			require.NoError(t, err)
			require.Equal(t, committed, decision)
			if !committed {
				require.ErrorIs(t, scylla.CommitProductRegistryMutationForTest(ctx, restarted, mutation), datastore.ErrConflict)
			}
			target := datastore.TranslationTargetKey{
				NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
			}
			head, err := restarted.(datastore.TranslationTargetFenceStore).GetTranslationTargetFence(ctx, target)
			require.NoError(t, err)
			require.Equal(t, datastore.TranslationTargetStable, head.Phase)
			if committed {
				require.NotNil(t, head.Evidence)
				require.Equal(t, product.UID, head.Evidence.UID)
			} else {
				require.Nil(t, head.Evidence)
			}
		})
	}
}

func TestProductBackfillTakeoverFencesStaleRecovery(t *testing.T) {
	first, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "backfill-takeover-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	product.Spec = json.RawMessage(`{"name":"product"}`)
	mutation, err := scylla.SeedInterruptedProductBackfillForTest(ctx, first, product)
	require.NoError(t, err)
	require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, first, mutation))
	id, shard := scylla.ProductRegistryMutationOperationForTest(mutation), productNamespaceShardForTest(product.UID)
	snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first, shard, id)
	require.NoError(t, err)
	old, ok, err := scylla.ClaimProductMutationForTest(ctx, first, snapshot)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().UTC().Add(-time.Minute), shard, id).Exec())
	second := open()
	snapshot, err = scylla.ProductMutationClaimSnapshotForTest(ctx, second, shard, id)
	require.NoError(t, err)
	takeover, ok, err := scylla.ClaimProductMutationForTest(ctx, second, snapshot)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, scylla.RecoverProductMutationClaimForTest(ctx, second, takeover))
	require.Error(t, scylla.RecoverProductMutationClaimForTest(ctx, first, old))
	var marker string
	err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, id).Consistency(gocql.Serial).Scan(&marker)
	require.ErrorIs(t, err, gocql.ErrNotFound)
}
