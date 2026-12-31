// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/allowall"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/rbaclocal"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

type diagnosticTestClock struct{ nanos atomic.Int64 }

func (c *diagnosticTestClock) Now() time.Time  { return time.Unix(0, c.nanos.Load()).UTC() }
func (c *diagnosticTestClock) set(t time.Time) { c.nanos.Store(t.UnixNano()) }

type countingAllowAll struct {
	auth.AuthZProvider
	calls atomic.Int32
}

func TestDeploymentDiagnosticsMetadataRefreshAuthorization(t *testing.T) {
	var calls atomic.Int32
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{}}
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.MetadataRefresh = func() (discovery.MetadataRefreshSummary, bool) {
			calls.Add(1)
			return discovery.MetadataRefreshSummary{Configured: 2, Fresh: 1, Expired: 1, Failed: 1}, true
		}
	})
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
	result, err := root.DeploymentDiagnostics(ctx)
	require.Error(t, err)
	require.Nil(t, result)
	require.Zero(t, calls.Load())
	provider.granted["deployment.diagnostics.read"] = true
	result, err = root.DeploymentDiagnostics(ctx)
	require.NoError(t, err)
	require.Equal(t, &model.DeploymentMetadataRefresh{Configured: 2, Fresh: 1, Expired: 1, Failed: 1, Degraded: true}, result.Status.Resolved.MetadataRefresh)
	require.EqualValues(t, 1, calls.Load())
}

func TestDeploymentDiagnosticsMetadataRefreshStates(t *testing.T) {
	tests := []struct {
		name     string
		summary  discovery.MetadataRefreshSummary
		degraded bool
	}{
		{"no sources", discovery.MetadataRefreshSummary{}, false},
		{"startup pending", discovery.MetadataRefreshSummary{Configured: 1, Pending: 1}, true},
		{"fresh", discovery.MetadataRefreshSummary{Configured: 1, Fresh: 1}, false},
		{"failed while fresh", discovery.MetadataRefreshSummary{Configured: 1, Fresh: 1, Failed: 1}, true},
		{"failed while expired", discovery.MetadataRefreshSummary{Configured: 1, Expired: 1, Failed: 1}, true},
		{"failed while pending", discovery.MetadataRefreshSummary{Configured: 1, Pending: 1, Failed: 1}, true},
		{"recovered", discovery.MetadataRefreshSummary{Configured: 1, Fresh: 1}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
			root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
				deps.MetadataRefresh = func() (discovery.MetadataRefreshSummary, bool) { return test.summary, true }
			})
			ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
			result, err := root.DeploymentDiagnostics(ctx)
			require.NoError(t, err)
			require.Equal(t, &model.DeploymentMetadataRefresh{
				Configured: int32(test.summary.Configured), Fresh: int32(test.summary.Fresh),
				Expired: int32(test.summary.Expired), Pending: int32(test.summary.Pending),
				Failed: int32(test.summary.Failed), Degraded: test.degraded,
			}, result.Status.Resolved.MetadataRefresh)
		})
	}
}

func (p *countingAllowAll) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	p.calls.Add(1)
	return p.AuthZProvider.Authorize(ctx, principal, action, resource)
}

