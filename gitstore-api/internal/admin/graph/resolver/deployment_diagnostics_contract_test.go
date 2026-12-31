// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admissionreport"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/validator/rules"
	"go.uber.org/zap"
)

func TestDeploymentDiagnosticsProviderForbiddenErrorsDoNotExposeDetails(t *testing.T) {
	privateGraphQLError := &gqlerror.Error{
		Message: "private-policy-details",
		Extensions: map[string]any{
			"code": "FORBIDDEN", "diagnostics": []string{"private-tier"},
			"policy": "private-policy", "credential": "private-token",
		},
	}
	for _, test := range []struct {
		name string
		err  error
	}{
		{"graphql", privateGraphQLError},
		{"wrapped graphql", fmt.Errorf("private-upstream: %w", privateGraphQLError)},
		{"typed graphql code", &gqlerror.Error{Message: "private-policy-details", Extensions: map[string]any{"code": admission.CodeForbidden}}},
		{"admission", admission.NewError(admission.CodeForbidden, "PRIVATE", "private-policy-details")},
		{"wrapped admission", fmt.Errorf("private-upstream: %w", admission.NewError(admission.CodeForbidden, "PRIVATE", "private-policy-details"))},
	} {
		t.Run(test.name, func(t *testing.T) {
			provider := &deploymentDiagnosticsProvider{err: test.err}
			root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
				deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
					t.Error("forbidden provider error must not execute health probes")
					return nil
				}
			})
			ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
			diagnostic, err := root.DeploymentDiagnostics(ctx)
			require.Nil(t, diagnostic)
			var graphQLError *gqlerror.Error
			require.ErrorAs(t, err, &graphQLError)
			require.Equal(t, map[string]any{"code": "FORBIDDEN"}, graphQLError.Extensions)
			require.Zero(t, provider.probes.Load())
			serialized, marshalErr := json.Marshal(graphQLError)
			require.NoError(t, marshalErr)
			require.NotContains(t, string(serialized), "private-")
			require.NotContains(t, err.Error(), "private-")
			response, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider), `{ deploymentDiagnostics { kind } }`)
			require.Len(t, response.Errors, 1, body)
			require.Equal(t, err.(*gqlerror.Error).Extensions, response.Errors[0].Extensions)
			require.Equal(t, err.(*gqlerror.Error).Message, response.Errors[0].Message)
			require.JSONEq(t, "null", string(response.Data["deploymentDiagnostics"]))
			require.NotContains(t, body, "private-")
		})
	}
}

func TestDeploymentDiagnosticsUntrustedProviderErrorsAreUnavailable(t *testing.T) {
	type providerErrorCase struct {
		name string
		err  error
	}
	cases := []providerErrorCase{
		{"plain", errors.New("private-upstream")},
		{"graphql without extensions", &gqlerror.Error{Message: "private-policy-details"}},
	}
	for _, code := range []any{nil, "INTERNAL_SERVER_ERROR", "FAILED_PRECONDITION", admission.CodeFailedPrecondition, "ADMISSION_REJECTED", "FORBIDDEN_PRIVATE"} {
		cases = append(cases, providerErrorCase{
			name: fmt.Sprintf("graphql code %T(%v)", code, code),
			err: &gqlerror.Error{
				Message: "private-policy-details",
				Extensions: map[string]any{
					"code": code, "credential": "private-token",
					"diagnostics": []string{"private-tier"}, "phase": "private-phase", "commit": "private-commit",
				},
			},
		})
	}
	for _, test := range cases {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/wrapped=%t", test.name, wrapped), func(t *testing.T) {
				providerError := test.err
				if wrapped {
					providerError = fmt.Errorf("private-upstream: %w", providerError)
				}
				provider := &deploymentDiagnosticsProvider{err: providerError}
				root := deploymentDiagnosticsRoot(t, provider, func(deps *ResolverDeps) {
					deps.DiagnosticsHealth = func(context.Context) map[string]health.Check {
						t.Error("unavailable authorization must not execute health probes")
						return nil
					}
				})
				beforeNames := provider.names.Load()
				ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
				result, err := root.DeploymentDiagnostics(ctx)
				require.Nil(t, result)
				require.Equal(t, rbacUnavailableError(), err)
				require.Equal(t, beforeNames, provider.names.Load())
				require.Zero(t, provider.probes.Load())
				response, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider), `{ deploymentDiagnostics { kind } }`)
				require.Len(t, response.Errors, 1, body)
				require.Equal(t, err.(*gqlerror.Error).Extensions, response.Errors[0].Extensions)
				require.Equal(t, err.(*gqlerror.Error).Message, response.Errors[0].Message)
				require.JSONEq(t, "null", string(response.Data["deploymentDiagnostics"]))
				require.NotContains(t, body, "private-")
				serialized, marshalErr := json.Marshal(err)
				require.NoError(t, marshalErr)
				require.NotContains(t, string(serialized), "private-")
				require.NotContains(t, err.Error(), "private-")
			})
		}
	}
}

