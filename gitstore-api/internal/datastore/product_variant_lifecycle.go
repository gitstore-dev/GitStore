// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/lifecycle"
	"github.com/gitstore-dev/gitstore/lifecycle/productvariant"
	"github.com/google/uuid"
)

const MaxProductVariantIntentBytes = 64 << 10
const ProductVariantForegroundDeletionFinalizer = "gitstore.dev/foreground-deletion"

type ProductVariantIdentity struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	UID       string `json:"uid"`
}

// Storage freezes this permission and a fresh revocation nonce under the
// upstream owner before releasing ownership of an unstarted operation.
type ProductVariantUnstartedMutationClosure struct {
	Identity                          ProductVariantIdentity
	NamespaceUID                      string
	CreationTimestamp                 time.Time
	ResourceVersion                   string
	BeforeWriteFence, RevocationFence string
}

type ProductVariantNamespacePhase string

const (
	ProductVariantNamespacePreparing    ProductVariantNamespacePhase = "PREPARING"
	ProductVariantNamespaceCoordinating ProductVariantNamespacePhase = "COORDINATING"
	ProductVariantNamespaceRecovering   ProductVariantNamespacePhase = "RECOVERING"
	ProductVariantNamespaceClosed       ProductVariantNamespacePhase = "CLOSED"
)

type ProductVariantNamespaceRequest struct {
	Identity          ProductVariantIdentity
	CreationTimestamp time.Time
	ResourceVersion   string
	OperationID       string
	Kind              ProductVariantMutationKind
}

type ProductVariantNamespaceOperation struct {
	Epoch                      int64                                      `json:"epoch"`
	OperationID                string                                     `json:"operationID"`
	Kind                       ProductVariantMutationKind                 `json:"kind"`
	Phase                      ProductVariantNamespacePhase               `json:"phase"`
	Source                     ProductVariantUnstartedMutationClosure     `json:"source"`
	SourceGeneration           int64                                      `json:"sourceGeneration,omitempty"`
	ReservationWriteFence      string                                     `json:"reservationWriteFence"`
	RelationPermission         *ProductVariantRelationHead                `json:"relationPermission,omitempty"`
	SKUClaimPermission         *ProductVariantSKUClaimEvidence            `json:"skuClaimPermission,omitempty"`
	SKUClaimBefore             *ProductVariantSKUClaimEvidence            `json:"skuClaimBefore,omitempty"`
	CombinationClaimPermission *ProductVariantCombinationClaimEvidence    `json:"combinationClaimPermission,omitempty"`
	CombinationClaimBefore     *ProductVariantCombinationClaimEvidence    `json:"combinationClaimBefore,omitempty"`
	MutationPermission         *ProductVariantMutationIntent              `json:"mutationPermission,omitempty"`
	SourceClockPermission      *ProductVariantSourceClockPermission       `json:"sourceClockPermission,omitempty"`
	TargetPermission           *ProductVariantTranslationTargetPermission `json:"targetPermission,omitempty"`
	TargetWritePermission      *TranslationTargetFence                    `json:"targetWritePermission,omitempty"`
	RetiredOwnerCleanup        *ProductVariantRetiredOwnerCleanup         `json:"retiredOwnerCleanup,omitempty"`
	OwnerPublication           *ProductVariantOwnerProjectionProgress     `json:"ownerPublication,omitempty"`
	InitialCreate              *ProductVariantInitialCreatePermission     `json:"initialCreate,omitempty"`
	Retirement                 *ProductVariantRetirementPermission        `json:"retirement,omitempty"`
}

// Retirement preserves the exact accepted source and claim owners before any
// DELETE grant can be issued.
type ProductVariantRetirementPermission struct {
	Source            *ProductVariant                         `json:"source"`
	SourceTranslation TranslationTargetSourceIdentity         `json:"sourceTranslation"`
	SourceProof       string                                  `json:"sourceProof"`
	Name              ProductVariantExistingClaimPermission   `json:"name"`
	SKU               *ProductVariantExistingClaimPermission  `json:"sku,omitempty"`
	Combination       *ProductVariantCombinationClaimEvidence `json:"combination,omitempty"`
}

type ProductVariantExistingClaimPermission struct {
	Value, VariantUID, OperationID, WriteFence string
	CreationTimestamp                          time.Time
}

// InitialCreate freezes every claim key and exact retained before-image before
// the operation may hand off any creation grant.
type ProductVariantInitialCreatePermission struct {
	Candidate                  *ProductVariant                   `json:"candidate"`
	NameBefore                 *ProductVariantInitialClaimBefore `json:"nameBefore,omitempty"`
	SKUBefore                  *ProductVariantInitialClaimBefore `json:"skuBefore,omitempty"`
	RecoveringFromCoordinating bool                              `json:"recoveringFromCoordinating,omitempty"`
}

type ProductVariantInitialClaimBefore struct {
	VariantUID        string    `json:"variantUID"`
	CreationTimestamp time.Time `json:"creationTimestamp"`
	OperationID       string    `json:"operationID"`
	WriteFence        string    `json:"writeFence"`
}

type ProductVariantOwnerProjectionProgress struct {
	Digest string `json:"digest"`
	Next   int    `json:"next"`
	// Second-pass effect verification, not current domain certification.
	Verified int `json:"verified,omitempty"`
}

type ProductVariantRetiredOwnerCleanup = ProductVariantOwnerProjectionProgress

type ProductVariantSourceClockPermission struct {
	Namespace       string `json:"namespace"`
	Epoch           string `json:"epoch"`
	CoverageEpoch   string `json:"coverageEpoch"`
	RevocationEpoch string `json:"revocationEpoch"`
}

type ProductVariantTranslationTargetPermission struct {
	Target          TranslationTargetKey
	Before          *TranslationTargetFence
	RevocationToken string
}

func (closure ProductVariantUnstartedMutationClosure) Validate() error {
	if closure.Identity.Namespace == "" || closure.Identity.Name == "" || closure.Identity.UID == "" ||
		closure.NamespaceUID == "" || closure.CreationTimestamp.IsZero() || closure.ResourceVersion == "" ||
		closure.RevocationFence == "" || closure.RevocationFence == closure.BeforeWriteFence {
		return ErrInvalidArgument
	}
	size := len(closure.Identity.Namespace) + len(closure.Identity.Name) + len(closure.Identity.UID) +
		len(closure.NamespaceUID) + len(closure.ResourceVersion) + len(closure.BeforeWriteFence) + len(closure.RevocationFence)
	if size > MaxProductVariantIntentBytes {
		return ErrInvalidArgument
	}
	return nil
}

type ProductVariantMutationKind string

const (
	ProductVariantMutationCreate    ProductVariantMutationKind = "CREATE"
	ProductVariantMutationUpdate    ProductVariantMutationKind = "UPDATE"
	ProductVariantMutationStatus    ProductVariantMutationKind = "STATUS"
	ProductVariantMutationAttach    ProductVariantMutationKind = "ATTACH"
	ProductVariantMutationTerminate ProductVariantMutationKind = "TERMINATE"
	ProductVariantMutationRemove    ProductVariantMutationKind = "REMOVE"
)

