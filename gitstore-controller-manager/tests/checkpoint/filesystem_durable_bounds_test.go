// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package checkpoint_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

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

	require.ErrorIs(t, store.Apply(t.Context(), boundItem("c"), false, true, "cursor-2"), checkpoint.ErrDurableBound)
	require.NoError(t, store.Apply(t.Context(), boundItem("a"), false, true, "cursor-3"))
	require.NoError(t, store.Apply(t.Context(), boundItem("a"), true, true, "cursor-4"))
	require.NoError(t, store.Apply(t.Context(), boundItem("c"), false, true, "cursor-5"))
	require.ErrorIs(t, store.Apply(t.Context(), boundItem("d"), false, true, "cursor-6"), checkpoint.ErrDurableBound)
	require.NoError(t, store.Close())

	// Reopening recounts, so the bound survives restarts.
	store, err = checkpoint.OpenDiskStore(dir, "Product", checkpoint.WithDurableBounds(2, 0))
	require.NoError(t, err)
	defer store.Close()
	require.ErrorIs(t, store.Apply(t.Context(), boundItem("d"), false, true, "cursor-7"), checkpoint.ErrDurableBound)
	require.NoError(t, store.Apply(t.Context(), boundItem("b"), true, false, "cursor-8"))
	require.NoError(t, store.Apply(t.Context(), boundItem("d"), false, true, "cursor-9"))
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
