// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate_test

import (
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestPricingMoneyExactAmounts(t *testing.T) {
	for _, amount := range []struct{ input, exact string }{
		{"0", "0"}, {"-0", "0"}, {"+0", "0"}, {"0001.2300", "1.23"}, {"-1.00000001", "-1.00000001"},
		{strings.Repeat("9", 34), strings.Repeat("9", 34)},
		{"+" + strings.Repeat("9", 26) + "." + strings.Repeat("9", 8), strings.Repeat("9", 26) + "." + strings.Repeat("9", 8)},
	} {
		t.Run(amount.input, func(t *testing.T) {
			parsed, err := validate.ParsePricingAmount(amount.input)
			require.NoError(t, err)
			require.Equal(t, amount.exact, parsed.String())
		})
	}
	for _, amount := range []string{"", ".", "1.", ".1", " 1", "1 ", "1e2", "--1", "+", "NaN", "Inf", "\uff11\uff12", "1.000000001", strings.Repeat("9", 35), "+" + strings.Repeat("9", 27) + "." + strings.Repeat("9", 8)} {
		t.Run("invalid/"+amount, func(t *testing.T) {
			_, err := validate.ParsePricingAmount(amount)
			require.Error(t, err)
		})
	}
	exact, err := validate.ParsePricingAmount("9007199254740993.12345678")
	require.NoError(t, err)
	require.Equal(t, "9007199254740993.12345678", exact.String())
}

func TestPricingMoneyCurrencyCatalog(t *testing.T) {
	for _, code := range []string{"USD", "EUR", "JPY", "DEM", "XAU"} {
		require.NoError(t, validate.ValidatePricingCurrency(code), code)
	}
	for _, code := range []string{"", "usd", " USD", "US", "USDD", "U\u015aD", "ZZZ", "XXX", "XTS"} {
		require.Error(t, validate.ValidatePricingCurrency(code), code)
	}
}

func validPricingMoney() *catalog.PricingDefinition {
	return &catalog.PricingDefinition{PriceSet: &catalog.PriceSet{Name: "retail", Prices: []catalog.PriceTemplate{{
		Name: "base", CurrencyCode: "USD", Amount: "0009.9900", Strategy: &catalog.StrategyDefinition{Type: "fixed"},
	}}}}
}

func TestPricingMoneyStructure(t *testing.T) {
	for _, field := range []string{"set name", "name", "duplicate name", "amount", "currencyCode", "strategy", "quantity.min", "quantity.max", "window", "timestamp", "price bound"} {
		t.Run(field, func(t *testing.T) {
			pricing := validPricingMoney()
			price := &pricing.PriceSet.Prices[0]
			at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			expected := "spec.pricing.priceSet"
			switch field {
			case "set name":
				pricing.PriceSet.Name = " "
			case "name":
				price.Name = "\t"
				expected += ".prices[0].name"
			case "duplicate name":
				pricing.PriceSet.Prices = append(pricing.PriceSet.Prices, *price)
				expected += ".prices[1].name"
			case "amount":
				price.Amount = "1e2"
				expected += ".prices[0].amount"
			case "currencyCode":
				price.CurrencyCode = "usd"
				expected += ".prices[0].currencyCode"
			case "strategy":
				price.Strategy = nil
				expected += ".prices[0].strategy"
			case "quantity.min":
				price.Quantity = &catalog.QuantityDefinition{Min: -1}
				expected += ".prices[0].quantity.min"
			case "quantity.max":
				maximum := int32(1)
				price.Quantity = &catalog.QuantityDefinition{Min: 2, Max: &maximum}
				expected += ".prices[0].quantity.max"
			case "window":
				price.ValidFromTime, price.ValidUntilTime = &at, &at
				expected += ".prices[0].validUntilTime"
			case "timestamp":
				invalid := at.In(time.FixedZone("invalid", 24*60*60))
				price.ValidFromTime = &invalid
				expected += ".prices[0].validFromTime"
			case "price bound":
				for len(pricing.PriceSet.Prices) < 65 {
					next := *price
					next.Name = fmt.Sprint(len(pricing.PriceSet.Prices))
					pricing.PriceSet.Prices = append(pricing.PriceSet.Prices, next)
				}
				expected += ".prices"
			}
			require.ErrorContains(t, validate.ValidatePricingMoney(pricing), expected)
		})
	}
	require.NoError(t, validate.ValidatePricingMoney(nil))
	require.NoError(t, validate.ValidatePricingMoney(&catalog.PricingDefinition{}))
	require.NoError(t, validate.ValidatePricingMoney(&catalog.PricingDefinition{PriceSet: &catalog.PriceSet{Name: "empty"}}))
	pricing := validPricingMoney()
	from := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	until := from.Add(time.Nanosecond)
	maximum := int32(2)
	pricing.PriceSet.Prices[0].Quantity = &catalog.QuantityDefinition{Min: maximum, Max: &maximum}
	pricing.PriceSet.Prices[0].ValidFromTime, pricing.PriceSet.Prices[0].ValidUntilTime = &from, &until
	base := pricing.PriceSet.Prices[0]
	for len(pricing.PriceSet.Prices) < 64 {
		price := base
		price.Name = fmt.Sprint(len(pricing.PriceSet.Prices))
		pricing.PriceSet.Prices = append(pricing.PriceSet.Prices, price)
	}
	require.NoError(t, validate.ValidatePricingMoney(pricing))
	require.Equal(t, "0009.9900", pricing.PriceSet.Prices[0].Amount)
}

func TestProductVariantParserEnforcesPricingMoney(t *testing.T) {
	for _, amount := range []string{"0009.9900", "1e2"} {
		manifest := fmt.Sprintf("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: ProductVariant\nmetadata:\n  name: priced\n  namespace: acme-store\nspec:\n  title: Priced\n  sku: priced\n  productRef: {name: parent}\n  pricing:\n    priceSet:\n      name: retail\n      prices:\n      - name: base\n        currencyCode: USD\n        amount: %q\n        strategy: {type: Fixed}\n---\n", amount)
		parsed, _, err := validate.NewParser().ParseResource(strings.NewReader(manifest))
		if amount == "1e2" {
			require.ErrorContains(t, err, "spec.pricing.priceSet.prices[0].amount")
		} else {
			require.NoError(t, err)
			require.Equal(t, amount, parsed.ProductVariant.Spec.Pricing.PriceSet.Prices[0].Amount)
		}
	}
}

func TestPricingAuthoringRejectsLossyBinding(t *testing.T) {
	manifest := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata: {name: priced, namespace: acme-store}
spec:
  title: Priced
  productRef: {name: parent}
  pricing:
    priceSet:
      name: retail
      prices:
      - name: base
        currencyCode: USD
        amount: "9007199254740993.00000001"
        priority: 1
        quantity: {min: 1, max: 2}
        strategy: {type: Fixed}
        eligibility:
          operator: All
          constraints:
          - name: region
            expression: "true"
---
Exact body
`
	for _, test := range []struct{ name, before, after, field string }{
		{"integer amount", `amount: "9007199254740993.00000001"`, "amount: 123", "prices[0].amount"},
		{"fractional amount", `amount: "9007199254740993.00000001"`, "amount: 9007199254740993.00000001", "prices[0].amount"},
		{"numeric set name", "name: retail", "name: 123", "priceSet.name"},
		{"boolean template name", "name: base", "name: true", "prices[0].name"},
		{"numeric constraint name", "name: region", "name: 123", "constraints[0].name"},
		{"boolean expression", `expression: "true"`, "expression: true", "constraints[0].expression"},
		{"fractional minimum", "min: 1", "min: 1.5", "quantity.min"},
		{"fractional maximum", "max: 2", "max: 2.5", "quantity.max"},
		{"null minimum", "min: 1", "min: null", "quantity.min"},
		{"fractional priority", "priority: 1", "priority: 1.5", "prices[0].priority"},
		{"null priority", "priority: 1", "priority: null", "prices[0].priority"},
		{"unknown pricing field", "    priceSet:", "    unexpected: true\n    priceSet:", "spec.pricing.unexpected"},
		{"unknown set field", "name: retail", "name: retail\n      unexpected: true", "priceSet.unexpected"},
		{"unknown template field", "priority: 1", "priority: 1\n        unexpected: true", "prices[0].unexpected"},
		{"unknown quantity field", "{min: 1, max: 2}", "{min: 1, max: 2, unexpected: true}", "quantity.unexpected"},
		{"unknown strategy field", "{type: Fixed}", "{type: Fixed, unexpected: true}", "strategy.unexpected"},
		{"unknown eligibility field", "operator: All", "operator: All\n          unexpected: true", "eligibility.unexpected"},
		{"unknown constraint field", `expression: "true"`, "expression: \"true\"\n            unexpected: true", "constraints[0].unexpected"},
		{"misspelled set field", "priceSet:", "PriceSet:", "spec.pricing.PriceSet"},
		{"misspelled constraints field", "constraints:", "Constraints:", "eligibility.Constraints"},
	} {
		t.Run(test.name, func(t *testing.T) {
			parsed, _, err := validate.NewParser().ParseResource(strings.NewReader(strings.Replace(manifest, test.before, test.after, 1)))
			require.ErrorContains(t, err, test.field)
			require.Nil(t, parsed)
		})
	}
	for _, quantity := range []string{"{}", "{max: null}", "{min: 0, max: 0}"} {
		t.Run("valid quantity "+quantity, func(t *testing.T) {
			content := strings.Replace(manifest, "{min: 1, max: 2}", quantity, 1)
			parsed, body, err := validate.NewParser().ParseResource(strings.NewReader(content))
			require.NoError(t, err)
			price := parsed.ProductVariant.Spec.Pricing.PriceSet.Prices[0]
			require.Equal(t, "9007199254740993.00000001", price.Amount)
			require.Zero(t, price.Quantity.Min)
			if quantity != "{min: 0, max: 0}" {
				require.Nil(t, price.Quantity.Max)
			}
			require.Equal(t, "Exact body\n", string(body))
		})
	}
}

func TestPricingMoneySchemaBounds(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(currentFile), "..", "..", "..", "schemas", "catalog.gitstore.dev", "v1beta1", "variant.schema.json")
	location := (&url.URL{Scheme: "file", Path: path}).String() + "#/$defs/PriceTemplate"
	schema, err := jsonschema.Compile(location)
	require.NoError(t, err)
	for _, amount := range []string{"0009.9900", "+" + strings.Repeat("9", 26) + "." + strings.Repeat("9", 8), "1e2", "1.000000001", strings.Repeat("9", 35)} {
		price := map[string]any{"name": "base", "currencyCode": "USD", "amount": amount, "strategy": map[string]any{"type": "Fixed"}}
		_, parseErr := validate.ParsePricingAmount(amount)
		if parseErr != nil {
			require.Error(t, schema.Validate(price), amount)
		} else {
			require.NoError(t, schema.Validate(price), amount)
		}
	}

	for _, field := range []string{"name", "currencyCode", "quantity"} {
		price := map[string]any{"name": "base", "currencyCode": "USD", "amount": "1", "strategy": map[string]any{"type": "Fixed"}}
		switch field {
		case "name":
			delete(price, field)
		case "currencyCode":
			price[field] = "XXX"
		case "quantity":
			price[field] = map[string]any{"min": -1}
		}
		require.Error(t, schema.Validate(price), field)
	}
}

func TestPricingSchemaMatchesLocalAdmissionBounds(t *testing.T) {
	_, currentFile, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(currentFile), "..", "..", "..", "schemas", "catalog.gitstore.dev", "v1beta1", "variant.schema.json")
	schema, err := jsonschema.Compile((&url.URL{Scheme: "file", Path: path}).String())
	require.NoError(t, err)
	pricingValidator, err := validate.NewPricingValidator()
	require.NoError(t, err)
	for _, test := range []struct {
		name        string
		change      func(set, price map[string]any)
		shouldError bool
	}{
		{"null time bounds", func(_, price map[string]any) {
			price["validFromTime"], price["validUntilTime"] = nil, nil
		}, false},
		{"null constraint name", func(_, price map[string]any) {
			price["eligibility"] = map[string]any{"operator": "All", "constraints": []any{
				map[string]any{"name": nil, "expression": "true"},
			}}
		}, false},
		{"blank set name", func(set, _ map[string]any) { set["name"] = " \t " }, true},
		{"sixteen constraints", func(_, price map[string]any) {
			constraints := make([]any, 16)
			for i := range constraints {
				constraints[i] = map[string]any{"expression": "true"}
			}
			price["eligibility"] = map[string]any{"operator": "All", "constraints": constraints}
		}, false},
		{"seventeen constraints", func(_, price map[string]any) {
			constraints := make([]any, 17)
			for i := range constraints {
				constraints[i] = map[string]any{"expression": "true"}
			}
			price["eligibility"] = map[string]any{"operator": "All", "constraints": constraints}
		}, true},
		{"expression at byte limit", func(_, price map[string]any) {
			price["eligibility"] = map[string]any{"operator": "All", "constraints": []any{
				map[string]any{"expression": strings.Repeat(" ", 4092) + "true"},
			}}
		}, false},
		{"expression above byte limit", func(_, price map[string]any) {
			price["eligibility"] = map[string]any{"operator": "All", "constraints": []any{
				map[string]any{"expression": strings.Repeat(" ", 4093) + "true"},
			}}
		}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			price := map[string]any{"name": "base", "currencyCode": "USD", "amount": "9007199254740993.00000001",
				"strategy": map[string]any{"type": "Fixed"}}
			set := map[string]any{"name": "retail", "prices": []any{price}}
			test.change(set, price)
			manifest := map[string]any{
				"apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "ProductVariant",
				"metadata": map[string]any{"name": "priced", "namespace": "acme-store"},
				"spec": map[string]any{"title": "Priced", "productRef": map[string]any{"name": "parent"},
					"pricing": map[string]any{"priceSet": set}},
			}
			raw, err := yaml.Marshal(manifest)
			require.NoError(t, err)
			parsed, _, admissionErr := validate.NewParser().ParseResource(strings.NewReader("---\n" + string(raw) + "---\n"))
			if admissionErr == nil {
				_, admissionErr = pricingValidator.Validate(t.Context(), []catalog.ProductVariantSpec{parsed.ProductVariant.Spec})
			}
			schemaErr := schema.Validate(manifest)
			if test.shouldError {
				require.Error(t, admissionErr)
				require.Error(t, schemaErr)
			} else {
				require.NoError(t, admissionErr)
				require.NoError(t, schemaErr)
			}
		})
	}
}
