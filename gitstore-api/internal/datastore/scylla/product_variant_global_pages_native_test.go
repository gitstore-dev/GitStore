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
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func nativeGlobalVariantPageFixture(t *testing.T) (datastore.Datastore, []string, []*datastore.ProductVariantMetadata) {
	t.Helper()
	store := newTestStore(t)
	session := newRawSession(t)
	scope := datastore.ProductVariantCursorScope{Kind: "metadata"}
	created := time.Now().UTC().Truncate(time.Millisecond)
	oracle := "oracle-" + uuid.NewString()
	var rows []*datastore.ProductVariantMetadata
	for namespaceIndex := range 3 {
		namespaceUID, namespace := uuid.NewString(), "global-"+uuid.NewString()
		require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
			UID: namespaceUID, Name: namespace, ResourceVersion: "1", Generation: 1,
		}))
		for index := range 4 {
			uid := uuid.New()
			stamp := created.Add(time.Duration(index%2) * time.Millisecond)
			bucket := scylla.VariantDiscoveryBucketForTest(scope, gocql.UUID(uid))
			proof := `{"NamespaceUID":"` + namespaceUID + `","WriteToken":"frozen"}`
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
				translation_source_identity,global_bucket,spec,body,kind,api_version,translation_retired)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace, gocql.UUID(uuid.MustParse(namespaceUID)), stamp,
				gocql.UUID(uid), "blue", "7", int64(namespaceIndex+1), "not-created-yet", proof, bucket,
				`{"productRef":{"name":"not-created-yet"}}`, "body", "ProductVariant", "catalog.gitstore.dev/v1beta1", false).Exec())
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
				(namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)`, oracle, stamp, gocql.UUID(uid), uid.String()).Exec())
			rows = append(rows, &datastore.ProductVariantMetadata{UID: uid.String(), Namespace: namespace, CreationTimestamp: stamp})
		}
	}
	var expected []string
	iter := session.Query(`SELECT uid FROM product_variants_by_namespace WHERE namespace=?`, oracle).Iter()
	var uid gocql.UUID
	for iter.Scan(&uid) {
		expected = append(expected, uid.String())
	}
	require.NoError(t, iter.Close())
	return store, expected, rows
}

func TestProductVariantNativeGlobalPagesResumeAcrossNamespaces(t *testing.T) {
	store, expected, _ := nativeGlobalVariantPageFixture(t)
	scope := datastore.ProductVariantCursorScope{Kind: "metadata"}
	var found []string
	after := ""
	for {
		page, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 5, After: after})
		require.NoError(t, err)
		for _, item := range page.Items {
			found = append(found, item.UID)
			require.NotEmpty(t, item.Namespace)
		}
		if !page.HasNext {
			break
		}
		after = page.NextCursor
	}
	require.Equal(t, expected, found)
	sources, err := scylla.ReadProductVariantSourcePageForTest(t.Context(), store, scope, datastore.PageParams{First: 5})
	require.NoError(t, err)
	require.Len(t, sources.Items, 5)
	for index, item := range sources.Items {
		require.Equal(t, expected[index], item.UID)
		require.Equal(t, "body", item.Body)
	}
	second, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 5, After: sources.NextCursor})
	require.NoError(t, err)
	back, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{Last: 5, Before: second.PreviousCursor})
	require.NoError(t, err)
	require.Len(t, back.Items, 5)
	for index, item := range back.Items {
		require.Equal(t, expected[index], item.UID)
	}
	changed := datastore.ProductVariantCursorScope{Namespace: sources.Items[0].Namespace, NamespaceUID: sources.Items[0].TranslationTargetSource.NamespaceUID, Kind: "metadata"}
	_, err = scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, changed, datastore.PageParams{First: 5, After: sources.NextCursor})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantNativeGlobalPagesRejectNamespaceDrift(t *testing.T) {
	for _, state := range []string{"missing namespace", "replacement namespace", "uncommitted namespace", "wrong namespace name"} {
		t.Run(state, func(t *testing.T) {
			store, _, rows := nativeGlobalVariantPageFixture(t)
			session := newRawSession(t)
			row := rows[0]
			namespace, err := store.GetNamespaceByName(t.Context(), row.Namespace)
			require.NoError(t, err)
			switch state {
			case "missing namespace":
				require.NoError(t, session.Query(`DELETE FROM namespaces_by_name WHERE name=?`, row.Namespace).Exec())
			case "replacement namespace":
				replacement := uuid.New()
				require.NoError(t, session.Query(`INSERT INTO namespaces_by_uid (uid,name,resource_version) VALUES (?,?,?)`,
					gocql.UUID(replacement), row.Namespace, "1").Exec())
				require.NoError(t, session.Query(`UPDATE namespaces_by_name SET uid=? WHERE name=?`, gocql.UUID(replacement), row.Namespace).Exec())
			case "uncommitted namespace":
				require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET watch_committed=false WHERE uid=?`,
					gocql.UUID(uuid.MustParse(namespace.UID))).Exec())
			case "wrong namespace name":
				require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET name=? WHERE uid=?`, "another",
					gocql.UUID(uuid.MustParse(namespace.UID))).Exec())
			}
			page, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, datastore.ProductVariantCursorScope{Kind: "metadata"}, datastore.PageParams{First: 1})
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Nil(t, page, "unknown incarnation in any lookahead cannot produce a complete global page")
		})
	}
}
