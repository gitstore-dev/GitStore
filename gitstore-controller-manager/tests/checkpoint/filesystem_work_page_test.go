// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package checkpoint_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func TestDiskCompareIndexesPreservesProjectionCursorAndRetry(t *testing.T) {
	dir := t.TempDir()
	store, err := checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}
	item := checkpoint.DiskItem{Key: key, Version: "7", Value: json.RawMessage(`{"id":"opaque-a"}`)}
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{item}))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal"))
	schedule, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	changed, err := store.DeferWork(t.Context(), key, schedule.Token, time.Hour, "retained", 2)
	require.NoError(t, err)
	require.True(t, changed)
	schedule, err = store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	saved, found, _, err := store.Read(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	active := generation
	for _, mode := range []string{"stale-version", "replacement", "wrong-generation", "cancelled", "valid"} {
		expected, epoch, ctx := saved, active, t.Context()
		switch mode {
		case "stale-version":
			expected.Version = "6"
		case "replacement":
			expected.Value = json.RawMessage(`{"id":"opaque-b"}`)
		case "wrong-generation":
			epoch++
		case "cancelled":
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			cancel()
		}
		applied, err := store.CompareIndexes(ctx, epoch, expected, []string{"parent-name", "parent-uid"})
		if mode == "cancelled" {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, mode == "valid", applied)
	}
	currentSchedule, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, schedule, currentSchedule)
	current, found, _, err := store.Read(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, saved.Value, current.Value)
	require.Equal(t, saved.Version, current.Version)
	require.Equal(t, []string{"parent-name", "parent-uid"}, current.Indexes)
	_, cursor, err := store.Active(t.Context())
	require.NoError(t, err)
	require.Equal(t, "journal", cursor)
	require.NoError(t, store.Close())
	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	defer store.Close()
	for _, index := range current.Indexes {
		page, _, err := store.IndexPage(t.Context(), index, "", 10)
		require.NoError(t, err)
		require.Equal(t, []types.WorkItemKey{key}, page)
		count, err := store.IndexCount(t.Context(), index)
		require.NoError(t, err)
		require.EqualValues(t, 1, count)
	}
	applied, err := store.CompareIndexes(t.Context(), active, current, []string{"new-parent"})
	require.NoError(t, err)
	require.True(t, applied)
	for _, index := range current.Indexes {
		count, err := store.IndexCount(t.Context(), index)
		require.NoError(t, err)
		require.Zero(t, count)
	}
}

func TestDiskWorkPageRetainsObligationsAndCursorAcrossReopenAndRelist(t *testing.T) {
	dir := t.TempDir()
	store, err := checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal-before-sweep"))
	a := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "~pricing/uid-a"}
	b := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "~pricing/uid-b"}
	page1, page2 := []byte(`{"after":"page-1"}`), []byte(`{"after":"page-2"}`)
	committed, err := store.CommitWorkPage(t.Context(), "pricing-sweep", nil, page1, []types.WorkItemKey{a, a, b}, 10)
	require.NoError(t, err)
	require.True(t, committed)
	pending, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 2, "duplicate rows changed pending counts")
	pendingCount, poisonCount, err := store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 2, pendingCount)
	require.Zero(t, poisonCount)
	prior, err := store.WorkSchedule(t.Context(), a)
	require.NoError(t, err)
	updated, err := store.DeferWork(t.Context(), a, prior.Token, time.Hour, "", 3)
	require.NoError(t, err)
	require.True(t, updated)
	prior, err = store.WorkSchedule(t.Context(), a)
	require.NoError(t, err)
	committed, err = store.CommitWorkPage(t.Context(), "pricing-sweep", page1, page2, []types.WorkItemKey{a}, 1)
	require.NoError(t, err, "already durable work must not consume additional pending capacity")
	require.True(t, committed)
	current, err := store.WorkSchedule(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, prior, current, "a repeated page reset captured work or its retry deadline")
	committed, err = store.CommitWorkPage(t.Context(), "pricing-sweep", page1, []byte(`{"after":"stale"}`),
		[]types.WorkItemKey{{Kind: "ProductVariant", Namespace: "shop", Name: "~pricing/uid-stale"}}, 10)
	require.NoError(t, err)
	require.False(t, committed)
	require.NoError(t, store.Close())

	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	defer store.Close()
	saved, err := store.ReadHint(t.Context(), "pricing-sweep")
	require.NoError(t, err)
	require.Equal(t, page2, saved)
	current, err = store.WorkSchedule(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, prior, current)
	generation, err = store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal-after-relist"))
	current, err = store.WorkSchedule(t.Context(), a)
	require.NoError(t, err)
	require.Equal(t, prior.Due, current.Due)
	require.Equal(t, prior.Attempts, current.Attempts)
	require.NotEqual(t, prior.Token, current.Token)
	acknowledged, err := store.Acknowledge(t.Context(), a, prior.Token)
	require.NoError(t, err)
	require.False(t, acknowledged, "an old completion removed relisted work")
	pending, err = store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 2, "relist lost work without a cached resource projection")
}

