// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
)

type ProductVariantParentObservation struct {
	Name, UID, ResourceVersion string
}

type ProductVariantParentReadRequest struct {
	Identity              ProductVariantIdentity
	ResourceVersion       string
	Generation            int64
	SpecDigest            [sha256.Size]byte
	StatusDigest          [sha256.Size]byte
	ParentName, ParentUID string
}

type ProductVariantParentReadResult struct {
	Current, Terminating bool
}

// STATUS intents bind the merged status and unchanged authored source, not a
// caller's patch alone. The pending token and foreign finalizers are excluded.
func ProductVariantStatusMutationDigest(source *ProductVariant) (string, error) {
	authored, err := ProductVariantMutationDigest(source)
	if err != nil {
		return "", err
	}
	status, err := variantStatusObject(source.Status)
	if err != nil {
		return "", err
	}
	candidate := struct {
		AuthoredDigest, ResourceVersion string
		Generation                      int64
		CreationTimestamp               time.Time
		Status                          map[string]json.RawMessage
	}{authored, source.ResourceVersion, source.Generation, source.CreationTimestamp, status}
	digest := sha256.New()
	_, _ = digest.Write([]byte("product-variant-status-mutation-v1\x00"))
	if err := json.NewEncoder(digest).Encode(candidate); err != nil {
		return "", fmt.Errorf("%w: malformed ProductVariant status candidate", ErrInvalidArgument)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// ReadProductVariantParentStatus verifies current source identity/content,
// namespace/repository incarnation, immutable binding and guarded parent evidence.
// Unknown, missing or incompatible evidence cannot return Current or Terminating.
type ProductVariantParentReadStore interface {
	ReadProductVariantParentStatus(context.Context, ProductVariantParentReadRequest) (ProductVariantParentReadResult, error)
}

// Page proof is ordered by request and shares one current parent/head snapshot.
// Unknown item results are not absence; callers must authorize the common parent.
type ProductVariantParentPageReadStore interface {
	ReadProductVariantParentPageStatus(context.Context, []ProductVariantParentReadRequest) ([]ProductVariantParentReadResult, error)
}

func ValidateProductVariantParentPageReadRequests(requests []ProductVariantParentReadRequest) error {
	if len(requests) > 250 {
		return ErrInvalidArgument
	}
	for _, request := range requests {
		if request.Identity.Namespace == "" || request.Identity.Name == "" || request.Identity.UID == "" ||
			request.ResourceVersion == "" || request.ParentName == "" || request.ParentUID == "" ||
			request.Identity.Namespace != requests[0].Identity.Namespace ||
			request.ParentName != requests[0].ParentName || request.ParentUID != requests[0].ParentUID {
			return ErrInvalidArgument
		}
	}
	return nil
}

// Persistence obtains all evidence under the same guards as status publication.
// A nil assignment is unknown; an empty assignment proves attachment without a
// complete combination. Neither owner references nor a claim alone prove it.
type ProductVariantParentStatusEvidence struct {
	Parent         *Product
	Head           *ProductVariantRelationHead
	AssignmentHash *string
	Combination    *ProductVariantCombinationClaimEvidence
}

type productVariantParentStatusQualification struct {
	Identity          ProductVariantIdentity
	NamespaceUID      string
	CreationTimestamp time.Time
	ResourceVersion   string
	SpecDigest        [sha256.Size]byte
	Observation       ProductVariantParentObservation
	Evidence          catalog.ProductVariantParentEvidence
	OptionsAccepted   bool
	SelectionHash     string
}

func QualifyProductVariantParentStatus(source *ProductVariant, patch ProductVariantStatusPatch, facts ProductVariantParentStatusEvidence) (ProductVariantStatusPatch, error) {
	patch.parentQualification = nil
	if source == nil || patch.Parent == nil || len(patch.Resolved) != 0 {
		return patch, ErrInvalidArgument
	}
	if source.ResourceVersion != patch.ResourceVersion || source.DeletionTimestamp != nil || len(source.MutationIntent) != 0 {
		return patch, ErrConflict
	}
	if source.CreationTimestamp.IsZero() {
		return patch, ErrRepairRequired
	}
	if source.Kind != "ProductVariant" || source.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return patch, ErrRepairRequired
	}
	parent, head := facts.Parent, facts.Head
	if parent == nil || head == nil || facts.AssignmentHash == nil {
		return patch, ErrProjectionNotReady
	}
	if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return patch, ErrRepairRequired
	}
	bound, err := ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return patch, err
	}
	observation := ProductVariantParentObservation{Name: parent.Name, UID: parent.UID, ResourceVersion: parent.ResourceVersion}
	namespaceUID := source.TranslationTargetSource.NamespaceUID
	if *patch.Parent != observation || bound != parent.UID || source.ProductRefName != parent.Name ||
		source.Namespace != parent.Namespace || namespaceUID == "" || parent.TranslationTargetSource.NamespaceUID != namespaceUID ||
		parent.DeletionTimestamp != nil {
		return patch, ErrConflict
	}
	if err := ValidateProductVariantProductBinding(source, bound); err != nil {
		return patch, err
	}
	key := ProductVariantRelationKey{NamespaceUID: namespaceUID, ProductUID: parent.UID}
	if err := checkVariantRelation(head, key, head.Epoch); err != nil {
		return patch, err
	}
	if head.Phase != ProductVariantRelationStable || head.ResourceVersion != parent.ResourceVersion ||
		len(head.Intent) != 0 || head.OperationID != "" || head.BlockingCount == 0 {
		return patch, ErrProjectionNotReady
	}
	options, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	if err != nil {
		return patch, ErrProjectionNotReady
	}
	_, digest, err := catalog.EncodeProductOptionsCompatibility(options)
	if err != nil {
		return patch, ErrRepairRequired
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return patch, ErrProjectionNotReady
	}
	combination, _, offeredErr := catalog.ResolveProductVariantOptionKeys(options, pairs)
	accepted := offeredErr == nil && len(options) == 0 && len(pairs) == 0 && *facts.AssignmentHash == ""
	hash := ""
	if offeredErr == nil && combination != nil && *facts.AssignmentHash == combination.Hash {
		claim := facts.Combination
		accepted = claim != nil && claim.NamespaceUID == namespaceUID && claim.ProductUID == parent.UID &&
			claim.VariantUID == source.UID && !source.CreationTimestamp.IsZero() && claim.CreationTimestamp.Equal(source.CreationTimestamp) &&
			claim.OperationID != "" && claim.WriteFence != "" && claim.Hash == combination.Hash && bytes.Equal(claim.CanonicalBytes, combination.Bytes)
		if accepted {
			hash = combination.Hash
		}
	}
	patch.parentQualification = &productVariantParentStatusQualification{
		Identity:     ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
		NamespaceUID: namespaceUID, CreationTimestamp: source.CreationTimestamp,
		ResourceVersion: source.ResourceVersion, SpecDigest: sha256.Sum256(source.Spec), Observation: observation,
		OptionsAccepted: accepted, SelectionHash: hash,
		Evidence: catalog.ProductVariantParentEvidence{
			ParentUID: parent.UID, ParentResourceVersion: parent.ResourceVersion,
			OptionsDigest: digest, RelationFenceToken: strconv.FormatUint(head.Epoch, 10),
		},
	}
	if existing := matchingProductVariantParentEvidence(source, patch); existing != nil {
		patch.parentQualification.Evidence = *existing
	}
	return patch, nil
}

