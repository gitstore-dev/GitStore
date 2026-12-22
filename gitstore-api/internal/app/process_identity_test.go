// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/allowall"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"
)

type identityDenyProvider struct{}

func (identityDenyProvider) Name() string { return "deny" }
func (identityDenyProvider) Authorize(context.Context, *auth.Principal, string, auth.ResourceContext) (auth.Decision, error) {
	return auth.Deny("deny", "test"), nil
}

func TestServerGraphQLIdentityMatchesSDKMetric(t *testing.T) {
	old := otel.GetMeterProvider()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetMeterProvider(provider)
	t.Cleanup(func() { otel.SetMeterProvider(old); _ = provider.Shutdown(context.Background()) })

	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleAdmin}
	cfg.Api.Profiling.URI = "http://127.0.0.1:6060"
	cfg.Api.Profiling.Token = strings.Repeat("x", 32)
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(server.Close)
	server.bootstrap.complete.Store(true)
	registry := server.authReloader.(*providerRegistryRuntime).registry
	registry.Swap(auth.NewChainedAuthN(&webSocketAuthProvider{
		store: server.store, expiresAt: time.Now().Add(time.Minute),
	}), allowall.New(zap.NewNop()), nil)

	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(`{"query":"{ __typename }"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer file-pool-test")
	request.Header.Set(diagnosticTokenHeader, cfg.Api.Profiling.Token)
	request.Header.Set(processInstanceHeader, "forged")
	response := httptest.NewRecorder()
	server.httpServers[0].server.Handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"__typename":"Query"`)
	identity := response.Header().Get(processInstanceHeader)
	require.NotEmpty(t, identity)
	require.NotEqual(t, "forged", identity)

	var data metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &data))
	var identities []string
	for _, scope := range data.ScopeMetrics {
		for _, m := range scope.Metrics {
			if m.Name != "gitstore_api_process_instance_info" {
				continue
			}
			for _, point := range m.Data.(metricdata.Gauge[float64]).DataPoints {
				id, ok := point.Attributes.Value("instance_id")
				require.True(t, ok)
				identities = append(identities, id.AsString())
			}
		}
	}
	require.Equal(t, []string{identity}, identities)
}

func TestProcessIdentityBoundToAuthorizedGraphQLResponse(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: "f009571c-4882-4c54-9828-b45c7f1be834", Name: "shop",
	}))
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(&webSocketAuthProvider{
		store: store, expiresAt: time.Now().Add(time.Minute),
	}), allowall.New(zap.NewNop()), nil)
	token := strings.Repeat("x", 32)
	newHandler := func(instance, diagnosticToken string, registry *auth.ProviderRegistry) http.Handler {
		h, err := NewGraphQLHandler(GraphQLHandlerDeps{
			Store: store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
			ProcessInstanceID: instance, DiagnosticToken: diagnosticToken,
		})
		require.NoError(t, err)
		return h
	}
	first := newHandler("replica-one", token, registry)
	second := newHandler("replica-two", token, registry)
	denied := newHandler("replica-one", token, auth.NewProviderRegistry(auth.NewChainedAuthN(&webSocketAuthProvider{
		store: store, expiresAt: time.Now().Add(time.Minute),
	}), identityDenyProvider{}, nil))
	anonymousHandler := newHandler("replica-one", token, auth.NewProviderRegistry(
		auth.NewChainedAuthN(anonymous.New()), allowall.New(zap.NewNop()), nil))
	request := func(h http.Handler, credentials string, tokens []string, query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(query))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", credentials)
		r.Header.Set(processInstanceHeader, "forged")
		for _, value := range tokens {
			r.Header.Add(diagnosticTokenHeader, value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	query := `{"query":"{ products(namespace:\"shop\",first:250) { edges { node { id } } } }"}`
	for _, tc := range []struct {
		name        string
		handler     http.Handler
		credentials string
		tokens      []string
		query       string
		want        string
	}{
		{"first", first, "Bearer file-pool-test", []string{token}, query, "replica-one"},
		{"second", second, "Bearer file-pool-test", []string{token}, query, "replica-two"},
		{"no token", first, "Bearer file-pool-test", nil, query, ""},
		{"wrong token", first, "Bearer file-pool-test", []string{"wrong"}, query, ""},
		{"duplicate token", first, "Bearer file-pool-test", []string{token, token}, query, ""},
		{"missing authentication", first, "", []string{token}, query, ""},
		{"unauthenticated", first, "Bearer wrong", []string{token}, query, ""},
		{"disabled", newHandler("replica-one", "", registry), "Bearer file-pool-test", []string{token}, query, ""},
		{"anonymous", anonymousHandler, "", []string{token}, `{"query":"{ __typename }"}`, ""},
		{"authorization denied", denied, "Bearer file-pool-test", []string{token}, query, ""},
		{"graphql error", first, "Bearer file-pool-test", []string{token}, `{"query":"{ nonexistentField }"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := request(tc.handler, tc.credentials, tc.tokens, tc.query)
			require.Equal(t, tc.want, w.Header().Get(processInstanceHeader), w.Body.String())
			if tc.want != "" {
				require.Contains(t, w.Body.String(), `"edges":[]`)
				require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
			}
		})
	}
}