type ProductVariantMutationIntent struct {
	OperationID             string                     `json:"operationID"`
	Identity                ProductVariantIdentity     `json:"identity"`
	Kind                    ProductVariantMutationKind `json:"kind"`
	ExpectedResourceVersion string                     `json:"expectedResourceVersion"`
	NextResourceVersion     string                     `json:"nextResourceVersion"`
	ParentUID               string                     `json:"parentUID,omitempty"`
	ParentEpoch             uint64                     `json:"parentEpoch,omitempty"`
	OldClaimKeys            []string                   `json:"oldClaimKeys,omitempty"`
	NewClaimKeys            []string                   `json:"newClaimKeys,omitempty"`
	Revision                string                     `json:"revision,omitempty"`
	CandidateDigest         string                     `json:"candidateDigest,omitempty"`
}

// Storage supplies fresh conditional ownership, not caller-authored claim data.
type ProductVariantSKUClaimEvidence struct {
	NamespaceUID, SKU, VariantUID, OperationID, WriteFence string
	CreationTimestamp                                      time.Time
}

type ProductVariantParentOptionsEvidence struct {
	Parent            *Product
	RelationEpoch     uint64
	Options           []catalog.ProductOptionKeySet
	CompatibilityHash string
}

type ProductVariantCombinationClaimEvidence struct {
	NamespaceUID, ProductUID, Hash, VariantUID, OperationID, WriteFence string
	CreationTimestamp                                                   time.Time
	CanonicalBytes                                                      []byte
}

type ProductVariantCombinationAbsenceEvidence struct {
	NamespaceUID, ProductUID, Hash, VariantUID, ResourceVersion, OperationID, WriteFence string
	CreationTimestamp                                                                    time.Time
	// Missing claim authority alone cannot prove the source was never assigned.
	SourceUnassigned bool
}

type ProductVariantCombinationAssignmentEvidence struct {
	Claim                                    ProductVariantCombinationClaimEvidence
	ResourceVersion, OperationID, WriteFence string
	SourceAssigned                           bool
}

type ProductVariantCombinationUnassignedSourceEvidence struct {
	NamespaceUID, ProductUID, Hash, VariantUID, ResourceVersion, OperationID, WriteFence string
	CreationTimestamp                                                                    time.Time
	SourceUnassigned                                                                     bool
}

type productVariantCombinationPublication struct {
	Parent     ProductVariantParentOptionsEvidence
	Claim      ProductVariantCombinationClaimEvidence
	Unassigned *ProductVariantCombinationAbsenceEvidence
	Assigned   *ProductVariantCombinationAssignmentEvidence
	Qualifying *ProductVariantCombinationUnassignedSourceEvidence
	Attaching  bool
}

// Adapters supply fresh parent/claim evidence under all required guards.
// This prepares only a first combination from empty selections, not settlement.
func PrepareProductVariantFirstCombinationCommit(current, candidate *ProductVariant, expectedVersion, fence string, parent ProductVariantParentOptionsEvidence, combination ProductVariantCombinationClaimEvidence, sku *ProductVariantSKUClaimEvidence) (*ProductVariant, ProductVariantMutationIntent, error) {
	return prepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, sku,
		&productVariantCombinationPublication{Parent: parent, Claim: combination})
}

// Adapters prove durable source non-assignment and fresh claim absence under guards.
func PrepareProductVariantUnassignedCombinationCommit(current, candidate *ProductVariant, expectedVersion, fence string, parent ProductVariantParentOptionsEvidence, absent ProductVariantCombinationAbsenceEvidence, combination ProductVariantCombinationClaimEvidence, sku *ProductVariantSKUClaimEvidence) (*ProductVariant, ProductVariantMutationIntent, error) {
	return prepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, sku,
		&productVariantCombinationPublication{Parent: parent, Claim: combination, Unassigned: &absent})
}

func PrepareProductVariantReplacementCombinationCommit(current, candidate *ProductVariant, expectedVersion, fence string, parent ProductVariantParentOptionsEvidence, previous ProductVariantCombinationAssignmentEvidence, combination ProductVariantCombinationClaimEvidence, sku *ProductVariantSKUClaimEvidence) (*ProductVariant, ProductVariantMutationIntent, error) {
	return prepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, sku,
		&productVariantCombinationPublication{Parent: parent, Claim: combination, Assigned: &previous})
}

func PrepareProductVariantSelectionAssignmentCommit(current, candidate *ProductVariant, expectedVersion, fence string, parent ProductVariantParentOptionsEvidence, source ProductVariantCombinationUnassignedSourceEvidence, combination ProductVariantCombinationClaimEvidence, sku *ProductVariantSKUClaimEvidence) (*ProductVariant, ProductVariantMutationIntent, error) {
	return prepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, sku,
		&productVariantCombinationPublication{Parent: parent, Claim: combination, Qualifying: &source})
}

func PrepareProductVariantMutationCommitWithSKUClaim(current, candidate *ProductVariant, expectedVersion, fence string, claim ProductVariantSKUClaimEvidence) (*ProductVariant, ProductVariantMutationIntent, error) {
	return prepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, &claim, nil)
}

