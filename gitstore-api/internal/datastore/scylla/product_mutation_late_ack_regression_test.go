// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductCreateMissingNamespaceUIDAuthorityFailsClosedUntilRecovery(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "create-authority-gap-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	namespaceUID := mustProductUUID(t, namespace.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)
	ensureCertifiedProductCoverage(t, second)

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	uid := mustProductUUID(t, product.UID)
	shard := productNamespaceShardForTest(product.UID)

	restore := scylla.FailMutationBeforeForTest(first, "insert-product-namespace-uid-authority")
	err := first.CreateProduct(ctx, product)
	restore()
	require.Error(t, err)

	var canonicalName string
	canonicalErr := raw.Query(
		"SELECT name FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, uid,
	).Consistency(gocql.Serial).Scan(&canonicalName)
	require.ErrorIs(t, canonicalErr, gocql.ErrNotFound)
	var authorityUID gocql.UUID
	err = raw.Query(
		"SELECT uid FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, shard, product.CreationTimestamp, uid,
	).Scan(&authorityUID)
	require.ErrorIs(t, err, gocql.ErrNotFound)

	var lifecycleOperationID string
	require.NoError(t, raw.Query(
		"SELECT lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
	).Bind(namespaceUID, shard).Scan(&lifecycleOperationID))
	require.NotEmpty(t, lifecycleOperationID, "an unresolved create must fence the entire listing shard")
	_, err = second.ListProducts(ctx, namespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: namespace.UID,
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"a missing UID authority row must not appear as a successful empty listing")

	require.NoError(t, first.Close(), "simulate the writer process stopping before authority commit")
	_, err = second.ListProducts(ctx, namespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: namespace.UID,
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"the replacement instance must remain fail-closed until it replays the intent")
	recoverer, ok := second.(productMutationIntentRecoverer)
	require.True(t, ok, "Scylla must expose bounded durable Product intent recovery")
	pending, err := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, pending)

	ensureCertifiedProductCoverage(t, second)
	page, err := second.ListProducts(ctx, namespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: namespace.UID,
	})
	require.NoError(t, err)
	require.Empty(t, page.Items, "an uncommitted create must be rolled back")
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, raw.Query(
		"SELECT lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
	).Bind(namespaceUID, shard).Scan(&lifecycleOperationID))
	require.Empty(t, lifecycleOperationID)
}

func TestProductDeleteRecoveryCompletesOnlyAfterTargetRetirement(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "delete-target-pending-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	namespaceUID := mustProductUUID(t, namespace.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))

	restore := scylla.FailMutationBeforeForTest(first, "publish-target-retirement")
	err := first.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)

	uid := mustProductUUID(t, product.UID)
	var sourceRetired bool
	require.NoError(t, raw.Query(
		"SELECT translation_retired FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, uid,
	).Scan(&sourceRetired))
	require.True(t, sourceRetired, "the interruption must follow the canonical retirement commit")

	var targetRetired bool
	require.NoError(t, raw.Query(
		"SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid,
	).Scan(&targetRetired))
	require.False(t, targetRetired, "the target tombstone must remain pending at the injected boundary")

	var mutationID string
	err = raw.Query(
		"SELECT mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, productNamespaceShardForTest(product.UID), product.CreationTimestamp, uid,
	).Scan(&mutationID)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	require.NoError(t, raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''",
		productNamespaceShardForTest(product.UID),
	).Scan(&mutationID))
	require.NotEmpty(t, mutationID)

	require.NoError(t, first.Close(), "simulate a process replacement after translation_retired commits")
	recoverer, ok := second.(productMutationIntentRecoverer)
	require.True(t, ok, "Scylla must expose bounded durable Product intent recovery")
	processed, recoveryErr := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed)
	require.NoError(t, recoveryErr, "recovery must settle the target tombstone and head before completing deletion")
	require.NoError(t, raw.Query(
		"SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid,
	).Scan(&targetRetired))
	require.True(t, targetRetired)
	targetFences := second.(datastore.TranslationTargetWriteFenceStore)
	target, err := targetFences.GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	})
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, target.Phase)
	require.Nil(t, target.Evidence, "the retired Product must not remain the target-head evidence")
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	var remainingIntent string
	err = raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''",
		productNamespaceShardForTest(product.UID),
	).Scan(&remainingIntent)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	require.NotEmpty(t, mutationID)
}
