// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026-2027 GitStore contributors

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/wsregistry"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type discoverySelfReviewProvider struct {
	name         string
	capabilities []auth.SelfAccessReviewCapability
}

func (p *discoverySelfReviewProvider) Name() string { return p.name }

func (p *discoverySelfReviewProvider) Authorize(context.Context, *auth.Principal, string, auth.ResourceContext) (auth.Decision, error) {
	return auth.Deny(p.name, "test"), nil
}

func (p *discoverySelfReviewProvider) SelfAccessReviewCapabilities() []auth.SelfAccessReviewCapability {
	return p.capabilities
}

func (*discoverySelfReviewProvider) BeginSelfAccessReview(context.Context, *auth.Principal, auth.SelfReviewScope, []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	return nil, auth.ErrNotSupported
}

func TestDiscoverySelfReviewAdvertisementFollowsSelectedProviderAndFloor(t *testing.T) {
	settings := config.DiscoveryConfig{
		Enabled: true, ProfileID: "public",
		RequiredFeatures: []string{"discovery@1", selfAccessReviewFeature},
	}
	capable := &discoverySelfReviewProvider{
		name: "private-provider-marker",
		capabilities: []auth.SelfAccessReviewCapability{
			{Action: "product.list", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorInNamespace}},
			{Action: "product.list", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorInNamespace}},
			{Action: "product.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID, auth.SelfReviewSelectorNamespacePath}},
			{Action: "namespace.create", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorOmitted}, ContextRequired: true},
		},
	}
	providers := auth.NewProviderRegistry(nil, auth.NewDecisionLogger(capable, zap.NewNop()), nil)
	runtime, err := newDiscoveryRuntimeWithProviders(
		settings, config.AdvertisedEndpoints{}, nil, registeredDiscoveryCapabilities(), providers,
	)
	require.NoError(t, err)

	read := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return response
	}
	response := read()
	require.Equal(t, http.StatusOK, response.Code)
	var document struct {
		SelfAccessReview discovery.SelfAccessReview `json:"selfAccessReview"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &document))
	require.Equal(t, selfAccessReviewFeature, document.SelfAccessReview.Feature)
	require.Equal(t, []discovery.SelfAccessReviewCheck{
		{Action: "namespace.create", Selector: "omitted", ContextRequired: true},
		{Action: "product.list", Selector: "in_namespace", ContextRequired: false},
		{Action: "product.read", Selector: "id", ContextRequired: false},
		{Action: "product.read", Selector: "namespace_path", ContextRequired: false},
	}, document.SelfAccessReview.SupportedChecks)
	require.NotContains(t, response.Body.String(), `"selector":"inNamespace"`)
	require.NotContains(t, response.Body.String(), `"selector":"namespacePath"`)
	require.NotContains(t, response.Body.String(), "private-provider-marker")
	require.NotContains(t, response.Body.String(), "private.policy.read")
	require.NotContains(t, response.Body.String(), "unknown")

	optional := cloneDiscoverySettings(settings)
	optional.RequiredFeatures = nil
	require.NoError(t, runtime.Update(optional))
	withoutFloor := read()
	require.NotContains(t, withoutFloor.Body.String(), `"selfAccessReview"`)
	require.NotEqual(t, response.Header().Get("ETag"), withoutFloor.Header().Get("ETag"))

	require.NoError(t, runtime.Update(settings))
	epoch := runtime.beginAuthReload()
	providers.Swap(nil, auth.NewDecisionLogger(&discoverySelfReviewProvider{
		name: "second-private-provider",
		capabilities: []auth.SelfAccessReviewCapability{
			{Action: "clusterRole.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
		},
	}, zap.NewNop()), nil)
	runtime.authReloadResult(epoch, nil)
	require.NoError(t, runtime.Ready())
	response = read()
	require.Equal(t, http.StatusOK, response.Code)
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &document))
	require.Equal(t, []discovery.SelfAccessReviewCheck{
		{Action: "clusterRole.read", Selector: "id", ContextRequired: false},
	}, document.SelfAccessReview.SupportedChecks)
	require.NotContains(t, response.Body.String(), "product.list")
	require.NotContains(t, response.Body.String(), "second-private-provider")

	epoch = runtime.beginAuthReload()
	providers.Swap(nil, auth.NewDecisionLogger(&discoverySelfReviewProvider{name: "opa"}, zap.NewNop()), nil)
	runtime.authReloadResult(epoch, nil)
	require.ErrorIs(t, runtime.Ready(), errSelfReviewProviderUnsupported, "a replica missing the required provider capability must not stay ready")
	response = read()
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.NotContains(t, response.Body.String(), `"selfAccessReview"`)

	optional.RequiredFeatures = nil
	require.NoError(t, runtime.Update(optional))
	require.NotContains(t, read().Body.String(), `"selfAccessReview"`)
}

func TestRequiredSelfReviewRejectsInvalidProviderCapabilityDescriptions(t *testing.T) {
	tests := []struct {
		name         string
		capabilities []auth.SelfAccessReviewCapability
		wantErr      error
	}{
		{
			name: "conflicting duplicate",
			capabilities: []auth.SelfAccessReviewCapability{
				{Action: "product.list", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorInNamespace}},
				{Action: "product.list", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorInNamespace}, ContextRequired: true},
			},
			wantErr: errSelfReviewCapabilitiesConflict,
		},
		{
			name: "unregistered action",
			capabilities: []auth.SelfAccessReviewCapability{
				{Action: "private.policy.read", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorID}},
			},
			wantErr: errSelfReviewCapabilitiesInvalid,
		},
		{
			name: "unknown selector",
			capabilities: []auth.SelfAccessReviewCapability{
				{Action: "product.read", Selectors: []auth.SelfReviewSelector{"unknown"}},
			},
			wantErr: errSelfReviewCapabilitiesInvalid,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			settings := config.DiscoveryConfig{
				Enabled: true, ProfileID: "public",
				RequiredFeatures: []string{selfAccessReviewFeature},
			}
			provider := &discoverySelfReviewProvider{name: "private-provider-marker", capabilities: test.capabilities}
			registry := auth.NewProviderRegistry(nil, auth.NewDecisionLogger(provider, zap.NewNop()), nil)
			runtime, err := newDiscoveryRuntimeWithProviders(
				settings, config.AdvertisedEndpoints{}, nil, registeredDiscoveryCapabilities(), registry,
			)
			require.ErrorIs(t, err, test.wantErr)
			require.ErrorIs(t, runtime.Ready(), test.wantErr)
			response := httptest.NewRecorder()
			runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
			require.Equal(t, http.StatusServiceUnavailable, response.Code)
			require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			require.NotContains(t, response.Body.String(), "private-provider-marker")
			require.NotContains(t, response.Body.String(), "private.policy.read")
			require.NotContains(t, response.Body.String(), `"selfAccessReview"`)
		})
	}
}

func TestRequiredDiscoveryFeaturesTOMLRuntimeReportsSelectedAuthZSupport(t *testing.T) {
	docs, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "authentication-configuration.md"))
	require.NoError(t, err)
	_, section, found := strings.Cut(string(docs), "## Required discovery features")
	require.True(t, found)
	_, section, found = strings.Cut(section, "```toml\n")
	require.True(t, found)
	documented, _, found := strings.Cut(section, "```")
	require.True(t, found)
	require.Equal(t, "[api.discovery]\nenabled = true\nprofile_id = \"production\"\nrequired_features = [\"discovery@1\", \"admin.self-access-review@1\"]\n", documented)

	for _, floor := range []struct {
		name     string
		fragment string
		features []string
	}{
		{name: "documented", fragment: documented, features: []string{"discovery@1", selfAccessReviewFeature}},
		{
			name: "self-review-only",
			fragment: strings.Replace(documented, `required_features = ["discovery@1", "admin.self-access-review@1"]`,
				`required_features = ["admin.self-access-review@1"]`, 1),
			features: []string{selfAccessReviewFeature},
		},
	} {
		for _, test := range []struct {
			provider string
			wantErr  error
		}{
			{provider: "simple", wantErr: errSelfReviewProviderUnsupported},
			{provider: "opa"},
		} {
			t.Run(floor.name+"/"+test.provider, func(t *testing.T) {
				base := roleTestConfig(t)
				t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "simple,anonymous")
				t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "test-secret")
				t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "")
				path := filepath.Join(t.TempDir(), "discovery.toml")
				content := fmt.Sprintf(`
[api]
roles = ["admin"]
[api.authorization]
provider = %q
[api.authorization.opa]
writes_enabled = false
%s`, test.provider, floor.fragment)
				require.NoError(t, os.WriteFile(path, []byte(content), 0600))

				cfg, err := config.LoadFrom(path)
				require.NoError(t, err, "TOML parsing must not reject the requested feature floor")
				require.Equal(t, test.provider, cfg.Api.Auth.AuthZ.Provider)
				require.Equal(t, []string{"simple", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
				require.Equal(t, floor.features, cfg.Api.Discovery.RequiredFeatures)
				cfg.Api.Auth.RBACLocal.PolicyFile = base.Api.Auth.RBACLocal.PolicyFile
				cfg.Api.Auth.StaticUsers.UsersFile = base.Api.Auth.StaticUsers.UsersFile
				cfg.Api.AdminPort = base.Api.AdminPort

				server, err := NewServer(cfg, zap.NewNop())
				require.NoError(t, err)
				defer server.Close()

				if test.wantErr != nil {
					require.ErrorIs(t, server.discovery.Ready(), test.wantErr,
						"the simple authorization provider does not implement self-review")
					require.ErrorContains(t, server.discovery.Ready(), "configure a supporting provider such as opa or remove the requirement")
					response := httptest.NewRecorder()
					server.discovery.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
					require.Equal(t, http.StatusServiceUnavailable, response.Code)
					require.NotContains(t, response.Body.String(), `"selfAccessReview"`)
					return
				}

				require.NoError(t, server.discovery.Ready(),
					"OPA's configured self-review capability should satisfy the TOML publication floor")
				response := httptest.NewRecorder()
				server.discovery.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
				require.Equal(t, http.StatusOK, response.Code)
				require.Contains(t, response.Body.String(), `"feature":"admin.self-access-review@1"`)
			})
		}
	}
}