// ProductVariantMutationDigest binds an authored candidate, excluding fields
// owned by persistence or other controllers. The intent retains no source body.
func ProductVariantMutationDigest(variant *ProductVariant) (string, error) {
	if variant == nil {
		return "", ErrInvalidArgument
	}
	// Scylla stores an empty map as null, so empty and nil must digest the same.
	labels, annotations := variant.Labels, variant.Annotations
	if len(labels) == 0 {
		labels = nil
	}
	if len(annotations) == 0 {
		annotations = nil
	}
	candidate := struct {
		Identity                               ProductVariantIdentity
		APIVersion, Kind, SKU, ProductRefName  string
		Labels, Annotations                    map[string]string
		RepositoryID, SourcePath, GitCommitSHA string
		GitRef, Revision, Body, UpdateActor    string
		UpdateTimestamp                        time.Time
		Spec                                   json.RawMessage
	}{
		Identity:   ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
		APIVersion: variant.APIVersion, Kind: variant.Kind, SKU: variant.SKU, ProductRefName: variant.ProductRefName,
		Labels: labels, Annotations: annotations,
		RepositoryID: variant.RepositoryID, SourcePath: variant.SourcePath, GitCommitSHA: variant.GitCommitSHA,
		GitRef: variant.GitRef, Revision: variant.Revision, Body: variant.Body, UpdateActor: variant.UpdateActor,
		UpdateTimestamp: variant.UpdateTimestamp.UTC().Truncate(time.Millisecond), Spec: variant.Spec,
	}
	digest := sha256.New()
	_, _ = digest.Write([]byte("product-variant-mutation-v1\x00"))
	if err := json.NewEncoder(digest).Encode(candidate); err != nil {
		return "", fmt.Errorf("%w: malformed ProductVariant candidate", ErrInvalidArgument)
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

// ValidateProductVariantSource rejects a create or update candidate before any
// backend reserves identity, claims or translation targets for it. SKU is optional
// (#500): empty means unassigned and is never claimed.
func ValidateProductVariantSource(variant *ProductVariant) error {
	if variant == nil || variant.UID == "" || variant.Namespace == "" || variant.Name == "" {
		return fmt.Errorf("%w: product variant uid, namespace and name are required", ErrInvalidArgument)
	}
	if parsed, err := uuid.Parse(variant.UID); err != nil || parsed.String() != variant.UID {
		return fmt.Errorf("%w: invalid product variant uid %q", ErrInvalidArgument, variant.UID)
	}
	if variant.Generation < 1 {
		return fmt.Errorf("%w: product variant generation must be positive", ErrInvalidArgument)
	}
	if _, err := AdvanceTranslationIndexVersion(variant.ResourceVersion); err != nil {
		return fmt.Errorf("%w: invalid product variant resourceVersion %q", ErrInvalidArgument, variant.ResourceVersion)
	}
	if variant.SKU != "" && strings.TrimSpace(variant.SKU) == "" {
		return fmt.Errorf("%w: product variant sku must not be blank", ErrInvalidArgument)
	}
	if err := ValidateProductVariantSourceIndexes(variant); err != nil {
		return fmt.Errorf("%w: product variant spec must carry productRef.name and match sku", ErrInvalidArgument)
	}
	return nil
}

// ValidateProductVariantCreate also rejects a terminating initial incarnation:
// termination is only reachable through the lifecycle store.
func ValidateProductVariantCreate(variant *ProductVariant) error {
	if err := ValidateProductVariantSource(variant); err != nil {
		return err
	}
	if variant.DeletionTimestamp != nil {
		return fmt.Errorf("%w: a new ProductVariant cannot be terminating", ErrInvalidArgument)
	}
	return nil
}

// ValidateProductVariantSourceIndexes prevents lookup/claim guards from using
// different identities than the authored source. Full validation is separate.
func ValidateProductVariantSourceIndexes(variant *ProductVariant) error {
	if variant == nil || variant.ProductRefName == "" {
		return ErrInvalidArgument
	}
	var source struct {
		SKU        string `json:"sku"`
		ProductRef struct {
			Name string `json:"name"`
		} `json:"productRef"`
	}
	if err := json.Unmarshal(variant.Spec, &source); err != nil ||
		source.SKU != variant.SKU || source.ProductRef.Name != variant.ProductRefName {
		return ErrInvalidArgument
	}
	return nil
}

func checkProductVariantIdentity(variant *ProductVariant, identity ProductVariantIdentity) error {
	if variant == nil || identity.UID == "" || identity.Namespace == "" || identity.Name == "" ||
		variant.UID != identity.UID || variant.Namespace != identity.Namespace || variant.Name != identity.Name {
		return ErrConflict
	}
	return nil
}

// EncodeProductVariantMutationIntent validates wire shape, not live source permission.
func EncodeProductVariantMutationIntent(intent ProductVariantMutationIntent) (json.RawMessage, error) {
	if intent.OperationID == "" || intent.Identity.UID == "" || intent.Identity.Namespace == "" || intent.Identity.Name == "" {
		return nil, ErrInvalidArgument
	}
	if len(intent.OldClaimKeys) > 4 || len(intent.NewClaimKeys) > 4 {
		return nil, ErrInvalidArgument
	}
	if intent.CandidateDigest != "" {
		if len(intent.CandidateDigest) != sha256.Size*2 {
			return nil, ErrInvalidArgument
		}
		if _, err := hex.DecodeString(intent.CandidateDigest); err != nil {
			return nil, ErrInvalidArgument
		}
	}
	remaining := MaxProductVariantIntentBytes
	fields := []string{intent.OperationID, intent.Identity.UID, intent.Identity.Namespace, intent.Identity.Name,
		intent.ExpectedResourceVersion, intent.NextResourceVersion, intent.ParentUID, intent.Revision, intent.CandidateDigest}
	fields = append(fields, intent.OldClaimKeys...)
	fields = append(fields, intent.NewClaimKeys...)
	for _, field := range fields {
		if len(field) > remaining {
			return nil, ErrInvalidArgument
		}
		remaining -= len(field)
	}
	switch intent.Kind {
	case ProductVariantMutationCreate:
		if intent.ExpectedResourceVersion != "" || intent.NextResourceVersion == "" || intent.CandidateDigest == "" ||
			len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) > 1 ||
			(intent.ParentUID == "" && len(intent.NewClaimKeys) != 0) ||
			(len(intent.NewClaimKeys) == 1 && !strings.HasPrefix(intent.NewClaimKeys[0], "combination:")) {
			return nil, ErrInvalidArgument
		}
	case ProductVariantMutationUpdate, ProductVariantMutationStatus, ProductVariantMutationAttach, ProductVariantMutationTerminate:
		if err := ValidateCatalogUpdateVersion(intent.ExpectedResourceVersion, intent.ExpectedResourceVersion, intent.NextResourceVersion); err != nil {
			return nil, err
		}
	case ProductVariantMutationRemove:
		if intent.NextResourceVersion != "" {
			return nil, ErrInvalidArgument
		}
	default:
		return nil, ErrInvalidArgument
	}
	if (intent.ParentUID == "") != (intent.ParentEpoch == 0) {
		return nil, ErrInvalidArgument
	}
	raw, err := json.Marshal(intent)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxProductVariantIntentBytes {
		return nil, fmt.Errorf("%w: ProductVariant intent exceeds %d bytes", ErrInvalidArgument, MaxProductVariantIntentBytes)
	}
	return raw, nil
}

func DecodeProductVariantMutationIntent(raw json.RawMessage) (ProductVariantMutationIntent, error) {
	var intent ProductVariantMutationIntent
	if len(raw) == 0 || len(raw) > MaxProductVariantIntentBytes || !json.Valid(raw) {
		return intent, ErrRepairRequired
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil {
		return intent, fmt.Errorf("%w: malformed ProductVariant intent", ErrRepairRequired)
	}
	if _, err := EncodeProductVariantMutationIntent(intent); err != nil {
		return intent, fmt.Errorf("%w: invalid ProductVariant intent: %v", ErrRepairRequired, err)
	}
	return intent, nil
}

func ReserveProductVariantMutation(variant *ProductVariant, intent ProductVariantMutationIntent, nextFence string) error {
	if intent.Kind == ProductVariantMutationCreate {
		return ErrInvalidArgument
	}
	if err := checkProductVariantIdentity(variant, intent.Identity); err != nil {
		return err
	}
	if variant.ResourceVersion != intent.ExpectedResourceVersion || len(variant.MutationIntent) != 0 {
		return ErrConflict
	}
	if nextFence == "" || nextFence == variant.WriteFence {
		return ErrInvalidArgument
	}
	raw, err := EncodeProductVariantMutationIntent(intent)
	if err != nil {
		return err
	}
	state, event := productvariant.Active, productvariant.Update
	if variant.DeletionTimestamp != nil {
		state = productvariant.Terminating
	}
	switch intent.Kind {
	case ProductVariantMutationStatus:
		event = productvariant.Reconcile
		if state == productvariant.Terminating {
			event = productvariant.ResumeCleanup
		}
	case ProductVariantMutationTerminate:
		event = productvariant.RequestDeletion
	case ProductVariantMutationRemove:
		event = productvariant.CompleteDeletion
	}
	// Reservation checks state legality, not the caller-owned publication guards.
	decision := productvariant.Lifecycle().Evaluate(state, event, nil)
	switch decision.Reason() {
	case lifecycle.TransitionNotDefined:
		return ErrConflict
	case lifecycle.GuardEvidenceMissing, lifecycle.TransitionAllowed:
	default:
		return ErrProjectionNotReady
	}
	variant.WriteFence, variant.MutationIntent = nextFence, raw
	return nil
}

// Preparation binds authored data, not parent/claim freshness or Translation permission.
// Adapters must prove those guards before publication and close the source token.
// Atomic adapters may supply SKU evidence qualified in the publication transaction.
// Non-atomic adapters require the explicit declared-claim preparation path.
func PrepareProductVariantMutationCommit(current, candidate *ProductVariant, expectedVersion, fence string, atomicSKU ...ProductVariantSKUClaimEvidence) (*ProductVariant, ProductVariantMutationIntent, error) {
	return prepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, nil, nil, atomicSKU...)
}

func prepareProductVariantMutationCommit(current, candidate *ProductVariant, expectedVersion, fence string, claim *ProductVariantSKUClaimEvidence, combination *productVariantCombinationPublication, atomicSKU ...ProductVariantSKUClaimEvidence) (*ProductVariant, ProductVariantMutationIntent, error) {
	var intent ProductVariantMutationIntent
	if candidate == nil || len(atomicSKU) > 1 {
		return nil, intent, ErrInvalidArgument
	}
	identity := ProductVariantIdentity{Namespace: candidate.Namespace, Name: candidate.Name, UID: candidate.UID}
	if err := CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return nil, intent, err
	}
	intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, intent, err
	}
	if intent.Kind != ProductVariantMutationUpdate && intent.Kind != ProductVariantMutationAttach {
		return nil, intent, ErrProjectionNotReady
	}
	if combination != nil {
		if err := validateProductVariantFirstCombination(current, candidate, intent, fence, combination, claim); err != nil {
			return nil, intent, err
		}
	} else if claim == nil {
		if len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 0 {
			return nil, intent, ErrProjectionNotReady
		}
	} else {
		if intent.Kind != ProductVariantMutationUpdate || len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 1 {
			return nil, intent, ErrProjectionNotReady
		}
		if intent.NewClaimKeys[0] != "sku:"+candidate.SKU {
			return nil, intent, ErrConflict
		}
		if err := validateProductVariantSKUClaimEvidence(current, candidate, intent, fence, claim); err != nil {
			return nil, intent, err
		}
	}
	if len(atomicSKU) != 0 {
		if intent.Kind != ProductVariantMutationUpdate || claim != nil || combination != nil {
			return nil, intent, ErrProjectionNotReady
		}
		if err := validateProductVariantSKUClaimEvidence(current, candidate, intent, fence, &atomicSKU[0]); err != nil {
			return nil, intent, err
		}
	}
	if combination == nil {
		if err := requireUnchangedBoundProductVariantSelections(current, candidate); err != nil {
			return nil, intent, err
		}
	}
	digest, err := ProductVariantMutationDigest(candidate)
	if err != nil {
		return nil, intent, err
	}
	if intent.CandidateDigest == "" || digest != intent.CandidateDigest || current.ResourceVersion != intent.ExpectedResourceVersion ||
		current.DeletionTimestamp != nil || candidate.ResourceVersion != intent.NextResourceVersion ||
		!candidate.CreationTimestamp.Equal(current.CreationTimestamp) || candidate.CreationActor != current.CreationActor ||
		candidate.ProductRefName != current.ProductRefName || candidate.APIVersion != current.APIVersion || candidate.Kind != current.Kind ||
		(current.SKU != "" && candidate.SKU != current.SKU) || (intent.Revision != "" && candidate.Revision != intent.Revision) {
		return nil, intent, ErrConflict
	}
	if candidate.RepositoryID != current.RepositoryID {
		return nil, intent, ErrProjectionNotReady
	}
	if candidate.SKU != "" && strings.TrimSpace(candidate.SKU) == "" {
		return nil, intent, ErrInvalidArgument
	}
	if err := ValidateProductVariantSourceIndexes(candidate); err != nil {
		return nil, intent, err
	}
	state, event := productvariant.Unassigned, productvariant.WithoutSKU
	if current.SKU != "" {
		state, event = productvariant.Assigned, productvariant.KeepSKU
	} else if candidate.SKU != "" {
		event = productvariant.AssignSKU
	}
	evidence := lifecycle.Evidence{
		productvariant.LiveIncarnation: lifecycle.Allowed,
		productvariant.VersionCurrent:  lifecycle.Allowed,
		productvariant.SKUUnchanged:    lifecycle.Allowed,
	}
	if claim != nil || len(atomicSKU) != 0 {
		evidence[productvariant.NamespaceClaimAvailable] = lifecycle.Allowed
	}
	switch productvariant.SKU().Evaluate(state, event, evidence).Outcome() {
	case lifecycle.Denied:
		return nil, intent, ErrConflict
	case lifecycle.Unevaluable:
		return nil, intent, ErrProjectionNotReady
	}
	next := *candidate
	next.Labels, next.Annotations = maps.Clone(candidate.Labels), maps.Clone(candidate.Annotations)
	next.Spec = bytes.Clone(candidate.Spec)
	next.Status, next.OwnerReferences = bytes.Clone(current.Status), bytes.Clone(current.OwnerReferences)
	if intent.Kind == ProductVariantMutationUpdate {
		if next.Status, err = WithdrawProductVariantResolution(current.Status); err != nil {
			return nil, intent, err
		}
	}
	next.Finalizers = slices.Clone(current.Finalizers)
	next.DeletionTimestamp = current.DeletionTimestamp
	next.TranslationTargetSource = current.TranslationTargetSource
	next.WriteFence, next.MutationIntent = current.WriteFence, bytes.Clone(current.MutationIntent)
	next.Generation = current.Generation
	if intent.Kind == ProductVariantMutationAttach {
		next.Spec = bytes.Clone(current.Spec)
	} else if !bytes.Equal(current.Spec, next.Spec) || current.Body != next.Body || current.SKU != next.SKU {
		next.Generation++
	}
	return &next, intent, nil
}

