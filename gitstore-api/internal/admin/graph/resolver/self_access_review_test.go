// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type selfReviewTestProvider struct {
	auth.AuthZProvider
	pin          auth.AuthorizationPinProvider
	capabilities []auth.SelfAccessReviewCapability
	pinCalls     int
	pinDeadline  time.Time
	capture      rbac.ValidationCapture
	reviewCalls  int
}

func (p *selfReviewTestProvider) Name() string { return "self-review-test" }

func (p *selfReviewTestProvider) Authorize(context.Context, *auth.Principal, string, auth.ResourceContext) (auth.Decision, error) {
	return auth.Allow(p.Name(), "disclosure fixture"), nil
}

func (p *selfReviewTestProvider) PinAuthorization(ctx context.Context, model auth.AuthorizationModel) (auth.PinnedAuthorization, error) {
	p.pinCalls++
	p.pinDeadline, _ = ctx.Deadline()
	return p.pin.PinAuthorization(ctx, model)
}

func (p *selfReviewTestProvider) SelfAccessReviewCapabilities() []auth.SelfAccessReviewCapability {
	return p.capabilities
}

func (p *selfReviewTestProvider) BeginSelfAccessReview(ctx context.Context, principal *auth.Principal, scope auth.SelfReviewScope, checks []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	p.reviewCalls++
	return rbac.BeginSelfReview(ctx, p.capture, nil, principal, scope, checks)
}

type selfReviewObservedOperationProvider struct {
	*opa.Provider
	principal *auth.Principal
	action    string
	resource  auth.ResourceContext
	decision  auth.Decision
}

func (p *selfReviewObservedOperationProvider) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	decision, err := p.Provider.Authorize(ctx, principal, action, resource)
	if action == "product.read" && principal != nil {
		copy := *principal
		copy.Groups = slices.Clone(principal.Groups)
		copy.Scopes = slices.Clone(principal.Scopes)
		copy.Claims = maps.Clone(principal.Claims)
		p.principal, p.action, p.resource, p.decision = &copy, action, resource, decision
		p.resource.Attrs = maps.Clone(resource.Attrs)
	}
	return decision, err
}

type selfReviewTestDirectory struct{ auth.UserDirProvider }

type selfReviewGroupSequenceDirectory struct {
	*selfContractDirectory
	groupLookups [][]string
	groupCalls   int
}

func (d *selfReviewGroupSequenceDirectory) ListGroups(context.Context, string) ([]string, error) {
	if d.groupCalls >= len(d.groupLookups) {
		return nil, errors.New("unexpected group lookup")
	}
	groups := append([]string(nil), d.groupLookups[d.groupCalls]...)
	d.groupCalls++
	return groups, nil
}

type selfReviewNoCoverageProvider struct{ *opa.Provider }

func (p *selfReviewNoCoverageProvider) PinAuthorization(ctx context.Context, model auth.AuthorizationModel) (auth.PinnedAuthorization, error) {
	pinned, err := p.Provider.PinAuthorization(ctx, model)
	if err != nil {
		return nil, err
	}
	return selfReviewNoCoveragePin{PinnedAuthorization: pinned}, nil
}

type selfReviewNoCoveragePin struct{ auth.PinnedAuthorization }

type selfReviewMismatchProvider struct{ *opa.Provider }

func (p *selfReviewMismatchProvider) PinAuthorization(ctx context.Context, model auth.AuthorizationModel) (auth.PinnedAuthorization, error) {
	pinned, err := p.Provider.PinAuthorization(ctx, model)
	if err != nil {
		return nil, err
	}
	return selfReviewMismatchPin{PinnedAuthorization: pinned}, nil
}

type selfReviewMismatchPin struct{ auth.PinnedAuthorization }

func (p selfReviewMismatchPin) AuthorizeWithoutProposal(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	decision, err := p.PinnedAuthorization.(auth.AuthorizationContextProofProvider).AuthorizeWithoutProposal(ctx, principal, action, resource)
	decision.PolicyDigest = "different-snapshot"
	return decision, err
}

type authoritativeDenyProvider struct {
	*selfContractProvider
	principal *auth.Principal
	scope     auth.SelfReviewScope
	checks    []auth.SelfReviewCheck
	deadline  time.Time
}

func (p *authoritativeDenyProvider) BeginSelfAccessReview(ctx context.Context, principal *auth.Principal, scope auth.SelfReviewScope, checks []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	p.principal, p.scope, p.checks = principal, scope, checks
	p.deadline, _ = ctx.Deadline()
	return authoritativeDenyEvaluation{}, nil
}

type authoritativeDenyEvaluation struct{}

type selfReviewTimingProvider struct {
	*selfContractProvider
	starts    []time.Time
	completed []time.Time
}

func (p *selfReviewTimingProvider) BeginSelfAccessReview(context.Context, *auth.Principal, auth.SelfReviewScope, []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	return selfReviewTimingEvaluation{provider: p}, nil
}

type selfReviewTimingEvaluation struct{ provider *selfReviewTimingProvider }

func (e selfReviewTimingEvaluation) Authorize(_ context.Context, index int) (auth.SelfReviewEvidence, error) {
	p := e.provider
	p.starts = append(p.starts, time.Now().UTC())
	decision := auth.Allow("timing-test", "allowed")
	if index == 1 {
		decision = auth.Deny("timing-test", "denied")
	}
	evidence := selfReviewFixtureEvidence(decision)
	p.completed = append(p.completed, time.Now().UTC())
	return evidence, nil
}

func (selfReviewTimingEvaluation) Close() {}

func TestSelfReviewConditionTimesArePerCompletedEvaluation(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	provider := &selfReviewTimingProvider{selfContractProvider: base}
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	ctx := graphql.WithResponseContext(t.Context(), graphql.DefaultErrorPresenter, graphql.DefaultRecover)
	ctx = auth.ContextWithPrincipal(ctx, selfReviewIngress(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))

	reviews, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{selfContractInput(), selfContractInput()})
	require.NoError(t, err)
	require.Len(t, reviews, 2)
	firstTime := reviews[0].Status.Conditions[0].LastTransitionTime
	secondTime := reviews[1].Status.Conditions[0].LastTransitionTime
	require.Equal(t, model.ConditionStatusTrue, reviews[0].Status.Conditions[0].Status)
	require.Equal(t, model.ConditionStatusTrue, reviews[1].Status.Conditions[0].Status)
	require.True(t, reviews[0].Status.Resolved.Allowed)
	require.False(t, reviews[1].Status.Resolved.Allowed)
	require.False(t, firstTime.Before(provider.completed[0]))
	require.False(t, firstTime.After(provider.starts[1]))
	require.False(t, secondTime.Before(provider.completed[1]))

	next, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{selfContractInput()})
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.False(t, next[0].Status.Conditions[0].LastTransitionTime.Before(provider.completed[2]))
	require.Equal(t, firstTime, reviews[0].Status.Conditions[0].LastTransitionTime)
}

type selfReviewCancelProvider struct {
	*selfContractProvider
	cancel context.CancelFunc
}

func (p *selfReviewCancelProvider) BeginSelfAccessReview(context.Context, *auth.Principal, auth.SelfReviewScope, []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	return selfReviewCancelEvaluation{cancel: p.cancel}, nil
}

type selfReviewCancelEvaluation struct{ cancel context.CancelFunc }

func (e selfReviewCancelEvaluation) Authorize(context.Context, int) (auth.SelfReviewEvidence, error) {
	e.cancel()
	return selfReviewFixtureEvidence(auth.Allow("test", "allowed")), nil
}

func (selfReviewCancelEvaluation) Close() {}

