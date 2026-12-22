//go:build scylla

// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestCategoryProductSameVersionReactivation(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	product := newProduct("same-version-reactivation-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(ctx, product))
	product, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	a, b := newID(), newID()
	index := first.(datastore.CategoryProductIndex)
	require.NoError(t, index.ReplaceCategoryProductMembership(ctx, product, []string{a}))
	delayedPublish, err := scylla.CaptureCategoryProductMutationForTest(first, product, a, "ACTIVE")
	require.NoError(t, err)
	uid, namespaceUID := mustProductUUID(t, product.UID), mustProductUUID(t, product.NamespaceUID)
	headKey := " WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''"
	var firstRevision, interruptedRevision, replayRevision int64
	require.NoError(t, raw.Query("SELECT operation_revision FROM category_product_targets_by_product"+headKey,
		namespaceUID, uid).Scan(&firstRevision))
	require.NoError(t, index.ReplaceCategoryProductMembership(ctx, product, []string{b}))
	delayedRemove, err := scylla.CaptureCategoryProductMutationForTest(first, product, a, "ABSENT")
	require.NoError(t, err)

	// No Product update occurred: both accepted membership changes use the
	// same Product resource version and lifetime.
	restore := scylla.FailMutationAfterForTest(second, "publish-category-product-head")
	require.Error(t, second.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(ctx, product, []string{a}))
	restore()
	require.NoError(t, raw.Query("SELECT operation_revision FROM category_product_targets_by_product"+headKey,
		namespaceUID, uid).Scan(&interruptedRevision))
	require.Equal(t, firstRevision+2, interruptedRevision)
	require.ErrorIs(t, delayedRemove(ctx), datastore.ErrConflict)
	require.ErrorIs(t, delayedPublish(ctx), datastore.ErrConflict)
	require.NoError(t, second.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(ctx, product, []string{a}))
	require.NoError(t, second.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(ctx, product, []string{a}))
	require.NoError(t, raw.Query("SELECT operation_revision FROM category_product_targets_by_product"+headKey,
		namespaceUID, uid).Scan(&replayRevision))
	require.Equal(t, interruptedRevision, replayRevision)
	var shard int8
	var token, state string
	require.NoError(t, raw.Query("SELECT shard,scope_token,state FROM category_product_fences_by_category "+
		"WHERE namespace=? AND category_uid=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? ALLOW FILTERING",
		product.Namespace, a, product.CreationTimestamp, uid).Scan(&shard, &token, &state))
	require.Equal(t, "ACTIVE", state)
	var guardRevision, liveRevision int64
	guardKey := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=?"
	require.NoError(t, raw.Query("SELECT operation_revision FROM category_product_fences_by_category"+guardKey,
		product.Namespace, a, shard, product.CreationTimestamp, uid, token).Scan(&guardRevision))
	key := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='LIVE' AND creation_timestamp=? AND product_uid=? AND scope_token=?"
	require.NoError(t, raw.Query("SELECT state,operation_revision FROM category_product_fences_by_category"+key,
		product.Namespace, a, shard, product.CreationTimestamp, uid, token).Scan(&state, &liveRevision))
	require.Equal(t, "ACTIVE", state)
	require.Equal(t, replayRevision, guardRevision)
	require.Equal(t, replayRevision, liveRevision)
	require.ErrorIs(t, delayedRemove(ctx), datastore.ErrConflict)
	require.ErrorIs(t, delayedPublish(ctx), datastore.ErrConflict)
	require.ErrorIs(t, raw.Query("SELECT state FROM category_product_fences_by_category"+key,
		product.Namespace, b, shard, product.CreationTimestamp, uid, token).Scan(&state), gocql.ErrNotFound)
}