func TestDiscoveryWithdrawalWithInvalidAuthentication(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "initial"}
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	active := registry.AuthN()
	runtime, err := newDiscoveryRuntime(
		cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities(), cfg.Api.Auth.OIDC,
	)
	require.NoError(t, err)
	dir := fmt.Sprintf("discovery-withdraw-auth-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.toml")
	server := &Server{cfg: cfg, discovery: runtime, authReloader: reloader, log: zap.NewNop(),
		discoveryLoader: discoveryConfigLoader([]string{"--config-file", path}, cfg)}
	for _, invalid := range []string{
		"[api.authentication.oidc]\nclock_skew = 'private-invalid-marker'\n",
		"[api.authentication.serviceaccount]\nmax_ttl = 'private-invalid-marker'\n",
	} {
		for _, enabled := range []bool{false, true} {
			content := fmt.Sprintf("[api.discovery]\nenabled = %t\nprofile_id = 'next'\n%s", enabled, invalid)
			require.NoError(t, os.WriteFile(path, []byte(content), 0600))
			server.reloadOnSignal(make(chan uint64, 1))
			require.Error(t, reloader.Reload())
			require.Same(t, active, registry.AuthN(), "invalid authentication must not be staged")
			response := httptest.NewRecorder()
			runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
			want := http.StatusNotFound
			if enabled {
				want = http.StatusServiceUnavailable
			}
			require.Equal(t, want, response.Code, "enabled=%t settings=%s", enabled, invalid)
			require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			require.NotContains(t, response.Body.String(), "private-invalid-marker")
		}
	}
	require.Error(t, runtime.Update(config.DiscoveryConfig{Enabled: true, RequiredFeatures: []string{"unknown@1"}}))
	require.Error(t, runtime.Withdraw(), "the publication floor remains invalid for readiness")
	response := httptest.NewRecorder()
	runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusNotFound, response.Code)
}

func TestBlockedMetadataCallbackCannotRestoreConfigAfterReloadFailure(t *testing.T) {
	runtime, err := newDiscoveryRuntime(
		config.DiscoveryConfig{Enabled: true, ProfileID: "previous"},
		config.AdvertisedEndpoints{}, nil, registeredDiscoveryCapabilities(),
	)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	runtime.Start(ctx)
	defer runtime.Close()

	runtime.invalidateConfig()
	require.Error(t, runtime.Ready())

	runtime.mu.Lock()
	started, finished := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		runtime.refreshMetadata()
		close(finished)
	}()
	<-started
	select {
	case <-finished:
		runtime.mu.Unlock()
		t.Fatal("metadata callback was not blocked behind the reload state")
	case <-time.After(20 * time.Millisecond):
	}
	runtime.mu.Unlock()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("blocked metadata callback did not resume")
	}

	require.Error(t, runtime.Ready())
	response := httptest.NewRecorder()
	runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
}

func TestMalformedDiscoveryStartupFailsBeforeServerConstruction(t *testing.T) {
	roleTestConfig(t)
	dir := fmt.Sprintf("discovery-startup-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "config.toml")
	for _, setting := range []string{"enabled = 'invalid'", "enabled = true\nmax_age = 'invalid'"} {
		require.NoError(t, os.WriteFile(path, []byte("[api.discovery]\n"+setting+"\n"), 0600))
		cfg, err := config.LoadFrom(path)
		require.Error(t, err)
		require.Nil(t, cfg, "no usable configuration exists from which to construct a listener")
	}
}

func TestRegistryReloadInvalidatesOnlyChangedAuthority(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-authority-secret"
	users, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	dir := fmt.Sprintf("discovery-authority-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	defer os.RemoveAll(dir)
	cfg.Api.Auth.StaticUsers.UsersFile = filepath.Join(dir, "users.yaml")
	require.NoError(t, os.WriteFile(cfg.Api.Auth.StaticUsers.UsersFile, users, 0600))
	store, err := memdb.New()
	require.NoError(t, err)
	_, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	connections := wsregistry.New()
	reloader.setInvalidationHandler(connections.Invalidate)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	generation := connections.Generation()
	connections.RegisterGeneration(ctx, "principal:alice", cancel, generation)
	next := *cfg
	next.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "discovery-only"}
	reloader.ApplyReloadConfig(&next)
	require.NoError(t, reloader.Reload())
	require.NoError(t, ctx.Err())
	require.Equal(t, generation, connections.Generation())
	next.Api.Auth.StaticUsers.JWT.Secret += "-rotated"
	reloader.ApplyReloadConfig(&next)
	require.NoError(t, reloader.Reload())
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.Greater(t, connections.Generation(), generation)
	stale, staleCancel := context.WithCancel(t.Context())
	defer staleCancel()
	connections.RegisterGeneration(stale, "principal:in-flight", staleCancel, generation)
	require.ErrorIs(t, stale.Err(), context.Canceled)
	current, currentCancel := context.WithCancel(t.Context())
	defer currentCancel()
	generation = connections.Generation()
	connections.RegisterGeneration(current, "principal:admin", currentCancel, generation)
	changedUsers := strings.ReplaceAll(string(users), "Local administrator", "Changed administrator")
	require.NotEqual(t, string(users), changedUsers)
	require.NoError(t, os.WriteFile(cfg.Api.Auth.StaticUsers.UsersFile, []byte(changedUsers), 0600))
	require.NoError(t, reloader.Reload())
	require.ErrorIs(t, current.Err(), context.Canceled, "same-path user-directory changes invalidate principals")
}

func TestRegistryReloadInvalidatesChangedStaticAuthNWithKratosUserDir(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-authority-secret"
	cfg.Api.Auth.UserDir.Provider = "kratos"
	directory := httptest.NewServer(http.NotFoundHandler())
	defer directory.Close()
	cfg.Api.Auth.Kratos = config.KratosUserDirConfig{
		AdminURI: directory.URL, Timeout: time.Second, MaxConcurrent: 2, MaxResponseBytes: 1 << 20,
		CacheEntries: 16, CacheTTL: time.Minute,
		Mappings: []config.SubjectMapping{{Provider: "oidc", Issuer: "https://issuer.example", Mode: "uid"}},
	}
	users, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	cfg.Api.Auth.StaticUsers.UsersFile = filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(cfg.Api.Auth.StaticUsers.UsersFile, users, 0600))
	store, err := memdb.New()
	require.NoError(t, err)
	_, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	for _, shutdown := range shutdowns {
		t.Cleanup(shutdown.Shutdown)
	}
	connections := wsregistry.New()
	reloader.setInvalidationHandler(connections.Invalidate)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	connections.RegisterGeneration(ctx, "principal:alice", cancel, connections.Generation())

	changedUsers := strings.ReplaceAll(string(users), "Local administrator", "Changed administrator")
	require.NotEqual(t, string(users), changedUsers)
	require.NoError(t, os.WriteFile(cfg.Api.Auth.StaticUsers.UsersFile, []byte(changedUsers), 0600))
	require.NoError(t, reloader.Reload())
	require.ErrorIs(t, ctx.Err(), context.Canceled, "AuthN credential changes invalidate principals without a static UserDir")
}

func TestServiceAccountSigningKeyFileReloadRequiresRestart(t *testing.T) {
	roleTestConfig(t)
	// Explicit file sources, rather than startup environment injection, carry
	// the API-only key in this deployment.
	t.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY", "")
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "serviceaccount,anonymous")
	usersFile := testSimpleUsersFile(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE", usersFile)
	dir := fmt.Sprintf("discovery-signing-key-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	defer os.RemoveAll(dir)
	base, keyFile := filepath.Join(dir, "config.toml"), filepath.Join(dir, "key.toml")
	require.NoError(t, os.WriteFile(base, []byte("[api.discovery]\nenabled = true\nprofile_id = 'initial'\n"), 0600))
	oldKey, newKey := generateEd25519PEMForServerTest(t), generateEd25519PEMForServerTest(t)
	writeKey := func(key string) {
		require.NoError(t, os.WriteFile(keyFile, []byte("[api.authentication.serviceaccount]\nsigning_key = '''"+key+"'''\n"), 0600))
	}
	writeKey(oldKey)
	cfg, err := config.LoadFromFiles([]string{base, keyFile})
	require.NoError(t, err)
	configureTestSimpleAuthZ(cfg)
	cfg.Api.Auth.StaticUsers.UsersFile = usersFile
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	active := registry.AuthN()
	loader := discoveryConfigLoader([]string{"--config-file", base, "--config-file", keyFile}, cfg)
	writeKey(newKey)
	next, err := loader()
	require.NoError(t, err)
	require.Equal(t, newKey, next.Api.Auth.ServiceAccount.SigningKey)
	reloader.ApplyReloadConfig(next)
	err = reloader.Reload()
	require.ErrorContains(t, err, "signing key requires a restart")
	require.NotContains(t, err.Error(), newKey)
	require.Same(t, active, registry.AuthN())
	writeKey(oldKey)
	next, err = loader()
	require.NoError(t, err)
	reloader.ApplyReloadConfig(next)
	require.NoError(t, reloader.Reload())
}

func TestDiscoveryDerivesSimpleBindingsFromRuntime(t *testing.T) {
	settings := config.DiscoveryConfig{Enabled: true, ProfileID: "derived"}
	advertised := config.AdvertisedEndpoints{
		Admin: config.AdvertisedEndpoint{
			URI: "https://management.example/platform/admin/graphql", Disclose: true,
		},
		GitHTTP: config.AdvertisedEndpoint{
			URI: "https://git.example/platform", Disclose: true,
		},
		Storefront: config.AdvertisedEndpoint{
			URI: "https://shop.example/platform/storefront/graphql", Disclose: true,
		},
	}
	runtime, err := newDiscoveryRuntime(
		settings, advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities(),
	)
	require.NoError(t, err)

	response := httptest.NewRecorder()
	runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	var document struct {
		Authentication struct {
			Providers []discovery.Provider `json:"providers"`
		} `json:"authentication"`
		Endpoints []discovery.Endpoint `json:"endpoints"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &document))

	require.Len(t, document.Authentication.Providers, 1)
	require.Equal(t, "simple", document.Authentication.Providers[0].Kind)
	require.NotNil(t, document.Authentication.Providers[0].Login)
	require.Equal(t, discovery.PasswordLogin{
		Method: "password", EndpointID: "admin", Operation: "login",
	}, *document.Authentication.Providers[0].Login)

	endpoints := make(map[string]discovery.Endpoint, len(document.Endpoints))
	for _, endpoint := range document.Endpoints {
		endpoints[endpoint.Protocol] = endpoint
	}
	require.Len(t, endpoints, 3)
	require.Equal(t, advertised.Admin.URI, endpoints["graphql-over-http"].URI)
	require.Equal(t, "admin", endpoints["graphql-over-http"].ID)
	require.Equal(t, "wss://management.example/platform/admin/graphql", endpoints["graphql-transport-ws"].URI)
	require.Equal(t, "admin-ws", endpoints["graphql-transport-ws"].ID)
	require.Equal(t, "https://git.example/platform/{namespace}/{repository}", endpoints["git-smart-http"].URITemplate)
	require.NotContains(t, endpoints, "storefront")
	require.Equal(t, "operation_dependent", endpoints["graphql-over-http"].Authentication.AnonymousAccess)
	httpCredentials := endpoints["graphql-over-http"].Authentication.Credentials
	require.Len(t, httpCredentials, 2)
	require.ElementsMatch(t, []string{"basic", "bearer"}, []string{
		httpCredentials[0].Scheme, httpCredentials[1].Scheme,
	})
	for _, credential := range httpCredentials {
		require.Equal(t, "simple", credential.ProviderID)
		require.Equal(t, []string{"authorization_header"}, credential.Deliveries)
	}
	gitCredentials := endpoints["git-smart-http"].Authentication.Credentials
	require.Len(t, gitCredentials, 1)
	require.Equal(t, "simple", gitCredentials[0].ProviderID)
	require.Equal(t, "basic", gitCredentials[0].Scheme)
	require.Equal(t, []string{"authorization_header"}, gitCredentials[0].Deliveries)
	wsCredentials := endpoints["graphql-transport-ws"].Authentication.Credentials
	require.Len(t, wsCredentials, 1)
	require.Equal(t, "simple", wsCredentials[0].ProviderID)
	require.Equal(t, "bearer", wsCredentials[0].Scheme)
	require.Equal(t, []string{"connection_init_authorization"}, wsCredentials[0].Deliveries)

	advertised.Admin.Disclose = false
	hidden, err := newDiscoveryRuntime(
		settings, advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities(),
	)
	require.NoError(t, err)
	response = httptest.NewRecorder()
	hidden.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), "management.example")
	require.NotContains(t, response.Body.String(), `"selfAccessReview"`)
	require.NotContains(t, response.Body.String(), `"recommendations"`)
	var hiddenDocument struct {
		Authentication struct {
			Providers []discovery.Provider `json:"providers"`
		} `json:"authentication"`
		Endpoints []discovery.Endpoint `json:"endpoints"`
		Search    []json.RawMessage    `json:"search"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &hiddenDocument))
	require.Empty(t, hiddenDocument.Search)
	require.Len(t, hiddenDocument.Authentication.Providers, 1)
	require.Nil(t, hiddenDocument.Authentication.Providers[0].Login)
	require.Len(t, hiddenDocument.Endpoints, 1)
	require.Equal(t, "git-smart-http", hiddenDocument.Endpoints[0].Protocol)
	require.Equal(t, "git", hiddenDocument.Endpoints[0].ID)
	for _, endpoint := range hiddenDocument.Endpoints {
		require.NotEqual(t, "admin", endpoint.ID)
		require.NotEqual(t, "admin-ws", endpoint.ID)
		require.NotEqual(t, "graphql-over-http", endpoint.Protocol)
		require.NotEqual(t, "graphql-transport-ws", endpoint.Protocol)
	}
	require.Len(t, hiddenDocument.Endpoints[0].Authentication.Credentials, 1)
	require.Equal(t, "basic", hiddenDocument.Endpoints[0].Authentication.Credentials[0].Scheme)
}