func requireUnchangedBoundProductVariantSelections(current, candidate *ProductVariant) error {
	changed, err := ProductVariantBoundSelectionsChanged(current, candidate)
	if err != nil {
		return err
	}
	if changed {
		return ErrProjectionNotReady
	}
	return nil
}

// ProductVariantBoundSelectionsChanged reports whether candidate changes the
// selections of a variant bound to a Product. Replacing a bound combination is
// not implemented, so admission rejects it rather than retrying it forever.
func ProductVariantBoundSelectionsChanged(current, candidate *ProductVariant) (bool, error) {
	if bytes.Equal(current.Spec, candidate.Spec) {
		return false, nil
	}
	bound, err := ProductVariantBoundProductUID(current.OwnerReferences)
	if err != nil {
		return false, err
	}
	if bound == "" {
		return false, nil
	}
	var previous, selected []catalog.ProductOptionKeyPair
	if len(current.Spec) != 0 {
		previous, err = catalog.DecodeProductVariantOptionKeyPairs(current.Spec)
		if err != nil {
			return false, ErrRepairRequired
		}
	}
	if len(candidate.Spec) != 0 {
		selected, err = catalog.DecodeProductVariantOptionKeyPairs(candidate.Spec)
		if err != nil {
			return false, ErrInvalidArgument
		}
	}
	before, err := catalog.EncodeProductVariantOptions(previous)
	if err != nil {
		return false, ErrRepairRequired
	}
	after, err := catalog.EncodeProductVariantOptions(selected)
	if err != nil {
		return false, ErrInvalidArgument
	}
	return !bytes.Equal(before.Bytes, after.Bytes), nil
}

func validateProductVariantSKUClaimEvidence(current, candidate *ProductVariant, intent ProductVariantMutationIntent, fence string, claim *ProductVariantSKUClaimEvidence) error {
	if current.SKU != "" || candidate.SKU == "" || claim.NamespaceUID == "" ||
		claim.NamespaceUID != current.TranslationTargetSource.NamespaceUID || claim.SKU != candidate.SKU ||
		claim.VariantUID != current.UID || !claim.CreationTimestamp.Equal(current.CreationTimestamp) ||
		claim.OperationID != intent.OperationID || claim.WriteFence != fence {
		return ErrConflict
	}
	return nil
}

