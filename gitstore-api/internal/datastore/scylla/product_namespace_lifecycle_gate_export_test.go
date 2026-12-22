// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type ProductNamespaceLifecycleGrantForTest struct {
	grant productNamespaceLifecycleGrant
}

func WithProductNamespaceLifecycleGateForTest(ctx context.Context) context.Context {
	return context.WithValue(ctx, productNamespaceLifecycleGateContextKey{}, true)
}

func RecoverNamespaceRetirementForTest(ctx context.Context, backend datastore.Datastore, namespaceUID gocql.UUID) error {
	native := backend.(*scyllaDatastore)
	fence, err := native.readNamespaceCatalogFence(ctx, namespaceUID)
	if err != nil {
		return err
	}
	return native.recoverNamespaceRetirement(ctx, fence)
}

func PlanProductNamespaceLifecycleGrantForTest(ctx context.Context, backend datastore.Datastore, namespaceUID gocql.UUID, operation string) (ProductNamespaceLifecycleGrantForTest, error) {
	generation, epoch, err := backend.(*scyllaDatastore).productNamespaceLifecycleGatePreimage(ctx)
	return ProductNamespaceLifecycleGrantForTest{grant: productNamespaceLifecycleGrant{
		Generation: generation, Epoch: epoch + 1, NamespaceUID: namespaceUID, OperationID: operation,
	}}, err
}

func AcquireProductNamespaceLifecycleGateForTest(ctx context.Context, backend datastore.Datastore, grant ProductNamespaceLifecycleGrantForTest) (bool, error) {
	return backend.(*scyllaDatastore).acquireProductNamespaceLifecycleGate(ctx, grant.grant)
}

func StageProductNamespaceLifecycleShardForTest(ctx context.Context, backend datastore.Datastore, grant ProductNamespaceLifecycleGrantForTest, shard int8, stage bool) error {
	return backend.(*scyllaDatastore).stageProductNamespaceLifecycleShard(ctx, grant.grant, shard, stage)
}

func ProductRegistrySourceShardEmptyForTest(ctx context.Context, backend datastore.Datastore, grant ProductNamespaceLifecycleGrantForTest, shard int8) (bool, error) {
	return (scyllaProductRegistrySourceBarrierStore{store: backend.(*scyllaDatastore)}).empty(ctx, grant.grant, shard)
}

func CloseProductNamespaceLifecycleGateForTest(ctx context.Context, backend datastore.Datastore, grant ProductNamespaceLifecycleGrantForTest) error {
	return backend.(*scyllaDatastore).closeProductNamespaceLifecycleGateOwned(ctx, grant.grant, nil)
}

func InsertGatedNamespaceBlockerForTest(ctx context.Context, backend datastore.Datastore, grant ProductNamespaceLifecycleGrantForTest, owner string, shard int8) (bool, error) {
	return backend.(*scyllaDatastore).insertProductNamespaceCoverageBlocker(ctx, productNamespaceCoverageBlocker{
		NamespaceUID: grant.grant.NamespaceUID, OperationID: grant.grant.OperationID,
		OwnerToken: owner, LeaseEpoch: 1, Shard: shard, FenceGeneration: 1, Gate: &grant.grant,
	})
}