func TestEnsureEnqueuedPreservesRetryAndQuarantineBeforeSnapshotAndAcrossReopen(t *testing.T) {
	for _, failure := range []string{"", "retained operational diagnosis"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			store, err := checkpoint.OpenDiskStore(dir, "ProductVariant")
			require.NoError(t, err)
			key := types.WorkItemKey{Kind: "ProductVariant", Name: "~pricing/sweep"}
			require.NoError(t, store.EnsureEnqueued(t.Context(), key))
			prior, err := store.WorkSchedule(t.Context(), key)
			require.NoError(t, err)
			updated, err := store.DeferWork(t.Context(), key, prior.Token, time.Hour, failure, 3)
			require.NoError(t, err)
			require.True(t, updated)
			prior, err = store.WorkSchedule(t.Context(), key)
			require.NoError(t, err)
			require.NoError(t, store.EnsureEnqueued(t.Context(), key))
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, store.EnsureEnqueued(cancelled, key), context.Canceled)
			current, err := store.WorkSchedule(t.Context(), key)
			require.NoError(t, err)
			require.Equal(t, prior, current, "startup renewed a retained obligation")
			require.NoError(t, store.Close())
			store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
			require.NoError(t, err)
			defer store.Close()
			require.NoError(t, store.EnsureEnqueued(t.Context(), key))
			current, err = store.WorkSchedule(t.Context(), key)
			require.NoError(t, err)
			require.Equal(t, prior, current, "restart renewed a retained obligation")
			require.NoError(t, store.Enqueue(t.Context(), key))
			current, err = store.WorkSchedule(t.Context(), key)
			require.NoError(t, err)
			require.NotEqual(t, prior.Token, current.Token, "ordinary new-event enqueue must still renew work")
			require.Zero(t, current.Attempts)
		})
	}
}

func TestDiskWorkPageRefusalsPublishNeitherWorkNorCursor(t *testing.T) {
	for _, mode := range []string{"backpressure", "invalid-key", "oversized-page", "snapshot", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			store, err := checkpoint.OpenDiskStore(t.TempDir(), "ProductVariant")
			require.NoError(t, err)
			defer store.Close()
			generation, err := store.BeginSnapshot(t.Context())
			require.NoError(t, err)
			if mode != "snapshot" {
				require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal"))
			}
			work := []types.WorkItemKey{
				{Kind: "ProductVariant", Namespace: "shop", Name: "~pricing/uid-a"},
				{Kind: "ProductVariant", Namespace: "shop", Name: "~pricing/uid-b"},
			}
			maximum := uint64(10)
			ctx := t.Context()
			switch mode {
			case "backpressure":
				maximum = 1
			case "invalid-key":
				work[1].Kind = "Product"
			case "oversized-page":
				for len(work) <= 250 {
					work = append(work, work[0])
				}
			case "cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			committed, err := store.CommitWorkPage(ctx, "pricing-sweep", nil, []byte(`{"after":"next"}`), work, maximum)
			require.Error(t, err)
			require.False(t, committed)
			if mode == "cancelled" {
				require.ErrorIs(t, err, context.Canceled)
			}
			if mode == "backpressure" {
				require.ErrorIs(t, err, checkpoint.ErrWorkBackpressure)
			}
			saved, err := store.ReadHint(t.Context(), "pricing-sweep")
			require.NoError(t, err)
			require.Empty(t, saved)
			pending, err := store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Empty(t, pending)
		})
	}
}

func TestDiskWorkPageConcurrentCursorsCannotSkipUnpublishedWork(t *testing.T) {
	store, err := checkpoint.OpenDiskStore(t.TempDir(), "ProductVariant")
	require.NoError(t, err)
	defer store.Close()
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal"))
	var wait sync.WaitGroup
	type result struct {
		committed bool
		err       error
	}
	results := make([]result, 2)
	start := make(chan struct{})
	for i := range results {
		wait.Go(func() {
			<-start
			name := []string{"~pricing/uid-a", "~pricing/uid-b"}[i]
			results[i].committed, results[i].err = store.CommitWorkPage(t.Context(), "pricing-sweep", nil, []byte(name),
				[]types.WorkItemKey{{Kind: "ProductVariant", Namespace: "shop", Name: name}}, 10)
		})
	}
	close(start)
	wait.Wait()
	winners := 0
	for _, result := range results {
		require.True(t, result.err == nil || errors.Is(result.err, checkpoint.ErrSnapshotInProgress))
		if result.committed {
			winners++
		}
	}
	require.Equal(t, 1, winners)
	saved, err := store.ReadHint(t.Context(), "pricing-sweep")
	require.NoError(t, err)
	pending, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, string(saved), pending[0].Key.Name)
}
