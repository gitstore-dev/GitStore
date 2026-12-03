// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package catalog_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	admcatalog "github.com/gitstore-dev/gitstore/api/internal/admission/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/gitstore-dev/gitstore/observability/observabilitytest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// --- ValidateSelectedOptions ---

func TestValidateSelectedOptions_AcceptsKnownNamesAndValues(t *testing.T) {
	parentSpec := []byte(`{"options":[{"key":"size","inline":{"title":"Size","dataType":"Choice","values":[{"key":"s","title":"Small"},{"key":"m","title":"Medium"}]}},{"key":"material","inline":{"title":"Material","dataType":"Choice","values":[{"key":"cotton","title":"Cotton"}]}}]}`)
	selected := []catalog.SelectedOptionDefinition{
		{OptionKey: "size", ValueKey: "m"},
		{OptionKey: "material", ValueKey: "cotton"},
	}
	ok, msg := admcatalog.ValidateSelectedOptions(selected, parentSpec)
	assert.True(t, ok)
	assert.Empty(t, msg)
}

func TestValidateSelectedOptions_RejectsUnknownOptionName(t *testing.T) {
	parentSpec := []byte(`{"options":[{"key":"size","inline":{"title":"Size","dataType":"Choice","values":[{"key":"m","title":"Medium"}]}}]}`)
	selected := []catalog.SelectedOptionDefinition{{OptionKey: "color", ValueKey: "red"}}
	ok, msg := admcatalog.ValidateSelectedOptions(selected, parentSpec)
	assert.False(t, ok)
	assert.Contains(t, msg, `option key "color"`)
}

func TestValidateSelectedOptions_RejectsUnknownOptionValue(t *testing.T) {
	parentSpec := []byte(`{"options":[{"key":"size","inline":{"title":"Size","dataType":"Choice","values":[{"key":"m","title":"Medium"}]}}]}`)
	selected := []catalog.SelectedOptionDefinition{{OptionKey: "size", ValueKey: "xl"}}
	ok, msg := admcatalog.ValidateSelectedOptions(selected, parentSpec)
	assert.False(t, ok)
	assert.Contains(t, msg, `value key "xl"`)
	assert.Contains(t, msg, `option key "size"`)
}

func TestValidateSelectedOptions_EmptyChoicesOfferNothing(t *testing.T) {
	parentSpec := []byte(`{"options":[{"key":"material","inline":{"title":"Material","dataType":"Choice","values":[]}}]}`)
	selected := []catalog.SelectedOptionDefinition{{OptionKey: "material", ValueKey: "anything"}}
	ok, msg := admcatalog.ValidateSelectedOptions(selected, parentSpec)
	assert.False(t, ok)
	assert.Contains(t, msg, "not found")
}

// TestValidateSelectedOptions_UnparseableParentSpec_Rejects is a regression test
// for the bug where a corrupt/unparseable parent spec silently returned (true, ""),
// allowing variants with incompatible options to be admitted.
func TestValidateSelectedOptions_UnparseableParentSpec_Rejects(t *testing.T) {
	parentSpec := []byte(`not valid json`)
	selected := []catalog.SelectedOptionDefinition{{OptionKey: "size", ValueKey: "m"}}
	ok, msg := admcatalog.ValidateSelectedOptions(selected, parentSpec)
	assert.False(t, ok, "corrupt parent spec must not silently accept the variant")
	assert.Contains(t, msg, "unreadable")
}

// TestValidateSelectedOptions_NilParentSpec_Rejects verifies nil spec is also rejected.
func TestValidateSelectedOptions_NilParentSpec_Rejects(t *testing.T) {
	selected := []catalog.SelectedOptionDefinition{{OptionKey: "size", ValueKey: "m"}}
	ok, msg := admcatalog.ValidateSelectedOptions(selected, nil)
	assert.False(t, ok)
	assert.Contains(t, msg, "unreadable")
}

func pricingPolicyRequest(expression string) admission.AdmissionRequest {
	return admission.AdmissionRequest{Kind: "ProductVariant", Object: &catalog.ProductVariantResource{
		Metadata: catalog.ObjectMeta{Name: "priced", Namespace: "shop"},
		Spec: catalog.ProductVariantSpec{Pricing: &catalog.PricingDefinition{PriceSet: &catalog.PriceSet{
			Name: "retail", Prices: []catalog.PriceTemplate{{
				Name: "base", Amount: "1", CurrencyCode: "USD", Strategy: &catalog.StrategyDefinition{Type: "fixedUnitPrice"},
				Eligibility: &catalog.EligibilityDefinition{Operator: "All", Constraints: []catalog.PriceRuleConstraint{{Expression: expression}}},
			}},
		}}},
	}}
}

