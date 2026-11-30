// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/lifecycle"
	"github.com/gitstore-dev/gitstore/lifecycle/productvariant"
	"github.com/google/uuid"
	gomemdb "github.com/hashicorp/go-memdb"
)

func cloneVariantMutation(variant *datastore.ProductVariant) *datastore.ProductVariant {
	copy := cloneProductVariant(variant)
	copy.WriteFence = variant.WriteFence
	copy.MutationIntent = bytes.Clone(variant.MutationIntent)
	copy.TranslationTargetSource = variant.TranslationTargetSource
	return copy
}

func variantForMutation(txn *gomemdb.Txn, identity datastore.ProductVariantIdentity) (*datastore.ProductVariant, error) {
	raw, err := txn.First("product_variant", "id", identity.UID)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	variant := raw.(*datastore.ProductVariant)
	if variant.Namespace != identity.Namespace || variant.Name != identity.Name {
		return nil, datastore.ErrConflict
	}
	return cloneVariantMutation(variant), nil
}

func variantMutationParentsActive(txn *gomemdb.Txn, variant *datastore.ProductVariant) error {
	return variantMutationParentsState(txn, variant, false)
}

func variantMutationParentsState(txn *gomemdb.Txn, variant *datastore.ProductVariant, allowTerminatingRepository bool) error {
	namespace, err := txn.First("namespaces", "name", variant.Namespace)
	if err != nil {
		return err
	}
	if namespace == nil {
		return datastore.ErrNotFound
	}
	if variant.TranslationTargetSource.NamespaceUID == "" {
		return datastore.ErrRepairRequired
	}
	if source := variant.TranslationTargetSource.NamespaceUID; source != namespace.(*datastore.Namespace).UID {
		return datastore.ErrConflict
	}
	if err := datastore.ValidateProductVariantSourceIndexes(variant); err != nil {
		return datastore.ErrRepairRequired
	}
	return catalogParentsState(txn, variant.Namespace, variant.RepositoryID, allowTerminatingRepository)
}

