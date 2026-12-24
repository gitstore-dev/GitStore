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
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The first bound variant write creates the Product relation head; every later
// Product and variant write keeps it current through final Product removal.
func TestProductVariantNativeRelationHeadFollowsProductLifecycle(t *testing.T) {
	store, _, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "relation-head-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	options := `"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]`
	parent := newProduct(namespace.Name, "parent")
	parent.ResourceVersion, parent.Generation = "1", 1
	parent.Spec = json.RawMessage(`{"title":"Parent",` + options + `}`)
	require.NoError(t, store.CreateProduct(ctx, parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	_, err := scylla.ReadProductVariantRelationHeadForTest(ctx, store, key)
	require.ErrorIs(t, err, datastore.ErrNotFound, "an unbound Product has no relation head")

	variant := newProductVariant(namespace.Name, "bound", "sku-"+uuid.NewString(), parent.Name)
	variant.ResourceVersion, variant.Generation = "1", 1
	variant.Spec = json.RawMessage(`{"sku":"` + variant.SKU + `","productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`)
	variant.OwnerReferences = json.RawMessage(`[{"uid":"` + parent.UID + `","kind":"Product","name":"parent","apiVersion":"catalog.gitstore.dev/v1beta1","blockOwnerDeletion":true}]`)
	require.NoError(t, store.CreateProductVariant(ctx, variant))
	head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, store, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
	require.EqualValues(t, 1, head.BlockingCount)
	require.Equal(t, datastore.ProductVariantRelationServing, head.CoveragePhase)
	require.Equal(t, parent.ResourceVersion, head.ResourceVersion)

	parent.ResourceVersion, parent.Generation, parent.Body = "2", 2, "edited"
	require.NoError(t, store.UpdateProduct(ctx, parent, "1"))
	head, err = scylla.ReadProductVariantRelationHeadForTest(ctx, store, key)
	require.NoError(t, err)
	require.Equal(t, "2", head.ResourceVersion, "a Product update advances its head")
	require.Empty(t, head.OperationID)
	target := datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Name: parent.Name,
	}
	evidence, err := store.(datastore.TranslationTargetFenceStore).ReadTargetEvidence(ctx, target)
	require.NoError(t, err, "a head-coordinated update rolls the translation target fence forward")
	require.Equal(t, "2", evidence.ResourceVersion)

	variant.ResourceVersion, variant.Body = "2", "edited"
	require.NoError(t, store.UpdateProductVariant(ctx, variant, "1"), "a bound update qualifies the current Product")

	lifecycle := store.(datastore.ProductLifecycleStore)
	terminating, err := lifecycle.MarkProductTerminating(ctx, parent.UID, "2", "", time.Now().UTC().Truncate(time.Millisecond))
	require.NoError(t, err)
	head, err = scylla.ReadProductVariantRelationHeadForTest(ctx, store, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationTerminating, head.Phase)
	require.Equal(t, terminating.ResourceVersion, head.ResourceVersion)
	require.ErrorIs(t, lifecycle.CompleteProductDeletion(ctx, parent.UID, terminating.ResourceVersion), datastore.ErrConflict,
		"a blocking variant keeps the Product")

	require.NoError(t, store.DeleteProductVariant(ctx, variant.UID))
	head, err = scylla.ReadProductVariantRelationHeadForTest(ctx, store, key)
	require.NoError(t, err)
	require.EqualValues(t, 0, head.BlockingCount)
	require.NoError(t, lifecycle.CompleteProductDeletion(ctx, parent.UID, terminating.ResourceVersion))
	head, err = scylla.ReadProductVariantRelationHeadForTest(ctx, store, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationRemoved, head.Phase)
	_, err = store.GetProduct(ctx, parent.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

// A resolved variant's authored update commits and closes in one owned
// operation: it withdraws the resolution it invalidates, keeps the binding and
// combination claim, and the controller re-resolves it at the new version.
func TestProductVariantNativeAuthoredUpdateWithdrawsResolution(t *testing.T) {
	store, _, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "withdraw-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	parent := newProduct(namespace.Name, "parent")
	parent.ResourceVersion, parent.Generation = "1", 1
	parent.Spec = json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`)
	require.NoError(t, store.CreateProduct(ctx, parent))
	variant := newProductVariant(namespace.Name, "variant", "", parent.Name)
	variant.ResourceVersion, variant.Generation = "1", 1
	variant.Spec = json.RawMessage(`{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`)
	require.NoError(t, store.CreateProductVariant(ctx, variant))
	lifecycle := store.(datastore.ProductVariantLifecycleStore)
	resolve := func(current *datastore.ProductVariant) *datastore.ProductVariant {
		t.Helper()
		resolved, err := lifecycle.UpdateProductVariantStatus(ctx, current.Namespace, current.Name, current.UID, datastore.ProductVariantStatusPatch{
			ResourceVersion: current.ResourceVersion,
			Parent:          &datastore.ProductVariantParentObservation{Name: parent.Name, UID: parent.UID, ResourceVersion: parent.ResourceVersion},
			Conditions: []catalog.Condition{
				{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: current.Generation},
				{Type: catalog.ConditionOptionsAccepted, Status: catalog.ConditionTrue, ObservedGeneration: current.Generation},
			},
		})
		require.NoError(t, err)
		return resolved
	}
	resolved := resolve(variant)
	require.Error(t, datastore.RequireUnresolvedProductVariantStatus(resolved), "the observation resolves the variant")

	edited := *resolved
	edited.Body = "edited"
	datastore.AdvanceProductVariantSystemVersion(&edited)
	require.NoError(t, store.UpdateProductVariant(ctx, &edited, resolved.ResourceVersion))
	stored, err := store.GetProductVariant(ctx, variant.UID)
	require.NoError(t, err)
	require.Equal(t, "edited", stored.Body)
	require.Empty(t, stored.MutationIntent, "the owned update closed")
	require.NoError(t, datastore.RequireUnresolvedProductVariantStatus(stored), "the update withdrew the resolution")
	bound, err := datastore.ProductVariantBoundProductUID(stored.OwnerReferences)
	require.NoError(t, err)
	require.Equal(t, parent.UID, bound, "the binding is kept")

	again := resolve(stored)
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(again.Status, &status))
	require.NotNil(t, status.Resolved)
	require.NotEmpty(t, status.Resolved.SelectedOptionsHash, "the retained claim is accepted again")
}