func TestDiscoveryEndpointsFollowEnabledRolesAndWithholdUnavailableStorefront(t *testing.T) {
	advertised := config.AdvertisedEndpoints{
		Admin:      config.AdvertisedEndpoint{URI: "https://management.example/admin/graphql", Disclose: true},
		GitHTTP:    config.AdvertisedEndpoint{URI: "https://git.example/git", Disclose: true},
		Storefront: config.AdvertisedEndpoint{URI: "https://shop.example/storefront/graphql", Disclose: true},
	}
	for _, test := range []struct {
		name  string
		roles []string
		want  int
	}{
		{name: "default roles keep storefront disabled", roles: config.DefaultRoles(), want: 3},
		{name: "enabled storefront is not advertised before its handler is available", roles: []string{
			config.RoleAdmin, config.RoleSmartHTTP, config.RoleStorefront,
		}, want: 3},
		{name: "storefront-only role has no available GraphQL endpoint", roles: []string{config.RoleStorefront}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime, err := newDiscoveryRuntimeForRoles(
				config.DiscoveryConfig{Enabled: true, ProfileID: "roles"},
				advertised, []string{"simple"}, test.roles, registeredDiscoveryCapabilities(), nil,
			)
			require.NoError(t, err)
			response := httptest.NewRecorder()
			runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
			require.Equal(t, http.StatusOK, response.Code)
			var document struct {
				Endpoints []discovery.Endpoint `json:"endpoints"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &document))
			require.Len(t, document.Endpoints, test.want)
			for _, endpoint := range document.Endpoints {
				require.NotEqual(t, "storefront", endpoint.ID)
			}
			require.NotContains(t, response.Body.String(), "shop.example")
		})
	}
}

func TestAdminDiscoveryBootstrapAndManagementIsolation(t *testing.T) {
	pending := true
	discoveryCalls := 0
	admissionCalls := 0
	managementCalls := 0
	management := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		managementCalls++
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	discovery := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		discoveryCalls++
		w.WriteHeader(http.StatusOK)
	})
	pendingAdmission := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			admissionCalls++
			next.ServeHTTP(w, r)
		})
	}
	handler := adminDiscoveryHandler(management, discovery, pendingAdmission, func(context.Context) error {
		if pending {
			return errors.New("pending")
		}

		return nil
	})

	request := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	response := request(discoveryPath)
	require.Equal(t, http.StatusServiceUnavailable, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	require.Equal(t, 0, discoveryCalls, "a pending request must not render the public document")
	require.Equal(t, 1, admissionCalls, "pending requests must consume the independent admission budget")
	require.Equal(t, http.StatusServiceUnavailable, request("/admin/graphql").Code)
	require.Equal(t, 1, managementCalls)

	pending = false
	require.Equal(t, http.StatusOK, request(discoveryPath).Code)
	require.Equal(t, 1, discoveryCalls)
	require.Equal(t, http.StatusServiceUnavailable, request(discoveryPath+"/extra").Code)
	require.Equal(t, 2, managementCalls)
}

func TestAdminDiscoveryBootstrapPendingConsumesIndependentAdmission(t *testing.T) {
	discoveryHandler, err := discovery.New(discovery.Config{
		Enabled: true, ProfileID: "test", RatePerSecond: 0.0001, Burst: 1, MaxConcurrent: 1,
	})
	require.NoError(t, err)
	handler := adminDiscoveryHandler(http.NotFoundHandler(), discoveryHandler, discoveryHandler.AdmissionHandler, func(context.Context) error {
		return errors.New("pending")
	})
	request := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return response
	}

	require.Equal(t, http.StatusServiceUnavailable, request().Code)
	overloaded := request()
	require.Equal(t, http.StatusTooManyRequests, overloaded.Code)
	require.Equal(t, "no-store", overloaded.Header().Get("Cache-Control"))
}

func TestMetadataRefreshPreservesDiscoveryAdmissionState(t *testing.T) {
	settings := passwordDiscoverySettings()
	settings.RatePerSecond = 0.000001
	settings.Burst = 1
	settings.MaxConcurrent = 1
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{
		URI: "https://example.com/admin/graphql", Disclose: true,
	}}
	runtime, err := newDiscoveryRuntime(settings, advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	request := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return response
	}

	require.Equal(t, http.StatusOK, request().Code)
	runtime.refreshMetadata()
	require.Equal(t, http.StatusTooManyRequests, request().Code, "metadata publication refilled the admission bucket")
}

func TestAdminDiscoveryDoesNotProbeReadinessAfterBootstrap(t *testing.T) {
	for _, test := range []struct {
		name                     string
		datastore, authorization bool
	}{
		{name: "datastore unavailable", datastore: true},
		{name: "authorization unavailable", authorization: true},
		{name: "both unavailable", datastore: true, authorization: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := roleTestConfig(t)
			cfg.Api.Roles = []string{config.RoleAdmin}
			cfg.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "test"}
			server, err := NewServer(cfg, zap.NewNop())
			require.NoError(t, err)
			defer server.Close()
			handler := server.httpServers[0].server.Handler
			request := func() *httptest.ResponseRecorder {
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
				return response
			}
			require.Equal(t, http.StatusServiceUnavailable, request().Code)
			server.bootstrap.complete.Store(true)
			if test.datastore {
				server.roleReady.store = nil // A request-time datastore readiness probe would panic.
			}
			authorizationCalls := 0
			if test.authorization {
				server.roleReady.authorization = func(context.Context) error {
					authorizationCalls++
					return errors.New("unavailable")
				}
			}
			require.Equal(t, http.StatusOK, request().Code)
			require.Zero(t, authorizationCalls)
		})
	}
}

func TestAdminAndDiscoveryAdmissionBudgetsAreIndependent(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleAdmin}
	cfg.Api.Discovery = config.DiscoveryConfig{
		Enabled: true, ProfileID: "test", Burst: 1, RatePerSecond: 0.000001,
	}
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	defer server.Close()
	server.bootstrap.complete.Store(true)
	handler := server.httpServers[0].server.Handler
	request := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	management := request("/admin/graphql")
	require.NotEqual(t, http.StatusTooManyRequests, management.Code)
	require.Equal(t, http.StatusOK, request(discoveryPath).Code, "management must not consume discovery admission")
	require.Equal(t, http.StatusTooManyRequests, request(discoveryPath).Code)
	after := request("/admin/graphql")
	require.Equal(t, management.Code, after.Code, "exhausted discovery must not consume management admission")
	require.Equal(t, management.Body.String(), after.Body.String())
}

func TestAdminDiscoveryDisabledStillWaitsForBootstrap(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleAdmin}
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	defer server.Close()
	handler := server.httpServers[0].server.Handler
	request := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return response
	}
	require.Equal(t, http.StatusServiceUnavailable, request().Code)
	server.bootstrap.complete.Store(true)
	response := request()
	require.Equal(t, http.StatusNotFound, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
}

func TestDiscoveryReloadAndWithdrawalReplacePublicSnapshot(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleAdmin}
	cfg.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "first"}
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	defer server.Close()
	server.bootstrap.complete.Store(true)
	handler := server.httpServers[0].server.Handler
	request := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return response
	}

	initial := request()
	require.Equal(t, http.StatusOK, initial.Code)
	require.NoError(t, server.ReloadDiscovery(config.DiscoveryConfig{Enabled: true, ProfileID: "second"}))
	reloaded := request()
	require.Equal(t, http.StatusOK, reloaded.Code)
	require.NotEqual(t, initial.Header().Get("ETag"), reloaded.Header().Get("ETag"))

	require.NoError(t, server.WithdrawDiscovery())
	withdrawn := request()
	require.Equal(t, http.StatusNotFound, withdrawn.Code)
	require.Equal(t, "no-store", withdrawn.Header().Get("Cache-Control"))

	require.Error(t, server.ReloadDiscovery(config.DiscoveryConfig{
		Enabled: true, ProfileID: "second", RequiredFeatures: []string{"unknown@1"},
	}))
	invalid := request()
	require.Equal(t, http.StatusServiceUnavailable, invalid.Code)
	require.Equal(t, "no-store", invalid.Header().Get("Cache-Control"))
	require.NoError(t, server.ReloadDiscovery(config.DiscoveryConfig{Enabled: true, ProfileID: "recovered"}))
	require.Equal(t, http.StatusOK, request().Code)
}

func TestDiscoveryWithdrawalSupersedesInFlightConfigReload(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleAdmin}
	runtime, err := newDiscoveryRuntime(
		config.DiscoveryConfig{Enabled: true, ProfileID: "initial"},
		cfg.Api.Advertised,
		cfg.Api.Auth.AuthN.Chain,
		registeredDiscoveryCapabilities(),
	)
	require.NoError(t, err)
	server := &Server{cfg: cfg, log: zap.NewNop(), discovery: runtime}

	entered, release := make(chan struct{}), make(chan struct{})
	next := *cfg
	next.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "stale"}
	server.discoveryLoader = func() (*config.Config, error) {
		close(entered)
		<-release
		return &next, nil
	}
	reloadDone := make(chan struct{})
	go func() {
		defer close(reloadDone)
		server.reloadOnSignal(nil)
	}()
	<-entered

	require.NoError(t, server.WithdrawDiscovery())
	close(release)
	<-reloadDone

	response := httptest.NewRecorder()
	runtime.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusNotFound, response.Code)
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
}

func TestDiscoveryReloadDoesNotCancelSubscriptions(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleAdmin}
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server.connections.Register(context.Background(), "subscription", cancel)
	generation := server.connections.Generation()
	server.discoveryLoader = func() (*config.Config, error) { return cfg, nil }
	server.reloadOnSignal(nil)
	require.NoError(t, server.ReloadDiscovery(cfg.Api.Discovery))
	require.NoError(t, server.ReloadDiscovery(config.DiscoveryConfig{Enabled: true, ProfileID: "replacement"}))
	require.NoError(t, server.WithdrawDiscovery())
	require.NoError(t, server.WithdrawDiscovery())
	require.Error(t, server.ReloadDiscovery(config.DiscoveryConfig{Enabled: true, RequiredFeatures: []string{"unknown@1"}}))
	require.Equal(t, generation, server.connections.Generation())
	require.NoError(t, ctx.Err())
	require.Equal(t, 1, server.connections.Count())
}

type testAuthReloader func() error

func (f testAuthReloader) Reload() error { return f() }

type blockingRegistryReloader struct {
	*providerRegistryRuntime
	reloaded chan error
	release  chan struct{}
}

func (r *blockingRegistryReloader) Reload() error {
	err := r.providerRegistryRuntime.Reload()
	r.reloaded <- err
	<-r.release
	return err
}

func passwordDiscoverySettings() config.DiscoveryConfig {
	return config.DiscoveryConfig{
		Enabled: true, ProfileID: "test",
	}
}

func TestPasswordDiscoveryWaitsForLatestAuthReload(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Advertised.Admin = config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}
	cfg.Api.Discovery = passwordDiscoverySettings()
	runtime, err := newDiscoveryRuntime(
		cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities(), cfg.Api.Auth.OIDC,
	)
	require.NoError(t, err)
	started, release := make(chan struct{}, 2), make(chan error, 2)
	server := &Server{cfg: cfg, log: zap.NewNop(), discovery: runtime}
	server.authReloader = testAuthReloader(func() error { started <- struct{}{}; return <-release })
	next := *cfg
	server.discoveryLoader = func() (*config.Config, error) { return &next, nil }
	requests := make(chan uint64, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); server.runAuthReloads(ctx, requests) }()
	defer func() {
		cancel()
		release <- nil
		release <- nil
		<-done
	}()
	response := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return w
	}

	next.Api.Discovery = passwordDiscoverySettings()
	next.Api.Discovery.ProfileID = "new"
	server.reloadOnSignal(requests)
	<-started
	require.Equal(t, http.StatusServiceUnavailable, response().Code)
	next.Api.Discovery.ProfileID = "newest"
	server.reloadOnSignal(requests)
	release <- nil
	<-started
	require.Equal(t, http.StatusServiceUnavailable, response().Code, "an older completion must not publish")
	release <- errors.New("authentication failed")
	require.Eventually(t, func() bool { return errors.Is(runtime.Ready(), errDiscoveryAuthReload) }, time.Second, time.Millisecond)
	require.Equal(t, http.StatusServiceUnavailable, response().Code)

	server.reloadOnSignal(requests)
	<-started
	release <- nil
	require.Eventually(t, func() bool { return runtime.Ready() == nil }, time.Second, time.Millisecond)
	require.Contains(t, response().Body.String(), "newest")
	require.Contains(t, response().Body.String(), `"id":"simple"`)
}

func TestDiscoveryAuthzPolicyFailurePreservesStaticProvider(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
	cfg.Api.Advertised.Admin = config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}
	cfg.Api.Discovery = passwordDiscoverySettings()
	policy, err := os.ReadFile(cfg.Api.Auth.RBACLocal.PolicyFile)
	require.NoError(t, err)
	users, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.yaml")
	require.NoError(t, os.WriteFile(path, policy, 0600))
	cfg.Api.Auth.RBACLocal.PolicyFile = path
	usersPath := filepath.Join(dir, "users.yaml")
	require.NoError(t, os.WriteFile(usersPath, users, 0600))
	cfg.Api.Auth.StaticUsers.UsersFile = usersPath
	store, err := memdb.New()
	require.NoError(t, err)
	_, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer func() {
		for _, s := range shutdowns {
			s.Shutdown()
		}
	}()
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	before := httptest.NewRecorder()
	runtime.ServeHTTP(before, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.NoError(t, os.WriteFile(path, []byte("invalid: ["), 0600))
	epoch := runtime.beginAuthReload()
	updated := cfg.Api.Discovery
	updated.ProfileID = "after-policy-error"
	require.ErrorIs(t, runtime.Update(updated), errDiscoveryAuthReload)
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzReload)
	require.ErrorIs(t, err, errAuthzUnchangedAuthN)
	runtime.authReloadResult(epoch, err)
	require.NoError(t, runtime.Ready())
	w := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, discoveryPath, nil)
	request.Header.Set("If-None-Match", before.Header().Get("ETag"))
	runtime.ServeHTTP(w, request)
	require.Equal(t, http.StatusOK, w.Code)
	require.NotEqual(t, before.Header().Get("ETag"), w.Header().Get("ETag"))
	require.Contains(t, w.Body.String(), "after-policy-error")
	require.Contains(t, w.Body.String(), `"id":"simple"`)
	require.NotContains(t, w.Body.String(), `"profileId":"test"`)

	require.NoError(t, runtime.Update(updated))
	require.NoError(t, os.WriteFile(path, policy, 0600))
	epoch = runtime.beginAuthReload()
	require.NoError(t, reloader.Reload())
	runtime.authReloadResult(epoch, nil)
	w = httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Contains(t, w.Body.String(), "after-policy-error")
	require.Contains(t, w.Body.String(), `"id":"simple"`)

	require.NoError(t, os.WriteFile(usersPath, []byte("invalid: ["), 0600))
	epoch = runtime.beginAuthReload()
	err = reloader.Reload()
	require.Error(t, err)
	require.NotErrorIs(t, err, errAuthzReload)
	runtime.authReloadResult(epoch, err)
	require.ErrorIs(t, runtime.Ready(), errDiscoveryAuthReload)
}

func TestAuthzFailureRebuildsCurrentDiscovery(t *testing.T) {
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}}
	for _, tc := range []struct {
		name     string
		settings config.DiscoveryConfig
		status   int
		ready    bool
	}{
		{"removed provider", config.DiscoveryConfig{Enabled: true, ProfileID: "withdrawn"}, http.StatusOK, true},
		{"disabled", config.DiscoveryConfig{}, http.StatusNotFound, true},
		{"invalid", config.DiscoveryConfig{Enabled: true, RequiredFeatures: []string{"unknown@1"}}, http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, err := newDiscoveryRuntime(passwordDiscoverySettings(), advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities())
			require.NoError(t, err)
			epoch := runtime.beginAuthReload()
			_ = runtime.Update(tc.settings)
			runtime.authReloadResult(epoch, errAuthzUnchangedAuthN)
			w := httptest.NewRecorder()
			runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.ready, runtime.Ready() == nil)
			require.NotContains(t, w.Body.String(), `"id":"users"`)
		})
	}
}

func TestAuthzFailureWithMixedAuthN(t *testing.T) {
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys"})
	}))
	defer issuer.Close()
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"oidc", "simple", "serviceaccount", "anonymous"}
	cfg.Api.Auth.OIDC = config.OIDCConfig{IssuerURI: issuer.URL, Audience: "client"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "secret-must-not-leak"
	cfg.Api.Auth.ServiceAccount.SigningKey = generateEd25519PEMForServerTest(t)
	users, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	usersPath := filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(usersPath, users, 0600))
	cfg.Api.Auth.StaticUsers.UsersFile = usersPath
	store, err := memdb.New()
	require.NoError(t, err)
	_, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	cfg.Api.Auth.AuthZ.Provider = "unknown"
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzUnchangedAuthN)
	require.NotContains(t, err.Error(), cfg.Api.Auth.StaticUsers.JWT.Secret)
	chain := append([]string(nil), cfg.Api.Auth.AuthN.Chain...)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzReload)
	require.NotErrorIs(t, err, errAuthzUnchangedAuthN)
	cfg.Api.Auth.AuthN.Chain = chain
	cfg.Api.Auth.OIDC.Audience = "different"
	err = reloader.Reload()
	require.ErrorContains(t, err, "changing the oidc audience requires a restart")
	require.ErrorIs(t, err, errUnchangedAuthN)
	require.NotErrorIs(t, err, errAuthzReload)
	require.NotErrorIs(t, err, errAuthzUnchangedAuthN)
	require.NotContains(t, err.Error(), cfg.Api.Auth.ServiceAccount.SigningKey)
	require.NotContains(t, err.Error(), cfg.Api.Auth.StaticUsers.JWT.Secret)
	cfg.Api.Auth.OIDC.Audience = "client"
	cfg.Api.Auth.AuthZ.Provider = "simple"
	originalIssuer := cfg.Api.Auth.ServiceAccount.Issuer
	cfg.Api.Auth.ServiceAccount.Issuer = "changed"
	err = reloader.Reload()
	require.NoError(t, err)
	cfg.Api.Auth.ServiceAccount.Issuer = originalIssuer
	cfg.Api.Auth.AuthZ.Provider = "unknown"
	changed := withChangedPasswordHash(t, users)
	require.NotEqual(t, string(users), changed)
	require.NoError(t, os.WriteFile(usersPath, []byte(changed), 0600))
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzReload)
	require.NotErrorIs(t, err, errAuthzUnchangedAuthN)
	require.NotContains(t, err.Error(), "passwordHash")
}

func TestOIDCAudienceChangeIgnoredWhenProviderNotChained(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-jwt-secret"
	cfg.Api.Auth.OIDC.Audience = "startup"
	issuer := testutil.NewOIDCIssuer(t)
	cfg.Api.Auth.OIDC.IssuerURI = issuer.Server.URL
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()

	cfg.Api.Auth.OIDC.Audience = "changed"
	err = reloader.Reload()
	require.NoError(t, err)

	cfg.Api.Auth.AuthN.Chain = []string{"oidc", "simple", "anonymous"}
	err = reloader.Reload()
	require.NoError(t, err, "adding OIDC after an inactive audience change must use the newly active audience")

	principal, decision, err := registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + issuer.Token(t, "changed")}},
	})
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, "oidc", decision.Provider)
	require.NotNil(t, principal)
	require.Equal(t, "oidc-user", principal.Subject)
	staleRequest := auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + issuer.Token(t, "startup")}},
	}
	oidcProvider := registry.AuthN().Provider("oidc")
	require.NotNil(t, oidcProvider)
	principal, decision, err = oidcProvider.Authenticate(t.Context(), staleRequest)
	require.NoError(t, err)
	require.Nil(t, principal)
	require.Equal(t, auth.OutcomeChallenge, decision.Outcome)
	require.Contains(t, decision.Reason, "token verification failed")

	principal, decision, err = registry.AuthN().Authenticate(t.Context(), staleRequest)
	require.NoError(t, err)
	require.Nil(t, principal)
	require.Equal(t, auth.OutcomeDeny, decision.Outcome)
	require.Equal(t, "chain", decision.Provider)

	cfg.Api.Auth.OIDC.Audience = "changed-again"
	err = reloader.Reload()
	require.ErrorContains(t, err, "changing the oidc audience requires a restart")
	require.ErrorIs(t, err, errUnchangedAuthN)
	require.NotErrorIs(t, err, errAuthzReload)
}

func TestDiscoveryReloadIgnoresAuthorizationOnlyChanges(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Advertised.Admin = config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}
	cfg.Api.Discovery = passwordDiscoverySettings()
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	next := *cfg
	next.Api.Auth.AuthZ.Provider = "opa"
	next.Api.Auth.RBACLocal.PolicyFile = "another-policy"
	next.Api.Auth.OPA.EvidenceDirectory = "another-directory"
	next.Api.Discovery.ProfileID = "updated"
	server := &Server{cfg: cfg, discovery: runtime, discoveryLoader: func() (*config.Config, error) { return &next, nil }}
	require.NoError(t, server.reloadDiscoveryConfig())
	require.NoError(t, runtime.Ready())
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "updated")
	require.Contains(t, w.Body.String(), `"id":"simple"`)
	store, err := memdb.New()
	require.NoError(t, err)
	roleCfg := cfg.Api
	roleCfg.Roles = []string{config.RoleAdmin}
	readiness := roleReadiness{cfg: roleCfg, store: store, discovery: runtime.Ready}
	require.NotErrorIs(t, readiness.check(t.Context(), config.RoleAdmin), errDiscoveryInvalid)

	next.Api.Auth.StaticUsers.JWT.Secret = "not-installed"
	require.Error(t, server.reloadDiscoveryConfig())
	require.Error(t, runtime.Ready())
	require.ErrorIs(t, readiness.check(t.Context(), config.RoleAdmin), errDiscoveryInvalid)
}

func TestDiscoverySIGHUPAppliesLoadedAuthenticationConfig(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "old-signing-secret"
	cfg.Api.Advertised.Admin = config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}
	cfg.Api.Discovery = passwordDiscoverySettings()

	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()

	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	oldToken, _, err := registry.AuthN().IssueSession(t.Context(), "admin")
	require.NoError(t, err)
	next := *cfg
	next.Api.Auth.StaticUsers.JWT.Secret = "new-signing-secret"
	next.Api.Auth.AuthZ.Provider = "invalid-authorization"
	server := &Server{
		cfg: cfg, log: zap.NewNop(), discovery: runtime, authReloader: reloader,
		discoveryLoader: func() (*config.Config, error) { return &next, nil },
	}

	requests := make(chan uint64, 1)
	response := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return w
	}
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusServiceUnavailable, response().Code)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); server.runAuthReloads(ctx, requests) }()
	defer func() { cancel(); <-done }()
	require.Eventually(t, func() bool { return runtime.Ready() == nil }, time.Second, time.Millisecond)
	require.Equal(t, http.StatusOK, response().Code)

	principal, decision, err := registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + oldToken}},
	})
	require.NoError(t, err)
	require.NotEqual(t, auth.OutcomeAllow, decision.Outcome)
	require.Nil(t, principal)

	newToken, _, err := registry.AuthN().IssueSession(t.Context(), "admin")
	require.NoError(t, err)
	require.NotEqual(t, oldToken, newToken)
	principal, decision, err = registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + newToken}},
	})
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, "admin", principal.Subject)
}

func TestDiscoverySignalFailedAuthenticationWithdrawalAndRecovery(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "old-signing-secret"
	cfg.Api.Advertised.Admin = config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}
	cfg.Api.Discovery = passwordDiscoverySettings()
	cfg.Api.Discovery.AllowLocalHTTP = true
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	oldToken, _, err := registry.AuthN().IssueSession(t.Context(), "admin")
	require.NoError(t, err)
	usersFile := cfg.Api.Auth.StaticUsers.UsersFile
	next := *cfg
	next.Api.Auth.StaticUsers.JWT.Secret = "new-signing-secret"
	next.Api.Auth.StaticUsers.UsersFile = filepath.Join(usersFile, "missing-users.yaml")
	server := &Server{cfg: cfg, log: zap.NewNop(), discovery: runtime, authReloader: reloader,
		discoveryLoader: func() (*config.Config, error) { return &next, nil }}
	requests := make(chan uint64, 1)
	status := func() int {
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return w.Code
	}
	finish := func() error {
		epoch := <-requests
		err := reloader.Reload()
		runtime.authReloadResult(epoch, err)
		return err
	}

	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusServiceUnavailable, status())
	require.Error(t, finish())
	require.Equal(t, http.StatusServiceUnavailable, status())
	_, decision, err := registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + oldToken}},
	})
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)

	next.Api.Discovery.Enabled = false
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusNotFound, status())
	require.Error(t, finish())
	require.Equal(t, http.StatusNotFound, status())

	next.Api.Discovery = passwordDiscoverySettings()
	next.Api.Discovery.RequiredFeatures = []string{"invalid@1"}
	next.Api.Auth.StaticUsers.UsersFile = usersFile
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusServiceUnavailable, status())
	require.NoError(t, finish())
	require.Equal(t, http.StatusServiceUnavailable, status())
	_, decision, err = registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + oldToken}},
	})
	require.NoError(t, err)
	require.NotEqual(t, auth.OutcomeAllow, decision.Outcome, "invalid discovery must not retain old credentials")

	next.Api.Discovery.RequiredFeatures = nil
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusServiceUnavailable, status())
	require.NoError(t, finish())
	require.Equal(t, http.StatusOK, status())
	_, decision, err = registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + oldToken}},
	})
	require.NoError(t, err)
	require.NotEqual(t, auth.OutcomeAllow, decision.Outcome)

	next.Api.Auth.AuthN.Chain = []string{"anonymous"}
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusOK, status(), "the candidate chain already removed the password provider binding")
	require.NoError(t, finish())
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, w.Code, "the publication should reflect the new anonymous-only provider chain")
	require.NotContains(t, w.Body.String(), `"id":"simple"`)
}

func TestSignalWithdrawalDuringOIDCConstruction(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys"})
	}))
	defer issuer.Close()
	cfg := roleTestConfig(t)
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	runtime, err := newDiscoveryRuntime(config.DiscoveryConfig{Enabled: true, ProfileID: "initial"}, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	next := *cfg
	next.Api.Auth.AuthN.Chain = []string{"oidc", "anonymous"}
	next.Api.Auth.OIDC = config.OIDCConfig{IssuerURI: issuer.URL, Audience: "client"}
	next.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "initial"}
	server := &Server{cfg: cfg, log: zap.NewNop(), discovery: runtime, authReloader: reloader, discoveryLoader: func() (*config.Config, error) { return &next, nil }}
	requests := make(chan uint64, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); server.runAuthReloads(ctx, requests) }()
	var stop sync.Once
	stopWorker := func() { stop.Do(func() { cancel(); close(release); <-done }) }
	defer stopWorker()
	server.reloadOnSignal(requests)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("OIDC construction did not start")
	}
	next.Api.Discovery.Enabled = false
	next.Api.Auth.AuthN.Chain = []string{"anonymous"}
	withdrawn := make(chan struct{})
	go func() { server.reloadOnSignal(requests); close(withdrawn) }()
	select {
	case <-withdrawn:
	case <-time.After(time.Second):
		t.Fatal("withdrawal blocked by provider construction")
	}
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusNotFound, w.Code)
	stopWorker()
	require.Nil(t, registry.AuthN().Provider("oidc"), "superseded construction must not replace the registry")
}

func TestReloadRejectsStartupBoundAuthenticationChanges(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.ServiceAccount.Audience = "startup"
	store, err := memdb.New()
	require.NoError(t, err)
	_, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	next := *cfg
	next.Api.Auth.ServiceAccount.Audience = "changed"
	reloader.ApplyReloadConfig(&next)
	require.ErrorContains(t, reloader.Reload(), "audience")
	next.Api.Auth.ServiceAccount.Audience = "startup"
	next.Api.Auth.Kratos.WebhookURI = "http://localhost:9001"
	reloader.ApplyReloadConfig(&next)
	require.ErrorContains(t, reloader.Reload(), "webhook")
}

func TestMalformedDiscoveryStillReloadsValidAuthentication(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "old-secret"
	users, err := filepath.Abs(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "simple,anonymous")
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE", users)
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "new-secret")
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[api.discovery]\nenabled = 'invalid'\n"), 0600))
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	oldToken, _, err := registry.AuthN().IssueSession(t.Context(), "admin")
	require.NoError(t, err)
	runtime, err := newDiscoveryRuntime(config.DiscoveryConfig{Enabled: true, ProfileID: "initial"}, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	server := &Server{cfg: cfg, log: zap.NewNop(), discovery: runtime, authReloader: reloader, discoveryLoader: discoveryConfigLoader([]string{"--config-file", path}, cfg)}
	requests := make(chan uint64, 1)
	server.reloadOnSignal(requests)
	epoch := <-requests
	err = reloader.Reload()
	runtime.authReloadResult(epoch, err)
	require.NoError(t, err)
	_, decision, err := registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + oldToken}}})
	require.NoError(t, err)
	require.NotEqual(t, auth.OutcomeAllow, decision.Outcome)
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestInvalidAuthLoadDiscardsPendingCandidate(t *testing.T) {
	cfg := roleTestConfig(t)
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	next := *cfg
	next.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	next.Api.Auth.StaticUsers.JWT.Secret = "candidate"
	reloader.ApplyReloadConfig(&next)
	reloader.InvalidatePendingReload()
	require.ErrorContains(t, reloader.Reload(), "configuration reload failed")
	require.Nil(t, registry.AuthN().Provider("simple"))
}

func TestOIDCConstructionHasDeadline(t *testing.T) {
	issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer issuer.Close()
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"oidc"}
	cfg.Api.Auth.OIDC = config.OIDCConfig{IssuerURI: issuer.URL, Audience: "client"}
	store, err := memdb.New()
	require.NoError(t, err)
	started := time.Now()
	_, _, _, err = buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(started), 8*time.Second)
}

func TestDiscoverySignalWaitsForMatchingRegistryGeneration(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "initial-secret"
	cfg.Api.Advertised.Admin = config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}
	cfg.Api.Discovery = passwordDiscoverySettings()
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	blocking := &blockingRegistryReloader{providerRegistryRuntime: reloader, reloaded: make(chan error, 2), release: make(chan struct{}, 2)}
	next := *cfg
	server := &Server{cfg: cfg, log: zap.NewNop(), discovery: runtime, authReloader: blocking,
		discoveryLoader: func() (*config.Config, error) { return &next, nil }}
	requests := make(chan uint64, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); server.runAuthReloads(ctx, requests) }()
	defer func() { cancel(); close(blocking.release); <-done }()
	status := func() int {
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return w.Code
	}

	next.Api.Auth.StaticUsers.JWT.Secret = "first-secret"
	server.reloadOnSignal(requests)
	require.NoError(t, <-blocking.reloaded)
	firstToken, _, err := registry.AuthN().IssueSession(t.Context(), "admin")
	require.NoError(t, err)
	next.Api.Auth.StaticUsers.JWT.Secret = "second-secret"
	next.Api.Discovery.ProfileID = "latest"
	server.reloadOnSignal(requests)
	blocking.release <- struct{}{}
	require.NoError(t, <-blocking.reloaded)
	require.Equal(t, http.StatusServiceUnavailable, status())
	blocking.release <- struct{}{}
	require.Eventually(t, func() bool { return runtime.Ready() == nil }, time.Second, time.Millisecond)
	require.Equal(t, http.StatusOK, status())
	_, decision, err := registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + firstToken}},
	})
	require.NoError(t, err)
	require.NotEqual(t, auth.OutcomeAllow, decision.Outcome)
}

func TestDiscoveryMixedProviderFailureKeepsVerifiedStaticAuthentication(t *testing.T) {
	var fail atomic.Bool
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if fail.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": issuer.URL, "jwks_uri": issuer.URL + "/keys"})
	}))
	defer issuer.Close()
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"oidc", "simple", "anonymous"}
	cfg.Api.Auth.OIDC = config.OIDCConfig{IssuerURI: issuer.URL, Audience: "client"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "private-signing-secret"
	users, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(path, users, 0600))
	cfg.Api.Auth.StaticUsers.UsersFile = path
	cfg.Api.Advertised.Admin = config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}
	cfg.Api.Discovery = passwordDiscoverySettings()
	cfg.Api.Discovery.AllowLocalHTTP = true
	store, err := memdb.New()
	require.NoError(t, err)
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	runtime, err := newDiscoveryRuntime(
		cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities(), cfg.Api.Auth.OIDC,
	)
	require.NoError(t, err)
	authRequest := httptest.NewRequest(http.MethodGet, "/", nil)
	authRequest.SetBasicAuth("admin", "admin123")
	principal, decision, err := registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{Header: authRequest.Header})
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, "admin", principal.Subject)
	token, _, err := registry.AuthN().IssueSession(t.Context(), "admin")
	require.NoError(t, err)
	bearerRequest := auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + token}}}
	principal, decision, err = registry.AuthN().Authenticate(t.Context(), bearerRequest)
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, "admin", principal.Subject)
	active := registry.AuthN().Provider("simple")
	fail.Store(true)
	epoch := runtime.beginAuthReload()
	updated := passwordDiscoverySettings()
	updated.AllowLocalHTTP = true
	updated.ProfileID = "reconciled"
	require.ErrorIs(t, runtime.Update(updated), errDiscoveryAuthReload)
	err = reloader.Reload()
	require.ErrorIs(t, err, errUnchangedAuthN)
	require.Same(t, active, registry.AuthN().Provider("simple"))
	runtime.authReloadResult(epoch, err)
	require.NoError(t, runtime.Ready())
	principal, decision, err = registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{Header: authRequest.Header})
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, "admin", principal.Subject)
	principal, decision, err = registry.AuthN().Authenticate(t.Context(), bearerRequest)
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, "admin", principal.Subject)
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "reconciled")
	require.Contains(t, w.Body.String(), `"scheme":"basic"`)
	require.NotContains(t, w.Body.String(), cfg.Api.Auth.StaticUsers.JWT.Secret)
	require.NotContains(t, w.Body.String(), "passwordHash")
	require.NotContains(t, w.Body.String(), "$2a$")

	expanded := cloneDiscoverySettings(updated)
	expanded.Providers = []config.DiscoveryProvider{{Profiles: []config.DiscoveryClientProfile{{
		ID: "cli", ApplicationKind: "native", BootstrapMethod: "pre_registered", ClientID: "client",
		Scopes: []string{"openid"}, TokenEndpointAuthMethod: "none", Flows: []string{"authorization_code_pkce"},
	}}}}
	require.ErrorIs(t, runtime.Update(expanded), errDiscoveryAuthReload)
	require.NoError(t, runtime.Update(updated))
	changed := strings.Replace(string(users), "$2a$", "$2b$", 1)
	require.NotEqual(t, string(users), changed)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0600))
	epoch = runtime.beginAuthReload()
	err = reloader.Reload()
	require.Error(t, err)
	require.NotErrorIs(t, err, errUnchangedAuthN)
	runtime.authReloadResult(epoch, err)
	require.ErrorIs(t, runtime.Ready(), errDiscoveryAuthReload)
	w = httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NotContains(t, w.Body.String(), "$2b$")
	require.NoError(t, os.WriteFile(path, users, 0600))
	epoch = runtime.beginAuthReload()
	err = reloader.Reload()
	require.ErrorIs(t, err, errUnchangedAuthN)
	runtime.authReloadResult(epoch, err)
	require.NoError(t, runtime.Ready())
	withoutProvider := config.DiscoveryConfig{Enabled: true, ProfileID: "no-provider"}
	withoutProvider.AllowLocalHTTP = true
	require.NoError(t, runtime.Update(withoutProvider))
	w = httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"id":"simple"`)
	require.NoError(t, runtime.Update(updated))
}

func TestDiscoveryReloadOwnsSettings(t *testing.T) {
	settings := passwordDiscoverySettings()
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}}
	runtime, err := newDiscoveryRuntime(settings, advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	epoch := runtime.beginAuthReload()
	settings.ProfileID = "mutated"
	runtime.authReloadResult(epoch, errAuthzUnchangedAuthN)
	require.NoError(t, runtime.Ready())
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `"profileId":"test"`)
	require.Contains(t, w.Body.String(), `"id":"simple"`)
	require.NotContains(t, w.Body.String(), "mutated")
}

