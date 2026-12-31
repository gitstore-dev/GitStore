// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestDiscoveryTOMLPublication(t *testing.T) {
	const input = `
[api.discovery]
enabled = true
profile_id = "production"
required_features = ["discovery@1"]
allowed_origins = ["https://client.example"]
max_age = "30s"
rate_per_second = 20
burst = 40
max_concurrent = 8
`
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(input)))
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg))
	require.Equal(t, "production", cfg.Api.Discovery.ProfileID)
	require.Empty(t, cfg.Api.Discovery.Endpoints, "endpoint roles, protocols, and credentials are derived")
	require.Empty(t, cfg.Api.Discovery.Extensions, "extension selection is not operator configuration")
	require.Empty(t, cfg.Api.Discovery.Providers)
	policy := AdvertisedEndpoints{Admin: AdvertisedEndpoint{URI: "https://example.com/prefix/admin/graphql", Disclose: true}}
	publication, err := cfg.Api.Discovery.Publication(policy, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.NoError(t, err)
	require.Equal(t, 30, publication.MaxAge)
	require.Equal(t, "simple", publication.Providers[0].ID)
	require.Equal(t, &discovery.PasswordLogin{Method: "password", EndpointID: "admin", Operation: "login"}, publication.Providers[0].Login)
	require.Len(t, publication.Endpoints, 2)
	require.Equal(t, []discovery.Endpoint{
		{
			ID: "admin", Role: discovery.RoleAdmin, Protocol: "graphql-over-http", URI: policy.Admin.URI,
			Authentication: discovery.EndpointAuthentication{AnonymousAccess: "operation_dependent", Credentials: []discovery.Credential{
				{ProviderID: "simple", Scheme: "basic", Deliveries: []string{"authorization_header"}},
				{ProviderID: "simple", Scheme: "bearer", Deliveries: []string{"authorization_header"}},
			}},
		},
		{
			ID: "admin-ws", Role: discovery.RoleAdmin, Protocol: "graphql-transport-ws", URI: "wss://example.com/prefix/admin/graphql",
			Authentication: discovery.EndpointAuthentication{AnonymousAccess: "operation_dependent", Credentials: []discovery.Credential{
				{ProviderID: "simple", Scheme: "bearer", Deliveries: []string{"connection_init_authorization"}},
			}},
		},
	}, publication.Endpoints)

	publication, err = cfg.Api.Discovery.Publication(policy, nil, discovery.Registry{})
	require.NoError(t, err, "an empty configured chain uses the runtime default")
	_, err = discovery.New(publication)
	require.NoError(t, err)

	anonymousOnly, err := cfg.Api.Discovery.Publication(policy, []string{"anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	require.Empty(t, anonymousOnly.Providers, "authentication providers are derived from the selected chain")
	withoutAnonymous, err := cfg.Api.Discovery.Publication(policy, []string{"simple"}, discovery.Registry{})
	require.NoError(t, err)
	require.Nil(t, withoutAnonymous.Providers[0].Login, "the password login operation is derived only when anonymous access is enabled")
	policy.Admin.URI = "https://example.com/other/admin/graphql"
	publication, err = cfg.Api.Discovery.Publication(policy, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.NoError(t, err)
	require.Equal(t, policy.Admin.URI, publication.Endpoints[0].URI)
}

func TestDiscoveryDisclosedStorefrontPlaceholderIsNotPublished(t *testing.T) {
	cfg := DiscoveryConfig{Enabled: true, ProfileID: "production"}
	advertised := AdvertisedEndpoints{
		Storefront: AdvertisedEndpoint{URI: "https://example.com/storefront/graphql", Disclose: true},
	}
	publication, err := cfg.PublicationForRoles(advertised, []string{"anonymous"}, discovery.Registry{}, []string{RoleStorefront})
	require.NoError(t, err)
	require.Empty(t, publication.Endpoints)
	require.Empty(t, publication.Disclosure.Storefront)

	handler, err := discovery.New(publication)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil))
	require.Equal(t, http.StatusOK, response.Code)
	var body struct {
		Endpoints []discovery.Endpoint `json:"endpoints"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Empty(t, body.Endpoints)
}

func TestDiscoveryRejectsUnknownTOMLKeys(t *testing.T) {
	tests := []struct {
		name string
		toml string
		key  string
	}{
		{"unknown", "[api.discovery]\nunknown_option = true\n", "unknown_option"},
		{"extensions", "[[api.discovery.extensions]]\nid = 'example'\n", "extensions"},
		{"endpoints", "[[api.discovery.endpoints]]\nid = 'admin'\n", "endpoints"},
		{"login", "[[api.discovery.providers]]\n[api.discovery.providers.login]\nmethod = 'password'\n", "login"},
		{"profile", "[[api.discovery.providers]]\n[[api.discovery.providers.profiles]]\nunknown_option = true\n", "unknown_option"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(test.toml), 0600))
			for _, load := range []func() (*Config, error){
				func() (*Config, error) { return LoadFrom(path) },
				func() (*Config, error) { return LoadDiscoveryFromFiles([]string{path}) },
			} {
				_, err := load()
				require.ErrorContains(t, err, "api.discovery")
				require.ErrorContains(t, err, test.key)
			}
		})
	}
	t.Run("other configuration remains permissive", func(t *testing.T) {
		t.Setenv("GITSTORE_GRPC_AUTH__HMAC_SECRET", "test-discovery-scope-hmac")
		t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "anonymous")
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("[api.discovery]\nenabled = false\n[api.datastore]\nunknown_option = true\n"), 0600))
		for _, load := range []func() (*Config, error){
			func() (*Config, error) { return LoadFrom(path) },
			func() (*Config, error) { return LoadDiscoveryFromFiles([]string{path}) },
		} {
			_, err := load()
			require.NoError(t, err)
		}
	})
}

func TestDiscoveryTOMLPublicationValidation(t *testing.T) {
	const input = `
[api.discovery]
enabled = true
profile_id = "production"
required_features = ["discovery@1"]
allowed_origins = ["https://client.example"]
max_age = "30s"
rate_per_second = 20
burst = 40
max_concurrent = 8
`
	for _, test := range []struct {
		name   string
		change func(*DiscoveryConfig, *AdvertisedEndpoints)
	}{
		{name: "explicit encoded URLs and template"},
		{name: "invalid profile ID", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.ProfileID = "bad profile" }},
		{name: "unknown floor", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.RequiredFeatures = []string{"unknown@1"} }},
		{name: "duplicate floor", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) {
			c.RequiredFeatures = []string{"discovery@1", "discovery@1"}
		}},
		{name: "CORS path", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) {
			c.AllowedOrigins = []string{"https://client.example/path"}
		}},
		{name: "duplicate CORS origin", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) {
			c.AllowedOrigins = append(c.AllowedOrigins, c.AllowedOrigins[0])
		}},
		{name: "fractional TTL", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.MaxAge = 1500 * time.Millisecond }},
		{name: "excessive TTL", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.MaxAge = 61 * time.Second }},
		{name: "excessive rate", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.RatePerSecond = 100001 }},
		{name: "negative burst", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.Burst = -1 }},
		{name: "negative concurrency", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.MaxConcurrent = -1 }},
		{name: "disclose without URL", change: func(_ *DiscoveryConfig, a *AdvertisedEndpoints) { a.Admin.URI = "" }},
		{name: "URL credentials", change: func(_ *DiscoveryConfig, a *AdvertisedEndpoints) {
			a.Admin.URI = "https://user:password@shop.example/admin/graphql"
		}},
		{name: "conflicting disclosure alias", change: func(_ *DiscoveryConfig, a *AdvertisedEndpoints) {
			a.Admin.Disclose = false
			a.GitHTTP.URI = a.Admin.URI
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			v := viper.New()
			v.SetConfigType("toml")
			require.NoError(t, v.ReadConfig(strings.NewReader(input)))
			var cfg Config
			require.NoError(t, v.Unmarshal(&cfg))
			advertised := AdvertisedEndpoints{
				Admin:   AdvertisedEndpoint{URI: "https://shop.example/platform%20one/admin/graphql", Disclose: true},
				GitHTTP: AdvertisedEndpoint{URI: "https://shop.example/platform%20one/git/", Disclose: true},
			}
			if test.change != nil {
				test.change(&cfg.Api.Discovery, &advertised)
			}
			publication, err := cfg.Api.Discovery.Publication(advertised, []string{"simple", "anonymous"}, discovery.Registry{})
			if err == nil {
				_, err = discovery.New(publication)
			}
			if test.change != nil {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, publication.Endpoints, 3)
			require.Equal(t, advertised.Admin.URI, publication.Endpoints[0].URI)
			require.Equal(t, "wss://shop.example/platform%20one/admin/graphql", publication.Endpoints[1].URI)
			require.Equal(t, "https://shop.example/platform%20one/git/{namespace}/{repository}", publication.Endpoints[2].URITemplate)
			require.Equal(t, []string{"namespace", "repository"}, publication.Endpoints[2].Variables)
			require.Equal(t, 30, publication.MaxAge)
			require.Equal(t, float64(20), publication.RatePerSecond)
			require.Equal(t, 40, publication.Burst)
			require.Equal(t, 8, publication.MaxConcurrent)
		})
	}
}

func TestSimpleDiscoveryDocumentationTOMLIsValid(t *testing.T) {
	documentation, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "authentication-configuration.md"))
	require.NoError(t, err)
	content := string(documentation)
	exampleStart := strings.Index(content, "## Local development with the simple provider")
	require.NotEqual(t, -1, exampleStart)
	fenceStart := strings.Index(content[exampleStart:], "```toml\n")
	require.NotEqual(t, -1, fenceStart)
	exampleStart += fenceStart + len("```toml\n")
	fenceEnd := strings.Index(content[exampleStart:], "\n```")
	require.NotEqual(t, -1, fenceEnd)

	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(content[exampleStart:exampleStart+fenceEnd])))
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg))
	policy := AdvertisedEndpoints{Admin: AdvertisedEndpoint{URI: "http://localhost:4000/admin/graphql", Disclose: true}}
	publication, err := cfg.Api.Discovery.Publication(policy, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.NoError(t, err)
}

