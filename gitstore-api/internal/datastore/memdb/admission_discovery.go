// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"crypto/rand"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

type admissionDiscoveryRow struct {
	ID    string
	Entry datastore.AdmissionReportIndexEntry
	Key   []byte
}

func (m *memdbDatastore) AdmissionReportDiscovery() datastore.AdmissionReportDiscoveryStore { return m }
func (m *memdbDatastore) AdmissionReportCursorKey(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	tx := m.db.Txn(true)
	defer tx.Abort()
	raw, err := tx.First("admission_discovery", "id", "cursor-key")
	if err != nil {
		return nil, err
	}
	if raw != nil {
		return append([]byte(nil), raw.(*admissionDiscoveryRow).Key...), nil
	}
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return nil, err
	}
	if err = tx.Insert("admission_discovery", &admissionDiscoveryRow{ID: "cursor-key", Key: key}); err != nil {
		return nil, err
	}
	tx.Commit()
	return key, nil
}
func (m *memdbDatastore) ReadAdmissionReportIndex(ctx context.Context, partition, position string, backward bool, limit int) ([]datastore.AdmissionReportIndexEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit < 1 || limit > datastore.AdmissionDiscoveryShardRows {
		return nil, datastore.ErrInvalidArgument
	}
	tx := m.db.Txn(false)
	defer tx.Abort()
	key := partition + "/" + position
	if !backward && position == "" {
		key = partition + "/\xff"
	}
	iter, err := tx.LowerBound("admission_discovery", "id", key)
	if !backward {
		iter, err = tx.ReverseLowerBound("admission_discovery", "id", key)
	}
	if err != nil {
		return nil, err
	}
	out := make([]datastore.AdmissionReportIndexEntry, 0, datastore.AdmissionDiscoveryShardRows)
	for raw := iter.Next(); raw != nil && len(out) < limit; raw = iter.Next() {
		row := raw.(*admissionDiscoveryRow)
		if !strings.HasPrefix(row.ID, partition+"/") {
			break
		}
		if position != "" && row.Entry.Order == position {
			continue
		}
		out = append(out, row.Entry)
	}
	return out, nil
}
