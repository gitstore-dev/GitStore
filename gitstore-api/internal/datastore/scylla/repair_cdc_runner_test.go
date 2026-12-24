// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

type repairCDCPollingTestStore struct {
	repair.CheckpointStore
	mu       sync.Mutex
	saves    map[string]int
	acquires map[string]int
	onLoad   func(context.Context, repair.Checkpoint) error
}

func (s *repairCDCPollingTestStore) Load(ctx context.Context, family string) (repair.Checkpoint, error) {
	cp, err := s.CheckpointStore.Load(ctx, family)
	if err != nil || family != repairCDCFamily {
		return cp, err
	}
	s.mu.Lock()
	hook := s.onLoad
	s.onLoad = nil
	s.mu.Unlock()
	if hook != nil {
		err = hook(ctx, cp)
	}
	return cp, err
}

func (s *repairCDCPollingTestStore) Acquire(ctx context.Context, family, holder string, now time.Time, ttl time.Duration) (repair.Lease, bool, error) {
	s.mu.Lock()
	s.acquires[family]++
	s.mu.Unlock()
	return s.CheckpointStore.Acquire(ctx, family, holder, now, ttl)
}

func (s *repairCDCPollingTestStore) Save(ctx context.Context, lease repair.Lease, version int64, cp repair.Checkpoint) (repair.Checkpoint, error) {
	next, err := s.CheckpointStore.Save(ctx, lease, version, cp)
	if err == nil {
		s.mu.Lock()
		s.saves[lease.Family]++
		s.mu.Unlock()
	}
	return next, err
}

func (s *repairCDCPollingTestStore) counts(family string) (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saves[family], s.acquires[family]
}

type repairCDCPollingTestSink struct {
	*repairCDCEngineSink
	alwaysWrite bool
}

func (s repairCDCPollingTestSink) OnRepairCDCQueryCompleted(ctx context.Context, generation time.Time, table, stream string, end gocql.UUID) error {
	if !s.alwaysWrite {
		return s.repairCDCEngineSink.OnRepairCDCQueryCompleted(ctx, generation, table, stream, end)
	}
	// Execute the previous per-poll persistence path for measured comparison.
	return s.update(ctx, func(cp *repair.Checkpoint) error {
		if _, err := repairCDCValidateCompletion(*cp, generation, stream, end); err != nil {
			return err
		}
		source := cp.Sources[repairCDCStreamKey+stream]
		source.Cursor, source.CaughtUp, source.InvalidReason = end.String(), true, ""
		cp.Sources[repairCDCStreamKey+stream] = source
		repairCDCClearCaughtUp(cp)
		return nil
	})
}

