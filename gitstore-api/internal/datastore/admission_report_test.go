// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func reportFixture(t *testing.T) *AdmissionReport {
	t.Helper()
	r, err := NewAdmissionReport(AdmissionReportSpec{
		ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
		RepositoryRef: AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()},
		Phase:         "POST_RECEIVE", Producer: AdmissionReportProducer{Name: "catalog", Version: "1"},
		Target: AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
	}, "admission", uuid.NewString(), time.Now().UTC().Truncate(time.Millisecond), 2)
	require.NoError(t, err)
	return r
}

func TestAdmissionReportIdentityAndBounds(t *testing.T) {
	r := reportFixture(t)
	require.NoError(t, ValidateAdmissionReport(r))
	same, err := NewAdmissionReport(r.Spec, r.OwnerName, r.OwnerUID, r.CreationTimestamp, 2)
	require.NoError(t, err)
	require.Equal(t, r.UID, same.UID)
	changed := *r
	changed.Spec.Attempt = 2
	require.ErrorIs(t, ValidateAdmissionReport(&changed), ErrInvalidArgument)
	changed = *r
	changed.Status.Summary = strings.Repeat("x", MaxAdmissionReportSummaryBytes+1)
	require.ErrorIs(t, ValidateAdmissionReport(&changed), ErrInvalidArgument)
	changed = *r
	changed.Spec.Target.InputDigest = "invalid"
	require.ErrorIs(t, ValidateAdmissionReport(&changed), ErrInvalidArgument)
	for _, uid := range []string{"", "not-a-uuid", strings.Repeat("a", 4096), uuid.Nil.String()} {
		require.ErrorIs(t, ValidateAdmissionReportUID(uid), ErrInvalidArgument)
	}
	require.NoError(t, ValidateAdmissionReportUID(r.UID))
}

func TestAdmissionReportTransitions(t *testing.T) {
	r := reportFixture(t)
	now := r.CreationTimestamp.Add(time.Second)
	status := r.Status
	status.State = "IN_PROGRESS"
	status.StartedAt = &now
	next, err := AdvanceAdmissionReport(r, "1", status, now)
	require.NoError(t, err)
	require.Equal(t, "2", next.ResourceVersion)
	_, err = AdvanceAdmissionReport(next, "1", status, now)
	require.ErrorIs(t, err, ErrConflict)
	status.State, status.Conclusion = "COMPLETED", "SUCCESS"
	status.Counts.Accepted, status.Counts.Unresolved = 2, 0
	terminal, err := AdvanceAdmissionReport(next, "2", status, now.Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, terminal.Status.CompletedAt.Add(AdmissionReportRetention), *terminal.Status.ExpiresAt)
	_, err = AdvanceAdmissionReport(terminal, "3", status, now.Add(2*time.Second))
	require.ErrorIs(t, err, ErrConflict)
	status.Counts.Denied = 1
	_, err = AdvanceAdmissionReport(next, "2", status, now.Add(time.Second))
	require.ErrorIs(t, err, ErrInvalidArgument)
	status = r.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	_, err = AdvanceAdmissionReport(r, "1", status, now)
	require.ErrorIs(t, err, ErrInvalidArgument, "unresolved work cannot be success")
}
