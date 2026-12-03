// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

func (r *Resolver) writeProductVariantStatus(ctx context.Context, input model.UpdateProductVariantStatusInput) (*model.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, variantStatusWriteError(err)
	}
	if r.registry == nil {
		return nil, rbacUnavailableError()
	}
	provider := r.registry.AuthZ()
	if provider == nil {
		return nil, rbacUnavailableError()
	}
	principal := auth.PrincipalFromContext(ctx)
	if principal == nil {
		principal = auth.Anonymous()
	}
	decision, err := provider.Authorize(ctx, principal, auth.ActionProductVariantStatusWrite,
		auth.ResourceContext{Kind: "productVariant", Name: input.Name, Attrs: map[string]any{"namespace": input.Namespace}})
	if err != nil {
		return nil, rbacUnavailableError()
	}
	if decision.Outcome != auth.OutcomeAllow {
		return nil, admission.NewError(admission.CodeForbidden, "STATUS_WRITE_FORBIDDEN", "ProductVariant status write is not permitted").ToGQLError()
	}
	uid, err := decodeNodeIDAs(nodeKindProductVariant, input.ID)
	if err != nil || input.Namespace == "" || input.Name == "" || input.ResourceVersion == "" {
		return nil, variantStatusWriteError(datastore.ErrInvalidArgument)
	}
	store, ok := r.store.(datastore.ProductVariantLifecycleStore)
	if !ok {
		return nil, variantStatusWriteError(datastore.ErrProjectionNotReady)
	}
	source, err := r.store.GetProductVariantByName(ctx, input.Namespace, input.Name)
	if err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, nodeLookupError(nodeKindProductVariant, err)
		}
		return nil, variantStatusWriteError(err)
	}
	if source == nil || source.Namespace != input.Namespace || source.Name != input.Name {
		return nil, variantStatusWriteError(datastore.ErrRepairRequired)
	}
	if source.UID != uid || source.ResourceVersion != input.ResourceVersion {
		return nil, statusConflictError(nodeKindProductVariant, input.Namespace, input.Name, source.ResourceVersion)
	}
	patch := datastore.ProductVariantStatusPatch{
		ResourceVersion: input.ResourceVersion, LastAppliedRevision: input.LastAppliedRevision,
	}
	if input.ObservedGeneration != nil {
		generation := int64(*input.ObservedGeneration)
		patch.ObservedGeneration = &generation
	}
	if input.Conditions != nil {
		for _, condition := range input.Conditions {
			if condition == nil || !condition.Status.IsValid() {
				return nil, variantStatusWriteError(datastore.ErrInvalidArgument)
			}
		}
		patch.Conditions = toConditions(input.Conditions)
	}
	if input.Resolved != nil {
		if parent := input.Resolved.Product; parent != nil {
			parentUID, err := decodeNodeIDAs(nodeKindProduct, parent.UID)
			if err != nil || parent.Name == "" || parent.ResourceVersion == "" {
				return nil, variantStatusWriteError(datastore.ErrInvalidArgument)
			}
			decision, err := provider.Authorize(ctx, principal, auth.ActionProductRead,
				auth.ResourceContext{Kind: "product", Name: parent.Name, Attrs: map[string]any{"namespace": input.Namespace}})
			if err != nil {
				return nil, rbacUnavailableError()
			}
			if decision.Outcome != auth.OutcomeAllow {
				return nil, admission.NewError(admission.CodeForbidden, "STATUS_PARENT_READ_FORBIDDEN", "Product parent observation is not permitted").ToGQLError()
			}
			bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
			if err != nil {
				return nil, variantStatusWriteError(err)
			}
			// An authored variant starts unbound; the first positive observation
			// records the blocking Product owner. A different bound Product means
			// the parent was replaced.
			if bound != "" && bound != parentUID || source.ProductRefName != parent.Name {
				return nil, statusConflictError(nodeKindProductVariant, input.Namespace, input.Name, source.ResourceVersion)
			}
			patch.Parent = &datastore.ProductVariantParentObservation{Name: parent.Name, UID: parentUID, ResourceVersion: parent.ResourceVersion}
		} else {
			patch.Resolved = json.RawMessage(`null`)
		}
	}
	identity := datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: uid}
	probe := *source
	preflight := patch
	preflight.Parent = nil // Guarded persistence qualifies the proposed observation, never this caller-side probe.
	if _, err := datastore.ApplyProductVariantStatusPatch(&probe, identity, preflight); err != nil {
		return nil, variantStatusWriteError(err)
	}
	patch.Pricing, err = r.checkProductVariantPricingStatus(ctx, source)
	if err != nil {
		return nil, variantStatusWriteError(err)
	}
	updated, err := store.UpdateProductVariantStatus(ctx, input.Namespace, input.Name, uid, patch)
	if err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, nodeLookupError(nodeKindProductVariant, err)
		}
		if errors.Is(err, datastore.ErrConflict) {
			currentVersion := source.ResourceVersion
			if current, getErr := r.store.GetProductVariantByName(ctx, input.Namespace, input.Name); getErr == nil && current != nil {
				currentVersion = current.ResourceVersion
			}
			return nil, statusConflictError(nodeKindProductVariant, input.Namespace, input.Name, currentVersion)
		}
		r.logger.Warn("ProductVariant status write failed", zap.Error(err))
		return nil, variantStatusWriteError(err)
	}
	if updated == nil || updated.Namespace != input.Namespace || updated.Name != input.Name ||
		updated.UID != uid || updated.Generation != source.Generation || updated.Body != source.Body ||
		updated.Revision != source.Revision || updated.RepositoryID != source.RepositoryID ||
		!bytes.Equal(updated.Spec, source.Spec) || !variantOwnersAfterStatusWrite(source.OwnerReferences, updated.OwnerReferences, patch.Parent) {
		return nil, variantStatusWriteError(datastore.ErrRepairRequired)
	}
	if updated.ResourceVersion == source.ResourceVersion {
		if !bytes.Equal(updated.Status, source.Status) {
			return nil, variantStatusWriteError(datastore.ErrRepairRequired)
		}
	} else if datastore.ValidateCatalogUpdateVersion(source.ResourceVersion, input.ResourceVersion, updated.ResourceVersion) != nil {
		return nil, variantStatusWriteError(datastore.ErrRepairRequired)
	}
	return DatastoreVariantToGraphQL(updated), nil
}