func TestOIDCDiscoveryTOMLProfilesBindToConfiguredVerifier(t *testing.T) {
	const input = `
[api.discovery]
enabled = true
profile_id = "production"
allow_local_http = true
[[api.discovery.providers]]
[[api.discovery.providers.profiles]]
id = "cli"
application_kind = "native"
bootstrap_method = "pre_registered"
client_id = "gitstore"
scopes = ["openid", "profile"]
token_endpoint_auth_method = "none"
flows = ["authorization_code_pkce", "device_authorization"]
[[api.discovery.providers.profiles.callbacks]]
kind = "loopback"
host = "127.0.0.1"
path = "/callback"
dynamic_port = true
[[api.discovery.providers.profiles.callbacks]]
kind = "loopback"
host = "localhost"
path = "/callback"
dynamic_port = true
[api.discovery.providers.profiles.resource_target]
parameter = "resource"
value = "https://api.example.test/gitstore"
grants = ["authorization_code", "urn:ietf:params:oauth:grant-type:device_code"]
`
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(input)))
	var cfg Config
	require.NoError(t, v.UnmarshalExact(&cfg))
	require.Equal(t, []string{"authorization_code_pkce", "device_authorization"}, cfg.Api.Discovery.Providers[0].Profiles[0].Flows)
	require.Equal(t, "gitstore", cfg.Api.Discovery.Providers[0].Profiles[0].ClientID)
	require.Len(t, cfg.Api.Discovery.Providers[0].Profiles[0].Callbacks, 2)
	policy := AdvertisedEndpoints{Admin: AdvertisedEndpoint{URI: "https://shop.example.test/platform/admin/graphql", Disclose: true}}
	publication, err := cfg.Api.Discovery.Publication(policy, []string{"oidc", "anonymous"}, discovery.Registry{}, OIDCConfig{
		IssuerURI: "http://127.0.0.1:4444", Audience: "https://api.example.test/gitstore",
	})
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:4444/.well-known/openid-configuration", publication.Providers[0].MetadataSource.DiscoveryURI)
	require.Equal(t, "https://id.example.test/tenant/.well-known/openid-configuration", oidcDiscoveryURI("https://id.example.test/tenant/"))
	require.Equal(t, "http://127.0.0.1:4444", publication.Providers[0].MetadataSource.IssuerURI)
	require.Len(t, publication.Providers[0].ClientProfiles[0].Callbacks, 2)
	_, err = discovery.New(publication)
	require.NoError(t, err)

	publication, err = cfg.Api.Discovery.Publication(policy, []string{"oidc", "anonymous"}, discovery.Registry{}, OIDCConfig{
		IssuerURI: "http://127.0.0.1:4444", Audience: "different-audience",
	})
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.ErrorContains(t, err, "OIDC resource target does not match the verifier audience")
}

