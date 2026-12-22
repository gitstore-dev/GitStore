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

type productDirtyReplayTestStore struct {
	progress  productDirtyReplayProgress
	entries   []productDirtyLogEntry
	snapshots []productCoverageSnapshot
	verifyErr error
	verifyFn  func(productDirtyRecord) error
	saved     int
	conflict  bool
}

func (s *productDirtyReplayTestStore) load(context.Context) (productDirtyReplayProgress, error) {
	return s.progress, nil
}

func (s *productDirtyReplayTestStore) snapshot(context.Context) (productCoverageSnapshot, error) {
	value := s.snapshots[0]
	if len(s.snapshots) > 1 {
		s.snapshots = s.snapshots[1:]
	}
	return value, nil
}

func (s *productDirtyReplayTestStore) page(context.Context, productDirtyReplayProgress, int) ([]productDirtyLogEntry, error) {
	return s.entries, nil
}

func (s *productDirtyReplayTestStore) verify(_ context.Context, record productDirtyRecord) error {
	if s.verifyFn != nil {
		return s.verifyFn(record)
	}
	return s.verifyErr
}

func (s *productDirtyReplayTestStore) save(_ context.Context, _, next productDirtyReplayProgress) (bool, error) {
	if s.conflict {
		return false, nil
	}
	s.progress = next
	s.saved++
	return true, nil
}

func TestProductDirtyReplayCASConflictIsRetryable(t *testing.T) {
	generation := gocql.TimeUUID()
	var snapshot productCoverageSnapshot
	snapshot[1] = productCoverageEvidence{generation: generation, revision: 3}
	store := &productDirtyReplayTestStore{
		progress:  productDirtyReplayProgress{shard: 1, generation: generation, after: 3, through: 3},
		snapshots: []productCoverageSnapshot{snapshot},
		conflict:  true,
	}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 2), errProductDirtyCASLost)
	require.EqualValues(t, 3, store.progress.after)
}

func TestProductDirtyReplayProgressRejectsMalformedEvidence(t *testing.T) {
	progress := productDirtyReplayProgress{
		round: gocql.TimeUUID().String(), epoch: 1, shard: 2,
		generation: gocql.TimeUUID(), after: 3, through: 8,
	}
	raw, err := encodeProductDirtyReplayProgress(progress)
	require.NoError(t, err)
	decoded, err := decodeProductDirtyReplayProgress(raw)
	require.NoError(t, err)
	require.Equal(t, progress, decoded)
	_, err = decodeProductDirtyReplayProgress(append(raw, ' '))
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	progress.after = 9
	_, err = encodeProductDirtyReplayProgress(progress)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	progress.after = 3
	progress.epoch = 0
	_, err = encodeProductDirtyReplayProgress(progress)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductDirtyReplayAdvancesBoundedDurableCursor(t *testing.T) {
	generation := gocql.TimeUUID()
	var snapshot productCoverageSnapshot
	snapshot[2] = productCoverageEvidence{generation: generation, revision: 15}
	store := &productDirtyReplayTestStore{
		progress:  productDirtyReplayProgress{shard: 2, generation: generation, after: 3, through: 15},
		snapshots: []productCoverageSnapshot{snapshot},
		entries:   []productDirtyLogEntry{{revision: 4}, {revision: 5}},
	}
	require.NoError(t, advanceProductDirtyReplay(t.Context(), store, 2))
	require.EqualValues(t, 5, store.progress.after, "a full page must not skip unseen records")
	store.entries = []productDirtyLogEntry{{revision: 7}}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 2), errProductDirtyReplayGap)
	require.EqualValues(t, 5, store.progress.after)
	store.entries = nil
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 2), errProductDirtyReplayGap)
	require.EqualValues(t, 5, store.progress.after)
}

