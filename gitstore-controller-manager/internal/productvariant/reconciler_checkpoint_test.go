// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func applyVariantProjection(t *testing.T, store *checkpoint.DiskStore, source Variant) types.WorkItemKey {
	t.Helper()
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: source.Namespace, Name: source.Name}
	data, err := json.Marshal(map[string]string{"id": source.ID})
	require.NoError(t, err)
	require.NoError(t, store.Apply(t.Context(), checkpoint.DiskItem{Key: key, Version: source.ResourceVersion, Value: data}, false, false, "source-cursor"))
	return key
}

func drainFanout(t *testing.T, store *checkpoint.DiskStore) {
	t.Helper()
	for range 20 {
		more, err := store.ProcessFanout(t.Context())
		require.NoError(t, err)
		if !more {
			return
		}
	}
	t.Fatal("fan-out did not converge")
}

// A same-name replacement that lands while a bounded fan-out is in flight must
// not be reached through the previous incarnation's parent membership, and the
// old incarnation can no longer register derived indexes.
func TestReplacementDuringFanoutDoesNotInheritPreviousMembership(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	dependencies := NewDependencies(store)
	const members = checkpoint.DiskPageItems + 4
	var last Variant
	for i := range members {
		current := lifecycleVariantFixture()
		current.Name, current.ID = fmt.Sprintf("variant-%04d", i), fmt.Sprintf("opaque-%04d", i)
		applyVariantProjection(t, store, current)
		require.NoError(t, dependencies.Record(t.Context(), current))
		last = current
	}
	require.NoError(t, dependencies.Change(t.Context(), nil, &Parent{Namespace: "shop", Name: "shirt", ID: "opaque-product"}))
	more, err := store.ProcessFanout(t.Context())
	require.NoError(t, err)
	require.True(t, more)

	replacement := last
	replacement.ID, replacement.ResourceVersion, replacement.ProductRefName, replacement.BoundProductID = "opaque-replacement", "9", "other-shirt", "other-product"
	key := applyVariantProjection(t, store, replacement)
	require.ErrorIs(t, dependencies.Record(t.Context(), last), types.ErrConflict,
		"the replaced incarnation registered membership on its replacement")
	require.NoError(t, dependencies.Record(t.Context(), replacement))
	drainFanout(t, store)

	seen := map[string]bool{}
	for {
		pending, err := store.Pending(t.Context(), "", checkpoint.DiskPageItems)
		require.NoError(t, err)
		if len(pending) == 0 {
			break
		}
		for _, work := range pending {
			seen[work.Key.Name] = true
			ok, err := store.Acknowledge(t.Context(), work.Key, work.Token)
			require.NoError(t, err)
			require.True(t, ok)
		}
	}
	require.Len(t, seen, members-1)
	require.False(t, seen[key.Name], "fan-out for the old parent reached the replacement")
}

// Finalization of a replaced incarnation completes only the observed UID and
// version. Once the API reports the original gone, the obligation closes
// without touching the same-name replacement.
func TestFinalizationOfReplacedIncarnationNeverCompletesTheReplacement(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	original := PricingMetadata{ID: "opaque-original", Namespace: "shop", Name: "blue", ResourceVersion: "7", Terminating: true}
	replacement := PricingMetadata{ID: "opaque-replacement", Namespace: "shop", Name: "blue", ResourceVersion: "8"}
	originalGone := false
	reader := &pricingMetadataReaderFixture{byID: func(_ context.Context, _, id string) (*PricingMetadata, error) {
		switch {
		case id == replacement.ID:
			return &replacement, nil
		case originalGone:
			return nil, nil
		}
		return &original, nil
	}}
	completion := &variantCompletionFixture{err: types.ErrConflict}
	writer := &pricingStatusClientFixture{}
	reconciler, err := NewPricingReconciler(store, reader, writer, nil)
	require.NoError(t, err)
	reconciler.WithCompletion(completion)
	key, err := pricingWorkKey(original)
	require.NoError(t, err)

	require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key), "a conflicting completion must retain the obligation")
	require.Equal(t, 1, completion.calls)
	require.Equal(t, original.ID, completion.id)
	require.Equal(t, original.ResourceVersion, completion.version)

	originalGone = true
	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), key))
	require.Equal(t, 1, completion.calls, "completion was reissued after the original disappeared")
	require.Zero(t, writer.calls, "finalization wrote pricing status to the replacement")
}

