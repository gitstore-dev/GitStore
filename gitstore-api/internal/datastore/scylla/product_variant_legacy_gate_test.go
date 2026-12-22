// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestLegacyProductVariantWritesFailBeforeSideEffects(t *testing.T) {
	store := &scyllaDatastore{}
	require.False(t, datastore.ProductVariantAuthoringSupported(store))
	ctx := context.Background()
	called := false
	err := store.legacyProductVariantWrite(ctx, func(context.Context) error {
		called = true
		return nil
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.False(t, called)

	variant := &datastore.ProductVariant{UID: "uid", Namespace: "namespace", Name: "variant"}
	require.ErrorIs(t, store.CreateProductVariant(ctx, variant), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, store.UpdateProductVariant(ctx, variant, "1"), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, store.DeleteProductVariant(ctx, variant.UID), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, store.DeleteProductVariantWithResourceVersion(ctx, variant.UID, "1"), datastore.ErrProjectionNotReady)
	_, err = store.BeginProductVariantMutation(ctx, datastore.ProductVariantMutationIntent{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: "87f35d8b-85a0-4bdf-b82f-c81f66c647d4"}
	require.ErrorIs(t, store.AbortProductVariantMutation(ctx, identity, "1", "fence"), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, store.CommitProductVariantMutation(ctx, variant, "1", "fence"), datastore.ErrProjectionNotReady)
	_, err = store.MarkProductVariantTerminating(ctx, variant.UID, "1", "", time.Now())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = store.UpdateProductVariantStatus(ctx, variant.Namespace, variant.Name, variant.UID, datastore.ProductVariantStatusPatch{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.ErrorIs(t, store.CompleteProductVariantDeletion(ctx, variant.UID, "1"), datastore.ErrProjectionNotReady)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.CreateProductVariant(cancelled, variant), context.Canceled)
	require.ErrorIs(t, store.AbortProductVariantMutation(cancelled, identity, "1", "fence"), context.Canceled)
}
