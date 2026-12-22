// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductMutationsIgnoreStuckGenericNamespaceReservation(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "product-stuck-reservation-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	require.NoError(t, raw.Query(
		"UPDATE namespace_catalog_fences_by_uid SET epoch=?,pending=?,owner_operation=null WHERE uid=?",
		int64(1), int64(1), mustProductUUID(t, namespace.UID),
	).Exec())

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))
	updated := *product
	updated.ResourceVersion = "2"
	updated.Generation = 2
	updated.Body = `{"source":"updated"}`
	require.NoError(t, second.UpdateProduct(ctx, &updated, product.ResourceVersion))
	got, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "2", got.ResourceVersion)
	require.NoError(t, second.DeleteProduct(ctx, product.UID))

	var epoch, pending int64
	require.NoError(t, raw.Query(
		"SELECT epoch,pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
		mustProductUUID(t, namespace.UID),
	).Scan(&epoch, &pending))
	require.Equal(t, int64(1), epoch)
	require.Equal(t, int64(1), pending)
}

func TestRetiredNamespaceShardRejectsCapturedOldIncarnationCommit(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	old := &datastore.Namespace{UID: newID(), Name: "product-retired-incarnation-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, old))
	stale := newProduct(old.Name, "stale-"+newID())
	stale.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	stale.ResourceVersion = "1"
	shard := productNamespaceShardForTest(stale.UID)
	uid := mustProductUUID(t, old.UID)
	var generation int64
	require.NoError(t, raw.Query(
		"SELECT fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
		uid, shard,
	).Scan(&generation))
	applied, err := raw.Query(
		"UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='old-worker' "+
			"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
	).Bind(uid, shard, generation).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, raw.Query(
		"UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='' WHERE namespace_uid=? AND shard=?",
		uid, shard,
	).Exec())
	require.NoError(t, first.DeleteNamespace(ctx, old.UID))
	replacement := &datastore.Namespace{UID: newID(), Name: old.Name}
	require.NoError(t, second.CreateNamespace(ctx, replacement))
	require.NotEqual(t, old.UID, replacement.UID)

	err = scylla.ProductPartitionAuthorityCASForTest(ctx, first, stale, old.UID, generation, "old-worker", "create", "")
	require.Error(t, err)
	var persisted gocql.UUID
	err = raw.Query(
		"SELECT uid FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		uid, shard, stale.CreationTimestamp, mustProductUUID(t, stale.UID),
	).Scan(&persisted)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	var state string
	require.NoError(t, raw.Query(
		"SELECT namespace_state FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
		uid, shard,
	).Scan(&state))
	require.Equal(t, "RETIRED", state)
}