func TestConcurrentDiscoveryAuthzReloadPublishesCoherentSnapshots(t *testing.T) {
	settings := passwordDiscoverySettings()
	settings.RatePerSecond, settings.Burst = 100000, 100000
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}}
	runtime, err := newDiscoveryRuntime(settings, advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	problems := make(chan string, 400)
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 100 {
				w := httptest.NewRecorder()
				runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
				if w.Code == http.StatusServiceUnavailable {
					continue
				}
				if w.Code != http.StatusOK {
					problems <- fmt.Sprintf("unexpected status %d", w.Code)
					continue
				}
				var document struct {
					ProfileID      string `json:"profileId"`
					Authentication struct {
						Providers []struct {
							ID string `json:"id"`
						} `json:"providers"`
					} `json:"authentication"`
				}
				if err := json.Unmarshal(w.Body.Bytes(), &document); err != nil ||
					len(document.Authentication.Providers) != 1 ||
					document.Authentication.Providers[0].ID != "simple" ||
					(document.ProfileID != "test" && document.ProfileID != "updated") {
					problems <- "mixed or invalid discovery snapshot"
				}
			}
		}()
	}
	for range 50 {
		epoch := runtime.beginAuthReload()
		updated := passwordDiscoverySettings()
		updated.RatePerSecond, updated.Burst = 100000, 100000
		updated.ProfileID = "updated"
		require.ErrorIs(t, runtime.Update(updated), errDiscoveryAuthReload)
		runtime.authReloadResult(epoch, errAuthzUnchangedAuthN)
		require.NoError(t, runtime.Update(settings))
	}
	readers.Wait()
	close(problems)
	for problem := range problems {
		t.Error(problem)
	}
}

