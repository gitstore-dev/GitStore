// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

const storedPricingFixture = `{"priceSet":{"name":"retail","prices":[{"name":"base","currencyCode":"USD","amount":"9007199254740993.00000001","priority":0,"quantity":{"min":0,"max":null},"strategy":{"type":"fixedUnitPrice"},"eligibility":{"operator":"All","constraints":[{"name":"region","expression":"region.code == \"US\""}]}}]}}`

func TestDecodeStoredPricingPreservesExactModel(t *testing.T) {
	decoded, err := DecodeStoredPricing(json.RawMessage(storedPricingFixture))
	require.NoError(t, err)
	price := decoded.PriceSet.Prices[0]
	require.Equal(t, "9007199254740993.00000001", price.Amount)
	require.Equal(t, `region.code == "US"`, price.Eligibility.Constraints[0].Expression)
	require.Nil(t, price.Quantity.Max)
	raw, err := json.Marshal(decoded)
	require.NoError(t, err)
	again, err := DecodeStoredPricing(raw)
	require.NoError(t, err)
	require.Equal(t, decoded, again, "stored Go and authored field casing must agree")
	for _, raw := range []string{"null", "{}", `{"priceSet":null}`, `{"priceSet":{"name":"empty","prices":[]}}`, `{"priceSet":{"name":"empty","prices":null}}`} {
		_, err := DecodeStoredPricing(json.RawMessage(raw))
		require.NoError(t, err)
	}
}

func TestDecodeStoredPricingRejectsMalformedInsteadOfSubstituting(t *testing.T) {
	replace := func(from, to string) string { return strings.Replace(storedPricingFixture, from, to, 1) }
	cases := map[string]string{
		"amount-null":        replace(`"amount":"9007199254740993.00000001"`, `"amount":null`),
		"amount-number":      replace(`"amount":"9007199254740993.00000001"`, `"amount":12.5`),
		"amount-invalid":     replace(`9007199254740993.00000001`, "1e2"),
		"amount-missing":     replace(`"amount":"9007199254740993.00000001",`, ""),
		"currency-null":      replace(`"currencyCode":"USD"`, `"currencyCode":null`),
		"currency-unknown":   replace(`"USD"`, `"ZZZ"`),
		"strategy-null":      replace(`"strategy":{"type":"fixedUnitPrice"}`, `"strategy":null`),
		"strategy-missing":   replace(`"strategy":{"type":"fixedUnitPrice"},`, ""),
		"strategy-type":      replace(`"fixedUnitPrice"`, `"not-a-strategy"`),
		"priority-null":      replace(`"priority":0`, `"priority":null`),
		"minimum-null":       replace(`"min":0`, `"min":null`),
		"minimum-negative":   replace(`"min":0`, `"min":-1`),
		"maximum-negative":   replace(`"max":null`, `"max":-1`),
		"rule-null":          replace(`{"name":"region","expression":"region.code == \"US\""}`, "null"),
		"expression-null":    replace(`"expression":"region.code == \"US\""`, `"expression":null`),
		"expression-missing": replace(`,"expression":"region.code == \"US\""`, ""),
		"operator-null":      replace(`"operator":"All"`, `"operator":null`),
		"operator-unknown":   replace(`"operator":"All"`, `"operator":"Whatever"`),
		"name-null":          replace(`"name":"base"`, `"name":null`),
		"unknown-field":      replace(`"priority":0`, `"priority":0,"unexpected":true`),
		"duplicate-field":    replace(`"priority":0`, `"priority":0,"Priority":1`),
		"duplicate-rule":     replace(`"expression":"region.code == \"US\""`, `"expression":"true","Expression":"false"`),
		"invalid-utf8":       replace("base", "\xff"),
		"trailing-document":  storedPricingFixture + "{}",
		"invalid-time":       replace(`"priority":0`, `"priority":0,"validFromTime":"invalid"`),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			decoded, err := DecodeStoredPricing(json.RawMessage(raw))
			require.Error(t, err)
			require.Nil(t, decoded)
			require.Contains(t, err.Error(), "spec.pricing")
		})
	}
	for _, raw := range []string{
		`{"priceSet":{"name":"oversized","prices":[` + strings.Repeat("{},", 64) + "{}]}}",
		strings.Replace(storedPricingFixture, `{"name":"region","expression":"region.code == \"US\""}`, strings.Repeat(`{"expression":"true"},`, 16)+`{"expression":"true"}`, 1),
	} {
		_, err := DecodeStoredPricing(json.RawMessage(raw))
		require.Error(t, err)
	}
}
