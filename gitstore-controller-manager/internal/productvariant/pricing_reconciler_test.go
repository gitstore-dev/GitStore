// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/manager"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pricingMetadataReaderFixture struct {
	current *PricingMetadata
	err     error
	byID    func(context.Context, string, string) (*PricingMetadata, error)
}

func (r *pricingMetadataReaderFixture) PricingMetadataByID(ctx context.Context, namespace, id string) (*PricingMetadata, error) {
	if r.byID != nil {
		return r.byID(ctx, namespace, id)
	}
	return r.current, r.err
}

func (r *pricingMetadataReaderFixture) PricingMetadataByName(context.Context, string, string) (*PricingMetadata, error) {
	return r.current, r.err
}

type pricingStatusClientFixture struct {
	calls int
	err   error
	key   types.WorkItemKey
	patch *status.StatusPatch
	apply func(context.Context, types.WorkItemKey, *status.StatusPatch) error
}

func TestPricingReconcilerRunsLifecycleAfterPricingWithExactUID(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "accepted", true: "unavailable"}[failed], func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			current := &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
			pricing := &pricingStatusClientFixture{}
			if failed {
				pricing.err = types.ErrAPIUnavailable
			}
			lifecycleCalls := 0
			lifecycle := NewReconcilerWithLookup(
				func(context.Context, types.WorkItemKey) (Variant, bool, error) {
					lifecycleCalls++
					require.Equal(t, 1, pricing.calls, "metadata-only pricing must precede lifecycle hydration")
					source := lifecycleVariantFixture()
					source.ID = "replacement-variant"
					return source, true, nil
				}, nil, nil, nil)
			reconciler, err := NewPricingReconciler(store, &pricingMetadataReaderFixture{current: current}, pricing, nil)
			require.NoError(t, err)
			reconciler.WithLifecycle(lifecycle)
			key, err := pricingWorkKey(*current)
			require.NoError(t, err)
			require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key))
			wantCalls := 1
			if failed {
				wantCalls = 0
			}
			require.Equal(t, wantCalls, lifecycleCalls)
		})
	}
}

func (s *pricingStatusClientFixture) Apply(ctx context.Context, key types.WorkItemKey, patch *status.StatusPatch) error {
	if s.apply != nil {
		return s.apply(ctx, key, patch)
	}
	s.calls++
	s.key, s.patch = key, patch
	return s.err
}

type variantCompletionFixture struct {
	calls   int
	err     error
	id      string
	version string
}

func (c *variantCompletionFixture) Complete(ctx context.Context, key types.WorkItemKey, id, version string) error {
	c.calls++
	c.id, c.version = id, version
	return c.err
}

func TestPricingReconcilerCompletesTerminatingUIDWithoutPricingWrites(t *testing.T) {
	for _, mode := range []string{"success", "conflict", "missing", "unavailable", "missing-client"} {
		t.Run(mode, func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			current := &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "8", Terminating: true}
			reader := &pricingMetadataReaderFixture{current: current}
			writer := &pricingStatusClientFixture{}
			completion := &variantCompletionFixture{}
			switch mode {
			case "conflict":
				completion.err = types.ErrConflict
			case "missing":
				completion.err = types.ErrNotFound
			case "unavailable":
				completion.err = errors.New("guarded completion unavailable")
			}
			reconciler, err := NewPricingReconciler(store, reader, writer, nil)
			require.NoError(t, err)
			if mode != "missing-client" {
				reconciler.WithCompletion(completion)
			}
			key, err := pricingWorkKey(*current)
			require.NoError(t, err)
			result := reconciler.Reconcile(t.Context(), key)
			require.Zero(t, writer.calls, "terminating work must not publish pricing status")
			if mode == "success" {
				require.IsType(t, types.Success{}, result)
			} else {
				require.IsType(t, types.RequeueAfter{}, result, "unproved completion must retain durable retry")
			}
			if mode != "missing-client" {
				require.Equal(t, 1, completion.calls)
				require.Equal(t, current.ID, completion.id)
				require.Equal(t, current.ResourceVersion, completion.version)
			}
		})
	}
}

