// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type product struct {
	labels      map[string]string
	terminating bool
}

type fakeProducts struct {
	items []product
	err   error
	calls int
}

func (f *fakeProducts) VisitProducts(_ context.Context, _ string, visit func(map[string]string, bool) error) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	for _, p := range f.items {
		if err := visit(p.labels, p.terminating); err != nil {
			return err
		}
	}
	return nil
}

type fakeStatus struct {
	mu    sync.Mutex
	err   error
	calls []*status.StatusPatch
}

func (f *fakeStatus) Apply(_ context.Context, _ types.WorkItemKey, patch *status.StatusPatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, patch)
	return f.err
}

var key = types.WorkItemKey{Kind: Kind, Namespace: "acme", Name: "summer"}

func resource(selector *Selector) Resource {
	return Resource{
		Metadata: Metadata{UID: "u1", Namespace: "acme", Name: "summer", ResourceVersion: "4", Generation: 2},
		Spec:     Spec{Selector: selector},
		Status: status.ResourceStatus{Conditions: []*status.Condition{
			{Type: "AdmissionAccepted", Status: "TRUE", LastTransitionTime: time.Unix(1, 0)},
		}},
	}
}

func lookupOf(r Resource, found bool) func(context.Context, types.WorkItemKey) (Resource, bool, error) {
	return func(context.Context, types.WorkItemKey) (Resource, bool, error) { return r, found, nil }
}

func memberCount(t *testing.T, patch *status.StatusPatch) int64 {
	t.Helper()
	var resolved struct {
		MemberCount int64 `json:"memberCount"`
	}
	require.NoError(t, json.Unmarshal(patch.Resolved, &resolved))
	return resolved.MemberCount
}

func conditionOf(patch *status.StatusPatch, conditionType string) *status.Condition {
	for _, c := range patch.Conditions {
		if c.Type == conditionType {
			return c
		}
	}
	return nil
}

func TestSelectorMatchesAllOperatorsAndSemantics(t *testing.T) {
	labels := map[string]string{"team": "catalog", "tier": "core", "env": "prod"}
	for name, tc := range map[string]struct {
		selector *Selector
		want     bool
	}{
		"nil selector matches nothing":     {nil, false},
		"empty selector matches nothing":   {&Selector{}, false},
		"matchLabels all present":          {&Selector{MatchLabels: map[string]string{"team": "catalog", "tier": "core"}}, true},
		"matchLabels mismatch":             {&Selector{MatchLabels: map[string]string{"team": "other"}}, false},
		"matchLabels missing key":          {&Selector{MatchLabels: map[string]string{"absent": ""}}, true},
		"In matches":                       {&Selector{MatchExpressions: []Requirement{{"tier", "IN", []string{"core", "edge"}}}}, true},
		"In missing key":                   {&Selector{MatchExpressions: []Requirement{{"absent", "IN", []string{"x"}}}}, false},
		"In wrong value":                   {&Selector{MatchExpressions: []Requirement{{"tier", "IN", []string{"edge"}}}}, false},
		"NotIn missing key matches":        {&Selector{MatchExpressions: []Requirement{{"absent", "NOT_IN", []string{"x"}}}}, true},
		"NotIn excluded value":             {&Selector{MatchExpressions: []Requirement{{"tier", "NOT_IN", []string{"core"}}}}, false},
		"Exists":                           {&Selector{MatchExpressions: []Requirement{{"env", "EXISTS", nil}}}, true},
		"Exists missing":                   {&Selector{MatchExpressions: []Requirement{{"absent", "EXISTS", nil}}}, false},
		"DoesNotExist":                     {&Selector{MatchExpressions: []Requirement{{"absent", "DOES_NOT_EXIST", nil}}}, true},
		"DoesNotExist present":             {&Selector{MatchExpressions: []Requirement{{"env", "DOES_NOT_EXIST", nil}}}, false},
		"negative-only selector matches":   {&Selector{MatchExpressions: []Requirement{{"legacy", "DOES_NOT_EXIST", nil}}}, true},
		"AND of labels and expressions":    {&Selector{MatchLabels: map[string]string{"team": "catalog"}, MatchExpressions: []Requirement{{"tier", "NOT_IN", []string{"edge"}}}}, true},
		"AND fails when expression fails":  {&Selector{MatchLabels: map[string]string{"team": "catalog"}, MatchExpressions: []Requirement{{"tier", "IN", []string{"edge"}}}}, false},
		"unknown operator matches nothing": {&Selector{MatchExpressions: []Requirement{{"tier", "BOGUS", nil}}}, false},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.want, tc.selector.Matches(labels)) })
	}
}

