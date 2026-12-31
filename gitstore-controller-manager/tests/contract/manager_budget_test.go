// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package contract_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/manager"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func TestManagerSharedWorkerBudgetBoundsConcurrentReconciles(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var running, peak, done atomic.Int64
	r := &funcReconciler{fn: func(ctx context.Context, _ types.WorkItemKey) types.ReconcileResult {
		now := running.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		done.Add(1)
		return types.ResultOK()
	}}
	mgr := manager.New()
	const kinds, perKind = 3, 24
	for k := range kinds {
		kind := fmt.Sprintf("BudgetKind%d", k)
		store, err := checkpoint.OpenDiskStore(t.TempDir(), kind)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		require.NoError(t, mgr.Register(manager.ReconcilerRegistration{
			Kind: kind, Reconciler: r, Cache: newSyncedCache(), Disk: store, WorkerCount: 64,
		}))
		for i := range perKind {
			require.NoError(t, mgr.Enqueue(types.WorkItemKey{Kind: kind, Name: fmt.Sprint(i)}))
		}
	}
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-stopped })
	require.Eventually(t, func() bool { return done.Load() >= kinds*perKind }, 20*time.Second, 10*time.Millisecond)
	require.LessOrEqual(t, peak.Load(), int64(16))
	require.Greater(t, peak.Load(), int64(1))
}