// BindProductVariantParentOwner returns the variant's owner references with the
// live parent Product recorded as its blocking owner. An existing Product owner
// must already name this exact Product; a different one means the parent was
// replaced and the immutable binding is never rewritten.
func BindProductVariantParentOwner(variant *ProductVariant, parent *Product) (json.RawMessage, error) {
	if variant == nil || parent == nil {
		return nil, ErrInvalidArgument
	}
	if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return nil, ErrProjectionNotReady
	}
	if variant.TranslationTargetSource.NamespaceUID == "" {
		return nil, ErrRepairRequired
	}
	if parent.Namespace != variant.Namespace || parent.Name != variant.ProductRefName ||
		parent.TranslationTargetSource.NamespaceUID != variant.TranslationTargetSource.NamespaceUID || parent.DeletionTimestamp != nil {
		return nil, ErrConflict
	}
	bound, err := ProductVariantBoundProductUID(variant.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if bound != "" {
		if bound != parent.UID {
			return nil, ErrConflict
		}
		return variant.OwnerReferences, nil
	}
	var owners []json.RawMessage
	if len(variant.OwnerReferences) != 0 && json.Unmarshal(variant.OwnerReferences, &owners) != nil {
		return nil, ErrRepairRequired
	}
	owner, err := json.Marshal(catalog.OwnerReference{
		APIVersion: parent.APIVersion, Kind: parent.Kind, Name: parent.Name, UID: parent.UID,
		BlockOwnerDeletion: true, RepositoryID: parent.RepositoryID,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(append(owners, owner))
}

// QualifyProductVariantParentStatusUnfenced qualifies a parent observation from
// a plain current read of the Product, without a relation head. The synthetic
// head is stable at the parent's version with an issuance token of one: the
// variant-versus-termination race is closed by controller convergence, not by a
// cross-partition fence. Claim evidence must still prove the canonical
// combination is owned by this variant. It also returns the owner references the
// caller must store with the status, so the blocking Product binding is created
// with the first positive observation.
func QualifyProductVariantParentStatusUnfenced(source *ProductVariant, patch ProductVariantStatusPatch, parent *Product, assignmentHash *string, combination *ProductVariantCombinationClaimEvidence) (ProductVariantStatusPatch, json.RawMessage, error) {
	if source == nil || parent == nil {
		return patch, nil, ErrProjectionNotReady
	}
	owners, err := BindProductVariantParentOwner(source, parent)
	if err != nil {
		return patch, nil, err
	}
	bound := *source
	bound.OwnerReferences = owners
	head := &ProductVariantRelationHead{
		Key:   ProductVariantRelationKey{NamespaceUID: source.TranslationTargetSource.NamespaceUID, ProductUID: parent.UID},
		Epoch: 1, Phase: ProductVariantRelationStable, ResourceVersion: parent.ResourceVersion, BlockingCount: 1,
	}
	qualified, err := QualifyProductVariantParentStatus(&bound, patch, ProductVariantParentStatusEvidence{
		Parent: parent, Head: head, AssignmentHash: assignmentHash, Combination: combination,
	})
	return qualified, owners, err
}

// ProductVariantParentStatusEvidenceMatches consumes a qualification captured
// with the current source, parent, relation, assignment and canonical claim.
func ProductVariantParentStatusEvidenceMatches(source *ProductVariant, patch ProductVariantStatusPatch) bool {
	return matchingProductVariantParentEvidence(source, patch) != nil
}

func (proof *productVariantParentStatusQualification) matchesSource(source *ProductVariant) bool {
	return source != nil && proof != nil && source.DeletionTimestamp == nil &&
		source.Kind == "ProductVariant" && source.APIVersion == "catalog.gitstore.dev/v1beta1" &&
		proof.Identity == (ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID}) &&
		proof.NamespaceUID == source.TranslationTargetSource.NamespaceUID &&
		source.ProductRefName == proof.Observation.Name &&
		proof.CreationTimestamp.Equal(source.CreationTimestamp) &&
		proof.ResourceVersion == source.ResourceVersion && proof.SpecDigest == sha256.Sum256(source.Spec)
}

func matchingProductVariantParentEvidence(source *ProductVariant, patch ProductVariantStatusPatch) *catalog.ProductVariantParentEvidence {
	proof := patch.parentQualification
	if !proof.matchesSource(source) || patch.Parent == nil ||
		*patch.Parent != proof.Observation {
		return nil
	}
	bound, err := ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil || bound != proof.Observation.UID || ValidateProductVariantProductBinding(source, bound) != nil {
		return nil
	}
	var status catalog.ProductVariantStatus
	if json.Unmarshal(source.Status, &status) != nil || status.ParentEvidence == nil ||
		status.Resolved == nil || status.Resolved.Product == nil ||
		status.Resolved.Product.Name != proof.Observation.Name || status.Resolved.Product.UID != proof.Observation.UID {
		return nil
	}
	issued, err := strconv.ParseUint(status.ParentEvidence.RelationFenceToken, 10, 64)
	current, currentErr := strconv.ParseUint(proof.Evidence.RelationFenceToken, 10, 64)
	if err != nil || currentErr != nil || issued == 0 || issued > current ||
		strconv.FormatUint(issued, 10) != status.ParentEvidence.RelationFenceToken {
		return nil
	}
	// The token records issuance, not a serving lease. Fresh qualification and
	// the adapter's unchanged snapshots prove current parent/claim authority.
	expected := proof.Evidence
	expected.RelationFenceToken = status.ParentEvidence.RelationFenceToken
	if *status.ParentEvidence != expected {
		return nil
	}
	positive := make(map[string]bool, len(status.Conditions))
	for _, condition := range status.Conditions {
		if condition.Status == catalog.ConditionTrue {
			if variantLifecycleCondition(condition.Type) && condition.ObservedGeneration != source.Generation {
				return nil
			}
			positive[condition.Type] = condition.ObservedGeneration == source.Generation
		}
	}
	if !positive[catalog.ConditionProductResolved] ||
		positive[catalog.ConditionOptionsAccepted] && !proof.OptionsAccepted ||
		positive[catalog.ConditionReady] && (!positive[catalog.ConditionOptionsAccepted] ||
			!positive[catalog.ConditionAdmissionAccepted] || !positive[catalog.ConditionPricingAccepted]) {
		return nil
	}
	expectedHash := ""
	if positive[catalog.ConditionOptionsAccepted] {
		expectedHash = proof.SelectionHash
	}
	if status.Resolved.SelectedOptionsHash != expectedHash {
		return nil
	}
	return status.ParentEvidence
}

func mergeQualifiedVariantParentStatus(status map[string]json.RawMessage, source *ProductVariant, patch ProductVariantStatusPatch) error {
	if patch.Parent == nil {
		if patch.parentQualification != nil {
			return ErrInvalidArgument
		}
		return nil
	}
	proof := patch.parentQualification
	if proof == nil {
		return ErrProjectionNotReady
	}
	bound, err := ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return err
	}
	if !proof.matchesSource(source) ||
		*patch.Parent != proof.Observation || bound != proof.Observation.UID {
		return ErrConflict
	}
	if err := ValidateProductVariantProductBinding(source, bound); err != nil {
		return err
	}
	var conditions []catalog.Condition
	if json.Unmarshal(status["conditions"], &conditions) != nil {
		return ErrRepairRequired
	}
	positive := make(map[string]bool, len(conditions))
	for _, condition := range conditions {
		if condition.Status != catalog.ConditionTrue {
			continue
		}
		if variantLifecycleCondition(condition.Type) && condition.ObservedGeneration != source.Generation {
			return ErrProjectionNotReady
		}
		positive[condition.Type] = condition.ObservedGeneration == source.Generation
	}
	if !positive[catalog.ConditionProductResolved] || positive[catalog.ConditionOptionsAccepted] && !proof.OptionsAccepted {
		return ErrProjectionNotReady
	}
	if positive[catalog.ConditionReady] &&
		(!positive[catalog.ConditionOptionsAccepted] || !positive[catalog.ConditionAdmissionAccepted] ||
			!positive[catalog.ConditionPricingAccepted] || patch.Pricing == nil || patch.Pricing.Condition.Status != catalog.ConditionTrue) {
		return ErrProjectionNotReady
	}
	var selectedHash any
	if positive[catalog.ConditionOptionsAccepted] && proof.SelectionHash != "" {
		selectedHash = proof.SelectionHash
	}
	resolved, err := json.Marshal(map[string]any{
		"product":             catalog.ResolvedProductRef{Name: proof.Observation.Name, UID: proof.Observation.UID},
		"selectedOptionsHash": selectedHash,
	})
	if err != nil {
		return err
	}
	if err := mergeVariantResolved(status, resolved); err != nil {
		return err
	}
	status["parentEvidence"], err = json.Marshal(proof.Evidence)
	return err
}
