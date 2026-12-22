// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

var _ datastore.ProductVariantLifecycleStore = (*scyllaDatastore)(nil)

func (s *scyllaDatastore) variantForLifecycle(ctx context.Context, uid string) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.GetProductVariant(ctx, uid)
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
	if len(variant.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	current := *variant
	identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID}
	changed, err := datastore.ApplyProductVariantTermination(variant, identity, expectedResourceVersion, at)
	if err != nil {
		return nil, err
	}
	if !changed {
		return variant, nil
	}
	if err := s.runProductVariantSourceMutation(ctx, &current, variant, datastore.ProductVariantMutationTerminate); err != nil {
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
	if len(variant.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	if variant.Namespace != namespace || variant.Name != name {
		return nil, datastore.ErrConflict
	}
	if patch.Parent != nil {
		return s.updateProductVariantParentStatus(ctx, variant, patch)
	}
	current := *variant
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
	if err := s.runProductVariantSourceMutation(ctx, &current, variant, datastore.ProductVariantMutationStatus); err != nil {
		return nil, err
	}
	return variant, nil
}

// errProductVariantStatusUnchanged abandons an owned parent observation that
// would publish nothing new; the unstarted operation is aborted by recovery.
var errProductVariantStatusUnchanged = errors.New("scylla: ProductVariant parent status unchanged")

// updateProductVariantParentStatus publishes a parent observation. An unbound
// variant is first attached by its own owned operation (Product owner, +1
// blocking relation and, when its selections resolve, the combination claim);
// the qualified status is then published by an owned STATUS operation, which
// the protocol requires because attachment never publishes resolved status.
func (s *scyllaDatastore) updateProductVariantParentStatus(ctx context.Context, variant *datastore.ProductVariant, patch datastore.ProductVariantStatusPatch) (*datastore.ProductVariant, error) {
	if variant.ResourceVersion != patch.ResourceVersion {
		return nil, datastore.ErrConflict
	}
	if err := s.loadProductVariantSourceIdentity(ctx, variant); err != nil {
		return nil, err
	}
	domain, err := s.GetNamespaceByName(ctx, variant.Namespace)
	if err != nil {
		return nil, err
	}
	if domain.UID != variant.TranslationTargetSource.NamespaceUID {
		return nil, datastore.ErrConflict
	}
	bound, err := datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if bound == "" {
		parent, err := s.GetProductByName(ctx, variant.Namespace, variant.ProductRefName)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrConflict
		}
		if err != nil {
			return nil, err
		}
		if patch.Parent.UID != parent.UID || patch.Parent.ResourceVersion != parent.ResourceVersion {
			return nil, datastore.ErrConflict
		}
		parent.TranslationTargetSource.NamespaceUID = domain.UID
		owners, err := datastore.BindProductVariantParentOwner(variant, parent)
		if err != nil {
			return nil, err
		}
		current, attached := *variant, *variant
		attached.OwnerReferences = owners
		// Refuse an observation the attachment could not honour before any
		// owned write, so a refused observation leaves the variant untouched.
		if _, err := s.preflightProductVariantParentStatus(ctx, &attached, patch, parent.UID, true); err != nil {
			return nil, err
		}
		datastore.AdvanceProductVariantSystemVersion(&attached)
		if err := s.runProductVariantOwnedMutation(ctx, &current, &attached, datastore.ProductVariantMutationAttach, productVariantOwnedMutationOptions{}); err != nil {
			return nil, err
		}
		variant = &attached
		patch.ResourceVersion = attached.ResourceVersion
	} else {
		row, err := s.readProductVariantSource(ctx, variant.Namespace, variant.CreationTimestamp, variant.UID)
		if err != nil {
			return nil, err
		}
		if row.CombinationHash != nil && *row.CombinationHash == "" {
			// A bound variant without a claim (it was held elsewhere when it
			// attached) acquires a now-free claim before its status publishes.
			acquire, err := s.preflightProductVariantParentStatus(ctx, variant, patch, bound, false)
			if err != nil {
				return nil, err
			}
			if acquire {
				current, acquired := *variant, *variant
				datastore.AdvanceProductVariantSystemVersion(&acquired)
				if err := s.runProductVariantOwnedMutation(ctx, &current, &acquired, datastore.ProductVariantMutationUpdate,
					productVariantOwnedMutationOptions{acquireCombination: true}); err != nil {
					return nil, err
				}
				variant = &acquired
				patch.ResourceVersion = acquired.ResourceVersion
			}
		}
	}
	current, candidate := *variant, *variant
	identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID}
	finalize := func(ctx context.Context, owner *datastore.ProductVariantNamespaceOperation, candidate *datastore.ProductVariant) error {
		head := owner.RelationPermission
		fresh, err := s.readProductVariantRelationParentImage(ctx, current.Namespace, current.ProductRefName, head.Key, head.ResourceVersion, false, true)
		if err != nil {
			return err
		}
		fresh.TranslationTargetSource.NamespaceUID = head.Key.NamespaceUID
		claim, err := s.productVariantCombinationEvidence(ctx, &current, head.Key)
		if err != nil {
			return err
		}
		assignment := ""
		if claim != nil {
			assignment = claim.Hash
		}
		// Qualify against the head this operation settles to: reserve and close
		// each advance one epoch; STATUS leaves the blocking count unchanged.
		settled := *head
		settled.Epoch += 2
		qualified, err := datastore.QualifyProductVariantParentStatus(candidate, patch, datastore.ProductVariantParentStatusEvidence{
			Parent: fresh, Head: &settled, AssignmentHash: &assignment, Combination: claim,
		})
		if err != nil {
			return err
		}
		changed, err := datastore.ApplyProductVariantStatusPatch(candidate, identity, qualified)
		if err != nil {
			return err
		}
		if !changed {
			return errProductVariantStatusUnchanged
		}
		return datastore.ValidateCatalogUpdateVersion(patch.ResourceVersion, patch.ResourceVersion, candidate.ResourceVersion)
	}
	err = s.runProductVariantOwnedMutation(ctx, &current, &candidate, datastore.ProductVariantMutationStatus, productVariantOwnedMutationOptions{finalize: finalize})
	if errors.Is(err, errProductVariantStatusUnchanged) {
		return variant, nil
	}
	if err != nil {
		return nil, err
	}
	return &candidate, nil
}

