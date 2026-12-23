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
	require.NoError(t, session.Query(`CREATE TABLE IF NOT EXISTS product_variant_page_test_order
		(scope text, creation_timestamp timestamp, uid uuid, PRIMARY KEY ((scope),creation_timestamp,uid))
		WITH CLUSTERING ORDER BY (creation_timestamp DESC,uid DESC)`).Exec())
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
		var retired *bool
		if index%2 == 0 {
			live := false
			retired = &live
		}
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
			(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,
			translation_source_identity,namespace_bucket,spec,body,kind,api_version,translation_retired)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, scope.Namespace, gocql.UUID(uuid.MustParse(scope.NamespaceUID)), stamp,
			gocql.UUID(uid), "variant-"+uid.String(), "7", int64(3), "not-created-yet", proof, bucket,
			`{"productRef":{"name":"not-created-yet"},"foreign":"`+strings.Repeat("x", 16<<10)+`"}`, strings.Repeat("b", 16<<10),
			"ProductVariant", "catalog.gitstore.dev/v1beta1", retired).Exec())
		require.NoError(t, session.Query(`INSERT INTO product_variant_page_test_order
			(scope,creation_timestamp,uid) VALUES (?,?,?)`, oracle, stamp, gocql.UUID(uid)).Exec())
	}
	var expected []string
	iter := session.Query(`SELECT uid FROM product_variant_page_test_order WHERE scope=?`, oracle).Iter()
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

func TestProductVariantNativeRetirementClosesDiscoveryBeforeUIDPublication(t *testing.T) {
	store, _, session := newIsolatedTestStores(t)
	namespace := "retirement-" + uuid.NewString()
	namespaceUID := uuid.NewString()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: namespaceUID, Name: namespace, ResourceVersion: "1",
	}))
	variant := newProductVariant(namespace, "shirt", "sku-"+uuid.NewString(), "parent")
	variant.ResourceVersion, variant.Generation = "1", 1
	require.NoError(t, store.CreateProductVariant(t.Context(), variant))
	uid := gocql.UUID(uuid.MustParse(variant.UID))
	scope := datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceUID, Kind: "parent-name", Parent: "parent"}
	bucket := scylla.VariantDiscoveryBucketForTest(scope, uid)
	var found gocql.UUID
	require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_parent_name
		WHERE parent_name_bucket=? AND creation_timestamp=? AND uid=? AND namespace=?`,
		bucket, variant.CreationTimestamp, uid, namespace).Scan(&found))
	restore := scylla.FailMutationAfterForTest(store, "publish-owned-variant-retirement")
	err := store.DeleteProductVariant(t.Context(), variant.UID)
	restore()
	require.NoError(t, err, "owned recovery proves the committed retirement")
	var retired bool
	var namespaceBucket, globalBucket, parentNameBucket, parentUIDBucket, pendingBucket *string
	require.NoError(t, session.Query(`SELECT translation_retired,namespace_bucket,global_bucket,parent_name_bucket,parent_uid_bucket,pending_bucket
		FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		namespace, variant.CreationTimestamp, uid).Scan(&retired, &namespaceBucket, &globalBucket, &parentNameBucket, &parentUIDBucket, &pendingBucket))
	require.True(t, retired, "delete failed before retirement CAS: %v", err)
	require.Nil(t, namespaceBucket)
	require.Nil(t, globalBucket)
	require.Nil(t, parentNameBucket)
	require.Nil(t, parentUIDBucket)
	require.Nil(t, pendingBucket)
	err = session.Query(`SELECT uid FROM product_variants_by_parent_name
		WHERE parent_name_bucket=? AND creation_timestamp=? AND uid=? AND namespace=?`,
		bucket, variant.CreationTimestamp, uid, namespace).Scan(&found)
	require.ErrorIs(t, err, gocql.ErrNotFound)
}

