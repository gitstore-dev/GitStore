// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	gitv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/git/v1"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/gitstore-dev/gitstore/api/internal/githttp"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type discoveryOIDCGitClient struct{}

func (discoveryOIDCGitClient) InfoRefs(_ context.Context, _ string, service gitv1.Service) ([]byte, gitv1.Service, error) {
	return []byte("001e# service=git-upload-pack\n0000"), service, nil
}
func (discoveryOIDCGitClient) UploadPack(context.Context, string, []byte) (io.Reader, error) {
	return strings.NewReader(""), nil
}
func (discoveryOIDCGitClient) ReceivePack(context.Context, string, io.Reader) ([]byte, error) {
	return nil, nil
}

func TestPublishedOIDCBindingsAuthenticateAllTransports(t *testing.T) {
	issuer := testutil.NewOIDCIssuer(t)
	audience := "https://resources.example.test/gitstore"
	verifier := config.OIDCConfig{IssuerURI: issuer.Server.URL, Audience: audience}
	provider := issuer.Provider(t, verifier.Audience)
	env := newWebSocketTestEnvironmentWithAuth(t, time.Now().Add(time.Minute), provider)
	store := &testutil.StubStore{
		GetNamespaceByNameFunc: func(_ context.Context, name string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "namespace-id", Name: name}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: "repository-id"}, nil
		},
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "shop"}, nil
		},
	}
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(provider), testutil.NewAllowAllAuthZ(), nil)
	gitServer := httptest.NewServer(githttp.NewMux(githttp.SmartHttpDeps{
		GitClient: discoveryOIDCGitClient{}, Store: store, Logger: zap.NewNop(),
		Ids: apiruntime.NewSequenceIDGenerator(), Registry: registry,
	}))
	defer gitServer.Close()

	binding := func(delivery string) config.DiscoveryEndpointAuthentication {
		return config.DiscoveryEndpointAuthentication{
			AnonymousAccess: "operation_dependent",
			Credentials: []config.DiscoveryCredential{{
				ProviderID: "company", Scheme: "bearer", Deliveries: []string{delivery},
				ClientProfileIDs: []string{"cli"}, AcceptedAudiences: []string{audience},
			}},
		}
	}
	settings := config.DiscoveryConfig{
		Enabled: true, ProfileID: "integration", AllowLocalHTTP: true,
		Providers: []config.DiscoveryProvider{{
			ID: "company", DisplayName: "Company", Kind: "oidc",
			ApprovedHosts: []string{"127.0.0.1"},
			Profiles: []config.DiscoveryClientProfile{{
				ID: "cli", ApplicationKind: "native", BootstrapMethod: "pre_registered", ClientID: "gitstore",
				Scopes: []string{"openid"}, TokenEndpointAuthMethod: "none",
				Callbacks: []config.DiscoveryCallbackConstraints{
					{Kind: "loopback", Host: "127.0.0.1", Path: "/callback", DynamicPort: true},
					{Kind: "loopback", Host: "localhost", Path: "/callback", DynamicPort: true},
				},
				ResourceTarget: &config.DiscoveryResourceTarget{Parameter: "resource", Value: audience, Grants: []string{"authorization_code"}},
				Flows:          []string{"authorization_code_pkce"},
			}},
		}},
		Endpoints: []config.DiscoveryEndpoint{
			{ID: "admin", Role: "admin", Protocol: "graphql-over-http", Authentication: binding("authorization_header")},
			{ID: "subscriptions", Role: "admin", Protocol: "graphql-transport-ws", Authentication: binding("connection_init_authorization")},
			{ID: "git", Role: "git", Protocol: "git-smart-http", Authentication: binding("authorization_header")},
		},
	}
	advertised := config.AdvertisedEndpoints{
		Admin:   config.AdvertisedEndpoint{URI: env.server.URL + "/admin/graphql", Disclose: true},
		GitHTTP: config.AdvertisedEndpoint{URI: gitServer.URL, Disclose: true},
	}
	runtime, err := newDiscoveryRuntime(settings, advertised, []string{"oidc"}, registeredDiscoveryCapabilities(), verifier)
	require.NoError(t, err)
	runtime.Start(t.Context())
	defer runtime.Close()
	discoveryServer := httptest.NewServer(runtime.handler)
	defer discoveryServer.Close()

	var document struct {
		Authentication struct {
			Providers []discovery.Provider `json:"providers"`
		} `json:"authentication"`
		Endpoints []discovery.Endpoint `json:"endpoints"`
	}
	require.Eventually(t, func() bool {
		response, err := http.Get(discoveryServer.URL + discoveryPath)
		if err != nil {
			return false
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&document) != nil {
			return false
		}
		return len(document.Authentication.Providers) == 1 && document.Authentication.Providers[0].MetadataState == "AVAILABLE"
	}, 5*time.Second, 20*time.Millisecond)
	published := document.Authentication.Providers[0]
	require.Equal(t, "company", published.ID)
	require.NotNil(t, published.Metadata)
	require.Equal(t, issuer.Server.URL, published.Metadata.Issuer)
	require.Equal(t, issuer.Server.URL+"/.well-known/openid-configuration", published.DiscoveryURI)
	require.Len(t, published.ClientProfiles, 1)
	profile := published.ClientProfiles[0]
	require.Equal(t, "cli", profile.ID)
	require.Equal(t, "PRE_REGISTERED", profile.Bootstrap.Method)
	require.Len(t, profile.Callbacks, 2)
	require.NotNil(t, profile.ResourceTarget)
	require.Equal(t, audience, profile.ResourceTarget.Value)
	require.Len(t, profile.Flows, 1)
	require.Equal(t, "AVAILABLE", profile.Flows[0].Availability)

	endpoints := map[string]discovery.Endpoint{}
	for _, endpoint := range document.Endpoints {
		require.Len(t, endpoint.Authentication.Credentials, 1)
		credential := endpoint.Authentication.Credentials[0]
		require.Equal(t, published.ID, credential.ProviderID)
		require.Equal(t, "BEARER", credential.Scheme)
		require.Equal(t, []string{profile.ID}, credential.ClientProfileIDs)
		require.Equal(t, []string{profile.ResourceTarget.Value}, credential.AcceptedAudiences)
		endpoints[endpoint.Protocol] = endpoint
	}
	require.Len(t, endpoints, 3)
	token := issuer.Token(t, profile.ResourceTarget.Value)
	wrongAudience := issuer.Token(t, "https://resources.example.test/other")
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("oidc-user:"+token))

	git := endpoints["git-smart-http"]
	require.Equal(t, []string{"AUTHORIZATION_HEADER"}, git.Authentication.Credentials[0].Deliveries)
	gitURL := strings.ReplaceAll(strings.ReplaceAll(git.URITemplate, "{namespace}", url.PathEscape("shop")), "{repository}", url.PathEscape("catalog")) + "/info/refs?service=git-upload-pack"
	gitRequest := func(authorization string) int {
		req, err := http.NewRequest(http.MethodGet, gitURL, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", authorization)
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		return response.StatusCode
	}
	require.Equal(t, http.StatusOK, gitRequest("Bearer "+token))
	require.Equal(t, http.StatusUnauthorized, gitRequest("Bearer "+wrongAudience))
	require.Equal(t, http.StatusUnauthorized, gitRequest(basic))

	admin := endpoints["graphql-over-http"]
	require.Equal(t, []string{"AUTHORIZATION_HEADER"}, admin.Authentication.Credentials[0].Deliveries)
	graphQL := func(authorization string) map[string]any {
		req, err := http.NewRequest(http.MethodPost, admin.URI, strings.NewReader(`{"query":"{ __typename }"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authorization)
		response, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		var payload map[string]any
		require.NoError(t, json.NewDecoder(response.Body).Decode(&payload))
		return payload
	}
	accepted := graphQL("Bearer " + token)
	require.Empty(t, accepted["errors"])
	require.NotEmpty(t, accepted["data"])
	require.NotEmpty(t, graphQL("Bearer " + wrongAudience)["errors"])
	require.NotEmpty(t, graphQL(basic)["errors"])

	ws := endpoints["graphql-transport-ws"]
	require.Equal(t, []string{"CONNECTION_INIT_AUTHORIZATION"}, ws.Authentication.Credentials[0].Deliveries)
	connect := func(authorization string) (map[string]any, error) {
		dialer := websocket.Dialer{Subprotocols: []string{"graphql-transport-ws"}}
		conn, response, err := dialer.Dial(ws.URI, nil)
		require.NoError(t, err)
		if response != nil {
			defer response.Body.Close()
		}
		defer conn.Close()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
		return startWebSocketInit(t, conn, map[string]any{"Authorization": authorization})
	}
	ack, err := connect("Bearer " + token)
	require.NoError(t, err)
	require.Equal(t, "connection_ack", ack["type"])
	for _, authorization := range []string{"Bearer " + wrongAudience, basic} {
		ack, err := connect(authorization)
		if err == nil {
			require.NotEqual(t, "connection_ack", ack["type"])
		}
	}
}
