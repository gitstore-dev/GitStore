// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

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

// Controller restart, parent-before-watch-start, option key removal/restoration
// and termination retries are exercised in-process against fresh reconciler and
// disk-store instances. They need no Scylla and finish in well under a second.

func restartVariantKey(source Variant) types.WorkItemKey {
	return types.WorkItemKey{Kind: "ProductVariant", Namespace: source.Namespace, Name: source.Name}
}

func restartLifecycleStates(t *testing.T, writer *pricingStatusClientFixture) (resolved, options, ready string) {
	t.Helper()
	require.NotNil(t, writer.patch)
	require.Len(t, writer.patch.Conditions, 3)
	return writer.patch.Conditions[0].Status, writer.patch.Conditions[1].Status, writer.patch.Conditions[2].Status
}

// T066: a restarted controller observes a Product that existed before its
// watches started, converges without any resubmission of the Variant and keeps
// the established UID binding, source and generation.
func TestVariantRestartResolvesExistingParentWithoutResubmission(t *testing.T) {
	dir := t.TempDir()
	source := lifecycleVariantFixture()
	source.SelectedOptions = []Selection{{OptionKey: "color", ValueKey: "blue"}}
	before, err := json.Marshal(source)
	require.NoError(t, err)
	key := restartVariantKey(source)
	parent := Parent{ID: source.BoundProductID, Namespace: "shop", Name: "shirt", ResourceVersion: "9",
		Options: []Option{{Key: "color", Choices: []string{"blue", "red"}}}}

	run := func(store *checkpoint.DiskStore, parentPresent bool) (*pricingStatusClientFixture, types.ReconcileResult) {
		writer := &pricingStatusClientFixture{}
		observed := 0
		reconciler := NewReconcilerWithLookup(
			func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
			func(context.Context, types.WorkItemKey) (Parent, bool, error) {
				observed++
				return parent, parentPresent, nil
			}, writer, nil).WithDependencies(NewDependencies(store))
		result := reconciler.ReconcileExact(t.Context(), key, source.ID)
		require.Equal(t, 1, observed)
		return writer, result
	}

	store := openPricingSweepStore(t, dir)
	data, err := json.Marshal(map[string]string{"id": source.ID})
	require.NoError(t, err)
	require.NoError(t, store.Apply(t.Context(), checkpoint.DiskItem{Key: key, Version: source.ResourceVersion, Value: data}, false, false, "source"))

	// First process: Variant exists, Product does not (Variant-before-Product).
	writer, result := run(store, false)
	require.IsType(t, types.RequeueAfter{}, result)
	require.Equal(t, "ProductNotFound", writer.patch.Conditions[0].Reason)
	require.JSONEq(t, `{"product":null}`, string(writer.patch.Resolved))
	require.NoError(t, store.Close())

	// Restart with the Product already present before any watch event arrives.
	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	defer store.Close()
	current, found, _, err := store.Read(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found, "restart lost the retained Variant projection")
	require.Len(t, current.Indexes, 2, "parent-name and parent-UID dependencies must survive restart")

	writer, result = run(store, true)
	require.IsType(t, types.Success{}, result)
	resolved, options, ready := restartLifecycleStates(t, writer)
	require.Equal(t, [3]string{"TRUE", "TRUE", "TRUE"}, [3]string{resolved, options, ready})
	require.JSONEq(t, `{"product":{"name":"shirt","uid":"opaque-product","resourceVersion":"9"}}`, string(writer.patch.Resolved))
	require.Equal(t, source.ID, writer.patch.UID)
	require.Equal(t, source.Generation, *writer.patch.ObservedGeneration)
	after, err := json.Marshal(source)
	require.NoError(t, err)
	require.Equal(t, before, after, "convergence must not rewrite authored selections, generation or binding")
}

