// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/observability"
	"go.opentelemetry.io/otel/metric"
)

type productMutationSampler interface {
	SampleProductMutationRecovery(context.Context, int, int) (datastore.ProductMutationRecoverySample, error)
}

type productMutationSampleMetrics struct {
	pending   metric.Int64Histogram
	retried   metric.Int64Histogram
	conflicts metric.Int64Histogram
	aged      metric.Int64Histogram
	oldest    metric.Float64Histogram
}

func newProductMutationSampleMetrics(meter metric.Meter) productMutationSampleMetrics {
	return productMutationSampleMetrics{
		pending: observability.MustInstrument(meter.Int64Histogram("gitstore.product.recovery.sampled_pending",
			metric.WithDescription("Pending Product intents in one bounded shard-prefix sample, not total queue depth."))),
		retried: observability.MustInstrument(meter.Int64Histogram("gitstore.product.recovery.sampled_retried",
			metric.WithDescription("Product intents with retry attempts in one bounded shard-prefix sample."))),
		conflicts: observability.MustInstrument(meter.Int64Histogram("gitstore.product.recovery.sampled_conflicts",
			metric.WithDescription("Product intents with a conflict error in one bounded shard-prefix sample."))),
		aged: observability.MustInstrument(meter.Int64Histogram("gitstore.product.recovery.sampled_aged",
			metric.WithDescription("Sampled Product intents with a known payload write time."))),
		oldest: observability.MustInstrument(meter.Float64Histogram("gitstore.product.recovery.sampled_oldest_age_seconds",
			metric.WithDescription("Oldest known Product intent age in one bounded shard-prefix sample, not global oldest age."), metric.WithUnit("s"))),
	}
}

func (m productMutationSampleMetrics) observe(ctx context.Context, recoverer productMutationIntentRecoverer, shard int) {
	sampler, ok := recoverer.(productMutationSampler)
	if !ok {
		return
	}
	turn, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	sample, err := sampler.SampleProductMutationRecovery(turn, shard, 32)
	if err != nil {
		return
	}
	m.pending.Record(ctx, sample.Pending)
	m.retried.Record(ctx, sample.Retried)
	m.conflicts.Record(ctx, sample.Conflicts)
	m.aged.Record(ctx, sample.Aged)
	if sample.Aged > 0 {
		m.oldest.Record(ctx, sample.OldestAge)
	}
}
