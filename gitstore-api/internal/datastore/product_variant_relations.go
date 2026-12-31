// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"encoding/json"
	"math"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
)

type ProductVariantRelationPhase string

const (
	ProductVariantRelationStable      ProductVariantRelationPhase = "STABLE"
	ProductVariantRelationUpdating    ProductVariantRelationPhase = "UPDATING"
	ProductVariantRelationTerminating ProductVariantRelationPhase = "TERMINATING"
	ProductVariantRelationRemoved     ProductVariantRelationPhase = "REMOVED"
	ProductVariantRelationServing                                 = "SERVING"
)

type ProductVariantRelationKey struct {
	NamespaceUID string `json:"namespaceUID"`
	ProductUID   string `json:"productUID"`
}

type ProductVariantRelationHead struct {
	Key             ProductVariantRelationKey
	Epoch           uint64
	Phase           ProductVariantRelationPhase
	BlockingCount   int64
	OperationID     string
	Intent          json.RawMessage
	ResourceVersion string
	CoverageEpoch   string
	CoveragePhase   string
}

type ProductVariantRelationIntent struct {
	Mutation              ProductVariantMutationIntent `json:"mutation"`
	ParentResourceVersion string                       `json:"parentResourceVersion"`
	BlockingDelta         int64                        `json:"blockingDelta"`
	BlockingCountBefore   int64                        `json:"blockingCountBefore"`
	VariantWriteFence     string                       `json:"variantWriteFence,omitempty"`
	WasBlocking           bool                         `json:"wasBlocking,omitempty"`
	ParentTerminating     bool                         `json:"parentTerminating,omitempty"`
}

// Persistence supplies fresh retained authority, including the retirement flag
// and physical discovery closure. A normal source DTO or row absence is not proof.
type ProductVariantRetirementEvidence struct {
	Source          *ProductVariant
	Retired         bool
	DiscoveryClosed bool
}

func ProductVariantRelationBlocksDeletion(head *ProductVariantRelationHead) bool {
	return head == nil || (head.Phase != ProductVariantRelationStable && head.Phase != ProductVariantRelationTerminating) ||
		len(head.Intent) != 0 || head.OperationID != "" ||
		head.BlockingCount != 0 || head.CoveragePhase != ProductVariantRelationServing || head.CoverageEpoch == ""
}

func checkVariantRelation(head *ProductVariantRelationHead, key ProductVariantRelationKey, epoch uint64) error {
	if head == nil || key.NamespaceUID == "" || key.ProductUID == "" || head.Key != key || head.Epoch != epoch {
		return ErrConflict
	}
	if head.Epoch == 0 || head.Epoch > math.MaxInt64 || head.BlockingCount < 0 || head.ResourceVersion == "" {
		return ErrRepairRequired
	}
	return nil
}

func encodeVariantRelationIntent(intent ProductVariantRelationIntent) (json.RawMessage, error) {
	mutation, err := EncodeProductVariantMutationIntent(intent.Mutation)
	if err != nil {
		return nil, err
	}
	if intent.ParentResourceVersion == "" || intent.Mutation.ParentUID == "" || intent.BlockingCountBefore < 0 {
		return nil, ErrInvalidArgument
	}
	if (intent.Mutation.Kind == ProductVariantMutationCreate || intent.Mutation.Kind == ProductVariantMutationUpdate || intent.Mutation.Kind == ProductVariantMutationAttach) &&
		(intent.Mutation.CandidateDigest == "" || intent.ParentTerminating) {
		return nil, ErrInvalidArgument
	}
	delta := int64(0)
	switch intent.Mutation.Kind {
	case ProductVariantMutationCreate, ProductVariantMutationAttach:
		delta = 1
	case ProductVariantMutationRemove:
		delta = -1
	}
	if intent.BlockingDelta != delta || (delta < 0 && intent.BlockingCountBefore == 0) ||
		(delta > 0 && intent.BlockingCountBefore == math.MaxInt64) {
		return nil, ErrInvalidArgument
	}
	remaining := MaxProductVariantIntentBytes - len(mutation)
	if len(intent.ParentResourceVersion) > remaining || len(intent.VariantWriteFence) > remaining-len(intent.ParentResourceVersion) {
		return nil, ErrInvalidArgument
	}
	raw, err := json.Marshal(intent)
	if err != nil || len(raw) > MaxProductVariantIntentBytes {
		return nil, ErrInvalidArgument
	}
	return raw, nil
}

