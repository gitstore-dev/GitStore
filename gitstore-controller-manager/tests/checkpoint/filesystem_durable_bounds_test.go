// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package checkpoint_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func settleWork(t *testing.T, store *checkpoint.DiskStore) {
	t.Helper()
	for {
		work, err := store.Ready(t.Context(), 50)
		require.NoError(t, err)
		if len(work) == 0 {
			return
		}
		for _, w := range work {
			_, err := store.Acknowledge(t.Context(), w.Key, w.Token)
			require.NoError(t, err)
		}
	}
}

func boundItem(name string) checkpoint.DiskItem {
	return checkpoint.DiskItem{
		Key:     types.WorkItemKey{Kind: "Product", Namespace: "shop", Name: name},
		Version: "1", Value: json.RawMessage(`{"id":"` + name + `"}`),
	}
}

func TestDiskDurableKeyBoundPausesIntakeAndFreesOnDelete(t *testing.T) {
	dir := t.TempDir()
	store, err := checkpoint.OpenDiskStore(dir, "Product", checkpoint.WithDurableBounds(2, 0))
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{boundItem("a"), boundItem("b")}))
	// The bound refuses a new key but leaves the staged rows untouched.
	err = store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{boundItem("c")})
	require.ErrorIs(t, err, checkpoint.ErrDurableBound)
	// Rewriting an existing key is not growth.
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{boundItem("a")}))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "cursor-1"))
	// Snapshot rows carry work; settle it so this case exercises the row bound alone.
	settleWork(t, store)

	require.ErrorIs(t, store.Apply(t.Context(), boundItem("c"), false, false, "cursor-2"), checkpoint.ErrDurableBound)
	require.NoError(t, store.Apply(t.Context(), boundItem("a"), false, false, "cursor-3"))
	require.NoError(t, store.Apply(t.Context(), boundItem("a"), true, false, "cursor-4"))
	require.NoError(t, store.Apply(t.Context(), boundItem("c"), false, false, "cursor-5"))
	require.ErrorIs(t, store.Apply(t.Context(), boundItem("d"), false, false, "cursor-6"), checkpoint.ErrDurableBound)
	require.NoError(t, store.Close())

	// Reopening recounts, so the bound survives restarts.
	store, err = checkpoint.OpenDiskStore(dir, "Product", checkpoint.WithDurableBounds(2, 0))
	require.NoError(t, err)
	defer store.Close()
	require.ErrorIs(t, store.Apply(t.Context(), boundItem("d"), false, false, "cursor-7"), checkpoint.ErrDurableBound)
	require.NoError(t, store.Apply(t.Context(), boundItem("b"), true, false, "cursor-8"))
	require.NoError(t, store.Apply(t.Context(), boundItem("d"), false, false, "cursor-9"))
}

func TestDiskDurableByteBoundRefusesGrowthButAllowsDelete(t *testing.T) {
	store, err := checkpoint.OpenDiskStore(t.TempDir(), "Product", checkpoint.WithDurableBounds(0, 1))
	require.NoError(t, err)
	defer store.Close()
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	err = store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{boundItem(fmt.Sprint("a"))})
	require.ErrorIs(t, err, checkpoint.ErrDurableBound)
}

func TestDiskDurableByteBoundAlsoRefusesGrowthOfExistingProjections(t *testing.T) {
	dir := t.TempDir()
	store, err := checkpoint.OpenDiskStore(dir, "Product")
	require.NoError(t, err)
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{boundItem("a")}))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "cursor-1"))
	require.NoError(t, store.Close())

	store, err = checkpoint.OpenDiskStore(dir, "Product", checkpoint.WithDurableBounds(0, 1))
	require.NoError(t, err)
	defer store.Close()
	grown := boundItem("a")
	grown.Value = json.RawMessage(`{"id":"a","padding":"` + strings.Repeat("x", 4096) + `"}`)
	require.ErrorIs(t, store.Apply(t.Context(), grown, false, true, "cursor-2"), checkpoint.ErrDurableBound)
	require.NoError(t, store.Apply(t.Context(), boundItem("a"), true, false, "cursor-3"), "deletes are always admitted")
}

// The seeded row holds one pending obligation, so two more work-only keys fill the bound.
func TestDiskDurableKeyBoundCoversWorkOnlyObligations(t *testing.T) {
	store, err := checkpoint.OpenDiskStore(t.TempDir(), "Product", checkpoint.WithDurableBounds(3, 0))
	require.NoError(t, err)
	defer store.Close()
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{boundItem("seed")}))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "cursor-1"))
	key := func(name string) types.WorkItemKey {
		return types.WorkItemKey{Kind: "Product", Namespace: "shop", Name: name}
	}
	require.NoError(t, store.Enqueue(t.Context(), key("uid-1")))
	require.NoError(t, store.Enqueue(t.Context(), key("uid-2")))
	require.NoError(t, store.Enqueue(t.Context(), key("uid-1")), "renewing existing work is not growth")
	require.ErrorIs(t, store.Enqueue(t.Context(), key("uid-3")), checkpoint.ErrDurableBound)
}
