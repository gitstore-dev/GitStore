// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

func selfReviewSchemaContract(schema *ast.Schema) error {
	families := map[string]map[string]string{
		"CurrentUser":                      {"apiVersion": "String!", "kind": "String!", "metadata": "ObjectMeta", "subject": "String!", "selfAccessReviews": "[SelfSubjectAccessReview]!"},
		"SelfSubjectAccessReviewInput":     {"apiVersion": "String!", "kind": "String!", "metadata": "ObjectMetaInput", "spec": "SelfSubjectAccessReviewSpecInput!"},
		"SelfSubjectAccessReviewSpecInput": {"action": "String!", "target": "SelfAccessReviewTargetInput"},
		"SelfAccessReviewTargetInput":      {"id": "ID", "namespacePath": "ResourceNamespacePath", "inNamespace": "NamespaceBy"},
		"ResourceNamespacePath":            {"namespace": "String!", "name": "String!"},
		"SelfSubjectAccessReview":          {"apiVersion": "String!", "kind": "String!", "metadata": "ObjectMeta", "spec": "SelfSubjectAccessReviewSpec!", "status": "SelfSubjectAccessReviewStatus!"},
		"SelfSubjectAccessReviewSpec":      {"principal": "SubjectAccessReviewPrincipal!", "action": "String!", "targetRef": "CatalogObjectReference"},
		"SelfSubjectAccessReviewStatus":    {"observedGeneration": "Int", "lastAppliedRevision": "String", "conditions": "[Condition!]!", "resolved": "SubjectAccessReviewStatus!"},
	}
	for name, fields := range families {
		definition := schema.Types[name]
		if definition == nil || len(definition.Fields) != len(fields) {
			return fmt.Errorf("%s has unclassified fields", name)
		}
		for field, expected := range fields {
			actual := definition.Fields.ForName(field)
			if actual == nil || actual.Type.String() != expected {
				return fmt.Errorf("%s.%s has incompatible type", name, field)
			}
		}
	}
	query := schema.Types["Query"].Fields.ForName("me")
	reviews := schema.Types["CurrentUser"].Fields.ForName("selfAccessReviews")
	if query == nil || query.Type.String() != "CurrentUser" || len(query.Arguments) != 0 ||
		len(reviews.Arguments) != 1 || reviews.Arguments[0].Name != "reviews" ||
		reviews.Arguments[0].Type.String() != "[SelfSubjectAccessReviewInput!]!" {
		return fmt.Errorf("self-review query classification changed")
	}
	input := schema.Types["SelfSubjectAccessReviewInput"]
	for field, expected := range map[string]string{"apiVersion": `"authorization.gitstore.dev/v1beta1"`, "kind": `"SelfSubjectAccessReview"`} {
		value := input.Fields.ForName(field).DefaultValue
		if value == nil || value.String() != expected {
			return fmt.Errorf("%s default changed", field)
		}
	}
	if schema.Types["SelfAccessReviewTargetInput"].Directives.ForName("oneOf") == nil {
		return fmt.Errorf("selector must be oneOf")
	}
	return nil
}

