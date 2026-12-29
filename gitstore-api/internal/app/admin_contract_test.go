// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/allowall"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/formatter"
	"go.uber.org/zap"
)

func TestAdminGraphQLResponsesArePrivateNoStore(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	for _, test := range []struct {
		name, method, body, credential, origin, contains string
		status                                           int
	}{
		{"ordinary", http.MethodPost, `{"query":"{ __typename }"}`, "valid", "", `"__typename":"Query"`, 200},
		{"protected", http.MethodPost, `{"query":"{ deploymentDiagnostics { kind } }"}`, "valid", "", `"kind":"DeploymentDiagnostics"`, 200},
		{"mixed", http.MethodPost, `{"query":"{ __typename deploymentDiagnostics { kind } }"}`, "valid", "", `"kind":"DeploymentDiagnostics"`, 200},
		{"invalid credential", http.MethodPost, `{"query":"{ deploymentDiagnostics { kind } }"}`, "invalid", "", `"errors"`, 200},
		{"missing credential", http.MethodPost, `{"query":"{ deploymentDiagnostics { kind } }"}`, "", "", `"errors"`, 200},
		{"invalid JSON", http.MethodPost, `{`, "valid", "", `"errors"`, 500},
		{"invalid GraphQL", http.MethodPost, `{"query":"{ missingField }"}`, "valid", "", `"errors"`, 422},
		{"oversized body", http.MethodPost, strings.Repeat(" ", (1<<20)+1), "valid", "", "REQUEST_TOO_LARGE", 413},
		{"origin denied", http.MethodPost, `{"query":"{ __typename }"}`, "valid", "https://untrusted.example", "", 403},
		{"GET rejected", http.MethodGet, "", "valid", "", "", 405},
		{"unsupported method", http.MethodPut, "", "valid", "", "", 404},
		{"preflight", http.MethodOptions, "", "valid", "", "", 204},
	} {
		t.Run(test.name, func(t *testing.T) {
			request, err := http.NewRequest(test.method, env.server.URL+"/admin/graphql", strings.NewReader(test.body))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/json")
			if test.credential != "" {
				request.Header.Set("Authorization", "Bearer "+test.credential)
			}
			if test.origin != "" {
				request.Header.Set("Origin", test.origin)
			}
			response, err := env.server.Client().Do(request)
			require.NoError(t, err)
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			assert.Equal(t, test.status, response.StatusCode, string(body))
			assert.Contains(t, string(body), test.contains)
			if test.name == "mixed" {
				assert.Contains(t, string(body), `"__typename":"Query"`)
			}
			assert.Equal(t, []string{"private,no-store"}, response.Header.Values("Cache-Control"))
		})
	}
}

type diagnosticsDeniedProvider struct{ auth.AuthZProvider }

func (p diagnosticsDeniedProvider) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if action == auth.ActionDeploymentDiagnosticsRead {
		return auth.Deny(p.Name(), "denied"), nil
	}
	return p.AuthZProvider.Authorize(ctx, principal, action, resource)
}

func TestAdminDeniedDiagnosticsResponsesArePrivateNoStore(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&webSocketAuthProvider{store: env.store, expiresAt: time.Now().Add(time.Minute)}),
		diagnosticsDeniedProvider{allowall.New(zap.NewNop())}, nil,
	)
	handler, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Store: env.store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
	})
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	for _, query := range []string{
		`{ deploymentDiagnostics { status { resolved { adminSchemaDigest } } } }`,
		`{ __typename deploymentDiagnostics { status { resolved { adminSchemaDigest } } } }`,
	} {
		payload, err := json.Marshal(map[string]string{"query": query})
		require.NoError(t, err)
		request, err := http.NewRequest(http.MethodPost, server.URL+"/admin/graphql", bytes.NewReader(payload))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer valid")
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode, string(body))
		require.Contains(t, string(body), `"code":"FORBIDDEN"`)
		require.Contains(t, string(body), `"deploymentDiagnostics":null`)
		require.NotContains(t, string(body), `"adminSchemaDigest":`)
		assert.Equal(t, []string{"private,no-store"}, response.Header.Values("Cache-Control"))
	}
}

