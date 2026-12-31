// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/allowall"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/wsregistry"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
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

const isolatedReviewPassword = "isolated-review-test-password"

func t046IsolatedRBAC(t *testing.T, authentication auth.AuthNProvider) (datastore.Datastore, *auth.ProviderRegistry, *admission.RBACValidator) {
	t.Helper()
	password, err := bcrypt.GenerateFromPassword([]byte(isolatedReviewPassword), bcrypt.MinCost)
	require.NoError(t, err)
	var users strings.Builder
	users.WriteString("apiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n")
	for _, subject := range []string{"operator", "reader", "outsider"} {
		fmt.Fprintf(&users, "  %s:\n    id: %s\n    kind: Staff\n    fullName: Test %s\n    primaryEmail: %s@localhost\n    passwordHash: %q\n    groups: []\n", subject, uuid.NewString(), subject, subject, password)
	}
	usersFile := filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(usersFile, []byte(users.String()), 0600))
	directory, err := staticusers.New(config.AuthConfig{StaticUsers: config.StaticUsersConfig{
		UsersFile: usersFile,
		JWT:       config.JWTConfig{Secret: uuid.NewString(), Issuer: "isolated", TTL: time.Hour},
	}}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(directory.Shutdown)
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	namespace := &datastore.Namespace{
		UID: uuid.NewString(), Name: resolver.SystemRepositoryName,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
	}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	require.NoError(t, store.CreateProduct(t.Context(), &datastore.Product{
		UID: uuid.NewString(), Name: "isolated-product", Namespace: namespace.Name,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
	}))
	builtins, err := rbac.ReleaseBuiltins()
	require.NoError(t, err)
	resources := make([]*rbac.Resource, 0, 2)
	changes := make([]rbac.Change, 0, 2)
	// The controller builtin grants namespace disclosure, but no protected deployment reads.
	for _, binding := range []struct{ subject, role string }{
		{"operator", "cluster-admin"}, {"reader", "controller"},
	} {
		spec, err := json.Marshal(rbac.BindingSpec{
			RoleRef:  rbac.RoleRef{Kind: rbac.ClusterRole, Name: binding.role},
			Subjects: []rbac.Subject{{Kind: "User", Name: binding.subject}},
		})
		require.NoError(t, err)
		resource := &rbac.Resource{
			APIVersion: rbac.APIVersion, Kind: rbac.ClusterRoleBinding,
			Metadata: rbac.Metadata{
				Name: binding.subject, UID: uuid.NewString(),
				Finalizers: []string{rbac.LifecycleFinalizer},
			},
			Spec: spec,
		}
		resources = append(resources, resource)
		changes = append(changes, rbac.Change{Resource: resource})
	}
	digest, err := rbac.ManifestTreeDigest(resources)
	require.NoError(t, err)
	// This immutable test origin proves the seeded in-memory rows, not a Git deployment.
	origin := rbac.SnapshotOrigin{
		NamespaceUID: namespace.UID, Namespace: namespace.Name, NamespaceVersion: "1",
		Root: true, Active: true, RepositoryID: uuid.NewString(),
		GitRef: "refs/heads/main", GitRevision: "main@sha1:" + strings.Repeat("a", 40),
		TreeDigest: digest,
	}
	policyStore := store.(datastore.RBACCapable).RBACStore()
	_, err = policyStore.ApplyRBAC(t.Context(), rbac.TierWrite{
		TierID: rbac.ClusterTierID, Changes: changes,
		Projection: &rbac.ProjectionIdentity{
			RepositoryID: origin.RepositoryID, GitRef: origin.GitRef,
			GitRevision: origin.GitRevision, TreeDigest: digest, Actor: "isolated-fixture",
		},
	})
	require.NoError(t, err)
	for _, resource := range resources {
		key := rbac.ResourceKey{TierID: rbac.ClusterTierID, Kind: resource.Kind, Name: resource.Metadata.Name}
		binding, err := policyStore.GetRBAC(t.Context(), key)
		require.NoError(t, err)
		_, err = (rbac.References{Store: policyStore, Builtins: builtins}).
			Resolve(t.Context(), key, binding.Metadata.UID, binding.Metadata.ResourceVersion)
		require.NoError(t, err)
	}
	provider, err := opa.NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	if authentication == nil {
		authentication = directory
	}
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(authentication, anonymous.New()), provider, directory)
	capture := rbac.ValidationCapture{
		Registry: registry,
		Reader: rbac.SnapshotReader{
			Store: policyStore, CatalogDigest: auth.AuthorizationCatalogDigest(), BuiltinDigest: builtins.Digest(),
			ReadOrigin: func(ctx context.Context, tier string) (rbac.SnapshotOrigin, error) {
				if tier != rbac.ClusterTierID {
					return rbac.SnapshotOrigin{}, datastore.ErrNotFound
				}
				live, err := store.GetNamespace(ctx, namespace.UID)
				if err != nil {
					return rbac.SnapshotOrigin{}, err
				}
				current := origin
				current.NamespaceVersion = live.ResourceVersion
				return current, nil
			},
		},
	}
	snapshot, err := capture.Reader.Read(t.Context(), rbac.ClusterTierID)
	require.NoError(t, err)
	require.NoError(t, provider.PublishTier(t.Context(), auth.AuthorizationTier{
		NamespaceVersion: snapshot.Origin.NamespaceVersion, Active: snapshot.Origin.Active,
		State: snapshot.State, CatalogDigest: snapshot.CatalogDigest, BuiltinDigest: snapshot.BuiltinDigest,
		ContentDigest: snapshot.ContentDigest, Resources: snapshot.Resources,
	}))
	provider.ConfigureSelfAccessReview(capture, nil)
	return store, registry, &admission.RBACValidator{Builtins: builtins, Capture: capture}
}