func TestAuthzFailureRequiresUnchangedLoadedCredentials(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
	dir := t.TempDir()
	users, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	policy, err := os.ReadFile(cfg.Api.Auth.RBACLocal.PolicyFile)
	require.NoError(t, err)
	usersPath, policyPath := filepath.Join(dir, "users.yaml"), filepath.Join(dir, "policy.yaml")
	require.NoError(t, os.WriteFile(usersPath, users, 0600))
	require.NoError(t, os.WriteFile(policyPath, policy, 0600))
	cfg.Api.Auth.StaticUsers.UsersFile, cfg.Api.Auth.RBACLocal.PolicyFile = usersPath, policyPath
	store, err := memdb.New()
	require.NoError(t, err)
	_, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}}
	runtime, err := newDiscoveryRuntime(passwordDiscoverySettings(), advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(policyPath, []byte("invalid: ["), 0600))
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzUnchangedAuthN)
	// A valid file with the same usernames but a changed password hash must
	// not be mistaken for the provider currently serving requests.
	changed := withChangedPasswordHash(t, users)
	require.NotEqual(t, string(users), changed)
	require.NoError(t, os.WriteFile(usersPath, []byte(changed), 0600))
	epoch := runtime.beginAuthReload()
	updated := passwordDiscoverySettings()
	updated.ProfileID = "not-installed"
	require.ErrorIs(t, runtime.Update(updated), errDiscoveryAuthReload)
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzReload)
	require.NotErrorIs(t, err, errAuthzUnchangedAuthN)
	runtime.authReloadResult(epoch, err)
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NotContains(t, w.Body.String(), "not-installed")
	require.NoError(t, os.WriteFile(usersPath, users, 0600))
	cfg.Api.Auth.StaticUsers.JWT.Secret = "different-secret"
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzReload)
	require.NotErrorIs(t, err, errAuthzUnchangedAuthN)
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
	cfg.Api.Auth.UserDir.Provider = "kratos"
	err = reloader.Reload()
	require.ErrorIs(t, err, errAuthzReload)
	require.NotErrorIs(t, err, errAuthzUnchangedAuthN)
}

