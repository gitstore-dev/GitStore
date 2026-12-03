// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/budget"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

type pricingSweepSourceFixture struct {
	namespaceCalls int
	variantCalls   int
	namespace      func(context.Context, string) (PricingNamespacePage, error)
	variants       func(context.Context, string, string, int) (PricingMetadataPage, error)
}

func (s *pricingSweepSourceFixture) NextNamespace(ctx context.Context, after string) (PricingNamespacePage, error) {
	s.namespaceCalls++
	if s.namespace != nil {
		return s.namespace(ctx, after)
	}
	return PricingNamespacePage{Namespace: "shop"}, nil
}

func (s *pricingSweepSourceFixture) ListVariants(ctx context.Context, namespace, after string, limit int) (PricingMetadataPage, error) {
	s.variantCalls++
	return s.variants(ctx, namespace, after, limit)
}

func openPricingSweepStore(t *testing.T, dir string) *checkpoint.DiskStore {
	t.Helper()
	store, err := checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "journal-before-pricing"))
	return store
}

func TestPricingSweepResumesUIDWorkCursorAndCompletedPassDelay(t *testing.T) {
	dir := t.TempDir()
	store := openPricingSweepStore(t, dir)
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	source := &pricingSweepSourceFixture{}
	source.variants = func(ctx context.Context, namespace, after string, limit int) (PricingMetadataPage, error) {
		require.Equal(t, "shop", namespace)
		require.Equal(t, 250, limit)
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.LessOrEqual(t, time.Until(deadline), 10*time.Second)
		if after == "" {
			return PricingMetadataPage{
				Items:     []PricingMetadata{{ID: "opaque-original", Namespace: "shop", Name: "blue", ResourceVersion: "7"}},
				EndCursor: "first-page", HasNextPage: true,
			}, nil
		}
		require.Equal(t, "first-page", after)
		now = now.Add(5 * time.Second)
		return PricingMetadataPage{Items: []PricingMetadata{
			{ID: "opaque-replacement", Namespace: "shop", Name: "blue", ResourceVersion: "8"},
		}}, nil
	}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	sweep.now = func() time.Time { return now }
	for range 2 {
		delay, err := sweep.Advance(t.Context())
		require.NoError(t, err)
		require.Zero(t, delay)
	}
	require.NoError(t, store.Close())
	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	sweep, err = NewPricingSweep(store, source)
	require.NoError(t, err)
	sweep.now = func() time.Time { return now }
	delay, err := sweep.Advance(t.Context())
	require.NoError(t, err)
	require.Equal(t, time.Minute, delay, "delay must start after the completing source call")
	require.Equal(t, 1, source.namespaceCalls, "restart ignored saved namespace/page progress")
	work, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, work, 2, "same-name replacement erased an unchecked UID obligation")
	require.NotEqual(t, work[0].Key, work[1].Key)
	require.NoError(t, store.Close())
	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	sweep, err = NewPricingSweep(store, source)
	require.NoError(t, err)
	sweep.now = func() time.Time { return now }
	now = now.Add(30 * time.Second)
	delay, err = sweep.Advance(t.Context())
	require.NoError(t, err)
	require.Equal(t, 30*time.Second, delay)
	require.Equal(t, 1, source.namespaceCalls)
	require.Equal(t, 2, source.variantCalls, "saved delay was replaced by a process-local timer")
	now = now.Add(31 * time.Second)
	delay, err = sweep.Advance(t.Context())
	require.NoError(t, err)
	require.Zero(t, delay)
	require.Equal(t, 2, source.namespaceCalls)
}

