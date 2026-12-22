// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"math"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNamespaceRetirementGrantValidation(t *testing.T) {
	operation := namespaceRetirementOperation{
		ID: uuid.NewString(), Token: uuid.NewString(), NamespaceUID: uuid.NewString(),
		Epoch: 1, Name: "shop", ResourceVersion: "1", InitialVersion: "1",
		RecoveryVersion: "2", AbortVersion: "3", Phase: "WORKING",
	}

	grant := namespaceRetirementShardGrant{
		Shard: 1, State: "ACTIVE", Generation: 7, NextState: "TERMINATING", NextToken: operation.Token,
	}
	operation.Grants = []namespaceRetirementShardGrant{grant}
	raw, err := encodeNamespaceRetirementOperation(operation)
	require.NoError(t, err)
	decoded, err := decodeNamespaceRetirementOperation(raw)
	require.NoError(t, err)
	require.Equal(t, operation.Grants, decoded.Grants)
	for name, mutate := range map[string]func(*namespaceRetirementOperation){
		"duplicate shard": func(o *namespaceRetirementOperation) { o.Grants = append(o.Grants, o.Grants[0]) },
		"invalid shard":   func(o *namespaceRetirementOperation) { o.Grants[0].Shard = productNamespaceShardCount },
		"invalid state":   func(o *namespaceRetirementOperation) { o.Grants[0].State = "unknown" },
		"overflow":        func(o *namespaceRetirementOperation) { o.Grants[0].Generation = math.MaxInt64 },
		"invalid token":   func(o *namespaceRetirementOperation) { o.Grants[0].NextToken = "invalid" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := operation
			invalid.Grants = append([]namespaceRetirementShardGrant(nil), operation.Grants...)
			mutate(&invalid)
			_, err := encodeNamespaceRetirementOperation(invalid)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	operation.Grants = nil
	for shard := int8(0); shard < productNamespaceShardCount; shard++ {
		operation.Grants = append(operation.Grants, namespaceRetirementShardGrant{
			Shard: shard, State: "TERMINATING", Generation: math.MaxInt64 - 1,
			Token: operation.Token, NextState: "RETIRED", NextToken: operation.Token,
		})
	}
	raw, err = encodeNamespaceRetirementOperation(operation)
	require.NoError(t, err, "all shard grants must fit in the bounded owner record")
	decoded, err = decodeNamespaceRetirementOperation(raw)
	require.NoError(t, err)
	require.Equal(t, operation.Grants, decoded.Grants)
	operation.LifecycleGate = &productNamespaceLifecycleGrant{
		Generation: mustParseUUID(uuid.NewString()), Epoch: 1,
		NamespaceUID: mustParseUUID(operation.NamespaceUID), OperationID: operation.ID,
	}
	operation.Phase = "CLOSING"
	operation.LifecycleCapacity, operation.LifecycleStage, operation.LifecycleBlockers = 64, 64, 64
	operation.LifecycleInspected, operation.LifecycleInspect, operation.LifecycleInspectEmpty = true, 64, 64
	operation.LifecycleRetireStage, operation.LifecycleRetireProof, operation.LifecycleRetireCommit = 64, 64, 64
	operation.LifecycleGrantFence = 64
	raw, err = encodeNamespaceRetirementOperation(operation)
	require.NoError(t, err, "all grants and resumable cursors must fit in the bounded owner record")
	decoded, err = decodeNamespaceRetirementOperation(raw)
	require.NoError(t, err)
	require.Equal(t, operation.LifecycleGrantFence, decoded.LifecycleGrantFence)
	for name, mutate := range map[string]func(*namespaceRetirementOperation){
		"staging before preflight": func(o *namespaceRetirementOperation) { o.LifecycleCapacity-- },
		"proof before staging":     func(o *namespaceRetirementOperation) { o.LifecycleRetireStage-- },
		"commit before proof":      func(o *namespaceRetirementOperation) { o.LifecycleRetireProof-- },
		"abort without decision":   func(o *namespaceRetirementOperation) { o.LifecycleAbort = 1 },
		"grant cursor past end":    func(o *namespaceRetirementOperation) { o.LifecycleGrantFence++ },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := operation
			mutate(&invalid)
			_, err := encodeNamespaceRetirementOperation(invalid)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
}

func TestNamespaceRetirementPendingClosure(t *testing.T) {
	require.True(t, validNamespaceRetirementPending(1, "CLOSED"))
	require.True(t, validNamespaceRetirementPending(1, "WORKING"))
	require.True(t, validNamespaceRetirementPending(0, "CLOSED"))
	require.False(t, validNamespaceRetirementPending(0, "WORKING"))
	require.False(t, validNamespaceRetirementPending(2, "CLOSED"))
}
