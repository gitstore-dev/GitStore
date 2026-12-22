// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationMetadataUsesAuthorityAndRetirement(t *testing.T) {
	writer, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "target-metadata-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product-"+newID())
	product.Generation, product.ResourceVersion = 1, "1"
	require.NoError(t, writer.CreateProduct(ctx, product))
	fence, err := writer.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	})
	require.NoError(t, err)
	uid := mustProductUUID(t, product.UID)
	require.NoError(t, raw.Query(
		"UPDATE products_by_key SET name=?,translation_retired=true WHERE namespace=? AND creation_timestamp=? AND uid=?",
		"stale-projection", product.Namespace, product.CreationTimestamp, uid,
	).Exec())
	metadata, err := writer.(datastore.TranslationTargetMetadataStore).ReadTranslationTargetMetadata(ctx, fence)
	require.NoError(t, err)
	require.True(t, metadata.MaterialContentVerified)
	require.Equal(t, product.UID, metadata.Evidence.UID)
	require.Equal(t, product.Name, metadata.Evidence.Name)
	require.NoError(t, raw.Query(
		"INSERT INTO translation_target_tombstones_by_uid (kind,uid,retired,namespace,creation_timestamp) VALUES (?,?,false,?,?)",
		"Product", uid, product.Namespace, product.CreationTimestamp,
	).Exec())
	_, err = writer.GetProduct(ctx, product.UID)
	require.NoError(t, err, "retirement proof must not use the legacy Product projection")
	require.NoError(t, raw.Query("UPDATE namespaces_by_name SET uid=? WHERE name=?",
		mustProductUUID(t, newID()), namespace.Name).Exec())
	_, err = writer.(datastore.TranslationTargetMetadataStore).ReadTranslationTargetMetadata(ctx, fence)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.NoError(t, raw.Query("UPDATE namespaces_by_name SET uid=? WHERE name=?",
		mustProductUUID(t, namespace.UID), namespace.Name).Exec())
	require.NoError(t, raw.Query(
		"UPDATE translation_target_tombstones_by_uid SET retired=true WHERE kind=? AND uid=?", "Product", uid,
	).Exec())
	_, err = writer.(datastore.TranslationTargetMetadataStore).ReadTranslationTargetMetadata(ctx, fence)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}
