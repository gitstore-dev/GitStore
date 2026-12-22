// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productDirtyRoundTestStore struct {
	progress      productDirtyRound
	snapshots     []productCoverageSnapshot
	cursor        []byte
	scanErr       error
	replayErr     error
	replays       []productDirtyReplayProgress
	done          bool
	conflict      bool
	clock         int64
	retirePending bool
	retireCalls   int
}

type productDirtyRoundCASStore struct {
	*productDirtyRoundTestStore
	version string
}

func (s *productDirtyRoundCASStore) load(context.Context) (productDirtyRound, error) {
	progress := s.progress
	progress.version = s.version
	return progress, nil
}

func (s *productDirtyRoundCASStore) save(_ context.Context, old, next productDirtyRound) (bool, error) {
	if old.version != s.version {
		return false, nil
	}
	s.progress = next
	s.version += "x"
	return true, nil
}

func TestProductDriftWithdrawalFencesUnstartedRoundWithoutSnapshot(t *testing.T) {
	store := &productDirtyRoundCASStore{productDirtyRoundTestStore: &productDirtyRoundTestStore{}, version: "v"}
	starter, err := store.load(t.Context())
	require.NoError(t, err)
	require.NoError(t, invalidateProductDirtyRound(t.Context(), store))
	require.EqualValues(t, 1, store.progress.epoch)
	require.Equal(t, productDirtyRoundUnstarted, store.progress.phase)
	applied, err := store.save(t.Context(), starter, productDirtyRound{phase: productDirtyRoundAuthority})
	require.NoError(t, err)
	require.False(t, applied, "a starter that read before withdrawal must lose its CAS")
	raw, err := encodeProductDirtyRound(store.progress)
	require.NoError(t, err)
	decoded, err := decodeProductDirtyRound(raw)
	require.NoError(t, err)
	require.Equal(t, store.progress, decoded)
}

func (s *productDirtyRoundTestStore) load(context.Context) (productDirtyRound, error) {
	return s.progress, nil
}

func (s *productDirtyRoundTestStore) save(_ context.Context, _, next productDirtyRound) (bool, error) {
	if s.conflict {
		return false, nil
	}
	s.progress = next
	return true, nil
}

func (s *productDirtyRoundTestStore) snapshot(context.Context) (productCoverageSnapshot, error) {
	value := s.snapshots[0]
	if len(s.snapshots) > 1 {
		s.snapshots = s.snapshots[1:]
	}
	return value, nil
}

func (s *productDirtyRoundTestStore) scan(context.Context, productDriftProgress) ([]byte, error) {
	return s.cursor, s.scanErr
}

func (s *productDirtyRoundTestStore) replay(_ context.Context, target productDirtyReplayProgress) (bool, error) {
	s.replays = append(s.replays, target)
	return s.done, s.replayErr
}

func (s *productDirtyRoundTestStore) retire(context.Context, productCoverageSnapshot) (bool, error) {
	s.retireCalls++
	return !s.retirePending, nil
}

func (s *productDirtyRoundTestStore) now() int64 {
	if s.clock == 0 {
		return 1000
	}
	return s.clock
}

func productDirtyTestSnapshot() productCoverageSnapshot {
	var snapshot productCoverageSnapshot
	for shard := range snapshot {
		snapshot[shard] = productCoverageEvidence{generation: gocql.TimeUUID(), revision: 1}
	}
	return snapshot
}

func TestProductDriftWithdrawalRestartsCertifiedRound(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{snapshot}, done: true}
	for range 5 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	old := store.progress
	require.Equal(t, productDirtyRoundCertified, old.phase)
	require.NoError(t, invalidateProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	require.Equal(t, old.epoch+1, store.progress.epoch)
	require.NotEqual(t, old.id, store.progress.id)
	require.Equal(t, snapshot, store.progress.start)
	require.Empty(t, store.progress.cursor)
	require.Zero(t, store.progress.through)

	store.conflict = true
	require.ErrorIs(t, invalidateProductDirtyRound(t.Context(), store), datastore.ErrConflict)
}

func TestProductDirtyRoundReplaysWritesBetweenBaselinePages(t *testing.T) {
	start := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{start}}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	round := store.progress.id
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	store.cursor = []byte("page")
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	current := start
	current[3].revision = 4
	store.snapshots = []productCoverageSnapshot{current}
	store.cursor = nil
	for range 3 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	require.Equal(t, productDirtyRoundReplay, store.progress.phase)
	require.Equal(t, start, store.progress.start)
	require.Equal(t, current, store.progress.through)
	store.done = true
	for range 2 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	require.Len(t, store.replays, 1)
	require.Equal(t, round, store.replays[0].round)
	require.EqualValues(t, 1, store.replays[0].after)
	require.EqualValues(t, 4, store.replays[0].through)
	current[3].revision = 5
	store.snapshots = []productCoverageSnapshot{current}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundReplay, store.progress.phase)
	require.EqualValues(t, 2, store.progress.epoch)
	require.EqualValues(t, 4, store.progress.start[3].revision)
	require.EqualValues(t, 5, store.progress.through[3].revision)
}

func TestProductDirtyRoundReplaysNewWritesBeforeRetiringOldPrefix(t *testing.T) {
	old := productDirtyTestSnapshot()
	current := old
	current[12].revision++
	store := &productDirtyRoundTestStore{
		progress:  productDirtyRound{id: "old", epoch: 1, phase: productDirtyRoundCertified, through: old, baselineAt: 1000},
		snapshots: []productCoverageSnapshot{current}, done: true, retirePending: true,
	}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundReplay, store.progress.phase)
	require.Equal(t, old, store.progress.start)
	require.Equal(t, current, store.progress.through)
	require.Zero(t, store.retireCalls)
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Len(t, store.replays, 1)
	require.EqualValues(t, old[12].revision, store.replays[0].after)
	require.EqualValues(t, current[12].revision, store.replays[0].through)
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, 1, store.retireCalls, "retention still proceeds when the certificate is current")
}

