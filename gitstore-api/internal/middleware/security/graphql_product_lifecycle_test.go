// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package security

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type changingReadPolicy struct {
	*opa.Provider
	after     func()
	revisions []uint64
}

func (p *changingReadPolicy) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	decision, err := p.Provider.Authorize(ctx, principal, action, resource)
	if decision.AuthorizationSnapshot != nil {
		p.revisions = append(p.revisions, decision.AuthorizationSnapshot.Tiers[1].Revision)
	}
	if p.after != nil {
		after := p.after
		p.after = nil
		after()
	}
	return decision, err
}

func TestProductReadAlternativesUseOneServingPublication(t *testing.T) {
	for _, kind := range []string{"product", "productVariant"} {
		for _, verb := range []string{"read", "list"} {
			t.Run(kind+"/"+verb, func(t *testing.T) {
				provider, err := opa.NewProvider(t.Context())
				require.NoError(t, err)
				t.Cleanup(provider.Close)
				builtins, err := rbac.ReleaseBuiltins()
				require.NoError(t, err)
				cluster := auth.AuthorizationTier{Active: true, NamespaceVersion: "1",
					CatalogDigest: auth.AuthorizationCatalogDigest(), BuiltinDigest: builtins.Digest(),
					ContentDigest: strings.Repeat("a", 64),
					State: rbac.TierState{TierID: rbac.ClusterTierID, Revision: 1, Projection: rbac.ProjectionIdentity{
						GitRevision: "main@sha1:" + strings.Repeat("a", 40), TreeDigest: strings.Repeat("a", 64)}}}
				namespace := cluster
				namespace.Namespace = "shop"
				namespace.State.TierID = "48d66ea2-b247-4d91-af7c-248daf9d5a80"
				require.NoError(t, provider.PublishTier(t.Context(), cluster))
				require.NoError(t, provider.PublishTier(t.Context(), namespace))
				granted := namespace
				granted.State.Revision = 2
				granted.ContentDigest = strings.Repeat("b", 64)
				granted.State.RoleCount, granted.State.BindingCount = 1, 1
				granted.Resources = []*rbac.Resource{
					{APIVersion: rbac.APIVersion, Kind: rbac.Role, NamespaceUID: namespace.State.TierID,
						Metadata: rbac.Metadata{Name: "reader", Namespace: "shop", UID: "0ca27a1b-7ca9-4ddd-b7a8-6359888899ba"},
						Spec:     json.RawMessage(`{"rules":[{"resources":["product","product/management","productVariant","productVariant/management"],"verbs":["read","list"]}]}`)},
					{APIVersion: rbac.APIVersion, Kind: rbac.RoleBinding, NamespaceUID: namespace.State.TierID,
						Metadata: rbac.Metadata{Name: "access", Namespace: "shop", UID: "71cafdad-6068-4451-b1e7-aad9658c2893"},
						Spec:     json.RawMessage(`{"roleRef":{"kind":"Role","name":"reader"},"subjects":[{"kind":"User","name":"alice"}]}`),
						Status:   json.RawMessage(`{"resolved":{"roleRef":{"uid":"0ca27a1b-7ca9-4ddd-b7a8-6359888899ba"}}}`)},
				}
				policy := &changingReadPolicy{Provider: provider, after: func() {
					require.NoError(t, provider.PublishTier(t.Context(), granted))
				}}
				principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
				resource := auth.ResourceContext{Kind: kind, Name: "widget", Attrs: map[string]any{"namespace": "shop"}}
				err = authorizeCategoryAction(t.Context(), policy, principal, kind+"."+verb, resource)
				require.Error(t, err, "a fallback must not switch to a grant installed after the ordinary denial")
				require.Equal(t, []uint64{1, 1}, policy.revisions)
				require.NoError(t, authorizeCategoryAction(t.Context(), policy, principal, kind+"."+verb, resource),
					"a new request must observe the newly installed grant")
				ctx, closeCapture := auth.ContextWithServingAuthorizationCapture(t.Context())
				defer closeCapture()
				require.NoError(t, authorizeCategoryAction(ctx, policy, principal, kind+"."+verb, resource))
				require.NoError(t, authorizeCategoryAction(ctx, policy, principal, kind+"."+verb, resource),
					"the helper must not close an existing operation's capture")
			})
		}
	}
}