func TestOIDCCapabilityMetadataDoesNotInferClientRegistration(t *testing.T) {
	const audience = "https://api.example.test/gitstore"
	cfg := DiscoveryConfig{
		Enabled:   true,
		ProfileID: "test",
		Providers: []DiscoveryProvider{{
			ID: "company", DisplayName: "Company", Kind: "oidc",
		}},
	}
	advertised := AdvertisedEndpoints{
		Admin:   AdvertisedEndpoint{URI: "https://shop.example.test/platform/admin/graphql", Disclose: true},
		GitHTTP: AdvertisedEndpoint{URI: "https://git.example.test/platform", Disclose: true},
	}
	verifier := OIDCConfig{IssuerURI: "https://id.example.test/tenant", Audience: audience}
	chain := []string{"oidc"}
	registered := discovery.Registry{}
	effective := cfg.Derived(advertised, chain, verifier)
	publication, err := effective.Publication(advertised, chain, registered, verifier)
	require.NoError(t, err)
	require.Len(t, publication.Providers, 1)
	provider := publication.Providers[0]
	require.NotNil(t, provider.MetadataSource)
	require.Equal(t, "https://id.example.test/tenant", provider.MetadataSource.IssuerURI)
	require.Equal(t, audience, provider.MetadataSource.ExpectedAudience)

	require.Empty(t, provider.ClientProfiles, "operator-configured client detail must not be inferred")
	require.Len(t, publication.Endpoints, 3)
	for _, endpoint := range publication.Endpoints {
		require.Empty(t, endpoint.Authentication.Credentials,
			"verifier metadata alone does not establish an OIDC client, grant, or accepted audience")
	}
}

