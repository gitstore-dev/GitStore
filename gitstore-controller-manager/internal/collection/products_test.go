// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package collection

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

func productItem(t *testing.T, p categorytaxonomy.Product) checkpoint.DiskItem {
	t.Helper()
	data, err := json.Marshal(p)
	require.NoError(t, err)
	return checkpoint.DiskItem{
		Key: types.WorkItemKey{Kind: "Product", Namespace: p.Namespace, Name: p.Name}, Version: p.ResourceVersion, Value: data,
		Indexes:        []string{NamespaceIndex(p.Namespace)},
		Related:        ProductRelatedKeys(p),
		RelatedVersion: ProductRelatedVersion(p),
	}
}

func openProducts(t *testing.T, dir string, products ...categorytaxonomy.Product) *checkpoint.DiskStore {
	t.Helper()
	store, err := checkpoint.OpenDiskStore(dir, "Product")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	items := make([]checkpoint.DiskItem, 0, len(products))
	for _, p := range products {
		items = append(items, productItem(t, p))
	}
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, items))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "rwv1:test:1"))
	return store
}

// testUID is a stable opaque Relay global ID per name, as the API serves it.
func testUID(name string) string {
	return globalID("Product", uuid.NewSHA1(uuid.NameSpaceOID, []byte(name)).String())
}

func testProduct(namespace, name string, labels map[string]string) categorytaxonomy.Product {
	return categorytaxonomy.Product{UID: testUID(name), Namespace: namespace, Name: name, ResourceVersion: "1", Labels: labels}
}

func synced() bool        { return true }
func notRecovering() bool { return false }

func TestDiskProductsVisitsOnlyTheNamespaceAcrossPages(t *testing.T) {
	var products []categorytaxonomy.Product
	for i := range 250 {
		products = append(products, testProduct("shop", fmt.Sprintf("p%03d", i), map[string]string{"tier": "gold"}))
	}
	products = append(products, testProduct("other", "elsewhere", map[string]string{"tier": "gold"}))
	terminating := testProduct("shop", "going", map[string]string{"tier": "gold"})
	now := time.Now()
	terminating.DeletionTimestamp = &now
	products = append(products, terminating)

	source := DiskProducts{Store: openProducts(t, t.TempDir(), products...), Synced: synced, Recovering: notRecovering}
	selector := &Selector{MatchLabels: map[string]string{"tier": "gold"}}
	var matched, terminatingSeen int
	require.NoError(t, source.VisitProducts(t.Context(), "shop", func(_ string, labels map[string]string, term bool) error {
		if term {
			terminatingSeen++
		} else if selector.Matches(labels) {
			matched++
		}
		return nil
	}))
	require.Equal(t, 250, matched)
	require.Equal(t, 1, terminatingSeen)
}

func TestDiskProductsRefusesPartialObservation(t *testing.T) {
	store := openProducts(t, t.TempDir(), testProduct("shop", "a", nil))
	visit := func(string, map[string]string, bool) error { return nil }

	err := DiskProducts{Store: store, Synced: func() bool { return false }, Recovering: notRecovering}.VisitProducts(t.Context(), "shop", visit)
	require.ErrorIs(t, err, checkpoint.ErrSnapshotInProgress)

	err = DiskProducts{Store: store, Synced: synced, Recovering: func() bool { return true }}.VisitProducts(t.Context(), "shop", visit)
	require.ErrorIs(t, err, checkpoint.ErrSnapshotInProgress)

	// Recovery starting mid-scan discards the result instead of publishing it.
	calls := 0
	err = DiskProducts{Store: store, Synced: synced, Recovering: func() bool { calls++; return calls > 1 }}.VisitProducts(t.Context(), "shop", visit)
	require.ErrorIs(t, err, checkpoint.ErrSnapshotInProgress)
}

func TestProductRelatedVersionTracksOnlyMembershipInputs(t *testing.T) {
	base := testProduct("shop", "a", map[string]string{"tier": "gold", "color": "red"})
	same := base
	same.ResourceVersion, same.Generation, same.Revision = "9", 4, "abc"
	same.CategoryRefName = "shoes"
	require.Equal(t, ProductRelatedVersion(base), ProductRelatedVersion(same), "unrelated changes must not fan out")

	relabeled := base
	relabeled.Labels = map[string]string{"tier": "silver", "color": "red"}
	require.NotEqual(t, ProductRelatedVersion(base), ProductRelatedVersion(relabeled))

	deleting := base
	now := time.Now()
	deleting.DeletionTimestamp = &now
	require.NotEqual(t, ProductRelatedVersion(base), ProductRelatedVersion(deleting))

	foreground := base
	foreground.Finalizers = []string{foregroundDeletionFinalizer}
	require.NotEqual(t, ProductRelatedVersion(base), ProductRelatedVersion(foreground))

	replaced := base
	replaced.UID = "replacement"
	require.NotEqual(t, ProductRelatedVersion(base), ProductRelatedVersion(replaced))
}

