// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"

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
	return admissionReportToGraphQL(source), nil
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
	if status.Conclusion != "" {
		conclusion := model.AdmissionReportConclusion(status.Conclusion)
		resolved.Conclusion = &conclusion
	}
	ref := spec.RepositoryRef
	repositoryAPIVersion, repositoryKind := "gitstore.dev/v1beta1", "Repository"
	out := &model.AdmissionReport{ID: mustEncodeNodeID(nodeKindAdmissionReport, r.UID), APIVersion: r.APIVersion, Kind: r.Kind,
		Metadata: &model.ObjectMeta{Name: r.Name, Namespace: &r.Namespace, UID: r.UID, ResourceVersion: r.ResourceVersion, Generation: 1, CreationTimestamp: r.CreationTimestamp,
			Owner: &model.ResourceOwner{Kind: model.OwnerKindServiceAccount, Name: r.OwnerName}, OwnerReferences: []*model.OwnerReference{}, Finalizers: []string{}},
		Spec: &model.AdmissionReportSpec{RepositoryRef: &model.CatalogObjectReference{APIVersion: &repositoryAPIVersion, Kind: &repositoryKind, Name: ref.Name, Namespace: &ref.Namespace, UID: &ref.UID}, ExecutionID: spec.ExecutionID, BatchID: spec.BatchID, Attempt: int32(spec.Attempt), Phase: model.AdmissionReportPhasePostReceive,
			Producer: &model.AdmissionReportProducer{Name: spec.Producer.Name, Version: spec.Producer.Version}, Target: &model.AdmissionReportTarget{Origin: model.AdmissionReportTargetOrigin(spec.Target.Origin), Ref: spec.Target.Ref, Commit: reportOptional(spec.Target.Commit), PreviousCommit: reportOptional(spec.Target.PreviousCommit), SourceCursor: reportOptional(spec.Target.SourceCursor), InputDigest: spec.Target.InputDigest, ScopeDigest: spec.Target.ScopeDigest}},
		Status: &model.AdmissionReportStatus{Conditions: []*model.Condition{}, Resolved: resolved}}
	if spec.PreviousAttemptUID != "" {
		version, kind := r.APIVersion, r.Kind
		uid := spec.PreviousAttemptUID
		out.Spec.PreviousAttemptRef = &model.CatalogObjectReference{APIVersion: &version, Kind: &kind, Namespace: &r.Namespace, Name: "admission-" + uid, UID: &uid}
	}
	return out
}
