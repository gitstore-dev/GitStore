// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package lifecycle_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/lifecycle"
)

func publicationDefinition() lifecycle.Definition {
	return lifecycle.Definition{
		Initial: "Draft",
		States:  []lifecycle.State{"Draft", "Published", "Withdrawn"},
		Events:  []lifecycle.Event{"Publish", "Edit", "Withdraw"},
		Guards:  []lifecycle.Guard{"reviewed", "authorized"},
		Transitions: []lifecycle.Transition{
			{From: "Draft", Event: "Publish", To: "Published", Guards: []lifecycle.Guard{"reviewed", "authorized"}},
			{From: "Published", Event: "Edit", To: "Published", Guards: []lifecycle.Guard{"authorized"}},
			{From: "Published", Event: "Withdraw", To: "Withdrawn"},
		},
	}
}

func TestDefinitionRejectsInvalidAndAmbiguousTransitions(t *testing.T) {
	tests := []struct {
		name   string
		change func(*lifecycle.Definition)
		want   string
	}{
		{"missing states", func(d *lifecycle.Definition) { d.States = nil }, "states"},
		{"empty state", func(d *lifecycle.Definition) { d.States[0] = "" }, "state"},
		{"duplicate state", func(d *lifecycle.Definition) { d.States = append(d.States, "Draft") }, "duplicate state"},
		{"unknown initial state", func(d *lifecycle.Definition) { d.Initial = "Missing" }, "initial"},
		{"missing events", func(d *lifecycle.Definition) { d.Events = nil }, "events"},
		{"empty event", func(d *lifecycle.Definition) { d.Events[0] = "" }, "event"},
		{"duplicate event", func(d *lifecycle.Definition) { d.Events = append(d.Events, "Publish") }, "duplicate event"},
		{"empty guard", func(d *lifecycle.Definition) { d.Guards[0] = "" }, "guard"},
		{"duplicate guard", func(d *lifecycle.Definition) { d.Guards = append(d.Guards, "reviewed") }, "duplicate guard"},
		{"unknown source", func(d *lifecycle.Definition) { d.Transitions[0].From = "Missing" }, "source"},
		{"unknown target", func(d *lifecycle.Definition) { d.Transitions[0].To = "Missing" }, "target"},
		{"unknown event", func(d *lifecycle.Definition) { d.Transitions[0].Event = "Missing" }, "event"},
		{"unknown guard", func(d *lifecycle.Definition) { d.Transitions[0].Guards[0] = "Missing" }, "guard"},
		{"repeated guard", func(d *lifecycle.Definition) {
			d.Transitions[0].Guards = append(d.Transitions[0].Guards, "reviewed")
		}, "duplicate guard"},
		{"duplicate transition", func(d *lifecycle.Definition) {
			d.Transitions = append(d.Transitions, d.Transitions[0])
		}, "ambiguous transition"},
		{"different target does not disambiguate", func(d *lifecycle.Definition) {
			other := d.Transitions[0]
			other.To = "Withdrawn"
			d.Transitions = append(d.Transitions, other)
		}, "ambiguous transition"},
		{"different guards do not disambiguate", func(d *lifecycle.Definition) {
			other := d.Transitions[0]
			other.Guards = nil
			d.Transitions = append(d.Transitions, other)
		}, "ambiguous transition"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def := publicationDefinition()
			tt.change(&def)
			machine, err := lifecycle.New(def)
			if err == nil || !strings.Contains(err.Error(), tt.want) || machine != nil {
				t.Fatalf("New() = %v, %v; want no machine and error containing %q", machine, err, tt.want)
			}
		})
	}
}

