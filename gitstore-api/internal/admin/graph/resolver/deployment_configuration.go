// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
)

type ConfigurationFeature string

const (
	ConfigurationFeatureAdmin           ConfigurationFeature = "admin"
	ConfigurationFeatureOIDCBridge      ConfigurationFeature = "oidc-bridge"
	ConfigurationFeatureRecommendations ConfigurationFeature = "recommendations"
	ConfigurationFeatureHooks           ConfigurationFeature = "hooks"
	ConfigurationFeatureSearch          ConfigurationFeature = "search"
)

type OptionalFeatureObservation struct {
	Feature ConfigurationFeature
	Enabled bool
}

// ConfigurationObservation contains redacted presence and availability flags.
type ConfigurationObservation struct {
	DiscoveryEnabled, DiscoveryProfilePresent, DiscoveryValid    bool
	AdminDisclosed, AdminAddressPresent                          bool
	GitDisclosed, GitAddressPresent                              bool
	StorefrontDisclosed, StorefrontAddressPresent                bool
	NotificationEnabled, NotificationSenderPresent               bool
	NotificationTransportPresent, NotificationCredentialsPresent bool
	OptionalFeatures                                             []OptionalFeatureObservation
}

var configurationObservationSlots = make(chan struct{}, 1)

var configurationFeatureKeys = map[ConfigurationFeature]string{
	ConfigurationFeatureAdmin:           "api.optional.admin",
	ConfigurationFeatureOIDCBridge:      "api.optional.oidc_bridge",
	ConfigurationFeatureRecommendations: "api.optional.recommendations",
	ConfigurationFeatureHooks:           "api.optional.hooks",
	ConfigurationFeatureSearch:          "api.optional.search",
}

func (r *Resolver) DeploymentConfiguration(ctx context.Context) (*model.DeploymentConfiguration, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	principal := auth.PrincipalFromContext(ctx)
	if !auth.ValidTrustedPrincipal(principal) || principal.Subject == "anon" || principal.AuthMethod == "none" || principal.AuthMethod == "serviceaccount-assertion" ||
		(!principal.ExpiresAt.IsZero() && !r.clock.Now().Before(principal.ExpiresAt)) {
		return nil, reviewForbidden()
	}
	if r.registry == nil {
		return nil, rbacUnavailableError()
	}
	provider := r.registry.AuthZ()
	if provider == nil {
		return nil, rbacUnavailableError()
	}
	authorizationCtx, authorizationCancel := context.WithTimeout(ctx, 2*time.Second)
	defer authorizationCancel()
	type authorizationResult struct {
		decision auth.Decision
		err      error
	}
	result, available := boundedDiagnosticsCall(authorizationCtx, diagnosticsAuthorizationSlots, func() authorizationResult {
		decision, err := provider.Authorize(authorizationCtx, principal, auth.ActionDeploymentConfigurationRead, auth.ResourceContext{Kind: "deployment"})
		return authorizationResult{decision, err}
	})
	if !available {
		return nil, rbacUnavailableError()
	}
	if result.err != nil {
		return nil, diagnosticsAuthorizationError(result.err)
	}
	if result.decision.Outcome != auth.OutcomeAllow || (!principal.ExpiresAt.IsZero() && !r.clock.Now().Before(principal.ExpiresAt)) {
		return nil, reviewForbidden()
	}

	entries := make([]*model.DeploymentConfigurationEntry, 0, 8)
	status := model.ConditionStatusTrue
	add := func(key string, enabled bool, fields ...string) {
		state := model.DeploymentConfigurationStateConfigured
		if !enabled {
			state = model.DeploymentConfigurationStateDisabled
			fields = nil
		} else if len(fields) > 0 {
			state = model.DeploymentConfigurationStateMissing
			status = model.ConditionStatusFalse
		}
		if fields == nil {
			fields = []string{}
		}
		entries = append(entries, &model.DeploymentConfigurationEntry{Key: key, State: state, MissingFields: fields})
	}
	missing := func(present bool, field string) []string {
		if !present {
			return []string{field}
		}
		return nil
	}
	add("api.authentication", true, missing(r.registry.AuthN() != nil, "provider.chain")...)
	add("api.authorization", true, missing(r.registry.AuthZ() != nil, "provider")...)
	add("api.userdir", true, missing(r.registry.UserDir() != nil, "provider")...)
	if r.configurationObservation == nil {
		if status == model.ConditionStatusTrue {
			status = model.ConditionStatusUnknown
		}
	} else {
		observation, ok := waitBoundedDiagnosticsCall(ctx, configurationObservationSlots, r.configurationObservation)
		if !ok {
			if status == model.ConditionStatusTrue {
				status = model.ConditionStatusUnknown
			}
		} else {
			if observation.DiscoveryValid {
				add("api.discovery", observation.DiscoveryEnabled, missing(observation.DiscoveryProfilePresent, "profile_id")...)
			} else if status != model.ConditionStatusFalse {
				status = model.ConditionStatusUnknown
			}
			add("api.advertised.admin", observation.AdminDisclosed, missing(observation.AdminAddressPresent, "uri")...)
			add("api.advertised.git_http", observation.GitDisclosed, missing(observation.GitAddressPresent, "uri")...)
			add("api.advertised.storefront", observation.StorefrontDisclosed, missing(observation.StorefrontAddressPresent, "uri")...)
			var fields []string
			if !observation.NotificationSenderPresent {
				fields = append(fields, "simple.sender")
			}
			if !observation.NotificationTransportPresent {
				fields = append(fields, "simple.smtp_uri")
			}
			add("api.notification", observation.NotificationEnabled, fields...)
			if observation.NotificationEnabled && !observation.NotificationCredentialsPresent {
				entries[len(entries)-1].State = model.DeploymentConfigurationStateMissing
				status = model.ConditionStatusFalse
			}
			seenFeatures := make(map[string]bool, len(configurationFeatureKeys))
			if observation.DiscoveryValid {
				for _, feature := range observation.OptionalFeatures {
					key, allowed := configurationFeatureKeys[feature.Feature]
					if !allowed || seenFeatures[key] || len(entries) >= 32 {
						continue
					}
					seenFeatures[key] = true
					add(key, feature.Enabled)
				}
			}
		}
	}
	reason, message := "Configured", "Reported configuration is complete."
	if status == model.ConditionStatusFalse {
		reason, message = "MissingConfiguration", "Required configuration is missing."
	} else if status == model.ConditionStatusUnknown {
		reason, message = "ObservationUnavailable", "Configuration state could not be established."
	}
	r.diagnosticsMu.Lock()
	if r.configurationCondition.at.IsZero() || r.configurationCondition.status != status {
		r.configurationCondition = diagnosticObservation{status: status, at: r.clock.Now().UTC()}
	}
	transition := r.configurationCondition.at
	r.diagnosticsMu.Unlock()
	condition := &model.Condition{Type: "Configured", Status: status, Reason: &reason, Message: &message, LastTransitionTime: transition}
	return &model.DeploymentConfiguration{
		APIVersion: deploymentDiagnosticsAPIVersion, Kind: "DeploymentConfiguration",
		Status: &model.DeploymentConfigurationStatus{Conditions: []*model.Condition{condition}, Resolved: &model.DeploymentConfigurationResolved{Entries: entries}},
	}, nil
}
