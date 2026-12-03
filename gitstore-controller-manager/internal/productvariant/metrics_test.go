// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/gitstore-dev/gitstore/observability/observabilitytest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

func gatherVariantMetrics(t *testing.T, registry *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	counts := map[string]float64{}
	for _, family := range families {
		for _, sample := range family.Metric {
			labels := map[string]string{}
			for _, label := range sample.Label {
				if label.GetName() == "otel_scope_name" || label.GetName() == "otel_scope_version" || label.GetName() == "otel_scope_schema_url" {
					continue
				}
				labels[label.GetName()] = label.GetValue()
			}
			key := family.GetName()
			for _, name := range []string{"phase", "outcome", "transition"} {
				if value, ok := labels[name]; ok {
					key += "/" + value
					delete(labels, name)
				}
			}
			require.Empty(t, labels, "%s carries an unbounded or unexpected label", family.GetName())
			switch {
			case sample.Counter != nil:
				counts[key] += sample.GetCounter().GetValue()
			case sample.Histogram != nil:
				counts[key] += float64(sample.GetHistogram().GetSampleCount())
			}
		}
	}
	return counts
}

func TestVariantReconcilerMetricsUseOnlyFixedCardinalityLabels(t *testing.T) {
	registry := prometheus.NewRegistry()
	metrics := newMetrics(observabilitytest.Meter(t, registry, "gitstore/productvariant/controller"))
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}
	parent := Parent{ID: "opaque-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9"}
	source := lifecycleVariantFixture()
	writer := &pricingStatusClientFixture{}

	reconciler := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) { return parent, true, nil }, writer, nil)
	reconciler.metrics = metrics
	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), key))

	unavailable := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) {
			return Parent{}, false, errors.New("opaque-product unavailable")
		},
		writer, nil)
	unavailable.metrics = metrics
	require.IsType(t, types.RequeueAfter{}, unavailable.Reconcile(t.Context(), key))

	at := time.Now()
	terminating := source
	terminating.DeletionTimestamp = &at
	completion := &variantCompletionFixture{err: types.ErrConflict}
	completing := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return terminating, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) { return parent, true, nil }, writer, completion)
	completing.metrics = metrics
	require.IsType(t, types.RequeueAfter{}, completing.Reconcile(t.Context(), key))

	denied := source
	denied.ResourceVersion = ""
	deniedReconciler := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return denied, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) { return parent, true, nil }, writer, nil)
	deniedReconciler.metrics = metrics
	deniedReconciler.Reconcile(t.Context(), key)

	counts := gatherVariantMetrics(t, registry)
	require.EqualValues(t, 1, counts["gitstore_productvariant_reconciliation_total/lifecycle/success"])
	require.EqualValues(t, 1, counts["gitstore_productvariant_reconciliation_total/lifecycle/unavailable"])
	require.EqualValues(t, 1, counts["gitstore_productvariant_reconciliation_total/completion/conflict"])
	require.Positive(t, counts["gitstore_productvariant_reconciliation_total/lifecycle/invalid"], "an incoherent observation is counted")
	require.Positive(t, counts["gitstore_productvariant_reconciliation_duration_seconds/lifecycle"])
}
