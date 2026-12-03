// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAdmissionReportTerminalTTLAndExpiredReads(t *testing.T) {
	db := newTestStore(t)
	store := db.(datastore.AdmissionReportCapable).AdmissionReportStore()
	makeReport := func(now time.Time) *datastore.AdmissionReport {
		r, err := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{
			ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
			RepositoryRef: datastore.AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()},
			Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
			Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
		}, "admission", uuid.NewString(), now, 0)
		require.NoError(t, err)
		return r
	}
	ctx := t.Context()
	r := makeReport(time.Now())
	require.NoError(t, store.CreateAdmissionReport(ctx, r))
	session := newRawSession(t)
	var ttl int
	require.NoError(t, session.Query(`SELECT TTL(payload) FROM admission_reports_by_uid WHERE uid=? AND row_kind='summary'`, r.UID).Scan(&ttl))
	require.Zero(t, ttl, "pending evidence must not have a blind TTL")
	status := r.Status
	status.State = "IN_PROGRESS"
	now := time.Now().UTC().Truncate(time.Millisecond)
	status.StartedAt = &now
	running, err := store.UpdateAdmissionReportStatus(ctx, r.UID, "1", status)
	require.NoError(t, err)
	status = running.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	_, err = store.UpdateAdmissionReportStatus(ctx, r.UID, "2", status)
	require.NoError(t, err)
	require.NoError(t, session.Query(`SELECT TTL(payload) FROM admission_reports_by_uid WHERE uid=? AND row_kind='summary'`, r.UID).Scan(&ttl))
	require.InDelta(t, datastore.AdmissionReportRetention.Seconds(), ttl, 10)
	// Accelerate terminal cell expiry without changing production retention.
	// The initial create must not leave a permanent INSERT row-liveness marker.
	var terminalPayload []byte
	require.NoError(t, session.Query(`SELECT payload FROM admission_reports_by_uid WHERE uid=? AND row_kind='summary'`, r.UID).Scan(&terminalPayload))
	require.NoError(t, session.Query(`UPDATE admission_reports_by_uid USING TTL 1 SET resource_version=?, payload=? WHERE uid=? AND row_kind='summary'`, "3", terminalPayload, r.UID).Exec())
	require.Eventually(t, func() bool {
		var count int
		err := session.Query(`SELECT count(*) FROM admission_reports_by_uid WHERE uid=? AND row_kind='summary'`, r.UID).Scan(&count)
		return err == nil && count == 0
	}, 5*time.Second, 100*time.Millisecond, "terminal expiry must remove row liveness, not only its payload")

	// Read-time expiry remains authoritative even if physical cleanup is delayed.
	old := makeReport(time.Now().Add(-91 * 24 * time.Hour))
	status = old.Status
	status.State = "IN_PROGRESS"
	started := old.CreationTimestamp.Add(time.Second)
	status.StartedAt = &started
	old, err = datastore.AdvanceAdmissionReport(old, "1", status, started)
	require.NoError(t, err)
	status = old.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	old, err = datastore.AdvanceAdmissionReport(old, "2", status, started.Add(time.Second))
	require.NoError(t, err)
	payload, err := json.Marshal(old)
	require.NoError(t, err)
	require.NoError(t, session.Query(`INSERT INTO admission_reports_by_uid (uid,row_kind,resource_version,payload) VALUES (?,'summary',?,?)`, old.UID, old.ResourceVersion, payload).Exec())
	_, err = store.GetAdmissionReport(ctx, old.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}
