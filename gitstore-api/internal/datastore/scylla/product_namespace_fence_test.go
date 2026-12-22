// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductNamespaceCreationInitializesEveryActiveShardFence(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: newID(), Name: "product-fences-" + newID()}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))

	for shard := int8(0); shard < 64; shard++ {
		var state string
		var generation int64
		require.NoError(t, raw.Query(
			"SELECT namespace_state,fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			mustProductUUID(t, namespace.UID), shard,
		).Scan(&state, &generation))
		require.Equal(t, "ACTIVE", state, "namespace shard %d must be active before Namespace publication", shard)
		require.Positive(t, generation, "namespace shard %d must have an incarnation fence", shard)
	}
}

func TestProductNamespaceCreationResumesPartialFenceInitialization(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: newID(), Name: "product-fences-resume-" + newID()}
	namespaceUID := mustProductUUID(t, namespace.UID)

	for shard := int8(0); shard < 18; shard++ {
		applied, err := raw.Query(
			"INSERT INTO products_by_namespace_uid_shard (namespace_uid,shard,namespace_state,fence_generation,lifecycle_operation_id) "+
				"VALUES (?,?,?,1,'') IF NOT EXISTS",
		).Bind(namespaceUID, shard, "ACTIVE").MapScanCAS(map[string]any{})
		require.NoError(t, err)
		require.True(t, applied)
	}

	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	for shard := int8(0); shard < 64; shard++ {
		var state, operation string
		var generation int64
		require.NoError(t, raw.Query(
			"SELECT namespace_state,fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			namespaceUID, shard,
		).Scan(&state, &generation, &operation))
		require.Equal(t, "ACTIVE", state, "namespace shard %d must be active", shard)
		require.Positive(t, generation, "namespace shard %d must have an incarnation fence", shard)
		require.Empty(t, operation, "namespace shard %d must not inherit a mutation reservation", shard)
	}
}

func TestProductNamespaceCreationRejectsReservedShardFence(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: newID(), Name: "product-fences-reserved-" + newID()}
	namespaceUID := mustProductUUID(t, namespace.UID)
	const shard int8 = 18
	const reservation = "unowned-reservation"
	applied, err := raw.Query(
		"INSERT INTO products_by_namespace_uid_shard (namespace_uid,shard,namespace_state,fence_generation,lifecycle_operation_id) "+
			"VALUES (?,?,?,1,?) IF NOT EXISTS",
	).Bind(namespaceUID, shard, "ACTIVE", reservation).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)

	require.ErrorIs(t, first.CreateNamespace(t.Context(), namespace), datastore.ErrProjectionNotReady)
	_, err = first.GetNamespace(t.Context(), namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound, "Namespace activation must fail closed")
	var operation string
	require.NoError(t, raw.Query(
		"SELECT lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
		namespaceUID, shard,
	).Scan(&operation))
	require.Equal(t, reservation, operation, "creation must not clear an unowned shard reservation")
}

func TestProductMutationsRejectForeignNamespaceUID(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "product-identity-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.ResourceVersion = newID(), "1"
	require.ErrorIs(t, first.CreateProduct(ctx, product), datastore.ErrConflict)
	_, err := second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	product.NamespaceUID = namespace.UID
	require.NoError(t, first.CreateProduct(ctx, product))
	update := *product
	update.NamespaceUID, update.ResourceVersion, update.Body = newID(), "2", "stale"
	require.ErrorIs(t, second.UpdateProduct(ctx, &update, product.ResourceVersion), datastore.ErrConflict)
	stored, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, namespace.UID, stored.NamespaceUID)
	require.Equal(t, product.ResourceVersion, stored.ResourceVersion)
	require.Equal(t, product.Body, stored.Body)
}

