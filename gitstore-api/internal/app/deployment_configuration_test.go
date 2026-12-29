// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/stretchr/testify/require"
)

func TestDeploymentConfigurationObservationReloadAndRedaction(t *testing.T) {
	runtime := &discoveryRuntime{
		settings: config.DiscoveryConfig{Enabled: true, ProfileID: "private-profile"},
		advertised: config.AdvertisedEndpoints{
			Admin: config.AdvertisedEndpoint{Disclose: true, URI: "https://private.example/admin/graphql"},
		},
	}
	notification := config.NotificationConfig{
		Provider: "simple",
		Simple: config.SimpleNotificationConfig{
			APIKey: "private-secret", SMTPURI: "smtp://private-mail:25", Sender: "private@example.test",
		},
	}
	first := deploymentConfigurationObservation(runtime, notification)
	require.True(t, first.DiscoveryEnabled)
	require.True(t, first.DiscoveryProfilePresent)
	require.True(t, first.DiscoveryValid)
	require.True(t, first.AdminAddressPresent)
	require.True(t, first.NotificationCredentialsPresent)
	encoded, err := json.Marshal(first)
	require.NoError(t, err)
	for _, private := range []string{"private-profile", "private.example", "private-secret", "private-mail", "private@example.test"} {
		require.NotContains(t, string(encoded), private)
	}
	runtime.mu.Lock()
	runtime.settings = config.DiscoveryConfig{Enabled: true}
	runtime.err = errors.New("private reload failure")
	runtime.mu.Unlock()
	second := deploymentConfigurationObservation(runtime, notification)
	require.True(t, second.DiscoveryEnabled)
	require.False(t, second.DiscoveryProfilePresent)
	require.False(t, second.DiscoveryValid)
	runtime.mu.Lock()
	runtime.settings = config.DiscoveryConfig{}
	runtime.mu.Unlock()
	third := deploymentConfigurationObservation(runtime, notification)
	require.False(t, third.DiscoveryEnabled)
	require.False(t, third.DiscoveryValid)
}

func TestDeploymentConfigurationObservationUsesRegisteredOptionalFeatures(t *testing.T) {
	runtime := &discoveryRuntime{
		settings: config.DiscoveryConfig{
			Enabled: true,
			Extensions: []config.DiscoveryExtension{
				{ID: "admin", Version: "1.0.0", Enabled: true},
				{ID: "hooks", Version: "1.0.0", Enabled: false},
				{ID: "private-internal-feature", Version: "1.0.0", Enabled: true},
			},
			Search: []config.DiscoverySearch{{Kind: "AdmissionReport", SupportedTerms: []string{"name"}}},
		},
		registered: discovery.Registry{
			Extensions: []discovery.Extension{
				{ID: "admin", Version: "1.0.0", Enabled: true},
				{ID: "hooks", Version: "1.0.0", Enabled: true},
				{ID: "oidc-bridge", Version: "1.0.0", Enabled: true},
				{ID: "private-internal-feature", Version: "1.0.0", Enabled: true},
			},
			Search: []discovery.Search{{Kind: "AdmissionReport", SupportedTerms: []string{"name"}}},
		},
	}

	observation := deploymentConfigurationObservation(runtime, config.NotificationConfig{})
	features := make(map[resolver.ConfigurationFeature]bool)
	for _, feature := range observation.OptionalFeatures {
		features[feature.Feature] = feature.Enabled
	}
	require.Equal(t, map[resolver.ConfigurationFeature]bool{
		resolver.ConfigurationFeatureAdmin:      true,
		resolver.ConfigurationFeatureHooks:      false,
		resolver.ConfigurationFeatureOIDCBridge: false,
		resolver.ConfigurationFeatureSearch:     true,
	}, features)
}
