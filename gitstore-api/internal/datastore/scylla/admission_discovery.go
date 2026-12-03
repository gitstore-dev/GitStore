// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

// Storage choice: the UID/discriminator authority cannot supply namespace/time
// and exact-revision ordering through a single secondary index. A materialized
// view permits only one new primary-key column, so adding both discovery scope
// and creation order would require a new authoritative layout. Immutable thin
// hints avoid that migration and copying mutable report payloads. Foreground
// writes publish hints first; bounded source/index sweeps handle retained rows,
// missed drift and orphan hints. Every public result is rehydrated from authority.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

func (s *scyllaDatastore) AdmissionReportDiscovery() datastore.AdmissionReportDiscoveryStore {
	return s
}
func (s *scyllaDatastore) AdmissionReportCursorKey(ctx context.Context) ([]byte, error) {
	var key []byte
	err := s.session.Session.Query(`SELECT cursor_key FROM admission_discovery_states_by_id WHERE id='cursor-key'`).WithContext(ctx).Consistency(gocql.Serial).Scan(&key)
	if errors.Is(err, gocql.ErrNotFound) {
		key = make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		_, err = s.session.Session.Query(`INSERT INTO admission_discovery_states_by_id(id,cursor_key) VALUES('cursor-key',?) IF NOT EXISTS`, key).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		if err != nil {
			return nil, err
		}
		return s.AdmissionReportCursorKey(ctx)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, datastore.ErrInvalidArgument
	}
	return key, nil
}
func (s *scyllaDatastore) ensureAdmissionReportIndex(ctx context.Context, r *datastore.AdmissionReport) error {
	if datastore.AdmissionReportExpired(r, time.Now()) {
		return nil
	}
	for _, entry := range datastore.AdmissionReportIndexEntries(r) {
		stmt := `INSERT INTO admission_reports_by_discovery(partition,position,uid) VALUES(?,?,?)`
		args := []any{entry.Partition, entry.Order, entry.UID}
		if r.Status.ExpiresAt != nil {
			ttl := int(math.Ceil(time.Until(*r.Status.ExpiresAt).Seconds()))
			if ttl <= 0 {
				return nil
			}
			stmt += ` USING TTL ?`
			args = append(args, ttl)
		}
		if err := s.session.Session.Query(stmt, args...).WithContext(ctx).Consistency(gocql.Quorum).Exec(); err != nil {
			return err
		}
	}
	return nil
}
func (s *scyllaDatastore) ReadAdmissionReportIndex(ctx context.Context, partition, position string, backward bool, limit int) ([]datastore.AdmissionReportIndexEntry, error) {
	if limit < 1 || limit > datastore.AdmissionDiscoveryShardRows || len(partition) > 100 {
		return nil, datastore.ErrInvalidArgument
	}
	var ready bool
	if err := s.session.Session.Query(`SELECT ready FROM admission_discovery_states_by_id WHERE id='sweep'`).WithContext(ctx).Consistency(gocql.Quorum).Scan(&ready); err != nil || !ready {
		return nil, datastore.ErrRepairRequired
	}
	stmt := `SELECT position,uid FROM admission_reports_by_discovery WHERE partition=?`
	args := []any{partition}
	if position != "" {
		op := "<"
		if backward {
			op = ">"
		}
		stmt += ` AND position` + op + `?`
		args = append(args, position)
	}
	if backward {
		stmt += ` ORDER BY position ASC`
	}
	stmt += ` LIMIT ?`
	args = append(args, limit)
	iter := s.session.Session.Query(stmt, args...).WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit).Iter()
	var order, uid string
	out := make([]datastore.AdmissionReportIndexEntry, 0, datastore.AdmissionDiscoveryShardRows)
	for iter.Scan(&order, &uid) {
		out = append(out, datastore.AdmissionReportIndexEntry{Partition: partition, Order: order, UID: uid})
	}
	return out, iter.Close()
}

