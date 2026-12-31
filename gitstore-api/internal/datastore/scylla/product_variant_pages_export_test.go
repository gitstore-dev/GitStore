// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func VariantDiscoveryBucketForTest(scope datastore.ProductVariantCursorScope, uid gocql.UUID) string {
	return variantDiscoveryBucket(scope, uid)
}

func CheckProductVariantSourceClaimsForTest(ctx context.Context, store datastore.Datastore, namespaceUID, uid gocql.UUID,
	name string, birth time.Time, retired bool) (string, error) {
	row := &productVariantSourceRow{}
	row.NamespaceUID, row.UID, row.Name, row.CreationTimestamp = namespaceUID, uid, name, birth
	_, outcome, err := store.(*scyllaDatastore).checkProductVariantProjectionSourceClaims(ctx, row, "", retired, false)
	return outcome, err
}

func CheckProductVariantCanceledSourceForTest(ctx context.Context, store datastore.Datastore, namespace string,
	uid gocql.UUID, birth time.Time) (string, error) {
	native := store.(*scyllaDatastore)
	row, err := native.readProductVariantSourceAuthority(ctx, namespace, birth, uid.String())
	if err != nil {
		return "", err
	}
	_, outcome, err := native.checkProductVariantProjectionCanceledSource(ctx, row)
	return outcome, err
}

func ReadProductVariantMetadataPageForTest(ctx context.Context, store datastore.Datastore, scope datastore.ProductVariantCursorScope, page datastore.PageParams) (*datastore.ProductVariantMetadataPage, error) {
	return store.(*scyllaDatastore).readProductVariantMetadataPage(ctx, scope, page)
}

func ReadProductVariantPageForTest(ctx context.Context, store datastore.Datastore, scope datastore.ProductVariantCursorScope, page datastore.PageParams) (*datastore.ProductVariantPage, error) {
	rows, result, err := store.(*scyllaDatastore).readVariantRows(ctx, scope, page)
	if err != nil {
		return nil, err
	}
	output := &datastore.ProductVariantPage{PageResult: result, ItemCursors: make(map[string]string, len(rows))}
	for _, row := range rows {
		output.ItemCursors[row.UID] = variantItemCursor(scope, row)
	}
	setVariantPageCursors(&output.NextCursor, &output.PreviousCursor, result, rows, output.ItemCursors)
	return output, nil
}