func TestDeploymentDiagnosticsRequiresAuthenticatedPrincipalBeforeAuthorization(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name      string
		principal *auth.Principal
	}{
		{"absent", nil},
		{"anonymous", auth.Anonymous()},
		{"anonymous subject", &auth.Principal{Subject: "anon", AuthMethod: "static-users"}},
		{"none method", &auth.Principal{Subject: "alice", AuthMethod: "none"}},
		{"malformed", &auth.Principal{Subject: "", AuthMethod: "static-users"}},
		{"expired", &auth.Principal{Subject: "alice", AuthMethod: "static-users", ExpiresAt: now.Add(-time.Minute)}},
		{"expires now", &auth.Principal{Subject: "alice", AuthMethod: "static-users", ExpiresAt: now}},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &diagnosticTestClock{}
			clock.set(now)
			provider := &countingAllowAll{AuthZProvider: allowall.New(zap.NewNop())}
			var probes atomic.Int32
			root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
				deps.Clock = clock
				deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
					probes.Add(1)
					return nil
				}
				deps.MetadataRefresh = func() (discovery.MetadataRefreshSummary, bool) {
					probes.Add(1)
					return discovery.MetadataRefreshSummary{}, true
				}
			})
			ctx := context.Background()
			if test.principal != nil {
				ctx = auth.ContextWithPrincipal(ctx, test.principal)
			}
			result, err := root.DeploymentDiagnostics(ctx)
			require.Nil(t, result)
			var gqlErr *gqlerror.Error
			require.ErrorAs(t, err, &gqlErr)
			require.Equal(t, "FORBIDDEN", gqlErr.Extensions["code"])
			require.Zero(t, provider.calls.Load())
			require.Zero(t, probes.Load())

			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			guard := security.NewAuthorizeWithStore(root.registry, root.store, zap.NewNop())
			server.AroundOperations(guard.GraphQLAuthorizer)
			server.AroundFields(guard.GraphQLFieldAuthorizer)
			request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(`{"query":"{ deploymentDiagnostics { kind } }"}`))
			request.Header.Set("Content-Type", "application/json")
			request = request.WithContext(ctx)
			response := httptest.NewRecorder()
			server.ServeHTTP(response, request)
			var body deploymentDiagnosticsResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			require.NotEmpty(t, body.Errors)
			require.Zero(t, provider.calls.Load())
			require.Zero(t, probes.Load())
		})
	}
}

func TestDeploymentDiagnosticsObservationTransitions(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := &diagnosticTestClock{}
	clock.set(start)
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	var state atomic.Int32
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.Clock = clock
		deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
			switch state.Load() {
			case 1:
				return map[string]health.Check{"a": {Status: health.StatusUnhealthy}, "b": {Status: health.StatusHealthy}}
			case 2:
				return map[string]health.Check{"b": {Status: health.StatusHealthy}}
			default:
				return map[string]health.Check{"a": {Status: health.StatusHealthy}, "b": {Status: health.StatusHealthy}}
			}
		}
	})
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
	read := func() *model.DeploymentDiagnostics {
		result, err := root.DeploymentDiagnostics(ctx)
		require.NoError(t, err)
		return result
	}
	first := read()
	clock.set(start.Add(time.Minute))
	same := read()
	require.Equal(t, first.Status.Conditions[0].LastTransitionTime, same.Status.Conditions[0].LastTransitionTime)
	require.Equal(t, first.Status.Resolved.Components[0].Conditions[0].LastTransitionTime, same.Status.Resolved.Components[0].Conditions[0].LastTransitionTime)
	state.Store(1)
	changed := read()
	require.Equal(t, start.Add(time.Minute), changed.Status.Conditions[0].LastTransitionTime)
	require.Equal(t, start.Add(time.Minute), changed.Status.Resolved.Components[0].Conditions[0].LastTransitionTime)
	require.Equal(t, start, changed.Status.Resolved.Components[1].Conditions[0].LastTransitionTime)
	clock.set(start.Add(2 * time.Minute))
	state.Store(2)
	removed := read()
	require.Equal(t, start.Add(2*time.Minute), removed.Status.Conditions[0].LastTransitionTime)
	require.Len(t, root.diagnosticsComponents, 1)
	clock.set(start.Add(3 * time.Minute))
	state.Store(0)
	reappeared := read()
	require.Equal(t, start.Add(2*time.Minute), reappeared.Status.Conditions[0].LastTransitionTime)
	require.Equal(t, start.Add(3*time.Minute), reappeared.Status.Resolved.Components[0].Conditions[0].LastTransitionTime)
	require.Equal(t, start, reappeared.Status.Resolved.Components[1].Conditions[0].LastTransitionTime)

	other := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.Clock = clock
		deps.DiagnosticsHealth = root.diagnosticsHealth
	})
	result, err := other.DeploymentDiagnostics(ctx)
	require.NoError(t, err)
	require.Equal(t, start.Add(3*time.Minute), result.Status.Conditions[0].LastTransitionTime)
	require.Equal(t, start.Add(3*time.Minute), result.Status.Resolved.Components[1].Conditions[0].LastTransitionTime)
}