func TestPricingSweepRefusalsKeepCursorAndDoNotPublishPartialPage(t *testing.T) {
	for _, mode := range []string{"lookup-failed", "missing-id", "wrong-namespace", "oversized", "stuck-cursor", "backpressure"} {
		t.Run(mode, func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			sourceErr := errors.New("metadata source unavailable")
			source := &pricingSweepSourceFixture{variants: func(context.Context, string, string, int) (PricingMetadataPage, error) {
				page := PricingMetadataPage{Items: []PricingMetadata{
					{ID: "opaque-a", Namespace: "shop", Name: "blue", ResourceVersion: "7"},
					{ID: "opaque-b", Namespace: "shop", Name: "red", ResourceVersion: "8"},
				}}
				switch mode {
				case "lookup-failed":
					return page, sourceErr
				case "missing-id":
					page.Items[1].ID = ""
				case "wrong-namespace":
					page.Items[1].Namespace = "elsewhere"
				case "oversized":
					for len(page.Items) <= 250 {
						page.Items = append(page.Items, page.Items[0])
					}
				case "stuck-cursor":
					page.HasNextPage = true
				}
				return page, nil
			}}
			sweep, err := NewPricingSweep(store, source)
			require.NoError(t, err)
			if mode == "backpressure" {
				sweep.maximumPending = 1
			}
			_, err = sweep.Advance(t.Context())
			require.NoError(t, err)
			before, err := store.ReadHint(t.Context(), pricingSweepHint)
			require.NoError(t, err)
			_, err = sweep.Advance(t.Context())
			require.Error(t, err)
			if mode == "lookup-failed" {
				require.ErrorIs(t, err, sourceErr)
			}
			after, err := store.ReadHint(t.Context(), pricingSweepHint)
			require.NoError(t, err)
			require.Equal(t, before, after)
			pending, err := store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Empty(t, pending)
		})
	}
}

func TestPricingSweepVisitsLaterNamespacesBeforeCompletingPass(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	var namespaces, cursors []string
	source := &pricingSweepSourceFixture{
		namespace: func(_ context.Context, after string) (PricingNamespacePage, error) {
			cursors = append(cursors, after)
			if after == "" {
				return PricingNamespacePage{Namespace: "shop", EndCursor: "namespace-shop", HasNextPage: true}, nil
			}
			require.Equal(t, "namespace-shop", after)
			return PricingNamespacePage{Namespace: "tools"}, nil
		},
		variants: func(_ context.Context, namespace, after string, _ int) (PricingMetadataPage, error) {
			require.Empty(t, after)
			namespaces = append(namespaces, namespace)
			return PricingMetadataPage{Items: []PricingMetadata{{ID: "opaque-" + namespace, Namespace: namespace, Name: "blue", ResourceVersion: "7"}}}, nil
		},
	}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	for range 3 {
		delay, err := sweep.Advance(t.Context())
		require.NoError(t, err)
		require.Zero(t, delay, "pass completed before visiting the later namespace")
	}
	delay, err := sweep.Advance(t.Context())
	require.NoError(t, err)
	require.Positive(t, delay)
	require.Equal(t, []string{"", "namespace-shop"}, cursors)
	require.Equal(t, []string{"shop", "tools"}, namespaces)
	work, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, work, 2)
}

func TestPricingSweepInstancesShareTurnBudget(t *testing.T) {
	entered, release := make(chan struct{}, 4), make(chan struct{})
	results := make(chan error, 4)
	var wait sync.WaitGroup
	for range 4 {
		store := openPricingSweepStore(t, t.TempDir())
		defer store.Close()
		source := &pricingSweepSourceFixture{namespace: func(ctx context.Context, _ string) (PricingNamespacePage, error) {
			entered <- struct{}{}
			select {
			case <-release:
				return PricingNamespacePage{}, nil
			case <-ctx.Done():
				return PricingNamespacePage{}, ctx.Err()
			}
		}}
		sweep, err := NewPricingSweep(store, source)
		require.NoError(t, err)
		wait.Go(func() {
			_, err := sweep.Advance(t.Context())
			results <- err
		})
	}
	defer func() {
		close(release)
		wait.Wait()
		for range 4 {
			require.NoError(t, <-results)
		}
	}()
	for range 4 {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("available sweep turns did not reach the source")
		}
	}
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	source := &pricingSweepSourceFixture{}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	_, err = sweep.Advance(t.Context())
	require.ErrorIs(t, err, ErrPricingSweepBusy)
	require.Zero(t, source.namespaceCalls)
	saved, err := store.ReadHint(t.Context(), pricingSweepHint)
	require.NoError(t, err)
	require.Empty(t, saved)
}

