// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admissionreport"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
)

// Endpoint handlers may own separate resolver instances in the same API.
// Share the finite read budget across all of them, without queuing work.
var admissionSARIFReads = make(chan struct{}, 2)

func (r *Resolver) readAdmissionSARIF(ctx context.Context, obj *model.AdmissionReport) (map[string]any, error) {
	if obj == nil || obj.Status == nil || obj.Status.Resolved == nil {
		return nil, diagnosticReadUnavailable()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	source := obj.Status.Resolved.ReportSource
	if err := security.AuthorizeAdmissionDiagnostics(ctx, r.registry, r.store, source); err != nil {
		return nil, err
	}
	select {
	case admissionSARIFReads <- struct{}{}:
		defer func() { <-admissionSARIFReads }()
	default:
		return nil, admission.NewError(admission.CodeFailedPrecondition, "SARIF_BUSY", "SARIF read capacity exhausted").ToGQLError()
	}
	capable, ok := r.store.(datastore.AdmissionReportDiagnosticsCapable)
	if !ok || capable.AdmissionReportDiagnostics() == nil {
		return nil, diagnosticReadUnavailable()
	}
	document, err := admissionreport.RenderSARIF(ctx, source, obj.ID, capable.AdmissionReportDiagnostics())
	switch {
	case errors.Is(err, admissionreport.ErrSARIFReportNotCompleted):
		return nil, admission.NewError(admission.CodeFailedPrecondition, "REPORT_NOT_COMPLETED", "SARIF requires a terminal report").ToGQLError()
	case errors.Is(err, datastore.ErrDiagnosticSnapshotExpired):
		return nil, admission.NewError(admission.CodeFailedPrecondition, "SNAPSHOT_EXPIRED", "diagnostic snapshot expired or unavailable").ToGQLError()
	case errors.Is(err, admissionreport.ErrSARIFTooLarge):
		return nil, admission.NewError(admission.CodeFailedPrecondition, "SARIF_TOO_LARGE", "SARIF document exceeds its byte limit").ToGQLError()
	case errors.Is(err, context.DeadlineExceeded):
		return nil, admission.NewError(admission.CodeFailedPrecondition, "SARIF_TIMEOUT", "SARIF read deadline exceeded").ToGQLError()
	case err != nil:
		return nil, diagnosticReadUnavailable()
	}
	// Full-snapshot reads can span many pages. Recheck disclosure immediately
	// before returning the document, without substituting a newer snapshot.
	if err := security.AuthorizeAdmissionDiagnostics(ctx, r.registry, r.store, source); err != nil {
		return nil, err
	}
	return document, nil
}