// A Product label change must leave a durable invalidation that survives a
// restart before it is processed, and an unrelated update must leave none.
func TestProductChangeLeavesDurableInvalidationAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	product := testProduct("shop", "a", map[string]string{"tier": "gold"})
	store := openProducts(t, dir, product)
	pending, err := store.RelatedPending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 2, "one related key per label key plus the negative-selector key")
	for _, work := range pending {
		ok, err := store.AcknowledgeRelated(t.Context(), work.Key, work.Token)
		require.NoError(t, err)
		require.True(t, ok)
	}

	unrelated := product
	unrelated.ResourceVersion = "2"
	require.NoError(t, store.Apply(t.Context(), productItem(t, unrelated), false, true, "rwv1:test:2"))
	pending, err = store.RelatedPending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Empty(t, pending)

	relabeled := product
	relabeled.ResourceVersion, relabeled.Labels = "3", map[string]string{"tier": "silver"}
	require.NoError(t, store.Apply(t.Context(), productItem(t, relabeled), false, true, "rwv1:test:3"))
	require.NoError(t, store.Close())

	store, err = checkpoint.OpenDiskStore(dir, "Product")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	pending, err = store.RelatedPending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 2, "invalidation must survive restart")
}

// Deleting a Product must invalidate the Collections of its namespace too.
func TestProductDeleteInvalidatesCollections(t *testing.T) {
	product := testProduct("shop", "a", map[string]string{"tier": "gold"})
	store := openProducts(t, t.TempDir(), product)
	pending, err := store.RelatedPending(t.Context(), "", 10)
	require.NoError(t, err)
	for _, work := range pending {
		_, err := store.AcknowledgeRelated(t.Context(), work.Key, work.Token)
		require.NoError(t, err)
	}
	require.NoError(t, store.Apply(t.Context(), productItem(t, product), true, true, "rwv1:test:2"))
	pending, err = store.RelatedPending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)
}

// A namespace fan-out is bounded per page, durable, and requeues every
// Collection of the namespace (and only that namespace) even when interrupted.
func TestNamespaceFanoutQueuesEveryCollectionAfterInterruption(t *testing.T) {
	dir := t.TempDir()
	store, err := checkpoint.OpenDiskStore(dir, Kind)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	var items []checkpoint.DiskItem
	want := map[string]bool{}
	for i := range 600 {
		name := fmt.Sprintf("c%03d", i)
		want[name] = true
		items = append(items, collectionItem(t, "shop", name))
	}
	items = append(items, collectionItem(t, "other", "untouched"))
	for start := 0; start < len(items); start += 100 {
		require.NoError(t, store.PutSnapshotPage(t.Context(), generation, items[start:min(start+100, len(items))]))
	}
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "rwv1:test:1"))
	drainReady(t, store)

	require.NoError(t, store.RequestCoalescedFanout(t.Context(), NamespaceIndex("shop")))
	processed, err := store.ProcessFanout(t.Context())
	require.NoError(t, err)
	require.True(t, processed)
	queued := map[string]bool{}
	for _, work := range drainReady(t, store) {
		queued[work.Key.Name] = true
	}
	require.NoError(t, store.Close()) // interrupted after one bounded page
	require.Less(t, len(queued), len(want), "a fan-out page must be bounded")

	store, err = checkpoint.OpenDiskStore(dir, Kind)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	for range 20 {
		more, err := store.ProcessFanout(t.Context())
		require.NoError(t, err)
		if !more {
			break
		}
	}
	for _, work := range drainReady(t, store) {
		require.Equal(t, "shop", work.Key.Namespace)
		queued[work.Key.Name] = true
	}
	require.Equal(t, want, queued)
}

func collectionItem(t *testing.T, namespace, name string) checkpoint.DiskItem {
	t.Helper()
	resource := Resource{Kind: APIKind, Metadata: Metadata{UID: testUID(name), Namespace: namespace, Name: name, ResourceVersion: "1", Generation: 1}}
	data, err := json.Marshal(resource)
	require.NoError(t, err)
	return checkpoint.DiskItem{Key: resource.Key(), Version: "1", Value: data, Indexes: []string{NamespaceIndex(namespace)}}
}

func drainReady(t *testing.T, store *checkpoint.DiskStore) []checkpoint.DiskWork {
	t.Helper()
	var all []checkpoint.DiskWork
	ctx := context.Background()
	for {
		ready, err := store.Ready(ctx, 64)
		require.NoError(t, err)
		if len(ready) == 0 {
			return all
		}
		all = append(all, ready...)
		for _, work := range ready {
			_, err := store.Acknowledge(ctx, work.Key, work.Token)
			require.NoError(t, err)
		}
	}
}