func TestProductVariantNativeParentPagesRespectUIDReplacement(t *testing.T) {
	store, _, session := newIsolatedTestStores(t)
	namespace := "parent-pages-" + uuid.NewString()
	namespaceUID := uuid.NewString()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: namespaceUID, Name: namespace, ResourceVersion: "1",
	}))
	oldParent, newParent := uuid.NewString(), uuid.NewString()
	variants := make([]*datastore.ProductVariant, 3)
	now := time.Now().UTC().Truncate(time.Millisecond)
	for index := range variants {
		variant := newProductVariant(namespace, "variant-"+uuid.NewString(), "", "parent")
		variant.ResourceVersion, variant.Generation = "1", 1
		variant.CreationTimestamp = now.Add(time.Duration(index) * time.Second)
		require.NoError(t, store.CreateProductVariant(t.Context(), variant))
		owner := oldParent
		if index == 2 {
			owner = newParent
		}
		// Seed UID-bound membership directly: this test covers page reads, and a
		// bound write needs a parent whose options resolve the variant's combination.
		uid := gocql.UUID(uuid.MustParse(variant.UID))
		bucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
			Namespace: namespace, NamespaceUID: namespaceUID, Kind: "product-uid", Parent: owner,
		}, uid)
		variant.OwnerReferences = []byte(`[{"kind":"Product","uid":"` + owner + `"}]`)
		require.NoError(t, session.Query(`UPDATE product_variants_by_key SET owner_references=?,parent_uid_bucket=?
			WHERE namespace=? AND creation_timestamp=? AND uid=?`, string(variant.OwnerReferences), bucket,
			namespace, variant.CreationTimestamp, uid).Exec())
		variants[index] = variant
	}
	pages := store.(datastore.ProductVariantPageStore)
	_, err := pages.ListProductVariantsByParentName(t.Context(), namespace, "parent", datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "unverified public reads must fail closed")
	parentScope := datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceUID, Kind: "parent-name", Parent: "parent"}
	oldScope := datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceUID, Kind: "product-uid", Parent: oldParent}
	newScope := datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceUID, Kind: "product-uid", Parent: newParent}
	first, err := scylla.ReadProductVariantPageForTest(t.Context(), store, parentScope, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.Equal(t, variants[2].UID, first.Items[0].UID)
	require.NotEmpty(t, first.NextCursor)
	next, err := scylla.ReadProductVariantPageForTest(t.Context(), store, parentScope, datastore.PageParams{First: 2, After: first.NextCursor})
	require.NoError(t, err)
	require.Len(t, next.Items, 2)
	require.Equal(t, []string{variants[1].UID, variants[0].UID}, []string{next.Items[0].UID, next.Items[1].UID})
	oldPage, err := scylla.ReadProductVariantPageForTest(t.Context(), store, oldScope, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, oldPage.Items, 1)
	require.Equal(t, variants[1].UID, oldPage.Items[0].UID)
	oldNext, err := scylla.ReadProductVariantPageForTest(t.Context(), store, oldScope, datastore.PageParams{First: 1, After: oldPage.NextCursor})
	require.NoError(t, err)
	require.Len(t, oldNext.Items, 1)
	require.Equal(t, variants[0].UID, oldNext.Items[0].UID)
	newPage, err := scylla.ReadProductVariantPageForTest(t.Context(), store, newScope, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, newPage.Items, 1)
	require.Equal(t, variants[2].UID, newPage.Items[0].UID)
	_, err = scylla.ReadProductVariantPageForTest(t.Context(), store, newScope, datastore.PageParams{First: 1, After: oldPage.NextCursor})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantNativeLiveClaimRequiresOwnedUnclosedState(t *testing.T) {
	store, _, session := newIsolatedTestStores(t)
	namespaceUID, uid := gocql.UUID(uuid.New()), gocql.UUID(uuid.New())
	operation, fence := uuid.NewString(), uuid.NewString()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	name := "claim-" + uuid.NewString()
	require.NoError(t, session.Query(`INSERT INTO product_variant_names_by_key
		(namespace,name,uid,creation_timestamp,operation_id,write_fence,claim_bucket) VALUES (?,?,?,?,?,?,?)`,
		namespaceUID.String(), name, uid, birth, operation, fence, scylla.ProductVariantClaimBucketForTest(uuid.UUID(uid))).Exec())
	check := func(retired bool, want string) {
		t.Helper()
		outcome, err := scylla.CheckProductVariantSourceClaimsForTest(t.Context(), store, namespaceUID, uid, name, birth, retired)
		require.NoError(t, err)
		require.Equal(t, want, outcome)
	}
	check(false, "CLAIM_MISMATCH")
	check(true, "CLAIM_UNRELEASED")
	require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET operation_id=? WHERE namespace=? AND name=?`,
		"pv-claim-owned/v1/"+operation, namespaceUID.String(), name).Exec())
	check(false, "MATCH")
	check(true, "CLAIM_UNRELEASED")
	require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET operation_id=? WHERE namespace=? AND name=?`,
		"pv-claim-closed/v1/"+operation, namespaceUID.String(), name).Exec())
	check(false, "CLAIM_MISMATCH")
	check(true, "MATCH")
	foreign := gocql.UUID(uuid.New())
	require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?,claim_bucket=? WHERE namespace=? AND name=?`,
		foreign, scylla.ProductVariantClaimBucketForTest(uuid.UUID(foreign)), namespaceUID.String(), name).Exec())
	check(true, "MATCH")
	require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET uid=?,claim_bucket=? WHERE namespace=? AND name=?`,
		uid, scylla.ProductVariantClaimBucketForTest(uuid.UUID(uid)), namespaceUID.String(), name).Exec())
	require.NoError(t, session.Query(`DROP MATERIALIZED VIEW product_variant_names_by_bucket`).Exec())
	require.NoError(t, session.AwaitSchemaAgreement(t.Context()))
	require.NoError(t, session.Query(`CREATE TABLE empty_names
		(namespace text,name text,claim_bucket text,PRIMARY KEY ((namespace),name))`).Exec())
	require.NoError(t, session.Query(`CREATE MATERIALIZED VIEW product_variant_names_by_bucket AS
		SELECT namespace,name,claim_bucket FROM empty_names WHERE namespace IS NOT NULL AND name IS NOT NULL AND claim_bucket IS NOT NULL
		PRIMARY KEY ((claim_bucket),namespace,name) WITH synchronous_updates=true`).Exec())
	require.NoError(t, session.AwaitSchemaAgreement(t.Context()))
	check(true, "CLAIM_VIEW_MISSING")
}

