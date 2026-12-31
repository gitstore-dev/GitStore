// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package catalog provides ValidatingAdmissionPolicy implementations for
// catalog resource kinds.
package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/gitstore-dev/gitstore/observability"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
)

// ProductVariantValidatingPolicy implements admission.ValidatingAdmissionPolicy
// for Kind == "ProductVariant". It emits ProductResolved, OptionsAccepted, and
// PricingAccepted conditions. It never returns Denied; all check results surface
// as False conditions. Operational check failures return Errored.
type ProductVariantValidatingPolicy struct {
	store   datastore.Datastore
	pricing validate.PricingStaticValidator
	log     *zap.Logger
	metrics *productVariantAdmissionMetrics
}

// productVariantAdmissionMetrics counts decisions and failed checks. Labels are
// the fixed decision outcome and condition vocabularies; resource and parent
// identities, SKUs and expressions are never labels.
type productVariantAdmissionMetrics struct {
	decisions  metric.Float64Counter
	conditions metric.Float64Counter
}

func newProductVariantAdmissionMetrics(meter metric.Meter) *productVariantAdmissionMetrics {
	return &productVariantAdmissionMetrics{
		decisions: observability.MustInstrument(meter.Float64Counter("gitstore_productvariant_admission_total",
			metric.WithDescription("ProductVariant admission decisions by outcome."))),
		conditions: observability.MustInstrument(meter.Float64Counter("gitstore_productvariant_admission_condition_total",
			metric.WithDescription("ProductVariant admission condition results for the lifecycle checks."))),
	}
}

var defaultProductVariantAdmissionMetrics = newProductVariantAdmissionMetrics(otel.Meter("gitstore/admission/catalog"))

// WithMeter replaces the metric meter, for isolated instrumentation checks.
func (p *ProductVariantValidatingPolicy) WithMeter(meter metric.Meter) *ProductVariantValidatingPolicy {
	p.metrics = newProductVariantAdmissionMetrics(meter)
	return p
}