func TestVariantCompletionRequiresScopedPurgeBeforeResolver(t *testing.T) {
	authz := testutil.NewDenyAllAuthZ(t)
	mw := NewAuthorizeWithStore(auth.NewProviderRegistry(nil, authz, nil), &testutil.StubStore{}, zap.NewNop())
	ctx := auth.ContextWithPrincipal(t.Context(), &auth.Principal{Subject: "denied", AuthMethod: "bearer"})
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Mutation",
		Field: graphql.CollectedField{Field: &ast.Field{Name: "completeProductVariantDeletion"}},
		Args: map[string]any{"input": model.CompleteProductVariantDeletionInput{
			ID: "opaque-variant-id", Namespace: "shop", Name: "blue", ResourceVersion: "8",
		}}})
	called := false
	_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) {
		called = true
		return nil, nil
	})
	require.Error(t, err)
	require.False(t, called)
	require.Len(t, authz.Calls, 1, "purge must not use read/management/status alternatives")
	require.Equal(t, auth.ActionProductVariantPurge, authz.Action)
	require.Equal(t, "productVariant", authz.Resource.Kind)
	require.Equal(t, "blue", authz.Resource.Name)
	require.Equal(t, "shop", authz.Resource.Attrs["namespace"])
}

func TestProductWatchAuthorizationRunsBeforeCursorHandling(t *testing.T) {
	for _, tc := range []struct {
		name  string
		field string
		args  map[string]any
	}{
		{name: "typed", field: "watchProducts", args: map[string]any{"namespace": "acme", "resourceVersion": "revealing-invalid-cursor"}},
		{name: "generic", field: "watchResources", args: map[string]any{"kind": "Product", "namespace": "acme", "resourceVersion": "revealing-invalid-cursor"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authz := testutil.NewDenyAllAuthZ(t)
			registry := auth.NewProviderRegistry(nil, authz, nil)
			mw := NewAuthorizeWithStore(registry, &testutil.StubStore{}, zap.NewNop())
			ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "denied", AuthMethod: "bearer"})
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Subscription", Field: graphql.CollectedField{Field: &ast.Field{Name: tc.field}}, Args: tc.args})

			called := false
			_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) {
				called = true
				return nil, errors.New("cursor parser was reached")
			})
			require.Error(t, err)
			assert.False(t, called)
			assert.Equal(t, "product.watch", authz.Action)
			assert.Equal(t, "product", authz.Resource.Kind)
			assert.Equal(t, "acme", authz.Resource.Attrs["namespace"])
		})
	}
}

func TestCategoryProductsRequiresProductListBeforeResolver(t *testing.T) {
	authz := testutil.NewDenyAllAuthZ(t)
	mw := NewAuthorizeWithStore(auth.NewProviderRegistry(nil, authz, nil), &testutil.StubStore{GetNamespaceByNameFunc: func(context.Context, string) (*datastore.Namespace, error) {
		return &datastore.Namespace{Name: "private", CreationActor: "owner"}, nil
	}}, zap.NewNop())
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "denied", AuthMethod: "bearer"})
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Category", Result: &model.Category{Metadata: &model.ObjectMeta{Namespace: new("private")}}})
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Category", Field: graphql.CollectedField{Field: &ast.Field{Name: "products"}}})
	called := false
	_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) { called = true; return nil, nil })
	require.Error(t, err)
	assert.False(t, called)
	require.Len(t, authz.Calls, 2)
	assert.Equal(t, "product.list", authz.Calls[0].Action)
	assert.Equal(t, "product.management.list", authz.Calls[1].Action)
	assert.Equal(t, "private", authz.Resource.Attrs["namespace"])
	assert.Equal(t, "owner", authz.Resource.OwnerSub)
}

