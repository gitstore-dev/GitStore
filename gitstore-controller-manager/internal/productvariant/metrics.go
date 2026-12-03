// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/gitstore-dev/gitstore/observability"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Reconciliation phases and outcomes are fixed sets; no identity, SKU,
// expression, token or message is ever a label.
const (
	phaseLifecycle  = "lifecycle"
	phaseCompletion = "completion"
)

type metrics struct {
	attempts   metric.Float64Counter
	duration   metric.Float64Histogram
	unreadyAge metric.Float64Histogram
}

var defaultMetrics = newMetrics(otel.Meter("gitstore/productvariant/controller"))

func newMetrics(meter metric.Meter) *metrics {
	return &metrics{
		attempts: observability.MustInstrument(meter.Float64Counter("gitstore_productvariant_reconciliation_total",
			metric.WithDescription("ProductVariant lifecycle and completion attempts by bounded phase and outcome, not a readiness certification."))),
		duration: observability.MustInstrument(meter.Float64Histogram("gitstore_productvariant_reconciliation_duration_seconds",
			metric.WithDescription("ProductVariant reconciliation attempt duration by phase."), metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(.001, .005, .01, .025, .05, .1, .25, .5, 1, 2, 3, 5, 10))),
		unreadyAge: observability.MustInstrument(meter.Float64Histogram("gitstore_productvariant_unready_age_seconds",
			metric.WithDescription("Age of the current not-ready state observed when a variant is reconciled."), metric.WithUnit("s"),
			metric.WithExplicitBucketBoundaries(1, 5, 15, 60, 300, 900, 3600, 21600, 86400))),
	}
}

// failureOutcome classifies an operational error without exposing its text.
func failureOutcome(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, types.ErrConflict):
		return "conflict"
	case errors.Is(err, types.ErrNotFound):
		return "missing"
	default:
		return "unavailable"
	}
}

func (m *metrics) observe(ctx context.Context, phase, outcome string, started time.Time) {
	if m == nil {
		return
	}
	m.attempts.Add(ctx, 1, metric.WithAttributes(attribute.String("phase", phase), attribute.String("outcome", outcome)))
	m.duration.Record(ctx, time.Since(started).Seconds(), metric.WithAttributes(attribute.String("phase", phase)))
}

// observeUnready records how long the Ready condition has been false.
func (m *metrics) observeUnready(ctx context.Context, conditions []*status.Condition) {
	if m == nil {
		return
	}
	for _, condition := range conditions {
		if condition != nil && condition.Type == "Ready" && condition.Status != "TRUE" && !condition.LastTransitionTime.IsZero() {
			m.unreadyAge.Record(ctx, time.Since(condition.LastTransitionTime).Seconds())
			return
		}
	}
}
