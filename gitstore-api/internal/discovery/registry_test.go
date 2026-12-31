// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestExtensionPublicationIsUnsupported(t *testing.T) {
	registration := Extension{ID: "example", Version: "1.0.0", Enabled: true}
	for _, test := range []struct {
		name       string
		registered bool
		selected   bool
	}{
		{"registered", true, false},
		{"selected", false, true},
		{"registered and selected", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testConfig()
			h, err := New(c)
			if err != nil {
				t.Fatal(err)
			}
			if test.registered {
				c.Registered.Extensions = []Extension{registration}
			}
			if test.selected {
				c.Extensions = []Extension{registration}
			}
			if err := h.Update(c); err == nil {
				t.Fatal("unsupported generic extension publication accepted")
			}
			response := request(h, http.MethodGet, nil)
			if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), `"example"`) {
				t.Fatalf("unsupported publication retained a public snapshot: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestSearchPublicationIsUnsupported(t *testing.T) {
	registration := Search{Kind: "Product", SupportedTerms: []string{"sku"}}
	for _, test := range []struct {
		name       string
		registered bool
		selected   bool
	}{
		{"registered", true, false},
		{"selected", false, true},
		{"registered and selected", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testConfig()
			h, err := New(c)
			if err != nil {
				t.Fatal(err)
			}
			if test.registered {
				c.Registered.Search = []Search{registration}
			}
			if test.selected {
				c.Search = []Search{registration}
			}
			if err := h.Update(c); err == nil {
				t.Fatal("unsupported search publication accepted")
			}
			response := request(h, http.MethodGet, nil)
			if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), `"sku"`) {
				t.Fatalf("unsupported publication retained a public snapshot: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestDuplicateOIDCCredentialProfileReferenceIsRejected(t *testing.T) {
	c := testOIDCDiscoveryConfig()
	c.Endpoints[0].Authentication.Credentials[0].ClientProfileIDs = []string{"cli", "cli"}
	if _, err := New(c); err == nil {
		t.Fatal("duplicate OIDC client profile reference accepted")
	}
}

func TestEmptySearchRegistrationIsRejected(t *testing.T) {
	c := testConfig()
	c.Registered.Search = []Search{{Kind: "AdmissionReport"}}
	if _, err := New(c); err == nil {
		t.Fatal("empty owner registration accepted")
	}
}

func TestUndisclosedDiscoveryEntryCannotAliasPublishedRole(t *testing.T) {
	c := testConfig()
	c.Disclosure.Git = ""
	c.Endpoints = append(c.Endpoints, Endpoint{
		ID: "hidden-git", Role: RoleGit, Protocol: "git-smart-http",
		URITemplate:    "https://EXAMPLE.test:443/admin/%67raphql/{namespace}/{repository}",
		Variables:      []string{"namespace", "repository"},
		Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent"},
	})
	if _, err := New(c); err == nil {
		t.Fatal("published admin aliases an undisclosed git entry")
	}
}

func TestUndisclosedAdminAliasesAndLoginAreSuppressed(t *testing.T) {
	c := testConfig()
	c.Disclosure.Admin = ""
	c.Disclosure.Git = "https://example.test/platform/git"
	c.Endpoints = append(c.Endpoints,
		Endpoint{
			ID: "admin-http-alias", Role: RoleAdmin, Protocol: "graphql-over-http",
			URI:            "https://example.test/admin/graphql",
			Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent"},
		},
		Endpoint{
			ID: "admin-ws", Role: RoleAdmin, Protocol: "graphql-transport-ws",
			URI:            "wss://example.test/admin/graphql",
			Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent"},
		},
		Endpoint{
			ID: "admin-ws-alias", Role: RoleAdmin, Protocol: "graphql-transport-ws",
			URI:            "wss://example.test/admin/graphql",
			Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent"},
		},
		Endpoint{
			ID: "git", Role: RoleGit, Protocol: "git-smart-http",
			URITemplate:    c.Disclosure.Git + "/{namespace}/{repository}",
			Variables:      []string{"namespace", "repository"},
			Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent"},
		},
	)
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	response := request(h, http.MethodGet, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("discovery status = %d, body: %s", response.Code, response.Body.String())
	}
	var document struct {
		Endpoints      []Endpoint `json:"endpoints"`
		Authentication struct {
			Providers []struct {
				ID    string          `json:"id"`
				Login json.RawMessage `json:"login"`
			} `json:"providers"`
		} `json:"authentication"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	if len(document.Endpoints) != 1 || document.Endpoints[0].ID != "git" || document.Endpoints[0].Protocol != "git-smart-http" {
		t.Fatalf("expected only the disclosed Git endpoint, got %+v", document.Endpoints)
	}
	if len(document.Authentication.Providers) != 1 || document.Authentication.Providers[0].ID != "users" || document.Authentication.Providers[0].Login != nil {
		t.Fatalf("expected the simple provider without login, got %+v", document.Authentication.Providers)
	}
}

func TestDefaultSnapshotOmitsUnimplementedCapabilities(t *testing.T) {
	h, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	response := request(h, http.MethodGet, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("discovery status = %d", response.Code)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body["selfAccessReview"]; ok {
		t.Fatal("default snapshot exposes self-access review")
	}
	for _, key := range []string{"search", "recommendations"} {
		if raw, ok := body[key]; ok {
			var entries []json.RawMessage
			if err := json.Unmarshal(raw, &entries); err != nil || len(entries) != 0 {
				t.Fatalf("default snapshot exposes %s entries: %s", key, raw)
			}
		}
	}
}

func TestDisclosureURLIdentityAliases(t *testing.T) {
	for _, alias := range []string{
		"wss://EXAMPLE.test:443/admin/graphql",
		"https://example.test.:0443/admin/%67raphql",
		"https://example.test/admin/other/../graphql/",
		"https://bücher.example/admin/graphql",
	} {
		wantURL := "https://example.test/admin/graphql"
		if strings.Contains(alias, "bücher") {
			wantURL = "https://xn--bcher-kva.example/admin/graphql"
		}
		if got, want := disclosureURIIdentity(alias), disclosureURIIdentity(wantURL); got != want {
			t.Errorf("%q identity = %q, want %q", alias, got, want)
		}
	}
}

func TestPublishedIDNAHostnameCannotAliasUndisclosedEndpoint(t *testing.T) {
	c := testConfig()
	c.Disclosure.Admin = "https://xn--bcher-kva.example/admin/graphql"
	c.Endpoints[0].URI = c.Disclosure.Admin
	c.Disclosure.Undisclosed = []string{"https://bücher.example/admin/graphql"}
	if _, err := New(c); err == nil {
		t.Fatal("published internationalized hostname aliases an undisclosed endpoint")
	}
}

func TestProviderDisplayNameMustBePubliclyUsable(t *testing.T) {
	c := testConfig()
	c.Providers[0].DisplayName = " \t "
	if _, err := New(c); err == nil {
		t.Fatal("empty provider display name accepted")
	}
}

func TestOversizedPublicRegistryIsRejected(t *testing.T) {
	c := testOIDCDiscoveryConfig()
	for i := 0; i < 3000; i++ {
		scope := fmt.Sprintf("scope%04d%s", i, strings.Repeat("x", 120))
		c.Providers[0].Metadata.ScopesSupported = append(c.Providers[0].Metadata.ScopesSupported, scope)
	}
	if _, err := New(c); err == nil || !strings.Contains(err.Error(), "discovery document exceeds 256 KiB") {
		t.Fatalf("oversized public document did not fail at its size bound: %v", err)
	}
}

func TestPublicInventoryBounds(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*Config)
	}{
		{"endpoints", func(c *Config) { c.Endpoints = make([]Endpoint, 17) }},
		{"providers", func(c *Config) { c.Providers = make([]Provider, 17) }},
		{"extensions", func(c *Config) { c.Extensions = make([]Extension, 129) }},
		{"owner extensions", func(c *Config) { c.Registered.Extensions = make([]Extension, 129) }},
		{"search", func(c *Config) { c.Search = make([]Search, 65) }},
		{"owner search", func(c *Config) { c.Registered.Search = make([]Search, 65) }},
		{"origins", func(c *Config) { c.AllowedOrigins = make([]string, 65) }},
		{"required features", func(c *Config) { c.RequiredFeatures = make([]string, 129) }},
		{"local features", func(c *Config) { c.Features = make([]string, 129) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testConfig()
			test.change(&c)
			h, err := New(c)
			if err == nil || !strings.Contains(err.Error(), "inventory exceeds limits") {
				t.Fatalf("oversized inventory did not fail at its bound: %v", err)
			}
			response := request(h, http.MethodGet, nil)
			if response.Code != http.StatusServiceUnavailable || response.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("invalid inventory served a public document: %d", response.Code)
			}
		})
	}
}
