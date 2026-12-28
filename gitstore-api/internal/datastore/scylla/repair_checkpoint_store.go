// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
)

const (
	repairCheckpointTable = "repair_checkpoints_by_family"
	maxRepairCheckpoint   = 1 << 20
)

type scyllaRepairCheckpointStore struct {
	session *gocql.Session
	now     func() time.Time
	// feedTable is the private repair CDC source table used in cursor keys.
	feedTable string
}

type repairCheckpointRow struct {
	Version     int64      `db:"version"`
	Fence       int64      `db:"fence"`
	LeaseHolder *string    `db:"lease_holder"`
	LeaseExpiry *time.Time `db:"lease_expires"`
	Checkpoint  []byte     `db:"checkpoint"`
}

var _ repair.CheckpointStore = (*scyllaRepairCheckpointStore)(nil)

func (s *scyllaDatastore) RepairCheckpointStore() repair.CheckpointStore {
	if s == nil || s.session.Session == nil {
		return nil
	}
	return &scyllaRepairCheckpointStore{session: s.session.Session, now: time.Now, feedTable: s.keyspace + "." + repairCDCTable}
}

func (s *scyllaRepairCheckpointStore) CheckFeedLiveness(ctx context.Context, family string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if family != repairCDCFamily {
		return nil
	}
	return checkRepairFeedLiveness(ctx, s.Load, s.feedTable, s.now())
}