func TestCategoryProductHeadRetryCompletesPendingRemoval(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	product := newProduct("head-removal-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(ctx, product))
	product, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	a, b := newID(), newID()
	index := first.(datastore.CategoryProductIndex)
	require.NoError(t, index.ReplaceCategoryProductMembership(ctx, product, []string{a}))
	uid, namespaceUID := mustProductUUID(t, product.UID), mustProductUUID(t, product.NamespaceUID)
	var shard int8
	var token string
	require.NoError(t, raw.Query("SELECT shard,scope_token FROM category_product_fences_by_category "+
		"WHERE namespace=? AND category_uid=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? ALLOW FILTERING",
		product.Namespace, a, product.CreationTimestamp, uid).Scan(&shard, &token))
	restore := scylla.FailMutationBeforeForTest(first, "cleanup-category-product-pending")
	require.Error(t, index.ReplaceCategoryProductMembership(ctx, product, []string{b}))
	restore()
	var categories []string
	var pending string
	require.NoError(t, raw.Query("SELECT categories,cursor_category FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''", namespaceUID, uid).Scan(&categories, &pending))
	require.Equal(t, []string{b}, categories)
	require.Contains(t, pending, a)
	var state string
	liveKey := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='LIVE' AND creation_timestamp=? AND product_uid=? AND scope_token=?"
	args := []any{product.Namespace, a, shard, product.CreationTimestamp, uid, token}
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category"+liveKey, args...).Scan(&state))
	bArgs := []any{product.Namespace, b, shard, product.CreationTimestamp, uid, token}
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category"+liveKey, bArgs...).Scan(&state))
	require.Equal(t, "ACTIVE", state)

	restore = scylla.FailMutationAfterForTest(second, "remove-pending-category-product-forward")
	require.Error(t, second.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(ctx, product, []string{b}))
	restore()
	require.ErrorIs(t, raw.Query("SELECT state FROM category_product_fences_by_category"+liveKey, args...).Scan(&state), gocql.ErrNotFound)
	require.NoError(t, raw.Query("SELECT cursor_category FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''", namespaceUID, uid).Scan(&pending))
	require.Contains(t, pending, a, "a lost cleanup acknowledgment must retain the work item")
	require.NoError(t, second.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(ctx, product, []string{b}))
	require.NoError(t, second.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(ctx, product, []string{b}), "lost-acknowledgment retry")
	require.ErrorIs(t, raw.Query("SELECT state FROM category_product_fences_by_category"+liveKey, args...).Scan(&state), gocql.ErrNotFound)
	guardKey := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=?"
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category"+guardKey, args...).Scan(&state))
	require.Equal(t, "ABSENT", state)
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category"+liveKey, bArgs...).Scan(&state))
	require.Equal(t, "ACTIVE", state)
	require.NoError(t, raw.Query("SELECT categories,cursor_category FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''", namespaceUID, uid).Scan(&categories, &pending))
	require.Equal(t, []string{b}, categories)
	require.Empty(t, pending)
}

func TestCategoryProductRecoveryCompletesPendingRemoval(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	product := newProduct("head-recovery-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(ctx, product))
	product, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	a, b := newID(), newID()
	index := first.(datastore.CategoryProductIndex)
	require.NoError(t, index.ReplaceCategoryProductMembership(ctx, product, []string{a}))
	uid, namespaceUID := mustProductUUID(t, product.UID), mustProductUUID(t, product.NamespaceUID)
	var shard int8
	var token string
	require.NoError(t, raw.Query("SELECT shard,scope_token FROM category_product_fences_by_category "+
		"WHERE namespace=? AND category_uid=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? ALLOW FILTERING",
		product.Namespace, a, product.CreationTimestamp, uid).Scan(&shard, &token))
	restore := scylla.FailMutationAfterForTest(first, "publish-category-product-head")
	require.Error(t, index.ReplaceCategoryProductMembership(ctx, product, []string{b}))
	restore()

	// The Product has no resolved category; the authority sweep must finish the
	// interrupted removal and then converge the head to that empty source.
	maintenance := first.(datastore.CategoryProductProjectionMaintenanceCapable).CategoryProductProjectionMaintenanceStore()
	runCategoryProductRecoveryUntilSweepDone(t, maintenance)
	var state, pending string
	var categories []string
	require.NoError(t, raw.Query("SELECT categories,cursor_category FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''", namespaceUID, uid).Scan(&categories, &pending))
	require.Empty(t, categories)
	require.Empty(t, pending)
	key := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=? AND creation_timestamp=? AND product_uid=? AND scope_token=?"
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category"+key,
		product.Namespace, a, shard, "GUARD", product.CreationTimestamp, uid, token).Scan(&state))
	require.Equal(t, "ABSENT", state)
	require.ErrorIs(t, raw.Query("SELECT state FROM category_product_fences_by_category"+key,
		product.Namespace, a, shard, "LIVE", product.CreationTimestamp, uid, token).Scan(&state), gocql.ErrNotFound)
	require.NoError(t, raw.Query("SELECT state FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid=? AND lifetime=?", namespaceUID, uid, b, token).Scan(&state))
	require.Equal(t, "REGISTERED", state, "retirement must discover the target staged before its first publication")
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category"+key,
		product.Namespace, b, shard, "GUARD", product.CreationTimestamp, uid, token).Scan(&state))
	require.Equal(t, "ABSENT", state)
}