func TestSelfReviewRejectsDecisionReturnedAfterCancellation(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root.registry = auth.NewProviderRegistry(nil, &selfReviewCancelProvider{selfContractProvider: base, cancel: cancel}, directory)
	ctx = graphql.WithResponseContext(ctx, graphql.DefaultErrorPresenter, graphql.DefaultRecover)
	ctx = auth.ContextWithPrincipal(ctx, selfReviewIngress(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
	results, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{selfContractInput()})
	require.NoError(t, err)
	require.Equal(t, []*model.SelfSubjectAccessReview{nil}, results)
	require.Len(t, graphql.GetErrors(ctx), 1)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", graphql.GetErrors(ctx)[0].Extensions["code"])
}

func (authoritativeDenyEvaluation) Authorize(context.Context, int) (auth.SelfReviewEvidence, error) {
	return selfReviewFixtureEvidence(auth.Deny("other-provider", "private policy")), nil
}

func (authoritativeDenyEvaluation) Close() {}

func selfReviewFixtureEvidence(decision auth.Decision) auth.SelfReviewEvidence {
	return auth.SelfReviewEvidence{
		Decision: decision, CatalogDigest: "catalog", BuiltinDigest: "builtins",
		Revisions: []auth.SelfReviewRevision{{TierID: "test", NamespaceUID: "uid", GitRevision: "revision",
			TierRevision: "1", CapturedAt: time.Now().UTC()}},
	}
}

type selfReviewDisclosureDenyProvider struct{ *selfReviewTestProvider }

type selfReviewNamespaceDenyProvider struct{ *selfContractProvider }

func (p *selfReviewNamespaceDenyProvider) Authorize(_ context.Context, _ *auth.Principal, action string, _ auth.ResourceContext) (auth.Decision, error) {
	if action == "namespace.read" {
		return auth.Deny(p.Name(), "private"), nil
	}
	return auth.Allow(p.Name(), "allowed"), nil
}

type selfReviewProductDisclosureProvider struct {
	*selfContractProvider
	scope   auth.SelfReviewScope
	checks  []auth.SelfReviewCheck
	onBegin func()
}

func (p *selfReviewProductDisclosureProvider) BeginSelfAccessReview(ctx context.Context, principal *auth.Principal, scope auth.SelfReviewScope, checks []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	p.scope, p.checks = scope, checks
	if p.onBegin != nil {
		p.onBegin()
	}
	return p.selfContractProvider.BeginSelfAccessReview(ctx, principal, scope, checks)
}

func (p *selfReviewProductDisclosureProvider) Authorize(_ context.Context, _ *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if action == "product.read" && resource.Name == "hidden" {
		return auth.Deny(p.Name(), "private"), nil
	}
	return auth.Allow(p.Name(), "allowed"), nil
}

func selfReviewProductPath(namespace, name string) map[string]any {
	return map[string]any{"spec": map[string]any{
		"action": "product.read", "target": map[string]any{
			"namespacePath": map[string]any{"namespace": namespace, "name": name},
		},
	}}
}

func selfReviewProductID(action, id string) map[string]any {
	return map[string]any{"spec": map[string]any{
		"action": action, "target": map[string]any{"id": id},
	}}
}

func seedSelfReviewProduct(t *testing.T, root *Resolver, name string) string {
	t.Helper()
	uid := uuid.NewString()
	require.NoError(t, root.store.CreateProduct(t.Context(), &datastore.Product{
		UID: uid, Namespace: "shop", Name: name, ResourceVersion: "1",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", CreationTimestamp: time.Now().UTC(),
	}))
	return mustEncodeNodeID("Product", uid)
}

func TestSelfReviewNamespacePathHiddenRejectsBatch(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{{
		Action: "product.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorNamespacePath},
	}}
	provider := &selfReviewProductDisclosureProvider{selfContractProvider: base}
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	seedSelfReviewProduct(t, root, "visible")
	seedSelfReviewProduct(t, root, "hidden")
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	data, errs := selfReviewGraphQLRequest(t, root, principal, []any{
		selfReviewProductPath("shop", "hidden"), selfReviewProductPath("shop", "visible"),
		selfReviewProductPath("shop", "absent"), selfReviewProductPath("shop", "visible"),
	})
	require.Len(t, errs, 1)
	require.Equal(t, []any{"me", "selfAccessReviews"}, errs[0]["path"])
	require.Equal(t, "NOT_FOUND", errs[0]["extensions"].(map[string]any)["code"])
	require.Nil(t, data["me"])
	require.Zero(t, base.beginCalls)
}

func TestSelfReviewNamespacedHiddenAndAbsentResponsesMatch(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{
		{Action: "product.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID, auth.SelfReviewSelectorNamespacePath}},
		{Action: "product.update", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
		{Action: "clusterRole.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
	}
	root.registry = auth.NewProviderRegistry(nil, &selfReviewProductDisclosureProvider{selfContractProvider: base}, directory)
	hiddenID := seedSelfReviewProduct(t, root, "hidden")
	visibleID := seedSelfReviewProduct(t, root, "visible")
	absentID := mustEncodeNodeID("Product", uuid.NewString())
	var clusterID string
	for _, resource := range root.rbacBuiltinsResources {
		if resource.Kind == rbac.ClusterRole && resource.Metadata.Name == "view" {
			clusterID = mustEncodeNodeID("ClusterRole", resource.Metadata.UID)
			break
		}
	}
	require.NotEmpty(t, clusterID)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}

	for _, tc := range []struct {
		name    string
		targets []map[string]any
	}{
		{"id", []map[string]any{selfReviewProductID("product.read", hiddenID), selfReviewProductID("product.read", absentID)}},
		{"update cannot bypass read", []map[string]any{selfReviewProductID("product.update", hiddenID), selfReviewProductID("product.update", absentID)}},
		{"path", []map[string]any{selfReviewProductPath("shop", "hidden"), selfReviewProductPath("shop", "absent"), selfReviewProductPath("missing-namespace", "absent")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, placement := range []string{"alone", "metadata mismatch", "before same scope", "after same scope", "before mixed scope", "after mixed scope"} {
				t.Run(placement, func(t *testing.T) {
					var wantResponse map[string]any
					for i, target := range tc.targets {
						batch := []any{target}
						switch placement {
						case "metadata mismatch":
							batch = []any{map[string]any{
								"spec": target["spec"], "metadata": map[string]any{"name": "request", "namespace": "other"},
							}}
						case "before same scope":
							batch = append(batch, selfReviewProductID("product.read", visibleID))
						case "after same scope":
							batch = append([]any{selfReviewProductID("product.read", visibleID)}, batch...)
						case "before mixed scope":
							batch = append(batch, selfReviewClusterRoleRead(clusterID))
						case "after mixed scope":
							batch = append([]any{selfReviewClusterRoleRead(clusterID)}, batch...)
						}
						response := selfReviewGraphQLResponse(t, root, principal, batch)
						data := response["data"].(map[string]any)
						errs := response["errors"].([]any)
						require.Len(t, errs, 1)
						entry := errs[0].(map[string]any)
						require.Equal(t, []any{"me", "selfAccessReviews"}, entry["path"])
						require.Equal(t, "NOT_FOUND", entry["extensions"].(map[string]any)["code"])
						require.Nil(t, data["me"])
						if i == 0 {
							wantResponse = response
						} else {
							require.Equal(t, wantResponse, response)
						}
					}
					require.Zero(t, base.beginCalls)
				})
			}
		})
	}
	data, errs := selfReviewGraphQLRequest(t, root, principal, []any{
		selfReviewProductID("product.read", visibleID), selfReviewProductPath("shop", "visible"),
	})
	require.Empty(t, errs)
	reviews := data["me"].(map[string]any)["selfAccessReviews"].([]any)
	first := reviews[0].(map[string]any)["spec"].(map[string]any)["targetRef"]
	second := reviews[1].(map[string]any)["spec"].(map[string]any)["targetRef"]
	require.Equal(t, first, second)
	require.Equal(t, 1, base.beginCalls)
}

func TestSelfReviewHiddenPathDoesNotDiscloseMixedScope(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{
		{Action: "product.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorNamespacePath}},
		{Action: "clusterRole.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
	}
	root.registry = auth.NewProviderRegistry(nil, &selfReviewProductDisclosureProvider{selfContractProvider: base}, directory)
	seedSelfReviewProduct(t, root, "hidden")
	seedSelfReviewProduct(t, root, "visible")
	var clusterID string
	for _, resource := range root.rbacBuiltinsResources {
		if resource.Kind == rbac.ClusterRole && resource.Metadata.Name == "view" {
			clusterID = mustEncodeNodeID("ClusterRole", resource.Metadata.UID)
			break
		}
	}
	require.NotEmpty(t, clusterID)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	var first map[string]any
	for _, name := range []string{"hidden", "absent"} {
		_, errs := selfReviewGraphQLRequest(t, root, principal, []any{
			selfReviewClusterRoleRead(clusterID), selfReviewProductPath("shop", name),
		})
		require.Len(t, errs, 1)
		require.Equal(t, "NOT_FOUND", errs[0]["extensions"].(map[string]any)["code"])
		if first != nil {
			require.Equal(t, first["message"], errs[0]["message"])
			require.Equal(t, first["extensions"], errs[0]["extensions"])
		}
		first = errs[0]
	}
	require.Zero(t, base.beginCalls)

	_, errs := selfReviewGraphQLRequest(t, root, principal, []any{
		selfReviewProductPath("shop", "visible"), selfReviewClusterRoleRead(clusterID),
	})
	require.Len(t, errs, 1)
	require.Equal(t, "MIXED_AUTHORIZATION_SCOPE", errs[0]["extensions"].(map[string]any)["reason"])
	require.Zero(t, base.beginCalls)

	_, errs = selfReviewGraphQLRequest(t, root, principal, []any{
		selfReviewProductPath("missing-namespace", "absent"), selfReviewProductPath("shop", "visible"),
	})
	require.Len(t, errs, 1)
	require.Equal(t, "NOT_FOUND", errs[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, []any{"me", "selfAccessReviews"}, errs[0]["path"])
	require.Zero(t, base.beginCalls)
}

func TestSelfReviewKnownScopeStillRevalidatesNamespaceAfterCapture(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{{
		Action: "product.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorNamespacePath},
	}}
	seedSelfReviewProduct(t, root, "visible")
	provider := &selfReviewProductDisclosureProvider{selfContractProvider: base}
	provider.onBegin = func() {
		namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
		require.NoError(t, err)
		oldVersion := namespace.ResourceVersion
		datastore.AdvanceNamespaceSystemVersion(namespace)
		require.NoError(t, root.store.UpdateNamespace(t.Context(), namespace, oldVersion))
	}
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	data, errs := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}, []any{
		selfReviewProductPath("shop", "visible"), selfReviewProductPath("shop", "visible"),
	})
	require.Len(t, errs, 2)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[1]["extensions"].(map[string]any)["code"])
	require.Equal(t, []any{nil, nil}, data["me"].(map[string]any)["selfAccessReviews"])
	require.Equal(t, 1, base.beginCalls)
}

func TestSelfReviewRootNamespaceRevalidatesAfterCapture(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{{
		Action: "product.list", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorInNamespace},
	}}
	provider := &selfReviewProductDisclosureProvider{selfContractProvider: base}
	provider.onBegin = func() {
		namespace, err := root.store.GetNamespaceByName(t.Context(), SystemRepositoryName)
		require.NoError(t, err)
		oldVersion := namespace.ResourceVersion
		datastore.AdvanceNamespaceSystemVersion(namespace)
		require.NoError(t, root.store.UpdateNamespace(t.Context(), namespace, oldVersion))
	}
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	input := map[string]any{"spec": map[string]any{"action": "product.list",
		"target": map[string]any{"inNamespace": map[string]any{"name": SystemRepositoryName}}}}
	data, errs := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}, []any{input})
	require.Len(t, errs, 1)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, []any{nil}, data["me"].(map[string]any)["selfAccessReviews"])
}