// preflightProductVariantParentStatus qualifies the observation against the
// head and claim the pending owned writes settle to: two epochs on (one more
// blocking dependent when attaching), holding the combination claim when it
// is free. It reports whether that claim is free to acquire.
func (s *scyllaDatastore) preflightProductVariantParentStatus(ctx context.Context, variant *datastore.ProductVariant,
	patch datastore.ProductVariantStatusPatch, parentUID string, attaching bool) (bool, error) {
	key := datastore.ProductVariantRelationKey{NamespaceUID: variant.TranslationTargetSource.NamespaceUID, ProductUID: parentUID}
	head, err := s.ensureProductVariantRelationHead(ctx, key)
	if err != nil {
		return false, err
	}
	fresh, err := s.readProductVariantRelationParentImage(ctx, variant.Namespace, variant.ProductRefName, key, head.ResourceVersion, false, true)
	if err != nil {
		return false, err
	}
	fresh.TranslationTargetSource.NamespaceUID = key.NamespaceUID
	options, err := catalog.DecodeProductOptionKeySets(fresh.Spec)
	if err != nil {
		return false, datastore.ErrProjectionNotReady
	}
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(variant.Spec)
	if err != nil {
		return false, datastore.ErrRepairRequired
	}
	assignment := ""
	var claim *datastore.ProductVariantCombinationClaimEvidence
	if combination, _, err := catalog.ResolveProductVariantOptionKeys(options, selected); err == nil && combination != nil {
		slot, err := s.readProductVariantCombinationSlot(ctx, key.NamespaceUID, key.ProductUID, combination.Hash)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return false, err
		}
		if err != nil || slot.Owner.Closed {
			assignment = combination.Hash
			claim = &datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: combination.Hash, CanonicalBytes: combination.Bytes,
				VariantUID: variant.UID, CreationTimestamp: variant.CreationTimestamp, OperationID: "preflight", WriteFence: "preflight",
			}
		}
	}
	settled := *head
	settled.Epoch += 2
	if attaching {
		settled.BlockingCount++
	}
	probe := *variant
	qualified, err := datastore.QualifyProductVariantParentStatus(&probe, patch, datastore.ProductVariantParentStatusEvidence{
		Parent: fresh, Head: &settled, AssignmentHash: &assignment, Combination: claim,
	})
	if err != nil {
		return false, err
	}
	if _, err := datastore.ApplyProductVariantStatusPatch(&probe, datastore.ProductVariantIdentity{
		Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID,
	}, qualified); err != nil {
		return false, err
	}
	return claim != nil, nil
}

// productVariantCombinationEvidence returns the bound variant's combination
// claim as owned recovery re-qualifies it, or nil when it binds without one.
func (s *scyllaDatastore) productVariantCombinationEvidence(ctx context.Context, variant *datastore.ProductVariant, key datastore.ProductVariantRelationKey) (*datastore.ProductVariantCombinationClaimEvidence, error) {
	row, err := s.readProductVariantSource(ctx, variant.Namespace, variant.CreationTimestamp, variant.UID)
	if err != nil {
		return nil, err
	}
	if row.CombinationHash == nil || *row.CombinationHash == "" {
		return nil, nil
	}
	claim, err := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, *row.CombinationHash)
	if err != nil {
		return nil, err
	}
	return &datastore.ProductVariantCombinationClaimEvidence{
		NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: *row.CombinationHash, CanonicalBytes: claim.CanonicalBytes,
		VariantUID: claim.Owner.VariantUID, CreationTimestamp: claim.Owner.CreationTimestamp,
		OperationID: claim.Owner.OperationID, WriteFence: claim.Owner.WriteFence,
	}, nil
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
	return s.runProductVariantRemoval(ctx, variant)
}

// writeProductVariantLifecycle replaces only authoritative row content. Lifecycle
// and status writes never change name, UID, SKU, parent-name or owner references,
// so no projection moves.
func (s *scyllaDatastore) writeProductVariantLifecycle(ctx context.Context, variant *datastore.ProductVariant, expectedResourceVersion string) error {
	const authority = "product_variants_by_key"
	return s.legacyProductVariantWrite(ctx, func(ctx context.Context) error {
		return s.catalogMutation(ctx, "ProductVariant", variant.Namespace, variant.RepositoryID, variant.UID, false, func() error {
			row := toProductVariantRow(variant)
			row.CreationTimestamp = variant.CreationTimestamp
			err := s.mutations.executeUpdate(ctx, row.ResourceVersion, mutationAction{
				Step: catalogueStep("update", "ProductVariant", variant.UID, authority, variant.UID, "update-authoritative"),
				Apply: func(ctx context.Context) error {
					return s.updateProductVariantAuthoritative(ctx, row, expectedResourceVersion)
				},
			})
			if err != nil {
				return fmt.Errorf("scylla: update product_variant lifecycle in %s: %w", authority, err)
			}
			return nil
		})
	})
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
