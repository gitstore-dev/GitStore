// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	gomemdb "github.com/hashicorp/go-memdb"
)

type variantCombinationAssignment struct {
	VariantUID, NamespaceUID, ProductUID, Hash string
	CreationTimestamp                          time.Time
}

func validVariantCombinationHash(hash string) bool {
	raw, err := hex.DecodeString(hash)
	return err == nil && len(raw) == 32 && hex.EncodeToString(raw) == hash
}

func variantCombinationState(txn *gomemdb.Txn, source *datastore.ProductVariant) (*variantCombinationAssignment, error) {
	raw, err := txn.First("product_variant_assignment", "id", source.UID)
	if err != nil || raw == nil {
		return nil, err
	}
	state := raw.(*variantCombinationAssignment)
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if state.NamespaceUID != source.TranslationTargetSource.NamespaceUID || state.ProductUID != bound ||
		bound == "" || !state.CreationTimestamp.Equal(source.CreationTimestamp) {
		return nil, datastore.ErrRepairRequired
	}
	if state.Hash != "" {
		pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
		if err != nil || len(pairs) == 0 {
			return nil, datastore.ErrRepairRequired
		}
		canonical, err := catalog.EncodeProductVariantOptions(pairs)
		if err != nil || canonical.Hash != state.Hash {
			return nil, datastore.ErrRepairRequired
		}
	}
	return state, nil
}

func variantCombinationClaim(txn *gomemdb.Txn, key datastore.ProductVariantRelationKey, hash string) (*datastore.ProductVariantCombinationClaimEvidence, error) {
	raw, err := txn.First("product_variant_combination", "id", key.NamespaceUID, key.ProductUID, hash)
	if err != nil || raw == nil {
		return nil, err
	}
	claim := raw.(*datastore.ProductVariantCombinationClaimEvidence)
	if claim.VariantUID == "" || claim.CreationTimestamp.IsZero() || claim.OperationID == "" || claim.WriteFence == "" ||
		len(claim.CanonicalBytes) == 0 {
		return nil, datastore.ErrRepairRequired
	}
	return claim, nil
}

func qualifyVariantParentStatus(txn *gomemdb.Txn, source *datastore.ProductVariant, patch datastore.ProductVariantStatusPatch) (datastore.ProductVariantStatusPatch, error) {
	state, err := variantCombinationState(txn, source)
	if err != nil {
		return patch, err
	}
	if state == nil {
		return patch, datastore.ErrProjectionNotReady
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: state.NamespaceUID, ProductUID: state.ProductUID}
	parent, err := variantRelationParent(txn, key)
	if err != nil {
		return patch, err
	}
	head, err := variantRelationHead(txn, key)
	if err != nil {
		return patch, err
	}
	facts := datastore.ProductVariantParentStatusEvidence{Parent: parent, Head: head, AssignmentHash: &state.Hash}
	if state.Hash != "" {
		facts.Combination, err = variantCombinationClaim(txn, key, state.Hash)
		if err != nil {
			return patch, err
		}
	}
	return datastore.QualifyProductVariantParentStatus(source, patch, facts)
}

func variantCombinationParent(txn *gomemdb.Txn, mutation datastore.ProductVariantMutationIntent, namespaceUID string) (datastore.ProductVariantParentOptionsEvidence, error) {
	evidence := datastore.ProductVariantParentOptionsEvidence{RelationEpoch: mutation.ParentEpoch}
	parent, err := variantRelationParent(txn, datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID, ProductUID: mutation.ParentUID})
	if err != nil {
		return evidence, err
	}
	evidence.Parent = parent
	evidence.Options, err = catalog.DecodeProductOptionKeySets(parent.Spec)
	if err != nil {
		return evidence, datastore.ErrProjectionNotReady
	}
	_, evidence.CompatibilityHash, err = catalog.EncodeProductOptionsCompatibility(evidence.Options)
	if err != nil {
		return evidence, datastore.ErrRepairRequired
	}
	return evidence, nil
}