func TestProductVariantNativeCanceledClaimRequiresClosedAllocationAndView(t *testing.T) {
	store, _, session := newIsolatedTestStores(t)
	namespaceUID, uid := gocql.UUID(uuid.New()), gocql.UUID(uuid.New())
	operation, fence := uuid.NewString(), uuid.NewString()
	namespace, name := "canceled-"+uuid.NewString(), "claim-"+uuid.NewString()
	birth := time.Now().UTC().Truncate(time.Millisecond)
	owner := scylla.ProductVariantClaimOwnerForTest{
		VariantUID: uid.String(), CreationTimestamp: birth, OperationID: operation, WriteFence: fence,
	}
	require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
		VALUES (?,?,?,?,?,?,?)`, uid, namespace, birth, namespaceUID, name, operation, fence).Exec())
	require.NoError(t, session.Query(`INSERT INTO product_variant_names_by_key
		(namespace,name,uid,creation_timestamp,operation_id,write_fence,claim_bucket) VALUES (?,?,?,?,?,?,?)`,
		namespaceUID.String(), name, uid, birth, operation, fence, scylla.ProductVariantClaimBucketForTest(uuid.UUID(uid))).Exec())
	applied, err := scylla.SealProductVariantInitialSourceForTest(t.Context(), store, namespace, namespaceUID.String(), name, owner)
	require.NoError(t, err)
	require.True(t, applied)
	check := func(want string) {
		t.Helper()
		outcome, err := scylla.CheckProductVariantCanceledSourceForTest(t.Context(), store, namespace, uid, birth)
		require.NoError(t, err)
		require.Equal(t, want, outcome)
	}
	check("CLAIM_UNRELEASED")
	require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET operation_id=? WHERE namespace=? AND name=?`,
		"pv-claim-closed/v1/"+operation, namespaceUID.String(), name).Exec())
	check("CANCELED_MATCH")
	require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`,
		uuid.NewString(), uid).Exec())
	check("CLAIM_UNRELEASED")
	require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET initial_write_fence=? WHERE uid=?`, fence, uid).Exec())
	require.NoError(t, session.Query(`DROP MATERIALIZED VIEW product_variant_names_by_bucket`).Exec())
	require.NoError(t, session.AwaitSchemaAgreement(t.Context()))
	require.NoError(t, session.Query(`CREATE TABLE empty_names
		(namespace text,name text,claim_bucket text,PRIMARY KEY ((namespace),name))`).Exec())
	require.NoError(t, session.Query(`CREATE MATERIALIZED VIEW product_variant_names_by_bucket AS
		SELECT namespace,name,claim_bucket FROM empty_names WHERE namespace IS NOT NULL AND name IS NOT NULL AND claim_bucket IS NOT NULL
		PRIMARY KEY ((claim_bucket),namespace,name) WITH synchronous_updates=true`).Exec())
	require.NoError(t, session.AwaitSchemaAgreement(t.Context()))
	check("CLAIM_VIEW_MISSING")
}