func TestVariantLostCompletionResponseReloadsExactUIDBeforeCompleting(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(map[bool]string{false: "still-present", true: "absent"}[absent], func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			current := &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "8", Terminating: true}
			var removed atomic.Bool
			var completions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
				var operation struct {
					Query     string
					Variables map[string]any
				}
				require.NoError(t, json.NewDecoder(request.Body).Decode(&operation))
				w.Header().Set("Content-Type", "application/json")
				require.Contains(t, operation.Query, "completeProductVariantDeletion")
				require.Equal(t, current.ID, operation.Variables["input"].(map[string]any)["id"])
				completions.Add(1)
				removed.Store(absent)
				_, _ = w.Write([]byte(`{"errors":[{"message":"completion acknowledgement lost","extensions":{"code":"INTERNAL_SERVER_ERROR"}}]}`))
			}))
			defer server.Close()
			client := graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token"))
			reader := &pricingMetadataReaderFixture{byID: func(context.Context, string, string) (*PricingMetadata, error) {
				if removed.Load() {
					return nil, nil
				}
				return current, nil
			}}
			writer := &pricingStatusClientFixture{}
			reconciler, err := NewPricingReconciler(store, reader, writer, nil)
			require.NoError(t, err)
			reconciler.WithCompletion(status.NewGraphQLProductVariantCompletionClient(client))
			key, err := pricingWorkKey(*current)
			require.NoError(t, err)
			require.NoError(t, store.Enqueue(t.Context(), key))
			require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key),
				"an ambiguous completion response must retain the UID obligation")
			result := reconciler.Reconcile(t.Context(), key)
			if absent {
				require.IsType(t, types.Success{}, result)
			} else {
				require.IsType(t, types.RequeueAfter{}, result, "a live source must still retry completion")
			}
			wantCompletions := 2
			if absent {
				wantCompletions = 1
			}
			require.EqualValues(t, wantCompletions, completions.Load(), "an absent source must not be completed by name")
			require.Zero(t, writer.calls)
		})
	}
}

func TestPricingReconcilerHandoffsNameWorkBeforeAcknowledgement(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	reader := &pricingMetadataReaderFixture{current: &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}}
	writer := &pricingStatusClientFixture{}
	reconciler, err := NewPricingReconciler(store, reader, writer, nil)
	require.NoError(t, err)
	result := reconciler.Reconcile(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"})
	require.IsType(t, types.Success{}, result)
	work, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, work, 1, "source work was acknowledged before a UID obligation became durable")
	require.Zero(t, writer.calls)
	result = reconciler.Reconcile(t.Context(), work[0].Key)
	require.IsType(t, types.Success{}, result)
	require.Equal(t, types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}, writer.key)
	require.Equal(t, &status.StatusPatch{UID: "opaque-variant", ResourceVersion: "7"}, writer.patch)
}

func TestPricingReconcilerNameWorkRequiresDurableUIDHandoff(t *testing.T) {
	for _, mode := range []string{"lookup-error", "wrong-name", "missing-version"} {
		t.Run(mode, func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			current := &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
			reader := &pricingMetadataReaderFixture{current: current}
			switch mode {
			case "lookup-error":
				reader.err = errors.New("metadata lookup unavailable")
			case "wrong-name":
				current.Name = "other"
			case "missing-version":
				current.ResourceVersion = ""
			}
			writer := &pricingStatusClientFixture{}
			reconciler, err := NewPricingReconciler(store, reader, writer, nil)
			require.NoError(t, err)
			result := reconciler.Reconcile(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"})
			require.IsType(t, types.RequeueAfter{}, result)
			require.Zero(t, writer.calls)
			pending, err := store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Empty(t, pending, "failed handoff invented a UID obligation")
		})
	}
}

