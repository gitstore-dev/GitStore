// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package testutil

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// RepairRuntime is the server's repair runtime for one datastore: the repair
// engine running bounded turns, the private CDC feeds that prove its liveness
// and the maintenance loop that keeps projection generations fresh. Guarded
// ProductVariant discovery reads need real, fresh coverage from it.
type RepairRuntime struct {
	engine *repair.Engine
	stop   context.CancelFunc
	done   sync.WaitGroup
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
	if maintenance, ok := store.(datastore.TranslationTargetMaintenanceStore); ok {
		// As the server does, keep the ProductVariant projection generation
		// fresh; repair turns fail closed once it expires.
		runtime.done.Add(1)
		go func() {
			defer runtime.done.Done()
			for ctx.Err() == nil {
				turn, cancel := context.WithTimeout(ctx, 5*time.Second)
				_ = maintenance.RecoverTranslationTargetMaintenanceTurn(turn)
				cancel()
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
			}
		}()
	}
	go func() {
		defer runtime.done.Done()
		_ = engine.Run(ctx, func(error) {})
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
