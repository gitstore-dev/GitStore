// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductDriftAuthorityRequiresMatchingLiveClaims(t *testing.T) {
	namespace, uid := gocql.TimeUUID(), gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	row := productRow{NamespaceUID: namespace, UID: uid, Namespace: "shop", Name: "item",
		CreationTimestamp: created, ResourceVersion: "1", NamespaceState: "ACTIVE", FenceGeneration: 1}
	row.Shard = productNamespaceShard(uid.String())
	name := productClaim{Found: true, NamespaceUID: namespace, OwnerUID: uid,
		CreationTimestamp: created, Generation: 1, OperationID: "older-operation", State: "LIVE"}
	uidClaim := productClaim{Found: true, NamespaceUID: namespace, Name: "item",
		CreationTimestamp: created, Generation: 2, OperationID: "newer-operation", State: "LIVE"}
	require.NoError(t, validateProductDriftAuthority(row, name, uidClaim),
		"an interrupted, compensated claim can legitimately have a different last operation")
	cases := map[string]func(*productRow, *productClaim, *productClaim){
		"missing name claim": func(_ *productRow, claim, _ *productClaim) { claim.Found = false },
		"wrong namespace":    func(_ *productRow, _ *productClaim, claim *productClaim) { claim.NamespaceUID = gocql.TimeUUID() },
		"wrong owner":        func(_ *productRow, claim, _ *productClaim) { claim.OwnerUID = gocql.TimeUUID() },
		"wrong timestamp": func(_ *productRow, _ *productClaim, claim *productClaim) {
			claim.CreationTimestamp = created.Add(time.Millisecond)
		},
		"released":         func(_ *productRow, claim, _ *productClaim) { claim.State = "RELEASED" },
		"pending mutation": func(row *productRow, _, _ *productClaim) { row.MutationOperationID = "pending" },
		"invalid shard":    func(row *productRow, _, _ *productClaim) { row.Shard = (row.Shard + 1) % productNamespaceShardCount },
	}

	for label, mutate := range cases {
		t.Run(label, func(t *testing.T) {
			r, n, u := row, name, uidClaim
			mutate(&r, &n, &u)
			require.ErrorIs(t, validateProductDriftAuthority(r, n, u), datastore.ErrRepairRequired)
		})
	}
}

type productDriftTestStore struct {
	snapshots []productCoverageSnapshot
	state     productDriftProgress
	scanErr   error
	saved     int
}

func (s *productDriftTestStore) snapshot(context.Context) (productCoverageSnapshot, error) {
	result := s.snapshots[0]
	if len(s.snapshots) > 1 {
		s.snapshots = s.snapshots[1:]
	}
	return result, nil
}

func (s *productDriftTestStore) load(context.Context) (productDriftProgress, error) {
	return s.state, nil
}

func (s *productDriftTestStore) scan(context.Context, productDriftProgress) ([]byte, error) {
	return nil, s.scanErr
}

func (s *productDriftTestStore) save(_ context.Context, _, next productDriftProgress) (bool, error) {
	s.saved++
	s.state = next
	return true, nil
}

type productDriftRejectedSaveStore struct{ *productDriftTestStore }

func (*productDriftRejectedSaveStore) save(context.Context, productDriftProgress, productDriftProgress) (bool, error) {
	return false, nil
}

func TestProductDriftProgressDoesNotReportLostCheckpoints(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	for _, phase := range []productDriftPhase{productDriftUnstarted, productDriftAuthority, productDriftScanned} {
		store := &productDriftRejectedSaveStore{&productDriftTestStore{
			snapshots: []productCoverageSnapshot{snapshot},
			state:     productDriftProgress{phase: phase, snapshot: snapshot, epoch: 1},
		}}
		done, progressed, err := advanceProductDriftPageProgress(t.Context(), store)
		require.NoError(t, err)
		require.False(t, done)
		require.False(t, progressed, "a lost CAS must not trigger immediate retry")
	}
}

func TestProductDriftBatchContinuesDurableCheckpointsAndStopsAtSweep(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDriftTestStore{snapshots: []productCoverageSnapshot{snapshot}}
	page := func(ctx context.Context) (bool, bool, error) {
		return advanceProductDriftPageProgress(ctx, store)
	}
	more, err := advanceProductDriftBatch(t.Context(), 2, page)
	require.NoError(t, err)
	require.True(t, more)
	require.Equal(t, productDriftNames, store.state.phase)
	more, err = advanceProductDriftBatch(t.Context(), 2, page)
	require.NoError(t, err)
	require.False(t, more)
	require.Equal(t, productDriftScanned, store.state.phase)
	require.EqualValues(t, 1, store.state.completed)

	rejected := &productDriftRejectedSaveStore{store}
	more, err = advanceProductDriftBatch(t.Context(), 2, func(ctx context.Context) (bool, bool, error) {
		return advanceProductDriftPageProgress(ctx, rejected)
	})
	require.NoError(t, err)
	require.False(t, more)
	require.Equal(t, productDriftScanned, store.state.phase)
}

