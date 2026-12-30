// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestRepairCheckpointStoreFencesTakeoverAndFeedCAS(t *testing.T) {
	cfg := testScyllaConfigWithoutAutoMigrate(t)
	first, second := openTestStore(t, cfg, 0), openTestStore(t, cfg, 0)
	writer := first.(repair.Provider).RepairCheckpointStore()
	reader := second.(repair.Provider).RepairCheckpointStore()
	require.NotNil(t, writer)
	require.NotNil(t, reader)

	ctx := t.Context()
	family := "repair-checkpoint-test-" + newID()
	now := time.Now().UTC()
	lease, acquired, err := writer.Acquire(ctx, family, "writer-a", now, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	require.Equal(t, lease.ExpiresAt.Truncate(time.Millisecond), lease.ExpiresAt)

	_, acquired, err = reader.Acquire(ctx, family, "writer-b", now, time.Minute)
	require.NoError(t, err)
	require.False(t, acquired)

	initial, err := reader.Load(ctx, family)
	require.NoError(t, err)
	require.EqualValues(t, 0, initial.Version)
	feedCheckpoint, err := reader.CompareAndSwap(ctx, family, initial.Version, repair.Checkpoint{
		Sources: map[string]repair.SourceProgress{
			"stream-1": {Generation: "generation-1", Cursor: "cursor-1"},
		},
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, feedCheckpoint.Version)
	_, err = writer.Save(ctx, lease, initial.Version, repair.Checkpoint{CycleID: "stale-scheduler"})
	require.ErrorIs(t, err, repair.ErrCheckpointConflict)

	previousLease := lease
	lease, renewed, err := writer.Renew(ctx, lease, now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.True(t, renewed)
	require.Equal(t, lease.ExpiresAt.Truncate(time.Millisecond), lease.ExpiresAt)
	_, err = writer.Save(ctx, previousLease, feedCheckpoint.Version, repair.Checkpoint{})
	require.ErrorIs(t, err, repair.ErrLeaseLost)

	committed, err := writer.Save(ctx, lease, feedCheckpoint.Version, repair.Checkpoint{CycleID: "cycle-1"})
	require.NoError(t, err)
	require.EqualValues(t, 2, committed.Version)

	feedCheckpoint, err = reader.CompareAndSwap(ctx, family, committed.Version, repair.Checkpoint{
		CycleID: "cycle-1",
		Sources: map[string]repair.SourceProgress{
			"stream-1": {Generation: "generation-1", Cursor: "cursor-1"},
		},
	})
	require.NoError(t, err)
	require.EqualValues(t, 3, feedCheckpoint.Version)
	_, err = writer.Save(ctx, lease, committed.Version, repair.Checkpoint{CycleID: "stale-scheduler"})
	require.ErrorIs(t, err, repair.ErrCheckpointConflict)

	require.NoError(t, writer.Release(ctx, lease))
	takeover, acquired, err := reader.Acquire(ctx, family, "writer-b", now.Add(time.Second), time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	require.Greater(t, takeover.Fence, lease.Fence)
	_, err = writer.Save(ctx, lease, feedCheckpoint.Version, repair.Checkpoint{CycleID: "stale-owner"})
	require.ErrorIs(t, err, repair.ErrLeaseLost)
}

type feedCrashAdapter struct{}

func (feedCrashAdapter) Name() string         { return "ProductVariant" }
func (feedCrashAdapter) Directions() []string { return []string{"forward"} }
func (feedCrashAdapter) Discover(context.Context, string, string, int) (repair.Page, error) {
	return repair.Page{Done: true}, nil
}
func (feedCrashAdapter) Reconcile(context.Context, repair.Candidate) (repair.Outcome, error) {
	return repair.OutcomeUnchanged, nil
}
func (feedCrashAdapter) VerifyCoverage(context.Context, map[string]repair.LaneProgress) (repair.CoverageEvidence, error) {
	return repair.CoverageEvidence{Epoch: "generation", Directions: []string{"forward"}, VerifiedAt: time.Now(),
		Proof: json.RawMessage(`{"verified":true}`)}, nil
}

func TestRepairFeedCrashAndDelayedRenewalStayNotReadyAcrossReplicas(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	writer := first.(repair.Provider).RepairCheckpointStore()
	reader := second.(repair.Provider).RepairCheckpointStore()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	expiredAt := now.Add(-time.Second)
	lease, acquired, err := writer.Acquire(ctx, "repair-cdc:ProductVariant", "crashed-feed",
		expiredAt.Add(-30*time.Second), 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)
	require.Equal(t, expiredAt, lease.ExpiresAt)
	_, err = writer.CompareAndSwap(ctx, "ProductVariant", 0, repair.Checkpoint{
		CycleID: "previous-cycle",
		Lanes:   map[string]repair.LaneProgress{"forward": {Done: true}},
		Sources: map[string]repair.SourceProgress{"feed": {Generation: "generation", CaughtUp: true}},
		Coverage: repair.CoverageState{Epoch: "generation", VerifiedAt: now,
			Proof: json.RawMessage(`{"verified":true}`)},
		UpdatedAt: now,
	})
	require.NoError(t, err)
	registry := &repair.Registry{}
	require.NoError(t, registry.Register(feedCrashAdapter{}))
	replicas := make([]*repair.Engine, 2)
	for i, store := range []repair.CheckpointStore{writer, reader} {
		replicas[i], err = repair.NewEngine(store, registry, repair.DefaultConfig(newID()))
		require.NoError(t, err)
		require.NoError(t, replicas[i].RunOnce(ctx))
	}
	assertBlocked := func() {
		t.Helper()
		for _, replica := range replicas {
			status, err := replica.Status(ctx, "ProductVariant")
			require.NoError(t, err)
			require.False(t, status.Ready)
			require.Contains(t, status.Reason, repair.ErrFeedLivenessUnproven.Error())
			_, err = replica.CaptureCoverage(ctx, "ProductVariant")
			require.ErrorIs(t, err, repair.ErrNotReady)
			require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
			err = replica.CheckCoverage(ctx, "ProductVariant", repair.CoverageToken{})
			require.ErrorIs(t, err, repair.ErrNotReady)
			require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
			require.ErrorIs(t, replica.CheckReady(ctx), repair.ErrFeedLivenessUnproven)
		}
	}
	assertBlocked()

	// Execute the exact previously prepared renewal CAS after its old expiry.
	// It still applies because the predicate has no decision-time clock guard.
	newExpiry := expiredAt.Add(-time.Second).Add(30 * time.Second)
	applied, err := raw.Query(
		"UPDATE repair_checkpoints_by_family SET lease_expires=? WHERE family=? IF fence=? AND lease_holder=? AND lease_expires=?",
		newExpiry, lease.Family, int64(lease.Fence), lease.Holder, lease.ExpiresAt,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied, "the delayed stale renewal must reproduce the lease resurrection")
	require.True(t, newExpiry.After(time.Now()))
	assertBlocked()

	lease.ExpiresAt = newExpiry
	require.NoError(t, writer.Release(ctx, lease))
	successor, acquired, err := reader.Acquire(ctx, lease.Family, "successor", time.Now(), 30*time.Second)
	require.NoError(t, err)
	require.True(t, acquired)
	require.Greater(t, successor.Fence, lease.Fence)
	assertBlocked()
	require.NoError(t, reader.Release(ctx, successor))
}
