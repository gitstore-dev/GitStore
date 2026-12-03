// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func RunAdmissionDiagnosticContract(t *testing.T, db, peer datastore.Datastore) {
	t.Helper()
	capable, ok := db.(datastore.AdmissionReportDiagnosticsCapable)
	require.True(t, ok)
	writer := capable.AdmissionReportDiagnostics()
	reader := peer.(datastore.AdmissionReportDiagnosticsCapable).AdmissionReportDiagnostics()
	reports := db.(datastore.AdmissionReportCapable).AdmissionReportStore()
	r, err := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{
		ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
		RepositoryRef: datastore.AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()},
		Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
		Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
	}, "admission", uuid.NewString(), time.Now(), 1)
	require.NoError(t, err)
	require.NoError(t, reports.CreateAdmissionReport(t.Context(), r))
	status := r.Status
	status.State = "COMPLETED"
	status.Conclusion = "FAILURE"
	status.Counts.Denied = 1
	status.Counts.Unresolved = 0
	started := r.CreationTimestamp
	status.StartedAt = &started
	var collector datastore.AdmissionDiagnosticCollector
	for range 33 {
		require.NoError(t, collector.Add(admission.Diagnostic{Reason: "POLICY_DENIED", Message: "safe finding", Level: admission.LevelFailure, File: "products/example.md", Field: "spec.title", Region: &admission.DiagnosticRegion{StartLine: 3, StartColumn: 2, EndColumn: 5}}))
	}
	require.NoError(t, collector.Omit(admission.LevelFailure))
	input := collector.Result(false)
	var wg sync.WaitGroup
	for i := range 10 {
		store := writer
		if i%2 == 1 {
			store = reader
		}
		wg.Go(func() {
			_, err := store.CompleteAdmissionReport(t.Context(), r.UID, "1", status, input)
			if err != nil {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		})
	}
	wg.Wait()
	terminal, err := reports.GetAdmissionReport(t.Context(), r.UID)
	require.NoError(t, err)
	require.Equal(t, "2", terminal.ResourceVersion)
	require.Equal(t, "COMPLETED", terminal.Status.State)
	manifest := terminal.Status.Diagnostics
	require.NotNil(t, manifest)
	require.EqualValues(t, 34, manifest.Known)
	require.Equal(t, 33, manifest.Retained)
	require.EqualValues(t, 1, manifest.Omitted)
	replay, err := writer.CompleteAdmissionReport(t.Context(), r.UID, "1", status, input)
	require.NoError(t, err)
	require.Equal(t, terminal, replay)
	for i := range manifest.Pages {
		page, err := reader.GetAdmissionDiagnosticPage(t.Context(), r.UID, manifest.Digest, i)
		require.NoError(t, err)
		require.NoError(t, datastore.ValidateAdmissionDiagnosticPage(page, manifest))
		page.Findings[0].Message = "mutated"
		page.Findings[0].Region.StartLine = 99
		page, err = reader.GetAdmissionDiagnosticPage(t.Context(), r.UID, manifest.Digest, i)
		require.NoError(t, err)
		require.Equal(t, "safe finding", page.Findings[0].Message)
		require.EqualValues(t, 3, page.Findings[0].Region.StartLine)
	}
	changed := collector.Result(false)
	changed.Findings[0].Region.StartLine = 4
	_, err = writer.CompleteAdmissionReport(t.Context(), r.UID, "1", status, changed)
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, err = reader.GetAdmissionDiagnosticPage(t.Context(), r.UID, strings.Repeat("0", 64), 0)
	require.ErrorIs(t, err, datastore.ErrDiagnosticSnapshotExpired)
	_, err = reports.UpdateAdmissionReportStatus(t.Context(), r.UID, "2", terminal.Status)
	require.ErrorIs(t, err, datastore.ErrConflict)
}

func TestAdmissionDiagnosticsMemdb(t *testing.T) {
	db, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	RunAdmissionDiagnosticContract(t, db, db)
}
