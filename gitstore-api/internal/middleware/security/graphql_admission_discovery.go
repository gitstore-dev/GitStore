// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package security

import (
	"context"
	"errors"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// AuthorizeAdmissionReportCollection authorizes the operation before any index
// access. Namespace names never substitute for immutable incarnation bindings.
// An omitted watch namespace requires the provider's explicit cluster authority.
func AuthorizeAdmissionReportCollection(ctx context.Context, registry *auth.ProviderRegistry, store datastore.Datastore, namespace *string, verb string) (*datastore.Namespace, error) {
	if registry == nil || registry.AuthZ() == nil || store == nil {
		return nil, reportReadUnavailable()
	}
	p := auth.PrincipalFromContext(ctx)
	if p == nil {
		p = auth.Anonymous()
	}
	resource := auth.ResourceContext{Kind: "admissionReport", Attrs: map[string]any{}}
	if namespace != nil {
		if strings.TrimSpace(*namespace) == "" || len(*namespace) > 253 {
			return nil, admission.NewError(admission.CodeBadUserInput, "INVALID_FIELD", "namespace is required").ToGQLError()
		}
		resource.Attrs["namespace"] = *namespace
	}
	if err := authorizeCategoryAction(ctx, registry.AuthZ(), p, "admissionReport."+verb, resource); err != nil {
		return nil, err
	}
	if namespace == nil {
		return nil, nil
	}
	ns, err := store.GetNamespaceByName(ctx, *namespace)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, admission.ResourceNotFound("Namespace", "namespace not found")
	}
	if err != nil || ns == nil {
		return nil, reportReadUnavailable()
	}
	if ns.Name != *namespace || ns.DeletionTimestamp != nil {
		return nil, admission.ResourceNotFound("Namespace", "namespace not found")
	}
	return ns, nil
}