func TestProductVariantValidatingPolicyUsesBoundedTypedPricing(t *testing.T) {
	validator, err := validate.NewPricingValidator()
	require.NoError(t, err)
	policy := admcatalog.NewProductVariantValidatingPolicy(nil, validator, zap.NewNop())
	for _, expression := range []string{"true", `region.code == "US"`, "region.code", "customer.vip", "this is not valid CEL {"} {
		decision := policy.Validate(t.Context(), pricingPolicyRequest(expression))
		allowed, ok := decision.(admission.Allowed)
		require.True(t, ok)
		require.Len(t, allowed.Conditions, 1)
		require.Equal(t, "PricingAccepted", allowed.Conditions[0].Type)
		require.Equal(t, expression == "true" || expression == `region.code == "US"`, allowed.Conditions[0].Status)
		if !allowed.Conditions[0].Status {
			require.Contains(t, allowed.Conditions[0].Message, "spec.pricing")
			require.Nil(t, allowed.Conditions[0].Evidence)
		} else {
			checked, ok := allowed.Conditions[0].Evidence.(*validate.PricingCheck)
			require.True(t, ok)
			pricing := pricingPolicyRequest(expression).Object.(*catalog.ProductVariantResource).Spec.Pricing
			evidence, err := checked.Bind("variant-a", pricing)
			require.NoError(t, err)
			require.True(t, validate.PricingEvidenceMatches(evidence, "variant-a", pricing))
		}
	}
}

func TestProductVariantValidatingPolicyRejectsInvalidMoneyWithoutPositiveProof(t *testing.T) {
	validator, err := validate.NewPricingValidator()
	require.NoError(t, err)
	policy := admcatalog.NewProductVariantValidatingPolicy(nil, validator, zap.NewNop())
	req := pricingPolicyRequest("true")
	req.Object.(*catalog.ProductVariantResource).Spec.Pricing.PriceSet.Prices[0].Amount = "1e2"
	decision := policy.Validate(t.Context(), req)
	allowed, ok := decision.(admission.Allowed)
	require.True(t, ok)
	require.Len(t, allowed.Conditions, 1)
	require.False(t, allowed.Conditions[0].Status)
	require.Nil(t, allowed.Conditions[0].Evidence)
	require.Contains(t, allowed.Conditions[0].Message, "amount")
}

func TestProductVariantValidatingPolicyConsumesOnlyMatchingCandidateChecks(t *testing.T) {
	validator, err := validate.NewPricingValidator()
	require.NoError(t, err)
	req := pricingPolicyRequest("true")
	pricing := req.Object.(*catalog.ProductVariantResource).Spec.Pricing
	checked, err := validate.CheckPricing(t.Context(), validator, pricing)
	require.NoError(t, err)
	policy := admcatalog.NewProductVariantValidatingPolicy(nil, nil, zap.NewNop())
	req.Checks = map[string]any{catalog.ConditionPricingAccepted: checked}
	allowed, ok := policy.Validate(t.Context(), req).(admission.Allowed)
	require.True(t, ok, "a completed candidate check needs no second compiler")
	require.True(t, allowed.Conditions[0].Status)
	for _, invalid := range []any{nil, &validate.PricingCheck{}, &catalog.ProductVariantPricingEvidence{CheckedExpressions: 1}} {
		req.Checks[catalog.ConditionPricingAccepted] = invalid
		_, ok := policy.Validate(t.Context(), req).(admission.Errored)
		require.True(t, ok, "caller-shaped or incomplete evidence cannot replace a candidate check")
	}
	req.Checks[catalog.ConditionPricingAccepted] = checked
	pricing.PriceSet.Prices[0].Amount = "2"
	_, ok = policy.Validate(t.Context(), req).(admission.Errored)
	require.True(t, ok, "a mutation after candidate compilation must invalidate its check")
}

func TestProductVariantValidatingPolicyMissingCompilerIsOperational(t *testing.T) {
	policy := admcatalog.NewProductVariantValidatingPolicy(nil, nil, zap.NewNop())
	decision := policy.Validate(t.Context(), pricingPolicyRequest("true"))
	failed, ok := decision.(admission.Errored)
	require.True(t, ok, "missing compiler cannot be a positive or authored-invalid condition")
	require.ErrorIs(t, failed, validate.ErrPricingValidatorUnavailable)
	decision = policy.Validate(t.Context(), admission.AdmissionRequest{Kind: "ProductVariant", Object: &catalog.ProductVariantResource{}})
	allowed, ok := decision.(admission.Allowed)
	require.True(t, ok)
	require.True(t, allowed.Conditions[0].Status, "no-expression validation needs no compiler")
}

type policyPricingFunc func(context.Context, []catalog.ProductVariantSpec) (validate.PricingValidationResult, error)