// Quarantine and retry state belong to one checkpoint; rediscovery by a sweep
// or by name work must not renew them, and an independent checkpoint is
// unaffected.
func TestQuarantineAndRetriesStayIndependentAcrossCheckpointsAndRediscovery(t *testing.T) {
	dirs := []string{t.TempDir(), t.TempDir()}
	stores := make([]*checkpoint.DiskStore, len(dirs))
	for i, dir := range dirs {
		stores[i] = openPricingSweepStore(t, dir)
		defer func() { _ = stores[i].Close() }()
	}
	metadata := PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
	key, err := pricingWorkKey(metadata)
	require.NoError(t, err)
	for _, store := range stores {
		require.NoError(t, store.Enqueue(t.Context(), key))
	}
	schedule, err := stores[0].WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	ok, err := stores[0].DeferWork(t.Context(), key, schedule.Token, time.Hour, "poisoned", 5)
	require.NoError(t, err)
	require.True(t, ok)
	quarantined, err := stores[0].WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.False(t, quarantined.QuarantinedAt.IsZero())

	sweep, err := NewPricingSweep(stores[0], &pricingSweepSourceFixture{variants: func(context.Context, string, string, int) (PricingMetadataPage, error) {
		return PricingMetadataPage{Items: []PricingMetadata{metadata}}, nil
	}})
	require.NoError(t, err)
	for range 2 {
		_, err = sweep.Advance(t.Context())
		require.NoError(t, err)
	}
	require.NoError(t, stores[0].EnsureEnqueued(t.Context(), key))
	retained, err := stores[0].WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, quarantined, retained, "rediscovery renewed quarantined work")

	other, err := stores[1].WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Zero(t, other.Attempts)
	require.True(t, other.QuarantinedAt.IsZero(), "quarantine leaked into an independent checkpoint")
	_, poison, err := stores[1].WorkCounts(t.Context())
	require.NoError(t, err)
	require.Zero(t, poison)

	require.NoError(t, stores[0].Close())
	reopened, err := checkpoint.OpenDiskStore(dirs[0], "ProductVariant")
	require.NoError(t, err)
	stores[0] = reopened
	after, err := reopened.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, quarantined, after, "restart changed durable quarantine")
	ready, err := reopened.Ready(t.Context(), 10)
	require.NoError(t, err)
	require.Empty(t, ready)

	// A new authored event renews quarantined work; that is the only revival path.
	require.NoError(t, reopened.Enqueue(t.Context(), key))
	renewed, err := reopened.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.True(t, renewed.QuarantinedAt.IsZero())
}

// The pending-work high-water bound is shared with unrelated work across many
// sweep pages: it is never exceeded, refusal leaves the cursor and unrelated
// work intact, and acknowledging swept work lets the same page publish.
func TestSweepHighWaterHoldsUnderInterleavedUnrelatedWorkAcrossPages(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	const limit, pageSize = 600, 250
	page := func(prefix string, n int) PricingMetadataPage {
		items := make([]PricingMetadata, n)
		for i := range items {
			items[i] = PricingMetadata{ID: fmt.Sprintf("%s-%d", prefix, i), Namespace: "shop", Name: fmt.Sprintf("v-%d", i), ResourceVersion: "1"}
		}
		return PricingMetadataPage{Items: items, EndCursor: prefix, HasNextPage: prefix != "p3"}
	}
	source := &pricingSweepSourceFixture{variants: func(_ context.Context, _, after string, _ int) (PricingMetadataPage, error) {
		switch after {
		case "":
			return page("p1", pageSize), nil
		case "p1":
			return page("p2", pageSize), nil
		}
		return page("p3", pageSize), nil
	}}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	sweep.maximumPending = limit
	_, err = sweep.Advance(t.Context()) // namespace
	require.NoError(t, err)
	unrelated := make([]types.WorkItemKey, 100)
	for i := range unrelated {
		unrelated[i] = types.WorkItemKey{Kind: "ProductVariant", Namespace: "other", Name: fmt.Sprintf("n-%d", i)}
		require.NoError(t, store.Enqueue(t.Context(), unrelated[i]))
	}
	for range 2 {
		_, err = sweep.Advance(t.Context())
		require.NoError(t, err)
	}
	pending, _, err := store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 600, pending)
	before, err := store.ReadHint(t.Context(), pricingSweepHint)
	require.NoError(t, err)
	_, err = sweep.Advance(t.Context())
	require.ErrorIs(t, err, checkpoint.ErrWorkBackpressure)
	after, err := store.ReadHint(t.Context(), pricingSweepHint)
	require.NoError(t, err)
	require.Equal(t, before, after)
	pending, _, err = store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 600, pending, "refused page leaked partial work past the high-water")

	drained := 0
	work, err := store.Pending(t.Context(), "", pageSize)
	require.NoError(t, err)
	for _, item := range work {
		ok, err := store.Acknowledge(t.Context(), item.Key, item.Token)
		require.NoError(t, err)
		require.True(t, ok)
		drained++
	}
	require.Equal(t, len(work), drained)
	_, err = sweep.Advance(t.Context())
	require.NoError(t, err, "draining work must let the refused page publish")
	pending, _, err = store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.LessOrEqual(t, pending, uint64(limit))
}

