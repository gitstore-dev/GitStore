// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func TestParentDependencyRegistrationPrecedesObservationAndSurvivesRelist(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	dependencies := NewDependencies(store)
	source := lifecycleVariantFixture()
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: source.Namespace, Name: source.Name}
	data, err := json.Marshal(map[string]string{"id": source.ID})
	require.NoError(t, err)
	item := checkpoint.DiskItem{Key: key, Version: source.ResourceVersion, Value: data}
	require.NoError(t, store.Apply(t.Context(), item, false, false, "source"))
	writer := &pricingStatusClientFixture{}
	observed := 0
	reconciler := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) {
			current, found, _, err := store.Read(t.Context(), key)
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, current.Indexes, 2, "parent observation preceded durable registration")
			observed++
			return Parent{ID: source.BoundProductID, Namespace: source.Namespace, Name: source.ProductRefName, ResourceVersion: "9"}, true, nil
		}, writer, nil).WithDependencies(dependencies)
	require.IsType(t, types.Success{}, reconciler.ReconcileExact(t.Context(), key, source.ID))
	require.Equal(t, 1, observed)
	uidWork, err := pricingWorkKey(PricingMetadata{ID: source.ID, Namespace: source.Namespace, Name: source.Name, ResourceVersion: source.ResourceVersion})
	require.NoError(t, err)
	require.NoError(t, store.Enqueue(t.Context(), uidWork))
	schedule, err := store.WorkSchedule(t.Context(), uidWork)
	require.NoError(t, err)
	_, err = store.DeferWork(t.Context(), uidWork, schedule.Token, time.Hour, "retained", 2)
	require.NoError(t, err)
	prior, err := store.WorkSchedule(t.Context(), uidWork)
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, dependencies.PrepareProjection(t.Context(), &item))
	require.Len(t, item.Indexes, 2)
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{item}))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "relisted"))
	current, err := store.WorkSchedule(t.Context(), uidWork)
	require.NoError(t, err)
	require.Equal(t, prior.Due, current.Due)
	require.Equal(t, prior.Attempts, current.Attempts)
	work, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, work, 1, "unchanged relist renewed retained UID retry through name work")
	require.Equal(t, uidWork, work[0].Key)
	source.ResourceVersion = "8"
	require.IsType(t, types.RequeueAfter{}, reconciler.ReconcileExact(t.Context(), key, source.ID))
	require.Equal(t, 1, observed, "mismatched local projection cannot precede another parent observation")
}

func TestParentDependenciesPersistBoundedFanoutAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	store := openPricingSweepStore(t, dir)
	const members = checkpoint.DiskPageItems + 4
	for i := range members {
		current := lifecycleVariantFixture()
		current.Name, current.ID = fmt.Sprintf("variant-%04d", i), fmt.Sprintf("opaque-%04d", i)
		if i == members-1 {
			current.ProductRefName, current.BoundProductID = "unrelated", "unrelated-product"
		}
		if i == members-2 {
			current.Namespace = "other-shop"
		}
		data, err := json.Marshal(map[string]string{"id": current.ID})
		require.NoError(t, err)
		key := types.WorkItemKey{Kind: "ProductVariant", Namespace: current.Namespace, Name: current.Name}
		require.NoError(t, store.Apply(t.Context(), checkpoint.DiskItem{Key: key, Version: current.ResourceVersion, Value: data}, false, false, "source-cursor"))
		dependencies := NewDependencies(store)
		require.NoError(t, dependencies.Record(t.Context(), current))
	}
	dependencies := NewDependencies(store)
	require.NoError(t, dependencies.Change(t.Context(), nil, &Parent{Namespace: "shop", Name: "shirt", ID: "opaque-product"}))
	more, err := store.ProcessFanout(t.Context())
	require.NoError(t, err)
	require.True(t, more)
	queued, err := store.Pending(t.Context(), "", checkpoint.DiskPageItems)
	require.NoError(t, err)
	require.Len(t, queued, checkpoint.DiskPageItems, "one fan-out turn exceeded its fixed page")
	pendingCount, _, err := store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, checkpoint.DiskPageItems, pendingCount)
	require.NoError(t, store.Close())
	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	defer store.Close()
	for range 10 {
		more, err = store.ProcessFanout(t.Context())
		require.NoError(t, err)
		if !more {
			break
		}
	}
	pending, err := store.Pending(t.Context(), "", checkpoint.DiskPageItems)
	require.NoError(t, err)
	total := 0
	for len(pending) > 0 {
		for _, work := range pending {
			require.NotEqual(t, fmt.Sprintf("variant-%04d", members-1), work.Key.Name)
			require.Equal(t, "shop", work.Key.Namespace)
			acknowledged, err := store.Acknowledge(t.Context(), work.Key, work.Token)
			require.NoError(t, err)
			require.True(t, acknowledged)
			total++
		}
		pending, err = store.Pending(t.Context(), "", checkpoint.DiskPageItems)
		require.NoError(t, err)
	}
	require.Equal(t, members-2, total, "restart skipped dependents behind the saved fan-out cursor")
}

