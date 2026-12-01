// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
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
	state, err := s.readProductVariantFenceState(ctx, variant)
	if err != nil {
		return nil, err
	}
	if state.Intent != nil {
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
// UID and resource-version CAS. A parent observation is qualified against a
// current Product read and the per-key combination claim reserved here.
func (s *scyllaDatastore) UpdateProductVariantStatus(ctx context.Context, namespace, name, exactUID string, patch datastore.ProductVariantStatusPatch) (*datastore.ProductVariant, error) {
	variant, err := s.variantForLifecycle(ctx, exactUID)
	if err != nil {
		return nil, err
	}
	var supersededHash string
	var previousOwners json.RawMessage
	if patch.Parent != nil {
		var owners json.RawMessage
		patch, supersededHash, owners, err = s.qualifyProductVariantParentResolution(ctx, variant, namespace, name, exactUID, patch)
		if err != nil {
			return nil, err
		}
		previousOwners = variant.OwnerReferences
		variant.OwnerReferences = owners
	}
	identity := datastore.ProductVariantIdentity{Namespace: namespace, Name: name, UID: exactUID}
	changed, err := datastore.ApplyProductVariantStatusPatch(variant, identity, patch)
	if err != nil {
		return nil, err
	}
	if patch.Parent == nil && (patch.Pricing == nil || patch.ObservedGeneration != nil || patch.LastAppliedRevision != nil || patch.Conditions != nil || len(patch.Resolved) != 0) {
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
	if supersededHash != "" {
		// Release before publishing: a crash leaves a resolved summary without a
		// claim, which the next resolution re-reserves or reports as a conflict.
		if err := s.releaseUnfencedProductVariantCombination(ctx, variant, supersededHash); err != nil {
			return nil, err
		}
	}
	if err := s.writeProductVariantLifecycle(ctx, variant, patch.ResourceVersion); err != nil {
		return nil, err
	}
	if !bytes.Equal(previousOwners, variant.OwnerReferences) {
		// The first positive observation binds the blocking Product owner; publish
		// it to the dependents projection that guards Product deletion.
		if err := s.syncOwnerReferenceDependents(ctx, variant.Namespace, variant.RepositoryID, "ProductVariant", variant.UID, variant.Name,
			variant.ResourceVersion, previousOwners, variant.OwnerReferences); err != nil {
			return nil, err
		}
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
	if hash := resolvedSelectionHash(variant); hash != "" {
		if err := s.releaseUnfencedProductVariantCombination(ctx, variant, hash); err != nil {
			return err
		}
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

// unfencedClaimFence marks claims reserved by parent resolution. They carry no
// operation token: ownership is the exact variant UID and creation time, and the
// claim is released at final removal or when the selection changes.
const unfencedClaimFence = "parent-resolution"

func unfencedProductVariantClaimOwner(variant *datastore.ProductVariant) productVariantClaimOwner {
	return productVariantClaimOwner{
		VariantUID: variant.UID, CreationTimestamp: variant.CreationTimestamp,
		OperationID: "parent-resolution/" + variant.UID, WriteFence: unfencedClaimFence,
	}
}

func resolvedSelectionHash(variant *datastore.ProductVariant) string {
	var status catalog.ProductVariantStatus
	if json.Unmarshal(variant.Status, &status) != nil || status.Resolved == nil {
		return ""
	}
	return status.Resolved.SelectedOptionsHash
}

func (s *scyllaDatastore) releaseUnfencedProductVariantCombination(ctx context.Context, variant *datastore.ProductVariant, hash string) error {
	bound, err := datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
	if err != nil {
		return err
	}
	if err := s.loadProductVariantSourceIdentity(ctx, variant); err != nil {
		return err
	}
	namespaceUID := variant.TranslationTargetSource.NamespaceUID
	if bound == "" || namespaceUID == "" {
		return datastore.ErrRepairRequired
	}
	// A false result means the claim belongs to another incarnation or a
	// protocol operation; leaving it untouched is the safe outcome.
	_, err = s.compareProductVariantCombinationRelease(ctx, namespaceUID, bound, hash, unfencedProductVariantClaimOwner(variant))
	return err
}

// qualifyProductVariantParentResolution reads the current Product, reserves the
// canonical combination claim when the selection is complete and offered, and
// returns the patch carrying the qualification. The second result is the hash of
// a previously resolved selection that this resolution supersedes.
func (s *scyllaDatastore) qualifyProductVariantParentResolution(ctx context.Context, variant *datastore.ProductVariant, namespace, name, uid string, patch datastore.ProductVariantStatusPatch) (datastore.ProductVariantStatusPatch, string, json.RawMessage, error) {
	if variant.Namespace != namespace || variant.Name != name || variant.UID != uid {
		return patch, "", nil, datastore.ErrConflict
	}
	// Public reads omit the private Translation source identity; take the
	// namespace incarnation from the authoritative source row and require it to
	// still be the live Namespace before trusting a same-namespace Product read.
	if err := s.loadProductVariantSourceIdentity(ctx, variant); err != nil {
		return patch, "", nil, err
	}
	current, err := s.GetNamespaceByName(ctx, variant.Namespace)
	if err != nil {
		return patch, "", nil, err
	}
	if current.UID != variant.TranslationTargetSource.NamespaceUID {
		return patch, "", nil, datastore.ErrConflict
	}
	parent, err := s.GetProductByName(ctx, variant.Namespace, variant.ProductRefName)
	if err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			return patch, "", nil, datastore.ErrConflict
		}
		return patch, "", nil, err
	}
	parent.TranslationTargetSource.NamespaceUID = current.UID
	options, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	if err != nil {
		return patch, "", nil, datastore.ErrProjectionNotReady
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(variant.Spec)
	if err != nil {
		return patch, "", nil, datastore.ErrProjectionNotReady
	}
	combination, _, offeredErr := catalog.ResolveProductVariantOptionKeys(options, pairs)
	assignment := ""
	var evidence *datastore.ProductVariantCombinationClaimEvidence
	namespaceUID := variant.TranslationTargetSource.NamespaceUID
	if offeredErr == nil && combination != nil && namespaceUID != "" && parent.DeletionTimestamp == nil &&
		parent.TranslationTargetSource.NamespaceUID == namespaceUID {
		assignment = combination.Hash
		owner := unfencedProductVariantClaimOwner(variant)
		reserveErr := s.reserveProductVariantCombination(ctx, namespaceUID, parent.UID, combination, owner)
		if reserveErr != nil && !errors.Is(reserveErr, datastore.ErrConflict) {
			return patch, "", nil, reserveErr
		}
		claim, err := s.readProductVariantCombination(ctx, namespaceUID, parent.UID, combination.Hash)
		if err != nil {
			return patch, "", nil, err
		}
		evidence = &datastore.ProductVariantCombinationClaimEvidence{
			NamespaceUID: namespaceUID, ProductUID: parent.UID, Hash: combination.Hash, CanonicalBytes: claim.CanonicalBytes,
			VariantUID: claim.Owner.VariantUID, CreationTimestamp: claim.Owner.CreationTimestamp,
			OperationID: claim.Owner.OperationID, WriteFence: claim.Owner.WriteFence,
		}
	}
	qualified, owners, err := datastore.QualifyProductVariantParentStatusUnfenced(variant, patch, parent, &assignment, evidence)
	if err != nil {
		return patch, "", nil, err
	}
	superseded := resolvedSelectionHash(variant)
	if superseded == assignment {
		superseded = ""
	}
	return qualified, superseded, owners, nil
}

// loadProductVariantSourceIdentity fills the private Translation source identity
// that public reads omit, from the authoritative row.
func (s *scyllaDatastore) loadProductVariantSourceIdentity(ctx context.Context, variant *datastore.ProductVariant) error {
	var rawIdentity string
	if err := s.session.Session.Query(
		"SELECT translation_source_identity FROM "+authoritativeTable("ProductVariant")+" WHERE namespace=? AND creation_timestamp=? AND uid=?",
		variant.Namespace, variant.CreationTimestamp, mustParseUUID(variant.UID),
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&rawIdentity); err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return datastore.ErrConflict
		}
		return err
	}
	if len(rawIdentity) > 512 || json.Unmarshal([]byte(rawIdentity), &variant.TranslationTargetSource) != nil {
		return datastore.ErrRepairRequired
	}
	return nil
}