func TestPricingReconcilerRetainsOperationalAndIdentityFailures(t *testing.T) {
	for _, mode := range []string{"lookup", "conflict", "lost-response", "unavailable", "permission", "dependency", "overload", "wrong-id", "wrong-namespace"} {
		t.Run(mode, func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			current := &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
			reader := &pricingMetadataReaderFixture{current: current}
			writer := &pricingStatusClientFixture{}
			switch mode {
			case "lookup":
				reader.err = errors.New("lookup unavailable")
			case "conflict":
				writer.err = types.ErrConflict
			case "lost-response":
				writer.err = context.DeadlineExceeded
			case "unavailable":
				writer.err = errors.New("compiler unavailable")
			case "permission", "dependency", "overload":
				code := map[string]string{
					"permission": "FORBIDDEN",
					"dependency": "PRICING_VALIDATION_UNAVAILABLE",
					"overload":   "PRICING_VALIDATION_BACKPRESSURE",
				}[mode]
				writer.err = &graphqlclient.Error{Message: mode, Extensions: map[string]any{"code": code}}
			case "wrong-id":
				current.ID = "opaque-replacement"
			case "wrong-namespace":
				current.Namespace = "elsewhere"
			}
			key, err := pricingWorkKey(PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"})
			require.NoError(t, err)
			require.NoError(t, store.Enqueue(t.Context(), key))
			reconciler, err := NewPricingReconciler(store, reader, writer, nil)
			require.NoError(t, err)
			result := reconciler.Reconcile(t.Context(), key)
			require.IsType(t, types.RequeueAfter{}, result)
			require.Positive(t, result.(types.RequeueAfter).After)
			pending, err := store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			if mode == "lookup" || mode == "wrong-id" || mode == "wrong-namespace" {
				require.Zero(t, writer.calls)
			}
		})
	}
}

func TestPricingReconcilerCompletesAbsentNameAndUIDWork(t *testing.T) {
	for _, byUID := range []bool{false, true} {
		t.Run(map[bool]string{false: "name", true: "uid"}[byUID], func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			writer := &pricingStatusClientFixture{}
			reconciler, err := NewPricingReconciler(store, &pricingMetadataReaderFixture{}, writer, nil)
			require.NoError(t, err)
			key, err := pricingWorkKey(PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"})
			require.NoError(t, err)
			if !byUID {
				key.Name = "blue"
			}
			result := reconciler.Reconcile(t.Context(), key)
			require.IsType(t, types.Success{}, result)
			require.Zero(t, writer.calls)
			pending, err := store.Pending(t.Context(), "", 10)
			require.NoError(t, err)
			require.Empty(t, pending, "absent name work must not invent a UID handoff")
		})
	}
}

func TestPricingReconcilerReloadsVersionAfterConflictOrLostResponse(t *testing.T) {
	for _, failure := range []error{types.ErrConflict, context.DeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			current := &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
			reader := &pricingMetadataReaderFixture{current: current}
			writer := &pricingStatusClientFixture{err: failure}
			reconciler, err := NewPricingReconciler(store, reader, writer, nil)
			require.NoError(t, err)
			key, err := pricingWorkKey(*current)
			require.NoError(t, err)
			require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key))
			require.Equal(t, "7", writer.patch.ResourceVersion)
			current.ResourceVersion = "9"
			writer.err = nil
			require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), key))
			require.Equal(t, &status.StatusPatch{UID: "opaque-variant", ResourceVersion: "9"}, writer.patch)
			require.Equal(t, 2, writer.calls)
		})
	}
}