func TestDeploymentDiagnosticsRechecksExpiryAfterAuthorization(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		name      string
		expiresAt time.Time
		afterAuth time.Time
		allowed   bool
	}{
		{"expires during authorization", start.Add(time.Second), start.Add(2 * time.Second), false},
		{"expires at authorization completion", start.Add(time.Second), start.Add(time.Second), false},
		{"still unexpired", start.Add(time.Second), start.Add(time.Second - time.Nanosecond), true},
		{"no expiry", time.Time{}, start.Add(time.Hour), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			clock := &diagnosticTestClock{}
			clock.set(start)
			provider := &deploymentDiagnosticsProvider{
				granted:     map[string]bool{auth.ActionDeploymentDiagnosticsRead: true},
				onAuthorize: func() { clock.set(test.afterAuth) },
			}
			var healthCalls atomic.Int32
			root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
				deps.Clock = clock
				deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
					healthCalls.Add(1)
					return map[string]health.Check{"admin-api": {Status: health.StatusHealthy}}
				}
			})
			beforeNames := provider.names.Load()
			ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{
				Subject: "alice", AuthMethod: "static-users", ExpiresAt: test.expiresAt,
			})
			result, err := root.DeploymentDiagnostics(ctx)
			require.EqualValues(t, 1, provider.calls.Load())
			if test.allowed {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, model.ConditionStatusTrue, result.Status.Conditions[0].Status)
				require.Greater(t, provider.names.Load(), beforeNames)
				require.EqualValues(t, 1, healthCalls.Load())
			} else {
				require.Nil(t, result)
				require.Equal(t, reviewForbidden(), err)
				require.Equal(t, beforeNames, provider.names.Load(), "expiry must be checked before provider observations")
				require.Zero(t, provider.probes.Load())
				require.Zero(t, healthCalls.Load(), "expiry must be checked before health observations")
			}
		})
	}
}

func TestDeploymentDiagnosticsConcurrentObservations(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := &diagnosticTestClock{}
	clock.set(start)
	root := deploymentDiagnosticsRoot(t, &deploymentDiagnosticsProvider{}, func(deps *ResolverDeps) { deps.Clock = clock })
	done := make(chan time.Time, 64)
	for range cap(done) {
		go func() {
			ready := &model.Condition{Status: model.ConditionStatusTrue}
			component := &model.DeploymentComponentHealth{ID: "a", Conditions: []*model.Condition{{Status: model.ConditionStatusTrue}}}
			root.recordDiagnosticObservations(ready, []*model.DeploymentComponentHealth{component})
			done <- component.Conditions[0].LastTransitionTime
		}()
	}
	for range cap(done) {
		require.Equal(t, start, <-done)
	}
	require.Len(t, root.diagnosticsComponents, 1)

	for i := range 100 {
		components := make([]*model.DeploymentComponentHealth, 32)
		for j := range components {
			components[j] = &model.DeploymentComponentHealth{
				ID: fmt.Sprintf("component-%d-%d", i, j), Conditions: []*model.Condition{{Status: model.ConditionStatusTrue}},
			}
		}
		root.recordDiagnosticObservations(&model.Condition{Status: model.ConditionStatusTrue}, components)
		require.Len(t, root.diagnosticsComponents, 32)
	}
}

const deploymentDiagnosticsQuery = `query {
  deploymentDiagnostics {
    apiVersion kind metadata { name }
    status { conditions { type status reason message } resolved {
      softwareVersion buildRevision adminSchemaDigest publicationRevision
      components { id conditions { type status reason message } }
      providers { authn authz userdir }
    } }
  }
}`

type deploymentDiagnosticsProvider struct {
	granted     map[string]bool
	calls       atomic.Int32
	probes      atomic.Int32
	names       atomic.Int32
	err         error
	onAuthorize func()
}

func (p *deploymentDiagnosticsProvider) Name() string {
	p.names.Add(1)
	return "diagnostics-test"
}

func (p *deploymentDiagnosticsProvider) Authorize(_ context.Context, _ *auth.Principal, action string, _ auth.ResourceContext) (auth.Decision, error) {
	p.calls.Add(1)
	if p.onAuthorize != nil {
		p.onAuthorize()
	}
	if p.err != nil {
		return auth.Decision{}, p.err
	}
	if p.granted[action] {
		return auth.Allow("diagnostics-test", "allowed"), nil
	}
	return auth.Deny("diagnostics-test", "secret-denial-detail"), nil
}

