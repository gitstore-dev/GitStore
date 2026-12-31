// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func variantDeletionUnavailable() error {
	return &gqlerror.Error{Message: "ProductVariant guarded deletion is unavailable",
		Extensions: map[string]any{"code": "PRODUCT_VARIANT_LIFECYCLE_UNAVAILABLE", "retryable": true}}
}

func (r *Resolver) completeVariantDeletion(ctx context.Context, namespace, name, id, version string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", variantDeletionUnavailable()
	}
	if r.registry == nil || r.registry.AuthZ() == nil {
		return "", rbacUnavailableError()
	}
	principal := auth.PrincipalFromContext(ctx)
	if principal == nil {
		principal = auth.Anonymous()
	}
	decision, err := r.registry.AuthZ().Authorize(ctx, principal, auth.ActionProductVariantPurge,
		auth.ResourceContext{Kind: "productVariant", Name: name, Attrs: map[string]any{"namespace": namespace}})
	if err != nil {
		return "", rbacUnavailableError()
	}
	if decision.Outcome != auth.OutcomeAllow {
		return "", admission.NewError(admission.CodeForbidden, "PURGE_FORBIDDEN", "ProductVariant purge is not permitted").ToGQLError()
	}
	uid, err := decodeNodeIDAs(nodeKindProductVariant, id)
	if err != nil || namespace == "" || name == "" || version == "" {
		return "", admission.NewError(admission.CodeBadUserInput, "INVALID_VARIANT_IDENTITY", "ProductVariant completion requires an exact identity and resource version").ToGQLError()
	}
	store, ok := r.store.(datastore.ProductVariantLifecycleStore)
	if !ok {
		return "", variantDeletionUnavailable()
	}
	source, err := r.store.GetProductVariantByName(ctx, namespace, name)
	if errors.Is(err, datastore.ErrNotFound) {
		return "", nodeLookupError(nodeKindProductVariant, err)
	}
	if err != nil || source == nil {
		return "", variantDeletionUnavailable()
	}
	if source.UID != uid || source.Namespace != namespace || source.Name != name || source.ResourceVersion != version {
		return "", statusConflictError("ProductVariant", namespace, name, source.ResourceVersion)
	}
	err = store.CompleteProductVariantDeletion(ctx, uid, version)
	if errors.Is(err, datastore.ErrConflict) {
		return "", statusConflictError("ProductVariant", namespace, name, source.ResourceVersion)
	}
	if errors.Is(err, datastore.ErrNotFound) {
		return "", nodeLookupError(nodeKindProductVariant, err)
	}
	if err != nil {
		return "", variantDeletionUnavailable()
	}
	return mustEncodeNodeID(nodeKindProductVariant, uid), nil
}
