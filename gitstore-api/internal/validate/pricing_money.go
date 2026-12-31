// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/shopspring/decimal"
	"golang.org/x/text/currency"
)

const (
	pricingAmountGrammar        = `^[+-]?[0-9]+(\.[0-9]+)?$`
	pricingAmountBytes          = 36
	pricingAmountDigits         = 34
	pricingAmountFractionDigits = 8
)

var pricingAmountPattern = regexp.MustCompile(pricingAmountGrammar)

// Check authored fields before YAML binding discards unknown keys, coerces
// scalar types or replaces explicit nulls with defaults.
func validatePricingSourceFields(spec map[string]any) error {
	pricing, _ := spec["pricing"].(map[string]any)
	if err := pricingObjectFields(pricing, "spec.pricing", "priceSet"); err != nil {
		return err
	}
	set, _ := pricing["priceSet"].(map[string]any)
	if err := pricingObjectFields(set, "spec.pricing.priceSet", "name", "prices"); err != nil {
		return err
	}
	if err := pricingTextScalars(set, "spec.pricing.priceSet", false, "name"); err != nil {
		return err
	}
	prices, _ := set["prices"].([]any)
	if len(prices) > pricingPricesPerVariant {
		return &PricingFieldError{Field: "spec.pricing.priceSet.prices", Reason: "must contain at most 64 templates"}
	}
	for i, value := range prices {
		price, _ := value.(map[string]any)
		path := fmt.Sprintf("spec.pricing.priceSet.prices[%d]", i)
		if err := pricingObjectFields(price, path, "name", "currencyCode", "amount", "priority",
			"validFromTime", "validUntilTime", "quantity", "strategy", "eligibility"); err != nil {
			return err
		}
		if err := pricingTextScalars(price, path, false, "name", "currencyCode", "amount"); err != nil {
			return err
		}
		if err := pricingIntegerScalar(price, path, "priority", false); err != nil {
			return err
		}
		quantity, _ := price["quantity"].(map[string]any)
		if err := pricingObjectFields(quantity, path+".quantity", "min", "max"); err != nil {
			return err
		}
		if err := pricingIntegerScalar(quantity, path+".quantity", "min", false); err != nil {
			return err
		}
		if err := pricingIntegerScalar(quantity, path+".quantity", "max", true); err != nil {
			return err
		}
		strategy, _ := price["strategy"].(map[string]any)
		if err := pricingObjectFields(strategy, path+".strategy", "type"); err != nil {
			return err
		}
		if err := pricingTextScalars(strategy, path+".strategy", false, "type"); err != nil {
			return err
		}
		eligibility, _ := price["eligibility"].(map[string]any)
		if err := pricingObjectFields(eligibility, path+".eligibility", "operator", "constraints"); err != nil {
			return err
		}
		if err := pricingTextScalars(eligibility, path+".eligibility", false, "operator"); err != nil {
			return err
		}
		constraints, _ := eligibility["constraints"].([]any)
		if len(constraints) > pricingConstraintsPerPrice {
			return &PricingFieldError{Field: path + ".eligibility.constraints", Reason: "must contain at most 16 constraints"}
		}
		for j, value := range constraints {
			constraint, _ := value.(map[string]any)
			constraintPath := fmt.Sprintf("%s.eligibility.constraints[%d]", path, j)
			if err := pricingObjectFields(constraint, constraintPath, "name", "expression"); err != nil {
				return err
			}
			if err := pricingTextScalars(constraint, constraintPath, true, "name"); err != nil {
				return err
			}
			if err := pricingTextScalars(constraint, constraintPath, false, "expression"); err != nil {
				return err
			}
		}
	}
	return nil
}

func pricingObjectFields(object map[string]any, path string, allowed ...string) error {
	for field := range object {
		if !slices.Contains(allowed, field) {
			return &PricingFieldError{Field: path + "." + field, Reason: "is not a supported pricing field"}
		}
	}
	return nil
}

func pricingTextScalars(object map[string]any, path string, nullable bool, fields ...string) error {
	for _, field := range fields {
		if value, present := object[field]; present && !(nullable && value == nil) {
			if _, ok := value.(string); !ok {
				return &PricingFieldError{Field: path + "." + field, Reason: "must be a string"}
			}
		}
	}
	return nil
}

