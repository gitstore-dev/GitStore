// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

const (
	selfReviewMaxChecks = 32
	selfReviewTimeout   = 10 * time.Second
)

type selfReviewCheck struct {
	input       *model.SelfSubjectAccessReviewInput
	definition  auth.ActionDefinition
	selector    auth.SelfReviewSelector
	resource    auth.ResourceContext
	targetRef   *model.CatalogObjectReference
	namespace   *datastore.Namespace
	namespaceID string
	nodeID      string
	err         error
}

func invalidSelfReview() error {
	return admission.NewError(admission.CodeBadUserInput, "INVALID_SELF_ACCESS_REVIEW", "invalid SelfSubjectAccessReview input").ToGQLError()
}

func unsupportedSelfReview(reason string) error {
	return admission.NewError(admission.CodeUnsupportedCapability, reason, "self-access review is not supported").ToGQLError()
}

func contextRequiredSelfReview() error {
	return unsupportedSelfReview("REVIEW_CONTEXT_REQUIRED")
}

func mixedSelfReviewScope() error {
	return &gqlerror.Error{
		Message: "all self-access reviews must use one authorization scope",
		Extensions: map[string]any{
			"code":   string(admission.CodeBadUserInput),
			"reason": "MIXED_AUTHORIZATION_SCOPE",
		},
	}
}

