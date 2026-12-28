// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package repair

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type testStore struct {
	mu        sync.Mutex
	data      map[string]Checkpoint
	fences    map[string]uint64
	loseSave  bool
	loseRenew bool
	saves     []Checkpoint
	renewals  int
}

func newTestStore() *testStore {
	return &testStore{data: map[string]Checkpoint{}, fences: map[string]uint64{}}
}

func (s *testStore) CheckFeedLiveness(ctx context.Context, _ string) error {
	return ctx.Err()
}

func (s *testStore) Acquire(_ context.Context, family, holder string, now time.Time, duration time.Duration) (Lease, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fences[family]++
	return Lease{Family: family, Holder: holder, Fence: s.fences[family], ExpiresAt: now.Add(duration)}, true, nil
}

func (s *testStore) Renew(_ context.Context, l Lease, now time.Time, duration time.Duration) (Lease, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.renewals++
	if s.loseRenew || s.fences[l.Family] != l.Fence {
		return l, false, nil
	}
	l.ExpiresAt = now.Add(duration)
	return l, true, nil
}

func (s *testStore) Load(_ context.Context, family string) (Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, ok := s.data[family]
	if !ok {
		return Checkpoint{}, ErrCheckpointNotFound
	}
	return cloneCheckpoint(cp), nil
}

func (s *testStore) Save(_ context.Context, l Lease, version int64, cp Checkpoint) (Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loseSave || s.fences[l.Family] != l.Fence {
		return Checkpoint{}, ErrLeaseLost
	}
	return s.save(l.Family, version, cp)
}

func (s *testStore) CompareAndSwap(_ context.Context, family string, version int64, cp Checkpoint) (Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.save(family, version, cp)
}

func (s *testStore) save(family string, version int64, cp Checkpoint) (Checkpoint, error) {
	if s.data[family].Version != version {
		return Checkpoint{}, ErrCheckpointConflict
	}
	cp.Version = version + 1
	s.data[family] = cloneCheckpoint(cp)
	s.saves = append(s.saves, cloneCheckpoint(cp))
	return cloneCheckpoint(cp), nil
}

func (s *testStore) Release(context.Context, Lease) error { return nil }

type testAdapter struct {
	name      string
	dirs      []string
	discover  func(string, string, int) (Page, error)
	reconcile func(Candidate) (Outcome, error)
	verify    func(map[string]LaneProgress) (CoverageEvidence, error)
	calls     int
}

func (a *testAdapter) Name() string         { return a.name }
func (a *testAdapter) Directions() []string { return a.dirs }
func (a *testAdapter) Discover(_ context.Context, dir, cursor string, size int) (Page, error) {
	a.calls++
	if a.discover != nil {
		return a.discover(dir, cursor, size)
	}
	return Page{Done: true}, nil
}
func (a *testAdapter) Reconcile(_ context.Context, c Candidate) (Outcome, error) {
	a.calls++
	if a.reconcile != nil {
		return a.reconcile(c)
	}
	return OutcomeApplied, nil
}
func (a *testAdapter) VerifyCoverage(_ context.Context, lanes map[string]LaneProgress) (CoverageEvidence, error) {
	a.calls++
	if a.verify != nil {
		return a.verify(lanes)
	}
	return CoverageEvidence{Epoch: "generation-1", Directions: a.dirs, VerifiedAt: time.Now(),
		Proof: []byte(`{"verified":true}`)}, nil
}

func testConfig() Config {
	return Config{Holder: "worker", PageSize: 2, MaxItems: 1, MaxRetries: 3, MaxDuration: time.Second,
		LeaseDuration: time.Second, RetryBase: time.Hour, RetryMax: 2 * time.Hour,
		MaxCoverageAge: time.Minute, Interval: time.Second}
}

