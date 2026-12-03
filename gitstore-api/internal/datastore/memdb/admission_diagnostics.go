// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func (m *memdbDatastore) AdmissionReportDiagnostics() datastore.AdmissionReportDiagnosticStore {
	return m
}
func (m *memdbDatastore) CompleteAdmissionReport(ctx context.Context, uid, expected string, status datastore.AdmissionReportResolved, input datastore.AdmissionDiagnosticBatch) (*datastore.AdmissionReport, error) {
	return m.completeAdmissionReport(ctx, uid, expected, status, input, true)
}
func (m *memdbDatastore) completeAdmissionReport(ctx context.Context, uid, expected string, status datastore.AdmissionReportResolved, input datastore.AdmissionDiagnosticBatch, replay bool) (*datastore.AdmissionReport, error) {
	return datastore.CompleteAdmissionReportDiagnostics(ctx, datastore.AdmissionDiagnosticPersistence{Get: m.GetAdmissionReport, Seal: m.sealAdmissionDiagnostics, Commit: m.commitAdmissionDiagnosticReport}, uid, expected, status, input, replay)
}
func (m *memdbDatastore) sealAdmissionDiagnostics(ctx context.Context, snapshot *datastore.AdmissionDiagnosticSnapshot) (*datastore.AdmissionDiagnosticManifest, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx := m.db.Txn(true)
	defer tx.Abort()
	raw, err := tx.First("admission_diagnostics", "id", snapshot.UID)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		old := raw.(*datastore.AdmissionDiagnosticSnapshot)
		if time.Now().Before(old.Manifest.ExpiresAt) {
			if old.Manifest.Digest != snapshot.Manifest.Digest {
				return nil, datastore.ErrConflict
			}
			return datastore.CloneAdmissionDiagnosticManifest(&old.Manifest), nil
		}
		if err := tx.Delete("admission_diagnostics", old); err != nil {
			return nil, err
		}
	}
	if err := tx.Insert("admission_diagnostics", datastore.CloneAdmissionDiagnosticSnapshot(snapshot)); err != nil {
		return nil, err
	}
	tx.Commit()
	return datastore.CloneAdmissionDiagnosticManifest(&snapshot.Manifest), nil
}
func (m *memdbDatastore) commitAdmissionDiagnosticReport(ctx context.Context, next *datastore.AdmissionReport, expected string) error {
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := m.db.Txn(true)
	defer tx.Abort()
	raw, err := tx.First("admission_reports", "id", next.UID)
	if err != nil {
		return err
	}
	if raw == nil {
		return datastore.ErrNotFound
	}
	old := raw.(*datastore.AdmissionReport)
	if datastore.AdmissionReportExpired(old, time.Now()) {
		return datastore.ErrNotFound
	}
	if old.ResourceVersion != expected {
		return datastore.ErrConflict
	}
	if err := tx.Insert("admission_reports", datastore.CloneAdmissionReport(next)); err != nil {
		return err
	}
	tx.Commit()
	m.recordCommittedTarget(next, next.UID, datastore.ResourceWatchEvent{Type: datastore.ResourceWatchModified, Kind: next.Kind, Namespace: next.Namespace, Name: next.Name})
	return nil
}
func (m *memdbDatastore) GetAdmissionDiagnosticPage(ctx context.Context, uid, digest string, number int) (*datastore.AdmissionDiagnosticPage, error) {
	if err := datastore.ValidateAdmissionDiagnosticLookup(uid, digest, number); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx := m.db.Txn(false)
	defer tx.Abort()
	raw, err := tx.First("admission_diagnostics", "id", uid)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	snapshot := raw.(*datastore.AdmissionDiagnosticSnapshot)
	if snapshot.Manifest.Digest != digest || !time.Now().Before(snapshot.Manifest.ExpiresAt) || number >= len(snapshot.Pages) {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	page := &snapshot.Pages[number]
	if err := datastore.ValidateAdmissionDiagnosticPage(page, &snapshot.Manifest); err != nil {
		return nil, err
	}
	return datastore.CloneAdmissionDiagnosticPage(page), nil
}
