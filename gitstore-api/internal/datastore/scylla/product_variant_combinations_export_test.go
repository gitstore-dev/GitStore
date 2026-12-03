// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

type ProductVariantCombinationCursorForTest = productVariantCombinationCursor

func ReadProductVariantCombinationSlotForTest(ctx context.Context, store datastore.Datastore, namespaceUID, productUID, hash string) (*productVariantCombinationClaim, error) {
	return store.(*scyllaDatastore).readProductVariantCombinationSlot(ctx, namespaceUID, productUID, hash)
}

func CompareProductVariantCombinationReleaseForTest(ctx context.Context, store datastore.Datastore, namespaceUID, productUID, hash string, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).compareProductVariantCombinationRelease(ctx, namespaceUID, productUID, hash, owner)
}

func TransitionProductVariantRetainedCombinationForTest(ctx context.Context, store datastore.Datastore, permission, before datastore.ProductVariantCombinationClaimEvidence, closed bool) error {
	return store.(*scyllaDatastore).transitionProductVariantRetainedCombinationClaim(ctx, permission, before, closed)
}

func SnapshotProductVariantNamespaceCombinationClaimForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation) (func() error, error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceCombinationClaim(ctx, operation)
}

func CloseUnstartedProductVariantCombinationForTest(ctx context.Context, store datastore.Datastore, permission datastore.ProductVariantCombinationClaimEvidence) (bool, error) {
	return store.(datastore.ProductVariantCombinationClaimClosureStore).CloseProductVariantUnstartedCombinationClaim(ctx, permission)
}

func ReadProductVariantCombinationForTest(ctx context.Context, store datastore.Datastore, namespaceUID, productUID, hash string) (*productVariantCombinationClaim, error) {
	return store.(*scyllaDatastore).readProductVariantCombination(ctx, namespaceUID, productUID, hash)
}

func ReadProductVariantCombinationPageForTest(ctx context.Context, store datastore.Datastore, shard int, after *ProductVariantCombinationCursorForTest, limit int) (*productVariantCombinationPage, error) {
	return store.(*scyllaDatastore).readProductVariantCombinationPage(ctx, shard, after, limit)
}

func ReleaseRetiredProductVariantCombinationForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, expectedVersion, namespaceUID, productUID, hash string, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).releaseRetiredProductVariantCombination(ctx, identity, expectedVersion, namespaceUID, productUID, hash, owner)
}

func ReconcileFencedProductVariantCombinationForTest(ctx context.Context, store datastore.Datastore, key datastore.ProductVariantRelationKey, hash string, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).reconcileFencedProductVariantCombination(ctx, key, hash, owner)
}

func ReserveProductVariantCombinationForTest(ctx context.Context, store datastore.Datastore, namespaceUID, productUID string, combination *catalog.CanonicalProductVariantOptions, owner ProductVariantClaimOwnerForTest) error {
	return store.(*scyllaDatastore).reserveProductVariantCombination(ctx, namespaceUID, productUID, combination, owner)
}
