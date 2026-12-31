// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCurrentUserUsesOnlyAuthenticatedTrustedIdentity(t *testing.T) {
	tests := []struct {
		name      string
		principal *auth.Principal
		wantError bool
	}{
		{
			name:      "missing",
			wantError: true,
		},
		{
			name:      "anonymous",
			principal: &auth.Principal{Subject: "anon", AuthMethod: "none"},
			wantError: true,
		},
		{
			name:      "invalid",
			principal: &auth.Principal{Subject: "alice\ninvalid", AuthMethod: "static-users"},
			wantError: true,
		},
		{
			name:      "expired",
			principal: &auth.Principal{Subject: "alice", AuthMethod: "static-users", ExpiresAt: time.Now().Add(-time.Second)},
			wantError: true,
		},
		{
			name:      "trusted",
			principal: &auth.Principal{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:group:readers"}},
		},
	}

	root := &Resolver{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.principal != nil {
				ctx = auth.ContextWithPrincipal(ctx, tt.principal)
			}
			current, err := root.Query().Me(ctx)
			if tt.wantError {
				require.Nil(t, current)
				require.ErrorContains(t, err, "authentication required")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "authentication.gitstore.dev/v1beta1", current.APIVersion)
			require.Equal(t, "CurrentUser", current.Kind)
			require.Equal(t, tt.principal.Subject, current.Subject)
			require.Nil(t, current.Metadata)
			require.Nil(t, current.SelfAccessReviews)
		})
	}
}

func TestSelfIdentityOverridesAreRejectedBeforeReviewEffects(t *testing.T) {
	const reviewsQuery = `query($reviews:[SelfSubjectAccessReviewInput!]!){
		  me { subject selfAccessReviews(reviews:$reviews) { spec { principal { subject groups } } } }
		}`
	for _, test := range []struct {
		name      string
		query     string
		field     string
		value     any
		wantError bool
	}{
		{name: "trusted identity and directory groups", query: reviewsQuery},
		{name: "me subject", query: `{ me(subject:"mallory") { subject } }`, wantError: true},
		{name: "me groups", query: `{ me(groups:["system:masters"]) { subject } }`, wantError: true},
		{name: "literal review subject", query: `{ me { selfAccessReviews(reviews:[{spec:{action:"product.list",subject:"mallory",target:{inNamespace:{name:"shop"}}}}]) { kind } } }`, wantError: true},
		{name: "literal review groups", query: `{ me { selfAccessReviews(reviews:[{spec:{action:"product.list",groups:["system:masters"],target:{inNamespace:{name:"shop"}}}}]) { kind } } }`, wantError: true},
		{name: "variable review subject", query: reviewsQuery, field: "subject", value: "mallory", wantError: true},
		{name: "variable review groups", query: reviewsQuery, field: "groups", value: []string{"system:masters"}, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, provider, directory, store := selfContractFixture(t)
			principal := selfReviewIngress(t, root, &auth.Principal{
				Subject: "alice", AuthMethod: "static-users",
				Groups: []string{"system:authenticated", "system:group:forged"},
			})
			var variables map[string]any
			if test.query == reviewsQuery {
				spec := map[string]any{"action": "product.list", "target": map[string]any{"inNamespace": map[string]any{"name": "shop"}}}
				if test.field != "" {
					spec[test.field] = test.value
				}
				variables = map[string]any{"reviews": []any{map[string]any{"spec": spec}}}
			}
			payload, err := json.Marshal(map[string]any{"query": test.query, "variables": variables})
			require.NoError(t, err)
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			guard := security.NewAuthorizeWithStore(root.registry, root.store, zap.NewNop())
			server.AroundOperations(guard.GraphQLAuthorizer)
			server.AroundFields(guard.GraphQLFieldAuthorizer)
			server.AroundResponses(guard.GraphQLResponseAuthorizer)
			request := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(auth.ContextWithPrincipal(request.Context(), principal))
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			var result map[string]any
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result), response.Body.String())
			if test.wantError {
				require.NotEmpty(t, result["errors"])
				require.Zero(t, directory.calls, "invalid identity overrides must precede directory enrichment")
				require.Zero(t, provider.capabilityCalls)
				require.Zero(t, provider.beginCalls)
				require.Zero(t, provider.pinCalls)
				require.Zero(t, store.namespaceReads)
				return
			}
			require.Empty(t, result["errors"], response.Body.String())
			me := result["data"].(map[string]any)["me"].(map[string]any)
			require.Equal(t, "alice", me["subject"])
			review := me["selfAccessReviews"].([]any)[0].(map[string]any)
			reviewPrincipal := review["spec"].(map[string]any)["principal"].(map[string]any)
			require.Equal(t, "alice", reviewPrincipal["subject"])
			require.Contains(t, reviewPrincipal["groups"], "system:group:directory-readers")
			require.NotContains(t, reviewPrincipal["groups"], "system:group:forged")
			require.Equal(t, 1, provider.beginCalls)
		})
	}
}
