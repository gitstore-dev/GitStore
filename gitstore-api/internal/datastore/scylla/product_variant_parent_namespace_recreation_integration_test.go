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

func TestProductParentRemovalRecoveryAfterNamespaceRecreation(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	old := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-recreation-" + uuid.NewString()}
	require.NoError(t, first.CreateNamespace(ctx, old))
	now := time.Now().UTC().Truncate(time.Millisecond)
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: old.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
		CreationTimestamp: now, DeletionTimestamp: &now, Spec: json.RawMessage(`{"title":"Parent"}`),
	}
	require.NoError(t, first.CreateProduct(ctx, product))
	key := datastore.ProductVariantRelationKey{NamespaceUID: old.UID, ProductUID: product.UID}
	initial := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, initial))
	head := &datastore.ProductVariantRelationHead{
		Key: key, Epoch: 2, Phase: datastore.ProductVariantRelationTerminating, ResourceVersion: "1",
		CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing,
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, initial, head))
	restore := scylla.FailMutationBeforeForTest(first, "finish-product-intent")
	err := first.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	require.NoError(t, first.DeleteNamespace(ctx, old.UID))
	replacementNamespace := &datastore.Namespace{UID: uuid.NewString(), Name: old.Name}
	require.NoError(t, second.CreateNamespace(ctx, replacementNamespace))
	replacement := &datastore.Product{
		UID: uuid.NewString(), Namespace: old.Name, Name: product.Name,
		APIVersion: product.APIVersion, Kind: product.Kind, ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Replacement"}`),
	}
	require.NoError(t, second.CreateProduct(ctx, replacement))
	before, err := second.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	processed, recoveryErr := first.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed)
	t.Logf("old namespace recovery: %v", recoveryErr)
	after, err := second.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, replacementNamespace.UID, after.NamespaceUID)
}