func validateProductVariantFirstCombination(current, candidate *ProductVariant, intent ProductVariantMutationIntent, fence string, publication *productVariantCombinationPublication, sku *ProductVariantSKUClaimEvidence) error {
	if (publication.Assigned == nil && len(intent.OldClaimKeys) != 0) ||
		(!publication.Attaching && intent.Kind != ProductVariantMutationUpdate) ||
		(publication.Attaching && (intent.Kind != ProductVariantMutationAttach || sku != nil)) {
		return ErrProjectionNotReady
	}
	evidence, claim := publication.Parent, publication.Claim
	parent := evidence.Parent
	if parent == nil {
		return ErrInvalidArgument
	}
	if current.TranslationTargetSource.NamespaceUID == "" {
		return ErrRepairRequired
	}
	bound := intent.ParentUID
	if publication.Attaching {
		if err := ValidateProductVariantAttachment(current, intent); err != nil {
			return err
		}
	} else {
		var err error
		bound, err = ProductVariantBoundProductUID(current.OwnerReferences)
		if err != nil {
			return err
		}
		if bound == "" {
			return ErrProjectionNotReady
		}
		blocking, err := variantBlockingProduct(current, bound)
		if err != nil {
			return err
		}
		if !blocking {
			return ErrProjectionNotReady
		}
	}
	if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return ErrProjectionNotReady
	}
	if parent.UID != bound || parent.UID != intent.ParentUID || parent.Namespace != current.Namespace ||
		parent.Name != current.ProductRefName || parent.ResourceVersion == "" || parent.DeletionTimestamp != nil ||
		parent.TranslationTargetSource.NamespaceUID != current.TranslationTargetSource.NamespaceUID ||
		evidence.RelationEpoch == 0 || evidence.RelationEpoch != intent.ParentEpoch {
		return ErrConflict
	}
	_, compatibility, err := catalog.EncodeProductOptionsCompatibility(evidence.Options)
	if err != nil {
		return ErrRepairRequired
	}
	if compatibility != evidence.CompatibilityHash {
		return ErrConflict
	}
	previous, err := catalog.DecodeProductVariantOptionKeyPairs(current.Spec)
	if err != nil {
		return ErrRepairRequired
	}
	if publication.Qualifying != nil {
		proof := publication.Qualifying
		if publication.Attaching || publication.Assigned != nil || publication.Unassigned != nil ||
			len(previous) == 0 || !proof.SourceUnassigned {
			return ErrProjectionNotReady
		}
		canonical, err := catalog.EncodeProductVariantOptions(previous)
		if err != nil {
			return ErrRepairRequired
		}
		if proof.NamespaceUID != current.TranslationTargetSource.NamespaceUID || proof.ProductUID != parent.UID ||
			proof.VariantUID != current.UID || !proof.CreationTimestamp.Equal(current.CreationTimestamp) ||
			proof.ResourceVersion != current.ResourceVersion || proof.OperationID != intent.OperationID || proof.WriteFence != fence ||
			proof.Hash != canonical.Hash || canonical.Hash != claim.Hash || !bytes.Equal(canonical.Bytes, claim.CanonicalBytes) {
			return ErrConflict
		}
	} else if publication.Assigned != nil {
		assigned := publication.Assigned
		if publication.Attaching || publication.Unassigned != nil || len(previous) == 0 || !assigned.SourceAssigned {
			return ErrProjectionNotReady
		}
		canonical, err := catalog.EncodeProductVariantOptions(previous)
		if err != nil {
			return ErrRepairRequired
		}
		if canonical.Hash == claim.Hash {
			return ErrProjectionNotReady
		}
		old := assigned.Claim
		if assigned.ResourceVersion != current.ResourceVersion || assigned.OperationID != intent.OperationID || assigned.WriteFence != fence ||
			old.NamespaceUID != current.TranslationTargetSource.NamespaceUID || old.ProductUID != parent.UID ||
			old.VariantUID != current.UID || !old.CreationTimestamp.Equal(current.CreationTimestamp) ||
			old.OperationID == "" || old.WriteFence == "" || old.Hash != canonical.Hash || !bytes.Equal(old.CanonicalBytes, canonical.Bytes) ||
			!slices.Equal(intent.OldClaimKeys, []string{"combination:" + canonical.Hash}) {
			return ErrConflict
		}
	} else if publication.Unassigned != nil {
		absent := publication.Unassigned
		if publication.Attaching || len(previous) == 0 || !absent.SourceUnassigned {
			return ErrProjectionNotReady
		}
		offered, _, offeredErr := catalog.ResolveProductVariantOptionKeys(evidence.Options, previous)
		if offeredErr == nil && offered != nil {
			return ErrProjectionNotReady
		}
		canonical, err := catalog.EncodeProductVariantOptions(previous)
		if err != nil {
			return ErrRepairRequired
		}
		if absent.NamespaceUID != current.TranslationTargetSource.NamespaceUID || absent.ProductUID != parent.UID ||
			absent.VariantUID != current.UID || !absent.CreationTimestamp.Equal(current.CreationTimestamp) ||
			absent.ResourceVersion != current.ResourceVersion || absent.OperationID != intent.OperationID ||
			absent.WriteFence != fence || absent.Hash != canonical.Hash {
			return ErrConflict
		}
	} else if !publication.Attaching && len(previous) != 0 {
		return ErrProjectionNotReady
	}
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(candidate.Spec)
	if err != nil {
		return ErrInvalidArgument
	}
	canonical, _, err := catalog.ResolveProductVariantOptionKeys(evidence.Options, selected)
	if err != nil {
		return ErrConflict
	}
	if canonical == nil {
		return ErrProjectionNotReady
	}
	if claim.NamespaceUID != current.TranslationTargetSource.NamespaceUID || claim.ProductUID != parent.UID ||
		claim.VariantUID != current.UID || !claim.CreationTimestamp.Equal(current.CreationTimestamp) ||
		claim.OperationID != intent.OperationID || claim.WriteFence != fence ||
		claim.Hash != canonical.Hash || !bytes.Equal(claim.CanonicalBytes, canonical.Bytes) {
		return ErrConflict
	}
	keys := []string{"combination:" + canonical.Hash}
	if sku == nil {
		if candidate.SKU != current.SKU {
			return ErrProjectionNotReady
		}
	} else {
		if err := validateProductVariantSKUClaimEvidence(current, candidate, intent, fence, sku); err != nil {
			return err
		}
		keys = append(keys, "sku:"+candidate.SKU)
	}
	if !slices.Equal(intent.NewClaimKeys, keys) {
		return ErrConflict
	}
	return nil
}

