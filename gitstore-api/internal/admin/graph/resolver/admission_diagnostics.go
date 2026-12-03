// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admission/diagnostic"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

const maxDiagnosticConnectionItems = 100

func diagnosticCursorScope(ctx context.Context) string {
	p := auth.PrincipalFromContext(ctx)
	if p == nil {
		p = auth.Anonymous()
	}
	digest := sha256.Sum256([]byte(p.Subject + "\x00" + p.AuthMethod + "\x00" + p.ServiceAccountUID))
	return hex.EncodeToString(digest[:])
}
func diagnosticCursor(ctx context.Context, r *datastore.AdmissionReport, index int) string {
	return EncodeKeysetCursor(r.CreationTimestamp, "admission-diagnostics/v1|"+r.UID+"|"+r.Status.Diagnostics.Digest+"|"+diagnosticCursorScope(ctx)+"|"+strconv.Itoa(index))
}
func badDiagnosticCursor() error {
	return admission.NewError(admission.CodeBadUserInput, "INVALID_CURSOR", "invalid diagnostic cursor").ToGQLError()
}
func diagnosticSnapshotExpired() error {
	return &gqlerror.Error{Message: "diagnostic snapshot expired or unavailable", Extensions: map[string]any{"code": "SNAPSHOT_EXPIRED"}}
}
func diagnosticReadUnavailable() error {
	return &gqlerror.Error{Message: "diagnostic read unavailable", Extensions: map[string]any{"code": "ADMISSION_REPORT_UNAVAILABLE", "retryable": true}}
}
func diagnosticCursorIndex(ctx context.Context, r *datastore.AdmissionReport, cursor string) (int, error) {
	if len(cursor) > 1024 {
		return 0, badDiagnosticCursor()
	}
	decoded, err := DecodeKeysetCursor(cursor)
	if err != nil {
		return 0, badDiagnosticCursor()
	}
	parts := strings.Split(decoded.ID, "|")
	if len(parts) != 5 || parts[0] != "admission-diagnostics/v1" || parts[1] != r.UID || parts[3] != diagnosticCursorScope(ctx) || !decoded.CreatedAt.Equal(r.CreationTimestamp) {
		return 0, badDiagnosticCursor()
	}
	m := r.Status.Diagnostics
	if m == nil || parts[2] != m.Digest {
		return 0, diagnosticSnapshotExpired()
	}
	index, err := strconv.Atoi(parts[4])
	if err != nil || index < 0 || index >= m.Retained || strconv.Itoa(index) != parts[4] {
		return 0, badDiagnosticCursor()
	}
	return index, nil
}

