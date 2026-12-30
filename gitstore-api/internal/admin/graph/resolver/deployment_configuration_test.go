// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/rbaclocal"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/userdirnone"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

func TestDeploymentConfigurationCanonicalGrants(t *testing.T) {
	action, found := auth.LookupAction("deployment.configuration.read")
	require.True(t, found)
	require.Equal(t, auth.ActionDefinition{Action: "deployment.configuration.read", Kind: "deployment", Scope: "cluster", Resource: "deployment/configuration", Verb: "read"}, action)
	for _, grant := range []struct {
		resources, verbs []string
		want             bool
	}{
		{[]string{"deployment/configuration"}, []string{"read"}, true},
		{[]string{"*"}, []string{"*"}, true},
		{[]string{"*"}, []string{"read"}, true},
		{[]string{"deployment/diagnostics"}, []string{"read"}, false},
		{[]string{"role"}, []string{"read"}, false},
	} {
		actions, err := rbaclocal.ExpandActions(grant.resources, grant.verbs)
		require.NoError(t, err)
		found := false
		for _, candidate := range actions {
			found = found || candidate.Action == action.Action
		}

		require.Equal(t, grant.want, found)
	}
	_, err := rbaclocal.ExpandActions([]string{"iam"}, []string{"manage"})
	require.ErrorContains(t, err, `unknown resource "iam"`)
}

const configurationQuery = `{ deploymentConfiguration {
	apiVersion kind metadata { name }
	status { observedGeneration lastAppliedRevision conditions { type status reason }
		resolved { entries { key state missingFields } } }
} }`

func TestDeploymentConfigurationObservationAndDenial(t *testing.T) {
	var calls atomic.Int32
	observation := ConfigurationObservation{
		DiscoveryEnabled: true, DiscoveryValid: true,
		AdminDisclosed: true, GitDisclosed: true, GitAddressPresent: true,
		NotificationEnabled: true, NotificationSenderPresent: true,
	}
	configure := func(deps *ResolverDeps) {
		deps.ConfigurationObservation = func() ConfigurationObservation { calls.Add(1); return observation }
	}
	denied := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	result, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, denied, configure), configurationQuery)
	require.Len(t, result.Errors, 1, body)
	require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions["code"])
	require.Zero(t, calls.Load())
	require.NotContains(t, body, "api.discovery")
	require.NotContains(t, body, "secret-denial-detail")

	granted := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}}
	result, body = deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, granted, configure), configurationQuery)
	require.Empty(t, result.Errors, body)
	require.EqualValues(t, 1, calls.Load())
	var output model.DeploymentConfiguration
	require.NoError(t, json.Unmarshal(result.Data["deploymentConfiguration"], &output))
	require.Equal(t, "discovery.gitstore.dev/v1beta1", output.APIVersion)
	require.Nil(t, output.Metadata)
	require.Nil(t, output.Status.ObservedGeneration)
	require.Nil(t, output.Status.LastAppliedRevision)
	require.Equal(t, model.ConditionStatusFalse, output.Status.Conditions[0].Status)
	require.LessOrEqual(t, len(output.Status.Resolved.Entries), 32)
	entries := make(map[string]*model.DeploymentConfigurationEntry)
	for _, entry := range output.Status.Resolved.Entries {
		entries[entry.Key] = entry
	}
	require.Equal(t, model.DeploymentConfigurationStateMissing, entries["api.discovery"].State)
	require.Equal(t, []string{"profile_id"}, entries["api.discovery"].MissingFields)
	require.Equal(t, model.DeploymentConfigurationStateMissing, entries["api.advertised.admin"].State)
	require.Equal(t, model.DeploymentConfigurationStateConfigured, entries["api.advertised.git_http"].State)
	require.Equal(t, model.DeploymentConfigurationStateDisabled, entries["api.advertised.storefront"].State)
	require.Empty(t, entries["api.advertised.storefront"].MissingFields)
	require.Equal(t, []string{"simple.smtp_uri"}, entries["api.notification"].MissingFields)
}