func TestParentDependenciesBackfillIndependentRetainedCheckpointsOnce(t *testing.T) {
	for replica := range 2 {
		t.Run(fmt.Sprint(replica), func(t *testing.T) {
			dir := t.TempDir()
			store := openPricingSweepStore(t, dir)
			source := lifecycleVariantFixture()
			source.BoundProductID = ""
			key := types.WorkItemKey{Kind: "ProductVariant", Namespace: source.Namespace, Name: source.Name}
			data, err := json.Marshal(map[string]string{"id": source.ID})
			require.NoError(t, err)
			item := checkpoint.DiskItem{Key: key, Version: source.ResourceVersion, Value: data}
			require.NoError(t, store.Apply(t.Context(), item, false, false, "retained"))
			dependencies := NewDependencies(store)
			require.NoError(t, dependencies.Initialize(t.Context()))
			require.NoError(t, store.Close())
			store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
			require.NoError(t, err)
			defer store.Close()
			dependencies = NewDependencies(store)
			require.NoError(t, dependencies.Initialize(t.Context()))
			for range 6 {
				progress, err := store.ProcessFanout(t.Context())
				require.NoError(t, err)
				if !progress {
					break
				}
			}
			work, err := store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Len(t, work, 1, "retained sources without indexes need durable bootstrap work")
			acknowledged, err := store.Acknowledge(t.Context(), key, work[0].Token)
			require.NoError(t, err)
			require.True(t, acknowledged)
			require.NoError(t, dependencies.Record(t.Context(), source))
			require.NoError(t, dependencies.Initialize(t.Context()))
			progress, err := store.ProcessFanout(t.Context())
			require.NoError(t, err)
			require.False(t, progress, "ordinary restart must not continually renew completed source work")
			parent := &Parent{Namespace: source.Namespace, Name: source.ProductRefName, ID: "opaque-product"}
			require.NoError(t, dependencies.Change(t.Context(), nil, parent))
			for range 6 {
				progress, err = store.ProcessFanout(t.Context())
				require.NoError(t, err)
				if !progress {
					break
				}
			}
			work, err = store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Len(t, work, 1, "parent creation must discover a still-unbound source")
			require.Equal(t, key, work[0].Key)
			_, cursor, err := store.Active(t.Context())
			require.NoError(t, err)
			require.Equal(t, "retained", cursor, "parent invalidations must not advance the Variant journal")
		})
	}
}

func TestParentDependenciesRefuseUnmatchedProjectionAndRetainBothScopes(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	dependencies := NewDependencies(store)
	current := lifecycleVariantFixture()
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: current.Namespace, Name: current.Name}
	require.Error(t, dependencies.Record(t.Context(), current))
	data, err := json.Marshal(map[string]string{"id": current.ID})
	require.NoError(t, err)
	require.NoError(t, store.Apply(t.Context(), checkpoint.DiskItem{Key: key, Version: current.ResourceVersion, Value: data}, false, false, "source"))
	for _, mode := range []string{"wrong-id", "wrong-version", "valid"} {
		source := current
		if mode == "wrong-id" {
			source.ID = "replacement"
		}
		if mode == "wrong-version" {
			source.ResourceVersion = "8"
		}
		err := dependencies.Record(t.Context(), source)
		if mode != "valid" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
	}
	item, found, _, err := store.Read(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, item.Indexes, 2, "bound children retain authored-name and immutable-UID discovery")
	for _, index := range item.Indexes {
		require.NoError(t, store.RequestCoalescedFanout(t.Context(), index))
	}
	for range 6 {
		_, err := store.ProcessFanout(t.Context())
		require.NoError(t, err)
	}
	pending, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
}
