// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
)

// DecodeStoredPricing rejects lossy legacy/corrupt projections. It does not
// compile or evaluate conditions, nor certify current admission evidence.
func DecodeStoredPricing(raw json.RawMessage) (*catalog.PricingDefinition, error) {
	if pricingSourceNull(raw) {
		return nil, nil
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("stored spec.pricing: invalid UTF-8")
	}
	fields, err := pricingSourceObject(raw, "spec.pricing", "priceSet")
	if err != nil {
		return nil, err
	}
	pricing := &catalog.PricingDefinition{}
	if pricingSourceNull(fields["priceSet"]) {
		return pricing, nil
	}
	set, err := pricingSourceObject(fields["priceSet"], "spec.pricing.priceSet", "name", "prices")
	if err != nil {
		return nil, err
	}
	if err := pricingSourceRequired(set, "spec.pricing.priceSet", "name"); err != nil {
		return nil, err
	}
	pricing.PriceSet = &catalog.PriceSet{}
	if err := json.Unmarshal(set["name"], &pricing.PriceSet.Name); err != nil {
		return nil, fmt.Errorf("stored spec.pricing.priceSet.name: expected text")
	}
	prices, err := pricingSourceArray(set["prices"], "spec.pricing.priceSet.prices", pricingPricesPerVariant)
	if err != nil {
		return nil, err
	}
	for i, rawPrice := range prices {
		path := fmt.Sprintf("spec.pricing.priceSet.prices[%d]", i)
		if err := checkStoredPriceShape(rawPrice, path); err != nil {
			return nil, err
		}
		var price catalog.PriceTemplate
		if err := json.Unmarshal(rawPrice, &price); err != nil {
			return nil, fmt.Errorf("stored %s: invalid price field types or timestamps", path)
		}
		if eligibility := price.Eligibility; eligibility != nil {
			switch eligibility.Operator {
			case "All", "Any", "ALL", "ANY":
			default:
				return nil, fmt.Errorf("stored %s.eligibility.operator: unrecognized operator", path)
			}
			for j, constraint := range eligibility.Constraints {
				if constraint.Expression == "" {
					return nil, fmt.Errorf("stored %s.eligibility.constraints[%d].expression: required text", path, j)
				}
			}
		}
		pricing.PriceSet.Prices = append(pricing.PriceSet.Prices, price)
	}
	if err := ValidatePricingMoney(pricing); err != nil {
		return nil, fmt.Errorf("stored pricing: %w", err)
	}
	if _, err := pricingPreflight([]catalog.ProductVariantSpec{{Pricing: pricing}}); err != nil {
		return nil, fmt.Errorf("stored pricing: %w", err)
	}
	return pricing, nil
}

func checkStoredPriceShape(raw json.RawMessage, path string) error {
	fields, err := pricingSourceObject(raw, path, "name", "currencyCode", "amount", "priority",
		"validFromTime", "validUntilTime", "strategy", "quantity", "eligibility")
	if err != nil {
		return err
	}
	if err := pricingSourceRequired(fields, path, "name", "currencyCode", "amount"); err != nil {
		return err
	}
	if priority, exists := fields["priority"]; exists && pricingSourceNull(priority) {
		return fmt.Errorf("stored %s.priority: null is not a default value", path)
	}
	if !pricingSourceNull(fields["quantity"]) {
		quantity, err := pricingSourceObject(fields["quantity"], path+".quantity", "min", "max")
		if err != nil {
			return err
		}
		if minimum, exists := quantity["min"]; exists && pricingSourceNull(minimum) {
			return fmt.Errorf("stored %s.quantity.min: null is not a default value", path)
		}
	}
	if !pricingSourceNull(fields["strategy"]) {
		strategy, err := pricingSourceObject(fields["strategy"], path+".strategy", "type")
		if err != nil {
			return err
		}
		if err := pricingSourceRequired(strategy, path+".strategy", "type"); err != nil {
			return err
		}
	}
	if !pricingSourceNull(fields["eligibility"]) {
		eligibility, err := pricingSourceObject(fields["eligibility"], path+".eligibility", "operator", "constraints")
		if err != nil {
			return err
		}
		if err := pricingSourceRequired(eligibility, path+".eligibility", "operator"); err != nil {
			return err
		}
		constraints, err := pricingSourceArray(eligibility["constraints"], path+".eligibility.constraints", pricingConstraintsPerPrice)
		if err != nil {
			return err
		}
		for i, rawConstraint := range constraints {
			path := fmt.Sprintf("%s.eligibility.constraints[%d]", path, i)
			constraint, err := pricingSourceObject(rawConstraint, path, "name", "expression")
			if err != nil {
				return err
			}
			if err := pricingSourceRequired(constraint, path, "expression"); err != nil {
				return err
			}
		}
	}
	return nil
}

func pricingSourceNull(raw json.RawMessage) bool {
	return len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func pricingSourceRequired(fields map[string]json.RawMessage, path string, names ...string) error {
	for _, name := range names {
		if pricingSourceNull(fields[name]) {
			return fmt.Errorf("stored %s.%s: required non-null value", path, name)
		}
	}
	return nil
}

func pricingSourceObject(raw json.RawMessage, path string, allowed ...string) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("stored %s: expected object", path)
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, fmt.Errorf("stored %s: malformed object", path)
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("stored %s: invalid field", path)
		}
		canonical := ""
		for _, name := range allowed {
			if strings.EqualFold(name, key) {
				canonical = name
				break
			}
		}
		if _, exists := fields[canonical]; canonical == "" || exists {
			return nil, fmt.Errorf("stored %s: unsupported or repeated field", path)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("stored %s: malformed value", path)
		}
		fields[canonical] = value
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim('}') {
		return nil, fmt.Errorf("stored %s: unterminated object", path)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("stored %s: trailing content", path)
	}
	return fields, nil
}

func pricingSourceArray(raw json.RawMessage, path string, limit int) ([]json.RawMessage, error) {
	if pricingSourceNull(raw) {
		return nil, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('[') {
		return nil, fmt.Errorf("stored %s: expected list", path)
	}
	var values []json.RawMessage
	for decoder.More() {
		if len(values) >= limit {
			return nil, fmt.Errorf("stored %s: list exceeds its bound", path)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, fmt.Errorf("stored %s: malformed list item", path)
		}
		values = append(values, value)
	}
	end, err := decoder.Token()
	if err != nil || end != json.Delim(']') {
		return nil, fmt.Errorf("stored %s: unterminated list", path)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("stored %s: trailing content", path)
	}
	return values, nil
}
