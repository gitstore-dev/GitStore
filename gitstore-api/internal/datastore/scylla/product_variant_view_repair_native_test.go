// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

var variantDiscoveryViews = []struct{ view, column string }{
	{"product_variants_by_namespace_v2", "namespace_bucket"},
	{"product_variants_by_global", "global_bucket"},
	{"product_variants_by_parent_name", "parent_name_bucket"},
	{"product_variants_by_product_uid", "parent_uid_bucket"},
}

type variantViewFixture struct {
	store     datastore.Datastore
	session   *gocql.Session
	namespace string
	created   time.Time
	uid       string
}

func newVariantViewFixture(t *testing.T) *variantViewFixture {
	t.Helper()
	store, _, session := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "view-repair-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	parent := newProduct(namespace.Name, "parent")
	parent.ResourceVersion, parent.Generation = "1", 1
	parent.Spec = json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`)
	require.NoError(t, store.CreateProduct(ctx, parent))
	variant := newProductVariant(namespace.Name, "bound", "sku-"+uuid.NewString(), parent.Name)
	variant.ResourceVersion, variant.Generation = "1", 1
	variant.Spec = json.RawMessage(`{"sku":"` + variant.SKU + `","productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`)
	variant.OwnerReferences = json.RawMessage(`[{"uid":"` + parent.UID + `","kind":"Product","name":"parent","apiVersion":"catalog.gitstore.dev/v1beta1","blockOwnerDeletion":true}]`)
	require.NoError(t, store.CreateProductVariant(ctx, variant))
	stored, err := store.GetProductVariant(ctx, variant.UID)
	require.NoError(t, err)
	return &variantViewFixture{store: store, session: session, namespace: namespace.Name, created: stored.CreationTimestamp, uid: variant.UID}
}

// buckets returns the base row's five discovery buckets; nil means null.
func (f *variantViewFixture) buckets(t *testing.T) map[string]*string {
	t.Helper()
	var ns, global, parentName, parentUID, pending *string
	require.NoError(t, f.session.Query(`SELECT namespace_bucket,global_bucket,parent_name_bucket,parent_uid_bucket,pending_bucket
		FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		f.namespace, f.created, f.uid).WithContext(t.Context()).Scan(&ns, &global, &parentName, &parentUID, &pending))
	return map[string]*string{
		"namespace_bucket": ns, "global_bucket": global, "parent_name_bucket": parentName,
		"parent_uid_bucket": parentUID, "pending_bucket": pending,
	}
}

func (f *variantViewFixture) viewRow(t *testing.T, view, column, bucket string) bool {
	t.Helper()
	var found gocql.UUID
	err := f.session.Query(`SELECT uid FROM `+view+` WHERE `+column+`=? AND creation_timestamp=? AND uid=? AND namespace=?`,
		bucket, f.created, f.uid, f.namespace).WithContext(t.Context()).Consistency(gocql.Quorum).Scan(&found)
	if err == gocql.ErrNotFound {
		return false
	}
	require.NoError(t, err)
	return true
}

func (f *variantViewFixture) requireViews(t *testing.T, want bool) {
	t.Helper()
	buckets := f.buckets(t)
	for _, view := range variantDiscoveryViews {
		if !want && buckets[view.column] == nil {
			continue
		}
		require.NotNil(t, buckets[view.column], view.column)
		require.Equal(t, want, f.viewRow(t, view.view, view.column, *buckets[view.column]), view.view)
	}
}

// Nulling the discovery buckets removes every view row; the guarded rewrite
// restores the buckets and the managed views regenerate their rows. Neither
// path drops or recreates a view, and the scans report no false positive for
// the tombstones the toggle leaves behind.
func TestProductVariantNativeBucketToggleRegeneratesViewRows(t *testing.T) {
	f := newVariantViewFixture(t)
	ctx := t.Context()
	original := f.buckets(t)
	for column, bucket := range original {
		if column != "pending_bucket" {
			require.NotNil(t, bucket, column)
		}
	}
	require.Nil(t, original["pending_bucket"])
	f.requireViews(t, true)

	clear, err := scylla.SnapshotProductVariantSourceDiscoveryClearForTest(ctx, f.store, f.namespace, f.created, f.uid)
	require.NoError(t, err)
	applied, err := clear()
	require.NoError(t, err)
	require.True(t, applied)
	cleared := f.buckets(t)
	for column, bucket := range cleared {
		require.Nil(t, bucket, column)
	}
	for _, view := range variantDiscoveryViews {
		require.False(t, f.viewRow(t, view.view, view.column, *original[view.column]), "%s keeps a row after the null toggle", view.view)
	}

	require.NoError(t, scylla.RepairProductVariantSourceDiscoveryForTest(ctx, f.store, f.namespace, f.created, f.uid))
	require.Equal(t, original, f.buckets(t), "repair restores exactly the original buckets")
	f.requireViews(t, true)

	// Repeating the toggle over existing tombstones still regenerates.
	applied, err = clear()
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, scylla.RepairProductVariantSourceDiscoveryForTest(ctx, f.store, f.namespace, f.created, f.uid))
	f.requireViews(t, true)

	outcomes, err := scylla.CheckProductVariantProjectionEntriesForTest(ctx, f.store, f.namespace, f.created, f.uid)
	require.NoError(t, err)
	require.Equal(t, "MATCH", outcomes["forward"])
	for _, view := range variantDiscoveryViews {
		require.Equal(t, "MATCH", outcomes[view.view], view.view)
	}
}

// A view entry without a base row is classified SOURCE_MISSING on every reverse
// check, including after base-row repair of another variant. The adapter maps
// that outcome to a retained conflict, so coverage stays not ready; repair never
// deletes the entry. Managed views cannot be written, so the fixture replaces
// one view with a plain table holding the dangling entry.
func TestProductVariantNativeDanglingViewEntryStaysDetected(t *testing.T) {
	f := newVariantViewFixture(t)
	ctx := t.Context()
	require.NoError(t, f.session.Query(`DROP MATERIALIZED VIEW product_variants_by_global`).Exec())
	require.NoError(t, f.session.AwaitSchemaAgreement(ctx))
	require.NoError(t, f.session.Query(`CREATE TABLE product_variants_by_global (
		global_bucket text, creation_timestamp timestamp, uid uuid, namespace text,
		PRIMARY KEY ((global_bucket), creation_timestamp, uid, namespace))`).Exec())
	require.NoError(t, f.session.AwaitSchemaAgreement(ctx))
	orphan, bucket := uuid.New(), "orphan-bucket"
	created := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, f.session.Query(`INSERT INTO product_variants_by_global (global_bucket,creation_timestamp,uid,namespace)
		VALUES (?,?,?,?)`, bucket, created, gocql.UUID(orphan), f.namespace).Exec())

	check := func() string {
		t.Helper()
		outcome, err := scylla.CheckProductVariantProjectionReverseEntryForTest(ctx, f.store,
			"product_variants_by_global", f.namespace, created, orphan.String(), bucket)
		require.NoError(t, err)
		return outcome
	}
	require.Equal(t, "SOURCE_MISSING", check())
	// Base repair of a live variant neither clears nor masks the dangling entry.
	clear, err := scylla.SnapshotProductVariantSourceDiscoveryClearForTest(ctx, f.store, f.namespace, f.created, f.uid)
	require.NoError(t, err)
	_, err = clear()
	require.NoError(t, err)
	require.NoError(t, scylla.RepairProductVariantSourceDiscoveryForTest(ctx, f.store, f.namespace, f.created, f.uid))
	require.Equal(t, "SOURCE_MISSING", check())
	var count int
	require.NoError(t, f.session.Query(`SELECT COUNT(*) FROM product_variants_by_global WHERE global_bucket=?`, bucket).Scan(&count))
	require.Equal(t, 1, count, "repair must not delete the dangling entry")
}

// The private repair feed must not schedule work for the discovery-bucket
// rewrites repair itself performs, yet must still deliver ordinary writes that
// follow them on the same stream.
func TestRepairCDCNativeIgnoresBucketOnlyToggles(t *testing.T) {
	if os.Getenv("SCYLLA_TEST_TIER") != "full" {
		t.Skip("full native CDC tier includes the unchanged 30-second confidence window")
	}
	store, _, session := newIsolatedTestStores(t)
	source := store.(interface {
		VerifyRepairCDCSource(context.Context) (scylla.RepairCDCSourceMetadata, error)
		RunRepairCDC(context.Context, scylla.RepairCDCSink, scylla.RepairCDCProgressManager) error
	})
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	metadata, err := source.VerifyRepairCDCSource(ctx)
	require.NoError(t, err)
	checkpoints := store.(repair.Provider).RepairCheckpointStore()
	lease, ok, err := checkpoints.Acquire(ctx, "native-cdc-"+uuid.NewString(), "native", time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	state := &nativeRepairCDCState{store: checkpoints, lease: lease}
	sink := &nativeRepairCDCSink{state: state, namespace: "toggle-cdc-" + uuid.NewString(), delivered: make(chan scylla.RepairCDCChange, 32)}
	progress, err := scylla.NewRepairCDCProgressManager(metadata.Family, metadata.SourceID, metadata.SchemaVersion, metadata.Retention, sink, state, time.Now)
	require.NoError(t, err)
	require.NoError(t, progress.Seed(ctx, time.Now()))
	done := make(chan error, 1)
	runCtx, stop := context.WithCancel(ctx)
	go func() { defer close(done); done <- source.RunRepairCDC(runCtx, sink, progress) }()
	defer func() { stop(); <-done }()

	created := time.Now().UTC().Truncate(time.Millisecond)
	uid := gocql.UUID(uuid.New())
	exec := func(query string, values ...any) {
		t.Helper()
		require.NoError(t, session.Query(query, values...).WithContext(ctx).Exec())
	}
	key := []any{sink.namespace, created, uid}
	exec(`INSERT INTO product_variants_by_key (namespace,creation_timestamp,uid,name,resource_version,namespace_bucket,global_bucket)
		VALUES (?,?,?,?,?,?,?)`, sink.namespace, created, uid, "toggle", "1", "n0", "g0")
	exec(`UPDATE product_variants_by_key SET namespace_bucket=null,global_bucket=null,parent_name_bucket=null,parent_uid_bucket=null,pending_bucket=null
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, key...)
	exec(`UPDATE product_variants_by_key SET namespace_bucket=?,global_bucket=?,parent_name_bucket=?,parent_uid_bucket=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, append([]any{"n0", "g0", "p0", "u0"}, key...)...)
	exec(`UPDATE product_variants_by_key SET resource_version=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		append([]any{"2"}, key...)...)

	var delivered []scylla.RepairCDCChange
	for len(delivered) < 2 {
		select {
		case change := <-sink.delivered:
			require.Equal(t, uid.String(), change.UID)
			delivered = append(delivered, change)
		case err := <-done:
			t.Fatalf("native source stopped before delivery: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	// Same partition, same stream: the later write is delivered after the insert,
	// and nothing between them (the two bucket-only updates) was delivered.
	require.Equal(t, delivered[0].StreamID, delivered[1].StreamID)
	select {
	case extra := <-sink.delivered:
		t.Fatalf("bucket-only toggle was delivered as repair work: %+v", extra)
	case <-time.After(3 * time.Second):
	}
}
