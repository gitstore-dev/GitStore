// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type skuFixture struct {
	store datastore.Datastore
	base  datastore.ProductVariant
}

func newSKUFixture(t *testing.T, store datastore.Datastore) skuFixture {
	t.Helper()
	namespace := "sku-" + uuid.NewString()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: namespace}))
	repositoryID := uuid.NewString()
	require.NoError(t, store.CreateRepository(t.Context(), &datastore.Repository{UID: repositoryID, Namespace: namespace, Name: "catalog"}))
	return skuFixture{store: store, base: datastore.ProductVariant{
		Namespace: namespace, RepositoryID: repositoryID, ProductRefName: "parent",
	}}
}

func (f skuFixture) variant(name, sku string) *datastore.ProductVariant {
	variant := f.base
	variant.UID, variant.Name, variant.SKU = uuid.NewString(), name, sku
	variant.ResourceVersion = "1"
	spec := map[string]any{"productRef": map[string]string{"name": variant.ProductRefName}}
	if sku != "" {
		spec["sku"] = sku
	}
	variant.Spec, _ = json.Marshal(spec)
	return &variant
}

// RunProductVariantSKUContract verifies optional-SKU lookup, uniqueness, retention through
// termination and reuse only after final removal.
func RunProductVariantSKUContract(t *testing.T, ds datastore.Datastore) {
	t.Run("lookup is exact and namespace scoped", func(t *testing.T) {
		f := newSKUFixture(t, ds)
		owner := f.variant("owner", "Sku-1")
		require.NoError(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(owner)))

		found, err := f.store.GetProductVariantBySKU(t.Context(), f.base.Namespace, "Sku-1")
		require.NoError(t, err)
		assert.Equal(t, owner.UID, found.UID)
		for _, test := range []struct {
			name, namespace, sku string
			want                 error
		}{
			{"case differs", f.base.Namespace, "sku-1", datastore.ErrNotFound},
			{"surrounding space differs", f.base.Namespace, " Sku-1", datastore.ErrNotFound},
			{"other namespace", "other", "Sku-1", datastore.ErrNotFound},
			{"empty", f.base.Namespace, "", datastore.ErrInvalidArgument},
		} {
			_, err := f.store.GetProductVariantBySKU(t.Context(), test.namespace, test.sku)
			require.ErrorIs(t, err, test.want, test.name)
		}
	})

	t.Run("absent SKUs do not collide", func(t *testing.T) {
		f := newSKUFixture(t, ds)
		require.NoError(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(f.variant("one", ""))))
		require.NoError(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(f.variant("two", ""))))
		_, err := f.store.GetProductVariantBySKU(t.Context(), f.base.Namespace, "")
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	})

	t.Run("assigned SKU is retained through termination and reusable after removal", func(t *testing.T) {
		f := newSKUFixture(t, ds)
		lifecycle, ok := f.store.(datastore.ProductVariantLifecycleStore)
		require.True(t, ok, "backend must implement the lifecycle store")
		owner := f.variant("owner", "reuse-1")
		require.NoError(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(owner)))

		terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), owner.UID, owner.ResourceVersion,
			datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
		require.NoError(t, err)
		require.ErrorIs(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(f.variant("rival", "reuse-1"))), datastore.ErrAlreadyExists,
			"a terminating owner keeps its SKU")
		held, err := f.store.GetProductVariantBySKU(t.Context(), f.base.Namespace, "reuse-1")
		require.NoError(t, err)
		assert.Equal(t, owner.UID, held.UID)

		require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), owner.UID, terminating.ResourceVersion))
		_, err = f.store.GetProductVariantBySKU(t.Context(), f.base.Namespace, "reuse-1")
		require.ErrorIs(t, err, datastore.ErrNotFound)
		successor := f.variant("rival", "reuse-1")
		require.NoError(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(successor)))
		found, err := f.store.GetProductVariantBySKU(t.Context(), f.base.Namespace, "reuse-1")
		require.NoError(t, err)
		assert.Equal(t, successor.UID, found.UID)
	})
}
