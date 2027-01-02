// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026-2027 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type productListReviewDirectory struct {
	auth.UserDirProvider
	override bool
	groups   []string
}

func (*productListReviewDirectory) GetBySubject(_ context.Context, subject string) (*auth.UserProfile, error) {
	if subject == "system:serviceaccount:worker" {
		return &auth.UserProfile{Subject: subject, Username: "worker", Kind: auth.ProfileServiceAccount,
			ServiceAccountUID: "uid", FreshUntil: time.Now().Add(time.Hour)}, nil
	}
	return &auth.UserProfile{Subject: subject, Username: subject, Active: true, Kind: auth.ProfileStaff,
		Lifecycle: auth.ActorActive, FreshUntil: time.Now().Add(time.Hour)}, nil
}

func (d *productListReviewDirectory) ListGroups(_ context.Context, subject string) ([]string, error) {
	if d.override {
		return d.groups, nil
	}
	if subject == "hidden" {
		return nil, nil
	}
	return []string{"system:group:list-reviewers"}, nil
}

type productListReviewStore struct {
	rbac.Store
	reads int
}

func (s *productListReviewStore) ReadRBACTier(ctx context.Context, tier string) (rbac.TierState, error) {
	s.reads++
	return s.Store.ReadRBACTier(ctx, tier)
}

