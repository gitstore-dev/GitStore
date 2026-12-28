// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

const feedLivenessTestTable = "ks." + repairCDCTable

type feedLivenessTestStore struct {
	repair.CheckpointStore
}

func (s *feedLivenessTestStore) CheckFeedLiveness(ctx context.Context, family string) error {
	if family != repairCDCFamily {
		return nil
	}
	return checkRepairFeedLiveness(ctx, s.Load, feedLivenessTestTable, time.Now())
}

type feedLivenessTestAdapter struct{}

func (feedLivenessTestAdapter) Name() string         { return repairCDCFamily }
func (feedLivenessTestAdapter) Directions() []string { return []string{"forward"} }
func (feedLivenessTestAdapter) Discover(context.Context, string, string, int) (repair.Page, error) {
	return repair.Page{Done: true}, nil
}
func (feedLivenessTestAdapter) Reconcile(context.Context, repair.Candidate) (repair.Outcome, error) {
	return repair.OutcomeUnchanged, nil
}
func (feedLivenessTestAdapter) VerifyCoverage(context.Context, map[string]repair.LaneProgress) (repair.CoverageEvidence, error) {
	return repair.CoverageEvidence{Epoch: "generation", Directions: []string{"forward"}, VerifiedAt: time.Now(),
		Proof: json.RawMessage(`{"verified":true}`)}, nil
}

// feedLivenessFixture describes the durable root and private feed records.
type feedLivenessFixture struct {
	rootGeneration    time.Time
	privateGeneration time.Time
	start             time.Time
	pending           bool
	blocked           bool
	// cursors maps stream ID to cursor time; a missing entry has no cursor.
	cursors map[string]time.Time
	streams []string
}

func freshFeedLivenessFixture(now time.Time) feedLivenessFixture {
	generation := now.Add(-time.Hour).UTC()
	return feedLivenessFixture{
		rootGeneration: generation, privateGeneration: generation, start: generation,
		streams: []string{"0a", "0b"},
		cursors: map[string]time.Time{"0a": now.Add(-5 * time.Second), "0b": now.Add(-4 * time.Second)},
	}
}

func writeFeedLivenessFixture(t *testing.T, store repair.CheckpointStore, f feedLivenessFixture) {
	t.Helper()
	ctx := t.Context()
	now := time.Now()
	generation := f.rootGeneration.Format(time.RFC3339Nano)
	source := repair.SourceProgress{Generation: generation, CaughtUp: true}
	if f.pending {
		source.Pending = []repair.Candidate{{Key: "change", Payload: json.RawMessage(`{}`)}}
	}
	root := repair.Checkpoint{
		CycleID: "previous-cycle",
		Lanes:   map[string]repair.LaneProgress{"forward": {Done: true}},
		Sources: map[string]repair.SourceProgress{repairCDCSourceKey: source},
		Coverage: repair.CoverageState{Epoch: "generation", VerifiedAt: now,
			Proof: json.RawMessage(`{"verified":true}`)},
		UpdatedAt: now,
	}
	for _, stream := range f.streams {
		root.Sources[repairCDCStreamKey+stream] = repair.SourceProgress{Generation: generation, CaughtUp: true}
	}
	_, err := store.CompareAndSwap(ctx, repairCDCFamily, 0, root)
	require.NoError(t, err)

	rawState, err := json.Marshal(repairCDCState{TableID: "table", Schema: "schema", Epoch: 1,
		Start: f.start, Generation: f.privateGeneration, Blocked: f.blocked})
	require.NoError(t, err)
	private := repair.Checkpoint{Sources: map[string]repair.SourceProgress{
		repairCDCStateKey(repairCDCFamily): {Generation: "private", Cursor: string(rawState)},
	}, UpdatedAt: now}
	for stream, at := range f.cursors {
		raw, err := json.Marshal(repairCDCCursor{Time: gocql.UUIDFromTime(at)})
		require.NoError(t, err)
		key := repairCDCCursorKey(repairCDCFamily, 1, f.privateGeneration, feedLivenessTestTable, stream)
		private.Sources[key] = repair.SourceProgress{Generation: "private", Cursor: string(raw)}
	}
	_, err = store.CompareAndSwap(ctx, repairCDCLeaseFamily, 0, private)
	require.NoError(t, err)
}

