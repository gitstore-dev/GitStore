// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductSuccessorWaitsForPublishedIntentRetirement(t *testing.T) {
	for _, interruption := range []string{"publish-product-intent-claims", "complete-product-intent"} {
		t.Run(interruption, func(t *testing.T) {
			first, second, raw := newCoordinatedAlphaTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "terminal-intent-" + newID()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			product := newProduct(namespace.Name, "product-"+newID())
			product.ResourceVersion, product.Generation = "1", 1
			restore := scylla.FailMutationAfterForTest(first, interruption)
			err := first.CreateProduct(ctx, product)
			restore()
			require.Error(t, err)

			var operation string
			var generation int64
			require.NoError(t, raw.Query(
				"SELECT operation_id,generation FROM product_uid_claims_by_uid WHERE uid=?",
				mustProductUUID(t, product.UID),
			).Scan(&operation, &generation))
			snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first,
				productNamespaceShardForTest(product.UID), operation)
			require.NoError(t, err)
			updated := *product
			updated.ResourceVersion, updated.Generation = "2", 2
			require.ErrorIs(t, second.UpdateProduct(ctx, &updated, "1"), datastore.ErrConflict)
			var blockedGeneration int64
			require.NoError(t, raw.Query(
				"SELECT generation FROM product_uid_claims_by_uid WHERE uid=?",
				mustProductUUID(t, product.UID),
			).Scan(&blockedGeneration))
			require.Equal(t, generation, blockedGeneration)
			_, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.NoError(t, second.UpdateProduct(ctx, &updated, "1"))

			// A delayed original finisher cannot republish its old generations.
			require.ErrorIs(t, scylla.FinishProductMutationClaimForTest(ctx, first, snapshot), datastore.ErrConflict)
			var version string
			require.NoError(t, raw.Query(
				"SELECT resource_version FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
				mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
				product.CreationTimestamp, mustProductUUID(t, product.UID),
			).Scan(&version))
			require.Equal(t, "2", version)
		})
	}
}

func TestProductCreateAuthorityCommitLostResponseRecoversAcrossInstances(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "create-interruption-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	ensureCertifiedProductCoverage(t, second)

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	restoreFailure := scylla.FailMutationAfterForTest(first, "insert-product-namespace-uid-authority")
	t.Cleanup(restoreFailure)
	err := first.CreateProduct(ctx, product)
	restoreFailure()
	require.Error(t, err)
	var canonicalName, mutationID string
	err = raw.Query(
		"SELECT name FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&canonicalName)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	require.NoError(t, raw.Query(
		"SELECT mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&mutationID))
	require.NotEmpty(t, mutationID)
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = second.GetProductByName(ctx, namespace.Name, product.Name)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = second.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)

	require.NoError(t, first.Close(), "simulate the writer process stopping after the lost acknowledgement")
	recoverer, ok := second.(productMutationIntentRecoverer)
	require.True(t, ok)
	pending, err := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, pending)
	require.NoError(t, raw.Query(
		"SELECT name FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&canonicalName))
	require.Equal(t, product.Name, canonicalName)
	got, err := second.GetProductByName(ctx, namespace.Name, product.Name)
	require.NoError(t, err)
	require.Equal(t, product.UID, got.UID)
	ensureCertifiedProductCoverage(t, second)
	page, err := second.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)
	var owner gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT uid FROM products_by_identity WHERE namespace=? AND name=?", namespace.Name, product.Name,
	).Scan(&owner))
	require.Equal(t, mustProductUUID(t, product.UID), owner)
}

func TestProductCreateRetryAfterLostAcknowledgementPreservesOwner(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "create-ack-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))
	// The caller discards the successful acknowledgement and retries on another instance.
	require.ErrorIs(t, second.CreateProduct(ctx, product), datastore.ErrAlreadyExists)
	byUID, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	byName, err := second.GetProductByName(ctx, namespace.Name, product.Name)
	require.NoError(t, err)
	require.Equal(t, product.UID, byUID.UID)
	require.Equal(t, product.UID, byName.UID)
	ensureCertifiedProductCoverage(t, first, second)
	page, err := second.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)
	var owner gocql.UUID
	require.NoError(t, raw.Query("SELECT uid FROM products_by_identity WHERE namespace=? AND name=?", namespace.Name, product.Name).Scan(&owner))
	require.Equal(t, mustProductUUID(t, product.UID), owner)
}