func TestSelfReviewSchemaClassificationRejectsDrift(t *testing.T) {
	require.NoError(t, selfReviewSchemaContract(namespaceContractSchema(t)))
	for _, tc := range []struct {
		name   string
		mutate func(*ast.Schema)
	}{
		{"missing metadata", func(s *ast.Schema) { s.Types["SelfSubjectAccessReview"].Fields.ForName("metadata").Name = "removed" }},
		{"missing discriminator default", func(s *ast.Schema) { s.Types["SelfSubjectAccessReviewInput"].Fields.ForName("kind").DefaultValue = nil }},
		{"parallel body", func(s *ast.Schema) {
			s.Types["SelfSubjectAccessReview"].Fields = append(s.Types["SelfSubjectAccessReview"].Fields, &ast.FieldDefinition{Name: "subject", Type: ast.NonNullNamedType("String", nil)})
		}},
		{"wrong status", func(s *ast.Schema) {
			s.Types["SelfSubjectAccessReviewStatus"].Fields.ForName("resolved").Type = ast.NamedType("String", nil)
		}},
		{"identity override", func(s *ast.Schema) {
			s.Types["SelfSubjectAccessReviewSpecInput"].Fields = append(s.Types["SelfSubjectAccessReviewSpecInput"].Fields, &ast.FieldDefinition{Name: "groups", Type: ast.NamedType("String", nil)})
		}},
		{"missing oneOf", func(s *ast.Schema) { s.Types["SelfAccessReviewTargetInput"].Directives = nil }},
		{"query wrapper", func(s *ast.Schema) {
			s.Types["CurrentUser"].Fields.ForName("selfAccessReviews").Type = ast.NamedType("String", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := namespaceContractSchema(t)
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
			schema := &copySchema
			tc.mutate(schema)
			require.Error(t, selfReviewSchemaContract(schema))
		})
	}
}

func TestSelfAccessReviewSchemaUsesVersionedSelectorOnlyContracts(t *testing.T) {
	schema := namespaceContractSchema(t)
	requireGraphQLField(t, schema, "Query", "me", "CurrentUser")
	requireGraphQLField(t, schema, "CurrentUser", "apiVersion", "String!")
	requireGraphQLField(t, schema, "CurrentUser", "kind", "String!")
	requireGraphQLField(t, schema, "CurrentUser", "metadata", "ObjectMeta")
	requireGraphQLField(t, schema, "CurrentUser", "subject", "String!")
	reviews := requireGraphQLField(t, schema, "CurrentUser", "selfAccessReviews", "[SelfSubjectAccessReview]!")
	require.Len(t, reviews.Arguments, 1)
	require.Equal(t, "reviews", reviews.Arguments[0].Name)
	require.Equal(t, "[SelfSubjectAccessReviewInput!]!", reviews.Arguments[0].Type.String())

	currentUser := schema.Types["CurrentUser"]
	for _, forbidden := range []string{"spec", "status", "groups"} {
		require.Nil(t, currentUser.Fields.ForName(forbidden))
	}

	input := schema.Types["SelfSubjectAccessReviewInput"]
	require.Equal(t, `"authorization.gitstore.dev/v1beta1"`, input.Fields.ForName("apiVersion").DefaultValue.String())
	require.Equal(t, `"SelfSubjectAccessReview"`, input.Fields.ForName("kind").DefaultValue.String())
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewInput", "metadata", "ObjectMetaInput")
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewInput", "spec", "SelfSubjectAccessReviewSpecInput!")
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewSpecInput", "action", "String!")
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewSpecInput", "target", "SelfAccessReviewTargetInput")
	requireGraphQLField(t, schema, "SelfAccessReviewTargetInput", "id", "ID")
	requireGraphQLField(t, schema, "SelfAccessReviewTargetInput", "namespacePath", "ResourceNamespacePath")
	requireGraphQLField(t, schema, "SelfAccessReviewTargetInput", "inNamespace", "NamespaceBy")
	requireGraphQLField(t, schema, "ResourceNamespacePath", "namespace", "String!")
	requireGraphQLField(t, schema, "ResourceNamespacePath", "name", "String!")
	require.NotNil(t, schema.Types["SelfAccessReviewTargetInput"].Directives.ForName("oneOf"))

	review := schema.Types["SelfSubjectAccessReview"]
	for _, field := range []string{"apiVersion", "kind", "metadata", "spec", "status"} {
		require.NotNil(t, review.Fields.ForName(field))
	}
	require.Len(t, review.Fields, 5)
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewSpec", "principal", "SubjectAccessReviewPrincipal!")
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewSpec", "action", "String!")
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewSpec", "targetRef", "CatalogObjectReference")
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewStatus", "conditions", "[Condition!]!")
	requireGraphQLField(t, schema, "SelfSubjectAccessReviewStatus", "resolved", "SubjectAccessReviewStatus!")
	for _, wrapper := range []string{"SelfAccessReviewBatchInput", "SelfAccessReviewCheckInput", "SelfSubjectAccessReviewPayload"} {
		require.Nil(t, schema.Types[wrapper])
	}
}

func TestSelfReviewInputAndOutputDoNotDuplicateSharedMetadataOrReferences(t *testing.T) {
	schema := namespaceContractSchema(t)
	for _, field := range schema.Types["SelfSubjectAccessReviewInput"].Fields {
		if field.Name == "metadata" {
			require.Equal(t, "ObjectMetaInput", field.Type.Name())
		}
	}
	require.Equal(t, "ObjectMeta", schema.Types["SelfSubjectAccessReview"].Fields.ForName("metadata").Type.Name())
	require.Equal(t, "CatalogObjectReference", schema.Types["SelfSubjectAccessReviewSpec"].Fields.ForName("targetRef").Type.Name())

	for _, field := range schema.Types["SelfSubjectAccessReviewStatus"].Fields {
		if field.Name == "observedGeneration" || field.Name == "lastAppliedRevision" {
			require.False(t, field.Type.NonNull)
		}
	}
}
