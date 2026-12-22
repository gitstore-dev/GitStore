// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

// CREATE, UPDATE, STATUS, TERMINATE and REMOVE run the owned Namespace protocol;
// the staged Begin/Commit/Abort writers stay gated until their owned sequences
// are wired.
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
	_, err = store.BeginProductVariantMutation(ctx, datastore.ProductVariantMutationIntent{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: "87f35d8b-85a0-4bdf-b82f-c81f66c647d4"}
	require.ErrorIs(t, store.AbortProductVariantMutation(ctx, identity, "1", "fence"), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, store.CommitProductVariantMutation(ctx, variant, "1", "fence"), datastore.ErrProjectionNotReady)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, store.AbortProductVariantMutation(cancelled, identity, "1", "fence"), context.Canceled)
}
