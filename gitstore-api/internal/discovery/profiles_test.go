// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testOIDCProvider() Provider {
	audience := "https://api.example.test/gitstore"
	return Provider{
		ID: "company", Kind: "oidc", DisplayName: "Company",
		MetadataSource: &MetadataSource{
			ID: "company", DiscoveryURI: "https://idp.example.test/.well-known/openid-configuration",
			IssuerURI: "https://idp.example.test", ExpectedAudience: audience,
			ApprovedHosts: []string{"idp.example.test"},
		},
		Metadata: &OIDCMetadata{
			Issuer:                            "https://idp.example.test",
			AuthorizationEndpoint:             "https://idp.example.test/authorize",
			TokenEndpoint:                     "https://idp.example.test/token",
			DeviceAuthorizationEndpoint:       "https://idp.example.test/device",
			JWKSURI:                           "https://idp.example.test/keys",
			GrantTypesSupported:               []string{"authorization_code", "urn:ietf:params:oauth:grant-type:device_code"},
			ResponseTypesSupported:            []string{"code"},
			ScopesSupported:                   []string{"openid", "profile"},
			TokenEndpointAuthMethodsSupported: []string{"none"},
			CodeChallengeMethodsSupported:     []string{"S256"},
		},
		MetadataFreshUntil: time.Now().Add(time.Minute),
		ClientProfiles: []ClientProfile{{
			ID: "cli", ApplicationKind: "native",
			Bootstrap: ClientBootstrap{Method: "pre_registered", ClientID: "gitstore-cli"},
			Scopes:    []string{"openid", "profile"}, TokenEndpointAuthMethod: "none",
			Callbacks: []CallbackConstraints{
				{Kind: "loopback", Host: "127.0.0.1", Path: "/callback", DynamicPort: true},
				{Kind: "loopback", Host: "localhost", Path: "/callback", DynamicPort: true},
			},
			ResourceTarget:  &ResourceTarget{Parameter: "resource", Value: audience, Grants: []string{"authorization_code"}},
			ConfiguredFlows: []string{"authorization_code_pkce"},
		}},
	}
}

func testOIDCDiscoveryConfig() Config {
	provider := testOIDCProvider()
	return Config{
		Enabled: true, ProfileID: "production",
		Disclosure: Disclosure{Admin: "https://example.test/admin/graphql"},
		Endpoints: []Endpoint{{
			ID: "admin", Role: RoleAdmin, Protocol: "graphql-over-http",
			URI: "https://example.test/admin/graphql",
			Authentication: EndpointAuthentication{
				AnonymousAccess: "operation_dependent",
				Credentials: []Credential{{
					ProviderID: "company", Scheme: "bearer", Deliveries: []string{"authorization_header"},
					ClientProfileIDs: []string{"cli"}, AcceptedAudiences: []string{provider.MetadataSource.ExpectedAudience},
				}},
			},
		}},
		Providers: []Provider{provider},
	}
}

func TestOIDCClientFlowsAreRegistrationAndVerifierBound(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("discovery status %d: %s", response.Code, response.Body.String())
	}
	var document map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	providers := document["authentication"].(map[string]any)["providers"].([]any)
	oidc := providers[0].(map[string]any)
	if oidc["metadataState"] != "available" || oidc["discoveryUri"] != config.Providers[0].MetadataSource.DiscoveryURI {
		t.Fatalf("OIDC metadata descriptor missing: %#v", oidc)
	}
	profile := oidc["clientProfiles"].([]any)[0].(map[string]any)
	if callbacks := profile["callbacks"].([]any); len(callbacks) != 2 {
		t.Fatalf("expected both registered client callbacks, got %#v", callbacks)
	}
	flows := profile["flows"].([]any)
	if len(flows) != 1 || flows[0].(map[string]any)["name"] != "authorization_code_pkce" ||
		flows[0].(map[string]any)["availability"] != "available" {
		t.Fatalf("registration advertised provider-wide flows: %#v", flows)
	}
	credentials := document["endpoints"].([]any)[0].(map[string]any)["authentication"].(map[string]any)["credentials"].([]any)
	binding := credentials[0].(map[string]any)
	if binding["scheme"] != "bearer" || binding["acceptedAudiences"].([]any)[0] != config.Providers[0].MetadataSource.ExpectedAudience {
		t.Fatalf("credential binding did not expose the verified audience: %#v", binding)
	}
}

