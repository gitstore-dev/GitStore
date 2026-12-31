// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package manager

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type readyCache struct{ synced chan struct{} }

func newReadyCache() *readyCache {
	synced := make(chan struct{})
	close(synced)
	return &readyCache{synced: synced}
}

func (*readyCache) HasSynced() bool             { return true }
func (c *readyCache) SyncedCh() <-chan struct{} { return c.synced }

type testReconciler func(context.Context, WorkItemKey) types.ReconcileResult

func (f testReconciler) Reconcile(ctx context.Context, key WorkItemKey) types.ReconcileResult {
	return f(ctx, key)
}

func startManager(t *testing.T, mgr *Manager) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "manager did not stop after cancellation")
		}
	})
}

func seedDiskWork(t *testing.T, store *checkpoint.DiskStore, keys ...types.WorkItemKey) {
	t.Helper()
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	items := make([]checkpoint.DiskItem, 0, len(keys))
	for _, key := range keys {
		items = append(items, checkpoint.DiskItem{Key: key, Version: "1", Value: []byte(`{}`)})
	}
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, items))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "cursor"))
}

func TestInconsistentSnapshotRetriesUsePersistedJitteredBackoff(t *testing.T) {
	key := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "fr"}
	store, err := checkpoint.OpenDiskStore(t.TempDir(), key.Kind)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seedDiskWork(t, store, key)

	var calls atomic.Int32
	mgr := New().WithLogger(zap.NewNop())
	require.NoError(t, mgr.Register(ReconcilerRegistration{
		Kind: key.Kind, Reconciler: testReconciler(func(context.Context, WorkItemKey) types.ReconcileResult {
			calls.Add(1)
			return types.ResultTransient(types.ErrInconsistentSnapshot)
		}),
		Cache: newReadyCache(), Disk: store, WorkerCount: 1,
	}))
	startManager(t, mgr)

	require.Eventually(t, func() bool { return calls.Load() > 0 }, time.Second, 5*time.Millisecond)
	time.Sleep(1100 * time.Millisecond)
	require.LessOrEqual(t, calls.Load(), int32(3), "persistent contradictions must not hot-loop")
	schedule, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.GreaterOrEqual(t, schedule.Attempts, 2, "backoff attempts persist across manager dispatches")
	require.LessOrEqual(t, schedule.Attempts, 3)
	require.Equal(t, schedule.Attempts, schedule.RetryBackoffStep, "only the delay stage saturates; attempts continue counting")
	require.Greater(t, schedule.Due, time.Now().UnixMilli(), "the next bounded retry remains scheduled")
	require.False(t, mgr.IsQuarantined(key), "inconsistent snapshots remain recoverable")
}

func TestInconsistentSnapshotDelayIsJitteredAndCapped(t *testing.T) {
	minimum, maximum := time.Hour, time.Duration(0)
	for _, name := range []string{"fr", "de", "es", "it", "ja", "pt", "zh", "ar"} {
		delay := inconsistentSnapshotDelay(WorkItemKey{Kind: "Translation", Namespace: "shop", Name: name}, 1)
		minimum = min(minimum, delay)
		maximum = max(maximum, delay)
		require.GreaterOrEqual(t, delay, 200*time.Millisecond)
		require.LessOrEqual(t, delay, 300*time.Millisecond)
	}
	require.Less(t, minimum, maximum, "different work keys receive different jitter")
	require.LessOrEqual(t, inconsistentSnapshotDelay(WorkItemKey{Kind: "Translation", Name: "fr"}, 100), inconsistentSnapshotMax)
	require.Equal(t,
		inconsistentSnapshotDelay(WorkItemKey{Kind: "Translation", Name: "fr"}, inconsistentSnapshotMaxBackoffStep),
		inconsistentSnapshotDelay(WorkItemKey{Kind: "Translation", Name: "fr"}, 100),
		"the bounded delay stage saturates")
}

func TestInconsistentSnapshotBackoffSaturatesWithoutLifetimeRetryCap(t *testing.T) {
	key := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "fr"}
	store, err := checkpoint.OpenDiskStore(t.TempDir(), key.Kind)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seedDiskWork(t, store, key)
	_, found, token, err := store.Read(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	require.NotZero(t, token)
	_, err = store.DeferInconsistentWork(t.Context(), key, token, 0, 100, inconsistentSnapshotMaxBackoffStep)
	require.NoError(t, err)

	mgr := New().WithLogger(zap.NewNop())
	state := &kindState{
		reg:    ReconcilerRegistration{Disk: store},
		leases: map[WorkItemKey]uint64{key: token},
	}
	mgr.deferInconsistentSnapshot(t.Context(), state, key, zap.NewNop())
	schedule, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, 101, schedule.Attempts, "the cumulative retry count keeps advancing")
	require.Equal(t, inconsistentSnapshotMaxBackoffStep, schedule.RetryBackoffStep)
	require.Greater(t, schedule.Due, time.Now().UnixMilli())
	require.True(t, schedule.QuarantinedAt.IsZero(), "backoff saturation does not impose a retry lifetime cap")
}

