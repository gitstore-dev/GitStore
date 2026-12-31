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

func (s *scyllaDatastore) AdmissionReportDiagnostics() datastore.AdmissionReportDiagnosticStore {
	return s
}
func (s *scyllaDatastore) CompleteAdmissionReport(ctx context.Context, uid, expected string, status datastore.AdmissionReportResolved, input datastore.AdmissionDiagnosticBatch) (*datastore.AdmissionReport, error) {
	return s.completeAdmissionReport(ctx, uid, expected, status, input, true)
}
func (s *scyllaDatastore) completeAdmissionReport(ctx context.Context, uid, expected string, status datastore.AdmissionReportResolved, input datastore.AdmissionDiagnosticBatch, replay bool) (*datastore.AdmissionReport, error) {
	return datastore.CompleteAdmissionReportDiagnostics(ctx, datastore.AdmissionDiagnosticPersistence{Get: s.GetAdmissionReport, Seal: s.sealAdmissionDiagnostics, Commit: s.commitAdmissionDiagnosticReport}, uid, expected, status, input, replay)
}

func decodeDiagnosticManifest(payload []byte, uid string) (*datastore.AdmissionDiagnosticManifest, error) {
	if len(payload) > datastore.MaxAdmissionReportBytes {
		return nil, datastore.ErrInvalidArgument
	}
	var manifest datastore.AdmissionDiagnosticManifest
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, err
	}
	subject := &datastore.AdmissionReport{UID: uid, IdentityDigest: manifest.IdentityDigest, CreationTimestamp: manifest.SealedAt}
	if err := datastore.ValidateAdmissionDiagnosticManifest(subject, &manifest); err != nil {
		return nil, err
	}
	if !time.Now().Before(manifest.ExpiresAt) {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	return &manifest, nil
}
func (s *scyllaDatastore) loadAdmissionDiagnosticManifest(ctx context.Context, uid string) (*datastore.AdmissionDiagnosticManifest, error) {
	var payload []byte
	err := s.session.Session.Query(`SELECT payload FROM admission_report_diagnostics_by_uid WHERE report_uid=? AND page=-1`, uid).WithContext(ctx).Consistency(gocql.Serial).Scan(&payload)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return decodeDiagnosticManifest(payload, uid)
}
func (s *scyllaDatastore) sealAdmissionDiagnostics(ctx context.Context, snapshot *datastore.AdmissionDiagnosticSnapshot) (*datastore.AdmissionDiagnosticManifest, error) {
	existing, err := s.loadAdmissionDiagnosticManifest(ctx, snapshot.UID)
	if err == nil {
		if existing.Digest != snapshot.Manifest.Digest {
			return nil, datastore.ErrConflict
		}
		return existing, nil
	}
	if !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	ttl := int(math.Ceil(time.Until(snapshot.Manifest.ExpiresAt).Seconds()))
	if ttl <= 0 {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	header, err := json.Marshal(snapshot.Manifest)
	if err != nil {
		return nil, err
	}
	// One table/partition, <=65 rows and <=1 MiB finding bytes. The conditional
	// batch seals all immutable pages with the header, without partial visibility.
	// UPDATE avoids an immortal INSERT row marker when the cells expire.
	batch := s.session.Session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.Cons = gocql.Quorum
	batch.SerialConsistency(gocql.Serial)
	batch.Query(`UPDATE admission_report_diagnostics_by_uid USING TTL ? SET payload=? WHERE report_uid=? AND page=-1 IF payload=null`, ttl, header, snapshot.UID)
	for _, page := range snapshot.Pages {
		payload, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		batch.Query(`UPDATE admission_report_diagnostics_by_uid USING TTL ? SET payload=? WHERE report_uid=? AND page=?`, ttl, payload, snapshot.UID, page.Number)
	}
	applied, iter, err := s.session.Session.MapExecuteBatchCAS(batch, map[string]any{})
	if iter != nil {
		if closeErr := iter.Close(); err == nil {
			err = closeErr
		}
	}
	if err != nil {
		return nil, err
	}
	if applied {
		return datastore.CloneAdmissionDiagnosticManifest(&snapshot.Manifest), nil
	}
	existing, err = s.loadAdmissionDiagnosticManifest(ctx, snapshot.UID)
	if err != nil {
		return nil, err
	}
	if existing.Digest != snapshot.Manifest.Digest {
		return nil, datastore.ErrConflict
	}
	return existing, nil
}

func (s *scyllaDatastore) GetAdmissionDiagnosticPage(ctx context.Context, uid, digest string, number int) (*datastore.AdmissionDiagnosticPage, error) {
	if err := datastore.ValidateAdmissionDiagnosticLookup(uid, digest, number); err != nil {
		return nil, err
	}
	// Read only the header and requested page, never the whole snapshot.
	iter := s.session.Session.Query(`SELECT page,payload FROM admission_report_diagnostics_by_uid WHERE report_uid=? AND page IN (-1,?)`, uid, number).WithContext(ctx).Consistency(gocql.Serial).Iter()
	var header, payload []byte
	var pageNumber int
	var raw []byte
	for iter.Scan(&pageNumber, &raw) {
		if pageNumber == -1 {
			header = bytes.Clone(raw)
		} else if pageNumber == number {
			payload = bytes.Clone(raw)
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if len(header) == 0 || len(payload) == 0 {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	manifest, err := decodeDiagnosticManifest(header, uid)
	if err != nil {
		return nil, err
	}
	if manifest.Digest != digest {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	if len(payload) > datastore.AdmissionDiagnosticPageBytes+4096 {
		return nil, datastore.ErrInvalidArgument
	}
	var page datastore.AdmissionDiagnosticPage
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&page); err != nil {
		return nil, err
	}
	if err := datastore.ValidateAdmissionDiagnosticPage(&page, manifest); err != nil {
		return nil, err
	}
	return &page, nil
}