type selfReviewChangedRootStore struct {
	datastore.Datastore
	change string
	done   bool
}

func (s *selfReviewChangedRootStore) GetNamespace(ctx context.Context, uid string) (*datastore.Namespace, error) {
	namespace, err := s.Datastore.GetNamespace(ctx, uid)
	if err == nil && namespace != nil && namespace.Name == SystemRepositoryName {
		if s.change == "version" && !s.done {
			s.done = true
			version := namespace.ResourceVersion
			datastore.AdvanceNamespaceSystemVersion(namespace)
			if err := s.Datastore.UpdateNamespace(ctx, namespace, version); err != nil {
				return nil, err
			}
			return s.Datastore.GetNamespace(ctx, uid)
		}
		copy := *namespace
		if s.change == "uid" {
			copy.UID = uuid.NewString()
		}
		return &copy, nil
	}
	return namespace, err
}

func TestOPASelfReviewMatchesOperationBoundPolicySnapshot(t *testing.T) {
	root, _, directory, _ := selfContractFixture(t)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	capture := root.rbacValidator.Capture
	capture.Registry = auth.NewProviderRegistry(nil, provider, directory)
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	provider.ConfigureSelfAccessReview(capture, nil)

	// Observe the ordinary call without replacing its evaluator; self-review
	// captures the same OPA provider through its existing authoritative registry.
	observed := &selfReviewObservedOperationProvider{Provider: provider}
	root.registry = auth.NewProviderRegistry(nil, observed, directory)
	namespace, err := root.store.GetNamespaceByName(t.Context(), SystemRepositoryName)
	require.NoError(t, err)
	uid := uuid.NewString()
	require.NoError(t, root.store.CreateProduct(t.Context(), &datastore.Product{
		UID: uid, Namespace: namespace.Name, Name: "policy-parity-product", ResourceVersion: "1",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", CreationTimestamp: time.Now().UTC(),
	}))
	id := mustEncodeNodeID(nodeKindProduct, uid)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	guard := security.NewAuthorizeWithStore(root.registry, root.store, zap.NewNop())
	server.AroundOperations(guard.GraphQLAuthorizer)
	server.AroundFields(guard.GraphQLFieldAuthorizer)
	server.AroundResponses(guard.GraphQLResponseAuthorizer)
	payload, err := json.Marshal(map[string]any{
		"query":     `query($id:ID!){ product(by:{id:$id}) { id } }`,
		"variables": map[string]any{"id": id},
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(auth.ContextWithPrincipal(request.Context(),
		selfReviewIngress(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"})))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	var operation map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &operation))
	require.NotContains(t, operation, "errors", response.Body.String())
	require.Equal(t, id, operation["data"].(map[string]any)["product"].(map[string]any)["id"])
	require.NotNil(t, observed.principal)
	require.Equal(t, "alice", observed.principal.Subject)
	require.Contains(t, observed.principal.Groups, "system:group:directory-readers")
	require.Equal(t, "product.read", observed.action)
	require.Equal(t, "policy-parity-product", observed.resource.Name)
	require.Equal(t, auth.OutcomeAllow, observed.decision.Outcome)
	require.NotNil(t, observed.decision.AuthorizationSnapshot)
	require.True(t, observed.decision.AuthorizationSnapshot.Loaded)
	require.NotEmpty(t, observed.decision.PolicyDigest)

	evaluation, err := provider.BeginSelfAccessReview(t.Context(), observed.principal, auth.SelfReviewScope{
		NamespaceUID: namespace.UID, NamespaceVersion: namespace.ResourceVersion, NamespaceIsRoot: true,
	}, []auth.SelfReviewCheck{{
		Action: observed.action, Selector: auth.SelfReviewSelectorID, Resource: observed.resource,
	}})
	require.NoError(t, err)
	defer evaluation.Close()
	evidence, err := evaluation.Authorize(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, observed.decision.Outcome, evidence.Decision.Outcome)
	require.Equal(t, observed.decision.PolicyDigest, evidence.Decision.PolicyDigest)
	require.Equal(t, observed.decision.AuthorizationSnapshot, evidence.Decision.AuthorizationSnapshot)
	require.Equal(t, observed.decision.AuthorizationSnapshot.CatalogDigest, evidence.CatalogDigest)
	require.Equal(t, observed.decision.AuthorizationSnapshot.BuiltinDigest, evidence.BuiltinDigest)
	require.Len(t, evidence.Revisions, 1)
	tier := observed.decision.AuthorizationSnapshot.Tiers[0]
	require.Equal(t, tier.TierID, evidence.Revisions[0].TierID)
	require.Equal(t, strconv.FormatUint(tier.Revision, 10), evidence.Revisions[0].TierRevision)
	require.Equal(t, tier.GitRevision, evidence.Revisions[0].GitRevision)
	require.Equal(t, namespace.UID, evidence.Revisions[0].NamespaceUID)
}

func TestOPARootProductReviewMatchesOperation(t *testing.T) {
	root, _, directory, _ := selfContractFixture(t)
	_, roleErrors := rbacMutationRequest(t, root, "Create", "Role", map[string]any{
		"metadata": map[string]any{"name": "root-reader", "namespace": SystemRepositoryName},
		"spec": map[string]any{"rules": []any{map[string]any{
			"resources": []string{"product"}, "verbs": []string{"read"},
		}}},
	})
	require.NotEmpty(t, roleErrors, "the owning RBAC store does not support namespaced roles in the root tier")
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	core, logs := observer.New(zapcore.InfoLevel)
	registry := auth.NewProviderRegistry(nil, auth.NewDecisionLogger(provider, zap.New(core)), directory)
	capture := root.rbacValidator.Capture
	capture.Registry = registry
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	provider.ConfigureSelfAccessReview(capture, nil)
	root.registry = registry
	rootNamespace, err := root.store.GetNamespaceByName(t.Context(), SystemRepositoryName)
	require.NoError(t, err)
	uid := uuid.NewString()
	require.NoError(t, root.store.CreateProduct(t.Context(), &datastore.Product{
		UID: uid, Namespace: SystemRepositoryName, Name: "root-product", ResourceVersion: "1",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", CreationTimestamp: time.Now().UTC(),
	}))
	id := mustEncodeNodeID("Product", uid)
	alice := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	data, errs := selfReviewGraphQLRequest(t, root, alice, []any{
		selfReviewProductID("product.read", id), selfReviewProductPath(SystemRepositoryName, "root-product"),
	})
	require.Empty(t, errs)
	reviews := data["me"].(map[string]any)["selfAccessReviews"].([]any)
	first, second := reviews[0].(map[string]any), reviews[1].(map[string]any)
	require.Equal(t, first["spec"], second["spec"])
	for _, review := range []map[string]any{first, second} {
		resolved := review["status"].(map[string]any)["resolved"].(map[string]any)
		require.Equal(t, true, resolved["allowed"])
		revisions := resolved["revisions"].([]any)
		require.Len(t, revisions, 1)
		require.Equal(t, rbac.ClusterTierID, revisions[0].(map[string]any)["tierID"])
		require.Equal(t, rootNamespace.UID, revisions[0].(map[string]any)["namespaceUID"])
	}

	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	guard := security.NewAuthorizeWithStore(registry, root.store, zap.NewNop())
	server.AroundOperations(guard.GraphQLAuthorizer)
	server.AroundFields(guard.GraphQLFieldAuthorizer)
	server.AroundResponses(guard.GraphQLResponseAuthorizer)
	for _, query := range []string{
		`query($id:ID!){ product(by:{id:$id}) { id } }`,
		`query { product(by:{namespacePath:{namespace:"gitstore-system",name:"root-product"}}) { id } }`,
	} {
		logs.TakeAll()
		payload, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"id": id}})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.ContextWithPrincipal(req.Context(), selfReviewIngress(t, root, alice)))
		response := httptest.NewRecorder()
		server.ServeHTTP(response, req)
		var operation map[string]any
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &operation))
		require.NotContains(t, operation, "errors", response.Body.String())
		require.Equal(t, id, operation["data"].(map[string]any)["product"].(map[string]any)["id"])
		found := false
		for _, entry := range logs.TakeAll() {
			fields := entry.ContextMap()
			if fields["action"] == "product.read" && fields["resource_name"] == "root-product" {
				found = true
				require.Equal(t, "allow", fields["outcome"])
			}
		}
		require.True(t, found)
	}

	rolePath := map[string]any{"spec": map[string]any{
		"action": "role.read", "target": map[string]any{"namespacePath": map[string]any{
			"namespace": SystemRepositoryName, "name": "root-reader",
		}},
	}}
	_, errs = selfReviewGraphQLRequest(t, root, alice, []any{rolePath})
	require.Len(t, errs, 1)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[0]["extensions"].(map[string]any)["code"])

	bob := &auth.Principal{Subject: "bob", AuthMethod: "static-users"}
	for _, targets := range [][]map[string]any{
		{selfReviewProductID("product.read", id), selfReviewProductID("product.read", mustEncodeNodeID("Product", uuid.NewString()))},
		{selfReviewProductPath(SystemRepositoryName, "root-product"), selfReviewProductPath(SystemRepositoryName, "absent")},
	} {
		var firstResponse map[string]any
		for _, target := range targets {
			result := selfReviewGraphQLResponse(t, root, bob, []any{target})
			entries := result["errors"].([]any)
			require.Len(t, entries, 1)
			require.Equal(t, "NOT_FOUND", entries[0].(map[string]any)["extensions"].(map[string]any)["code"])
			if firstResponse == nil {
				firstResponse = result
			} else {
				require.Equal(t, firstResponse, result)
			}
		}
	}

	shopID := seedSelfReviewProduct(t, root, "shop-product")
	_, errs = selfReviewGraphQLRequest(t, root, alice, []any{
		selfReviewProductID("product.read", id), selfReviewProductID("product.read", shopID),
	})
	require.Len(t, errs, 1)
	require.Equal(t, "MIXED_AUTHORIZATION_SCOPE", errs[0]["extensions"].(map[string]any)["reason"])
	var hiddenBatch map[string]any
	for _, rootTarget := range []map[string]any{
		selfReviewProductPath(SystemRepositoryName, "root-product"),
		selfReviewProductPath(SystemRepositoryName, "absent"),
	} {
		result := selfReviewGraphQLResponse(t, root, bob, []any{
			rootTarget, selfReviewProductID("product.read", shopID),
		})
		entries := result["errors"].([]any)
		require.Len(t, entries, 1)
		require.Equal(t, "NOT_FOUND", entries[0].(map[string]any)["extensions"].(map[string]any)["code"])
		if hiddenBatch == nil {
			hiddenBatch = result
		} else {
			require.Equal(t, hiddenBatch, result)
		}
	}

	for _, change := range []string{"uid", "version"} {
		t.Run(change, func(t *testing.T) {
			original := root.store
			store := &selfReviewChangedRootStore{Datastore: original, change: change}
			root.store, root.service.store = store, store
			defer func() { root.store, root.service.store = original, original }()
			data, errs := selfReviewGraphQLRequest(t, root, alice, []any{
				selfReviewProductID("product.read", id), selfReviewProductPath(SystemRepositoryName, "root-product"),
			})
			require.Len(t, errs, 2)
			for _, entry := range errs {
				require.Equal(t, "AUTHORIZATION_UNAVAILABLE", entry["extensions"].(map[string]any)["code"])
			}
			require.Equal(t, []any{nil, nil}, data["me"].(map[string]any)["selfAccessReviews"])
		})
	}
}

