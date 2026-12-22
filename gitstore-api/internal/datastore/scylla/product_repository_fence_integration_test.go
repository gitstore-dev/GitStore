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

func TestProductRepositoryMembershipFencesStaleWriters(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	product := newProduct("shop", "product")
	product.NamespaceUID, product.RepositoryID = newID(), newID()
	operation, owner := newID(), newID()
	require.NoError(t, raw.Query(
		"INSERT INTO resources_by_repository (repository_id,shard,kind,uid,name,namespace) VALUES (?,?,'',?,'pv-membership/v1/1/live','variant-shop')",
		mustProductUUID(t, product.RepositoryID), scylla.ProductVariantRepositoryMembershipShardForTest(product.UID), mustProductUUID(t, product.UID),
	).Exec())
	write := func(store datastore.Datastore, op string, generation, epoch int64, leaseOwner string, retired bool) error {
		return scylla.WriteProductRepositoryMembershipForTest(ctx, store, product, op, generation, epoch, leaseOwner, retired)
	}
	require.NoError(t, write(first, operation, 1, 0, "", false))
	require.NoError(t, write(second, operation, 1, 1, owner, true))
	require.ErrorIs(t, write(first, operation, 1, 0, "", false), datastore.ErrConflict)
	require.ErrorIs(t, scylla.WriteLegacyProductRepositoryMembershipForTest(ctx, first, product), datastore.ErrConflict)

	var namespace string
	err := raw.Query("SELECT namespace FROM resources_by_repository WHERE repository_id=? AND shard=? AND kind='Product' AND uid=?",
		mustProductUUID(t, product.RepositoryID), scylla.ProductVariantRepositoryMembershipShardForTest(product.UID), mustProductUUID(t, product.UID)).Scan(&namespace)
	require.ErrorIs(t, err, gocql.ErrNotFound)

	replacement := newID()
	require.NoError(t, write(second, replacement, 2, 0, "", false))
	require.ErrorIs(t, write(first, operation, 1, 1, owner, true), datastore.ErrConflict)
	require.NoError(t, raw.Query("SELECT namespace FROM resources_by_repository WHERE repository_id=? AND shard=? AND kind='Product' AND uid=?",
		mustProductUUID(t, product.RepositoryID), scylla.ProductVariantRepositoryMembershipShardForTest(product.UID), mustProductUUID(t, product.UID)).Scan(&namespace))
	require.Equal(t, product.Namespace, namespace)
	var variantMarker, variantNamespace string
	require.NoError(t, raw.Query(
		"SELECT name,namespace FROM resources_by_repository WHERE repository_id=? AND shard=? AND kind='' AND uid=?",
		mustProductUUID(t, product.RepositoryID), scylla.ProductVariantRepositoryMembershipShardForTest(product.UID), mustProductUUID(t, product.UID),
	).Scan(&variantMarker, &variantNamespace))
	require.Equal(t, "pv-membership/v1/1/live", variantMarker)
	require.Equal(t, "variant-shop", variantNamespace)
}

func TestProductRepositoryMembershipMovesAndDeletes(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "product-repositories-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	oldRepo := &datastore.Repository{UID: newID(), Namespace: namespace.Name, Name: "old"}
	newRepo := &datastore.Repository{UID: newID(), Namespace: namespace.Name, Name: "new"}
	require.NoError(t, first.CreateRepositoryInActiveNamespace(ctx, oldRepo))
	require.NoError(t, first.CreateRepositoryInActiveNamespace(ctx, newRepo))
	product := newProduct(namespace.Name, "product")
	product.Generation, product.ResourceVersion, product.RepositoryID = 1, "1", oldRepo.UID
	require.NoError(t, first.CreateProduct(ctx, product))
	check := func(repo string, expected bool) {
		t.Helper()
		exists, err := first.HasCatalogResources(ctx, repo)
		require.NoError(t, err)
		require.Equal(t, expected, exists)
	}
	check(oldRepo.UID, true)
	check(newRepo.UID, false)
	product.RepositoryID, product.ResourceVersion, product.Generation = newRepo.UID, "2", 2
	require.NoError(t, first.UpdateProduct(ctx, product, "1"))
	check(oldRepo.UID, false)
	check(newRepo.UID, true)
	require.NoError(t, first.DeleteProduct(ctx, product.UID))
	check(newRepo.UID, false)
}

