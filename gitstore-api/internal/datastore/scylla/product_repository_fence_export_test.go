// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func WriteProductRepositoryMembershipForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product,
	operation string, generation, epoch int64, owner string, retired bool,
) error {
	row := toProductRow(product)
	intent := productMutationIntent{
		NamespaceUID: row.NamespaceUID, ProductUID: row.UID, CreationTimestamp: row.CreationTimestamp,
		UIDClaimGeneration: generation, LeaseEpoch: epoch, OperationID: operation,
	}
	if owner != "" {
		intent.LeaseOwner = &owner
	}
	return store.(*scyllaDatastore).writeProductRepositoryMembership(ctx, intent, row, retired)
}

func WriteLegacyProductRepositoryMembershipForTest(ctx context.Context, store datastore.Datastore, product *datastore.Product) error {
	return store.(*scyllaDatastore).writeCatalogRepositoryIndex(ctx, &ProjectionRecord{
		Kind: "Product", RepositoryID: product.RepositoryID, UID: product.UID,
		Namespace: product.Namespace, Name: product.Name, CreationTimestamp: product.CreationTimestamp,
		Shard: categoryProductShard(product.UID),
	})
}
