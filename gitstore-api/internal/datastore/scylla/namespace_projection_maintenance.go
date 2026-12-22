// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const namespaceBucketProjectionRepairPageSize = 100

type namespaceBucketProjectionSource struct {
	CreationTimestamp time.Time `db:"creation_timestamp"`
	WatchCommitted    *bool     `db:"watch_committed"`
}

func (s *scyllaDatastore) NamespaceBucketProjectionMaintenanceStore() datastore.NamespaceBucketProjectionMaintenanceStore {
	return s
}

// MaintainNamespaceBucketProjection processes one bounded page from either the
// authoritative source or the list index. It deliberately publishes no
// completeness/readiness claim; repeated passes recover missed drift.
func (s *scyllaDatastore) MaintainNamespaceBucketProjection(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}

	var version, phase string
	var page []byte
	err := s.session.Session.Query(
		"SELECT version,phase,paging_state FROM namespace_bucket_projection_states_by_id WHERE id='sweep'",
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &phase, &page)
	if errors.Is(err, gocql.ErrNotFound) {
		_, err = s.session.Session.Query(
			"INSERT INTO namespace_bucket_projection_states_by_id (id,version,phase) VALUES ('sweep',?,'source') IF NOT EXISTS",
			uuid.NewString(),
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		return false, err
	}
	if err != nil {
		return false, err
	}
	if id, err := uuid.Parse(version); err != nil || id.String() != version || len(page) > 32<<10 {
		return false, datastore.ErrRepairRequired
	}

	statement := "SELECT uid,creation_timestamp FROM namespaces_by_uid"
	if phase == "index" {
		statement = "SELECT bucket,creation_timestamp,uid FROM namespaces_by_bucket"
	} else if phase != "source" {
		return false, datastore.ErrRepairRequired
	}
	iter := s.session.Session.Query(statement).
		WithContext(ctx).
		Consistency(gocql.Quorum).
		PageSize(namespaceBucketProjectionRepairPageSize).
		PageState(page).
		Prefetch(0).
		Iter()

	var scanErr error
	if phase == "source" {
		var uid gocql.UUID
		var created time.Time
		scanned := 0
		for iter.Scan(&uid, &created) {
			if err := ctx.Err(); err != nil {
				scanErr = err
				break
			}
			scanned++
			if scanned > namespaceBucketProjectionRepairPageSize || uid == (gocql.UUID{}) || created.IsZero() {
				scanErr = datastore.ErrRepairRequired
				break
			}
			if err := s.ensureNamespaceBucketProjection(ctx, uid); err != nil {
				scanErr = err
				break
			}
		}
	} else {
		var bucket string
		var created time.Time
		var uid gocql.UUID
		scanned := 0
		for iter.Scan(&bucket, &created, &uid) {
			if err := ctx.Err(); err != nil {
				scanErr = err
				break
			}
			scanned++
			if scanned > namespaceBucketProjectionRepairPageSize || bucket == "" || created.IsZero() || uid == (gocql.UUID{}) {
				scanErr = datastore.ErrRepairRequired
				break
			}
			if err := s.reconcileNamespaceBucketProjection(ctx, bucket, created, uid); err != nil {
				scanErr = err
				break
			}
		}
	}
	next := append([]byte(nil), iter.PageState()...)
	closeErr := iter.Close()
	if scanErr != nil {
		return false, scanErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	if len(next) > 32<<10 {
		return false, datastore.ErrRepairRequired
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	finished := false
	if len(next) == 0 {
		if phase == "source" {
			phase = "index"
		} else {
			phase = "source"
			finished = true
		}
	}
	applied, err := s.session.Session.Query(
		"UPDATE namespace_bucket_projection_states_by_id SET version=?,phase=?,paging_state=? WHERE id='sweep' IF version=?",
		uuid.NewString(), phase, next, version,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return false, err
	}
	return finished && applied, nil
}

func (s *scyllaDatastore) ensureNamespaceBucketProjection(ctx context.Context, uid gocql.UUID) error {
	current, found, err := s.readNamespaceBucketProjectionSource(ctx, uid)
	if err != nil {
		return err
	}
	if !found || (current.WatchCommitted != nil && !*current.WatchCommitted) {
		return nil
	}
	created := current.CreationTimestamp
	bucket := namespaceBucket(created)
	if err := s.session.Session.Query(
		"INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?)",
		bucket, created, uid,
	).WithContext(ctx).Consistency(gocql.Quorum).Exec(); err != nil {
		return err
	}
	current, found, err = s.readNamespaceBucketProjectionSource(ctx, uid)
	if err != nil {
		return err
	}
	if !found {
		return s.deleteNamespaceBucketProjection(ctx, bucket, created, uid)
	}
	if current.WatchCommitted != nil && !*current.WatchCommitted {
		return datastore.ErrConflict
	}
	if !current.CreationTimestamp.Equal(created) {
		return s.deleteNamespaceBucketProjection(ctx, bucket, created, uid)
	}
	return nil
}

func (s *scyllaDatastore) reconcileNamespaceBucketProjection(ctx context.Context, bucket string, created time.Time, uid gocql.UUID) error {
	current, found, err := s.readNamespaceBucketProjectionSource(ctx, uid)
	if err != nil {
		return err
	}
	if found && current.WatchCommitted != nil && !*current.WatchCommitted {
		return nil
	}
	if found && current.CreationTimestamp.Equal(created) && namespaceBucket(current.CreationTimestamp) == bucket {
		return nil
	}
	return s.deleteNamespaceBucketProjection(ctx, bucket, created, uid)
}

func (s *scyllaDatastore) readNamespaceBucketProjectionSource(ctx context.Context, uid gocql.UUID) (namespaceBucketProjectionSource, bool, error) {
	var source namespaceBucketProjectionSource
	err := s.session.Query(
		"SELECT creation_timestamp,watch_committed FROM namespaces_by_uid WHERE uid=?",
		nil,
	).WithContext(ctx).Consistency(gocql.Serial).Bind(uid).GetRelease(&source)
	if errors.Is(err, gocql.ErrNotFound) {
		return namespaceBucketProjectionSource{}, false, nil
	}
	if err != nil {
		return namespaceBucketProjectionSource{}, false, err
	}
	if source.CreationTimestamp.IsZero() {
		return namespaceBucketProjectionSource{}, false, datastore.ErrRepairRequired
	}
	return source, true, nil
}

func (s *scyllaDatastore) deleteNamespaceBucketProjection(ctx context.Context, bucket string, created time.Time, uid gocql.UUID) error {
	_, err := s.session.Session.Query(
		"DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=? IF EXISTS",
		bucket, created, uid,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	return err
}

var _ datastore.NamespaceBucketProjectionMaintenanceCapable = (*scyllaDatastore)(nil)
