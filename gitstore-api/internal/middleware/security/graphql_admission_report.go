// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package security

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

type authorizedAdmissionReportsKey struct{}
type authorizedAdmissionReports struct {
	field   *graphql.FieldContext
	reports map[string]*datastore.AdmissionReport
}

// AuthorizedAdmissionReport binds reads to this exact root field's decision.
// Resolvers never reload a potentially different report after authorization.
func AuthorizedAdmissionReport(ctx context.Context, uid string) (*datastore.AdmissionReport, bool) {
	reads, ok := ctx.Value(authorizedAdmissionReportsKey{}).(*authorizedAdmissionReports)
	if !ok || reads == nil || reads.field != graphql.GetFieldContext(ctx) {
		return nil, false
	}
	r, found := reads.reports[uid]
	return datastore.CloneAdmissionReport(r), found
}

func isAdmissionReportQueryField(fc *graphql.FieldContext) bool {
	return fc != nil && fc.Object == "Query" && (fc.Field.Name == "admissionReport" || fc.Field.Name == "admissionReports")
}

func reportReadUnavailable() error {
	return &gqlerror.Error{Message: "AdmissionReport read unavailable", Extensions: map[string]any{"code": "ADMISSION_REPORT_UNAVAILABLE", "retryable": true}}
}

func (a *Authorize) authorizeAdmissionReports(ctx context.Context, fc *graphql.FieldContext, principal *auth.Principal, authz auth.AuthZProvider) (context.Context, error) {
	if fc.Object != "Query" || (fc.Field.Name != "admissionReport" && fc.Field.Name != "node" && fc.Field.Name != "nodes") {
		return ctx, nil
	}
	ids, _ := directStringsArg(fc.Args, "ids")
	namespace, name, byName := "", "", false
	if isAdmissionReportQueryField(fc) {
		id, hasID := nestedStringPath(fc.Args, "by", "id")
		var hasNamespace, hasName bool
		namespace, hasNamespace = nestedStringPath(fc.Args, "by", "namespacePath", "namespace")
		name, hasName = nestedStringPath(fc.Args, "by", "namespacePath", "name")
		valid := (hasID && id != "" && !hasNamespace && !hasName) || (!hasID && hasNamespace && hasName && strings.TrimSpace(namespace) != "" && strings.TrimSpace(name) != "" && len(namespace) <= 253 && len(name) <= 253)
		if argument := fc.Field.Arguments.ForName("by"); argument != nil && argument.Value.Kind == ast.Variable && graphql.HasOperationContext(ctx) {
			value, err := argument.Value.Value(graphql.GetOperationContext(ctx).Variables)
			fields, ok := value.(map[string]any)
			valid = valid && err == nil && ok && len(fields) == 1
		}
		if !valid {
			return ctx, admission.NewError(admission.CodeBadUserInput, "INVALID_SELECTOR", "AdmissionReportBy: exactly one selector required").ToGQLError()
		}
		byName = !hasID
		ids = []string{id}
	} else if fc.Field.Name == "node" {
		id, _ := directStringArg(fc.Args, "id")
		ids = []string{id}
	}
	reads := &authorizedAdmissionReports{field: fc, reports: map[string]*datastore.AdmissionReport{}}
	for _, id := range ids {
		kind, uid, err := decodeGlobalID(id)
		if byName {
			kind, err = "AdmissionReport", nil
			var canonical bool
			uid, canonical = datastore.AdmissionReportUIDFromName(name)
			if !canonical {
				uid = ""
			}
		}
		if fc.Field.Name == "admissionReport" && (err != nil || kind != "AdmissionReport") {
			return ctx, admission.NewError(admission.CodeBadUserInput, "INVALID_GLOBAL_ID", "expected AdmissionReport ID").ToGQLError()
		}
		if err != nil || kind != "AdmissionReport" {
			continue
		}
		if err := datastore.ValidateAdmissionReportUID(uid); err != nil && !byName {
			return ctx, admission.NewError(admission.CodeBadUserInput, "INVALID_GLOBAL_ID", "expected AdmissionReport UUID").ToGQLError()
		}
		if _, ok := reads.reports[uid]; ok {
			continue
		}
		if authz == nil || a.store == nil || ctx.Err() != nil {
			return ctx, reportReadUnavailable()
		}
		capable, ok := a.store.(datastore.AdmissionReportCapable)
		if !ok || capable.AdmissionReportStore() == nil {
			return ctx, reportReadUnavailable()
		}
		var r *datastore.AdmissionReport
		if uid != "" {
			r, err = capable.AdmissionReportStore().GetAdmissionReport(ctx, uid)
			if errors.Is(err, datastore.ErrNotFound) {
				r = nil
			} else if err != nil || r == nil || r.UID != uid {
				return ctx, reportReadUnavailable()
			}
		}
		if byName && r != nil && (r.Namespace != namespace || r.Name != name) {
			r = nil
		}
		resource := auth.ResourceContext{Kind: "admissionReport", Attrs: map[string]any{}}
		if byName {
			resource.Name = name
			resource.Attrs["namespace"] = namespace
		}
		if r != nil {
			resource.Name = r.Name
			resource.OwnerSub = "system:serviceaccount:" + r.OwnerName
			resource.Attrs["namespace"] = r.Namespace
		}
		if err := authorizeCategoryAction(ctx, authz, principal, auth.ActionAdmissionReportRead, resource); err != nil {
			return ctx, err
		}
		if r != nil {
			present, err := a.authorizeAdmissionReportRepository(ctx, principal, r)
			if err != nil {
				return ctx, err
			}
			if !present {
				r = nil
			}
		}
		if ctx.Err() != nil {
			return ctx, reportReadUnavailable()
		}
		reads.reports[uid] = datastore.CloneAdmissionReport(r)
	}
	return context.WithValue(ctx, authorizedAdmissionReportsKey{}, reads), nil
}