func TestDeploymentConfigurationExpiredAndProviderErrors(t *testing.T) {
	now := time.Now()
	clock := &diagnosticTestClock{}
	clock.set(now)
	var collected atomic.Int32
	for _, test := range []struct {
		name      string
		principal *auth.Principal
		provider  *deploymentDiagnosticsProvider
		expected  error
	}{
		{"anonymous", auth.Anonymous(), &deploymentDiagnosticsProvider{}, reviewForbidden()},
		{"assertion", &auth.Principal{Subject: "alice", AuthMethod: "serviceaccount-assertion"}, &deploymentDiagnosticsProvider{}, reviewForbidden()},
		{"expired", &auth.Principal{Subject: "alice", AuthMethod: "simple", ExpiresAt: now}, &deploymentDiagnosticsProvider{}, reviewForbidden()},
		{"forbidden provider", &auth.Principal{Subject: "alice", AuthMethod: "simple"}, &deploymentDiagnosticsProvider{err: admission.NewError(admission.CodeForbidden, "PRIVATE", "secret")}, reviewForbidden()},
		{"admission error", &auth.Principal{Subject: "alice", AuthMethod: "simple"}, &deploymentDiagnosticsProvider{err: admission.NewError(admission.CodeBadUserInput, "INVALID", "invalid")}, admission.NewError(admission.CodeBadUserInput, "INVALID", "invalid").ToGQLError()},
		{"wrapped admission error", &auth.Principal{Subject: "alice", AuthMethod: "simple"}, &deploymentDiagnosticsProvider{err: &gqlerror.Error{Err: admission.NewError(admission.CodeBadUserInput, "INVALID", "invalid"), Message: "private wrapper"}}, admission.NewError(admission.CodeBadUserInput, "INVALID", "invalid").ToGQLError()},
		{"wrapped forbidden error", &auth.Principal{Subject: "alice", AuthMethod: "simple"}, &deploymentDiagnosticsProvider{err: &gqlerror.Error{Err: admission.NewError(admission.CodeForbidden, "PRIVATE", "secret"), Message: "private wrapper"}}, reviewForbidden()},
		{"expires after auth", &auth.Principal{Subject: "alice", AuthMethod: "simple", ExpiresAt: now.Add(time.Second)}, &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}, onAuthorize: func() { clock.set(now.Add(time.Second)) }}, reviewForbidden()},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock.set(now)
			root := deploymentDiagnosticsRoot(t, test.provider, func(deps *ResolverDeps) {
				deps.Clock = clock
				deps.ConfigurationObservation = func() ConfigurationObservation { collected.Add(1); return ConfigurationObservation{} }
			})
			result, err := root.DeploymentConfiguration(auth.ContextWithPrincipal(context.Background(), test.principal))
			require.Nil(t, result)
			require.Equal(t, test.expected, err)
			require.Zero(t, collected.Load())
		})
	}
}

func TestDeploymentConfigurationSeparateAuthorization(t *testing.T) {
	for _, test := range []struct {
		name    string
		grants  map[string]bool
		allowed bool
	}{
		{"configuration", map[string]bool{"deployment.configuration.read": true}, true},
		{"diagnostics only", map[string]bool{"deployment.diagnostics.read": true}, false},
		{"none", nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &deploymentDiagnosticsProvider{granted: test.grants}
			result, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider), `{ deploymentConfiguration { apiVersion kind metadata { name } status { observedGeneration lastAppliedRevision conditions { type status } resolved { entries { key state missingFields } } } } }`)
			if test.allowed {
				require.Empty(t, result.Errors, body)
				require.Contains(t, body, `"kind":"DeploymentConfiguration"`)
				require.Contains(t, body, `"observedGeneration":null`)
				require.Contains(t, body, `"lastAppliedRevision":null`)
			} else {
				require.Len(t, result.Errors, 1, body)
				require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions["code"])
				require.NotContains(t, result.Errors[0].Extensions, "diagnostics")
				require.JSONEq(t, "null", string(result.Data["deploymentConfiguration"]))
				require.NotContains(t, body, "secret-denial-detail")
			}

		})
	}
}

func TestDeploymentConfigurationWildcardAuthorization(t *testing.T) {
	actions, err := rbaclocal.ExpandActions([]string{"*"}, []string{"*"})
	require.NoError(t, err)
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{}}
	for _, action := range actions {
		provider.granted[action.Action] = true
	}
	result, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider), `{ deploymentConfiguration { kind } }`)
	require.Empty(t, result.Errors, body)
	require.JSONEq(t, `{"kind":"DeploymentConfiguration"}`, string(result.Data["deploymentConfiguration"]))
}