func TestAuthorizationReloadFailureClassification(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "anonymous"}
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
	store, err := memdb.New()
	require.NoError(t, err)
	_, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer shutdowns[0].Shutdown()
	for _, tc := range []struct {
		name   string
		change func()
	}{
		{"unknown provider", func() { cfg.Api.Auth.AuthZ.Provider = "unknown" }},
		{"invalid opa settings", func() { cfg.Api.Auth.OPA.WritesEnabled = true }},
		{"opa transition", func() { cfg.Api.Auth.AuthZ.Provider = "opa" }},
		{"evidence transition", func() { cfg.Api.Auth.OPA.EvidenceDirectory = "/private" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := cfg.Api.Auth
			defer func() { cfg.Api.Auth = original }()
			tc.change()
			err := reloader.Reload()
			require.ErrorIs(t, err, errAuthzReload)
			require.ErrorIs(t, err, errAuthzUnchangedAuthN)
		})
	}
}

func TestStaleSuccessfulReloadInvalidatesRestorableDiscovery(t *testing.T) {
	settings := passwordDiscoverySettings()
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}}
	runtime, err := newDiscoveryRuntime(settings, advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	older := runtime.beginAuthReload()
	newer := runtime.beginAuthReload()
	runtime.authReloadResult(older, nil)
	runtime.authReloadResult(newer, errAuthzUnchangedAuthN)
	require.ErrorIs(t, runtime.Ready(), errDiscoveryAuthReload)
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestDiscoveryImplicitSourceMustRemainPresent(t *testing.T) {
	roleTestConfig(t)
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("config.toml", []byte("[api.discovery]\nenabled = true\nprofile_id = 'original'\n"), 0600))
	cfg, err := config.Load()
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(cfg.ConfigFileUsed))
	loader := discoveryConfigLoader(nil, cfg)
	require.NoError(t, os.Remove("config.toml"))
	_, err = loader()
	require.Error(t, err)
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	server := &Server{cfg: cfg, discovery: runtime, discoveryLoader: loader, log: zap.NewNop()}
	server.reloadOnSignal(nil)
	require.Error(t, runtime.Ready())
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestDiscoveryFileReloadIsolatesAuthorization(t *testing.T) {
	roleTestConfig(t)
	dir := fmt.Sprintf("discovery-isolation-test-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "config.toml")
	write := func(content string) { require.NoError(t, os.WriteFile(path, []byte(content), 0600)) }
	base := "[api.discovery]\nenabled = true\nprofile_id = 'initial'\n"
	write(base)
	cfg, err := config.LoadFrom(path)
	require.NoError(t, err)
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	server := &Server{cfg: cfg, discovery: runtime, discoveryLoader: discoveryConfigLoader([]string{"--config-file", path}, cfg), log: zap.NewNop()}
	status := func() int {
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return w.Code
	}
	badAuthz := "\n[api.authorization.opa]\nmax_staleness = 'invalid'\n"
	write("[api.discovery]\nenabled = true\nprofile_id = 'changed'\n" + badAuthz)
	_, err = config.LoadFrom(path)
	require.Error(t, err, "normal server configuration must reject malformed authorization")
	require.NoError(t, server.reloadDiscoveryConfig())
	require.NoError(t, runtime.Ready())
	require.Equal(t, http.StatusOK, status())
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Contains(t, w.Body.String(), "changed")
	write("[api.discovery]\nenabled = true\nprofile_id = 'validated'\n[api.authorization.opa]\nmax_staleness = '1h'\n")
	_, err = config.LoadFrom(path)
	require.Error(t, err, "normal server configuration must validate authorization bounds")
	require.NoError(t, server.reloadDiscoveryConfig())
	require.NoError(t, runtime.Ready())

	write("[api.discovery]\nenabled = true\nprofile_id = 'changed'\nrequired_features = ['unsupported@1']\n" + badAuthz)
	require.Error(t, server.reloadDiscoveryConfig())
	require.Equal(t, http.StatusServiceUnavailable, status())

	write("[api.discovery]\nenabled = 'not-a-bool'\n" + badAuthz)
	require.Error(t, server.reloadDiscoveryConfig())
	require.Equal(t, http.StatusServiceUnavailable, status())

	write("[api.discovery]\nenabled = true\nprofile_id = 'changed'\n[api.authentication.oidc]\nclock_skew = 'invalid'\n" + badAuthz)
	require.Error(t, server.reloadDiscoveryConfig())
	require.Equal(t, http.StatusServiceUnavailable, status())

	write("[api.discovery]\nenabled = true\nprofile_id = 'changed'\n[api.advertised.admin]\ndisclose = 'invalid'\n" + badAuthz)
	require.Error(t, server.reloadDiscoveryConfig())
	require.Equal(t, http.StatusServiceUnavailable, status())

	write("[api.discovery]\nenabled = false\n" + badAuthz)
	require.NoError(t, server.reloadDiscoveryConfig())
	require.Equal(t, http.StatusNotFound, status())
	write("[api.discovery]\nenabled = true\nprofile_id = 'changed'\n[api.advertised.admin]\ndisclose = true\n" + badAuthz)
	require.Error(t, server.reloadDiscoveryConfig())
	require.Equal(t, http.StatusServiceUnavailable, status())
	require.NoError(t, os.Remove(path))
	require.Error(t, server.reloadDiscoveryConfig())
	require.Equal(t, http.StatusServiceUnavailable, status())
}

func TestDiscoveryFileReloadKeepsStaticCredentialsFailClosed(t *testing.T) {
	roleTestConfig(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "simple,anonymous")
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "test-secret")
	dir := fmt.Sprintf("discovery-static-test-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "config.toml")
	settings := `[api.discovery]
enabled = true
profile_id = "initial"
`
	require.NoError(t, os.WriteFile(path, []byte(settings), 0600))
	cfg, err := config.LoadFrom(path)
	require.NoError(t, err)
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	server := &Server{cfg: cfg, discovery: runtime, discoveryLoader: discoveryConfigLoader([]string{"--config-file", path}, cfg), log: zap.NewNop()}
	require.NoError(t, os.WriteFile(path, []byte(settings+"\n[api.authorization.opa]\nmax_staleness = 'bad'\n"), 0600))
	epoch := runtime.beginAuthReload()
	require.ErrorIs(t, server.reloadDiscoveryConfig(), errDiscoveryAuthReload)
	runtime.authReloadResult(epoch, errors.New("authentication not verified"))
	require.ErrorIs(t, runtime.Ready(), errDiscoveryAuthReload)
	require.NoError(t, os.WriteFile(path, []byte("[api.discovery]\nenabled = false\n[api.authorization.opa]\nmax_staleness = 'bad'\n"), 0600))
	require.NoError(t, server.reloadDiscoveryConfig())
	runtime.authReloadResult(runtime.beginAuthReload(), errors.New("authentication not verified"))
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestDiscoveryFileReloadChangesPublicDisclosure(t *testing.T) {
	roleTestConfig(t)
	dir := fmt.Sprintf("discovery-disclosure-test-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "config.toml")
	base := `[api.advertised.admin]
uri = "https://example.com/admin/graphql"
disclose = true
[api.discovery]
enabled = true
profile_id = "test"
`
	require.NoError(t, os.WriteFile(path, []byte(base), 0600))
	cfg, err := config.LoadFrom(path)
	require.NoError(t, err)
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	server := &Server{cfg: cfg, discovery: runtime, discoveryLoader: discoveryConfigLoader([]string{"--config-file", path}, cfg)}
	addition := `
[[api.discovery.endpoints]]
id = "admin"
role = "admin"
protocol = "graphql-over-http"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
[api.authorization.opa]
max_staleness = "bad"
`
	require.NoError(t, os.WriteFile(path, []byte(base+addition), 0600))
	require.Error(t, server.reloadDiscoveryConfig())
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NoError(t, os.WriteFile(path, []byte(base+"[api.authorization.opa]\nmax_staleness = 'bad'\n"), 0600))
	require.NoError(t, server.reloadDiscoveryConfig())
	w = httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "https://example.com/admin/graphql",
		"removing the unsupported endpoint tuple restores inferred publication")
}

func TestDiscoveryFileReloadHonorsOverlayAndEnvironment(t *testing.T) {
	roleTestConfig(t)
	dir := fmt.Sprintf("discovery-precedence-test-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	base, overlay := filepath.Join(dir, "base.toml"), filepath.Join(dir, "overlay.toml")
	require.NoError(t, os.WriteFile(base, []byte("[api.discovery]\nenabled = true\nprofile_id = 'base'\n"), 0600))
	require.NoError(t, os.WriteFile(overlay, []byte("[api.discovery]\nprofile_id = 'overlay'\n[api.authorization.opa]\nrebuild_workers = 'invalid'\n"), 0600))
	loader := discoveryConfigLoader([]string{"--config-file", base, "--config-file", overlay}, nil)
	cfg, err := loader()
	require.NoError(t, err)
	require.Equal(t, "overlay", cfg.Api.Discovery.ProfileID)
	t.Setenv("GITSTORE_API__DISCOVERY__PROFILE_ID", "environment")
	cfg, err = loader()
	require.NoError(t, err)
	require.Equal(t, "environment", cfg.Api.Discovery.ProfileID)
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__REBUILD_WORKERS", "2")
	_, err = config.LoadFromFiles([]string{base, overlay})
	require.NoError(t, err, "environment must override the malformed file value")
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__REBUILD_WORKERS", "invalid")
	_, err = config.LoadFromFiles([]string{base, overlay})
	require.Error(t, err)
	_, err = loader()
	require.NoError(t, err, "malformed authorization environment must not block discovery")
	t.Setenv("GITSTORE_API__DISCOVERY__ENABLED", "invalid")
	_, err = loader()
	require.Error(t, err)
	require.NoError(t, os.Remove(overlay))
	_, err = loader()
	require.Error(t, err)
}

func TestDiscoverySignalReloadWhileAuthenticationBlocked(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "initial"}
	runtime, err := newDiscoveryRuntime(cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	server := &Server{cfg: cfg, log: zap.NewNop(), discovery: runtime}
	server.authReloader = testAuthReloader(func() error {
		select {
		case <-entered:
		default:
			close(entered)
			<-release
		}
		return nil
	})
	next := *cfg
	server.discoveryLoader = func() (*config.Config, error) { return &next, nil }
	requests := make(chan uint64, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer close(finished)
		server.runAuthReloads(ctx, requests)
	}()
	response := func() int {
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return w.Code
	}

	next.Api.Discovery.Enabled = false
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusNotFound, response())
	<-entered
	next.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "new", RequiredFeatures: []string{"invalid@1"}}
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusServiceUnavailable, response())
	next.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "new"}
	next.Api.Auth.AuthN.Chain = []string{"changed"}
	server.reloadOnSignal(requests)
	require.Equal(t, http.StatusServiceUnavailable, response(), "changed auth dependencies must not republish stale bindings")
	cancel()
	close(release)
	<-finished
}