func TestRetiredProductShardFenceRejectsWritersAcrossInstances(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "product-fence-race-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "fenced-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))
	parentKey := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	parentHead := &datastore.ProductVariantRelationHead{
		Key: parentKey, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1",
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, parentHead))
	parentBefore, err := scylla.ReadProductVariantRelationHeadForTest(ctx, first, parentKey)
	require.NoError(t, err)

	shard := productNamespaceShardForTest(product.UID)
	var generation int64
	require.NoError(t, raw.Query(
		"SELECT fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
		mustProductUUID(t, namespace.UID), shard,
	).Consistency(gocql.Serial).Scan(&generation))
	applied, err := raw.Query(
		"UPDATE products_by_namespace_uid_shard SET namespace_state='RETIRED',fence_generation=? "+
			"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=?",
	).Bind(generation+1, mustProductUUID(t, namespace.UID), shard, generation).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied, "the second instance must win the retirement CAS")

	updated := *product
	updated.ResourceVersion = "2"
	updated.Generation = 2
	updated.Body = `{"source":"must-not-commit"}`
	err = second.UpdateProduct(ctx, &updated, product.ResourceVersion)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	var canonicalVersion string
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&canonicalVersion))
	require.Equal(t, "1", canonicalVersion, "a rejected writer must not mutate the legacy canonical row")

	_, err = first.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"point reads must fail closed when the Product Namespace shard is retired")
	statusGeneration := int64(2)
	_, err = second.UpdateProductStatus(ctx, namespace.Name, product.Name, datastore.ProductStatusPatch{
		ResourceVersion:    "1",
		ObservedGeneration: &statusGeneration,
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&canonicalVersion))
	require.Equal(t, "1", canonicalVersion)
	currentHead, err := scylla.ReadProductVariantRelationHeadForTest(ctx, first, parentKey)
	require.NoError(t, err)
	require.Equal(t, parentBefore, currentHead, "retired shard must reject parent relation mutation")
}

func TestNamespaceRecreationRetiresOldProductFences(t *testing.T) {
	store, _, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	old := &datastore.Namespace{UID: newID(), Name: "same-product-namespace"}
	require.NoError(t, store.CreateNamespace(ctx, old))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, old.UID))
	product := newProduct(old.Name, "retired-"+newID())
	product.ResourceVersion = "1"
	require.NoError(t, store.CreateProduct(ctx, product))
	require.NoError(t, store.DeleteProduct(ctx, product.UID))
	require.NoError(t, store.DeleteNamespace(ctx, old.UID))

	for shard := int8(0); shard < 64; shard++ {
		var state string
		var generation int64
		require.NoError(t, raw.Query(
			"SELECT namespace_state,fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			mustProductUUID(t, old.UID), shard,
		).Scan(&state, &generation))
		require.Equal(t, "RETIRED", state, "retired Namespace shard %d must not accept delayed writers", shard)
		require.GreaterOrEqual(t, generation, int64(2))
	}
	newNamespace := &datastore.Namespace{UID: newID(), Name: old.Name}
	require.NotEqual(t, old.UID, newNamespace.UID)
	require.NoError(t, store.CreateNamespace(ctx, newNamespace))
	_, err := store.GetProduct(ctx, product.UID)
	require.True(t, errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrProjectionNotReady))
	ensureCertifiedProductCoverage(t, store)
	page, err := store.ListProducts(ctx, newNamespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: newNamespace.UID,
	})
	require.NoError(t, err)
	require.Empty(t, page.Items)
}

