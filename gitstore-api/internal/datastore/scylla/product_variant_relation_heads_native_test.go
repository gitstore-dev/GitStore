// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"testing"
	"time"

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
