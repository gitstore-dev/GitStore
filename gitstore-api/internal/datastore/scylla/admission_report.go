// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func (s *scyllaDatastore) AdmissionReportStore() datastore.AdmissionReportStore { return s }

func (s *scyllaDatastore) CreateAdmissionReport(ctx context.Context, r *datastore.AdmissionReport) error {
	if err := datastore.ValidateAdmissionReport(r); err != nil {
		return err
	}
	if r.ResourceVersion != "1" || r.Status.State != "QUEUED" {
		return datastore.ErrInvalidArgument
	}
	// Publish immutable discovery hints before accepting authority. Orphans
	// are harmless and swept; an accepted creation cannot miss these writes.
	if err := s.ensureAdmissionReportIndex(ctx, r); err != nil {
		return err
	}
	payload, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// Conditional UPDATE creates cells without INSERT's permanent row-liveness
	// marker, so terminal TTL removes the entire summary row. A null version is
	// the absent-row precondition; all supported writes set version and payload.
	applied, err := s.session.Session.Query(`UPDATE admission_reports_by_uid SET resource_version = ?, payload = ? WHERE uid = ? AND row_kind = 'summary' IF resource_version = null`, r.ResourceVersion, payload, r.UID).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	if err != nil {
		return err
	}
	if applied {
		return nil
	}
	old, err := s.GetAdmissionReport(ctx, r.UID)
	if err != nil {
		return err
	}
	if datastore.SameAdmissionReportCreation(old, r) {
		return nil
	}
	return datastore.ErrAlreadyExists
}

func (s *scyllaDatastore) GetAdmissionReport(ctx context.Context, uid string) (*datastore.AdmissionReport, error) {
	if err := datastore.ValidateAdmissionReportUID(uid); err != nil {
		return nil, err
	}
	var payload []byte
	err := s.session.Session.Query(`SELECT payload FROM admission_reports_by_uid WHERE uid = ? AND row_kind = 'summary'`, uid).WithContext(ctx).Consistency(gocql.Serial).Scan(&payload)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var r datastore.AdmissionReport
	if len(payload) > datastore.MaxAdmissionReportBytes {
		return nil, datastore.ErrInvalidArgument
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&r); err != nil {
		return nil, err
	}
	if err := datastore.ValidateAdmissionReport(&r); err != nil {
		return nil, err
	}
	if r.UID != uid {
		return nil, datastore.ErrConflict
	}
	if datastore.AdmissionReportExpired(&r, time.Now()) {
		return nil, datastore.ErrNotFound
	}
	return &r, nil
}

func (s *scyllaDatastore) UpdateAdmissionReportStatus(ctx context.Context, uid, expected string, status datastore.AdmissionReportResolved) (*datastore.AdmissionReport, error) {
	old, err := s.GetAdmissionReport(ctx, uid)
	if err != nil {
		return nil, err
	}
	next, err := datastore.AdvanceAdmissionReport(old, expected, status, time.Now())
	if err != nil {
		return nil, err
	}
	if err := s.commitAdmissionDiagnosticReport(ctx, next, expected); err != nil {
		return nil, err
	}
	return next, nil
}

func (s *scyllaDatastore) commitAdmissionDiagnosticReport(ctx context.Context, next *datastore.AdmissionReport, expected string) error {
	uid := next.UID
	payload, err := json.Marshal(next)
	if err != nil {
		return err
	}
	var applied bool
	if next.Status.ExpiresAt == nil {
		applied, err = s.session.Session.Query(`UPDATE admission_reports_by_uid SET resource_version = ?, payload = ? WHERE uid = ? AND row_kind = 'summary' IF resource_version = ?`, next.ResourceVersion, payload, uid, expected).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	} else {
		ttl := int(math.Ceil(time.Until(*next.Status.ExpiresAt).Seconds()))
		if ttl <= 0 {
			return datastore.ErrNotFound
		}
		// A private seven-day expiry intent survives the visible summary's
		// physical TTL, so bounded cleanup can emit a real CDC deletion.
		batch := s.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.Cons = gocql.Quorum
		batch.SerialConsistency(gocql.Serial)
		batch.Query(`UPDATE admission_reports_by_uid USING TTL ? SET resource_version=?,payload=? WHERE uid=? AND row_kind='summary' IF resource_version=?`, ttl, next.ResourceVersion, payload, uid, expected)
		batch.Query(`UPDATE admission_reports_by_uid USING TTL ? SET resource_version=?,payload=? WHERE uid=? AND row_kind='expiry'`, ttl+7*24*60*60, next.ResourceVersion, payload, uid)
		var iter *gocql.Iter
		applied, iter, err = s.session.Session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			if closeErr := iter.Close(); err == nil {
				err = closeErr
			}
		}
	}
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}