type selfReviewMovingProductStore struct {
	datastore.Datastore
	moved bool
}

func (s *selfReviewMovingProductStore) GetProduct(ctx context.Context, uid string) (*datastore.Product, error) {
	product, err := s.Datastore.GetProduct(ctx, uid)
	if err == nil && product != nil && s.moved {
		copy := *product
		copy.Namespace = "other"
		return &copy, nil
	}
	return product, err
}

func TestSelfReviewRevalidatesTargetScopeAfterCapture(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{{
		Action: "product.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID},
	}}
	id := seedSelfReviewProduct(t, root, "visible")
	store := &selfReviewMovingProductStore{Datastore: root.store}
	root.store, root.service.store = store, store
	provider := &selfReviewProductDisclosureProvider{selfContractProvider: base}
	provider.onBegin = func() { store.moved = true }
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	data, errs := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}, []any{
		selfReviewProductID("product.read", id),
	})
	require.Len(t, errs, 1)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, []any{"me", "selfAccessReviews", float64(0)}, errs[0]["path"])
	require.Equal(t, []any{nil}, data["me"].(map[string]any)["selfAccessReviews"])
	require.Equal(t, 1, base.beginCalls)
}

type selfReviewProductFailureStore struct{ datastore.Datastore }

func (s *selfReviewProductFailureStore) GetProductByName(context.Context, string, string) (*datastore.Product, error) {
	return nil, errors.New("backend unavailable")
}

func TestSelfReviewNamespacePathBackendFailureRejectsBatch(t *testing.T) {
	root, base, _, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{{
		Action: "product.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorNamespacePath},
	}}
	store := &selfReviewProductFailureStore{root.store}
	root.store, root.service.store = store, store
	_, errs := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}, []any{
		selfReviewProductPath("shop", "anything"),
	})
	require.Len(t, errs, 1)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, []any{"me", "selfAccessReviews"}, errs[0]["path"])
	require.Zero(t, base.beginCalls)
}

func (p *selfReviewDisclosureDenyProvider) Authorize(_ context.Context, _ *auth.Principal, action string, _ auth.ResourceContext) (auth.Decision, error) {
	if action == "clusterRole.read" {
		return auth.Deny(p.Name(), "private"), nil
	}
	return auth.Allow(p.Name(), "allowed"), nil
}

func TestSelfReviewDoesNotDiscloseInaccessibleOrAbsentTargets(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	base := configureSelfReviewTestProvider(t, root, []auth.SelfAccessReviewCapability{{
		Action: "clusterRole.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID},
	}})
	root.registry = auth.NewProviderRegistry(nil, &selfReviewDisclosureDenyProvider{base}, &selfReviewTestDirectory{})
	var existing string
	for _, resource := range root.rbacBuiltinsResources {
		if resource.Kind == rbac.ClusterRole && resource.Metadata.Name == "view" {
			existing = resource.Metadata.UID
			break
		}
	}
	require.NotEmpty(t, existing)
	presentID, err := EncodeNodeID("ClusterRole", existing)
	require.NoError(t, err)
	absentID, err := EncodeNodeID("ClusterRole", "00000000-0000-4000-8000-000000000000")
	require.NoError(t, err)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	_, hiddenErrors := selfReviewGraphQLRequest(t, root, principal, []any{selfReviewClusterRoleRead(presentID)})
	_, absentErrors := selfReviewGraphQLRequest(t, root, principal, []any{selfReviewClusterRoleRead(absentID)})
	require.Len(t, hiddenErrors, 1)
	require.Len(t, absentErrors, 1)
	require.Equal(t, "NOT_FOUND", hiddenErrors[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, hiddenErrors[0]["message"], absentErrors[0]["message"])
	require.Equal(t, hiddenErrors[0]["extensions"], absentErrors[0]["extensions"])
	require.Zero(t, base.reviewCalls)
	require.Zero(t, base.pinCalls)
}

func TestOPASelectedProviderCapturesAndEvaluatesSelfReview(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	registry := auth.NewProviderRegistry(nil, provider, nil)
	capture := root.rbacValidator.Capture
	capture.Registry = registry
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion,
		Active:           snapshot.Origin.Active, State: snapshot.State, CatalogDigest: snapshot.CatalogDigest,
		BuiltinDigest: snapshot.BuiltinDigest, ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	provider.ConfigureSelfAccessReview(capture, nil)
	checks := []auth.SelfReviewCheck{{
		Action: "clusterRole.read", Selector: auth.SelfReviewSelectorID,
		Resource: auth.ResourceContext{Kind: "clusterRole", Name: "view"},
	}}
	evaluation, err := provider.BeginSelfAccessReview(t.Context(), &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}, auth.SelfReviewScope{}, checks)
	require.NoError(t, err)
	defer evaluation.Close()
	evidence, err := evaluation.Authorize(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, evidence.Decision.Outcome)
	require.NotEmpty(t, evidence.CatalogDigest)
	require.NotEmpty(t, evidence.BuiltinDigest)
	require.Len(t, evidence.Revisions, 1)
	evaluation.Close()
	namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	_, err = provider.BeginSelfAccessReview(t.Context(), &auth.Principal{
		Subject: "alice", AuthMethod: "static-users",
	}, auth.SelfReviewScope{NamespaceUID: namespace.UID, NamespaceVersion: "changed"}, []auth.SelfReviewCheck{{
		Action: "role.read", Selector: auth.SelfReviewSelectorID,
		Resource: auth.ResourceContext{Kind: "role", Name: "reader", Attrs: map[string]any{"namespace": "shop"}},
	}})
	require.Error(t, err)
	checks[0].Action = "clusterRole.update"
	_, err = provider.BeginSelfAccessReview(t.Context(), &auth.Principal{
		Subject: "alice", AuthMethod: "static-users",
	}, auth.SelfReviewScope{}, checks)
	require.ErrorIs(t, err, auth.ErrNotSupported)
}

