// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type productMutationSampleStub struct {
	shard, limit int
}

func (*productMutationSampleStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	return 0, nil
}

func (s *productMutationSampleStub) SampleProductMutationRecovery(_ context.Context, shard, limit int) (datastore.ProductMutationRecoverySample, error) {
	s.shard, s.limit = shard, limit
	return datastore.ProductMutationRecoverySample{Pending: 3, Retried: 2, Conflicts: 1, Aged: 1, OldestAge: 25}, nil
}

func TestProductMutationSampleMetricsAreBoundedAndReported(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	metrics := newProductMutationSampleMetrics(provider.Meter("test"))
	stub := &productMutationSampleStub{}
	metrics.observe(t.Context(), stub, 9)
	require.Equal(t, 9, stub.shard)
	require.Equal(t, 32, stub.limit)
	var collected metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &collected))
	values := map[string]float64{}
	for _, scope := range collected.ScopeMetrics {
		for _, data := range scope.Metrics {
			switch histogram := data.Data.(type) {
			case metricdata.Histogram[int64]:
				values[data.Name] = float64(histogram.DataPoints[0].Sum)
			case metricdata.Histogram[float64]:
				values[data.Name] = histogram.DataPoints[0].Sum
			}
		}
	}
	require.Equal(t, float64(3), values["gitstore.product.recovery.sampled_pending"])
	require.Equal(t, float64(2), values["gitstore.product.recovery.sampled_retried"])
	require.Equal(t, float64(1), values["gitstore.product.recovery.sampled_conflicts"])
	require.Equal(t, float64(1), values["gitstore.product.recovery.sampled_aged"])
	require.Equal(t, float64(25), values["gitstore.product.recovery.sampled_oldest_age_seconds"])
}