func TestProductDriftBatchReportsProgressBeforeTimeout(t *testing.T) {
	calls := 0
	more, err := advanceProductDriftBatch(t.Context(), 2, func(context.Context) (bool, bool, error) {
		calls++
		if calls == 1 {
			return false, true, nil
		}
		return false, false, context.DeadlineExceeded
	})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.True(t, more)
}

func TestProductDriftProgressFencesConcurrentChanges(t *testing.T) {
	var initial productCoverageSnapshot
	for shard := range initial {
		initial[shard] = productCoverageEvidence{generation: gocql.TimeUUID(), revision: 1}
	}
	changed := initial
	changed[2].revision++
	store := &productDriftTestStore{
		snapshots: []productCoverageSnapshot{initial, changed},
		state:     productDriftProgress{phase: productDriftAuthority, snapshot: initial, epoch: 1},
	}
	require.ErrorIs(t, advanceProductDriftTurn(t.Context(), store), datastore.ErrProjectionNotReady)
	require.Zero(t, store.saved, "a page read during a mutation must not advance durable progress")
	store.snapshots = []productCoverageSnapshot{initial, changed}
	store.scanErr = datastore.ErrRepairRequired
	require.ErrorIs(t, advanceProductDriftTurn(t.Context(), store), datastore.ErrProjectionNotReady,
		"a racing mutation can temporarily make otherwise valid claims appear inconsistent")
	require.Zero(t, store.saved)
	store.snapshots = []productCoverageSnapshot{initial}
	require.ErrorIs(t, advanceProductDriftTurn(t.Context(), store), datastore.ErrRepairRequired,
		"a stable inconsistent scan must still withdraw the certificate")
	store.snapshots = []productCoverageSnapshot{initial}
	store.scanErr = errors.New("unavailable")
	require.ErrorIs(t, advanceProductDriftTurn(t.Context(), store), store.scanErr)
	require.Zero(t, store.saved, "failed validation must not advance the cursor")
	store.scanErr = nil
	require.NoError(t, advanceProductDriftTurn(t.Context(), store))
	require.Equal(t, 1, store.saved)
	require.Equal(t, productDriftNames, store.state.phase)
	store.state.phase = productDriftScanned
	require.NoError(t, advanceProductDriftTurn(t.Context(), store))
	require.Equal(t, productDriftAuthority, store.state.phase, "completed discovery must be revisited")
	store.state.phase = productDriftUIDs
	store.state.cursor = nil
	done, err := advanceProductDriftPage(t.Context(), store)
	require.NoError(t, err)
	require.True(t, done, "a completed sweep must end the current batch")
	store.state.phase = productDriftUIDs
	store.state.cursor = []byte("old-page")
	store.snapshots = []productCoverageSnapshot{changed}
	require.NoError(t, advanceProductDriftTurn(t.Context(), store))
	require.Equal(t, productDriftAuthority, store.state.phase)
	require.Empty(t, store.state.cursor, "an old cursor cannot survive a changed writer epoch")
	require.Equal(t, changed, store.state.snapshot)
}

func TestProductDriftProgressRoundTripAndInvalidEvidence(t *testing.T) {
	var snapshot productCoverageSnapshot
	for shard := range snapshot {
		snapshot[shard] = productCoverageEvidence{generation: gocql.TimeUUID(), revision: int64(shard)}
	}

	progress := productDriftProgress{phase: productDriftNames, cursor: []byte("page"), snapshot: snapshot, epoch: 2, completed: 1}
	raw, err := encodeProductDriftProgress(progress)
	require.NoError(t, err)
	decoded, err := decodeProductDriftProgress(raw)
	require.NoError(t, err)
	require.Equal(t, progress, decoded)
	_, err = decodeProductDriftProgress([]byte(`{"version":1,"phase":3,"fences":[]}`))
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	_, err = decodeProductDriftProgress([]byte(`{`))
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductDriftCompletedEpochSurvivesRestartingScan(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDriftTestStore{snapshots: []productCoverageSnapshot{snapshot}}
	for range 4 {
		require.NoError(t, advanceProductDriftTurn(t.Context(), store))
	}
	require.Equal(t, productDriftScanned, store.state.phase)
	require.EqualValues(t, 1, store.state.epoch)
	require.EqualValues(t, 1, store.state.completed)
	require.NoError(t, advanceProductDriftTurn(t.Context(), store))
	require.Equal(t, productDriftAuthority, store.state.phase)
	require.EqualValues(t, 2, store.state.epoch)
	require.EqualValues(t, 1, store.state.completed)
	raw, err := encodeProductDriftProgress(store.state)
	require.NoError(t, err)
	restored, err := decodeProductDriftProgress(raw)
	require.NoError(t, err)
	require.Equal(t, store.state, restored)
}
