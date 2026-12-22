// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductLifecycleShardGateNamespaceAdmission(t *testing.T) {
	grant := productNamespaceLifecycleGrant{
		Generation: gocql.TimeUUID(), Epoch: 3, NamespaceUID: gocql.TimeUUID(), OperationID: gocql.TimeUUID().String(),
	}
	gate := productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &grant.OperationID}
	other := gocql.TimeUUID()
	read := func(context.Context) (productNamespaceLifecycleGrant, error) { return grant, nil }
	require.ErrorIs(t, productLifecycleShardGateAdmission(t.Context(), gate, grant.NamespaceUID, read), datastore.ErrProjectionNotReady)
	require.NoError(t, productLifecycleShardGateAdmission(t.Context(), gate, other, read))
	require.NoError(t, productLifecycleShardGateAdmission(t.Context(), productLifecycleShardGate{}, other, nil))
	require.ErrorIs(t, productLifecycleShardGateAdmission(t.Context(), gate, gocql.UUID{}, read), datastore.ErrInvalidArgument)

	stale := grant
	stale.Epoch++
	require.ErrorIs(t, productLifecycleShardGateAdmission(t.Context(), gate, other,
		func(context.Context) (productNamespaceLifecycleGrant, error) { return stale, nil }), datastore.ErrProjectionNotReady)
	failure := errors.New("owner unavailable")
	require.ErrorIs(t, productLifecycleShardGateAdmission(t.Context(), gate, other,
		func(context.Context) (productNamespaceLifecycleGrant, error) { return grant, failure }), failure)
	broken := productLifecycleShardGate{Generation: &grant.Generation}
	require.ErrorIs(t, productLifecycleShardGateAdmission(t.Context(), broken, other, read), datastore.ErrRepairRequired)

	recovery := gocql.TimeUUID()
	recovery[6] = recovery[6]&0x0f | productRegistryRecoveryOperationVersion<<4
	recoveryOperation := recovery.String()
	gate.Operation = &recoveryOperation
	require.ErrorIs(t, productLifecycleShardGateAdmission(t.Context(), gate, other, nil), datastore.ErrProjectionNotReady)
}

func TestProductLifecycleShardGateFencesDelayedStaging(t *testing.T) {
	grant := productNamespaceLifecycleGrant{
		Generation: gocql.TimeUUID(), Epoch: 3, NamespaceUID: gocql.TimeUUID(), OperationID: gocql.TimeUUID().String(),
	}

	change, err := planProductLifecycleShardGate(productLifecycleShardGate{}, grant, true)
	require.NoError(t, err)
	require.True(t, change)
	active := productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &grant.OperationID}
	change, err = planProductLifecycleShardGate(active, grant, true)
	require.NoError(t, err)
	require.False(t, change)
	require.ErrorIs(t, productLifecycleShardGateIdle(active), datastore.ErrProjectionNotReady)
	change, err = planProductLifecycleShardGate(active, grant, false)
	require.NoError(t, err)
	require.True(t, change)

	empty := ""
	closed := productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &empty}
	require.NoError(t, productLifecycleShardGateIdle(closed))
	change, err = planProductLifecycleShardGate(closed, grant, false)
	require.NoError(t, err)
	require.False(t, change)
	_, err = planProductLifecycleShardGate(closed, grant, true)
	require.ErrorIs(t, err, datastore.ErrConflict)

	next := grant
	next.Epoch++
	change, err = planProductLifecycleShardGate(closed, next, true)
	require.NoError(t, err)
	require.True(t, change)
	_, err = planProductLifecycleShardGate(productLifecycleShardGate{Generation: &grant.Generation}, grant, true)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestNamespaceRetirementFreezesLifecycleGrant(t *testing.T) {
	namespace := gocql.TimeUUID()
	operation := namespaceRetirementOperation{
		ID: gocql.TimeUUID().String(), Token: gocql.TimeUUID().String(),
		NamespaceUID: namespace.String(), Epoch: 1, Name: "shop",
		ResourceVersion: "1", InitialVersion: "1", RecoveryVersion: "2", AbortVersion: "3", Phase: "WORKING",
	}
	operation.LifecycleGate = &productNamespaceLifecycleGrant{
		Generation: gocql.TimeUUID(), Epoch: 3, NamespaceUID: namespace, OperationID: operation.ID,
	}
	raw, err := encodeNamespaceRetirementOperation(operation)
	require.NoError(t, err)
	decoded, err := decodeNamespaceRetirementOperation(raw)
	require.NoError(t, err)
	require.Equal(t, operation.LifecycleGate, decoded.LifecycleGate)
	invalid := *operation.LifecycleGate
	invalid.OperationID = gocql.TimeUUID().String()
	operation.LifecycleGate = &invalid
	_, err = encodeNamespaceRetirementOperation(operation)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	operation.LifecycleGate = decoded.LifecycleGate
	for shard := int8(0); shard < productNamespaceShardCount; shard++ {
		operation.Grants = append(operation.Grants, namespaceRetirementShardGrant{
			Shard: shard, State: "TERMINATING", Generation: math.MaxInt64 - 1,
			Token: operation.Token, NextState: "RETIRED", NextToken: operation.Token,
		})
	}
	_, err = encodeNamespaceRetirementOperation(operation)
	require.NoError(t, err, "all shard grants and the lifecycle gate must fit in the owner record")
}