func TestInferredOIDCBindingsSurviveMetadataExpiry(t *testing.T) {
	const audience = "https://api.example.test/gitstore"
	cfg := DiscoveryConfig{
		Enabled: true, ProfileID: "test",
		Providers: []DiscoveryProvider{{Profiles: []DiscoveryClientProfile{{
			ID: "cli", ApplicationKind: "native", BootstrapMethod: "pre_registered", ClientID: "gitstore",
			Scopes: []string{"openid"}, TokenEndpointAuthMethod: "none",
			Flows:     []string{"authorization_code_pkce"},
			Callbacks: []DiscoveryCallbackConstraints{{Kind: "loopback", Host: "127.0.0.1", Path: "/callback", DynamicPort: true}},
			ResourceTarget: &DiscoveryResourceTarget{
				Parameter: "resource", Value: audience, Grants: []string{"authorization_code"},
			},
		}}}},
	}
	advertised := AdvertisedEndpoints{
		Admin:   AdvertisedEndpoint{URI: "https://shop.example.test/admin/graphql", Disclose: true},
		GitHTTP: AdvertisedEndpoint{URI: "https://git.example.test", Disclose: true},
	}
	verifier := OIDCConfig{IssuerURI: "https://id.example.test", Audience: audience}
	publication, err := cfg.Publication(advertised, []string{"oidc"}, discovery.Registry{}, verifier)
	require.NoError(t, err)
	require.Len(t, publication.Providers, 1)
	publication.Providers[0].Metadata = &discovery.OIDCMetadata{
		Issuer: "https://id.example.test", AuthorizationEndpoint: "https://id.example.test/authorize",
		TokenEndpoint: "https://id.example.test/token", DeviceAuthorizationEndpoint: "https://id.example.test/device",
		JWKSURI: "https://id.example.test/keys", GrantTypesSupported: []string{"authorization_code", "urn:ietf:params:oauth:grant-type:device_code"},
		ResponseTypesSupported: []string{"code"}, ScopesSupported: []string{"openid"},
		TokenEndpointAuthMethodsSupported: []string{"none"}, CodeChallengeMethodsSupported: []string{"S256"},
	}
	publication.Providers[0].MetadataFreshUntil = time.Now().Add(time.Minute)
	handler, err := discovery.New(publication)
	require.NoError(t, err)

	type document struct {
		Authentication struct {
			Providers []discovery.Provider `json:"providers"`
		} `json:"authentication"`
		Endpoints []discovery.Endpoint `json:"endpoints"`
	}
	get := func(etag string) (*httptest.ResponseRecorder, document) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil)
		if etag != "" {
			req.Header.Set("If-None-Match", etag)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		var result document
		if response.Code == http.StatusOK {
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
		}
		return response, result
	}
	fresh, before := get("")
	require.Equal(t, http.StatusOK, fresh.Code)
	require.Len(t, before.Authentication.Providers, 1)
	require.Len(t, before.Authentication.Providers[0].ClientProfiles, 1)
	require.Equal(t, []discovery.FlowDescriptor{{Name: "authorization_code_pkce", Availability: "available"}},
		before.Authentication.Providers[0].ClientProfiles[0].Flows)
	require.Len(t, before.Endpoints, 3)
	for _, endpoint := range before.Endpoints {
		require.Len(t, endpoint.Authentication.Credentials, 1)
		credential := endpoint.Authentication.Credentials[0]
		require.Equal(t, "bearer", credential.Scheme)
		require.Equal(t, []string{"cli"}, credential.ClientProfileIDs)
		require.Equal(t, []string{audience}, credential.AcceptedAudiences)
		delivery := "authorization_header"
		if endpoint.Protocol == "graphql-transport-ws" {
			delivery = "connection_init_authorization"
		}
		require.Equal(t, []string{delivery}, credential.Deliveries)
	}
	unchanged, _ := get(fresh.Header().Get("ETag"))
	require.Equal(t, http.StatusNotModified, unchanged.Code)

	publication.Providers[0].MetadataFreshUntil = time.Now().Add(-time.Second)
	require.NoError(t, handler.Update(publication))
	expired, after := get(fresh.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, expired.Code)
	require.NotEqual(t, fresh.Header().Get("ETag"), expired.Header().Get("ETag"))
	require.Equal(t, before.Endpoints, after.Endpoints)
	require.Len(t, after.Authentication.Providers, 1)
	require.Len(t, after.Authentication.Providers[0].ClientProfiles, 1)
	require.Equal(t, []discovery.FlowDescriptor{{Name: "authorization_code_pkce", Availability: "unavailable", Reason: "metadata_expired"}},
		after.Authentication.Providers[0].ClientProfiles[0].Flows)
}

