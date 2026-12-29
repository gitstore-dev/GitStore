// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func invalidAdmissionReportID() error {
	return admission.NewError(admission.CodeBadUserInput, "INVALID_GLOBAL_ID", "expected AdmissionReport ID").ToGQLError()
}

func (r *queryResolver) readAdmissionReport(ctx context.Context, uid string) (*model.AdmissionReport, error) {
	source, err := r.admissionReportSource(ctx, uid)
	if err != nil {
		return nil, err
	}
	return admissionReportToGraphQL(source), nil
}

func (r *queryResolver) readAdmissionReportBy(ctx context.Context, by model.AdmissionReportBy) (*model.AdmissionReport, error) {
	if (by.ID == nil) == (by.NamespacePath == nil) || (by.NamespacePath != nil && (strings.TrimSpace(by.NamespacePath.Namespace) == "" || strings.TrimSpace(by.NamespacePath.Name) == "" || len(by.NamespacePath.Namespace) > 253 || len(by.NamespacePath.Name) > 253)) {
		return nil, admission.NewError(admission.CodeBadUserInput, "INVALID_SELECTOR", "AdmissionReportBy: exactly one selector required").ToGQLError()
	}
	if by.ID != nil {
		kind, uid, err := DecodeNodeID(*by.ID)
		if err != nil || kind != nodeKindAdmissionReport || datastore.ValidateAdmissionReportUID(uid) != nil {
			return nil, invalidAdmissionReportID()
		}
		return r.readAdmissionReport(ctx, uid)
	}
	uid, canonical := datastore.AdmissionReportUIDFromName(by.NamespacePath.Name)
	if !canonical {
		uid = ""
	}
	source, err := r.admissionReportSource(ctx, uid)
	if err != nil {
		return nil, err
	}
	if source.Namespace != by.NamespacePath.Namespace || source.Name != by.NamespacePath.Name {
		return nil, admission.ResourceNotFound("AdmissionReport", "resource not found")
	}
	return admissionReportToGraphQL(source), nil
}

func (r *queryResolver) admissionReportSource(ctx context.Context, uid string) (*datastore.AdmissionReport, error) {
	source, ok := security.AuthorizedAdmissionReport(ctx, uid)
	if !ok {
		return nil, &gqlerror.Error{Message: "report read requires authorization", Extensions: map[string]any{"code": "FORBIDDEN"}}
	}
	if source == nil {
		return nil, admission.ResourceNotFound("AdmissionReport", "resource not found")
	}
	if err := datastore.ValidateAdmissionReport(source); err != nil {
		return nil, err
	}
	return source, nil
}

func reportOptional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func admissionReportToGraphQL(r *datastore.AdmissionReport) *model.AdmissionReport {
	spec, status := r.Spec, r.Status
	c := status.Counts
	resolved := &model.ResolvedAdmissionReport{State: model.AdmissionReportState(status.State), AcceptedAt: status.AcceptedAt, StartedAt: status.StartedAt, CompletedAt: status.CompletedAt, ObservedAt: status.ObservedAt, ExpiresAt: status.ExpiresAt, Summary: status.Summary,
		Counts: &model.AdmissionReportCounts{Planned: c.Planned, Accepted: c.Accepted, NoOp: c.NoOp, Denied: c.Denied, Failed: c.Failed, Skipped: c.Skipped, Unresolved: c.Unresolved}}
	resolved.ReportSource = datastore.CloneAdmissionReport(r)
	resolved.Counts.DiagnosticsIncomplete = true
	if m := status.Diagnostics; m != nil {
		resolved.DiagnosticsSnapshot = &m.Digest
		resolved.Counts.DiagnosticsKnown = m.Known
		resolved.Counts.DiagnosticsRetained = int32(m.Retained)
		resolved.Counts.DiagnosticsOmitted = m.Omitted
		resolved.Counts.DiagnosticsIncomplete = m.Incomplete
	}
	if status.Conclusion != "" {
		conclusion := model.AdmissionReportConclusion(status.Conclusion)
		resolved.Conclusion = &conclusion
	}
	ref := spec.RepositoryRef
	repositoryAPIVersion, repositoryKind := "gitstore.dev/v1beta1", "Repository"
	reportID := mustEncodeNodeID(nodeKindAdmissionReport, r.UID)
	repositoryUID := mustEncodeNodeID(nodeKindRepository, ref.UID)
	out := &model.AdmissionReport{ID: reportID, APIVersion: r.APIVersion, Kind: r.Kind,
		Metadata: &model.ObjectMeta{Name: r.Name, Namespace: &r.Namespace, UID: reportID, ResourceVersion: r.ResourceVersion, Generation: 1, CreationTimestamp: r.CreationTimestamp,
			Owner: &model.ResourceOwner{Kind: model.OwnerKindServiceAccount, Name: r.OwnerName}, OwnerReferences: []*model.OwnerReference{}, Finalizers: []string{}},
		Spec: &model.AdmissionReportSpec{RepositoryRef: &model.CatalogObjectReference{APIVersion: &repositoryAPIVersion, Kind: &repositoryKind, Name: ref.Name, Namespace: &ref.Namespace, UID: &repositoryUID}, ExecutionID: spec.ExecutionID, BatchID: spec.BatchID, Attempt: int32(spec.Attempt), Phase: model.AdmissionReportPhasePostReceive,
			Producer: &model.AdmissionReportProducer{Name: spec.Producer.Name, Version: spec.Producer.Version}, Target: &model.AdmissionReportTarget{Origin: model.AdmissionReportTargetOrigin(spec.Target.Origin), Ref: spec.Target.Ref, Commit: reportOptional(spec.Target.Commit), PreviousCommit: reportOptional(spec.Target.PreviousCommit), SourceCursor: reportOptional(spec.Target.SourceCursor), InputDigest: spec.Target.InputDigest, ScopeDigest: spec.Target.ScopeDigest}},
		Status: &model.AdmissionReportStatus{Conditions: []*model.Condition{}, Resolved: resolved}}
	if spec.PreviousAttemptUID != "" {
		version, kind := r.APIVersion, r.Kind
		uid := mustEncodeNodeID(nodeKindAdmissionReport, spec.PreviousAttemptUID)
		out.Spec.PreviousAttemptRef = &model.CatalogObjectReference{APIVersion: &version, Kind: &kind, Namespace: &r.Namespace, Name: "admission-" + spec.PreviousAttemptUID, UID: &uid}
	}
	return out
}