func pricingIntegerScalar(object map[string]any, path, field string, nullable bool) error {
	if value, present := object[field]; present && !(nullable && value == nil) {
		switch value.(type) {
		case int, int64, uint64:
		default:
			return &PricingFieldError{Field: path + "." + field, Reason: "must be an integer"}
		}
	}
	return nil
}

func ParsePricingAmount(amount string) (decimal.Decimal, error) {
	if len(amount) > pricingAmountBytes || !pricingAmountPattern.MatchString(amount) {
		return decimal.Decimal{}, fmt.Errorf("amount must be an ASCII decimal of at most 36 bytes, without exponent notation")
	}
	digits := strings.TrimPrefix(strings.TrimPrefix(amount, "+"), "-")
	integer, fraction, hasFraction := strings.Cut(digits, ".")
	if len(integer)+len(fraction) > pricingAmountDigits || (hasFraction && len(fraction) > pricingAmountFractionDigits) {
		return decimal.Decimal{}, fmt.Errorf("amount must have at most 34 total and 8 fractional digits")
	}
	return decimal.NewFromString(amount)
}

func ValidatePricingCurrency(code string) error {
	if len(code) != 3 || code == "XXX" || code == "XTS" {
		return fmt.Errorf("currencyCode must be a supported three-letter uppercase currency, excluding XXX and XTS")
	}
	for i := range code {
		if code[i] < 'A' || code[i] > 'Z' {
			return fmt.Errorf("currencyCode must use exactly three uppercase ASCII letters")
		}
	}
	if _, err := currency.ParseISO(code); err != nil {
		return fmt.Errorf("currencyCode %q is not in the supported currency catalog", code)
	}
	return nil
}

func ValidatePricingMoney(pricing *catalog.PricingDefinition) error {
	if pricing == nil || pricing.PriceSet == nil {
		return nil
	}
	set := pricing.PriceSet
	if strings.TrimSpace(set.Name) == "" {
		return &PricingFieldError{Field: "spec.pricing.priceSet.name", Reason: "must be nonblank"}
	}
	if len(set.Prices) > pricingPricesPerVariant {
		return &PricingFieldError{Field: "spec.pricing.priceSet.prices", Reason: "must contain at most 64 templates"}
	}
	names := make(map[string]struct{}, len(set.Prices))
	for i, price := range set.Prices {
		path := fmt.Sprintf("spec.pricing.priceSet.prices[%d]", i)
		if strings.TrimSpace(price.Name) == "" {
			return &PricingFieldError{Field: path + ".name", Reason: "must be nonblank"}
		}
		if _, exists := names[price.Name]; exists {
			return &PricingFieldError{Field: path + ".name", Reason: "duplicates an earlier template"}
		}
		names[price.Name] = struct{}{}
		if _, err := ParsePricingAmount(price.Amount); err != nil {
			return &PricingFieldError{Field: path + ".amount", Reason: err.Error()}
		}
		if err := ValidatePricingCurrency(price.CurrencyCode); err != nil {
			return &PricingFieldError{Field: path + ".currencyCode", Reason: err.Error()}
		}
		if price.Strategy == nil {
			return &PricingFieldError{Field: path + ".strategy", Reason: "is required"}
		}
		if _, ok := validStrategyTypes[price.Strategy.Type]; !ok {
			return &PricingFieldError{Field: path + ".strategy.type", Reason: "is not a recognised value"}
		}
		if price.ValidFromTime != nil {
			if _, err := price.ValidFromTime.MarshalText(); err != nil {
				return &PricingFieldError{Field: path + ".validFromTime", Reason: err.Error()}
			}
		}
		if price.ValidUntilTime != nil {
			if _, err := price.ValidUntilTime.MarshalText(); err != nil {
				return &PricingFieldError{Field: path + ".validUntilTime", Reason: err.Error()}
			}
		}
		if price.ValidFromTime != nil && price.ValidUntilTime != nil && !price.ValidUntilTime.After(*price.ValidFromTime) {
			return &PricingFieldError{Field: path + ".validUntilTime", Reason: "must be after validFromTime"}
		}
		if price.Quantity != nil {
			if price.Quantity.Min < 0 {
				return &PricingFieldError{Field: path + ".quantity.min", Reason: "must be nonnegative"}
			}
			if price.Quantity.Max != nil && (*price.Quantity.Max < 0 || *price.Quantity.Max < price.Quantity.Min) {
				return &PricingFieldError{Field: path + ".quantity.max", Reason: "must be nonnegative and >= quantity.min"}
			}
		}
	}
	return nil
}
