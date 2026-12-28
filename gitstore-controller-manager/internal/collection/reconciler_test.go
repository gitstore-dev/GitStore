// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

type product struct {
	name        string
	labels      map[string]string
	terminating bool
}

func (p product) uid() string { return testUID(p.name) }

type fakeProducts struct {
	items []product
	err   error
	calls int
}

func (f *fakeProducts) VisitProducts(_ context.Context, _ string, visit func(string, map[string]string, bool) error) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	for _, p := range f.items {
		if err := visit(p.uid(), p.labels, p.terminating); err != nil {
			return err
		}
	}
	return nil
}

// fakeAPI emulates the API side of membership: the resource version CAS,
// attempt allocation, staged rows of an unpublished attempt, the rollback an
// abandoned attempt needs before publication, and the published members.
// globalID builds the Relay global ID the API serves as metadata.uid.
func globalID(kind, raw string) string {
	return base64.StdEncoding.EncodeToString([]byte("gid://GitStore/" + kind + "/" + raw))
}

type fakeAPI struct {
	mu            sync.Mutex
	uid           string
	generation    int64
	rv            int
	attempt       int64
	evaluation    int64
	count         int64
	conditions    []*status.Condition
	members       map[string]bool // published members at evaluation
	staged        map[string]bool // rows of the allocated attempt: true = add, false = remove
	rollbackLeft  int
	rollbackSteps int   // empty batches an abandoned attempt needs
	applyErr      error // returned by the n-th ApplyMembership call (applyErrAt, 1-based)
	applyErrAt    int
	statusErr     error

	batches    [][2]int // add, remove sizes per ApplyMembership call
	allocated  []int64
	applyCalls int
	published  []*status.StatusPatch
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{uid: globalID("Collection", "11111111-1111-7111-8111-111111111111"), generation: 2, rv: 4, members: map[string]bool{}, staged: map[string]bool{},
		conditions: []*status.Condition{{Type: "AdmissionAccepted", Status: "TRUE", LastTransitionTime: time.Unix(1, 0)}}}
}

func (f *fakeAPI) resource(selector *Selector) Resource {
	f.mu.Lock()
	defer f.mu.Unlock()
	resolved, _ := json.Marshal(resolvedStatus{MemberCount: f.count, Evaluation: f.evaluation})
	r := Resource{
		Metadata: Metadata{UID: f.uid, Namespace: "acme", Name: "summer", ResourceVersion: strconv.Itoa(f.rv), Generation: f.generation},
		Spec:     Spec{Selector: selector},
		Status: status.ResourceStatus{
			ResourceVersion: strconv.Itoa(f.rv), MembershipAttempt: f.attempt,
			Conditions: slices.Clone(f.conditions),
		},
	}
	if f.evaluation > 0 {
		r.Status.Resolved = resolved
		r.Status.ObservedGeneration = f.generation
	}
	return r
}

func (f *fakeAPI) AllocateAttempt(_ context.Context, _ types.WorkItemKey, resourceVersion string, attempt int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if resourceVersion != strconv.Itoa(f.rv) {
		return "", types.ErrConflict
	}
	if attempt <= f.attempt {
		return "", fmt.Errorf("attempt %d does not exceed %d", attempt, f.attempt)
	}
	f.attempt, f.staged = attempt, map[string]bool{}
	f.rollbackLeft = 0
	if attempt > f.evaluation+1 {
		f.rollbackLeft = f.rollbackSteps
	}
	f.allocated = append(f.allocated, attempt)
	f.rv++
	return strconv.Itoa(f.rv), nil
}