func TestProductUpdateLostAcknowledgementAndDuplicateRecovery(t *testing.T) {
	for _, status := range []bool{false, true} {
		name := "update"
		if status {
			name = "status"
		}
		t.Run(name, func(t *testing.T) {
			first, second := newTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "update-ack-" + newID()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			product := newProduct(namespace.Name, "product-"+newID())
			product.ResourceVersion, product.Generation = "1", 1
			require.NoError(t, first.CreateProduct(ctx, product))
			updated := *product
			updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"source":"update"}`
			observed := int64(1)
			patch := datastore.ProductStatusPatch{ResourceVersion: "1", ObservedGeneration: &observed}
			write := func(store datastore.Datastore) error {
				if status {
					_, err := store.UpdateProductStatus(ctx, namespace.Name, product.Name, patch)
					return err
				}
				return store.UpdateProduct(ctx, &updated, "1")
			}
			restore := scylla.FailMutationAfterForTest(first, "update-authoritative")
			err := write(first)
			restore()
			require.Error(t, err, "the response must be lost after the authoritative commit")
			require.Error(t, write(second), "a duplicate must not bypass the pending intent")
			recoverer := second.(productMutationIntentRecoverer)
			processed, err := recoverer.RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.Positive(t, processed)
			require.ErrorIs(t, write(second), datastore.ErrConflict)
			got, err := first.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, "2", got.ResourceVersion)
			if !status {
				require.Equal(t, updated.Body, got.Body)
			}
		})
	}
}

func TestProductDeleteLostAcknowledgementDoesNotReleaseReplacementClaim(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "delete-ack-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))
	observedCanonicalDelete := false
	restoreFailure := scylla.FailMutationAfterForTest(first, "delete-authoritative")
	restoreObserver := scylla.RunMutationAfterForTest(first, "delete-authoritative", func() {
		requireProductProjectionRetirementSentinel(t, raw, product)
		observedCanonicalDelete = true
	})
	t.Cleanup(restoreFailure)
	t.Cleanup(restoreObserver)
	err := first.DeleteProduct(ctx, product.UID)
	restoreObserver()
	restoreFailure()
	require.Error(t, err)
	require.True(t, observedCanonicalDelete)

	require.ErrorIs(t, second.DeleteProduct(ctx, product.UID), datastore.ErrProjectionNotReady)
	recoverer := second.(productMutationIntentRecoverer)
	processed, recoveryErr := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, recoveryErr)
	require.Positive(t, processed)
	require.ErrorIs(t, second.DeleteProduct(ctx, product.UID), datastore.ErrNotFound)
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	_, err = second.GetProductByName(ctx, namespace.Name, product.Name)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	ensureCertifiedProductCoverage(t, second)
	page, err := second.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Empty(t, page.Items)
	var owner gocql.UUID
	var nameFence string
	require.NoError(t, raw.Query("SELECT uid,product_name_fence FROM products_by_identity WHERE namespace=? AND name=?",
		namespace.Name, product.Name).Scan(&owner, &nameFence))
	require.Contains(t, nameFence, `"state":"RETIRED"`)
	var claimNamespace string
	var uidFence string
	require.NoError(t, raw.Query("SELECT namespace,product_uid_fence FROM products_by_uid WHERE uid=?", mustProductUUID(t, product.UID)).Scan(&claimNamespace, &uidFence))
	require.Contains(t, uidFence, `"state":"RETIRED"`)

	replacement := newProduct(namespace.Name, product.Name)
	replacement.ResourceVersion = "1"
	replacement.Generation = 1
	require.NoError(t, second.CreateProduct(ctx, replacement))
	require.ErrorIs(t, first.DeleteProduct(ctx, product.UID), datastore.ErrNotFound)
	byName, err := first.GetProductByName(ctx, namespace.Name, product.Name)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, byName.UID)
	ensureCertifiedProductCoverage(t, first, second)
	page, err = first.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, replacement.UID, page.Items[0].UID)
	require.NoError(t, raw.Query("SELECT uid FROM products_by_identity WHERE namespace=? AND name=?", namespace.Name, product.Name).Scan(&owner))
	require.Equal(t, mustProductUUID(t, replacement.UID), owner)
}

func TestProductDeleteCanonicalRetirementLostResponseRecoversAcrossInstances(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "delete-retire-recovery-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))
	restoreFailure := scylla.FailMutationAfterForTest(first, "retire-product-canonical")
	err := first.DeleteProduct(ctx, product.UID)
	restoreFailure()
	require.Error(t, err)

	requireProductProjectionRetirementSentinel(t, raw, product)
	var marker string
	err = raw.Query(
		"SELECT mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&marker)
	require.ErrorIs(t, err, gocql.ErrNotFound, "authority deletion commits before canonical retirement")
	_, err = second.GetProduct(ctx, product.UID)
	require.Error(t, err)
	require.True(t, errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrNotFound),
		"an interrupted delete must not expose the retired Product: %v", err)
	_, err = second.GetProductByName(ctx, namespace.Name, product.Name)
	require.True(t, errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrNotFound),
		"an interrupted delete must not expose the retired Product by name: %v", err)
	page, err := second.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	if err != nil {
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	} else {
		require.Empty(t, page.Items, "an interrupted delete must not expose the retired Product")
	}

	require.NoError(t, first.Close(), "simulate the writer process stopping after canonical retirement")
	recoverer, ok := second.(productMutationIntentRecoverer)
	require.True(t, ok)
	pending, err := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, pending)
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	ensureCertifiedProductCoverage(t, second)
	page, err = second.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Empty(t, page.Items)
	var owner gocql.UUID
	err = raw.Query(
		"SELECT uid FROM products_by_identity WHERE namespace=? AND name=?", namespace.Name, product.Name,
	).Scan(&owner)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	err = raw.Query(
		"SELECT mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&marker)
	require.ErrorIs(t, err, gocql.ErrNotFound, "the retired Product must be removed from UID authority")
}