func TestCheckRepairFeedLivenessUsesDurableFrontier(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name   string
		edit   func(*feedLivenessFixture)
		reason string
	}{
		{name: "fresh frontier"},
		{name: "one stale stream", edit: func(f *feedLivenessFixture) { f.cursors["0b"] = now.Add(-2 * repairFeedMaxLag) },
			reason: "stream frontier lags"},
		{name: "missing cursor with old start", edit: func(f *feedLivenessFixture) { delete(f.cursors, "0a") },
			reason: "stream frontier lags"},
		{name: "future frontier", edit: func(f *feedLivenessFixture) { f.cursors["0a"] = now.Add(2 * repairFeedFutureTolerance) },
			reason: "in the future"},
		{name: "generation mismatch", edit: func(f *feedLivenessFixture) { f.privateGeneration = f.rootGeneration.Add(time.Minute) },
			reason: "generation differs"},
		{name: "pending change", edit: func(f *feedLivenessFixture) { f.pending = true }, reason: "pending"},
		{name: "blocked reader", edit: func(f *feedLivenessFixture) { f.blocked = true }, reason: "reconciliation"},
		{name: "no inventory", edit: func(f *feedLivenessFixture) { f.streams = nil }, reason: "inventory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := freshFeedLivenessFixture(now)
			if tc.edit != nil {
				tc.edit(&fixture)
			}
			store := repair.NewMemoryCheckpointStore()
			writeFeedLivenessFixture(t, store, fixture)
			err := checkRepairFeedLiveness(t.Context(), store.Load, feedLivenessTestTable, now)
			if tc.reason == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

func TestCheckRepairFeedLivenessWithoutCheckpointsFailsClosed(t *testing.T) {
	err := checkRepairFeedLiveness(t.Context(), repair.NewMemoryCheckpointStore().Load, feedLivenessTestTable, time.Now())
	require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
}

func TestProductVariantFeedLivenessGatesBothReplicas(t *testing.T) {
	for _, live := range []bool{true, false} {
		t.Run(map[bool]string{true: "live", false: "stale"}[live], func(t *testing.T) {
			ctx := t.Context()
			fixture := freshFeedLivenessFixture(time.Now())
			if !live {
				fixture.cursors["0a"] = time.Now().Add(-10 * time.Minute)
			}
			store := &feedLivenessTestStore{CheckpointStore: repair.NewMemoryCheckpointStore()}
			writeFeedLivenessFixture(t, store, fixture)
			registry := &repair.Registry{}
			require.NoError(t, registry.Register(feedLivenessTestAdapter{}))
			for i := range 2 {
				replica, err := repair.NewEngine(store, registry, repair.DefaultConfig("replica-"+string(rune('a'+i))))
				require.NoError(t, err)
				require.NoError(t, replica.RunOnce(ctx))
				status, err := replica.Status(ctx, repairCDCFamily)
				require.NoError(t, err)
				if live {
					require.True(t, status.Ready, status.Reason)
					_, err = replica.CaptureCoverage(ctx, repairCDCFamily)
					require.NoError(t, err)
					require.NoError(t, replica.CheckReady(ctx))
					continue
				}
				require.False(t, status.Ready)
				require.Contains(t, status.Reason, repair.ErrFeedLivenessUnproven.Error())
				_, err = replica.CaptureCoverage(ctx, repairCDCFamily)
				require.ErrorIs(t, err, repair.ErrNotReady)
				require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
				err = replica.CheckCoverage(ctx, repairCDCFamily, repair.CoverageToken{})
				require.ErrorIs(t, err, repair.ErrNotReady)
				require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
				require.ErrorIs(t, replica.CheckReady(ctx), repair.ErrFeedLivenessUnproven)
			}
		})
	}
}
