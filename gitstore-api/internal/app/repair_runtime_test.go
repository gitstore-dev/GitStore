// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"go.uber.org/zap"
)

type testRepairProvider struct {
	checkpoints repair.CheckpointStore
	adapters    []repair.Adapter
	feeds       []repair.FeedRunner
}

type guardedRepairProvider struct {
	testRepairProvider
	guard repair.CoverageGuard
}

func (p *guardedRepairProvider) SetRepairCoverageGuard(guard repair.CoverageGuard) { p.guard = guard }

func (p testRepairProvider) RepairCheckpointStore() repair.CheckpointStore { return p.checkpoints }
func (p testRepairProvider) RepairAdapters() []repair.Adapter              { return p.adapters }
func (p testRepairProvider) RepairFeedRunners() []repair.FeedRunner        { return p.feeds }

type testRepairAdapter struct{}

func (testRepairAdapter) Name() string         { return "test-family" }
func (testRepairAdapter) Directions() []string { return []string{"forward", "reverse"} }
func (testRepairAdapter) Discover(context.Context, string, string, int) (repair.Page, error) {
	return repair.Page{Done: true}, nil
}
func (testRepairAdapter) Reconcile(context.Context, repair.Candidate) (repair.Outcome, error) {
	return repair.OutcomeUnchanged, nil
}
func (testRepairAdapter) VerifyCoverage(_ context.Context, lanes map[string]repair.LaneProgress) (repair.CoverageEvidence, error) {
	return repair.CoverageEvidence{
		Epoch:      "authority-generation",
		Directions: []string{"forward", "reverse"},
		VerifiedAt: time.Now(),
		Proof:      []byte(`{"authority":"verified"}`),
	}, nil
}

type testRepairFeed struct{ name string }

func (f testRepairFeed) Name() string { return f.name }
func (testRepairFeed) RunRepairCDC(context.Context, func(context.Context, string, string) error) error {
	return nil
}

type failingRepairFeed struct {
	name   string
	called chan struct{}
}

type lifecycleRepairFeed struct {
	called  chan struct{}
	stopped chan struct{}
}

func (*lifecycleRepairFeed) Name() string { return "test-family" }
func (f *lifecycleRepairFeed) RunRepairCDC(ctx context.Context, _ func(context.Context, string, string) error) error {
	close(f.called)
	<-ctx.Done()
	close(f.stopped)
	return ctx.Err()
}

func (f *failingRepairFeed) Name() string { return f.name }
func (f *failingRepairFeed) RunRepairCDC(context.Context, func(context.Context, string, string) error) error {
	select {
	case <-f.called:
	default:
		close(f.called)
	}
	return errors.New("source identity changed")
}

type failingCASStore struct {
	repair.CheckpointStore
	fail atomic.Bool
}

func (s *failingCASStore) CompareAndSwap(ctx context.Context, family string, version int64, cp repair.Checkpoint) (repair.Checkpoint, error) {
	if s.fail.Load() {
		return repair.Checkpoint{}, errors.New("durable invalidation unavailable")
	}
	return s.CheckpointStore.CompareAndSwap(ctx, family, version, cp)
}

func TestBuildRepairRuntimeUsesDatastoreCapabilities(t *testing.T) {
	if engine, feeds, metrics, err := buildRepairRuntime(struct{}{}, "replica"); err != nil ||
		engine != nil || len(feeds) != 0 || metrics != nil {
		t.Fatalf("unexpected runtime without provider: engine=%v feeds=%d metrics=%v err=%v",
			engine, len(feeds), metrics, err)
	}

	provider := testRepairProvider{
		checkpoints: repair.NewMemoryCheckpointStore(),
		adapters:    []repair.Adapter{testRepairAdapter{}},
		feeds:       []repair.FeedRunner{testRepairFeed{name: "test-family"}},
	}
	engine, feeds, metrics, err := buildRepairRuntime(provider, "replica")
	if err != nil {
		t.Fatal(err)
	}
	if engine == nil || len(feeds) != 1 || metrics == nil {
		t.Fatalf("incomplete runtime: engine=%v feeds=%d metrics=%v", engine, len(feeds), metrics)
	}
	defer metrics.Close()
	if err := engine.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := engine.CheckReady(context.Background()); err != nil {
		t.Fatalf("registered adapter did not establish readiness: %v", err)
	}
}