func TestOIDCFlowRequiresPublishedCompatibleEndpoint(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*Config)
		want   string
	}{
		{"bound", func(*Config) {}, "available"},
		{"no endpoint", func(c *Config) { c.Endpoints = nil }, "unavailable"},
		{"undisclosed endpoint", func(c *Config) { c.Disclosure.Admin = "" }, "unavailable"},
		{"no credential binding", func(c *Config) { c.Endpoints[0].Authentication.Credentials = nil }, "unavailable"},
		{"no audience evidence", func(c *Config) {
			c.Endpoints[0].Authentication.Credentials = nil
			c.Providers[0].ClientProfiles[0].ResourceTarget = nil
		}, "unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testOIDCDiscoveryConfig()
			test.change(&config)
			handler, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			var doc document
			response := request(handler, http.MethodGet, nil)
			if response.Code != http.StatusOK {
				t.Fatalf("status = %d: %s", response.Code, response.Body.String())
			}
			if err := json.Unmarshal(response.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			flow := doc.Authentication.Providers[0].ClientProfiles[0].Flows[0]
			if flow.Availability != test.want || (test.want == "unavailable" && flow.Reason != "endpoint_unavailable") {
				t.Fatalf("flow = %+v, want %s", flow, test.want)
			}
		})
	}
}