func (p *deploymentDiagnosticsProvider) AuthorizationSnapshot() (auth.AuthorizationSnapshot, bool) {
	p.probes.Add(1)
	return auth.AuthorizationSnapshot{Digest: "secret-policy-digest", Tiers: []auth.AuthorizationTierIdentity{{TierID: "secret-tier"}}}, true
}

type deploymentDiagnosticsResponse struct {
	Data       map[string]json.RawMessage `json:"data"`
	Errors     gqlerror.List              `json:"errors"`
	Extensions map[string]any             `json:"extensions"`
}

func deploymentDiagnosticsRoot(t *testing.T, provider auth.AuthZProvider, configure ...func(*ResolverDeps)) *Resolver {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	registry := auth.NewProviderRegistry(nil, provider, nil)
	deps := ResolverDeps{Store: store, Registry: registry, Logger: zap.NewNop()}
	for _, option := range configure {
		option(&deps)
	}
	root, err := NewResolver(deps)
	require.NoError(t, err)
	return root
}

func deploymentDiagnosticsFixture(t *testing.T, provider auth.AuthZProvider, configure ...func(*ResolverDeps)) http.Handler {
	t.Helper()
	root := deploymentDiagnosticsRoot(t, provider, configure...)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	guard := security.NewAuthorizeWithStore(root.registry, root.store, zap.NewNop())
	server.AroundOperations(guard.GraphQLAuthorizer)
	server.AroundFields(guard.GraphQLFieldAuthorizer)
	server.AroundResponses(guard.GraphQLResponseAuthorizer)
	return server
}

func deploymentDiagnosticsRequest(t *testing.T, server http.Handler, query string) (deploymentDiagnosticsResponse, string) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(auth.ContextWithPrincipal(req.Context(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	var result deploymentDiagnosticsResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &result), rec.Body.String())
	return result, rec.Body.String()
}

func TestDeploymentDiagnosticsCanonicalGrants(t *testing.T) {
	action, found := auth.LookupAction("deployment.diagnostics.read")
	require.True(t, found)
	require.Equal(t, auth.ActionDefinition{Action: "deployment.diagnostics.read", Kind: "deployment", Scope: "cluster", Resource: "deployment/diagnostics", Verb: "read"}, action)
	for _, grant := range []struct {
		resources, verbs []string
		want             bool
	}{
		{[]string{"deployment/diagnostics"}, []string{"read"}, true},
		{[]string{"*"}, []string{"*"}, true},
		{[]string{"*"}, []string{"read"}, true},
		{[]string{"role"}, []string{"read"}, false},
	} {
		expanded, err := rbaclocal.ExpandActions(grant.resources, grant.verbs)
		require.NoError(t, err)
		got := false
		for _, candidate := range expanded {
			got = got || candidate.Action == action.Action
		}
		require.Equal(t, grant.want, got, "%v %v", grant.resources, grant.verbs)
	}
	_, err := rbaclocal.ExpandActions([]string{"iam"}, []string{"manage"})
	require.ErrorContains(t, err, `unknown resource "iam"`)
}

func TestDeploymentDiagnosticsExplicitAndWildcardGrants(t *testing.T) {
	for _, grant := range []struct {
		name             string
		resources, verbs []string
	}{
		{"explicit", []string{"deployment/diagnostics"}, []string{"read"}},
		{"wildcard", []string{"*"}, []string{"*"}},
	} {
		t.Run(grant.name, func(t *testing.T) {
			actions, err := rbaclocal.ExpandActions(grant.resources, grant.verbs)
			require.NoError(t, err)
			provider := &deploymentDiagnosticsProvider{granted: make(map[string]bool)}
			for _, action := range actions {
				provider.granted[action.Action] = true
			}
			result, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider), `{ deploymentDiagnostics { kind } }`)
			require.Empty(t, result.Errors, body)
			require.JSONEq(t, `{"kind":"DeploymentDiagnostics"}`, string(result.Data["deploymentDiagnostics"]))
			require.Positive(t, provider.calls.Load())
		})
	}
}

