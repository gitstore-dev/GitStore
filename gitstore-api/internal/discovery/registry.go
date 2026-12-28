// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package discovery constructs the deliberately public deployment projection.
package discovery

import (
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

const (
	RoleAdmin      = "admin"
	RoleGit        = "git"
	RoleStorefront = "storefront"
)

// Disclosure is the independently configured advertised endpoint policy.
// URLs are the complete advertised URLs, not listener addresses.
type Disclosure struct {
	Admin, Git, Storefront string
	// Undisclosed contains private advertised URLs used only to detect aliases.
	Undisclosed []string `json:"-"`
}

type Config struct {
	Enabled    bool
	ProfileID  string
	Disclosure Disclosure
	Endpoints  []Endpoint
	Providers  []Provider
	Extensions []Extension
	Search     []Search
	// Registered is supplied by implementation owners, not publication config.
	Registered Registry
	// Features lists locally implemented, selected features. The required floor
	// is checked against this set, never against provider availability alone.
	Features         []string
	RequiredFeatures []string
	AllowedOrigins   []string
	AllowLocalHTTP   bool
	MaxAge           int
	RatePerSecond    float64
	Burst            int
	MaxConcurrent    int
}

type Endpoint struct {
	ID string `json:"id"`
	// Role is a local publication classification and is never serialized.
	Role           string                 `json:"-"`
	Protocol       string                 `json:"protocol"`
	URL            string                 `json:"url,omitempty"`
	URLTemplate    string                 `json:"urlTemplate,omitempty"`
	Variables      []string               `json:"variables,omitempty"`
	Authentication EndpointAuthentication `json:"authentication"`
}

type EndpointAuthentication struct {
	AnonymousAccess string       `json:"anonymousAccess"`
	Credentials     []Credential `json:"credentials"`
}

type Credential struct {
	ProviderID       string   `json:"providerId"`
	Scheme           string   `json:"scheme"`
	Deliveries       []string `json:"deliveries"`
	ClientProfileIDs []string `json:"clientProfileIds,omitempty"`
}

// Provider represents an explicitly configured provider with a typed public
// capability. This baseline supports static-users only; OIDC belongs to PR C.
type Provider struct {
	ID          string         `json:"id"`
	DisplayName string         `json:"displayName"`
	Kind        string         `json:"kind"`
	Login       *PasswordLogin `json:"login,omitempty"`
}

type PasswordLogin struct {
	Method     string `json:"method"`
	EndpointID string `json:"endpointId"`
	Operation  string `json:"operation"`
}

type Extension struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	Enabled bool   `json:"enabled"`
}

type Search struct {
	Kind           string   `json:"kind"`
	SupportedTerms []string `json:"supportedTerms"`
}