func (f *fakeAPI) ApplyMembership(_ context.Context, _ types.WorkItemKey, uid string, evaluation int64, add, remove []string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applyCalls++
	if f.applyErr != nil && f.applyCalls == f.applyErrAt {
		return 0, f.applyErr
	}
	if uid != f.uid {
		return 0, types.ErrNotFound
	}
	if evaluation != f.attempt {
		return 0, types.ErrConflict
	}
	if len(add)+len(remove) > status.CollectionMembershipPageSize {
		return 0, errors.New("batch exceeds the page bound")
	}
	for _, u := range add {
		f.staged[u] = true
	}
	for _, u := range remove {
		f.staged[u] = false
	}
	f.batches = append(f.batches, [2]int{len(add), len(remove)})
	rolled := 0
	if f.rollbackLeft > 0 {
		f.rollbackLeft--
		f.rv++ // the rollback cursor is recorded in status
		rolled = 1
	}
	return len(add) + len(remove) + rolled, nil
}

func (f *fakeAPI) VisitPublishedMembers(_ context.Context, _ types.WorkItemKey, visit func(string, []string) error) error {
	f.mu.Lock()
	uids := make([]string, 0, len(f.members))
	for u := range f.members {
		uids = append(uids, u)
	}
	collection := f.uid
	f.mu.Unlock()
	sort.Strings(uids)
	for len(uids) > 0 {
		n := min(status.CollectionMembershipPageSize, len(uids))
		if err := visit(collection, uids[:n]); err != nil {
			return err
		}
		uids = uids[n:]
	}
	return nil
}

func (f *fakeAPI) CurrentResourceVersion(context.Context, types.WorkItemKey) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strconv.Itoa(f.rv), nil
}

func (f *fakeAPI) Apply(_ context.Context, _ types.WorkItemKey, patch *status.StatusPatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return f.statusErr
	}
	if patch.ResourceVersion != strconv.Itoa(f.rv) {
		return types.ErrConflict
	}
	var resolved resolvedStatus
	if err := json.Unmarshal(patch.Resolved, &resolved); err != nil {
		return err
	}
	if resolved.Evaluation > f.evaluation {
		if resolved.Evaluation != f.attempt {
			return errors.New("only the allocated attempt may be published")
		}
		if f.rollbackLeft > 0 {
			return status.ErrMembershipRollbackPending
		}
		for u, added := range f.staged {
			if added {
				f.members[u] = true
			} else {
				delete(f.members, u)
			}
		}
		f.evaluation = resolved.Evaluation
	}
	f.count, f.generation = resolved.MemberCount, max(f.generation, *patch.ObservedGeneration)
	for _, c := range patch.Conditions {
		f.conditions = append(slices.DeleteFunc(f.conditions, func(x *status.Condition) bool { return x.Type == c.Type }), c)
	}
	f.rv++
	f.published = append(f.published, patch)
	return nil
}

func (f *fakeAPI) memberNames(t *testing.T) []string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for u := range f.members {
		names = append(names, u)
	}
	sort.Strings(names)
	return names
}

// fakeStatus records the status patches of tests that never publish membership.
type fakeStatus struct {
	err   error
	calls []*status.StatusPatch
}

func (f *fakeStatus) Apply(_ context.Context, _ types.WorkItemKey, patch *status.StatusPatch) error {
	f.calls = append(f.calls, patch)
	return f.err
}

func lookupOf(r Resource, found bool) func(context.Context, types.WorkItemKey) (Resource, bool, error) {
	return func(context.Context, types.WorkItemKey) (Resource, bool, error) { return r, found, nil }
}

func resource(selector *Selector) Resource { return newFakeAPI().resource(selector) }

var key = types.WorkItemKey{Kind: Kind, Namespace: "acme", Name: "summer"}

var gold = &Selector{MatchLabels: map[string]string{"tier": "gold"}}

func goldProducts(n int) []product {
	var items []product
	for i := range n {
		items = append(items, product{name: fmt.Sprintf("p%04d", i), labels: map[string]string{"tier": "gold"}})
	}
	return items
}

// harness wires a Reconciler to a fakeAPI whose resource is re-read per call,
// the way the durable projection catches up with the API between wakeups.
type harness struct {
	api      *fakeAPI
	products *fakeProducts
	selector *Selector
	r        *Reconciler
}

