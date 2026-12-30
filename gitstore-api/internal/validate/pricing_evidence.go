// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package validate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"golang.org/x/text/currency"
)

type pricingProfileLimit struct {
	Name    string `json:"name"`
	Maximum uint64 `json:"maximum"`
}

type pricingProfile struct {
	ID                          string                `json:"id"`
	ExpressionConformanceDigest string                `json:"expressionConformanceDigest"`
	MoneyProfile                string                `json:"moneyProfile"`
	AmountConformanceDigest     string                `json:"amountConformanceDigest"`
	CurrencyCatalog             string                `json:"currencyCatalog"`
	CurrencyCatalogDigest       string                `json:"currencyCatalogDigest"`
	UnicodeVersion              string                `json:"unicodeVersion"`
	MoneyGrammar                string                `json:"moneyGrammar"`
	Rules                       []string              `json:"rules"`
	Strategies                  []string              `json:"strategies"`
	Limits                      []pricingProfileLimit `json:"limits"`
}

var activePricingProfileDigest = sync.OnceValue(func() string { return pricingProfileDigest(currentPricingProfile()) })

// PricingProfileDigest fingerprints static policy and observed dependency
// behaviour, not a validation result or dependency versions.
func PricingProfileDigest() string { return activePricingProfileDigest() }

func currentPricingProfile() pricingProfile {
	strategies := make([]string, 0, len(validStrategyTypes))
	for strategy := range validStrategyTypes {
		strategies = append(strategies, strategy)
	}
	sort.Strings(strategies)
	return pricingProfile{
		ID: PricingStaticProfile, ExpressionConformanceDigest: pricingExpressionConformanceDigest(),
		MoneyProfile: "pricing-money-v1", AmountConformanceDigest: pricingAmountConformanceDigest(),
		CurrencyCatalog:       "golang.org/x/text/currency.ParseISO:CLDR" + currency.CLDRVersion + ":uppercase:exclude-XXX-XTS",
		CurrencyCatalogDigest: pricingCurrencyCatalogDigest(),
		UnicodeVersion:        unicode.Version, MoneyGrammar: pricingAmountGrammar,
		Rules: []string{
			"root=region:map<string,string>;path=region.code",
			"literals=bool,string;operators=!,&&,||,string==,string!=",
			"result=bool;reject-dyn",
			"clear-macros;no-extensions;no-custom-functions;no-indexing;no-whole-map;no-comprehension;no-object",
			"cost=cel-native-max;unknown-input-sizes-remain-unknown;no-estimator-overrides",
			"no-program-construction;no-evaluation;no-result-cache",
			"deadline=cooperative;check-before-after-each-compile-and-acceptance;queue-time-included",
			"no-expressions=no-compiler;required-missing-compiler=operational-error",
			"names=unicode-nonblank;template-names=exact-unique-per-set",
			"timestamps=MarshalText-valid;until-strictly-after-from;absent-endpoints-unbounded",
			"quantities=min>=0;max-absent-or-max>=min;bounds-inclusive",
			"amount=exact-authored-text;signed;no-float;no-rounding;no-normalization",
			"eligibility-operators=All,Any;empty-lists-allowed;no-runtime-truth-values",
			"optional-pricing-and-price-set;empty-prices-allowed;no-runtime-applicability",
		},
		Strategies: strategies,
		Limits: []pricingProfileLimit{
			{"expressionBytes", pricingExpressionBytes},
			{"parserRecursion", pricingASTDepth}, {"astDepth", pricingASTDepth}, {"astNodes", pricingASTNodes},
			{"constraintsPerPrice", pricingConstraintsPerPrice}, {"pricesPerVariant", pricingPricesPerVariant},
			{"expressionsPerVariant", pricingExpressionsPerVariant}, {"expressionBytesPerVariant", pricingBytesPerVariant},
			{"changedVariantsPerCandidate", pricingVariantsPerCandidate}, {"pricesPerCandidate", pricingPricesPerCandidate},
			{"expressionsPerCandidate", pricingExpressionsPerCandidate}, {"expressionBytesPerCandidate", pricingBytesPerCandidate},
			{"costPerExpression", pricingCostPerExpression}, {"costPerCandidate", pricingCostPerCandidate},
			{"activeCandidates", pricingCompileWorkers}, {"waitingCandidates", pricingWaitingCandidates},
			{"deadlineMilliseconds", uint64(pricingValidationDeadline / time.Millisecond)}, {"retainedValidationResults", 0},
			{"amountBytes", pricingAmountBytes}, {"amountDigits", pricingAmountDigits},
			{"amountFractionDigits", pricingAmountFractionDigits}, {"currencyASCIIBytes", 3},
		},
	}
}