func TestDeploymentDiagnosticsTypedAdmissionProviderErrorsPreserveExtensions(t *testing.T) {
	for _, domainError := range []*admission.Error{
		admission.NewError(admission.CodeNotFound, "RESOURCE_NOT_FOUND", "resource not found"),
		admission.NewError(admission.CodeFailedPrecondition, "AUTHORIZATION_UNAVAILABLE", "authorization unavailable"),
		admission.NewError(admission.CodeConflict, "VERSION_CONFLICT", "version conflict"),
		admission.NewError(admission.CodeBadUserInput, "INVALID_INPUT", "invalid input"),
		admission.NewError(admission.CodeAlreadyExists, "RESOURCE_EXISTS", "resource exists"),
		admission.Rejected(admission.PhasePreReceive, "", []admission.Diagnostic{{Reason: "INVALID", Message: "invalid field", File: "item.yaml", Field: "spec.name"}}),
		admission.Rejected(admission.PhasePostReceive, "abc123", []admission.Diagnostic{{Reason: "INVALID", Message: "invalid field", File: "item.yaml", Field: "spec.name"}}),
	} {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/wrapped=%t", domainError.Code, domainError.Phase, wrapped), func(t *testing.T) {
				var providerError error = domainError
				if wrapped {
					providerError = fmt.Errorf("private-upstream: %w", providerError)
				}
				provider := &deploymentDiagnosticsProvider{err: providerError}
				root := deploymentDiagnosticsRoot(t, provider)
				beforeNames := provider.names.Load()
				ctx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{Subject: "alice", AuthMethod: "static-users"})
				result, err := root.DeploymentDiagnostics(ctx)
				require.Nil(t, result)
				require.Equal(t, domainError.ToGQLError(), err)
				require.Equal(t, beforeNames, provider.names.Load())
				require.Zero(t, provider.probes.Load())
				response, body := deploymentDiagnosticsRequest(t, deploymentDiagnosticsFixture(t, provider), `{ deploymentDiagnostics { kind } }`)
				require.Len(t, response.Errors, 1, body)
				expected, marshalErr := json.Marshal(domainError.ToGQLError().Extensions)
				require.NoError(t, marshalErr)
				actual, marshalErr := json.Marshal(response.Errors[0].Extensions)
				require.NoError(t, marshalErr)
				require.JSONEq(t, string(expected), string(actual))
				require.Equal(t, domainError.Error(), response.Errors[0].Message)
				require.JSONEq(t, "null", string(response.Data["deploymentDiagnostics"]))
			})
		}
	}
}

func TestDeploymentDiagnosticsSchemaClassification(t *testing.T) {
	schema := productContractSchema(t)
	field := requireGraphQLField(t, schema, "Query", "deploymentDiagnostics", "DeploymentDiagnostics")
	require.Empty(t, field.Arguments, "the singleton is an output-only projection")
	for name, typ := range map[string]string{
		"apiVersion": "String!", "kind": "String!", "metadata": "ObjectMeta",
		"status": "DeploymentDiagnosticsStatus!",
	} {
		requireGraphQLField(t, schema, "DeploymentDiagnostics", name, typ)
	}
	require.Len(t, schema.Types["DeploymentDiagnostics"].Fields, 4)
	for name, typ := range map[string]string{
		"observedGeneration": "Int", "lastAppliedRevision": "String",
		"conditions": "[Condition!]!", "resolved": "DeploymentDiagnosticsResolved!",
	} {
		requireGraphQLField(t, schema, "DeploymentDiagnosticsStatus", name, typ)
	}
	require.Len(t, schema.Types["DeploymentDiagnosticsStatus"].Fields, 4)
	for name, typ := range map[string]string{
		"softwareVersion": "String!", "buildRevision": "String!", "adminSchemaDigest": "String!",
		"publicationRevision": "String", "components": "[DeploymentComponentHealth!]!",
		"providers": "DeploymentProviderSummary!", "metadataRefresh": "DeploymentMetadataRefresh",
	} {
		requireGraphQLField(t, schema, "DeploymentDiagnosticsResolved", name, typ)
	}
	require.Len(t, schema.Types["DeploymentDiagnosticsResolved"].Fields, 7)
	for _, name := range []string{"configured", "fresh", "expired", "pending", "failed"} {
		requireGraphQLField(t, schema, "DeploymentMetadataRefresh", name, "Int!")
	}
	requireGraphQLField(t, schema, "DeploymentMetadataRefresh", "degraded", "Boolean!")
	require.Len(t, schema.Types["DeploymentMetadataRefresh"].Fields, 6)
	requireGraphQLField(t, schema, "DeploymentComponentHealth", "id", "String!")
	requireGraphQLField(t, schema, "DeploymentComponentHealth", "conditions", "[Condition!]!")
	require.Len(t, schema.Types["DeploymentComponentHealth"].Fields, 2)
	requireGraphQLField(t, schema, "DeploymentProviderSummary", "authn", "[String!]!")
	requireGraphQLField(t, schema, "DeploymentProviderSummary", "authz", "String!")
	requireGraphQLField(t, schema, "DeploymentProviderSummary", "userdir", "String!")
	require.Len(t, schema.Types["DeploymentProviderSummary"].Fields, 3)
	require.Nil(t, schema.Types["DeploymentDiagnosticsInput"])
	require.Nil(t, schema.Types["DeploymentDiagnosticsPayload"])
}