func TestCategoryProductLegacyPublicationCannotModifyCurrentGuards(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	product := newProduct("legacy-target-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(t.Context(), product))
	product, err := first.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	categoryUID := newID()
	require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(
		t.Context(), product, []string{categoryUID}))
	uid := mustProductUUID(t, product.UID)
	var shard int8
	var lifetime string
	require.NoError(t, raw.Query("SELECT shard,scope_token FROM category_product_fences_by_category "+
		"WHERE namespace=? AND category_uid=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? ALLOW FILTERING",
		product.Namespace, categoryUID, product.CreationTimestamp, uid).Scan(&shard, &lifetime))
	require.NoError(t, second.DeleteProductWithResourceVersion(t.Context(), product.UID, product.ResourceVersion))

	// Even replaying legacy SQL in the new store addresses only the obsolete table.
	applied, err := raw.Query("INSERT INTO category_products_by_category "+
		"(namespace,category_uid,shard,creation_timestamp,product_uid,resource_version) VALUES (?,?,?,?,?,?) IF NOT EXISTS",
		product.Namespace, categoryUID, shard, product.CreationTimestamp, uid, product.ResourceVersion).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)
	var state string
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category "+
		"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=?",
		product.Namespace, categoryUID, shard, product.CreationTimestamp, uid, lifetime).Scan(&state))
	require.Equal(t, "RETIRED", state)
	require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(t.Context(), product, nil))
	_, err = first.GetProduct(t.Context(), product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestCategoryProductRetirementResumesFiniteDiscoveryAcrossReplicas(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	product := newProduct("bounded-targets-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(t.Context(), product))
	product, err := first.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	index := first.(datastore.CategoryProductIndex)
	for range 129 {
		require.NoError(t, index.ReplaceCategoryProductMembership(t.Context(), product, []string{newID()}))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	restore := scylla.InterruptCategoryProductRetirementPageForTest(second, cancel)
	t.Cleanup(restore)
	require.ErrorIs(t, second.DeleteProductWithResourceVersion(ctx, product.UID, product.ResourceVersion),
		context.Canceled, "interrupt after a durable bounded page, before completion can release claims")
	restore()
	uid, namespaceUID := mustProductUUID(t, product.UID), mustProductUUID(t, product.NamespaceUID)
	var state, cursor string
	require.NoError(t, raw.Query("SELECT state,cursor_category FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''", namespaceUID, uid).Scan(&state, &cursor))
	require.Equal(t, "CLOSING", state)
	require.NotEmpty(t, cursor)
	require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&state))
	require.Equal(t, "CLAIMED", state, "claims must remain unreleased while discovery is incomplete")
	var operation string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&operation))
	var shard int8
	require.NoError(t, raw.Query("SELECT queue_shard FROM product_mutation_intents_by_shard "+
		"WHERE operation_id=? LIMIT 1 ALLOW FILTERING", operation).Scan(&shard))
	var leaseEpoch int64
	require.NoError(t, raw.Query("SELECT lease_epoch FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=?", shard, operation).Scan(&leaseEpoch))
	require.Zero(t, leaseEpoch, "the interrupted original writer has not acquired a recovery lease")
	_, err = first.GetProduct(t.Context(), product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = first.ListProducts(t.Context(), product.Namespace, datastore.PageParams{First: 10})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	recovery := first.(interface {
		RecoverProductMutationIntents(context.Context, int) (int, error)
	})
	require.Eventually(t, func() bool {
		_, err := recovery.RecoverProductMutationIntents(t.Context(), 256)
		if err != nil && !errors.Is(err, datastore.ErrProjectionNotReady) && !errors.Is(err, datastore.ErrConflict) {
			t.Logf("recovery: %v", err)
			return false
		}
		return raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&state) == nil && state == "RELEASED"
	}, 40*time.Second, 200*time.Millisecond)
	require.NoError(t, raw.Query("SELECT state FROM category_product_targets_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''", namespaceUID, uid).Scan(&state))
	require.Equal(t, "CLOSED", state)
	var retired int
	require.NoError(t, raw.Query("SELECT count(*) FROM category_product_material_by_product "+
		"WHERE namespace_uid=? AND product_uid=? AND state='RETIRED' ALLOW FILTERING", namespaceUID, uid).Scan(&retired))
	require.Equal(t, 129, retired, "recovery must retire the complete durable registry, not just its first page")
	var guards, live int
	require.NoError(t, raw.Query("SELECT count(*) FROM category_product_fences_by_category "+
		"WHERE namespace=? AND row_kind='GUARD' AND product_uid=? AND state='RETIRED' ALLOW FILTERING",
		product.Namespace, uid).Scan(&guards))
	require.NoError(t, raw.Query("SELECT count(*) FROM category_product_fences_by_category "+
		"WHERE namespace=? AND row_kind='LIVE' AND product_uid=? ALLOW FILTERING",
		product.Namespace, uid).Scan(&live))
	require.Equal(t, 129, guards, "recovery must preserve each permanent retired GUARD")
	require.Zero(t, live, "retirement must remove direct LIVE material")
	require.NoError(t, index.ReplaceCategoryProductMembership(t.Context(), product, nil))
}

