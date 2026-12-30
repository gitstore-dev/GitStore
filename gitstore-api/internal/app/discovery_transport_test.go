// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/allowall"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/wsregistry"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func t004PasswordEnvironment(t *testing.T) *webSocketTestEnvironment {
	t.Helper()
	provider, err := staticusers.New(config.AuthConfig{
		StaticUsers: config.StaticUsersConfig{
			UsersFile: testSimpleUsersFile(t),
			JWT: config.JWTConfig{
				Secret: "isolated-t004-signing-key", Issuer: "gitstore", TTL: time.Hour,
			},
		},
	}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(provider.Shutdown)
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	connections := wsregistry.New()
	router, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Endpoint: config.DefaultEndpoint("admin"), Store: store, Logger: zap.NewNop(),
		Registry:        auth.NewProviderRegistry(auth.NewChainedAuthN(provider, anonymous.New()), allowall.New(zap.NewNop()), provider),
		IDs:             apiruntime.NewSequenceIDGenerator(),
		ResourceJournal: store.(datastore.ResourceWatchCapable).ResourceWatchJournal(),
		NamespaceWatch: config.WatchJournalConfig{
			Subscriber:   config.SubscriberWatchConfig{Buffer: 16},
			Materializer: config.MaterializerWatchConfig{MaxLag: 60 * time.Second},
		},
		ConnectionRegistry: connections,
	})
	require.NoError(t, err)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	return &webSocketTestEnvironment{server: server, store: store, connections: connections}
}