func TestOPACreateReviewUsesPinnedContextProof(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	registry := auth.NewProviderRegistry(nil, provider, nil)
	capture := root.rbacValidator.Capture
	capture.Registry = registry
	provider.ConfigureSelfAccessReview(capture, nil)
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	servingTier := auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest,
	}
	require.NoError(t, provider.PublishTier(t.Context(), servingTier))
	namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	require.Empty(t, namespace.EffectiveOwnerSub())
	alice := &auth.Principal{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"}}
	bob := &auth.Principal{Subject: "bob", Username: "bob", ProfileKind: auth.ProfileStaff,
		AuthMethod: "static-users", Groups: []string{"system:authenticated"}}
	serving, err := provider.Authorize(t.Context(), alice, "namespace.create", security.NamespaceAuthorizationResource(nil))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeDeny, serving.Outcome)
	for _, tc := range []struct {
		name  string
		scope auth.SelfReviewScope
		check auth.SelfReviewCheck
		facts []auth.ResourceContext
	}{
		{"namespace", auth.SelfReviewScope{}, auth.SelfReviewCheck{
			Action: "namespace.create", Selector: auth.SelfReviewSelectorOmitted,
			Resource: security.NamespaceAuthorizationResource(nil),
		}, []auth.ResourceContext{
			{Kind: "namespace", Name: "bob", OwnerSub: "bob", Attrs: map[string]any{"tier": "USER"}},
			{Kind: "namespace", Name: "other", OwnerSub: "", Attrs: map[string]any{"tier": "ORGANIZATION"}},
		}},
		{"product", auth.SelfReviewScope{NamespaceUID: namespace.UID, NamespaceVersion: namespace.ResourceVersion}, auth.SelfReviewCheck{
			Action: "product.create", Selector: auth.SelfReviewSelectorInNamespace,
			Resource: security.ProductAuthorizationResource("", namespace.Name, namespace.EffectiveOwnerSub()),
		}, []auth.ResourceContext{
			security.ProductAuthorizationResource("one", namespace.Name, ""),
			security.ProductAuthorizationResource("two", namespace.Name, "someone"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The serving tier omits Alice's cluster binding.
			evaluation, err := provider.BeginSelfAccessReview(t.Context(), alice, tc.scope, []auth.SelfReviewCheck{tc.check, tc.check})
			require.NoError(t, err)
			defer evaluation.Close()
			first, err := evaluation.Authorize(t.Context(), 0)
			require.NoError(t, err)
			provider.InvalidateTier(rbac.ClusterTierID)
			second, err := evaluation.Authorize(t.Context(), 1)
			require.NoError(t, err)
			require.NoError(t, provider.PublishTier(t.Context(), servingTier))
			require.Equal(t, auth.OutcomeAllow, first.Decision.Outcome)
			require.Equal(t, first.Revisions, second.Revisions)
			require.Equal(t, first.Decision.PolicyDigest, second.Decision.PolicyDigest)
			validation, err := capture.Begin(t.Context(), alice, tc.scope.NamespaceUID)
			require.NoError(t, err)
			defer validation.Close()
			for _, fact := range tc.facts {
				decision, err := validation.Authorize(t.Context(), tc.check.Action, fact)
				require.NoError(t, err)
				require.Equal(t, first.Decision.Outcome, decision.Outcome)
			}
			validation.Close()
			evaluation.Close()
			limited, err := provider.BeginSelfAccessReview(t.Context(), bob, tc.scope, []auth.SelfReviewCheck{tc.check})
			require.NoError(t, err)
			defer limited.Close()
			limitedEvidence, err := limited.Authorize(t.Context(), 0)
			require.NoError(t, err)
			require.Equal(t, auth.OutcomeDeny, limitedEvidence.Decision.Outcome)
			limitedValidation, err := capture.Begin(t.Context(), bob, tc.scope.NamespaceUID)
			require.NoError(t, err)
			for _, fact := range tc.facts {
				actual, err := limitedValidation.Authorize(t.Context(), tc.check.Action, fact)
				require.NoError(t, err)
				require.Equal(t, limitedEvidence.Decision.Outcome, actual.Outcome)
			}
			limitedValidation.Close()
			limited.Close()
			master, err := provider.BeginSelfAccessReview(t.Context(),
				&auth.Principal{Subject: "operator", AuthMethod: "static-users", Groups: []string{"system:masters"}},
				tc.scope, []auth.SelfReviewCheck{tc.check})
			require.NoError(t, err)
			defer master.Close()
			masterEvidence, err := master.Authorize(t.Context(), 0)
			require.NoError(t, err)
			require.Equal(t, auth.OutcomeAllow, masterEvidence.Decision.Outcome)
		})
	}
}

func TestCreateReviewCannotFallbackWithoutPinnedProof(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	capture := root.rbacValidator.Capture
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	capture.Registry = auth.NewProviderRegistry(nil, &selfReviewNoCoverageProvider{provider}, nil)
	evaluation, err := rbac.BeginSelfReview(t.Context(), capture, nil,
		&auth.Principal{Subject: "alice", AuthMethod: "static-users"}, auth.SelfReviewScope{},
		[]auth.SelfReviewCheck{{Action: "namespace.create", Selector: auth.SelfReviewSelectorOmitted, Resource: security.NamespaceAuthorizationResource(nil)}})
	require.NoError(t, err)
	defer evaluation.Close()
	evidence, err := evaluation.Authorize(t.Context(), 0)
	require.ErrorIs(t, err, auth.ErrNotSupported)
	require.Empty(t, evidence.Revisions)
}

func TestCreateReviewRejectsMismatchedProofSnapshot(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	capture := root.rbacValidator.Capture
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	capture.Registry = auth.NewProviderRegistry(nil, &selfReviewMismatchProvider{provider}, nil)
	evaluation, err := rbac.BeginSelfReview(t.Context(), capture, nil,
		&auth.Principal{Subject: "alice", AuthMethod: "static-users"}, auth.SelfReviewScope{},
		[]auth.SelfReviewCheck{{Action: "namespace.create", Selector: auth.SelfReviewSelectorOmitted, Resource: security.NamespaceAuthorizationResource(nil)}})
	require.NoError(t, err)
	defer evaluation.Close()
	evidence, err := evaluation.Authorize(t.Context(), 0)
	require.ErrorIs(t, err, rbac.ErrUnavailable)
	require.Empty(t, evidence.Revisions)
}

func TestOPAProductCreateReviewWithNamespaceRole(t *testing.T) {
	root, _, store := newRBACResourceFixture(t)
	namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	_, errs := rbacMutationRequest(t, root, "Create", "Role", map[string]any{
		"metadata": map[string]any{"name": "product-creator", "namespace": "shop"},
		"spec":     map[string]any{"rules": []any{map[string]any{"resources": []string{"product"}, "verbs": []string{"create"}}}},
	})
	require.Empty(t, errs)
	_, errs = rbacMutationRequest(t, root, "Create", "RoleBinding", map[string]any{
		"metadata": map[string]any{"name": "product-creator", "namespace": "shop"},
		"spec": map[string]any{"roleRef": map[string]any{"kind": "ROLE", "name": "product-creator"},
			"subjects": []any{map[string]any{"kind": "USER", "name": "bob"}}},
	})
	require.Empty(t, errs)
	key := rbac.ResourceKey{TierID: namespace.UID, Kind: rbac.RoleBinding, Name: "product-creator"}
	binding, err := store.GetRBAC(t.Context(), key)
	require.NoError(t, err)
	builtins, err := rbac.ReleaseBuiltins()
	require.NoError(t, err)
	_, err = (rbac.References{Store: store, Builtins: builtins}).Resolve(t.Context(), key, binding.Metadata.UID, binding.Metadata.ResourceVersion)
	require.NoError(t, err)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	registry := auth.NewProviderRegistry(nil, provider, nil)
	capture := root.rbacValidator.Capture
	capture.Registry = registry
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	provider.ConfigureSelfAccessReview(capture, nil)
	principal := &auth.Principal{Subject: "bob", AuthMethod: "static-users"}
	scope := auth.SelfReviewScope{NamespaceUID: namespace.UID, NamespaceVersion: namespace.ResourceVersion}
	check := auth.SelfReviewCheck{Action: "product.create", Selector: auth.SelfReviewSelectorInNamespace,
		Resource: security.ProductAuthorizationResource("", namespace.Name, namespace.EffectiveOwnerSub())}
	evaluation, err := provider.BeginSelfAccessReview(t.Context(), principal, scope, []auth.SelfReviewCheck{check})
	require.NoError(t, err)
	defer evaluation.Close()
	evidence, err := evaluation.Authorize(t.Context(), 0)
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, evidence.Decision.Outcome)
	require.Len(t, evidence.Revisions, 2)
	validation, err := capture.Begin(t.Context(), principal, scope.NamespaceUID)
	require.NoError(t, err)
	defer validation.Close()
	decision, err := validation.Authorize(t.Context(), check.Action, security.ProductAuthorizationResource("actual-name", namespace.Name, ""))
	require.NoError(t, err)
	require.Equal(t, evidence.Decision.Outcome, decision.Outcome)
}