func TestDeploymentDiagnosticsDeniedBeforeProviderObservation(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{}
	var healthCalls atomic.Int32
	configure := func(deps *ResolverDeps) {
		deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
			healthCalls.Add(1)
			return map[string]health.Check{"private-component": {Status: health.StatusHealthy, Message: "secret-health-detail"}}
		}
	}
	server := deploymentDiagnosticsFixture(t, provider, configure)
	beforeNames := provider.names.Load()
	result, body := deploymentDiagnosticsRequest(t, server, deploymentDiagnosticsQuery)
	require.Len(t, result.Errors, 1, body)
	require.Equal(t, "FORBIDDEN", result.Errors[0].Extensions["code"])
	require.NotContains(t, result.Errors[0].Extensions, "diagnostics")
	require.JSONEq(t, "null", string(result.Data["deploymentDiagnostics"]))
	require.Positive(t, provider.calls.Load())
	require.Zero(t, provider.probes.Load(), "authorization must precede provider observations")
	require.Equal(t, beforeNames, provider.names.Load(), "authorization must precede actual registry identifier observations")
	require.Zero(t, healthCalls.Load(), "authorization must precede the actual health callback")
	require.NotContains(t, body, "secret-denial-detail")
	require.NotContains(t, body, "secret-policy-digest")
	require.NotContains(t, body, "secret-tier")
	require.NotContains(t, body, "private-component")
	require.NotContains(t, body, "secret-health-detail")

	root := deploymentDiagnosticsRoot(t, provider, configure)
	beforeNames = provider.names.Load()
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
	diagnostic, err := root.DeploymentDiagnostics(ctx)
	require.Error(t, err)
	require.Nil(t, diagnostic)
	require.Zero(t, provider.probes.Load(), "direct callers also authorize before registry Diagnostics")
	require.Equal(t, beforeNames, provider.names.Load(), "direct callers also authorize before actual registry identifiers")
	require.Zero(t, healthCalls.Load(), "direct callers also authorize before health observations")
}

func TestDeploymentDiagnosticsHealthMessagesAreRedacted(t *testing.T) {
	for _, message := range []string{
		"password=private-password token=private-token",
		"https://private-user:private-password@private-upstream.example/internal",
		"Authorization: Bearer private-token",
		"private-token\nprivate-password",
		strings.Repeat("private-token", 30),
	} {
		t.Run(message, func(t *testing.T) {
			provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
			var healthCalls atomic.Int32
			server := deploymentDiagnosticsFixture(t, provider, func(deps *ResolverDeps) {
				deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
					healthCalls.Add(1)
					return map[string]health.Check{"datastore": {Status: health.StatusUnhealthy, Message: message}}
				}
			})
			result, body := deploymentDiagnosticsRequest(t, server, deploymentDiagnosticsQuery)
			require.Empty(t, result.Errors, body)
			require.Positive(t, provider.names.Load(), "authorized requests collect real provider identifiers")
			require.EqualValues(t, 1, healthCalls.Load())
			var diagnostic model.DeploymentDiagnostics
			require.NoError(t, json.Unmarshal(result.Data["deploymentDiagnostics"], &diagnostic))
			require.Len(t, diagnostic.Status.Resolved.Components, 1)
			component := diagnostic.Status.Resolved.Components[0]
			require.Equal(t, "datastore", component.ID)
			require.Len(t, component.Conditions, 1)
			require.Equal(t, model.ConditionStatusFalse, component.Conditions[0].Status)
			for _, secret := range []string{"private-password", "private-token", "private-upstream.example", "private-user"} {
				require.NotContains(t, body, secret)
			}
		})
	}
}

type deploymentDiagnosticsNamedAuthN struct {
	auth.AuthNProvider
	name string
}

func (p deploymentDiagnosticsNamedAuthN) Name() string { return p.name }

