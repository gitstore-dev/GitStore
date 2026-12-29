// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

const deploymentDiagnosticsAPIVersion = "discovery.gitstore.dev/v1beta1"

// Slots stay occupied until callbacks actually exit, including after timeout.
// A non-cooperative provider therefore cannot create unbounded background work.
var (
	diagnosticsAuthorizationSlots = make(chan struct{}, 4)
	diagnosticsProviderSlots      = make(chan struct{}, 1)
	diagnosticsHealthSlots        = make(chan struct{}, 1)
	diagnosticsPublicationSlots   = make(chan struct{}, 1)
	diagnosticsMetadataSlots      = make(chan struct{}, 1)
)

func boundedDiagnosticsCall[T any](ctx context.Context, slots chan struct{}, callback func() T) (T, bool) {
	var zero T
	if ctx.Err() != nil {
		return zero, false
	}
	select {
	case slots <- struct{}{}:
	default:
		return zero, false
	}
	return runBoundedDiagnosticsCall(ctx, slots, callback)
}

func waitBoundedDiagnosticsCall[T any](ctx context.Context, slots chan struct{}, callback func() T) (T, bool) {
	var zero T
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return zero, false
	}
	if ctx.Err() != nil {
		<-slots
		return zero, false
	}
	return runBoundedDiagnosticsCall(ctx, slots, callback)
}

func runBoundedDiagnosticsCall[T any](ctx context.Context, slots chan struct{}, callback func() T) (T, bool) {
	var zero T
	result := make(chan T, 1)
	go func() {
		value := func() T {
			defer func() { <-slots }()
			return callback()
		}()
		result <- value
	}()
	select {
	case value := <-result:
		return value, ctx.Err() == nil
	case <-ctx.Done():
		return zero, false
	}
}