func TestOIDCEndpointWithdrawalInvalidatesCachedFlow(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	first := request(handler, http.MethodGet, nil)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"availability":"available"`) {
		t.Fatalf("initial flow unavailable: %d %s", first.Code, first.Body.String())
	}
	config.Endpoints = nil
	if err := handler.Update(config); err != nil {
		t.Fatal(err)
	}
	withdrawn := request(handler, http.MethodGet, map[string]string{"If-None-Match": first.Header().Get("ETag")})
	if withdrawn.Code != http.StatusOK || withdrawn.Header().Get("ETag") == first.Header().Get("ETag") ||
		!strings.Contains(withdrawn.Body.String(), `"reason":"endpoint_unavailable"`) {
		t.Fatalf("endpoint withdrawal left a stale flow: %d %s", withdrawn.Code, withdrawn.Body.String())
	}
}

func TestOIDCProfilesAndBindingsFailClosed(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*Config)
	}{
		{"wrong audience", func(c *Config) { c.Endpoints[0].Authentication.Credentials[0].AcceptedAudiences = []string{"other"} }},
		{"OIDC as Basic password", func(c *Config) { c.Endpoints[0].Authentication.Credentials[0].Scheme = "basic" }},
		{"unknown profile", func(c *Config) { c.Endpoints[0].Authentication.Credentials[0].ClientProfileIDs = []string{"other"} }},
		{"profile without audience evidence", func(c *Config) { c.Providers[0].ClientProfiles[0].ResourceTarget = nil }},
		{"another profile's audience evidence", func(c *Config) {
			unbound := c.Providers[0].ClientProfiles[0]
			unbound.ID = "unbound"
			unbound.ResourceTarget = nil
			c.Providers[0].ClientProfiles = append(c.Providers[0].ClientProfiles, unbound)
			c.Endpoints[0].Authentication.Credentials[0].ClientProfileIDs = []string{"unbound"}
		}},
		{"profile with an unbound grant", func(c *Config) {
			c.Providers[0].ClientProfiles[0].ConfiguredFlows = append(c.Providers[0].ClientProfiles[0].ConfiguredFlows, "device_authorization")
		}},
		{"confidential secret distribution", func(c *Config) { c.Providers[0].ClientProfiles[0].Bootstrap.Method = "dynamic_registration" }},
		{"client metadata bootstrap", func(c *Config) { c.Providers[0].ClientProfiles[0].Bootstrap.Method = "client_id_metadata_document" }},
		{"public client secret", func(c *Config) { c.Providers[0].ClientProfiles[0].TokenEndpointAuthMethod = "client_secret_basic" }},
		{"wrong resource indicator", func(c *Config) {
			c.Providers[0].ClientProfiles[0].ResourceTarget.Value = "https://other.example.test/resource"
		}},
		{"invalid callback", func(c *Config) { c.Providers[0].ClientProfiles[0].Callbacks[0].DynamicPort = false }},
		{"loopback callback with HTTPS URI", func(c *Config) {
			c.Providers[0].ClientProfiles[0].Callbacks[0].URI = "https://app.example.test/callback"
		}},
		{"duplicate callback", func(c *Config) {
			c.Providers[0].ClientProfiles[0].Callbacks = append(c.Providers[0].ClientProfiles[0].Callbacks, c.Providers[0].ClientProfiles[0].Callbacks[0])
		}},
		{"too many callbacks", func(c *Config) {
			c.Providers[0].ClientProfiles[0].Callbacks = append(c.Providers[0].ClientProfiles[0].Callbacks, make([]CallbackConstraints, 15)...)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testOIDCDiscoveryConfig()
			test.change(&config)
			if _, err := New(config); err == nil {
				t.Fatal("incompatible OIDC profile or binding accepted")
			}
		})
	}
}

func TestOIDCDeviceFlowRequiresRegistrationAndProviderSupport(t *testing.T) {
	for _, test := range []struct {
		name       string
		configured bool
		supported  bool
		want       string
	}{
		{"unregistered", false, true, ""},
		{"registered and supported", true, true, "available"},
		{"registered but unsupported", true, false, "unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := testOIDCDiscoveryConfig()
			provider := &config.Providers[0]
			if test.configured {
				provider.ClientProfiles[0].ConfiguredFlows = append(provider.ClientProfiles[0].ConfiguredFlows, "device_authorization")
				provider.ClientProfiles[0].ResourceTarget.Grants = append(provider.ClientProfiles[0].ResourceTarget.Grants, "urn:ietf:params:oauth:grant-type:device_code")
			}
			if !test.supported {
				provider.Metadata.DeviceAuthorizationEndpoint = ""
			}
			handler, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Authentication struct {
					Providers []Provider `json:"providers"`
				} `json:"authentication"`
			}
			if err := json.Unmarshal(request(handler, http.MethodGet, nil).Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, flow := range doc.Authentication.Providers[0].ClientProfiles[0].Flows {
				if flow.Name == "device_authorization" {
					got = flow.Availability
				}
			}
			if got != test.want {
				t.Fatalf("device flow = %q, want %q", got, test.want)
			}
		})
	}
}

func TestOIDCDiscoveryRequestsNeverFetchMetadata(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	config := testOIDCDiscoveryConfig()
	config.Providers[0].MetadataSource.DiscoveryURI = server.URL
	config.Providers[0].MetadataSource.AllowLocalHTTP = true
	config.Providers[0].MetadataSource.ApprovedHosts = append(config.Providers[0].MetadataSource.ApprovedHosts, "127.0.0.1")
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	first := request(handler, http.MethodGet, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("fresh discovery failed: %d", first.Code)
	}
	now := config.Providers[0].MetadataFreshUntil
	recorder := httptest.NewRecorder()
	handler.serveHTTP(recorder, httptest.NewRequest(http.MethodGet, "/", nil), func() time.Time { return now })
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"metadataState":"unavailable"`) {
		t.Fatalf("expiry not reflected: %d %s", recorder.Code, recorder.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("discovery performed %d request-time metadata fetches", hits.Load())
	}
}