func TestCategoryProductRetirementResumesDurablePageAfterRestart(t *testing.T) {
	first, raw, reopen := restartableCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	ensureCertifiedProductCoverage(t, first)
	product := newProduct("restart-targets-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(ctx, product))
	product, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	index := first.(datastore.CategoryProductIndex)
	categories := make([]string, 0, 129)
	for range 129 {
		category := newID()
		categories = append(categories, category)
		require.NoError(t, index.ReplaceCategoryProductMembership(ctx, product, []string{category}))
	}

	deleteCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	restore := scylla.InterruptCategoryProductRetirementPageForTest(first, cancel)
	t.Cleanup(restore)
	require.ErrorIs(t, first.DeleteProductWithResourceVersion(deleteCtx, product.UID, product.ResourceVersion), context.Canceled)
	restore()

	uid, namespaceUID := mustProductUUID(t, product.UID), mustProductUUID(t, product.NamespaceUID)
	headKey := " WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''"
	var state, cursor, lifetime string
	require.NoError(t, raw.Query("SELECT state,cursor_category,scope_token FROM category_product_targets_by_product"+headKey,
		namespaceUID, uid).Scan(&state, &cursor, &lifetime))
	require.Equal(t, "CLOSING", state)
	require.NotEmpty(t, cursor)
	require.NotEmpty(t, lifetime)
	assertClaimsHeld := func() {
		t.Helper()
		require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&state))
		require.Equal(t, "CLAIMED", state)
		require.NoError(t, raw.Query("SELECT state FROM product_name_claims_by_key WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
			namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Scan(&state))
		require.NotEqual(t, "RELEASED", state)
	}
	assertClaimsHeld()
	var retired int
	countRetired := func() int {
		t.Helper()
		var count int
		require.NoError(t, raw.Query("SELECT count(*) FROM category_product_fences_by_category "+
			"WHERE namespace=? AND row_kind='GUARD' AND product_uid=? AND scope_token=? AND state='RETIRED' ALLOW FILTERING",
			product.Namespace, uid, lifetime).Scan(&count))
		return count
	}
	retired = countRetired()
	require.Equal(t, 128, retired, "only the first page must be durable at interruption")

	require.NoError(t, first.Close())
	restarted := reopen()
	var resumedCursor, resumedLifetime string
	require.NoError(t, raw.Query("SELECT state,cursor_category,scope_token FROM category_product_targets_by_product"+headKey,
		namespaceUID, uid).Scan(&state, &resumedCursor, &resumedLifetime))
	require.Equal(t, "CLOSING", state)
	require.Equal(t, cursor, resumedCursor)
	require.Equal(t, lifetime, resumedLifetime)
	require.Equal(t, 128, countRetired())
	assertClaimsHeld()

	recovery := restarted.(interface {
		RecoverProductMutationIntents(context.Context, int) (int, error)
	})
	require.Eventually(t, func() bool {
		_, err := recovery.RecoverProductMutationIntents(ctx, 256)
		if err != nil && !errors.Is(err, datastore.ErrProjectionNotReady) && !errors.Is(err, datastore.ErrConflict) {
			t.Logf("recovery: %v", err)
			return false
		}
		return raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&state) == nil && state == "RELEASED"
	}, 40*time.Second, 200*time.Millisecond)
	require.Equal(t, 129, countRetired(), "claim release requires retirement of every registered guard")
	require.NoError(t, raw.Query("SELECT state FROM category_product_targets_by_product"+headKey,
		namespaceUID, uid).Scan(&state))
	require.Equal(t, "CLOSED", state)
	require.NoError(t, raw.Query("SELECT state FROM product_name_claims_by_key WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Scan(&state))
	require.Equal(t, "RELEASED", state)
	var live int
	require.NoError(t, raw.Query("SELECT count(*) FROM category_product_fences_by_category "+
		"WHERE namespace=? AND row_kind='LIVE' AND product_uid=? ALLOW FILTERING",
		product.Namespace, uid).Scan(&live))
	require.Zero(t, live)
	categoryPage, err := restarted.(datastore.CategoryProductIndex).ListCategoryProducts(
		ctx, product.Namespace, categories[0], datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Empty(t, categoryPage.Items, "permanent retired guards must not appear in the LIVE listing")
	_, err = restarted.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestCategoryProductRetiredLifetimeCannotReopenAnotherRetiredLifetime(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	product := newProduct("lifetime-target-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(t.Context(), product))
	product, err := first.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	categoryUID := newID()
	require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(t.Context(), product, []string{categoryUID}))
	uid := mustProductUUID(t, product.UID)
	var shard int8
	var oldLifetime string
	require.NoError(t, raw.Query("SELECT shard,scope_token FROM category_product_fences_by_category "+
		"WHERE namespace=? AND category_uid=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? ALLOW FILTERING",
		product.Namespace, categoryUID, product.CreationTimestamp, uid).Scan(&shard, &oldLifetime))
	require.NoError(t, second.DeleteProductWithResourceVersion(t.Context(), product.UID, product.ResourceVersion))
	newLifetime := newID()
	require.NoError(t, raw.Query("INSERT INTO category_product_fences_by_category "+
		"(namespace,category_uid,shard,creation_timestamp,product_uid,scope_token,namespace_uid,state,resource_version,row_kind) "+
		"VALUES (?,?,?,?,?,?,?,'RETIRED',?,'GUARD')",
		product.Namespace, categoryUID, shard, product.CreationTimestamp, uid, newLifetime,
		mustProductUUID(t, product.NamespaceUID), product.ResourceVersion).Exec())
	applied, err := raw.Query("UPDATE category_product_fences_by_category SET state='ACTIVE',resource_version=? "+
		"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=? "+
		"IF state='ACTIVE' AND resource_version=?",
		product.ResourceVersion, product.Namespace, categoryUID, shard, product.CreationTimestamp, uid, oldLifetime, product.ResourceVersion).
		MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.False(t, applied)
	for _, lifetime := range []string{oldLifetime, newLifetime} {
		var state string
		require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category "+
			"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=?",
			product.Namespace, categoryUID, shard, product.CreationTimestamp, uid, lifetime).Scan(&state))
		require.Equal(t, "RETIRED", state)
	}
}
func TestCategoryProductGuardedLiveBatchCannotPublishRetiredIncarnation(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	product := newProduct("atomic-live-"+newID(), "product")
	createProductTestNamespace(t, first, product.Namespace)
	require.NoError(t, first.CreateProduct(t.Context(), product))
	product, err := first.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	category := newID()
	require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(t.Context(), product, []string{category}))
	uid := mustProductUUID(t, product.UID)
	var shard int8
	var token, revision, version string
	var epoch *string
	require.NoError(t, raw.Query("SELECT shard,scope_token,revision,resource_version,recovery_epoch "+
		"FROM category_product_fences_by_category WHERE namespace=? AND category_uid=? AND row_kind='GUARD' "+
		"AND creation_timestamp=? AND product_uid=? ALLOW FILTERING",
		product.Namespace, category, product.CreationTimestamp, uid).Scan(&shard, &token, &revision, &version, &epoch))
	key := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' " +
		"AND creation_timestamp=? AND product_uid=? AND scope_token=?"
	keys := []any{product.Namespace, category, shard, product.CreationTimestamp, uid, token}
	namespaceUID := mustProductUUID(t, product.NamespaceUID)
	publish := func(expectedRevision, expectedVersion string) bool {
		t.Helper()
		batch := raw.Batch(gocql.LoggedBatch).WithContext(t.Context())
		batch.Cons = gocql.Quorum
		batch.SerialConsistency(gocql.Serial)
		args := append([]any{newID()}, keys...)
		args = append(args, namespaceUID, expectedRevision, expectedVersion, epoch)
		batch.Query("UPDATE category_product_fences_by_category SET revision=?"+key+
			" IF state='ACTIVE' AND namespace_uid=? AND revision=? AND resource_version=? AND recovery_epoch=?", args...)
		batch.Query("INSERT INTO category_product_fences_by_category "+
			"(namespace,category_uid,shard,row_kind,creation_timestamp,product_uid,scope_token,namespace_uid,state,resource_version,recovery_epoch) "+
			"VALUES (?,?,?,'LIVE',?,?,?,?,'ACTIVE',?,?)",
			product.Namespace, category, shard, product.CreationTimestamp, uid, token, namespaceUID, version, epoch)
		applied, iter, err := raw.MapExecuteBatchCAS(batch, map[string]any{})
		require.NoError(t, err)
		if iter != nil {
			require.NoError(t, iter.Close())
		}
		return applied
	}
	require.False(t, publish("stale-revision", version))
	require.False(t, publish(revision, "stale-version"), "ACTIVE alone must not authorize a LIVE write")
	require.True(t, publish(revision, version))
	require.False(t, publish(revision, version), "a lost acknowledgment retry cannot reuse an advanced revision")
	require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(t.Context(), product, []string{category}),
		"the ordinary retry must refresh the exact guard")
	require.NoError(t, raw.Query("SELECT revision,resource_version,recovery_epoch FROM category_product_fences_by_category"+key,
		keys...).Scan(&revision, &version, &epoch), "capture a currently authorized delayed request before retirement")
	require.NoError(t, second.DeleteProductWithResourceVersion(t.Context(), product.UID, product.ResourceVersion))
	replacement := newProduct(product.Namespace, product.Name)
	replacement.UID, replacement.CreationTimestamp = product.UID, product.CreationTimestamp
	require.NoError(t, second.CreateProduct(t.Context(), replacement))
	replacement, err = second.GetProduct(t.Context(), replacement.UID)
	require.NoError(t, err)
	require.NoError(t, second.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(t.Context(), replacement, []string{category}))
	require.False(t, publish(revision, version), "an already-issued publisher cannot recreate retired LIVE material")
	var state string
	require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category"+key, keys...).Scan(&state))
	require.Equal(t, "RETIRED", state, "the old permanent GUARD must survive recreation")
	liveKey := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='LIVE' " +
		"AND creation_timestamp=? AND product_uid=? AND scope_token=?"
	require.ErrorIs(t, raw.Query("SELECT state FROM category_product_fences_by_category"+liveKey, keys...).Scan(&state), gocql.ErrNotFound)
	var successorToken string
	require.NoError(t, raw.Query("SELECT scope_token FROM category_product_fences_by_category "+
		"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='LIVE' "+
		"AND creation_timestamp=? AND product_uid=?",
		product.Namespace, category, shard, product.CreationTimestamp, uid).Scan(&successorToken))
	require.NotEqual(t, token, successorToken)
}
func TestCategoryProductTargetRetirementRejectsDelayedPublication(t *testing.T) {
	for _, delayedFirst := range []bool{true, false} {
		name := "lost-acknowledgment"
		if delayedFirst {
			name = "delayed-first"
		}
		t.Run(name, func(t *testing.T) {
			first, second, raw := newIsolatedTestStores(t)
			product := newProduct("target-retirement-"+newID(), "product")
			createProductTestNamespace(t, first, product.Namespace)
			require.NoError(t, first.CreateProduct(t.Context(), product))
			product, err := first.GetProduct(t.Context(), product.UID)
			require.NoError(t, err)
			categoryUID := newID()
			require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(
				t.Context(), product, []string{categoryUID}))
			uid := mustProductUUID(t, product.UID)
			namespaceUID := mustProductUUID(t, product.NamespaceUID)
			var shard int8
			var lifetime, revision string
			require.NoError(t, raw.Query("SELECT shard,scope_token FROM category_product_fences_by_category "+
				"WHERE namespace=? AND category_uid=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? ALLOW FILTERING",
				product.Namespace, categoryUID, product.CreationTimestamp, uid).Scan(&shard, &lifetime))
			require.NoError(t, raw.Query("SELECT registration_revision FROM category_product_targets_by_product "+
				"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime=''",
				namespaceUID, uid).Scan(&revision))
			if delayedFirst {
				// Keep durable preregistration but model a forward request that has not applied.
				require.NoError(t, raw.Query("DELETE FROM category_product_fences_by_category "+
					"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=?",
					product.Namespace, categoryUID, shard, product.CreationTimestamp, uid, lifetime).Exec())
			}
			require.NoError(t, second.DeleteProductWithResourceVersion(
				t.Context(), product.UID, product.ResourceVersion))

			applied, err := raw.Query("INSERT INTO category_product_fences_by_category "+
				"(namespace,category_uid,shard,creation_timestamp,product_uid,namespace_uid,scope_token,state,resource_version,row_kind) "+
				"VALUES (?,?,?,?,?,?,?,'ACTIVE',?,'GUARD') IF NOT EXISTS",
				product.Namespace, categoryUID, shard, product.CreationTimestamp, uid,
				namespaceUID, lifetime, product.ResourceVersion).MapScanCAS(map[string]any{})
			require.NoError(t, err)
			require.False(t, applied, "the retired placeholder must reject the already-issued first publication")
			applied, err = raw.Query("UPDATE category_product_fences_by_category SET state='ACTIVE',resource_version=? "+
				"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=? "+
				"IF state='ACTIVE' AND resource_version=?",
				product.ResourceVersion, product.Namespace, categoryUID, shard, product.CreationTimestamp,
				uid, lifetime, product.ResourceVersion).MapScanCAS(map[string]any{})
			require.NoError(t, err)
			require.False(t, applied, "the retired lifetime must reject an already-issued update")

			batch := raw.NewBatch(gocql.LoggedBatch)
			batch.Query("UPDATE category_product_targets_by_product SET registration_revision=? "+
				"WHERE namespace_uid=? AND product_uid=? AND category_uid='' AND lifetime='' "+
				"IF state='LIVE' AND scope_token=? AND registration_revision=?",
				newID(), namespaceUID, uid, lifetime, revision)
			batch.Query("INSERT INTO category_product_targets_by_product "+
				"(namespace_uid,product_uid,category_uid,lifetime,scope_token,creation_timestamp,shard,state) "+
				"VALUES (?,?,?,?,?,?,?,'REGISTERED') IF NOT EXISTS",
				namespaceUID, uid, newID(), lifetime, lifetime, product.CreationTimestamp, shard)
			applied, iter, err := raw.MapExecuteBatchCAS(batch, map[string]any{})
			require.NoError(t, err)
			if iter != nil {
				require.NoError(t, iter.Close())
			}
			require.False(t, applied, "closing discovery must atomically reject unknown late targets")

			var state string
			require.NoError(t, raw.Query("SELECT state FROM category_product_fences_by_category "+
				"WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND creation_timestamp=? AND product_uid=? AND scope_token=?",
				product.Namespace, categoryUID, shard, product.CreationTimestamp, uid, lifetime).Scan(&state))
			require.Equal(t, "RETIRED", state)
			_, err = first.GetProduct(t.Context(), product.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			require.NoError(t, first.(datastore.CategoryProductIndex).ReplaceCategoryProductMembership(
				t.Context(), product, nil), "the closed discovery proof also covers an unspecified empty retry")
		})
	}
}