func (f policyPricingFunc) Validate(ctx context.Context, specs []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
	return f(ctx, specs)
}

func TestProductVariantValidatingPolicyRetainsOperationalCause(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, validate.ErrPricingBackpressure, errors.New("compiler disconnected")} {
		policy := admcatalog.NewProductVariantValidatingPolicy(nil, policyPricingFunc(func(context.Context, []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
			return validate.PricingValidationResult{}, cause
		}), zap.NewNop())
		failed, ok := policy.Validate(t.Context(), pricingPolicyRequest("true")).(admission.Errored)
		require.True(t, ok)
		require.ErrorIs(t, failed, cause)
	}
}

type unavailableVariantParentStore struct {
	datastore.Datastore
	err    error
	parent *datastore.Product
}

func (s unavailableVariantParentStore) GetProductByName(context.Context, string, string) (*datastore.Product, error) {
	return s.parent, s.err
}

func TestProductVariantValidatingPolicyValidatesParentShapeForEmptySelection(t *testing.T) {
	for _, spec := range []string{`{"options":[]}`, `{"options":[{"name":"size","values":["M"]}]}`, `malformed`} {
		t.Run(spec, func(t *testing.T) {
			policy := admcatalog.NewProductVariantValidatingPolicy(unavailableVariantParentStore{
				parent: &datastore.Product{Spec: []byte(spec)},
			}, nil, zap.NewNop())
			request := admission.AdmissionRequest{Kind: "ProductVariant", Object: &catalog.ProductVariantResource{
				Spec: catalog.ProductVariantSpec{Title: "Draft", ProductRef: &catalog.ObjectReference{Name: "parent"}},
			}}
			allowed, ok := policy.Validate(t.Context(), request).(admission.Allowed)
			require.True(t, ok)
			require.True(t, allowed.Conditions[0].Status)
			require.Equal(t, "OptionsAccepted", allowed.Conditions[1].Type)
			require.Equal(t, spec == `{"options":[]}`, allowed.Conditions[1].Status,
				"empty selections must not bypass validation of retained parent shape")
		})
	}
}

func TestProductVariantValidatingPolicyMissingParentDiffersFromLookupOutage(t *testing.T) {
	outage := errors.New("parent storage disconnected")
	for _, cause := range []error{datastore.ErrNotFound, outage, context.DeadlineExceeded, nil} {
		policy := admcatalog.NewProductVariantValidatingPolicy(unavailableVariantParentStore{err: cause}, nil, zap.NewNop())
		request := admission.AdmissionRequest{Kind: "ProductVariant", Object: &catalog.ProductVariantResource{
			Spec: catalog.ProductVariantSpec{ProductRef: &catalog.ObjectReference{Name: "parent"}},
		}}
		decision := policy.Validate(t.Context(), request)
		if errors.Is(cause, datastore.ErrNotFound) {
			allowed, ok := decision.(admission.Allowed)
			require.True(t, ok)
			require.Equal(t, "ProductResolved", allowed.Conditions[0].Type)
			require.False(t, allowed.Conditions[0].Status)
			require.Equal(t, "OptionsAccepted", allowed.Conditions[1].Type)
			require.False(t, allowed.Conditions[1].Status, "missing parent cannot certify even an empty selection")
		} else {
			failed, ok := decision.(admission.Errored)
			require.True(t, ok)
			if cause != nil {
				require.ErrorIs(t, failed, cause)
			}
		}
	}
}

// --- ProductVariantValidatingPolicy.Validate ---

func TestProductVariantValidatingPolicy_Name(t *testing.T) {
	p := admcatalog.NewProductVariantValidatingPolicy(nil, nil, zap.NewNop())
	assert.Equal(t, "ProductVariantValidatingPolicy", p.Name())
}

func TestProductVariantValidatingPolicy_WrongKind_ReturnsAllowed(t *testing.T) {
	p := admcatalog.NewProductVariantValidatingPolicy(nil, nil, zap.NewNop())
	req := admission.AdmissionRequest{Kind: "Product", Name: "x", Namespace: "ns"}
	d := p.Validate(context.Background(), req)
	_, ok := d.(admission.Allowed)
	assert.True(t, ok)
}

