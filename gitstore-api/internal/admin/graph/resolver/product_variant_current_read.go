// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
)

func variantStatusForRead(variant *model.ProductVariant) *model.ProductVariantStatus {
	if variant == nil {
		return nil
	}
	status := variantStatusFromJSON(variant.RawStatus)
	if !variant.Historical {
		uid, err := decodeNodeIDAs(nodeKindProductVariant, variant.ID)
		if err != nil {
			uid = ""
		}
		maskUnprovedVariantPricing(&datastore.ProductVariant{
			UID: uid, Spec: variant.RawSpec, Status: variant.RawStatus,
		}, status)
	}
	return status
}

func maskUnprovedVariantPricing(variant *datastore.ProductVariant, status *model.ProductVariantStatus) {
	if status == nil {
		return
	}
	needsProof := status.Resolved != nil && status.Resolved.PriceSet != nil
	for _, condition := range status.Conditions {
		if condition != nil && (condition.Type == catalog.ConditionPricingAccepted || condition.Type == catalog.ConditionReady) &&
			condition.Status == model.ConditionStatusTrue {
			needsProof = true
		}
	}
	if !needsProof || variantPricingProofCurrent(variant) {
		return
	}
	if status.Resolved != nil {
		status.Resolved.PriceSet = nil
	}
	for _, condition := range status.Conditions {
		if condition != nil && (condition.Type == catalog.ConditionPricingAccepted || condition.Type == catalog.ConditionReady) &&
			condition.Status == model.ConditionStatusTrue {
			condition.Status = model.ConditionStatusFalse
			condition.Reason = stringPointer("PricingValidationRequired")
			condition.Message = stringPointer("Current pricing requires API-owned static validation.")
		}
	}
}

func variantPricingProofCurrent(variant *datastore.ProductVariant) bool {
	var status struct {
		PricingEvidence *catalog.ProductVariantPricingEvidence
		Resolved        *catalog.ResolvedProductVariantDefinition
	}
	if json.Unmarshal(variant.Status, &status) != nil || status.PricingEvidence == nil {
		return false
	}
	pricing, err := variantStoredPricing(variant.Spec)
	if err != nil || !validate.PricingEvidenceMatches(status.PricingEvidence, variant.UID, pricing) {
		return false
	}
	if status.Resolved != nil && status.Resolved.PriceSet != nil {
		summary := status.Resolved.PriceSet
		if pricing == nil || pricing.PriceSet == nil || summary.Hash != status.PricingEvidence.PricingDigest ||
			summary.CompiledExpressions != int32(status.PricingEvidence.CheckedExpressions) ||
			summary.PriceCount != int64(len(pricing.PriceSet.Prices)) || summary.Name != pricing.PriceSet.Name {
			return false
		}
		var currencies, strategies []string
		for _, price := range pricing.PriceSet.Prices {
			currencies = append(currencies, price.CurrencyCode)
			strategies = append(strategies, price.Strategy.Type)
		}
		slices.Sort(currencies)
		slices.Sort(strategies)
		if !slices.Equal(summary.Currencies, slices.Compact(currencies)) ||
			!slices.Equal(summary.Strategies, slices.Compact(strategies)) {
			return false
		}
	}
	return true
}

func variantStoredPricing(spec json.RawMessage) (*catalog.PricingDefinition, error) {
	var source struct{ Pricing json.RawMessage }
	if !utf8.Valid(spec) || json.Unmarshal(spec, &source) != nil {
		return nil, fmt.Errorf("stored spec.pricing: invalid resource specification")
	}
	return validate.DecodeStoredPricing(source.Pricing)
}
