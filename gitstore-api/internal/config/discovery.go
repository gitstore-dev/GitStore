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
	Endpoints        []DiscoveryEndpoint  `mapstructure:"endpoints"`
	Providers        []DiscoveryProvider  `mapstructure:"providers"`
	Extensions       []DiscoveryExtension `mapstructure:"extensions"`
	Search           []DiscoverySearch    `mapstructure:"search"`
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
	ID            string                   `mapstructure:"id"`
	DisplayName   string                   `mapstructure:"display_name"`
	Kind          string                   `mapstructure:"kind"`
	Login         *DiscoveryPasswordLogin  `mapstructure:"login"`
	ApprovedHosts []string                 `mapstructure:"approved_hosts"`
	Profiles      []DiscoveryClientProfile `mapstructure:"profiles"`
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
	LegacyCallback          *DiscoveryCallbackConstraints  `mapstructure:"callback"`
	ResourceTarget          *DiscoveryResourceTarget       `mapstructure:"resource_target"`
	Flows                   []string                       `mapstructure:"flows"`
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

type DiscoveryPasswordLogin struct {
	Method     string `mapstructure:"method"`
	EndpointID string `mapstructure:"endpoint_id"`
	Operation  string `mapstructure:"operation"`
}

type DiscoveryExtension struct {
	ID      string `mapstructure:"id"`
	Version string `mapstructure:"version"`
	Enabled bool   `mapstructure:"enabled"`
}

type DiscoverySearch struct {
	Kind           string   `mapstructure:"kind"`
	SupportedTerms []string `mapstructure:"supported_terms"`
}