func DecodeProductVariantRelationIntent(head *ProductVariantRelationHead, key ProductVariantRelationKey, epoch uint64, operationID string) (ProductVariantRelationIntent, error) {
	var intent ProductVariantRelationIntent
	if err := checkVariantRelation(head, key, epoch); err != nil {
		return intent, err
	}
	if head.Phase != ProductVariantRelationUpdating || operationID == "" || head.OperationID != operationID {
		return intent, ErrConflict
	}
	if len(head.Intent) == 0 || len(head.Intent) > MaxProductVariantIntentBytes || !json.Valid(head.Intent) {
		return intent, ErrRepairRequired
	}
	decoder := json.NewDecoder(bytes.NewReader(head.Intent))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&intent); err != nil {
		return intent, ErrRepairRequired
	}
	if _, err := encodeVariantRelationIntent(intent); err != nil ||
		intent.Mutation.OperationID != operationID || intent.Mutation.ParentUID != key.ProductUID ||
		intent.Mutation.ParentEpoch != epoch || intent.ParentResourceVersion != head.ResourceVersion ||
		intent.BlockingCountBefore != head.BlockingCount {
		return intent, ErrRepairRequired
	}
	return intent, nil
}

func ReserveProductVariantRelation(head *ProductVariantRelationHead, key ProductVariantRelationKey, expectedEpoch uint64, intent ProductVariantRelationIntent) error {
	if err := checkVariantRelation(head, key, expectedEpoch); err != nil {
		return err
	}
	cleanup := intent.Mutation.Kind == ProductVariantMutationStatus || intent.Mutation.Kind == ProductVariantMutationTerminate ||
		intent.Mutation.Kind == ProductVariantMutationRemove
	if (head.Phase != ProductVariantRelationStable && !(head.Phase == ProductVariantRelationTerminating && cleanup)) ||
		len(head.Intent) != 0 || head.OperationID != "" ||
		intent.ParentResourceVersion != head.ResourceVersion || intent.Mutation.ParentUID != key.ProductUID {
		return ErrConflict
	}
	if head.Epoch == math.MaxInt64 || (intent.BlockingDelta > 0 && head.BlockingCount == math.MaxInt64) {
		return ErrRepairRequired
	}
	if intent.Mutation.ParentEpoch != head.Epoch+1 || intent.VariantWriteFence != "" || intent.WasBlocking || intent.ParentTerminating {
		return ErrInvalidArgument
	}
	intent.BlockingCountBefore = head.BlockingCount
	intent.ParentTerminating = head.Phase == ProductVariantRelationTerminating
	raw, err := encodeVariantRelationIntent(intent)
	if err != nil {
		return err
	}
	head.Epoch++
	head.Phase, head.OperationID, head.Intent = ProductVariantRelationUpdating, intent.Mutation.OperationID, raw
	return nil
}

func variantBlockingProduct(variant *ProductVariant, parentUID string) (bool, error) {
	var owners []catalog.OwnerReference
	if len(variant.OwnerReferences) != 0 {
		if err := json.Unmarshal(variant.OwnerReferences, &owners); err != nil {
			return false, ErrRepairRequired
		}
	}
	found, blocking := false, false
	for _, owner := range owners {
		if owner.Kind != "Product" {
			continue
		}
		if found || owner.UID != parentUID {
			return false, ErrConflict
		}
		found, blocking = true, owner.BlockOwnerDeletion
	}
	return blocking, nil
}

func BindProductVariantRelation(head *ProductVariantRelationHead, key ProductVariantRelationKey, epoch uint64, operationID string, variant *ProductVariant) error {
	intent, err := DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return err
	}
	if err := checkProductVariantIdentity(variant, intent.Mutation.Identity); err != nil {
		return err
	}
	if variant.TranslationTargetSource.NamespaceUID == "" {
		return ErrRepairRequired
	}
	if variant.TranslationTargetSource.NamespaceUID != key.NamespaceUID {
		return ErrConflict
	}
	if variant.ResourceVersion != intent.Mutation.ExpectedResourceVersion {
		return ErrRepairRequired
	}
	if err := CheckProductVariantMutation(variant, intent.Mutation.Identity, variant.ResourceVersion, variant.WriteFence); err != nil {
		return err
	}
	actual, err := DecodeProductVariantMutationIntent(variant.MutationIntent)
	if err != nil {
		return err
	}
	expectedRaw, err := EncodeProductVariantMutationIntent(intent.Mutation)
	if err != nil {
		return err
	}
	actualRaw, err := EncodeProductVariantMutationIntent(actual)
	if err != nil || !bytes.Equal(expectedRaw, actualRaw) {
		return ErrConflict
	}
	blocking, err := variantBlockingProduct(variant, key.ProductUID)
	if err != nil {
		return err
	}
	if (intent.BlockingDelta > 0 && blocking) || (intent.BlockingDelta < 0 && !blocking) {
		return ErrConflict
	}
	if intent.VariantWriteFence != "" {
		if intent.VariantWriteFence != variant.WriteFence || intent.WasBlocking != blocking {
			return ErrConflict
		}
		return nil
	}
	intent.VariantWriteFence, intent.WasBlocking = variant.WriteFence, blocking
	raw, err := encodeVariantRelationIntent(intent)
	if err != nil {
		return err
	}
	head.Intent = raw
	return nil
}

