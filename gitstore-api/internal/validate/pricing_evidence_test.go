// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/stretchr/testify/require"
)

func TestPricingProfileDigestBindsPolicyAndDependencyBehaviour(t *testing.T) {
	profile := currentPricingProfile()
	expected := pricingProfileDigest(profile)
	require.Equal(t, expected, PricingProfileDigest())
	cases := map[string]func(*pricingProfile){
		"expressions": func(p *pricingProfile) { p.ExpressionConformanceDigest += "-changed" },
		"policy": func(p *pricingProfile) {
			p.Rules = append(append([]string(nil), p.Rules...), "region.extra")
		},
		"bound": func(p *pricingProfile) {
			p.Limits = append([]pricingProfileLimit(nil), p.Limits...)
			p.Limits[0].Maximum++
		},
		"money":    func(p *pricingProfile) { p.MoneyGrammar += "|exponent" },
		"amounts":  func(p *pricingProfile) { p.AmountConformanceDigest += "-changed" },
		"catalog":  func(p *pricingProfile) { p.CurrencyCatalogDigest += "-changed" },
		"unicode":  func(p *pricingProfile) { p.UnicodeVersion += "-changed" },
		"strategy": func(p *pricingProfile) { p.Strategies = append(append([]string(nil), p.Strategies...), "new") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			changed := currentPricingProfile()
			mutate(&changed)
			require.NotEqual(t, expected, pricingProfileDigest(changed))
		})
	}
}

// A failure here means a dependency changed what pricing validation accepts:
// review the profile before updating the expectation, because the profile
// digest changes and invalidates stored pricing evidence.
func TestPricingConformanceCorporaMatchProfileExpectations(t *testing.T) {
	compiler, err := newPricingCELCompiler()
	require.NoError(t, err)
	for _, c := range pricingExpressionConformanceCorpus() {
		outcome := pricingExpressionOutcome(compiler, c.source)
		require.Equal(t, c.accept, strings.HasPrefix(outcome, "accept:"), "expression %.60q: %s", c.source, outcome)
	}
	for _, c := range pricingAmountConformanceCorpus() {
		require.Equal(t, c.canonical, pricingAmountOutcome(c.amount), "amount %q", c.amount)
	}
	require.Equal(t, pricingExpressionConformanceDigest(), pricingExpressionConformanceDigest())
}

func TestPricingEvidenceBindsOwnerExactContentAndCheckedCount(t *testing.T) {
	pricing, err := DecodeStoredPricing([]byte(storedPricingFixture))
	require.NoError(t, err)
	v, err := NewPricingValidator()
	require.NoError(t, err)
	evidence, err := v.CheckPricing(t.Context(), "variant-a", pricing)
	require.NoError(t, err)
	require.Equal(t, 1, evidence.CheckedExpressions)
	require.True(t, PricingEvidenceMatches(evidence, "variant-a", pricing))
	require.False(t, PricingEvidenceMatches(evidence, "variant-b", pricing))
	require.False(t, PricingEvidenceMatches(nil, "variant-a", pricing))
	for _, mutate := range []func(*catalog.ProductVariantPricingEvidence){
		func(e *catalog.ProductVariantPricingEvidence) { e.ProfileID = "old" },
		func(e *catalog.ProductVariantPricingEvidence) { e.ProfileDigest = "old" },
		func(e *catalog.ProductVariantPricingEvidence) { e.PricingDigest = "old" },
		func(e *catalog.ProductVariantPricingEvidence) { e.CheckedExpressions++ },
		func(e *catalog.ProductVariantPricingEvidence) { e.CheckedExpressions = -1 },
	} {
		changed := *evidence
		mutate(&changed)
		require.False(t, PricingEvidenceMatches(&changed, "variant-a", pricing))
	}
	price := &pricing.PriceSet.Prices[0]
	price.Amount = "09007199254740993.00000001"
	require.False(t, PricingEvidenceMatches(evidence, "variant-a", pricing), "equal numeric value is not equal authored content")
	price.Amount = "9007199254740993.00000001"
	price.Eligibility.Constraints[0].Expression += " "
	require.False(t, PricingEvidenceMatches(evidence, "variant-a", pricing), "expression text is exact")
}

