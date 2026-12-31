// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/discovery"
)

// ErrDiscoveryAuthenticationConfig identifies an unvalidated authentication
// plane; callers may still withdraw a separately decoded publication.
var ErrDiscoveryAuthenticationConfig = errors.New("authentication configuration reload failed")

// DiscoveryConfig is the explicit public projection, not a listener address
// or a copy of the private authentication configuration.
type DiscoveryConfig struct {
	Enabled          bool                 `mapstructure:"enabled"`
	ProfileID        string               `mapstructure:"profile_id"`
	RequiredFeatures []string             `mapstructure:"required_features"`
	AllowedOrigins   []string             `mapstructure:"allowed_origins"`
	AllowLocalHTTP   bool                 `mapstructure:"allow_local_http"`
	MaxAge           time.Duration        `mapstructure:"max_age"`
	RatePerSecond    float64              `mapstructure:"rate_per_second"`
	Burst            int                  `mapstructure:"burst"`
	MaxConcurrent    int                  `mapstructure:"max_concurrent"`
	Endpoints        []DiscoveryEndpoint  `mapstructure:"-"`
	Providers        []DiscoveryProvider  `mapstructure:"providers"`
	Extensions       []DiscoveryExtension `mapstructure:"-"`
}

type DiscoveryEndpoint struct {
	ID             string                          `mapstructure:"id"`
	Role           string                          `mapstructure:"role"`
	Protocol       string                          `mapstructure:"protocol"`
	Authentication DiscoveryEndpointAuthentication `mapstructure:"authentication"`
}

type DiscoveryEndpointAuthentication struct {
	AnonymousAccess string                `mapstructure:"anonymous_access"`
	Credentials     []DiscoveryCredential `mapstructure:"credentials"`
}

type DiscoveryCredential struct {
	ProviderID        string   `mapstructure:"provider_id"`
	Scheme            string   `mapstructure:"scheme"`
	Deliveries        []string `mapstructure:"deliveries"`
	ClientProfileIDs  []string `mapstructure:"client_profile_ids"`
	AcceptedAudiences []string `mapstructure:"accepted_audiences"`
}

type DiscoveryProvider struct {
	ID          string                   `mapstructure:"-"`
	DisplayName string                   `mapstructure:"-"`
	Kind        string                   `mapstructure:"-"`
	Profiles    []DiscoveryClientProfile `mapstructure:"profiles"`
}

type DiscoveryClientProfile struct {
	ID                      string                         `mapstructure:"id"`
	ApplicationKind         string                         `mapstructure:"application_kind"`
	BootstrapMethod         string                         `mapstructure:"bootstrap_method"`
	ClientID                string                         `mapstructure:"client_id"`
	Scopes                  []string                       `mapstructure:"scopes"`
	TokenEndpointAuthMethod string                         `mapstructure:"token_endpoint_auth_method"`
	Callbacks               []DiscoveryCallbackConstraints `mapstructure:"callbacks"`
	// LegacyCallback detects the former singular key so it can be rejected.
	LegacyCallback *DiscoveryCallbackConstraints `mapstructure:"callback"`
	ResourceTarget *DiscoveryResourceTarget      `mapstructure:"resource_target"`
	Flows          []string                      `mapstructure:"flows"`
}

type DiscoveryCallbackConstraints struct {
	Kind        string `mapstructure:"kind"`
	URI         string `mapstructure:"uri"`
	Host        string `mapstructure:"host"`
	Path        string `mapstructure:"path"`
	DynamicPort bool   `mapstructure:"dynamic_port"`
}

type DiscoveryResourceTarget struct {
	Parameter string   `mapstructure:"parameter"`
	Value     string   `mapstructure:"value"`
	Grants    []string `mapstructure:"grants"`
}

type DiscoveryExtension struct {
	ID      string `mapstructure:"id"`
	Version string `mapstructure:"version"`
	Enabled bool   `mapstructure:"enabled"`
}