func TestProductDirtyReplayDoesNotCheckpointRacingOrInvalidWork(t *testing.T) {
	generation := gocql.TimeUUID()
	var before productCoverageSnapshot
	before[1] = productCoverageEvidence{generation: generation, revision: 8}
	after := before
	after[1].revision++
	store := &productDirtyReplayTestStore{
		progress:  productDirtyReplayProgress{shard: 1, generation: generation, after: 2, through: 8},
		snapshots: []productCoverageSnapshot{before, after},
		entries:   []productDirtyLogEntry{{revision: 3}},
		verifyErr: datastore.ErrRepairRequired,
	}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 4), datastore.ErrProjectionNotReady)
	require.Zero(t, store.saved)
	store.snapshots = []productCoverageSnapshot{before}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 4), datastore.ErrRepairRequired)
	require.Zero(t, store.saved)
	store.verifyErr = nil
	store.entries = []productDirtyLogEntry{{revision: 3}, {revision: 3}}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 4), datastore.ErrRepairRequired)
	require.Zero(t, store.saved)
	store.entries = nil
	store.verifyErr = errors.New("unavailable")
	store.progress.after = store.progress.through
	require.NoError(t, advanceProductDirtyReplay(t.Context(), store, 4))
}

func TestProductDirtyReplayRejectsWrongGenerationAndOutOfBoundsPages(t *testing.T) {
	generation := gocql.TimeUUID()
	var snapshot productCoverageSnapshot
	snapshot[1] = productCoverageEvidence{generation: gocql.TimeUUID(), revision: 8}
	store := &productDirtyReplayTestStore{
		progress:  productDirtyReplayProgress{shard: 1, generation: generation, after: 2, through: 8},
		snapshots: []productCoverageSnapshot{snapshot},
	}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 2), datastore.ErrProjectionNotReady)
	snapshot[1].generation = generation
	store.snapshots = []productCoverageSnapshot{snapshot}
	store.entries = []productDirtyLogEntry{{revision: 9}}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 2), datastore.ErrRepairRequired)
	store.entries = []productDirtyLogEntry{{revision: 3}, {revision: 4}, {revision: 5}}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 2), datastore.ErrRepairRequired)
	require.Zero(t, store.saved)
}

func TestProductDirtyReplayDoesNotCheckpointValidPrefixBeforeInvalidRecord(t *testing.T) {
	generation := gocql.TimeUUID()
	var snapshot productCoverageSnapshot
	snapshot[1] = productCoverageEvidence{generation: generation, revision: 4}
	store := &productDirtyReplayTestStore{
		progress:  productDirtyReplayProgress{shard: 1, generation: generation, after: 2, through: 4},
		snapshots: []productCoverageSnapshot{snapshot},
		entries: []productDirtyLogEntry{
			{revision: 3, record: productDirtyRecord{OperationID: "valid"}},
			{revision: 4, record: productDirtyRecord{OperationID: "invalid"}},
		},
		verifyFn: func(record productDirtyRecord) error {
			if record.OperationID == "invalid" {
				return datastore.ErrRepairRequired
			}
			return nil
		},
	}
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 2), datastore.ErrRepairRequired)
	require.EqualValues(t, 2, store.progress.after)
	require.Zero(t, store.saved)
}

func TestProductDirtyReplayLifecycleRecordsPreserveContiguousCoverage(t *testing.T) {
	generation := gocql.TimeUUID()
	namespace, operation := gocql.TimeUUID(), gocql.TimeUUID().String()
	raw, err := encodeProductDirtyNamespaceLifecycle(namespace, operation)
	require.NoError(t, err)
	record, err := decodeProductDirtyRecord(raw)
	require.NoError(t, err)
	var snapshot productCoverageSnapshot
	snapshot[1] = productCoverageEvidence{generation: generation, revision: 5}
	store := &productDirtyReplayTestStore{
		progress:  productDirtyReplayProgress{shard: 1, generation: generation, after: 2, through: 5},
		snapshots: []productCoverageSnapshot{snapshot},
		entries: []productDirtyLogEntry{
			{revision: 3, record: record}, {revision: 4, record: record}, {revision: 5, record: record},
		},
		verifyFn: func(record productDirtyRecord) error {
			return verifyProductDirtyRecord(t.Context(), nil, record)
		},
	}
	require.NoError(t, advanceProductDirtyReplay(t.Context(), store, 4))
	require.EqualValues(t, 5, store.progress.after)
	store.progress.after = 2
	store.entries = store.entries[1:]
	require.ErrorIs(t, advanceProductDirtyReplay(t.Context(), store, 4), errProductDirtyReplayGap)
	require.EqualValues(t, 2, store.progress.after)
}