func TestOPACreateReviewGraphQLResults(t *testing.T) {
	root, _, directory, _ := selfContractFixture(t)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	core, logs := observer.New(zapcore.InfoLevel)
	selected := auth.NewDecisionLogger(provider, zap.New(core))
	registry := auth.NewProviderRegistry(nil, selected, directory)
	capture := root.rbacValidator.Capture
	capture.Registry = registry
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	snapshot, err = capture.Reader.Read(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		Namespace: snapshot.Origin.Namespace, NamespaceVersion: snapshot.Origin.NamespaceVersion,
		Active: snapshot.Origin.Active, State: snapshot.State, CatalogDigest: snapshot.CatalogDigest,
		BuiltinDigest: snapshot.BuiltinDigest, ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	provider.ConfigureSelfAccessReview(capture, nil)
	root.registry = registry
	alice := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	for _, tc := range []struct {
		review map[string]any
		action string
		query  string
	}{
		{map[string]any{"spec": map[string]any{"action": "namespace.create"}}, "namespace.create",
			`mutation { createNamespace(input: {metadata:{name:"future"},spec:{tier:ORGANIZATION}}) { namespace { id } } }`},
		{map[string]any{"spec": map[string]any{"action": "product.create", "target": map[string]any{"inNamespace": map[string]any{"name": "shop"}}}}, "product.create",
			`mutation { createProduct(input: {metadata:{name:"future",namespace:"shop"},spec:{title:"Future"}}) { product { id } } }`},
	} {
		data, errs := selfReviewGraphQLRequest(t, root, alice, []any{tc.review})
		require.Empty(t, errs)
		result := data["me"].(map[string]any)["selfAccessReviews"].([]any)[0].(map[string]any)
		status := result["status"].(map[string]any)["resolved"].(map[string]any)
		require.Equal(t, true, status["allowed"])
		require.Equal(t, "self-access review evaluated", status["reason"])
		require.Equal(t, false, status["hypothetical"])
		require.NotEmpty(t, status["revisions"])
		logs.TakeAll()
		payload, err := json.Marshal(map[string]any{"query": tc.query})
		require.NoError(t, err)
		server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
		guard := security.NewAuthorizeWithStore(registry, root.store, zap.NewNop())
		server.AroundOperations(guard.GraphQLAuthorizer)
		server.AroundFields(guard.GraphQLFieldAuthorizer)
		server.AroundResponses(guard.GraphQLResponseAuthorizer)
		req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(auth.ContextWithPrincipal(req.Context(), selfReviewIngress(t, root, alice)))
		server.ServeHTTP(httptest.NewRecorder(), req)
		matched := false
		for _, entry := range logs.TakeAll() {
			fields := entry.ContextMap()
			if fields["action"] == tc.action {
				matched = true
				require.Equal(t, "allow", fields["outcome"])
				require.Equal(t, "future", fields["resource_name"])
			}
		}
		require.True(t, matched, "actual mutation must execute its authorization check")
	}
	bob := &auth.Principal{Subject: "bob", AuthMethod: "static-users"}
	data, errs := selfReviewGraphQLRequest(t, root, bob, []any{map[string]any{"spec": map[string]any{"action": "namespace.create"}}})
	require.Len(t, errs, 1)
	require.Equal(t, "REVIEW_CONTEXT_REQUIRED", errs[0]["extensions"].(map[string]any)["diagnostics"].([]any)[0].(map[string]any)["reason"])
	require.Equal(t, []any{nil}, data["me"].(map[string]any)["selfAccessReviews"])
}

func TestSelfReviewCreateContextUsesSelectedProviderCapability(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	opaProvider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(opaProvider.Close)
	opaProvider.ConfigureSelfAccessReview(rbac.ValidationCapture{Registry: auth.NewProviderRegistry(nil, opaProvider, nil)}, nil)
	base.capabilities = opaProvider.SelfAccessReviewCapabilities()
	for i := range base.capabilities {
		if base.capabilities[i].Action == "namespace.create" || base.capabilities[i].Action == "product.create" {
			base.capabilities[i].ContextRequired = true
		}
	}
	root.registry = auth.NewProviderRegistry(nil, base, directory)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	namespaceCreate := map[string]any{"spec": map[string]any{"action": "namespace.create"}}
	productCreate := func(name string) map[string]any {
		return map[string]any{"spec": map[string]any{"action": "product.create", "target": map[string]any{
			"inNamespace": map[string]any{"name": name},
		}}}
	}
	for _, review := range []map[string]any{namespaceCreate, productCreate("shop")} {
		data, errs := selfReviewGraphQLRequest(t, root, principal, []any{review})
		require.Len(t, errs, 1)
		extensions := errs[0]["extensions"].(map[string]any)
		require.Equal(t, "UNSUPPORTED_CAPABILITY", extensions["code"])
		require.Equal(t, "REVIEW_CONTEXT_REQUIRED", extensions["diagnostics"].([]any)[0].(map[string]any)["reason"])
		require.Equal(t, []any{"me", "selfAccessReviews", float64(0)}, errs[0]["path"])
		require.Equal(t, []any{nil}, data["me"].(map[string]any)["selfAccessReviews"])
	}
	require.Zero(t, base.beginCalls)
	require.Zero(t, base.pinCalls)

	_, errs := selfReviewGraphQLRequest(t, root, principal, []any{namespaceCreate, productCreate("shop")})
	require.Len(t, errs, 1)
	require.Equal(t, "MIXED_AUTHORIZATION_SCOPE", errs[0]["extensions"].(map[string]any)["reason"])
	require.Zero(t, base.beginCalls)
	badMetadata := productCreate("shop")
	badMetadata["metadata"] = map[string]any{"name": "request", "namespace": "other"}
	_, errs = selfReviewGraphQLRequest(t, root, principal, []any{badMetadata})
	require.Len(t, errs, 1)
	require.Equal(t, "BAD_USER_INPUT", errs[0]["extensions"].(map[string]any)["code"])
	require.Zero(t, base.beginCalls)
	_, errs = selfReviewGraphQLRequest(t, root, principal, []any{productCreate("missing-namespace")})
	require.Len(t, errs, 1)
	require.Equal(t, "NOT_FOUND", errs[0]["extensions"].(map[string]any)["code"])
	missing := errs[0]
	root.registry = auth.NewProviderRegistry(nil, &selfReviewNamespaceDenyProvider{base}, directory)
	_, errs = selfReviewGraphQLRequest(t, root, principal, []any{productCreate("shop")})
	require.Len(t, errs, 1)
	require.Equal(t, missing["message"], errs[0]["message"])
	require.Equal(t, missing["extensions"], errs[0]["extensions"])
	_, errs = selfReviewGraphQLRequest(t, root, principal, []any{namespaceCreate, productCreate("shop")})
	require.Len(t, errs, 1)
	require.Equal(t, "NOT_FOUND", errs[0]["extensions"].(map[string]any)["code"])
	require.Zero(t, base.beginCalls)

	root.registry = auth.NewProviderRegistry(nil, base, directory)
	base.capabilities = nil
	_, errs = selfReviewGraphQLRequest(t, root, principal, []any{namespaceCreate})
	require.Equal(t, "SELF_ACCESS_REVIEW_UNSUPPORTED", errs[0]["extensions"].(map[string]any)["diagnostics"].([]any)[0].(map[string]any)["reason"])
	require.Zero(t, base.beginCalls)
}

func TestOPASelectedProviderCreateWithoutCapture(t *testing.T) {
	root, _, directory, _ := selfContractFixture(t)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	registry := auth.NewProviderRegistry(nil, provider, directory)
	provider.ConfigureSelfAccessReview(rbac.ValidationCapture{Registry: registry}, nil)
	root.registry = registry
	data, errs := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"},
		[]any{map[string]any{"spec": map[string]any{"action": "namespace.create"}}})
	require.Len(t, errs, 1)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[0]["extensions"].(map[string]any)["code"])
	require.Nil(t, data["me"])

	snapshot, err := root.rbacValidator.Capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion,
		Active:           snapshot.Origin.Active, State: snapshot.State, CatalogDigest: snapshot.CatalogDigest,
		BuiltinDigest: snapshot.BuiltinDigest, ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	data, errs = selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"},
		[]any{map[string]any{"spec": map[string]any{"action": "product.create", "target": map[string]any{
			"inNamespace": map[string]any{"name": "shop"},
		}}}})
	require.Len(t, errs, 1)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", errs[0]["extensions"].(map[string]any)["code"])
	require.Nil(t, data["me"])
}

func TestSelfReviewCreateCanBeEvaluatedByAnotherProvider(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{{
		Action: "namespace.create", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorOmitted},
	}}
	root.registry = auth.NewProviderRegistry(nil, base, directory)
	data, errs := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"},
		[]any{map[string]any{"spec": map[string]any{"action": "namespace.create"}}})
	require.Empty(t, errs)
	require.True(t, data["me"].(map[string]any)["selfAccessReviews"].([]any)[0].(map[string]any)["status"].(map[string]any)["resolved"].(map[string]any)["allowed"].(bool))
	require.Equal(t, 1, base.beginCalls)
}

func TestSelfReviewContextRequiredSharesScopeButNotCapture(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = append(base.capabilities, auth.SelfAccessReviewCapability{
		Action: "product.create", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorInNamespace}, ContextRequired: true,
	})
	provider := &selfReviewProductDisclosureProvider{selfContractProvider: base}
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	data, errs := selfReviewGraphQLRequest(t, root, principal, []any{
		map[string]any{"spec": map[string]any{"action": "product.create", "target": map[string]any{"inNamespace": map[string]any{"name": "shop"}}}},
		map[string]any{"spec": map[string]any{"action": "product.list", "target": map[string]any{"inNamespace": map[string]any{"name": "shop"}}}},
	})
	require.Len(t, errs, 1)
	require.Equal(t, []any{"me", "selfAccessReviews", float64(0)}, errs[0]["path"])
	require.Equal(t, "REVIEW_CONTEXT_REQUIRED", errs[0]["extensions"].(map[string]any)["diagnostics"].([]any)[0].(map[string]any)["reason"])
	reviews := data["me"].(map[string]any)["selfAccessReviews"].([]any)
	require.Nil(t, reviews[0])
	require.NotNil(t, reviews[1])
	require.Len(t, provider.checks, 1)
	require.Equal(t, "product.list", provider.checks[0].Action)
	require.Equal(t, 1, base.beginCalls)
	namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	require.Equal(t, namespace.UID, provider.scope.NamespaceUID)
}