func TestOPAProductListSelfReviewMatchesOperation(t *testing.T) {
	root, git, store := newRBACResourceFixture(t)
	namespace, err := root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	namespace.CreationActor = "bob"
	require.NoError(t, root.store.UpdateNamespace(t.Context(), namespace, namespace.ResourceVersion))
	namespace, err = root.store.GetNamespaceByName(t.Context(), "shop")
	require.NoError(t, err)
	origin := git.origins[namespace.UID]
	origin.NamespaceVersion = namespace.ResourceVersion
	git.origins[namespace.UID] = origin

	_, errs := rbacMutationRequest(t, root, "Create", "ClusterRole", map[string]any{
		"metadata": map[string]any{"name": "list-reviewers"},
		"spec": map[string]any{"rules": []any{
			map[string]any{"resources": []string{"namespace"}, "verbs": []string{"read"}},
			map[string]any{"resources": []string{"product"}, "verbs": []string{"list"},
				"when": []any{map[string]any{"token": "owner"}}},
		}},
	})
	require.Empty(t, errs)
	_, errs = rbacMutationRequest(t, root, "Create", "ClusterRoleBinding", map[string]any{
		"metadata": map[string]any{"name": "list-reviewers"},
		"spec": map[string]any{"roleRef": map[string]any{"kind": "CLUSTER_ROLE", "name": "list-reviewers"},
			"subjects": []any{map[string]any{"kind": "GROUP", "name": "system:group:list-reviewers"}}},
	})
	require.Empty(t, errs)
	_, errs = rbacMutationRequest(t, root, "Create", "ClusterRole", map[string]any{
		"metadata": map[string]any{"name": "parity-disclosure"},
		"spec": map[string]any{"rules": []any{
			map[string]any{"resources": []string{"namespace"}, "verbs": []string{"read"}},
		}},
	})
	require.Empty(t, errs)
	_, errs = rbacMutationRequest(t, root, "Create", "ClusterRoleBinding", map[string]any{
		"metadata": map[string]any{"name": "parity-disclosure"},
		"spec": map[string]any{"roleRef": map[string]any{"kind": "CLUSTER_ROLE", "name": "parity-disclosure"},
			"subjects": []any{map[string]any{"kind": "GROUP", "name": "fixture:reader"}}},
	})
	require.Empty(t, errs)
	for i, group := range []string{"provider:trusted", "system:group:forged", "directory:retired", "directory:current"} {
		_, errs = rbacMutationRequest(t, root, "Create", "ClusterRoleBinding", map[string]any{
			"metadata": map[string]any{"name": fmt.Sprintf("parity-%d", i)},
			"spec": map[string]any{"roleRef": map[string]any{"kind": "CLUSTER_ROLE", "name": "list-reviewers"},
				"subjects": []any{map[string]any{"kind": "GROUP", "name": group}}},
		})
		require.Empty(t, errs)
	}

	builtins, err := rbac.ReleaseBuiltins()
	require.NoError(t, err)
	for _, name := range []string{"list-reviewers", "parity-disclosure", "parity-0", "parity-1", "parity-2", "parity-3"} {
		key := rbac.ResourceKey{TierID: rbac.ClusterTierID, Kind: rbac.ClusterRoleBinding, Name: name}
		binding, err := store.GetRBAC(t.Context(), key)
		require.NoError(t, err)
		_, err = (rbac.References{Store: store, Builtins: builtins}).Resolve(t.Context(), key, binding.Metadata.UID, binding.Metadata.ResourceVersion)
		require.NoError(t, err)
	}

	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	core, logs := observer.New(zapcore.InfoLevel)
	selected := auth.NewDecisionLogger(provider, zap.New(core))
	directory := &productListReviewDirectory{}
	registry := auth.NewProviderRegistry(nil, selected, directory)
	capture := root.rbacValidator.Capture
	capture.Registry = registry
	countingStore := &productListReviewStore{Store: capture.Reader.Store}
	capture.Reader.Store = countingStore
	for _, tier := range []string{rbac.ClusterTierID, namespace.UID} {
		snapshot, err := capture.Reader.Read(t.Context(), tier)
		require.NoError(t, err)
		name := snapshot.Origin.Namespace
		if tier == rbac.ClusterTierID {
			name = ""
		}
		require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
			Namespace: name, NamespaceVersion: snapshot.Origin.NamespaceVersion,
			Active: snapshot.Origin.Active, State: snapshot.State, CatalogDigest: snapshot.CatalogDigest,
			BuiltinDigest: snapshot.BuiltinDigest, ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
		}))
	}
	provider.ConfigureSelfAccessReview(capture, nil)
	root.registry = registry
	require.True(t, auth.SupportsSelfAccessReview(selected, "product.list", auth.SelfReviewSelectorInNamespace))
	definition, ok := auth.LookupAction("categoryTaxonomy.list")
	require.True(t, ok)
	require.True(t, selfReviewSelectorApplicable(definition, auth.SelfReviewSelectorInNamespace))
	require.False(t, auth.SupportsSelfAccessReview(selected, definition.Action, auth.SelfReviewSelectorInNamespace))
	unsupported := map[string]any{"spec": map[string]any{
		"action": "categoryTaxonomy.list", "target": map[string]any{"inNamespace": map[string]any{"name": "shop"}},
	}}
	data, failures := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "bob", AuthMethod: "simple", Groups: []string{"system:authenticated"}}, []any{unsupported})
	require.Len(t, failures, 1)
	require.Equal(t, "UNSUPPORTED_CAPABILITY", failures[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, "SELF_ACCESS_REVIEW_UNSUPPORTED", failures[0]["extensions"].(map[string]any)["diagnostics"].([]any)[0].(map[string]any)["reason"])
	require.Equal(t, []any{nil}, data["me"].(map[string]any)["selfAccessReviews"])
	id := mustEncodeNodeID("Namespace", namespace.UID)
	reviews := []any{
		map[string]any{"spec": map[string]any{"action": "product.list", "target": map[string]any{"inNamespace": map[string]any{"name": "shop"}}}},
		map[string]any{"spec": map[string]any{"action": "product.list", "target": map[string]any{"inNamespace": map[string]any{"id": id}}}},
	}
	principal := &auth.Principal{Subject: "bob", AuthMethod: "simple", Groups: []string{"system:authenticated"}}
	countingStore.reads = 0
	_, failures = selfReviewGraphQLRequest(t, root, principal, reviews[:1])
	require.Empty(t, failures)
	singleCaptureReads := countingStore.reads
	require.Positive(t, singleCaptureReads)
	countingStore.reads = 0
	_, failures = selfReviewGraphQLRequest(t, root, principal, reviews)
	require.Empty(t, failures)
	require.Equal(t, singleCaptureReads, countingStore.reads, "the batch must share one capture")
	logs.TakeAll()

	hidden := &auth.Principal{Subject: "hidden", AuthMethod: "simple", Groups: []string{"system:authenticated"}}
	_, failures = selfReviewGraphQLRequest(t, root, hidden, reviews)
	require.Len(t, failures, 1)
	require.Equal(t, "NOT_FOUND", failures[0]["extensions"].(map[string]any)["code"])
	logs.TakeAll()

	evaluation, err := selected.BeginSelfAccessReview(t.Context(), principal,
		auth.SelfReviewScope{NamespaceUID: namespace.UID, NamespaceVersion: "stale"},
		[]auth.SelfReviewCheck{{Action: "product.list", Selector: auth.SelfReviewSelectorInNamespace}})
	require.Error(t, err)
	require.Nil(t, evaluation)
	for _, tc := range []struct {
		subject string
		allowed bool
	}{{"bob", true}, {"charlie", false}} {
		t.Run(tc.subject, func(t *testing.T) {
			principal := &auth.Principal{Subject: tc.subject, AuthMethod: "simple", Groups: []string{"system:authenticated", "system:group:forged"}}
			enriched, err := auth.EnrichPrincipal(t.Context(), directory, principal)
			require.NoError(t, err)
			data, failures := selfReviewGraphQLRequest(t, root, principal, reviews)
			require.Empty(t, failures)
			items := data["me"].(map[string]any)["selfAccessReviews"].([]any)
			require.Len(t, items, 2)
			for _, item := range items {
				review := item.(map[string]any)
				spec := review["spec"].(map[string]any)
				require.Equal(t, "product.list", spec["action"])
				require.Contains(t, spec["principal"].(map[string]any)["groups"], "system:group:list-reviewers")
				require.NotContains(t, spec["principal"].(map[string]any)["groups"], "system:group:forged")
				ref := spec["targetRef"].(map[string]any)
				require.Equal(t, "Namespace", ref["kind"])
				require.Equal(t, mustEncodeNodeID(nodeKindNamespace, namespace.UID), ref["uid"])
				resolved := review["status"].(map[string]any)["resolved"].(map[string]any)
				require.Equal(t, tc.allowed, resolved["allowed"])
				require.Equal(t, false, resolved["hypothetical"])
				require.Len(t, resolved["revisions"], 2)
			}
			firstStatus := items[0].(map[string]any)["status"].(map[string]any)
			secondStatus := items[1].(map[string]any)["status"].(map[string]any)
			require.Equal(t, firstStatus["resolved"], secondStatus["resolved"])

			payload := []byte(`{"query":"{ products(namespace: \"shop\", first: 1) { edges { node { id } } } }"}`)
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			guard := security.NewAuthorizeWithStore(registry, root.store, zap.NewNop())
			server.AroundOperations(guard.GraphQLAuthorizer)
			server.AroundFields(guard.GraphQLFieldAuthorizer)
			server.AroundResponses(guard.GraphQLResponseAuthorizer)
			req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(auth.ContextWithPrincipal(req.Context(), enriched))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			var body map[string]any
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			if tc.allowed {
				require.NotContains(t, body, "errors", response.Body.String())
			} else {
				require.Contains(t, body, "errors", response.Body.String())
				require.Equal(t, "FORBIDDEN", body["errors"].([]any)[0].(map[string]any)["extensions"].(map[string]any)["code"])
			}
		})
	}
	count := 0
	for _, entry := range logs.All() {
		if entry.ContextMap()["action"] == "product.list" {
			count++
		}
	}
	require.Equal(t, 6, count, "two pinned reviews and one ordinary operation for each principal")

	for _, tc := range []struct {
		name           string
		authGroups     []string
		initial        []string
		current        []string
		claims         map[string]any
		serviceAccount bool
		wantAllowed    bool
	}{
		{name: "trusted authentication group", authGroups: []string{"provider:trusted"}, wantAllowed: true},
		{name: "forged directory group", authGroups: []string{"system:group:forged"}, claims: map[string]any{"groups": []string{"provider:trusted"}}},
		{name: "revoked unnamespaced directory group", initial: []string{"directory:retired"}},
		{name: "current unnamespaced directory group", current: []string{"directory:current"}, wantAllowed: true},
		{name: "service account is not human owner", authGroups: []string{"provider:trusted"}, serviceAccount: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory.override, directory.groups = true, tc.initial
			principal := &auth.Principal{Subject: "bob", AuthMethod: "simple",
				Groups: append([]string{"fixture:reader"}, tc.authGroups...), Claims: tc.claims}
			if tc.serviceAccount {
				principal.Subject, principal.AuthMethod, principal.ServiceAccountUID = "system:serviceaccount:worker", "serviceaccount-jwt", "uid"
			}
			ingress := selfReviewAuthenticated(t, principal)
			stale, err := auth.EnrichPrincipal(t.Context(), directory, ingress)
			require.NoError(t, err)
			directory.groups = tc.current
			operation, err := auth.EnrichPrincipal(t.Context(), directory, ingress)
			require.NoError(t, err)
			if !slices.Equal(tc.initial, tc.current) {
				_, err := root.selfAccessReviews(auth.ContextWithPrincipal(t.Context(), stale), []*model.SelfSubjectAccessReviewInput{selfContractInput()})
				var gqlErr *gqlerror.Error
				require.ErrorAs(t, err, &gqlErr, "stale ingress identity must not produce a definitive review")
				require.Equal(t, "AUTHORIZATION_UNAVAILABLE", gqlErr.Extensions["code"])
			}
			ctx := auth.ContextWithPrincipal(t.Context(), operation)
			result, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{selfContractInput()})
			require.NoError(t, err)
			require.Len(t, result, 1)
			require.Equal(t, tc.wantAllowed, result[0].Status.Resolved.Allowed)
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			guard := security.NewAuthorizeWithStore(registry, root.store, zap.NewNop())
			server.AroundOperations(guard.GraphQLAuthorizer)
			server.AroundFields(guard.GraphQLFieldAuthorizer)
			server.AroundResponses(guard.GraphQLResponseAuthorizer)
			req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewBufferString(`{"query":"{ products(namespace: \"shop\", first: 1) { edges { node { id } } } }"}`))
			req.Header.Set("Content-Type", "application/json")
			req = req.WithContext(auth.ContextWithPrincipal(req.Context(), operation))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, req)
			var body map[string]any
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			if tc.wantAllowed {
				require.NotContains(t, body, "errors", response.Body.String())
			} else {
				require.Equal(t, "FORBIDDEN", body["errors"].([]any)[0].(map[string]any)["extensions"].(map[string]any)["code"])
			}
		})
	}
}