func (s *scyllaRepairCheckpointStore) read(ctx context.Context, family string) (repairCheckpointRow, bool, error) {
	var row repairCheckpointRow
	err := s.session.Query(
		"SELECT version,fence,lease_holder,lease_expires,checkpoint FROM "+repairCheckpointTable+" WHERE family=?",
		family,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(
		&row.Version, &row.Fence, &row.LeaseHolder, &row.LeaseExpiry, &row.Checkpoint,
	)
	if errors.Is(err, gocql.ErrNotFound) {
		return repairCheckpointRow{}, false, nil
	}
	if err != nil {
		return repairCheckpointRow{}, false, err
	}
	if row.Version < 0 || row.Fence < 0 || len(row.Checkpoint) == 0 || len(row.Checkpoint) > maxRepairCheckpoint ||
		(row.LeaseHolder == nil) != (row.LeaseExpiry == nil) {
		return repairCheckpointRow{}, false, fmt.Errorf("%w: malformed repair checkpoint row", repair.ErrCheckpointConflict)
	}
	return row, true, nil
}

func (s *scyllaRepairCheckpointStore) Acquire(ctx context.Context, family, holder string, now time.Time, ttl time.Duration) (repair.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return repair.Lease{}, false, err
	}
	if family == "" || holder == "" || now.IsZero() || ttl <= 0 {
		return repair.Lease{}, false, errors.New("scylla: acquire requires family, holder, time, and positive lease duration")
	}
	if len(family) > 256 || len(holder) > 256 {
		return repair.Lease{}, false, errors.New("scylla: repair checkpoint identity exceeds limit")
	}
	expires := now.Add(ttl).UTC().Truncate(time.Millisecond)
	if !expires.After(now) {
		return repair.Lease{}, false, errors.New("scylla: repair lease duration is below timestamp precision")
	}
	for range 3 {
		row, found, err := s.read(ctx, family)
		if err != nil {
			return repair.Lease{}, false, fmt.Errorf("read repair checkpoint before acquire: %w", err)
		}
		if !found {
			initial, marshalErr := marshalRepairCheckpoint(repair.Checkpoint{})
			if marshalErr != nil {
				return repair.Lease{}, false, marshalErr
			}
			applied, queryErr := s.session.Query(
				"INSERT INTO "+repairCheckpointTable+" (family,version,fence,lease_holder,lease_expires,checkpoint,updated_at) VALUES (?,?,?,?,?,?,?) IF NOT EXISTS",
				family, int64(0), int64(1), holder, expires, initial, now,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			if queryErr != nil {
				if lease, ok, readErr := s.confirmLease(ctx, family, holder, 1, expires); readErr == nil && ok {
					return lease, true, nil
				} else if readErr != nil {
					return repair.Lease{}, false, errors.Join(queryErr, readErr)
				}
				return repair.Lease{}, false, queryErr
			}
			if applied {
				return repair.Lease{Family: family, Holder: holder, Fence: 1, ExpiresAt: expires}, true, nil
			}
			continue
		}
		if row.LeaseHolder != nil && now.Before(*row.LeaseExpiry) {
			return repair.Lease{}, false, nil
		}
		if row.Fence == math.MaxInt64 {
			return repair.Lease{}, false, errors.New("scylla: repair checkpoint fence exhausted")
		}
		nextFence := row.Fence + 1
		conditions := "fence=? AND lease_holder=null AND lease_expires=null"
		args := []any{holder, expires, nextFence, family, row.Fence}
		if row.LeaseHolder != nil {
			conditions = "fence=? AND lease_holder=? AND lease_expires=?"
			args = []any{holder, expires, nextFence, family, row.Fence, *row.LeaseHolder, *row.LeaseExpiry}
		}
		applied, queryErr := s.session.Query(
			"UPDATE "+repairCheckpointTable+" SET lease_holder=?,lease_expires=?,fence=? WHERE family=? IF "+conditions,
			args...,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
		if queryErr != nil {
			if lease, ok, readErr := s.confirmLease(ctx, family, holder, uint64(nextFence), expires); readErr == nil && ok {
				return lease, true, nil
			} else if readErr != nil {
				return repair.Lease{}, false, errors.Join(queryErr, readErr)
			}
			return repair.Lease{}, false, queryErr
		}
		if applied {
			return repair.Lease{Family: family, Holder: holder, Fence: uint64(nextFence), ExpiresAt: expires}, true, nil
		}
	}
	return repair.Lease{}, false, nil
}

func (s *scyllaRepairCheckpointStore) confirmLease(ctx context.Context, family, holder string, fence uint64, expires time.Time) (repair.Lease, bool, error) {
	row, found, err := s.read(ctx, family)
	if err != nil || !found {
		return repair.Lease{}, false, err
	}
	if row.LeaseHolder == nil || *row.LeaseHolder != holder || uint64(row.Fence) != fence || !row.LeaseExpiry.Equal(expires) {
		return repair.Lease{}, false, nil
	}
	return repair.Lease{Family: family, Holder: holder, Fence: fence, ExpiresAt: expires}, true, nil
}

// Renew extends exclusivity only. Its CAS has no decision-time clock guard, so
// a delayed renewal can revive an expired lease at the same fence; fences still
// reject replaced owners. Feed liveness never relies on lease state.
func (s *scyllaRepairCheckpointStore) Renew(ctx context.Context, lease repair.Lease, now time.Time, ttl time.Duration) (repair.Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return repair.Lease{}, false, err
	}
	if lease.Family == "" || lease.Holder == "" || lease.Fence == 0 || now.IsZero() || ttl <= 0 {
		return repair.Lease{}, false, repair.ErrLeaseLost
	}
	row, found, err := s.read(ctx, lease.Family)
	if err != nil {
		return repair.Lease{}, false, err
	}
	if !found || !repairLeaseMatches(row, lease) || !now.Before(*row.LeaseExpiry) {
		return repair.Lease{}, false, repair.ErrLeaseLost
	}
	expires := now.Add(ttl).UTC().Truncate(time.Millisecond)
	if !expires.After(now) {
		return repair.Lease{}, false, errors.New("scylla: repair lease duration is below timestamp precision")
	}
	applied, queryErr := s.session.Query(
		"UPDATE "+repairCheckpointTable+" SET lease_expires=? WHERE family=? IF fence=? AND lease_holder=? AND lease_expires=?",
		expires, lease.Family, int64(lease.Fence), lease.Holder, *row.LeaseExpiry,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if queryErr != nil {
		if renewed, ok, readErr := s.confirmLease(ctx, lease.Family, lease.Holder, lease.Fence, expires); readErr == nil && ok {
			return renewed, true, nil
		} else if readErr != nil {
			return repair.Lease{}, false, errors.Join(queryErr, readErr)
		}
		return repair.Lease{}, false, queryErr
	}
	if !applied {
		return repair.Lease{}, false, repair.ErrLeaseLost
	}
	lease.ExpiresAt = expires
	return lease, true, nil
}

func (s *scyllaRepairCheckpointStore) Load(ctx context.Context, family string) (repair.Checkpoint, error) {
	if family == "" {
		return repair.Checkpoint{}, errors.New("scylla: load requires repair checkpoint family")
	}
	row, found, err := s.read(ctx, family)
	if err != nil {
		return repair.Checkpoint{}, err
	}
	if !found {
		return repair.Checkpoint{}, repair.ErrCheckpointNotFound
	}
	var checkpoint repair.Checkpoint
	if err := json.Unmarshal(row.Checkpoint, &checkpoint); err != nil || checkpoint.Version != row.Version {
		if err == nil {
			err = errors.New("stored version does not match checkpoint payload")
		}
		return repair.Checkpoint{}, fmt.Errorf("%w: decode repair checkpoint: %v", repair.ErrCheckpointConflict, err)
	}
	return checkpoint, nil
}

func (s *scyllaRepairCheckpointStore) Save(ctx context.Context, lease repair.Lease, expectedVersion int64, checkpoint repair.Checkpoint) (repair.Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return repair.Checkpoint{}, err
	}
	if expectedVersion < 0 || expectedVersion == math.MaxInt64 {
		return repair.Checkpoint{}, errors.New("scylla: repair checkpoint version exhausted or invalid")
	}
	row, found, err := s.read(ctx, lease.Family)
	if err != nil {
		return repair.Checkpoint{}, err
	}
	if !found || !repairLeaseMatches(row, lease) || !s.now().Before(*row.LeaseExpiry) {
		return repair.Checkpoint{}, repair.ErrLeaseLost
	}
	if row.Version != expectedVersion {
		return repair.Checkpoint{}, repair.ErrCheckpointConflict
	}
	checkpoint.Version = expectedVersion + 1
	checkpoint.UpdatedAt = s.now().UTC()
	raw, err := marshalRepairCheckpoint(checkpoint)
	if err != nil {
		return repair.Checkpoint{}, err
	}
	applied, queryErr := s.session.Query(
		"UPDATE "+repairCheckpointTable+" SET version=?,checkpoint=?,updated_at=? WHERE family=? IF version=? AND fence=? AND lease_holder=? AND lease_expires=?",
		checkpoint.Version, raw, checkpoint.UpdatedAt, lease.Family, expectedVersion, int64(lease.Fence), lease.Holder, *row.LeaseExpiry,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if queryErr != nil || !applied {
		current, currentFound, readErr := s.read(ctx, lease.Family)
		if readErr != nil {
			return repair.Checkpoint{}, errors.Join(queryErr, readErr)
		}
		if currentFound && current.Version == checkpoint.Version && bytes.Equal(current.Checkpoint, raw) &&
			repairLeaseMatches(current, lease) {
			return checkpoint, nil
		}
		if queryErr != nil {
			return repair.Checkpoint{}, queryErr
		}
		if !currentFound || !repairLeaseMatches(current, lease) {
			return repair.Checkpoint{}, repair.ErrLeaseLost
		}
		return repair.Checkpoint{}, repair.ErrCheckpointConflict
	}
	return checkpoint, nil
}

func (s *scyllaRepairCheckpointStore) CompareAndSwap(ctx context.Context, family string, expectedVersion int64, checkpoint repair.Checkpoint) (repair.Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return repair.Checkpoint{}, err
	}
	if family == "" || expectedVersion < 0 || expectedVersion == math.MaxInt64 {
		return repair.Checkpoint{}, errors.New("scylla: compare-and-swap requires family and valid expected version")
	}
	checkpoint.Version = expectedVersion + 1
	checkpoint.UpdatedAt = s.now().UTC()
	raw, err := marshalRepairCheckpoint(checkpoint)
	if err != nil {
		return repair.Checkpoint{}, err
	}
	row, found, err := s.read(ctx, family)
	if err != nil {
		return repair.Checkpoint{}, err
	}
	if !found {
		if expectedVersion != 0 {
			return repair.Checkpoint{}, repair.ErrCheckpointConflict
		}
		applied, queryErr := s.session.Query(
			"INSERT INTO "+repairCheckpointTable+" (family,version,fence,lease_holder,lease_expires,checkpoint,updated_at) VALUES (?,?,?,?,?,?,?) IF NOT EXISTS",
			family, checkpoint.Version, int64(0), nil, nil, raw, checkpoint.UpdatedAt,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
		if queryErr == nil && applied {
			return checkpoint, nil
		}
		current, found, readErr := s.read(ctx, family)
		if readErr != nil {
			return repair.Checkpoint{}, errors.Join(queryErr, readErr)
		}
		if found && current.Version == checkpoint.Version && bytes.Equal(current.Checkpoint, raw) {
			return checkpoint, nil
		}
		if queryErr != nil {
			return repair.Checkpoint{}, queryErr
		}
		return repair.Checkpoint{}, repair.ErrCheckpointConflict
	}
	if row.Version != expectedVersion {
		return repair.Checkpoint{}, repair.ErrCheckpointConflict
	}
	applied, queryErr := s.session.Query(
		"UPDATE "+repairCheckpointTable+" SET version=?,checkpoint=?,updated_at=? WHERE family=? IF version=?",
		checkpoint.Version, raw, checkpoint.UpdatedAt, family, expectedVersion,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if queryErr != nil || !applied {
		current, currentFound, readErr := s.read(ctx, family)
		if readErr != nil {
			return repair.Checkpoint{}, errors.Join(queryErr, readErr)
		}
		if currentFound && current.Version == checkpoint.Version && bytes.Equal(current.Checkpoint, raw) {
			return checkpoint, nil
		}
		if queryErr != nil {
			return repair.Checkpoint{}, queryErr
		}
		return repair.Checkpoint{}, repair.ErrCheckpointConflict
	}
	return checkpoint, nil
}

func (s *scyllaRepairCheckpointStore) Release(ctx context.Context, lease repair.Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	row, found, err := s.read(ctx, lease.Family)
	if err != nil {
		return err
	}
	if !found || !repairLeaseMatches(row, lease) || !s.now().Before(*row.LeaseExpiry) {
		return repair.ErrLeaseLost
	}
	applied, queryErr := s.session.Query(
		"UPDATE "+repairCheckpointTable+" SET lease_holder=null,lease_expires=null WHERE family=? IF fence=? AND lease_holder=? AND lease_expires=?",
		lease.Family, int64(lease.Fence), lease.Holder, *row.LeaseExpiry,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if queryErr != nil || !applied {
		current, currentFound, readErr := s.read(ctx, lease.Family)
		if readErr != nil {
			return errors.Join(queryErr, readErr)
		}
		if currentFound && current.Fence == int64(lease.Fence) && current.LeaseHolder == nil && current.LeaseExpiry == nil {
			return nil
		}
		if queryErr != nil {
			return queryErr
		}
		return repair.ErrLeaseLost
	}
	return nil
}

func repairLeaseMatches(row repairCheckpointRow, lease repair.Lease) bool {
	return lease.Family != "" && lease.Holder != "" && lease.Fence != 0 &&
		row.LeaseHolder != nil && *row.LeaseHolder == lease.Holder &&
		row.Fence == int64(lease.Fence) && row.LeaseExpiry != nil &&
		row.LeaseExpiry.Equal(lease.ExpiresAt)
}

func marshalRepairCheckpoint(checkpoint repair.Checkpoint) ([]byte, error) {
	raw, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxRepairCheckpoint {
		return nil, errors.New("scylla: repair checkpoint exceeds durable size limit")
	}
	return raw, nil
}