// T066: removing and restoring a Product option key flips only derived
// conditions; the Variant is never resubmitted and keeps its keyed selections.
func TestVariantOptionKeyRemovalAndRestorationConvergesWithoutResubmission(t *testing.T) {
	source := lifecycleVariantFixture()
	source.SelectedOptions = []Selection{{OptionKey: "color", ValueKey: "blue"}, {OptionKey: "size", ValueKey: "m"}}
	before, err := json.Marshal(source)
	require.NoError(t, err)
	full := []Option{{Key: "color", Choices: []string{"blue", "red"}}, {Key: "size", Choices: []string{"m", "l"}}}
	steps := []struct {
		name    string
		options []Option
		want    string
	}{
		{"initial", full, "TRUE"},
		{"axis removed", full[:1], "FALSE"},
		{"choice removed", []Option{{Key: "color", Choices: []string{"red"}}, full[1]}, "FALSE"},
		{"axis added", append(append([]Option{}, full...), Option{Key: "material", Choices: []string{"cotton"}}), "FALSE"},
		{"restored", full, "TRUE"},
	}
	var options []Option
	var version int
	writer := &pricingStatusClientFixture{}
	reconciler := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) {
			return Parent{ID: source.BoundProductID, Namespace: "shop", Name: "shirt",
				ResourceVersion: string(rune('9' + version)), Options: options}, true, nil
		}, writer, nil)
	for i, step := range steps {
		options, version = step.options, i
		result := reconciler.ReconcileExact(t.Context(), restartVariantKey(source), source.ID)
		resolved, accepted, ready := restartLifecycleStates(t, writer)
		require.Equal(t, "TRUE", resolved, step.name, "an option change must not unresolve the Product")
		require.Equal(t, step.want, accepted, step.name)
		require.Equal(t, step.want, ready, step.name)
		if step.want == "TRUE" {
			require.IsType(t, types.Success{}, result, step.name)
		} else {
			require.IsType(t, types.RequeueAfter{}, result, step.name)
			require.Equal(t, "IncompleteOrInvalidSelection", writer.patch.Conditions[1].Reason, step.name)
		}
		require.Equal(t, source.Generation, *writer.patch.ObservedGeneration, step.name)
		require.Equal(t, source.ID, writer.patch.UID, step.name)
	}
	require.Equal(t, len(steps), writer.calls, "every observation requests the API pricing recheck")
	after, err := json.Marshal(source)
	require.NoError(t, err)
	require.Equal(t, before, after, "keyed selections, generation and binding stay authored")
}

// T073: a terminating, then removed, then replaced Product is observed in
// persisted conditions while the established binding and source never change.
func TestVariantParentTerminationRemovalAndReplacementConvergeWithoutRebinding(t *testing.T) {
	source := lifecycleVariantFixture()
	source.SelectedOptions = []Selection{{OptionKey: "color", ValueKey: "blue"}}
	before, err := json.Marshal(source)
	require.NoError(t, err)
	at := time.Now()
	options := []Option{{Key: "color", Choices: []string{"blue"}}}
	steps := []struct {
		name   string
		parent *Parent
		reason string
	}{
		{"terminating", &Parent{ID: "opaque-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9", DeletionTimestamp: &at, Options: options}, "ProductTerminating"},
		{"removed", nil, "ProductNotFound"},
		{"replaced", &Parent{ID: "replacement-product", Namespace: "shop", Name: "shirt", ResourceVersion: "1", Options: options}, "ProductReplaced"},
	}
	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			// A fresh reconciler per step models a controller restart between observations.
			writer := &pricingStatusClientFixture{}
			reconciler := NewReconcilerWithLookup(
				func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
				func(context.Context, types.WorkItemKey) (Parent, bool, error) {
					if step.parent == nil {
						return Parent{}, false, nil
					}
					return *step.parent, true, nil
				}, writer, nil)
			require.IsType(t, types.RequeueAfter{}, reconciler.ReconcileExact(t.Context(), restartVariantKey(source), source.ID))
			resolved, accepted, ready := restartLifecycleStates(t, writer)
			require.Equal(t, [3]string{"FALSE", "UNKNOWN", "FALSE"}, [3]string{resolved, accepted, ready})
			require.Equal(t, step.reason, writer.patch.Conditions[0].Reason)
			require.JSONEq(t, `{"product":null}`, string(writer.patch.Resolved))
			require.Equal(t, "opaque-product", source.BoundProductID)
		})
	}
	after, err := json.Marshal(source)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