func sameGroupMemberships(left, right []string) bool {
	left = slices.Clone(left)
	right = slices.Clone(right)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func (r *Resolver) selfAccessReviews(ctx context.Context, reviews []*model.SelfSubjectAccessReviewInput) ([]*model.SelfSubjectAccessReview, error) {
	checks, err := validateSelfReviewInputs(reviews)
	if err != nil {
		return nil, err
	}
	caller := auth.PrincipalFromContext(ctx)
	if !authenticatedReviewPrincipal(caller) {
		return nil, gqlerror.Errorf("authentication required")
	}
	if r.registry == nil || r.registry.AuthZ() == nil || r.store == nil {
		return nil, rbacUnavailableError()
	}

	batchCtx, cancel := context.WithTimeout(ctx, selfReviewTimeout)
	defer cancel()
	enriched, err := auth.EnrichSelfReviewPrincipal(batchCtx, r.registry.UserDir(), caller)
	if err != nil || !authenticatedReviewPrincipal(enriched) || enriched.Subject != caller.Subject ||
		enriched.AuthMethod != caller.AuthMethod || enriched.Username != caller.Username ||
		enriched.ProfileKind != caller.ProfileKind || !sameGroupMemberships(enriched.Groups, caller.Groups) {
		return nil, rbacUnavailableError()
	}
	// Operations use the ingress snapshot, including on long-lived connections.
	// A changed directory cannot safely be reviewed against that snapshot.
	enriched = caller
	batchCtx = auth.ContextWithPrincipal(batchCtx, caller)

	q := &queryResolver{Resolver: r}
	for i := range checks {
		if batchCtx.Err() != nil {
			return nil, rbacUnavailableError()
		}
		check := &checks[i]
		if !selfReviewActionEvaluatorSupported(check.definition) {
			check.err = unsupportedSelfReview("SELF_ACCESS_REVIEW_UNSUPPORTED")
		}
		capability, supported := auth.LookupSelfAccessReviewCapability(r.registry.AuthZ(), check.definition.Action, check.selector)
		if !supported {
			if check.err == nil {
				check.err = unsupportedSelfReview("SELF_ACCESS_REVIEW_UNSUPPORTED")
			}
		}
		if err := r.resolveSelfReviewScope(batchCtx, q, check); err != nil {
			if batchCtx.Err() != nil {
				return nil, rbacUnavailableError()
			}
			return nil, err
		}
		if batchCtx.Err() != nil {
			return nil, rbacUnavailableError()
		}
		// An unresolved namespaced ID has no safely knowable scope. Apply the
		// same batch failure to hidden paths and resolved-but-undisclosable IDs.
		if check.definition.Scope == "namespace" && selfReviewHiddenTarget(check.err) {
			return nil, selfReviewLookupError(datastore.ErrNotFound)
		}
		if !selfReviewHiddenTarget(check.err) && check.input.Metadata != nil && check.input.Metadata.Namespace != nil {
			if check.namespace == nil || *check.input.Metadata.Namespace != check.namespace.Name {
				return nil, invalidSelfReview()
			}
		}
		if check.input.Metadata != nil && check.input.Metadata.ResourceVersion != nil {
			return nil, invalidSelfReview()
		}
		if check.err == nil && capability.ContextRequired {
			check.err = contextRequiredSelfReview()
		}
	}

	scopeUID := checks[0].namespaceID
	for i := range checks {
		if checks[i].namespaceID != scopeUID {
			for j := range checks {
				if selfReviewHiddenTarget(checks[j].err) {
					return nil, selfReviewLookupError(datastore.ErrNotFound)
				}
			}
			return nil, mixedSelfReviewScope()
		}
		if scopeUID != "" && (checks[i].namespace == nil || checks[0].namespace == nil ||
			checks[i].namespace.Name != checks[0].namespace.Name ||
			checks[i].namespace.ResourceVersion != checks[0].namespace.ResourceVersion) {
			return nil, rbacUnavailableError()
		}
	}

	results := make([]*model.SelfSubjectAccessReview, len(checks))
	hasEvaluableCheck := false
	for i := range checks {
		if checks[i].err == nil {
			hasEvaluableCheck = true
			break
		}
	}
	if !hasEvaluableCheck {
		if batchCtx.Err() != nil {
			return nil, rbacUnavailableError()
		}
		for i := range checks {
			addIndexedSelfReviewError(batchCtx, i, checks[i].err)
		}
		return results, nil
	}
	provider, ok := r.registry.AuthZ().(auth.SelfAccessReviewProvider)
	if !ok {
		return nil, unsupportedSelfReview("SELF_ACCESS_REVIEW_UNSUPPORTED")
	}
	scope := auth.SelfReviewScope{NamespaceUID: scopeUID}
	if scopeUID != "" {
		if checks[0].namespace == nil {
			return nil, rbacUnavailableError()
		}
		scope.NamespaceVersion = checks[0].namespace.ResourceVersion
		scope.NamespaceIsRoot = checks[0].namespace.Name == SystemRepositoryName
	}
	providerChecks := make([]auth.SelfReviewCheck, 0, len(checks))
	indices := make([]int, len(checks))
	for i := range checks {
		if checks[i].err == nil {
			indices[i] = len(providerChecks)
			providerChecks = append(providerChecks, auth.SelfReviewCheck{
				Action: checks[i].definition.Action, Selector: checks[i].selector, Resource: checks[i].resource,
			})
		}
	}
	evaluation, err := provider.BeginSelfAccessReview(batchCtx, enriched, scope, providerChecks)
	if batchCtx.Err() != nil {
		if evaluation != nil {
			evaluation.Close()
		}
		return nil, rbacUnavailableError()
	}
	if err != nil {
		if errors.Is(err, auth.ErrNotSupported) {
			return nil, unsupportedSelfReview("SELF_ACCESS_REVIEW_UNSUPPORTED")
		}
		return nil, rbacUnavailableError()
	}
	if evaluation == nil {
		return nil, rbacUnavailableError()
	}
	defer evaluation.Close()

	for i := range checks {
		check := &checks[i]
		if check.err != nil {
			addIndexedSelfReviewError(batchCtx, i, check.err)
			continue
		}
		if err := batchCtx.Err(); err != nil {
			addIndexedSelfReviewError(batchCtx, i, rbacUnavailableError())
			continue
		}
		if check.namespace != nil {
			current, err := r.store.GetNamespace(batchCtx, check.namespace.UID)
			if err != nil || current == nil || current.UID != check.namespace.UID ||
				current.ResourceVersion != check.namespace.ResourceVersion || current.Name != check.namespace.Name {
				addIndexedSelfReviewError(batchCtx, i, rbacUnavailableError())
				continue
			}
		}
		if check.nodeID != "" {
			if err := r.revalidateSelfReviewTarget(batchCtx, q, check); err != nil {
				addIndexedSelfReviewError(batchCtx, i, rbacUnavailableError())
				continue
			}
		}
		evidence, evalErr := evaluation.Authorize(batchCtx, indices[i])
		if batchCtx.Err() != nil {
			addIndexedSelfReviewError(batchCtx, i, rbacUnavailableError())
			continue
		}
		if errors.Is(evalErr, auth.ErrNotSupported) {
			addIndexedSelfReviewError(batchCtx, i, unsupportedSelfReview("SELF_ACCESS_REVIEW_UNSUPPORTED"))
			continue
		}
		if errors.Is(evalErr, auth.ErrSelfReviewContextRequired) {
			addIndexedSelfReviewError(batchCtx, i, contextRequiredSelfReview())
			continue
		}
		if evalErr != nil || evidence.Decision.Outcome != auth.OutcomeAllow && evidence.Decision.Outcome != auth.OutcomeDeny ||
			!validSelfReviewEvidence(evidence) {
			addIndexedSelfReviewError(batchCtx, i, rbacUnavailableError())
			continue
		}
		status := selfReviewEvidence(evidence)
		// Each result is a new transient review; its condition transitions when
		// this evaluation completes, not when the shared policy was captured.
		evaluatedAt := time.Now().UTC()
		results[i] = &model.SelfSubjectAccessReview{
			APIVersion: check.input.APIVersion,
			Kind:       check.input.Kind,
			Spec: &model.SelfSubjectAccessReviewSpec{
				Principal: &model.SubjectAccessReviewPrincipal{
					Subject: enriched.Subject,
					Groups:  slices.Clone(enriched.Groups),
				},
				Action:    check.definition.Action,
				TargetRef: check.targetRef,
			},
			Status: &model.SelfSubjectAccessReviewStatus{
				Conditions: []*model.Condition{{
					Type: "Evaluated", Status: model.ConditionStatusTrue, LastTransitionTime: evaluatedAt,
					Reason: stringPointer("EvaluationComplete"),
				}},
				Resolved: status,
			},
		}
	}
	return results, nil
}

func validateSelfReviewInputs(reviews []*model.SelfSubjectAccessReviewInput) ([]selfReviewCheck, error) {
	if len(reviews) < 1 || len(reviews) > selfReviewMaxChecks {
		return nil, invalidSelfReview()
	}
	checks := make([]selfReviewCheck, len(reviews))
	for i, input := range reviews {
		if input == nil || input.APIVersion != accessReviewAPIVersion || input.Kind != "SelfSubjectAccessReview" || input.Spec == nil ||
			len(input.Spec.Action) > 128 {
			return nil, invalidSelfReview()
		}
		definition, ok := auth.LookupAction(input.Spec.Action)
		if !ok {
			return nil, invalidSelfReview()
		}
		selector := auth.SelfReviewSelectorOmitted
		if input.Spec.Target != nil {
			target := input.Spec.Target
			set := 0
			if target.ID != nil {
				set++
				if len(*target.ID) > 1024 {
					return nil, invalidSelfReview()
				}
				kind, _, err := DecodeNodeID(*target.ID)
				if err != nil || !selfReviewNodeKindMatches(definition.Kind, kind) {
					return nil, invalidSelfReview()
				}
			}
			if target.NamespacePath != nil {
				set++
				if !validSelfReviewPath(target.NamespacePath.Namespace, target.NamespacePath.Name) {
					return nil, invalidSelfReview()
				}
			}
			if target.InNamespace != nil {
				set++
				if (target.InNamespace.ID == nil) == (target.InNamespace.Name == nil) {
					return nil, invalidSelfReview()
				}
				if target.InNamespace.ID != nil && len(*target.InNamespace.ID) > 1024 ||
					target.InNamespace.Name != nil && (len(*target.InNamespace.Name) == 0 || len(*target.InNamespace.Name) > 253) {
					return nil, invalidSelfReview()
				}
				if target.InNamespace.ID != nil {
					kind, _, err := DecodeNodeID(*target.InNamespace.ID)
					if err != nil || kind != nodeKindNamespace {
						return nil, invalidSelfReview()
					}
				}
			}
			if set != 1 {
				return nil, invalidSelfReview()
			}
			switch {
			case target.ID != nil:
				selector = auth.SelfReviewSelectorID
			case target.NamespacePath != nil:
				selector = auth.SelfReviewSelectorNamespacePath
			default:
				selector = auth.SelfReviewSelectorInNamespace
			}
		}
		if !selfReviewSelectorApplicable(definition, selector) {
			return nil, invalidSelfReview()
		}
		if input.Metadata != nil {
			if len(input.Metadata.Name) > 253 || input.Metadata.ResourceVersion != nil ||
				definition.Scope == "cluster" && input.Metadata.Namespace != nil {
				return nil, invalidSelfReview()
			}
			labels, err := stringMap(input.Metadata.Labels)
			if err != nil || validate.ValidateLabels(labels) != nil {
				return nil, invalidSelfReview()
			}
			if _, err := stringMap(input.Metadata.Annotations); err != nil {
				return nil, invalidSelfReview()
			}
		}
		checks[i] = selfReviewCheck{input: input, definition: definition, selector: selector}
	}
	return checks, nil
}

func validSelfReviewPath(namespace, name string) bool {
	return namespace != "" && name != "" && len(namespace) <= 253 && len(name) <= 253
}

func selfReviewSelectorApplicable(definition auth.ActionDefinition, selector auth.SelfReviewSelector) bool {
	switch selector {
	case auth.SelfReviewSelectorID:
		return definition.Verb != "create" && definition.Verb != "list" && definition.Verb != "watch"
	case auth.SelfReviewSelectorNamespacePath:
		return definition.Scope == "namespace" && definition.Verb != "create" &&
			definition.Verb != "list" && definition.Verb != "watch"
	case auth.SelfReviewSelectorInNamespace:
		return definition.Scope == "namespace" &&
			(definition.Verb == "create" || definition.Verb == "list" || definition.Verb == "watch")
	case auth.SelfReviewSelectorOmitted:
		return definition.Scope == "cluster" && (definition.Verb == "create" ||
			definition.Verb == "list" || definition.Verb == "watch" ||
			definition.Kind == "deployment" && definition.Verb == "read")
	default:
		return false
	}
}

func selfReviewActionEvaluatorSupported(definition auth.ActionDefinition) bool {
	if definition.Reserved {
		return false
	}
	switch definition.Kind {
	case "namespace", "product", "productVariant", "categoryTaxonomy", "collection", "file",
		"repository", "role", "roleBinding", "clusterRole", "clusterRoleBinding",
		"serviceAccount", "user", "deployment":
		return true
	default:
		return false
	}
}

func (r *Resolver) resolveSelfReviewScope(ctx context.Context, q *queryResolver, check *selfReviewCheck) error {
	check.resource = auth.ResourceContext{Kind: check.definition.Kind, Attrs: map[string]any{}}
	target := check.input.Spec.Target
	if target == nil {
		if check.definition.Scope != "cluster" {
			return invalidSelfReview()
		}
		return nil
	}
	if check.err != nil && !selfReviewActionEvaluatorSupported(check.definition) {
		return unsupportedSelfReview("SELF_ACCESS_REVIEW_UNSUPPORTED")
	}
	switch {
	case target.ID != nil:
		kind, uid, err := DecodeNodeID(*target.ID)
		if err != nil || !selfReviewNodeKindMatches(check.definition.Kind, kind) {
			return invalidSelfReview()
		}
		node, err := q.resolveNode(ctx, kind, uid)
		if err != nil {
			if check.definition.Scope == "namespace" {
				return selfReviewLookupError(err)
			}
			check.err = selfReviewLookupError(err)
			return nil
		}
		if node == nil {
			if check.definition.Scope == "namespace" {
				return selfReviewLookupError(datastore.ErrNotFound)
			}
			check.err = selfReviewLookupError(datastore.ErrNotFound)
			return nil
		}
		check.nodeID = *target.ID
		return r.populateSelfReviewResource(ctx, check, node, kind, uid)
	case target.NamespacePath != nil:
		if check.definition.Scope != "namespace" {
			return invalidSelfReview()
		}
		namespace, err := q.Namespace(ctx, model.NamespaceBy{Name: stringPointer(target.NamespacePath.Namespace)})
		if err != nil {
			return selfReviewLookupError(err)
		}
		check.namespace, err = selfReviewNamespace(namespace)
		if err != nil {
			return rbacUnavailableError()
		}
		check.namespaceID = check.namespace.UID
		node, err := selfReviewPathNode(ctx, q, check.definition.Kind, target.NamespacePath)
		if err != nil {
			lookupErr := selfReviewLookupError(err)
			if !selfReviewHiddenTarget(lookupErr) {
				return lookupErr
			}
			check.err = lookupErr
			return nil
		}
		if node == nil {
			check.err = selfReviewLookupError(datastore.ErrNotFound)
			return nil
		}
		kind, uid, err := DecodeNodeID(node.GetID())
		if err != nil || !selfReviewNodeKindMatches(check.definition.Kind, kind) {
			return rbacUnavailableError()
		}
		check.nodeID = node.GetID()
		if err := r.populateSelfReviewResource(ctx, check, node, kind, uid); err != nil {
			return err
		}
		if check.namespaceID != check.namespace.UID {
			return rbacUnavailableError()
		}
		return nil
	case target.InNamespace != nil:
		if check.definition.Scope != "namespace" {
			return invalidSelfReview()
		}
		namespace, err := q.Namespace(ctx, *target.InNamespace)
		if err != nil {
			return selfReviewLookupError(err)
		}
		check.namespace, err = selfReviewNamespace(namespace)
		if err != nil {
			return rbacUnavailableError()
		}
		current, err := r.store.GetNamespace(ctx, check.namespace.UID)
		if err != nil || current == nil || current.UID != check.namespace.UID ||
			current.Name != check.namespace.Name || current.ResourceVersion != check.namespace.ResourceVersion {
			return rbacUnavailableError()
		}
		check.namespace = current
		if err := r.authorizeSelfReviewDisclosure(ctx, "namespace.read", security.NamespaceAuthorizationResource(current)); err != nil {
			return err
		}
		check.namespaceID = check.namespace.UID
		check.resource = auth.ResourceContext{
			Kind:  check.definition.Kind,
			Attrs: map[string]any{"namespace": check.namespace.Name},
		}
		if check.definition.Action == "product.list" || check.definition.Action == "product.create" {
			check.resource = security.ProductAuthorizationResource("", current.Name, current.EffectiveOwnerSub())
		}
		check.targetRef = namespaceReference(namespace)
		return nil
	}
	return invalidSelfReview()
}

func (r *Resolver) populateSelfReviewResource(ctx context.Context, check *selfReviewCheck, node model.Node, kind, uid string) error {
	ref, err := selfReviewObjectReference(node)
	if err != nil {
		return rbacUnavailableError()
	}
	if check.definition.Scope == "namespace" {
		if ref.Namespace == nil || *ref.Namespace == "" {
			return rbacUnavailableError()
		}
		namespaceName := *ref.Namespace
		namespace, err := r.store.GetNamespaceByName(ctx, namespaceName)
		if err != nil || namespace == nil || namespace.Name != namespaceName || namespace.UID == "" || namespace.ResourceVersion == "" {
			return rbacUnavailableError()
		}
		if check.namespace != nil && (check.namespace.UID != namespace.UID ||
			check.namespace.Name != namespace.Name || check.namespace.ResourceVersion != namespace.ResourceVersion) {
			return rbacUnavailableError()
		}
		check.namespaceID = namespace.UID
		check.namespace = namespace
	}
	resource, namespaceUID, err := r.reviewResource(ctx, kind, uid)
	if err != nil {
		check.err = selfReviewLookupError(reviewLookupError(kind, err))
		return nil
	}
	if check.definition.Scope == "namespace" {
		namespace, ok := resource.Attrs["namespace"].(string)
		if !ok || namespace == "" || check.namespace == nil || namespace != check.namespace.Name {
			return rbacUnavailableError()
		}
		if namespaceUID != "" && namespaceUID != check.namespaceID {
			return rbacUnavailableError()
		}
	}
	if err := r.authorizeSelfReviewDisclosure(ctx, check.definition.Kind+".read", resource); err != nil {
		check.err = err
		return nil
	}
	check.resource, check.targetRef = resource, ref
	return nil
}

func selfReviewHiddenTarget(err error) bool {
	var structured *gqlerror.Error
	return errors.As(err, &structured) && structured.Extensions["code"] == string(admission.CodeNotFound)
}

func (r *Resolver) authorizeSelfReviewDisclosure(ctx context.Context, action string, resource auth.ResourceContext) error {
	decision, err := r.registry.AuthZ().Authorize(ctx, auth.PrincipalFromContext(ctx), action, resource)
	if err != nil || decision.Outcome == auth.OutcomeChallenge {
		return rbacUnavailableError()
	}
	if decision.Outcome != auth.OutcomeAllow {
		return selfReviewLookupError(datastore.ErrNotFound)
	}
	return nil
}

func selfReviewLookupError(err error) error {
	var structured *gqlerror.Error
	if errors.Is(err, datastore.ErrNotFound) || errors.As(err, &structured) &&
		(structured.Extensions["code"] == string(admission.CodeNotFound) || structured.Extensions["code"] == string(admission.CodeForbidden)) {
		return admission.ResourceNotFound("resource", "resource not found")
	}
	return rbacUnavailableError()
}

func selfReviewNamespace(namespace *model.Namespace) (*datastore.Namespace, error) {
	if namespace == nil || namespace.Metadata == nil || namespace.Metadata.UID == "" ||
		namespace.Metadata.ResourceVersion == "" || namespace.Metadata.Name == "" {
		return nil, fmt.Errorf("namespace identity unavailable")
	}
	kind, uid, err := DecodeNodeID(namespace.ID)
	if err != nil || kind != nodeKindNamespace {
		return nil, fmt.Errorf("namespace identity unavailable")
	}
	return &datastore.Namespace{
		Name: namespace.Metadata.Name, UID: uid,
		ResourceVersion: namespace.Metadata.ResourceVersion,
	}, nil
}

func namespaceReference(namespace *model.Namespace) *model.CatalogObjectReference {
	if namespace == nil || namespace.Metadata == nil {
		return nil
	}
	apiVersion, kind := namespace.APIVersion, namespace.Kind
	nodeKind, _, err := DecodeNodeID(namespace.ID)
	if err != nil || nodeKind != nodeKindNamespace {
		return nil
	}
	return &model.CatalogObjectReference{
		APIVersion: &apiVersion, Kind: &kind, Name: namespace.Metadata.Name,
		UID: stringPointer(namespace.ID), ResourceVersion: stringPointer(namespace.Metadata.ResourceVersion),
	}
}

func selfReviewPathNode(ctx context.Context, q *queryResolver, kind string, path *model.ResourceNamespacePath) (model.Node, error) {
	switch kind {
	case "product":
		return q.Product(ctx, model.ProductBy{NamespacePath: &model.ProductNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	case "productVariant":
		return q.ProductVariant(ctx, model.ProductVariantBy{NamespacePath: &model.ProductVariantNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	case "categoryTaxonomy":
		return q.Category(ctx, model.CategoryBy{NamespacePath: &model.CategoryNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	case "collection":
		return q.Collection(ctx, model.CollectionBy{NamespacePath: &model.CollectionNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	case "file":
		return q.File(ctx, model.FileBy{NamespacePath: &model.FileNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	case "repository":
		return q.Repository(ctx, model.RepositoryBy{NamespacePath: &model.RepositoryNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	case "role":
		return q.Role(ctx, model.RoleBy{NamespacePath: &model.RBACNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	case "roleBinding":
		return q.RoleBinding(ctx, model.RoleBindingBy{NamespacePath: &model.RBACNamespacePath{Namespace: path.Namespace, Name: path.Name}})
	default:
		return nil, invalidSelfReview()
	}
}

func selfReviewNodeKindMatches(actionKind, nodeKind string) bool {
	expected := actionKind
	switch actionKind {
	case "categoryTaxonomy":
		expected = nodeKindCategory
	case "productVariant":
		expected = nodeKindProductVariant
	case "roleBinding":
		expected = nodeKindRoleBinding
	case "clusterRole":
		expected = nodeKindClusterRole
	case "clusterRoleBinding":
		expected = nodeKindClusterRoleBinding
	case "serviceAccount":
		expected = nodeKindServiceAccount
	case "user":
		return nodeKind == nodeKindStaff || nodeKind == nodeKindCustomer
	default:
		if expected != "" {
			expected = strings.ToUpper(expected[:1]) + expected[1:]
		}
	}
	return nodeKind == expected
}

func selfReviewObjectReference(node model.Node) (*model.CatalogObjectReference, error) {
	var metadata *model.ObjectMeta
	var apiVersion, kind string
	switch value := node.(type) {
	case *model.Product:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.ProductVariant:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.Category:
		metadata, apiVersion, kind = value.Metadata, stringValue(value.APIVersion), stringValue(value.Kind)
	case *model.Collection:
		metadata, apiVersion, kind = value.Metadata, stringValue(value.APIVersion), stringValue(value.Kind)
	case *model.File:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.Repository:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.Namespace:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.Role:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.RoleBinding:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.ClusterRole:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.ClusterRoleBinding:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.ServiceAccount:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.Staff:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	case *model.Customer:
		metadata, apiVersion, kind = value.Metadata, value.APIVersion, value.Kind
	default:
		return nil, fmt.Errorf("unsupported review target")
	}
	if metadata == nil || metadata.Name == "" || metadata.UID == "" || metadata.ResourceVersion == "" {
		return nil, fmt.Errorf("target identity unavailable")
	}
	_, _, err := DecodeNodeID(node.GetID())
	if err != nil {
		return nil, fmt.Errorf("target identity unavailable")
	}
	return &model.CatalogObjectReference{
		APIVersion: &apiVersion, Kind: &kind, Name: metadata.Name, Namespace: metadata.Namespace,
		UID: stringPointer(node.GetID()), ResourceVersion: stringPointer(metadata.ResourceVersion),
	}, nil
}

func stringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (r *Resolver) revalidateSelfReviewTarget(ctx context.Context, q *queryResolver, check *selfReviewCheck) error {
	kind, uid, err := DecodeNodeID(check.nodeID)
	if err != nil {
		return err
	}
	node, err := q.resolveNode(ctx, kind, uid)
	if err != nil {
		return err
	}
	current, err := selfReviewObjectReference(node)
	if err != nil || check.targetRef == nil || current.UID == nil || check.targetRef.UID == nil ||
		*current.UID != *check.targetRef.UID || current.ResourceVersion == nil || check.targetRef.ResourceVersion == nil ||
		*current.ResourceVersion != *check.targetRef.ResourceVersion {
		return datastore.ErrConflict
	}
	if check.namespace != nil && (current.Namespace == nil || *current.Namespace != check.namespace.Name) {
		return datastore.ErrConflict
	}
	return nil
}

func selfReviewEvidence(evidence auth.SelfReviewEvidence) *model.SubjectAccessReviewStatus {
	status := &model.SubjectAccessReviewStatus{
		Allowed: evidence.Decision.Outcome == auth.OutcomeAllow, Hypothetical: false,
		Reason: "self-access review evaluated", CatalogDigest: evidence.CatalogDigest,
		BuiltinDigest: evidence.BuiltinDigest,
	}
	for _, tier := range evidence.Revisions {
		status.Revisions = append(status.Revisions, &model.SubjectAccessReviewRevision{
			TierID: tier.TierID, NamespaceUID: tier.NamespaceUID, GitRevision: tier.GitRevision,
			TierRevision: tier.TierRevision, CapturedAt: tier.CapturedAt,
		})
	}
	return status
}

func validSelfReviewEvidence(evidence auth.SelfReviewEvidence) bool {
	if evidence.CatalogDigest == "" || evidence.BuiltinDigest == "" || len(evidence.Revisions) == 0 || len(evidence.Revisions) > 2 {
		return false
	}
	for _, revision := range evidence.Revisions {
		if revision.TierID == "" || revision.NamespaceUID == "" || revision.GitRevision == "" ||
			revision.TierRevision == "" || revision.CapturedAt.IsZero() {
			return false
		}
	}
	return true
}

func addIndexedSelfReviewError(ctx context.Context, index int, err error) {
	var structured *gqlerror.Error
	if !errors.As(err, &structured) {
		structured = &gqlerror.Error{
			Message:    "self-access review is unavailable",
			Extensions: map[string]any{"code": "AUTHORIZATION_UNAVAILABLE", "retryable": true},
		}
	}
	indexed := *structured
	indexed.Path = append(graphql.GetPath(ctx), ast.PathIndex(index))
	graphql.AddError(ctx, &indexed)
}
