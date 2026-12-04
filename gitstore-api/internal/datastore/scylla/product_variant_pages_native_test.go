// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func nativeVariantPageFixture(t *testing.T, count int) (datastore.Datastore, datastore.ProductVariantCursorScope, []string) {
	t.Helper()
	store := newTestStore(t)
	session := newRawSession(t)
	scope := datastore.ProductVariantCursorScope{Namespace: "page-" + uuid.NewString(), NamespaceUID: uuid.NewString(), Kind: "metadata"}
	created := time.Now().UTC().Truncate(time.Millisecond)
	oracle := "oracle-" + uuid.NewString()
	for index := range count {
		uid := uuid.New()
		if index%4 == 0 {
			uid = uuid.Must(uuid.NewUUID())
		}
		if index == 0 {
			uid = uuid.MustParse("00000001-0000-1000-8000-000000000001")
		}
		if index == 3 {
			uid = uuid.MustParse("00000000-0001-1000-8000-000000000001")
		}
		// Deliberate timestamp ties use the database's own UUID ordering as oracle.
		stamp := created.Add(time.Duration(index%3) * time.Millisecond)
		bucket := scylla.VariantDiscoveryBucketForTest(scope, gocql.UUID(uid))
		proof := `{"NamespaceUID":"` + scope.NamespaceUID + `","WriteToken":"frozen"}`
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
			(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
			translation_source_identity,namespace_bucket,spec,body,kind,api_version,translation_retired)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, scope.Namespace, gocql.UUID(uuid.MustParse(scope.NamespaceUID)), stamp,
			gocql.UUID(uid), "variant-"+uid.String(), "7", int64(3), "not-created-yet", proof, bucket,
			`{"productRef":{"name":"not-created-yet"},"foreign":"`+strings.Repeat("x", 16<<10)+`"}`, strings.Repeat("b", 16<<10),
			"ProductVariant", "catalog.gitstore.dev/v1beta1", false).Exec())
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
			(namespace,creation_timestamp,uid,name) VALUES (?,?,?,?)`, oracle, stamp, gocql.UUID(uid), uid.String()).Exec())
	}
	var expected []string
	iter := session.Query(`SELECT uid FROM product_variants_by_namespace WHERE namespace=?`, oracle).Iter()
	var uid gocql.UUID
	for iter.Scan(&uid) {
		expected = append(expected, uid.String())
	}
	require.NoError(t, iter.Close())
	return store, scope, expected
}

func TestProductVariantNativePagesResumeAndReverse(t *testing.T) {
	store, scope, expected := nativeVariantPageFixture(t, 13)
	var found []string
	after := ""
	for {
		page, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 3, After: after})
		require.NoError(t, err)
		require.LessOrEqual(t, len(page.Items), 3)
		for _, item := range page.Items {
			found = append(found, item.UID)
			require.Equal(t, "7", item.ResourceVersion)
			require.Equal(t, "not-created-yet", item.ProductRefName)
			require.NotEmpty(t, page.ItemCursors[item.UID])
		}
		if !page.HasNext {
			require.Empty(t, page.NextCursor)
			break
		}
		require.NotEmpty(t, page.NextCursor)
		after = page.NextCursor
	}
	require.Equal(t, expected, found)
	first, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 4})
	require.NoError(t, err)
	second, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 4, After: first.NextCursor})
	require.NoError(t, err)
	back, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{Last: 4, Before: second.PreviousCursor})
	require.NoError(t, err)
	for index, item := range back.Items {
		require.Equal(t, expected[index], item.UID)
	}
	require.Len(t, back.Items, 4)
	require.False(t, back.HasPrevious)
	require.True(t, back.HasNext)
	last, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{Last: 3})
	require.NoError(t, err)
	for index, item := range last.Items {
		require.Equal(t, expected[len(expected)-3+index], item.UID)
	}
	changed := scope
	changed.NamespaceUID = uuid.NewString()
	_, err = scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, changed, datastore.PageParams{First: 4, After: first.NextCursor})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	changed = scope
	changed.Kind, changed.Parent = "parent-name", "not-created-yet"
	_, err = scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, changed, datastore.PageParams{First: 4, After: first.NextCursor})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantNativePagesCapAndRejectCorruptLookahead(t *testing.T) {
	store, scope, _ := nativeVariantPageFixture(t, 260)
	session := newRawSession(t)
	page, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 10000})
	require.NoError(t, err)
	require.Len(t, page.Items, 250)
	require.True(t, page.HasNext)
	tail, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 250, After: page.NextCursor})
	require.NoError(t, err)
	require.Len(t, tail.Items, 10)
	require.False(t, tail.HasNext)
	corrupt := page.Items[1]
	require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_uid=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, gocql.UUID(uuid.New()),
		scope.Namespace, corrupt.CreationTimestamp, gocql.UUID(uuid.MustParse(corrupt.UID))).Exec())
	page, err = scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, page, "a corrupt lookahead cannot produce a positive continuation cursor")
}