func prepareVariantCombinationCommit(txn *gomemdb.Txn, current, candidate *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent, expectedVersion, fence string) (*datastore.ProductVariant, error) {
	if current.CreationTimestamp.IsZero() {
		return nil, datastore.ErrRepairRequired
	}
	if err := variantMutationParentsActive(txn, current); err != nil {
		return nil, err
	}
	if err := variantMutationRelation(txn, current, mutation); err != nil {
		return nil, err
	}
	state, err := variantCombinationState(txn, current)
	if err != nil {
		return nil, err
	}
	if err := variantMutationSKUAvailable(txn, candidate, current); err != nil {
		return nil, err
	}
	parent, err := variantCombinationParent(txn, mutation, current.TranslationTargetSource.NamespaceUID)
	if err != nil {
		return nil, err
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(candidate.Spec)
	if err != nil {
		return nil, datastore.ErrInvalidArgument
	}
	canonical, _, err := catalog.ResolveProductVariantOptionKeys(parent.Options, pairs)
	if err != nil {
		return nil, datastore.ErrConflict
	}
	if canonical == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: current.TranslationTargetSource.NamespaceUID, ProductUID: mutation.ParentUID}
	held, err := variantCombinationClaim(txn, key, canonical.Hash)
	if err != nil {
		return nil, err
	}
	if held != nil {
		return nil, datastore.ErrAlreadyExists
	}
	claim := &datastore.ProductVariantCombinationClaimEvidence{
		NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: canonical.Hash, CanonicalBytes: bytes.Clone(canonical.Bytes),
		VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp, OperationID: mutation.OperationID, WriteFence: fence,
	}
	var sku *datastore.ProductVariantSKUClaimEvidence
	if current.SKU == "" && candidate.SKU != "" {
		sku = &datastore.ProductVariantSKUClaimEvidence{NamespaceUID: key.NamespaceUID, SKU: candidate.SKU,
			VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp, OperationID: mutation.OperationID, WriteFence: fence}
	}
	var next *datastore.ProductVariant
	var old *datastore.ProductVariantCombinationClaimEvidence
	if mutation.Kind == datastore.ProductVariantMutationAttach {
		next, err = datastore.PrepareProductVariantAttachmentWithCombination(current, candidate, parent, *claim, expectedVersion, fence)
	} else {
		previous, decodeErr := catalog.DecodeProductVariantOptionKeyPairs(current.Spec)
		if decodeErr != nil {
			return nil, datastore.ErrRepairRequired
		}
		switch {
		case len(previous) == 0:
			next, _, err = datastore.PrepareProductVariantFirstCombinationCommit(current, candidate, expectedVersion, fence, parent, *claim, sku)
		case state == nil:
			return nil, datastore.ErrProjectionNotReady
		case state.Hash != "":
			old, err = variantCombinationClaim(txn, key, state.Hash)
			if err != nil {
				return nil, err
			}
			if old == nil {
				return nil, datastore.ErrProjectionNotReady
			}
			assigned := datastore.ProductVariantCombinationAssignmentEvidence{Claim: *old, ResourceVersion: current.ResourceVersion,
				OperationID: mutation.OperationID, WriteFence: fence, SourceAssigned: true}
			next, _, err = datastore.PrepareProductVariantReplacementCombinationCommit(current, candidate, expectedVersion, fence, parent, assigned, *claim, sku)
		default:
			previousCanonical, encodeErr := catalog.EncodeProductVariantOptions(previous)
			if encodeErr != nil {
				return nil, datastore.ErrRepairRequired
			}
			if previousCanonical.Hash == canonical.Hash {
				proof := datastore.ProductVariantCombinationUnassignedSourceEvidence{NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID,
					Hash: canonical.Hash, VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp, ResourceVersion: current.ResourceVersion,
					OperationID: mutation.OperationID, WriteFence: fence, SourceUnassigned: true}
				next, _, err = datastore.PrepareProductVariantSelectionAssignmentCommit(current, candidate, expectedVersion, fence, parent, proof, *claim, sku)
			} else {
				previousClaim, readErr := variantCombinationClaim(txn, key, previousCanonical.Hash)
				if readErr != nil {
					return nil, readErr
				}
				if previousClaim != nil {
					return nil, datastore.ErrRepairRequired
				}
				absent := datastore.ProductVariantCombinationAbsenceEvidence{NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID,
					Hash: previousCanonical.Hash, VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp, ResourceVersion: current.ResourceVersion,
					OperationID: mutation.OperationID, WriteFence: fence, SourceUnassigned: true}
				next, _, err = datastore.PrepareProductVariantUnassignedCombinationCommit(current, candidate, expectedVersion, fence, parent, absent, *claim, sku)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if err := txn.Insert("product_variant_combination", claim); err != nil {
		return nil, err
	}
	if err := txn.Insert("product_variant_assignment", &variantCombinationAssignment{VariantUID: current.UID, NamespaceUID: key.NamespaceUID,
		ProductUID: key.ProductUID, Hash: canonical.Hash, CreationTimestamp: current.CreationTimestamp}); err != nil {
		return nil, err
	}
	if old != nil {
		if err := txn.Delete("product_variant_combination", old); err != nil {
			return nil, err
		}
	}
	return next, nil
}

func recordUnclaimedVariantAttachment(txn *gomemdb.Txn, current *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent) error {
	if _, err := variantCombinationState(txn, current); err != nil {
		return err
	}
	var pairs []catalog.ProductOptionKeyPair
	if len(current.Spec) != 0 {
		var err error
		pairs, err = catalog.DecodeProductVariantOptionKeyPairs(current.Spec)
		if err != nil {
			return datastore.ErrRepairRequired
		}
	}
	if len(pairs) != 0 {
		parent, err := variantCombinationParent(txn, mutation, current.TranslationTargetSource.NamespaceUID)
		if err != nil {
			return err
		}
		canonical, _, offeredErr := catalog.ResolveProductVariantOptionKeys(parent.Options, pairs)
		if offeredErr == nil && canonical != nil {
			return datastore.ErrProjectionNotReady
		}
	}
	return txn.Insert("product_variant_assignment", &variantCombinationAssignment{VariantUID: current.UID,
		NamespaceUID: current.TranslationTargetSource.NamespaceUID, ProductUID: mutation.ParentUID, CreationTimestamp: current.CreationTimestamp})
}

func deleteVariantCombinationState(txn *gomemdb.Txn, source *datastore.ProductVariant) error {
	state, err := variantCombinationState(txn, source)
	if err != nil {
		return err
	}
	if state == nil {
		bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
		if err != nil {
			return err
		}
		if bound != "" && len(source.Spec) != 0 {
			pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
			if err != nil {
				return datastore.ErrRepairRequired
			}
			_ = pairs
			// Without an assignment record, a claim this variant owns is
			// uncertain authority and must not be dropped silently.
			claims, err := txn.Get("product_variant_combination", "id")
			if err != nil {
				return err
			}
			for raw := claims.Next(); raw != nil; raw = claims.Next() {
				if raw.(*datastore.ProductVariantCombinationClaimEvidence).VariantUID == source.UID {
					return datastore.ErrProjectionNotReady
				}
			}
		}
		return nil
	}
	if state.Hash != "" {
		claim, err := variantCombinationClaim(txn, datastore.ProductVariantRelationKey{NamespaceUID: state.NamespaceUID, ProductUID: state.ProductUID}, state.Hash)
		if err != nil {
			return err
		}
		if claim == nil || claim.VariantUID != source.UID || !claim.CreationTimestamp.Equal(source.CreationTimestamp) {
			return datastore.ErrRepairRequired
		}
		pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
		if err != nil {
			return datastore.ErrRepairRequired
		}
		canonical, err := catalog.EncodeProductVariantOptions(pairs)
		if err != nil || !bytes.Equal(canonical.Bytes, claim.CanonicalBytes) {
			return datastore.ErrRepairRequired
		}
		if err := txn.Delete("product_variant_combination", claim); err != nil {
			return err
		}
	}
	return txn.Delete("product_variant_assignment", state)
}

// unfencedParentResolution is the claim owner marker for combinations held by
// parent resolution rather than a guarded attachment.
const unfencedParentResolution = "parent-resolution"

// qualifyVariantParentStatusUnfenced qualifies a parent observation from a plain
// read of the Product and a per-key combination claim, with no relation head. A
// variant that races onto a terminating or removed Product converges through
// controller reconciliation instead of a cross-resource fence. It also releases
// a claim for a selection the variant no longer holds.
func qualifyVariantParentStatusUnfenced(txn *gomemdb.Txn, source *datastore.ProductVariant, patch datastore.ProductVariantStatusPatch) (datastore.ProductVariantStatusPatch, json.RawMessage, error) {
	raw, err := txn.First("product", "name_namespace", source.Namespace, source.ProductRefName)
	if err != nil {
		return patch, nil, err
	}
	if raw == nil {
		return patch, nil, datastore.ErrConflict
	}
	parent := raw.(*datastore.Product)
	namespaceUID := source.TranslationTargetSource.NamespaceUID
	options, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	if err != nil {
		return patch, nil, datastore.ErrProjectionNotReady
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return patch, nil, datastore.ErrProjectionNotReady
	}
	combination, _, offeredErr := catalog.ResolveProductVariantOptionKeys(options, pairs)
	assignment := ""
	var evidence *datastore.ProductVariantCombinationClaimEvidence
	if offeredErr == nil && combination != nil && namespaceUID != "" && parent.DeletionTimestamp == nil &&
		parent.TranslationTargetSource.NamespaceUID == namespaceUID {
		assignment = combination.Hash
		key := datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID, ProductUID: parent.UID}
		claim, err := variantCombinationClaim(txn, key, combination.Hash)
		if err != nil {
			return patch, nil, err
		}
		if claim == nil {
			claim = &datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: namespaceUID, ProductUID: parent.UID, Hash: combination.Hash, CanonicalBytes: combination.Bytes,
				VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp,
				OperationID: unfencedParentResolution + "/" + source.UID, WriteFence: unfencedParentResolution,
			}
			if err := txn.Insert("product_variant_combination", claim); err != nil {
				return patch, nil, err
			}
		}
		copied := *claim
		evidence = &copied
		if claim.VariantUID == source.UID {
			if err := txn.Insert("product_variant_assignment", &variantCombinationAssignment{
				VariantUID: source.UID, NamespaceUID: namespaceUID, ProductUID: parent.UID,
				Hash: combination.Hash, CreationTimestamp: source.CreationTimestamp,
			}); err != nil {
				return patch, nil, err
			}
		}
	}
	if held, err := txn.First("product_variant_assignment", "id", source.UID); err != nil {
		return patch, nil, err
	} else if held != nil {
		state := held.(*variantCombinationAssignment)
		if state.Hash != "" && state.Hash != assignment {
			if old, err := variantCombinationClaim(txn, datastore.ProductVariantRelationKey{NamespaceUID: state.NamespaceUID, ProductUID: state.ProductUID}, state.Hash); err != nil {
				return patch, nil, err
			} else if old != nil && old.VariantUID == source.UID {
				if err := txn.Delete("product_variant_combination", old); err != nil {
					return patch, nil, err
				}
			}
			if err := txn.Delete("product_variant_assignment", state); err != nil {
				return patch, nil, err
			}
		}
	}
	return datastore.QualifyProductVariantParentStatusUnfenced(source, patch, parent, &assignment, evidence)
}

// unfencedCombinationFacts reads, without writing, the canonical combination a
// bound variant's selections resolve to under the parent's options and the claim
// currently holding it.
func unfencedCombinationFacts(txn *gomemdb.Txn, source *datastore.ProductVariant, parent *datastore.Product) (string, *datastore.ProductVariantCombinationClaimEvidence, error) {
	options, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	if err != nil {
		return "", nil, datastore.ErrProjectionNotReady
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return "", nil, datastore.ErrProjectionNotReady
	}
	combination, _, offeredErr := catalog.ResolveProductVariantOptionKeys(options, pairs)
	namespaceUID := source.TranslationTargetSource.NamespaceUID
	if offeredErr != nil || combination == nil || namespaceUID == "" || parent.DeletionTimestamp != nil ||
		parent.TranslationTargetSource.NamespaceUID != namespaceUID {
		return "", nil, nil
	}
	claim, err := variantCombinationClaim(txn, datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID, ProductUID: parent.UID}, combination.Hash)
	if err != nil || claim == nil {
		return combination.Hash, nil, err
	}
	copied := *claim
	return combination.Hash, &copied, nil
}
