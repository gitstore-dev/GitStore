// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func CheckProductVariantBirthForTest(ctx context.Context, store datastore.Datastore, v *datastore.ProductVariant) error {
	s := store.(*scyllaDatastore)
	row, err := s.readProductVariantSourceAuthority(ctx, v.Namespace, v.CreationTimestamp, v.UID)
	if err != nil {
		return err
	}
	return s.checkProductVariantProjectionUID(ctx, row, false, false)
}

func PublishProductVariantBirthForTest(ctx context.Context, store datastore.Datastore, v *datastore.ProductVariant) error {
	return store.(*scyllaDatastore).publishProductVariantUIDBirth(ctx, translationTargetMutation{
		UID: v.UID, Namespace: v.Namespace, CreationTimestamp: v.CreationTimestamp,
	})
}

func CloseInitialVariantClaimForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, sku bool, v *datastore.ProductVariant, operation, fence string) (bool, error) {
	return store.(*scyllaDatastore).closeProductVariantUnstartedClaim(ctx, namespaceUID, value, sku, productVariantClaimOwner{
		VariantUID: v.UID, CreationTimestamp: v.CreationTimestamp, OperationID: operation, WriteFence: fence,
	})
}

func ReserveInitialVariantClaimForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, sku bool, v *datastore.ProductVariant, operation, fence string) error {
	return store.(*scyllaDatastore).reserveProductVariantClaimSlot(ctx, namespaceUID, value, sku, productVariantClaimOwner{
		VariantUID: v.UID, CreationTimestamp: v.CreationTimestamp, OperationID: operation, WriteFence: fence,
	})
}

func ReplaceRetainedVariantClaimForTest(ctx context.Context, store datastore.Datastore, namespaceUID, value string, sku bool, owner, before ProductVariantClaimOwnerForTest, closed bool) error {
	return store.(*scyllaDatastore).replaceProductVariantRetainedClaim(ctx, namespaceUID, value, sku, owner, before, closed)
}