func TestPricingReconcilerWriteNotFoundReloadsExactUID(t *testing.T) {
	for _, absent := range []bool{false, true} {
		t.Run(map[bool]string{false: "still-present", true: "absent"}[absent], func(t *testing.T) {
			store := openPricingSweepStore(t, t.TempDir())
			defer store.Close()
			metadata := PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
			reader := &pricingMetadataReaderFixture{current: &metadata}
			writer := &pricingStatusClientFixture{err: types.ErrNotFound}
			reconciler, err := NewPricingReconciler(store, reader, writer, nil)
			require.NoError(t, err)
			key, err := pricingWorkKey(metadata)
			require.NoError(t, err)
			require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key))
			if absent {
				reader.current = nil
				require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), key))
				require.Equal(t, 1, writer.calls)
			} else {
				require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key))
				require.Equal(t, 2, writer.calls)
			}
		})
	}
}

func TestPricingReconcilerSharesSixteenWorkerLimit(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	entered := make(chan struct{}, 16)
	release := make(chan struct{})
	var workers sync.WaitGroup
	defer workers.Wait()
	defer close(release)
	reader := &pricingMetadataReaderFixture{byID: func(ctx context.Context, namespace, id string) (*PricingMetadata, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 10*time.Second {
			return nil, errors.New("missing bounded pricing worker deadline")
		}
		entered <- struct{}{}
		select {
		case <-release:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	key, err := pricingWorkKey(PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"})
	require.NoError(t, err)
	for range 16 {
		reconciler, err := NewPricingReconciler(store, reader, &pricingStatusClientFixture{}, nil)
		require.NoError(t, err)
		workers.Go(func() {
			reconciler.Reconcile(t.Context(), key)
		})
	}
	for range 16 {
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("pricing workers did not enter their bounded turns")
		}
	}
	extra, err := NewPricingReconciler(store, reader, &pricingStatusClientFixture{}, nil)
	require.NoError(t, err)
	require.IsType(t, types.RequeueAfter{}, extra.Reconcile(t.Context(), key))
	require.Empty(t, entered, "busy worker performed a metadata lookup")
}

func TestPricingReconcilerInvalidReservedKeysCannotReachAPI(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	writer := &pricingStatusClientFixture{}
	reader := &pricingMetadataReaderFixture{byID: func(context.Context, string, string) (*PricingMetadata, error) {
		t.Fatal("invalid work reached metadata API")
		return nil, nil
	}}
	reconciler, err := NewPricingReconciler(store, reader, writer, nil)
	require.NoError(t, err)
	for _, name := range []string{"~pricing/", "~pricing/sweep", "~pricing/=invalid", "~pricing/YR"} {
		require.IsType(t, types.TerminalFailure{}, reconciler.Reconcile(t.Context(), types.WorkItemKey{
			Kind: "ProductVariant", Namespace: "shop", Name: name,
		}))
	}
	require.Zero(t, writer.calls)
}

func TestPricingReconcilerRejectsSweepOnDifferentCheckpoint(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	other := openPricingSweepStore(t, t.TempDir())
	defer other.Close()
	sweep, err := NewPricingSweep(other, &pricingSweepSourceFixture{})
	require.NoError(t, err)
	reconciler, err := NewPricingReconciler(store, &pricingMetadataReaderFixture{}, &pricingStatusClientFixture{}, sweep)
	require.Error(t, err)
	require.Nil(t, reconciler)
}

func TestPricingReconcilerSweepWorkNeverAcknowledgesOngoingTraversal(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	source := &pricingSweepSourceFixture{variants: func(context.Context, string, string, int) (PricingMetadataPage, error) {
		return PricingMetadataPage{}, nil
	}}
	sweep, err := NewPricingSweep(store, source)
	require.NoError(t, err)
	now := time.Now().UTC()
	sweep.now = func() time.Time { return now }
	reconciler, err := NewPricingReconciler(store, &pricingMetadataReaderFixture{}, &pricingStatusClientFixture{}, sweep)
	require.NoError(t, err)
	require.NoError(t, store.Enqueue(t.Context(), PricingSweepWorkKey()))
	first := reconciler.Reconcile(t.Context(), PricingSweepWorkKey())
	require.IsType(t, types.RequeueAfter{}, first)
	require.Positive(t, first.(types.RequeueAfter).After)
	completed := reconciler.Reconcile(t.Context(), PricingSweepWorkKey())
	require.IsType(t, types.RequeueAfter{}, completed)
	require.Equal(t, time.Minute, completed.(types.RequeueAfter).After)
	delayed := reconciler.Reconcile(t.Context(), PricingSweepWorkKey())
	require.IsType(t, types.RequeueAfter{}, delayed)
	require.Positive(t, delayed.(types.RequeueAfter).After)
	require.Equal(t, 1, source.variantCalls, "persisted pass delay was bypassed")
	pending, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, PricingSweepWorkKey(), pending[0].Key)
}

func TestPricingReconcilerOperationalDeadlineSurvivesManagerRestart(t *testing.T) {
	dir := t.TempDir()
	store := openPricingSweepStore(t, dir)
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	current := &PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
	key, err := pricingWorkKey(*current)
	require.NoError(t, err)
	require.NoError(t, store.Enqueue(t.Context(), key))
	reconciler, err := NewPricingReconciler(store, &pricingMetadataReaderFixture{current: current},
		&pricingStatusClientFixture{err: errors.New("compiler unavailable")}, nil)
	require.NoError(t, err)
	synced := cache.New[PricingMetadata]()
	synced.MarkSynced()
	mgr := manager.New()
	require.NoError(t, mgr.Register(manager.ReconcilerRegistration{
		Kind: "ProductVariant", Reconciler: reconciler, Cache: synced, Disk: store,
		WorkerCount: 1, MaxAttempts: 1,
	}))
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case err := <-stopped:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Error("manager did not stop")
			}
		})
	}
	defer stop()
	var captured checkpoint.DiskSchedule
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		schedule, err := store.WorkSchedule(t.Context(), key)
		require.NoError(collect, err)
		require.Greater(collect, schedule.Due, time.Now().UnixMilli())
		captured = schedule
	}, 3*time.Second, 10*time.Millisecond)
	stop()
	require.Zero(t, captured.Attempts)
	require.Zero(t, captured.QuarantinedAt)
	require.NoError(t, store.Close())
	store, err = checkpoint.OpenDiskStore(dir, "ProductVariant")
	require.NoError(t, err)
	retained, err := store.WorkSchedule(t.Context(), key)
	require.NoError(t, err)
	require.Equal(t, captured, retained)
	ready, err := store.Ready(t.Context(), 10)
	require.NoError(t, err)
	require.Empty(t, ready, "restart ignored the persisted retry deadline")
	pending, poison, err := store.WorkCounts(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, pending)
	require.Zero(t, poison, "operational pricing failure exhausted generic quarantine budget")
}

