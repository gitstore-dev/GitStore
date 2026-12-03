// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"encoding/json"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

func TestAdmissionReportExpiryIsBoundedAndJournaled(t *testing.T) {
	db, err := New()
	require.NoError(t, err)
	defer db.Close()
	m := db.(*memdbDatastore)
	for i := 0; i < 110; i++ {
		r, e := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1, RepositoryRef: datastore.AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()}, Phase: "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"}, Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)}}, "admission", uuid.NewString(), time.Now().Add(-91*24*time.Hour), 0)
		require.NoError(t, e)
		require.NoError(t, m.CreateAdmissionReport(t.Context(), r))
		s := r.Status
		s.State = "IN_PROGRESS"
		at := r.CreationTimestamp.Add(time.Second)
		s.StartedAt = &at
		r, e = datastore.AdvanceAdmissionReport(r, "1", s, at)
		require.NoError(t, e)
		s = r.Status
		s.State = "COMPLETED"
		s.Conclusion = "SUCCESS"
		r, e = datastore.AdvanceAdmissionReport(r, "2", s, at.Add(time.Second))
		require.NoError(t, e)
		tx := m.db.Txn(true)
		require.NoError(t, tx.Insert("admission_reports", r))
		tx.Commit()
	}
	bounds, err := m.Bounds(t.Context())
	require.NoError(t, err)
	done, err := m.MaintainAdmissionReportDiscovery(t.Context())
	require.NoError(t, err)
	require.False(t, done)
	events, err := m.ReadAfter(t.Context(), datastore.ResourceWatchCursor{Epoch: bounds.Epoch, Sequence: bounds.HighWater}, 256)
	require.NoError(t, err)
	require.Len(t, events, 100)
	for _, event := range events {
		require.Equal(t, datastore.ResourceWatchDeleted, event.Type)
		var r datastore.AdmissionReport
		require.NoError(t, json.Unmarshal(event.Payload, &r))
		_, err = m.GetAdmissionReport(t.Context(), r.UID)
		require.ErrorIs(t, err, datastore.ErrNotFound)
	}
	done, err = m.MaintainAdmissionReportDiscovery(t.Context())
	require.NoError(t, err)
	require.True(t, done)
}