func TestResyncReclassifiesLegacyTranslationQuarantines(t *testing.T) {
	key := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "fr"}
	terminalKey := types.WorkItemKey{Kind: key.Kind, Namespace: key.Namespace, Name: "invalid"}
	budgetKey := types.WorkItemKey{Kind: key.Kind, Namespace: key.Namespace, Name: "over-budget"}
	legacyRecoverableKey := types.WorkItemKey{Kind: key.Kind, Namespace: key.Namespace, Name: "legacy-recoverable"}
	legacyTerminalKey := types.WorkItemKey{Kind: key.Kind, Namespace: key.Namespace, Name: "legacy-terminal"}
	store, err := checkpoint.OpenDiskStore(t.TempDir(), key.Kind)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seedDiskWork(t, store, key, terminalKey, budgetKey, legacyRecoverableKey, legacyTerminalKey)
	for _, legacyKey := range []types.WorkItemKey{legacyRecoverableKey, legacyTerminalKey} {
		_, found, token, err := store.Read(t.Context(), legacyKey)
		require.NoError(t, err)
		require.True(t, found)
		_, err = store.DeferWork(t.Context(), legacyKey, token, 0, "legacy unclassified failure", 5)
		require.NoError(t, err)
	}

	var repaired atomic.Bool
	var recoverableCalls, terminalCalls, budgetCalls, legacyRecoverableCalls, legacyTerminalCalls atomic.Int32
	mgr := New().WithLogger(zap.NewNop())
	require.NoError(t, mgr.Register(ReconcilerRegistration{
		Kind: key.Kind,
		Reconciler: testReconciler(func(_ context.Context, work WorkItemKey) types.ReconcileResult {
			switch work {
			case terminalKey:
				terminalCalls.Add(1)
				return types.ResultTerminal(errors.New("invalid source"))
			case budgetKey:
				budgetCalls.Add(1)
				return types.ResultTerminal(checkpoint.ErrDurableBound)
			case legacyTerminalKey:
				legacyTerminalCalls.Add(1)
				return types.ResultTerminal(errors.New("legacy invalid source"))
			case legacyRecoverableKey:
				legacyRecoverableCalls.Add(1)
				if !repaired.Load() {
					return types.ResultTransient(errors.New("temporarily unavailable"))
				}
				return types.ResultOK()
			default:
				recoverableCalls.Add(1)
				if !repaired.Load() {
					return types.ResultTransient(errors.New("temporarily inconsistent binding"))
				}
				return types.ResultOK()
			}
		}),
		Cache: newReadyCache(), Disk: store, ResyncInterval: 200 * time.Millisecond,
		RequeueQuarantinedOnResync: true, WorkerCount: 4, MaxAttempts: 2,
	}))
	startManager(t, mgr)

	require.Eventually(t, func() bool {
		return mgr.IsQuarantined(key) && mgr.IsQuarantined(terminalKey) && mgr.IsQuarantined(budgetKey) &&
			mgr.IsQuarantined(legacyRecoverableKey) && mgr.IsQuarantined(legacyTerminalKey)
	}, 2*time.Second, 5*time.Millisecond)
	require.EqualValues(t, 2, recoverableCalls.Load(), "the generic transient exhausted its configured retry budget before quarantine")
	require.EqualValues(t, 1, terminalCalls.Load())
	require.EqualValues(t, 1, budgetCalls.Load())

	var legacyRecoverableClass, legacyTerminalClass checkpoint.QuarantineClassification
	require.Eventually(t, func() bool {
		recoverableState, recoverableErr := store.WorkSchedule(t.Context(), legacyRecoverableKey)
		terminalState, terminalErr := store.WorkSchedule(t.Context(), legacyTerminalKey)
		legacyRecoverableClass, legacyTerminalClass = recoverableState.QuarantineClassification, terminalState.QuarantineClassification
		return recoverableErr == nil && terminalErr == nil &&
			legacyRecoverableClass == checkpoint.QuarantineRecoverable &&
			legacyTerminalClass == checkpoint.QuarantineTerminal
	}, 2*time.Second, 5*time.Millisecond, "legacy rows receive an explicit classification after their one replay")
	require.GreaterOrEqual(t, legacyRecoverableCalls.Load(), int32(2))
	require.EqualValues(t, 1, legacyTerminalCalls.Load())
	repaired.Store(true)
	require.Eventually(t, func() bool {
		return legacyRecoverableCalls.Load() >= 3 && !mgr.IsQuarantined(legacyRecoverableKey)
	}, 2*time.Second, 5*time.Millisecond, "legacy recoverable work auto-converges after repair")
	require.Eventually(t, func() bool {
		return recoverableCalls.Load() >= 3 && !mgr.IsQuarantined(key)
	}, 2*time.Second, 5*time.Millisecond, "classified recoverable work replays without a resource edit")
	time.Sleep(450 * time.Millisecond)
	require.True(t, mgr.IsQuarantined(terminalKey), "resync must not re-arm terminal invalid-source work")
	require.True(t, mgr.IsQuarantined(budgetKey), "resync must not re-arm terminal budget work")
	require.True(t, mgr.IsQuarantined(legacyTerminalKey), "legacy terminal work remains quarantined")
	require.EqualValues(t, 1, terminalCalls.Load())
	require.EqualValues(t, 1, budgetCalls.Load())
	require.EqualValues(t, 1, legacyTerminalCalls.Load(), "the legacy terminal row is not replayed again")
	legacyTerminalState, err := store.WorkSchedule(t.Context(), legacyTerminalKey)
	require.NoError(t, err)
	require.Equal(t, checkpoint.QuarantineTerminal, legacyTerminalState.QuarantineClassification)
}

