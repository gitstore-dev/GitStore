// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// testRepairRuntime is the server's repair runtime for one keyspace: a repair
// engine running bounded turns and the private CDC feed that proves its
// liveness. Guarded discovery reads (for example Namespace deletion's variant
// child check) need real, fresh coverage from it.
type testRepairRuntime struct {
	engine *repair.Engine
	stop   context.CancelFunc
}

var (
	testRepairRuntimesMu sync.Mutex
	testRepairRuntimes   = map[string]*testRepairRuntime{}
)

// startTestRepairRuntime starts, once per keyspace, the repair runtime on a
// dedicated store and waits for real coverage. Shared-keyspace stores get it
// automatically and it lives for the test process; an isolated-keyspace test
// that needs guarded reads starts its own, stopped when the test ends.
func startTestRepairRuntime(t *testing.T, cfg config.ScyllaConfig, shared bool) *testRepairRuntime {
	t.Helper()
	testRepairRuntimesMu.Lock()
	defer testRepairRuntimesMu.Unlock()
	if runtime := testRepairRuntimes[cfg.Keyspace]; runtime != nil {
		return runtime
	}
	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	provider := store.(repair.Provider)
	registry := &repair.Registry{}
	for _, adapter := range provider.RepairAdapters() {
		require.NoError(t, registry.Register(adapter))
	}
	engine, err := repair.NewEngine(provider.RepairCheckpointStore(), registry, repair.DefaultConfig(gocql.TimeUUID().String()))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	var running sync.WaitGroup
	running.Add(1 + len(store.(repair.FeedProvider).RepairFeedRunners()))
	go func() {
		defer running.Done()
		_ = engine.Run(ctx, nil)
	}()
	for _, feed := range store.(repair.FeedProvider).RepairFeedRunners() {
		go func() {
			defer running.Done()
			for ctx.Err() == nil {
				_ = feed.RunRepairCDC(ctx, engine.Invalidate)
				select {
				case <-ctx.Done():
				case <-time.After(250 * time.Millisecond):
				}
			}
		}()
	}
	runtime := &testRepairRuntime{engine: engine, stop: cancel}
	if !shared {
		t.Cleanup(func() {
			runtime.stop()
			running.Wait()
			_ = store.Close()
			testRepairRuntimesMu.Lock()
			delete(testRepairRuntimes, cfg.Keyspace)
			testRepairRuntimesMu.Unlock()
		})
	}
	// Coverage needs a live feed generation and a verified cycle; wait once.
	started := time.Now()
	var last error
	for time.Since(started) < 5*time.Minute {
		if _, last = engine.CaptureCoverage(t.Context(), productVariantRepairFamily); last == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	require.NoError(t, last, "repair coverage did not become ready")
	t.Logf("repair coverage for %s ready after %s", cfg.Keyspace, time.Since(started).Truncate(time.Millisecond))
	testRepairRuntimes[cfg.Keyspace] = runtime
	return runtime
}

const productVariantRepairFamily = "ProductVariant"

// guard installs the runtime's coverage guard on store, as the server does.
func (r *testRepairRuntime) guard(store datastore.Datastore) {
	store.(repair.CoverageGuardProvider).SetRepairCoverageGuard(r.engine)
}

// requireNamespaceDeleted retries a Namespace deletion the way the Namespace
// controller does: its guarded variant child check fails closed with
// ErrProjectionNotReady until the repair runtime re-verifies coverage after
// the test's own writes.
func requireNamespaceDeleted(t *testing.T, del func() error) {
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
