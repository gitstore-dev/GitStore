// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func admissionDiscoveryFixture(t *testing.T, when time.Time) *datastore.AdmissionReport {
	t.Helper()
	r, err := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1, RepositoryRef: datastore.AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()}, Phase: "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"}, Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)}}, "admission", uuid.NewString(), when, 0)
	require.NoError(t, err)
	return r
}

func TestAdmissionDiscoveryAutomaticRepairAndSharedKeys(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace = "admission_discovery_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	a, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	defer a.Close()
	b, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	defer b.Close()
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)
	idx := a.(datastore.AdmissionReportDiscoveryCapable).AdmissionReportDiscovery()
	key, err := idx.AdmissionReportCursorKey(t.Context())
	require.NoError(t, err)
	other, err := b.(datastore.AdmissionReportDiscoveryCapable).AdmissionReportDiscovery().AdmissionReportCursorKey(t.Context())
	require.NoError(t, err)
	require.Equal(t, key, other)
	store := a.(datastore.AdmissionReportCapable).AdmissionReportStore()
	r := admissionDiscoveryFixture(t, time.Now())
	require.NoError(t, store.CreateAdmissionReport(t.Context(), r))
	entry := datastore.AdmissionReportIndexEntries(r)[0]
	_, err = idx.ReadAdmissionReportIndex(t.Context(), entry.Partition, "", false, 64)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	// More than one source sweep page, including pre-feature rows with no index.
	for i := 0; i < 110; i++ {
		old := admissionDiscoveryFixture(t, time.Now())
		payload, e := json.Marshal(old)
		require.NoError(t, e)
		require.NoError(t, raw.Query(`INSERT INTO admission_reports_by_uid(uid,row_kind,resource_version,payload) VALUES(?,'summary',?,?)`, old.UID, old.ResourceVersion, payload).Exec())
	}
	sweep := func() {
		for turn := 0; turn < 40; turn++ {
			replica := a
			if turn%2 != 0 {
				replica = b
			}
			done, e := replica.(datastore.AdmissionReportMaintenanceCapable).MaintainAdmissionReportDiscovery(t.Context())
			require.NoError(t, e)
			if done {
				return
			}
		}
		t.Fatal("bounded sweep did not finish")
	}
	sweep()
	rows, err := idx.ReadAdmissionReportIndex(t.Context(), entry.Partition, "", false, 64)
	require.NoError(t, err)
	require.Contains(t, rows, entry)
	// Lost and missed hints plus wrong/dangling entries converge without a manual repair.
	require.NoError(t, raw.Query(`DELETE FROM admission_reports_by_discovery WHERE partition=? AND position=?`, entry.Partition, entry.Order).Exec())
	require.NoError(t, raw.Query(`INSERT INTO admission_reports_by_discovery(partition,position,uid) VALUES(?,?,?)`, entry.Partition, "wrong", r.UID).Exec())
	require.NoError(t, raw.Query(`INSERT INTO admission_reports_by_discovery(partition,position,uid) VALUES(?,?,?)`, entry.Partition, "dangling", uuid.NewString()).Exec())
	sweep()
	rows, err = idx.ReadAdmissionReportIndex(t.Context(), entry.Partition, "", false, 64)
	require.NoError(t, err)
	require.Equal(t, []datastore.AdmissionReportIndexEntry{entry}, rows)
}

func TestAdmissionReportCDCAndExpiryIntent(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace = "admission_cdc_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	db, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	defer db.Close()
	journal := db.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	lease, ok, err := journal.AcquireLease(t.Context(), "admission-cdc-test", time.Now(), 2*time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	defer journal.ReleaseLease(context.Background(), lease)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- db.(catalogCDCTestRunner).RunCatalogCDC(ctx, "AdmissionReport", watchjournal.NewMaterializer(journal, watchjournal.MaterializerConfig{EventTTL: 7 * 24 * time.Hour}), lease, 14*24*time.Hour, 500*time.Millisecond, func() { close(ready) })
	}()
	select {
	case <-ready:
	case e := <-done:
		require.NoError(t, e)
		t.Fatal("CDC stopped")
	case <-time.After(20 * time.Second):
		t.Fatal("CDC not ready")
	}
	store := db.(datastore.AdmissionReportCapable).AdmissionReportStore()
	r := admissionDiscoveryFixture(t, time.Now())
	require.NoError(t, store.CreateAdmissionReport(t.Context(), r))
	cursor := datastore.ResourceWatchCursor{}
	next := func(kind datastore.ResourceWatchEventType, name string) datastore.ResourceWatchEvent {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			events, e := journal.ReadAfter(t.Context(), cursor, 256)
			require.NoError(t, e)
			for _, event := range events {
				cursor.Epoch, cursor.Sequence = event.Epoch, event.Sequence
				if event.Kind == "AdmissionReport" && event.Type == kind && event.Name == name {
					return event
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("report event missing")
		return datastore.ResourceWatchEvent{}
	}
	added := next(datastore.ResourceWatchAdded, r.Name)
	require.NotContains(t, string(added.Payload), "findings")
	status := r.Status
	status.State = "IN_PROGRESS"
	started := time.Now().UTC().Truncate(time.Millisecond)
	status.StartedAt = &started
	running, err := store.UpdateAdmissionReportStatus(t.Context(), r.UID, "1", status)
	require.NoError(t, err)
	next(datastore.ResourceWatchModified, r.Name)
	status = running.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	terminal, err := store.UpdateAdmissionReportStatus(t.Context(), r.UID, "2", status)
	require.NoError(t, err)
	next(datastore.ResourceWatchModified, r.Name)
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)
	var intent []byte
	require.NoError(t, raw.Query(`SELECT payload FROM admission_reports_by_uid WHERE uid=? AND row_kind='expiry'`, r.UID).Scan(&intent))
	var retained datastore.AdmissionReport
	require.NoError(t, json.Unmarshal(intent, &retained))
	require.Equal(t, terminal.ResourceVersion, retained.ResourceVersion)
	// A valid historical terminal intent outlives its summary's physical TTL.
	old := admissionDiscoveryFixture(t, time.Now().Add(-91*24*time.Hour))
	s := old.Status
	s.State = "IN_PROGRESS"
	at := old.CreationTimestamp.Add(time.Second)
	s.StartedAt = &at
	old, err = datastore.AdvanceAdmissionReport(old, "1", s, at)
	require.NoError(t, err)
	s = old.Status
	s.State = "COMPLETED"
	s.Conclusion = "SUCCESS"
	old, err = datastore.AdvanceAdmissionReport(old, "2", s, at.Add(time.Second))
	require.NoError(t, err)
	payload, err := json.Marshal(old)
	require.NoError(t, err)
	require.NoError(t, raw.Query(`INSERT INTO admission_reports_by_uid(uid,row_kind,resource_version,payload) VALUES(?,'expiry',?,?)`, old.UID, old.ResourceVersion, payload).Exec())
	for turn := 0; turn < 10; turn++ {
		complete, e := db.(datastore.AdmissionReportMaintenanceCapable).MaintainAdmissionReportDiscovery(t.Context())
		require.NoError(t, e)
		if complete {
			break
		}
	}
	deleted := next(datastore.ResourceWatchDeleted, old.Name)
	require.NotEmpty(t, deleted.Payload, "private preimage permits current repository authorization")
	cancel()
	select {
	case e := <-done:
		require.True(t, e == nil || e == context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("CDC did not stop")
	}
}