func TestProductRepositoryMembershipRecoversInterruptedMove(t *testing.T) {
	for _, committed := range []bool{false, true} {
		name := "before-authority"
		hook := "update-product-namespace-authority"
		if committed {
			name, hook = "after-authority", "project-product-legacy"
		}

		t.Run(name, func(t *testing.T) {
			first, second, raw := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "move-interruption-" + newID()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			oldRepo := &datastore.Repository{UID: newID(), Namespace: namespace.Name, Name: "old"}
			newRepo := &datastore.Repository{UID: newID(), Namespace: namespace.Name, Name: "new"}
			require.NoError(t, first.CreateRepositoryInActiveNamespace(ctx, oldRepo))
			require.NoError(t, first.CreateRepositoryInActiveNamespace(ctx, newRepo))
			product := newProduct(namespace.Name, "product")
			product.Generation, product.ResourceVersion, product.RepositoryID = 1, "1", oldRepo.UID
			require.NoError(t, first.CreateProduct(ctx, product))
			product.Generation, product.ResourceVersion, product.RepositoryID = 2, "2", newRepo.UID
			restore := scylla.FailMutationBeforeForTest(first, hook)
			err := first.UpdateProduct(ctx, product, "1")
			restore()
			require.Error(t, err)
			recoverer := second.(productMutationIntentRecoverer)
			processed, err := recoverer.RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.Positive(t, processed)
			oldBlocked, err := second.HasCatalogResources(ctx, oldRepo.UID)
			require.NoError(t, err)
			newBlocked, err := second.HasCatalogResources(ctx, newRepo.UID)
			require.NoError(t, err)
			require.Equal(t, !committed, oldBlocked)
			require.Equal(t, committed, newBlocked)
		})
	}
}

func TestProductCatalogReservationRecoversLostAcknowledgment(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "product-catalog-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	repository := &datastore.Repository{UID: newID(), Namespace: namespace.Name, Name: "repo"}
	require.NoError(t, first.CreateRepositoryInActiveNamespace(ctx, repository))
	product := newProduct(namespace.Name, "product")
	product.Generation, product.ResourceVersion, product.RepositoryID = 1, "1", repository.UID

	var frozenEpoch, epoch, pending int64
	var frozenOwner *string
	require.NoError(t, raw.Query("SELECT epoch,pending,owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?",
		mustProductUUID(t, namespace.UID)).Scan(&frozenEpoch, &pending, &frozenOwner))
	require.Zero(t, pending)
	restore := scylla.FailMutationBeforeForTest(first, "reserve-product-catalog")
	err := first.CreateProduct(ctx, product)
	restore()
	require.Error(t, err)
	for i := 0; i < 4; i++ {
		_, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		require.NoError(t, raw.Query("SELECT epoch FROM namespace_catalog_fences_by_uid WHERE uid=?",
			mustProductUUID(t, namespace.UID)).Scan(&epoch))
		if epoch > frozenEpoch {
			break
		}
	}
	require.Greater(t, epoch, frozenEpoch)
	var oldOwner any
	if frozenOwner != nil {
		oldOwner = *frozenOwner
	}
	applied, err := raw.Query("UPDATE namespace_catalog_fences_by_uid SET epoch=?,pending=1,owner_operation=? "+
		"WHERE uid=? IF epoch=? AND pending=0 AND owner_operation=?",
		frozenEpoch+1, "product-membership/v1/"+newID(), mustProductUUID(t, namespace.UID), frozenEpoch, oldOwner).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.False(t, applied)

	restore = scylla.FailMutationAfterForTest(first, "reserve-product-catalog")
	err = first.CreateProduct(ctx, product)
	restore()
	require.Error(t, err)

	var owner string
	require.NoError(t, raw.Query("SELECT pending,owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?",
		mustProductUUID(t, namespace.UID)).Scan(&pending, &owner))
	require.EqualValues(t, 1, pending)
	require.Contains(t, owner, "product-membership/v1/")
	discovery := second.(datastore.ProductVariantNamespaceDiscoveryStore)
	_, err = discovery.GetProductVariantNamespaceOperation(ctx, namespace.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)

	recoverReservation := func() {
		t.Helper()
		require.NoError(t, raw.Query("SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
			mustProductUUID(t, namespace.UID)).Scan(&pending))
		require.EqualValues(t, 1, pending)
		for i := 0; i < 4 && pending != 0; i++ {
			_, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.NoError(t, raw.Query("SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
				mustProductUUID(t, namespace.UID)).Scan(&pending))
		}
		require.Zero(t, pending)
	}
	recoverReservation()
	operation, err := discovery.GetProductVariantNamespaceOperation(ctx, namespace.UID)
	require.NoError(t, err)
	require.Nil(t, operation)
	require.NoError(t, second.CreateProduct(ctx, product))

	product.ResourceVersion, product.Generation = "2", 2
	restore = scylla.FailMutationAfterForTest(first, "reserve-product-catalog")
	err = first.UpdateProduct(ctx, product, "1")
	restore()
	require.Error(t, err)
	recoverReservation()
	require.NoError(t, second.UpdateProduct(ctx, product, "1"))

	restore = scylla.FailMutationAfterForTest(first, "reserve-product-catalog")
	err = first.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	recoverReservation()
	require.NoError(t, second.DeleteProduct(ctx, product.UID))
}
