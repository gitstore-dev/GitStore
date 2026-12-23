// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package testutil

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// RepairRuntime is the server's repair runtime for one datastore: the repair
// engine running bounded turns and the private CDC feeds that prove its
// liveness. Guarded discovery reads (for example Namespace deletion's
// ProductVariant child check) need real, fresh coverage from it.
type RepairRuntime struct {
	engine *repair.Engine
	stop   context.CancelFunc
	done   sync.WaitGroup

	mu      sync.Mutex
	lastErr error // the engine's latest turn error, reported on failure
}

// StartRepairRuntime runs the repair runtime on store, a dedicated connection
// the caller owns, and waits until family has verified coverage.
func StartRepairRuntime(t testing.TB, store datastore.Datastore, family string) *RepairRuntime {
	t.Helper()
	provider := store.(repair.Provider)
	registry := &repair.Registry{}
	for _, adapter := range provider.RepairAdapters() {
		require.NoError(t, registry.Register(adapter))
	}
	engine, err := repair.NewEngine(provider.RepairCheckpointStore(), registry, repair.DefaultConfig(uuid.NewString()))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	runtime := &RepairRuntime{engine: engine, stop: cancel}
	feeds := store.(repair.FeedProvider).RepairFeedRunners()
	runtime.done.Add(1 + len(feeds))
	go func() {
		defer runtime.done.Done()
		_ = engine.Run(ctx, func(err error) {
			runtime.mu.Lock()
			runtime.lastErr = err
			runtime.mu.Unlock()
		})
	}()
	for _, feed := range feeds {
		go func() {
			defer runtime.done.Done()
			for ctx.Err() == nil {
				_ = feed.RunRepairCDC(ctx, engine.Invalidate)
				select {
				case <-ctx.Done():
				case <-time.After(250 * time.Millisecond):
				}
			}
		}()
	}
	started := time.Now()
	var last error
	for time.Since(started) < 5*time.Minute {
		if _, last = engine.CaptureCoverage(t.Context(), family); last == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if last != nil {
		runtime.Stop()
	}
	require.NoError(t, last, "repair coverage did not become ready")
	t.Logf("repair coverage ready after %s", time.Since(started).Truncate(time.Millisecond))
	t.Cleanup(func() {
		if t.Failed() {
			_, err := engine.CaptureCoverage(context.Background(), family)
			runtime.mu.Lock()
			last := runtime.lastErr
			runtime.mu.Unlock()
			t.Logf("repair coverage at failure: %v (last turn error: %v)", err, last)
		}
	})
	return runtime
}

// Guard installs the runtime's coverage guard on store, as the server does.
func (r *RepairRuntime) Guard(store datastore.Datastore) {
	store.(repair.CoverageGuardProvider).SetRepairCoverageGuard(r.engine)
}

// Stop ends the runtime and waits for its workers.
func (r *RepairRuntime) Stop() {
	r.stop()
	r.done.Wait()
}

// RequireNamespaceDeleted retries a Namespace deletion the way the Namespace
// controller does: a guarded child check fails closed with
// ErrProjectionNotReady until the repair runtime re-verifies coverage after
// the caller's own writes.
func RequireNamespaceDeleted(t testing.TB, del func() error) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	for {
		err := del()
		if !errors.Is(err, datastore.ErrProjectionNotReady) || time.Now().After(deadline) {
			require.NoError(t, err)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}
