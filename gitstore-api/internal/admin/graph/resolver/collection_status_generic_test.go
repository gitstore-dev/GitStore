// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"testing"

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

func collectionStatusInput(rv string) model.UpdateResourceStatusInput {
	return model.UpdateResourceStatusInput{
		Kind: "Collection", Namespace: "acme", Name: "summer", ResourceVersion: rv,
		Conditions: []*model.ConditionInput{{Type: "MembersResolved", Status: "True", Reason: ptr("Evaluated")}},
		Resolved:   map[string]any{"memberCount": 3},
	}
}

func ptr[T any](v T) *T { return &v }

func TestUpdateResourceStatusWritesCollectionStatusGuardedByResourceVersion(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)

	payload, err := r.Mutation().UpdateResourceStatus(t.Context(), collectionStatusInput("1"))
	require.NoError(t, err)
	require.NotNil(t, payload.Object)
	metadata, _ := payload.Object["metadata"].(map[string]any)
	assert.Equal(t, "2", metadata["resourceVersion"])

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
	_, err = r.Mutation().UpdateResourceStatus(t.Context(), collectionStatusInput("1"))
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "CONFLICT", gqlErr.Extensions["code"])
}

func TestUpdateResourceStatusCollectionUnchangedResultDoesNotAdvanceVersion(t *testing.T) {
	r, store, collection := collectionStatusFixture(t)
	_, err := r.Mutation().UpdateResourceStatus(t.Context(), collectionStatusInput("1"))
	require.NoError(t, err)

	payload, err := r.Mutation().UpdateResourceStatus(t.Context(), collectionStatusInput("2"))
	require.NoError(t, err)
	metadata, _ := payload.Object["metadata"].(map[string]any)
	assert.Equal(t, "2", metadata["resourceVersion"])
	stored, err := store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err)
	assert.Equal(t, "2", stored.ResourceVersion)
}

func TestUpdateResourceStatusCollectionRejectsForeignConditionsMissingAndBadInput(t *testing.T) {
	r, _, _ := collectionStatusFixture(t)

	foreign := collectionStatusInput("1")
	foreign.Conditions = []*model.ConditionInput{{Type: "AdmissionAccepted", Status: "False"}}
	_, err := r.Mutation().UpdateResourceStatus(t.Context(), foreign)
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "BAD_USER_INPUT", gqlErr.Extensions["code"])

	negative := collectionStatusInput("1")
	negative.Resolved = map[string]any{"memberCount": -1}
	_, err = r.Mutation().UpdateResourceStatus(t.Context(), negative)
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "BAD_USER_INPUT", gqlErr.Extensions["code"])

	missing := collectionStatusInput("1")
	missing.Name = "gone"
	_, err = r.Mutation().UpdateResourceStatus(t.Context(), missing)
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "NOT_FOUND", gqlErr.Extensions["code"])

	finalizers := collectionStatusInput("1")
	finalizers.Finalizers = []string{"x"}
	_, err = r.Mutation().UpdateResourceStatus(t.Context(), finalizers)
	require.ErrorAs(t, err, &gqlErr)
	assert.Equal(t, "BAD_USER_INPUT", gqlErr.Extensions["code"], "controller status writes cannot touch finalizers")
}
