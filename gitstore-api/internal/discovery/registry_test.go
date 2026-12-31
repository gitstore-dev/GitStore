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

func TestOwnerRegistrationsBoundPublication(t *testing.T) {
	c := testConfig()
	c.Registered = Registry{
		Extensions: []Extension{{ID: "example", Version: "1.0.0", Enabled: true}},
		Search:     []Search{{Kind: "Product", SupportedTerms: []string{"name", "sku"}}},
	}

	c.Extensions = []Extension{{ID: "example", Version: "1.0.0", Enabled: true}}
	c.Search = []Search{{Kind: "Product", SupportedTerms: []string{"sku"}}}
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	body := request(h, "GET", nil).Body.String()
	if strings.Contains(body, `"selfAccessReview"`) {
		t.Fatal("an absent selected-provider capability was advertised")
	}
	if !strings.Contains(body, `"sku"`) || strings.Contains(body, `"name"`) || !strings.Contains(body, `"example"`) {
		t.Fatalf("incorrect selected registrations: %s", body)
	}
	c.Search[0].SupportedTerms = append(c.Search[0].SupportedTerms, "semantic")
	if err := h.Update(c); err == nil {
		t.Fatal("unregistered term accepted")
	}
	c.Search = nil
	c.Registered.Extensions[0].Enabled = false
	if err := h.Update(c); err == nil {
		t.Fatal("disabled registration published as enabled")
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
			ID: "admin-ws", Role: RoleAdmin, Protocol: "graphql-transport-ws",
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
	c := testConfig()
	for i := 0; i < 64; i++ {
		registration := Search{Kind: fmt.Sprintf("Kind%02d", i)}
		for j := 0; j < 64; j++ {
			term := fmt.Sprintf("t%02d%s", j, strings.Repeat("x", 120))
			registration.SupportedTerms = append(registration.SupportedTerms, term)
		}
		c.Registered.Search = append(c.Registered.Search, registration)
		c.Search = append(c.Search, registration)
	}
	if _, err := New(c); err == nil {
		t.Fatal("public document exceeding 256 KiB was accepted")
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