// Derived builds provider and endpoint bindings from the active authentication
// chain and advertised endpoints. Client registration profiles remain explicit.
func (c DiscoveryConfig) Derived(advertised AdvertisedEndpoints, authChain []string, oidc OIDCConfig) DiscoveryConfig {
	return c.DerivedForRoles(advertised, authChain, oidc, DefaultRoles())
}

// DerivedForRoles limits inferred endpoint bindings to listeners enabled by the
// API runtime. Storefront remains absent until its handler can serve GraphQL.
func (c DiscoveryConfig) DerivedForRoles(advertised AdvertisedEndpoints, authChain []string, oidc OIDCConfig, roles []string) DiscoveryConfig {
	if !c.Enabled {
		return c
	}
	if roles == nil {
		roles = DefaultRoles()
	}
	authChain = EffectiveAuthNChain(authChain)
	audience := oidc.Audience
	if audience == "" {
		audience = oidc.ClientID
	}
	var profiles []DiscoveryClientProfile
	for _, provider := range c.Providers {
		profiles = append(profiles, provider.Profiles...)
	}
	c.Providers = nil
	if slices.Contains(authChain, "simple") {
		c.Providers = append(c.Providers, DiscoveryProvider{
			ID: "simple", DisplayName: "Password", Kind: "simple",
		})
	}
	if slices.Contains(authChain, "oidc") {
		c.Providers = append(c.Providers, DiscoveryProvider{
			ID: "oidc", DisplayName: "OpenID Connect", Kind: "oidc",
			Profiles: profiles,
		})
	}
	c.Endpoints = nil
	if slices.Contains(roles, RoleAdmin) && advertised.Admin.URI != "" && advertised.Admin.Disclose {
		c.Endpoints = append(c.Endpoints,
			DiscoveryEndpoint{ID: "admin", Role: discovery.RoleAdmin, Protocol: "graphql-over-http"},
			DiscoveryEndpoint{ID: "admin-ws", Role: discovery.RoleAdmin, Protocol: "graphql-transport-ws"})
	}
	if slices.Contains(roles, RoleSmartHTTP) && advertised.GitHTTP.URI != "" && advertised.GitHTTP.Disclose {
		c.Endpoints = append(c.Endpoints, DiscoveryEndpoint{ID: "git", Role: discovery.RoleGit, Protocol: "git-smart-http"})
	}
	for i := range c.Endpoints {
		endpoint := &c.Endpoints[i]
		endpoint.Authentication.AnonymousAccess = "operation_dependent"
		delivery := "authorization_header"
		if endpoint.Protocol == "graphql-transport-ws" {
			delivery = "connection_init_authorization"
		}
		for _, provider := range c.Providers {
			switch provider.Kind {
			case "simple":
				if endpoint.Protocol != "graphql-transport-ws" {
					endpoint.Authentication.Credentials = append(endpoint.Authentication.Credentials, DiscoveryCredential{
						ProviderID: provider.ID, Scheme: "basic", Deliveries: []string{delivery},
					})
				}
				if endpoint.Role == discovery.RoleAdmin {
					endpoint.Authentication.Credentials = append(endpoint.Authentication.Credentials, DiscoveryCredential{
						ProviderID: provider.ID, Scheme: "bearer", Deliveries: []string{delivery},
					})
				}
			case "oidc":
				// Bind only profiles with explicit audience and grant evidence.
				var profiles []string
				for _, profile := range provider.Profiles {
					if profile.ResourceTarget == nil || profile.ResourceTarget.Parameter != "resource" ||
						audience == "" || profile.ResourceTarget.Value != audience || len(profile.ResourceTarget.Grants) == 0 {
						continue
					}
					complete := len(profile.Flows) > 0
					for _, flow := range profile.Flows {
						grant := "authorization_code"
						if flow == "device_authorization" {
							grant = "urn:ietf:params:oauth:grant-type:device_code"
						}
						complete = complete && slices.Contains(profile.ResourceTarget.Grants, grant)
					}
					if complete {
						profiles = append(profiles, profile.ID)
					}
				}
				if len(profiles) != 0 {
					endpoint.Authentication.Credentials = append(endpoint.Authentication.Credentials, DiscoveryCredential{
						ProviderID: provider.ID, Scheme: "bearer", Deliveries: []string{delivery},
						ClientProfileIDs: profiles, AcceptedAudiences: []string{audience},
					})
				}
			}
		}
	}
	return c
}