func TestPricingEvidenceNeverCertifiesFailedOrUnavailableChecks(t *testing.T) {
	pricing, err := DecodeStoredPricing([]byte(storedPricingFixture))
	require.NoError(t, err)
	var unavailable *PricingValidator
	evidence, err := unavailable.CheckPricing(t.Context(), "variant-a", pricing)
	require.ErrorIs(t, err, ErrPricingValidatorUnavailable)
	require.Nil(t, evidence)
	v, err := NewPricingValidator()
	require.NoError(t, err)
	for _, amount := range []string{"1e2", ""} {
		pricing.PriceSet.Prices[0].Amount = amount
		evidence, err = v.CheckPricing(t.Context(), "variant-a", pricing)
		require.Error(t, err)
		require.Nil(t, evidence)
	}
	pricing.PriceSet.Prices[0].Amount = "1"
	pricing.PriceSet.Prices[0].Eligibility.Operator = "unknown"
	evidence, err = v.CheckPricing(t.Context(), "variant-a", pricing)
	require.Error(t, err)
	require.Nil(t, evidence)
	pricing.PriceSet.Prices[0].Eligibility.Operator = "All"
	pricing.PriceSet.Prices[0].Eligibility.Constraints[0].Expression = "customer.vip"
	evidence, err = v.CheckPricing(t.Context(), "variant-a", pricing)
	var fieldError *PricingFieldError
	require.ErrorAs(t, err, &fieldError)
	require.Nil(t, evidence)
}