func TestProductMutationAuthorizationMatrix(t *testing.T) {
	productID := "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC9wcm9kLXVpZA=="
	metadata := &model.ObjectMetaInput{Namespace: new("acme"), Name: "widget"}
	store := &testutil.StubStore{
		GetProductFunc: func(context.Context, string) (*datastore.Product, error) {
			return &datastore.Product{UID: "prod-uid", Name: "widget", Namespace: "acme", CreationActor: "author"}, nil
		},
		GetProductByNameFunc: func(context.Context, string, string) (*datastore.Product, error) {
			return &datastore.Product{UID: "prod-uid", Name: "widget", Namespace: "acme", CreationActor: "author"}, nil
		},
	}
	for _, tc := range []struct {
		field  string
		args   map[string]any
		action string
	}{
		{"createProduct", map[string]any{"input": model.CreateProductInput{Metadata: metadata}}, "product.create"},
		{"updateProduct", map[string]any{"input": model.UpdateProductInput{Metadata: metadata}}, "product.update"},
		{"deleteProduct", map[string]any{"input": model.DeleteProductInput{ID: productID}}, "product.delete"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			authz := testutil.NewDenyAllAuthZ(t)
			mw := NewAuthorizeWithStore(auth.NewProviderRegistry(nil, authz, nil), store, zap.NewNop())
			ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "denied", AuthMethod: "bearer"})
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Mutation", Field: graphql.CollectedField{Field: &ast.Field{Name: tc.field}}, Args: tc.args})
			called := false
			_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) { called = true; return nil, nil })
			require.Error(t, err)
			assert.False(t, called)
			assert.Equal(t, tc.action, authz.Action)
			assert.Equal(t, "product", authz.Resource.Kind)
			assert.Equal(t, "acme", authz.Resource.Attrs["namespace"])
		})
	}
}

func TestProductReadAuthorizationRunsBeforeResolver(t *testing.T) {
	store := &testutil.StubStore{GetProductByNameFunc: func(context.Context, string, string) (*datastore.Product, error) {
		return &datastore.Product{UID: "prod-uid", Name: "widget", Namespace: "acme", CreationActor: "author"}, nil
	}}
	authz := testutil.NewDenyAllAuthZ(t)
	mw := NewAuthorizeWithStore(auth.NewProviderRegistry(nil, authz, nil), store, zap.NewNop())
	by := struct {
		NamespacePath *struct{ Namespace, Name string }
	}{NamespacePath: &struct{ Namespace, Name string }{Namespace: "acme", Name: "widget"}}
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "denied", AuthMethod: "bearer"})
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Query", Field: graphql.CollectedField{Field: &ast.Field{Name: "product"}}, Args: map[string]any{"by": by}})
	called := false
	_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) { called = true; return nil, nil })
	require.Error(t, err)
	assert.False(t, called)
	require.Len(t, authz.Calls, 2)
	assert.Equal(t, "product.read", authz.Calls[0].Action)
	assert.Equal(t, "product.management.read", authz.Calls[1].Action)
	assert.Equal(t, "acme", authz.Resource.Attrs["namespace"])
}

func TestProductListAuthorizationDoesNotDiscloseCrossNamespaceExistence(t *testing.T) {
	authz := testutil.NewDenyAllAuthZ(t)
	mw := NewAuthorizeWithStore(auth.NewProviderRegistry(nil, authz, nil), &testutil.StubStore{GetNamespaceByNameFunc: func(context.Context, string) (*datastore.Namespace, error) {
		return &datastore.Namespace{Name: "private", CreationActor: "namespace-owner"}, nil
	}}, zap.NewNop())
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "other-namespace", AuthMethod: "bearer"})
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Query", Field: graphql.CollectedField{Field: &ast.Field{Name: "products"}}, Args: map[string]any{"namespace": "private"}})
	called := false
	_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) { called = true; return nil, nil })
	require.Error(t, err)
	assert.False(t, called, "the list resolver must not reveal whether private Products exist")
	require.Len(t, authz.Calls, 2)
	assert.Equal(t, "product.list", authz.Calls[0].Action)
	assert.Equal(t, "product.management.list", authz.Calls[1].Action)
	assert.Equal(t, "private", authz.Resource.Attrs["namespace"])
	assert.Equal(t, "namespace-owner", authz.Resource.OwnerSub)
}

func TestProductNodeAuthorizationRunsBeforeResolver(t *testing.T) {
	productID := "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC9wcm9kLXVpZA=="
	store := &testutil.StubStore{GetProductFunc: func(context.Context, string) (*datastore.Product, error) {
		return &datastore.Product{UID: "prod-uid", Name: "widget", Namespace: "acme", CreationActor: "author"}, nil
	}}
	authz := testutil.NewDenyAllAuthZ(t)
	mw := NewAuthorizeWithStore(auth.NewProviderRegistry(nil, authz, nil), store, zap.NewNop())
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "denied", AuthMethod: "bearer"})
	ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Query", Field: graphql.CollectedField{Field: &ast.Field{Name: "node"}}, Args: map[string]any{"id": productID}})
	called := false
	_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) { called = true; return nil, nil })
	require.Error(t, err)
	assert.False(t, called)
	require.Len(t, authz.Calls, 2)
	assert.Equal(t, "product.read", authz.Calls[0].Action)
	assert.Equal(t, "product.management.read", authz.Calls[1].Action)
}

