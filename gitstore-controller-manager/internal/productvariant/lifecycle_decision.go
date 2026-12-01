// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"github.com/gitstore-dev/gitstore/lifecycle"
	"github.com/gitstore-dev/gitstore/lifecycle/productvariant"
)

// The controller supplies only the evidence it observed. Authorization,
// blocking-dependent and cleanup guards are decided by the API at commit, so an
// unevaluable decision proceeds and only a denial holds the work.
func variantEvidence(current Variant, extra lifecycle.Evidence) lifecycle.Evidence {
	evidence := lifecycle.Evidence{}
	if current.ID != "" && current.Namespace != "" && current.Name != "" {
		evidence[productvariant.SameIncarnation] = lifecycle.Allowed
	} else {
		evidence[productvariant.SameIncarnation] = lifecycle.Denied
	}
	if current.ResourceVersion != "" {
		evidence[productvariant.VersionCurrent] = lifecycle.Allowed
	} else {
		evidence[productvariant.VersionCurrent] = lifecycle.Denied
	}
	for guard, outcome := range extra {
		evidence[guard] = outcome
	}
	return evidence
}

// deletionDecision evaluates final removal of a terminating incarnation.
func deletionDecision(current Variant) lifecycle.Decision {
	return productvariant.Lifecycle().Evaluate(productvariant.Terminating, productvariant.CompleteDeletion, variantEvidence(current, nil))
}

// reconcileDecision evaluates a status reconcile of a live incarnation.
func reconcileDecision(current Variant, validSelection, dependenciesCurrent bool) lifecycle.Decision {
	outcome := func(ok bool) lifecycle.Outcome {
		if ok {
			return lifecycle.Allowed
		}
		return lifecycle.Denied
	}
	return productvariant.Lifecycle().Evaluate(productvariant.Active, productvariant.Reconcile, variantEvidence(current, lifecycle.Evidence{
		productvariant.CandidateValid:      outcome(validSelection),
		productvariant.DependenciesCurrent: outcome(dependenciesCurrent),
	}))
}
