// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/validator/rules"
)

func productContractSchema(t *testing.T) *ast.Schema {
	t.Helper()
	return generated.NewExecutableSchema(generated.Config{Resolvers: &Resolver{}}).Schema()
}

func TestProductLifecycleSchemaContract(t *testing.T) {
	schema := productContractSchema(t)

	for _, inputName := range []string{"CreateProductInput", "UpdateProductInput"} {
		requireGraphQLField(t, schema, inputName, "apiVersion", "String!")
		requireGraphQLField(t, schema, inputName, "kind", "String!")
		requireGraphQLField(t, schema, inputName, "metadata", "ObjectMetaInput!")
		requireGraphQLField(t, schema, inputName, "spec", "ProductSpecInput!")
		assert.Nil(t, schema.Types[inputName].Fields.ForName("repository"), "%s must route through persisted provenance", inputName)
		assert.Nil(t, schema.Types[inputName].Fields.ForName("path"), "%s must route through persisted provenance", inputName)
	}

	requireGraphQLField(t, schema, "DeleteProductInput", "id", "ID!")
	deleteID := schema.Types["DeleteProductInput"].Fields.ForName("id")
	require.NotNil(t, deleteID.Description)
	assert.Contains(t, deleteID.Description, "Opaque global Product Node ID")
	assert.Nil(t, schema.Types["DeleteProductInput"].Fields.ForName("uid"))
	assert.Nil(t, schema.Types["DeleteProductInput"].Fields.ForName("namespace"))
	assert.Nil(t, schema.Types["DeleteProductInput"].Fields.ForName("name"))
	requireGraphQLField(t, schema, "DeleteProductPayload", "product", "Product")
	requireGraphQLField(t, schema, "DeleteProductPayload", "outcome", "ResourceDeletionOutcome!")
	requireGraphQLField(t, schema, "Mutation", "createProduct", "CreateProductPayload!")
	requireGraphQLField(t, schema, "Mutation", "updateProduct", "UpdateProductPayload!")
	requireGraphQLField(t, schema, "Mutation", "deleteProduct", "DeleteProductPayload!")

	outcome := schema.Types["ResourceDeletionOutcome"]
	require.NotNil(t, outcome)
	assert.Equal(t, ast.Enum, outcome.Kind)
	assert.NotNil(t, outcome.EnumValues.ForName("TERMINATION_STARTED"))
	assert.NotNil(t, outcome.EnumValues.ForName("ALREADY_TERMINATING"))

	requireGraphQLField(t, schema, "ProductSpec", "lifecycle", "ProductLifecycleSpec!")
	requireGraphQLField(t, schema, "ProductSpecInput", "lifecycle", "ProductLifecycleSpecInput")
	requireGraphQLField(t, schema, "ProductLifecycleSpec", "state", "ProductLifecycleState!")
}

func TestKeyedProductOptionsComposedSchemaContract(t *testing.T) {
	schema := productContractSchema(t)
	mutation := `mutation {
		createProduct(input: {
			apiVersion: "catalog.gitstore.dev/v1beta1", kind: "Product",
			metadata: {name: "tee", namespace: "shop"},
			spec: {title: "Choice", options: [{
				key: "size", inline: {title: "Size", dataType: CHOICE,
					values: [{key: "m", title: "Medium"}]}
			}]}
		}) { product { spec { title options { key inline { title dataType values { key title } } } } } }
	}`
	_, issues := gqlparser.LoadQueryWithRules(schema, mutation, rules.NewDefaultRules())
	require.Empty(t, issues)
	_, issues = gqlparser.LoadQueryWithRules(schema, `{productVariant(by: {id: "opaque"}) {
		spec { title selectedOptions { optionKey valueKey } }
	}}`, rules.NewDefaultRules())
	require.Empty(t, issues)
	for _, query := range []string{
		`mutation {createProduct(input: {apiVersion: "catalog.gitstore.dev/v1beta1", kind: "Product",
			metadata: {name: "tee", namespace: "shop"},
			spec: {title: "Tee", options: [{name: "size", values: ["M"]}]}
		}) {product {id}}}`,
		`{productVariant(by: {id: "opaque"}) {spec {selectedOptions {name value}}}}`,
	} {
		_, issues := gqlparser.LoadQueryWithRules(schema, query, rules.NewDefaultRules())
		require.NotEmpty(t, issues, "legacy option fields must not survive alongside the keyed contract")
	}
}

func TestProductLifecycleDefaultsActiveForLegacyProducts(t *testing.T) {
	spec := specFromJSON(nil)
	require.NotNil(t, spec.Lifecycle)
	assert.Equal(t, model.ProductLifecycleStateActive, spec.Lifecycle.State)
}