// T081: finalization of a Variant that never attached a Product needs neither
// parent lookup nor status writes, and carries the exact UID and version.
func TestVariantNoParentFinalizationCompletesWithoutParentOrStatus(t *testing.T) {
	source := lifecycleVariantFixture()
	source.BoundProductID = ""
	at := time.Now()
	source.DeletionTimestamp = &at
	completion := &variantCompletionFixture{}
	reconciler := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
		nil, nil, completion)
	require.IsType(t, types.Success{}, reconciler.ReconcileExact(t.Context(), restartVariantKey(source), source.ID))
	require.Equal(t, 1, completion.calls)
	require.Equal(t, source.ID, completion.id)
	require.Equal(t, source.ResourceVersion, completion.version)
}

// guardedCompletionAPI is a stand-in for completeProductVariantDeletion: it
// removes only the exact live UID at its exact version, once.
type guardedCompletionAPI struct {
	mu        sync.Mutex
	live      PricingMetadata
	removed   bool
	completes []string
	failNext  error
}

func (a *guardedCompletionAPI) Complete(_ context.Context, _ types.WorkItemKey, id, version string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.completes = append(a.completes, id)
	if a.failNext != nil {
		err := a.failNext
		a.failNext = nil
		return err
	}
	switch {
	case a.removed || a.live.ID != id:
		return types.ErrNotFound
	case a.live.ResourceVersion != version:
		return types.ErrConflict
	}
	a.removed = true
	return nil
}

func (a *guardedCompletionAPI) byID(_ context.Context, _, id string) (*PricingMetadata, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.removed || a.live.ID != id {
		return nil, nil
	}
	current := a.live
	return &current, nil
}

// T081: two independent controllers (separate disk stores) race to finish the
// same termination. A transient failure retries, completion happens once, the
// loser settles without error, and a stale obligation cannot touch a Variant
// recreated under the same name with a new UID.
func TestVariantTwoControllerTerminationRetryAndStaleCompletion(t *testing.T) {
	api := &guardedCompletionAPI{live: PricingMetadata{ID: "uid-old", Namespace: "shop", Name: "blue", ResourceVersion: "8", Terminating: true},
		failNext: errors.New("api unavailable")}
	controller := func() (*PricingReconciler, types.WorkItemKey) {
		store := openPricingSweepStore(t, t.TempDir())
		t.Cleanup(func() { _ = store.Close() })
		reconciler, err := NewPricingReconciler(store, &pricingMetadataReaderFixture{byID: api.byID}, &pricingStatusClientFixture{}, nil)
		require.NoError(t, err)
		reconciler.WithCompletion(api)
		key, err := pricingWorkKey(api.live)
		require.NoError(t, err)
		require.NoError(t, store.Enqueue(t.Context(), key))
		return reconciler, key
	}
	first, firstKey := controller()
	second, secondKey := controller()

	require.IsType(t, types.RequeueAfter{}, first.Reconcile(t.Context(), firstKey), "failed completion must retain the obligation")
	require.IsType(t, types.Success{}, second.Reconcile(t.Context(), secondKey))
	require.True(t, api.removed)
	require.IsType(t, types.Success{}, first.Reconcile(t.Context(), firstKey), "the retry sees final removal and settles")
	require.Equal(t, []string{"uid-old", "uid-old"}, api.completes, "no completion is attempted once the UID is absent")

	// Same name recreated with a new UID: the old obligation must stay inert.
	api.mu.Lock()
	api.live = PricingMetadata{ID: "uid-new", Namespace: "shop", Name: "blue", ResourceVersion: "9", Terminating: true}
	api.removed = false
	api.mu.Unlock()
	require.IsType(t, types.Success{}, first.Reconcile(t.Context(), firstKey), "stale UID work is dropped, not redirected by name")
	require.Equal(t, []string{"uid-old", "uid-old"}, api.completes)
	require.False(t, api.removed, "the recreated incarnation must survive stale completion")

	// A stale version for the live UID is refused and retried, not forced.
	stale := api.live
	stale.ResourceVersion = "8"
	staleKey, err := pricingWorkKey(stale)
	require.NoError(t, err)
	require.NotEqual(t, firstKey.Name, staleKey.Name, "distinct UIDs have distinct work")
	require.ErrorIs(t, api.Complete(t.Context(), types.WorkItemKey{}, "uid-new", "8"), types.ErrConflict)
	require.False(t, api.removed)
}
