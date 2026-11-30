// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type parentResolutionFixture struct {
	store    datastore.Datastore
	parent   *datastore.Product
	variants []*datastore.ProductVariant
}

func newParentResolutionFixture(t *testing.T, count int) parentResolutionFixture {
	t.Helper()
	store := newTestStore(t)
	namespace := "pv-resolve-" + uuid.NewString()
	namespaceUID := uuid.NewString()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: namespaceUID, Name: namespace, ResourceVersion: "1"}))
	source := datastore.TranslationTargetSourceIdentity{NamespaceUID: namespaceUID}
	repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace, Name: "catalog", ResourceVersion: "1"}
	require.NoError(t, store.CreateRepository(t.Context(), repository))
	created := time.Now().UTC().Truncate(time.Millisecond)
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace, Name: "parent", ResourceVersion: "1", RepositoryID: repository.UID,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1, CreationTimestamp: created, TranslationTargetSource: source,
		Spec: json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`),
	}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	parent, err := store.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	owners, err := json.Marshal([]catalog.OwnerReference{{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Name: parent.Name, UID: parent.UID, BlockOwnerDeletion: true,
	}})
	require.NoError(t, err)
	fixture := parentResolutionFixture{store: store, parent: parent}
	for i := range count {
		variant := &datastore.ProductVariant{
			UID: uuid.NewString(), Namespace: namespace, Name: "variant-" + string(rune('a'+i)),
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", RepositoryID: repository.UID,
			CreationTimestamp: created.Add(time.Duration(i+1) * time.Millisecond), ResourceVersion: "1", Generation: 1,
			ProductRefName: parent.Name, OwnerReferences: owners, TranslationTargetSource: source,
			Spec:   json.RawMessage(`{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`),
			Status: json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True","observedGeneration":1}]}`),
		}
		require.NoError(t, store.CreateProductVariant(t.Context(), variant))
		stored, err := store.GetProductVariant(t.Context(), variant.UID)
		require.NoError(t, err)
		fixture.variants = append(fixture.variants, stored)
	}
	return fixture
}

func (f parentResolutionFixture) patch(variant *datastore.ProductVariant, optionsAccepted bool) datastore.ProductVariantStatusPatch {
	status := catalog.ConditionFalse
	if optionsAccepted {
		status = catalog.ConditionTrue
	}
	return datastore.ProductVariantStatusPatch{
		ResourceVersion: variant.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: f.parent.Name, UID: f.parent.UID, ResourceVersion: f.parent.ResourceVersion,
		},
		Conditions: []catalog.Condition{
			{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: variant.Generation},
			{Type: catalog.ConditionOptionsAccepted, Status: status, ObservedGeneration: variant.Generation},
		},
	}
}

func selectedHash(t *testing.T, variant *datastore.ProductVariant) string {
	t.Helper()
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(variant.Status, &status))
	require.NotNil(t, status.Resolved)
	return status.Resolved.SelectedOptionsHash
}

func TestProductVariantNativeParentResolutionClaimsCombinationOnce(t *testing.T) {
	f := newParentResolutionFixture(t, 2)
	lifecycle := f.store.(datastore.ProductVariantLifecycleStore)
	first, second := f.variants[0], f.variants[1]

	resolved, err := lifecycle.UpdateProductVariantStatus(t.Context(), first.Namespace, first.Name, first.UID, f.patch(first, true))
	require.NoError(t, err)
	assert.NotEmpty(t, selectedHash(t, resolved), "the winner records the canonical selection")

	repeated, err := lifecycle.UpdateProductVariantStatus(t.Context(), first.Namespace, first.Name, first.UID, f.patch(resolved, true))
	require.NoError(t, err)
	assert.Equal(t, resolved.ResourceVersion, repeated.ResourceVersion, "an unchanged resolution does not advance the version")

	_, err = lifecycle.UpdateProductVariantStatus(t.Context(), second.Namespace, second.Name, second.UID, f.patch(second, true))
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a held combination cannot be reported accepted twice")

	conflicted, err := lifecycle.UpdateProductVariantStatus(t.Context(), second.Namespace, second.Name, second.UID, f.patch(second, false))
	require.NoError(t, err, "the conflict is reported explicitly as not accepted")
	assert.Empty(t, selectedHash(t, conflicted))

	terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), first.UID, repeated.ResourceVersion,
		datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
	require.NoError(t, err)
	require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), first.UID, terminating.ResourceVersion))

	accepted, err := lifecycle.UpdateProductVariantStatus(t.Context(), second.Namespace, second.Name, second.UID, f.patch(conflicted, true))
	require.NoError(t, err, "final removal releases the combination")
	assert.NotEmpty(t, selectedHash(t, accepted))
}

func TestProductVariantNativeParentResolutionRejectsStaleParent(t *testing.T) {
	f := newParentResolutionFixture(t, 1)
	lifecycle := f.store.(datastore.ProductVariantLifecycleStore)
	variant := f.variants[0]
	patch := f.patch(variant, true)
	patch.Parent.ResourceVersion = "999"
	_, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.ErrorIs(t, err, datastore.ErrConflict, "an observation of a superseded parent version is stale")
}