func TestPricingSweepAdvancesSparseAuthorizedNamespacePages(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	source := &pricingSweepSourceFixture{
		namespace: func(_ context.Context, after string) (PricingNamespacePage, error) {
			if after == "" {
				return PricingNamespacePage{EndCursor: "opaque-filtered-page", HasNextPage: true}, nil
			}
			require.Equal(t, "opaque-filtered-page", after)
			return PricingNamespacePage{Namespace: "shop"}, nil
		},
		variants: func(context.Context, string, string, int) (PricingMetadataPage, error) {
			return PricingMetadataPage{Items: []PricingMetadata{{ID: "opaque-blue", Namespace: "shop", Name: "blue", ResourceVersion: "7"}}}, nil
		},
	}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	for range 2 {
		delay, err := sweep.Advance(t.Context())
		require.NoError(t, err)
		require.Zero(t, delay, "a sparse page falsely completed the pass")
	}
	delay, err := sweep.Advance(t.Context())
	require.NoError(t, err)
	require.Positive(t, delay)
	require.Equal(t, 2, source.namespaceCalls)
	require.Equal(t, 1, source.variantCalls)
}

func TestPricingSweepDoesNotResetIncompatibleRetainedState(t *testing.T) {
	for _, retained := range []string{`{"version":2}`, `{}`, `null`, `{"version":1,"foreignCursor":"unknown"}`} {
		t.Run(retained, func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			require.NoError(t, store.WriteHint(t.Context(), pricingSweepHint, []byte(retained)))
			source := &pricingSweepSourceFixture{}
			sweep, err := NewPricingSweep(store, source)
			require.NoError(t, err)
			_, err = sweep.Advance(t.Context())
			require.Error(t, err)
			require.Zero(t, source.namespaceCalls)
			saved, err := store.ReadHint(t.Context(), pricingSweepHint)
			require.NoError(t, err)
			require.Equal(t, retained, string(saved))
		})
	}
}

func TestPricingSweepSharesTurnBudgetWithControllerMaintenance(t *testing.T) {
	for range cap(budget.Turns) {
		budget.Turns <- struct{}{}
	}
	defer func() {
		for range cap(budget.Turns) {
			<-budget.Turns
		}
	}()
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	source := &pricingSweepSourceFixture{}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	_, err = sweep.Advance(t.Context())
	require.ErrorIs(t, err, ErrPricingSweepBusy)
	require.Zero(t, source.namespaceCalls)
}

func TestPricingSweepBackpressureCountsUnrelatedPendingWork(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	page := PricingMetadataPage{Items: []PricingMetadata{
		{ID: "opaque-a", Namespace: "shop", Name: "blue", ResourceVersion: "7"},
		{ID: "opaque-b", Namespace: "shop", Name: "red", ResourceVersion: "8"},
	}}
	source := &pricingSweepSourceFixture{variants: func(context.Context, string, string, int) (PricingMetadataPage, error) {
		return page, nil
	}}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	sweep.maximumPending = 3
	_, err = sweep.Advance(t.Context()) // selects the namespace
	require.NoError(t, err)
	before, err := store.ReadHint(t.Context(), pricingSweepHint)
	require.NoError(t, err)

	unrelated := []types.WorkItemKey{
		{Kind: "ProductVariant", Namespace: "other", Name: "one"},
		{Kind: "ProductVariant", Namespace: "other", Name: "two"},
	}
	for _, key := range unrelated {
		require.NoError(t, store.Enqueue(t.Context(), key))
	}
	_, err = sweep.Advance(t.Context())
	require.Error(t, err, "unrelated pending work must count against the shared high-water")
	after, err := store.ReadHint(t.Context(), pricingSweepHint)
	require.NoError(t, err)
	require.Equal(t, before, after, "a refused page must not advance the cursor")
	pending, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, len(unrelated), "a refused page must not publish partial work or disturb unrelated work")

	for _, key := range unrelated {
		schedule, err := store.WorkSchedule(t.Context(), key)
		require.NoError(t, err)
		acknowledged, err := store.Acknowledge(t.Context(), key, schedule.Token)
		require.NoError(t, err)
		require.True(t, acknowledged)
	}
	_, err = sweep.Advance(t.Context())
	require.NoError(t, err, "draining unrelated work must let the same page publish")
	pending, err = store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, len(page.Items))
}