func TestDiscoveryRejectsLegacySingularCallbackKey(t *testing.T) {
	const input = `
[api.discovery]
enabled = false
[[api.discovery.providers]]
id = "company"
kind = "oidc"
[[api.discovery.providers.profiles]]
id = "server"
application_kind = "confidential"
bootstrap_method = "pre_registered"
client_id = "gitstore-server"
scopes = ["openid"]
token_endpoint_auth_method = "client_secret_basic"
flows = ["authorization_code_pkce"]
[api.discovery.providers.profiles.callback]
kind = "https"
uri = "https://service.example.test/oauth/callback"
`
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(input)))
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg))

	_, err := cfg.Api.Discovery.Publication(AdvertisedEndpoints{}, nil, discovery.Registry{})
	require.ErrorContains(t, err, "profiles[].callback is unsupported; configure callbacks[]")
}

func TestDiscoveryMixedCaseEnumsExplainAllowedValues(t *testing.T) {
	cfg := DiscoveryConfig{
		Enabled: true,
		Providers: []DiscoveryProvider{{
			ID: "company", Kind: "oidc",
			Profiles: []DiscoveryClientProfile{{ApplicationKind: "Confidential"}},
		}},
	}
	_, err := cfg.Publication(AdvertisedEndpoints{}, []string{"oidc"}, discovery.Registry{}, OIDCConfig{
		IssuerURI: "https://id.example.test/", Audience: "https://api.example.test/gitstore",
	})
	require.ErrorContains(t, err, `api.discovery.providers[0].profiles[0].application_kind must be one of [native, browser, confidential] in lowercase (got "Confidential")`)
}