func TestEvaluationRequiresKnownTransitionsAndCurrentGuardEvidence(t *testing.T) {
	machine, err := lifecycle.New(publicationDefinition())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		state    lifecycle.State
		event    lifecycle.Event
		evidence lifecycle.Evidence
		outcome  lifecycle.Outcome
		next     lifecycle.State
		reason   lifecycle.Reason
		guard    lifecycle.Guard
	}{
		{"allowed", "Draft", "Publish", lifecycle.Evidence{"reviewed": lifecycle.Allowed, "authorized": lifecycle.Allowed},
			lifecycle.Allowed, "Published", lifecycle.TransitionAllowed, ""},
		{"missing first guard", "Draft", "Publish", lifecycle.Evidence{"authorized": lifecycle.Allowed},
			lifecycle.Unevaluable, "", lifecycle.GuardEvidenceMissing, "reviewed"},
		{"missing second guard", "Draft", "Publish", lifecycle.Evidence{"reviewed": lifecycle.Allowed},
			lifecycle.Unevaluable, "", lifecycle.GuardEvidenceMissing, "authorized"},
		{"no evidence", "Draft", "Publish", nil,
			lifecycle.Unevaluable, "", lifecycle.GuardEvidenceMissing, "reviewed"},
		{"uncertain guard", "Draft", "Publish", lifecycle.Evidence{"reviewed": lifecycle.Unevaluable, "authorized": lifecycle.Allowed},
			lifecycle.Unevaluable, "", lifecycle.GuardUnevaluable, "reviewed"},
		{"invalid guard outcome", "Draft", "Publish", lifecycle.Evidence{"reviewed": lifecycle.Outcome(255), "authorized": lifecycle.Allowed},
			lifecycle.Unevaluable, "", lifecycle.GuardEvidenceInvalid, "reviewed"},
		{"denied guard", "Draft", "Publish", lifecycle.Evidence{"reviewed": lifecycle.Denied, "authorized": lifecycle.Allowed},
			lifecycle.Denied, "", lifecycle.GuardDenied, "reviewed"},
		{"proved denial takes precedence over uncertainty", "Draft", "Publish", lifecycle.Evidence{"authorized": lifecycle.Denied},
			lifecycle.Denied, "", lifecycle.GuardDenied, "authorized"},
		{"multiple denials use definition order", "Draft", "Publish", lifecycle.Evidence{"authorized": lifecycle.Denied, "reviewed": lifecycle.Denied},
			lifecycle.Denied, "", lifecycle.GuardDenied, "reviewed"},
		{"unknown state", "Missing", "Publish", nil,
			lifecycle.Unevaluable, "", lifecycle.UnknownState, ""},
		{"unknown event", "Draft", "Missing", nil,
			lifecycle.Unevaluable, "", lifecycle.UnknownEvent, ""},
		{"forbidden transition", "Withdrawn", "Publish", lifecycle.Evidence{"reviewed": lifecycle.Allowed, "authorized": lifecycle.Allowed},
			lifecycle.Denied, "", lifecycle.TransitionNotDefined, ""},
		{"repeat is not implicitly allowed", "Published", "Publish", nil,
			lifecycle.Denied, "", lifecycle.TransitionNotDefined, ""},
		{"explicit guarded self transition", "Published", "Edit", lifecycle.Evidence{"authorized": lifecycle.Allowed},
			lifecycle.Allowed, "Published", lifecycle.TransitionAllowed, ""},
		{"unguarded transition", "Published", "Withdraw", nil,
			lifecycle.Allowed, "Withdrawn", lifecycle.TransitionAllowed, ""},
		{"unrelated evidence grants nothing", "Draft", "Publish", lifecycle.Evidence{"unrelated": lifecycle.Allowed},
			lifecycle.Unevaluable, "", lifecycle.GuardEvidenceMissing, "reviewed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := machine.Evaluate(tt.state, tt.event, tt.evidence)
			if got.Outcome() != tt.outcome || got.NextState() != tt.next || got.Reason() != tt.reason || got.Guard() != tt.guard {
				t.Fatalf("Evaluate() = (%v, %q, %q, %q); want (%v, %q, %q, %q)",
					got.Outcome(), got.NextState(), got.Reason(), got.Guard(),
					tt.outcome, tt.next, tt.reason, tt.guard)
			}
		})
	}
}

func TestEvaluationIsPureAndDefinitionIsSnapshotted(t *testing.T) {
	def := publicationDefinition()
	machine, err := lifecycle.New(def)
	if err != nil {
		t.Fatal(err)
	}
	evidence := lifecycle.Evidence{"reviewed": lifecycle.Allowed, "authorized": lifecycle.Allowed}
	before := lifecycle.Evidence{"reviewed": lifecycle.Allowed, "authorized": lifecycle.Allowed}
	want := machine.Evaluate("Draft", "Publish", evidence)
	def.States[0] = "Changed"
	def.Events[0] = "Changed"
	def.Guards[0] = "Changed"
	def.Transitions[0].To = "Withdrawn"
	def.Transitions[0].Guards[0] = "Changed"
	for range 10 {
		got := machine.Evaluate("Draft", "Publish", evidence)
		if got != want || got.Outcome() != lifecycle.Allowed || got.NextState() != "Published" {
			t.Fatalf("caller mutation changed machine or evaluation retained state: %v", got)
		}
	}
	if !reflect.DeepEqual(evidence, before) {
		t.Fatal("evaluation mutated supplied evidence")
	}
	evidence["reviewed"] = lifecycle.Denied
	if got := machine.Evaluate("Draft", "Publish", evidence); got.Outcome() != lifecycle.Denied {
		t.Fatal("evaluation reused stale evidence")
	}
	if want.Outcome() != lifecycle.Allowed || want.NextState() != "Published" {
		t.Fatal("later evaluation changed an earlier decision")
	}
}

func TestIndependentReservationMachine(t *testing.T) {
	machine, err := lifecycle.New(lifecycle.Definition{
		Initial: "Free",
		States:  []lifecycle.State{"Free", "Held"},
		Events:  []lifecycle.Event{"Reserve", "Release"},
		Guards:  []lifecycle.Guard{"owner"},
		Transitions: []lifecycle.Transition{
			{From: "Free", Event: "Reserve", To: "Held"},
			{From: "Held", Event: "Release", To: "Free", Guards: []lifecycle.Guard{"owner"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reserved := machine.Evaluate(machine.InitialState(), "Reserve", nil)
	if reserved.Outcome() != lifecycle.Allowed || reserved.NextState() != "Held" {
		t.Fatalf("reservation denied: %v", reserved)
	}
	if got := machine.Evaluate(reserved.NextState(), "Release", nil); got.Outcome() != lifecycle.Unevaluable {
		t.Fatal("reservation released without owner evidence")
	}
	released := machine.Evaluate(reserved.NextState(), "Release", lifecycle.Evidence{"owner": lifecycle.Allowed})
	if released.Outcome() != lifecycle.Allowed || released.NextState() != "Free" {
		t.Fatalf("authorized release denied: %v", released)
	}
}

func TestUnavailableMachineCannotAllow(t *testing.T) {
	for _, machine := range []*lifecycle.Machine{nil, {}} {
		got := machine.Evaluate("Active", "Remove", nil)
		if got.Outcome() != lifecycle.Unevaluable || got.NextState() != "" || got.Reason() != lifecycle.DefinitionUnavailable {
			t.Fatalf("unavailable definition allowed a transition: %v", got)
		}
	}
}