func TestPricingControllersRetainIndependentRetriesAcrossRestartAndRediscovery(t *testing.T) {
	for _, mode := range []string{"conflicting-actors", "committed-lost-response", "lifecycle-generation-drift"} {
		t.Run(mode, func(t *testing.T) {
			lostResponse := mode == "committed-lost-response"
			generationDrift := mode == "lifecycle-generation-drift"
			metadata := PricingMetadata{ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
			var mu sync.Mutex
			var attempts []string
			commits := 0
			entered, release := make(chan struct{}, 2), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			var writer status.StatusClient = &pricingStatusClientFixture{apply: func(ctx context.Context, _ types.WorkItemKey, patch *status.StatusPatch) error {
				mu.Lock()
				attempts = append(attempts, patch.ResourceVersion)
				firstTurn := len(attempts) <= 2
				mu.Unlock()
				if firstTurn {
					entered <- struct{}{}
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				mu.Lock()
				defer mu.Unlock()
				if patch.UID != metadata.ID || patch.ResourceVersion != metadata.ResourceVersion {
					return types.ErrConflict
				}
				if commits == 0 {
					metadata.ResourceVersion = "8"
					commits++
					if lostResponse {
						return context.DeadlineExceeded
					}
				}
				return nil
			}}
			var generation atomic.Int64
			if generationDrift {
				generation.Store(4)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					var input struct {
						Variables map[string]map[string]any `json:"variables"`
					}
					require.NoError(t, json.NewDecoder(request.Body).Decode(&input))
					patch := input.Variables["input"]
					require.Equal(t, metadata.ID, patch["id"])
					if patch["observedGeneration"] == nil {
						mu.Lock()
						attempts = append(attempts, patch["resourceVersion"].(string))
						firstTurn := len(attempts) <= 2
						mu.Unlock()
						if firstTurn {
							entered <- struct{}{}
							select {
							case <-release:
							case <-request.Context().Done():
								return
							}
						}
					} else {
						require.Equal(t, float64(3), patch["observedGeneration"])
					}
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
						"updateProductVariantStatus": map[string]any{"productVariant": map[string]any{
							"id": metadata.ID, "metadata": map[string]any{
								"name": metadata.Name, "namespace": metadata.Namespace,
								"resourceVersion": metadata.ResourceVersion, "generation": generation.Load(),
							},
						}},
					}}))
				}))
				t.Cleanup(server.Close)
				writer = status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			}
			reader := &pricingMetadataReaderFixture{byID: func(context.Context, string, string) (*PricingMetadata, error) {
				mu.Lock()
				defer mu.Unlock()
				snapshot := metadata
				return &snapshot, nil
			}}
			start := func(store *checkpoint.DiskStore) func() {
				reconciler, err := NewPricingReconciler(store, reader, writer, nil)
				require.NoError(t, err)
				if generationDrift {
					reconciler.WithLifecycle(NewReconcilerWithLookup(
						func(context.Context, types.WorkItemKey) (Variant, bool, error) {
							return lifecycleVariantFixture(), true, nil
						},
						func(context.Context, types.WorkItemKey) (Parent, bool, error) {
							return Parent{ID: "opaque-product", Namespace: metadata.Namespace,
								Name: "shirt", ResourceVersion: "9"}, true, nil
						}, writer, nil))
				}
				synced := cache.New[PricingMetadata]()
				synced.MarkSynced()
				mgr := manager.New()
				require.NoError(t, mgr.Register(manager.ReconcilerRegistration{
					Kind: "ProductVariant", Reconciler: reconciler, Cache: synced, Disk: store,
					WorkerCount: 1, MaxAttempts: 1,
				}))
				ctx, cancel := context.WithCancel(t.Context())
				stopped := make(chan error, 1)
				go func() { stopped <- mgr.Start(ctx) }()
				var once sync.Once
				stop := func() {
					once.Do(func() {
						cancel()
						select {
						case err := <-stopped:
							require.NoError(t, err)
						case <-time.After(3 * time.Second):
							t.Error("pricing controller did not stop")
						}
					})
				}
				t.Cleanup(stop)
				return stop
			}
			dirs := []string{t.TempDir(), t.TempDir()}
			stores := make([]*checkpoint.DiskStore, len(dirs))
			t.Cleanup(func() {
				for _, store := range stores {
					if store != nil {
						_ = store.Close()
					}
				}
			})
			stops := make([]func(), len(dirs))
			key, err := pricingWorkKey(metadata)
			require.NoError(t, err)
			for i, dir := range dirs {
				stores[i] = openPricingSweepStore(t, dir)
				require.NoError(t, stores[i].Enqueue(t.Context(), key))
				stops[i] = start(stores[i])
			}
			for range stores {
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("independent controllers did not both reach the guarded write")
				}
			}
			unblock()
			wantPending := uint64(1)
			if lostResponse || generationDrift {
				wantPending = 2
			}
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				var pending uint64
				for _, store := range stores {
					count, poison, err := store.WorkCounts(t.Context())
					require.NoError(collect, err)
					require.Zero(collect, poison)
					pending += count
					if count != 0 {
						schedule, err := store.WorkSchedule(t.Context(), key)
						require.NoError(collect, err)
						require.Greater(collect, schedule.Due, time.Now().UnixMilli())
					}
				}
				require.Equal(collect, wantPending, pending)
			}, 3*time.Second, 10*time.Millisecond)
			for _, stop := range stops {
				stop()
			}
			generation.Store(3)
			for i, dir := range dirs {
				before, err := stores[i].WorkSchedule(t.Context(), key)
				require.NoError(t, err)
				require.NoError(t, stores[i].Close())
				stores[i], err = checkpoint.OpenDiskStore(dir, "ProductVariant")
				require.NoError(t, err)
				after, err := stores[i].WorkSchedule(t.Context(), key)
				require.NoError(t, err)
				require.Equal(t, before, after, "a controller restart changed its own retry obligation")
				source := &pricingSweepSourceFixture{variants: func(ctx context.Context, _, _ string, _ int) (PricingMetadataPage, error) {
					snapshot, err := reader.PricingMetadataByID(ctx, "shop", "opaque-variant")
					return PricingMetadataPage{Items: []PricingMetadata{*snapshot}}, err
				}}
				sweep, err := NewPricingSweep(stores[i], source)
				require.NoError(t, err)
				for range 2 {
					_, err := sweep.Advance(t.Context())
					require.NoError(t, err)
				}
				if before.Token != 0 {
					retained, err := stores[i].WorkSchedule(t.Context(), key)
					require.NoError(t, err)
					require.Equal(t, before, retained, "sweep rediscovery renewed a retained retry")
				}
				stops[i] = start(stores[i])
			}
			require.EventuallyWithT(t, func(collect *assert.CollectT) {
				for _, store := range stores {
					pending, poison, err := store.WorkCounts(t.Context())
					require.NoError(collect, err)
					require.Zero(collect, pending)
					require.Zero(collect, poison)
				}
			}, 8*time.Second, 10*time.Millisecond)
			for _, stop := range stops {
				stop()
			}
			mu.Lock()
			defer mu.Unlock()
			if generationDrift {
				require.Zero(t, commits, "response drift must not rewrite the observed source")
				require.Equal(t, []string{"7", "7", "7", "7"}, attempts)
			} else {
				require.Equal(t, 1, commits)
				require.Equal(t, []string{"7", "7", "8", "8"}, attempts)
			}
		})
	}
}

