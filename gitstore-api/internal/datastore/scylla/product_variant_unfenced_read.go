// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

// readProductVariantParentUnfenced verifies a bound variant against a plain read
// of its current Product and the combination claim, with no relation head. A
// guarded variant (one that has a head) is left to the head-based read: handled
// is false in that case.
func (s *scyllaDatastore) readProductVariantParentUnfenced(ctx context.Context, request datastore.ProductVariantParentReadRequest) (result datastore.ProductVariantParentReadResult, handled bool, err error) {
	if request.Identity.UID == "" || request.Identity.Namespace == "" || request.Identity.Name == "" ||
		request.ResourceVersion == "" || request.ParentUID == "" || request.ParentName == "" ||
		uuid.Validate(request.Identity.UID) != nil || uuid.Validate(request.ParentUID) != nil {
		return result, false, datastore.ErrInvalidArgument
	}
	variant, err := s.GetProductVariant(ctx, request.Identity.UID)
	if err != nil {
		return result, false, err
	}
	if variant.Namespace != request.Identity.Namespace || variant.Name != request.Identity.Name ||
		variant.ResourceVersion != request.ResourceVersion || variant.Generation != request.Generation ||
		sha256.Sum256(variant.Spec) != request.SpecDigest || sha256.Sum256(variant.Status) != request.StatusDigest ||
		variant.DeletionTimestamp != nil {
		return result, false, datastore.ErrConflict
	}
	if variant.Kind != "ProductVariant" || variant.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return result, false, datastore.ErrRepairRequired
	}
	state, err := s.readProductVariantFenceState(ctx, variant)
	if err != nil {
		return result, false, err
	}
	if state.Intent != nil {
		return result, false, datastore.ErrConflict
	}
	if err := s.loadProductVariantSourceIdentity(ctx, variant); err != nil {
		return result, false, err
	}
	bound, err := datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
	if err != nil {
		return result, false, err
	}
	if bound != request.ParentUID || variant.ProductRefName != request.ParentName {
		return result, false, datastore.ErrConflict
	}
	namespaceUID := variant.TranslationTargetSource.NamespaceUID
	if _, _, headErr := s.readProductVariantRelationHeadRecord(ctx, datastore.ProductVariantRelationKey{
		NamespaceUID: namespaceUID, ProductUID: request.ParentUID,
	}); headErr == nil {
		return result, false, nil
	} else if !errors.Is(headErr, datastore.ErrNotFound) {
		return result, false, headErr
	}

	current, err := s.GetNamespaceByName(ctx, variant.Namespace)
	if err != nil {
		return result, true, err
	}
	if current.UID != namespaceUID {
		return result, true, datastore.ErrConflict
	}
	parent, err := s.GetProduct(ctx, request.ParentUID)
	if err != nil {
		return result, true, err
	}
	if parent.Namespace != variant.Namespace || parent.Name != request.ParentName {
		return result, true, datastore.ErrConflict
	}
	if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return result, true, datastore.ErrRepairRequired
	}
	parent.TranslationTargetSource.NamespaceUID = namespaceUID
	if parent.DeletionTimestamp != nil {
		return datastore.ProductVariantParentReadResult{Terminating: true}, true, ctx.Err()
	}
	var status catalog.ProductVariantStatus
	if json.Unmarshal(variant.Status, &status) != nil || status.ParentEvidence == nil {
		return result, true, datastore.ErrProjectionNotReady
	}
	assignment, claim, err := s.unfencedCombinationFacts(ctx, variant, parent)
	if err != nil {
		return result, true, err
	}
	patch, _, err := datastore.QualifyProductVariantParentStatusUnfenced(variant, datastore.ProductVariantStatusPatch{
		ResourceVersion: variant.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: request.ParentName, UID: request.ParentUID, ResourceVersion: status.ParentEvidence.ParentResourceVersion,
		},
	}, parent, &assignment, claim)
	if err != nil {
		return result, true, err
	}
	return datastore.ProductVariantParentReadResult{Current: datastore.ProductVariantParentStatusEvidenceMatches(variant, patch)}, true, ctx.Err()
}

// unfencedCombinationFacts reads, without writing, the canonical combination the
// variant's selections resolve to under the parent's options and the claim
// currently holding it.
func (s *scyllaDatastore) unfencedCombinationFacts(ctx context.Context, variant *datastore.ProductVariant, parent *datastore.Product) (string, *datastore.ProductVariantCombinationClaimEvidence, error) {
	options, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	if err != nil {
		return "", nil, datastore.ErrProjectionNotReady
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(variant.Spec)
	if err != nil {
		return "", nil, datastore.ErrProjectionNotReady
	}
	combination, _, offeredErr := catalog.ResolveProductVariantOptionKeys(options, pairs)
	namespaceUID := variant.TranslationTargetSource.NamespaceUID
	if offeredErr != nil || combination == nil || namespaceUID == "" || parent.DeletionTimestamp != nil ||
		parent.TranslationTargetSource.NamespaceUID != namespaceUID {
		return "", nil, nil
	}
	claim, err := s.readProductVariantCombination(ctx, namespaceUID, parent.UID, combination.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return combination.Hash, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	return combination.Hash, &datastore.ProductVariantCombinationClaimEvidence{
		NamespaceUID: namespaceUID, ProductUID: parent.UID, Hash: combination.Hash, CanonicalBytes: claim.CanonicalBytes,
		VariantUID: claim.Owner.VariantUID, CreationTimestamp: claim.Owner.CreationTimestamp,
		OperationID: claim.Owner.OperationID, WriteFence: claim.Owner.WriteFence,
	}, nil
}
