// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"fmt"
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
		URLTemplate:    "https://EXAMPLE.test:443/admin/%67raphql/{namespace}/{repository}",
		Variables:      []string{"namespace", "repository"},
		Authentication: EndpointAuthentication{AnonymousAccess: "OPERATION_DEPENDENT"},
	})
	if _, err := New(c); err == nil {
		t.Fatal("published admin aliases an undisclosed git entry")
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
		if got, want := disclosureURLIdentity(alias), disclosureURLIdentity(wantURL); got != want {
			t.Errorf("%q identity = %q, want %q", alias, got, want)
		}
	}
}

func TestPublishedIDNAHostnameCannotAliasUndisclosedEndpoint(t *testing.T) {
	c := testConfig()
	c.Disclosure.Admin = "https://xn--bcher-kva.example/admin/graphql"
	c.Endpoints[0].URL = c.Disclosure.Admin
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
