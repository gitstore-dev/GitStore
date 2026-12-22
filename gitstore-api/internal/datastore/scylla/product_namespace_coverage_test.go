// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"math"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestNamespaceCoverageBlockerValidatesFrozenIdentity(t *testing.T) {
	namespace, operation, owner := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	blocker := productNamespaceCoverageBlocker{
		NamespaceUID: namespace, OperationID: operation.String(), OwnerToken: owner.String(),
		LeaseEpoch: 1, Shard: 2, FenceGeneration: 3,
	}

	key, err := blocker.key()
	require.NoError(t, err)
	require.Equal(t, "!namespace/"+namespace.String()+"/"+operation.String(), key)
	require.NoError(t, blocker.matches(blocker))

	for name, change := range map[string]func(*productNamespaceCoverageBlocker){
		"namespace":  func(b *productNamespaceCoverageBlocker) { b.NamespaceUID = gocql.TimeUUID() },
		"operation":  func(b *productNamespaceCoverageBlocker) { b.OperationID = gocql.TimeUUID().String() },
		"owner":      func(b *productNamespaceCoverageBlocker) { b.OwnerToken = gocql.TimeUUID().String() },
		"epoch":      func(b *productNamespaceCoverageBlocker) { b.LeaseEpoch++ },
		"generation": func(b *productNamespaceCoverageBlocker) { b.FenceGeneration++ },
		"shard":      func(b *productNamespaceCoverageBlocker) { b.Shard++ },
	} {
		t.Run(name, func(t *testing.T) {
			other := blocker
			change(&other)
			require.ErrorIs(t, blocker.matches(other), datastore.ErrConflict)
		})
	}
	for _, invalid := range []productNamespaceCoverageBlocker{
		{NamespaceUID: namespace, OperationID: "bad", OwnerToken: owner.String(), LeaseEpoch: 1, Shard: 2, FenceGeneration: 3},
		{NamespaceUID: namespace, OperationID: operation.String(), OwnerToken: owner.String(), LeaseEpoch: 0, Shard: 2, FenceGeneration: 3},
		{NamespaceUID: namespace, OperationID: operation.String(), OwnerToken: owner.String(), LeaseEpoch: 1, Shard: 64, FenceGeneration: 3},
		{NamespaceUID: namespace, OperationID: operation.String(), OwnerToken: owner.String(), LeaseEpoch: 1, Shard: 2, FenceGeneration: math.MaxInt64},
	} {
		_, err := invalid.key()
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}

func TestNamespaceCoverageBlockerCannotUseRegistryImportGate(t *testing.T) {
	namespace, generation, operation := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	grant := productNamespaceLifecycleGrant{
		NamespaceUID: namespace, Generation: generation, Epoch: 1, OperationID: operation.String(),
	}
	gate := productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &grant.OperationID}
	blocker := productNamespaceCoverageBlocker{NamespaceUID: namespace, OperationID: grant.OperationID, Gate: &grant}
	require.NoError(t, validateProductNamespaceBlockerGate(blocker, gate))

	registryOperation := operation
	registryOperation[6] = registryOperation[6]&0x0f | productRegistryRecoveryOperationVersion<<4
	registryGrant := grant
	registryGrant.OperationID = registryOperation.String()
	registryGate := productLifecycleShardGate{
		Generation: &registryGrant.Generation, Epoch: &registryGrant.Epoch, Operation: &registryGrant.OperationID,
	}
	blocker.OperationID, blocker.Gate = registryGrant.OperationID, &registryGrant
	require.ErrorIs(t, validateProductNamespaceBlockerGate(blocker, registryGate), datastore.ErrConflict)

	blocker.Gate = nil
	require.ErrorIs(t, validateProductNamespaceBlockerGate(blocker, registryGate), datastore.ErrProjectionNotReady)
	require.NoError(t, validateProductNamespaceBlockerGate(blocker, productLifecycleShardGate{}))
	blocker.Gate = &grant
	blocker.OperationID = grant.OperationID
	require.ErrorIs(t, validateProductNamespaceBlockerGate(blocker, registryGate), datastore.ErrConflict)
}

