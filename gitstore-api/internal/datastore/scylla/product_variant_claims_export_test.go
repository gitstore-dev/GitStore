// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

type ProductVariantClaimOwnerForTest = productVariantClaimOwner
type ProductVariantClaimCursorForTest = productVariantClaimCursor

func ProductVariantClaimBucketForTest(uid uuid.UUID) string {
	return productVariantClaimBucket(uid)
}

func ReadProductVariantClaimOwnerForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, sku bool) (*ProductVariantClaimOwnerForTest, error) {
	return store.(*scyllaDatastore).readProductVariantClaimOwner(ctx, namespaceUID, value, sku)
}

func ReadProductVariantClaimPageForTest(ctx context.Context, store datastore.Datastore, sku bool, shard int, after *ProductVariantClaimCursorForTest, limit int) (*productVariantClaimPage, error) {
	return store.(*scyllaDatastore).readProductVariantClaimPage(ctx, sku, shard, after, limit)
}

func ReserveProductVariantClaimForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, sku bool, owner ProductVariantClaimOwnerForTest) error {
	return store.(*scyllaDatastore).reserveProductVariantClaim(ctx, namespaceUID, value, sku, owner)
}

func MarkProductVariantClaimOwnedForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, sku bool, owner ProductVariantClaimOwnerForTest) error {
	return store.(*scyllaDatastore).markProductVariantClaimOwned(ctx, namespaceUID, value, sku, owner)
}

func ReplaceProductVariantRetainedSKUClaimForTest(ctx context.Context, store datastore.Datastore, permission, before datastore.ProductVariantSKUClaimEvidence, closed bool) error {
	return store.(*scyllaDatastore).replaceProductVariantRetainedSKUClaim(ctx, permission, before, closed)
}

func ReleaseRetiredProductVariantClaimForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, expectedVersion string, sku bool, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).releaseRetiredProductVariantClaim(ctx, identity, expectedVersion, sku, owner)
}

func ReleaseAbortedProductVariantSKUClaimForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, expectedVersion, value string, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).releaseAbortedProductVariantSKUClaim(ctx, identity, expectedVersion, value, owner)
}

func ReleaseCancelledProductVariantInitialClaimForTest(ctx context.Context, store datastore.Datastore, identity datastore.ProductVariantIdentity, namespaceUID, value string, sku bool, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).releaseCancelledProductVariantInitialClaim(ctx, identity, namespaceUID, value, sku, owner)
}

func ReadProductVariantSKUClaimEvidenceForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string) (*datastore.ProductVariantSKUClaimEvidence, error) {
	return store.(*scyllaDatastore).readProductVariantSKUClaimEvidence(ctx, namespaceUID, value)
}

func CompareProductVariantClaimReleaseForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, sku bool, owner ProductVariantClaimOwnerForTest) (bool, error) {
	return store.(*scyllaDatastore).compareProductVariantClaimRelease(ctx, namespaceUID, value, sku, owner)
}

func SnapshotProductVariantNamespaceSKUClaimForTest(ctx context.Context, store datastore.Datastore, operation datastore.ProductVariantNamespaceOperation) (func() error, error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceSKUClaim(ctx, operation)
}
