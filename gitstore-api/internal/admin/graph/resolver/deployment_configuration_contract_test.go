// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"fmt"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admissionreport"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/validator/rules"
)

func TestDeploymentConfigurationPreservesAdmissionExtensions(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}}
	root := deploymentDiagnosticsRoot(t, provider)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	server.Use(admissionreport.Extension{})
	guard := security.NewAuthorizeWithStore(root.registry, root.store, nil)
	server.AroundFields(guard.GraphQLFieldAuthorizer)
	server.AroundFields(func(ctx context.Context, next graphql.Resolver) (any, error) {
		if graphql.GetFieldContext(ctx).Field.Name == "deploymentConfiguration" {
			admissionreport.Report(ctx, "abc123", []admission.Diagnostic{{Reason: "NOTICE", Message: "warning", Level: admission.LevelWarning}})
		}
		return next(ctx)
	})
	response, body := deploymentDiagnosticsRequest(t, server, `{ deploymentConfiguration { kind } }`)
	require.Empty(t, response.Errors, body)
	entries, ok := response.Extensions["admission"].([]any)
	require.True(t, ok, body)
	require.Len(t, entries, 1)
	entry := entries[0].(map[string]any)
	require.Equal(t, "abc123", entry["commit"])
	require.Equal(t, []any{"deploymentConfiguration"}, entry["path"])
}

func configurationSchemaContract(schema *ast.Schema) error {
	families := map[string]map[string]string{
		"DeploymentConfiguration":         {"apiVersion": "String!", "kind": "String!", "metadata": "ObjectMeta", "status": "DeploymentConfigurationStatus!"},
		"DeploymentConfigurationStatus":   {"observedGeneration": "Int", "lastAppliedRevision": "String", "conditions": "[Condition!]!", "resolved": "DeploymentConfigurationResolved!"},
		"DeploymentConfigurationResolved": {"entries": "[DeploymentConfigurationEntry!]!"},
		"DeploymentConfigurationEntry":    {"key": "String!", "state": "DeploymentConfigurationState!", "missingFields": "[String!]!"},
	}
	for name, fields := range families {
		definition := schema.Types[name]
		if definition == nil || len(definition.Fields) != len(fields) {
			return fmt.Errorf("%s has unclassified fields", name)
		}
		for name, expected := range fields {
			field := definition.Fields.ForName(name)
			if field == nil || field.Type.String() != expected {
				return fmt.Errorf("invalid %s field", name)
			}
		}
	}
	query := schema.Types["Query"].Fields.ForName("deploymentConfiguration")
	if query == nil || query.Type.String() != "DeploymentConfiguration" || len(query.Arguments) != 0 ||
		schema.Types["DeploymentConfigurationInput"] != nil || schema.Types["DeploymentConfigurationPayload"] != nil {
		return fmt.Errorf("invalid configuration query")
	}
	enum := schema.Types["DeploymentConfigurationState"]
	if enum == nil || len(enum.EnumValues) != 3 || enum.EnumValues.ForName("CONFIGURED") == nil ||
		enum.EnumValues.ForName("MISSING") == nil || enum.EnumValues.ForName("DISABLED") == nil {
		return fmt.Errorf("invalid configuration states")
	}
	return nil
}

