// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package repair

import (
	"context"

	"github.com/gitstore-dev/gitstore/observability"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Metrics exposes bounded-cardinality scheduler health by registered family.
type Metrics struct {
	engine       *Engine
	backlog      metric.Int64ObservableGauge
	progressAge  metric.Float64ObservableGauge
	coverageAge  metric.Float64ObservableGauge
	retries      metric.Int64ObservableGauge
	conflicts    metric.Int64ObservableGauge
	coverage     metric.Int64ObservableGauge
	registration metric.Registration
}

func NewMetrics(meter metric.Meter, engine *Engine) (*Metrics, error) {
	if meter == nil || engine == nil {
		return nil, ErrNotReady
	}
	m := &Metrics{engine: engine}
	m.backlog = observability.MustInstrument(meter.Int64ObservableGauge(
		"gitstore_repair_backlog_items",
		metric.WithDescription("Durable pending repair and private-feed items."),
	))
	m.progressAge = observability.MustInstrument(meter.Float64ObservableGauge(
		"gitstore_repair_progress_age_seconds",
		metric.WithUnit("s"),
		metric.WithDescription("Age of the latest durable repair checkpoint update."),
	))
	m.coverageAge = observability.MustInstrument(meter.Float64ObservableGauge(
		"gitstore_repair_coverage_age_seconds",
		metric.WithUnit("s"),
		metric.WithDescription("Age of the latest verified repair coverage evidence."),
	))
	m.retries = observability.MustInstrument(meter.Int64ObservableGauge(
		"gitstore_repair_retries",
		metric.WithDescription("Current durable retry attempts across repair lanes."),
	))
	m.conflicts = observability.MustInstrument(meter.Int64ObservableGauge(
		"gitstore_repair_conflicts",
		metric.WithDescription("Durable repair conflicts retained for guarded retry."),
	))
	m.coverage = observability.MustInstrument(meter.Int64ObservableGauge(
		"gitstore_repair_coverage_ready",
		metric.WithDescription("Whether current durable repair coverage evidence is ready."),
	))
	registration, err := meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		for _, family := range engine.Families() {
			status, err := engine.Status(ctx, family)
			if err != nil {
				observer.ObserveInt64(m.coverage, 0, metric.WithAttributes(attribute.String("family", family)))
				continue
			}
			attrs := metric.WithAttributes(attribute.String("family", family))
			observer.ObserveInt64(m.backlog, int64(status.Backlog), attrs)
			observer.ObserveFloat64(m.progressAge, max(0, status.ProgressAge.Seconds()), attrs)
			observer.ObserveFloat64(m.coverageAge, max(0, status.CoverageAge.Seconds()), attrs)
			observer.ObserveInt64(m.retries, int64(status.RetryCount), attrs)
			observer.ObserveInt64(m.conflicts, int64(status.ConflictCount), attrs)
			ready := int64(0)
			if status.Ready {
				ready = 1
			}
			observer.ObserveInt64(m.coverage, ready, attrs)
		}
		return nil
	}, m.backlog, m.progressAge, m.coverageAge, m.retries, m.conflicts, m.coverage)
	if err != nil {
		return nil, err
	}
	m.registration = registration
	return m, nil
}

func (m *Metrics) Close() error {
	if m == nil || m.registration == nil {
		return nil
	}
	return m.registration.Unregister()
}