// The absent-parent branch does not fabricate a head or parent UID.
func requireUnattachedVariant(txn *gomemdb.Txn, variant *datastore.ProductVariant) error {
	var owners []catalog.OwnerReference
	if len(variant.OwnerReferences) != 0 {
		if err := json.Unmarshal(variant.OwnerReferences, &owners); err != nil {
			return datastore.ErrRepairRequired
		}
	}
	for _, owner := range owners {
		if owner.Kind == "Product" {
			return datastore.ErrProjectionNotReady
		}
	}
	var status struct {
		ParentEvidence json.RawMessage `json:"parentEvidence"`
		Resolved       json.RawMessage `json:"resolved"`
	}
	if len(variant.Status) != 0 {
		if err := json.Unmarshal(variant.Status, &status); err != nil {
			return datastore.ErrRepairRequired
		}
	}
	present := func(raw json.RawMessage) bool {
		return len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
	}
	if present(status.ParentEvidence) {
		return datastore.ErrProjectionNotReady
	}
	if present(status.Resolved) {
		var resolved map[string]json.RawMessage
		if err := json.Unmarshal(status.Resolved, &resolved); err != nil {
			return datastore.ErrRepairRequired
		}
		if present(resolved["product"]) {
			return datastore.ErrProjectionNotReady
		}
	}
	parent, err := txn.First("product", "name_namespace", variant.Namespace, variant.ProductRefName)
	if err != nil {
		return err
	}
	if parent != nil {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (m *memdbDatastore) GetProductVariantMutation(ctx context.Context, identity datastore.ProductVariantIdentity) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	return variantForMutation(txn, identity)
}

func guardVariantStatusRelation(txn *gomemdb.Txn, variant *datastore.ProductVariant) error {
	var owners []catalog.OwnerReference
	if len(variant.OwnerReferences) != 0 && json.Unmarshal(variant.OwnerReferences, &owners) != nil {
		return datastore.ErrRepairRequired
	}
	parentUID := ""
	for _, owner := range owners {
		if owner.Kind != "Product" {
			continue
		}
		if parentUID != "" || uuid.Validate(owner.UID) != nil {
			return datastore.ErrRepairRequired
		}
		parentUID = owner.UID
	}
	if parentUID == "" {
		parent, err := txn.First("product", "name_namespace", variant.Namespace, variant.ProductRefName)
		if err != nil {
			return err
		}
		if parent == nil {
			return nil
		}
		parentUID = parent.(*datastore.Product).UID
	}
	key := datastore.ProductVariantRelationKey{
		NamespaceUID: variant.TranslationTargetSource.NamespaceUID, ProductUID: parentUID,
	}
	head, err := variantRelationHead(txn, key)
	if err == datastore.ErrNotFound {
		for _, owner := range owners {
			if owner.Kind == "Product" {
				return datastore.ErrProjectionNotReady
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	if len(head.Intent) != 0 || head.OperationID != "" ||
		(head.Phase != datastore.ProductVariantRelationStable && head.Phase != datastore.ProductVariantRelationTerminating) {
		return datastore.ErrConflict
	}
	return nil
}

func guardLegacyVariantRelationWrite(txn *gomemdb.Txn, variant *datastore.ProductVariant) error {
	check := func(uid string) error {
		if uuid.Validate(uid) != nil {
			return nil
		}
		raw, err := txn.First("product_variant_relation_head", "product_uid", uid)
		if err != nil || raw == nil {
			return err
		}
		row := raw.(*variantRelationHeadRow)
		head := &row.Head
		if head.Key.ProductUID != uid || head.Key.NamespaceUID != row.NamespaceUID ||
			head.Epoch == 0 || head.Epoch > math.MaxInt64 || head.BlockingCount < 0 || head.ResourceVersion == "" {
			return datastore.ErrRepairRequired
		}
		if head.Phase != datastore.ProductVariantRelationStable || len(head.Intent) != 0 || head.OperationID != "" {
			return datastore.ErrConflict
		}
		if head.CoveragePhase != "" || head.CoverageEpoch != "" {
			if head.Epoch >= math.MaxInt64 {
				return datastore.ErrRepairRequired
			}
			unverified := cloneVariantRelationHead(head)
			unverified.Epoch++
			unverified.CoverageEpoch, unverified.CoveragePhase = "", ""
			return insertVariantRelationHead(txn, unverified)
		}
		return nil
	}
	var owners []catalog.OwnerReference
	if len(variant.OwnerReferences) != 0 && json.Unmarshal(variant.OwnerReferences, &owners) != nil {
		return datastore.ErrRepairRequired
	}
	for _, owner := range owners {
		if owner.Kind == "Product" {
			if err := check(owner.UID); err != nil {
				return err
			}
		}
	}
	parent, err := txn.First("product", "name_namespace", variant.Namespace, variant.ProductRefName)
	if err != nil || parent == nil {
		return err
	}
	return check(parent.(*datastore.Product).UID)
}

// Parent evidence is qualified from authority in this transaction. Pricing-only
// checks preserve existing lifecycle state without certifying parent freshness.
func (m *memdbDatastore) UpdateProductVariantStatus(ctx context.Context, namespace, name, exactUID string, patch datastore.ProductVariantStatusPatch) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	identity := datastore.ProductVariantIdentity{Namespace: namespace, Name: name, UID: exactUID}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	variant, err := variantForMutation(txn, identity)
	if err != nil {
		return nil, err
	}
	if len(variant.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	if err := variantMutationParentsActive(txn, variant); err != nil {
		return nil, err
	}
	if err := guardVariantStatusRelation(txn, variant); err != nil {
		return nil, err
	}
	if patch.Parent != nil {
		patch, err = qualifyVariantParentStatus(txn, variant, patch)
		if err != nil {
			return nil, err
		}
	}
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
		return cloneProductVariant(variant), nil
	}
	if err := datastore.ValidateCatalogUpdateVersion(patch.ResourceVersion, patch.ResourceVersion, variant.ResourceVersion); err != nil {
		return nil, err
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "product_variant", variant); err != nil {
		return nil, err
	}
	if err := syncOwnerReferenceProjections(txn, variant.Namespace, variant.RepositoryID, "ProductVariant", variant.UID, variant.Name, variant.ResourceVersion, variant.OwnerReferences); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn.Commit()
	m.recordCommittedVariant(datastore.ResourceWatchModified, variant, variant.Labels)
	return cloneProductVariant(variant), nil
}

func variantForRetirement(txn *gomemdb.Txn, uid string) (*datastore.ProductVariant, error) {
	raw, err := txn.First("product_variant", "id", uid)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	return cloneVariantMutation(raw.(*datastore.ProductVariant)), nil
}

func guardVariantRetirement(txn *gomemdb.Txn, variant *datastore.ProductVariant) (*datastore.ProductVariantRelationHead, error) {
	if len(variant.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	if err := variantMutationParentsState(txn, variant, true); err != nil {
		return nil, err
	}
	var owners []catalog.OwnerReference
	if len(variant.OwnerReferences) != 0 && json.Unmarshal(variant.OwnerReferences, &owners) != nil {
		return nil, datastore.ErrRepairRequired
	}
	var bound *catalog.OwnerReference
	for _, owner := range owners {
		if owner.Kind == "Product" {
			if bound != nil {
				return nil, datastore.ErrRepairRequired
			}
			bound = &owner
		}
	}
	if bound == nil {
		if err := datastore.RequireUnresolvedProductVariantStatus(variant); err != nil {
			return nil, err
		}
		return nil, guardVariantStatusRelation(txn, variant)
	}
	if variant.WriteFence == "" {
		return nil, datastore.ErrProjectionNotReady
	}
	if uuid.Validate(bound.UID) != nil || !bound.BlockOwnerDeletion ||
		bound.APIVersion != "catalog.gitstore.dev/v1beta1" || bound.Name != variant.ProductRefName {
		return nil, datastore.ErrRepairRequired
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: variant.TranslationTargetSource.NamespaceUID, ProductUID: bound.UID}
	head, err := variantRelationHead(txn, key)
	if err != nil {
		return nil, err
	}
	if len(head.Intent) != 0 || head.OperationID != "" ||
		(head.Phase != datastore.ProductVariantRelationStable && head.Phase != datastore.ProductVariantRelationTerminating) {
		return nil, datastore.ErrConflict
	}
	if head.Epoch == 0 || head.Epoch >= math.MaxInt64 || head.BlockingCount <= 0 || head.ResourceVersion == "" {
		return nil, datastore.ErrRepairRequired
	}
	parent, err := variantRelationParentState(txn, key, true)
	if err != nil {
		return nil, err
	}
	if parent.Kind != bound.Kind || parent.APIVersion != bound.APIVersion ||
		parent.Namespace != variant.Namespace || parent.Name != bound.Name ||
		parent.RepositoryID != bound.RepositoryID || parent.ResourceVersion != head.ResourceVersion {
		return nil, datastore.ErrConflict
	}
	return head, nil
}

func advanceVariantRetirementRelation(txn *gomemdb.Txn, head *datastore.ProductVariantRelationHead, removing bool) error {
	if head == nil {
		return nil
	}
	if removing {
		head.BlockingCount--
	}
	head.Epoch++
	return insertVariantRelationHead(txn, head)
}

func (m *memdbDatastore) MarkProductVariantTerminating(ctx context.Context, uid, expectedResourceVersion, finalizer string, at time.Time) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if finalizer != "" && finalizer != datastore.ProductVariantForegroundDeletionFinalizer {
		return nil, datastore.ErrInvalidArgument
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	variant, err := variantForRetirement(txn, uid)
	if err != nil {
		return nil, err
	}
	head, err := guardVariantRetirement(txn, variant)
	if err != nil {
		return nil, err
	}
	identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID}
	changed, err := datastore.ApplyProductVariantTermination(variant, identity, expectedResourceVersion, at)
	if err != nil {
		return nil, err
	}
	if !changed {
		return cloneProductVariant(variant), nil
	}
	if err := datastore.ValidateCatalogUpdateVersion(expectedResourceVersion, expectedResourceVersion, variant.ResourceVersion); err != nil {
		return nil, err
	}
	variant.WriteFence = uuid.NewString()
	if err := insertTranslationMaterialTarget(ctx, txn, "product_variant", variant); err != nil {
		return nil, err
	}
	if err := syncOwnerReferenceProjections(txn, variant.Namespace, variant.RepositoryID, "ProductVariant", variant.UID, variant.Name, variant.ResourceVersion, variant.OwnerReferences); err != nil {
		return nil, err
	}
	if err := advanceVariantRetirementRelation(txn, head, false); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn.Commit()
	m.recordCommittedVariant(datastore.ResourceWatchModified, variant, variant.Labels)
	return cloneProductVariant(variant), nil
}

func (m *memdbDatastore) CompleteProductVariantDeletion(ctx context.Context, uid, expectedResourceVersion string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	variant, err := variantForRetirement(txn, uid)
	if err != nil {
		return err
	}
	if variant.ResourceVersion != expectedResourceVersion || variant.DeletionTimestamp == nil {
		return datastore.ErrConflict
	}
	head, err := guardVariantRetirement(txn, variant)
	if err != nil {
		return err
	}
	for _, finalizer := range variant.Finalizers {
		if finalizer != datastore.ProductVariantForegroundDeletionFinalizer {
			return datastore.ErrConflict
		}
	}
	dependents, err := txn.Get("owner_reference", "owner_uid", variant.UID)
	if err != nil {
		return err
	}
	if dependents.Next() != nil {
		return datastore.ErrConflict
	}
	if err := deleteVariantCombinationState(txn, variant); err != nil {
		return err
	}
	if err := deleteTranslationTarget(txn, "ProductVariant", "product_variant", variant.UID, variant); err != nil {
		return err
	}
	if err := deleteOwnerReferenceProjections(txn, "ProductVariant", variant.UID); err != nil {
		return err
	}
	if err := advanceVariantRetirementRelation(txn, head, true); err != nil {
		return err
	}
	if err := txn.Insert("deleted_target_uid", &deletedTranslationTargetUID{
		ID: "ProductVariant/" + variant.UID, Namespace: variant.Namespace,
		NamespaceUID: variant.TranslationTargetSource.NamespaceUID, GuardedVariant: true,
	}); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	txn.Commit()
	m.recordCommittedVariant(datastore.ResourceWatchDeleted, variant, nil)
	return nil
}

func (m *memdbDatastore) ReadProductVariantRetirement(ctx context.Context, namespace, uid string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if namespace == "" || uuid.Validate(uid) != nil {
		return false, datastore.ErrInvalidArgument
	}
	txn := m.db.Txn(false)
	defer txn.Abort()
	raw, err := txn.First("deleted_target_uid", "id", "ProductVariant/"+uid)
	if err != nil || raw == nil {
		return false, err
	}
	retired := raw.(*deletedTranslationTargetUID)
	return retired.GuardedVariant && retired.Namespace == namespace && uuid.Validate(retired.NamespaceUID) == nil, nil
}

func supportedVariantMutationClaims(intent datastore.ProductVariantMutationIntent) bool {
	if len(intent.NewClaimKeys) == 0 {
		return len(intent.OldClaimKeys) == 0
	}
	if hash, combination := strings.CutPrefix(intent.NewClaimKeys[0], "combination:"); combination {
		if !validVariantCombinationHash(hash) || intent.ParentUID == "" || intent.ParentEpoch == 0 ||
			len(intent.NewClaimKeys) > 2 || len(intent.OldClaimKeys) > 1 {
			return false
		}
		if intent.Kind == datastore.ProductVariantMutationAttach {
			return len(intent.NewClaimKeys) == 1 && len(intent.OldClaimKeys) == 0
		}
		if intent.Kind != datastore.ProductVariantMutationUpdate {
			return false
		}
		if len(intent.OldClaimKeys) == 1 {
			old, found := strings.CutPrefix(intent.OldClaimKeys[0], "combination:")
			if !found || !validVariantCombinationHash(old) || old == hash {
				return false
			}
		}
		if len(intent.NewClaimKeys) == 1 {
			return true
		}
		intent.NewClaimKeys = intent.NewClaimKeys[1:]
		intent.OldClaimKeys = nil
	}
	if intent.Kind != datastore.ProductVariantMutationUpdate || len(intent.NewClaimKeys) != 1 || len(intent.OldClaimKeys) != 0 {
		return false
	}
	value, found := strings.CutPrefix(intent.NewClaimKeys[0], "sku:")
	return found && strings.TrimSpace(value) != "" && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func variantMutationSKUAvailable(txn *gomemdb.Txn, candidate, current *datastore.ProductVariant) error {
	if err := datastore.ValidateCatalogUpdateVersion(current.ResourceVersion, current.ResourceVersion, candidate.ResourceVersion); err != nil {
		return err
	}
	state, event := productvariant.Unassigned, productvariant.WithoutSKU
	if current.SKU != "" {
		state, event = productvariant.Assigned, productvariant.KeepSKU
		if candidate.SKU == "" {
			event = productvariant.ClearSKU
		} else if candidate.SKU != current.SKU {
			event = productvariant.ReplaceSKU
		}
	} else if candidate.SKU != "" {
		event = productvariant.AssignSKU
	}
	evidence := lifecycle.Evidence{
		productvariant.LiveIncarnation: lifecycle.Allowed, productvariant.VersionCurrent: lifecycle.Allowed,
		productvariant.SKUUnchanged: lifecycle.Allowed,
	}
	if current.DeletionTimestamp != nil {
		evidence[productvariant.LiveIncarnation] = lifecycle.Denied
	}
	decision := productvariant.SKU().Evaluate(state, event, evidence)
	if decision.Outcome() == lifecycle.Denied {
		return datastore.ErrConflict
	}
	if decision.Outcome() == lifecycle.Unevaluable && decision.Guard() != productvariant.NamespaceClaimAvailable {
		return datastore.ErrProjectionNotReady
	}
	if candidate.SKU == "" {
		return nil
	}
	owner, err := txn.First("product_variant", "sku_namespace", candidate.Namespace, candidate.SKU)
	if err != nil {
		return err
	}
	if owner != nil && owner.(*datastore.ProductVariant).UID != current.UID {
		return datastore.ErrAlreadyExists
	}
	evidence[productvariant.NamespaceClaimAvailable] = lifecycle.Allowed
	decision = productvariant.SKU().Evaluate(state, event, evidence)
	if decision.Outcome() != lifecycle.Allowed {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (m *memdbDatastore) BeginProductVariantMutation(ctx context.Context, intent datastore.ProductVariantMutationIntent) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	variant, err := variantForMutation(txn, intent.Identity)
	if err != nil {
		return nil, err
	}
	if intent.Kind != datastore.ProductVariantMutationUpdate && intent.Kind != datastore.ProductVariantMutationAttach {
		return nil, datastore.ErrProjectionNotReady
	}
	if variant.DeletionTimestamp != nil {
		return nil, datastore.ErrConflict
	}
	if intent.Kind == datastore.ProductVariantMutationAttach {
		if err := datastore.ValidateProductVariantAttachment(variant, intent); err != nil {
			return nil, err
		}
	}
	if intent.CandidateDigest == "" {
		return nil, datastore.ErrInvalidArgument
	}
	if !supportedVariantMutationClaims(intent) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err := variantMutationParentsActive(txn, variant); err != nil {
		return nil, err
	}
	if err := variantMutationRelation(txn, variant, intent); err != nil {
		return nil, err
	}
	if err := datastore.ReserveProductVariantMutation(variant, intent, uuid.NewString()); err != nil {
		return nil, err
	}
	if intent.ParentUID != "" {
		key := datastore.ProductVariantRelationKey{NamespaceUID: variant.TranslationTargetSource.NamespaceUID, ProductUID: intent.ParentUID}
		head, err := variantRelationHead(txn, key)
		if err != nil {
			return nil, err
		}
		if err := datastore.BindProductVariantRelation(head, key, intent.ParentEpoch, intent.OperationID, variant); err != nil {
			return nil, err
		}
		if err := insertVariantRelationHead(txn, head); err != nil {
			return nil, err
		}
	}
	if err := txn.Insert("product_variant", variant); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn.Commit()
	return cloneVariantMutation(variant), nil
}

func (m *memdbDatastore) CloseProductVariantUnstartedMutation(ctx context.Context, closure datastore.ProductVariantUnstartedMutationClosure) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := closure.Validate(); err != nil {
		return false, err
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	variant, err := variantForMutation(txn, closure.Identity)
	if err != nil {
		return false, err
	}
	changed, err := datastore.CloseProductVariantUnstartedMutation(variant, closure)
	if err != nil {
		return false, err
	}
	if changed {
		if err := txn.Insert("product_variant", variant); err != nil {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	txn.Commit()
	return changed, nil
}

func (m *memdbDatastore) AbortProductVariantMutation(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion, fence string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	variant, err := variantForMutation(txn, identity)
	if err != nil {
		return err
	}
	if err := datastore.CloseProductVariantMutation(variant, identity, expectedVersion, fence, uuid.NewString(), false); err != nil {
		return err
	}
	if err := txn.Insert("product_variant", variant); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	txn.Commit()
	return nil
}

func (m *memdbDatastore) CommitProductVariantMutation(ctx context.Context, candidate *datastore.ProductVariant, expectedVersion, fence string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if candidate == nil {
		return datastore.ErrInvalidArgument
	}
	identity := datastore.ProductVariantIdentity{Namespace: candidate.Namespace, Name: candidate.Name, UID: candidate.UID}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	current, err := variantForMutation(txn, identity)
	if err != nil {
		return err
	}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return err
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return err
	}
	var next *datastore.ProductVariant
	declaredClaims := len(intent.NewClaimKeys) != 0
	declaredCombination := declaredClaims && strings.HasPrefix(intent.NewClaimKeys[0], "combination:")
	if declaredCombination {
		if !supportedVariantMutationClaims(intent) {
			return datastore.ErrProjectionNotReady
		}
		next, err = prepareVariantCombinationCommit(txn, current, candidate, intent, expectedVersion, fence)
	} else if declaredClaims {
		if !supportedVariantMutationClaims(intent) {
			return datastore.ErrProjectionNotReady
		}
		if err := variantMutationSKUAvailable(txn, candidate, current); err != nil {
			return err
		}
		claim := datastore.ProductVariantSKUClaimEvidence{
			NamespaceUID: current.TranslationTargetSource.NamespaceUID, SKU: candidate.SKU, VariantUID: current.UID,
			CreationTimestamp: current.CreationTimestamp, OperationID: intent.OperationID, WriteFence: fence,
		}
		next, intent, err = datastore.PrepareProductVariantMutationCommitWithSKUClaim(current, candidate, expectedVersion, fence, claim)
	} else if current.SKU == "" && candidate.SKU != "" {
		if err := variantMutationSKUAvailable(txn, candidate, current); err != nil {
			return err
		}
		claim := datastore.ProductVariantSKUClaimEvidence{
			NamespaceUID: current.TranslationTargetSource.NamespaceUID, SKU: candidate.SKU, VariantUID: current.UID,
			CreationTimestamp: current.CreationTimestamp, OperationID: intent.OperationID, WriteFence: fence,
		}
		next, intent, err = datastore.PrepareProductVariantMutationCommit(current, candidate, expectedVersion, fence, claim)
	} else {
		next, intent, err = datastore.PrepareProductVariantMutationCommit(current, candidate, expectedVersion, fence)
	}
	if err != nil {
		return err
	}
	if err := variantMutationParentsActive(txn, current); err != nil {
		return err
	}
	if err := variantMutationRelation(txn, current, intent); err != nil {
		return err
	}
	if intent.ParentUID != "" {
		key := datastore.ProductVariantRelationKey{NamespaceUID: current.TranslationTargetSource.NamespaceUID, ProductUID: intent.ParentUID}
		head, err := variantRelationHead(txn, key)
		if err != nil {
			return err
		}
		// Rebinding verifies the stored operation still owns this exact token.
		if err := datastore.BindProductVariantRelation(head, key, intent.ParentEpoch, intent.OperationID, current); err != nil {
			return err
		}
	}
	if !declaredClaims && (current.SKU != "" || candidate.SKU == "") {
		if err := variantMutationSKUAvailable(txn, candidate, current); err != nil {
			return err
		}
	}
	if intent.Kind == datastore.ProductVariantMutationAttach {
		key := datastore.ProductVariantRelationKey{NamespaceUID: current.TranslationTargetSource.NamespaceUID, ProductUID: intent.ParentUID}
		parent, err := variantRelationParent(txn, key)
		if err != nil {
			return err
		}
		next.OwnerReferences, err = datastore.PrepareProductVariantAttachmentOwners(current, parent, intent)
		if err != nil {
			return err
		}
		if !declaredCombination {
			if err := recordUnclaimedVariantAttachment(txn, current, intent); err != nil {
				return err
			}
		}
	}
	if err := datastore.CloseProductVariantMutation(next, identity, candidate.ResourceVersion, fence, uuid.NewString(), true); err != nil {
		return err
	}
	if err := insertTranslationMaterialTarget(ctx, txn, "product_variant", next); err != nil {
		return err
	}
	if err := syncOwnerReferenceProjections(txn, next.Namespace, next.RepositoryID, "ProductVariant", next.UID, next.Name, next.ResourceVersion, next.OwnerReferences); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	txn.Commit()
	m.recordCommittedVariant(datastore.ResourceWatchModified, next, current.Labels)
	return nil
}

var _ datastore.ProductVariantMutationStore = (*memdbDatastore)(nil)
var _ datastore.ProductVariantLifecycleStore = (*memdbDatastore)(nil)

type variantRelationHeadRow struct {
	NamespaceUID string
	ProductUID   string
	Head         datastore.ProductVariantRelationHead
}

func cloneVariantRelationHead(head *datastore.ProductVariantRelationHead) *datastore.ProductVariantRelationHead {
	copy := *head
	copy.Intent = bytes.Clone(head.Intent)
	return &copy
}

func variantRelationHead(txn *gomemdb.Txn, key datastore.ProductVariantRelationKey) (*datastore.ProductVariantRelationHead, error) {
	if uuid.Validate(key.NamespaceUID) != nil || uuid.Validate(key.ProductUID) != nil {
		return nil, datastore.ErrInvalidArgument
	}
	raw, err := txn.First("product_variant_relation_head", "id", key.NamespaceUID, key.ProductUID)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	row := raw.(*variantRelationHeadRow)
	if row.Head.Key != key {
		return nil, datastore.ErrRepairRequired
	}
	return cloneVariantRelationHead(&row.Head), nil
}

func insertVariantRelationHead(txn *gomemdb.Txn, head *datastore.ProductVariantRelationHead) error {
	return txn.Insert("product_variant_relation_head", &variantRelationHeadRow{
		NamespaceUID: head.Key.NamespaceUID, ProductUID: head.Key.ProductUID,
		Head: *cloneVariantRelationHead(head),
	})
}

func variantRelationParent(txn *gomemdb.Txn, key datastore.ProductVariantRelationKey) (*datastore.Product, error) {
	return variantRelationParentState(txn, key, false)
}

func variantRelationParentState(txn *gomemdb.Txn, key datastore.ProductVariantRelationKey, allowTerminating bool) (*datastore.Product, error) {
	raw, err := txn.First("product", "id", key.ProductUID)
	if err != nil || raw == nil {
		return nil, notFoundOrErr(err)
	}
	parent := raw.(*datastore.Product)
	namespace, err := txn.First("namespaces", "name", parent.Namespace)
	if err != nil || namespace == nil {
		return nil, notFoundOrErr(err)
	}
	if namespace.(*datastore.Namespace).UID != key.NamespaceUID {
		return nil, datastore.ErrConflict
	}
	if parent.TranslationTargetSource.NamespaceUID == "" {
		return nil, datastore.ErrRepairRequired
	}
	if parent.TranslationTargetSource.NamespaceUID != key.NamespaceUID {
		return nil, datastore.ErrConflict
	}
	if parent.DeletionTimestamp != nil && !allowTerminating {
		return nil, datastore.ErrConflict
	}
	if err := catalogParentsState(txn, parent.Namespace, parent.RepositoryID, allowTerminating); err != nil {
		return nil, err
	}
	return parent, nil
}

func variantMutationRelation(txn *gomemdb.Txn, variant *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent) error {
	if mutation.ParentUID == "" {
		return requireUnattachedVariant(txn, variant)
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: variant.TranslationTargetSource.NamespaceUID, ProductUID: mutation.ParentUID}
	head, err := variantRelationHead(txn, key)
	if err != nil {
		return err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, mutation.ParentEpoch, mutation.OperationID)
	if err != nil {
		return err
	}
	actual, err := json.Marshal(mutation)
	if err != nil {
		return datastore.ErrInvalidArgument
	}
	expected, err := json.Marshal(intent.Mutation)
	if err != nil || !bytes.Equal(actual, expected) {
		return datastore.ErrConflict
	}
	parent, err := variantRelationParent(txn, key)
	if err != nil {
		return err
	}
	if parent.ResourceVersion != head.ResourceVersion || parent.Namespace != variant.Namespace || parent.Name != variant.ProductRefName {
		return datastore.ErrConflict
	}
	return nil
}

func (m *memdbDatastore) GetProductVariantRelationHead(ctx context.Context, key datastore.ProductVariantRelationKey) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	head, err := variantRelationHead(txn, key)
	if err == datastore.ErrNotFound {
		parent, err := variantRelationParent(txn, key)
		if err != nil {
			return nil, err
		}
		if parent.ResourceVersion == "" {
			return nil, datastore.ErrRepairRequired
		}
		head = &datastore.ProductVariantRelationHead{
			Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable,
			ResourceVersion: parent.ResourceVersion,
		}
		if err := insertVariantRelationHead(txn, head); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn.Commit()
	return cloneVariantRelationHead(head), nil
}

func (m *memdbDatastore) ReserveProductVariantRelationHead(ctx context.Context, key datastore.ProductVariantRelationKey, expectedEpoch uint64, intent datastore.ProductVariantRelationIntent) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if (intent.Mutation.Kind != datastore.ProductVariantMutationUpdate && intent.Mutation.Kind != datastore.ProductVariantMutationAttach) ||
		!supportedVariantMutationClaims(intent.Mutation) {
		return nil, datastore.ErrProjectionNotReady
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	head, err := variantRelationHead(txn, key)
	if err != nil {
		return nil, err
	}
	if err := datastore.ReserveProductVariantRelation(head, key, expectedEpoch, intent); err != nil {
		return nil, err
	}
	parent, err := variantRelationParent(txn, key)
	if err != nil {
		return nil, err
	}
	variant, err := variantForMutation(txn, intent.Mutation.Identity)
	if err != nil {
		return nil, err
	}
	if parent.ResourceVersion != intent.ParentResourceVersion || parent.Namespace != variant.Namespace || parent.Name != variant.ProductRefName {
		return nil, datastore.ErrConflict
	}
	if err := variantMutationParentsActive(txn, variant); err != nil {
		return nil, err
	}
	if variant.DeletionTimestamp != nil {
		return nil, datastore.ErrConflict
	}
	if intent.Mutation.Kind == datastore.ProductVariantMutationAttach {
		if err := datastore.ValidateProductVariantAttachment(variant, intent.Mutation); err != nil {
			return nil, err
		}
		if parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" {
			return nil, datastore.ErrProjectionNotReady
		}
	}
	// Validate the participant on copies without allocating its real token.
	if err := datastore.ReserveProductVariantMutation(variant, intent.Mutation, "preflight"); err != nil {
		return nil, err
	}
	preflight := cloneVariantRelationHead(head)
	if err := datastore.BindProductVariantRelation(preflight, key, preflight.Epoch, preflight.OperationID, variant); err != nil {
		return nil, err
	}
	if err := insertVariantRelationHead(txn, head); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn.Commit()
	return cloneVariantRelationHead(head), nil
}

func (m *memdbDatastore) BindProductVariantRelationHead(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) (*datastore.ProductVariantRelationHead, error) {
	return m.updateVariantRelationHead(ctx, key, epoch, operationID, false, false)
}

func (m *memdbDatastore) FinishProductVariantRelationHead(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string, committed bool) (*datastore.ProductVariantRelationHead, error) {
	return m.updateVariantRelationHead(ctx, key, epoch, operationID, true, committed)
}

func (m *memdbDatastore) updateVariantRelationHead(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string, finish, committed bool) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	txn := m.db.Txn(true)
	defer txn.Abort()
	head, err := variantRelationHead(txn, key)
	if err != nil {
		return nil, err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return nil, err
	}
	variant, err := variantForMutation(txn, intent.Mutation.Identity)
	if err != nil {
		return nil, err
	}
	if finish {
		if !committed && intent.VariantWriteFence == "" {
			if variant.ResourceVersion != intent.Mutation.ExpectedResourceVersion {
				return nil, datastore.ErrRepairRequired
			}
			if len(variant.MutationIntent) == 0 {
				if err := datastore.ReserveProductVariantMutation(variant, intent.Mutation, uuid.NewString()); err != nil {
					return nil, err
				}
			}
			if err := datastore.BindProductVariantRelation(head, key, epoch, operationID, variant); err != nil {
				return nil, err
			}
			if err := datastore.CloseProductVariantMutation(variant, intent.Mutation.Identity, variant.ResourceVersion, variant.WriteFence, uuid.NewString(), false); err != nil {
				return nil, err
			}
			if err := txn.Insert("product_variant", variant); err != nil {
				return nil, err
			}
		}
		err = datastore.FinishProductVariantRelation(head, key, epoch, operationID, variant, committed)
	} else {
		err = variantMutationRelation(txn, variant, intent.Mutation)
		if err == nil {
			err = datastore.BindProductVariantRelation(head, key, epoch, operationID, variant)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := insertVariantRelationHead(txn, head); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	txn.Commit()
	return cloneVariantRelationHead(head), nil
}

func guardProductRelationWrite(txn *gomemdb.Txn, product *datastore.Product, removing bool) error {
	raw, err := txn.First("product_variant_relation_head", "product_uid", product.UID)
	if err != nil || raw == nil {
		return err
	}
	row := raw.(*variantRelationHeadRow)
	head := cloneVariantRelationHead(&row.Head)
	if head.Key.NamespaceUID != row.NamespaceUID || head.Key.ProductUID != product.UID {
		return datastore.ErrRepairRequired
	}
	if (head.Phase != datastore.ProductVariantRelationStable && head.Phase != datastore.ProductVariantRelationTerminating) ||
		len(head.Intent) != 0 || head.OperationID != "" {
		return datastore.ErrConflict
	}
	if head.Epoch == 0 || head.Epoch >= math.MaxInt64 || head.BlockingCount < 0 {
		return datastore.ErrRepairRequired
	}
	parent, err := variantRelationParentState(txn, head.Key, true)
	if err != nil {
		return err
	}
	if parent.ResourceVersion != head.ResourceVersion || parent.Namespace != product.Namespace || parent.Name != product.Name {
		return datastore.ErrConflict
	}
	if (head.Phase == datastore.ProductVariantRelationTerminating) != (parent.DeletionTimestamp != nil) {
		return datastore.ErrRepairRequired
	}
	if parent.DeletionTimestamp != nil && (product.DeletionTimestamp == nil || !parent.DeletionTimestamp.Equal(*product.DeletionTimestamp)) {
		return datastore.ErrConflict
	}
	if removing || product.DeletionTimestamp != nil {
		if removing && datastore.ProductVariantRelationBlocksDeletion(head) {
			return datastore.ErrProjectionNotReady
		}
		if removing {
			head.Phase = datastore.ProductVariantRelationRemoved
		} else {
			head.Phase = datastore.ProductVariantRelationTerminating
		}
	}
	if !removing {
		if err := datastore.ValidateCatalogUpdateVersion(parent.ResourceVersion, parent.ResourceVersion, product.ResourceVersion); err != nil {
			return err
		}
		head.ResourceVersion = product.ResourceVersion
	}
	head.Epoch++
	return insertVariantRelationHead(txn, head)
}

var _ datastore.ProductVariantRelationStore = (*memdbDatastore)(nil)