func TestAdminIPThrottlingResponsesArePrivateNoStore(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&webSocketAuthProvider{store: env.store, expiresAt: time.Now().Add(time.Minute)}),
		allowall.New(zap.NewNop()), nil,
	)
	handler, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Store: env.store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
		RateLimitPerSecond: 0.000001, RateLimitBurst: 1,
	})
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	for _, status := range []int{http.StatusOK, http.StatusTooManyRequests} {
		request, err := http.NewRequest(http.MethodPost, server.URL+"/admin/graphql", strings.NewReader(`{"query":"{ __typename }"}`))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer valid")
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		require.Equal(t, status, response.StatusCode, string(body))
		require.Equal(t, []string{"private,no-store"}, response.Header.Values("Cache-Control"))
	}
}

func TestAdminCachePolicyDoesNotChangePublicEndpoints(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	public, err := NewStorefrontHandler(config.DefaultEndpoint("storefront"), config.RateLimitConfig{}, nil)
	require.NoError(t, err)
	server := httptest.NewServer(public)
	t.Cleanup(server.Close)
	for _, test := range []struct {
		url, method string
		status      int
	}{
		{env.server.URL + "/admin/playground", http.MethodGet, 200},
		{server.URL + "/storefront/playground", http.MethodGet, 200},
		{server.URL + "/storefront/graphql", http.MethodPost, 503},
	} {
		request, err := http.NewRequest(test.method, test.url, nil)
		require.NoError(t, err)
		request.Header.Set("Authorization", "Bearer valid")
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		require.Equal(t, test.status, response.StatusCode)
		require.Equal(t, []string{"no-store"}, response.Header.Values("Cache-Control"))
	}
}