func newHarness(selector *Selector, items ...product) *harness {
	h := &harness{api: newFakeAPI(), products: &fakeProducts{items: items}, selector: selector}
	h.r = NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) {
		return h.api.resource(h.selector), true, nil
	}, h.products, h.api, h.api, nil)
	return h
}

func (h *harness) reconcile(t *testing.T) types.ReconcileResult {
	t.Helper()
	return h.r.Reconcile(t.Context(), key)
}

func conditionOf(patch *status.StatusPatch, conditionType string) *status.Condition {
	for _, c := range patch.Conditions {
		if c.Type == conditionType {
			return c
		}
	}
	return nil
}

func names(items ...product) []string {
	out := make([]string, len(items))
	for i, p := range items {
		out[i] = p.uid()
	}
	sort.Strings(out)
	return out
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

func TestReconcilePublishesEvaluationCountAndConditionsTogether(t *testing.T) {
	items := append(goldProducts(2), product{name: "going", labels: map[string]string{"tier": "gold"}, terminating: true},
		product{name: "other", labels: map[string]string{"tier": "silver"}})
	h := newHarness(gold, items...)

	require.IsType(t, types.Success{}, h.reconcile(t))
	require.Len(t, h.api.published, 1)
	patch := h.api.published[0]
	var resolved resolvedStatus
	require.NoError(t, json.Unmarshal(patch.Resolved, &resolved))
	assert.EqualValues(t, 2, resolved.MemberCount, "terminating Products are not members")
	assert.EqualValues(t, 1, resolved.Evaluation)
	assert.EqualValues(t, 2, *patch.ObservedGeneration)
	assert.Equal(t, "TRUE", conditionOf(patch, "MembersResolved").Status)
	assert.Equal(t, "TRUE", conditionOf(patch, "Ready").Status)
	assert.Nil(t, conditionOf(patch, "AdmissionAccepted"), "admission-owned conditions are never rewritten")
	assert.Equal(t, names(goldProducts(2)...), h.api.memberNames(t))
	assert.Equal(t, [][2]int{{2, 0}}, h.api.batches)
}

func TestReconcileZeroMemberResultIsPublishedAsEvaluationOne(t *testing.T) {
	for name, selector := range map[string]*Selector{"no selector": nil, "empty selector": {}, "no matches": {MatchLabels: map[string]string{"x": "y"}}} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(selector, product{name: "a", labels: map[string]string{"team": "catalog"}})
			require.IsType(t, types.Success{}, h.reconcile(t))
			require.Len(t, h.api.published, 1)
			var resolved resolvedStatus
			require.NoError(t, json.Unmarshal(h.api.published[0].Resolved, &resolved))
			assert.EqualValues(t, 0, resolved.MemberCount)
			assert.EqualValues(t, 1, resolved.Evaluation, "an empty Collection is complete, not pending")
			assert.Empty(t, h.api.batches)
		})
	}
}

func TestReconcileWritesBatchesOfAtMostTheAPIBound(t *testing.T) {
	h := newHarness(gold, goldProducts(600)...)
	require.IsType(t, types.Success{}, h.reconcile(t))
	assert.Equal(t, [][2]int{{250, 0}, {250, 0}, {100, 0}}, h.api.batches)
	assert.Len(t, h.api.memberNames(t), 600)
	assert.Equal(t, []int64{1}, h.api.allocated, "one attempt per evaluation")
}

// A converged Collection costs no attempt, no rows and no status write.
func TestReconcileIsIdempotentOnReplay(t *testing.T) {
	h := newHarness(gold, goldProducts(3)...)
	require.IsType(t, types.Success{}, h.reconcile(t))
	writes, batches := len(h.api.published), len(h.api.batches)
	for range 3 {
		require.IsType(t, types.Success{}, h.reconcile(t))
	}
	assert.Len(t, h.api.published, writes)
	assert.Len(t, h.api.batches, batches)
	assert.Equal(t, []int64{1}, h.api.allocated)
}