func TestPricingEvidenceNoWorkAndPartialFailureAreDistinct(t *testing.T) {
	var unavailable *PricingValidator
	evidence, err := unavailable.CheckPricing(t.Context(), "variant-a", nil)
	require.NoError(t, err)
	require.Zero(t, evidence.CheckedExpressions)
	require.True(t, PricingEvidenceMatches(evidence, "variant-a", nil))
	for _, owner := range []string{"", " ", "\xff"} {
		failed, err := unavailable.CheckPricing(t.Context(), owner, nil)
		require.Error(t, err)
		require.Nil(t, failed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	evidence, err = unavailable.CheckPricing(ctx, "variant-a", nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, evidence)
	pricing, err := DecodeStoredPricing([]byte(storedPricingFixture))
	require.NoError(t, err)
	pricing.PriceSet.Prices[0].Eligibility.Constraints = append(pricing.PriceSet.Prices[0].Eligibility.Constraints, catalog.PriceRuleConstraint{Expression: "true"})
	calls := 0
	failure := errors.New("compiler disconnected")
	v := &PricingValidator{gate: newPricingCompileGate(), compiler: pricingCompileFunc(func(string) (uint64, error) {
		calls++
		if calls == 2 {
			return 0, errors.Join(ErrPricingValidatorUnavailable, failure)
		}
		return 1, nil
	})}
	evidence, err = v.CheckPricing(t.Context(), "variant-a", pricing)
	require.ErrorIs(t, err, failure)
	require.Equal(t, 2, calls)
	require.Nil(t, evidence, "partial checked counts must never become positive evidence")
}

func TestPricingCandidateEvidenceCountsEachOwnerWithoutRecompiling(t *testing.T) {
	first, err := DecodeStoredPricing([]byte(storedPricingFixture))
	require.NoError(t, err)
	second, err := DecodeStoredPricing([]byte(storedPricingFixture))
	require.NoError(t, err)
	second.PriceSet.Prices[0].Eligibility.Constraints = append(second.PriceSet.Prices[0].Eligibility.Constraints, catalog.PriceRuleConstraint{Expression: "true"})
	calls := 0
	v := &PricingValidator{gate: newPricingCompileGate(), compiler: pricingCompileFunc(func(string) (uint64, error) {
		calls++
		return 1, nil
	})}
	input := []PricingCheckInput{
		{VariantUID: "empty"}, {VariantUID: "first", Pricing: first}, {VariantUID: "second", Pricing: second},
	}
	for range 2 {
		evidence, err := v.CheckPricingCandidate(t.Context(), input)
		require.NoError(t, err)
		require.Len(t, evidence, 3)
		for i, count := range []int{0, 1, 2} {
			require.Equal(t, count, evidence[i].CheckedExpressions)
			require.True(t, PricingEvidenceMatches(&evidence[i], input[i].VariantUID, input[i].Pricing))
		}
	}
	require.Equal(t, 6, calls, "compile once per expression per candidate, without a cross-candidate result cache")
	calls = 0
	input[2].Pricing.PriceSet.Prices[0].Amount = "1e2"
	evidence, err := v.CheckPricingCandidate(t.Context(), input)
	require.Error(t, err)
	require.Nil(t, evidence)
	require.Zero(t, calls, "reject malformed candidate structure before compiling any member")
	input[2].Pricing = nil
	input[2].VariantUID = input[1].VariantUID
	evidence, err = v.CheckPricingCandidate(t.Context(), input)
	require.Error(t, err)
	require.Nil(t, evidence, "an ambiguous owner list cannot produce evidence")
	evidence, err = v.CheckPricingCandidate(t.Context(), make([]PricingCheckInput, pricingVariantsPerCandidate+1))
	var fieldError *PricingFieldError
	require.ErrorAs(t, err, &fieldError)
	require.Nil(t, evidence)
}

func TestPricingCheckRequiresSuccessfulCurrentSourceBeforeUIDBinding(t *testing.T) {
	pricing, err := DecodeStoredPricing([]byte(storedPricingFixture))
	require.NoError(t, err)
	var unchecked PricingCheck
	evidence, err := unchecked.Bind("variant-a", pricing)
	require.Error(t, err)
	require.Nil(t, evidence)
	v, err := NewPricingValidator()
	require.NoError(t, err)
	checked, err := CheckPricing(t.Context(), v, pricing)
	require.NoError(t, err)
	evidence, err = checked.Bind("variant-a", pricing)
	require.NoError(t, err)
	require.True(t, PricingEvidenceMatches(evidence, "variant-a", pricing))
	evidence.CheckedExpressions = 99
	evidence, err = checked.Bind("variant-a", pricing)
	require.NoError(t, err)
	require.Equal(t, 1, evidence.CheckedExpressions, "returned records cannot mutate the in-flight check")
	evidence, err = checked.Bind("", pricing)
	require.Error(t, err)
	require.Nil(t, evidence)
	pricing.PriceSet.Prices[0].Amount = "1"
	evidence, err = checked.Bind("variant-a", pricing)
	require.Error(t, err)
	require.Nil(t, evidence, "a check cannot certify source changed after compilation")
}

type evidenceValidatorFunc func(context.Context, []catalog.ProductVariantSpec) (PricingValidationResult, error)

func (f evidenceValidatorFunc) Validate(ctx context.Context, specs []catalog.ProductVariantSpec) (PricingValidationResult, error) {
	return f(ctx, specs)
}

func TestPricingCheckRejectsIncompleteSuccessfulCompilerResults(t *testing.T) {
	pricing, err := DecodeStoredPricing([]byte(storedPricingFixture))
	require.NoError(t, err)
	for _, result := range []PricingValidationResult{
		{},
		{CheckedExpressions: 1},
		{CheckedExpressions: 1, CheckedExpressionsByVariant: []int{0}},
		{CheckedExpressions: 0, CheckedExpressionsByVariant: []int{1}},
		{CheckedExpressions: 2, CheckedExpressionsByVariant: []int{2}},
	} {
		checked, err := CheckPricing(t.Context(), evidenceValidatorFunc(func(context.Context, []catalog.ProductVariantSpec) (PricingValidationResult, error) {
			return result, nil
		}), pricing)
		require.ErrorIs(t, err, ErrPricingValidatorUnavailable)
		require.Nil(t, checked)
	}
}
