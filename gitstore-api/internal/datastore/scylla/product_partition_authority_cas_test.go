// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductPartitionAuthorityCASRejectsRefencedWriter(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespaceUID := uuid.NewString()
	product := newProduct("partition-cas-"+newID()[:8], "fenced")
	product.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	product.ResourceVersion = "1"
	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, session.Query("UPDATE products_by_namespace_uid_shard "+
		"SET namespace_state='ACTIVE',fence_generation=7,lifecycle_operation_id='old-worker' "+
		"WHERE namespace_uid=? AND shard=?").Bind(mustProductUUID(t, namespaceUID), shard).Exec())
	require.NoError(t, scylla.ProductPartitionAuthorityCASForTest(t.Context(), store, product, namespaceUID, 7, "old-worker", "create", ""))
	require.NoError(t, session.Query("UPDATE products_by_namespace_uid_shard "+
		"SET fence_generation=8,lifecycle_operation_id='replacement-worker' "+
		"WHERE namespace_uid=? AND shard=? IF fence_generation=7").
		Bind(mustProductUUID(t, namespaceUID), shard).Exec())
	stale := *product
	stale.ResourceVersion = "2"
	for _, operation := range []string{"status", "delete"} {
		err := scylla.ProductPartitionAuthorityCASForTest(t.Context(), store, &stale, namespaceUID, 7, "old-worker", operation, "1")
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady, operation)
	}
	stale.UID = uuid.NewString()
	// Keep the new row in the same shard to test the actual partition-local fence.
	for productNamespaceShardForTest(stale.UID) != shard {
		stale.UID = uuid.NewString()
	}
	require.Error(t, scylla.ProductPartitionAuthorityCASForTest(t.Context(), store, &stale, namespaceUID, 7, "old-worker", "create", ""))
	var staleUID gocql.UUID
	err := session.Query("SELECT uid FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?").
		Bind(mustProductUUID(t, namespaceUID), shard, stale.CreationTimestamp, mustProductUUID(t, stale.UID)).Scan(&staleUID)
	require.True(t, errors.Is(err, gocql.ErrNotFound), "stale create must not commit an authority row")
	var version string
	require.NoError(t, session.Query("SELECT resource_version FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?").
		Bind(mustProductUUID(t, namespaceUID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&version))
	require.Equal(t, "1", version)
}