func TestSelfReviewUsesSelectedProviderDecisionWithoutRBACFallback(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	provider := &authoritativeDenyProvider{selfContractProvider: base}
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	root.rbacValidator = nil
	ctx := auth.ContextWithPrincipal(t.Context(), selfReviewIngress(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
	results, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{selfContractInput()})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.False(t, results[0].Status.Resolved.Allowed)
	require.NotContains(t, results[0].Status.Resolved.Reason, "private policy")
	require.Contains(t, provider.principal.Groups, "system:group:directory-readers")
	require.NotEmpty(t, provider.scope.NamespaceUID)
	require.NotEmpty(t, provider.scope.NamespaceVersion)
	namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	require.Equal(t, namespace.UID, provider.scope.NamespaceUID)
	require.Equal(t, mustEncodeNodeID(nodeKindNamespace, namespace.UID), *results[0].Spec.TargetRef.UID)
	require.Len(t, provider.checks, 1)
	require.Equal(t, "product.list", provider.checks[0].Action)
	require.Greater(t, time.Until(provider.deadline), time.Duration(0))
	require.LessOrEqual(t, time.Until(provider.deadline), selfReviewTimeout)
	require.Zero(t, base.pinCalls)
}

func TestSelfReviewProductReferenceUIDIsOpaqueForIDAndNamespacePath(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	base.capabilities = []auth.SelfAccessReviewCapability{{
		Action: "product.read",
		Selectors: []auth.SelfReviewSelector{
			auth.SelfReviewSelectorID, auth.SelfReviewSelectorNamespacePath,
		},
	}}
	root.registry = auth.NewProviderRegistry(nil, &selfReviewProductDisclosureProvider{selfContractProvider: base}, directory)
	id := seedSelfReviewProduct(t, root, "visible")
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	ctx := auth.ContextWithPrincipal(t.Context(), selfReviewIngress(t, root, principal))
	product, err := root.Query().Product(ctx, model.ProductBy{ID: &id})
	require.NoError(t, err)
	require.NotNil(t, product)
	require.NotNil(t, product.Metadata)

	data, errs := selfReviewGraphQLRequest(t, root, principal, []any{
		selfReviewProductID("product.read", id), selfReviewProductPath("shop", "visible"),
	})
	require.Empty(t, errs)
	reviews := data["me"].(map[string]any)["selfAccessReviews"].([]any)
	require.Len(t, reviews, 2)
	for index, selector := range []string{"id", "namespace_path"} {
		t.Run(selector, func(t *testing.T) {
			review := reviews[index].(map[string]any)
			reference := review["spec"].(map[string]any)["targetRef"].(map[string]any)
			uid := reference["uid"].(string)
			require.Equal(t, product.ID, uid)
			require.Equal(t, product.Metadata.UID, uid)
			kind, rawUID, err := DecodeNodeID(uid)
			require.NoError(t, err)
			require.Equal(t, nodeKindProduct, kind)
			require.NotEqual(t, rawUID, uid)
		})
	}
}

func TestSelfReviewNamespaceReferenceUIDIsOpaque(t *testing.T) {
	root, _, _, _ := selfContractFixture(t)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	ctx := auth.ContextWithPrincipal(t.Context(), selfReviewIngress(t, root, principal))
	namespace, err := root.Query().Namespace(ctx, model.NamespaceBy{Name: stringPointer("shop")})
	require.NoError(t, err)
	require.NotNil(t, namespace)
	require.NotNil(t, namespace.Metadata)

	data, errs := selfReviewGraphQLRequest(t, root, principal, []any{selfContractInput()})
	require.Empty(t, errs)
	review := data["me"].(map[string]any)["selfAccessReviews"].([]any)[0].(map[string]any)
	reference := review["spec"].(map[string]any)["targetRef"].(map[string]any)
	uid := reference["uid"].(string)
	require.Equal(t, namespace.ID, uid)
	require.Equal(t, namespace.Metadata.UID, uid)
	kind, rawUID, err := DecodeNodeID(uid)
	require.NoError(t, err)
	require.Equal(t, nodeKindNamespace, kind)
	require.NotEqual(t, rawUID, uid)

	wrongKind := *namespace
	wrongKind.ID = mustEncodeNodeID(nodeKindProduct, rawUID)
	require.Nil(t, namespaceReference(&wrongKind))
}

func TestSelfReviewPreservesTrustedAuthenticationGroups(t *testing.T) {
	root, base, directory, _ := selfContractFixture(t)
	provider := &authoritativeDenyProvider{selfContractProvider: base}
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	ctx := auth.ContextWithPrincipal(t.Context(), selfReviewIngress(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users",
		Groups: []string{"system:authenticated", "system:masters", "custom", "system:group:forged"},
	}))
	results, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{selfContractInput()})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Contains(t, provider.principal.Groups, "system:group:directory-readers")
	require.Contains(t, provider.principal.Groups, "system:authenticated")
	require.Contains(t, provider.principal.Groups, "system:masters")
	require.Contains(t, provider.principal.Groups, "custom")
	require.NotContains(t, provider.principal.Groups, "system:group:forged")
}

func TestSelfReviewComparesDirectoryMembershipWithoutOrderSensitivity(t *testing.T) {
	tests := []struct {
		name        string
		initial     []string
		refreshed   []string
		wantSuccess bool
	}{
		{
			name:        "reordered identical membership",
			initial:     []string{"system:group:readers", "system:group:admins", "system:group:readers"},
			refreshed:   []string{"system:group:readers", "system:group:readers", "system:group:admins"},
			wantSuccess: true,
		},
		{
			name:      "changed membership",
			initial:   []string{"system:group:readers"},
			refreshed: []string{"system:group:admins"},
		},
		{
			name:      "changed duplicate count",
			initial:   []string{"system:group:readers", "system:group:readers"},
			refreshed: []string{"system:group:readers"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root, provider, directory, _ := selfContractFixture(t)
			root.registry = auth.NewProviderRegistry(nil, provider, &selfReviewGroupSequenceDirectory{
				selfContractDirectory: directory,
				groupLookups:          [][]string{tt.initial, tt.refreshed},
			})
			caller := selfReviewIngress(t, root, &auth.Principal{
				Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
			})
			ingressGroups := append([]string(nil), caller.Groups...)

			results, err := root.selfAccessReviews(
				auth.ContextWithPrincipal(t.Context(), caller),
				[]*model.SelfSubjectAccessReviewInput{selfContractInput()},
			)
			require.Equal(t, ingressGroups, caller.Groups, "the trusted ingress principal must not be normalized in place")
			if tt.wantSuccess {
				require.NoError(t, err)
				require.Len(t, results, 1)
				require.Equal(t, 1, provider.beginCalls)
				return
			}

			require.Error(t, err)
			var gqlErr *gqlerror.Error
			require.ErrorAs(t, err, &gqlErr)
			require.Equal(t, "AUTHORIZATION_UNAVAILABLE", gqlErr.Extensions["code"])
			require.Zero(t, provider.beginCalls, "changed directory membership must fail before evaluation")
		})
	}
}

func TestSelfReviewFailsClosedWithoutProvenanceOrDirectory(t *testing.T) {
	root, provider, _, _ := selfContractFixture(t)
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users", Groups: []string{"provider:admin"}}
	_, err := root.selfAccessReviews(auth.ContextWithPrincipal(t.Context(), principal), []*model.SelfSubjectAccessReviewInput{selfContractInput()})
	require.Error(t, err)
	var gqlErr *gqlerror.Error
	require.ErrorAs(t, err, &gqlErr)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", gqlErr.Extensions["code"])
	require.Zero(t, provider.beginCalls)

	principal = selfReviewIngress(t, root, principal)
	root.registry = auth.NewProviderRegistry(nil, provider, nil)
	_, err = root.selfAccessReviews(auth.ContextWithPrincipal(t.Context(), principal), []*model.SelfSubjectAccessReviewInput{selfContractInput()})
	require.ErrorAs(t, err, &gqlErr)
	require.Equal(t, "AUTHORIZATION_UNAVAILABLE", gqlErr.Extensions["code"])
	require.Zero(t, provider.beginCalls)
}

func (*selfReviewTestDirectory) Name() string { return "self-review-directory" }

func (*selfReviewTestDirectory) GetBySubject(context.Context, string) (*auth.UserProfile, error) {
	return &auth.UserProfile{
		Subject: "alice", Username: "alice", Active: true, Kind: auth.ProfileStaff,
		Lifecycle: auth.ActorActive, FreshUntil: time.Now().Add(time.Hour),
	}, nil
}

func (*selfReviewTestDirectory) ListGroups(context.Context, string) ([]string, error) {
	return []string{"system:group:directory-readers"}, nil
}

type selfReviewTestAuthenticator struct {
	auth.AuthNProvider
	principal *auth.Principal
}

func (p selfReviewTestAuthenticator) Name() string { return p.principal.AuthMethod }

func (p selfReviewTestAuthenticator) Authenticate(context.Context, auth.AuthRequest) (*auth.Principal, auth.Decision, error) {
	return p.principal, auth.Allow(p.Name(), "test"), nil
}

func selfReviewAuthenticated(t *testing.T, principal *auth.Principal) *auth.Principal {
	t.Helper()
	if principal == nil || !auth.ValidTrustedPrincipal(principal) || principal.AuthMethod == "none" {
		return principal
	}
	p, decision, err := auth.NewChainedAuthN(selfReviewTestAuthenticator{principal: principal}).Authenticate(t.Context(), auth.AuthRequest{})
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	return p
}

func selfReviewIngress(t *testing.T, root *Resolver, principal *auth.Principal) *auth.Principal {
	t.Helper()
	principal = selfReviewAuthenticated(t, principal)
	if principal == nil || !auth.ValidTrustedPrincipal(principal) || principal.AuthMethod == "none" {
		return principal
	}
	directory := root.registry.UserDir()
	if counted, ok := directory.(*selfContractDirectory); ok {
		calls := counted.calls
		defer func() { counted.calls = calls }()
	}
	enriched, err := auth.EnrichPrincipal(t.Context(), directory, principal)
	if err != nil {
		return principal
	}
	return enriched
}

func selfReviewGraphQLRequest(t *testing.T, root *Resolver, principal *auth.Principal, reviews []any) (map[string]any, []map[string]any) {
	t.Helper()
	result := selfReviewGraphQLResponse(t, root, principal, reviews)
	data, _ := result["data"].(map[string]any)
	var errs []map[string]any
	if entries, ok := result["errors"].([]any); ok {
		for _, entry := range entries {
			errs = append(errs, entry.(map[string]any))
		}
	}
	return data, errs
}

func selfReviewGraphQLResponse(t *testing.T, root *Resolver, principal *auth.Principal, reviews []any) map[string]any {
	t.Helper()
	query := `query($reviews:[SelfSubjectAccessReviewInput!]!){
	  me {
	    apiVersion kind subject
	    selfAccessReviews(reviews:$reviews) {
	      apiVersion kind spec{principal{subject groups} action targetRef{apiVersion kind name namespace uid resourceVersion}}
	      status{observedGeneration lastAppliedRevision conditions{type status reason lastTransitionTime} resolved{allowed reason hypothetical catalogDigest builtinDigest revisions{tierID namespaceUID gitRevision tierRevision capturedAt}}}
	    }
	  }
	}`
	payload, err := json.Marshal(map[string]any{
		"query": query, "variables": map[string]any{"reviews": reviews},
	})
	require.NoError(t, err)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	guard := security.NewAuthorizeWithStore(root.registry, root.store, zap.NewNop())
	server.AroundOperations(guard.GraphQLAuthorizer)
	server.AroundFields(guard.GraphQLFieldAuthorizer)
	server.AroundResponses(guard.GraphQLResponseAuthorizer)
	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(auth.ContextWithPrincipal(request.Context(), selfReviewIngress(t, root, principal)))
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	var result map[string]any
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
	return result
}

