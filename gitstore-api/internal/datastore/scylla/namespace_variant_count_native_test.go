// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Namespace deletion reads the fence's live ProductVariant count, so it is
// decided immediately and needs no repair runtime or projection coverage.
func TestNamespaceVariantCountDecidesDeletionImmediately(t *testing.T) {
	store, peer, session := openTestReplicas(t, testScyllaConfigWithoutAutoMigrate(t))
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "variant-count-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	count := func() int64 {
		t.Helper()
		var variants int64
		require.NoError(t, session.Query("SELECT variants FROM namespace_catalog_fences_by_uid WHERE uid=?",
			gocql.UUID(uuid.MustParse(namespace.UID))).Consistency(gocql.Serial).Scan(&variants))
		return variants
	}
	create := func(name string) *datastore.ProductVariant {
		t.Helper()
		variant := newProductVariant(namespace.Name, name, "", "parent")
		variant.ResourceVersion, variant.Generation = "1", 1
		require.NoError(t, store.CreateProductVariant(t.Context(), variant))
		return variant
	}
	require.Zero(t, count())

	first, second := create("first"), create("second")
	require.EqualValues(t, 2, count())
	require.ErrorIs(t, peer.DeleteNamespace(t.Context(), namespace.UID), datastore.ErrNamespaceNotEmpty)

	first.ResourceVersion, first.Body = "2", "updated"
	require.NoError(t, store.UpdateProductVariant(t.Context(), first, "1"))
	require.EqualValues(t, 2, count(), "updates do not change the count")

	require.NoError(t, store.DeleteProductVariant(t.Context(), first.UID))
	require.EqualValues(t, 1, count())
	require.ErrorIs(t, peer.DeleteNamespace(t.Context(), namespace.UID), datastore.ErrNamespaceNotEmpty)

	// A release interrupted after its LWT applied is recovered without counting twice.
	restore := scylla.FailMutationAfterForTest(store, "release-owned-variant-retired-namespace")
	_ = store.DeleteProductVariant(t.Context(), second.UID)
	restore()
	_, err := store.GetProductVariant(t.Context(), second.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.Zero(t, count())

	recreated := create(second.Name)
	require.EqualValues(t, 1, count(), "a name recreated under a new UID counts once")
	require.NoError(t, store.DeleteProductVariant(t.Context(), recreated.UID))
	require.Zero(t, count())
	require.NoError(t, peer.DeleteNamespace(t.Context(), namespace.UID))
}