func TestProductVariantValidatingPolicy_NilProductRef_AllowedNoPRCondition(t *testing.T) {
	p := admcatalog.NewProductVariantValidatingPolicy(nil, nil, zap.NewNop())
	variant := &catalog.ProductVariantResource{
		Kind:     "ProductVariant",
		Metadata: catalog.ObjectMeta{Name: "v1", Namespace: "ns"},
		Spec:     catalog.ProductVariantSpec{SKU: "SKU-001"},
	}
	req := admission.AdmissionRequest{
		Kind:      "ProductVariant",
		Name:      "v1",
		Namespace: "ns",
		Object:    variant,
		Operation: admission.OperationCreate,
		Trigger:   admission.TriggerGitPush,
	}
	d := p.Validate(context.Background(), req)
	allowed, ok := d.(admission.Allowed)
	require.True(t, ok)
	// No ProductResolved condition when there is no productRef
	for _, c := range allowed.Conditions {
		assert.NotEqual(t, "ProductResolved", c.Type)
	}
}

func TestProductVariantPolicy_RejectsNewSubmissionTargetingTerminatingProduct(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	parent := &datastore.Product{
		UID: "00000000-0000-0000-0000-0000000000a1", Namespace: "ns", Name: "retiring", ResourceVersion: "1",
		Spec: []byte(`{"title":"Retiring"}`),
	}
	require.NoError(t, store.CreateProduct(context.Background(), parent))
	lifecycle, ok := store.(datastore.ProductLifecycleStore)
	require.True(t, ok)
	_, err = lifecycle.MarkProductTerminating(context.Background(), parent.UID, "1", "gitstore.dev/foreground-deletion", time.Now())
	require.NoError(t, err)

	policy := admcatalog.NewProductVariantValidatingPolicy(store, nil, zap.NewNop())
	submit := func(parentName string) admission.AdmissionDecision {
		return policy.Validate(context.Background(), admission.AdmissionRequest{
			Kind: "ProductVariant", Namespace: "ns", Object: &catalog.ProductVariantResource{
				Metadata: catalog.ObjectMeta{Namespace: "ns", Name: "new-variant"},
				Spec:     catalog.ProductVariantSpec{ProductRef: &catalog.ObjectReference{Name: parentName}},
			},
		})
	}
	denied, ok := submit("retiring").(admission.Denied)
	require.True(t, ok, "a submission targeting a terminating Product is rejected")
	assert.Equal(t, "ProductTerminating", denied.Reason)
	_, allowed := submit("not-yet-admitted").(admission.Allowed)
	assert.True(t, allowed, "a missing parent stays a deferred, admitted dependency")
}

func TestProductVariantPolicyMetricsCountOutcomesAndFailedConditionsWithFixedLabels(t *testing.T) {
	registry := prometheus.NewRegistry()
	store, err := memdb.New()
	require.NoError(t, err)
	parent := &datastore.Product{
		UID: "00000000-0000-0000-0000-0000000000b1", Namespace: "ns", Name: "shirt", ResourceVersion: "1",
		Spec: []byte(`{"title":"Shirt","options":[{"key":"size","inline":{"title":"Size","dataType":"Choice","values":[{"key":"m","title":"M"}]}}]}`),
	}
	require.NoError(t, store.CreateProduct(context.Background(), parent))
	policy := admcatalog.NewProductVariantValidatingPolicy(store, nil, zap.NewNop()).
		WithMeter(observabilitytest.Meter(t, registry, "gitstore/admission/catalog"))
	submit := func(selected ...catalog.SelectedOptionDefinition) {
		policy.Validate(context.Background(), admission.AdmissionRequest{
			Kind: "ProductVariant", Namespace: "ns", Object: &catalog.ProductVariantResource{
				Metadata: catalog.ObjectMeta{Namespace: "ns", Name: "blue"},
				Spec:     catalog.ProductVariantSpec{ProductRef: &catalog.ObjectReference{Name: "shirt"}, SelectedOptions: selected},
			},
		})
	}
	submit(catalog.SelectedOptionDefinition{OptionKey: "size", ValueKey: "m"})
	submit(catalog.SelectedOptionDefinition{OptionKey: "size", ValueKey: "xl"})

	families, err := registry.Gather()
	require.NoError(t, err)
	counts := map[string]float64{}
	for _, family := range families {
		for _, sample := range family.Metric {
			key := family.GetName()
			for _, label := range sample.Label {
				if len(label.GetName()) > 4 && label.GetName()[:4] == "otel" {
					continue
				}
				key += "/" + label.GetName() + "=" + label.GetValue()
			}
			counts[key] += sample.GetCounter().GetValue()
		}
	}
	assert.EqualValues(t, 2, counts["gitstore_productvariant_admission_total/outcome=allowed"])
	assert.EqualValues(t, 1, counts["gitstore_productvariant_admission_condition_total/condition=OptionsAccepted/status=false"])
	assert.EqualValues(t, 1, counts["gitstore_productvariant_admission_condition_total/condition=OptionsAccepted/status=true"])
	for key := range counts {
		assert.NotContains(t, key, "blue", "no resource name may become a label")
		assert.NotContains(t, key, "shirt", "no parent name may become a label")
	}
}