func (a *Authorize) authorizeAdmissionReportRepository(ctx context.Context, principal *auth.Principal, r *datastore.AdmissionReport) (bool, error) {
	ref := r.Spec.RepositoryRef
	repo, err := a.store.GetRepository(ctx, ref.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, nil
	}
	if err != nil || repo == nil {
		return false, reportReadUnavailable()
	}
	ns, err := a.store.GetNamespace(ctx, ref.NamespaceUID)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, nil
	}
	if err != nil || ns == nil {
		return false, reportReadUnavailable()
	}
	if ns.UID != ref.NamespaceUID || ns.Name != ref.Namespace || repo.UID != ref.UID || repo.Name != ref.Name || repo.Namespace != ref.Namespace || ns.DeletionTimestamp != nil || repo.DeletionTimestamp != nil {
		return false, nil
	}
	if _, err := a.authorizeRepositoryTenant(ctx, principal, "read", repo, ns); err != nil {
		var structured *gqlerror.Error
		if errors.As(err, &structured) {
			return false, structured
		}
		return false, authorizationGraphQLError(err)
	}
	return true, nil
}

// AuthorizeAdmissionDiagnostics rechecks current disclosure using the pinned
// report, without reloading and substituting a newer result after authorization.
func AuthorizeAdmissionDiagnostics(ctx context.Context, registry *auth.ProviderRegistry, store datastore.Datastore, r *datastore.AdmissionReport) error {
	if r == nil || datastore.AdmissionReportExpired(r, time.Now()) {
		return admission.ResourceNotFound("AdmissionReport", "resource not found")
	}
	return AuthorizeAdmissionReportDisclosure(ctx, registry, store, r)
}

// AuthorizeAdmissionReportDisclosure checks current report/repository authority
// for a journal preimage, including deletion/expiry envelopes with no object.
func AuthorizeAdmissionReportDisclosure(ctx context.Context, registry *auth.ProviderRegistry, store datastore.Datastore, r *datastore.AdmissionReport) error {
	if r == nil {
		return reportReadUnavailable()
	}
	if registry == nil || registry.AuthZ() == nil || store == nil || ctx.Err() != nil {
		return reportReadUnavailable()
	}
	principal := auth.PrincipalFromContext(ctx)
	if principal == nil {
		principal = auth.Anonymous()
	}
	if err := authorizeCategoryAction(ctx, registry.AuthZ(), principal, auth.ActionAdmissionReportRead, auth.ResourceContext{Kind: "admissionReport", Name: r.Name, OwnerSub: "system:serviceaccount:" + r.OwnerName, Attrs: map[string]any{"namespace": r.Namespace}}); err != nil {
		return err
	}
	a := &Authorize{registry: registry, store: store}
	present, err := a.authorizeAdmissionReportRepository(ctx, principal, r)
	if err != nil {
		return err
	}
	if !present {
		return admission.ResourceNotFound("AdmissionReport", "resource not found")
	}
	if ctx.Err() != nil {
		return reportReadUnavailable()
	}
	return nil
}