func pricingProfileDigest(profile pricingProfile) string {
	raw, err := json.Marshal(profile)
	if err != nil {
		panic("pricing profile is not serializable")
	}
	sum := sha256.Sum256(append([]byte("product-variant-pricing-profile-v1\x00"), raw...))
	return hex.EncodeToString(sum[:])
}

func pricingCurrencyCatalogDigest() string {
	hash := sha256.New()
	_, _ = hash.Write([]byte("pricing-currency-catalog-v1\x00"))
	var code [3]byte
	for code[0] = 'A'; code[0] <= 'Z'; code[0]++ {
		for code[1] = 'A'; code[1] <= 'Z'; code[1]++ {
			for code[2] = 'A'; code[2] <= 'Z'; code[2]++ {
				if ValidatePricingCurrency(string(code[:])) == nil {
					_, _ = hash.Write(code[:])
				}
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// CheckPricing returns evidence only for a complete successful check. The UID
// must be assigned by the API, never taken from caller-owned status.
func (v *PricingValidator) CheckPricing(ctx context.Context, variantUID string, pricing *catalog.PricingDefinition) (*catalog.ProductVariantPricingEvidence, error) {
	evidence, err := v.CheckPricingCandidate(ctx, []PricingCheckInput{{VariantUID: variantUID, Pricing: pricing}})
	if err != nil {
		return nil, err
	}
	return &evidence[0], nil
}

type PricingCheckInput struct {
	VariantUID string
	Pricing    *catalog.PricingDefinition
}

// PricingCheck is an immutable, request-scoped successful check. Only Bind can
// turn it into persisted evidence after the API assigns the resource identity.
type PricingCheck struct {
	pricingDigest      string
	profileDigest      string
	checkedExpressions int
}

func (c *PricingCheck) Bind(variantUID string, pricing *catalog.PricingDefinition) (*catalog.ProductVariantPricingEvidence, error) {
	if c == nil {
		return nil, fmt.Errorf("pricing evidence requires a successful check")
	}
	evidence := &catalog.ProductVariantPricingEvidence{
		VariantUID: variantUID, PricingDigest: c.pricingDigest, ProfileID: PricingStaticProfile,
		ProfileDigest: c.profileDigest, CheckedExpressions: c.checkedExpressions,
	}
	if !PricingEvidenceMatches(evidence, variantUID, pricing) {
		return nil, fmt.Errorf("pricing evidence does not match the current owner, content or profile")
	}
	return evidence, nil
}

func (c *PricingCheck) Matches(pricing *catalog.PricingDefinition) bool {
	return c != nil && pricingEvidenceContentMatches(&catalog.ProductVariantPricingEvidence{
		PricingDigest: c.pricingDigest, ProfileID: PricingStaticProfile,
		ProfileDigest: c.profileDigest, CheckedExpressions: c.checkedExpressions,
	}, pricing)
}

// CheckPricing carries a completed check across the admission chain without
// compiling again or accepting a caller-supplied compilation count.
func CheckPricing(ctx context.Context, validator PricingStaticValidator, pricing *catalog.PricingDefinition) (*PricingCheck, error) {
	checks, err := CheckPricingCandidate(ctx, validator, []catalog.ProductVariantSpec{{Pricing: pricing}})
	if err != nil {
		return nil, err
	}
	return &checks[0], nil
}

// CheckPricingCandidate shares one bounded compile pass across all members.
// No evidence, including already-checked members, escapes a failed candidate.
func (v *PricingValidator) CheckPricingCandidate(ctx context.Context, inputs []PricingCheckInput) ([]catalog.ProductVariantPricingEvidence, error) {
	if len(inputs) > pricingVariantsPerCandidate {
		return nil, &PricingFieldError{Field: "variants", Reason: "candidate contains more than 64 changed variants"}
	}
	specs := make([]catalog.ProductVariantSpec, len(inputs))
	owners := make(map[string]struct{}, len(inputs))
	for i, input := range inputs {
		if !pricingEvidenceUID(input.VariantUID) {
			return nil, fmt.Errorf("pricing evidence requires a valid variant UID at index %d", i)
		}
		if _, exists := owners[input.VariantUID]; exists {
			return nil, fmt.Errorf("pricing evidence requires distinct variant UIDs")
		}
		owners[input.VariantUID] = struct{}{}
		specs[i].Pricing = input.Pricing
	}
	checks, err := CheckPricingCandidate(ctx, v, specs)
	if err != nil {
		return nil, err
	}
	evidence := make([]catalog.ProductVariantPricingEvidence, len(inputs))
	for i, input := range inputs {
		bound, err := checks[i].Bind(input.VariantUID, input.Pricing)
		if err != nil {
			return nil, err
		}
		evidence[i] = *bound
	}
	return evidence, nil
}

// CheckPricingCandidate returns immutable check results for an authorized
// candidate. Failed or partial candidates return no reusable results.
func CheckPricingCandidate(ctx context.Context, validator PricingStaticValidator, specs []catalog.ProductVariantSpec) ([]PricingCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, pricingValidationDeadline)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	expressions, err := pricingPreflight(specs)
	if err != nil {
		return nil, err
	}
	expectedCounts := make([]int, len(specs))
	for _, expression := range expressions {
		expectedCounts[expression.variantIndex]++
	}
	digests := make([]string, len(specs))
	for i, spec := range specs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		digest, err := pricingEvidenceContentDigest(spec.Pricing)
		if err != nil {
			var fieldError *PricingFieldError
			if errors.As(err, &fieldError) {
				return nil, &PricingFieldError{Field: fmt.Sprintf("variants[%d].%s", i, fieldError.Field), Reason: fieldError.Reason}
			}
			return nil, fmt.Errorf("variants[%d]: %w", i, err)
		}
		digests[i] = digest
	}
	if validator == nil {
		validator = (*PricingValidator)(nil)
	}
	result, err := validator.Validate(ctx, specs)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if result.CheckedExpressions != len(expressions) || len(result.CheckedExpressionsByVariant) != len(specs) {
		return nil, fmt.Errorf("%w: incomplete candidate check result", ErrPricingValidatorUnavailable)
	}
	checks := make([]PricingCheck, len(specs))
	for i := range specs {
		if result.CheckedExpressionsByVariant[i] != expectedCounts[i] {
			return nil, fmt.Errorf("%w: incomplete member check result", ErrPricingValidatorUnavailable)
		}
		checks[i] = PricingCheck{
			pricingDigest: digests[i], profileDigest: PricingProfileDigest(),
			checkedExpressions: result.CheckedExpressionsByVariant[i],
		}
	}
	return checks, nil
}

// PricingEvidenceMatches checks bindings of API-owned evidence without
// compiling. It neither authenticates caller-supplied evidence nor quotes a price.
func PricingEvidenceMatches(evidence *catalog.ProductVariantPricingEvidence, variantUID string, pricing *catalog.PricingDefinition) bool {
	return evidence != nil && pricingEvidenceUID(variantUID) && evidence.VariantUID == variantUID &&
		pricingEvidenceContentMatches(evidence, pricing)
}

func pricingEvidenceContentMatches(evidence *catalog.ProductVariantPricingEvidence, pricing *catalog.PricingDefinition) bool {
	if evidence.ProfileID != PricingStaticProfile || evidence.ProfileDigest != PricingProfileDigest() {
		return false
	}
	expressions, err := pricingPreflight([]catalog.ProductVariantSpec{{Pricing: pricing}})
	if err != nil || evidence.CheckedExpressions != len(expressions) {
		return false
	}
	digest, err := pricingEvidenceContentDigest(pricing)
	return err == nil && digest == evidence.PricingDigest
}

func pricingEvidenceUID(uid string) bool {
	return uid != "" && utf8.ValidString(uid) && strings.TrimSpace(uid) == uid
}

func pricingEvidenceContentDigest(pricing *catalog.PricingDefinition) (string, error) {
	if err := ValidatePricingMoney(pricing); err != nil {
		return "", err
	}
	if pricing != nil && pricing.PriceSet != nil {
		for i, price := range pricing.PriceSet.Prices {
			if price.Eligibility != nil && price.Eligibility.Operator != "All" && price.Eligibility.Operator != "Any" {
				return "", &PricingFieldError{
					Field:  fmt.Sprintf("spec.pricing.priceSet.prices[%d].eligibility.operator", i),
					Reason: "must be All or Any",
				}
			}
		}
	}
	digest, err := catalog.ProductVariantPricingDigest(pricing)
	if err != nil {
		return "", &PricingFieldError{Field: "spec.pricing", Reason: err.Error()}
	}
	return digest, nil
}