func testEngine(t *testing.T, s *testStore, cfg Config, adapters ...*testAdapter) *Engine {
	t.Helper()
	r := &Registry{}
	for _, a := range adapters {
		if err := r.Register(a); err != nil {
			t.Fatal(err)
		}
	}
	e, err := NewEngine(s, r, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func run(t *testing.T, e *Engine) {
	t.Helper()
	if err := e.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func expireRetry(s *testStore, family, direction string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := s.data[family]
	lane := cp.Lanes[direction]
	lane.RetryAfter = time.Now().Add(-time.Second)
	cp.Lanes[direction] = lane
	s.data[family] = cp
}

func TestBoundedFairScheduling(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	b := &testAdapter{name: "b", dirs: []string{"d"}}
	cfg := testConfig()
	cfg.MaxItems = 3
	e := testEngine(t, s, cfg, a, b)
	run(t, e)
	if a.calls+b.calls > cfg.MaxItems || a.calls == 0 || b.calls == 0 {
		t.Fatalf("unfair or unbounded: a=%d b=%d", a.calls, b.calls)
	}
}

func TestCoverageAndFeedFailureDoNotWaitForAnotherFamilyRepair(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	b := &testAdapter{name: "b", dirs: []string{"d"}}
	cfg := testConfig()
	cfg.MaxDuration = 10 * time.Second
	e := testEngine(t, s, cfg, a, b)
	for range 8 {
		run(t, e)
	}
	if !e.Ready(context.Background()) {
		t.Fatal("expected initial coverage")
	}
	if err := e.Invalidate(context.Background(), "b", "test"); err != nil {
		t.Fatal(err)
	}
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	b.discover = func(string, string, int) (Page, error) {
		close(started)
		<-release
		return Page{Done: true}, nil
	}
	go func() { done <- e.RunOnce(context.Background()) }()
	<-started
	defer func() {
		close(release)
		<-done
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := e.CaptureCoverage(ctx, "a"); err != nil {
		t.Fatalf("healthy coverage blocked by another family: %v", err)
	}
	canceled, stop := context.WithCancel(context.Background())
	stop()
	if _, err := e.CaptureCoverage(canceled, "a"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled coverage read returned %v", err)
	}
	if _, err := e.CaptureCoverage(ctx, "a"); err != nil {
		t.Fatalf("canceled read affected healthy coverage: %v", err)
	}
	failed := make(chan error, 1)
	go func() { failed <- e.FeedFailed("a", errors.New("feed stopped")) }()
	select {
	case err := <-failed:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("feed failure blocked by another family")
	}
	if _, err := e.CaptureCoverage(ctx, "a"); !errors.Is(err, ErrNotReady) {
		t.Fatalf("feed failure did not revoke coverage: %v", err)
	}
}

// Lanes that are blocked behind another lane's pending work must not make the
// scheduler skip the lane that holds it.
func TestPendingLaneIsReachedWhenOtherLanesAreBlocked(t *testing.T) {
	s := newTestStore()
	reconciled := 0
	a := &testAdapter{name: "a", dirs: []string{"x", "y", "z"}}
	a.reconcile = func(Candidate) (Outcome, error) { reconciled++; return OutcomeApplied, nil }
	s.data["a"] = Checkpoint{Version: 1, CycleID: "cycle", Lanes: map[string]LaneProgress{
		"x": {}, "y": {}, "z": {Pending: []Candidate{{Key: "k", Payload: []byte(`{}`)}}},
	}}
	for start := 0; start < 3; start++ {
		e := testEngine(t, s, testConfig(), a)
		e.laneNext["a"] = start
		cp, _ := s.Load(context.Background(), "a")
		cp.Lanes["z"] = LaneProgress{Pending: []Candidate{{Key: "k", Payload: []byte(`{}`)}}}
		s.data["a"] = cp
		before := reconciled
		run(t, e)
		if reconciled != before+1 {
			t.Fatalf("start lane %d: pending lane was not reconciled", start)
		}
	}
}

func TestPendingBeforeCursorAndRestart(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.discover = func(_, cursor string, _ int) (Page, error) {
		if cursor != "" {
			t.Fatalf("cursor advanced before reconciliation: %q", cursor)
		}
		return Page{Candidates: []Candidate{{Key: "key", Payload: []byte(`{"id":1}`)}}, NextCursor: "next", Done: true}, nil
	}
	a.reconcile = func(Candidate) (Outcome, error) {
		cp, _ := s.Load(context.Background(), "a")
		if len(cp.Lanes["d"].Pending) != 1 || cp.Lanes["d"].Cursor != "" || cp.Lanes["d"].PendingNextCursor != "next" {
			t.Fatal("candidate and page continuation were not saved first")
		}
		return OutcomeApplied, nil
	}
	e := testEngine(t, s, testConfig(), a)
	run(t, e)
	e = testEngine(t, s, testConfig(), a)
	run(t, e)
	cp, _ := s.Load(context.Background(), "a")
	if cp.Lanes["d"].Cursor != "" || len(cp.Lanes["d"].Pending) != 0 {
		t.Fatal("cursor advanced before durable reconciliation")
	}
	run(t, e)
	cp, _ = s.Load(context.Background(), "a")
	if cp.Lanes["d"].Cursor != "next" || !cp.Lanes["d"].Done {
		t.Fatalf("page did not advance: %+v", cp.Lanes["d"])
	}
}

func TestConflictAndRetryRetainCandidate(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.discover = func(string, string, int) (Page, error) {
		return Page{Candidates: []Candidate{{Key: "k", Payload: []byte(`{}`)}}, Done: true}, nil
	}
	attempts := 0
	a.reconcile = func(Candidate) (Outcome, error) {
		attempts++
		if attempts == 1 {
			return OutcomeConflict, nil
		}
		return OutcomeUnchanged, nil
	}
	e := testEngine(t, s, testConfig(), a)
	run(t, e)
	if err := e.RunOnce(context.Background()); err == nil {
		t.Fatal("expected conflict")
	}
	cp, _ := s.Load(context.Background(), "a")
	lane := cp.Lanes["d"]
	if len(lane.Pending) != 1 || lane.ConflictCount != 1 || lane.RetryAfter.IsZero() || e.Ready(context.Background()) {
		t.Fatalf("conflict not retained: %+v", lane)
	}
	run(t, e)
	if attempts != 1 {
		t.Fatal("retry ignored backoff")
	}
	expireRetry(s, "a", "d")
	run(t, e)
	run(t, e)
	run(t, e)
	if !e.Ready(context.Background()) {
		t.Fatal("successful retry did not restore readiness")
	}
}

func TestLeaseAndCASLossFailClosed(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.discover = func(string, string, int) (Page, error) {
		return Page{Candidates: []Candidate{{Key: "k", Payload: []byte(`{}`)}}, Done: true}, nil
	}
	e := testEngine(t, s, testConfig(), a)
	run(t, e)
	s.loseRenew = true
	e.cfg.LeaseDuration = time.Nanosecond
	if err := e.RunOnce(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected lease loss: %v", err)
	}
	if a.calls != 1 || e.Ready(context.Background()) {
		t.Fatal("reconciled or became ready without lease")
	}
	s.loseRenew = false
	e.cfg.LeaseDuration = time.Second
	a.reconcile = func(Candidate) (Outcome, error) {
		cp, _ := s.Load(context.Background(), "a")
		cp.Coverage.InvalidReason = "feed gap"
		_, err := s.CompareAndSwap(context.Background(), "a", cp.Version, cp)
		return OutcomeApplied, err
	}
	if err := e.RunOnce(context.Background()); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected checkpoint conflict: %v", err)
	}
	cp, _ := s.Load(context.Background(), "a")
	if len(cp.Lanes["d"].Pending) != 1 || cp.Coverage.InvalidReason != "feed gap" || e.Ready(context.Background()) {
		t.Fatal("stale scheduler overwrote feed or advanced pending candidate")
	}
}

func TestSaveLossLeavesPagePending(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.discover = func(string, string, int) (Page, error) {
		return Page{Candidates: []Candidate{{Key: "k", Payload: []byte(`{}`)}}, Done: true}, nil
	}
	e := testEngine(t, s, testConfig(), a)
	run(t, e)
	s.loseSave = true
	if err := e.RunOnce(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected save failure: %v", err)
	}
	cp, _ := s.Load(context.Background(), "a")
	if len(cp.Lanes["d"].Pending) != 1 || e.Ready(context.Background()) {
		t.Fatal("lost save advanced pending candidate")
	}
	s.loseSave = false
	run(t, e)
	run(t, e)
	run(t, e)
	if !e.Ready(context.Background()) {
		t.Fatal("idempotent retry did not recover")
	}
}

func TestCoverageRequiresCompleteValidEvidence(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"one", "two"}}
	a.verify = func(map[string]LaneProgress) (CoverageEvidence, error) {
		return CoverageEvidence{Epoch: "generation", Directions: []string{"one"}, VerifiedAt: time.Now(),
			Proof: []byte(`{"verified":true}`)}, nil
	}
	e := testEngine(t, s, testConfig(), a)
	for range 2 {
		run(t, e)
		if e.Ready(context.Background()) {
			t.Fatal("incomplete progress became ready")
		}
	}
	if err := e.RunOnce(context.Background()); err == nil || e.Ready(context.Background()) {
		t.Fatal("incomplete evidence accepted")
	}
	calls := a.calls
	run(t, e)
	if a.calls != calls {
		t.Fatal("verification ignored backoff")
	}
	a.verify = nil
	expireRetry(s, "a", "one")
	run(t, e)
	if !e.Ready(context.Background()) {
		t.Fatal("complete evidence did not become ready")
	}
	if err := e.Invalidate(context.Background(), "a", "feed gap"); err != nil {
		t.Fatal(err)
	}
	if e.Ready(context.Background()) {
		t.Fatal("invalidated evidence remained ready")
	}
}

func TestRegistryRejectsInvalidAdapters(t *testing.T) {
	r := &Registry{}
	for _, a := range []*testAdapter{
		{name: "", dirs: []string{"d"}},
		{name: "a"},
		{name: "a", dirs: []string{"d", "d"}},
		{name: "a", dirs: []string{" bad "}},
	} {
		if err := r.Register(a); err == nil {
			t.Fatalf("accepted invalid adapter: %+v", a)
		}
	}
	if err := r.Register(&testAdapter{name: "a", dirs: []string{"d"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(&testAdapter{name: "a", dirs: []string{"d"}}); err == nil {
		t.Fatal("accepted duplicate family")
	}
}

func TestCoverageStaleGapAndInvalidEvidence(t *testing.T) {
	for _, ev := range []CoverageEvidence{
		{Directions: []string{"d"}, VerifiedAt: time.Now()},
		{Epoch: "e", Directions: []string{"d"}, VerifiedAt: time.Now().Add(-2 * time.Minute), Proof: []byte(`{}`)},
		{Epoch: "e", Directions: []string{"d"}, VerifiedAt: time.Now().Add(time.Hour), Proof: []byte(`{}`)},
		{Epoch: "e", Directions: []string{"wrong"}, VerifiedAt: time.Now(), Proof: []byte(`{}`)},
		{Epoch: "e", Directions: []string{"d"}, VerifiedAt: time.Now(), Proof: []byte(`not json`)},
	} {
		if err := validateEvidence(ev, []string{"d"}, time.Now(), time.Minute); err == nil {
			t.Fatalf("accepted invalid evidence: %+v", ev)
		}
	}
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	e := testEngine(t, s, testConfig(), a)
	run(t, e)
	run(t, e)
	run(t, e)
	if !e.Ready(context.Background()) {
		t.Fatal("expected readiness")
	}
	cp, _ := s.Load(context.Background(), "a")
	cp.Sources["feed"] = SourceProgress{Generation: "g", InvalidReason: "gap"}
	if _, err := s.CompareAndSwap(context.Background(), "a", cp.Version, cp); err != nil {
		t.Fatal(err)
	}
	if e.Ready(context.Background()) {
		t.Fatal("source gap accepted")
	}
	cp, _ = s.Load(context.Background(), "a")
	delete(cp.Sources, "feed")
	cp.Coverage.VerifiedAt = time.Now().Add(-2 * time.Minute)
	if _, err := s.CompareAndSwap(context.Background(), "a", cp.Version, cp); err != nil {
		t.Fatal(err)
	}
	if e.Ready(context.Background()) {
		t.Fatal("stale evidence accepted")
	}
}

func TestExpiredCoverageRunsAnotherFullScan(t *testing.T) {
	s := newTestStore()
	discoveries, verifications := 0, 0
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.discover = func(string, string, int) (Page, error) {
		discoveries++
		return Page{Done: true}, nil
	}
	a.verify = func(map[string]LaneProgress) (CoverageEvidence, error) {
		verifications++
		return CoverageEvidence{Epoch: fmt.Sprintf("epoch-%d", verifications), Directions: []string{"d"},
			VerifiedAt: time.Now(), Proof: []byte(`{"scan":"complete"}`)}, nil
	}
	cfg := testConfig()
	cfg.MaxCoverageAge = time.Minute
	e := testEngine(t, s, cfg, a)
	run(t, e)
	run(t, e)
	run(t, e)
	if !e.Ready(context.Background()) || discoveries != 1 || verifications != 1 {
		t.Fatalf("initial verification incomplete: ready=%v discoveries=%d verifications=%d",
			e.Ready(context.Background()), discoveries, verifications)
	}
	cp, _ := s.Load(context.Background(), "a")
	cp.Coverage.VerifiedAt = time.Now().Add(-2 * time.Minute)
	if _, err := s.CompareAndSwap(context.Background(), "a", cp.Version, cp); err != nil {
		t.Fatal(err)
	}
	if e.Ready(context.Background()) {
		t.Fatal("expired coverage remained ready")
	}
	run(t, e)
	if verifications != 1 || e.Ready(context.Background()) {
		t.Fatal("expired evidence was refreshed without a new discovery cycle")
	}
	run(t, e)
	run(t, e)
	run(t, e)
	if !e.Ready(context.Background()) || discoveries != 2 || verifications != 2 {
		t.Fatalf("periodic full scan did not restore readiness: ready=%v discoveries=%d verifications=%d",
			e.Ready(context.Background()), discoveries, verifications)
	}
}

func TestPersistedCoverageIsRevalidatedPerReplica(t *testing.T) {
	s := newTestStore()
	verifications := 0
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.verify = func(map[string]LaneProgress) (CoverageEvidence, error) {
		verifications++
		return CoverageEvidence{Epoch: "generation", Directions: []string{"d"},
			VerifiedAt: time.Now(), Proof: []byte(`{"verified":true}`)}, nil
	}
	first := testEngine(t, s, testConfig(), a)
	run(t, first)
	run(t, first)
	run(t, first)
	if !first.Ready(context.Background()) || verifications != 1 {
		t.Fatal("first replica did not establish coverage")
	}
	second := testEngine(t, s, testConfig(), a)
	if second.Ready(context.Background()) {
		t.Fatal("second replica trusted persisted coverage without revalidation")
	}
	run(t, second)
	if !second.Ready(context.Background()) || verifications != 2 {
		t.Fatal("second replica did not revalidate persisted coverage")
	}
}

func TestAuthorityGenerationChangeResetsCompletedDiscovery(t *testing.T) {
	for _, mode := range []string{"explicit-change", "epoch-change"} {
		t.Run(mode, func(t *testing.T) {
			s := newTestStore()
			a := &testAdapter{name: "a", dirs: []string{"d"}}
			discoveries := 0
			a.discover = func(string, string, int) (Page, error) {
				discoveries++
				return Page{Done: true}, nil
			}
			first := testEngine(t, s, testConfig(), a)
			run(t, first)
			run(t, first)
			run(t, first)

			verifications := 0
			a.verify = func(map[string]LaneProgress) (CoverageEvidence, error) {
				verifications++
				if verifications == 1 && mode == "explicit-change" {
					return CoverageEvidence{}, ErrCoverageChanged
				}
				return CoverageEvidence{Epoch: "generation-2", Directions: []string{"d"},
					VerifiedAt: time.Now(), Proof: []byte(`{"verified":true}`)}, nil
			}
			second := testEngine(t, s, testConfig(), a)
			run(t, second)
			cp, err := s.Load(context.Background(), "a")
			if err != nil {
				t.Fatal(err)
			}
			if cp.Lanes["d"].Done || cp.Coverage.InvalidReason == "" || second.Ready(context.Background()) {
				t.Fatal("authority generation change retained stale coverage")
			}
			run(t, second)
			run(t, second)
			run(t, second)
			if discoveries != 2 || !second.Ready(context.Background()) {
				t.Fatalf("full discovery did not restore readiness: discoveries=%d ready=%v",
					discoveries, second.Ready(context.Background()))
			}
		})
	}
}

func TestMetricsUseOnlyRegisteredFamilyAndObserveReadinessLoss(t *testing.T) {
	ctx := context.Background()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(ctx)
	engine := testEngine(t, newTestStore(), testConfig(), &testAdapter{name: "a", dirs: []string{"d"}})
	metrics, err := NewMetrics(provider.Meter("repair-test"), engine)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	run(t, engine)
	run(t, engine)
	run(t, engine)
	check := func(wantReady int64) {
		t.Helper()
		var data metricdata.ResourceMetrics
		if err := reader.Collect(ctx, &data); err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, scope := range data.ScopeMetrics {
			for _, metric := range scope.Metrics {
				checkLabels := func(attrs attribute.Set) {
					t.Helper()
					if attrs.Len() != 1 {
						t.Fatalf("metric %s contains non-family labels", metric.Name)
					}
					value, ok := attrs.Value("family")
					if !ok || value.AsString() != "a" {
						t.Fatalf("metric %s contains unregistered family", metric.Name)
					}
				}
				switch gauge := metric.Data.(type) {
				case metricdata.Gauge[int64]:
					for _, point := range gauge.DataPoints {
						checkLabels(point.Attributes)
						if metric.Name == "gitstore_repair_coverage_ready" {
							found++
							if point.Value != wantReady {
								t.Fatalf("ready gauge = %d, want %d", point.Value, wantReady)
							}
						}
					}
				case metricdata.Gauge[float64]:
					for _, point := range gauge.DataPoints {
						checkLabels(point.Attributes)
					}
				default:
					t.Fatalf("unexpected metric type for %s", metric.Name)
				}
			}
		}
		if found != 1 {
			t.Fatalf("expected one readiness series, got %d", found)
		}
	}
	check(1)
	if err := engine.FeedFailed("a", errors.New("arbitrary source key must not become a metric label")); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestInvalidationRequiresFreshSourceCatchUpBeforeCoverage(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	engine := testEngine(t, store, testConfig(), &testAdapter{name: "a", dirs: []string{"d"}})
	run(t, engine)
	run(t, engine)
	run(t, engine)
	cp, err := store.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	cp.Sources["feed"] = SourceProgress{Generation: "g", CaughtUp: true}
	if _, err := store.CompareAndSwap(ctx, "a", cp.Version, cp); err != nil {
		t.Fatal(err)
	}
	if !engine.Ready(ctx) {
		t.Fatal("initial caught-up source was not ready")
	}
	if err := engine.Invalidate(ctx, "a", "asynchronous feed failure"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		run(t, engine)
	}
	cp, err = store.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if cp.Sources["feed"].CaughtUp || engine.Ready(ctx) {
		t.Fatal("rescanning reused pre-invalidation source catch-up")
	}
	source := cp.Sources["feed"]
	source.CaughtUp = true
	cp.Sources["feed"] = source
	if _, err := store.CompareAndSwap(ctx, "a", cp.Version, cp); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		run(t, engine)
	}
	if !engine.Ready(ctx) {
		t.Fatal("new source catch-up and verified scans did not restore readiness")
	}
}

func TestCoverageGuardReloadsDurableProofAroundReads(t *testing.T) {
	for _, change := range []string{"invalidation", "cycle", "epoch", "proof", "expired", "source-frontier"} {
		t.Run(change, func(t *testing.T) {
			ctx := context.Background()
			store := newTestStore()
			engine := testEngine(t, store, testConfig(), &testAdapter{name: "a", dirs: []string{"d"}})
			run(t, engine)
			run(t, engine)
			run(t, engine)
			token, err := engine.CaptureCoverage(ctx, "a")
			if err != nil {
				t.Fatal(err)
			}
			cp, err := store.Load(ctx, "a")
			if err != nil {
				t.Fatal(err)
			}
			switch change {
			case "invalidation":
				cp.Coverage.InvalidReason = "other replica invalidated"
			case "cycle":
				cp.CycleID = "new-durable-cycle"
			case "epoch":
				cp.Coverage.Epoch = "new-authority-epoch"
			case "proof":
				cp.Coverage.Proof = []byte(`{"verified":"different-proof"}`)
			case "expired":
				cp.Coverage.VerifiedAt = time.Now().Add(-2 * time.Minute)
			case "source-frontier":
				cp.Sources["feed"] = SourceProgress{Generation: "g", Cursor: "later", CaughtUp: true}
			}
			if _, err := store.CompareAndSwap(ctx, "a", cp.Version, cp); err != nil {
				t.Fatal(err)
			}
			err = engine.CheckCoverage(ctx, "a", token)
			if change == "source-frontier" {
				if err != nil {
					t.Fatalf("moving source cursor invalidated unchanged verified cycle: %v", err)
				}
			} else if err == nil {
				t.Fatal("public read accepted changed or invalid durable proof")
			}
		})
	}
}

func TestAnotherOwnerIsSkippedWithoutTreatingContentionAsLeaseLoss(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCheckpointStore()
	registry := &Registry{}
	if err := registry.Register(&testAdapter{name: "a", dirs: []string{"d"}}); err != nil {
		t.Fatal(err)
	}
	engine, err := NewEngine(store, registry, testConfig())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		run(t, engine)
	}
	if !engine.Ready(ctx) {
		t.Fatal("initial coverage was not verified")
	}
	lease, ok, err := store.Acquire(ctx, "a", "another-live-owner", time.Now(), time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquire other owner: ok=%v err=%v", ok, err)
	}
	defer store.Release(ctx, lease)
	if err := engine.RunOnce(ctx); err != nil {
		t.Fatalf("ordinary lease contention became a false lease-loss fault: %v", err)
	}
	if !engine.Ready(ctx) {
		t.Fatal("unchanged durable coverage was invalidated by an idle contested turn")
	}
}

func TestReplicaRevalidatesAnotherReplicasCompletedCycle(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	verifications := 0
	adapter := &testAdapter{name: "a", dirs: []string{"d"}}
	adapter.verify = func(map[string]LaneProgress) (CoverageEvidence, error) {
		verifications++
		return CoverageEvidence{Epoch: "same-authority", Directions: []string{"d"},
			VerifiedAt: time.Now(), Proof: []byte(`{"verified":true}`)}, nil
	}
	first := testEngine(t, store, testConfig(), adapter)
	for range 3 {
		run(t, first)
	}
	second := testEngine(t, store, testConfig(), adapter)
	if err := second.Invalidate(ctx, "a", "another replica started a new cycle"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		run(t, second)
	}
	if !second.Ready(ctx) {
		t.Fatal("second replica did not complete new durable cycle")
	}
	if first.Ready(ctx) {
		t.Fatal("first replica reused validation from the previous cycle")
	}
	if _, err := first.CaptureCoverage(ctx, "a"); err == nil {
		t.Fatal("first replica issued a new-cycle read token before revalidation")
	}
	before := verifications
	run(t, first)
	if verifications != before+1 || !first.Ready(ctx) {
		t.Fatal("completed foreign cycle skipped adapter verification on this replica")
	}
}

func TestReplicaRevalidationPreservesSharedDurableCoverageToken(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	verifications := 0
	adapter := &testAdapter{name: "a", dirs: []string{"d"}}
	adapter.verify = func(map[string]LaneProgress) (CoverageEvidence, error) {
		verifications++
		return CoverageEvidence{Epoch: "same-authority", Directions: []string{"d"},
			VerifiedAt: time.Now(), Proof: []byte(`{"verified":true}`)}, nil
	}
	first := testEngine(t, store, testConfig(), adapter)
	for range 3 {
		run(t, first)
	}
	token, err := first.CaptureCoverage(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	original, err := store.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	replicas := []*Engine{first}
	for i := range 6 {
		cfg := testConfig()
		cfg.Holder = fmt.Sprintf("restarted-replica-%d", i%2)
		replica := testEngine(t, store, cfg, adapter)
		run(t, replica)
		replicas = append(replicas, replica)
		for _, active := range replicas {
			if !active.Ready(ctx) {
				t.Fatal("a local revalidation invalidated another replica's unchanged proof")
			}
			if err := active.CheckCoverage(ctx, "a", token); err != nil {
				t.Fatalf("unchanged durable coverage stopped guarded serving: %v", err)
			}
		}
	}
	current, err := store.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if verifications != 7 || current.Version != original.Version || checkpointCoverageToken(current) != token {
		t.Fatal("per-replica live verification rewrote unchanged durable coverage")
	}
}

func TestReplicaRevalidationCannotIgnoreConcurrentDurableInvalidation(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	adapter := &testAdapter{name: "a", dirs: []string{"d"}}
	first := testEngine(t, store, testConfig(), adapter)
	for range 3 {
		run(t, first)
	}
	adapter.verify = func(map[string]LaneProgress) (CoverageEvidence, error) {
		cp, err := store.Load(ctx, "a")
		if err != nil {
			return CoverageEvidence{}, err
		}
		cp.Coverage.InvalidReason = "another replica invalidated during verification"
		if _, err := store.CompareAndSwap(ctx, "a", cp.Version, cp); err != nil {
			return CoverageEvidence{}, err
		}
		return CoverageEvidence{Epoch: "generation-1", Directions: []string{"d"},
			VerifiedAt: time.Now(), Proof: []byte(`{"verified":true}`)}, nil
	}
	second := testEngine(t, store, testConfig(), adapter)
	if err := second.RunOnce(ctx); !errors.Is(err, ErrCheckpointConflict) {
		t.Fatalf("expected concurrent invalidation conflict: %v", err)
	}
	if first.Ready(ctx) || second.Ready(ctx) {
		t.Fatal("a replica served from proof invalidated during local verification")
	}
}

type idleLeaseContentionStore struct {
	CheckpointStore
	pause   bool
	entered chan struct{}
	resume  chan struct{}
}

func (s *idleLeaseContentionStore) Acquire(ctx context.Context, family, holder string, now time.Time, duration time.Duration) (Lease, bool, error) {
	if s.pause && holder == "first" {
		close(s.entered)
		select {
		case <-s.resume:
		case <-ctx.Done():
			return Lease{}, false, ctx.Err()
		}
	} else if s.pause {
		select {
		case <-s.entered:
			select {
			case <-s.resume:
			default:
				return Lease{}, false, nil
			}
		default:
		}
	}
	return s.CheckpointStore.Acquire(ctx, family, holder, now, duration)
}

func TestValidatedReplicaDoesNotBlockAnotherReplicasLocalVerification(t *testing.T) {
	ctx := context.Background()
	store := &idleLeaseContentionStore{CheckpointStore: newTestStore(),
		entered: make(chan struct{}), resume: make(chan struct{})}
	registry := &Registry{}
	if err := registry.Register(&testAdapter{name: "a", dirs: []string{"d"}}); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.Holder = "first"
	first, err := NewEngine(store, registry, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Holder = "second"
	second, err := NewEngine(store, registry, cfg)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		run(t, first)
	}
	token, err := first.CaptureCoverage(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	store.pause = true
	done := make(chan error, 1)
	go func() { done <- first.RunOnce(ctx) }()
	finished := false
	defer func() {
		close(store.resume)
		if !finished {
			<-done
		}
	}()
	select {
	case err := <-done:
		finished = true
		if err != nil {
			t.Fatal(err)
		}
	case <-store.entered:
	}
	run(t, second)
	if !second.Ready(ctx) {
		t.Fatal("an already validated idle replica monopolized the verification lease")
	}
	for _, replica := range []*Engine{first, second} {
		if err := replica.CheckCoverage(ctx, "a", token); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEmptyPageCommitsOneFencedCursorAndResumesAfterRestart(t *testing.T) {
	ctx := context.Background()
	store := newTestStore()
	cursors := []string{}
	adapter := &testAdapter{name: "a", dirs: []string{"d"}}
	adapter.discover = func(_ string, cursor string, _ int) (Page, error) {
		cursors = append(cursors, cursor)
		if cursor == "" {
			return Page{NextCursor: "next"}, nil
		}
		return Page{NextCursor: "end", Done: true}, nil
	}
	first := testEngine(t, store, testConfig(), adapter)
	run(t, first)
	cp, err := store.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if len(store.saves) != 1 || cp.Lanes["d"].Cursor != "next" ||
		cp.Lanes["d"].PendingNextCursor != "" || store.renewals != 0 {
		t.Fatal("empty page used redundant pending writes or renewed a fresh lease")
	}
	second := testEngine(t, store, testConfig(), adapter)
	run(t, second)
	cp, err = store.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if !cp.Lanes["d"].Done || cp.Lanes["d"].Cursor != "end" ||
		len(cursors) != 2 || cursors[1] != "next" || len(store.saves) != 2 {
		t.Fatal("restart did not resume the atomically committed empty-page cursor")
	}
	run(t, second)
	if !second.Ready(ctx) {
		t.Fatal("complete empty discovery did not retain the coverage verification step")
	}
}

func TestEmptyPageSaveLossCannotAdvanceRestartCursor(t *testing.T) {
	store := newTestStore()
	store.loseSave = true
	cursors := []string{}
	adapter := &testAdapter{name: "a", dirs: []string{"d"}}
	adapter.discover = func(_ string, cursor string, _ int) (Page, error) {
		cursors = append(cursors, cursor)
		return Page{NextCursor: "next"}, nil
	}
	first := testEngine(t, store, testConfig(), adapter)
	if err := first.RunOnce(context.Background()); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected fenced save loss: %v", err)
	}
	store.loseSave = false
	second := testEngine(t, store, testConfig(), adapter)
	run(t, second)
	if len(cursors) != 2 || cursors[0] != "" || cursors[1] != "" {
		t.Fatal("restart skipped an empty page whose checkpoint never committed")
	}
}

func TestPendingOutcomeRetainsCandidateForBoundedContinuation(t *testing.T) {
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.discover = func(string, string, int) (Page, error) {
		return Page{Candidates: []Candidate{{Key: "claim", Payload: []byte(`{"phase":1}`)}}, Done: true}, nil
	}
	attempts := 0
	a.reconcile = func(Candidate) (Outcome, error) {
		attempts++
		if attempts < 3 {
			return OutcomePending, nil
		}
		return OutcomeUnchanged, nil
	}
	e := testEngine(t, s, testConfig(), a)
	run(t, e)
	run(t, e)
	cp, _ := s.Load(context.Background(), "a")
	if len(cp.Lanes["d"].Pending) != 1 || cp.Lanes["d"].ConsecutiveRetries != 0 ||
		cp.Lanes["d"].RetryExhausted || e.Ready(context.Background()) {
		t.Fatalf("pending continuation was not safely retained: %+v", cp.Lanes["d"])
	}
	run(t, e)
	run(t, e)
	run(t, e)
	run(t, e)
	if attempts != 3 || !e.Ready(context.Background()) {
		t.Fatalf("continuation did not finish: attempts=%d ready=%v", attempts, e.Ready(context.Background()))
	}
}

func TestValidationAndBackpressure(t *testing.T) {
	for _, page := range []Page{
		{NextCursor: ""},
		{NextCursor: "same"},
		{Candidates: []Candidate{{Key: "bad", Payload: []byte(`not json`)}}, Done: true},
		{Candidates: []Candidate{{Key: "a", Payload: []byte(`{}`)}, {Key: "a", Payload: []byte(`{}`)}}, Done: true},
	} {
		if err := validatePage(page, "same", 2); err == nil {
			t.Fatalf("accepted invalid page: %+v", page)
		}
	}
	s := newTestStore()
	a := &testAdapter{name: "a", dirs: []string{"d"}}
	a.discover = func(string, string, int) (Page, error) { return Page{}, fmt.Errorf("unavailable") }
	e := testEngine(t, s, testConfig(), a)
	for i := 0; i < 8; i++ {
		_ = e.RunOnce(context.Background())
		s.mu.Lock()
		cp := s.data["a"]
		lane := cp.Lanes["d"]
		lane.RetryAfter = time.Time{}
		cp.Lanes["d"] = lane
		s.data["a"] = cp
		s.mu.Unlock()
	}
	cp, _ := s.Load(context.Background(), "a")
	if cp.Lanes["d"].ConsecutiveRetries != testConfig().MaxRetries ||
		!cp.Lanes["d"].RetryExhausted || e.Ready(context.Background()) {
		t.Fatalf("retry was not capped: %+v", cp.Lanes["d"])
	}
	discoveries := a.calls
	_ = e.RunOnce(context.Background())
	if a.calls != discoveries {
		t.Fatal("exhausted lane continued retrying without invalidation")
	}
}