func RequireUnresolvedProductVariantStatus(variant *ProductVariant) error {
	if variant == nil {
		return ErrInvalidArgument
	}
	if len(variant.Status) == 0 {
		return nil
	}
	var status map[string]json.RawMessage
	if err := json.Unmarshal(variant.Status, &status); err != nil || status == nil {
		return ErrRepairRequired
	}
	var conditions []catalog.Condition
	if err := json.Unmarshal(status["conditions"], &conditions); len(status["conditions"]) != 0 && err != nil {
		return ErrRepairRequired
	}
	for _, condition := range conditions {
		if condition.Status == catalog.ConditionTrue &&
			(condition.Type == catalog.ConditionReady || condition.Type == catalog.ConditionProductResolved || condition.Type == catalog.ConditionOptionsAccepted) {
			return ErrProjectionNotReady
		}
	}
	present := func(raw json.RawMessage) bool {
		return len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
	}
	if present(status["parentEvidence"]) {
		return ErrProjectionNotReady
	}
	if present(status["resolved"]) {
		var resolved map[string]json.RawMessage
		if err := json.Unmarshal(status["resolved"], &resolved); err != nil || resolved == nil {
			return ErrRepairRequired
		}
		if present(resolved["product"]) {
			return ErrProjectionNotReady
		}
		if present(resolved["selectedOptionsHash"]) {
			var hash string
			if err := json.Unmarshal(resolved["selectedOptionsHash"], &hash); err != nil {
				return ErrRepairRequired
			}
			if hash != "" {
				return ErrProjectionNotReady
			}
		}
	}
	return nil
}

// WithdrawProductVariantResolution returns status without the parent
// resolution an authored update invalidates: parent evidence, the resolved
// Product and selection hash, and positive Ready/ProductResolved/OptionsAccepted
// conditions, which become Unknown until the controller re-resolves. Foreign
// conditions and resolved leaves are preserved byte for byte.
func WithdrawProductVariantResolution(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var status map[string]json.RawMessage
	if err := json.Unmarshal(raw, &status); err != nil || status == nil {
		return nil, ErrRepairRequired
	}
	changed := false
	if _, ok := status["parentEvidence"]; ok {
		delete(status, "parentEvidence")
		changed = true
	}
	if leaves, ok := status["resolved"]; ok && !bytes.Equal(bytes.TrimSpace(leaves), []byte("null")) {
		var resolved map[string]json.RawMessage
		if err := json.Unmarshal(leaves, &resolved); err != nil || resolved == nil {
			return nil, ErrRepairRequired
		}
		_, product := resolved["product"]
		_, hash := resolved["selectedOptionsHash"]
		if product || hash {
			delete(resolved, "product")
			delete(resolved, "selectedOptionsHash")
			encoded, err := json.Marshal(resolved)
			if err != nil {
				return nil, err
			}
			status["resolved"] = encoded
			changed = true
		}
	}
	if len(status["conditions"]) != 0 {
		var conditions []map[string]json.RawMessage
		if err := json.Unmarshal(status["conditions"], &conditions); err != nil {
			return nil, ErrRepairRequired
		}
		withdrawn := false
		for _, condition := range conditions {
			var kind, value string
			if json.Unmarshal(condition["type"], &kind) != nil || json.Unmarshal(condition["status"], &value) != nil {
				return nil, ErrRepairRequired
			}
			if value != string(catalog.ConditionTrue) || (kind != string(catalog.ConditionReady) &&
				kind != string(catalog.ConditionProductResolved) && kind != string(catalog.ConditionOptionsAccepted)) {
				continue
			}
			condition["status"] = json.RawMessage(`"` + string(catalog.ConditionUnknown) + `"`)
			condition["reason"] = json.RawMessage(`"SourceUpdated"`)
			delete(condition, "message")
			withdrawn = true
		}
		if withdrawn {
			encoded, err := json.Marshal(conditions)
			if err != nil {
				return nil, err
			}
			status["conditions"] = encoded
			changed = true
		}
	}
	if !changed {
		return bytes.Clone(raw), nil
	}
	return json.Marshal(status)
}

func ProductVariantAuthoringSupported(store Datastore) bool {
	for {
		instrumented, ok := store.(*InstrumentedDatastore)
		if !ok {
			break
		}
		store = instrumented.next
	}
	_, lifecycle := store.(ProductVariantLifecycleStore)
	if gate, ok := store.(ProductVariantAuthoringGate); ok && !gate.ProductVariantAuthoringReady() {
		return false
	}
	return lifecycle
}

// ProductVariantAuthoringGate lets a backend implement the guarded stores
// before every authoring intent is supported, without enabling the path early.
type ProductVariantAuthoringGate interface {
	ProductVariantAuthoringReady() bool
}

func ValidateProductVariantProductBinding(current *ProductVariant, parentUID string) error {
	if current == nil {
		return ErrInvalidArgument
	}
	var references []catalog.OwnerReference
	if len(current.OwnerReferences) != 0 && json.Unmarshal(current.OwnerReferences, &references) != nil {
		return ErrRepairRequired
	}
	found := false
	for _, owner := range references {
		if owner.Kind != "Product" {
			continue
		}
		if found || owner.UID != parentUID || !owner.BlockOwnerDeletion ||
			owner.Name != current.ProductRefName || owner.APIVersion != "catalog.gitstore.dev/v1beta1" {
			return ErrRepairRequired
		}
		found = true
	}
	if found != (parentUID != "") {
		return ErrRepairRequired
	}
	return nil
}

func ValidateProductVariantAttachment(variant *ProductVariant, intent ProductVariantMutationIntent) error {
	if variant == nil || intent.Kind != ProductVariantMutationAttach || intent.ParentUID == "" || intent.ParentEpoch == 0 {
		return ErrInvalidArgument
	}
	if variant.DeletionTimestamp != nil {
		return ErrConflict
	}
	var owners []catalog.OwnerReference
	if len(variant.OwnerReferences) != 0 && json.Unmarshal(variant.OwnerReferences, &owners) != nil {
		return ErrRepairRequired
	}
	for _, owner := range owners {
		if owner.Kind == "Product" {
			return ErrConflict
		}
	}
	if err := RequireUnresolvedProductVariantStatus(variant); err != nil {
		return err
	}
	digest, err := ProductVariantMutationDigest(variant)
	if err != nil {
		return err
	}
	if intent.CandidateDigest != digest {
		return ErrConflict
	}
	return nil
}

// Adapters must obtain current parent authority and hold domain guards before
// publishing this image. Preparation does not close tokens or advertise readiness.
func PrepareProductVariantAttachment(current, candidate *ProductVariant, parent *Product, expectedVersion, fence string) (*ProductVariant, error) {
	if parent == nil {
		return nil, ErrInvalidArgument
	}
	next, intent, err := PrepareProductVariantMutationCommit(current, candidate, expectedVersion, fence)
	if err != nil {
		return nil, err
	}
	next.OwnerReferences, err = PrepareProductVariantAttachmentOwners(current, parent, intent)
	if err != nil {
		return nil, err
	}
	return next, nil
}

// Adapters supply fresh complete parent/claim evidence under held domain guards.
// Attachment binds existing authored selections, not a new authored image.
func PrepareProductVariantAttachmentWithCombination(current, candidate *ProductVariant, parent ProductVariantParentOptionsEvidence, claim ProductVariantCombinationClaimEvidence, expectedVersion, fence string) (*ProductVariant, error) {
	next, intent, err := prepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, nil,
		&productVariantCombinationPublication{Parent: parent, Claim: claim, Attaching: true})
	if err != nil {
		return nil, err
	}
	next.OwnerReferences, err = PrepareProductVariantAttachmentOwners(current, parent.Parent, intent)
	if err != nil {
		return nil, err
	}
	return next, nil
}