func TestReconcileWritesOnlyTheDifferenceOnDrift(t *testing.T) {
	items := goldProducts(10)
	h := newHarness(gold, items...)
	require.IsType(t, types.Success{}, h.reconcile(t))

	// p0000 loses the label, a new Product gains it.
	h.products.items = append([]product{{name: "p0000", labels: map[string]string{"tier": "silver"}}}, items[1:]...)
	h.products.items = append(h.products.items, product{name: "fresh", labels: map[string]string{"tier": "gold"}})
	require.IsType(t, types.Success{}, h.reconcile(t))
	assert.Equal(t, [][2]int{{10, 0}, {0, 1}, {1, 0}}, h.api.batches, "only the changed members are written")
	assert.Equal(t, []int64{1, 2}, h.api.allocated)
	assert.Equal(t, names(append(items[1:], product{name: "fresh"})...), h.api.memberNames(t))
	assert.EqualValues(t, 10, h.api.count)
}

func TestReconcileSelectorChangeReplacesMembership(t *testing.T) {
	items := []product{
		{name: "a", labels: map[string]string{"tier": "gold"}},
		{name: "b", labels: map[string]string{"tier": "silver"}},
	}
	h := newHarness(gold, items...)
	require.IsType(t, types.Success{}, h.reconcile(t))
	h.selector = &Selector{MatchLabels: map[string]string{"tier": "silver"}}
	h.api.generation = 3
	require.IsType(t, types.Success{}, h.reconcile(t))
	assert.Equal(t, names(items[1]), h.api.memberNames(t))
	assert.EqualValues(t, 3, h.api.generation)
}

// A new generation with an unchanged result publishes status only: it needs no
// attempt, so the table is not rolled back or rewritten.
func TestReconcileGenerationChangeWithSameMembersAllocatesNothing(t *testing.T) {
	h := newHarness(gold, goldProducts(2)...)
	require.IsType(t, types.Success{}, h.reconcile(t))
	h.api.generation = 3
	require.IsType(t, types.Success{}, h.reconcile(t))
	assert.Equal(t, []int64{1}, h.api.allocated)
	require.Len(t, h.api.published, 2)
	assert.EqualValues(t, 3, *h.api.published[1].ObservedGeneration)
}

// An attempt that aborts between batches leaves rows nobody published. The next
// wakeup diffs against the published state again, allocates a new attempt, and
// publishes it after the API rolled the abandoned rows back.
func TestReconcileResumesAfterAbortedAttempt(t *testing.T) {
	h := newHarness(gold, goldProducts(600)...)
	h.api.applyErr, h.api.applyErrAt = errors.New("api restarted"), 2
	require.IsType(t, types.TransientFailure{}, h.reconcile(t))
	assert.Empty(t, h.api.published, "an aborted attempt publishes nothing")
	assert.Empty(t, h.api.memberNames(t))

	h.api.rollbackSteps = 3
	require.IsType(t, types.Success{}, h.reconcile(t))
	assert.Equal(t, []int64{1, 2}, h.api.allocated, "the aborted attempt 1 is skipped over")
	assert.Len(t, h.api.memberNames(t), 600)
	assert.EqualValues(t, 2, h.api.evaluation)
}

func TestReconcileContinuesRollbackBeforePublishing(t *testing.T) {
	h := newHarness(gold, goldProducts(3)...)
	h.api.applyErr, h.api.applyErrAt = errors.New("api restarted"), 1
	require.IsType(t, types.TransientFailure{}, h.reconcile(t))
	h.api.rollbackSteps = 4 // more empty steps than the batches provide
	require.IsType(t, types.Success{}, h.reconcile(t))
	// One data batch plus the empty batches that finish the rollback.
	assert.Equal(t, [][2]int{{3, 0}, {0, 0}, {0, 0}, {0, 0}}, h.api.batches)
	assert.EqualValues(t, 2, h.api.evaluation)
}