func TestPricingReconcilerReplacedUIDWorkNeverReachesTheReplacement(t *testing.T) {
	store := openPricingSweepStore(t, t.TempDir())
	defer store.Close()
	original := PricingMetadata{ID: "opaque-original", Namespace: "shop", Name: "blue", ResourceVersion: "7"}
	replacement := PricingMetadata{ID: "opaque-replacement", Namespace: "shop", Name: "blue", ResourceVersion: "8"}
	reader := &pricingMetadataReaderFixture{byID: func(_ context.Context, _, id string) (*PricingMetadata, error) {
		if id == replacement.ID {
			return &replacement, nil
		}
		return nil, nil // the original incarnation is gone
	}}
	writer := &pricingStatusClientFixture{}
	reconciler, err := NewPricingReconciler(store, reader, writer, nil)
	require.NoError(t, err)
	originalKey, err := pricingWorkKey(original)
	require.NoError(t, err)
	replacementKey, err := pricingWorkKey(replacement)
	require.NoError(t, err)
	require.NotEqual(t, originalKey, replacementKey)

	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), originalKey))
	require.Zero(t, writer.calls, "work for a replaced UID must not write to the same-name replacement")

	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), replacementKey))
	require.Equal(t, 1, writer.calls)
	require.Equal(t, replacement.ID, writer.patch.UID)
	require.Equal(t, replacement.ResourceVersion, writer.patch.ResourceVersion)
}
