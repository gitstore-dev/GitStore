// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"time"
)

func (m *memdbDatastore) MaintainAdmissionReportDiscovery(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	m.targetWatchMutationMu.Lock()
	defer m.targetWatchMutationMu.Unlock()
	tx := m.db.Txn(true)
	defer tx.Abort()
	raw, err := tx.First("admission_discovery", "id", "expiry-position")
	if err != nil {
		return false, err
	}
	position := ""
	if raw != nil {
		position = string(raw.(*admissionDiscoveryRow).Key)
	}
	iter, err := tx.LowerBound("admission_reports", "id", position)
	if err != nil {
		return false, err
	}
	var expired []*datastore.AdmissionReport
	count := 0
	done := false
	for count < 100 {
		raw := iter.Next()
		if raw == nil {
			done = true
			position = ""
			break
		}
		r := raw.(*datastore.AdmissionReport)
		if r.UID == position {
			continue
		}
		position = r.UID
		count++
		if !datastore.AdmissionReportExpired(r, time.Now()) {
			continue
		}
		if err = tx.Delete("admission_reports", r); err != nil {
			return false, err
		}
		if _, err = tx.DeleteAll("admission_diagnostics", "id", r.UID); err != nil {
			return false, err
		}
		for _, entry := range datastore.AdmissionReportIndexEntries(r) {
			if _, err = tx.DeleteAll("admission_discovery", "id", entry.Partition+"/"+entry.Order); err != nil {
				return false, err
			}
		}
		expired = append(expired, datastore.CloneAdmissionReport(r))
	}
	if err = tx.Insert("admission_discovery", &admissionDiscoveryRow{ID: "expiry-position", Key: []byte(position)}); err != nil {
		return false, err
	}
	tx.Commit()
	for _, r := range expired {
		m.recordCommittedTarget(r, r.UID, datastore.ResourceWatchEvent{Type: datastore.ResourceWatchDeleted, Kind: r.Kind, Namespace: r.Namespace, Name: r.Name})
	}
	return done, nil
}