func (r *Resolver) checkProductVariantPricingStatus(ctx context.Context, source *datastore.ProductVariant) (*datastore.ProductVariantPricingResult, error) {
	result := &datastore.ProductVariantPricingResult{
		SpecDigest: sha256.Sum256(source.Spec),
		Condition: catalog.Condition{
			Type: catalog.ConditionPricingAccepted, Status: catalog.ConditionTrue,
			ObservedGeneration: source.Generation, Reason: "StaticPricingAccepted",
			LastTransitionTime: r.clock.Now(),
		},
	}
	pricing, checkErr := variantStoredPricing(source.Spec)
	if checkErr == nil {
		var status struct {
			PricingEvidence json.RawMessage
			Conditions      []catalog.Condition
		}
		if len(source.Status) != 0 && json.Unmarshal(source.Status, &status) != nil {
			return nil, datastore.ErrRepairRequired
		}
		var evidence *catalog.ProductVariantPricingEvidence
		if json.Unmarshal(status.PricingEvidence, &evidence) != nil {
			evidence = nil
		}
		if validate.PricingEvidenceMatches(evidence, source.UID, pricing) {
			result.Evidence = evidence
			for _, previous := range status.Conditions {
				if previous.Type == catalog.ConditionPricingAccepted && previous.Status == catalog.ConditionTrue &&
					previous.ObservedGeneration == source.Generation {
					result.Condition = previous
				}
			}
		} else {
			var check *validate.PricingCheck
			check, checkErr = validate.CheckPricing(ctx, r.pricingValidator, pricing)
			if checkErr != nil {
				var field *validate.PricingFieldError
				if !errors.As(checkErr, &field) {
					return nil, checkErr
				}
			} else {
				result.Evidence, checkErr = check.Bind(source.UID, pricing)
				if checkErr != nil {
					return nil, checkErr
				}
			}
		}
	}
	if checkErr != nil {
		result.Condition.Status = catalog.ConditionFalse
		result.Condition.Reason = "InvalidStaticPricing"
		result.Condition.Message = checkErr.Error()
		return result, nil
	}
	result.PriceSet = cataloggrpc.ResolvedPriceSetSummary(catalog.ProductVariantSpec{Pricing: pricing})
	if result.PriceSet != nil {
		result.PriceSet.Hash = result.Evidence.PricingDigest
		result.PriceSet.CompiledExpressions = int32(result.Evidence.CheckedExpressions)
	}
	return result, nil
}

func variantStatusWriteError(err error) error {
	if errors.Is(err, datastore.ErrInvalidArgument) {
		return admission.NewError(admission.CodeBadUserInput, "INVALID_STATUS_INPUT", "invalid ProductVariant status input").ToGQLError()
	}
	code, message := "PRODUCT_VARIANT_STATUS_UNAVAILABLE", "ProductVariant status is temporarily unavailable"
	switch {
	case errors.Is(err, context.Canceled):
		code, message = "CANCELLED", "ProductVariant status update cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		code, message = "DEADLINE_EXCEEDED", "ProductVariant status update deadline exceeded"
	case errors.Is(err, validate.ErrPricingBackpressure):
		code, message = "PRICING_VALIDATION_BACKPRESSURE", "pricing validation capacity is exhausted"
	case errors.Is(err, validate.ErrPricingValidatorUnavailable):
		code, message = "PRICING_VALIDATION_UNAVAILABLE", "pricing validation is temporarily unavailable"
	}
	return &gqlerror.Error{Message: message, Extensions: map[string]any{"code": code, "retryable": true}}
}

// variantOwnersAfterStatusWrite accepts unchanged owner references, or the one
// change a status write may make: the first positive parent observation appends
// the blocking owner for that exact Product. Any other ownership change is
// rejected.
func variantOwnersAfterStatusWrite(before, after json.RawMessage, parent *datastore.ProductVariantParentObservation) bool {
	if bytes.Equal(before, after) {
		return true
	}
	if parent == nil {
		return false
	}
	var previous, current []json.RawMessage
	if len(before) != 0 && json.Unmarshal(before, &previous) != nil || json.Unmarshal(after, &current) != nil ||
		len(current) != len(previous)+1 {
		return false
	}
	for i := range previous {
		if !bytes.Equal(previous[i], current[i]) {
			return false
		}
	}
	var added catalog.OwnerReference
	return json.Unmarshal(current[len(previous)], &added) == nil && added.Kind == "Product" &&
		added.UID == parent.UID && added.Name == parent.Name && added.BlockOwnerDeletion
}
