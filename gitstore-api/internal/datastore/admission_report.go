// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	AdmissionReportAPIVersion      = "admission.gitstore.dev/v1beta1"
	MaxAdmissionReportSummaryBytes = 4096
	MaxAdmissionReportBytes        = 32 << 10
	AdmissionReportRetention       = 90 * 24 * time.Hour
)

// AdmissionReportCapable is optional so existing deployments/test doubles fail
// closed rather than pretending report persistence is available.
type AdmissionReportCapable interface{ AdmissionReportStore() AdmissionReportStore }

// AdmissionReportStore stores facts supplied by trusted admission producers.
// It is not accepted-work authority, an effect receipt or an execution queue.
type AdmissionReportStore interface {
	CreateAdmissionReport(context.Context, *AdmissionReport) error
	GetAdmissionReport(context.Context, string) (*AdmissionReport, error)
	UpdateAdmissionReportStatus(context.Context, string, string, AdmissionReportResolved) (*AdmissionReport, error)
}

// Immutable metadata is deliberately separate from mutable producer observations.
// OwnerName/OwnerUID identify the provisioned service, never the initiating user.
type AdmissionReport struct {
	APIVersion        string                  `json:"apiVersion"`
	Kind              string                  `json:"kind"`
	UID               string                  `json:"uid"`
	Name              string                  `json:"name"`
	Namespace         string                  `json:"namespace"`
	Generation        int64                   `json:"generation"`
	ResourceVersion   string                  `json:"resourceVersion"`
	CreationTimestamp time.Time               `json:"creationTimestamp"`
	OwnerName         string                  `json:"ownerName"`
	OwnerUID          string                  `json:"ownerUid"`
	IdentityDigest    string                  `json:"identityDigest"`
	Spec              AdmissionReportSpec     `json:"spec"`
	Status            AdmissionReportResolved `json:"status"`
}

type AdmissionReportSpec struct {
	RepositoryRef      AdmissionReportRepository `json:"repositoryRef"`
	ExecutionID        string                    `json:"executionId"`
	BatchID            string                    `json:"batchId"`
	Attempt            int                       `json:"attempt"`
	PreviousAttemptUID string                    `json:"previousAttemptUid,omitempty"`
	Phase              string                    `json:"phase"`
	Producer           AdmissionReportProducer   `json:"producer"`
	Target             AdmissionReportTarget     `json:"target"`
}
type AdmissionReportRepository struct {
	Namespace    string `json:"namespace"`
	NamespaceUID string `json:"namespaceUid"`
	Name         string `json:"name"`
	UID          string `json:"uid"`
}
type AdmissionReportProducer struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}
type AdmissionReportTarget struct {
	Origin         string `json:"origin"`
	Ref            string `json:"ref"`
	Commit         string `json:"commit,omitempty"`
	PreviousCommit string `json:"previousCommit,omitempty"`
	SourceCursor   string `json:"sourceCursor,omitempty"`
	InputDigest    string `json:"inputDigest"`
	ScopeDigest    string `json:"scopeDigest"`
}
type AdmissionReportCounts struct {
	Planned    int64 `json:"planned"`
	Accepted   int64 `json:"accepted"`
	NoOp       int64 `json:"noOp"`
	Denied     int64 `json:"denied"`
	Failed     int64 `json:"failed"`
	Skipped    int64 `json:"skipped"`
	Unresolved int64 `json:"unresolved"`
}
type AdmissionReportResolved struct {
	Diagnostics *AdmissionDiagnosticManifest `json:"diagnostics,omitempty"`
	State       string                       `json:"state"`
	Conclusion  string                       `json:"conclusion,omitempty"`
	AcceptedAt  time.Time                    `json:"acceptedAt"`
	StartedAt   *time.Time                   `json:"startedAt,omitempty"`
	CompletedAt *time.Time                   `json:"completedAt,omitempty"`
	ObservedAt  time.Time                    `json:"observedAt"`
	ExpiresAt   *time.Time                   `json:"expiresAt,omitempty"`
	Summary     string                       `json:"summary"`
	Counts      AdmissionReportCounts        `json:"counts"`
}

func admissionReportIdentity(execution string, attempt int) (string, string) {
	sum := sha256.Sum256([]byte(fmt.Sprintf("gitstore:admission-report:v1\x00%s\x00%d", execution, attempt)))
	digest := hex.EncodeToString(sum[:])
	var id uuid.UUID
	copy(id[:], sum[:16])
	id[6] = (id[6] & 0x0f) | 0x80
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String(), digest
}

func NewAdmissionReport(spec AdmissionReportSpec, ownerName, ownerUID string, now time.Time, planned int64) (*AdmissionReport, error) {
	uid, digest := admissionReportIdentity(spec.ExecutionID, spec.Attempt)
	now = now.UTC().Truncate(time.Millisecond)
	r := &AdmissionReport{APIVersion: AdmissionReportAPIVersion, Kind: "AdmissionReport", UID: uid, Name: "admission-" + uid,
		Namespace: spec.RepositoryRef.Namespace, Generation: 1, ResourceVersion: "1", CreationTimestamp: now,
		OwnerName: ownerName, OwnerUID: ownerUID, IdentityDigest: digest, Spec: spec,
		Status: AdmissionReportResolved{State: "QUEUED", AcceptedAt: now, ObservedAt: now, Counts: AdmissionReportCounts{Planned: planned, Unresolved: planned}}}
	return r, ValidateAdmissionReport(r)
}

func reportUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

// ValidateAdmissionReportUID bounds point-lookup keys before backend access.
func ValidateAdmissionReportUID(uid string) error {
	if len(uid) != 36 || !reportUUID(uid) {
		return ErrInvalidArgument
	}
	return nil
}

// AdmissionReportUIDFromName resolves the canonical generated name without a
// secondary index. Callers must still match namespace and name on the authority.
func AdmissionReportUIDFromName(name string) (string, bool) {
	uid, ok := strings.CutPrefix(name, "admission-")
	return uid, ok && ValidateAdmissionReportUID(uid) == nil
}
func reportText(value string, max int) bool {
	return strings.TrimSpace(value) != "" && len(value) <= max && utf8.ValidString(value) && !strings.ContainsAny(value, "\x00\r\n")
}
func reportHex(value string, size int) bool {
	b, e := hex.DecodeString(value)
	return e == nil && len(b) == size && strings.ToLower(value) == value
}

func ValidateAdmissionReport(r *AdmissionReport) error {
	invalid := func() error { return fmt.Errorf("%w: invalid AdmissionReport", ErrInvalidArgument) }
	if r == nil {
		return invalid()
	}
	spec, status := r.Spec, r.Status
	uid, digest := admissionReportIdentity(spec.ExecutionID, spec.Attempt)
	rv, err := strconv.ParseUint(r.ResourceVersion, 10, 64)
	if err != nil || rv == 0 || strconv.FormatUint(rv, 10) != r.ResourceVersion || r.APIVersion != AdmissionReportAPIVersion || r.Kind != "AdmissionReport" || r.UID != uid || r.IdentityDigest != digest || r.Name != "admission-"+uid || r.Generation != 1 || r.Namespace != spec.RepositoryRef.Namespace || r.CreationTimestamp.IsZero() || !r.CreationTimestamp.Equal(status.AcceptedAt) {
		return invalid()
	}
	if !reportUUID(spec.ExecutionID) || !reportUUID(spec.BatchID) || spec.Attempt < 1 || spec.Attempt > 10 || !reportUUID(spec.RepositoryRef.UID) || !reportUUID(spec.RepositoryRef.NamespaceUID) || !reportUUID(r.OwnerUID) || !reportText(r.OwnerName, 253) || !reportText(r.Namespace, 253) || !reportText(spec.RepositoryRef.Name, 253) {
		return invalid()
	}
	if spec.Attempt == 1 && spec.PreviousAttemptUID != "" {
		return invalid()
	}
	if spec.Attempt > 1 {
		previous, _ := admissionReportIdentity(spec.ExecutionID, spec.Attempt-1)
		if spec.PreviousAttemptUID != previous {
			return invalid()
		}
	}
	target := spec.Target
	if spec.Phase != "POST_RECEIVE" || !reportText(spec.Producer.Name, 128) || !reportText(spec.Producer.Version, 128) || (target.Origin != "COMMITTED_TRANSITION" && target.Origin != "RECONCILIATION") || !reportText(target.Ref, 1024) || !strings.HasPrefix(target.Ref, "refs/") || !reportHex(target.InputDigest, 32) || !reportHex(target.ScopeDigest, 32) || len(target.SourceCursor) > 2048 || !utf8.ValidString(target.SourceCursor) {
		return invalid()
	}
	if target.Commit == "" && target.PreviousCommit == "" {
		return invalid()
	}
	for _, oid := range []string{target.Commit, target.PreviousCommit} {
		if oid != "" && !reportHex(oid, 20) && !reportHex(oid, 32) {
			return invalid()
		}
	}
	if len(status.Summary) > MaxAdmissionReportSummaryBytes || !utf8.ValidString(status.Summary) || status.ObservedAt.Before(status.AcceptedAt) {
		return invalid()
	}
	c := status.Counts
	// Bound before summing to prevent overflow and limit one attempt's work.
	for _, n := range []int64{c.Planned, c.Accepted, c.NoOp, c.Denied, c.Failed, c.Skipped, c.Unresolved} {
		if n < 0 || n > 5000 {
			return invalid()
		}
	}
	if c.Planned != c.Accepted+c.NoOp+c.Denied+c.Failed+c.Skipped+c.Unresolved {
		return invalid()
	}
	if status.StartedAt != nil && (status.StartedAt.Before(status.AcceptedAt) || status.StartedAt.After(status.ObservedAt)) {
		return invalid()
	}
	switch status.State {
	case "QUEUED":
		if status.StartedAt != nil || status.CompletedAt != nil || status.ExpiresAt != nil || status.Conclusion != "" || c.Unresolved != c.Planned {
			return invalid()
		}
	case "IN_PROGRESS":
		if status.StartedAt == nil || status.CompletedAt != nil || status.ExpiresAt != nil || status.Conclusion != "" {
			return invalid()
		}
	case "COMPLETED":
		if status.StartedAt == nil || status.CompletedAt == nil || status.ExpiresAt == nil || status.CompletedAt.Before(*status.StartedAt) || status.CompletedAt.After(status.ObservedAt) || !status.ExpiresAt.Equal(status.CompletedAt.Add(AdmissionReportRetention)) || c.Unresolved != 0 {
			return invalid()
		}
		switch status.Conclusion {
		case "SUCCESS":
			if c.Denied+c.Failed+c.Skipped != 0 {
				return invalid()
			}
		case "FAILURE":
			if c.Denied+c.Failed == 0 {
				return invalid()
			}
		case "SKIPPED":
			if c.Skipped != c.Planned {
				return invalid()
			}
		case "NEUTRAL":
			if c.Denied+c.Failed != 0 {
				return invalid()
			}
		case "TIMED_OUT":
		default:
			return invalid()
		}
	default:
		return invalid()
	}
	if status.Diagnostics != nil {
		m := status.Diagnostics
		if status.State != "COMPLETED" || ValidateAdmissionDiagnosticManifest(r, m) != nil || m.CompletionDigest != AdmissionDiagnosticCompletionDigest(status) || m.SealedAt.After(*status.CompletedAt) || status.CompletedAt.After(m.SealedAt.Add(AdmissionDiagnosticSealWindow)) || m.ExpiresAt.Before(*status.ExpiresAt) || (status.Conclusion == "SUCCESS" && (m.Failures > 0 || m.Incomplete)) {
			return invalid()
		}
	}
	encoded, err := json.Marshal(r)
	if err != nil || len(encoded) > MaxAdmissionReportBytes {
		return invalid()
	}
	return nil
}

