// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

var _ datastore.ProductVariantLifecycleStore = (*scyllaDatastore)(nil)

// ProductVariant lifecycle writes use the authoritative-row resource-version
// compare-and-swap and the per-key claims of the ordinary write path. They do
// not use a cross-partition Product relation head: a variant that races onto a
// terminating or removed Product converges through controller reconciliation.

func (s *scyllaDatastore) variantForLifecycle(ctx context.Context, uid string) (*datastore.ProductVariant, error) {
	variant, err := s.GetProductVariant(ctx, uid)
	if err != nil {
		return nil, err
	}
	if len(variant.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	return variant, nil
}

// MarkProductVariantTerminating makes termination visible with a CAS on the
// authoritative row. Repeating it on a terminating variant is a no-op.
func (s *scyllaDatastore) MarkProductVariantTerminating(ctx context.Context, uid, expectedResourceVersion, finalizer string, at time.Time) (*datastore.ProductVariant, error) {
	if finalizer != "" && finalizer != datastore.ProductVariantForegroundDeletionFinalizer {
		return nil, datastore.ErrInvalidArgument
	}
	variant, err := s.variantForLifecycle(ctx, uid)
	if err != nil {
		return nil, err
	}
	identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID}
	changed, err := datastore.ApplyProductVariantTermination(variant, identity, expectedResourceVersion, at)
	if err != nil {
		return nil, err
	}
	if !changed {
		return variant, nil
	}
	variant.WriteFence = uuid.NewString()
	if err := s.writeProductVariantLifecycle(ctx, variant, expectedResourceVersion); err != nil {
		return nil, err
	}
	return variant, nil
}

// UpdateProductVariantStatus merges controller-owned status under an exact
// UID and resource-version CAS. Parent observations are not yet supported on
// this backend and fail closed rather than being accepted unqualified.
func (s *scyllaDatastore) UpdateProductVariantStatus(ctx context.Context, namespace, name, exactUID string, patch datastore.ProductVariantStatusPatch) (*datastore.ProductVariant, error) {
	if patch.Parent != nil {
		return nil, datastore.ErrProjectionNotReady
	}
	variant, err := s.variantForLifecycle(ctx, exactUID)
	if err != nil {
		return nil, err
	}
	identity := datastore.ProductVariantIdentity{Namespace: namespace, Name: name, UID: exactUID}
	changed, err := datastore.ApplyProductVariantStatusPatch(variant, identity, patch)
	if err != nil {
		return nil, err
	}
	if patch.Pricing == nil || patch.ObservedGeneration != nil || patch.LastAppliedRevision != nil || patch.Conditions != nil || len(patch.Resolved) != 0 {
		if err := datastore.RequireUnresolvedProductVariantStatus(variant); err != nil {
			return nil, err
		}
	}
	if !changed {
		return variant, nil
	}
	if err := datastore.ValidateCatalogUpdateVersion(patch.ResourceVersion, patch.ResourceVersion, variant.ResourceVersion); err != nil {
		return nil, err
	}
	if err := s.writeProductVariantLifecycle(ctx, variant, patch.ResourceVersion); err != nil {
		return nil, err
	}
	return variant, nil
}

// CompleteProductVariantDeletion removes an exact terminating incarnation after
// a fresh blocking-dependent check. Name, UID, SKU, parent-name and owner
// reference projections are released by the guarded conditional delete.
func (s *scyllaDatastore) CompleteProductVariantDeletion(ctx context.Context, uid, expectedResourceVersion string) error {
	variant, err := s.variantForLifecycle(ctx, uid)
	if err != nil {
		return err
	}
	if variant.ResourceVersion != expectedResourceVersion || variant.DeletionTimestamp == nil {
		return datastore.ErrConflict
	}
	for _, finalizer := range variant.Finalizers {
		if finalizer != datastore.ProductVariantForegroundDeletionFinalizer {
			return datastore.ErrConflict
		}
	}
	blocked, err := s.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{Namespace: variant.Namespace, RepositoryID: variant.RepositoryID}, variant.UID)
	if err != nil {
		return err
	}
	if blocked {
		return datastore.ErrConflict
	}
	return s.DeleteProductVariantWithResourceVersion(ctx, uid, expectedResourceVersion)
}

// writeProductVariantLifecycle replaces only authoritative row content. Lifecycle
// and status writes never change name, UID, SKU, parent-name or owner references,
// so no projection moves.
func (s *scyllaDatastore) writeProductVariantLifecycle(ctx context.Context, variant *datastore.ProductVariant, expectedResourceVersion string) error {
	return s.legacyProductVariantWrite(ctx, func(ctx context.Context) error {
		return s.catalogMutation(ctx, "ProductVariant", variant.Namespace, variant.RepositoryID, variant.UID, false, func() error {
			row := toProductVariantRow(variant)
			row.CreationTimestamp = variant.CreationTimestamp
			err := s.mutations.executeUpdate(ctx, row.ResourceVersion, mutationAction{
				Step: catalogueStep("update", "ProductVariant", variant.UID, "product_variants_by_namespace", variant.UID, "update-authoritative"),
				Apply: func(ctx context.Context) error {
					return s.updateProductVariantAuthoritative(ctx, row, expectedResourceVersion)
				},
			})
			if err != nil {
				return fmt.Errorf("scylla: update product_variant lifecycle: %w", err)
			}
			return nil
		})
	})
}