// Publication combines configured public fields with implementation-owned capabilities.
func (c DiscoveryConfig) Publication(advertised AdvertisedEndpoints, authChain []string, registered discovery.Registry, verifier ...OIDCConfig) (discovery.Config, error) {
	return c.PublicationForRoles(advertised, authChain, registered, DefaultRoles(), verifier...)
}

// PublicationForRoles publishes only endpoints owned by enabled runtime roles.
func (c DiscoveryConfig) PublicationForRoles(advertised AdvertisedEndpoints, authChain []string, registered discovery.Registry, roles []string, verifier ...OIDCConfig) (discovery.Config, error) {
	if roles == nil {
		roles = DefaultRoles()
	}
	authChain = EffectiveAuthNChain(authChain)
	var oidc OIDCConfig
	if len(verifier) > 0 {
		oidc = verifier[0]
	}
	expectedAudience := oidc.Audience
	if expectedAudience == "" {
		expectedAudience = oidc.ClientID
	}
	d := discovery.Config{
		Enabled: c.Enabled, ProfileID: c.ProfileID,
		RequiredFeatures: c.RequiredFeatures, Features: []string{"discovery@1"},
		AllowedOrigins: c.AllowedOrigins, AllowLocalHTTP: c.AllowLocalHTTP,
		MaxAge: int(c.MaxAge / time.Second), RatePerSecond: c.RatePerSecond, Burst: c.Burst, MaxConcurrent: c.MaxConcurrent,
		Registered: registered,
	}
	for _, provider := range c.Providers {
		for _, profile := range provider.Profiles {
			if profile.LegacyCallback != nil {
				return d, fmt.Errorf("api.discovery.providers[].profiles[].callback is unsupported; configure callbacks[]")
			}
		}
	}
	if !c.Enabled {
		return d, nil
	}
	if !slices.Contains(authChain, "oidc") {
		for _, provider := range c.Providers {
			if len(provider.Profiles) > 0 {
				return d, fmt.Errorf("api.discovery OIDC settings require an enabled OIDC verifier")
			}
		}
	}
	c = c.DerivedForRoles(advertised, authChain, oidc, roles)
	if c.MaxAge < 0 || c.MaxAge > time.Minute || c.MaxAge > 0 && c.MaxAge%time.Second != 0 {
		return d, fmt.Errorf("api.discovery.max_age must be a whole-second duration in [1s,60s]")
	}
	if err := advertised.Validate(); err != nil {
		return d, err
	}
	disclosed := advertised.Disclosed()
	if !slices.Contains(roles, RoleAdmin) {
		delete(disclosed, "admin")
	}
	if !slices.Contains(roles, RoleSmartHTTP) {
		delete(disclosed, "git_http")
	}
	// Storefront's current route is deliberately unavailable, so it remains
	// private even when its role and advertised disclosure are configured.
	delete(disclosed, "storefront")
	d.Disclosure = discovery.Disclosure{Admin: disclosed["admin"], Git: disclosed["git_http"]}
	for _, entry := range []struct {
		endpoint AdvertisedEndpoint
		enabled  bool
	}{
		{advertised.Admin, slices.Contains(roles, RoleAdmin)},
		{advertised.GitHTTP, slices.Contains(roles, RoleSmartHTTP)},
		{advertised.Storefront, false},
	} {
		if !entry.enabled || !entry.endpoint.Disclose {
			if entry.endpoint.URI != "" {
				d.Disclosure.Undisclosed = append(d.Disclosure.Undisclosed, entry.endpoint.URI)
			}
		}
	}
	if len(c.Providers) > 16 {
		return d, fmt.Errorf("api.discovery supports at most 16 providers")
	}
	for providerIndex, p := range c.Providers {
		kind := p.Kind
		if err := validateDiscoveryEnum(fmt.Sprintf("api.discovery.providers[%d].kind", providerIndex), kind, "simple", "oidc"); err != nil {
			return d, err
		}
		entry := discovery.Provider{ID: p.ID, DisplayName: p.DisplayName, Kind: kind}
		switch kind {
		case "simple":
			if !slices.Contains(authChain, "simple") || len(p.Profiles) != 0 {
				return d, fmt.Errorf("api.discovery simple provider is not in the configured authentication chain or has OIDC settings")
			}
		case "oidc":
			issuer, issuerErr := url.Parse(oidc.IssuerURI)
			if !slices.Contains(authChain, "oidc") || issuerErr != nil || issuer.Hostname() == "" || expectedAudience == "" {
				return d, fmt.Errorf("api.discovery OIDC provider requires an enabled verifier with a valid issuer host")
			}
			entry.MetadataSource = &discovery.MetadataSource{
				ID: p.ID, DiscoveryURI: oidcDiscoveryURI(oidc.IssuerURI), IssuerURI: oidc.IssuerURI,
				ExpectedAudience: expectedAudience, ApprovedHosts: []string{issuer.Hostname()}, AllowLocalHTTP: c.AllowLocalHTTP,
			}
			for profileIndex, profile := range p.Profiles {
				profilePath := fmt.Sprintf("api.discovery.providers[%d].profiles[%d].", providerIndex, profileIndex)
				for _, value := range []struct {
					field   string
					value   string
					allowed []string
				}{
					{"application_kind", profile.ApplicationKind, []string{"native", "browser", "confidential"}},
					{"bootstrap_method", profile.BootstrapMethod, []string{"pre_registered"}},
				} {
					if err := validateDiscoveryEnum(profilePath+value.field, value.value, value.allowed...); err != nil {
						return d, err
					}
				}
				if profile.TokenEndpointAuthMethod != "" {
					if err := validateDiscoveryEnum(profilePath+"token_endpoint_auth_method", profile.TokenEndpointAuthMethod,
						"none", "client_secret_basic", "private_key_jwt"); err != nil {
						return d, err
					}
				}
				for flowIndex, flow := range profile.Flows {
					field := fmt.Sprintf("%sflows[%d]", profilePath, flowIndex)
					if err := validateDiscoveryEnum(field, flow, "authorization_code_pkce", "device_authorization"); err != nil {
						return d, err
					}
				}
				for callbackIndex, callback := range profile.Callbacks {
					field := fmt.Sprintf("%scallbacks[%d].kind", profilePath, callbackIndex)
					if err := validateDiscoveryEnum(field, callback.Kind, "loopback", "https"); err != nil {
						return d, err
					}
				}
				if len(profile.Callbacks) > 16 {
					return d, fmt.Errorf("api.discovery OIDC client profile supports at most 16 callbacks")
				}
				clientProfile := discovery.ClientProfile{
					ID: profile.ID, ApplicationKind: profile.ApplicationKind,
					Bootstrap: discovery.ClientBootstrap{Method: profile.BootstrapMethod, ClientID: profile.ClientID},
					Scopes:    slices.Clone(profile.Scopes), TokenEndpointAuthMethod: profile.TokenEndpointAuthMethod,
					Flows: []discovery.FlowDescriptor{}, ConfiguredFlows: slices.Clone(profile.Flows),
				}
				for _, callback := range profile.Callbacks {
					clientProfile.Callbacks = append(clientProfile.Callbacks, discovery.CallbackConstraints{
						Kind: callback.Kind, URI: callback.URI, Host: callback.Host,
						Path: callback.Path, DynamicPort: callback.DynamicPort,
					})
				}
				if profile.ResourceTarget != nil {
					clientProfile.ResourceTarget = &discovery.ResourceTarget{
						Parameter: profile.ResourceTarget.Parameter, Value: profile.ResourceTarget.Value,
						Grants: slices.Clone(profile.ResourceTarget.Grants),
					}
				}
				entry.ClientProfiles = append(entry.ClientProfiles, clientProfile)
			}
		default:
			return d, fmt.Errorf("api.discovery provider is not supported")
		}
		if kind == "simple" && slices.Contains(authChain, "anonymous") {
			for _, endpoint := range c.Endpoints {
				if endpoint.Role == discovery.RoleAdmin && endpoint.Protocol == "graphql-over-http" {
					entry.Login = &discovery.PasswordLogin{Method: "password", EndpointID: endpoint.ID, Operation: "login"}
					break
				}
			}
		}
		d.Providers = append(d.Providers, entry)
	}
	for _, e := range c.Endpoints {
		uri, uriTemplate, err := endpointURI(e, advertised)
		if err != nil {
			return d, err
		}
		if uri == "" && uriTemplate == "" {
			continue
		}
		entry := discovery.Endpoint{ID: e.ID, Role: e.Role, Protocol: e.Protocol, URI: uri,
			URITemplate:    uriTemplate,
			Authentication: discovery.EndpointAuthentication{AnonymousAccess: e.Authentication.AnonymousAccess}}
		if uriTemplate != "" {
			entry.Variables = []string{"namespace", "repository"}
		}
		for _, b := range e.Authentication.Credentials {
			entry.Authentication.Credentials = append(entry.Authentication.Credentials, discovery.Credential{
				ProviderID: b.ProviderID, Scheme: b.Scheme, Deliveries: slices.Clone(b.Deliveries),
				ClientProfileIDs: slices.Clone(b.ClientProfileIDs), AcceptedAudiences: slices.Clone(b.AcceptedAudiences),
			})
		}
		d.Endpoints = append(d.Endpoints, entry)
	}
	return d, nil
}