func TestReconcilePublishesCompleteCountAndConditions(t *testing.T) {
	products := &fakeProducts{items: []product{
		{labels: map[string]string{"team": "catalog"}},
		{labels: map[string]string{"team": "catalog"}},
		{labels: map[string]string{"team": "catalog"}, terminating: true},
		{labels: map[string]string{"team": "other"}},
	}}
	client := &fakeStatus{}
	r := NewReconcilerWithLookup(lookupOf(resource(&Selector{MatchLabels: map[string]string{"team": "catalog"}}), true), products, client, nil)

	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	require.Len(t, client.calls, 1)
	patch := client.calls[0]
	assert.Equal(t, "4", patch.ResourceVersion, "the write is guarded by the observed resource version")
	assert.EqualValues(t, 2, *patch.ObservedGeneration)
	assert.EqualValues(t, 2, memberCount(t, patch), "terminating Products are not members")
	members := conditionOf(patch, "MembersResolved")
	require.NotNil(t, members)
	assert.Equal(t, "TRUE", members.Status)
	ready := conditionOf(patch, "Ready")
	require.NotNil(t, ready)
	assert.Equal(t, "TRUE", ready.Status)
	assert.Nil(t, conditionOf(patch, "AdmissionAccepted"), "admission-owned conditions are never rewritten")
}

func TestReconcileZeroMemberResultIsCompleteNotAbsent(t *testing.T) {
	for name, selector := range map[string]*Selector{"no selector": nil, "empty selector": {}, "no matches": {MatchLabels: map[string]string{"x": "y"}}} {
		t.Run(name, func(t *testing.T) {
			client := &fakeStatus{}
			products := &fakeProducts{items: []product{{labels: map[string]string{"team": "catalog"}}}}
			r := NewReconcilerWithLookup(lookupOf(resource(selector), true), products, client, nil)
			require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
			require.Len(t, client.calls, 1)
			assert.EqualValues(t, 0, memberCount(t, client.calls[0]))
			assert.Equal(t, "TRUE", conditionOf(client.calls[0], "MembersResolved").Status)
		})
	}
}

// An incomplete Product observation must never be published as a complete count.
func TestReconcileDoesNotPublishWhileProductObservationIsIncomplete(t *testing.T) {
	client := &fakeStatus{}
	products := &fakeProducts{err: checkpoint.ErrSnapshotInProgress}
	r := NewReconcilerWithLookup(lookupOf(resource(&Selector{MatchLabels: map[string]string{"a": "b"}}), true), products, client, nil)
	require.IsType(t, types.TransientFailure{}, r.Reconcile(t.Context(), key))
	assert.Empty(t, client.calls)
}

func TestReconcileIsIdempotentAndSkipsUnchangedStatus(t *testing.T) {
	selector := &Selector{MatchLabels: map[string]string{"team": "catalog"}}
	products := &fakeProducts{items: []product{{labels: map[string]string{"team": "catalog"}}}}
	client := &fakeStatus{}
	current := resource(selector)
	r := NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) { return current, true, nil }, products, client, nil)
	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	require.Len(t, client.calls, 1)

	// The watch now delivers the controller's own write back as status.
	written := client.calls[0]
	current.Metadata.ResourceVersion = "5"
	current.Status = status.ResourceStatus{
		ResourceVersion: "5", ObservedGeneration: *written.ObservedGeneration, Resolved: written.Resolved,
		Conditions: append(current.Status.Conditions, written.Conditions...),
	}
	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	assert.Len(t, client.calls, 1, "replayed or duplicate work does not rewrite an unchanged result")
}

func TestReconcileConflictRequeuesWithoutConsumingRetryBudget(t *testing.T) {
	client := &fakeStatus{err: types.ErrConflict}
	r := NewReconcilerWithLookup(lookupOf(resource(&Selector{MatchLabels: map[string]string{"a": "b"}}), true), &fakeProducts{}, client, nil)
	assert.IsType(t, types.RequeueAfter{}, r.Reconcile(t.Context(), key))

	client.err = errors.New("api down")
	assert.IsType(t, types.TransientFailure{}, r.Reconcile(t.Context(), key))
}

func TestReconcileLeavesMissingAndTerminatingCollectionsAlone(t *testing.T) {
	client := &fakeStatus{}
	products := &fakeProducts{}
	r := NewReconcilerWithLookup(lookupOf(Resource{}, false), products, client, nil)
	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))

	terminating := resource(&Selector{MatchLabels: map[string]string{"a": "b"}})
	now := time.Now()
	terminating.Metadata.DeletionTimestamp = &now
	r = NewReconcilerWithLookup(lookupOf(terminating, true), products, client, nil)
	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	assert.Empty(t, client.calls)
	assert.Zero(t, products.calls, "a terminating Collection is not evaluated")
}

func TestReconcileReadyRequiresAdmission(t *testing.T) {
	unadmitted := resource(&Selector{MatchLabels: map[string]string{"a": "b"}})
	unadmitted.Status.Conditions = nil
	client := &fakeStatus{}
	r := NewReconcilerWithLookup(lookupOf(unadmitted, true), &fakeProducts{}, client, nil)
	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	require.Len(t, client.calls, 1)
	assert.Equal(t, "TRUE", conditionOf(client.calls[0], "MembersResolved").Status, "membership is independent of admission")
	assert.Equal(t, "FALSE", conditionOf(client.calls[0], "Ready").Status)
}
