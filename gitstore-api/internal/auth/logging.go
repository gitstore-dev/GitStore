// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package auth

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/observability"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/gitstore-dev/gitstore/api/internal/middleware"
	"go.uber.org/zap"
)

// DecisionLogger wraps an AuthZProvider and emits a structured zap log line for
// every Authorize call, with bounded fields and finite-label latency metrics.
type DecisionLogger struct {
	inner  AuthZProvider
	logger *zap.Logger
}

var authorizationDecisionDuration = observability.MustInstrument(otel.Meter("gitstore/auth").Float64Histogram("gitstore_authz_decision_duration_seconds", metric.WithDescription("Provider decision latency and counts by registered action and outcome."), metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(.000001, .000005, .00001, .00005, .0001, .0005, .001, .005, .01, .05, .1, .5, 1)))

func DirectoryErrorClass(err error) string {
	switch {
	case err == nil:
		return "success"
	case errors.Is(err, ErrProfileNotFound):
		return "not_found"
	case errors.Is(err, ErrDirectoryConflict):
		return "conflict"
	case errors.Is(err, ErrDirectoryUnavailable):
		return "unavailable"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "invalid"
	}
}

func ObserveProviderRegistryReload(accepted bool) {
	authorizationRegistryReloads := observability.MustInstrument(otel.Meter("gitstore/auth").Float64Counter("gitstore_authz_registry_reloads_total", metric.WithDescription("Complete provider registry reload attempts by finite outcome.")))
	outcome := "rejected"
	if accepted {
		outcome = "accepted"
	}
	authorizationRegistryReloads.Add(context.Background(), 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// NewDecisionLogger wraps inner with structured decision logging.
func NewDecisionLogger(inner AuthZProvider, logger *zap.Logger) *DecisionLogger {
	return &DecisionLogger{inner: inner, logger: logger}
}

// Name delegates to the wrapped provider.
func (d *DecisionLogger) Name() string { return d.inner.Name() }

// Wraps reports whether this logger directly wraps the exact provider.
func (d *DecisionLogger) Wraps(provider AuthZProvider) bool {
	return provider != nil && reflect.TypeOf(provider).Comparable() && d.inner == provider
}

func (d *DecisionLogger) SelfAccessReviewCapabilities() []SelfAccessReviewCapability {
	if provider, ok := d.inner.(SelfAccessReviewProvider); ok {
		return provider.SelfAccessReviewCapabilities()
	}
	return nil
}

type selfReviewLoggerKey struct{}

// SelfReviewCalledThrough reports the initiating logger, or direct invocation when logger is nil.
func SelfReviewCalledThrough(ctx context.Context, logger *DecisionLogger) bool {
	caller, ok := ctx.Value(selfReviewLoggerKey{}).(*DecisionLogger)
	if logger == nil {
		return !ok
	}
	return ok && caller == logger
}

func (d *DecisionLogger) BeginSelfAccessReview(ctx context.Context, principal *Principal, scope SelfReviewScope, checks []SelfReviewCheck) (SelfReviewEvaluation, error) {
	if provider, ok := d.inner.(SelfAccessReviewProvider); ok {
		return provider.BeginSelfAccessReview(context.WithValue(ctx, selfReviewLoggerKey{}, d), principal, scope, checks)
	}
	return nil, ErrNotSupported
}

func (d *DecisionLogger) AuthorizationSnapshot() (AuthorizationSnapshot, bool) {
	if provider, ok := d.inner.(AuthorizationSnapshotProvider); ok {
		return provider.AuthorizationSnapshot()
	}
	return AuthorizationSnapshot{}, false
}

func (d *DecisionLogger) PinAuthorization(ctx context.Context, model AuthorizationModel) (PinnedAuthorization, error) {
	if provider, ok := d.inner.(AuthorizationPinProvider); ok {
		evaluation, err := provider.PinAuthorization(ctx, model)
		if err != nil || evaluation == nil {
			return evaluation, err
		}
		return &loggedPinnedAuthorization{DecisionLogger: NewDecisionLogger(evaluation, d.logger), evaluation: evaluation}, nil
	}
	return nil, ErrNotSupported
}

type loggedPinnedAuthorization struct {
	*DecisionLogger
	evaluation PinnedAuthorization
}

func (p *loggedPinnedAuthorization) Close() { p.evaluation.Close() }

func (p *loggedPinnedAuthorization) Covers(ctx context.Context, principal *Principal, request AuthorizationCoverageRequest) (AuthorizationCoverage, error) {
	return CheckAuthorizationCoverage(ctx, p.evaluation, principal, request)
}

func (p *loggedPinnedAuthorization) AuthorizeWithoutProposal(ctx context.Context, principal *Principal, action string, resource ResourceContext) (Decision, error) {
	if provider, ok := p.evaluation.(AuthorizationContextProofProvider); ok {
		start := time.Now()
		decision, err := provider.AuthorizeWithoutProposal(ctx, principal, action, resource)
		return p.recordDecision(ctx, principal, action, resource, decision, err, time.Since(start))
	}
	return Deny(p.Name(), ErrNotSupported.Error()), ErrNotSupported
}

func (d *DecisionLogger) AuthorizationReadiness(tierID string) (AuthorizationReadiness, bool) {
	if provider, ok := d.inner.(AuthorizationReadinessProvider); ok {
		return provider.AuthorizationReadiness(tierID)
	}
	return AuthorizationReadiness{}, false
}

// Authorize calls the wrapped provider and logs the decision.
func (d *DecisionLogger) Authorize(ctx context.Context, p *Principal, action string, res ResourceContext) (Decision, error) {
	start := time.Now()
	decision, err := d.inner.Authorize(ctx, p, action, res)
	return d.recordDecision(ctx, p, action, res, decision, err, time.Since(start))
}

func (d *DecisionLogger) recordDecision(ctx context.Context, p *Principal, action string, res ResourceContext, decision Decision, err error, latency time.Duration) (Decision, error) {
	if decision.Provider == "" {
		decision.Provider = d.inner.Name()
	}
	if decision.RequestID == "" && ctx != nil {
		if requestID, ok := ctx.Value(middleware.RequestIDKey).(string); ok {
			decision.RequestID = requestID
		}
	}

	subject := "anon"
	if p != nil {
		subject = p.Subject
	}

	outcomeStr := "invalid"
	switch decision.Outcome {
	case OutcomeAllow:
		outcomeStr = "allow"
	case OutcomeDeny:
		outcomeStr = "deny"
	case OutcomeChallenge:
		outcomeStr = "challenge"
	}

	metricAction := "unknown"
	if definition, registered := LookupAction(action); registered {
		metricAction = definition.Action
	}
	metricOutcome := outcomeStr
	if err != nil {
		metricOutcome = "error"
	}
	authorizationDecisionDuration.Record(ctx, latency.Seconds(), metric.WithAttributes(attribute.String("action", metricAction), attribute.String("outcome", metricOutcome)))

	level, message := zap.InfoLevel, "authz decision"
	if err != nil {
		level, message = zap.WarnLevel, "authz decision error"
	}
	entry := d.logger.Check(level, message)
	if entry == nil {
		return decision, err
	}
	truncated := false
	logString := func(key, value string, limit int) zap.Field {
		if len(value) > limit {
			value = strings.Clone(value[:limit])
			truncated = true
		}
		return zap.String(key, strings.ToValidUTF8(value, "?"))
	}
	fields := make([]zap.Field, 0, 13)
	fields = append(fields,
		logString("provider", decision.Provider, 256),
		logString("subject", subject, 256),
		logString("action", action, 256),
		logString("resource_kind", res.Kind, 256),
		logString("resource_name", res.Name, 256),
		logString("request_id", decision.RequestID, 256),
		zap.String("outcome", outcomeStr),
		logString("reason", decision.Reason, 2048),
		zap.Int64("latency_ms", latency.Milliseconds()),
		zap.Int64("latency_ns", latency.Nanoseconds()),
	)
	if namespace, ok := res.Attrs["namespace"].(string); ok && namespace != "" {
		fields = append(fields, logString("resource_namespace", namespace, 256))
	}
	if decision.PolicyDigest != "" {
		valid := len(decision.PolicyDigest) == 64
		for i := 0; valid && i < len(decision.PolicyDigest); i++ {
			b := decision.PolicyDigest[i]
			valid = b >= '0' && b <= '9' || b >= 'a' && b <= 'f'
		}
		if valid {
			fields = append(fields, zap.String("policy_digest", decision.PolicyDigest))
		} else {
			fields = append(fields, zap.Bool("invalid_policy_digest", true))
		}
	}
	if snapshot := decision.AuthorizationSnapshot; snapshot != nil {
		valid := snapshot.Loaded && len(snapshot.Tiers) > 0 && len(snapshot.Tiers) <= 2 &&
			len(snapshot.ModelVersion) <= 64 && validAuthorizationDigest(snapshot.CatalogDigest) &&
			validAuthorizationDigest(snapshot.BuiltinDigest)
		for _, tier := range snapshot.Tiers {
			valid = valid && len(tier.TierID) > 0 && len(tier.TierID) <= 64 &&
				len(tier.GitRevision) <= 256 && validAuthorizationDigest(tier.ContentDigest)
		}
		if valid {
			fields = append(fields, zap.String("authorization_model", snapshot.ModelVersion),
				zap.String("catalog_digest", snapshot.CatalogDigest), zap.String("builtin_digest", snapshot.BuiltinDigest),
				zap.Any("authorization_tiers", snapshot.Tiers))
		} else {
			fields = append(fields, zap.Bool("invalid_authorization_snapshot", true))
		}
	}
	if truncated {
		fields = append(fields, zap.Bool("fields_truncated", true))
	}
	if err != nil {
		errorClass := "provider_error"
		switch {
		case errors.Is(err, context.Canceled):
			errorClass = "canceled"
		case errors.Is(err, context.DeadlineExceeded):
			errorClass = "deadline_exceeded"
		}
		fields = append(fields, zap.String("error_class", errorClass))
	}
	entry.Write(fields...)

	return decision, err
}

func validAuthorizationDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for _, b := range value {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') {
			return false
		}
	}
	return true
}
