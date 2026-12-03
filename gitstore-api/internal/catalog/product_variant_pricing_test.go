// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func pricingDigestFixture() *PricingDefinition {
	from := time.Date(2026, 1, 1, 0, 0, 0, 123, time.UTC)
	until := from.Add(time.Hour)
	maximum := int32(10)
	return &PricingDefinition{PriceSet: &PriceSet{Name: "retail", Prices: []PriceTemplate{{
		Name: "base", CurrencyCode: "USD", Amount: "9007199254740993.00000001", Priority: -2,
		Strategy: &StrategyDefinition{Type: "fixedUnitPrice"}, Quantity: &QuantityDefinition{Min: 1, Max: &maximum},
		ValidFromTime: &from, ValidUntilTime: &until,
		Eligibility: &EligibilityDefinition{Operator: "All", Constraints: []PriceRuleConstraint{
			{Name: "region", Expression: `region.code == "US"`}, {Name: "enabled", Expression: "true"},
		}},
	}}}}
}

func TestProductVariantPricingDigestBindsExactContent(t *testing.T) {
	base := pricingDigestFixture()
	original, err := json.Marshal(base)
	require.NoError(t, err)
	expected, err := ProductVariantPricingDigest(base)
	require.NoError(t, err)
	require.Equal(t, "eb15fa84ffb81304a4eed2479faf80dffdd7484caa16837d1a6f24ded07a5164", expected)
	cases := map[string]func(*PricingDefinition){
		"set-name":        func(p *PricingDefinition) { p.PriceSet.Name += "x" },
		"template-name":   func(p *PricingDefinition) { p.PriceSet.Prices[0].Name += "x" },
		"amount-value":    func(p *PricingDefinition) { p.PriceSet.Prices[0].Amount = "9007199254740992.00000001" },
		"amount-text":     func(p *PricingDefinition) { p.PriceSet.Prices[0].Amount = "0" + p.PriceSet.Prices[0].Amount },
		"currency":        func(p *PricingDefinition) { p.PriceSet.Prices[0].CurrencyCode = "EUR" },
		"priority":        func(p *PricingDefinition) { p.PriceSet.Prices[0].Priority++ },
		"strategy":        func(p *PricingDefinition) { p.PriceSet.Prices[0].Strategy.Type = "percentage" },
		"strategy-null":   func(p *PricingDefinition) { p.PriceSet.Prices[0].Strategy = nil },
		"quantity-min":    func(p *PricingDefinition) { p.PriceSet.Prices[0].Quantity.Min++ },
		"quantity-max":    func(p *PricingDefinition) { *p.PriceSet.Prices[0].Quantity.Max++ },
		"quantity-no-max": func(p *PricingDefinition) { p.PriceSet.Prices[0].Quantity.Max = nil },
		"quantity-null":   func(p *PricingDefinition) { p.PriceSet.Prices[0].Quantity = nil },
		"from-instant": func(p *PricingDefinition) {
			changed := p.PriceSet.Prices[0].ValidFromTime.Add(time.Nanosecond)
			p.PriceSet.Prices[0].ValidFromTime = &changed
		},
		"until-null":       func(p *PricingDefinition) { p.PriceSet.Prices[0].ValidUntilTime = nil },
		"operator":         func(p *PricingDefinition) { p.PriceSet.Prices[0].Eligibility.Operator = "Any" },
		"eligibility-null": func(p *PricingDefinition) { p.PriceSet.Prices[0].Eligibility = nil },
		"constraint-name":  func(p *PricingDefinition) { p.PriceSet.Prices[0].Eligibility.Constraints[0].Name += "x" },
		"expression-text":  func(p *PricingDefinition) { p.PriceSet.Prices[0].Eligibility.Constraints[0].Expression += " " },
		"constraint-order": func(p *PricingDefinition) {
			constraints := p.PriceSet.Prices[0].Eligibility.Constraints
			constraints[0], constraints[1] = constraints[1], constraints[0]
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var changed PricingDefinition
			require.NoError(t, json.Unmarshal(original, &changed))
			mutate(&changed)
			actual, err := ProductVariantPricingDigest(&changed)
			require.NoError(t, err)
			require.NotEqual(t, expected, actual)
		})
	}
	set := base.PriceSet
	set.Prices = append(set.Prices, PriceTemplate{
		Name: "other", CurrencyCode: "USD", Amount: "1.00", Strategy: &StrategyDefinition{Type: "fixedUnitPrice"},
	})
	first, err := ProductVariantPricingDigest(base)
	require.NoError(t, err)
	set.Prices[0], set.Prices[1] = set.Prices[1], set.Prices[0]
	second, err := ProductVariantPricingDigest(base)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	left, right := pricingDigestFixture(), pricingDigestFixture()
	left.PriceSet.Prices[0].Name, left.PriceSet.Prices[0].CurrencyCode = "ab", "c"
	right.PriceSet.Prices[0].Name, right.PriceSet.Prices[0].CurrencyCode = "a", "bc"
	first, err = ProductVariantPricingDigest(left)
	require.NoError(t, err)
	second, err = ProductVariantPricingDigest(right)
	require.NoError(t, err)
	require.NotEqual(t, first, second, "length framing must distinguish adjacent text fields")
}

