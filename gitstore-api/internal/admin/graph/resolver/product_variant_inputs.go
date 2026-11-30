// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"fmt"
	"maps"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
)

func productVariantManifestSpec(spec *model.ProductVariantSpecInput) (map[string]any, error) {
	if spec == nil || spec.ProductRef == nil {
		return nil, fmt.Errorf("spec.productRef is required")
	}
	out := map[string]any{"title": spec.Title, "productRef": productReferenceManifest(spec.ProductRef)}
	if inventory := spec.Inventory; inventory != nil {
		value := map[string]any{"managed": inventory.Managed}
		if inventory.Policy != nil {
			switch *inventory.Policy {
			case model.InventoryPolicyDeny:
				value["policy"] = "Deny"
			case model.InventoryPolicyBackorder:
				value["policy"] = "Backorder"
			default:
				return nil, fmt.Errorf("spec.inventory.policy is invalid")
			}
		}
		refs := make([]any, 0, len(inventory.StockLocationRefs))
		for i, ref := range inventory.StockLocationRefs {
			if ref == nil {
				return nil, fmt.Errorf("spec.inventory.stockLocationRefs[%d] is required", i)
			}
			refs = append(refs, productReferenceManifest(ref))
		}
		value["stockLocationRefs"] = refs
		out["inventory"] = value
	}
	if spec.Pricing != nil {
		pricing := map[string]any{}
		if set := spec.Pricing.PriceSet; set != nil {
			prices := make([]any, 0, len(set.Prices))
			for i, price := range set.Prices {
				if price == nil || price.Strategy == nil {
					return nil, fmt.Errorf("spec.pricing.priceSet.prices[%d] and strategy are required", i)
				}
				if _, err := validate.ParsePricingAmount(string(price.Amount)); err != nil {
					return nil, fmt.Errorf("spec.pricing.priceSet.prices[%d].amount: %w", i, err)
				}
				value := map[string]any{
					"name": price.Name, "currencyCode": price.CurrencyCode, "amount": string(price.Amount),
					"strategy": map[string]any{"type": price.Strategy.Type},
				}
				if price.ValidFromTime != nil {
					value["validFromTime"] = *price.ValidFromTime
				}
				if price.ValidUntilTime != nil {
					value["validUntilTime"] = *price.ValidUntilTime
				}
				if price.Quantity != nil {
					value["quantity"] = map[string]any{"min": price.Quantity.Min, "max": price.Quantity.Max}
				}
				if price.Priority != nil {
					value["priority"] = *price.Priority
				}
				if eligibility := price.Eligibility; eligibility != nil {
					operator := ""
					switch eligibility.Operator {
					case model.EligibilityOperatorAll:
						operator = "All"
					case model.EligibilityOperatorAny:
						operator = "Any"
					default:
						return nil, fmt.Errorf("spec.pricing.priceSet.prices[%d].eligibility.operator is invalid", i)
					}
					constraints := make([]any, 0, len(eligibility.Constraints))
					for j, constraint := range eligibility.Constraints {
						if constraint == nil {
							return nil, fmt.Errorf("spec.pricing.priceSet.prices[%d].eligibility.constraints[%d] is required", i, j)
						}
						constraints = append(constraints, map[string]any{"name": constraint.Name, "expression": constraint.Expression})
					}
					value["eligibility"] = map[string]any{"operator": operator, "constraints": constraints}
				}
				prices = append(prices, value)
			}
			pricing["priceSet"] = map[string]any{"name": set.Name, "prices": prices}
		}
		out["pricing"] = pricing
	}
	selections := make([]any, 0, len(spec.SelectedOptions))
	for i, selection := range spec.SelectedOptions {
		if selection == nil {
			return nil, fmt.Errorf("spec.selectedOptions[%d] is required", i)
		}
		selections = append(selections, map[string]any{"optionKey": selection.OptionKey, "valueKey": selection.ValueKey})
	}
	out["selectedOptions"] = selections
	media := make([]any, 0, len(spec.Media))
	for i, item := range spec.Media {
		if item == nil || item.FileRef == nil {
			return nil, fmt.Errorf("spec.media[%d].fileRef is required", i)
		}
		media = append(media, map[string]any{"fileRef": map[string]any{
			"name": item.FileRef.Name, "kind": item.FileRef.Kind, "optional": item.FileRef.Optional,
		}})
	}
	out["media"] = media
	return out, nil
}

// Serialization is not permission to publish: the caller must still authorize,
// validate the candidate and fence the current source and namespace SKU claim.
func renderProductVariantInput(envelope map[string]any, priorSKU string, priorBody []byte, sku, body graphql.Omittable[*string], fullReplacement bool) ([]byte, error) {
	inputSpec, ok := envelope["spec"].(map[string]any)
	if !ok || inputSpec == nil {
		return nil, fmt.Errorf("spec must be an object")
	}
	spec := maps.Clone(inputSpec)
	desiredSKU := ""
	switch {
	case sku.IsSet():
		if value := sku.Value(); value != nil {
			desiredSKU = *value
			spec["sku"] = desiredSKU
		} else {
			spec["sku"] = nil
		}
	case !fullReplacement && priorSKU != "":
		desiredSKU = priorSKU
		spec["sku"] = priorSKU
	default:
		delete(spec, "sku")
	}
	if priorSKU != "" && desiredSKU != priorSKU {
		return nil, fmt.Errorf("spec.sku is immutable once assigned: %w", datastore.ErrConflict)
	}
	contentBody := priorBody
	if fullReplacement {
		contentBody = nil
	}
	if body.IsSet() {
		contentBody = nil
		if value := body.Value(); value != nil {
			contentBody = []byte(*value)
		}
	}
	content := maps.Clone(envelope)
	content["spec"] = spec
	return renderManifest(content, contentBody)
}
