// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/schemavalidate"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type completionCall struct{ namespace, name, resourceVersion, id string }

// fakeCompletion replays scripted outcomes, then succeeds.
type fakeCompletion struct {
	results []error
	calls   []completionCall
}

func (f *fakeCompletion) CompleteDeletion(_ context.Context, namespace, name, resourceVersion, id string) error {
	f.calls = append(f.calls, completionCall{namespace, name, resourceVersion, id})
	if len(f.results) == 0 {
		return nil
	}
	err := f.results[0]
	f.results = f.results[1:]
	return err
}

func terminatingResource(finalizers ...string) Resource {
	r := resource(&Selector{MatchLabels: map[string]string{"a": "b"}})
	r.ID = "Q29sbGVjdGlvbjp1MQ"
	now := time.Now()
	r.Metadata.DeletionTimestamp = &now
	r.Metadata.Finalizers = finalizers
	return r
}

func TestTerminatingCollectionCompletesExactIncarnationWithoutTouchingProducts(t *testing.T) {
	products := &fakeProducts{items: []product{{labels: map[string]string{"a": "b"}}}}
	client, completion := &fakeStatus{}, &fakeCompletion{}
	r := NewReconcilerWithLookup(lookupOf(terminatingResource(foregroundDeletionFinalizer, "example.com/keep"), true), products, client, nil, completion)

	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	assert.Equal(t, []completionCall{{"acme", "summer", "4", "Q29sbGVjdGlvbjp1MQ"}}, completion.calls)
	assert.Zero(t, products.calls, "cleanup never evaluates or mutates Products")
	assert.Empty(t, client.calls, "a completed removal writes no status")
}

func TestTerminatingCollectionWithoutOwnFinalizerIsLeftAlone(t *testing.T) {
	completion := &fakeCompletion{}
	r := NewReconcilerWithLookup(lookupOf(terminatingResource("example.com/keep"), true), &fakeProducts{}, &fakeStatus{}, nil, completion)

	require.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
	assert.Empty(t, completion.calls, "unrelated finalizers belong to their owners")
}

func TestCompletionIsReplayedAfterTransientFailureAndRestart(t *testing.T) {
	completion := &fakeCompletion{results: []error{errors.New("api unavailable")}}
	r := NewReconcilerWithLookup(lookupOf(terminatingResource(foregroundDeletionFinalizer), true), &fakeProducts{}, &fakeStatus{}, nil, completion)

	assert.IsType(t, types.TransientFailure{}, r.Reconcile(t.Context(), key))
	// A restarted controller rebuilds the reconciler from the durable
	// observation and replays the same idempotent completion.
	restarted := NewReconcilerWithLookup(lookupOf(terminatingResource(foregroundDeletionFinalizer), true), &fakeProducts{}, &fakeStatus{}, nil, completion)
	assert.IsType(t, types.Success{}, restarted.Reconcile(t.Context(), key))
	require.Len(t, completion.calls, 2)
	assert.Equal(t, completion.calls[0], completion.calls[1])
}

func TestStaleIncarnationConflictRequeuesQuickly(t *testing.T) {
	completion := &fakeCompletion{results: []error{types.ErrConflict}}
	r := NewReconcilerWithLookup(lookupOf(terminatingResource(foregroundDeletionFinalizer), true), &fakeProducts{}, &fakeStatus{}, nil, completion)

	assert.Equal(t, types.RequeueAfter{After: conflictRequeueDelay}, r.Reconcile(t.Context(), key))
}

func TestBlockedDeletionIsRecordedInStatusAndRetriedWithShortBoundedDelay(t *testing.T) {
	completion := &fakeCompletion{results: []error{ErrDeletionBlocked, ErrDeletionBlocked}}
	client := &fakeStatus{}
	current := terminatingResource(foregroundDeletionFinalizer)
	r := NewReconcilerWithLookup(func(context.Context, types.WorkItemKey) (Resource, bool, error) { return current, true, nil }, &fakeProducts{}, client, nil, completion)

	assert.Equal(t, types.RequeueAfter{After: deletionBlockedRequeueDelay}, r.Reconcile(t.Context(), key))
	require.Len(t, client.calls, 1)
	ready := conditionOf(client.calls[0], "Ready")
	require.NotNil(t, ready)
	assert.Equal(t, "FALSE", ready.Status)
	assert.Equal(t, reasonDeletionBlocked, ready.Reason)
	assert.Nil(t, client.calls[0].Resolved, "blocked deletion preserves the published membership result")
	assert.Less(t, deletionBlockedRequeueDelay, 10*time.Second)

	// The recorded state arrives back through the watch: an identical retry
	// writes nothing, so blocked deletion cannot spin through status writes.
	recorded := *ready
	current.Status.Conditions = append(current.Status.Conditions, &recorded)
	current.Status.ObservedGeneration = *client.calls[0].ObservedGeneration
	assert.Equal(t, types.RequeueAfter{After: deletionBlockedRequeueDelay}, r.Reconcile(t.Context(), key))
	assert.Len(t, client.calls, 1)
}

func TestBlockedDeletionCompletesOnceDependentsAreGone(t *testing.T) {
	completion := &fakeCompletion{results: []error{ErrDeletionBlocked}}
	r := NewReconcilerWithLookup(lookupOf(terminatingResource(foregroundDeletionFinalizer), true), &fakeProducts{}, &fakeStatus{}, nil, completion)

	assert.IsType(t, types.RequeueAfter{}, r.Reconcile(t.Context(), key))
	assert.IsType(t, types.Success{}, r.Reconcile(t.Context(), key))
}

func TestBlockedDeletionStatusConflictRequeues(t *testing.T) {
	completion := &fakeCompletion{results: []error{ErrDeletionBlocked}}
	r := NewReconcilerWithLookup(lookupOf(terminatingResource(foregroundDeletionFinalizer), true), &fakeProducts{}, &fakeStatus{err: types.ErrConflict}, nil, completion)

	assert.Equal(t, types.RequeueAfter{After: conflictRequeueDelay}, r.Reconcile(t.Context(), key))
}

func completionServer(t *testing.T, body string, input *map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Variables struct {
				Input map[string]any `json:"input"`
			} `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			return
		}
		*input = request.Variables.Input
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCompletionClientSendsObservedNodeIDAndMapsOutcomes(t *testing.T) {
	var input map[string]any
	server := completionServer(t, `{"data":{"completeCollectionDeletion":{"id":"x"}}}`, &input)
	client := NewGraphQLCompletionClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
	require.NoError(t, client.CompleteDeletion(t.Context(), "acme", "summer", "7", "node-id"))
	assert.Equal(t, map[string]any{"id": "node-id", "namespace": "acme", "name": "summer", "resourceVersion": "7"}, input)

	for code, want := range map[string]error{"RESOURCE_VERSION_CONFLICT": types.ErrConflict, blockedDeletionCode: ErrDeletionBlocked} {
		server := completionServer(t, `{"errors":[{"message":"no","extensions":{"code":"`+code+`"}}]}`, &input)
		client := NewGraphQLCompletionClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
		assert.ErrorIs(t, client.CompleteDeletion(t.Context(), "acme", "summer", "7", "node-id"), want, code)
	}
}

func TestGraphQLOperationsMatchSchema(t *testing.T) {
	schemavalidate.Validate(t, []schemavalidate.Operation{
		{Name: "completeCollectionDeletionMutation", Query: completeCollectionDeletionMutation},
	})
}