func TestBuildRepairRuntimeWiresDurableCoverageGuard(t *testing.T) {
	provider := &guardedRepairProvider{testRepairProvider: testRepairProvider{
		checkpoints: repair.NewMemoryCheckpointStore(),
		adapters:    []repair.Adapter{testRepairAdapter{}},
	}}
	engine, _, metrics, err := buildRepairRuntime(provider, "replica")
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	if provider.guard != engine {
		t.Fatal("datastore did not receive the engine-backed durable read guard")
	}
	if _, err := provider.guard.CaptureCoverage(context.Background(), "test-family"); err == nil {
		t.Fatal("read guard accepted missing coverage before startup")
	}
	if err := engine.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	token, err := provider.guard.CaptureCoverage(context.Background(), "test-family")
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Invalidate(context.Background(), "test-family", "concurrent invalidation"); err != nil {
		t.Fatal(err)
	}
	if err := provider.guard.CheckCoverage(context.Background(), "test-family", token); err == nil {
		t.Fatal("read guard accepted durable invalidation after the read")
	}
}

func TestBuildRepairRuntimeRejectsIncompleteProvider(t *testing.T) {
	_, _, _, err := buildRepairRuntime(testRepairProvider{
		checkpoints: repair.NewMemoryCheckpointStore(),
	}, "replica")
	if err == nil {
		t.Fatal("accepted provider without adapters")
	}
	_, _, _, err = buildRepairRuntime(struct {
		repair.FeedProvider
	}{FeedProvider: testRepairProvider{feeds: []repair.FeedRunner{testRepairFeed{name: "feed"}}}}, "replica")
	if err == nil {
		t.Fatal("accepted feed without repair engine")
	}
	_, _, _, err = buildRepairRuntime(testRepairProvider{
		checkpoints: repair.NewMemoryCheckpointStore(),
		adapters:    []repair.Adapter{testRepairAdapter{}},
		feeds:       []repair.FeedRunner{testRepairFeed{name: "unregistered"}},
	}, "replica")
	if err == nil {
		t.Fatal("accepted feed without a matching repair family")
	}
}

func TestRepairFeedFailureBlocksReadinessWhenInvalidationFails(t *testing.T) {
	store := &failingCASStore{CheckpointStore: repair.NewMemoryCheckpointStore()}
	feed := &failingRepairFeed{name: "test-family", called: make(chan struct{})}
	engine, _, metrics, err := buildRepairRuntime(testRepairProvider{
		checkpoints: store,
		adapters:    []repair.Adapter{testRepairAdapter{}},
		feeds:       []repair.FeedRunner{feed},
	}, "replica")
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	if err := engine.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := engine.CheckReady(context.Background()); err != nil {
		t.Fatalf("runtime was not initially ready: %v", err)
	}

	store.fail.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRepairFeed(ctx, feed, engine, zap.NewNop())
	}()
	<-feed.called
	deadline := time.Now().Add(time.Second)
	for engine.Ready(context.Background()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if engine.Ready(context.Background()) {
		cancel()
		<-done
		t.Fatal("failed feed retained readiness while durable invalidation was unavailable")
	}
	cancel()
	<-done
}

func TestServerStartAutomaticallyRunsRepairAndPrivateFeed(t *testing.T) {
	store := repair.NewMemoryCheckpointStore()
	feed := &lifecycleRepairFeed{called: make(chan struct{}), stopped: make(chan struct{})}
	engine, feeds, metrics, err := buildRepairRuntime(testRepairProvider{
		checkpoints: store,
		adapters:    []repair.Adapter{testRepairAdapter{}},
		feeds:       []repair.FeedRunner{feed},
	}, "replica")
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{log: zap.NewNop(), repairEngine: engine, repairFeedRunners: feeds, repairMetrics: metrics}
	server.Start()
	defer server.Close()
	select {
	case <-feed.called:
	case <-time.After(3 * time.Second):
		t.Fatal("Server.Start did not automatically launch the private feed")
	}
	deadline := time.Now().Add(3 * time.Second)
	for !engine.Ready(context.Background()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cp, err := store.Load(context.Background(), "test-family")
	if err != nil {
		t.Fatal(err)
	}
	if !engine.Ready(context.Background()) || len(cp.Lanes) != 2 || cp.Coverage.Epoch == "" {
		t.Fatal("Server.Start did not run bounded discovery and persist verified coverage")
	}
	server.runtimeCancel()
	select {
	case <-feed.stopped:
	case <-time.After(time.Second):
		t.Fatal("server cancellation did not stop the private feed")
	}
}