func (r *Resolver) DeploymentDiagnostics(ctx context.Context) (*model.DeploymentDiagnostics, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	principal := auth.PrincipalFromContext(ctx)
	if !auth.ValidTrustedPrincipal(principal) || principal.Subject == "anon" || principal.AuthMethod == "none" ||
		(!principal.ExpiresAt.IsZero() && !r.clock.Now().Before(principal.ExpiresAt)) {
		return nil, reviewForbidden()
	}
	if r.registry == nil || r.registry.AuthZ() == nil {
		return nil, rbacUnavailableError()
	}

	authorizationCtx, authorizationCancel := context.WithTimeout(ctx, 2*time.Second)
	defer authorizationCancel()
	type authorizationResult struct {
		decision auth.Decision
		err      error
	}
	authorization, available := boundedDiagnosticsCall(authorizationCtx, diagnosticsAuthorizationSlots, func() authorizationResult {
		decision, err := r.registry.AuthZ().Authorize(authorizationCtx, principal, auth.ActionDeploymentDiagnosticsRead, auth.ResourceContext{Kind: "deployment"})
		return authorizationResult{decision, err}
	})
	if !available {
		return nil, rbacUnavailableError()
	}
	if authorization.err != nil {
		return nil, diagnosticsAuthorizationError(authorization.err)
	}
	if authorization.decision.Outcome != auth.OutcomeAllow {
		return nil, reviewForbidden()
	}
	if !principal.ExpiresAt.IsZero() && !r.clock.Now().Before(principal.ExpiresAt) {
		return nil, reviewForbidden()
	}

	providers, _ := boundedDiagnosticsCall(ctx, diagnosticsProviderSlots, r.registry.ProviderIdentifiers)
	authn := make([]string, 0, min(len(providers.AuthN), 16))
	for _, name := range providers.AuthN {
		if len(authn) == 16 {
			break
		}
		if safeProviderIdentifier(name) != "unknown" {
			authn = append(authn, safeProviderIdentifier(name))
		}
	}
	if len(authn) == 0 {
		authn = append(authn, "unknown")
	}
	authz := safeProviderIdentifier(providers.AuthZ)
	userdir := safeProviderIdentifier(providers.UserDir)

	checks := map[string]health.Check{}
	if r.diagnosticsHealth != nil {
		probeCtx, probeCancel := context.WithTimeout(ctx, time.Second)
		defer probeCancel()
		checks, _ = boundedDiagnosticsCall(probeCtx, diagnosticsHealthSlots, func() map[string]health.Check {
			return r.diagnosticsHealth(probeCtx)
		})
	}
	if len(checks) == 0 || len(checks) > 32 {
		checks = map[string]health.Check{"admin-api": {Status: health.StatusUnknown}}
	}
	componentIDs := make([]string, 0, len(checks))
	for id := range checks {
		if !safeComponentIdentifier(id) {
			checks = map[string]health.Check{"admin-api": {Status: health.StatusUnknown}}
			componentIDs = []string{"admin-api"}
			break
		}
		componentIDs = append(componentIDs, id)
	}
	slices.Sort(componentIDs)
	components := make([]*model.DeploymentComponentHealth, 0, len(componentIDs))
	readyStatus := model.ConditionStatusTrue
	for _, id := range componentIDs {
		check := checks[id]
		status, reason := deploymentHealthCondition(check.Status)
		if status == model.ConditionStatusFalse {
			readyStatus = model.ConditionStatusFalse
		} else if status == model.ConditionStatusUnknown && readyStatus == model.ConditionStatusTrue {
			readyStatus = model.ConditionStatusUnknown
		}
		componentCondition := &model.Condition{
			Type:    "Healthy",
			Status:  status,
			Reason:  &reason,
			Message: deploymentHealthMessage(status),
		}
		components = append(components, &model.DeploymentComponentHealth{
			ID: id, Conditions: []*model.Condition{componentCondition},
		})
	}
	readyReason, readyMessage := "Healthy", "All reported deployment components are healthy."
	if readyStatus == model.ConditionStatusFalse {
		readyReason, readyMessage = "Unhealthy", "One or more deployment components are unhealthy."
	} else if readyStatus == model.ConditionStatusUnknown {
		readyReason, readyMessage = "ObservationUnavailable", "One or more deployment components have degraded or unavailable observations."
	}
	ready := &model.Condition{Type: "Ready", Status: readyStatus, Reason: &readyReason, Message: &readyMessage}
	r.recordDiagnosticObservations(ready, components)
	version := r.softwareVersion
	if !safeComponentIdentifier(version) {
		version = "unknown"
	}
	schemaDigest := r.adminSchemaDigest
	if !safeHexIdentity(schemaDigest, 64) {
		schemaDigest = "unknown"
	}
	var publicationRevision *string
	if r.publicationRevision != nil {
		type observation struct {
			revision string
			valid    bool
		}
		value, ok := boundedDiagnosticsCall(ctx, diagnosticsPublicationSlots, func() observation {
			revision, valid := r.publicationRevision()
			return observation{revision, valid}
		})
		if ok && value.valid && strings.HasPrefix(value.revision, "sha256:") &&
			safeHexIdentity(strings.TrimPrefix(value.revision, "sha256:"), 64) {
			publicationRevision = &value.revision
		}
	}
	var metadataRefresh *model.DeploymentMetadataRefresh
	if r.metadataRefresh != nil {
		type observation struct {
			summary discovery.MetadataRefreshSummary
			valid   bool
		}
		result, ok := boundedDiagnosticsCall(ctx, diagnosticsMetadataSlots, func() observation {
			summary, valid := r.metadataRefresh()
			return observation{summary, valid}
		})
		value := result.summary
		if ok && result.valid && value.Configured >= 0 && value.Configured <= 16 &&
			value.Fresh >= 0 && value.Expired >= 0 && value.Pending >= 0 && value.Failed >= 0 &&
			value.Fresh <= value.Configured && value.Expired <= value.Configured &&
			value.Pending <= value.Configured && value.Failed <= value.Configured &&
			value.Fresh+value.Expired+value.Pending == value.Configured {
			metadataRefresh = &model.DeploymentMetadataRefresh{
				Configured: int32(value.Configured), Fresh: int32(value.Fresh), Expired: int32(value.Expired),
				Pending: int32(value.Pending), Failed: int32(value.Failed),
				Degraded: value.Expired > 0 || value.Pending > 0 || value.Failed > 0,
			}
		}
	}
	return &model.DeploymentDiagnostics{
		APIVersion: deploymentDiagnosticsAPIVersion,
		Kind:       "DeploymentDiagnostics",
		Status: &model.DeploymentDiagnosticsStatus{
			Conditions: []*model.Condition{ready},
			Resolved: &model.DeploymentDiagnosticsResolved{
				SoftwareVersion:     version,
				BuildRevision:       deploymentBuildRevision(),
				AdminSchemaDigest:   schemaDigest,
				PublicationRevision: publicationRevision,
				MetadataRefresh:     metadataRefresh,
				Components:          components,
				Providers: &model.DeploymentProviderSummary{
					Authn:   authn,
					Authz:   authz,
					Userdir: userdir,
				},
			},
		},
	}, nil
}

