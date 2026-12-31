// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type PricingValidator = validate.PricingStaticValidator

type variantAdmission struct {
	operation admission.Operation
	existing  any
	check     *validate.PricingCheck
}

func (s *Server) prepareVariantAdmission(ctx context.Context, entries []*parsedEntry, explicitOps map[string]resourceAdmissionOperation, admCtx AdmissionContext) (map[*parsedEntry]variantAdmission, error) {
	prepared := make(map[*parsedEntry]variantAdmission)
	var candidates []*parsedEntry
	var specs []catalog.ProductVariantSpec
	var paths []string
	failed := func(err error) error {
		var fieldError *validate.PricingFieldError
		if errors.As(err, &fieldError) {
			diagnostic := pricingFieldValidationError(fieldError, paths)
			return admission.Rejected(admission.PhasePostReceive, admCtx.CommitSHA, admission.FromValidationErrors([]*catalogv1.ValidationError{diagnostic}))
		}
		return admission.Errored{Cause: err}
	}
	for _, entry := range entries {
		if entry.parsed.Kind != "ProductVariant" {
			continue
		}
		op, existing, err := s.operationForEntry(ctx, entry, explicitOps)
		if err != nil {
			return nil, err
		}
		if explicitOps[entry.identity.key()].createOnly && !reflectNil(existing) {
			continue
		}
		if len(candidates) >= validate.PricingCandidateVariantLimit {
			return nil, failed(&validate.PricingFieldError{Field: "variants", Reason: "candidate contains more than 64 changed variants"})
		}
		stored, _ := existing.(*datastore.ProductVariant)
		if err := validateStoredVariantUpdate(entry.parsed.ProductVariant, stored, entry.path, admCtx.CommitSHA); err != nil {
			return nil, err
		}
		prepared[entry] = variantAdmission{operation: op, existing: existing}
		candidates = append(candidates, entry)
		specs = append(specs, entry.parsed.ProductVariant.Spec)
		paths = append(paths, entry.path)
	}
	if len(candidates) == 0 {
		return prepared, nil
	}
	parents := make(map[string]*variantManifestParent)
	for _, entry := range candidates {
		findings, err := s.validateVariantManifestOptions(ctx, entry, admCtx.Namespace, explicitOps, parents)
		if err != nil {
			return nil, admission.Errored{Cause: err}
		}
		if len(findings) != 0 {
			return nil, admission.Rejected(admission.PhasePostReceive, admCtx.CommitSHA, admission.FromValidationErrors(findings))
		}
	}
	findings, err := validateVariantCandidateClaimCollisions(ctx, candidates, candidates, parents)
	if err != nil {
		return nil, admission.Errored{Cause: err}
	}
	if len(findings) != 0 {
		return nil, admission.Rejected(admission.PhasePostReceive, admCtx.CommitSHA, admission.FromValidationErrors(findings))
	}
	findings, err = s.validateVariantStoredSKUClaims(ctx, admCtx.Namespace, candidates)
	if err != nil {
		return nil, admission.Errored{Cause: err}
	}
	if len(findings) != 0 {
		return nil, admission.Rejected(admission.PhasePostReceive, admCtx.CommitSHA, admission.FromValidationErrors(findings))
	}
	checks, err := validate.CheckPricingCandidate(ctx, s.pricingValidator, specs)
	if err != nil {
		return nil, failed(err)
	}
	for i, entry := range candidates {
		result := prepared[entry]
		result.check = &checks[i]
		prepared[entry] = result
	}
	return prepared, nil
}

type pricingPreflightCandidate struct {
	old   map[string][]byte
	specs []catalog.ProductVariantSpec
	paths []string
}

func newPricingPreflightCandidate(old []*catalogv1.ResourceBlob) *pricingPreflightCandidate {
	candidate := &pricingPreflightCandidate{old: make(map[string][]byte, len(old))}
	for _, blob := range old {
		candidate.old[blob.GetPath()] = blob.GetContent()
	}
	return candidate
}

func (c *pricingPreflightCandidate) collect(blob *catalogv1.ResourceBlob, spec catalog.ProductVariantSpec) {
	if len(c.specs) > validate.PricingCandidateVariantLimit {
		return
	}
	if old, exists := c.old[blob.GetPath()]; exists && bytes.Equal(old, blob.GetContent()) {
		return
	}
	c.specs = append(c.specs, spec)
	c.paths = append(c.paths, blob.GetPath())
}

func (s *Server) validatePricingPreflight(ctx context.Context, candidate *pricingPreflightCandidate) ([]*catalogv1.ValidationError, error) {
	if len(candidate.specs) == 0 {
		return nil, nil
	}
	validator := s.pricingValidator
	if validator == nil {
		validator = (*validate.PricingValidator)(nil)
	}
	_, err := validator.Validate(ctx, candidate.specs)
	if err == nil {
		return nil, nil
	}
	var fieldError *validate.PricingFieldError
	if errors.As(err, &fieldError) {
		return []*catalogv1.ValidationError{pricingFieldValidationError(fieldError, candidate.paths)}, nil
	}
	return nil, admissionOperationalError(err)
}

func pricingFieldValidationError(fieldError *validate.PricingFieldError, paths []string) *catalogv1.ValidationError {
	field, path := fieldError.Field, ""
	if strings.HasPrefix(field, "variants[") {
		if end := strings.IndexByte(field, ']'); end > len("variants[") {
			index, parseErr := strconv.Atoi(field[len("variants["):end])
			if parseErr == nil && index >= 0 && index < len(paths) {
				path, field = paths[index], strings.TrimPrefix(field[end+1:], ".")
			}
		}
	}
	return &catalogv1.ValidationError{
		FilePath: path, Field: field, Constraint: "PricingStaticInvalid", Message: field + ": " + fieldError.Reason,
	}
}

func admissionOperationalError(err error) error {
	if errors.Is(err, context.Canceled) || status.Code(err) == codes.Canceled {
		return status.FromContextError(context.Canceled).Err()
	}
	if errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
		return status.FromContextError(context.DeadlineExceeded).Err()
	}
	if errors.Is(err, validate.ErrPricingBackpressure) {
		return status.Error(codes.ResourceExhausted, "pricing validation capacity exhausted")
	}
	return status.Error(codes.Unavailable, "admission check unavailable")
}
