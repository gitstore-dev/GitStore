// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationBirthIgnoresCanonicalProjection(t *testing.T) {
	writer, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "target-birth-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product-"+newID())
	product.Generation, product.ResourceVersion = 1, "1"
	require.NoError(t, raw.Query(
		"INSERT INTO products_by_key (namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID), product.Name,
	).Exec())

	require.NoError(t, writer.CreateProduct(ctx, product))
	fence, err := writer.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	})
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, fence.Phase)
	require.NotNil(t, fence.Evidence)
	require.Equal(t, product.UID, fence.Evidence.UID)
}

func TestProductBirthDoesNotOverwriteNonemptyLegacyFragment(t *testing.T) {
	for _, scenario := range []string{"payload", "retirement", "concurrent"} {
		t.Run(scenario, func(t *testing.T) {
			writer, _, raw := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "target-fragment-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			product := newProduct(namespace.Name, "product-"+newID())
			product.Generation, product.ResourceVersion = 1, "1"
			uid := mustProductUUID(t, product.UID)
			require.NoError(t, raw.Query("INSERT INTO products_by_key (namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)",
				product.Namespace, product.CreationTimestamp, uid, product.Name).Exec())
			column, value := "body", "accepted-data"
			if scenario == "retirement" {
				column, value = "product_retirement_operation", newID()
			}

			write := func() {
				require.NoError(t, raw.Query("UPDATE products_by_key SET "+column+"=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
					value, product.Namespace, product.CreationTimestamp, uid).Exec())
			}
			if scenario == "concurrent" {
				restore := scylla.RunMutationBeforeForTest(writer, "fill-product-legacy-fragment", write)
				defer restore()
			} else {
				write()
			}
			require.Error(t, writer.CreateProduct(ctx, product))
			var actual string
			require.NoError(t, raw.Query("SELECT "+column+" FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
				product.Namespace, product.CreationTimestamp, uid).Scan(&actual))
			require.Equal(t, value, actual)
		})
	}
}

func TestProductBirthRecoversLegacyFragmentAcknowledgmentLoss(t *testing.T) {
	writer, recovery, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "target-fragment-ack-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product-"+newID())
	product.Generation, product.ResourceVersion = 1, "1"
	require.NoError(t, raw.Query("INSERT INTO products_by_key (namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID), product.Name).Exec())
	restore := scylla.FailMutationAfterForTest(writer, "fill-product-legacy-fragment")
	err := writer.CreateProduct(ctx, product)
	restore()
	require.Error(t, err)
	processed, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	current, err := recovery.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", current.ResourceVersion)
}