func TestOIDCDiscoveryPreRegisteredExampleTOMLIsValidWithoutInferringFlows(t *testing.T) {
	const input = `
[api.authentication.provider]
chain = ["oidc", "anonymous"]
[api.authentication.oidc]
issuer_uri = "https://id.example.net/tenant/"
audience = "https://api.example.net/gitstore"
[api.discovery]
enabled = true
profile_id = "production"
allowed_origins = ["https://app.example.net"]
[[api.discovery.providers]]
id = "workforce"
kind = "oidc"
[[api.discovery.providers.profiles]]
id = "gitstore-cli"
application_kind = "native"
bootstrap_method = "pre_registered"
client_id = "gitstore"
`
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(input)))
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg))
	policy := AdvertisedEndpoints{Admin: AdvertisedEndpoint{URI: "https://shop.example.com/platform/admin/graphql", Disclose: true}}
	verifier := cfg.Api.Authentication.OIDC
	require.Equal(t, "https://id.example.net/tenant/", verifier.IssuerURI)
	require.Equal(t, "https://api.example.net/gitstore", verifier.Audience)
	publication, err := cfg.Api.Discovery.Publication(
		policy, []string{"oidc", "anonymous"}, discovery.Registry{}, verifier,
	)
	require.NoError(t, err)
	require.Len(t, publication.Providers, 1)
	require.NotNil(t, publication.Providers[0].MetadataSource)
	require.Equal(t, "https://id.example.net/tenant/", publication.Providers[0].MetadataSource.IssuerURI)
	require.Equal(t, "https://id.example.net/tenant/.well-known/openid-configuration",
		publication.Providers[0].MetadataSource.DiscoveryURI)
	require.Equal(t, "https://api.example.net/gitstore", publication.Providers[0].MetadataSource.ExpectedAudience)
	require.Equal(t, []string{"id.example.net"}, publication.Providers[0].MetadataSource.ApprovedHosts,
		"metadata and JWKS hosts are pinned to the verifier issuer host")
	require.Len(t, publication.Providers[0].ClientProfiles, 1)
	require.Empty(t, publication.Providers[0].ClientProfiles[0].Flows)
	require.Empty(t, publication.Providers[0].ClientProfiles[0].Scopes)
	require.Empty(t, publication.Providers[0].ClientProfiles[0].TokenEndpointAuthMethod)
	require.Nil(t, publication.Providers[0].ClientProfiles[0].ResourceTarget)
	for _, endpoint := range publication.Endpoints {
		require.Empty(t, endpoint.Authentication.Credentials,
			"a pre-registered client without configured flows or a resource target proves no endpoint audience")
	}
	_, err = discovery.New(publication)
	require.NoError(t, err)

}