// TestProductAuthorizationCapabilitiesAreAttributedAcrossPrincipalProviders
// keeps Product lifecycle authorization provider-neutral: human sessions,
// service-account JWTs, and the controller's forwarded identity must reach
// the configured provider with the same resource action.  The decision logger
// is deliberately part of the configured path so the audit record contains
// identity and action but never serializes principal claims (which may contain
// credentials or upstream tokens).
func TestProductAuthorizationCapabilitiesAreAttributedAcrossPrincipalProviders(t *testing.T) {
	productID := "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC9wcm9kLXVpZA=="
	store := &testutil.StubStore{
		GetProductFunc: func(context.Context, string) (*datastore.Product, error) {
			return &datastore.Product{UID: "prod-uid", Name: "widget", Namespace: "acme", CreationActor: "alice"}, nil
		},
		GetProductByNameFunc: func(context.Context, string, string) (*datastore.Product, error) {
			return &datastore.Product{UID: "prod-uid", Name: "widget", Namespace: "acme", CreationActor: "alice"}, nil
		},
	}

	for _, tc := range []struct {
		name      string
		principal *auth.Principal
		field     string
		args      map[string]any
		action    string
	}{
		{
			name:      "human author creates product",
			principal: &auth.Principal{Subject: "alice", AuthMethod: "static-users", Claims: map[string]any{"access_token": "must-not-appear"}},
			field:     "createProduct", args: map[string]any{"input": map[string]any{"metadata": map[string]any{"namespace": "acme", "name": "widget"}}}, action: "product.create",
		},
		{
			name:      "service account updates product",
			principal: &auth.Principal{Subject: "serviceaccount:store:author", AuthMethod: "serviceaccount-jwt", Claims: map[string]any{"client_assertion": "must-not-appear"}},
			field:     "updateProduct", args: map[string]any{"input": map[string]any{"metadata": map[string]any{"namespace": "acme", "name": "widget"}}}, action: "product.update",
		},
		{
			name:      "controller writes status",
			principal: &auth.Principal{Subject: "serviceaccount:controllers:gitstore-controller-manager", AuthMethod: "grpc-forwarded", Claims: map[string]any{"authorization": "must-not-appear"}},
			field:     "updateProductStatus", args: map[string]any{"input": map[string]any{"namespace": "acme", "name": "widget"}}, action: "product.status.write",
		},
		{
			name:      "human deletes product",
			principal: &auth.Principal{Subject: "alice", AuthMethod: "static-users"},
			field:     "deleteProduct", args: map[string]any{"input": model.DeleteProductInput{ID: productID}}, action: "product.delete",
		},
		{
			name:      "controller completes product deletion",
			principal: &auth.Principal{Subject: "serviceaccount:controllers:gitstore-controller-manager", AuthMethod: "grpc-forwarded"},
			field:     "completeProductDeletion", args: map[string]any{"input": model.CompleteProductDeletionInput{ID: "Z2lkOi8vR2l0U3RvcmUvUHJvZHVjdC9wcm9kdWN0LTE=", Namespace: "acme", Name: "widget", ResourceVersion: "3"}}, action: "product.purge",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.InfoLevel)
			recording := testutil.NewAllowAllAuthZ()
			configured := auth.NewDecisionLogger(recording, zap.New(core))
			mw := NewAuthorizeWithStore(auth.NewProviderRegistry(nil, configured, nil), store, zap.NewNop())
			ctx := auth.ContextWithPrincipal(context.Background(), tc.principal)
			ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Mutation", Field: graphql.CollectedField{Field: &ast.Field{Name: tc.field}}, Args: tc.args})

			called := false
			_, err := mw.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) { called = true; return nil, nil })
			require.NoError(t, err)
			assert.True(t, called)
			assert.Equal(t, tc.action, recording.Action)
			assert.Equal(t, tc.principal.Subject, logs.All()[0].ContextMap()["subject"])
			assert.Equal(t, tc.action, logs.All()[0].ContextMap()["action"])
			assert.NotContains(t, logs.All()[0].ContextMap(), "claims", "audit fields must be redacted")
			assert.NotContains(t, logs.All()[0].ContextMap(), "access_token", "audit fields must be redacted")
			assert.NotContains(t, logs.All()[0].ContextMap(), "client_assertion", "audit fields must be redacted")
			assert.NotContains(t, logs.All()[0].ContextMap(), "authorization", "audit fields must be redacted")
		})
	}
}