func TestFailedAuthReloadWithdrawsPasswordBinding(t *testing.T) {
	settings := passwordDiscoverySettings()
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://example.com/admin/graphql", Disclose: true}}
	runtime, err := newDiscoveryRuntime(settings, advertised, []string{"simple", "anonymous"}, registeredDiscoveryCapabilities())
	require.NoError(t, err)
	server := &Server{log: zap.NewNop(), discovery: runtime, authReloader: testAuthReloader(func() error { return errors.New("failed") })}
	requests := make(chan uint64, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go server.runAuthReloads(ctx, requests)
	requests <- runtime.beginAuthReload()
	require.Eventually(t, func() bool { return runtime.Ready() != nil }, time.Second, time.Millisecond)
	w := httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NotContains(t, w.Body.String(), "users")
	require.ErrorIs(t, runtime.Update(settings), errDiscoveryAuthReload)
	runtime.invalidateConfig()
	runtime.authReloadResult(runtime.beginAuthReload(), nil)
	require.Error(t, runtime.Ready(), "auth recovery must not republish a rejected discovery configuration")
	require.NoError(t, runtime.Update(settings))
	require.NoError(t, runtime.Ready())
	w = httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusOK, w.Code)
	epoch := runtime.beginAuthReload()
	runtime.authReloadResult(epoch, errors.New("failed again"))
	runtime.authReloadResult(epoch, nil)
	require.NoError(t, runtime.Ready(), "successful auth recovery should restore a valid configuration")
	require.NoError(t, runtime.Withdraw())
	runtime.authReloadResult(runtime.beginAuthReload(), errors.New("failed while disabled"))
	w = httptest.NewRecorder()
	runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.ErrorIs(t, runtime.Update(settings), errDiscoveryAuthReload, "provider bindings are derived and remain fail closed")
}