// Publication converts only explicitly configured public fields. The local
// capability floor is compiled in rather than supplied by an operator.
func (c DiscoveryConfig) Publication(advertised AdvertisedEndpoints, authChain []string, registered discovery.Registry, verifier ...OIDCConfig) (discovery.Config, error) {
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
	if c.MaxAge < 0 || c.MaxAge > time.Minute || c.MaxAge > 0 && c.MaxAge%time.Second != 0 {
		return d, fmt.Errorf("api.discovery.max_age must be a whole-second duration in [1s,60s]")
	}
	if err := advertised.Validate(); err != nil {
		return d, err
	}
	disclosed := advertised.Disclosed()
	d.Disclosure = discovery.Disclosure{Admin: disclosed["admin"], Git: disclosed["git_http"], Storefront: disclosed["storefront"]}
	for _, endpoint := range []AdvertisedEndpoint{advertised.Admin, advertised.GitHTTP, advertised.Storefront} {
		if !endpoint.Disclose && endpoint.URI != "" {
			d.Disclosure.Undisclosed = append(d.Disclosure.Undisclosed, endpoint.URI)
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
		entry := discovery.Provider{ID: p.ID, DisplayName: p.DisplayName, Kind: contractEnum(kind)}
		switch kind {
		case "simple":
			if !slices.Contains(authChain, "simple") || len(p.ApprovedHosts) != 0 || len(p.Profiles) != 0 {
				return d, fmt.Errorf("api.discovery simple provider is not in the configured authentication chain or has OIDC settings")
			}
		case "oidc":
			if !slices.Contains(authChain, "oidc") || oidc.IssuerURI == "" || expectedAudience == "" ||
				len(p.ApprovedHosts) == 0 || len(p.Profiles) == 0 {
				return d, fmt.Errorf("api.discovery OIDC provider requires an enabled verifier and an approved profile")
			}
			entry.MetadataSource = &discovery.MetadataSource{
				ID: p.ID, DiscoveryURI: oidcDiscoveryURI(oidc.IssuerURI), IssuerURI: oidc.IssuerURI,
				ExpectedAudience: expectedAudience, ApprovedHosts: slices.Clone(p.ApprovedHosts), AllowLocalHTTP: c.AllowLocalHTTP,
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
					{"token_endpoint_auth_method", profile.TokenEndpointAuthMethod, []string{"none", "client_secret_basic", "private_key_jwt"}},
				} {
					if err := validateDiscoveryEnum(profilePath+value.field, value.value, value.allowed...); err != nil {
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
					ID: profile.ID, ApplicationKind: contractEnum(profile.ApplicationKind),
					Bootstrap: discovery.ClientBootstrap{Method: contractEnum(profile.BootstrapMethod), ClientID: profile.ClientID},
					Scopes:    slices.Clone(profile.Scopes), TokenEndpointAuthMethod: profile.TokenEndpointAuthMethod,
					Flows: []discovery.FlowDescriptor{}, ConfiguredFlows: contractEnums(profile.Flows),
				}
				for _, callback := range profile.Callbacks {
					clientProfile.Callbacks = append(clientProfile.Callbacks, discovery.CallbackConstraints{
						Kind: contractEnum(callback.Kind), URI: callback.URI, Host: callback.Host,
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
		if p.Login != nil {
			if kind != "simple" {
				return d, fmt.Errorf("api.discovery OIDC provider cannot use the password login descriptor")
			}
			if p.Login.Method != "password" || p.Login.Operation != "login" {
				return d, fmt.Errorf("api.discovery password login must use password and login")
			}
			if !slices.Contains(authChain, "anonymous") {
				return d, fmt.Errorf("api.discovery password login requires anonymous GraphQL access")
			}
			var loginEndpoint *DiscoveryEndpoint
			for i := range c.Endpoints {
				if c.Endpoints[i].ID == p.Login.EndpointID {
					loginEndpoint = &c.Endpoints[i]
					break
				}
			}
			if loginEndpoint == nil || loginEndpoint.Role != discovery.RoleAdmin ||
				loginEndpoint.Protocol != "graphql-over-http" ||
				loginEndpoint.Authentication.AnonymousAccess != "operation_dependent" {
				return d, fmt.Errorf("api.discovery password login requires an anonymously reachable Admin GraphQL endpoint")
			}
			if advertised.Admin.URI != "" {
				entry.Login = &discovery.PasswordLogin{Method: contractEnum(p.Login.Method), EndpointID: p.Login.EndpointID, Operation: p.Login.Operation}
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
			Authentication: discovery.EndpointAuthentication{AnonymousAccess: contractEnum(e.Authentication.AnonymousAccess)}}
		if uriTemplate != "" {
			entry.Variables = []string{"namespace", "repository"}
		}
		for _, b := range e.Authentication.Credentials {
			entry.Authentication.Credentials = append(entry.Authentication.Credentials, discovery.Credential{
				ProviderID: b.ProviderID, Scheme: contractEnum(b.Scheme), Deliveries: contractEnums(b.Deliveries),
				ClientProfileIDs: slices.Clone(b.ClientProfileIDs), AcceptedAudiences: slices.Clone(b.AcceptedAudiences),
			})
		}
		d.Endpoints = append(d.Endpoints, entry)
	}
	for _, extension := range c.Extensions {
		d.Extensions = append(d.Extensions, discovery.Extension{ID: extension.ID, Version: extension.Version, Enabled: extension.Enabled})
	}
	for _, search := range c.Search {
		d.Search = append(d.Search, discovery.Search{Kind: search.Kind, SupportedTerms: search.SupportedTerms})
	}
	return d, nil
}

func validateDiscoveryEnum(field, value string, allowed ...string) error {
	if slices.Contains(allowed, value) {
		return nil
	}
	return fmt.Errorf("%s must be one of [%s] in lowercase (got %q)", field, strings.Join(allowed, ", "), value)
}

func contractEnum(value string) string {
	if value == "" || value != strings.ToLower(value) {
		return ""
	}
	return strings.ToUpper(value)
}

func contractEnums(values []string) []string {
	result := make([]string, len(values))
	for i, value := range values {
		result[i] = contractEnum(value)
	}
	return result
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