func TestProductDirtyRoundRejectsRacingPagesAndCASLoss(t *testing.T) {
	start := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{start}}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	changed := start
	changed[2].revision++
	store.snapshots = []productCoverageSnapshot{start, changed}
	store.scanErr = datastore.ErrRepairRequired
	require.ErrorIs(t, advanceProductDirtyRound(t.Context(), store), datastore.ErrProjectionNotReady)
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	store.snapshots = []productCoverageSnapshot{start}
	require.ErrorIs(t, advanceProductDirtyRound(t.Context(), store), datastore.ErrRepairRequired)
	store.scanErr = errors.New("unavailable")
	require.ErrorIs(t, advanceProductDirtyRound(t.Context(), store), store.scanErr)
	store.scanErr = nil
	store.conflict = true
	require.ErrorIs(t, advanceProductDirtyRound(t.Context(), store), datastore.ErrProjectionNotReady)
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	changed = start
	changed[2].generation = gocql.TimeUUID()
	store.snapshots = []productCoverageSnapshot{changed}
	require.ErrorIs(t, advanceProductDirtyRound(t.Context(), store), datastore.ErrProjectionNotReady)
}

func TestProductDirtyRoundRestartsAfterUnclassifiedRevision(t *testing.T) {
	start := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{start}}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	current := start
	current[0].revision++
	store.snapshots = []productCoverageSnapshot{current}
	for range 3 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	old := store.progress.id
	store.replayErr = errProductDirtyReplayGap
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	require.EqualValues(t, 2, store.progress.epoch)
	require.NotEqual(t, old, store.progress.id)
	require.Equal(t, current, store.progress.start)
}

func TestProductDirtyRoundPeriodicallyRescansWithoutNewWrites(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{snapshot}, done: true}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	for range 4 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	store.clock = 1000 + productDirtyBaselineIntervalSeconds
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	require.EqualValues(t, 2, store.progress.epoch)
}

func TestProductDirtyRoundFreshnessStartsBeforeBaselineScan(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{snapshot}, done: true}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.EqualValues(t, 1000, store.progress.baselineAt)
	store.clock = 1000 + productDirtyBaselineIntervalSeconds
	for range 4 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	_, err := readProductDirtyCertificate(t.Context(), store)
	require.NoError(t, err, "durable evidence is distinct from process-local freshness")
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	require.Equal(t, store.clock, store.progress.baselineAt)
}

func TestProductDirtyRoundMakesProgressWithNonpositiveClock(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{
		snapshots: []productCoverageSnapshot{snapshot}, done: true, clock: -500,
	}
	for range 5 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	_, err := readProductDirtyCertificateEvidence(t.Context(), store)
	require.NoError(t, err)

	require.NoError(t, invalidateProductDirtyRound(t.Context(), store))
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	require.Equal(t, snapshot, store.progress.start)
}

func TestProductDirtyRoundLegacyBaselineRequiresFreshScan(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{snapshot}, done: true}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	legacyScan := store.progress
	legacyScan.baselineAt = 0
	for range 4 {
		require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	}
	for _, progress := range []productDirtyRound{legacyScan, store.progress} {
		legacy, err := encodeProductDirtyRoundVersion(progress, 1)
		require.NoError(t, err)
		decoded, err := decodeProductDirtyRound(legacy)
		require.NoError(t, err)
		require.Equal(t, productDirtyRoundUnstarted, decoded.phase)
		require.Equal(t, progress.epoch, decoded.epoch)
		restarted := &productDirtyRoundTestStore{progress: decoded, snapshots: []productCoverageSnapshot{snapshot}}
		require.NoError(t, advanceProductDirtyRound(t.Context(), restarted))
		require.Equal(t, productDirtyRoundAuthority, restarted.progress.phase)
		require.EqualValues(t, 2, restarted.progress.epoch)
	}
}

func TestProductDirtyRoundBatchContinuesDurableReplayPages(t *testing.T) {
	start := productDirtyTestSnapshot()
	through := start
	through[0].revision += 10
	store := &productDirtyRoundTestStore{
		progress:  productDirtyRound{phase: productDirtyRoundReplay, start: start, through: through},
		snapshots: []productCoverageSnapshot{through},
	}
	require.NoError(t, runProductDirtyRoundBatch(t.Context(), store, 4))
	require.Len(t, store.replays, 4)
}

func TestProductDirtyRoundCodecRejectsMalformedBounds(t *testing.T) {
	start := productDirtyTestSnapshot()
	store := &productDirtyRoundTestStore{snapshots: []productCoverageSnapshot{start}}
	require.NoError(t, advanceProductDirtyRound(t.Context(), store))
	raw, err := encodeProductDirtyRound(store.progress)
	require.NoError(t, err)
	decoded, err := decodeProductDirtyRound(raw)
	require.NoError(t, err)
	require.Equal(t, store.progress, decoded)
	_, err = decodeProductDirtyRound(append(raw, ' '))
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	store.progress.phase = productDirtyRoundReplay
	store.progress.through = start
	store.progress.through[0].revision = 0
	_, err = encodeProductDirtyRound(store.progress)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}