func TestProductVariantNativeRecoveryCASMatchesNullFenceAndRejectsReservation(t *testing.T) {
	store, _, session := newIsolatedTestStores(t)
	namespace := "recovery-fence-" + uuid.NewString()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
	}))
	create := func() *datastore.ProductVariant {
		variant := newProductVariant(namespace, "variant-"+uuid.NewString(), "", "parent")
		variant.ResourceVersion, variant.Generation = "1", 1
		variant.Spec = []byte(`{"productRef":{"name":"parent"}}`)
		require.NoError(t, store.CreateProductVariant(t.Context(), variant))
		return variant
	}
	first := create()
	clear, err := scylla.SnapshotProductVariantSourceDiscoveryClearForTest(t.Context(), store, namespace, first.CreationTimestamp, first.UID)
	require.NoError(t, err)
	applied, err := clear()
	require.NoError(t, err)
	require.True(t, applied, "null write fence is a valid conditional source image")

	second := create()
	clear, err = scylla.SnapshotProductVariantSourceDiscoveryClearForTest(t.Context(), store, namespace, second.CreationTimestamp, second.UID)
	require.NoError(t, err)
	require.NoError(t, session.Query(`UPDATE product_variants_by_key SET write_fence=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, uuid.NewString(), namespace, second.CreationTimestamp,
		gocql.UUID(uuid.MustParse(second.UID))).Exec())
	applied, err = clear()
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, applied, "a newer fence must prevent stale discovery repair")
}

func TestProductVariantNativeLifecycleFailureReportsAuthority(t *testing.T) {
	store, _, _ := newIsolatedTestStores(t)
	namespace := "lifecycle-diagnostic-" + uuid.NewString()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
	}))
	variant := newProductVariant(namespace, "variant", "", "parent")
	variant.ResourceVersion, variant.Generation = "1", 1
	require.NoError(t, store.CreateProductVariant(t.Context(), variant))
	restore := scylla.FailMutationBeforeForTest(store, "publish-owned-variant-source")
	_, err := store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(
		t.Context(), variant.UID, variant.ResourceVersion, "", time.Now().UTC())
	restore()
	require.Error(t, err)
	require.ErrorContains(t, err, "product_variants_by_key")
	require.NotContains(t, err.Error(), "product_variants_by_namespace")
}
