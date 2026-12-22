// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/stretchr/testify/require"
)

type feedLivenessTestStore struct {
	repair.CheckpointStore
}

func (*feedLivenessTestStore) CheckFeedLiveness(ctx context.Context, family string) error {
	return (&scyllaRepairCheckpointStore{}).CheckFeedLiveness(ctx, family)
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

func TestProductVariantFeedLivenessBlocksBothReplicas(t *testing.T) {
	ctx := t.Context()
	now := time.Now()
	store := &feedLivenessTestStore{CheckpointStore: repair.NewMemoryCheckpointStore()}
	_, err := store.CompareAndSwap(ctx, repairCDCFamily, 0, repair.Checkpoint{
		CycleID: "previous-cycle",
		Lanes:   map[string]repair.LaneProgress{"forward": {Done: true}},
		Sources: map[string]repair.SourceProgress{"feed": {Generation: "generation", CaughtUp: true}},
		Coverage: repair.CoverageState{Epoch: "generation", VerifiedAt: now,
			Proof: json.RawMessage(`{"verified":true}`)},
		UpdatedAt: now,
	})
	require.NoError(t, err)
	registry := &repair.Registry{}
	require.NoError(t, registry.Register(feedLivenessTestAdapter{}))
	replicas := make([]*repair.Engine, 2)
	for i := range replicas {
		replicas[i], err = repair.NewEngine(store, registry, repair.DefaultConfig("replica-"+string(rune('a'+i))))
		require.NoError(t, err)
		require.NoError(t, replicas[i].RunOnce(ctx))
	}
	assertBlocked := func() {
		t.Helper()
		for _, replica := range replicas {
			status, err := replica.Status(ctx, repairCDCFamily)
			require.NoError(t, err)
			require.False(t, status.Ready)
			require.True(t, strings.Contains(status.Reason, repair.ErrFeedLivenessUnproven.Error()), status.Reason)
			_, err = replica.CaptureCoverage(ctx, repairCDCFamily)
			require.ErrorIs(t, err, repair.ErrNotReady)
			require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
			err = replica.CheckCoverage(ctx, repairCDCFamily, repair.CoverageToken{})
			require.ErrorIs(t, err, repair.ErrNotReady)
			require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
			require.ErrorIs(t, replica.CheckReady(ctx), repair.ErrFeedLivenessUnproven)
		}
	}
	assertBlocked()
}