func TestOPARootNamespaceProductReviewsMatchEnforcement(t *testing.T) {
	root, git, store := newRBACResourceFixture(t)
	namespace, err := root.store.GetNamespaceByName(t.Context(), SystemRepositoryName)
	require.NoError(t, err)
	namespace.CreationActor = "bob"
	require.NoError(t, root.store.UpdateNamespace(t.Context(), namespace, namespace.ResourceVersion))
	namespace, err = root.store.GetNamespaceByName(t.Context(), SystemRepositoryName)
	require.NoError(t, err)
	origin := git.origins[rbac.ClusterTierID]
	origin.NamespaceVersion = namespace.ResourceVersion
	git.origins[rbac.ClusterTierID] = origin

	for _, role := range []struct {
		name  string
		rules []any
	}{
		{"root-review-disclosure", []any{map[string]any{"resources": []string{"namespace"}, "verbs": []string{"read"}}}},
		{"root-review-owner", []any{map[string]any{"resources": []string{"product"}, "verbs": []string{"list", "create"},
			"when": []any{map[string]any{"token": "owner"}}}}},
	} {
		_, errs := rbacMutationRequest(t, root, "Create", "ClusterRole", map[string]any{
			"metadata": map[string]any{"name": role.name}, "spec": map[string]any{"rules": role.rules},
		})
		require.Empty(t, errs)
		_, errs = rbacMutationRequest(t, root, "Create", "ClusterRoleBinding", map[string]any{
			"metadata": map[string]any{"name": role.name},
			"spec": map[string]any{"roleRef": map[string]any{"kind": "CLUSTER_ROLE", "name": role.name},
				"subjects": []any{map[string]any{"kind": "GROUP", "name": "system:group:list-reviewers"}}},
		})
		require.Empty(t, errs)
		key := rbac.ResourceKey{TierID: rbac.ClusterTierID, Kind: rbac.ClusterRoleBinding, Name: role.name}
		binding, err := store.GetRBAC(t.Context(), key)
		require.NoError(t, err)
		builtins, err := rbac.ReleaseBuiltins()
		require.NoError(t, err)
		_, err = (rbac.References{Store: store, Builtins: builtins}).Resolve(t.Context(), key, binding.Metadata.UID, binding.Metadata.ResourceVersion)
		require.NoError(t, err)
	}

	_, errs := rbacMutationRequest(t, root, "Create", "ClusterRole", map[string]any{
		"metadata": map[string]any{"name": "root-review-conditional"},
		"spec": map[string]any{"rules": []any{map[string]any{
			"resources": []string{"product"}, "verbs": []string{"create"},
			"when": []any{map[string]any{"attribute": map[string]any{"attr": "visibility", "op": "eq", "value": "public"}}},
		}}},
	})
	require.Empty(t, errs)
	_, errs = rbacMutationRequest(t, root, "Create", "ClusterRoleBinding", map[string]any{
		"metadata": map[string]any{"name": "root-review-conditional"},
		"spec": map[string]any{"roleRef": map[string]any{"kind": "CLUSTER_ROLE", "name": "root-review-conditional"},
			"subjects": []any{map[string]any{"kind": "USER", "name": "conditional"}}},
	})
	require.Empty(t, errs)
	key := rbac.ResourceKey{TierID: rbac.ClusterTierID, Kind: rbac.ClusterRoleBinding, Name: "root-review-conditional"}
	binding, err := store.GetRBAC(t.Context(), key)
	require.NoError(t, err)
	builtins, err := rbac.ReleaseBuiltins()
	require.NoError(t, err)
	_, err = (rbac.References{Store: store, Builtins: builtins}).Resolve(t.Context(), key, binding.Metadata.UID, binding.Metadata.ResourceVersion)
	require.NoError(t, err)
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	core, logs := observer.New(zapcore.InfoLevel)
	selected := auth.NewDecisionLogger(provider, zap.New(core))
	directory := &productListReviewDirectory{}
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
	provider.ConfigureSelfAccessReview(capture, nil)
	root.registry = registry

	review := func(action, name string) map[string]any {
		return map[string]any{"spec": map[string]any{"action": action,
			"target": map[string]any{"inNamespace": map[string]any{"name": name}}}}
	}
	for _, tc := range []struct {
		subject string
		allowed bool
	}{{"bob", true}, {"charlie", false}} {
		t.Run(tc.subject, func(t *testing.T) {
			principal := &auth.Principal{Subject: tc.subject, AuthMethod: "simple"}
			data, failures := selfReviewGraphQLRequest(t, root, principal, []any{
				review("product.list", SystemRepositoryName), review("product.create", SystemRepositoryName),
			})
			require.Empty(t, failures)
			for _, item := range data["me"].(map[string]any)["selfAccessReviews"].([]any) {
				result := item.(map[string]any)
				ref := result["spec"].(map[string]any)["targetRef"].(map[string]any)
				require.Equal(t, "Namespace", ref["kind"])
				require.Equal(t, mustEncodeNodeID(nodeKindNamespace, namespace.UID), ref["uid"])
				require.Equal(t, namespace.ResourceVersion, ref["resourceVersion"])
				evidence := result["status"].(map[string]any)["resolved"].(map[string]any)
				require.Equal(t, tc.allowed, evidence["allowed"])
				revisions := evidence["revisions"].([]any)
				require.Len(t, revisions, 1)
				require.Equal(t, rbac.ClusterTierID, revisions[0].(map[string]any)["tierID"])
			}
			for _, operation := range []struct{ action, query string }{
				{"product.list", `{ products(namespace:"gitstore-system",first:1) { edges { node { id } } } }`},
				{"product.create", `mutation { createProduct(input:{metadata:{name:"root-review",namespace:"gitstore-system"},spec:{title:"Review"}}) { product { id } } }`},
			} {
				logs.TakeAll()
				payload, err := json.Marshal(map[string]any{"query": operation.query})
				require.NoError(t, err)
				server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
				guard := security.NewAuthorizeWithStore(registry, root.store, zap.NewNop())
				server.AroundOperations(guard.GraphQLAuthorizer)
				server.AroundFields(guard.GraphQLFieldAuthorizer)
				server.AroundResponses(guard.GraphQLResponseAuthorizer)
				req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(auth.ContextWithPrincipal(req.Context(), selfReviewIngress(t, root, principal)))
				server.ServeHTTP(httptest.NewRecorder(), req)
				found := false
				for _, entry := range logs.TakeAll() {
					fields := entry.ContextMap()
					if fields["action"] == operation.action {
						found = true
						require.Equal(t, tc.allowed, fields["outcome"] == "allow")
					}
				}
				require.True(t, found, "operation must perform its own authorization")
			}
		})
	}
	_, failures := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "bob", AuthMethod: "simple"}, []any{
		review("product.list", SystemRepositoryName), review("product.list", "shop"),
	})
	require.Len(t, failures, 1)
	require.Equal(t, "MIXED_AUTHORIZATION_SCOPE", failures[0]["extensions"].(map[string]any)["reason"])
	_, failures = selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "bob", AuthMethod: "simple"}, []any{
		review("product.list", SystemRepositoryName), map[string]any{"spec": map[string]any{"action": "namespace.create"}},
	})
	require.Len(t, failures, 1)
	require.Equal(t, "MIXED_AUTHORIZATION_SCOPE", failures[0]["extensions"].(map[string]any)["reason"])
	data, failures := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "conditional", AuthMethod: "simple"}, []any{
		review("product.create", SystemRepositoryName),
	})
	require.Len(t, failures, 1)
	require.Equal(t, "UNSUPPORTED_CAPABILITY", failures[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, "REVIEW_CONTEXT_REQUIRED", failures[0]["extensions"].(map[string]any)["diagnostics"].([]any)[0].(map[string]any)["reason"])
	require.Equal(t, []any{nil}, data["me"].(map[string]any)["selfAccessReviews"])
	for _, scope := range []auth.SelfReviewScope{
		{NamespaceUID: namespace.UID, NamespaceVersion: "stale", NamespaceIsRoot: true},
		{NamespaceUID: "wrong-incarnation", NamespaceVersion: namespace.ResourceVersion, NamespaceIsRoot: true},
		{NamespaceUID: namespace.UID, NamespaceVersion: namespace.ResourceVersion},
	} {
		evaluation, err := selected.BeginSelfAccessReview(t.Context(), &auth.Principal{Subject: "bob", AuthMethod: "simple"},
			scope, []auth.SelfReviewCheck{{Action: "product.list", Selector: auth.SelfReviewSelectorInNamespace}})
		require.Error(t, err)
		require.Nil(t, evaluation)
	}
}

