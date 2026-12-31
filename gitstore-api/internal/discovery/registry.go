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
	"time"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

const (
	RoleAdmin      = "admin"
	RoleGit        = "git"
	RoleStorefront = "storefront"

	SelfAccessReviewFeatureID = "admin.self-access-review@1"
)

// Disclosure is the independently configured advertised endpoint policy.
// URIs are the complete advertised values, not listener addresses.
type Disclosure struct {
	Admin, Git, Storefront string
	// Undisclosed contains private advertised URIs used only to detect aliases.
	Undisclosed []string `json:"-"`
}

type Config struct {
	Enabled          bool
	ProfileID        string
	Disclosure       Disclosure
	Endpoints        []Endpoint
	Providers        []Provider
	Extensions       []Extension
	Search           []Search
	SelfAccessReview *SelfAccessReview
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
	URI            string                 `json:"uri,omitempty"`
	URITemplate    string                 `json:"uriTemplate,omitempty"`
	Variables      []string               `json:"variables,omitempty"`
	Authentication EndpointAuthentication `json:"authentication"`
}

type EndpointAuthentication struct {
	AnonymousAccess string       `json:"anonymousAccess"`
	Credentials     []Credential `json:"credentials"`
}

type Credential struct {
	ProviderID        string   `json:"providerId"`
	Scheme            string   `json:"scheme"`
	Deliveries        []string `json:"deliveries"`
	ClientProfileIDs  []string `json:"clientProfileIds,omitempty"`
	AcceptedAudiences []string `json:"acceptedAudiences,omitempty"`
}

// Provider represents an explicitly configured provider with a typed public
// capability.
type Provider struct {
	ID                 string          `json:"id"`
	DisplayName        string          `json:"displayName"`
	Kind               string          `json:"kind"`
	Login              *PasswordLogin  `json:"login,omitempty"`
	MetadataState      string          `json:"metadataState,omitempty"`
	DiscoveryURI       string          `json:"discoveryUri,omitempty"`
	Metadata           *OIDCMetadata   `json:"metadata,omitempty"`
	ClientProfiles     []ClientProfile `json:"clientProfiles,omitempty"`
	MetadataSource     *MetadataSource `json:"-"`
	MetadataFreshUntil time.Time       `json:"-"`
}

type PasswordLogin struct {
	Method     string `json:"method"`
	EndpointID string `json:"endpointId"`
	Operation  string `json:"operation"`
}

type MetadataSource struct {
	ID               string
	DiscoveryURI     string
	IssuerURI        string
	ExpectedAudience string
	ApprovedHosts    []string
	AllowLocalHTTP   bool
}

type OIDCMetadata struct {
	Issuer                            string   `json:"issuer"`
	AuthorizationEndpoint             string   `json:"authorization_endpoint,omitempty"`
	TokenEndpoint                     string   `json:"token_endpoint,omitempty"`
	DeviceAuthorizationEndpoint       string   `json:"device_authorization_endpoint,omitempty"`
	JWKSURI                           string   `json:"jwks_uri,omitempty"`
	GrantTypesSupported               []string `json:"grant_types_supported,omitempty"`
	ResponseTypesSupported            []string `json:"response_types_supported,omitempty"`
	ScopesSupported                   []string `json:"scopes_supported,omitempty"`
	TokenEndpointAuthMethodsSupported []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	CodeChallengeMethodsSupported     []string `json:"code_challenge_methods_supported,omitempty"`
}

type ClientBootstrap struct {
	Method   string `json:"method"`
	ClientID string `json:"clientId,omitempty"`
}

type CallbackConstraints struct {
	Kind        string `json:"kind"`
	URI         string `json:"uri,omitempty"`
	Host        string `json:"host,omitempty"`
	Path        string `json:"path,omitempty"`
	DynamicPort bool   `json:"dynamicPort,omitempty"`
}

type ResourceTarget struct {
	Parameter string   `json:"parameter"`
	Value     string   `json:"value"`
	Grants    []string `json:"grants"`
}

type FlowDescriptor struct {
	Name         string `json:"name"`
	Availability string `json:"availability"`
	Reason       string `json:"reason,omitempty"`
}