func repairCDCPollingFixture(t *testing.T, alwaysWrite bool) (*repairCDCPollingTestStore, *repairCDCLeasedState, *RepairCDCProgress, *repairCDCEngineSink, *repairCDCConsumer, time.Time, *time.Time) {
	t.Helper()
	ctx := context.Background()
	store := &repairCDCPollingTestStore{
		CheckpointStore: repair.NewMemoryCheckpointStore(),
		saves:           make(map[string]int), acquires: make(map[string]int),
	}
	now := time.Now().UTC()
	generation := now.Add(-2 * time.Minute)
	lease, ok, err := store.Acquire(ctx, repairCDCLeaseFamily, "polling", now, repairCDCLeaseTTL)
	if err != nil || !ok {
		t.Fatalf("acquire private lease: %v %v", ok, err)
	}
	state := &repairCDCLeasedState{store: store, lease: lease}
	sink := &repairCDCEngineSink{
		store: store, guard: state.renew,
		invalidate: func(context.Context, string, string) error { return nil },
	}
	progress, err := NewRepairCDCProgressManager(repairCDCFamily, "table", "schema", time.Hour, sink, state, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if err := progress.Seed(ctx, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := progress.StartGeneration(ctx, generation); err != nil {
		t.Fatal(err)
	}
	stream := scyllacdc.StreamID{1}
	table := "ks." + repairCDCTable
	if err := sink.OnRepairCDCGeneration(ctx, generation, table, []string{stream.String()}); err != nil {
		t.Fatal(err)
	}
	consumer := &repairCDCConsumer{
		slots: make(chan struct{}, repairCDCConcurrency), progress: progress,
		sink:       repairCDCPollingTestSink{repairCDCEngineSink: sink, alwaysWrite: alwaysWrite},
		generation: generation, table: table, stream: stream.String(),
		reporter: repairCDCSourceTestReporter(func(ctx context.Context, position scyllacdc.Progress) error {
			return progress.SaveProgress(ctx, generation, table, stream, position)
		}),
	}
	if err := consumer.QueryCompleted(ctx, gocql.MinTimeUUID(now)); err != nil {
		t.Fatal(err)
	}
	return store, state, progress, sink, consumer, generation, &now
}

func TestRepairCDCCaughtUpEmptyPollingWritesAndRestart(t *testing.T) {
	for _, alwaysWrite := range []bool{true, false} {
		name := "optimized"
		if alwaysWrite {
			name = "previous-persistence"
		}
		t.Run(name, func(t *testing.T) {
			store, state, _, sink, consumer, generation, now := repairCDCPollingFixture(t, alwaysWrite)
			ctx := context.Background()
			rootBefore, acquireBefore := store.counts(repairCDCFamily)
			privateBefore, _ := store.counts(repairCDCLeaseFamily)
			var frontier gocql.UUID
			for i := 1; i <= 100; i++ {
				frontier = gocql.MinTimeUUID(now.Add(time.Duration(i) * time.Millisecond))
				if err := consumer.QueryCompleted(ctx, frontier); err != nil {
					t.Fatal(err)
				}
			}
			rootAfter, acquireAfter := store.counts(repairCDCFamily)
			privateAfter, _ := store.counts(repairCDCLeaseFamily)
			expectedRoot := 0
			if alwaysWrite {
				expectedRoot = 100
			}
			if rootAfter-rootBefore != expectedRoot || acquireAfter-acquireBefore != expectedRoot ||
				privateAfter-privateBefore != 100 {
				t.Fatalf("poll writes: root=%d acquire=%d private=%d", rootAfter-rootBefore, acquireAfter-acquireBefore, privateAfter-privateBefore)
			}
			t.Logf("100 advancing empty polls: root saves=%d root lease acquisitions=%d private saves=%d",
				rootAfter-rootBefore, acquireAfter-acquireBefore, privateAfter-privateBefore)
			if err := consumer.QueryCompleted(ctx, frontier); err != nil {
				t.Fatal(err)
			}
			if got, _ := store.counts(repairCDCLeaseFamily); got != privateAfter {
				t.Fatalf("identical frontier rewrote private checkpoint: %d -> %d", privateAfter, got)
			}
			restarted, err := NewRepairCDCProgressManager(repairCDCFamily, "table", "schema", time.Hour, sink, state, func() time.Time { return *now })
			if err != nil {
				t.Fatal(err)
			}
			if err := restarted.StartGeneration(ctx, generation); err != nil {
				t.Fatal(err)
			}
			position, err := restarted.GetProgress(ctx, generation, consumer.table, scyllacdc.StreamID{1})
			if err != nil || position.LastProcessedRecordTime != frontier {
				t.Fatalf("restart lost durable frontier: %+v %v", position, err)
			}
		})
	}
}

func TestRepairCDCCaughtUpPollingObservesInvalidationEventsAndFailure(t *testing.T) {
	store, state, _, sink, consumer, generation, now := repairCDCPollingFixture(t, false)
	ctx := context.Background()
	cp, err := store.Load(ctx, repairCDCFamily)
	if err != nil {
		t.Fatal(err)
	}
	for key, source := range cp.Sources {
		source.CaughtUp = false
		cp.Sources[key] = source
	}
	cp.Coverage = repair.CoverageState{InvalidReason: "new verification cycle"}
	if _, err := store.CompareAndSwap(ctx, repairCDCFamily, cp.Version, cp); err != nil {
		t.Fatal(err)
	}
	before, _ := store.counts(repairCDCFamily)
	frontier := gocql.MinTimeUUID(now.Add(time.Millisecond))
	if err := consumer.QueryCompleted(ctx, frontier); err != nil {
		t.Fatal(err)
	}
	after, _ := store.counts(repairCDCFamily)
	cp, err = store.Load(ctx, repairCDCFamily)
	if err != nil || after-before != 1 || !cp.Sources[repairCDCSourceKey].CaughtUp ||
		cp.Coverage.InvalidReason != "new verification cycle" {
		t.Fatalf("reset was skipped or coverage restored: %+v saves=%d %v", cp, after-before, err)
	}
	shortenRepairCDCConflictWindow(t)
	effectErr := error(datastore.ErrConflict)
	effects := 0
	sink.apply = func(context.Context, string, time.Time, string) error {
		effects++
		return effectErr
	}
	change := RepairCDCChange{
		Family: repairCDCFamily, Table: consumer.table, Namespace: "ns", UID: "uid",
		CreationTimestamp: now.Add(-time.Hour), Generation: generation,
		Position: gocql.MinTimeUUID(now.Add(2 * time.Millisecond)), StreamID: consumer.stream,
	}
	if err := consumer.apply(ctx, change.Position, []RepairCDCChange{change}); err != nil {
		t.Fatalf("contended effect stopped the reader: %v", err)
	}
	cp, _ = store.Load(ctx, repairCDCFamily)
	if cp.Sources[repairCDCSourceKey].CaughtUp || len(cp.Sources[repairCDCSourceKey].Pending) != 1 {
		t.Fatal("new work was hidden by empty-poll optimization")
	}
	effectErr = nil
	restarted := &repairCDCEngineSink{store: store, guard: state.renew, invalidate: sink.invalidate, apply: sink.apply}
	if err := restarted.resume(ctx); err != nil {
		t.Fatal(err)
	}
	if err := consumer.QueryCompleted(ctx, change.Position); err != nil {
		t.Fatal(err)
	}
	cp, _ = store.Load(ctx, repairCDCFamily)
	if effects < 2 || len(cp.Sources[repairCDCSourceKey].Pending) != 0 ||
		!cp.Sources[repairCDCSourceKey].CaughtUp || cp.Coverage.InvalidReason == "" {
		t.Fatalf("recovery/proof weakened: %+v effects=%d", cp, effects)
	}
	if err := sink.OnRepairCDCQueryCompleted(ctx, generation.Add(time.Second), consumer.table, consumer.stream, change.Position); err == nil {
		t.Fatal("changed generation was skipped")
	}
	if err := sink.OnRepairCDCQueryCompleted(ctx, generation, consumer.table, "unknown", change.Position); err == nil {
		t.Fatal("unknown stream was skipped")
	}
	if err := sink.OnRepairCDCQueryCompleted(ctx, generation, consumer.table, consumer.stream, frontier); err == nil {
		t.Fatal("backwards frontier was skipped")
	}
	sink.guard = func(context.Context) error { return repair.ErrLeaseLost }
	if err := consumer.QueryCompleted(ctx, change.Position); !errors.Is(err, repair.ErrLeaseLost) {
		t.Fatalf("caught-up stale owner acknowledged: %v", err)
	}
	sink.guard = state.renew
	*now = now.Add(2 * time.Hour)
	if err := consumer.QueryCompleted(ctx, change.Position); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("identical expired frontier bypassed retention: %v", err)
	}
	cp, _ = store.Load(ctx, repairCDCFamily)
	if cp.Sources[repairCDCSourceKey].CaughtUp || cp.Coverage.InvalidReason == "" {
		t.Fatal("retention failure retained catch-up readiness")
	}
}

func TestRepairCDCIdenticalPrivateFrontierStillFencesTakeover(t *testing.T) {
	store, _, progress, _, consumer, generation, now := repairCDCPollingFixture(t, false)
	if _, ok, err := store.Acquire(context.Background(), repairCDCLeaseFamily, "replacement", now.Add(time.Minute), repairCDCLeaseTTL); err != nil || !ok {
		t.Fatalf("takeover: %v %v", ok, err)
	}
	err := progress.SaveProgress(context.Background(), generation, consumer.table, scyllacdc.StreamID{1},
		scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(*now)})
	if !errors.Is(err, repair.ErrLeaseLost) {
		t.Fatalf("identical frontier bypassed fencing: %v", err)
	}
}

