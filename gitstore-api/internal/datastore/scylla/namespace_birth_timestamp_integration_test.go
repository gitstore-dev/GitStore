// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestScyllaCreateNamespaceDefaultsMissingBirthTimestamp(t *testing.T) {
	writer, reader, _ := newIsolatedTestStores(t)
	ctx := t.Context()

	uid := uuid.NewString()
	namespace := &datastore.Namespace{UID: uid, Name: "birth-default-" + uid[:8]}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	require.False(t, namespace.CreationTimestamp.IsZero())
	require.Equal(t, namespace.CreationTimestamp, namespace.CreationTimestamp.UTC().Truncate(time.Millisecond))

	persisted, err := reader.GetNamespace(ctx, uid)
	require.NoError(t, err)
	require.Equal(t, namespace.CreationTimestamp, persisted.CreationTimestamp)

	explicitUID := uuid.NewString()
	explicitTimestamp := time.Date(2026, 12, 21, 22, 30, 0, 123000000, time.UTC)
	explicit := &datastore.Namespace{
		UID: explicitUID, Name: "birth-explicit-" + explicitUID[:8], CreationTimestamp: explicitTimestamp,
	}
	require.NoError(t, writer.CreateNamespace(ctx, explicit))
	require.Equal(t, explicitTimestamp, explicit.CreationTimestamp)

	persistedExplicit, err := reader.GetNamespace(ctx, explicitUID)
	require.NoError(t, err)
	require.Equal(t, explicitTimestamp, persistedExplicit.CreationTimestamp)
}