// The disk bound pauses intake without advancing the sweep cursor or partially
// publishing the page, and the retained backlog survives reopening.
func TestSweepDiskHighWaterRefusesWithoutAdvancingOrPartialPublish(t *testing.T) {
	dir := t.TempDir()
	store, err := checkpoint.OpenDiskStore(dir, "ProductVariant", checkpoint.WithDurableBounds(3, 0))
	require.NoError(t, err)
	defer func() { _ = store.Close() }()
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal"))
	items := make([]PricingMetadata, 4)
	for i := range items {
		items[i] = PricingMetadata{ID: fmt.Sprintf("opaque-%d", i), Namespace: "shop", Name: fmt.Sprintf("v-%d", i), ResourceVersion: "1"}
	}
	source := &pricingSweepSourceFixture{variants: func(context.Context, string, string, int) (PricingMetadataPage, error) {
		return PricingMetadataPage{Items: items}, nil
	}}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	_, err = sweep.Advance(t.Context())
	require.NoError(t, err)
	before, err := store.ReadHint(t.Context(), pricingSweepHint)
	require.NoError(t, err)
	_, err = sweep.Advance(t.Context())
	require.Error(t, err)
	require.True(t, errors.Is(err, checkpoint.ErrDurableBound) || errors.Is(err, checkpoint.ErrWorkBackpressure), "unexpected refusal: %v", err)
	after, err := store.ReadHint(t.Context(), pricingSweepHint)
	require.NoError(t, err)
	require.Equal(t, before, after)
	pending, _, err := store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.Zero(t, pending, "a refused page published partial work")
}

// Dispatch saturation defers every kind of pricing work without consuming
// retry budget, lookups or the durable obligations of unrelated work.
func TestDispatchSaturationRetainsInterleavedWorkWithoutSideEffects(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	for range cap(pricingWorkers) {
		pricingWorkers <- struct{}{}
	}
	released := false
	release := func() {
		if !released {
			released = true
			for range cap(pricingWorkers) {
				<-pricingWorkers
			}
		}
	}
	defer release()
	metadata := PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
	uidKey, err := pricingWorkKey(metadata)
	require.NoError(t, err)
	nameKey := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}
	keys := []types.WorkItemKey{uidKey, nameKey, PricingSweepWorkKey()}
	for _, key := range keys {
		require.NoError(t, store.Enqueue(t.Context(), key))
	}
	lookups := 0
	reader := &pricingMetadataReaderFixture{byID: func(context.Context, string, string) (*PricingMetadata, error) {
		lookups++
		return &metadata, nil
	}}
	writer := &pricingStatusClientFixture{}
	sweepSource := &pricingSweepSourceFixture{}
	sweep, err := NewPricingSweep(store, sweepSource)
	require.NoError(t, err)
	reconciler, err := NewPricingReconciler(store, reader, writer, sweep)
	require.NoError(t, err)
	for _, key := range keys {
		require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key))
	}
	require.Zero(t, lookups)
	require.Zero(t, writer.calls)
	require.Zero(t, sweepSource.namespaceCalls)
	pending, poison, err := store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, len(keys), pending)
	require.Zero(t, poison)

	release()
	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), uidKey))
	require.Equal(t, 1, writer.calls)
}
