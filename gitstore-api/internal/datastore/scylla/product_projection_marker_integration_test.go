// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductFenceMarkerDoesNotBlockSweepOrMixedAudit(t *testing.T) {
	cfg, store, _, raw := newCoordinatedRepairStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "marker-audit-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	created := time.Now().UTC().Truncate(time.Millisecond)
	markerUID, productUID, collectionUID := gocql.TimeUUID(), gocql.TimeUUID(), gocql.TimeUUID()
	fence := fmt.Sprintf(`{"version":1,"namespaceUID":%q,"generation":1,"operation":%q,"state":"RETIRED"}`, namespace.UID, newID())
	require.NoError(t, raw.Query("INSERT INTO products_by_key (namespace,creation_timestamp,uid,product_canonical_fence) VALUES (?,?,?,?)",
		namespace.Name, created, markerUID, fence).Exec())
	require.NoError(t, raw.Query("INSERT INTO products_by_key (namespace,creation_timestamp,uid,name,resource_version) VALUES (?,?,?,?,?)",
		namespace.Name, created, productUID, "healthy-product", "1").Exec())
	require.NoError(t, raw.Query("INSERT INTO collections_by_namespace (namespace,creation_timestamp,uid,name,resource_version) VALUES (?,?,?,?,?)",
		namespace.Name, created, collectionUID, "healthy-collection", "1").Exec())

	var page []byte
	var scanned []scylla.AuthoritativeResource
	for range 100 {
		rows, next, err := scylla.ReadProductListingSweepPageForTest(ctx, store, page)
		require.NoError(t, err)
		scanned = append(scanned, rows...)
		page = next
		if len(page) == 0 {
			break
		}
	}
	require.Empty(t, page, "listing sweep must finish")
	require.Len(t, scanned, 1)
	require.Equal(t, productUID.String(), scanned[0].UID)

	service, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	t.Cleanup(service.Close)
	plan, err := service.Audit(ctx)
	require.NoError(t, err)
	var productFound, collectionFound bool
	for _, finding := range plan.Findings {
		require.NotEqual(t, markerUID.String(), finding.UID)
		productFound = productFound || finding.UID == productUID.String()
		collectionFound = collectionFound || finding.UID == collectionUID.String()
	}
	require.True(t, productFound, "audit must retain the real Product")
	require.True(t, collectionFound, "audit must continue to other resource kinds")
	var retained string
	require.NoError(t, raw.Query("SELECT product_canonical_fence FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, created, markerUID).Scan(&retained))
	require.Equal(t, fence, retained)

	require.NoError(t, raw.Query("UPDATE products_by_key SET body=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		"unexpected payload", namespace.Name, created, markerUID).Exec())
	_, err = service.Audit(ctx)
	require.ErrorContains(t, err, "missing kind, uid, name, version, or creation timestamp")
}
