// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func BackfillProductTranslationTargetForTest(
	ctx context.Context, store datastore.Datastore, hint datastore.TranslationTargetSourceAuditHint,
) error {
	return store.(*scyllaDatastore).backfillProductTranslationTarget(ctx, hint)
}

func SeedInterruptedProductBackfillForTest(
	ctx context.Context, store datastore.Datastore, product *datastore.Product,
) (ProductRegistryMutationForTest, error) {
	s := store.(*scyllaDatastore)
	id, err := SeedInterruptedProductDeleteForTest(ctx, store, product, true)
	if err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	rows, err := s.readProductMutationIntentPage(ctx, productNamespaceShard(product.UID), id, 1, true)
	if err != nil || len(rows) != 1 {
		return ProductRegistryMutationForTest{}, errors.Join(datastore.ErrRepairRequired, err)
	}
	intent := rows[0]
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Previous == nil || payload.AuthorityGrant == nil {
		return ProductRegistryMutationForTest{}, datastore.ErrRepairRequired
	}
	payload.Previous.NamespaceState, payload.Previous.FenceGeneration = "ACTIVE", *payload.AuthorityGrant
	next, grant, err := planProductTranslationBackfill(ctx, payload.Previous, id, nil)
	if err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	payload.Next, payload.BackfillGrant = next, grant
	raw, err := json.Marshal(payload)
	if err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	markerKey, err := productNamespaceMutationMarkerKey(intent.NamespaceUID, intent.OperationID)
	if err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.SetConsistency(gocql.Quorum)
	batch.SerialConsistency(gocql.Serial)
	batch.Query("UPDATE "+productMutationIntentTable+
		" SET operation='translation-backfill',target_resource_version=?,intent_payload=? "+
		"WHERE queue_shard=? AND operation_id=? "+
		"IF namespace_uid=? AND product_shard=? AND product_uid=? AND creation_timestamp=? "+
		"AND operation='delete' AND phase='PREPARED' AND lease_epoch=0 "+
		"AND expected_resource_version=? AND target_resource_version='' "+
		"AND name_claim_generation=? AND uid_claim_generation=? AND intent_payload=?",
		next.ResourceVersion, string(raw), intent.QueueShard, id, intent.NamespaceUID, intent.ProductShard,
		intent.ProductUID, intent.CreationTimestamp, intent.ExpectedResourceVersion, intent.NameClaimGeneration,
		intent.UIDClaimGeneration, intent.Payload)
	batch.Query("UPDATE "+productMutationIntentTable+
		" SET target_resource_version=? WHERE queue_shard=? AND operation_id=? "+
		"IF namespace_uid=? AND product_shard=? AND product_uid=? AND creation_timestamp=? "+
		"AND operation='namespace-mutation-marker' AND phase=? AND expected_resource_version=? "+
		"AND target_resource_version=? AND name_claim_generation=? AND uid_claim_generation=?",
		next.ResourceVersion, intent.QueueShard, markerKey, intent.NamespaceUID, intent.ProductShard,
		intent.ProductUID, intent.CreationTimestamp, productNamespaceMutationMarkerPhase,
		intent.ExpectedResourceVersion, intent.TargetResourceVersion, intent.NameClaimGeneration,
		intent.UIDClaimGeneration)
	applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
	if iter != nil {
		err = errors.Join(err, iter.Close())
	}
	if err != nil || !applied {
		return ProductRegistryMutationForTest{}, errors.Join(datastore.ErrConflict, err)
	}
	intent.Operation, intent.TargetResourceVersion, intent.Payload = "translation-backfill", next.ResourceVersion, string(raw)
	birth, err := gocql.RandomUUID()
	if err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	if err := createProductRegistryAuthority(ctx, scyllaProductRegistryRecoveryStore{s},
		productRegistryImportedAuthority{productRow: *payload.Previous}, birth.String()); err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	mutation := ProductRegistryMutationForTest{intent: intent, row: next}
	if err := InstallLiveProductCanonicalFenceForTest(ctx, store, mutation); err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	if err := s.prepareTranslationTargetRetirement(ctx, "Product", product.Namespace, product.CreationTimestamp, product.UID); err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	if _, err := s.beginFrozenProductTranslationBackfill(productIntentContext(ctx, intent), intent, payload); err != nil {
		return ProductRegistryMutationForTest{}, err
	}
	return mutation, nil
}
