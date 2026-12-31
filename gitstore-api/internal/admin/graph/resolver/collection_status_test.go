// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

func collectionStatusFixture(t *testing.T) (*Resolver, datastore.Datastore, *datastore.Collection) {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	collection := &datastore.Collection{
		UID: uuid.NewString(), Namespace: "acme", Name: "summer", APIVersion: "catalog.gitstore.dev/v1beta1",
		Kind: "Collection", ResourceVersion: "1", Generation: 2, Spec: json.RawMessage(`{"Title":"Summer"}`),
		Status: json.RawMessage(`{"observedGeneration":2,"conditions":[{"type":"AdmissionAccepted","status":"True"}]}`),
	}
	require.NoError(t, store.CreateCollection(t.Context(), collection))
	r, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)
	return r, store, collection
}

func collectionStatusInput(rv string) model.UpdateCollectionStatusInput {
	return model.UpdateCollectionStatusInput{
		Namespace: "acme", Name: "summer", ResourceVersion: rv,
		Conditions: []*model.ConditionInput{{Type: "MembersResolved", Status: "True", Reason: ptr("Evaluated")}},
		Resolved:   &model.ResolvedCollectionStatusInput{MemberCount: 3},
	}
}

func ptr[T any](v T) *T { return &v }

func TestUpdateCollectionStatusWritesCollectionStatusGuardedByResourceVersion(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)

	payload, err := r.Mutation().UpdateCollectionStatus(t.Context(), collectionStatusInput("1"))
	require.NoError(t, err)
	require.NotNil(t, payload.Collection)
	assert.Equal(t, "2", payload.Collection.Metadata.ResourceVersion)

	stored, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	assert.Equal(t, "2", stored.ResourceVersion)
	assert.EqualValues(t, 2, stored.Generation, "a status write never advances generation")
	assert.JSONEq(t, `{"Title":"Summer"}`, string(stored.Spec), "author-owned spec is untouched")
	var status struct {
		Conditions []struct{ Type, Status string } `json:"conditions"`
		Resolved   struct{ MemberCount int64 }     `json:"resolved"`
	}
	require.NoError(t, json.Unmarshal(stored.Status, &status))
	require.Len(t, status.Conditions, 2, "the admission condition is preserved")
	assert.Equal(t, "AdmissionAccepted", status.Conditions[0].Type)
	assert.Equal(t, "MembersResolved", status.Conditions[1].Type)
	assert.EqualValues(t, 3, status.Resolved.MemberCount)

	// A stale precondition cannot overwrite the newer status.
	_, err = r.Mutation().UpdateCollectionStatus(t.Context(), collectionStatusInput("1"))
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "CONFLICT", gqlErr.Extensions["code"])
}

func TestUpdateCollectionStatusCollectionUnchangedResultDoesNotAdvanceVersion(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	_, err := r.Mutation().UpdateCollectionStatus(t.Context(), collectionStatusInput("1"))
	require.NoError(t, err)

	payload, err := r.Mutation().UpdateCollectionStatus(t.Context(), collectionStatusInput("2"))
	require.NoError(t, err)
	assert.Equal(t, "2", payload.Collection.Metadata.ResourceVersion)
	stored, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	assert.Equal(t, "2", stored.ResourceVersion)
}

func TestUpdateCollectionStatusCollectionRejectsForeignConditionsMissingAndBadInput(t *testing.T) {
	r, _, _ := collectionStatusFixture(t)

	foreign := collectionStatusInput("1")
	foreign.Conditions = []*model.ConditionInput{{Type: "AdmissionAccepted", Status: "False"}}
	_, err := r.Mutation().UpdateCollectionStatus(t.Context(), foreign)
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "BAD_USER_INPUT", gqlErr.Extensions["code"])

	negative := collectionStatusInput("1")
	negative.Resolved = &model.ResolvedCollectionStatusInput{MemberCount: -1}
	_, err = r.Mutation().UpdateCollectionStatus(t.Context(), negative)
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "BAD_USER_INPUT", gqlErr.Extensions["code"])

	missing := collectionStatusInput("1")
	missing.Name = "gone"
	_, err = r.Mutation().UpdateCollectionStatus(t.Context(), missing)
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "NOT_FOUND", gqlErr.Extensions["code"])
}

// collectionGeneralWriteForbidden fails the heavyweight authored-write path so
// a test can prove the status mutation uses only the narrow status method.
type collectionGeneralWriteForbidden struct{ datastore.Datastore }

func (collectionGeneralWriteForbidden) UpdateCollection(context.Context, *datastore.Collection, string) error {
	return errors.New("UpdateCollection must not carry a status write")
}

func TestUpdateCollectionStatusUsesStatusOnlyDatastoreWrite(t *testing.T) {
	_, store, _ := collectionStatusFixture(t)
	r, err := NewResolver(ResolverDeps{Store: collectionGeneralWriteForbidden{store}, Logger: zap.NewNop()})
	require.NoError(t, err)

	payload, err := r.Mutation().UpdateCollectionStatus(t.Context(), collectionStatusInput("1"))
	require.NoError(t, err)
	assert.Equal(t, "2", payload.Collection.Metadata.ResourceVersion)
}