func (m *productVariantAdmissionMetrics) observe(ctx context.Context, decision admission.AdmissionDecision) {
	if m == nil {
		return
	}
	outcome := "allowed"
	switch decision := decision.(type) {
	case admission.Denied:
		outcome = "denied"
	case admission.Errored:
		outcome = "error"
	case admission.Allowed:
		for _, condition := range decision.Conditions {
			switch condition.Type {
			case string(catalog.ConditionProductResolved), string(catalog.ConditionOptionsAccepted), string(catalog.ConditionPricingAccepted):
				status := "false"
				if condition.Status {
					status = "true"
				}
				m.conditions.Add(ctx, 1, metric.WithAttributes(attribute.String("condition", condition.Type), attribute.String("status", status)))
			}
		}
	}
	m.decisions.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// NewProductVariantValidatingPolicy constructs the policy.
// pricing may be nil; only expression-free validation can succeed without it.
// store may be nil; ProductResolved will always be false when nil.
func NewProductVariantValidatingPolicy(store datastore.Datastore, pricing validate.PricingStaticValidator, log *zap.Logger) *ProductVariantValidatingPolicy {
	return &ProductVariantValidatingPolicy{store: store, pricing: pricing, log: log, metrics: defaultProductVariantAdmissionMetrics}
}

func (p *ProductVariantValidatingPolicy) Name() string { return "ProductVariantValidatingPolicy" }

// Validate checks the ProductVariant resource and returns Allowed with conditions.
func (p *ProductVariantValidatingPolicy) Validate(ctx context.Context, req admission.AdmissionRequest) admission.AdmissionDecision {
	decision := p.validate(ctx, req)
	if req.Kind == "ProductVariant" {
		p.metrics.observe(ctx, decision)
	}
	return decision
}

func (p *ProductVariantValidatingPolicy) validate(ctx context.Context, req admission.AdmissionRequest) admission.AdmissionDecision {
	if req.Kind != "ProductVariant" {
		return admission.DecisionAllow()
	}
	resource, ok := req.Object.(*catalog.ProductVariantResource)
	if !ok || resource == nil {
		return admission.DecisionAllow()
	}

	namespace := resource.Metadata.Namespace
	if namespace == "" {
		namespace = req.Namespace
	}

	var conditions []admission.AdmissionCondition

	// ProductResolved + OptionsAccepted — only when productRef is set
	if resource.Spec.ProductRef != nil && resource.Spec.ProductRef.Name != "" {
		productRefName := resource.Spec.ProductRef.Name
		productResolved := false
		optionsAccepted := false
		optionsMsg := ""

		if p.store != nil {
			parent, err := p.store.GetProductByName(ctx, namespace, productRefName)
			if err != nil && !errors.Is(err, datastore.ErrNotFound) {
				return admission.DecisionError(fmt.Errorf("resolve ProductVariant parent: %w", err))
			}
			if err == nil && parent == nil {
				return admission.DecisionError(fmt.Errorf("resolve ProductVariant parent: missing lookup result"))
			}
			if err == nil && parent.DeletionTimestamp != nil {
				// A new submission never targets a Product that is being removed.
				return admission.DecisionDeny("ProductTerminating", "spec.productRef.name")
			}
			if err == nil {
				productResolved = true
				optionsAccepted, optionsMsg = ValidateSelectedOptions(resource.Spec.SelectedOptions, parent.Spec)
				if !optionsAccepted && p.log != nil {
					p.log.Warn("admission: product_variant option incompatibility",
						zap.String("name", resource.Metadata.Name),
						zap.String("namespace", namespace),
						zap.String("product_ref", productRefName),
						zap.String("reason", optionsMsg))
				}
			} else if p.log != nil {
				p.log.Info("admission: product_variant productRef deferred — product not yet in datastore",
					zap.String("name", resource.Metadata.Name),
					zap.String("namespace", namespace),
					zap.String("product_ref", productRefName))
			}
		}

		conditions = append(conditions, admission.AdmissionCondition{
			Type:   string(catalog.ConditionProductResolved),
			Status: productResolved,
		})

		optCond := admission.AdmissionCondition{
			Type:   string(catalog.ConditionOptionsAccepted),
			Status: optionsAccepted,
		}
		if !optionsAccepted && optionsMsg != "" {
			optCond.Reason = "IncompatibleOptions"
			optCond.Message = optionsMsg
		}
		conditions = append(conditions, optCond)
	}

	var checked *validate.PricingCheck
	var pricingErr error
	if prior, supplied := req.Checks[catalog.ConditionPricingAccepted]; supplied {
		checked, _ = prior.(*validate.PricingCheck)
		if !checked.Matches(resource.Spec.Pricing) {
			return admission.DecisionError(fmt.Errorf("ProductVariant pricing candidate check no longer matches source"))
		}
		pricingErr = ctx.Err()
	} else {
		checked, pricingErr = validate.CheckPricing(ctx, p.pricing, resource.Spec.Pricing)
	}
	if pricingErr != nil {
		var fieldError *validate.PricingFieldError
		if !errors.As(pricingErr, &fieldError) {
			return admission.DecisionError(pricingErr)
		}
	}
	pricingAccepted, pricingMsg := pricingErr == nil, ""
	if pricingErr != nil {
		pricingMsg = pricingErr.Error()
	}
	if !pricingAccepted && p.log != nil {
		p.log.Warn("admission: product_variant static pricing rejected",
			zap.String("name", resource.Metadata.Name),
			zap.String("namespace", namespace),
			zap.String("reason", pricingMsg))
	}
	pricingCond := admission.AdmissionCondition{
		Type:   string(catalog.ConditionPricingAccepted),
		Status: pricingAccepted,
	}
	if !pricingAccepted && pricingMsg != "" {
		pricingCond.Reason = "InvalidStaticPricing"
		pricingCond.Message = pricingMsg
	}
	if pricingAccepted {
		pricingCond.Evidence = checked
	}
	conditions = append(conditions, pricingCond)

	return admission.DecisionAllow(conditions...)
}

// ValidateSelectedOptions checks exact keyed membership against a parent snapshot.
// parentSpec is the raw JSON of the parent product's spec field from the datastore.
// Returns (true, "") on success, or (false, descriptive message) on first mismatch.
// If parentSpec is nil or cannot be unmarshalled, returns (false, reason) to avoid
// silently accepting variants against a corrupt or missing product spec.
func ValidateSelectedOptions(selected []catalog.SelectedOptionDefinition, parentSpec []byte) (ok bool, reason string) {
	options, err := catalog.DecodeProductOptionKeySets(parentSpec)
	if err != nil {
		return false, "unable to validate options: parent product spec is unreadable"
	}
	return ValidateSelectedOptionKeys(selected, options)
}

// ValidateSelectedOptionKeys checks membership against an already validated parent snapshot.
func ValidateSelectedOptionKeys(selected []catalog.SelectedOptionDefinition, options []catalog.ProductOptionKeySet) (ok bool, reason string) {
	pairs := make([]catalog.ProductOptionKeyPair, len(selected))
	for i, selection := range selected {
		pairs[i] = catalog.ProductOptionKeyPair(selection)
	}
	if _, err := catalog.EncodeProductVariantOptions(pairs); err != nil {
		return false, "selectedOptions: invalid or repeated selection key"
	}
	declared := make(map[string]map[string]struct{}, len(options))
	for _, o := range options {
		allowedValues := make(map[string]struct{}, len(o.ValueKeys))
		for _, v := range o.ValueKeys {
			allowedValues[v] = struct{}{}
		}
		declared[o.OptionKey] = allowedValues
	}
	for _, so := range selected {
		allowedValues, exists := declared[so.OptionKey]
		if !exists {
			return false, fmt.Sprintf("selectedOptions: option key %q not found in parent product options", so.OptionKey)
		}
		if _, ok := allowedValues[so.ValueKey]; !ok {
			return false, fmt.Sprintf("selectedOptions: value key %q for option key %q not found in parent product option values", so.ValueKey, so.OptionKey)
		}
	}
	return true, ""
}