func PrepareProductVariantAttachmentOwners(current *ProductVariant, parent *Product, intent ProductVariantMutationIntent) (json.RawMessage, error) {
	if parent == nil {
		return nil, ErrInvalidArgument
	}
	if err := ValidateProductVariantAttachment(current, intent); err != nil {
		return nil, err
	}
	if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return nil, ErrProjectionNotReady
	}
	if current.TranslationTargetSource.NamespaceUID == "" {
		return nil, ErrRepairRequired
	}
	if parent.UID != intent.ParentUID || parent.Namespace != current.Namespace || parent.Name != current.ProductRefName ||
		parent.TranslationTargetSource.NamespaceUID != current.TranslationTargetSource.NamespaceUID || parent.DeletionTimestamp != nil {
		return nil, ErrConflict
	}
	var owners []json.RawMessage
	if len(current.OwnerReferences) != 0 && json.Unmarshal(current.OwnerReferences, &owners) != nil {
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

func CheckProductVariantMutation(variant *ProductVariant, identity ProductVariantIdentity, expectedVersion, fence string) error {
	if err := checkProductVariantIdentity(variant, identity); err != nil {
		return err
	}
	if variant.ResourceVersion != expectedVersion || fence == "" || variant.WriteFence != fence || len(variant.MutationIntent) == 0 {
		return ErrConflict
	}
	intent, err := DecodeProductVariantMutationIntent(variant.MutationIntent)
	if err != nil {
		return err
	}
	if intent.Identity != identity || (expectedVersion != intent.ExpectedResourceVersion && expectedVersion != intent.NextResourceVersion) {
		return ErrRepairRequired
	}
	return nil
}

// Closing the authoritative token precedes releasing any claim or parent head.
func CloseProductVariantUnstartedMutation(variant *ProductVariant, closure ProductVariantUnstartedMutationClosure) (bool, error) {
	if err := closure.Validate(); err != nil {
		return false, err
	}
	if err := checkProductVariantIdentity(variant, closure.Identity); err != nil {
		return false, err
	}
	if variant.TranslationTargetSource.NamespaceUID != closure.NamespaceUID ||
		!variant.CreationTimestamp.Equal(closure.CreationTimestamp) || variant.ResourceVersion != closure.ResourceVersion ||
		len(variant.MutationIntent) != 0 {
		return false, ErrConflict
	}
	if variant.WriteFence == closure.RevocationFence {
		return false, nil
	}
	if variant.WriteFence != closure.BeforeWriteFence {
		return false, ErrConflict
	}
	variant.WriteFence = closure.RevocationFence
	return true, nil
}

// Closing the authoritative token precedes releasing any claim or parent head.
func CloseProductVariantMutation(variant *ProductVariant, identity ProductVariantIdentity, expectedVersion, fence, nextFence string, committed bool) error {
	if err := CheckProductVariantMutation(variant, identity, expectedVersion, fence); err != nil {
		return err
	}
	if nextFence == "" || nextFence == fence {
		return ErrInvalidArgument
	}
	intent, err := DecodeProductVariantMutationIntent(variant.MutationIntent)
	if err != nil {
		return err
	}
	provedVersion := intent.ExpectedResourceVersion
	if committed {
		if intent.Kind == ProductVariantMutationRemove {
			return ErrRepairRequired
		}
		provedVersion = intent.NextResourceVersion
	}
	if variant.ResourceVersion != provedVersion {
		return ErrRepairRequired
	}
	variant.WriteFence, variant.MutationIntent = nextFence, nil
	return nil
}

type ProductVariantStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition
	Resolved            json.RawMessage                  // nil preserves; null clears lifecycle-owned leaves only
	Pricing             *ProductVariantPricingResult     `json:"-"`
	Parent              *ProductVariantParentObservation `json:"-"`
	parentQualification *productVariantParentStatusQualification
}

// ProductVariantPricingResult is API-owned, never controller-authored. The
// digest binds even a failed validation to the exact stored source snapshot.
type ProductVariantPricingResult struct {
	SpecDigest [sha256.Size]byte
	Condition  catalog.Condition
	Evidence   *catalog.ProductVariantPricingEvidence
	PriceSet   *catalog.ResolvedPriceSetDefinition
}

func mergeVariantPricing(status map[string]json.RawMessage, variant *ProductVariant, result *ProductVariantPricingResult) error {
	if result == nil {
		return nil
	}
	if result.SpecDigest != sha256.Sum256(variant.Spec) {
		return ErrConflict
	}
	condition := result.Condition
	if condition.Type != catalog.ConditionPricingAccepted || condition.ObservedGeneration != variant.Generation {
		return ErrInvalidArgument
	}
	switch condition.Status {
	case catalog.ConditionTrue:
		evidence := result.Evidence
		if evidence == nil || evidence.VariantUID != variant.UID || evidence.PricingDigest == "" ||
			evidence.ProfileID == "" || evidence.ProfileDigest == "" || evidence.CheckedExpressions < 0 ||
			evidence.CheckedExpressions > math.MaxInt32 {
			return ErrInvalidArgument
		}
		if summary := result.PriceSet; summary != nil &&
			(summary.Hash != evidence.PricingDigest || int64(summary.CompiledExpressions) != int64(evidence.CheckedExpressions)) {
			return ErrInvalidArgument
		}
	case catalog.ConditionFalse:
		if result.Evidence != nil || result.PriceSet != nil {
			return ErrInvalidArgument
		}
	default:
		return ErrInvalidArgument
	}
	conditions, err := mergeVariantConditions(status["conditions"], []catalog.Condition{condition},
		func(kind string) bool { return kind == catalog.ConditionPricingAccepted })
	if err != nil {
		return err
	}
	status["conditions"] = conditions
	if result.Evidence == nil {
		delete(status, "pricingEvidence")
	} else {
		status["pricingEvidence"], err = json.Marshal(result.Evidence)
		if err != nil {
			return err
		}
	}
	raw := bytes.TrimSpace(status["resolved"])
	if result.PriceSet == nil && (len(raw) == 0 || bytes.Equal(raw, []byte("null"))) {
		return nil
	}
	resolved := make(map[string]json.RawMessage)
	if len(raw) != 0 && !bytes.Equal(raw, []byte("null")) {
		if json.Unmarshal(raw, &resolved) != nil || resolved == nil {
			return ErrRepairRequired
		}
	}
	if result.PriceSet == nil {
		delete(resolved, "priceSet")
	} else {
		resolved["priceSet"], err = json.Marshal(result.PriceSet)
		if err != nil {
			return err
		}
	}
	status["resolved"], err = json.Marshal(resolved)
	return err
}

func variantLifecycleCondition(kind string) bool {
	return kind == catalog.ConditionProductResolved || kind == catalog.ConditionOptionsAccepted || kind == catalog.ConditionReady
}

func variantStatusObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(raw) == 0 {
		return make(map[string]json.RawMessage), nil
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil || object == nil {
		return nil, ErrRepairRequired
	}
	return object, nil
}

func sameVariantJSON(left, right []byte) bool {
	decode := func(raw []byte) (any, error) {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var value any
		err := decoder.Decode(&value)
		return value, err
	}
	before, err := decode(left)
	if err != nil {
		return false
	}
	after, err := decode(right)
	return err == nil && reflect.DeepEqual(before, after)
}