// The controller's status write touches status and resourceVersion only: the
// foreign finalizers, termination state, labels, owner references and spec of
// the stored Collection are exactly what the caller of the shared write path
// left, and status fields no one asked to change survive.
func TestUpdateCollectionStatusPreservesEverythingExceptTheRequestedStatusFields(t *testing.T) {
	_, store, collection := collectionStatusFixture(t)
	stored, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	expected := stored.ResourceVersion
	now := time.Now().UTC()
	stored.Finalizers = []string{"example.com/keep", datastore.CollectionForegroundDeletionFinalizer}
	stored.DeletionTimestamp = &now
	stored.Labels = map[string]string{"tier": "gold"}
	stored.OwnerReferences = json.RawMessage(`[{"kind":"Repository","name":"catalog","uid":"r1"}]`)
	stored.Status = json.RawMessage(`{"observedGeneration":2,"membershipAttempt":4,"futureField":{"x":1},` +
		`"conditions":[{"type":"AdmissionAccepted","status":"True"}],"resolved":{"memberCount":9,"evaluation":3}}`)
	datastore.AdvanceCollectionSystemVersion(stored)
	require.NoError(t, store.UpdateCollection(t.Context(), stored, expected))
	before, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)

	attempt := int64(5)
	after, err := store.UpdateCollectionStatus(t.Context(), before.Namespace, before.Name, datastore.CollectionStatusPatch{
		ResourceVersion: before.ResourceVersion, MembershipAttempt: &attempt,
	})
	require.NoError(t, err)

	assert.Equal(t, before.Finalizers, after.Finalizers)
	assert.Equal(t, before.DeletionTimestamp, after.DeletionTimestamp)
	assert.Equal(t, before.Labels, after.Labels)
	assert.JSONEq(t, string(before.OwnerReferences), string(after.OwnerReferences))
	assert.JSONEq(t, string(before.Spec), string(after.Spec))
	assert.Equal(t, before.Generation, after.Generation)
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(after.Status, &status))
	assert.JSONEq(t, `5`, string(status["membershipAttempt"]))
	assert.JSONEq(t, `{"x":1}`, string(status["futureField"]))
	assert.JSONEq(t, `{"memberCount":9,"evaluation":3}`, string(status["resolved"]))
	assert.JSONEq(t, `2`, string(status["observedGeneration"]))
	assert.JSONEq(t, `[{"type":"AdmissionAccepted","status":"True"}]`, string(status["conditions"]))
}

// An authored write (Git push or createCollection/updateCollection) owns the
// spec and records its own admission, but the controller-owned status survives
// it: the membership attempt counter never regresses below evaluations already
// stored, the published membership stays served, and the unchanged
// observedGeneration is what makes the new selector read as STALE until the
// controller evaluates it. Foreign finalizers are untouched as well.
func TestAuthoredCollectionUpdatePreservesControllerOwnedStatus(t *testing.T) {
	f := newCollectionMatrixFixture(t, collectionMatrixProvider(t), false)
	before := f.current(t)
	foreign := *before
	foreign.Finalizers = []string{"example.com/keep"}
	expected := foreign.ResourceVersion
	datastore.AdvanceCollectionSystemVersion(&foreign)
	require.NoError(t, f.env.store.UpdateCollection(t.Context(), &foreign, expected))
	before = f.current(t)
	viewBefore := datastore.CollectionMembershipStatus(before)
	require.EqualValues(t, 2, viewBefore.Attempt)
	require.EqualValues(t, 1, viewBefore.Evaluation)

	manifest := validCollectionManifest("summer")
	manifest.Spec = &model.CollectionSpecInput{Title: "Autumn"}
	_, err := f.env.service.commitCollectionManifest(t.Context(), manifest, "alice", false)
	require.NoError(t, err)

	after := f.current(t)
	assert.Greater(t, after.Generation, before.Generation, "the authored change is a new generation")
	assert.Equal(t, []string{"example.com/keep"}, after.Finalizers)
	view := datastore.CollectionMembershipStatus(after)
	assert.Equal(t, viewBefore.Attempt, view.Attempt, "the allocated membership attempt never regresses")
	assert.Equal(t, viewBefore.Evaluation, view.Evaluation)
	assert.Equal(t, viewBefore.MemberCount, view.MemberCount)
	assert.Equal(t, "True", view.MembersResolved)
	assert.Equal(t, viewBefore.ObservedGeneration, view.ObservedGeneration, "only the controller observes a generation")
	assert.Less(t, view.ObservedGeneration, after.Generation, "so the new selector is stale until evaluated")

	var status struct {
		LastAppliedRevision string `json:"lastAppliedRevision"`
		Conditions          []struct {
			Type               string `json:"type"`
			Status             string `json:"status"`
			ObservedGeneration int64  `json:"observedGeneration"`
		} `json:"conditions"`
	}
	require.NoError(t, json.Unmarshal(after.Status, &status))
	assert.Equal(t, after.Revision, status.LastAppliedRevision)
	types := map[string]int64{}
	for _, condition := range status.Conditions {
		types[condition.Type] = condition.ObservedGeneration
	}
	assert.Equal(t, after.Generation, types["AdmissionAccepted"], "admission records the new generation")
	assert.Contains(t, types, "MembersResolved")
}

// The authored input types carry no status, finalizer or membership field, so
// a non-controller cannot name controller-owned state at all; the matrix proves
// the status, membership and final-removal mutations are denied to every
// identity but the controller (and, for final removal, the namespace admin).
func TestCollectionAuthoredInputsCarryNoControllerOwnedFields(t *testing.T) {
	for _, input := range []any{model.CreateCollectionInput{}, model.UpdateCollectionInput{}, model.CollectionSpecInput{}} {
		typ := reflect.TypeOf(input)
		for i := range typ.NumField() {
			switch name := typ.Field(i).Name; name {
			case "Status", "Finalizers", "Resolved", "MembershipAttempt", "Conditions", "DeletionTimestamp":
				t.Errorf("%s exposes controller-owned field %s", typ.Name(), name)
			}
		}
	}
}