func TestNamespaceCoverageTakeoverPreservesFrozenGrant(t *testing.T) {
	before := productNamespaceCoverageBlocker{
		NamespaceUID: gocql.TimeUUID(), OperationID: gocql.TimeUUID().String(),
		OwnerToken: gocql.TimeUUID().String(), LeaseEpoch: 1, Shard: 2, FenceGeneration: 3,
	}

	after := before
	after.OwnerToken = gocql.TimeUUID().String()
	after.LeaseEpoch++
	require.NoError(t, validateNamespaceCoverageTakeover(before, after))
	for label, mutate := range map[string]func(*productNamespaceCoverageBlocker){
		"changed frozen grant": func(b *productNamespaceCoverageBlocker) { b.FenceGeneration++ },
		"changed namespace":    func(b *productNamespaceCoverageBlocker) { b.NamespaceUID = gocql.TimeUUID() },
		"same epoch":           func(b *productNamespaceCoverageBlocker) { b.LeaseEpoch = before.LeaseEpoch },
		"same owner":           func(b *productNamespaceCoverageBlocker) { b.OwnerToken = before.OwnerToken },
		"changed shard":        func(b *productNamespaceCoverageBlocker) { b.Shard++ },
	} {
		t.Run(label, func(t *testing.T) {
			changed := after
			mutate(&changed)
			require.ErrorIs(t, validateNamespaceCoverageTakeover(before, changed), datastore.ErrConflict)
		})
	}
}

func TestNamespaceCoverageGrantAdvanceIsMonotonicAndOwnerBound(t *testing.T) {
	before := productNamespaceCoverageBlocker{
		NamespaceUID: gocql.TimeUUID(), OperationID: gocql.TimeUUID().String(),
		OwnerToken: gocql.TimeUUID().String(), LeaseEpoch: 1, Shard: 2, FenceGeneration: 3,
	}

	after := before
	after.FenceGeneration++
	require.NoError(t, validateNamespaceCoverageGrantAdvance(before, after))
	for label, mutate := range map[string]func(*productNamespaceCoverageBlocker){
		"same generation": func(b *productNamespaceCoverageBlocker) { b.FenceGeneration = before.FenceGeneration },
		"skipped grant":   func(b *productNamespaceCoverageBlocker) { b.FenceGeneration++ },
		"changed owner":   func(b *productNamespaceCoverageBlocker) { b.OwnerToken = gocql.TimeUUID().String() },
		"changed epoch":   func(b *productNamespaceCoverageBlocker) { b.LeaseEpoch++ },
	} {
		t.Run(label, func(t *testing.T) {
			changed := after
			mutate(&changed)
			require.ErrorIs(t, validateNamespaceCoverageGrantAdvance(before, changed), datastore.ErrConflict)
		})
	}
}

func TestNamespaceCoverageBlockerKeyParsingFailsClosed(t *testing.T) {
	namespace, operation := gocql.TimeUUID(), gocql.TimeUUID()
	key := "!namespace/" + namespace.String() + "/" + operation.String()
	parsedNamespace, parsedOperation, isBlocker, err := parseProductNamespaceCoverageBlockerKey(key)
	require.NoError(t, err)
	require.True(t, isBlocker)
	require.Equal(t, namespace, parsedNamespace)
	require.Equal(t, operation.String(), parsedOperation)
	_, _, isBlocker, err = parseProductNamespaceCoverageBlockerKey(gocql.TimeUUID().String())
	require.NoError(t, err)
	require.False(t, isBlocker)
	for _, invalid := range []string{
		"!other/" + namespace.String(),
		"!namespace/",
		"!namespace/bad/bad",
		"!namespace/00000000-0000-0000-0000-000000000000/" + operation.String(),
		"!namespace/" + namespace.String() + "/00000000-0000-0000-0000-000000000000",
		key + "/unexpected",
	} {
		_, _, isBlocker, err = parseProductNamespaceCoverageBlockerKey(invalid)
		require.True(t, isBlocker)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}
