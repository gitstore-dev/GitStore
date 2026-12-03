// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package lifecycle

import (
	"fmt"
	"slices"
)

type State string
type Event string
type Guard string

type Outcome uint8

const (
	Unevaluable Outcome = iota
	Allowed
	Denied
)

type Reason string

const (
	TransitionAllowed     Reason = "transition_allowed"
	TransitionNotDefined  Reason = "transition_not_defined"
	DefinitionUnavailable Reason = "definition_unavailable"
	UnknownState          Reason = "unknown_state"
	UnknownEvent          Reason = "unknown_event"
	GuardEvidenceMissing  Reason = "guard_evidence_missing"
	GuardEvidenceInvalid  Reason = "guard_evidence_invalid"
	GuardUnevaluable      Reason = "guard_unevaluable"
	GuardDenied           Reason = "guard_denied"
)

type Evidence map[Guard]Outcome

type Definition struct {
	Initial     State
	States      []State
	Events      []Event
	Guards      []Guard
	Transitions []Transition
}

type Transition struct {
	From   State
	Event  Event
	To     State
	Guards []Guard
}

type Decision struct {
	outcome Outcome
	next    State
	reason  Reason
	guard   Guard
}

func (d Decision) Outcome() Outcome { return d.outcome }
func (d Decision) NextState() State { return d.next }
func (d Decision) Reason() Reason   { return d.reason }
func (d Decision) Guard() Guard     { return d.guard }

type transitionKey struct {
	state State
	event Event
}

type Machine struct {
	initial     State
	states      map[State]struct{}
	events      map[Event]struct{}
	transitions map[transitionKey]Transition
}

func New(def Definition) (*Machine, error) {
	if len(def.States) == 0 {
		return nil, fmt.Errorf("lifecycle: definition has no states")
	}
	if len(def.Events) == 0 {
		return nil, fmt.Errorf("lifecycle: definition has no events")
	}
	states, err := definitionSet(def.States, "state")
	if err != nil {
		return nil, err
	}
	if _, ok := states[def.Initial]; !ok {
		return nil, fmt.Errorf("lifecycle: unknown initial state %q", def.Initial)
	}
	events, err := definitionSet(def.Events, "event")
	if err != nil {
		return nil, err
	}
	guards, err := definitionSet(def.Guards, "guard")
	if err != nil {
		return nil, err
	}
	transitions := make(map[transitionKey]Transition, len(def.Transitions))
	for _, transition := range def.Transitions {
		if _, ok := states[transition.From]; !ok {
			return nil, fmt.Errorf("lifecycle: unknown source state %q", transition.From)
		}
		if _, ok := states[transition.To]; !ok {
			return nil, fmt.Errorf("lifecycle: unknown target state %q", transition.To)
		}
		if _, ok := events[transition.Event]; !ok {
			return nil, fmt.Errorf("lifecycle: unknown transition event %q", transition.Event)
		}
		if _, err := definitionSet(transition.Guards, "guard"); err != nil {
			return nil, err
		}
		for _, guard := range transition.Guards {
			if _, ok := guards[guard]; !ok {
				return nil, fmt.Errorf("lifecycle: unknown transition guard %q", guard)
			}
		}
		key := transitionKey{state: transition.From, event: transition.Event}
		if _, exists := transitions[key]; exists {
			return nil, fmt.Errorf("lifecycle: ambiguous transition for state %q and event %q", transition.From, transition.Event)
		}
		transition.Guards = slices.Clone(transition.Guards)
		transitions[key] = transition
	}
	return &Machine{
		initial: def.Initial, states: states, events: events, transitions: transitions,
	}, nil
}

func definitionSet[T ~string](values []T, kind string) (map[T]struct{}, error) {
	result := make(map[T]struct{}, len(values))
	for _, value := range values {
		if value == "" {
			return nil, fmt.Errorf("lifecycle: empty %s", kind)
		}
		if _, exists := result[value]; exists {
			return nil, fmt.Errorf("lifecycle: duplicate %s %q", kind, value)
		}
		result[value] = struct{}{}
	}
	return result, nil
}

func (m *Machine) InitialState() State {
	if m == nil {
		return ""
	}
	return m.initial
}

func (m *Machine) Evaluate(state State, event Event, evidence Evidence) Decision {
	if m == nil || len(m.states) == 0 {
		return Decision{reason: DefinitionUnavailable}
	}
	if _, ok := m.states[state]; !ok {
		return Decision{reason: UnknownState}
	}
	if _, ok := m.events[event]; !ok {
		return Decision{reason: UnknownEvent}
	}
	transition, ok := m.transitions[transitionKey{state: state, event: event}]
	if !ok {
		return Decision{outcome: Denied, reason: TransitionNotDefined}
	}
	var uncertain Decision
	// A proved denial wins over uncertainty; definition order breaks ties.
	for _, guard := range transition.Guards {
		outcome, exists := evidence[guard]
		if exists && outcome == Denied {
			return Decision{outcome: Denied, reason: GuardDenied, guard: guard}
		}
		var reason Reason
		switch {
		case !exists:
			reason = GuardEvidenceMissing
		case outcome == Unevaluable:
			reason = GuardUnevaluable
		case outcome != Allowed:
			reason = GuardEvidenceInvalid
		}
		if reason != "" && uncertain.reason == "" {
			uncertain = Decision{reason: reason, guard: guard}
		}
	}
	if uncertain.reason != "" {
		return uncertain
	}
	return Decision{outcome: Allowed, next: transition.To, reason: TransitionAllowed}
}