func TestResyncDoesNotReviveQuarantinesWithoutOptIn(t *testing.T) {
	key := types.WorkItemKey{Kind: "Other", Namespace: "shop", Name: "item"}
	store, err := checkpoint.OpenDiskStore(t.TempDir(), key.Kind)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seedDiskWork(t, store, key)

	var calls atomic.Int32
	mgr := New().WithLogger(zap.NewNop())
	require.NoError(t, mgr.Register(ReconcilerRegistration{
		Kind: key.Kind,
		Reconciler: testReconciler(func(context.Context, WorkItemKey) types.ReconcileResult {
			calls.Add(1)
			return types.ResultTransient(errors.New("persistent failure"))
		}),
		Cache: newReadyCache(), Disk: store, ResyncInterval: 25 * time.Millisecond, WorkerCount: 1, MaxAttempts: 1,
	}))
	startManager(t, mgr)

	require.Eventually(t, func() bool { return mgr.IsQuarantined(key) }, time.Second, 5*time.Millisecond)
	time.Sleep(100 * time.Millisecond)
	require.True(t, mgr.IsQuarantined(key))
	require.EqualValues(t, 1, calls.Load(), "other kinds retain the existing quarantine policy")
}

func TestTranslationResyncRetriesAfterForbiddenGrant(t *testing.T) {
	key := types.WorkItemKey{Kind: "Translation", Namespace: "shop", Name: "fr"}
	store, err := checkpoint.OpenDiskStore(t.TempDir(), key.Kind)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	seedDiskWork(t, store, key)

	var granted atomic.Bool
	var calls atomic.Int32
	mgr := New().WithLogger(zap.NewNop())
	require.NoError(t, mgr.Register(ReconcilerRegistration{
		Kind: key.Kind,
		Reconciler: testReconciler(func(context.Context, WorkItemKey) types.ReconcileResult {
			calls.Add(1)
			if !granted.Load() {
				return types.ResultTransient(&graphqlclient.Error{
					Message: "permission denied", Extensions: map[string]any{"code": "FORBIDDEN"},
				})
			}
			return types.ResultOK()
		}),
		Cache: newReadyCache(), Disk: store, ResyncInterval: 50 * time.Millisecond,
		RequeueQuarantinedOnResync: true, WorkerCount: 1, MaxAttempts: 1,
	}))
	startManager(t, mgr)

	require.Eventually(t, func() bool { return mgr.IsQuarantined(key) }, time.Second, 5*time.Millisecond)
	schedule, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, checkpoint.QuarantineRecoverable, schedule.QuarantineClassification)
	granted.Store(true)
	require.Eventually(t, func() bool { return calls.Load() >= 2 && !mgr.IsQuarantined(key) },
		time.Second, 5*time.Millisecond, "a later RBAC grant is picked up by Translation resync")
}
