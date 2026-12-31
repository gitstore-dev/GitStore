// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestAdmissionDiagnosticBoundsIntegrityAndTTL(t *testing.T) {
	// Admission diagnostics do not use catalog projection or repair coverage.
	db := openTestStore(t, testScyllaConfigWithoutAutoMigrate(t), 0)
	reports := db.(datastore.AdmissionReportCapable).AdmissionReportStore()
	diagnostics := db.(datastore.AdmissionReportDiagnosticsCapable).AdmissionReportDiagnostics()
	session := newRawSession(t)
	for _, messageBytes := range []int{4, 4000} {
		t.Run(strconv.Itoa(messageBytes), func(t *testing.T) {
			r, err := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{
				ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
				RepositoryRef: datastore.AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()},
				Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
				Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
			}, "admission", uuid.NewString(), time.Now(), 0)
			require.NoError(t, err)
			require.NoError(t, reports.CreateAdmissionReport(t.Context(), r))
			var collector datastore.AdmissionDiagnosticCollector
			for range 1001 {
				require.NoError(t, collector.Add(admission.Diagnostic{Reason: "NOTICE", Message: strings.Repeat("x", messageBytes), Level: admission.LevelNotice}))
			}
			status := r.Status
			status.State, status.Conclusion = "COMPLETED", "SUCCESS"
			status.StartedAt = &r.CreationTimestamp
			terminal, err := diagnostics.CompleteAdmissionReport(t.Context(), r.UID, "1", status, collector.Result(false))
			require.NoError(t, err)
			m := terminal.Status.Diagnostics
			require.Positive(t, m.Omitted)
			if messageBytes == 4 {
				require.Equal(t, datastore.MaxAdmissionDiagnostics, m.Retained)
				require.Len(t, m.Pages, 63)
			} else {
				total := 0
				for _, page := range m.Pages {
					total += page.Bytes
				}
				require.Greater(t, total, datastore.MaxAdmissionDiagnosticsBytes-8192)
			}
			for number := range m.Pages {
				page, err := diagnostics.GetAdmissionDiagnosticPage(t.Context(), r.UID, m.Digest, number)
				require.NoError(t, err)
				require.NoError(t, datastore.ValidateAdmissionDiagnosticPage(page, m))
				var ttl int
				require.NoError(t, session.Query(`SELECT TTL(payload) FROM admission_report_diagnostics_by_uid WHERE report_uid=? AND page=?`, r.UID, number).Scan(&ttl))
				require.GreaterOrEqual(t, float64(ttl), time.Until(*terminal.Status.ExpiresAt).Seconds()-2)
			}
			// A corrupted retained page must fail closed, never become a clean result.
			require.NoError(t, session.Query(`UPDATE admission_report_diagnostics_by_uid USING TTL 60 SET payload=? WHERE report_uid=? AND page=0`, []byte(`{}`), r.UID).Exec())
			_, err = diagnostics.GetAdmissionDiagnosticPage(t.Context(), r.UID, m.Digest, 0)
			require.Error(t, err)
			// Accelerate every row's TTL; no INSERT row marker may retain the partition.
			for number := -1; number < len(m.Pages); number++ {
				var payload []byte
				require.NoError(t, session.Query(`SELECT payload FROM admission_report_diagnostics_by_uid WHERE report_uid=? AND page=?`, r.UID, number).Scan(&payload))
				require.NoError(t, session.Query(`UPDATE admission_report_diagnostics_by_uid USING TTL 1 SET payload=? WHERE report_uid=? AND page=?`, payload, r.UID, number).Exec())
			}
			require.Eventually(t, func() bool {
				var count int
				err := session.Query(`SELECT count(*) FROM admission_report_diagnostics_by_uid WHERE report_uid=?`, r.UID).Scan(&count)
				return err == nil && count == 0
			}, 5*time.Second, 100*time.Millisecond)
			_, err = diagnostics.GetAdmissionDiagnosticPage(t.Context(), r.UID, m.Digest, 0)
			require.ErrorIs(t, err, datastore.ErrDiagnosticSnapshotExpired)
		})
	}
}
