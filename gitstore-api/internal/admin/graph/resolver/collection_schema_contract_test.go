// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/validator/rules"
)

// Spec 068: Collection authoring is typed GraphQL, and spec.targetRef is a
// Product resource-type descriptor (apiVersion and kind only), never an
// object reference.
func TestCollectionAuthoringSchemaContract(t *testing.T) {
	schema := productContractSchema(t)

	requireGraphQLField(t, schema, "Mutation", "createCollection", "CreateCollectionPayload!")
	requireGraphQLField(t, schema, "Mutation", "updateCollection", "UpdateCollectionPayload!")
	requireGraphQLField(t, schema, "CreateCollectionPayload", "collection", "Collection")
	requireGraphQLField(t, schema, "UpdateCollectionPayload", "collection", "Collection")

	for _, input := range []string{"CreateCollectionInput", "UpdateCollectionInput"} {
		requireGraphQLField(t, schema, input, "apiVersion", "String!")
		requireGraphQLField(t, schema, input, "kind", "String!")
		requireGraphQLField(t, schema, input, "metadata", "ObjectMetaInput!")
		requireGraphQLField(t, schema, input, "spec", "CollectionSpecInput!")
		requireGraphQLField(t, schema, input, "body", "String")
		require.Nil(t, schema.Types[input].Fields.ForName("repository"), "%s must route through provenance", input)
		require.Nil(t, schema.Types[input].Fields.ForName("path"), "%s must route through provenance", input)
	}

	requireGraphQLField(t, schema, "CollectionSpecInput", "title", "String!")
	requireGraphQLField(t, schema, "CollectionSpecInput", "selector", "LabelSelectorInput")
	requireGraphQLField(t, schema, "CollectionSpecInput", "targetRef", "CollectionTargetTypeInput")
	requireGraphQLField(t, schema, "CollectionSpecInput", "media", "[MediaDefinitionInput!]")
	requireGraphQLField(t, schema, "CollectionSpec", "targetRef", "CollectionTargetType")

	for _, name := range []string{"CollectionTargetTypeInput", "CollectionTargetType"} {
		definition := schema.Types[name]
		require.NotNil(t, definition, name)
		requireGraphQLField(t, schema, name, "apiVersion", "String")
		requireGraphQLField(t, schema, name, "kind", "String!")
		require.Len(t, definition.Fields, 2, "%s identifies a type, not an object: only apiVersion and kind", name)
	}
	require.Nil(t, schema.Types["CollectionSpecInput"].Fields.ForName("manualMembers"))
}

func TestCollectionTargetRefInputRejectsInstanceFields(t *testing.T) {
	schema := productContractSchema(t)
	for field, value := range map[string]string{"name": `"tee"`, "namespace": `"shop"`, "uid": `"u"`, "resourceVersion": `"1"`, "fieldPath": `"spec"`} {
		query := `mutation { createCollection(input: {metadata: {name: "c", namespace: "shop"},
			spec: {title: "C", targetRef: {kind: "Product", ` + field + `: ` + value + `}}}) { collection { id } } }`
		_, errs := gqlparser.LoadQueryWithRules(schema, query, rules.NewDefaultRules())
		require.NotEmpty(t, errs, "targetRef.%s must not be part of the type-only input", field)
	}
	_, errs := gqlparser.LoadQueryWithRules(schema, `mutation { createCollection(input: {metadata: {name: "c", namespace: "shop"},
		spec: {title: "C", targetRef: {apiVersion: "catalog.gitstore.dev/v1beta1", kind: "Product"}}}) { collection { id } } }`, rules.NewDefaultRules())
	require.Empty(t, errs)
}
