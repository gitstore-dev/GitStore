// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/stretchr/testify/require"
)

func TestInlineSourceFrontiersRemainSeparateAndLeaseFenced(t *testing.T) {
	store, err := New()
	require.NoError(t, err)
	memory := store.(*memdbDatastore)
	lease, acquired, err := memory.AcquireLease(t.Context(), "source-progress", time.Now(), time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	bounds, err := memory.Bounds(t.Context())
	require.NoError(t, err)
	for _, source := range []string{"Namespace", "Repository", "RBAC", "ServiceAccount"} {
		require.NoError(t, memory.publishInlineSourceProgress(t.Context(), source, lease))
		progress, err := memory.LoadProgress(t.Context(), watchjournal.SourceReadFrontierKey(source))
		require.NoError(t, err)
		require.Equal(t, source, progress.Source)
		require.Equal(t, bounds.Epoch, string(progress.Position))
		require.False(t, progress.UpdatedAt.IsZero())
	}
	require.ErrorIs(t, memory.publishInlineSourceProgress(t.Context(), "Product", lease), datastore.ErrInvalidArgument)
	before, err := memory.LoadProgress(t.Context(), watchjournal.SourceReadFrontierKey("RBAC"))
	require.NoError(t, err)
	require.NoError(t, memory.ReleaseLease(t.Context(), lease))
	require.ErrorIs(t, memory.publishInlineSourceProgress(t.Context(), "RBAC", lease), datastore.ErrStaleWatchLease)
	after, err := memory.LoadProgress(t.Context(), watchjournal.SourceReadFrontierKey("RBAC"))
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestRepositoryFrontierWaitsForCommittedEventPublication(t *testing.T) {
	store, err := New()
	require.NoError(t, err)
	memory := store.(*memdbDatastore)
	lease, acquired, err := memory.AcquireLease(t.Context(), "publication-proof", time.Now(), time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	memory.namespaceWatchMu.Lock()
	locked := true
	defer func() {
		if locked {
			memory.namespaceWatchMu.Unlock()
		}
	}()
	written := make(chan error, 1)
	const repositoryID = "01990000-0000-7000-8000-000000000088"
	go func() {
		written <- memory.CreateRepository(t.Context(), &datastore.Repository{UID: repositoryID, Name: "catalog", Namespace: "shop"})
	}()
	require.Eventually(t, func() bool {
		_, err := memory.GetRepository(t.Context(), repositoryID)
		return err == nil
	}, time.Second, time.Millisecond)
	published := make(chan error, 1)
	go func() { published <- memory.publishInlineSourceProgress(t.Context(), "Repository", lease) }()
	require.Never(t, func() bool { return len(published) != 0 }, 50*time.Millisecond, time.Millisecond)
	memory.namespaceWatchMu.Unlock()
	locked = false
	require.NoError(t, <-written)
	require.NoError(t, <-published)
}
