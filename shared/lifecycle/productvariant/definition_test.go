// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/lifecycle"
	pv "github.com/gitstore-dev/gitstore/lifecycle/productvariant"
)

type transition struct {
	from, next lifecycle.State
	event      lifecycle.Event
	guards     []lifecycle.Guard
}

func TestLifecycleContract(t *testing.T) {
	activeGuards := []lifecycle.Guard{pv.Authorized, pv.SameIncarnation, pv.CandidateValid, pv.DependenciesCurrent, pv.VersionCurrent}
	verifyMachine(t, pv.Lifecycle(),
		[]lifecycle.State{pv.Absent, pv.Active, pv.Terminating, pv.Removed},
		[]lifecycle.Event{pv.Admit, pv.Update, pv.Reconcile, pv.RequestDeletion, pv.ResumeCleanup, pv.CompleteDeletion, pv.Recreate, pv.AssignSKU},
		[]transition{
			{pv.Absent, pv.Active, pv.Admit, []lifecycle.Guard{pv.Authorized, pv.CandidateValid, pv.IdentityAndClaimsAvailable}},
			{pv.Active, pv.Active, pv.Update, activeGuards},
			{pv.Active, pv.Active, pv.Reconcile, activeGuards},
			{pv.Active, pv.Active, pv.AssignSKU, activeGuards},
			{pv.Active, pv.Terminating, pv.RequestDeletion, []lifecycle.Guard{pv.Authorized, pv.SameIncarnation, pv.DeletionPreconditions, pv.VersionCurrent}},
			{pv.Terminating, pv.Terminating, pv.RequestDeletion, []lifecycle.Guard{pv.Authorized, pv.SameIncarnation, pv.VersionCurrent}},
			{pv.Terminating, pv.Terminating, pv.ResumeCleanup, []lifecycle.Guard{pv.Authorized, pv.SameIncarnation, pv.VersionCurrent}},
			{pv.Terminating, pv.Removed, pv.CompleteDeletion, []lifecycle.Guard{pv.Authorized, pv.SameIncarnation, pv.VersionCurrent, pv.NoBlockers, pv.CleanupComplete}},
			{pv.Removed, pv.Active, pv.Recreate, []lifecycle.Guard{pv.Authorized, pv.CandidateValid, pv.IdentityAndClaimsAvailable, pv.NewIncarnation}},
		})
}

func TestSKUContract(t *testing.T) {
	verifyMachine(t, pv.SKU(),
		[]lifecycle.State{pv.Unassigned, pv.Assigned, pv.Ended},
		[]lifecycle.Event{pv.WithoutSKU, pv.AssignSKU, pv.KeepSKU, pv.ClearSKU, pv.ReplaceSKU, pv.RequestDeletion, pv.ResumeCleanup, pv.CompleteDeletion},
		[]transition{
			{pv.Unassigned, pv.Unassigned, pv.WithoutSKU, []lifecycle.Guard{pv.LiveIncarnation, pv.VersionCurrent}},
			{pv.Unassigned, pv.Assigned, pv.AssignSKU, []lifecycle.Guard{pv.LiveIncarnation, pv.NamespaceClaimAvailable, pv.VersionCurrent}},
			{pv.Assigned, pv.Assigned, pv.KeepSKU, []lifecycle.Guard{pv.LiveIncarnation, pv.SKUUnchanged, pv.VersionCurrent}},
			{pv.Unassigned, pv.Unassigned, pv.RequestDeletion, []lifecycle.Guard{pv.LifecycleDeletionAllowed}},
			{pv.Assigned, pv.Assigned, pv.RequestDeletion, []lifecycle.Guard{pv.LifecycleDeletionAllowed}},
			{pv.Unassigned, pv.Unassigned, pv.ResumeCleanup, []lifecycle.Guard{pv.LifecycleDeletionAllowed}},
			{pv.Assigned, pv.Assigned, pv.ResumeCleanup, []lifecycle.Guard{pv.LifecycleDeletionAllowed}},
			{pv.Unassigned, pv.Ended, pv.CompleteDeletion, []lifecycle.Guard{pv.LifecycleRemovalAllowed}},
			{pv.Assigned, pv.Ended, pv.CompleteDeletion, []lifecycle.Guard{pv.LifecycleRemovalAllowed}},
		})
}

func verifyMachine(t *testing.T, machine *lifecycle.Machine, states []lifecycle.State, events []lifecycle.Event, allowed []transition) {
	t.Helper()
	for _, state := range states {
		for _, event := range events {
			t.Run(string(state)+"/"+string(event), func(t *testing.T) {
				t.Parallel()
				var expected *transition
				for i := range allowed {
					if allowed[i].from == state && allowed[i].event == event {
						expected = &allowed[i]
						break
					}
				}
				evidence := lifecycle.Evidence{}
				if expected != nil {
					for _, guard := range expected.guards {
						evidence[guard] = lifecycle.Allowed
					}
				}
				got := machine.Evaluate(state, event, evidence)
				if expected == nil {
					if got.Outcome() != lifecycle.Denied || got.Reason() != lifecycle.TransitionNotDefined || got.NextState() != "" {
						t.Fatalf("undeclared transition: %+v", got)
					}
					return
				}
				if got.Outcome() != lifecycle.Allowed || got.NextState() != expected.next {
					t.Fatalf("qualified transition: %+v", got)
				}
				for _, guard := range expected.guards {
					for _, outcome := range []lifecycle.Outcome{lifecycle.Denied, lifecycle.Unevaluable} {
						evidence[guard] = outcome
						got := machine.Evaluate(state, event, evidence)
						if got.Outcome() != outcome || got.Guard() != guard || got.NextState() != "" {
							t.Fatalf("guard %s outcome %d: %+v", guard, outcome, got)
						}
					}
					delete(evidence, guard)
					got := machine.Evaluate(state, event, evidence)
					if got.Outcome() != lifecycle.Unevaluable || got.Reason() != lifecycle.GuardEvidenceMissing || got.Guard() != guard {
						t.Fatalf("missing guard %s: %+v", guard, got)
					}
					evidence[guard] = lifecycle.Allowed
				}
			})
		}
	}
}

func TestAbsentDependencyDoesNotMeanAbsentVariant(t *testing.T) {
	admission := pv.Lifecycle().Evaluate(pv.Lifecycle().InitialState(), pv.Admit, lifecycle.Evidence{
		pv.Authorized: lifecycle.Allowed, pv.CandidateValid: lifecycle.Allowed, pv.IdentityAndClaimsAvailable: lifecycle.Allowed,
	})
	if admission.Outcome() != lifecycle.Allowed || admission.NextState() != pv.Active {
		t.Fatalf("dependency-late creation: %+v", admission)
	}
	update := pv.Lifecycle().Evaluate(pv.Active, pv.Update, lifecycle.Evidence{
		pv.Authorized: lifecycle.Allowed, pv.SameIncarnation: lifecycle.Allowed, pv.CandidateValid: lifecycle.Allowed,
		pv.DependenciesCurrent: lifecycle.Unevaluable, pv.VersionCurrent: lifecycle.Allowed,
	})
	if update.Outcome() != lifecycle.Unevaluable {
		t.Fatalf("unavailable proof is not verified absence: %+v", update)
	}
}
