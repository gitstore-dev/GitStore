// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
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
[[api.discovery.providers]]
id = "users"
display_name = "Users"
kind = "simple"
[api.discovery.providers.login]
method = "password"
endpoint_id = "admin"
operation = "login"
[[api.discovery.endpoints]]
id = "admin"
role = "admin"
protocol = "graphql-over-http"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
[[api.discovery.endpoints.authentication.credentials]]
provider_id = "users"
scheme = "basic"
deliveries = ["authorization_header"]
`
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(input)))
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg))
	require.Equal(t, "production", cfg.Api.Discovery.ProfileID)
	require.Equal(t, "users", cfg.Api.Discovery.Endpoints[0].Authentication.Credentials[0].ProviderID)
	policy := AdvertisedEndpoints{Admin: AdvertisedEndpoint{URI: "https://example.com/prefix/admin/graphql", Disclose: true}}
	publication, err := cfg.Api.Discovery.Publication(policy, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.NoError(t, err)
	require.Equal(t, 30, publication.MaxAge)

	publication, err = cfg.Api.Discovery.Publication(policy, nil, discovery.Registry{})
	require.NoError(t, err, "an empty configured chain uses the runtime default")
	_, err = discovery.New(publication)
	require.NoError(t, err)

	_, err = cfg.Api.Discovery.Publication(policy, []string{"anonymous"}, discovery.Registry{})
	require.Error(t, err)
	_, err = cfg.Api.Discovery.Publication(policy, []string{"simple"}, discovery.Registry{})
	require.ErrorContains(t, err, "anonymous GraphQL access")
	policy.Admin.URI = "https://example.com/other/admin/graphql"
	publication, err = cfg.Api.Discovery.Publication(policy, []string{"simple", "anonymous"}, discovery.Registry{})
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.NoError(t, err)
	require.Equal(t, policy.Admin.URI, publication.Endpoints[0].URI)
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
[[api.discovery.providers]]
id = "users"
display_name = "Users"
kind = "simple"
[[api.discovery.endpoints]]
id = "admin"
role = "admin"
protocol = "graphql-over-http"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
[[api.discovery.endpoints.authentication.credentials]]
provider_id = "users"
scheme = "basic"
deliveries = ["authorization_header"]
[[api.discovery.endpoints]]
id = "socket"
role = "admin"
protocol = "graphql-transport-ws"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
[[api.discovery.endpoints]]
id = "git"
role = "git"
protocol = "git-smart-http"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
`
	for _, test := range []struct {
		name   string
		change func(*DiscoveryConfig, *AdvertisedEndpoints)
	}{
		{name: "explicit encoded URLs and template"},
		{name: "invalid profile ID", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.ProfileID = "bad profile" }},
		{name: "invalid endpoint ID", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.Endpoints[0].ID = "bad endpoint" }},
		{name: "duplicate endpoint ID", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) { c.Endpoints[1].ID = c.Endpoints[0].ID }},
		{name: "unknown credential provider", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) {
			c.Endpoints[0].Authentication.Credentials[0].ProviderID = "unknown"
		}},
		{name: "unsupported delivery", change: func(c *DiscoveryConfig, _ *AdvertisedEndpoints) {
			c.Endpoints[0].Authentication.Credentials[0].Deliveries = []string{"cookie"}
		}},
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
id = "company"
display_name = "Company"
kind = "oidc"
approved_hosts = ["127.0.0.1"]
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
[[api.discovery.endpoints]]
id = "admin"
role = "admin"
protocol = "graphql-over-http"
[api.discovery.endpoints.authentication]
anonymous_access = "operation_dependent"
[[api.discovery.endpoints.authentication.credentials]]
provider_id = "company"
scheme = "bearer"
deliveries = ["authorization_header"]
client_profile_ids = ["cli"]
accepted_audiences = ["https://api.example.test/gitstore"]
`
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(input)))
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg))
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
			ID: "company", Kind: "oidc", ApprovedHosts: []string{"id.example.test"},
			Profiles: []DiscoveryClientProfile{{ApplicationKind: "Confidential"}},
		}},
	}
	_, err := cfg.Publication(AdvertisedEndpoints{}, []string{"oidc"}, discovery.Registry{}, OIDCConfig{
		IssuerURI: "https://id.example.test/", Audience: "https://api.example.test/gitstore",
	})
	require.ErrorContains(t, err, `api.discovery.providers[0].profiles[0].application_kind must be one of [native, browser, confidential] in lowercase (got "Confidential")`)
}

func firstTOMLExampleAfter(t *testing.T, content, marker string) string {
	t.Helper()
	exampleStart := strings.Index(content, marker)
	require.NotEqual(t, -1, exampleStart)
	fenceStart := strings.Index(content[exampleStart:], "```toml\n")
	require.NotEqual(t, -1, fenceStart)
	exampleStart += fenceStart + len("```toml\n")
	fenceEnd := strings.Index(content[exampleStart:], "\n```")
	require.NotEqual(t, -1, fenceEnd)
	return content[exampleStart : exampleStart+fenceEnd]
}