func TestProductNamespaceRetirementResumesPartiallyTerminatingFences(t *testing.T) {
	for _, boundary := range []struct {
		name    string
		staged  int8
		retired int8
	}{
		{name: "partial-barrier", staged: 18},
		{name: "complete-barrier", staged: 64},
		{name: "partial-retirement", staged: 64, retired: 18},
	} {
		t.Run(boundary.name, func(t *testing.T) {
			store, retry, raw := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := newRetirementRaceNamespace(t, store)
			namespaceUID := mustProductUUID(t, namespace.UID)
			for shard := int8(0); shard < boundary.staged; shard++ {
				var generation int64
				require.NoError(t, raw.Query(
					"SELECT fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
					namespaceUID, shard,
				).Consistency(gocql.Serial).Scan(&generation))
				state := "TERMINATING"
				if shard < boundary.retired {
					state = "RETIRED"
				}
				applied, err := raw.Query(
					"UPDATE products_by_namespace_uid_shard SET namespace_state=?,fence_generation=?,lifecycle_operation_id=? "+
						"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
					state, generation+1, namespace.UID, namespaceUID, shard, generation,
				).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
				require.NoError(t, err)
				require.True(t, applied)
			}

			current, err := retry.GetNamespace(ctx, namespace.UID)
			require.NoError(t, err)
			require.Nil(t, current.DeletionTimestamp,
				"persisted shard retirement alone does not mark Namespace authority terminating")
			_, err = retry.ListProducts(ctx, namespace.Name, datastore.PageParams{
				First: 10, NamespaceUID: namespace.UID,
			})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
				"an interrupted retirement must never return a success-shaped partial list")
			if boundary.staged == 64 {
				require.ErrorIs(t, retry.CreateProduct(ctx, newRetirementRaceProduct(namespace.Name)), datastore.ErrProjectionNotReady,
					"the complete barrier must reject new Product authority")
			}

			retryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			require.NoError(t, retry.DeleteNamespace(retryCtx, namespace.UID),
				"an explicit retry on another instance must resume durable shard progress")
			var retirementToken string
			for shard := int8(0); shard < 64; shard++ {
				var state, operation string
				require.NoError(t, raw.Query(
					"SELECT namespace_state,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
					namespaceUID, shard,
				).Consistency(gocql.Serial).Scan(&state, &operation))
				require.Equal(t, "RETIRED", state, "namespace shard %d must be retired", shard)
				require.NotEmpty(t, operation, "namespace shard %d must retain the retirement operation token", shard)
				if shard == 0 {
					retirementToken = operation
				}
				require.Equal(t, retirementToken, operation, "namespace shards must retain one uniquely owned retirement token")
			}
		})
	}
}

func TestProductNamespaceRetirementRestoresPartialBarrierWhenNamespaceIsNotEmpty(t *testing.T) {
	store, _, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := newRetirementRaceNamespace(t, store)
	product := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, store.CreateProduct(ctx, product))
	namespaceUID := mustProductUUID(t, namespace.UID)
	shard := (productNamespaceShardForTest(product.UID) + 1) % 64

	var generation int64
	require.NoError(t, raw.Query(
		"SELECT fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
		namespaceUID, shard,
	).Scan(&generation))
	applied, err := raw.Query(
		"UPDATE products_by_namespace_uid_shard SET namespace_state='TERMINATING',fence_generation=?,lifecycle_operation_id=? "+
			"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
		generation+1, namespace.UID, namespaceUID, shard, generation,
	).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)

	require.ErrorIs(t, store.DeleteNamespace(ctx, namespace.UID), datastore.ErrNamespaceNotEmpty)
	for shard := int8(0); shard < 64; shard++ {
		var state, operation string
		require.NoError(t, raw.Query(
			"SELECT namespace_state,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			namespaceUID, shard,
		).Scan(&state, &operation))
		require.Equal(t, "ACTIVE", state, "namespace shard %d must be restored after rejected retirement", shard)
		require.Empty(t, operation, "namespace shard %d must not retain an aborted retirement token", shard)
	}
	ensureCertifiedProductCoverage(t, store)
	page, err := store.ListProducts(ctx, namespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: namespace.UID,
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)
}