func TestInvalidDiscoveryFailsClosedAndBlocksReadiness(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleAdmin}
	cfg.Api.Discovery = config.DiscoveryConfig{
		Enabled: true, ProfileID: "test", RequiredFeatures: []string{"admin.self-access-review@1"},
	}

	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	defer server.Close()
	server.bootstrap.complete.Store(true)
	server.roleReady.store = nil
	for _, path := range []string{discoveryPath, "/ready", "/ready/admin"} {
		response := httptest.NewRecorder()
		server.httpServers[0].server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, http.StatusServiceUnavailable, response.Code, path)
		if path == discoveryPath {
			require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
		}
	}
}

func TestDiscoveryIsNotMountedOnStorefront(t *testing.T) {
	cfg := roleTestConfig(t)
	cfg.Api.Roles = []string{config.RoleStorefront}
	cfg.Api.Discovery = config.DiscoveryConfig{Enabled: true, ProfileID: "test"}
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	defer server.Close()
	response := httptest.NewRecorder()
	server.httpServers[0].server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
	require.Equal(t, http.StatusNotFound, response.Code)
}

func TestDiscoveryFloorEnforcedOnAllRolesEvenWhenDisabled(t *testing.T) {
	for _, role := range []string{config.RoleAdmin, config.RoleCatalog, config.RoleSmartHTTP, config.RoleStorefront} {
		t.Run(role, func(t *testing.T) {
			cfg := roleTestConfig(t)
			cfg.Api.Roles = []string{role}
			cfg.Api.Discovery = config.DiscoveryConfig{RequiredFeatures: []string{"unknown@1"}}
			server, err := NewServer(cfg, zap.NewNop())
			require.NoError(t, err)
			defer server.Close()
			require.Error(t, server.discovery.Ready())
			require.ErrorIs(t, server.roleReady.check(t.Context(), role), errDiscoveryInvalid)
			for _, endpoint := range server.httpServers {
				response := httptest.NewRecorder()
				endpoint.server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ready/"+role, nil))
				require.Equal(t, http.StatusServiceUnavailable, response.Code)
				require.Contains(t, response.Body.String(), errDiscoveryInvalid.Error())
			}
			require.NoError(t, server.ReloadDiscovery(config.DiscoveryConfig{RequiredFeatures: []string{"discovery@1"}}))
			require.NoError(t, server.discovery.Ready())
			for _, endpoint := range server.httpServers {
				if endpoint.name == "admin" {
					continue
				}
				response := httptest.NewRecorder()
				endpoint.server.Handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
				require.Equal(t, http.StatusNotFound, response.Code)
			}
		})
	}
}

func TestDiscoverySIGHUPReload(t *testing.T) {
	if os.Getenv("GITSTORE_DISCOVERY_SIGNAL_CHILD") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDiscoverySIGHUPReload$")
		cmd.Env = append(os.Environ(), "GITSTORE_DISCOVERY_SIGNAL_CHILD=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, string(output))
		return
	}

	dir := fmt.Sprintf("discovery-reload-test-%d", os.Getpid())
	require.NoError(t, os.Mkdir(dir, 0700))
	defer os.RemoveAll(dir)
	base, overlay := filepath.Join(dir, "base.toml"), filepath.Join(dir, "overlay.toml")
	require.NoError(t, os.WriteFile(base, []byte("[api.discovery]\nenabled = true\nprofile_id = 'base'\n"), 0600))
	writeOverlay := func(contents string) {
		require.NoError(t, os.WriteFile(overlay, []byte(contents), 0600))
	}
	writeOverlay("[api.discovery]\nprofile_id = 'first'\n")
	roleCfg := roleTestConfig(t)
	loader := discoveryConfigLoader([]string{"serve", "--config-file", base, "--config-file=" + overlay}, nil)
	cfg, err := config.LoadFromFiles([]string{base, overlay})
	require.NoError(t, err)
	cfg.Api.Roles = []string{config.RoleAdmin}
	cfg.Api.AdminPort = roleCfg.Api.AdminPort
	cfg.Api.Auth.RBACLocal.PolicyFile = roleCfg.Api.Auth.RBACLocal.PolicyFile
	cfg.Api.Auth.StaticUsers.UsersFile = roleCfg.Api.Auth.StaticUsers.UsersFile
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	defer server.Close()
	// Match the unchanged active startup state while retaining real file reloads.
	server.discoveryLoader = func() (*config.Config, error) {
		loaded, err := loader()
		if err == nil {
			loaded.Api.Roles = cfg.Api.Roles
			loaded.Api.Auth.RBACLocal.PolicyFile = cfg.Api.Auth.RBACLocal.PolicyFile
			loaded.Api.Auth.StaticUsers.UsersFile = cfg.Api.Auth.StaticUsers.UsersFile
		}
		return loaded, err
	}
	entered, release := make(chan struct{}), make(chan struct{})
	server.authReloader = testAuthReloader(func() error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return nil
	})
	server.Start()
	server.bootstrap.complete.Store(true)
	client := &http.Client{Timeout: time.Second}
	url := "http://" + server.httpServers[0].listener.Addr().String() + discoveryPath
	fetch := func() (int, string) {
		response, err := client.Get(url)
		if err != nil {
			return 0, ""
		}
		defer response.Body.Close()
		return response.StatusCode, response.Header.Get("ETag")
	}
	request := func() int { code, _ := fetch(); return code }
	etag := func() string { _, tag := fetch(); return tag }
	old := etag()
	signal := func() { require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGHUP)) }
	writeOverlay("[api.discovery]\nprofile_id = 'second'\n")
	signal()
	require.Eventually(t, func() bool { return etag() != old && request() == http.StatusOK }, 3*time.Second, 10*time.Millisecond)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("authentication reload did not start")
	}
	close(release)
	writeOverlay("[api.discovery\ninvalid")
	signal()
	require.Eventually(t, func() bool { return request() == http.StatusServiceUnavailable && server.discovery.Ready() != nil }, 3*time.Second, 10*time.Millisecond)
	writeOverlay("[api.discovery]\nprofile_id = 'recovered'\n")
	signal()
	require.Eventually(t, func() bool { return request() == http.StatusOK && server.discovery.Ready() == nil }, 3*time.Second, 10*time.Millisecond)
	writeOverlay("[api.discovery]\nprofile_id = 'unsafe'\n[api.advertised.admin]\ndisclose = true\n")
	signal()
	require.Eventually(t, func() bool { return request() == http.StatusServiceUnavailable && server.discovery.Ready() != nil }, 3*time.Second, 10*time.Millisecond)
	writeOverlay("[api.discovery]\nrequired_features = ['unsupported@1']\n")
	signal()
	require.Eventually(t, func() bool {
		err := server.discovery.Ready()
		return request() == http.StatusServiceUnavailable && err != nil && err.Error() == "unsupported or duplicate required feature"
	}, 3*time.Second, 10*time.Millisecond)
	writeOverlay("[api.discovery]\nenabled = false\n")
	signal()
	require.Eventually(t, func() bool { return request() == http.StatusNotFound && server.discovery.Ready() == nil }, 3*time.Second, 10*time.Millisecond)
}

func TestDiscoveryMetadataSourceReloadWithdrawsPreviousObservationBeforePublication(t *testing.T) {
	const audience = "https://api.example.test/gitstore"
	var first *httptest.Server
	first = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": first.URL, "authorization_endpoint": first.URL + "/old-authorize",
			"token_endpoint": first.URL + "/token", "grant_types_supported": []string{"authorization_code"},
			"response_types_supported": []string{"code"}, "scopes_supported": []string{"openid"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	}))
	defer first.Close()

	secondStarted := make(chan struct{})
	releaseSecond := make(chan struct{})
	var secondOnce sync.Once
	var second *httptest.Server
	second = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondOnce.Do(func() { close(secondStarted) })
		select {
		case <-releaseSecond:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": second.URL, "authorization_endpoint": second.URL + "/new-authorize",
			"token_endpoint": second.URL + "/token", "grant_types_supported": []string{"authorization_code"},
			"response_types_supported": []string{"code"}, "scopes_supported": []string{"openid"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	}))
	defer second.Close()
	defer close(releaseSecond)

	settings := func() config.DiscoveryConfig {
		return config.DiscoveryConfig{
			Enabled: true, ProfileID: "test", AllowLocalHTTP: true,
			Providers: []config.DiscoveryProvider{{
				ID: "company", DisplayName: "Company", Kind: "oidc",
				Profiles: []config.DiscoveryClientProfile{{
					ID: "cli", ApplicationKind: "native", BootstrapMethod: "pre_registered", ClientID: "gitstore",
					Scopes: []string{"openid"}, TokenEndpointAuthMethod: "none", Flows: []string{"authorization_code_pkce"},
					Callbacks:      []config.DiscoveryCallbackConstraints{{Kind: "loopback", Host: "127.0.0.1", Path: "/callback", DynamicPort: true}},
					ResourceTarget: &config.DiscoveryResourceTarget{Parameter: "resource", Value: audience, Grants: []string{"authorization_code"}},
				}},
			}},
			Endpoints: []config.DiscoveryEndpoint{{
				ID: "admin", Role: "admin", Protocol: "graphql-over-http",
				Authentication: config.DiscoveryEndpointAuthentication{
					AnonymousAccess: "operation_dependent",
					Credentials: []config.DiscoveryCredential{{
						ProviderID: "company", Scheme: "bearer", Deliveries: []string{"authorization_header"},
						ClientProfileIDs: []string{"cli"}, AcceptedAudiences: []string{audience},
					}},
				},
			}},
		}
	}
	advertised := config.AdvertisedEndpoints{Admin: config.AdvertisedEndpoint{URI: "https://shop.example.test/admin/graphql", Disclose: true}}
	runtime, err := newDiscoveryRuntime(settings(), advertised, []string{"oidc", "anonymous"}, registeredDiscoveryCapabilities(), config.OIDCConfig{
		IssuerURI: first.URL, Audience: audience,
	})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runtime.Start(ctx)
	defer runtime.Close()

	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		runtime.ServeHTTP(w, httptest.NewRequest(http.MethodGet, discoveryPath, nil))
		return w
	}
	require.Eventually(t, func() bool {
		response := request()
		return response.Code == http.StatusOK && strings.Contains(response.Body.String(), "/old-authorize")
	}, 2*time.Second, 10*time.Millisecond, "initial metadata source did not publish")

	epoch := runtime.beginConfigReload()
	_, err = runtime.updateWithAuthChainIfCurrent(epoch, settings(), []string{"oidc", "anonymous"}, config.OIDCConfig{
		IssuerURI: second.URL, Audience: audience,
	})
	require.NoError(t, err)
	select {
	case <-secondStarted:
	case <-time.After(time.Second):
		t.Fatal("updated metadata source did not start fetching")
	}
	response := request()
	require.Equal(t, http.StatusOK, response.Code)
	require.NotContains(t, response.Body.String(), "/old-authorize")
	require.Contains(t, response.Body.String(), `"metadataState":"unavailable"`)
}