func TestRepairCDCPollingCannotOverwriteConcurrentInvalidation(t *testing.T) {
	store, _, _, _, consumer, _, now := repairCDCPollingFixture(t, false)
	store.onLoad = func(ctx context.Context, cp repair.Checkpoint) error {
		sources := make(map[string]repair.SourceProgress, len(cp.Sources))
		for key, source := range cp.Sources {
			source.CaughtUp = false
			sources[key] = source
		}
		cp.Sources = sources
		cp.Coverage = repair.CoverageState{InvalidReason: "other replica invalidated"}
		_, err := store.CheckpointStore.CompareAndSwap(ctx, repairCDCFamily, cp.Version, cp)
		return err
	}
	ctx := context.Background()
	before, acquisitions := store.counts(repairCDCFamily)
	if err := consumer.QueryCompleted(ctx, gocql.MinTimeUUID(now.Add(time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	cp, err := store.Load(ctx, repairCDCFamily)
	after, acquired := store.counts(repairCDCFamily)
	if err != nil || cp.Sources[repairCDCSourceKey].CaughtUp || after != before || acquired != acquisitions {
		t.Fatalf("no-op overwrote invalidation: %+v saves=%d acquisitions=%d %v", cp, after-before, acquired-acquisitions, err)
	}
	if err := consumer.QueryCompleted(ctx, gocql.MinTimeUUID(now.Add(2*time.Millisecond))); err != nil {
		t.Fatal(err)
	}
	cp, err = store.Load(ctx, repairCDCFamily)
	after, _ = store.counts(repairCDCFamily)
	if err != nil || !cp.Sources[repairCDCSourceKey].CaughtUp || after-before != 1 ||
		cp.Coverage.InvalidReason != "other replica invalidated" {
		t.Fatalf("next poll reused cached catch-up or certified coverage: %+v saves=%d %v", cp, after-before, err)
	}
}

func TestRepairCDCLeasedStateFencesTakeoverAndBoundsGenerationState(t *testing.T) {
	ctx := context.Background()
	store := repair.NewMemoryCheckpointStore()
	now := time.Now()
	lease, ok, err := store.Acquire(ctx, repairCDCLeaseFamily, "first", now, repairCDCLeaseTTL)
	if err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	state := &repairCDCLeasedState{store: store, lease: lease}
	generation := now.Add(-time.Hour).UTC()
	meta := repairCDCState{Epoch: 1, TableID: "table", Schema: "schema", Start: now.Add(-time.Minute), Generation: generation}
	write := func(key string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := state.Save(ctx, key, raw); err != nil {
			t.Fatal(err)
		}
	}
	write("metadata", meta)
	write("old-stream", repairCDCCursor{Time: gocql.TimeUUID()})
	meta.Generation = now.UTC()
	write("metadata", meta)
	if raw, err := state.Load(ctx, "old-stream"); err != nil || len(raw) != 0 {
		t.Fatalf("old generation cursor retained: %s %v", raw, err)
	}
	if _, ok, err := store.Acquire(ctx, repairCDCLeaseFamily, "second", now.Add(time.Minute), repairCDCLeaseTTL); err != nil || !ok {
		t.Fatalf("takeover: %v %v", ok, err)
	}
	if err := state.Save(ctx, "stale", []byte(`{"time":"old"}`)); !errors.Is(err, repair.ErrLeaseLost) {
		t.Fatalf("stale writer not fenced: %v", err)
	}
}

func TestRepairCDCGenerationPrunesPrivateCursorsWithoutErasingRootInventory(t *testing.T) {
	ctx := context.Background()
	store := repair.NewMemoryCheckpointStore()
	now := time.Now()
	lease, ok, err := store.Acquire(ctx, repairCDCLeaseFamily, "source", now, repairCDCLeaseTTL)
	if err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	state := &repairCDCLeasedState{store: store, lease: lease}
	sink := &repairCDCEngineSink{store: store, invalidate: func(context.Context, string, string) error { return nil }}
	progress, err := NewRepairCDCProgressManager(repairCDCFamily, "table", "schema", time.Hour, sink, state, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if err := progress.Seed(ctx, now); err != nil {
		t.Fatal(err)
	}
	if err := state.Save(ctx, "obsolete-private-cursor", []byte(`{"time":"obsolete"}`)); err != nil {
		t.Fatal(err)
	}
	guard := &repairCDCProgressGuard{
		RepairCDCProgressManager: progress, table: "ks." + repairCDCTable, observer: sink,
		inventory: func(context.Context, time.Time) ([]string, error) { return []string{"a", "b"}, nil },
	}
	if _, err := guard.GetApplicationReadStartTime(ctx); err != nil {
		t.Fatal(err)
	}
	generation := now.Add(-time.Second)
	// Real callback order: root registration first, then private generation
	// checkpoint pruning, then stream creation and completed-query callbacks.
	if err := guard.StartGeneration(ctx, generation); err != nil {
		t.Fatal(err)
	}
	root, err := store.Load(ctx, repairCDCFamily)
	if err != nil || len(root.Sources) != 3 {
		t.Fatalf("private generation save erased root inventory: %+v %v", root, err)
	}
	private, err := store.Load(ctx, repairCDCLeaseFamily)
	if err != nil || len(private.Sources) != 1 || private.Sources[progress.key()].Cursor == "" {
		t.Fatalf("obsolete private cursors not pruned: %+v %v", private, err)
	}
	if _, exists := root.Sources[progress.key()]; exists {
		t.Fatal("private metadata was stored in the root family")
	}
	for _, stream := range []string{"a", "b"} {
		if err := sink.OnRepairCDCQueryCompleted(ctx, generation, "ks."+repairCDCTable, stream, gocql.TimeUUID()); err != nil {
			t.Fatal(err)
		}
	}
	root, err = store.Load(ctx, repairCDCFamily)
	if err != nil || !root.Sources[repairCDCSourceKey].CaughtUp || len(root.Sources) != 3 {
		t.Fatalf("generation completion lost root evidence: %+v %v", root, err)
	}
}

func shortenRepairCDCConflictWindow(t *testing.T) {
	t.Helper()
	previous := repairCDCConflictRetryWindow
	repairCDCConflictRetryWindow = 20 * time.Millisecond
	t.Cleanup(func() { repairCDCConflictRetryWindow = previous })
}

// A change that verifies inline records nothing and leaves coverage and the scan
// alone; only a contended or failed one blocks readiness.
func TestRepairCDCFeedVerifiedChangeKeepsCoverageAndContendedChangeStaysPending(t *testing.T) {
	shortenRepairCDCConflictWindow(t)
	ctx := context.Background()
	store := repair.NewMemoryCheckpointStore()
	invalidations := 0
	effectErr := error(nil)
	calls := 0
	sink := &repairCDCEngineSink{
		store: store, invalidate: func(context.Context, string, string) error { invalidations++; return nil },
		apply: func(context.Context, string, time.Time, string) error {
			calls++
			return effectErr
		},
	}
	change := RepairCDCChange{
		Family: repairCDCFamily, Table: "ks." + repairCDCTable, Namespace: "ns", UID: "uid",
		CreationTimestamp: time.Now().Add(-time.Hour), Generation: time.Now().Add(-time.Minute),
		Position: gocql.TimeUUID(), StreamID: "stream",
	}
	if err := sink.ApplyRepairChange(ctx, change); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(ctx, repairCDCFamily); !errors.Is(err, repair.ErrCheckpointNotFound) || invalidations != 0 {
		t.Fatalf("a verified change touched coverage: invalidations=%d %v", invalidations, err)
	}
	effectErr = errors.New("effect unavailable")
	if err := sink.ApplyRepairChange(ctx, change); !errors.Is(err, effectErr) {
		t.Fatalf("a failed effect must stop the reader for redelivery: %v", err)
	}
	if _, err := store.Load(ctx, repairCDCFamily); !errors.Is(err, repair.ErrCheckpointNotFound) {
		t.Fatalf("a failed effect was recorded as pending work: %v", err)
	}
	effectErr = datastore.ErrConflict
	for range 2 {
		if err := sink.ApplyRepairChange(ctx, change); err != nil {
			t.Fatalf("a contended change must not stop the reader: %v", err)
		}
	}
	cp, err := store.Load(ctx, repairCDCFamily)
	if err != nil || len(cp.Sources[repairCDCSourceKey].Pending) != 1 || cp.Coverage.InvalidReason == "" || invalidations != 2 {
		t.Fatalf("pending deduplication/readiness: %+v invalidations=%d %v", cp, invalidations, err)
	}
	if err := sink.drainPending(ctx); err != nil {
		t.Fatal(err)
	}
	cp, _ = store.Load(ctx, repairCDCFamily)
	if len(cp.Sources[repairCDCSourceKey].Pending) != 1 {
		t.Fatalf("a still-contended change was acknowledged: %+v", cp)
	}
	effectErr = nil
	callsBefore := calls
	restarted := &repairCDCEngineSink{store: store, invalidate: sink.invalidate, apply: sink.apply}
	if err := restarted.resume(ctx); err != nil {
		t.Fatal(err)
	}
	cp, err = store.Load(ctx, repairCDCFamily)
	if err != nil || len(cp.Sources[repairCDCSourceKey].Pending) != 0 || calls != callsBefore+1 {
		t.Fatalf("resume: %+v calls=%d %v", cp, calls, err)
	}
	// Drain acknowledges a settled change without restarting the scan.
	effectErr = datastore.ErrConflict
	change.Position = gocql.TimeUUID()
	if err := sink.ApplyRepairChange(ctx, change); err != nil {
		t.Fatal(err)
	}
	effectErr = nil
	invalidations = 0
	if err := sink.drainPending(ctx); err != nil {
		t.Fatal(err)
	}
	cp, _ = store.Load(ctx, repairCDCFamily)
	if len(cp.Sources[repairCDCSourceKey].Pending) != 0 || invalidations != 0 {
		t.Fatalf("drain: %+v invalidations=%d", cp, invalidations)
	}
}

func TestRepairCDCCatchUpRequiresEveryStreamAndCannotClearGap(t *testing.T) {
	ctx := context.Background()
	store := repair.NewMemoryCheckpointStore()
	sink := &repairCDCEngineSink{store: store, invalidate: func(context.Context, string, string) error { return nil }}
	gen := time.Now().Add(-time.Hour).UTC()
	if err := sink.OnRepairCDCGeneration(ctx, gen, "ks."+repairCDCTable, []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}
	complete := func(stream string) {
		t.Helper()
		if err := sink.OnRepairCDCQueryCompleted(ctx, gen, "ks."+repairCDCTable, stream, gocql.TimeUUID()); err != nil {
			t.Fatal(err)
		}
	}
	complete("a")
	cp, _ := store.Load(ctx, repairCDCFamily)
	if cp.Sources[repairCDCSourceKey].InvalidReason == "" {
		t.Fatal("one stream certified generation catch-up")
	}
	complete("b")
	cp, _ = store.Load(ctx, repairCDCFamily)
	if cp.Sources[repairCDCSourceKey].InvalidReason != "" || cp.Coverage.InvalidReason == "" {
		t.Fatal("catch-up did not unblock source, or incorrectly certified projection coverage")
	}
	if err := sink.InvalidateRepairCoverage(ctx, repairCDCFamily, "retention gap"); err != nil {
		t.Fatal(err)
	}
	complete("a")
	complete("b")
	cp, _ = store.Load(ctx, repairCDCFamily)
	if cp.Sources[repairCDCSourceKey].InvalidReason != "retention gap" {
		t.Fatal("in-flight completed queries cleared a coverage gap")
	}
}

func TestRepairCDCInvalidationFailureRemainsDurablyBlocked(t *testing.T) {
	ctx := context.Background()
	store := repair.NewMemoryCheckpointStore()
	invalidateErr := errors.New("engine invalidation unavailable")
	sink := &repairCDCEngineSink{
		store: store, invalidate: func(context.Context, string, string) error { return invalidateErr },
	}
	if err := sink.OnRepairCDCGeneration(ctx, time.Now().UTC(), "ks."+repairCDCTable, []string{"a"}); !errors.Is(err, invalidateErr) {
		t.Fatalf("invalidation: %v", err)
	}
	cp, err := store.Load(ctx, repairCDCFamily)
	if err != nil || cp.Sources[repairCDCSourceKey].CaughtUp || cp.Coverage.InvalidReason == "" {
		t.Fatalf("failed invalidation unblocked feed: %+v %v", cp, err)
	}
}

func TestRepairCDCStaleSinkCannotMutateFamily(t *testing.T) {
	ctx := context.Background()
	store := repair.NewMemoryCheckpointStore()
	sink := &repairCDCEngineSink{
		store: store, guard: func(context.Context) error { return repair.ErrLeaseLost },
		invalidate: func(context.Context, string, string) error { t.Fatal("stale owner invalidated"); return nil },
	}
	if err := sink.InvalidateRepairCoverage(ctx, repairCDCFamily, "stale"); !errors.Is(err, repair.ErrLeaseLost) {
		t.Fatalf("stale owner: %v", err)
	}
	if _, err := store.Load(ctx, repairCDCFamily); !errors.Is(err, repair.ErrCheckpointNotFound) {
		t.Fatalf("stale owner created checkpoint: %v", err)
	}
}

func TestRepairCDCFeedKeepsReaderAliveOnContendedApply(t *testing.T) {
	shortenRepairCDCConflictWindow(t)
	ctx := context.Background()
	store := repair.NewMemoryCheckpointStore()
	conflicts := 1 << 30
	sink := &repairCDCEngineSink{
		store: store, invalidate: func(context.Context, string, string) error { return nil },
		apply: func(context.Context, string, time.Time, string) error {
			if conflicts > 0 {
				conflicts--
				return datastore.ErrConflict
			}
			return nil
		},
	}
	change := RepairCDCChange{
		Family: repairCDCFamily, Table: "ks." + repairCDCTable, Namespace: "ns", UID: "uid",
		CreationTimestamp: time.Now().Add(-time.Hour), Generation: time.Now().Add(-time.Minute),
		Position: gocql.TimeUUID(), StreamID: "stream",
	}
	if err := sink.ApplyRepairChange(ctx, change); err != nil {
		t.Fatalf("a persistent conflict must not stop the reader: %v", err)
	}
	cp, err := store.Load(ctx, repairCDCFamily)
	if err != nil || len(cp.Sources[repairCDCSourceKey].Pending) != 1 {
		t.Fatalf("contended change must stay pending: %+v %v", cp, err)
	}
	conflicts = 2
	change.Position = gocql.TimeUUID()
	if err := sink.ApplyRepairChange(ctx, change); err != nil {
		t.Fatal(err)
	}
	cp, err = store.Load(ctx, repairCDCFamily)
	if err != nil || len(cp.Sources[repairCDCSourceKey].Pending) != 1 {
		t.Fatalf("a settled conflict must acknowledge only its own change: %+v %v", cp, err)
	}
}