func TestProductVariantPricingDigestRepresentation(t *testing.T) {
	price := pricingDigestFixture()
	before, err := json.Marshal(price)
	require.NoError(t, err)
	expected, err := ProductVariantPricingDigest(price)
	require.NoError(t, err)
	sameInstant := price.PriceSet.Prices[0].ValidFromTime.In(time.FixedZone("elsewhere", -3600))
	price.PriceSet.Prices[0].ValidFromTime = &sameInstant
	actual, err := ProductVariantPricingDigest(price)
	require.NoError(t, err)
	require.Equal(t, expected, actual, "timestamp binding uses the instant, not its zone spelling")
	var roundTrip PricingDefinition
	require.NoError(t, json.Unmarshal(before, &roundTrip))
	raw, err := yaml.Marshal(roundTrip)
	require.NoError(t, err)
	var authored PricingDefinition
	require.NoError(t, yaml.Unmarshal(raw, &authored))
	actual, err = ProductVariantPricingDigest(&authored)
	require.NoError(t, err)
	require.Equal(t, expected, actual, "typed JSON/YAML paths must preserve exact money and expression text")
	after, err := json.Marshal(authored)
	require.NoError(t, err)
	require.Equal(t, before, after)

	empty := &PricingDefinition{PriceSet: &PriceSet{}}
	nilPrices, err := ProductVariantPricingDigest(empty)
	require.NoError(t, err)
	empty.PriceSet.Prices = []PriceTemplate{}
	emptyPrices, err := ProductVariantPricingDigest(empty)
	require.NoError(t, err)
	require.Equal(t, nilPrices, emptyPrices, "nil and empty lists represent the same admitted list")
	absent, err := ProductVariantPricingDigest(nil)
	require.NoError(t, err)
	noSet, err := ProductVariantPricingDigest(&PricingDefinition{})
	require.NoError(t, err)
	require.NotEqual(t, absent, noSet, "optional object presence remains bound")
	require.NotEqual(t, noSet, nilPrices)

	price = pricingDigestFixture()
	price.PriceSet.Prices[0].Quantity = &QuantityDefinition{}
	unbounded, err := ProductVariantPricingDigest(price)
	require.NoError(t, err)
	zero := int32(0)
	price.PriceSet.Prices[0].Quantity.Max = &zero
	bounded, err := ProductVariantPricingDigest(price)
	require.NoError(t, err)
	require.NotEqual(t, unbounded, bounded, "a missing bound is not a zero bound")
}

func TestProductVariantPricingDigestRejectsLossyEncoding(t *testing.T) {
	for _, mutate := range []func(*PricingDefinition){
		func(p *PricingDefinition) { p.PriceSet.Name = "\xff" },
		func(p *PricingDefinition) { p.PriceSet.Prices[0].Amount = "\xfe" },
		func(p *PricingDefinition) { p.PriceSet.Prices[0].Strategy.Type = "\xff" },
		func(p *PricingDefinition) { p.PriceSet.Prices[0].Eligibility.Constraints[0].Expression = "\xff" },
		func(p *PricingDefinition) {
			invalid := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
			p.PriceSet.Prices[0].ValidUntilTime = &invalid
		},
	} {
		price := pricingDigestFixture()
		mutate(price)
		digest, err := ProductVariantPricingDigest(price)
		require.Error(t, err)
		require.Empty(t, digest)
	}
	invalidPrice := pricingDigestFixture()
	invalidPrice.PriceSet.Prices[0].Amount = "not-a-decimal"
	digest, err := ProductVariantPricingDigest(invalidPrice)
	require.NoError(t, err, "a content hash is not an assertion of monetary validity")
	require.Len(t, digest, 64)
	require.Equal(t, strings.ToLower(digest), digest)
}
