// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func VariantDiscoveryBucketForTest(scope datastore.ProductVariantCursorScope, uid gocql.UUID) string {
	return variantDiscoveryBucket(scope, uid)
}

func ReadProductVariantMetadataPageForTest(ctx context.Context, store datastore.Datastore, scope datastore.ProductVariantCursorScope, page datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
	return store.(*scyllaDatastore).readProductVariantMetadataPage(ctx, scope, page)
}

func ReadProductVariantSourcePageForTest(ctx context.Context, store datastore.Datastore, scope datastore.ProductVariantCursorScope, page datastore.PageParams) (*datastore.ProductVariantPage, error) {
	return store.(*scyllaDatastore).readProductVariantSourcePage(ctx, scope, page)
}
