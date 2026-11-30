// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func skuVariant(base *datastore.ProductVariant, name, sku string) *datastore.ProductVariant {
	variant := *base
	variant.UID, variant.Name, variant.SKU = uuid.NewString(), name, sku
	variant.ResourceVersion, variant.WriteFence = "1", ""
	spec := map[string]any{"productRef": map[string]string{"name": variant.ProductRefName}}
	if sku != "" {
		spec["sku"] = sku
	}
	variant.Spec, _ = json.Marshal(spec)
	return &variant
}

func TestProductVariantSKULookupIsExactAndNamespaceScoped(t *testing.T) {
	store, _, base, _ := mutationStoreFixture(t, func(v *datastore.ProductVariant) { v.SKU = "" })
	owner := skuVariant(base, "owner", "Sku-1")
	require.NoError(t, store.CreateProductVariant(t.Context(), owner))

	found, err := store.GetProductVariantBySKU(t.Context(), base.Namespace, "Sku-1")
	require.NoError(t, err)
	assert.Equal(t, owner.UID, found.UID)

	for _, test := range []struct {
		name, namespace, sku string
		want                 error
	}{
		{"case differs", base.Namespace, "sku-1", datastore.ErrNotFound},
		{"surrounding space differs", base.Namespace, " Sku-1", datastore.ErrNotFound},
		{"other namespace", "other", "Sku-1", datastore.ErrNotFound},
		{"empty", base.Namespace, "", datastore.ErrInvalidArgument},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := store.GetProductVariantBySKU(t.Context(), test.namespace, test.sku)
			require.ErrorIs(t, err, test.want)
		})
	}
}

func TestProductVariantAbsentSKUsDoNotCollide(t *testing.T) {
	store, _, base, _ := mutationStoreFixture(t, func(v *datastore.ProductVariant) { v.SKU = "" })
	require.NoError(t, store.CreateProductVariant(t.Context(), skuVariant(base, "one", "")))
	require.NoError(t, store.CreateProductVariant(t.Context(), skuVariant(base, "two", "")))
	_, err := store.GetProductVariantBySKU(t.Context(), base.Namespace, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantAssignedSKURetainedThroughTerminationAndReusableAfterRemoval(t *testing.T) {
	store, _, base, _ := mutationStoreFixture(t, func(v *datastore.ProductVariant) { v.SKU = "" })
	lifecycle, ok := store.(datastore.ProductVariantLifecycleStore)
	require.True(t, ok)
	owner := skuVariant(base, "owner", "reuse-1")
	require.NoError(t, store.CreateProductVariant(t.Context(), owner))

	terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), owner.UID, owner.ResourceVersion,
		datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
	require.NoError(t, err)

	err = store.CreateProductVariant(t.Context(), skuVariant(base, "rival", "reuse-1"))
	require.ErrorIs(t, err, datastore.ErrAlreadyExists, "terminating owner keeps its SKU")
	held, err := store.GetProductVariantBySKU(t.Context(), base.Namespace, "reuse-1")
	require.NoError(t, err)
	assert.Equal(t, owner.UID, held.UID)

	require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), owner.UID, terminating.ResourceVersion))
	_, err = store.GetProductVariantBySKU(t.Context(), base.Namespace, "reuse-1")
	require.ErrorIs(t, err, datastore.ErrNotFound)

	successor := skuVariant(base, "rival", "reuse-1")
	require.NoError(t, store.CreateProductVariant(t.Context(), successor))
	found, err := store.GetProductVariantBySKU(t.Context(), base.Namespace, "reuse-1")
	require.NoError(t, err)
	assert.Equal(t, successor.UID, found.UID)
}