func (r *resolvedAdmissionReportResolver) admissionDiagnosticConnection(ctx context.Context, obj *model.ResolvedAdmissionReport, first *int32, after *string, last *int32, before *string) (*model.AdmissionDiagnosticConnection, error) {
	if obj == nil {
		return nil, diagnosticReadUnavailable()
	}
	source := obj.ReportSource
	if err := security.AuthorizeAdmissionDiagnostics(ctx, r.registry, r.store, source); err != nil {
		return nil, err
	}
	if (first != nil && last != nil) || (first != nil && (*first < 1 || *first > maxDiagnosticConnectionItems)) || (last != nil && (*last < 1 || *last > maxDiagnosticConnectionItems)) {
		return nil, admission.NewError(admission.CodeBadUserInput, "INVALID_PAGINATION", "use first or last between 1 and 100").ToGQLError()
	}
	limit := 50
	if first != nil {
		limit = int(*first)
	}
	backward := last != nil
	if backward {
		limit = int(*last)
	}
	m := source.Status.Diagnostics
	total := 0
	if m != nil {
		total = m.Retained
	}
	lower, upper := 0, total
	if after != nil {
		index, err := diagnosticCursorIndex(ctx, source, *after)
		if err != nil {
			return nil, err
		}
		lower = index + 1
	}
	if before != nil {
		index, err := diagnosticCursorIndex(ctx, source, *before)
		if err != nil {
			return nil, err
		}
		upper = index
	}
	out := &model.AdmissionDiagnosticConnection{Edges: []*model.AdmissionDiagnosticEdge{}, PageInfo: &model.PageInfo{}}
	if lower >= upper {
		out.PageInfo.HasPreviousPage = !backward && lower > 0
		out.PageInfo.HasNextPage = backward && upper < total
		return out, nil
	}
	capable, ok := r.store.(datastore.AdmissionReportDiagnosticsCapable)
	if !ok || capable.AdmissionReportDiagnostics() == nil {
		return nil, diagnosticReadUnavailable()
	}
	store := capable.AdmissionReportDiagnostics()
	cache := map[int]*datastore.AdmissionDiagnosticPage{}
	findingAt := func(index int) (diagnostic.Diagnostic, error) {
		start := 0
		for page, desc := range m.Pages {
			if index >= start+desc.Count {
				start += desc.Count
				continue
			}
			data, ok := cache[page]
			if !ok {
				var err error
				data, err = store.GetAdmissionDiagnosticPage(ctx, source.UID, m.Digest, page)
				if errors.Is(err, datastore.ErrDiagnosticSnapshotExpired) {
					return diagnostic.Diagnostic{}, diagnosticSnapshotExpired()
				}
				if err != nil || datastore.ValidateAdmissionDiagnosticPage(data, m) != nil {
					return diagnostic.Diagnostic{}, diagnosticReadUnavailable()
				}
				cache[page] = data
			}
			return data.Findings[index-start], nil
		}
		return diagnostic.Diagnostic{}, diagnosticReadUnavailable()
	}
	start, end := lower, lower
	if backward {
		start, end = upper, upper
	}
	bytes := 0
	for len(out.Edges) < limit {
		index := end
		if backward {
			index = start - 1
		}
		if index < lower || index >= upper {
			break
		}
		finding, err := findingAt(index)
		if err != nil {
			return nil, err
		}
		descriptor, err := datastore.DiagnosticPageDescriptor([]diagnostic.Diagnostic{finding})
		if err != nil {
			return nil, diagnosticReadUnavailable()
		}
		if bytes+descriptor.Bytes > datastore.AdmissionDiagnosticPageBytes {
			break
		}
		bytes += descriptor.Bytes
		edge := &model.AdmissionDiagnosticEdge{Cursor: diagnosticCursor(ctx, source, index), Node: admissionDiagnosticToGraphQL(finding)}
		out.Edges = append(out.Edges, edge)
		if backward {
			start--
		} else {
			end++
		}
	}
	if backward {
		for i, j := 0, len(out.Edges)-1; i < j; i, j = i+1, j-1 {
			out.Edges[i], out.Edges[j] = out.Edges[j], out.Edges[i]
		}
	}
	if backward {
		out.PageInfo.HasPreviousPage = start > lower
		out.PageInfo.HasNextPage = upper < total
	} else {
		out.PageInfo.HasPreviousPage = lower > 0
		out.PageInfo.HasNextPage = end < upper
	}
	if len(out.Edges) > 0 {
		out.PageInfo.StartCursor = &out.Edges[0].Cursor
		out.PageInfo.EndCursor = &out.Edges[len(out.Edges)-1].Cursor
	}
	return out, nil
}

func admissionDiagnosticToGraphQL(finding diagnostic.Diagnostic) *model.AdmissionDiagnostic {
	out := &model.AdmissionDiagnostic{Reason: finding.Reason, Message: finding.Message, Level: model.AdmissionDiagnosticLevel(finding.Level), File: reportOptional(finding.File), Field: reportOptional(finding.Field)}
	if region := finding.Normalized().Region; region != nil {
		out.Region = &model.AdmissionDiagnosticRegion{StartLine: region.StartLine, StartColumn: optionalDiagnosticCoordinate(region.StartColumn), EndLine: optionalDiagnosticCoordinate(region.EndLine), EndColumn: optionalDiagnosticCoordinate(region.EndColumn)}
	}
	return out
}

func optionalDiagnosticCoordinate(value int32) *int32 {
	if value == 0 {
		return nil
	}
	return &value
}
