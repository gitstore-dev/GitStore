// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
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

func TestProductVariantNativePagesHydrateOnlyReturnedSources(t *testing.T) {
	store, scope, expected := nativeVariantPageFixture(t, 8)
	page, err := scylla.ReadProductVariantSourcePageForTest(t.Context(), store, scope, datastore.PageParams{First: 3})
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	require.True(t, page.HasNext)
	for index, item := range page.Items {
		require.Equal(t, expected[index], item.UID)
		require.Len(t, item.Body, 16<<10)
		require.Equal(t, scope.NamespaceUID, item.TranslationTargetSource.NamespaceUID)
		require.Equal(t, "not-created-yet", item.ProductRefName)
	}
	second, err := scylla.ReadProductVariantSourcePageForTest(t.Context(), store, scope, datastore.PageParams{First: 3, After: page.NextCursor})
	require.NoError(t, err)
	require.Len(t, second.Items, 3)
	for index, item := range second.Items {
		require.Equal(t, expected[index+3], item.UID)
	}
	// The extra source is discovery only: malformed authored data there cannot
	// cause a full-image lookup until the next page actually returns that source.
	all, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 8})
	require.NoError(t, err)
	extra := all.Items[3]
	session := newRawSession(t)
	require.NoError(t, session.Query(`UPDATE product_variants_by_key SET spec=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		"{", scope.Namespace, extra.CreationTimestamp, gocql.UUID(uuid.MustParse(extra.UID))).Exec())
	page, err = scylla.ReadProductVariantSourcePageForTest(t.Context(), store, scope, datastore.PageParams{First: 3})
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	second, err = scylla.ReadProductVariantSourcePageForTest(t.Context(), store, scope, datastore.PageParams{First: 3, After: page.NextCursor})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, second)
}

func TestProductVariantNativePagesRequireQualifiedSource(t *testing.T) {
	store, scope, _ := nativeVariantPageFixture(t, 1)
	session := newRawSession(t)
	page, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	item := page.Items[0]
	proof := `{"NamespaceUID":"` + scope.NamespaceUID + `","WriteToken":"frozen"}`
	for _, test := range []struct {
		name, column string
		value        any
	}{
		{"unknown kind", "kind", "Other"},
		{"null kind", "kind", nil},
		{"unknown API version", "api_version", "catalog.gitstore.dev/future"},
		{"null API version", "api_version", nil},
		{"unknown retirement", "translation_retired", nil},
		{"retired", "translation_retired", true},
		{"malformed identity", "translation_source_identity", "{"},
		{"empty token", "translation_source_identity", `{"NamespaceUID":"` + scope.NamespaceUID + `"}`},
		{"canceled identity", "translation_source_identity", strings.TrimSuffix(proof, "}") + `,"Canceled":true}`},
		{"invalidated identity", "translation_source_identity", strings.TrimSuffix(proof, "}") + `,"Invalidated":true}`},
		{"foreign identity", "translation_source_identity", strings.Replace(proof, scope.NamespaceUID, uuid.NewString(), 1)},
		{"oversized identity", "translation_source_identity", strings.TrimSuffix(proof, "}") + `,"extra":"` + strings.Repeat("x", 4096) + `"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET `+test.column+`=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				test.value, scope.Namespace, item.CreationTimestamp, gocql.UUID(uuid.MustParse(item.UID))).Exec())
			defer func() {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key
					SET kind=?,api_version=?,translation_retired=?,translation_source_identity=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"ProductVariant", "catalog.gitstore.dev/v1beta1", false, proof,
					scope.Namespace, item.CreationTimestamp, gocql.UUID(uuid.MustParse(item.UID))).Exec())
			}()
			metadata, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Nil(t, metadata)
			sources, err := scylla.ReadProductVariantSourcePageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Nil(t, sources)
		})
	}
	page, err = scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, page.Items, 1, "restored authority must be discoverable without repair writes")
}

func TestProductVariantNativePagesVerifyMembershipAndLookahead(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	for _, kind := range []string{"metadata", "parent-name", "product-uid", "pending"} {
		t.Run(kind, func(t *testing.T) {
			scope := datastore.ProductVariantCursorScope{Namespace: "page-" + uuid.NewString(), NamespaceUID: uuid.NewString(), Kind: kind}
			parentName, parentUID := "not-created-yet", uuid.NewString()
			if kind == "parent-name" {
				scope.Parent = parentName
			}
			if kind == "product-uid" {
				scope.Parent = parentUID
			}
			uid := uuid.New()
			created := time.Now().UTC().Truncate(time.Millisecond)
			bucket := scylla.VariantDiscoveryBucketForTest(scope, gocql.UUID(uid))
			column := map[string]string{"metadata": "namespace_bucket", "parent-name": "parent_name_bucket", "product-uid": "parent_uid_bucket", "pending": "pending_bucket"}[kind]
			owner := `[{"kind":"Product","uid":"` + parentUID + `","blockOwnerDeletion":true}]`
			proof := `{"NamespaceUID":"` + scope.NamespaceUID + `","WriteToken":"frozen"}`
			var intent any
			var fence any
			if kind == "pending" {
				raw, err := json.Marshal(datastore.ProductVariantMutationIntent{
					OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{Namespace: scope.Namespace, Name: "blue", UID: uid.String()},
					Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "7", NextResourceVersion: "8",
				})
				require.NoError(t, err)
				intent, fence = string(raw), "pending-token"
			}
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,product_ref_name,owner_references,translation_source_identity,`+column+`,mutation_intent,write_fence,spec,kind,api_version,translation_retired)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, scope.Namespace, gocql.UUID(uuid.MustParse(scope.NamespaceUID)), created,
				gocql.UUID(uid), "blue", "7", parentName, owner, proof, bucket, intent, fence,
				`{"productRef":{"name":"`+parentName+`"}}`, "ProductVariant", "catalog.gitstore.dev/v1beta1", false).Exec())
			page, err := scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, parentUID, page.Items[0].ResolvedProductUID)
			sources, err := scylla.ReadProductVariantSourcePageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
			require.NoError(t, err)
			require.Len(t, sources.Items, 1)
			require.Equal(t, uid.String(), sources.Items[0].UID)
			if kind != "pending" {
				pendingScope := scope
				pendingScope.Kind, pendingScope.Parent = "pending", ""
				pendingBucket := scylla.VariantDiscoveryBucketForTest(pendingScope, gocql.UUID(uid))
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET pending_bucket=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, pendingBucket, scope.Namespace, created, gocql.UUID(uid)).Exec())
				page, err = scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
				require.ErrorIs(t, err, datastore.ErrRepairRequired, "pending discovery without an intent is not valid authority")
				require.Nil(t, page)
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET pending_bucket=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, nil, scope.Namespace, created, gocql.UUID(uid)).Exec())
			}

			require.NoError(t, session.Query(`UPDATE product_variants_by_key SET namespace_uid=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				gocql.UUID(uuid.New()), scope.Namespace, created, gocql.UUID(uid)).Exec())
			page, err = scylla.ReadProductVariantMetadataPageForTest(t.Context(), store, scope, datastore.PageParams{First: 1})
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.Nil(t, page)
		})
	}
}