func mergeVariantConditions(before json.RawMessage, proposed []catalog.Condition, owns func(string) bool) (json.RawMessage, error) {
	updates := make(map[string]catalog.Condition, len(proposed))
	for _, condition := range proposed {
		if !owns(condition.Type) ||
			(condition.Status != catalog.ConditionTrue && condition.Status != catalog.ConditionFalse && condition.Status != catalog.ConditionUnknown) {
			return nil, ErrInvalidArgument
		}
		if _, exists := updates[condition.Type]; exists {
			return nil, ErrInvalidArgument
		}
		updates[condition.Type] = condition
	}
	var existing []json.RawMessage
	if len(before) != 0 {
		if err := json.Unmarshal(before, &existing); err != nil {
			return nil, ErrRepairRequired
		}
	}
	merged := make([]json.RawMessage, 0, len(existing))
	seen := make(map[string]bool, len(existing))
	for _, raw := range existing {
		var previous catalog.Condition
		if err := json.Unmarshal(raw, &previous); err != nil || previous.Type == "" || seen[previous.Type] {
			return nil, ErrRepairRequired
		}
		seen[previous.Type] = true
		if !owns(previous.Type) {
			merged = append(merged, raw)
			continue
		}
		if replacement, ok := updates[previous.Type]; ok {
			if replacement.Status == previous.Status {
				replacement.LastTransitionTime = previous.LastTransitionTime
			}
			if replacement == previous {
				merged = append(merged, raw)
			} else {
				updated, err := json.Marshal(replacement)
				if err != nil {
					return nil, err
				}
				merged = append(merged, updated)
			}
			delete(updates, previous.Type)
		}
	}
	for _, condition := range proposed {
		if _, remaining := updates[condition.Type]; remaining {
			raw, err := json.Marshal(condition)
			if err != nil {
				return nil, err
			}
			merged = append(merged, raw)
		}
	}
	return json.Marshal(merged)
}

func mergeVariantResolved(status map[string]json.RawMessage, patch json.RawMessage) error {
	if len(patch) == 0 {
		return nil
	}
	resolved := make(map[string]json.RawMessage)
	if raw := status["resolved"]; len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		var err error
		resolved, err = variantStatusObject(raw)
		if err != nil {
			return err
		}
	}
	var updates map[string]json.RawMessage
	if err := json.Unmarshal(patch, &updates); err != nil {
		return ErrInvalidArgument
	}
	for key := range updates {
		if key != "product" && key != "selectedOptionsHash" {
			return ErrInvalidArgument
		}
	}
	changed := false
	remove := func(key string) {
		if _, exists := resolved[key]; exists {
			delete(resolved, key)
			changed = true
		}
	}
	if updates == nil {
		remove("product")
		remove("selectedOptionsHash")
		delete(status, "parentEvidence")
	}
	for key, raw := range updates {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			remove(key)
			continue
		}
		if key == "product" {
			var product catalog.ResolvedProductRef
			if err := json.Unmarshal(raw, &product); err != nil || product.UID == "" || product.Name == "" {
				return ErrInvalidArgument
			}
		} else {
			var hash string
			if err := json.Unmarshal(raw, &hash); err != nil {
				return ErrInvalidArgument
			}
		}
		if previous, exists := resolved[key]; !exists || !sameVariantJSON(previous, raw) {
			resolved[key] = raw
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if len(resolved) == 0 {
		delete(status, "resolved")
		return nil
	}
	raw, err := json.Marshal(resolved)
	if err != nil {
		return err
	}
	status["resolved"] = raw
	return nil
}

// Parent proof is checked by the guarded persistence adapter. Pricing is
// supplied separately by the API; admission and foreign status stay untouched.
func ApplyProductVariantStatusPatch(variant *ProductVariant, identity ProductVariantIdentity, patch ProductVariantStatusPatch) (bool, error) {
	if err := checkProductVariantIdentity(variant, identity); err != nil {
		return false, err
	}
	if variant.ResourceVersion != patch.ResourceVersion {
		return false, ErrConflict
	}
	status, err := variantStatusObject(variant.Status)
	if err != nil {
		return false, err
	}
	before, err := json.Marshal(status)
	if err != nil {
		return false, err
	}
	if patch.ObservedGeneration != nil {
		if *patch.ObservedGeneration < 0 || *patch.ObservedGeneration > variant.Generation {
			return false, ErrInvalidArgument
		}
		if _, exists := status["observedGeneration"]; exists || *patch.ObservedGeneration != 0 {
			status["observedGeneration"], _ = json.Marshal(*patch.ObservedGeneration)
		}
	}
	if patch.LastAppliedRevision != nil {
		if _, exists := status["lastAppliedRevision"]; exists || *patch.LastAppliedRevision != "" {
			status["lastAppliedRevision"], _ = json.Marshal(*patch.LastAppliedRevision)
		}
	}
	if patch.Conditions != nil {
		raw, err := mergeVariantConditions(status["conditions"], patch.Conditions, variantLifecycleCondition)
		if err != nil {
			return false, err
		}
		before := bytes.TrimSpace(status["conditions"])
		if !bytes.Equal(raw, []byte("[]")) || (len(before) != 0 && !bytes.Equal(before, []byte("null"))) {
			status["conditions"] = raw
		}
	}
	if err := mergeVariantResolved(status, patch.Resolved); err != nil {
		return false, err
	}
	if err := mergeVariantPricing(status, variant, patch.Pricing); err != nil {
		return false, err
	}
	if err := mergeQualifiedVariantParentStatus(status, variant, patch); err != nil {
		return false, err
	}
	after, err := json.Marshal(status)
	if err != nil {
		return false, err
	}
	if sameVariantJSON(before, after) {
		return false, nil
	}
	variant.Status = after
	AdvanceProductVariantSystemVersion(variant)
	return true, nil
}

// ApplyProductVariantTermination merges visible lifecycle state. Its persistence
// caller must still verify the current operation token and dependency guards.
func ApplyProductVariantTermination(variant *ProductVariant, identity ProductVariantIdentity, expectedVersion string, at time.Time) (bool, error) {
	if err := checkProductVariantIdentity(variant, identity); err != nil {
		return false, err
	}
	if variant.ResourceVersion != expectedVersion {
		return false, ErrConflict
	}
	if at.IsZero() {
		return false, ErrInvalidArgument
	}
	status, err := variantStatusObject(variant.Status)
	if err != nil {
		return false, err
	}
	owns := func(kind string) bool {
		return kind == catalog.ConditionReady || kind == catalog.ConditionTerminating
	}
	conditions, err := mergeVariantConditions(status["conditions"], []catalog.Condition{
		{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, Reason: "Terminating", LastTransitionTime: at.UTC()},
		{Type: catalog.ConditionTerminating, Status: catalog.ConditionTrue, Reason: "DeletionRequested", LastTransitionTime: at.UTC()},
	}, owns)
	if err != nil {
		return false, err
	}
	before, err := json.Marshal(status)
	if err != nil {
		return false, err
	}
	status["conditions"] = conditions
	after, err := json.Marshal(status)
	if err != nil {
		return false, err
	}
	hasFinalizer := slices.Contains(variant.Finalizers, ProductVariantForegroundDeletionFinalizer)
	if variant.DeletionTimestamp != nil && hasFinalizer && sameVariantJSON(before, after) {
		return false, nil
	}
	next := *variant
	if next.DeletionTimestamp == nil {
		when := at.UTC()
		next.DeletionTimestamp = &when
	}
	if !hasFinalizer {
		next.Finalizers = append(slices.Clone(variant.Finalizers), ProductVariantForegroundDeletionFinalizer)
	}
	next.Status = after
	AdvanceProductVariantSystemVersion(&next)
	*variant = next
	return true, nil
}
