// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"fmt"
	"hash/fnv"
	"sort"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestScyllaProductListingReadsNamespaceUIDAuthorityAcrossAllShards(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespaceUID := gocql.UUID(uuid.New())
	namespace := "authority-list-" + newID()[:8]
	created := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	for shard := int8(0); shard < 64; shard++ {
		require.NoError(t, session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace_state='ACTIVE', fence_generation=1
			 WHERE namespace_uid=? AND shard=?`,
		).Bind(namespaceUID, shard).Exec())
	}

	type expectedProduct struct {
		uid  uuid.UUID
		name string
	}
	expected := make([]expectedProduct, 0, 64)
	for shard := int8(0); shard < 64; shard++ {
		var uid uuid.UUID
		for candidate := 0; ; candidate++ {
			uid = uuid.New()
			hash := fnv.New32a()
			_, _ = hash.Write([]byte(uid.String()))
			if int8(hash.Sum32()%64) == shard {
				break
			}
			require.Less(t, candidate, 10000, "failed to find a Product UID for shard %d", shard)
		}
		name := fmt.Sprintf("product-%02d", shard)
		applied, err := session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace=?,name=?,api_version=?,kind=?,generation=?,resource_version=?,body=?
			 WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?
			 IF namespace_state='ACTIVE'`,
		).Bind(namespace, name, "catalog.gitstore.dev/v1beta1", "Product", int64(1), "1", name,
			namespaceUID, shard, created, gocql.UUID(uid)).MapScanCAS(make(map[string]interface{}))
		require.NoError(t, err)
		require.True(t, applied)
		expected = append(expected, expectedProduct{uid: uid, name: name})
	}
	sort.Slice(expected, func(i, j int) bool { return expected[i].uid.String() > expected[j].uid.String() })

	seen := make(map[string]bool, len(expected))
	actual := make([]string, 0, len(expected))
	cursor := ""
	for {
		page, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{
			First: 17, After: cursor, NamespaceUID: namespaceUID.String(),
		})
		require.NoError(t, err)
		for _, product := range page.Items {
			require.False(t, seen[product.UID], "duplicate Product %s", product.UID)
			require.Equal(t, namespaceUID.String(), product.NamespaceUID)
			seen[product.UID] = true
			actual = append(actual, product.UID)
		}
		if !page.HasNext {
			break
		}
		require.NotEmpty(t, page.Items)
		cursor = productCursor(page.Items[len(page.Items)-1])
	}

	require.Len(t, seen, len(expected))
	for _, product := range expected {
		require.True(t, seen[product.uid.String()], "missing Product %s", product.uid)
	}
	expectedUIDs := make([]string, len(expected))
	for i, product := range expected {
		expectedUIDs[i] = product.uid.String()
	}
	require.Equal(t, expectedUIDs, actual, "listing must preserve timestamp/UID ordering")
}

func TestScyllaProductListingRejectsIncompleteNamespaceFences(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespaceUID := gocql.UUID(uuid.New())
	namespace := "authority-incomplete-" + newID()[:8]
	for shard := int8(0); shard < 63; shard++ {
		require.NoError(t, session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace_state='ACTIVE', fence_generation=1
			 WHERE namespace_uid=? AND shard=?`,
		).Bind(namespaceUID, shard).Exec())
	}

	_, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{
		First: 1, NamespaceUID: namespaceUID.String(),
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestScyllaProductListingRejectsInconsistentNamespaceFenceGenerations(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespaceUID := gocql.UUID(uuid.New())
	namespace := "authority-generation-" + newID()[:8]
	for shard := int8(0); shard < 64; shard++ {
		generation := int64(1)
		if shard == 63 {
			generation = 2
		}
		require.NoError(t, session.Query(
			`UPDATE products_by_namespace_uid_shard
			 SET namespace_state='ACTIVE', fence_generation=?
			 WHERE namespace_uid=? AND shard=?`,
		).Bind(generation, namespaceUID, shard).Exec())
	}

	_, err := store.ListProducts(t.Context(), namespace, datastore.PageParams{
		First: 1, NamespaceUID: namespaceUID.String(),
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}