func TestDiscoveryOmitsLoginWithoutAdvertisedAdminURI(t *testing.T) {
	cfg := DiscoveryConfig{
		Enabled: true, ProfileID: "test",
	}
	publication, err := cfg.Publication(AdvertisedEndpoints{}, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	handler, err := discovery.New(publication)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"kind":"simple"`)
	require.NotContains(t, response.Body.String(), `"login"`)
	_, err = cfg.Publication(AdvertisedEndpoints{Admin: AdvertisedEndpoint{
		URI: "https://example.test/admin/graphql", Disclose: true,
	}}, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err, "login metadata is derived from the active provider chain")
}

func TestDiscoveryPublicationUsesImplementationOwnedInventories(t *testing.T) {
	cfg := DiscoveryConfig{
		Enabled: true, ProfileID: "test",
		Extensions: []DiscoveryExtension{{ID: "catalog-ui", Version: "1.0.0", Enabled: true}},
	}
	policy := AdvertisedEndpoints{}
	publication, err := cfg.Publication(policy, nil, discovery.Registry{})
	require.NoError(t, err)
	require.Empty(t, publication.Extensions)

	registered := discovery.Registry{
		Extensions: []discovery.Extension{{ID: "catalog-ui", Version: "1.0.0", Enabled: true}},
	}
	publication, err = cfg.Publication(policy, nil, registered)
	require.NoError(t, err)
	require.Empty(t, publication.Extensions)
	_, err = discovery.New(publication)
	require.ErrorContains(t, err, "generic extension publication is unsupported")
}

func TestDiscoveryUnknownFeatureFloorRejected(t *testing.T) {
	c := DiscoveryConfig{Enabled: true, ProfileID: "test", RequiredFeatures: []string{"admin.self-access-review@1"}}
	publication, err := c.Publication(AdvertisedEndpoints{}, nil, discovery.Registry{})
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.Error(t, err)
}

func TestDisabledDiscoveryCanWithdrawInvalidAdvertisement(t *testing.T) {
	_, err := (DiscoveryConfig{}).Publication(
		AdvertisedEndpoints{Admin: AdvertisedEndpoint{URI: "not-a-public-url", Disclose: true}},
		nil, discovery.Registry{},
	)
	require.NoError(t, err)
}

func TestDiscoveryRejectsAliasesOfConfiguredPrivateAdvertisements(t *testing.T) {
	tests := []struct {
		name        string
		privateRole string
		privateURI  string
		publicRole  string
		publicURI   string
		protocol    string
	}{
		{"private admin via git", "admin", "https://example.test/admin/graphql", "git", "https://example.test/admin/graphql", "git-smart-http"},
		{"private storefront via git", "storefront", "https://example.test/storefront/graphql", "git", "https://example.test/storefront/graphql", "git-smart-http"},
		{"private git via admin", "git", "https://example.test/admin/graphql", "admin", "https://example.test/admin/graphql", "graphql-over-http"},
		{"private git via admin websocket", "git", "https://example.test/admin/graphql", "admin", "https://example.test/admin/graphql", "graphql-transport-ws"},
		{"normalized admin alias", "admin", "https://EXAMPLE.test:443/admin/graphql", "git", "https://example.test/admin/%67raphql", "git-smart-http"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := AdvertisedEndpoints{}
			set := func(role, uri string, disclose bool) {
				e := AdvertisedEndpoint{URI: uri, Disclose: disclose}
				switch role {
				case "admin":
					policy.Admin = e
				case "git":
					policy.GitHTTP = e
				case "storefront":
					policy.Storefront = e
				}
			}
			set(tt.privateRole, tt.privateURI, false)
			set(tt.publicRole, tt.publicURI, true)
			endpoint := DiscoveryEndpoint{ID: "public", Role: tt.publicRole, Protocol: tt.protocol,
				Authentication: DiscoveryEndpointAuthentication{AnonymousAccess: "operation_dependent"}}
			cfg := DiscoveryConfig{Enabled: true, ProfileID: "test", Endpoints: []DiscoveryEndpoint{endpoint}}
			publication, err := cfg.Publication(policy, nil, discovery.Registry{})
			require.NoError(t, err)
			_, err = discovery.New(publication)
			require.ErrorContains(t, err, "aliases an undisclosed endpoint")
			require.NotContains(t, err.Error(), tt.privateURI)

			// A rejected reload must not serve either stale or private bytes.
			handler, err := discovery.New(discovery.Config{Enabled: true, ProfileID: "safe"})
			require.NoError(t, err)
			require.Error(t, handler.Update(publication))
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil))
			require.Equal(t, http.StatusServiceUnavailable, response.Code)
			require.NotContains(t, response.Body.String(), "example.test")
		})
	}
}

func TestDiscoveryAllowsDistinctPrivateAdvertisements(t *testing.T) {
	policy := AdvertisedEndpoints{
		Admin:   AdvertisedEndpoint{URI: "https://private.test/admin/graphql"},
		GitHTTP: AdvertisedEndpoint{URI: "https://public.test/git", Disclose: true},
	}
	cfg := DiscoveryConfig{Enabled: true, ProfileID: "test", Endpoints: []DiscoveryEndpoint{{
		ID: "git", Role: "git", Protocol: "git-smart-http",
		Authentication: DiscoveryEndpointAuthentication{AnonymousAccess: "operation_dependent"},
	}}}
	publication, err := cfg.Publication(policy, nil, discovery.Registry{})
	require.NoError(t, err)
	handler, err := discovery.New(publication)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil))
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), "public.test/git")
	require.NotContains(t, response.Body.String(), "private.test")
}

func TestDiscoveryMaxAgeRequiresWholeSecondDuration(t *testing.T) {
	for _, maxAge := range []time.Duration{-time.Second, 500 * time.Millisecond, 61 * time.Second} {
		cfg := DiscoveryConfig{Enabled: true, ProfileID: "test", MaxAge: maxAge}
		_, err := cfg.Publication(AdvertisedEndpoints{}, nil, discovery.Registry{})
		require.ErrorContains(t, err, "api.discovery.max_age")
	}
}

func TestDiscoveryEnvironmentUsesNormalMapping(t *testing.T) {
	t.Setenv("GITSTORE_GRPC_AUTH__HMAC_SECRET", "test-runtime-role-signing-secret")
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "anonymous")
	t.Setenv("GITSTORE_API__DISCOVERY__ENABLED", "true")
	t.Setenv("GITSTORE_API__DISCOVERY__PROFILE_ID", "environment-profile")
	t.Setenv("GITSTORE_API__DISCOVERY__REQUIRED_FEATURES", "discovery@1")
	cfg, err := Load()
	require.NoError(t, err)
	require.True(t, cfg.Api.Discovery.Enabled)
	require.Equal(t, "environment-profile", cfg.Api.Discovery.ProfileID)
	require.Equal(t, []string{"discovery@1"}, cfg.Api.Discovery.RequiredFeatures)
}
