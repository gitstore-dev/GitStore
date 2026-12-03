// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"strings"
	"testing"
	"time"

	admission "github.com/gitstore-dev/gitstore/api/internal/admission/diagnostic"
	"github.com/stretchr/testify/require"
)

func TestAdmissionDiagnosticCollectorBoundsAndAccounting(t *testing.T) {
	var c AdmissionDiagnosticCollector
	for range 1001 {
		require.NoError(t, c.Add(admission.Diagnostic{Reason: "NOTICE", Message: "safe", Level: admission.LevelNotice}))
	}
	require.NoError(t, c.Omit(admission.LevelFailure))
	result := c.Result(false)
	require.Len(t, result.Findings, 1000)
	require.EqualValues(t, 1002, result.Known)
	require.EqualValues(t, 2, result.Omitted)
	require.EqualValues(t, 1, result.Failures)
	result.Findings[0].Message = "changed"
	require.Equal(t, "safe", c.Result(false).Findings[0].Message)
	require.ErrorIs(t, c.Add(admission.Diagnostic{Reason: "X", Message: strings.Repeat("x", 4097), Level: admission.LevelWarning}), ErrInvalidArgument)
	require.EqualValues(t, 1002, c.Result(false).Known)
	var large AdmissionDiagnosticCollector
	for range 1000 {
		require.NoError(t, large.Add(admission.Diagnostic{Reason: "NOTICE", Message: strings.Repeat("x", 4000), Level: admission.LevelNotice}))
	}
	require.Less(t, len(large.Result(false).Findings), 1000)
	require.Positive(t, large.Result(false).Omitted)
}

func TestAdmissionDiagnosticRejectsNonRepositoryPaths(t *testing.T) {
	for _, file := range []string{"/etc/passwd", "../secrets", "products/../../secret", `C:\private\secret`, "C:/private/secret", "products/./item.md", "products//item.md", "products/item\x00.md"} {
		t.Run(file, func(t *testing.T) {
			var c AdmissionDiagnosticCollector
			require.ErrorIs(t, c.Add(admission.Diagnostic{Reason: "NOTICE", Message: "safe", Level: admission.LevelNotice, File: file}), ErrInvalidArgument)
			require.Zero(t, c.Result(false).Known)
		})
	}
}

func TestAdmissionDiagnosticRegionIsolationAndNormalization(t *testing.T) {
	input := admission.Diagnostic{Reason: "NOTICE", Message: "safe", Level: admission.LevelNotice, File: "products/a.md", Region: &admission.Region{StartLine: 3, StartColumn: 2}}
	var collector AdmissionDiagnosticCollector
	require.NoError(t, collector.Add(input))
	input.Region.StartLine = 99
	result := collector.Result(false)
	require.EqualValues(t, 3, result.Findings[0].Region.StartLine)
	result.Findings[0].Region.StartLine = 100
	require.EqualValues(t, 3, collector.Result(false).Findings[0].Region.StartLine)
	page := &AdmissionDiagnosticPage{Findings: collector.Result(false).Findings}
	clone := CloneAdmissionDiagnosticPage(page)
	clone.Findings[0].Region.StartLine = 101
	require.EqualValues(t, 3, page.Findings[0].Region.StartLine)
	input.Region.StartLine = 0
	require.ErrorIs(t, ValidateAdmissionDiagnostic(input), ErrInvalidArgument, "stored pages must contain valid regions")
	require.NoError(t, collector.Add(input), "invalid producer locations are omitted without losing the finding")
	require.Nil(t, collector.Result(false).Findings[1].Region)
}

func TestAdmissionDiagnosticSnapshotSealsBeforeCompletion(t *testing.T) {
	r := reportFixture(t)
	now := r.CreationTimestamp.Add(time.Second)
	status := r.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	status.StartedAt = &now
	status.Counts.Accepted = 2
	status.Counts.Unresolved = 0
	var c AdmissionDiagnosticCollector
	for range 33 {
		require.NoError(t, c.Add(admission.Diagnostic{Reason: "NOTICE", Message: "safe", Level: admission.LevelNotice}))
	}
	input := c.Result(false)
	input.Findings[0].Region = &admission.Region{StartLine: -1}
	snapshot, err := PrepareAdmissionDiagnostics(r, status, input, now)
	require.NoError(t, err)
	require.Nil(t, snapshot.Pages[0].Findings[0].Region)
	require.Len(t, snapshot.Pages, 3)
	terminal, err := AttachAdmissionDiagnostics(r, "1", status, snapshot.Manifest, now.Add(time.Second))
	require.NoError(t, err)
	require.NotNil(t, terminal.Status.Diagnostics)
	require.NoError(t, ValidateAdmissionReport(terminal))
	retry, err := PrepareAdmissionDiagnostics(r, status, c.Result(false), now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, snapshot.Manifest.Digest, retry.Manifest.Digest)
	_, err = AttachAdmissionDiagnostics(r, "1", status, snapshot.Manifest, now.Add(AdmissionDiagnosticSealWindow+time.Second))
	require.ErrorIs(t, err, ErrDiagnosticSnapshotExpired)
	bad := snapshot.Manifest
	bad.Pages[0].Hash = strings.Repeat("0", 64)
	_, err = AttachAdmissionDiagnostics(r, "1", status, bad, now)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.NoError(t, c.Omit(admission.LevelFailure))
	_, err = PrepareAdmissionDiagnostics(r, status, c.Result(false), now)
	require.ErrorIs(t, err, ErrInvalidArgument, "omitted failures cannot become success")
	_, err = PrepareAdmissionDiagnostics(r, status, c.Result(true), now)
	require.ErrorIs(t, err, ErrInvalidArgument)
}