func TestHTTPSCallbackRejectsLoopbackFields(t *testing.T) {
	browserProfile := func() Config {
		config := testOIDCDiscoveryConfig()
		profile := &config.Providers[0].ClientProfiles[0]
		profile.ApplicationKind = "browser"
		profile.ConfiguredFlows = []string{"authorization_code_pkce"}
		profile.Callbacks = []CallbackConstraints{{Kind: "https", URI: "https://app.example.test/callback"}}
		return config
	}

	t.Run("valid HTTPS callback", func(t *testing.T) {
		if _, err := New(browserProfile()); err != nil {
			t.Fatalf("valid browser callback profile rejected: %v", err)
		}
	})

	t.Run("reject loopback fields", func(t *testing.T) {
		config := browserProfile()
		config.Providers[0].ClientProfiles[0].Callbacks[0].Host = "127.0.0.1"
		config.Providers[0].ClientProfiles[0].Callbacks[0].Path = "/callback"
		config.Providers[0].ClientProfiles[0].Callbacks[0].DynamicPort = true
		if _, err := New(config); err == nil || !strings.Contains(err.Error(), `invalid OIDC client callback "https"`) {
			t.Fatalf("callback fields should be rejected specifically, got %v", err)
		}
	})
}

func TestConfidentialOIDCProfileSupportsServerSideAuthorizationCode(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	profile := &config.Providers[0].ClientProfiles[0]
	profile.ApplicationKind = "confidential"
	profile.TokenEndpointAuthMethod = "client_secret_basic"
	profile.Callbacks = []CallbackConstraints{{Kind: "https", URI: "https://service.example.test/oauth/callback"}, {Kind: "https", URI: "https://service.example.test/other"}}
	config.Providers[0].Metadata.TokenEndpointAuthMethodsSupported = []string{"client_secret_basic"}
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	response := request(handler, http.MethodGet, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("confidential client publication failed: %d %s", response.Code, response.Body.String())
	}
	var document struct {
		Authentication struct {
			Providers []Provider `json:"providers"`
		} `json:"authentication"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	published := document.Authentication.Providers[0].ClientProfiles[0]
	if published.ApplicationKind != "confidential" || len(published.Callbacks) != 2 ||
		published.Callbacks[0].URI != "https://service.example.test/oauth/callback" ||
		published.Callbacks[1].URI != "https://service.example.test/other" ||
		len(published.Flows) != 1 || published.Flows[0].Availability != "available" {
		t.Fatalf("confidential profile did not publish its validated registered callbacks: %#v", published)
	}

	config.Providers[0].ClientProfiles[0].ConfiguredFlows = []string{"device_authorization"}
	config.Providers[0].ClientProfiles[0].Callbacks = nil
	if _, err := New(config); err == nil {
		t.Fatal("confidential profile was allowed to use the public native device flow")
	}
}

func TestOIDCFlowRequiresProviderAdvertisedPKCE(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	config.Providers[0].Metadata.CodeChallengeMethodsSupported = nil
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	response := request(handler, http.MethodGet, nil)
	if !strings.Contains(response.Body.String(), `"availability":"unavailable"`) ||
		!strings.Contains(response.Body.String(), `"reason":"provider_support_unknown"`) {
		t.Fatalf("public profile implied PKCE without provider evidence: %s", response.Body.String())
	}
}

func TestOIDCMetadataAvailabilityExpiresWithoutARequestTimeFetch(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	config.MaxAge = 1
	config.Providers[0].MetadataFreshUntil = time.Now().Add(40 * time.Millisecond)
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	first := request(handler, http.MethodGet, nil)
	if !strings.Contains(first.Body.String(), `"availability":"available"`) || first.Header().Get("ETag") == "" {
		t.Fatalf("fresh metadata flow was not published: %s", first.Body.String())
	}
	time.Sleep(60 * time.Millisecond)
	second := request(handler, http.MethodGet, map[string]string{"If-None-Match": first.Header().Get("ETag")})
	if second.Code != http.StatusOK || second.Header().Get("ETag") == first.Header().Get("ETag") ||
		!strings.Contains(second.Body.String(), `"availability":"unavailable"`) ||
		!strings.Contains(second.Body.String(), `"metadataState":"unavailable"`) {
		t.Fatalf("expired OIDC flow remained enabled or returned stale 304: %d %s", second.Code, second.Body.String())
	}
}

func TestStaggeredOIDCMetadataExpiryInvalidatesConditionalRequests(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	now := time.Now()
	config.Providers[0].MetadataFreshUntil = now.Add(time.Minute)
	second := testOIDCProvider()
	second.ID = "other"
	second.MetadataSource.ID = second.ID
	second.MetadataFreshUntil = now.Add(2 * time.Minute)
	config.Providers = append(config.Providers, second)
	config.Endpoints[0].Authentication.Credentials = append(config.Endpoints[0].Authentication.Credentials, Credential{
		ProviderID: second.ID, Scheme: "bearer", Deliveries: []string{"authorization_header"},
		ClientProfileIDs: []string{"cli"}, AcceptedAudiences: []string{second.MetadataSource.ExpectedAudience},
	})
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	states := func(response *httptest.ResponseRecorder, first, second string) {
		t.Helper()
		var doc struct {
			Authentication struct {
				Providers []Provider `json:"providers"`
			} `json:"authentication"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, provider := range doc.Authentication.Providers {
			got[provider.ID] = provider.MetadataState
			if len(provider.ClientProfiles) != 1 || len(provider.ClientProfiles[0].Flows) != 1 ||
				provider.ClientProfiles[0].Flows[0].Availability != provider.MetadataState {
				t.Fatalf("provider flow disagrees with metadata state: %#v", provider)
			}
		}
		if got["company"] != first || got["other"] != second {
			t.Fatalf("unexpected provider states: %#v", got)
		}
	}
	serve := func(selectedAt time.Time, etag string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil)
		if etag != "" {
			request.Header.Set("If-None-Match", etag)
		}
		response := httptest.NewRecorder()
		handler.serveHTTP(response, request, func() time.Time { return selectedAt })
		return response
	}
	first := serve(now, "")
	states(first, "available", "available")
	middle := serve(config.Providers[0].MetadataFreshUntil, first.Header().Get("ETag"))
	if middle.Code != http.StatusOK || middle.Header().Get("ETag") == first.Header().Get("ETag") {
		t.Fatalf("first expiry returned stale representation: %d", middle.Code)
	}
	states(middle, "unavailable", "available")
	if unchanged := serve(config.Providers[0].MetadataFreshUntil, middle.Header().Get("ETag")); unchanged.Code != http.StatusNotModified {
		t.Fatalf("expected 304 before second expiry, got %d", unchanged.Code)
	}
	last := serve(second.MetadataFreshUntil, middle.Header().Get("ETag"))
	if last.Code != http.StatusOK || last.Header().Get("ETag") == middle.Header().Get("ETag") {
		t.Fatalf("second expiry returned stale representation: %d", last.Code)
	}
	states(last, "unavailable", "unavailable")
}

func TestOIDCMetadataDoesNotPublishUnverifiedOrExpiredFlows(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	config.Providers[0].MetadataFreshUntil = time.Now().Add(-time.Second)
	config.Providers[0].Metadata.GrantTypesSupported = []string{"authorization_code", "urn:ietf:params:oauth:grant-type:device_code"}
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	response := request(handler, http.MethodGet, nil)
	if !strings.Contains(response.Body.String(), `"availability":"unavailable"`) ||
		!strings.Contains(response.Body.String(), `"reason":"metadata_expired"`) {
		t.Fatalf("expired metadata still enables login: %s", response.Body.String())
	}
}
