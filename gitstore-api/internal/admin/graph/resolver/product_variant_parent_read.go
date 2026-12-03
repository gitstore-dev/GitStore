// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"crypto/sha256"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

var variantParentReadSlots = make(chan struct{}, 16)

func (r *Resolver) maskUnprovedVariantParent(ctx context.Context, variant *model.ProductVariant, status *model.ProductVariantStatus) {
	if variant == nil || variant.Historical || status == nil {
		return
	}
	needsProof := status.Resolved != nil && (status.Resolved.Product != nil || status.Resolved.SelectedOptionsHash != nil)
	for _, condition := range status.Conditions {
		if condition != nil && parentReadCondition(condition.Type) && condition.Status == model.ConditionStatusTrue {
			needsProof = true
		}
	}
	if !needsProof {
		return
	}
	result := r.currentVariantParentProof(ctx, variant, status)
	if result.Current && !result.Terminating {
		return
	}
	if status.Resolved != nil {
		status.Resolved.Product = nil
		status.Resolved.SelectedOptionsHash = nil
	}
	for _, condition := range status.Conditions {
		if condition == nil || !parentReadCondition(condition.Type) || condition.Status != model.ConditionStatusTrue {
			continue
		}
		// An unproven parent is Unknown, not False: reads are allowed to be
		// late under load while the control loop converges. Only positive
		// evidence that the bound Product is terminating reports False.
		condition.Status = model.ConditionStatusUnknown
		condition.Reason = stringPointer("ParentResolutionUnverified")
		condition.Message = stringPointer("Current Product resolution could not be verified.")
		if result.Terminating {
			condition.Status = model.ConditionStatusFalse
			if condition.Type == catalog.ConditionProductResolved {
				condition.Reason = stringPointer("ProductTerminating")
				condition.Message = stringPointer("The bound Product is terminating.")
			}
		}
	}
}

func parentReadCondition(kind string) bool {
	return kind == catalog.ConditionProductResolved || kind == catalog.ConditionOptionsAccepted || kind == catalog.ConditionReady
}

func variantParentReadRequest(variant *model.ProductVariant, status *model.ProductVariantStatus) (datastore.ProductVariantParentReadRequest, bool) {
	var request datastore.ProductVariantParentReadRequest
	if variant == nil || variant.Metadata == nil || status == nil || status.Resolved == nil || status.Resolved.Product == nil {
		return request, false
	}
	uid, err := decodeNodeIDAs(nodeKindProductVariant, variant.ID)
	if err != nil {
		return request, false
	}
	parent := status.Resolved.Product
	parentUID, err := decodeNodeIDAs(nodeKindProduct, parent.UID)
	namespace := namespaceValue(variant.Metadata.Namespace)
	if err != nil || parent.Name == "" || namespace == "" || variant.Metadata.Name == "" || variant.Metadata.ResourceVersion == "" {
		return request, false
	}
	return datastore.ProductVariantParentReadRequest{
		Identity:        datastore.ProductVariantIdentity{Namespace: namespace, Name: variant.Metadata.Name, UID: uid},
		ResourceVersion: variant.Metadata.ResourceVersion, Generation: int64(variant.Metadata.Generation),
		SpecDigest: sha256.Sum256(variant.RawSpec), StatusDigest: sha256.Sum256(variant.RawStatus),
		ParentName: parent.Name, ParentUID: parentUID,
	}, true
}

func (r *Resolver) qualifyVariantParentPage(ctx context.Context, parent *model.Product, parentUID string, connection *model.ProductVariantConnection) {
	if !graphql.HasOperationContext(ctx) {
		return
	}
	operation := graphql.GetOperationContext(ctx)
	var requests []datastore.ProductVariantParentReadRequest
	var proofs []*model.ProductVariantParentPageProof
	for _, edge := range connection.Edges {
		if edge == nil || edge.Node == nil || edge.Node.Historical {
			continue
		}
		variant := edge.Node
		proof := &model.ProductVariantParentPageProof{Operation: operation}
		variant.ParentPageProof = proof
		request, ok := variantParentReadRequest(variant, variantStatusFromJSON(variant.RawStatus))
		proof.Request = request
		if !ok || request.Identity.Namespace != namespaceValue(parent.Metadata.Namespace) ||
			request.ParentName != parent.Metadata.Name || request.ParentUID != parentUID {
			continue
		}
		requests = append(requests, request)
		proofs = append(proofs, proof)
	}
	if len(requests) == 0 || len(requests) > 250 || r.registry == nil || ctx.Err() != nil {
		return
	}
	store, ok := r.store.(datastore.ProductVariantParentPageReadStore)
	provider := r.registry.AuthZ()
	if !ok || provider == nil {
		return
	}
	select {
	case variantParentReadSlots <- struct{}{}:
		defer func() { <-variantParentReadSlots }()
	default:
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	principal := auth.PrincipalFromContext(ctx)
	if principal == nil {
		principal = auth.Anonymous()
	}
	decision, err := provider.Authorize(ctx, principal, auth.ActionProductRead,
		auth.ResourceContext{Kind: "product", Name: parent.Metadata.Name, Attrs: map[string]any{"namespace": namespaceValue(parent.Metadata.Namespace)}})
	if err != nil || decision.Outcome != auth.OutcomeAllow || ctx.Err() != nil {
		return
	}
	results, err := store.ReadProductVariantParentPageStatus(ctx, requests)
	if err != nil || ctx.Err() != nil || len(results) != len(proofs) {
		return
	}
	for index, result := range results {
		proofs[index].Result = result
	}
}

func (r *Resolver) currentVariantParentProof(ctx context.Context, variant *model.ProductVariant, status *model.ProductVariantStatus) datastore.ProductVariantParentReadResult {
	unknown := datastore.ProductVariantParentReadResult{}
	request, ok := variantParentReadRequest(variant, status)
	if !ok || ctx.Err() != nil {
		return unknown
	}
	if proof := variant.ParentPageProof; proof != nil && graphql.HasOperationContext(ctx) &&
		proof.Operation == graphql.GetOperationContext(ctx) {
		if proof.Request == request {
			return proof.Result
		}
		return unknown
	}
	if r.registry == nil {
		return unknown
	}
	store, ok := r.store.(datastore.ProductVariantParentReadStore)
	provider := r.registry.AuthZ()
	if !ok || provider == nil {
		return unknown
	}
	select {
	case variantParentReadSlots <- struct{}{}:
		defer func() { <-variantParentReadSlots }()
	default:
		return unknown
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	principal := auth.PrincipalFromContext(ctx)
	if principal == nil {
		principal = auth.Anonymous()
	}
	decision, err := provider.Authorize(ctx, principal, auth.ActionProductRead,
		auth.ResourceContext{Kind: "product", Name: request.ParentName, Attrs: map[string]any{"namespace": request.Identity.Namespace}})
	if err != nil || decision.Outcome != auth.OutcomeAllow {
		return unknown
	}
	result, err := store.ReadProductVariantParentStatus(ctx, request)
	if err != nil || ctx.Err() != nil {
		return unknown
	}
	return result
}