func TestT004IsolatedPasswordHTTPAndWebSocketBindings(t *testing.T) {
	env := t004PasswordEnvironment(t)
	settings := passwordDiscoverySettings()
	settings.AllowLocalHTTP = true
	settings.Endpoints[0].Authentication.Credentials = append(
		settings.Endpoints[0].Authentication.Credentials,
		config.DiscoveryCredential{ProviderID: "users", Scheme: "bearer", Deliveries: []string{"authorization_header"}},
	)
	settings.Endpoints = append(settings.Endpoints, config.DiscoveryEndpoint{
		ID: "socket", Role: "admin", Protocol: "graphql-transport-ws",
		Authentication: config.DiscoveryEndpointAuthentication{
			AnonymousAccess: "operation_dependent",
			Credentials: []config.DiscoveryCredential{{
				ProviderID: "users", Scheme: "bearer", Deliveries: []string{"connection_init_authorization"},
			}},
		},
	})
	publication, err := settings.Publication(config.AdvertisedEndpoints{
		Admin: config.AdvertisedEndpoint{URI: env.server.URL + "/admin/graphql", Disclose: true},
	}, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	published, err := discovery.New(publication)
	require.NoError(t, err)
	document := httptest.NewRecorder()
	published.ServeHTTP(document, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, document.Code)
	var bindings struct {
		Endpoints []discovery.Endpoint `json:"endpoints"`
	}
	require.NoError(t, json.Unmarshal(document.Body.Bytes(), &bindings))
	require.Len(t, bindings.Endpoints, 2)
	require.Equal(t, publication.Endpoints[0].Authentication, bindings.Endpoints[0].Authentication)
	require.Equal(t, publication.Endpoints[1].Authentication, bindings.Endpoints[1].Authentication)

	client := env.server.Client()
	client.Timeout = 3 * time.Second
	post := func(query, authorization, cookie string) map[string]any {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": query})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, bindings.Endpoints[0].URI, strings.NewReader(string(body)))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", authorization)
		request.Header.Set("Cookie", cookie)
		response, err := client.Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var result map[string]any
		require.NoError(t, json.NewDecoder(response.Body).Decode(&result))
		return result
	}
	login := post(`mutation { login(input:{username:"admin",password:"admin123"}) { token { accessToken } } }`, "", "")
	require.Empty(t, login["errors"])
	token := login["data"].(map[string]any)["login"].(map[string]any)["token"].(map[string]any)["accessToken"].(string)
	require.NotEmpty(t, token)
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:admin123"))
	for _, authorization := range []string{basic, "Bearer " + token} {
		result := post(`{ me { subject } }`, authorization, "")
		require.Empty(t, result["errors"])
		require.Equal(t, "admin", result["data"].(map[string]any)["me"].(map[string]any)["subject"])
	}
	for _, test := range []struct{ authorization, cookie string }{
		{"Basic " + base64.StdEncoding.EncodeToString([]byte("admin:wrong")), ""},
		{"Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+token)), ""},
		{"Digest " + token, ""},
		{"", "Authorization=Bearer " + token},
	} {
		require.NotEmpty(t, post(`{ me { subject } }`, test.authorization, test.cookie)["errors"])
	}

	conn := env.dial(t)
	require.Equal(t, "connection_ack", initWebSocket(t, conn, map[string]any{"Authorization": "Bearer " + token})["type"])
	require.NoError(t, conn.WriteJSON(map[string]any{
		"id": "identity", "type": "subscribe", "payload": map[string]any{"query": "{ me { subject } }"},
	}))
	var message map[string]any
	require.NoError(t, conn.ReadJSON(&message))
	require.Equal(t, "next", message["type"])
	payload := message["payload"].(map[string]any)
	require.Empty(t, payload["errors"])
	require.Equal(t, "admin", payload["data"].(map[string]any)["me"].(map[string]any)["subject"])
	require.NoError(t, conn.Close())
	for _, authorization := range []string{
		"Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+token)),
		"Bearer invalid", "Digest " + token,
	} {
		_, err := startWebSocketInit(t, env.dial(t), map[string]any{"Authorization": authorization})
		var closed *websocket.CloseError
		require.ErrorAs(t, err, &closed)
	}
	socket := "ws" + strings.TrimPrefix(env.server.URL, "http") + "/admin/graphql"
	upgrade, _, err := (&websocket.Dialer{Subprotocols: []string{"graphql-transport-ws"}, HandshakeTimeout: 3 * time.Second}).
		DialContext(t.Context(), socket, http.Header{"Authorization": {"Bearer " + token}})
	require.NoError(t, err)
	defer upgrade.Close()
	require.NoError(t, upgrade.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, err = startWebSocketInit(t, upgrade, nil)
	var closed *websocket.CloseError
	require.ErrorAs(t, err, &closed, "upgrade credentials cannot replace the advertised init delivery")
}

func TestT004IsolatedProxyPathAndMethodAllowlist(t *testing.T) {
	env := t004PasswordEnvironment(t)
	target, err := url.Parse(env.server.URL)
	require.NoError(t, err)
	reverse := httputil.NewSingleHostReverseProxy(target)
	private := httptest.NewUnstartedServer(nil)
	public := httptest.NewUnstartedServer(nil)
	public.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/edge"+discoveryPath ||
			r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			http.NotFound(w, r)
			return
		}
		r.URL.Path = discoveryPath
		r.URL.RawPath = ""
		reverse.ServeHTTP(w, r)
	})
	public.Start()
	t.Cleanup(public.Close)
	publication := discovery.Config{
		Enabled: true, ProfileID: "isolated-proxy", AllowLocalHTTP: true,
		Disclosure: discovery.Disclosure{Admin: public.URL + "/edge/admin/graphql"},
		Endpoints: []discovery.Endpoint{{
			ID: "admin", Role: "admin", Protocol: "graphql-over-http",
			URI:            public.URL + "/edge/admin/graphql",
			Authentication: discovery.EndpointAuthentication{AnonymousAccess: "operation_dependent"},
		}},
	}
	published, err := discovery.New(publication)
	require.NoError(t, err)
	private.Config.Handler = adminDiscoveryHandler(env.server.Config.Handler, published, published.AdmissionHandler, nil)
	private.Start()
	t.Cleanup(private.Close)
	privateTarget, err := url.Parse(private.URL)
	require.NoError(t, err)
	reverse = httputil.NewSingleHostReverseProxy(privateTarget)

	client := public.Client()
	client.Timeout = 3 * time.Second
	request := func(method, path string) (int, http.Header, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, public.URL+path, nil)
		require.NoError(t, err)
		response, err := client.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		return response.StatusCode, response.Header, string(body)
	}
	status, headers, body := request(http.MethodGet, "/edge"+discoveryPath)
	require.Equal(t, http.StatusOK, status)
	require.NotEmpty(t, headers.Get("ETag"))
	require.Contains(t, body, public.URL+"/edge/admin/graphql")
	require.NotContains(t, body, private.URL)
	for _, test := range []struct {
		method string
		status int
	}{{http.MethodHead, http.StatusOK}, {http.MethodOptions, http.StatusNoContent}} {
		status, _, body := request(test.method, "/edge"+discoveryPath)
		require.Equal(t, test.status, status)
		require.Empty(t, body)
	}
	for _, path := range []string{"/edge/admin/graphql", "/edge/metrics", "/edge" + discoveryPath + "/extra", discoveryPath} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodOptions} {
			status, _, _ := request(method, path)
			require.Equal(t, http.StatusNotFound, status)
		}
	}
	status, _, _ = request(http.MethodPost, "/edge"+discoveryPath)
	require.Equal(t, http.StatusNotFound, status)
}