func TestDeploymentConfigurationSchemaRejectsDrift(t *testing.T) {
	require.NoError(t, configurationSchemaContract(productContractSchema(t)))
	for _, test := range []struct {
		name   string
		mutate func(*ast.Schema)
	}{
		{"missing metadata", func(s *ast.Schema) { s.Types["DeploymentConfiguration"].Fields.ForName("metadata").Name = "removed" }},
		{"parallel body", func(s *ast.Schema) {
			s.Types["DeploymentConfiguration"].Fields = append(s.Types["DeploymentConfiguration"].Fields, &ast.FieldDefinition{Name: "entries", Type: ast.NamedType("String", nil)})
		}},
		{"wrong status", func(s *ast.Schema) {
			s.Types["DeploymentConfigurationStatus"].Fields.ForName("resolved").Type = ast.NamedType("String", nil)
		}},
		{"query wrapper", func(s *ast.Schema) {
			s.Types["Query"].Fields.ForName("deploymentConfiguration").Type = ast.NamedType("String", nil)
		}},
		{"secret field", func(s *ast.Schema) {
			s.Types["DeploymentConfigurationEntry"].Fields = append(s.Types["DeploymentConfigurationEntry"].Fields, &ast.FieldDefinition{Name: "secret", Type: ast.NamedType("String", nil)})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			original := productContractSchema(t)
			copySchema := *original
			copySchema.Types = make(map[string]*ast.Definition, len(original.Types))
			for name, definition := range original.Types {
				copyDefinition := *definition
				copyDefinition.Fields = make(ast.FieldList, len(definition.Fields))
				for i, field := range definition.Fields {
					copyField := *field
					copyDefinition.Fields[i] = &copyField
				}
				copySchema.Types[name] = &copyDefinition
			}
			test.mutate(&copySchema)
			require.Error(t, configurationSchemaContract(&copySchema))
		})
	}
}

func TestDeploymentConfigurationSchemaContract(t *testing.T) {
	schema := productContractSchema(t)
	field := requireGraphQLField(t, schema, "Query", "deploymentConfiguration", "DeploymentConfiguration")
	require.Empty(t, field.Arguments)
	for name, typ := range map[string]string{
		"apiVersion": "String!", "kind": "String!", "metadata": "ObjectMeta", "status": "DeploymentConfigurationStatus!",
	} {
		requireGraphQLField(t, schema, "DeploymentConfiguration", name, typ)
	}
	require.Len(t, schema.Types["DeploymentConfiguration"].Fields, 4)
	for name, typ := range map[string]string{
		"observedGeneration": "Int", "lastAppliedRevision": "String", "conditions": "[Condition!]!", "resolved": "DeploymentConfigurationResolved!",
	} {
		requireGraphQLField(t, schema, "DeploymentConfigurationStatus", name, typ)
	}
	require.Len(t, schema.Types["DeploymentConfigurationStatus"].Fields, 4)
	requireGraphQLField(t, schema, "DeploymentConfigurationResolved", "entries", "[DeploymentConfigurationEntry!]!")
	require.Len(t, schema.Types["DeploymentConfigurationResolved"].Fields, 1)
	for name, typ := range map[string]string{"key": "String!", "state": "DeploymentConfigurationState!", "missingFields": "[String!]!"} {
		requireGraphQLField(t, schema, "DeploymentConfigurationEntry", name, typ)
	}
	require.Len(t, schema.Types["DeploymentConfigurationEntry"].Fields, 3)
	require.Nil(t, schema.Types["DeploymentConfigurationInput"])
	require.Nil(t, schema.Types["DeploymentConfigurationPayload"])
}

func TestDeploymentConfigurationInvalidQueriesHaveNoEffects(t *testing.T) {
	provider := &deploymentDiagnosticsProvider{granted: map[string]bool{"deployment.configuration.read": true}}
	server := deploymentDiagnosticsFixture(t, provider)
	for _, query := range []string{
		`{ deploymentConfiguration(kind:"bad") { kind } }`,
		`{ deploymentConfiguration { entries { key } } }`,
		`{ deploymentConfiguration { status { resolved { entries { secret } } } } }`,
	} {
		t.Run(query, func(t *testing.T) {
			_, issues := gqlparser.LoadQueryWithRules(productContractSchema(t), query, rules.NewDefaultRules())
			require.NotEmpty(t, issues)
			before := provider.calls.Load()
			result, body := deploymentDiagnosticsRequest(t, server, query)
			require.NotEmpty(t, result.Errors, body)
			require.Equal(t, before, provider.calls.Load())
		})
	}
}