func CloneAdmissionReport(r *AdmissionReport) *AdmissionReport {
	if r == nil {
		return nil
	}
	copy := *r
	copy.Status.Diagnostics = CloneAdmissionDiagnosticManifest(r.Status.Diagnostics)
	if r.Status.StartedAt != nil {
		v := *r.Status.StartedAt
		copy.Status.StartedAt = &v
	}
	if r.Status.CompletedAt != nil {
		v := *r.Status.CompletedAt
		copy.Status.CompletedAt = &v
	}
	if r.Status.ExpiresAt != nil {
		v := *r.Status.ExpiresAt
		copy.Status.ExpiresAt = &v
	}
	return &copy
}

func AdmissionReportExpired(r *AdmissionReport, now time.Time) bool {
	return r.Status.ExpiresAt != nil && !now.Before(*r.Status.ExpiresAt)
}

// SameAdmissionReportCreation accepts a retried initial create even after progress.
func SameAdmissionReportCreation(a, b *AdmissionReport) bool {
	if a == nil || b == nil {
		return false
	}
	x, y := *a, *b
	x.ResourceVersion = ""
	y.ResourceVersion = ""
	x.Status = AdmissionReportResolved{}
	y.Status = AdmissionReportResolved{}
	return x == y && a.Status.Counts.Planned == b.Status.Counts.Planned
}

func AdvanceAdmissionReport(old *AdmissionReport, expected string, status AdmissionReportResolved, now time.Time) (*AdmissionReport, error) {
	if err := ValidateAdmissionReport(old); err != nil {
		return nil, err
	}
	if expected == "" || old.ResourceVersion != expected || old.Status.State == "COMPLETED" {
		return nil, ErrConflict
	}
	if status.Diagnostics != nil {
		return nil, ErrInvalidArgument
	}
	if status.AcceptedAt != old.Status.AcceptedAt || status.Counts.Planned != old.Status.Counts.Planned || status.Counts.Accepted < old.Status.Counts.Accepted || status.Counts.NoOp < old.Status.Counts.NoOp || status.Counts.Denied < old.Status.Counts.Denied || status.Counts.Failed < old.Status.Counts.Failed || status.Counts.Skipped < old.Status.Counts.Skipped || status.Counts.Unresolved > old.Status.Counts.Unresolved {
		return nil, ErrInvalidArgument
	}
	if old.Status.State == "IN_PROGRESS" && (status.State == "QUEUED" || status.StartedAt == nil || !status.StartedAt.Equal(*old.Status.StartedAt)) {
		return nil, ErrInvalidArgument
	}
	now = now.UTC().Truncate(time.Millisecond)
	if now.Before(old.Status.ObservedAt) {
		return nil, ErrInvalidArgument
	}
	status.ObservedAt = now
	if status.State == "COMPLETED" {
		status.CompletedAt = &now
		expires := now.Add(AdmissionReportRetention)
		status.ExpiresAt = &expires
	}
	next := CloneAdmissionReport(old)
	next.Status = status
	version, _ := strconv.ParseUint(expected, 10, 64)
	if version == ^uint64(0) {
		return nil, ErrConflict
	}
	next.ResourceVersion = strconv.FormatUint(version+1, 10)
	if err := ValidateAdmissionReport(next); err != nil {
		return nil, err
	}
	return CloneAdmissionReport(next), nil
}
