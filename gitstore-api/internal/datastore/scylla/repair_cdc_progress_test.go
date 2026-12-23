// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

type repairProgressTestStore struct {
	mu      sync.Mutex
	values  map[string][]byte
	saveErr error
}

func (s *repairProgressTestStore) Load(ctx context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return append([]byte(nil), s.values[key]...), nil
}

func (s *repairProgressTestStore) Save(ctx context.Context, key string, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.saveErr != nil {
		return s.saveErr
	}
	s.values[key] = append([]byte(nil), raw...)
	return nil
}

type repairProgressTestSink struct {
	count int
	err   error
}

func (s *repairProgressTestSink) InvalidateRepairCoverage(_ context.Context, _, _ string) error {
	s.count++
	return s.err
}

func repairProgressFixture(t *testing.T) (*RepairCDCProgress, *repairProgressTestStore, *repairProgressTestSink, *time.Time) {
	t.Helper()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	store := &repairProgressTestStore{values: make(map[string][]byte)}
	sink := &repairProgressTestSink{}
	p, err := NewRepairCDCProgressManager("variants", "table-1", "v1", time.Hour, sink, store, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return p, store, sink, &now
}

func repairProgressSeed(t *testing.T, p *RepairCDCProgress, now time.Time) time.Time {
	t.Helper()
	ctx := context.Background()
	if _, err := p.GetCurrentGeneration(ctx); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("new feed must invalidate coverage: %v", err)
	}
	if err := p.Seed(ctx, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	gen := now.Add(-2 * time.Minute)
	if err := p.StartGeneration(ctx, gen); err != nil {
		t.Fatal(err)
	}
	return gen
}

func TestRepairCDCProgressRestartAndIndependentStreams(t *testing.T) {
	ctx := context.Background()
	p, store, sink, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	a, b := scyllacdc.StreamID{1}, scyllacdc.StreamID{2}
	want := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-30 * time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", a, want); err != nil {
		t.Fatal(err)
	}
	other := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-40 * time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", b, other); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewRepairCDCProgressManager("variants", "table-1", "v1", time.Hour, sink, store, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	gotGen, err := restarted.GetCurrentGeneration(ctx)
	if err != nil || !gotGen.Equal(gen) {
		t.Fatalf("generation %v: %v", gotGen, err)
	}
	if err := restarted.StartGeneration(ctx, gen); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		stream scyllacdc.StreamID
		want   scyllacdc.Progress
	}{{a, want}, {b, other}} {
		got, err := restarted.GetProgress(ctx, gen, "ks.table", tc.stream)
		if err != nil || got != tc.want {
			t.Fatalf("stream %v got %v, %v", tc.stream, got, err)
		}
	}
}

func TestRepairCDCProgressSaveFailureDoesNotAdvance(t *testing.T) {
	ctx := context.Background()
	p, store, _, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	sentinel := errors.New("write failed")
	store.saveErr = sentinel
	progress := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", []byte{1}, progress); !errors.Is(err, sentinel) {
		t.Fatalf("save error: %v", err)
	}
	store.saveErr = nil
	got, err := p.GetProgress(ctx, gen, "ks.table", []byte{1})
	if err != nil || got != (scyllacdc.Progress{}) {
		t.Fatalf("failed save advanced cursor: %v %v", got, err)
	}
}

func TestRepairCDCProgressRetentionAndInvalidationFailure(t *testing.T) {
	ctx := context.Background()
	p, _, sink, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	cursor := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-30 * time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", []byte{1}, cursor); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Hour)
	sentinel := errors.New("coverage unavailable")
	sink.err = sentinel
	if _, err := p.GetProgress(ctx, gen, "ks.table", []byte{1}); !errors.Is(err, sentinel) || !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("must surface invalidation failure: %v", err)
	}
	sink.err = nil
	if _, err := p.GetCurrentGeneration(ctx); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("gap marker not persisted: %v", err)
	}
}