func TestDeploymentDiagnosticsBoundsComponentsAndIdentifiers(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	server := deploymentDiagnosticsFixture(t, provider, func(deps *ResolverDeps) {
		authn := make([]auth.AuthNProvider, 0, 24)
		for _, name := range []string{"simple", strings.Repeat("x", 129), "private\nprovider", "https://private-upstream.example/token", "provider private-token"} {
			authn = append(authn, deploymentDiagnosticsNamedAuthN{name: name})
		}
		for i := range 20 {
			authn = append(authn, deploymentDiagnosticsNamedAuthN{name: fmt.Sprintf("provider-%02d", i)})
		}
		deps.Registry = auth.NewProviderRegistry(auth.NewChainedAuthN(authn...), provider, nil)
		deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
			checks := make(map[string]health.Check)
			for i := range 40 {
				checks[fmt.Sprintf("component-%02d", i)] = health.Check{Status: health.StatusHealthy}
			}
			for _, id := range []string{strings.Repeat("x", 129), "private\ncomponent", "https://private-upstream.example/token", "component private-token"} {
				checks[id] = health.Check{Status: health.StatusHealthy}
			}
			return checks
		}
	})
	result, body := deploymentDiagnosticsRequest(t, server, deploymentDiagnosticsQuery)
	require.Empty(t, result.Errors, body)
	var diagnostic model.DeploymentDiagnostics
	require.NoError(t, json.Unmarshal(result.Data["deploymentDiagnostics"], &diagnostic))
	resolved := diagnostic.Status.Resolved
	require.NotEmpty(t, resolved.Components)
	require.LessOrEqual(t, len(resolved.Components), 32)
	for _, component := range resolved.Components {
		require.LessOrEqual(t, len(component.ID), 128)
		require.Regexp(t, `^[A-Za-z0-9_.-]+$`, component.ID)
	}
	require.NotEmpty(t, resolved.Providers.Authn)
	require.Contains(t, resolved.Providers.Authn, "simple")
	require.LessOrEqual(t, len(resolved.Providers.Authn), 16)
	for _, name := range resolved.Providers.Authn {
		require.LessOrEqual(t, len(name), 128)
		require.Regexp(t, `^[A-Za-z0-9_.-]+$`, name)
	}
	require.NotContains(t, body, "private-upstream.example")
	require.NotContains(t, body, "private-token")
}

func TestDeploymentDiagnosticsUnsafeComponentIdentifiersAreRedacted(t *testing.T) {
	for _, id := range []string{
		strings.Repeat("x", 129), "private\ncomponent",
		"https://private-upstream.example/token", "component private-token",
	} {
		t.Run(id, func(t *testing.T) {
			provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
			server := deploymentDiagnosticsFixture(t, provider, func(deps *ResolverDeps) {
				deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
					return map[string]health.Check{id: {Status: health.StatusHealthy}}
				}
			})
			result, body := deploymentDiagnosticsRequest(t, server, deploymentDiagnosticsQuery)
			require.Empty(t, result.Errors, body)
			var diagnostic model.DeploymentDiagnostics
			require.NoError(t, json.Unmarshal(result.Data["deploymentDiagnostics"], &diagnostic))
			for _, component := range diagnostic.Status.Resolved.Components {
				require.NotEqual(t, id, component.ID)
				require.LessOrEqual(t, len(component.ID), 128)
				require.Regexp(t, `^[A-Za-z0-9_.-]+$`, component.ID)
			}
			require.NotContains(t, body, "private-upstream.example")
			require.NotContains(t, body, "private-token")
			require.NotContains(t, body, strings.Repeat("x", 129))
		})
	}
}

func TestDeploymentDiagnosticsAbsentHealthIsUnknown(t *testing.T) {
	for _, configure := range []struct {
		name string
		fn   func(*ResolverDeps)
	}{
		{"no callback", func(*ResolverDeps) {}},
		{"no observations", func(deps *ResolverDeps) {
			deps.DiagnosticsHealth = func(context.Context) map[string]health.Check { return nil }
		}},
		{"empty observations", func(deps *ResolverDeps) {
			deps.DiagnosticsHealth = func(context.Context) map[string]health.Check { return map[string]health.Check{} }
		}},
	} {
		t.Run(configure.name, func(t *testing.T) {
			provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
			result, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider, configure.fn), deploymentDiagnosticsQuery)
			require.Empty(t, result.Errors, body)
			var diagnostic model.DeploymentDiagnostics
			require.NoError(t, json.Unmarshal(result.Data["deploymentDiagnostics"], &diagnostic))
			require.Len(t, diagnostic.Status.Conditions, 1)
			require.Equal(t, model.ConditionStatusUnknown, diagnostic.Status.Conditions[0].Status)
			for _, component := range diagnostic.Status.Resolved.Components {
				for _, condition := range component.Conditions {
					require.Equal(t, model.ConditionStatusUnknown, condition.Status, "absent health cannot fabricate success")
				}
			}
		})
	}
}

