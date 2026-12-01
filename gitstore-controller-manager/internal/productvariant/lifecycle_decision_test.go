// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/lifecycle"
	"github.com/stretchr/testify/require"
)

func TestDeletionDecisionLeavesAuthorityGuardsToTheAPI(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	source := lifecycleVariantFixture()
	source.DeletionTimestamp = &at

	decision := deletionDecision(source)
	require.NotEqual(t, lifecycle.Denied, decision.Outcome(),
		"authorization, blockers and cleanup are API guards the controller cannot assert")
	require.Equal(t, lifecycle.Unevaluable, decision.Outcome())

	source.ResourceVersion = ""
	require.Equal(t, lifecycle.Denied, deletionDecision(source).Outcome(), "an unversioned observation is not a current incarnation")
	source = lifecycleVariantFixture()
	source.ID = ""
	require.Equal(t, lifecycle.Denied, deletionDecision(source).Outcome())
}

func TestReconcileDecisionDeniesInvalidCandidatesAndStaleDependencies(t *testing.T) {
	source := lifecycleVariantFixture()
	require.NotEqual(t, lifecycle.Denied, reconcileDecision(source, true, true).Outcome())
	require.Equal(t, lifecycle.Denied, reconcileDecision(source, false, true).Outcome(), "an invalid selection is not a candidate")
	require.Equal(t, lifecycle.Denied, reconcileDecision(source, true, false).Outcome(), "an unresolved dependency read is not current")
}