func TestRepairCDCProgressReaderDiscontinuityRequiresAutomaticReseed(t *testing.T) {
	ctx := context.Background()
	p, store, sink, now := repairProgressFixture(t)
	repairProgressSeed(t, p, *now)
	if err := p.discontinue(ctx, "saved generation unavailable"); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("discontinuity: %v", err)
	}
	restarted, err := NewRepairCDCProgressManager("variants", "table-1", "v1", time.Hour, sink, store, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.GetApplicationReadStartTime(ctx); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("restart did not retain reset requirement: %v", err)
	}
	if err := restarted.Seed(ctx, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.GetApplicationReadStartTime(ctx); err != nil {
		t.Fatalf("reseed failed after durable invalidation: %v", err)
	}
}

func TestRepairCDCProgressIdentityAndGenerationOrdering(t *testing.T) {
	ctx := context.Background()
	p, store, sink, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	if err := p.StartGeneration(ctx, gen.Add(-time.Second)); err == nil {
		t.Fatal("accepted backwards generation")
	}
	if err := p.StartGeneration(ctx, gen.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	restarted, _ := NewRepairCDCProgressManager("variants", "table-1", "v1", time.Hour, sink, store, func() time.Time { return *now })
	if err := restarted.StartGeneration(ctx, gen.Add(2*time.Second)); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("skipped saved generation: %v", err)
	}
	if err := restarted.Seed(ctx, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	changed, _ := NewRepairCDCProgressManager("variants", "table-2", "v1", time.Hour, sink, store, func() time.Time { return *now })
	if _, err := changed.GetCurrentGeneration(ctx); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("changed identity not detected: %v", err)
	}
}

func TestRepairCDCProgressChecksActualReadPosition(t *testing.T) {
	ctx := context.Background()
	p, _, _, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	old := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-30 * time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", []byte{1}, old); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(59 * time.Minute)
	if _, err := p.GetProgress(ctx, gen, "ks.table", []byte{1}); err != nil {
		t.Fatalf("fresh cursor in old generation: %v", err)
	}
	if err := p.CheckRetention(ctx, now.Add(-time.Hour)); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("stale live read not detected: %v", err)
	}
}

func TestRepairCDCProgressMissingStreamUsesStartBoundary(t *testing.T) {
	ctx := context.Background()
	p, _, _, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	*now = now.Add(time.Hour)
	if _, err := p.GetProgress(ctx, gen, "ks.table", []byte{2}); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("stale unprocessed stream: %v", err)
	}
}

func TestRepairCDCProgressMissingStreamUsesNewerGeneration(t *testing.T) {
	ctx := context.Background()
	p, _, _, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	*now = now.Add(45 * time.Minute)
	gen = gen.Add(45 * time.Minute)
	if err := p.StartGeneration(ctx, gen); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(16 * time.Minute)
	if _, err := p.GetProgress(ctx, gen, "ks.table", []byte{2}); err != nil {
		t.Fatalf("new generation should be the missing stream boundary: %v", err)
	}
}

func TestRepairCDCProgressCannotAdvancePastStaleStream(t *testing.T) {
	ctx := context.Background()
	p, _, _, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	old := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-30 * time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", []byte{1}, old); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(time.Hour)
	next := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", []byte{1}, next); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("advanced stale live stream: %v", err)
	}
}

func TestRepairCDCProgressSchemaChangeAndRecoveryEpoch(t *testing.T) {
	ctx := context.Background()
	p, store, sink, now := repairProgressFixture(t)
	gen := repairProgressSeed(t, p, *now)
	cursor := scyllacdc.Progress{LastProcessedRecordTime: gocql.MinTimeUUID(now.Add(-30 * time.Second))}
	if err := p.SaveProgress(ctx, gen, "ks.table", []byte{1}, cursor); err != nil {
		t.Fatal(err)
	}
	changed, err := NewRepairCDCProgressManager("variants", "table-1", "v2", time.Hour, sink, store, func() time.Time { return *now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changed.GetCurrentGeneration(ctx); !errors.Is(err, ErrRepairCDCGap) {
		t.Fatalf("schema change not detected: %v", err)
	}
	if err := changed.Seed(ctx, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := changed.StartGeneration(ctx, gen); err != nil {
		t.Fatal(err)
	}
	got, err := changed.GetProgress(ctx, gen, "ks.table", []byte{1})
	if err != nil || got != (scyllacdc.Progress{}) {
		t.Fatalf("recovery reused old cursor: %v, %v", got, err)
	}
}
