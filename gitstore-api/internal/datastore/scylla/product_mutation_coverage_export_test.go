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

func InsertProductCoverageIntentForTest(ctx context.Context, store datastore.Datastore, shard int8, operation string, namespaces ...gocql.UUID) (bool, error) {
	s := store.(*scyllaDatastore)
	if shard < 0 || int(shard) >= productNamespaceShardCount || len(namespaces) > 1 {
		return false, datastore.ErrInvalidArgument
	}
	namespaceUID, err := gocql.RandomUUID()
	if err != nil {
		return false, err
	}
	if len(namespaces) == 1 {
		namespaceUID = namespaces[0]
	}
	productUID, err := gocql.RandomUUID()
	if err != nil {
		return false, err
	}
	for productNamespaceShard(productUID.String()) != shard {
		productUID, err = gocql.RandomUUID()
		if err != nil {
			return false, err
		}
	}
	now := time.Now().UTC()
	return s.insertProductMutationIntentCovered(ctx, productMutationIntent{
		QueueShard: shard, ProductShard: shard, OperationID: operation, Operation: "create", Phase: "PREPARED",
		NamespaceUID: namespaceUID, ProductUID: productUID,
		CreationTimestamp: now, NextAttemptAt: now,
	})
}

func InsertProductNamespaceCoverageBlockerForTest(ctx context.Context, store datastore.Datastore,
	namespace gocql.UUID, operation, owner string, epoch int64, shard int8, generation int64,
) (bool, error) {
	s := store.(*scyllaDatastore)
	return s.insertProductNamespaceCoverageBlocker(ctx, productNamespaceCoverageBlocker{
		NamespaceUID: namespace, OperationID: operation, OwnerToken: owner,
		LeaseEpoch: epoch, Shard: shard, FenceGeneration: generation,
	})
}

func TakeoverProductNamespaceCoverageBlockerForTest(ctx context.Context, store datastore.Datastore,
	namespace gocql.UUID, operation, owner, nextOwner string, epoch int64, shard int8, generation int64,
) (bool, error) {
	s := store.(*scyllaDatastore)
	previous := productNamespaceCoverageBlocker{
		NamespaceUID: namespace, OperationID: operation, OwnerToken: owner,
		LeaseEpoch: epoch, Shard: shard, FenceGeneration: generation,
	}
	next := previous
	next.OwnerToken, next.LeaseEpoch = nextOwner, epoch+1
	return s.takeoverProductNamespaceCoverageBlocker(ctx, previous, next)
}

func AdvanceProductNamespaceCoverageGrantForTest(ctx context.Context, store datastore.Datastore,
	namespace gocql.UUID, operation, owner string, epoch int64, shard int8, generation int64,
) (bool, error) {
	s := store.(*scyllaDatastore)
	previous := productNamespaceCoverageBlocker{
		NamespaceUID: namespace, OperationID: operation, OwnerToken: owner,
		LeaseEpoch: epoch, Shard: shard, FenceGeneration: generation,
	}
	next := previous
	next.FenceGeneration++
	return s.advanceProductNamespaceCoverageGrant(ctx, previous, next)
}

func FenceProductRecoveryAuthorityForTest(ctx context.Context, store datastore.Datastore, namespace gocql.UUID,
	shard int8, operation, owner, previousOwner string, generation int64, snapshotOwner *string,
) (int64, error) {
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductShard: shard, OperationID: operation,
		NameClaimGeneration: 1, UIDClaimGeneration: 1, LeaseOwner: &owner, PreviousLeaseOwner: &previousOwner,
	}
	grant := productRecoveryAuthorityGrant{state: "ACTIVE", generation: generation, operation: operation, owner: snapshotOwner}
	err := store.(*scyllaDatastore).prepareProductRecoveryAuthorityFence(ctx, &intent, grant)
	return intent.AuthorityFenceGeneration, err
}

func VerifyProductRecoveryAuthorityForTest(ctx context.Context, store datastore.Datastore, namespace gocql.UUID,
	shard int8, operation, owner string, generation int64,
) error {
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductShard: shard, OperationID: operation, LeaseOwner: &owner,
		NameClaimGeneration: 1, UIDClaimGeneration: 1, AuthorityFenceGeneration: generation,
	}
	return store.(*scyllaDatastore).renewProductRecoveryAuthorityFence(ctx, intent)
}