func validateDiscoveryEnum(field, value string, allowed ...string) error {
	if slices.Contains(allowed, value) {
		return nil
	}
	return fmt.Errorf("%s must be one of [%s] in lowercase (got %q)", field, strings.Join(allowed, ", "), value)
}

func oidcDiscoveryURI(issuerURI string) string {
	return strings.TrimRight(issuerURI, "/") + "/.well-known/openid-configuration"
}

func endpointURI(endpoint DiscoveryEndpoint, advertised AdvertisedEndpoints) (string, string, error) {
	switch endpoint.Role {
	case discovery.RoleAdmin:
		switch endpoint.Protocol {
		case "graphql-over-http":
			return advertised.Admin.URI, "", nil
		case "graphql-transport-ws":
			uri, err := websocketURI(advertised.Admin.URI)
			return uri, "", err
		default:
			return "", "", fmt.Errorf("invalid Admin discovery protocol")
		}
	case discovery.RoleGit:
		if endpoint.Protocol != "git-smart-http" {
			return "", "", fmt.Errorf("invalid Git discovery protocol")
		}
		base := strings.TrimRight(advertised.GitHTTP.URI, "/")
		if base == "" {
			return "", "", nil
		}
		return "", base + "/{namespace}/{repository}", nil
	case discovery.RoleStorefront:
		return "", "", fmt.Errorf("storefront discovery publication is unsupported")
	default:
		return "", "", fmt.Errorf("unknown discovery endpoint role")
	}
}

func websocketURI(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid advertised Admin URI")
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	default:
		return "", fmt.Errorf("advertised Admin URI must use HTTP or HTTPS for WebSocket publication")
	}
	return parsed.String(), nil
}