type ClientProfile struct {
	ID                      string                `json:"id"`
	ApplicationKind         string                `json:"applicationKind"`
	Bootstrap               ClientBootstrap       `json:"bootstrap"`
	Scopes                  []string              `json:"scopes,omitempty"`
	TokenEndpointAuthMethod string                `json:"tokenEndpointAuthMethod,omitempty"`
	Callbacks               []CallbackConstraints `json:"callbacks,omitempty"`
	ResourceTarget          *ResourceTarget       `json:"resourceTarget,omitempty"`
	Flows                   []FlowDescriptor      `json:"flows"`
	ConfiguredFlows         []string              `json:"-"`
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

type SelfAccessReview struct {
	Feature         string                  `json:"feature"`
	SupportedChecks []SelfAccessReviewCheck `json:"supportedChecks"`
}

type SelfAccessReviewCheck struct {
	Action          string `json:"action"`
	Selector        string `json:"selector"`
	ContextRequired bool   `json:"contextRequired"`
}

// Registry contains capabilities attested by their implementing owners.
type Registry struct {
	Extensions []Extension
	Search     []Search
}

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
var featureID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}@[1-9][0-9]*$`)

func publicURI(raw string, allowLocal bool, websocket bool) error {
	if len(raw) > 8192 || strings.ContainsAny(raw, " \t\r\n\\") {
		return fmt.Errorf("invalid public URI")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("invalid public URI")
	}
	hostname, err := canonicalHostname(u.Hostname())
	if err != nil {
		return fmt.Errorf("invalid public URI hostname")
	}
	secure := u.Scheme == "https" || (websocket && u.Scheme == "wss")
	local := hostname == "localhost"
	if ip := net.ParseIP(hostname); ip != nil {
		local = ip.IsLoopback()
	}
	if !secure && !(allowLocal && local && (u.Scheme == "http" || websocket && u.Scheme == "ws")) {
		return fmt.Errorf("public URI must use HTTPS or WSS")
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("invalid URI port")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("invalid URI port")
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
	if err := publicURI(origin, local, false); err != nil {
		return err
	}
	u, _ := url.Parse(origin)
	if u.Path != "" || u.RawPath != "" {
		return fmt.Errorf("origin must not have a path")
	}
	return nil
}

func disclosureURIIdentity(raw string) string {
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

func validateConfigAt(c Config, selectedAt time.Time) (document, error) {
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
		if !featureID.MatchString(f) || (f != "discovery@1" && f != SelfAccessReviewFeatureID) || features[f] {
			return d, fmt.Errorf("invalid or duplicate local feature")
		}
		features[f] = true
	}
	if features[SelfAccessReviewFeatureID] != (c.SelfAccessReview != nil) {
		return d, fmt.Errorf("self-review feature support does not match its public descriptor")
	}
	if c.SelfAccessReview != nil {
		if c.SelfAccessReview.Feature != SelfAccessReviewFeatureID ||
			len(c.SelfAccessReview.SupportedChecks) == 0 || len(c.SelfAccessReview.SupportedChecks) > 256 {
			return d, fmt.Errorf("invalid self-review feature descriptor")
		}
		seenChecks := map[string]bool{}
		for _, check := range c.SelfAccessReview.SupportedChecks {
			switch check.Selector {
			case "id", "namespace_path", "in_namespace", "omitted":
			default:
				return d, fmt.Errorf("invalid self-review selector")
			}
			key := check.Action + "\x00" + check.Selector
			if !identifier.MatchString(check.Action) || seenChecks[key] {
				return d, fmt.Errorf("invalid or duplicate self-review check")
			}
			seenChecks[key] = true
		}
		d.SelfAccessReview = cloneSelfAccessReview(c.SelfAccessReview)
	}
	required := map[string]bool{}
	for _, f := range c.RequiredFeatures {
		if !featureID.MatchString(f) || required[f] || !features[f] {
			return d, fmt.Errorf("unsupported or duplicate required feature")
		}
		required[f] = true
	}
	if c.SelfAccessReview != nil && !required[SelfAccessReviewFeatureID] {
		return d, fmt.Errorf("self-review advertisement requires its publication floor")
	}
	providers := map[string]Provider{}
	for _, p := range c.Providers {
		if !identifier.MatchString(p.ID) || providers[p.ID].ID != "" ||
			(p.Kind != "simple" && p.Kind != "oidc") ||
			!utf8.ValidString(p.DisplayName) || strings.TrimSpace(p.DisplayName) == "" || len(p.DisplayName) > 256 {
			return d, fmt.Errorf("invalid or unsupported provider")
		}
		switch p.Kind {
		case "simple":
			if p.MetadataSource != nil || len(p.ClientProfiles) != 0 || p.Metadata != nil {
				return d, fmt.Errorf("simple provider cannot configure OIDC metadata or profiles")
			}
		case "oidc":
			if p.MetadataSource == nil || p.MetadataSource.ID != p.ID || len(p.ClientProfiles) > 32 {
				return d, fmt.Errorf("OIDC provider requires an approved metadata source")
			}
			if _, err := validateMetadataURI(p.MetadataSource.DiscoveryURI, *p.MetadataSource); err != nil {
				return d, fmt.Errorf("invalid OIDC metadata source")
			}
			if _, err := validateMetadataURI(p.MetadataSource.IssuerURI, *p.MetadataSource); err != nil ||
				p.MetadataSource.ExpectedAudience == "" || len(p.MetadataSource.ExpectedAudience) > 2048 {
				return d, fmt.Errorf("OIDC provider requires a pinned issuer and accepted audience")
			}
			var err error
			p, err = prepareOIDCProviderAt(p, selectedAt)
			if err != nil {
				return d, err
			}
		}
		providers[p.ID] = p
	}
	endpoints := map[string]Endpoint{}
	undisclosedURIs := map[string]bool{}
	for _, raw := range c.Disclosure.Undisclosed {
		if raw != "" {
			undisclosedURIs[disclosureURIIdentity(raw)] = true
		}
	}
	publishedURIs := map[string]bool{}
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
		if (e.URI == "") == (e.URITemplate == "") {
			return d, fmt.Errorf("endpoint needs exactly one URI")
		}
		raw := e.URI
		if e.Role == RoleGit {
			if e.URI != "" || !slices.Equal(e.Variables, []string{"namespace", "repository"}) || !strings.HasSuffix(e.URITemplate, "/{namespace}/{repository}") {
				return d, fmt.Errorf("invalid git template")
			}
			raw = strings.TrimSuffix(e.URITemplate, "/{namespace}/{repository}")
		} else if e.URITemplate != "" || len(e.Variables) != 0 {
			return d, fmt.Errorf("unexpected template")
		}
		if strings.ContainsAny(raw, "{}") || publicURI(raw, c.AllowLocalHTTP, e.Protocol == "graphql-transport-ws") != nil {
			return d, fmt.Errorf("invalid endpoint URI")
		}
		identity := disclosureURIIdentity(raw)
		if disclosed == "" {
			undisclosedURIs[identity] = true
		} else {
			publishedURIs[identity] = true
		}
		if e.Authentication.AnonymousAccess != "operation_dependent" {
			return d, fmt.Errorf("invalid anonymous access")
		}
		if len(e.Authentication.Credentials) > 32 {
			return d, fmt.Errorf("too many credential bindings")
		}
		if e.Authentication.Credentials == nil {
			e.Authentication.Credentials = []Credential{}
		}
		for i, b := range e.Authentication.Credentials {
			provider, ok := providers[b.ProviderID]
			if !ok || (b.Scheme != "basic" && b.Scheme != "bearer") || len(b.Deliveries) != 1 {
				return d, fmt.Errorf("unsupported credential binding")
			}
			delivery := "authorization_header"
			if e.Protocol == "graphql-transport-ws" {
				delivery = "connection_init_authorization"
			}
			if b.Deliveries[0] != delivery {
				return d, fmt.Errorf("unsupported credential delivery")
			}
			if provider.Kind == "simple" {
				if len(b.ClientProfileIDs) != 0 || len(b.AcceptedAudiences) != 0 ||
					(b.Scheme == "basic" && b.Deliveries[0] != "authorization_header") {
					return d, fmt.Errorf("unsupported simple-provider credential binding")
				}
			} else {
				if b.Scheme != "bearer" || len(b.ClientProfileIDs) == 0 ||
					len(b.AcceptedAudiences) != 1 || b.AcceptedAudiences[0] != provider.MetadataSource.ExpectedAudience {
					return d, fmt.Errorf("OIDC credential binding has an incompatible scheme or audience")
				}
				for _, profileID := range b.ClientProfileIDs {
					if !clientProfileSupportsAudience(provider.ClientProfiles, profileID, b.AcceptedAudiences[0]) {
						return d, fmt.Errorf("OIDC credential binding references a profile without matching token-audience evidence")
					}
				}
			}
			for _, prior := range e.Authentication.Credentials[:i] {
				if prior.ProviderID == b.ProviderID && prior.Scheme == b.Scheme {
					return d, fmt.Errorf("duplicate credential binding")
				}
			}
			b.ClientProfileIDs = slices.Clone(b.ClientProfileIDs)
			slices.Sort(b.ClientProfileIDs)
			b.AcceptedAudiences = slices.Clone(b.AcceptedAudiences)
			slices.Sort(b.AcceptedAudiences)
			e.Authentication.Credentials[i] = b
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
		if e.Role == RoleGit {
			expected = strings.TrimRight(expected, "/")
		} else if e.Protocol == "graphql-transport-ws" {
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
	for identity := range publishedURIs {
		if undisclosedURIs[identity] {
			return d, fmt.Errorf("endpoint aliases an undisclosed endpoint")
		}
	}
	published := map[string]bool{}
	for _, e := range d.Endpoints {
		published[e.ID] = true
	}
	for _, p := range c.Providers {
		p = providers[p.ID]
		if p.Login != nil {
			login := *p.Login
			e, ok := endpoints[login.EndpointID]
			if !ok || e.Role != RoleAdmin || e.Protocol != "graphql-over-http" || login.Method != "password" || login.Operation != "login" {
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

func prepareOIDCProviderAt(provider Provider, selectedAt time.Time) (Provider, error) {
	provider.DiscoveryURI = provider.MetadataSource.DiscoveryURI
	fresh := provider.Metadata != nil && provider.MetadataFreshUntil.After(selectedAt) &&
		provider.Metadata.Issuer == provider.MetadataSource.IssuerURI
	provider.MetadataState = "unavailable"
	if provider.Metadata != nil {
		provider.Metadata = cloneObservation(MetadataObservation{Metadata: provider.Metadata}).Metadata
	}
	if fresh {
		provider.MetadataState = "available"
	}
	profiles := make([]ClientProfile, 0, len(provider.ClientProfiles))
	seen := map[string]bool{}
	for _, profile := range provider.ClientProfiles {
		if !identifier.MatchString(profile.ID) || seen[profile.ID] {
			return Provider{}, fmt.Errorf("invalid or duplicate OIDC client profile")
		}
		seen[profile.ID] = true
		validated, err := validateClientProfile(profile, provider.Metadata, fresh, provider.MetadataSource.ExpectedAudience)
		if err != nil {
			return Provider{}, err
		}
		profiles = append(profiles, validated)
	}
	provider.ClientProfiles = profiles
	return provider, nil
}

func validateClientProfile(profile ClientProfile, metadata *OIDCMetadata, fresh bool, expectedAudience string) (ClientProfile, error) {
	if !identifier.MatchString(profile.ID) ||
		(profile.ApplicationKind != "native" && profile.ApplicationKind != "browser" && profile.ApplicationKind != "confidential") ||
		profile.Bootstrap.Method != "pre_registered" || !validClientString(profile.Bootstrap.ClientID, 256) ||
		len(profile.Scopes) > 32 || len(profile.ConfiguredFlows) > 2 || len(profile.Callbacks) > 16 {
		return ClientProfile{}, fmt.Errorf("invalid OIDC client profile")
	}
	seenScopes := map[string]bool{}
	for _, scope := range profile.Scopes {
		if !validClientString(scope, 128) || strings.ContainsAny(scope, " \t\r\n") || seenScopes[scope] {
			return ClientProfile{}, fmt.Errorf("invalid OIDC client scope")
		}
		seenScopes[scope] = true
	}
	if profile.TokenEndpointAuthMethod != "" &&
		profile.TokenEndpointAuthMethod != "none" &&
		profile.TokenEndpointAuthMethod != "client_secret_basic" &&
		profile.TokenEndpointAuthMethod != "private_key_jwt" {
		return ClientProfile{}, fmt.Errorf("invalid OIDC client profile")
	}
	if profile.TokenEndpointAuthMethod != "" && profile.ApplicationKind != "confidential" &&
		profile.TokenEndpointAuthMethod != "none" {
		return ClientProfile{}, fmt.Errorf("public OIDC client must not require client authentication")
	}
	if profile.TokenEndpointAuthMethod == "none" && profile.ApplicationKind == "confidential" {
		return ClientProfile{}, fmt.Errorf("confidential OIDC client requires client authentication")
	}
	if len(profile.ConfiguredFlows) == 0 {
		if len(profile.Callbacks) != 0 || profile.ResourceTarget != nil {
			return ClientProfile{}, fmt.Errorf("OIDC client profile without a configured flow cannot include callbacks or a resource target")
		}
		return profile, nil
	}
	if len(profile.Scopes) == 0 || profile.TokenEndpointAuthMethod == "" {
		return ClientProfile{}, fmt.Errorf("OIDC client profile with configured flows requires scopes and a token endpoint authentication method")
	}
	flowSet := map[string]bool{}
	for _, flow := range profile.ConfiguredFlows {
		if flow != "authorization_code_pkce" && flow != "device_authorization" || flowSet[flow] {
			return ClientProfile{}, fmt.Errorf("invalid or duplicate OIDC client flow")
		}
		flowSet[flow] = true
	}
	if flowSet["authorization_code_pkce"] && len(profile.Callbacks) == 0 {
		return ClientProfile{}, fmt.Errorf("authorization-code profile requires at least one supported callback")
	}
	if len(profile.Callbacks) > 0 && !flowSet["authorization_code_pkce"] {
		return ClientProfile{}, fmt.Errorf("callbacks require the authorization-code flow")
	}
	seenCallbacks := map[CallbackConstraints]bool{}
	for _, callback := range profile.Callbacks {
		if !validCallback(callback, profile.ApplicationKind) {
			return ClientProfile{}, fmt.Errorf("invalid OIDC client callback %q: fields or URI are incompatible with its kind", callback.Kind)
		}
		if seenCallbacks[callback] {
			return ClientProfile{}, fmt.Errorf("duplicate OIDC client callback %q", callback.Kind)
		}
		seenCallbacks[callback] = true
	}
	if flowSet["device_authorization"] &&
		(profile.ApplicationKind != "native" || profile.TokenEndpointAuthMethod != "none") {
		return ClientProfile{}, fmt.Errorf("device authorization requires a public native client")
	}
	if profile.ResourceTarget != nil {
		targetValue := *profile.ResourceTarget
		targetValue.Grants = slices.Clone(profile.ResourceTarget.Grants)
		profile.ResourceTarget = &targetValue
		target := profile.ResourceTarget
		if target.Parameter != "resource" || target.Value != expectedAudience || len(target.Grants) == 0 || len(target.Grants) > 2 {
			return ClientProfile{}, fmt.Errorf("OIDC resource target does not match the verifier audience")
		}
		if err := publicURI(target.Value, isLocalHost(hostnameOf(target.Value)), false); err != nil {
			return ClientProfile{}, fmt.Errorf("invalid OIDC resource target")
		}
		grants := map[string]bool{}
		for _, grant := range target.Grants {
			flow := "authorization_code_pkce"
			if grant == "urn:ietf:params:oauth:grant-type:device_code" {
				flow = "device_authorization"
			} else if grant != "authorization_code" {
				return ClientProfile{}, fmt.Errorf("unsupported resource-target grant")
			}
			if !flowSet[flow] || grants[grant] {
				return ClientProfile{}, fmt.Errorf("resource-target grant is not enabled for this profile")
			}
			grants[grant] = true
		}
		profile.ResourceTarget.Grants = slices.Clone(profile.ResourceTarget.Grants)
		slices.Sort(profile.ResourceTarget.Grants)
	}
	profile.Scopes = slices.Clone(profile.Scopes)
	slices.Sort(profile.Scopes)
	profile.ConfiguredFlows = slices.Clone(profile.ConfiguredFlows)
	slices.Sort(profile.ConfiguredFlows)
	profile.Flows = make([]FlowDescriptor, 0, len(profile.ConfiguredFlows))
	supportedGrants := []string{"authorization_code", "implicit"}
	supportedAuthMethods := []string{"client_secret_basic"}
	supportedScopes := []string{"openid"}
	if metadata != nil {
		if metadata.GrantTypesSupported != nil {
			supportedGrants = metadata.GrantTypesSupported
		}
		if metadata.TokenEndpointAuthMethodsSupported != nil {
			supportedAuthMethods = metadata.TokenEndpointAuthMethodsSupported
		}
		if metadata.ScopesSupported != nil {
			supportedScopes = metadata.ScopesSupported
		}
	}
	scopesCompatible := true
	for _, scope := range profile.Scopes {
		if !contains(supportedScopes, scope) {
			scopesCompatible = false
		}
	}
	for _, flow := range profile.ConfiguredFlows {
		descriptor := FlowDescriptor{Name: flow, Availability: "unavailable", Reason: "metadata_unavailable"}
		if fresh && metadata != nil {
			descriptor.Reason = "provider_support_unknown"
			if scopesCompatible && contains(supportedAuthMethods, profile.TokenEndpointAuthMethod) {
				switch flow {
				case "authorization_code_pkce":
					if contains(supportedGrants, "authorization_code") &&
						contains(metadata.ResponseTypesSupported, "code") &&
						contains(metadata.CodeChallengeMethodsSupported, "S256") &&
						metadata.AuthorizationEndpoint != "" && metadata.TokenEndpoint != "" {
						descriptor.Availability = "available"
						descriptor.Reason = ""
					}
				case "device_authorization":
					if contains(metadata.GrantTypesSupported, "urn:ietf:params:oauth:grant-type:device_code") &&
						metadata.DeviceAuthorizationEndpoint != "" && metadata.TokenEndpoint != "" {
						descriptor.Availability = "available"
						descriptor.Reason = ""
					}
				}
			}
		} else if metadata != nil {
			descriptor.Reason = "metadata_expired"
		}
		profile.Flows = append(profile.Flows, descriptor)
	}
	return profile, nil
}

func validCallback(callback CallbackConstraints, applicationKind string) bool {
	switch callback.Kind {
	case "loopback":
		if applicationKind != "native" || callback.URI != "" || callback.Path == "" || !strings.HasPrefix(callback.Path, "/") ||
			strings.ContainsAny(callback.Path, "?#") || (callback.Host != "127.0.0.1" && callback.Host != "localhost" && callback.Host != "::1") {
			return false
		}
		return callback.DynamicPort
	case "https":
		if (applicationKind != "browser" && applicationKind != "confidential") ||
			callback.URI == "" || callback.Host != "" || callback.Path != "" || callback.DynamicPort {
			return false
		}
		u, err := url.Parse(callback.URI)
		return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
	default:
		return false
	}
}

func hostnameOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func contains(values []string, value string) bool {
	return slices.Contains(values, value)
}

func validClientString(value string, max int) bool {
	if value == "" || len(value) > max || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 0x21 || r == 0x7f {
			return false
		}
	}
	return true
}

func clientProfileSupportsAudience(profiles []ClientProfile, id, audience string) bool {
	for _, profile := range profiles {
		if profile.ID == id {
			if profile.ResourceTarget == nil || profile.ResourceTarget.Parameter != "resource" ||
				profile.ResourceTarget.Value != audience || len(profile.ResourceTarget.Grants) == 0 {
				return false
			}
			for _, flow := range profile.ConfiguredFlows {
				grant := "authorization_code"
				if flow == "device_authorization" {
					grant = "urn:ietf:params:oauth:grant-type:device_code"
				}
				if !slices.Contains(profile.ResourceTarget.Grants, grant) {
					return false
				}
			}
			return true
		}
	}
	return false
}