func TestProductNamespaceRetirementOverlapsFencedWriters(t *testing.T) {
	for _, kind := range []string{"create", "translation-target", "status"} {
		t.Run(kind, func(t *testing.T) {
			writer, retiree, raw := newCoordinatedAlphaTestStores(t)
			ctx := t.Context()
			namespace := newRetirementRaceNamespace(t, writer)
			product := newRetirementRaceProduct(namespace.Name)
			if kind != "create" {
				require.NoError(t, writer.CreateProduct(ctx, product))
			}
			parentKey := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
			if kind == "status" {
				head := &datastore.ProductVariantRelationHead{
					Key: parentKey, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1",
				}
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, writer, nil, head))
			}

			paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			var once sync.Once
			release := func() { once.Do(func() { close(resume) }) }
			action := "insert-product-namespace-uid-authority"
			if kind == "translation-target" {
				action = "commit-target-source"
			} else if kind == "status" {
				action = "commit-parent-status-authority"
			}
			restore := scylla.RunMutationBeforeForTest(writer, action, func() {
				close(paused)
				<-resume
			})
			go func() {
				defer close(done)
				switch kind {
				case "create":
					result <- writer.CreateProduct(ctx, product)
				case "translation-target":
					updated := *product
					updated.Generation, updated.ResourceVersion, updated.Body = 2, "2", `{"source":"fenced"}`
					result <- writer.UpdateProduct(ctx, &updated, product.ResourceVersion)
				case "status":
					revision := "fenced-status"
					_, err := writer.UpdateProductStatus(ctx, namespace.Name, product.Name, datastore.ProductStatusPatch{
						ResourceVersion: product.ResourceVersion, LastAppliedRevision: &revision,
					})
					result <- err
				}
			}()
			defer func() { release(); <-done; restore() }()
			select {
			case <-paused:
			case err := <-result:
				t.Fatalf("writer did not reach %s: %v", action, err)
			case <-time.After(30 * time.Second):
				t.Fatalf("writer did not reach %s", action)
			}

			namespaceUID := mustProductUUID(t, namespace.UID)
			shard := productNamespaceShardForTest(product.UID)
			var state, operation string
			var generation int64
			readFence := func() {
				t.Helper()
				require.NoError(t, raw.Query(
					"SELECT namespace_state,fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
					namespaceUID, shard,
				).Consistency(gocql.Serial).Scan(&state, &generation, &operation))
			}
			readFence()
			require.Equal(t, "ACTIVE", state)
			require.NotEmpty(t, operation, "the paused writer must own the shard fence")
			savedGeneration, savedOperation := generation, operation
			if kind == "status" {
				head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, retiree, parentKey)
				require.NoError(t, err)
				require.Equal(t, "PARENT_STATUS", string(head.Phase))
				require.Equal(t, operation, head.OperationID)
			}

			applied, err := raw.Query(
				"UPDATE products_by_namespace_uid_shard SET namespace_state='RETIRED',fence_generation=?,lifecycle_operation_id=? "+
					"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
				generation+1, namespace.UID, namespaceUID, shard, generation,
			).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			require.NoError(t, err)
			require.False(t, applied, "retirement CAS must not invalidate the paused writer's reservation")

			retireCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			retireErr := retiree.DeleteNamespace(retireCtx, namespace.UID)
			cancel()
			require.True(t, errors.Is(retireErr, datastore.ErrConflict) || errors.Is(retireErr, datastore.ErrNamespaceNotEmpty),
				"retirement must reject an in-flight writer, got %v", retireErr)
			readFence()
			require.Equal(t, "ACTIVE", state)
			require.Equal(t, savedGeneration, generation)
			require.Equal(t, savedOperation, operation)

			release()
			require.NoError(t, <-result)
			visible, err := retiree.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, namespace.UID, visible.NamespaceUID)
			recoverAutomaticNamespaceSweep(t, retiree)
			ensureCertifiedProductCoverage(t, retiree)
			page, err := retiree.ListProducts(ctx, namespace.Name, datastore.PageParams{
				First: 10, NamespaceUID: namespace.UID,
			})
			require.NoError(t, err, "rejected retirement must not strand the active Namespace's Product listing")
			require.Len(t, page.Items, 1)
			require.Equal(t, product.UID, page.Items[0].UID)
			switch kind {
			case "translation-target":
				require.Equal(t, `{"source":"fenced"}`, visible.Body)
				fence, err := retiree.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
					NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
				})
				require.NoError(t, err)
				require.Equal(t, datastore.TranslationTargetStable, fence.Phase)
				require.NotNil(t, fence.Evidence)
				require.Equal(t, product.UID, fence.Evidence.UID)
			case "status":
				head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, retiree, parentKey)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
				require.Equal(t, visible.ResourceVersion, head.ResourceVersion)
				var status struct {
					LastAppliedRevision string `json:"lastAppliedRevision"`
				}
				require.NoError(t, json.Unmarshal(visible.Status, &status))
				require.Equal(t, "fenced-status", status.LastAppliedRevision)
			}
		})
	}
}