func TestDeploymentDiagnosticsNoncooperativeProbeHonorsDeadline(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	release, started, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
			defer close(finished)
			close(started)
			<-release // Deliberately ignores cancellation; cleanup releases the probe even on failure.
			return map[string]health.Check{"datastore": {Status: health.StatusHealthy}}
		}

	})
	t.Cleanup(func() {
		close(release)
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("probe failed to exit during cleanup")
		}
	})
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
	ctx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	type outcome struct {
		diagnostic *model.DeploymentDiagnostics
		err        error
	}
	done := make(chan outcome, 1)
	go func() {
		diagnostic, err := root.DeploymentDiagnostics(ctx)
		done <- outcome{diagnostic, err}
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("health probe did not start")
	}
	select {
	case result := <-done:
		if result.err == nil {
			require.NotNil(t, result.diagnostic)
			require.NotEmpty(t, result.diagnostic.Status.Conditions)
			require.NotEqual(t, model.ConditionStatusTrue, result.diagnostic.Status.Conditions[0].Status)
		} else {
			require.Nil(t, result.diagnostic)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("diagnostics waited for a noncooperative probe beyond the caller deadline")
	}
}

type delayedDiagnosticsAuthorization struct {
	*deploymentDiagnosticsProvider
	delay time.Duration
}

func (p *delayedDiagnosticsAuthorization) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	select {
	case <-time.After(p.delay):
		return p.deploymentDiagnosticsProvider.Authorize(ctx, principal, action, resource)
	case <-ctx.Done():
		return auth.Decision{}, ctx.Err()
	}
}

func TestDeploymentDiagnosticsOverallAndProbeDeadlines(t *testing.T) {
	provider := &delayedDiagnosticsAuthorization{
		deploymentDiagnosticsProvider: &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}},
		delay:                         1800 * time.Millisecond,
	}
	release, exited := make(chan struct{}), make(chan struct{})
	deadlineRemaining := make(chan time.Duration, 1)
	var calls atomic.Int32
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.DiagnosticsHealth = func(ctx context.Context) map[string]health.Check {
			calls.Add(1)
			deadline, ok := ctx.Deadline()
			if ok {
				deadlineRemaining <- time.Until(deadline)
			}
			defer close(exited)
			<-release
			return nil
		}
	})
	t.Cleanup(func() {
		close(release)
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Error("probe did not exit")
		}
	})
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
	start := time.Now()
	result, err := root.DeploymentDiagnostics(ctx)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Less(t, elapsed, 3200*time.Millisecond)
	require.Greater(t, elapsed, 2500*time.Millisecond)
	require.LessOrEqual(t, <-deadlineRemaining, time.Second)
	require.Equal(t, model.ConditionStatusUnknown, result.Status.Conditions[0].Status)
	require.EqualValues(t, 1, calls.Load())
}

type blockingDiagnosticsName struct {
	auth.AuthNProvider
	block   atomic.Bool
	release chan struct{}
	exited  chan struct{}
}

func (p *blockingDiagnosticsName) Name() string {
	if p.block.Load() {
		defer close(p.exited)
		<-p.release
	}
	return "static-users"
}