func TestDeploymentConfigurationConditions(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := &diagnosticTestClock{}
	clock.set(now)
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}}
	observation := ConfigurationObservation{DiscoveryValid: true}
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.Clock = clock
		deps.Registry = auth.NewProviderRegistry(auth.NewChainedAuthN(), provider, userdirnone.New())
		deps.ConfigurationObservation = func() ConfigurationObservation { return observation }
	})
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "simple"})
	first, err := root.DeploymentConfiguration(ctx)
	require.NoError(t, err)
	require.Equal(t, model.ConditionStatusTrue, first.Status.Conditions[0].Status)
	clock.set(now.Add(time.Minute))
	same, err := root.DeploymentConfiguration(ctx)
	require.NoError(t, err)
	require.Equal(t, first.Status.Conditions[0].LastTransitionTime, same.Status.Conditions[0].LastTransitionTime)
	observation.DiscoveryEnabled = true
	missing, err := root.DeploymentConfiguration(ctx)
	require.NoError(t, err)
	require.Equal(t, model.ConditionStatusFalse, missing.Status.Conditions[0].Status)
	require.Equal(t, now.Add(time.Minute), missing.Status.Conditions[0].LastTransitionTime)
	observation.DiscoveryProfilePresent = true
	observation.DiscoveryValid = false
	unknown, err := root.DeploymentConfiguration(ctx)
	require.NoError(t, err)
	require.Equal(t, model.ConditionStatusUnknown, unknown.Status.Conditions[0].Status)
	require.Equal(t, "ObservationUnavailable", *unknown.Status.Conditions[0].Reason)

	observation = ConfigurationObservation{
		DiscoveryValid: false,
		OptionalFeatures: []OptionalFeatureObservation{
			{Feature: ConfigurationFeatureSearch, Enabled: false},
		},
	}
	invalidDisabled, err := root.DeploymentConfiguration(ctx)
	require.NoError(t, err)
	require.Equal(t, model.ConditionStatusUnknown, invalidDisabled.Status.Conditions[0].Status)
	require.Equal(t, "ObservationUnavailable", *invalidDisabled.Status.Conditions[0].Reason)
	var discoveryEntry *model.DeploymentConfigurationEntry
	for _, entry := range invalidDisabled.Status.Resolved.Entries {
		if entry.Key == "api.discovery" {
			discoveryEntry = entry
			break
		}
	}
	require.Nil(t, discoveryEntry)
	for _, entry := range invalidDisabled.Status.Resolved.Entries {
		require.NotEqual(t, "api.optional.search", entry.Key)
	}
}

func TestDeploymentConfigurationConcurrentObservationsWaitForAvailableSlot(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}}
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.Registry = auth.NewProviderRegistry(auth.NewChainedAuthN(), provider, userdirnone.New())
		deps.ConfigurationObservation = func() ConfigurationObservation {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return ConfigurationObservation{DiscoveryValid: true}
		}
	})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	ctx, cancel := context.WithTimeout(auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "simple"}), time.Second)
	defer cancel()
	type response struct {
		result *model.DeploymentConfiguration
		err    error
	}
	first := make(chan response, 1)
	second := make(chan response, 1)
	go func() { result, err := root.DeploymentConfiguration(ctx); first <- response{result, err} }()
	<-started
	go func() { result, err := root.DeploymentConfiguration(ctx); second <- response{result, err} }()
	select {
	case result := <-second:
		t.Fatalf("second observation returned before the first finished: %#v", result)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	for _, ch := range []chan response{first, second} {
		result := <-ch
		require.NoError(t, result.err)
		require.Equal(t, model.ConditionStatusTrue, result.result.Status.Conditions[0].Status)
	}
	require.EqualValues(t, 2, calls.Load())
}

func TestDeploymentConfigurationReportsAllowlistedOptionalFeatures(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}}
	result, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider, func(deps *ResolverDeps) {
		deps.ConfigurationObservation = func() ConfigurationObservation {
			return ConfigurationObservation{DiscoveryValid: true, OptionalFeatures: []OptionalFeatureObservation{
				{Feature: ConfigurationFeatureHooks, Enabled: true},
				{Feature: ConfigurationFeatureSearch, Enabled: false},
				{Feature: ConfigurationFeature("private-internal-feature"), Enabled: true},
			}}
		}
	}), configurationQuery)
	require.Empty(t, result.Errors, body)
	var output model.DeploymentConfiguration
	require.NoError(t, json.Unmarshal(result.Data["deploymentConfiguration"], &output))
	entries := make(map[string]*model.DeploymentConfigurationEntry)
	for _, entry := range output.Status.Resolved.Entries {
		entries[entry.Key] = entry
	}
	require.Equal(t, model.DeploymentConfigurationStateConfigured, entries["api.optional.hooks"].State)
	require.Equal(t, model.DeploymentConfigurationStateDisabled, entries["api.optional.search"].State)
	require.NotContains(t, entries, "api.optional.private-internal-feature")
}

func TestDeploymentConfigurationCollectionHonorsDeadline(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}}
	started, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.Registry = auth.NewProviderRegistry(auth.NewChainedAuthN(), provider, userdirnone.New())
		deps.ConfigurationObservation = func() ConfigurationObservation {
			close(started)
			<-release
			close(exited)
			return ConfigurationObservation{}
		}
	})
	t.Cleanup(func() {
		close(release)
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Error("collector did not exit")
		}
	})
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "simple"})
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	type response struct {
		result *model.DeploymentConfiguration
		err    error
	}
	done := make(chan response, 1)
	go func() { result, err := root.DeploymentConfiguration(ctx); done <- response{result, err} }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("collector was not called")
	}
	select {
	case result := <-done:
		require.NoError(t, result.err)
		require.Equal(t, model.ConditionStatusUnknown, result.result.Status.Conditions[0].Status)
	case <-time.After(time.Second):
		t.Fatal("collector ignored deadline")
	}
}