func TestReconcileDoesNotPublishWhileProductObservationIsIncomplete(t *testing.T) {
	h := newHarness(gold)
	h.products.err = checkpoint.ErrSnapshotInProgress
	require.IsType(t, types.TransientFailure{}, h.reconcile(t))
	assert.Empty(t, h.api.published)
	assert.Empty(t, h.api.allocated)
}

func TestReconcileConflictRequeuesWithoutConsumingRetryBudget(t *testing.T) {
	h := newHarness(gold, goldProducts(1)...)
	h.api.statusErr = types.ErrConflict
	assert.IsType(t, types.RequeueAfter{}, h.reconcile(t))

	h.api.statusErr = errors.New("api down")
	assert.IsType(t, types.TransientFailure{}, h.reconcile(t))
}

// A stale resource version at allocation is contention, not an error.
func TestReconcileStaleProjectionRequeues(t *testing.T) {
	h := newHarness(gold, goldProducts(1)...)
	stale := h.api.resource(gold)
	h.api.rv++
	h.r = NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) { return stale, true, nil }, h.products, h.api, h.api, nil)
	assert.IsType(t, types.RequeueAfter{}, h.reconcile(t))
	assert.Empty(t, h.api.batches)
}

// A Collection recreated under the same name has a new UID: the evaluation of
// the old one must not write rows for it.
func TestReconcileRecreatedCollectionRequeues(t *testing.T) {
	h := newHarness(gold, goldProducts(2)...)
	require.IsType(t, types.Success{}, h.reconcile(t))
	stale := h.api.resource(gold)
	stale.Metadata.UID = "22222222-2222-7222-8222-222222222222"
	h.r = NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) { return stale, true, nil }, h.products, h.api, h.api, nil)
	assert.IsType(t, types.RequeueAfter{}, h.reconcile(t))
}

func TestReconcileLeavesMissingAndTerminatingCollectionsAlone(t *testing.T) {
	h := newHarness(gold, goldProducts(1)...)
	h.r = NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) { return Resource{}, false, nil }, h.products, h.api, h.api, nil)
	require.IsType(t, types.Success{}, h.reconcile(t))

	terminating := h.api.resource(gold)
	now := time.Now()
	terminating.Metadata.DeletionTimestamp = &now // without our finalizer: not ours to complete
	h.r = NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) { return terminating, true, nil }, h.products, h.api, h.api, nil)
	require.IsType(t, types.Success{}, h.reconcile(t))

	assert.Empty(t, h.api.published)
	assert.Empty(t, h.api.allocated)
	assert.Zero(t, h.products.calls, "a terminating Collection is not evaluated")
}

func TestReconcileReadyRequiresAdmission(t *testing.T) {
	h := newHarness(gold, goldProducts(1)...)
	h.api.conditions = nil
	require.IsType(t, types.Success{}, h.reconcile(t))
	require.Len(t, h.api.published, 1)
	assert.Equal(t, "TRUE", conditionOf(h.api.published[0], "MembersResolved").Status, "membership is independent of admission")
	assert.Equal(t, "FALSE", conditionOf(h.api.published[0], "Ready").Status)
}

// IDs are opaque to the controller: whatever the API served as metadata.uid is
// handed back unchanged, never decoded or validated.
func TestReconcileTreatsIDsAsOpaque(t *testing.T) {
	h := newHarness(gold)
	h.r = NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) {
		return h.api.resource(gold), true, nil
	},
		productSourceFunc(func(visit func(string, map[string]string, bool) error) error {
			return visit("opaque:product/1", map[string]string{"tier": "gold"}, false)
		}), h.api, h.api, nil)
	require.IsType(t, types.Success{}, h.reconcile(t))
	assert.Equal(t, map[string]bool{"opaque:product/1": true}, h.api.members)
}

type productSourceFunc func(func(string, map[string]string, bool) error) error

func (f productSourceFunc) VisitProducts(_ context.Context, _ string, visit func(string, map[string]string, bool) error) error {
	return f(visit)
}