func TestRequiredDiscoveryFeaturesSimpleAuthenticationOPAReviewServed(t *testing.T) {
	roleTestConfig(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "simple,anonymous")
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "test-secret")
	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "")
	path := filepath.Join(t.TempDir(), "discovery.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[api.authorization]
provider = "opa"
[api.authorization.opa]
writes_enabled = false
[api.discovery]
enabled = true
profile_id = "isolated"
required_features = ["discovery@1", "admin.self-access-review@1"]
`), 0600))
	cfg, err := config.LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, []string{"simple", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "opa", cfg.Api.Auth.AuthZ.Provider)
	store, registry, validator := t046IsolatedRBAC(t, nil)
	runtime, err := newDiscoveryRuntimeWithProviders(cfg.Api.Discovery,
		config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://example.test/admin/graphql", Disclose: true}},
		cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities(), registry)
	require.NoError(t, err)
	t.Cleanup(runtime.Close)
	router, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Endpoint: config.DefaultEndpoint("admin"), Store: store, Registry: registry,
		Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(), RBACValidator: validator,
		ResourceJournal: store.(datastore.ResourceWatchCapable).ResourceWatchJournal(),
		NamespaceWatch: config.WatchJournalConfig{
			Subscriber:   config.SubscriberWatchConfig{Buffer: 16},
			Materializer: config.MaterializerWatchConfig{MaxLag: time.Minute},
		},
	})
	require.NoError(t, err)
	handler := adminDiscoveryHandler(router, runtime, runtime.AdmissionHandler, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	var document struct {
		Endpoints        []discovery.Endpoint        `json:"endpoints"`
		SelfAccessReview *discovery.SelfAccessReview `json:"selfAccessReview"`
		Authentication   struct {
			Providers []discovery.Provider `json:"providers"`
		} `json:"authentication"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &document))
	require.NotNil(t, document.SelfAccessReview)
	require.Equal(t, "admin.self-access-review@1", document.SelfAccessReview.Feature)
	require.NotEmpty(t, document.SelfAccessReview.SupportedChecks)
	require.Len(t, document.Authentication.Providers, 1)
	require.Equal(t, "simple", document.Authentication.Providers[0].ID)
	require.Equal(t, &discovery.PasswordLogin{Method: "password", EndpointID: "admin", Operation: "login"},
		document.Authentication.Providers[0].Login)
	var admin *discovery.Endpoint
	for i := range document.Endpoints {
		if document.Endpoints[i].ID == "admin" {
			admin = &document.Endpoints[i]
		}
		require.NotEqual(t, "storefront", document.Endpoints[i].ID)
	}
	require.NotNil(t, admin)
	require.Equal(t, "graphql-over-http", admin.Protocol)
	require.Equal(t, "https://example.test/admin/graphql", admin.URI)

	loginBody, err := json.Marshal(map[string]any{
		"query": `mutation($username:String!,$password:String!){login(input:{username:$username,password:$password}){token{accessToken}}}`,
		"variables": map[string]string{
			"username": "reader", "password": isolatedReviewPassword,
		},
	})
	require.NoError(t, err)
	login := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(loginBody)))
	login.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, login)
	require.Equal(t, http.StatusOK, response.Code)
	var loginResult struct {
		Data struct {
			Login struct {
				Token struct {
					AccessToken string `json:"accessToken"`
				} `json:"token"`
			} `json:"login"`
		} `json:"data"`
		Errors []any `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &loginResult))
	require.Empty(t, loginResult.Errors)
	require.NotEmpty(t, loginResult.Data.Login.Token.AccessToken)

	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(
		fmt.Sprintf(`{"query":"{me{selfAccessReviews(reviews:[{spec:{action:\"product.list\",target:{inNamespace:{name:\"%s\"}}}}]){status{resolved{allowed hypothetical}}}}}"}`, resolver.SystemRepositoryName)))
	request.Header.Set("Content-Type", "application/json")
	var bearerCredential *discovery.Credential
	for i := range admin.Authentication.Credentials {
		credential := &admin.Authentication.Credentials[i]
		if credential.ProviderID == "simple" && credential.Scheme == "bearer" {
			bearerCredential = credential
			break
		}
	}
	require.NotNil(t, bearerCredential, "admin endpoint must advertise a simple bearer credential")
	require.Equal(t, "simple", bearerCredential.ProviderID)
	require.Equal(t, "bearer", bearerCredential.Scheme)
	require.Contains(t, bearerCredential.Deliveries, "authorization_header")
	request.Header.Set("Authorization", "Bearer "+loginResult.Data.Login.Token.AccessToken)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), `"errors"`)
	require.Contains(t, response.Body.String(), `"allowed":true`)
	require.Contains(t, response.Body.String(), `"hypothetical":false`)
}

func TestT046IsolatedCapabilitiesIntegration(t *testing.T) {
	roleTestConfig(t)
	const audience = "https://isolated.example.test/gitstore"
	issuer := testutil.NewOIDCIssuer(t)
	authentication := issuer.Provider(t, audience)
	t.Cleanup(authentication.Shutdown)
	store, registry, validator := t046IsolatedRBAC(t, authentication)
	server := httptest.NewUnstartedServer(nil)
	t.Cleanup(server.Close)
	adminURL := "http://" + server.Listener.Addr().String() + "/admin/graphql"
	path := filepath.Join(t.TempDir(), "discovery.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[api.discovery]
enabled = true
profile_id = "isolated"
allow_local_http = true
required_features = ["discovery@1", "admin.self-access-review@1"]
`), 0600))
	cfg, err := config.LoadFrom(path)
	require.NoError(t, err)
	settings := cfg.Api.Discovery
	settings.Providers = []config.DiscoveryProvider{{
		ID: "issuer", DisplayName: "Test issuer", Kind: "oidc",
		Profiles: []config.DiscoveryClientProfile{{
			ID: "cli", ApplicationKind: "native", BootstrapMethod: "pre_registered",
			ClientID: "gitstore", Scopes: []string{"openid"}, TokenEndpointAuthMethod: "none",
			Flows: []string{"authorization_code_pkce"},
			Callbacks: []config.DiscoveryCallbackConstraints{{
				Kind: "loopback", Host: "127.0.0.1", Path: "/callback", DynamicPort: true,
			}},
			ResourceTarget: &config.DiscoveryResourceTarget{
				Parameter: "resource", Value: audience, Grants: []string{"authorization_code"},
			},
		}},
	}}
	runtime, err := newDiscoveryRuntimeWithProviders(settings,
		config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: adminURL, Disclose: true}},
		[]string{"oidc", "anonymous"}, registeredDiscoveryCapabilities(), registry,
		config.OIDCConfig{IssuerURI: issuer.Server.URL, Audience: audience})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	t.Cleanup(runtime.Close)
	router, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Endpoint: config.DefaultEndpoint("admin"), Store: store, Registry: registry,
		Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(), RBACValidator: validator,
		ResourceJournal: store.(datastore.ResourceWatchCapable).ResourceWatchJournal(),
		NamespaceWatch: config.WatchJournalConfig{
			Subscriber:   config.SubscriberWatchConfig{Buffer: 16},
			Materializer: config.MaterializerWatchConfig{MaxLag: time.Minute},
		},
		ConfigurationObservation: func() resolver.ConfigurationObservation {
			return deploymentConfigurationObservation(runtime, config.NotificationConfig{})
		},
		PublicationRevision: runtime.handler.PublicationRevision,
		MetadataRefresh:     runtime.metadataRefreshSummary,
	})
	require.NoError(t, err)
	server.Config.Handler = adminDiscoveryHandler(router, runtime, runtime.AdmissionHandler, nil)
	server.Start()
	runtime.Start(ctx)
	client := server.Client()
	client.Timeout = 3 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	operator := issuer.TokenForSubject(t, audience, "operator")
	reader := issuer.TokenForSubject(t, audience, "reader")
	outsider := issuer.TokenForSubject(t, audience, "outsider")
	request := func(method, path, body, token string) (int, http.Header, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("X-Forwarded-Host", "attacker.invalid")
		response, err := client.Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		data, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		require.NoError(t, err)
		return response.StatusCode, response.Header, string(data)
	}
	var document struct {
		Revision         string                      `json:"revision"`
		SelfAccessReview *discovery.SelfAccessReview `json:"selfAccessReview"`
		Authentication   struct {
			Providers []struct {
				MetadataState string `json:"metadataState"`
				DiscoveryURI  string `json:"discoveryUri"`
			} `json:"providers"`
		} `json:"authentication"`
	}
	var publicBody string
	require.Eventually(t, func() bool {
		status, headers, body := request(http.MethodGet, discoveryPath, "", "")
		if status != http.StatusOK || headers.Get("ETag") == "" || json.Unmarshal([]byte(body), &document) != nil {
			return false
		}
		publicBody = body
		return len(document.Authentication.Providers) == 1 && document.Authentication.Providers[0].MetadataState == "available"
	}, 3*time.Second, 10*time.Millisecond)
	require.NotEmpty(t, document.Revision)
	require.NotNil(t, document.SelfAccessReview)
	require.Equal(t, selfAccessReviewFeature, document.SelfAccessReview.Feature)
	reviewDescriptor, err := json.Marshal(document.SelfAccessReview)
	require.NoError(t, err)
	require.NotContains(t, string(reviewDescriptor), "providerId")
	require.NotContains(t, string(reviewDescriptor), `"opa"`)
	foundList := false
	for _, check := range document.SelfAccessReview.SupportedChecks {
		if check.Action == "product.list" && check.Selector == "in_namespace" {
			foundList = true
			require.False(t, check.ContextRequired)
		}
		require.False(t, check.Action == "product.read" && check.Selector == "in_namespace")
		require.NotEqual(t, "product.update", check.Action)
	}
	require.True(t, foundList)
	require.Equal(t, issuer.Server.URL+"/.well-known/openid-configuration", document.Authentication.Providers[0].DiscoveryURI)
	for _, forbidden := range []string{"deploymentDiagnostics", "deploymentConfiguration", "metadataRefresh", "attacker.invalid"} {
		require.NotContains(t, publicBody, forbidden)
	}
	for _, token := range []string{"deliberately-invalid", operator} {
		status, headers, body := request(http.MethodGet, discoveryPath, "", token)
		require.Equal(t, http.StatusOK, status)
		require.Empty(t, headers.Values("Set-Cookie"))
		require.JSONEq(t, publicBody, body)
		require.False(t, strings.Contains(body, token), "public discovery leaked a credential")
	}
	post := func(query string, variables map[string]any, token string) (map[string]any, string) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
		require.NoError(t, err)
		status, _, body := request(http.MethodPost, "/admin/graphql", string(payload), token)
		require.Equal(t, http.StatusOK, status)
		var result map[string]any
		require.NoError(t, json.Unmarshal([]byte(body), &result))
		require.False(t, strings.Contains(body, operator), "GraphQL leaked a credential")
		return result, body
	}
	const protectedQuery = `{ deploymentDiagnostics { kind status { resolved {
				publicationRevision metadataRefresh { configured fresh expired pending failed degraded }
			} } } deploymentConfiguration { kind status { resolved { entries { key state missingFields } } } } }`
	for _, token := range []string{"", reader} {
		result, body := post(protectedQuery, nil, token)
		require.NotEmpty(t, result["errors"])
		require.NotContains(t, body, `"publicationRevision"`)
		require.NotContains(t, body, `"entries"`)
		require.NotContains(t, body, issuer.Server.URL)
	}
	protected, body := post(protectedQuery, nil, operator)
	require.Empty(t, protected["errors"])
	data := protected["data"].(map[string]any)
	diagnostics := data["deploymentDiagnostics"].(map[string]any)["status"].(map[string]any)["resolved"].(map[string]any)
	require.Equal(t, document.Revision, diagnostics["publicationRevision"])
	metadata := diagnostics["metadataRefresh"].(map[string]any)
	require.EqualValues(t, 1, metadata["configured"])
	require.EqualValues(t, 1, metadata["fresh"])
	require.EqualValues(t, 0, metadata["expired"])
	require.EqualValues(t, 0, metadata["pending"])
	require.EqualValues(t, 0, metadata["failed"])
	require.Equal(t, false, metadata["degraded"])
	configuration := data["deploymentConfiguration"].(map[string]any)["status"].(map[string]any)["resolved"].(map[string]any)
	configured := false
	for _, entry := range configuration["entries"].([]any) {
		value := entry.(map[string]any)
		require.Contains(t, []string{"CONFIGURED", "MISSING", "DISABLED"}, value["state"])
		if value["key"] == "api.discovery" {
			configured = value["state"] == "CONFIGURED"
		}
	}
	require.True(t, configured)
	require.NotContains(t, body, adminURL)
	require.NotContains(t, body, issuer.Server.URL)
	const productQuery = `query($namespace:String!){products(namespace:$namespace,first:1){edges{node{id}}}}`
	for _, token := range []string{operator, reader} {
		result, _ := post(productQuery, map[string]any{"namespace": resolver.SystemRepositoryName}, token)
		require.Empty(t, result["errors"])
		edges := result["data"].(map[string]any)["products"].(map[string]any)["edges"].([]any)
		require.Len(t, edges, 1)
		require.NotEmpty(t, edges[0].(map[string]any)["node"].(map[string]any)["id"])
	}
	denied, _ := post(productQuery, map[string]any{"namespace": resolver.SystemRepositoryName}, outsider)
	require.NotEmpty(t, denied["errors"])
	const reviewQuery = `query($reviews:[SelfSubjectAccessReviewInput!]!){me{subject selfAccessReviews(reviews:$reviews){
				status{resolved{allowed reason hypothetical}}}}}`
	reviewInput := func(action string) map[string]any {
		return map[string]any{"reviews": []any{map[string]any{"spec": map[string]any{
			"action": action, "target": map[string]any{"inNamespace": map[string]any{"name": resolver.SystemRepositoryName}},
		}}}}
	}
	for _, token := range []string{operator, reader} {
		reviewed, _ := post(reviewQuery, reviewInput("product.list"), token)
		require.Empty(t, reviewed["errors"])
		current := reviewed["data"].(map[string]any)["me"].(map[string]any)
		require.NotEmpty(t, current["subject"])
		reviews := current["selfAccessReviews"].([]any)
		require.Len(t, reviews, 1)
		resolved := reviews[0].(map[string]any)["status"].(map[string]any)["resolved"].(map[string]any)
		require.Equal(t, true, resolved["allowed"])
		require.Equal(t, false, resolved["hypothetical"])
	}
	invalid, _ := post(reviewQuery, reviewInput("product.read"), operator)
	require.NotEmpty(t, invalid["errors"])
	for _, failure := range invalid["errors"].([]any) {
		extensions := failure.(map[string]any)["extensions"].(map[string]any)
		require.Equal(t, "BAD_USER_INPUT", extensions["code"])
		diagnostics := extensions["diagnostics"].([]any)
		require.Len(t, diagnostics, 1)
		require.Equal(t, "INVALID_SELF_ACCESS_REVIEW", diagnostics[0].(map[string]any)["reason"])
	}
	unsupportedInput := map[string]any{"reviews": []any{map[string]any{"spec": map[string]any{
		"action": "product.update", "target": map[string]any{"namespacePath": map[string]any{
			"namespace": resolver.SystemRepositoryName, "name": "isolated-product",
		}},
	}}}}
	unsupported, _ := post(reviewQuery, unsupportedInput, operator)
	require.NotEmpty(t, unsupported["errors"])
	for _, failure := range unsupported["errors"].([]any) {
		extensions := failure.(map[string]any)["extensions"].(map[string]any)
		require.Equal(t, "UNSUPPORTED_CAPABILITY", extensions["code"])
		diagnostics := extensions["diagnostics"].([]any)
		require.Len(t, diagnostics, 1)
		require.Equal(t, "SELF_ACCESS_REVIEW_UNSUPPORTED", diagnostics[0].(map[string]any)["reason"])
	}
	settings.Enabled = false
	require.NoError(t, runtime.Update(settings))
	status, _, _ := request(http.MethodGet, discoveryPath, "", "")
	require.Equal(t, http.StatusNotFound, status)
	withdrawn, _ := post(protectedQuery, nil, operator)
	require.Empty(t, withdrawn["errors"])
	withdrawnData := withdrawn["data"].(map[string]any)
	withdrawnDiagnostics := withdrawnData["deploymentDiagnostics"].(map[string]any)["status"].(map[string]any)["resolved"].(map[string]any)
	require.Nil(t, withdrawnDiagnostics["publicationRevision"])
	withdrawnConfiguration := withdrawnData["deploymentConfiguration"].(map[string]any)["status"].(map[string]any)["resolved"].(map[string]any)
	for _, entry := range withdrawnConfiguration["entries"].([]any) {
		value := entry.(map[string]any)
		if value["key"] == "api.discovery" {
			require.Equal(t, "DISABLED", value["state"])
		}
	}
}
