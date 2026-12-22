// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func productTranslationBackfillEvidence(row *productRow, grant *productTranslationTargetGrant) *catalog.TranslationTargetEvidence {
	return &catalog.TranslationTargetEvidence{
		APIVersion: row.APIVersion, Kind: row.Kind, Namespace: row.Namespace, Name: row.Name,
		UID: row.UID.String(), Generation: row.Generation, ResourceVersion: row.ResourceVersion,
		Revision: row.Revision, ContentDigest: grant.Intent.SourceDigest,
	}
}

func (s *scyllaDatastore) convergeProductBackfillLegacySource(
	ctx context.Context, previous, next *productRow,
) error {
	fence, err := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, previous)
	if err != nil {
		return err
	}
	actual, err := s.readProductLegacyProjection(ctx, previous)
	if err != nil {
		return err
	}
	if productLegacyProjectionEqual(actual, next) {
		return nil
	}
	if !productLegacyProjectionEqual(actual, previous) {
		return datastore.ErrConflict
	}
	applied, err := s.session.Query(
		"UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND namespace_uid=? AND name=? AND api_version=? AND kind=? "+
			"AND translation_retired=null AND translation_source_identity=? AND product_canonical_fence=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(next.TranslationSourceIdentity, previous.Namespace, previous.CreationTimestamp, previous.UID,
			previous.ResourceVersion, previous.NamespaceUID, previous.Name, previous.APIVersion,
			previous.Kind, productBackfillPreviousIdentity(previous), fence).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	actual, err = s.readProductLegacyProjection(ctx, next)
	if err != nil {
		return err
	}
	if !productLegacyProjectionEqual(actual, next) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) backfillProductTranslationTarget(
	ctx context.Context, hint datastore.TranslationTargetSourceAuditHint,
) error {
	previous, err := s.readProductTranslationAuditSource(ctx, hint)
	if err != nil {
		return err
	}
	next := *previous
	intent, err := s.beginProductMutationIntent(ctx, "translation-backfill", previous, &next)
	if err != nil {
		return fmt.Errorf("begin Product Translation backfill: %w", err)
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return err
	}
	ctx = productIntentContext(ctx, intent)
	next.FenceGeneration = 0
	if err := s.reserveProductAuthorityFence(ctx, &next, intent.OperationID); err != nil {
		return fmt.Errorf("reserve Product backfill authority: %w", err)
	}
	previous.FenceGeneration = next.FenceGeneration
	if err := s.markProductMutationPending(ctx, previous, intent.OperationID); err != nil {
		return fmt.Errorf("mark Product backfill pending: %w", err)
	}
	if err := s.prepareTranslationTargetRetirement(ctx, "Product", previous.Namespace,
		previous.CreationTimestamp, previous.UID.String()); err != nil {
		return fmt.Errorf("reserve Product backfill UID: %w", err)
	}
	pending, err := s.beginFrozenProductTranslationBackfill(ctx, intent, payload)
	if err != nil {
		return fmt.Errorf("publish Product backfill head: %w", err)
	}
	mutation := productTranslationBackfillMutation(payload.Previous, payload.Next, payload.BackfillGrant)
	applied, err := s.executeTranslationTargetCAS(ctx, mutation, func() (bool, error) {
		if err := commitProductRegistryMutation(ctx, scyllaProductRegistryAuthorityStore{store: s}, intent, payload.Next); err != nil {
			return false, err
		}
		return s.executeProductMutationCAS(ctx, &next,
			"UPDATE products_by_namespace_uid_shard SET translation_source_identity=? "+
				"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
				"IF resource_version=? AND mutation_operation_id=? AND translation_retired=null AND translation_source_identity=?",
			[]any{payload.Next.TranslationSourceIdentity, intent.NamespaceUID, intent.ProductShard,
				intent.CreationTimestamp, intent.ProductUID, intent.ExpectedResourceVersion,
				intent.OperationID, productBackfillPreviousIdentity(payload.Previous)})
	})
	if err != nil {
		return fmt.Errorf("commit Product backfill source: %w", err)
	}
	if !applied {
		return fmt.Errorf("commit Product backfill source: %w", datastore.ErrConflict)
	}
	if err := s.mutations.injector.Inject("backfill-product-authority", failureAfter); err != nil {
		return err
	}
	if err := s.CompleteTranslationTargetWrite(ctx, pending.Target, pending.Token,
		productTranslationBackfillEvidence(payload.Next, payload.BackfillGrant)); err != nil {
		return fmt.Errorf("complete Product backfill head: %w", err)
	}
	if err := s.convergeProductBackfillLegacySource(ctx, payload.Previous, payload.Next); err != nil {
		return fmt.Errorf("converge Product backfill projection: %w", err)
	}
	if err := s.clearProductMutationPending(ctx, &next, intent.OperationID); err != nil {
		return err
	}
	if err := s.releaseProductAuthorityFence(ctx, &next); err != nil {
		return err
	}
	return s.finishProductMutationIntent(ctx, intent)
}