func TestDeploymentDiagnosticsRejectsInputAndProjectionDriftWithoutEffects(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	server := deploymentDiagnosticsFixture(t, provider)
	_, validIssues := gqlparser.LoadQueryWithRules(productContractSchema(t), `{ deploymentDiagnostics { kind } }`, rules.NewDefaultRules())
	require.Empty(t, validIssues)
	for _, query := range []string{
		`{ deploymentDiagnostics(apiVersion:"bad") { kind } }`,
		`{ deploymentDiagnostics(kind:"bad") { kind } }`,
		`{ deploymentDiagnostics(metadata:{name:"bad"}) { kind } }`,
		`{ deploymentDiagnostics { softwareVersion } }`,
		`{ deploymentDiagnostics { status { resolved { providers { policy } } } } }`,
		`{ deploymentDiagnostics { status { resolved { entries { key } } } } }`,
	} {
		t.Run(query, func(t *testing.T) {
			_, issues := gqlparser.LoadQueryWithRules(productContractSchema(t), query, rules.NewDefaultRules())
			require.NotEmpty(t, issues)
			beforeCalls, beforeProbes := provider.calls.Load(), provider.probes.Load()
			result, body := deploymentDiagnosticsRequest(t, server, query)
			require.NotEmpty(t, result.Errors, body)
			require.Equal(t, beforeCalls, provider.calls.Load())
			require.Equal(t, beforeProbes, provider.probes.Load())
		})
	}
}

func TestDeploymentDiagnosticsPreservesAdmissionExtensions(t *testing.T) {
	forbidden := admission.NewError(admission.CodeForbidden, "PRIVATE", "secret").ToGQLError()
	require.Equal(t, map[string]any{"code": "FORBIDDEN"}, forbidden.Extensions)
	rejected := admission.Rejected(admission.PhasePostReceive, "abc123", []admission.Diagnostic{{
		Reason: "INVALID", Message: "invalid field", Level: admission.LevelFailure, File: "item.yaml", Field: "spec.name",
	}}).ToGQLError()
	require.Equal(t, "ADMISSION_REJECTED", rejected.Extensions["code"])
	require.Equal(t, "POST_RECEIVE", rejected.Extensions["phase"])
	require.Equal(t, "abc123", rejected.Extensions["commit"])
	require.Equal(t, []map[string]any{{"reason": "INVALID", "message": "invalid field", "level": "FAILURE", "file": "item.yaml", "field": "spec.name"}}, rejected.Extensions["diagnostics"])

	store, err := memdb.New()
	require.NoError(t, err)
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.diagnostics.read": true}}
	registry := auth.NewProviderRegistry(nil, provider, nil)
	root, err := NewResolver(ResolverDeps{Store: store, Registry: registry, Logger: zap.NewNop()})
	require.NoError(t, err)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	server.Use(admissionreport.Extension{})
	guard := security.NewAuthorizeWithStore(registry, store, zap.NewNop())
	server.AroundFields(guard.GraphQLFieldAuthorizer)
	server.AroundFields(func(ctx context.Context, next graphql.Resolver) (any, error) {
		if graphql.GetFieldContext(ctx).Field.Name == "deploymentDiagnostics" {
			admissionreport.Report(ctx, "abc123", []admission.Diagnostic{{Reason: "NOTICE", Message: "warning", Level: admission.LevelWarning}})
		}
		return next(ctx)
	})
	result, body := deploymentDiagnosticsRequest(t, server, `{ deploymentDiagnostics { kind } }`)
	require.Empty(t, result.Errors, body)
	entries, ok := result.Extensions["admission"].([]any)
	require.True(t, ok, body)
	require.Len(t, entries, 1)
	entry := entries[0].(map[string]any)
	require.Equal(t, "abc123", entry["commit"])
	require.Equal(t, []any{"deploymentDiagnostics"}, entry["path"])
	require.Equal(t, []any{map[string]any{"reason": "NOTICE", "message": "warning", "level": "WARNING"}}, entry["diagnostics"])
}