func configureSelfReviewTestProvider(t *testing.T, root *Resolver, capabilities []auth.SelfAccessReviewCapability) *selfReviewTestProvider {
	t.Helper()
	base := root.registry.AuthZ()
	pin, ok := base.(auth.AuthorizationPinProvider)
	require.True(t, ok)
	provider := &selfReviewTestProvider{
		AuthZProvider: base, pin: pin, capabilities: capabilities,
	}
	root.registry = auth.NewProviderRegistry(nil, provider, &selfReviewTestDirectory{})
	root.rbacValidator.Capture.Registry = root.registry
	provider.capture = root.rbacValidator.Capture
	return provider
}

func selfReviewClusterRoleRead(id string) map[string]any {
	return map[string]any{"spec": map[string]any{
		"action": "clusterRole.read", "target": map[string]any{"id": id},
	}}
}

func TestSelfAccessReviewsUseTrustedDirectoryGroupsAndOneCaptureInInputOrder(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider := configureSelfReviewTestProvider(t, root, []auth.SelfAccessReviewCapability{
		{Action: "clusterRole.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
		{Action: "clusterRole.update", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
	})
	var builtin *rbac.Resource
	for _, resource := range root.rbacBuiltinsResources {
		if resource.Kind == rbac.ClusterRole && resource.Metadata.Name == "view" {
			builtin = resource
			break
		}
	}
	require.NotNil(t, builtin)
	id, err := EncodeNodeID("ClusterRole", builtin.Metadata.UID)
	require.NoError(t, err)

	data, errors := selfReviewGraphQLRequest(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}, []any{
		selfReviewClusterRoleRead(id),
		map[string]any{"spec": map[string]any{"action": "clusterRole.update", "target": map[string]any{"id": id}}},
	})
	require.Empty(t, errors)
	me := data["me"].(map[string]any)
	require.Equal(t, "authentication.gitstore.dev/v1beta1", me["apiVersion"])
	require.Equal(t, "CurrentUser", me["kind"])
	require.Equal(t, "alice", me["subject"])
	reviews := me["selfAccessReviews"].([]any)
	require.Len(t, reviews, 2)
	require.Equal(t, 1, provider.pinCalls, "the batch shares one authoritative capture")
	require.Equal(t, 1, provider.reviewCalls)
	for i, item := range reviews {
		review := item.(map[string]any)
		spec := review["spec"].(map[string]any)
		wantAction := "clusterRole.read"
		if i == 1 {
			wantAction = "clusterRole.update"
		}
		require.Equal(t, wantAction, spec["action"])
		principal := spec["principal"].(map[string]any)
		require.Equal(t, "alice", principal["subject"])
		require.Contains(t, principal["groups"], "system:group:directory-readers")
		require.NotContains(t, principal["groups"], "system:group:caller-supplied")
		status := review["status"].(map[string]any)
		require.Nil(t, status["observedGeneration"])
		require.Nil(t, status["lastAppliedRevision"])
		condition := status["conditions"].([]any)[0].(map[string]any)
		require.Equal(t, "Evaluated", condition["type"])
		transition, err := time.Parse(time.RFC3339Nano, condition["lastTransitionTime"].(string))
		require.NoError(t, err)
		require.False(t, transition.IsZero())
		resolved := status["resolved"].(map[string]any)
		require.Equal(t, true, resolved["allowed"])
		require.Equal(t, false, resolved["hypothetical"])
		require.NotEmpty(t, resolved["catalogDigest"])
		require.NotEmpty(t, resolved["builtinDigest"])
		require.NotNil(t, spec["targetRef"])
	}
}

func TestSelfAccessReviewRejectsUnsupportedProviderAndBadEnvelopeWithoutCapture(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider := configureSelfReviewTestProvider(t, root, nil)
	var builtin *rbac.Resource
	for _, resource := range root.rbacBuiltinsResources {
		if resource.Kind == rbac.ClusterRole && resource.Metadata.Name == "view" {
			builtin = resource
			break
		}
	}
	require.NotNil(t, builtin)
	id, err := EncodeNodeID("ClusterRole", builtin.Metadata.UID)
	require.NoError(t, err)

	data, errors := selfReviewGraphQLRequest(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}, []any{selfReviewClusterRoleRead(id)})
	require.Len(t, errors, 1)
	require.Equal(t, "UNSUPPORTED_CAPABILITY", errors[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, []any{"me", "selfAccessReviews", float64(0)}, errors[0]["path"])
	require.Nil(t, data["me"].(map[string]any)["selfAccessReviews"].([]any)[0])
	require.Zero(t, provider.pinCalls)

	invalid := selfReviewClusterRoleRead(id)
	invalid["apiVersion"] = "wrong"
	_, errors = selfReviewGraphQLRequest(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}, []any{invalid})
	require.Len(t, errors, 1)
	require.Equal(t, "BAD_USER_INPUT", errors[0]["extensions"].(map[string]any)["code"])
	require.Zero(t, provider.pinCalls)
}

func TestSelfAccessReviewRejectsInvalidBatchLengthBeforeCapture(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider := configureSelfReviewTestProvider(t, root, nil)
	_, errors := selfReviewGraphQLRequest(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}, []any{})
	require.Len(t, errors, 1)
	require.Equal(t, "BAD_USER_INPUT", errors[0]["extensions"].(map[string]any)["code"])
	reviews := make([]any, selfReviewMaxChecks+1)
	for i := range reviews {
		reviews[i] = map[string]any{"spec": map[string]any{"action": "namespace.create"}}
	}
	_, errors = selfReviewGraphQLRequest(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}, reviews)
	require.Len(t, errors, 1)
	require.Equal(t, "BAD_USER_INPUT", errors[0]["extensions"].(map[string]any)["code"])
	require.Zero(t, provider.pinCalls)
}

func TestSelfAccessReviewAcceptsMaximumBatchWithOneSharedDeadlineAndCapture(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider := configureSelfReviewTestProvider(t, root, []auth.SelfAccessReviewCapability{{
		Action: "clusterRole.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID},
	}})
	var builtin *rbac.Resource
	for _, resource := range root.rbacBuiltinsResources {
		if resource.Kind == rbac.ClusterRole && resource.Metadata.Name == "view" {
			builtin = resource
			break
		}
	}
	require.NotNil(t, builtin)
	id, err := EncodeNodeID("ClusterRole", builtin.Metadata.UID)
	require.NoError(t, err)
	inputs := make([]*model.SelfSubjectAccessReviewInput, selfReviewMaxChecks)
	for i := range inputs {
		inputs[i] = &model.SelfSubjectAccessReviewInput{
			APIVersion: accessReviewAPIVersion,
			Kind:       "SelfSubjectAccessReview",
			Spec: &model.SelfSubjectAccessReviewSpecInput{
				Action: "clusterRole.read", Target: &model.SelfAccessReviewTargetInput{ID: &id},
			},
		}
	}
	ctx := auth.ContextWithPrincipal(t.Context(), selfReviewIngress(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}))
	results, err := root.selfAccessReviews(ctx, inputs)
	require.NoError(t, err)
	require.Len(t, results, selfReviewMaxChecks)
	require.Equal(t, 1, provider.pinCalls)
	require.False(t, provider.pinDeadline.IsZero())
	require.Greater(t, time.Until(provider.pinDeadline), time.Duration(0))
	require.LessOrEqual(t, time.Until(provider.pinDeadline), selfReviewTimeout)
}

func TestSelfAccessReviewRejectsMixedScopesBeforeCapture(t *testing.T) {
	root, _, _ := newRBACResourceFixture(t)
	provider := configureSelfReviewTestProvider(t, root, []auth.SelfAccessReviewCapability{
		{Action: "clusterRole.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
		{Action: "role.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
	})
	created, mutationErrors := rbacMutationRequest(t, root, "Create", "Role", map[string]any{
		"metadata": map[string]any{"name": "reader", "namespace": "shop"},
		"spec": map[string]any{"rules": []any{
			map[string]any{"resources": []string{"product"}, "verbs": []string{"read"}},
		}},
	})
	require.Empty(t, mutationErrors)
	provider.pinCalls = 0

	var builtin *rbac.Resource
	for _, resource := range root.rbacBuiltinsResources {
		if resource.Kind == rbac.ClusterRole && resource.Metadata.Name == "view" {
			builtin = resource
			break
		}
	}
	require.NotNil(t, builtin)
	clusterID, err := EncodeNodeID("ClusterRole", builtin.Metadata.UID)
	require.NoError(t, err)
	roleID := created["id"].(string)
	_, reviewErrors := selfReviewGraphQLRequest(t, root, &auth.Principal{
		Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"},
	}, []any{
		selfReviewClusterRoleRead(clusterID),
		map[string]any{"spec": map[string]any{"action": "role.read", "target": map[string]any{"id": roleID}}},
	})
	require.Len(t, reviewErrors, 1)
	require.Equal(t, "BAD_USER_INPUT", reviewErrors[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, "MIXED_AUTHORIZATION_SCOPE", reviewErrors[0]["extensions"].(map[string]any)["reason"])
	require.NotContains(t, reviewErrors[0]["message"], "shop")
	require.Zero(t, provider.pinCalls)
}
