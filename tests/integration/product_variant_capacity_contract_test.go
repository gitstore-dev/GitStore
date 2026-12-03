// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestVariantCapacityScenarioFlag(t *testing.T) {
	for _, value := range []string{"", "0", "1"} {
		require.NoError(t, validateVariantCapacityAvailability(value))
	}
	require.Error(t, validateVariantCapacityAvailability("yes"))
}

func TestVariantCapacityScaleFloors(t *testing.T) {
	production := variantCapacityScaleFor(capacityModeProduction)
	require.Equal(t, 5_000_000, production.products)
	require.Equal(t, 5_000_000, production.variants)
	require.Equal(t, 10_000, production.familySize)
	require.Equal(t, 1_000, production.observers)
	require.Equal(t, 32, production.authors)
	require.Equal(t, 5, production.pushesPerSecond)
	require.Equal(t, 10, production.documentsPerPush)
	require.Equal(t, 10, production.mutationsPerSecond)
	require.Equal(t, 60*time.Minute, production.duration)
	require.Equal(t, 5*time.Minute, production.doubleLoadDuration)
	require.NoError(t, validateVariantCapacityScale(capacityModeProduction, production))

	for _, mode := range []capacityMode{capacityModeDiagnostic, capacityModeAlpha} {
		scale := variantCapacityScaleFor(mode)
		require.NoError(t, validateVariantCapacityScale(mode, scale))
		require.Less(t, scale.variants, production.variants)
		require.False(t, variantCapacityCertifies(mode, scale), "%s runs never certify Q-067", mode)
	}
	require.True(t, variantCapacityCertifies(capacityModeProduction, production))

	reduced := production
	reduced.variants--
	require.Error(t, validateVariantCapacityScale(capacityModeProduction, reduced))
	reduced = production
	reduced.duration = 59 * time.Minute
	require.Error(t, validateVariantCapacityScale(capacityModeProduction, reduced))
	reduced = production
	reduced.familySize = 9_999
	require.Error(t, validateVariantCapacityScale(capacityModeProduction, reduced))
}

func TestVariantCapacityOracleDetectsDomainViolations(t *testing.T) {
	o := newVariantCapacityOracle()
	o.expectCreate("v1", "p1", "SKU-1", "10.00")
	o.expectCreate("v2", "p1", "SKU-2", "11.00")
	o.expectCreate("v3", "p1", "", "12.00")
	o.expectDelete("v3")

	good := []variantCapacityObservation{
		{Name: "v1", Parent: "p1", SKU: "SKU-1", Price: "10.00", UID: "u1", ParentResolved: true},
		{Name: "v2", Parent: "p1", SKU: "SKU-2", Price: "11.00", UID: "u2", ParentResolved: true},
	}
	require.Empty(t, o.verify(good, map[string]string{"v1": "u1", "v2": "u2"}))

	bad := []variantCapacityObservation{
		{Name: "v1", Parent: "p1", SKU: "SKU-1", Price: "9.99", UID: "u1", ParentResolved: true},   // substituted price
		{Name: "v2", Parent: "p2", SKU: "SKU-2", Price: "11.00", UID: "u2x", ParentResolved: true}, // rebound parent and UID
		{Name: "v3", Parent: "p1", SKU: "", Price: "12.00", UID: "u3", ParentResolved: true},       // deleted yet present
		{Name: "v4", Parent: "p1", SKU: "SKU-1", Price: "1.00", UID: "u4", ParentResolved: true},   // unknown and duplicate SKU
	}
	violations := o.verify(bad, map[string]string{"v1": "u1", "v2": "u2"})
	require.Len(t, violations, 6)
	require.Contains(t, violations[0], "price")
}

func TestVariantCapacityOracleCountsOnlyUnexpectedFailures(t *testing.T) {
	o := newVariantCapacityOracle()
	o.recordOutcome(variantOutcomeAccepted)
	o.recordOutcome(variantOutcomeExpectedRejection)
	o.recordOutcome(variantOutcomeBackpressure)
	o.recordOutcome(variantOutcomeUnexpectedFailure)
	require.Equal(t, 1, o.unexpectedFailures())
	require.Equal(t, map[string]int{"accepted": 1, "expected_rejection": 1, "backpressure": 1, "unexpected_failure": 1}, o.outcomes())
}

func TestVariantCapacityOracleForgetsWritesThatNeverReachedTheStore(t *testing.T) {
	o := newVariantCapacityOracle()
	o.expectCreate("v1", "p1", "SKU-1", "10.00")
	o.expectCreate("v2", "p1", "SKU-2", "11.00")
	o.forget("v2")
	observed := []variantCapacityObservation{{Name: "v1", Parent: "p1", SKU: "SKU-1", Price: "10.00", UID: "u1", ParentResolved: true}}
	require.Empty(t, o.verify(observed, nil), "a failed push must not leave a missing-variant violation")
}