// Registry contains capabilities attested by their implementing owners.
type Registry struct {
	Extensions []Extension
	Search     []Search
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
var featureID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}@[1-9][0-9]*$`)

func publicURL(raw string, allowLocal bool, websocket bool) error {
	if len(raw) > 8192 || strings.ContainsAny(raw, " \t\r\n\\") {
		return fmt.Errorf("invalid public URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("invalid public URL")
	}
	hostname, err := canonicalHostname(u.Hostname())
	if err != nil {
		return fmt.Errorf("invalid public URL hostname")
	}
	secure := u.Scheme == "https" || (websocket && u.Scheme == "wss")
	local := hostname == "localhost"
	if ip := net.ParseIP(hostname); ip != nil {
		local = ip.IsLoopback()
	}
	if !secure && !(allowLocal && local && (u.Scheme == "http" || websocket && u.Scheme == "ws")) {
		return fmt.Errorf("public URL must use HTTPS or WSS")
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("invalid URL port")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("invalid URL port")
		}
	}
	return nil
}

func canonicalHostname(hostname string) (string, error) {
	hostname = strings.TrimSuffix(strings.ToLower(hostname), ".")
	if hostname == "" {
		return "", fmt.Errorf("empty hostname")
	}
	if ip := net.ParseIP(hostname); ip != nil {
		return ip.String(), nil
	}
	ascii, err := idna.Lookup.ToASCII(hostname)
	if err != nil || ascii == "" {
		return "", fmt.Errorf("invalid hostname")
	}
	return strings.ToLower(ascii), nil
}

func validateOrigin(origin string, local bool) error {
	if err := publicURL(origin, local, false); err != nil {
		return err
	}
	u, _ := url.Parse(origin)
	if u.Path != "" || u.RawPath != "" {
		return fmt.Errorf("origin must not have a path")
	}
	return nil
}

func disclosureURLIdentity(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "wss":
		u.Scheme = "https"
	case "ws":
		u.Scheme = "http"
	}
	hostname, err := canonicalHostname(u.Hostname())
	if err != nil {
		return raw
	}
	port := u.Port()
	if n, err := strconv.Atoi(port); err == nil {
		port = strconv.Itoa(n)
	}
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		u.Host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		u.Host = "[" + hostname + "]"
	} else {
		u.Host = hostname
	}
	u.Path = path.Clean("/" + strings.TrimPrefix(u.Path, "/"))
	u.RawPath = ""
	return u.String()
}

func validateConfig(c Config) (document, error) {
	d := document{SchemaVersion: "1.0.0", ProfileID: c.ProfileID, Endpoints: []Endpoint{}, Extensions: []Extension{}, Search: []Search{}}
	d.Authentication.Providers = []Provider{}
	if !identifier.MatchString(c.ProfileID) {
		return d, fmt.Errorf("invalid discovery profile ID")
	}
	if len(c.Endpoints) > 16 || len(c.Providers) > 16 || len(c.Extensions) > 128 || len(c.Search) > 64 || len(c.Registered.Extensions) > 128 || len(c.Registered.Search) > 64 || len(c.AllowedOrigins) > 64 || len(c.RequiredFeatures) > 128 || len(c.Features) > 128 {
		return d, fmt.Errorf("discovery inventory exceeds limits")
	}
	seenOrigins := map[string]bool{}
	for _, origin := range c.AllowedOrigins {
		if seenOrigins[origin] || validateOrigin(origin, c.AllowLocalHTTP) != nil {
			return d, fmt.Errorf("invalid or duplicate CORS origin")
		}
		seenOrigins[origin] = true
	}
	features := map[string]bool{}
	for _, f := range c.Features {
		if !featureID.MatchString(f) || f != "discovery@1" || features[f] {
			return d, fmt.Errorf("invalid or duplicate local feature")
		}
		features[f] = true
	}
	required := map[string]bool{}
	for _, f := range c.RequiredFeatures {
		if !featureID.MatchString(f) || required[f] || !features[f] {
			return d, fmt.Errorf("unsupported or duplicate required feature")
		}
		required[f] = true
	}
	providers := map[string]Provider{}
	for _, p := range c.Providers {
		if !identifier.MatchString(p.ID) || providers[p.ID].ID != "" || p.Kind != "STATIC_USERS" || !utf8.ValidString(p.DisplayName) || strings.TrimSpace(p.DisplayName) == "" || len(p.DisplayName) > 256 {
			return d, fmt.Errorf("invalid or unsupported provider")
		}
		providers[p.ID] = p
	}
	endpoints := map[string]Endpoint{}
	undisclosedURLs := map[string]bool{}
	for _, raw := range c.Disclosure.Undisclosed {
		if raw != "" {
			undisclosedURLs[disclosureURLIdentity(raw)] = true
		}
	}
	publishedURLs := map[string]bool{}
	for _, e := range c.Endpoints {
		if !identifier.MatchString(e.ID) || endpoints[e.ID].ID != "" {
			return d, fmt.Errorf("invalid or duplicate endpoint")
		}
		endpoints[e.ID] = e
		var disclosed string
		switch e.Role {
		case RoleAdmin:
			disclosed = c.Disclosure.Admin
			if e.Protocol != "graphql-over-http" && e.Protocol != "graphql-transport-ws" {
				return d, fmt.Errorf("invalid admin protocol")
			}
		case RoleGit:
			disclosed = c.Disclosure.Git
			if e.Protocol != "git-smart-http" {
				return d, fmt.Errorf("invalid git protocol")
			}
		case RoleStorefront:
			return d, fmt.Errorf("storefront publication is unsupported")
		default:
			return d, fmt.Errorf("unknown endpoint role")
		}
		if (e.URL == "") == (e.URLTemplate == "") {
			return d, fmt.Errorf("endpoint needs exactly one URL")
		}
		raw := e.URL
		if e.Role == RoleGit {
			if e.URL != "" || !slices.Equal(e.Variables, []string{"namespace", "repository"}) || !strings.HasSuffix(e.URLTemplate, "/{namespace}/{repository}") {
				return d, fmt.Errorf("invalid git template")
			}
			raw = strings.TrimSuffix(e.URLTemplate, "/{namespace}/{repository}")
		} else if e.URLTemplate != "" || len(e.Variables) != 0 {
			return d, fmt.Errorf("unexpected template")
		}
		if strings.ContainsAny(raw, "{}") || publicURL(raw, c.AllowLocalHTTP, e.Protocol == "graphql-transport-ws") != nil {
			return d, fmt.Errorf("invalid endpoint URL")
		}
		identity := disclosureURLIdentity(raw)
		if disclosed == "" {
			undisclosedURLs[identity] = true
		} else {
			publishedURLs[identity] = true
		}
		if e.Authentication.AnonymousAccess != "OPERATION_DEPENDENT" {
			return d, fmt.Errorf("invalid anonymous access")
		}
		if len(e.Authentication.Credentials) > 32 {
			return d, fmt.Errorf("too many credential bindings")
		}
		if e.Authentication.Credentials == nil {
			e.Authentication.Credentials = []Credential{}
		}
		for i, b := range e.Authentication.Credentials {
			if _, ok := providers[b.ProviderID]; !ok || (b.Scheme != "BASIC" && b.Scheme != "BEARER") || len(b.ClientProfileIDs) != 0 || len(b.Deliveries) != 1 {
				return d, fmt.Errorf("unsupported credential binding")
			}
			delivery := "AUTHORIZATION_HEADER"
			if e.Protocol == "graphql-transport-ws" {
				delivery = "CONNECTION_INIT_AUTHORIZATION"
			}
			if b.Deliveries[0] != delivery {
				return d, fmt.Errorf("unsupported credential delivery")
			}
			for _, prior := range e.Authentication.Credentials[:i] {
				if prior.ProviderID == b.ProviderID && prior.Scheme == b.Scheme {
					return d, fmt.Errorf("duplicate credential binding")
				}
			}
		}
		slices.SortFunc(e.Authentication.Credentials, func(a, b Credential) int {
			if order := strings.Compare(a.ProviderID, b.ProviderID); order != 0 {
				return order
			}
			return strings.Compare(a.Scheme, b.Scheme)
		})
		if disclosed == "" {
			continue
		}
		expected := disclosed
		if e.Protocol == "graphql-transport-ws" {
			if strings.HasPrefix(expected, "https://") {
				expected = "wss://" + strings.TrimPrefix(expected, "https://")
			} else if strings.HasPrefix(expected, "http://") {
				expected = "ws://" + strings.TrimPrefix(expected, "http://")
			}
		}
		if raw != expected {
			return d, fmt.Errorf("endpoint conflicts with advertised disclosure")
		}
		d.Endpoints = append(d.Endpoints, e)
	}
	for identity := range publishedURLs {
		if undisclosedURLs[identity] {
			return d, fmt.Errorf("endpoint aliases an undisclosed endpoint")
		}
	}
	published := map[string]bool{}
	for _, e := range d.Endpoints {
		published[e.ID] = true
	}
	for _, p := range c.Providers {
		if p.Login != nil {
			login := *p.Login
			e, ok := endpoints[login.EndpointID]
			if !ok || e.Role != RoleAdmin || e.Protocol != "graphql-over-http" || login.Method != "PASSWORD" || login.Operation != "login" {
				return d, fmt.Errorf("invalid password login reference")
			}
			if !published[login.EndpointID] {
				p.Login = nil
			}
		}
		d.Authentication.Providers = append(d.Authentication.Providers, p)
	}
	extensions := make(map[string]Extension, len(c.Registered.Extensions))
	for _, extension := range c.Registered.Extensions {
		if !identifier.MatchString(extension.ID) || !identifier.MatchString(extension.Version) || extensions[extension.ID].ID != "" {
			return d, fmt.Errorf("invalid extension registration")
		}
		extensions[extension.ID] = extension
	}
	selectedExtensions := map[string]bool{}
	for _, extension := range c.Extensions {
		owner, ok := extensions[extension.ID]
		if !ok || selectedExtensions[extension.ID] || owner.Version != extension.Version || extension.Enabled && !owner.Enabled {
			return d, fmt.Errorf("unsupported or duplicate extension")
		}
		selectedExtensions[extension.ID] = true
		d.Extensions = append(d.Extensions, extension)
	}
	search := make(map[string]map[string]bool, len(c.Registered.Search))
	for _, registration := range c.Registered.Search {
		if !identifier.MatchString(registration.Kind) || search[registration.Kind] != nil || len(registration.SupportedTerms) == 0 || len(registration.SupportedTerms) > 64 {
			return d, fmt.Errorf("invalid search registration")
		}
		terms := map[string]bool{}
		for _, term := range registration.SupportedTerms {
			if !identifier.MatchString(term) || terms[term] {
				return d, fmt.Errorf("invalid search term registration")
			}
			terms[term] = true
		}
		search[registration.Kind] = terms
	}
	selectedSearch := map[string]bool{}
	for _, selection := range c.Search {
		terms, ok := search[selection.Kind]
		if !ok || selectedSearch[selection.Kind] || len(selection.SupportedTerms) == 0 || len(selection.SupportedTerms) > 64 {
			return d, fmt.Errorf("unsupported or duplicate search kind")
		}
		selectedSearch[selection.Kind] = true
		seen := map[string]bool{}
		public := Search{Kind: selection.Kind, SupportedTerms: []string{}}
		for _, term := range selection.SupportedTerms {
			if !terms[term] || seen[term] {
				return d, fmt.Errorf("unsupported or duplicate search term")
			}
			seen[term] = true
			public.SupportedTerms = append(public.SupportedTerms, term)
		}
		slices.Sort(public.SupportedTerms)
		d.Search = append(d.Search, public)
	}
	slices.SortFunc(d.Endpoints, func(a, b Endpoint) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(d.Extensions, func(a, b Extension) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(d.Search, func(a, b Search) int { return strings.Compare(a.Kind, b.Kind) })
	return d, nil
}