func TestOPAProductCreateReviewRequiresOnlyMissingPolicyContext(t *testing.T) {
	root, _, store := newRBACResourceFixture(t)
	for _, conditional := range []bool{false, true} {
		name := "create-unconditional"
		product := map[string]any{"resources": []string{"product"}, "verbs": []string{"create"}}
		if conditional {
			name = "create-conditional"
			product["when"] = []any{map[string]any{"attribute": map[string]any{
				"attr": "visibility", "op": "eq", "value": "public",
			}}}
		}
		_, failures := rbacMutationRequest(t, root, "Create", "ClusterRole", map[string]any{
			"metadata": map[string]any{"name": name},
			"spec": map[string]any{"rules": []any{
				map[string]any{"resources": []string{"namespace"}, "verbs": []string{"read"},
					"resourceNames": []string{"shop"}},
				product,
			}},
		})
		require.Empty(t, failures)
		_, failures = rbacMutationRequest(t, root, "Create", "ClusterRoleBinding", map[string]any{
			"metadata": map[string]any{"name": name},
			"spec": map[string]any{"roleRef": map[string]any{"kind": "CLUSTER_ROLE", "name": name},
				"subjects": []any{map[string]any{"kind": "USER", "name": name}}},
		})
		require.Empty(t, failures)
		key := rbac.ResourceKey{TierID: rbac.ClusterTierID, Kind: rbac.ClusterRoleBinding, Name: name}
		binding, err := store.GetRBAC(t.Context(), key)
		require.NoError(t, err)
		builtins, err := rbac.ReleaseBuiltins()
		require.NoError(t, err)
		_, err = (rbac.References{Store: store, Builtins: builtins}).Resolve(t.Context(), key, binding.Metadata.UID, binding.Metadata.ResourceVersion)
		require.NoError(t, err)
	}
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	registry := auth.NewProviderRegistry(nil, provider, &productListReviewDirectory{})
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
	root.registry = registry
	review := map[string]any{"spec": map[string]any{"action": "product.create",
		"target": map[string]any{"inNamespace": map[string]any{"name": "shop"}}}}
	data, failures := selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "create-unconditional", AuthMethod: "simple"}, []any{review})
	require.Empty(t, failures)
	result := data["me"].(map[string]any)["selfAccessReviews"].([]any)[0].(map[string]any)
	require.Equal(t, true, result["status"].(map[string]any)["resolved"].(map[string]any)["allowed"])
	data, failures = selfReviewGraphQLRequest(t, root, &auth.Principal{Subject: "create-conditional", AuthMethod: "simple"}, []any{review})
	require.Len(t, failures, 1)
	require.Equal(t, "UNSUPPORTED_CAPABILITY", failures[0]["extensions"].(map[string]any)["code"])
	require.Equal(t, "REVIEW_CONTEXT_REQUIRED", failures[0]["extensions"].(map[string]any)["diagnostics"].([]any)[0].(map[string]any)["reason"])
	require.Equal(t, []any{nil}, data["me"].(map[string]any)["selfAccessReviews"])
}