// MaintainAdmissionReportDiscovery performs one resumable bounded sweep page.
// Source enumeration repairs missed/missing hints, then index enumeration
// removes dangling/wrong hints. Competing replicas repeat safe work and advance
// the shared checkpoint by CAS only after every repair succeeds.
func (s *scyllaDatastore) MaintainAdmissionReportDiscovery(ctx context.Context) (bool, error) {
	var version, phase string
	var page []byte
	var ready bool
	err := s.session.Session.Query(`SELECT version,phase,paging_state,ready FROM admission_discovery_states_by_id WHERE id='sweep'`).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &phase, &page, &ready)
	if errors.Is(err, gocql.ErrNotFound) {
		_, err = s.session.Session.Query(`INSERT INTO admission_discovery_states_by_id(id,version,phase,ready) VALUES('sweep',?,'source',false) IF NOT EXISTS`, uuid.NewString()).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		return false, err
	}
	if err != nil {
		return false, err
	}
	stmt := `SELECT uid,row_kind,payload FROM admission_reports_by_uid`
	if phase == "index" {
		stmt = `SELECT uid,partition,position FROM admission_reports_by_discovery`
	} else if phase != "source" {
		return false, datastore.ErrInvalidArgument
	}
	iter := s.session.Session.Query(stmt).WithContext(ctx).Consistency(gocql.Quorum).PageSize(100).PageState(page).Prefetch(0).Iter()
	var uid, key string
	var payload []byte
	var position string
	for {
		if phase == "source" {
			if !iter.Scan(&uid, &key, &payload) {
				break
			}
			if key != "summary" && key != "expiry" {
				continue
			}
			var r datastore.AdmissionReport
			if len(payload) > datastore.MaxAdmissionReportBytes || json.Unmarshal(payload, &r) != nil || r.UID != uid || datastore.ValidateAdmissionReport(&r) != nil {
				_ = iter.Close()
				return false, datastore.ErrRepairRequired
			}
			if key == "expiry" {
				if r.Status.State != "COMPLETED" {
					_ = iter.Close()
					return false, datastore.ErrRepairRequired
				}
				if datastore.AdmissionReportExpired(&r, time.Now()) {
					_, err = s.session.Session.Query(`DELETE FROM admission_reports_by_uid WHERE uid=? AND row_kind='expiry' IF resource_version=?`, uid, r.ResourceVersion).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
				}
			} else {
				err = s.ensureAdmissionReportIndex(ctx, &r)
				// Backfill retained terminal reports written before expiry intents.
				if err == nil && r.Status.ExpiresAt != nil && !datastore.AdmissionReportExpired(&r, time.Now()) {
					ttl := int(math.Ceil(time.Until(r.Status.ExpiresAt.Add(7 * 24 * time.Hour)).Seconds()))
					_, err = s.session.Session.Query(`UPDATE admission_reports_by_uid USING TTL ? SET resource_version=?,payload=? WHERE uid=? AND row_kind='expiry' IF resource_version=null`, ttl, r.ResourceVersion, payload, uid).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
				}
			}
		} else {
			if !iter.Scan(&uid, &key, &position) {
				break
			}
			var r *datastore.AdmissionReport
			readErr := datastore.ValidateAdmissionReportUID(uid)
			if readErr == nil {
				r, readErr = s.GetAdmissionReport(ctx, uid)
			} else {
				readErr = datastore.ErrNotFound
			}
			if readErr != nil && !errors.Is(readErr, datastore.ErrNotFound) {
				_ = iter.Close()
				return false, readErr
			}
			valid := false
			if r != nil {
				for _, e := range datastore.AdmissionReportIndexEntries(r) {
					if e.Partition == key && e.Order == position {
						valid = true
						break
					}
				}
			}
			if !valid {
				err = s.session.Session.Query(`DELETE FROM admission_reports_by_discovery WHERE partition=? AND position=? IF uid=?`, key, position, uid).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Exec()
			}
		}
		if err != nil {
			_ = iter.Close()
			return false, err
		}
	}
	// Supplying PageState disables automatic iteration across server pages.
	next := append([]byte(nil), iter.PageState()...)
	if err = iter.Close(); err != nil {
		return false, err
	}
	finished := false
	if len(next) == 0 {
		if phase == "source" {
			phase = "index"
		} else {
			phase = "source"
			ready = true
			finished = true
		}
	}
	_, err = s.session.Session.Query(`UPDATE admission_discovery_states_by_id SET version=?,phase=?,paging_state=?,ready=? WHERE id='sweep' IF version=?`, uuid.NewString(), phase, next, ready, version).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	return finished, err
}
