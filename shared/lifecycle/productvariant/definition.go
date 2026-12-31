// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package productvariant defines orthogonal incarnation and SKU transitions.
// Evidence describes fresh facts supplied by adapters, not persisted readiness.
package productvariant

import "github.com/gitstore-dev/gitstore/lifecycle"

const (
	Absent      lifecycle.State = "absent"
	Active      lifecycle.State = "active"
	Terminating lifecycle.State = "terminating"
	Removed     lifecycle.State = "removed"
	Unassigned  lifecycle.State = "sku_unassigned"
	Assigned    lifecycle.State = "sku_assigned"
	Ended       lifecycle.State = "sku_ended"
)

const (
	Admit            lifecycle.Event = "admit"
	Update           lifecycle.Event = "update"
	Reconcile        lifecycle.Event = "reconcile"
	RequestDeletion  lifecycle.Event = "request_deletion"
	ResumeCleanup    lifecycle.Event = "resume_cleanup"
	CompleteDeletion lifecycle.Event = "complete_deletion"
	Recreate         lifecycle.Event = "recreate"
	WithoutSKU       lifecycle.Event = "without_sku"
	AssignSKU        lifecycle.Event = "assign_sku"
	KeepSKU          lifecycle.Event = "keep_sku"
	ClearSKU         lifecycle.Event = "clear_sku"
	ReplaceSKU       lifecycle.Event = "replace_sku"
)

const (
	Authorized                 lifecycle.Guard = "authorized"
	SameIncarnation            lifecycle.Guard = "same_incarnation"
	CandidateValid             lifecycle.Guard = "candidate_valid"
	IdentityAndClaimsAvailable lifecycle.Guard = "identity_and_claims_available"
	DependenciesCurrent        lifecycle.Guard = "dependencies_current"
	VersionCurrent             lifecycle.Guard = "version_current"
	DeletionPreconditions      lifecycle.Guard = "deletion_preconditions"
	NoBlockers                 lifecycle.Guard = "no_blockers"
	CleanupComplete            lifecycle.Guard = "cleanup_complete"
	NewIncarnation             lifecycle.Guard = "new_incarnation"
	LiveIncarnation            lifecycle.Guard = "live_incarnation"
	NamespaceClaimAvailable    lifecycle.Guard = "namespace_claim_available"
	SKUUnchanged               lifecycle.Guard = "sku_unchanged"
	LifecycleDeletionAllowed   lifecycle.Guard = "lifecycle_deletion_allowed"
	LifecycleRemovalAllowed    lifecycle.Guard = "lifecycle_removal_allowed"
)

var incarnationMachine = mustMachine(lifecycle.Definition{
	Initial: Absent,
	States:  []lifecycle.State{Absent, Active, Terminating, Removed},
	Events:  []lifecycle.Event{Admit, Update, Reconcile, RequestDeletion, ResumeCleanup, CompleteDeletion, Recreate, AssignSKU},
	Guards: []lifecycle.Guard{
		Authorized, SameIncarnation, CandidateValid, IdentityAndClaimsAvailable, DependenciesCurrent,
		VersionCurrent, DeletionPreconditions, NoBlockers, CleanupComplete, NewIncarnation,
	},
	Transitions: []lifecycle.Transition{
		{From: Absent, Event: Admit, To: Active, Guards: []lifecycle.Guard{Authorized, CandidateValid, IdentityAndClaimsAvailable}},
		{From: Active, Event: Update, To: Active, Guards: []lifecycle.Guard{Authorized, SameIncarnation, CandidateValid, DependenciesCurrent, VersionCurrent}},
		{From: Active, Event: Reconcile, To: Active, Guards: []lifecycle.Guard{Authorized, SameIncarnation, CandidateValid, DependenciesCurrent, VersionCurrent}},
		{From: Active, Event: AssignSKU, To: Active, Guards: []lifecycle.Guard{Authorized, SameIncarnation, CandidateValid, DependenciesCurrent, VersionCurrent}},
		{From: Active, Event: RequestDeletion, To: Terminating, Guards: []lifecycle.Guard{Authorized, SameIncarnation, DeletionPreconditions, VersionCurrent}},
		{From: Terminating, Event: RequestDeletion, To: Terminating, Guards: []lifecycle.Guard{Authorized, SameIncarnation, VersionCurrent}},
		{From: Terminating, Event: ResumeCleanup, To: Terminating, Guards: []lifecycle.Guard{Authorized, SameIncarnation, VersionCurrent}},
		{From: Terminating, Event: CompleteDeletion, To: Removed, Guards: []lifecycle.Guard{Authorized, SameIncarnation, VersionCurrent, NoBlockers, CleanupComplete}},
		{From: Removed, Event: Recreate, To: Active, Guards: []lifecycle.Guard{Authorized, CandidateValid, IdentityAndClaimsAvailable, NewIncarnation}},
	},
})

var skuMachine = mustMachine(lifecycle.Definition{
	Initial: Unassigned,
	States:  []lifecycle.State{Unassigned, Assigned, Ended},
	Events:  []lifecycle.Event{WithoutSKU, AssignSKU, KeepSKU, ClearSKU, ReplaceSKU, RequestDeletion, ResumeCleanup, CompleteDeletion},
	Guards: []lifecycle.Guard{
		LiveIncarnation, VersionCurrent, NamespaceClaimAvailable, SKUUnchanged, LifecycleDeletionAllowed, LifecycleRemovalAllowed,
	},
	Transitions: []lifecycle.Transition{
		{From: Unassigned, Event: WithoutSKU, To: Unassigned, Guards: []lifecycle.Guard{LiveIncarnation, VersionCurrent}},
		{From: Unassigned, Event: AssignSKU, To: Assigned, Guards: []lifecycle.Guard{LiveIncarnation, NamespaceClaimAvailable, VersionCurrent}},
		{From: Assigned, Event: KeepSKU, To: Assigned, Guards: []lifecycle.Guard{LiveIncarnation, SKUUnchanged, VersionCurrent}},
		{From: Unassigned, Event: RequestDeletion, To: Unassigned, Guards: []lifecycle.Guard{LifecycleDeletionAllowed}},
		{From: Assigned, Event: RequestDeletion, To: Assigned, Guards: []lifecycle.Guard{LifecycleDeletionAllowed}},
		{From: Unassigned, Event: ResumeCleanup, To: Unassigned, Guards: []lifecycle.Guard{LifecycleDeletionAllowed}},
		{From: Assigned, Event: ResumeCleanup, To: Assigned, Guards: []lifecycle.Guard{LifecycleDeletionAllowed}},
		{From: Unassigned, Event: CompleteDeletion, To: Ended, Guards: []lifecycle.Guard{LifecycleRemovalAllowed}},
		{From: Assigned, Event: CompleteDeletion, To: Ended, Guards: []lifecycle.Guard{LifecycleRemovalAllowed}},
	},
})

func Lifecycle() *lifecycle.Machine { return incarnationMachine }
func SKU() *lifecycle.Machine       { return skuMachine }

func mustMachine(definition lifecycle.Definition) *lifecycle.Machine {
	machine, err := lifecycle.New(definition)
	if err != nil {
		panic(err)
	}
	return machine
}