func diagnosticsAuthorizationError(err error) error {
	var admissionError *admission.Error
	if errors.As(err, &admissionError) {
		if admissionError.Code == admission.CodeForbidden {
			return reviewForbidden()
		}
		return admissionError.ToGQLError()
	}
	var graphQLError *gqlerror.Error
	if errors.As(err, &graphQLError) {
		code := graphQLError.Extensions["code"]
		if code == string(admission.CodeForbidden) || code == admission.CodeForbidden {
			return reviewForbidden()
		}
		return rbacUnavailableError()
	}
	return rbacUnavailableError()
}

func deploymentHealthCondition(status health.Status) (model.ConditionStatus, string) {
	switch status {
	case health.StatusHealthy:
		return model.ConditionStatusTrue, "Healthy"
	case health.StatusDegraded:
		return model.ConditionStatusUnknown, "Degraded"
	case health.StatusUnhealthy:
		return model.ConditionStatusFalse, "Unhealthy"
	default:
		return model.ConditionStatusUnknown, "ObservationUnavailable"
	}
}

func deploymentHealthMessage(status model.ConditionStatus) *string {
	message := "Component health observation is degraded or unavailable."
	if status == model.ConditionStatusTrue {
		message = "Component is healthy."
	} else if status == model.ConditionStatusFalse {
		message = "Component is unhealthy."
	}
	return &message
}

type diagnosticObservation struct {
	status model.ConditionStatus
	at     time.Time
}

func (r *Resolver) recordDiagnosticObservations(ready *model.Condition, components []*model.DeploymentComponentHealth) {
	r.diagnosticsMu.Lock()
	defer r.diagnosticsMu.Unlock()
	now := r.clock.Now().UTC()
	observe := func(previous diagnosticObservation, status model.ConditionStatus) diagnosticObservation {
		if previous.at.IsZero() || previous.status != status {
			return diagnosticObservation{status: status, at: now}
		}
		return previous
	}
	r.diagnosticsReady = observe(r.diagnosticsReady, ready.Status)
	ready.LastTransitionTime = r.diagnosticsReady.at
	current := make(map[string]diagnosticObservation, len(components))
	for _, component := range components {
		condition := component.Conditions[0]
		observation := observe(r.diagnosticsComponents[component.ID], condition.Status)
		current[component.ID] = observation
		condition.LastTransitionTime = observation.at
	}
	r.diagnosticsComponents = current
}

func safeProviderIdentifier(value string) string {
	switch value {
	case "anonymous", "static-admin", "simple", "oidc-jwt", "serviceaccount-jwt", "serviceaccount-assertion", "allow-all", "rbac-local", "opa", "none", "kratos":
		return value
	default:
		return "unknown"
	}
}

func safeComponentIdentifier(value string) bool {
	if len(value) == 0 || len(value) > 64 {
		return false
	}
	for _, char := range value {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-' || char == '_' || char == '.') {
			return false
		}
	}
	return true
}

func safeHexIdentity(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, char := range value {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func deploymentBuildRevision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && (safeHexIdentity(setting.Value, 40) || safeHexIdentity(setting.Value, 64)) {
			return setting.Value
		}
	}
	return "unknown"
}
