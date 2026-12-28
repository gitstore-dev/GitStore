// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"errors"
	"fmt"
	"slices"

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
	MaxAge           int                  `mapstructure:"max_age"`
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
	URL            string                          `mapstructure:"url"`
	URLTemplate    string                          `mapstructure:"url_template"`
	Variables      []string                        `mapstructure:"variables"`
	Authentication DiscoveryEndpointAuthentication `mapstructure:"authentication"`
}

type DiscoveryEndpointAuthentication struct {
	AnonymousAccess string                `mapstructure:"anonymous_access"`
	Credentials     []DiscoveryCredential `mapstructure:"credentials"`
}

type DiscoveryCredential struct {
	ProviderID       string   `mapstructure:"provider_id"`
	Scheme           string   `mapstructure:"scheme"`
	Deliveries       []string `mapstructure:"deliveries"`
	ClientProfileIDs []string `mapstructure:"client_profile_ids"`
}

type DiscoveryProvider struct {
	ID          string                  `mapstructure:"id"`
	DisplayName string                  `mapstructure:"display_name"`
	Kind        string                  `mapstructure:"kind"`
	Login       *DiscoveryPasswordLogin `mapstructure:"login"`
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
func (c DiscoveryConfig) Publication(advertised AdvertisedEndpoints, authChain []string, registered discovery.Registry) (discovery.Config, error) {
	authChain = EffectiveAuthNChain(authChain)
	d := discovery.Config{
		Enabled: c.Enabled, ProfileID: c.ProfileID,
		RequiredFeatures: c.RequiredFeatures, Features: []string{"discovery@1"},
		AllowedOrigins: c.AllowedOrigins, AllowLocalHTTP: c.AllowLocalHTTP,
		MaxAge: c.MaxAge, RatePerSecond: c.RatePerSecond, Burst: c.Burst, MaxConcurrent: c.MaxConcurrent,
		Registered: registered,
	}
	if !c.Enabled {
		return d, nil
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
	if len(c.Providers) > 1 {
		return d, fmt.Errorf("api.discovery supports at most one static-users provider")
	}
	for _, p := range c.Providers {
		if p.Kind != "STATIC_USERS" || !slices.Contains(authChain, "simple") {
			return d, fmt.Errorf("api.discovery provider is not in the configured authentication chain")
		}
		entry := discovery.Provider{ID: p.ID, DisplayName: p.DisplayName, Kind: p.Kind}
		if p.Login != nil {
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
				loginEndpoint.Authentication.AnonymousAccess != "OPERATION_DEPENDENT" {
				return d, fmt.Errorf("api.discovery password login requires an anonymously reachable Admin GraphQL endpoint")
			}
			entry.Login = &discovery.PasswordLogin{Method: p.Login.Method, EndpointID: p.Login.EndpointID, Operation: p.Login.Operation}
		}
		d.Providers = append(d.Providers, entry)
	}
	for _, e := range c.Endpoints {
		entry := discovery.Endpoint{ID: e.ID, Role: e.Role, Protocol: e.Protocol, URL: e.URL,
			URLTemplate: e.URLTemplate, Variables: e.Variables,
			Authentication: discovery.EndpointAuthentication{AnonymousAccess: e.Authentication.AnonymousAccess}}
		for _, b := range e.Authentication.Credentials {
			entry.Authentication.Credentials = append(entry.Authentication.Credentials, discovery.Credential{
				ProviderID: b.ProviderID, Scheme: b.Scheme, Deliveries: b.Deliveries, ClientProfileIDs: b.ClientProfileIDs,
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
