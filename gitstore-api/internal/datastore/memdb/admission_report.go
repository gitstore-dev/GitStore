// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"time"
)

func (m *memdbDatastore) AdmissionReportStore() datastore.AdmissionReportStore { return m }

func (m *memdbDatastore) CreateAdmissionReport(ctx context.Context, r *datastore.AdmissionReport) error {
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := datastore.ValidateAdmissionReport(r); err != nil {
		return err
	}
	if r.ResourceVersion != "1" || r.Status.State != "QUEUED" {
		return datastore.ErrInvalidArgument
	}
	tx := m.db.Txn(true)
	defer tx.Abort()
	raw, err := tx.First("admission_reports", "id", r.UID)
	if err != nil {
		return err
	}
	if raw != nil {
		if datastore.SameAdmissionReportCreation(raw.(*datastore.AdmissionReport), r) {
			return nil
		}
		return datastore.ErrAlreadyExists
	}
	if err := tx.Insert("admission_reports", datastore.CloneAdmissionReport(r)); err != nil {
		return err
	}
	for _, entry := range datastore.AdmissionReportIndexEntries(r) {
		if err := tx.Insert("admission_discovery", &admissionDiscoveryRow{ID: entry.Partition + "/" + entry.Order, Entry: entry}); err != nil {
			return err
		}
	}
	tx.Commit()
	m.recordCommittedTarget(r, r.UID, datastore.ResourceWatchEvent{Type: datastore.ResourceWatchAdded, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name})
	return nil
}

func (m *memdbDatastore) GetAdmissionReport(ctx context.Context, uid string) (*datastore.AdmissionReport, error) {
	if err := datastore.ValidateAdmissionReportUID(uid); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx := m.db.Txn(false)
	defer tx.Abort()
	raw, err := tx.First("admission_reports", "id", uid)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, datastore.ErrNotFound
	}
	r := raw.(*datastore.AdmissionReport)
	if datastore.AdmissionReportExpired(r, time.Now()) {
		return nil, datastore.ErrNotFound
	}
	return datastore.CloneAdmissionReport(r), nil
}

func (m *memdbDatastore) UpdateAdmissionReportStatus(ctx context.Context, uid, expected string, status datastore.AdmissionReportResolved) (*datastore.AdmissionReport, error) {
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	if err := datastore.ValidateAdmissionReportUID(uid); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx := m.db.Txn(true)
	defer tx.Abort()
	raw, err := tx.First("admission_reports", "id", uid)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, datastore.ErrNotFound
	}
	old := raw.(*datastore.AdmissionReport)
	if datastore.AdmissionReportExpired(old, time.Now()) {
		return nil, datastore.ErrNotFound
	}
	next, err := datastore.AdvanceAdmissionReport(old, expected, status, time.Now())
	if err != nil {
		return nil, err
	}
	if err := tx.Insert("admission_reports", next); err != nil {
		return nil, err
	}
	tx.Commit()
	m.recordCommittedTarget(next, next.UID, datastore.ResourceWatchEvent{Type: datastore.ResourceWatchModified, Kind: next.Kind, Namespace: next.Namespace, Name: next.Name})
	return datastore.CloneAdmissionReport(next), nil
}