func TestOIDCDiscoveryDocumentationTOMLIsValid(t *testing.T) {
	documentation, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "authentication-configuration.md"))
	require.NoError(t, err)
	content := string(documentation)

	profileV := viper.New()
	profileV.SetConfigType("toml")
	require.NoError(t, profileV.ReadConfig(strings.NewReader(firstTOMLExampleAfter(t, content,
		"This TOML profile overlays an already provisioned"))))
	var profileConfig Config
	require.NoError(t, profileV.Unmarshal(&profileConfig))
	verifier := profileConfig.Api.Authentication.OIDC
	require.Equal(t, "https://id.example.net/tenant/", verifier.IssuerURI)
	require.Equal(t, "https://api.example.net/gitstore", verifier.Audience)

	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(strings.NewReader(firstTOMLExampleAfter(t, content,
		"An OIDC discovery provider is published"))))
	var cfg Config
	require.NoError(t, v.Unmarshal(&cfg))
	policy := AdvertisedEndpoints{Admin: AdvertisedEndpoint{URI: "https://shop.example.com/platform/admin/graphql", Disclose: true}}
	publication, err := cfg.Api.Discovery.Publication(policy, []string{"oidc", "anonymous"}, discovery.Registry{}, verifier)
	require.NoError(t, err)
	require.Len(t, publication.Providers, 1)
	require.NotNil(t, publication.Providers[0].MetadataSource)
	require.Equal(t, verifier.IssuerURI, publication.Providers[0].MetadataSource.IssuerURI)
	require.Equal(t, "https://id.example.net/tenant/.well-known/openid-configuration",
		publication.Providers[0].MetadataSource.DiscoveryURI)
	require.Equal(t, verifier.Audience, publication.Providers[0].MetadataSource.ExpectedAudience)
	_, err = discovery.New(publication)
	require.NoError(t, err)
}

func TestDiscoveryOmitsLoginWithoutAdvertisedAdminURI(t *testing.T) {
	cfg := DiscoveryConfig{
		Enabled: true, ProfileID: "test",
		Providers: []DiscoveryProvider{{
			ID: "users", DisplayName: "Users", Kind: "simple",
			Login: &DiscoveryPasswordLogin{Method: "password", EndpointID: "admin", Operation: "login"},
		}},
		Endpoints: []DiscoveryEndpoint{{
			ID: "admin", Role: "admin", Protocol: "graphql-over-http",
			Authentication: DiscoveryEndpointAuthentication{AnonymousAccess: "operation_dependent"},
		}},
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
	cfg.Providers[0].Login.Method = "OTHER"
	_, err = cfg.Publication(AdvertisedEndpoints{}, []string{"simple", "anonymous"}, discovery.Registry{})
	require.ErrorContains(t, err, "password and login")
}

func TestDiscoveryPublicationUsesImplementationOwnedInventories(t *testing.T) {
	cfg := DiscoveryConfig{
		Enabled: true, ProfileID: "test",
		Extensions: []DiscoveryExtension{{ID: "catalog-ui", Version: "1.0.0", Enabled: true}},
		Search:     []DiscoverySearch{{Kind: "Product", SupportedTerms: []string{"name"}}},
	}
	policy := AdvertisedEndpoints{}
	publication, err := cfg.Publication(policy, nil, discovery.Registry{})
	require.NoError(t, err, "operator selections are converted without asserting implementation support")
	_, err = discovery.New(publication)
	require.Error(t, err, "unregistered operator selections must not be published")

	registered := discovery.Registry{
		Extensions: []discovery.Extension{{ID: "catalog-ui", Version: "1.0.0", Enabled: true}},
		Search:     []discovery.Search{{Kind: "Product", SupportedTerms: []string{"name"}}},
	}
	publication, err = cfg.Publication(policy, nil, registered)
	require.NoError(t, err)
	_, err = discovery.New(publication)
	require.NoError(t, err)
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
