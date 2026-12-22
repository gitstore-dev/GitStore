// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductUIDFenceUsesGlobalClaimGeneration(t *testing.T) {
	image, first := productRegistryCreateRecoveryFixture(t)
	first.UIDClaimGeneration = 3
	store := &productNameFenceModel{}
	require.NoError(t, prepareProductUIDFence(t.Context(), store, first, &image.productRow))
	_, err := changeProductUIDFence(t.Context(), store, first, &image.productRow, productListingRetired)
	require.NoError(t, err)
	other := image.productRow
	other.NamespaceUID = gocql.UUID{1, 2, 3}
	old := first
	old.NamespaceUID = other.NamespaceUID
	old.UIDClaimGeneration = 2
	old.OperationID = "22222222-2222-4222-8222-222222222222"
	require.ErrorIs(t, prepareProductUIDFence(t.Context(), store, old, &other), datastore.ErrConflict)
	require.NoError(t, rejectProductUIDFence(t.Context(), store, old, &other))
	otherIntent := old
	otherIntent.UIDClaimGeneration = 4
	require.NoError(t, prepareProductUIDFence(t.Context(), store, otherIntent, &other))
	require.ErrorIs(t, prepareProductUIDFence(t.Context(), store, first, &image.productRow), datastore.ErrConflict)
}

func TestProductUIDProjectionVisible(t *testing.T) {
	image, intent := productRegistryCreateRecoveryFixture(t)
	intent.UIDClaimGeneration = 1
	store := &productNameFenceModel{}
	require.NoError(t, prepareProductUIDFence(t.Context(), store, intent, &image.productRow))
	visible, err := productUIDProjectionVisible(store.snapshot.Raw, image.NamespaceUID.String())
	require.NoError(t, err)
	require.False(t, visible)
	_, err = changeProductUIDFence(t.Context(), store, intent, &image.productRow, productListingLive)
	require.NoError(t, err)
	visible, err = productUIDProjectionVisible(store.snapshot.Raw, image.NamespaceUID.String())
	require.NoError(t, err)
	require.True(t, visible)
	visible, err = productUIDProjectionVisible(store.snapshot.Raw, gocql.UUID{1}.String())
	require.NoError(t, err)
	require.False(t, visible)
}
