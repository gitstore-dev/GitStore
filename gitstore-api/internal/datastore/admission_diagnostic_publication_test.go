// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"errors"
	"testing"
	"time"

	diagnostic "github.com/gitstore-dev/gitstore/api/internal/admission/diagnostic"
	"github.com/stretchr/testify/require"
)

func TestAdmissionDiagnosticPublicationFailureCuts(t *testing.T) {
	for _, cut := range []string{"seal", "before-summary", "lost-response"} {
		t.Run(cut, func(t *testing.T) {
			current := reportFixture(t)
			status := current.Status
			status.State = "COMPLETED"
			status.Conclusion = "SUCCESS"
			status.Counts.Accepted = 2
			status.Counts.Unresolved = 0
			started := current.CreationTimestamp
			status.StartedAt = &started
			var collector AdmissionDiagnosticCollector
			require.NoError(t, collector.Add(diagnostic.Diagnostic{Reason: "NOTICE", Message: "safe", Level: diagnostic.LevelNotice}))
			var sealed *AdmissionDiagnosticSnapshot
			injected := errors.New("injected transport failure")
			fail := true
			persistence := AdmissionDiagnosticPersistence{
				Get: func(context.Context, string) (*AdmissionReport, error) { return CloneAdmissionReport(current), nil },
				Seal: func(_ context.Context, snapshot *AdmissionDiagnosticSnapshot) (*AdmissionDiagnosticManifest, error) {
					if fail && cut == "seal" {
						return nil, injected
					}
					if sealed == nil {
						sealed = CloneAdmissionDiagnosticSnapshot(snapshot)
					}
					require.Equal(t, sealed.Manifest.Digest, snapshot.Manifest.Digest)
					return CloneAdmissionDiagnosticManifest(&sealed.Manifest), nil
				},
				Commit: func(_ context.Context, next *AdmissionReport, expected string) error {
					require.NotNil(t, sealed, "all pages must be sealed before summary publication")
					if fail && cut == "before-summary" {
						return injected
					}
					require.Equal(t, current.ResourceVersion, expected)
					current = CloneAdmissionReport(next)
					if fail && cut == "lost-response" {
						return injected
					}
					return nil
				},
			}
			_, err := CompleteAdmissionReportDiagnostics(t.Context(), persistence, current.UID, "1", status, collector.Result(false), true)
			require.ErrorIs(t, err, injected)
			if cut != "lost-response" {
				require.Equal(t, "QUEUED", current.Status.State)
				require.Nil(t, current.Status.Diagnostics)
			}
			fail = false
			completed, err := CompleteAdmissionReportDiagnostics(t.Context(), persistence, current.UID, "1", status, collector.Result(false), true)
			require.NoError(t, err)
			require.Equal(t, "COMPLETED", completed.Status.State)
			require.Equal(t, "2", completed.ResourceVersion)
			require.LessOrEqual(t, time.Since(sealed.Manifest.SealedAt), AdmissionDiagnosticSealWindow)
		})
	}
}