func TestDeploymentDiagnosticsOverallDeadlineIncludesAuthorization(t *testing.T) {
	provider := &delayedDiagnosticsAuthorization{
		deploymentDiagnosticsProvider: &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}},
		delay:                         1800 * time.Millisecond,
	}
	named := &blockingDiagnosticsName{release: make(chan struct{}), exited: make(chan struct{})}
	root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
		deps.Registry = auth.NewProviderRegistry(auth.NewChainedAuthN(named), provider, nil)
	})
	named.block.Store(true)
	t.Cleanup(func() {
		close(named.release)
		select {
		case <-named.exited:
		case <-time.After(time.Second):
			t.Error("provider observation did not exit")
		}
	})
	ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
	start := time.Now()
	result, err := root.DeploymentDiagnostics(ctx)
	require.NoError(t, err)
	require.Less(t, time.Since(start), 3400*time.Millisecond)
	require.Equal(t, model.ConditionStatusUnknown, result.Status.Conditions[0].Status)
}

func TestDeploymentDiagnosticsRedactedStandaloneResult(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	server := deploymentDiagnosticsFixture(t, provider)
	result, body := deploymentDiagnosticsRequest(t, server, deploymentDiagnosticsQuery)
	require.Empty(t, result.Errors, body)
	var diagnostic struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Status     struct {
			Resolved struct {
				SoftwareVersion     string  `json:"softwareVersion"`
				BuildRevision       string  `json:"buildRevision"`
				AdminSchemaDigest   string  `json:"adminSchemaDigest"`
				PublicationRevision *string `json:"publicationRevision"`
				Components          []struct {
					ID string `json:"id"`
				} `json:"components"`
				Providers struct {
					AuthN   []string `json:"authn"`
					AuthZ   string   `json:"authz"`
					UserDir string   `json:"userdir"`
				} `json:"providers"`
			} `json:"resolved"`
		} `json:"status"`
	}

	require.NoError(t, json.Unmarshal(result.Data["deploymentDiagnostics"], &diagnostic))
	require.Equal(t, "discovery.gitstore.dev/v1beta1", diagnostic.APIVersion)
	require.Equal(t, "DeploymentDiagnostics", diagnostic.Kind)
	resolved := diagnostic.Status.Resolved
	require.NotEmpty(t, resolved.SoftwareVersion)
	require.NotEmpty(t, resolved.BuildRevision)
	require.NotEmpty(t, resolved.AdminSchemaDigest)
	require.Nil(t, resolved.PublicationRevision, "standalone diagnostics must not invent discovery publication")
	require.Equal(t, "unknown", resolved.Providers.AuthZ, "unregistered provider identities must be safely unavailable")
	require.LessOrEqual(t, len(resolved.Providers.AuthN), 16)
	require.NotContains(t, body, "secret-policy-digest")
	require.NotContains(t, body, "secret-tier")
	next, nextBody := deploymentDiagnosticsRequest(t, server, deploymentDiagnosticsQuery)
	require.Empty(t, next.Errors, nextBody)
	require.Contains(t, nextBody, resolved.AdminSchemaDigest)
	require.NotContains(t, strings.ToLower(body), "secret-denial-detail")
}

func TestDeploymentDiagnosticsPublicationRevisionRequiresAuthorization(t *testing.T) {
	revision := "sha256:" + strings.Repeat("a", 64)
	var observations atomic.Int32
	configure := func(deps *ResolverDeps) {
		deps.PublicationRevision = func() (string, bool) {
			observations.Add(1)
			return revision, true
		}
	}
	denied := &deploymentDiagnosticsProvider{}
	result, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, denied, configure), deploymentDiagnosticsQuery)
	require.NotEmpty(t, result.Errors, body)
	require.Zero(t, observations.Load())
	require.NotContains(t, body, revision)

	granted := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	result, body = deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, granted, configure), deploymentDiagnosticsQuery)
	require.Empty(t, result.Errors, body)
	var output model.DeploymentDiagnostics
	require.NoError(t, json.Unmarshal(result.Data["deploymentDiagnostics"], &output))
	require.NotNil(t, output.Status.Resolved.PublicationRevision)
	require.Equal(t, revision, *output.Status.Resolved.PublicationRevision)
	require.EqualValues(t, 1, observations.Load())

	revision = "private-upstream-value"
	result, body = deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, granted, configure), deploymentDiagnosticsQuery)
	require.Empty(t, result.Errors, body)
	require.NoError(t, json.Unmarshal(result.Data["deploymentDiagnostics"], &output))
	require.Nil(t, output.Status.Resolved.PublicationRevision)
	require.NotContains(t, body, revision)
}