// Persistence must obtain variant from current authority, not a cached DTO,
// and condition the head write on this exact operation/epoch/snapshot.
func FinishProductVariantRelation(head *ProductVariantRelationHead, key ProductVariantRelationKey, epoch uint64, operationID string, variant *ProductVariant, committed bool) error {
	return finishProductVariantRelation(head, key, epoch, operationID, variant, committed, false)
}

func ValidateProductVariantRetirementEvidence(evidence *ProductVariantRetirementEvidence) error {
	if evidence == nil || evidence.Source == nil || !evidence.Retired || !evidence.DiscoveryClosed ||
		evidence.Source.DeletionTimestamp == nil || evidence.Source.WriteFence == "" || len(evidence.Source.MutationIntent) != 0 {
		return ErrRepairRequired
	}
	for _, finalizer := range evidence.Source.Finalizers {
		if finalizer != ProductVariantForegroundDeletionFinalizer {
			return ErrRepairRequired
		}
	}
	return nil
}

func FinishProductVariantRelationRetirement(head *ProductVariantRelationHead, key ProductVariantRelationKey, epoch uint64, operationID string, evidence *ProductVariantRetirementEvidence) error {
	if err := ValidateProductVariantRetirementEvidence(evidence); err != nil {
		return err
	}
	intent, err := DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return err
	}
	if intent.Mutation.Kind != ProductVariantMutationRemove || !intent.WasBlocking {
		return ErrRepairRequired
	}
	return finishProductVariantRelation(head, key, epoch, operationID, evidence.Source, true, true)
}

func finishProductVariantRelation(head *ProductVariantRelationHead, key ProductVariantRelationKey, epoch uint64, operationID string, variant *ProductVariant, committed, retired bool) error {
	intent, err := DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return err
	}
	if variant == nil || intent.VariantWriteFence == "" {
		return ErrRepairRequired
	}
	if err := checkProductVariantIdentity(variant, intent.Mutation.Identity); err != nil {
		return err
	}
	if variant.TranslationTargetSource.NamespaceUID == "" {
		return ErrRepairRequired
	}
	if variant.TranslationTargetSource.NamespaceUID != key.NamespaceUID {
		return ErrConflict
	}
	if len(variant.MutationIntent) != 0 || variant.WriteFence == "" || variant.WriteFence == intent.VariantWriteFence {
		return ErrRepairRequired
	}
	expectedVersion := intent.Mutation.ExpectedResourceVersion
	if committed {
		if intent.Mutation.Kind == ProductVariantMutationRemove && !retired {
			return ErrRepairRequired // Removal needs durable retirement evidence, not row absence.
		}
		if intent.Mutation.Kind != ProductVariantMutationRemove {
			expectedVersion = intent.Mutation.NextResourceVersion
		}
	}
	if variant.ResourceVersion != expectedVersion {
		return ErrRepairRequired
	}
	if committed && (intent.Mutation.Kind == ProductVariantMutationCreate || intent.Mutation.Kind == ProductVariantMutationUpdate || intent.Mutation.Kind == ProductVariantMutationAttach) {
		digest, err := ProductVariantMutationDigest(variant)
		if err != nil || digest != intent.Mutation.CandidateDigest {
			return ErrRepairRequired
		}
	}
	blocking, err := variantBlockingProduct(variant, key.ProductUID)
	if err != nil {
		return err
	}
	expectedBlocking := intent.WasBlocking
	if committed && intent.BlockingDelta > 0 {
		expectedBlocking = true
	}
	if blocking != expectedBlocking {
		return ErrRepairRequired
	}
	if committed {
		head.BlockingCount += intent.BlockingDelta
	}
	head.Phase, head.OperationID, head.Intent = ProductVariantRelationStable, "", nil
	if intent.ParentTerminating {
		head.Phase = ProductVariantRelationTerminating
	}
	return nil
}
