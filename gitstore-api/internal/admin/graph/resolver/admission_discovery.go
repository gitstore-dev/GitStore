// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/query"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

type reportListCursor struct {
	NamespaceUID, Principal, Predicate string
	Low, High, Day, Expires            time.Time
	Position                           string
}

const reportListCursorPurpose = "admission-report-list/v1"

func reportQueryError(reason, field string) error {
	e := admission.NewError(admission.CodeBadUserInput, reason, "unsupported or invalid report query")
	e.Diagnostics[0].Field = field
	return e.ToGQLError()
}

func (r *queryResolver) admissionReportConnection(ctx context.Context, namespace string, first *int32, after *string, last *int32, before *string, expression *string) (*model.AdmissionReportConnection, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ns, err := security.AuthorizeAdmissionReportCollection(ctx, r.registry, r.store, &namespace, "list")
	if err != nil {
		return nil, err
	}
	limit := 50
	backward := last != nil
	if (first != nil && last != nil) || (after != nil && before != nil) || (after != nil && backward) || (before != nil && !backward) || (first != nil && (*first < 1 || *first > 100)) || (last != nil && (*last < 1 || *last > 100)) {
		return nil, reportQueryError("INVALID_PAGINATION", "first")
	}
	if first != nil {
		limit = int(*first)
	}
	if last != nil {
		limit = int(*last)
	}
	text := ""
	if expression != nil {
		text = *expression
	}
	plan, err := query.Compile(text, query.AdmissionReports, func(id string) (string, error) {
		return decodeNodeIDAs(nodeKindRepository, id)
	})
	if err != nil {
		var e *query.Error
		errors.As(err, &e)
		return nil, reportQueryError(e.Reason, "query")
	}
	capable, ok := r.store.(datastore.AdmissionReportDiscoveryCapable)
	if !ok || capable.AdmissionReportDiscovery() == nil {
		return nil, diagnosticReadUnavailable()
	}
	index := capable.AdmissionReportDiscovery()
	reports, ok := r.store.(datastore.AdmissionReportCapable)
	if !ok || reports.AdmissionReportStore() == nil {
		return nil, diagnosticReadUnavailable()
	}
	key, err := index.AdmissionReportCursorKey(ctx)
	if err != nil {
		return nil, diagnosticReadUnavailable()
	}
	now := time.Now().UTC()
	digest := sha256.Sum256([]byte(plan.Fingerprint()))
	low := now.Add(-24 * time.Hour)
	// Exact repository/revision queries must cover every report that can still
	// be read. Terminal retention starts at completion, while queued and
	// in-progress reports do not expire, so a creation-time retention window
	// would omit valid older reports.
	if plan.RepositoryUID != "" {
		low = time.Time{}
	}
	c := reportListCursor{NamespaceUID: ns.UID, Principal: diagnosticCursorScope(ctx), Predicate: hex.EncodeToString(digest[:]), High: now, Low: low, Expires: now.Add(15 * time.Minute)}
	c.Day = c.High.Truncate(24 * time.Hour)
	if backward {
		c.Day = c.Low.Truncate(24 * time.Hour)
	}
	cursor := after
	field := "after"
	if backward {
		cursor = before
		field = "before"
	}
	if cursor != nil {
		var supplied reportListCursor
		if query.OpenCursor(key, reportListCursorPurpose, *cursor, &supplied) != nil {
			return nil, reportQueryError("QUERY_CURSOR_INVALID", field)
		}
		expectedLow := supplied.High.Add(-24 * time.Hour)
		if plan.RepositoryUID != "" {
			expectedLow = time.Time{}
		}
		if supplied.NamespaceUID != c.NamespaceUID || supplied.Principal != c.Principal || supplied.Predicate != c.Predicate || !now.Before(supplied.Expires) || supplied.High.After(now) || !supplied.Low.Equal(expectedLow) || supplied.Day.Before(supplied.Low.Truncate(24*time.Hour)) || supplied.Day.After(supplied.High.Truncate(24*time.Hour)) {
			return nil, reportQueryError("QUERY_CURSOR_INVALID", field)
		}
		c = supplied
	}
	rows, dayComplete, err := datastore.ReadAdmissionDiscoveryDay(ctx, index, datastore.AdmissionDiscoveryScope(ns.UID, plan), c.Day, c.Position, backward)
	if errors.Is(err, datastore.ErrRepairRequired) {
		return nil, admission.NewError(admission.CodeFailedPrecondition, "QUERY_INDEX_NOT_READY", "report discovery is converging").ToGQLError()
	}
	if err != nil {
		return nil, diagnosticReadUnavailable()
	}
	out := &model.AdmissionReportConnection{Edges: []*model.AdmissionReportEdge{}, PageInfo: &model.PageInfo{}}
	consumed := 0
	for i, row := range rows {
		c.Position = row.Order
		consumed = i + 1
		source, err := reports.AdmissionReportStore().GetAdmissionReport(ctx, row.UID)
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, diagnosticReadUnavailable()
		}
		if datastore.ValidateAdmissionReport(source) != nil || source.UID != row.UID {
			return nil, diagnosticReadUnavailable()
		}
		validHint := false
		for _, hint := range datastore.AdmissionReportIndexEntries(source) {
			if hint == row {
				validHint = true
				break
			}
		}
		if !validHint {
			continue
		}
		if !datastore.AdmissionReportMatches(source, ns.UID, plan, c.Low, c.High) {
			continue
		}
		if err = security.AuthorizeAdmissionDiagnostics(ctx, r.registry, r.store, source); err != nil {
			var e *gqlerror.Error
			if errors.As(err, &e) && (e.Extensions["code"] == "FORBIDDEN" || e.Extensions["code"] == "NOT_FOUND") {
				continue
			}
			return nil, err
		}
		encoded, err := query.SealCursor(key, reportListCursorPurpose, c)
		if err != nil {
			return nil, diagnosticReadUnavailable()
		}
		out.Edges = append(out.Edges, &model.AdmissionReportEdge{Cursor: encoded, Node: admissionReportToGraphQL(source)})
		if len(out.Edges) == limit {
			break
		}
	}
	more := true
	if consumed == len(rows) && dayComplete {
		c.Position = ""
		if backward {
			c.Day = c.Day.Add(24 * time.Hour)
		} else {
			c.Day = c.Day.Add(-24 * time.Hour)
		}
		more = !c.Day.Before(c.Low.Truncate(24*time.Hour)) && !c.Day.After(c.High.Truncate(24*time.Hour))
	}
	progress, err := query.SealCursor(key, reportListCursorPurpose, c)
	if err != nil {
		return nil, diagnosticReadUnavailable()
	}
	if backward {
		slices.Reverse(out.Edges)
		out.PageInfo.HasPreviousPage = more
		out.PageInfo.HasNextPage = cursor != nil
		out.PageInfo.StartCursor = &progress
	} else {
		out.PageInfo.HasNextPage = more
		out.PageInfo.HasPreviousPage = cursor != nil
		out.PageInfo.EndCursor = &progress
	}
	if len(out.Edges) > 0 {
		if backward {
			out.PageInfo.EndCursor = &out.Edges[len(out.Edges)-1].Cursor
		} else {
			out.PageInfo.StartCursor = &out.Edges[0].Cursor
		}
	}
	currentNS, err := security.AuthorizeAdmissionReportCollection(ctx, r.registry, r.store, &namespace, "list")
	if err != nil {
		return nil, err
	}
	if currentNS.UID != ns.UID {
		return nil, diagnosticReadUnavailable()
	}
	for _, edge := range out.Edges {
		if err := security.AuthorizeAdmissionDiagnostics(ctx, r.registry, r.store, edge.Node.Status.Resolved.ReportSource); err != nil {
			return nil, err
		}
	}
	return out, nil
}
