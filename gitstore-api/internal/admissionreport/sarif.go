// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package admissionreport

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/admission/diagnostic"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

const (
	SARIFSchemaURL        = "https://docs.oasis-open.org/sarif/sarif/v2.1.0/errata01/os/schemas/sarif-schema-2.1.0.json"
	MaxSARIFDocumentBytes = 8 << 20
)

var (
	ErrSARIFReportNotCompleted = errors.New("admission: SARIF requires a terminal report")
	ErrSARIFTooLarge           = errors.New("admission: SARIF document exceeds its byte limit")
)

// DiagnosticPageReader is the read-only portion of snapshot storage. Callers
// authorize the pinned report before reading and again before disclosure.
type DiagnosticPageReader interface {
	GetAdmissionDiagnosticPage(context.Context, string, string, int) (*datastore.AdmissionDiagnosticPage, error)
}

// RenderSARIF returns one complete deterministic document from the exact pinned
// terminal snapshot. It never enumerates reports or substitutes newer findings.
// publicID is the caller's canonical Relay ID, not an export-operation identity.
func RenderSARIF(ctx context.Context, report *datastore.AdmissionReport, publicID string, reader DiagnosticPageReader) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := datastore.ValidateAdmissionReport(report); err != nil {
		return nil, err
	}
	if report.Status.State != "COMPLETED" {
		return nil, ErrSARIFReportNotCompleted
	}
	m := report.Status.Diagnostics
	if m == nil || datastore.AdmissionReportExpired(report, time.Now()) || !time.Now().Before(m.ExpiresAt) {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	if reader == nil || publicID == "" || len(publicID) > 128 || !utf8.ValidString(publicID) {
		return nil, datastore.ErrInvalidArgument
	}
	// Allocate from the fixed contract bound, never a persisted capacity hint.
	results := make([]any, 0, datastore.MaxAdmissionDiagnostics)
	reasons := map[string]struct{}{}
	for number := range m.Pages {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page, err := reader.GetAdmissionDiagnosticPage(ctx, report.UID, m.Digest, number)
		if err != nil {
			return nil, err
		}
		if page == nil || page.Number != number {
			return nil, datastore.ErrInvalidArgument
		}
		if err := datastore.ValidateAdmissionDiagnosticPage(page, m); err != nil {
			return nil, err
		}
		for _, d := range page.Findings {
			result, err := sarifResult(d)
			if err != nil {
				return nil, err
			}
			results = append(results, result)
			reasons[d.Reason] = struct{}{}
		}
	}
	if len(results) != m.Retained {
		return nil, datastore.ErrInvalidArgument
	}
	names := make([]string, 0, len(reasons))
	for reason := range reasons {
		names = append(names, reason)
	}
	sort.Strings(names)
	rules := make([]any, 0, len(names))
	for _, reason := range names {
		rules = append(rules, map[string]any{"id": reason})
	}
	target := report.Spec.Target
	c := report.Status.Counts
	properties := map[string]any{
		"version": 1, "reportId": publicID, "reportUid": report.UID, "namespace": report.Namespace,
		"repositoryUid": report.Spec.RepositoryRef.UID, "executionId": report.Spec.ExecutionID, "batchId": report.Spec.BatchID, "attempt": report.Spec.Attempt,
		"phase": report.Spec.Phase, "origin": target.Origin, "ref": target.Ref, "deleted": target.Commit == "" && target.PreviousCommit != "",
		"conclusion": report.Status.Conclusion, "diagnosticsSnapshot": m.Digest,
		"diagnosticsKnown": m.Known, "diagnosticsRetained": m.Retained, "diagnosticsOmitted": m.Omitted, "diagnosticsIncomplete": m.Incomplete,
		"planned": c.Planned, "accepted": c.Accepted, "noOp": c.NoOp, "denied": c.Denied, "failed": c.Failed, "skipped": c.Skipped, "unresolved": c.Unresolved,
	}
	if target.Commit != "" {
		properties["commit"] = target.Commit
	}
	if target.PreviousCommit != "" {
		properties["previousCommit"] = target.PreviousCommit
	}
	document := map[string]any{"$schema": SARIFSchemaURL, "version": "2.1.0", "runs": []any{map[string]any{
		"tool":       map[string]any{"driver": map[string]any{"name": report.Spec.Producer.Name, "version": report.Spec.Producer.Version, "rules": rules}},
		"columnKind": "unicodeCodePoints", "results": results, "properties": map[string]any{"gitstore": properties},
	}}}
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	if len(encoded) > MaxSARIFDocumentBytes {
		return nil, ErrSARIFTooLarge
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if datastore.AdmissionReportExpired(report, time.Now()) || !time.Now().Before(m.ExpiresAt) {
		return nil, datastore.ErrDiagnosticSnapshotExpired
	}
	return document, nil
}

func sarifResult(d diagnostic.Diagnostic) (map[string]any, error) {
	levels := map[diagnostic.DiagnosticLevel]string{diagnostic.LevelFailure: "error", diagnostic.LevelWarning: "warning", diagnostic.LevelNotice: "note"}
	level, ok := levels[d.Level]
	if !ok {
		return nil, datastore.ErrInvalidArgument
	}
	result := map[string]any{"ruleId": d.Reason, "level": level, "message": map[string]any{"text": d.Message}}
	if d.Field != "" {
		result["properties"] = map[string]any{"gitstore": map[string]any{"field": d.Field}}
	}
	if d.File != "" {
		if !diagnostic.ValidFile(d.File) || strings.ContainsFunc(d.File, unicode.IsControl) {
			return nil, datastore.ErrInvalidArgument
		}
		physical := map[string]any{"artifactLocation": map[string]any{"uri": (&url.URL{Path: d.File}).String()}}
		if region := d.RegionFields(); region != nil {
			physical["region"] = region
		}
		result["locations"] = []any{map[string]any{"physicalLocation": physical}}
	}
	return result, nil
}
