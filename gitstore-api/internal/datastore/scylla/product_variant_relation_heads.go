// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

// ensureProductVariantRelationHead returns the Product relation head, creating it
// for a live Product on first bind. Callers hold an owned Namespace operation,
// which excludes fenced Product writes and every other variant bind, so the new
// head's zero blocking count and Product version are complete: it is born with
// serving coverage.
func (s *scyllaDatastore) ensureProductVariantRelationHead(ctx context.Context, key datastore.ProductVariantRelationKey) (*datastore.ProductVariantRelationHead, error) {
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if !errors.Is(err, datastore.ErrNotFound) {
		return head, err
	}
	product, err := s.GetProduct(ctx, key.ProductUID)
	if err != nil {
		return nil, err
	}
	namespace, err := s.GetNamespaceByName(ctx, product.Namespace)
	if err != nil {
		return nil, err
	}
	// Freezing the relation re-qualifies the full parent image against this head.
	if namespace.UID != key.NamespaceUID || product.DeletionTimestamp != nil {
		return nil, datastore.ErrConflict
	}
	initial := &datastore.ProductVariantRelationHead{
		Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: product.ResourceVersion,
		CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing,
	}
	if err := s.compareProductVariantRelationHead(ctx, nil, initial); err != nil && !errors.Is(err, datastore.ErrConflict) {
		return nil, err
	}
	head, _, err = s.readProductVariantRelationHead(ctx, key)
	return head, err
}

// updateProductWithRelationHead publishes an authored Product update or the
// termination transition through the head's parent-mutation phase, so variant
// operations observe every Product version they qualify against.
func (s *scyllaDatastore) updateProductWithRelationHead(ctx context.Context, existing, p *datastore.Product, expectedResourceVersion string) error {
	if err := datastore.ValidateCatalogUpdateVersion(existing.ResourceVersion, expectedResourceVersion, p.ResourceVersion); err != nil {
		return err
	}
	if p.RepositoryID != existing.RepositoryID || !bytes.Equal(p.OwnerReferences, existing.OwnerReferences) {
		return datastore.ErrConflict
	}
	phase := productVariantRelationParentUpdate
	candidate := *p
	if existing.DeletionTimestamp == nil && p.DeletionTimestamp != nil {
		// Termination publishes only lifecycle fields; anything else is a separate update.
		phase = productVariantRelationParentLifecycle
		candidate = *existing
		candidate.ResourceVersion, candidate.DeletionTimestamp = p.ResourceVersion, p.DeletionTimestamp
		candidate.Finalizers, candidate.UpdateTimestamp, candidate.UpdateActor = p.Finalizers, p.UpdateTimestamp, p.UpdateActor
		lifecycle := *p
		lifecycle.CreationTimestamp, lifecycle.CreationActor = existing.CreationTimestamp, existing.CreationActor
		lifecycle.Status, lifecycle.TranslationTargetSource = existing.Status, existing.TranslationTargetSource
		authored, err := productVariantParentStatusDigest(&lifecycle)
		if err != nil {
			return err
		}
		expected, err := productVariantParentStatusDigest(&candidate)
		if err != nil {
			return err
		}
		if authored != expected {
			return datastore.ErrConflict
		}
	} else if !slices.Equal(p.Finalizers, existing.Finalizers) || !sameProductDeletion(p.DeletionTimestamp, existing.DeletionTimestamp) {
		return datastore.ErrConflict
	}
	// Update publishes authored content only; system-owned fields keep their stored image.
	candidate.Namespace, candidate.Name, candidate.UID = existing.Namespace, existing.Name, existing.UID
	candidate.CreationTimestamp, candidate.CreationActor = existing.CreationTimestamp, existing.CreationActor
	candidate.Status, candidate.TranslationTargetSource = existing.Status, existing.TranslationTargetSource
	head, pending, err := s.prepareProvenProductVariantParentMutation(ctx, existing, &candidate, phase)
	if err != nil {
		return err
	}
	applied, err := s.compareProductVariantParentMutation(ctx, head, &candidate, phase)
	row := toProductRow(&candidate)
	row.CreationTimestamp = existing.CreationTimestamp
	if err := s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, err); err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	if err := s.writeProductListing(ctx, row); err != nil {
		return err
	}
	*p = candidate
	return nil
}

func sameProductDeletion(first, second *time.Time) bool {
	return (first == nil) == (second == nil) && (first == nil || first.Equal(*second))
}

// retireProductVariantRelationHead closes an idle, unblocked head before a
// fenced Product removal. Once REMOVED, no variant can bind and no parent status
// can start, so the following conditional delete is the only remaining writer.
func (s *scyllaDatastore) retireProductVariantRelationHead(ctx context.Context, head *datastore.ProductVariantRelationHead, product *datastore.Product) error {
	if head.Phase == datastore.ProductVariantRelationRemoved {
		return nil
	}
	if head.CoveragePhase != datastore.ProductVariantRelationServing || head.CoverageEpoch == "" {
		return datastore.ErrProjectionNotReady // the blocking count is not proven complete
	}
	if datastore.ProductVariantRelationBlocksDeletion(head) {
		return datastore.ErrConflict
	}
	if head.ResourceVersion != product.ResourceVersion {
		return datastore.ErrProjectionNotReady
	}
	next := *head
	next.Epoch++
	next.Phase = datastore.ProductVariantRelationRemoved
	return s.compareProductVariantRelationHead(ctx, head, &next)
}