func TestDeploymentDiagnosticsReportsActualAdminSchemaDigest(t *testing.T) {
	var schema bytes.Buffer
	formatter.NewFormatter(&schema, formatter.WithComments()).FormatSchema(generated.NewExecutableSchema(generated.Config{}).Schema())
	digest := sha256.Sum256(schema.Bytes())
	expected := hex.EncodeToString(digest[:])
	require.Len(t, expected, 64)

	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	request, err := http.NewRequest(http.MethodPost, env.server.URL+"/admin/graphql",
		strings.NewReader(`{"query":"{ deploymentDiagnostics { status { resolved { adminSchemaDigest } } } }"}`))
	require.NoError(t, err)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer valid")
	response, err := env.server.Client().Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode, string(body))
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"adminSchemaDigest":"`+expected+`"}}}}}`, string(body))
}

func TestDeploymentDiagnosticsReportsCurrentDiscoveryRevision(t *testing.T) {
	discoveryRuntime, err := newDiscoveryRuntime(
		config.DiscoveryConfig{Enabled: true, ProfileID: "test"},
		config.AdvertisedEndpoints{}, nil, registeredDiscoveryCapabilities(),
	)
	require.NoError(t, err)
	public := httptest.NewRecorder()
	discoveryRuntime.ServeHTTP(public, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, public.Code)
	revision := strings.Trim(public.Header().Get("ETag"), `"`)
	require.NotEmpty(t, revision)

	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&webSocketAuthProvider{store: env.store, expiresAt: time.Now().Add(time.Minute)}),
		allowall.New(zap.NewNop()), nil,
	)
	handler, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Store: env.store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
		PublicationRevision: discoveryRuntime.handler.PublicationRevision,
		MetadataRefresh:     discoveryRuntime.metadataRefreshSummary,
	})
	require.NoError(t, err)
	read := func() string {
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(
			`{"query":"{ deploymentDiagnostics { status { resolved { publicationRevision } } } }"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer valid")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		return response.Body.String()
	}
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"publicationRevision":"`+revision+`"}}}}}`, read())
	require.NoError(t, discoveryRuntime.Withdraw())
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"publicationRevision":null}}}}}`, read())
}

func TestDeploymentDiagnosticsMetadataRefreshGraphQL(t *testing.T) {
	runtime, err := newDiscoveryRuntime(config.DiscoveryConfig{}, config.AdvertisedEndpoints{}, nil, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	require.NoError(t, runtime.metadata.Configure([]discovery.MetadataSource{{
		ID: "internal-provider", DiscoveryURI: "https://private.example/secret", IssuerURI: "https://private.example",
	}}))
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&webSocketAuthProvider{store: env.store, expiresAt: time.Now().Add(time.Minute)}),
		allowall.New(zap.NewNop()), nil,
	)
	handler, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Store: env.store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
		MetadataRefresh: runtime.metadataRefreshSummary,
	})
	require.NoError(t, err)
	read := func() string {
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(
			`{"query":"{ deploymentDiagnostics { status { resolved { metadataRefresh { configured fresh expired pending failed degraded } } } } }"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer valid")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Body.String()
	}
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"metadataRefresh":{"configured":1,"fresh":0,"expired":0,"pending":1,"failed":0,"degraded":true}}}}}}`, read())
	runtime.invalidateConfig()
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"metadataRefresh":null}}}}}`, read())
	require.NoError(t, runtime.Update(config.DiscoveryConfig{}))
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"metadataRefresh":{"configured":0,"fresh":0,"expired":0,"pending":0,"failed":0,"degraded":false}}}}}}`, read())
	require.Error(t, runtime.Update(config.DiscoveryConfig{Enabled: true, ProfileID: "test", RequiredFeatures: []string{"unknown@1"}}))
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"metadataRefresh":null}}}}}`, read())
	require.Error(t, runtime.Update(config.DiscoveryConfig{Enabled: true}))
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"metadataRefresh":null}}}}}`, read())
	require.NoError(t, runtime.Update(config.DiscoveryConfig{}))
	require.JSONEq(t, `{"data":{"deploymentDiagnostics":{"status":{"resolved":{"metadataRefresh":{"configured":0,"fresh":0,"expired":0,"pending":0,"failed":0,"degraded":false}}}}}}`, read())
}

func TestDeploymentDiagnosticsReportsGitTransportFailure(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&webSocketAuthProvider{store: env.store, expiresAt: time.Now().Add(time.Minute)}),
		allowall.New(zap.NewNop()), nil,
	)
	handler, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Store: env.store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
		GitTransportReady: func(context.Context) error { return errors.New("private Git endpoint") },
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(
		`{"query":"{ deploymentDiagnostics { status { conditions { type status } resolved { components { id conditions { status message } } } } } }"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer valid")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var body struct {
		Data struct {
			DeploymentDiagnostics struct {
				Status struct {
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
					} `json:"conditions"`
					Resolved struct {
						Components []struct {
							ID         string `json:"id"`
							Conditions []struct {
								Status string `json:"status"`
							} `json:"conditions"`
						} `json:"components"`
					} `json:"resolved"`
				} `json:"status"`
			} `json:"deploymentDiagnostics"`
		} `json:"data"`
		Errors []any `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Empty(t, body.Errors, response.Body.String())
	status := body.Data.DeploymentDiagnostics.Status
	require.Len(t, status.Conditions, 1)
	require.Equal(t, "Ready", status.Conditions[0].Type)
	require.Equal(t, "FALSE", status.Conditions[0].Status)
	found := false
	for _, component := range status.Resolved.Components {
		if component.ID == "git_transport" {
			found = true
			require.Len(t, component.Conditions, 1)
			require.Equal(t, "FALSE", component.Conditions[0].Status)
		}
	}
	require.True(t, found, response.Body.String())
	require.NotContains(t, response.Body.String(), "private Git endpoint")
}

func TestAdminRejectsStorefrontIDsBeforeTypedLookup(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	id := base64.StdEncoding.EncodeToString([]byte("gid://GitStore/StorefrontProduct/public-uid"))
	for _, field := range []string{"product", "file", "category", "collection", "productVariant", "repository", "namespace"} {
		t.Run(field, func(t *testing.T) {
			query := `query($id:ID!){` + field + `(by:{id:$id}){id}}`
			body, err := json.Marshal(map[string]any{"query": query, "variables": map[string]any{"id": id}})
			require.NoError(t, err)
			r, err := http.NewRequest(http.MethodPost, env.server.URL+"/admin/graphql", strings.NewReader(string(body)))
			require.NoError(t, err)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer valid")
			response, err := env.server.Client().Do(r)
			require.NoError(t, err)
			data, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			require.NoError(t, err)
			require.Equal(t, 200, response.StatusCode, string(data))
			require.Contains(t, string(data), `"code":"NOT_FOUND"`)
		})
	}
}

func TestAdminPrincipalQuotaReturnsHTTP429(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	profile := config.DefaultEndpoint("admin")
	profile.Limits.PrincipalBurst = 1
	profile.Limits.PrincipalPerSecond = 0.000001
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(anonymous.New()), allowall.New(zap.NewNop()), nil)
	h, err := NewGraphQLHandler(GraphQLHandlerDeps{Endpoint: profile, Store: store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator()})
	require.NoError(t, err)
	for _, status := range []int{200, 429} {
		r := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(`{"query":"{ __typename }"}`))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		require.Equal(t, "private,no-store", w.Result().Header.Get("Cache-Control"))
		if status == 429 {
			require.Contains(t, w.Body.String(), "THROTTLED")
		}
	}
}

func TestDirectGraphQLHandlerUsesConfiguredRateLimitDefaults(t *testing.T) {
	require.Equal(t, config.RateLimitConfig{PerSecond: 500, Burst: 1000}, (GraphQLHandlerDeps{}).rateLimitConfig())

	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(anonymous.New()), allowall.New(zap.NewNop()), nil)
	h, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Endpoint: config.DefaultEndpoint("admin"),
		Store:    store,
		Registry: registry,
		Logger:   zap.NewNop(),
		IDs:      apiruntime.NewSequenceIDGenerator(),
	})
	require.NoError(t, err)

	for range 101 {
		r := httptest.NewRequest(http.MethodOptions, "/admin/graphql", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		require.Equal(t, http.StatusNoContent, w.Code)
	}
}

func TestPersistedDocumentsAreOwnedByEachExecutor(t *testing.T) {
	first := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	second := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	query := "{ __typename }"
	digest := sha256.Sum256([]byte(query))
	extensions := map[string]any{"persistedQuery": map[string]any{"version": 1, "sha256Hash": hex.EncodeToString(digest[:])}}
	request := func(origin string, includeQuery bool) string {
		payload := map[string]any{"extensions": extensions}
		if includeQuery {
			payload["query"] = query
		}
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		r, err := http.NewRequest(http.MethodPost, origin+"/admin/graphql", strings.NewReader(string(body)))
		require.NoError(t, err)
		r.Header.Set("Authorization", "Bearer valid")
		r.Header.Set("Content-Type", "application/json")
		response, err := first.server.Client().Do(r)
		require.NoError(t, err)
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return string(data)
	}
	require.Contains(t, request(first.server.URL, true), `"__typename":"Query"`)
	require.Contains(t, request(first.server.URL, false), `"__typename":"Query"`)
	require.Contains(t, request(second.server.URL, false), "PersistedQueryNotFound")
}

func TestPersistedCacheHitsReapplyCurrentVariableBounds(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	query := `query($ids:[ID!]!){nodes(ids:$ids){__typename}}`
	digest := sha256.Sum256([]byte(query))
	for _, count := range []int{0, 51} {
		payload := map[string]any{"variables": map[string]any{"ids": make([]string, count)}, "extensions": map[string]any{"persistedQuery": map[string]any{"version": 1, "sha256Hash": hex.EncodeToString(digest[:])}}}
		if count == 0 {
			payload["query"] = query
		}
		body, err := json.Marshal(payload)
		require.NoError(t, err)
		r, err := http.NewRequest(http.MethodPost, env.server.URL+"/admin/graphql", strings.NewReader(string(body)))
		require.NoError(t, err)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer valid")
		response, err := env.server.Client().Do(r)
		require.NoError(t, err)
		data, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		if count == 0 {
			require.Equal(t, 200, response.StatusCode)
			require.Contains(t, string(data), `"nodes":[]`)
		} else {
			require.Equal(t, 422, response.StatusCode)
			require.Contains(t, string(data), "MAX_NODE_IDS_EXCEEDED")
		}
	}
}

func TestAdminDocumentSizeExactBoundaryAndOneOver(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	for _, extra := range []int{0, 1} {
		query := "{" + strings.Repeat(" ", (64<<10)-len("{__typename}")+extra) + "__typename}"
		body, err := json.Marshal(map[string]any{"query": query})
		require.NoError(t, err)
		r, err := http.NewRequest(http.MethodPost, env.server.URL+"/admin/graphql", strings.NewReader(string(body)))
		require.NoError(t, err)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer valid")
		response, err := env.server.Client().Do(r)
		require.NoError(t, err)
		data, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		if extra == 0 {
			require.Equal(t, 200, response.StatusCode, string(data))
		} else {
			require.Equal(t, 422, response.StatusCode)
			require.Contains(t, string(data), "MAX_DOCUMENT_SIZE_EXCEEDED")
		}
	}
}

func TestAdminParserTokenLimitExactBoundaryAndOneOver(t *testing.T) {
	for _, limit := range []int{3, 2} {
		env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute), func(profile *config.EndpointConfig) { profile.Limits.ParserTokens = limit })
		r, err := http.NewRequest(http.MethodPost, env.server.URL+"/admin/graphql", strings.NewReader(`{"query":"{__typename}"}`))
		require.NoError(t, err)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer valid")
		response, err := env.server.Client().Do(r)
		require.NoError(t, err)
		data, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		require.NoError(t, err)
		if limit == 3 {
			require.Equal(t, 200, response.StatusCode, string(data))
		} else {
			require.Equal(t, 422, response.StatusCode, string(data))
			require.Contains(t, string(data), "exceeded token limit")
		}
	}
}

func TestAdminIntrospectionRequiresAuthenticatedPrincipal(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(anonymous.New()), allowall.New(zap.NewNop()), nil)
	h, err := NewGraphQLHandler(GraphQLHandlerDeps{Store: store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(), ResourceJournal: store.(datastore.ResourceWatchCapable).ResourceWatchJournal()})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(`{"query":"{ __schema { queryType { name } } }"}`))
	r.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, r)
	require.NotContains(t, w.Body.String(), `"name":"Query"`, w.Body.String())
	require.Contains(t, w.Body.String(), `"errors"`)
	require.Contains(t, w.Body.String(), `"code":"UNAUTHENTICATED"`)
}

func TestAuthenticatedAdminIntrospectionRemainsAvailable(t *testing.T) {
	env := newWebSocketTestEnvironment(t, time.Now().Add(time.Minute))
	r, err := http.NewRequest(http.MethodPost, env.server.URL+"/admin/graphql", strings.NewReader(`{"query":"{ __schema { queryType { name } } }"}`))
	require.NoError(t, err)
	r.Header.Set("Authorization", "Bearer valid")
	r.Header.Set("Content-Type", "application/json")
	response, err := env.server.Client().Do(r)
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
}
