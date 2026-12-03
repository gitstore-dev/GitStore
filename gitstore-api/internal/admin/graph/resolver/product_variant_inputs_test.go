// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/client"
	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestVariantTypedInputCoercionPreservesAmountAndDefaults(t *testing.T) {
	for _, amount := range []any{"0009.9900", "0", 9.99, float64(9), 9, int64(9), json.Number("9.99"), json.Number("9"), true, nil} {
		t.Run(fmt.Sprint(amount), func(t *testing.T) {
			envelope := variantInputEnvelope()
			spec := envelope["spec"].(map[string]any)
			price := spec["pricing"].(map[string]any)["priceSet"].(map[string]any)["prices"].([]any)[0].(map[string]any)
			price["amount"] = amount
			delete(envelope, "apiVersion")
			delete(envelope, "kind")
			var input model.CreateProductVariantInput
			err := unmarshalVariantInput(t, envelope, &input)
			if _, stringAmount := amount.(string); !stringAmount {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "catalog.gitstore.dev/v1beta1", input.APIVersion)
			require.Equal(t, "ProductVariant", input.Kind)
			require.False(t, input.Spec.Inventory.Managed)
			parsed := input.Spec.Pricing.PriceSet.Prices[0]
			require.Equal(t, amount, string(parsed.Amount))
			require.Zero(t, parsed.Quantity.Min)
			require.False(t, input.Spec.Sku.IsSet())
			require.False(t, input.Body.IsSet())
		})
	}
}

func TestVariantTypedInputsRoundTripThroughCommittedAdmission(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	raw := variantInputEnvelope()
	raw["metadata"] = map[string]any{"name": "typed", "namespace": lifecycleNamespace}
	raw["body"] = "Exact\r\n\r\nbody\r\n"
	spec := raw["spec"].(map[string]any)
	spec["sku"] = " Assigned-01 "
	inventory := spec["inventory"].(map[string]any)
	inventory["policy"] = "BACKORDER"
	inventory["stockLocationRefs"] = []any{map[string]any{"name": "warehouse"}}
	price := spec["pricing"].(map[string]any)["priceSet"].(map[string]any)["prices"].([]any)[0].(map[string]any)
	price["validFromTime"] = "2026-01-01T00:00:00.000Z"
	price["validUntilTime"] = "2026-12-31T23:59:59.000Z"
	price["eligibility"] = map[string]any{
		"operator": "ALL", "constraints": []any{map[string]any{
			"name": nil, "expression": `region.code == "EU"`,
		}},
	}
	var create model.CreateProductVariantInput
	require.NoError(t, unmarshalVariantInput(t, raw, &create))
	created, err := env.service.commitProductVariantManifest(t.Context(), productVariantManifestInput{
		APIVersion: create.APIVersion, Kind: create.Kind, Metadata: create.Metadata, Spec: create.Spec, Body: create.Body,
	}, "alice", true)
	require.NoError(t, err)
	content, err := env.git.ReadFileForRepo(t.Context(), created.RepositoryID, created.SourcePath, created.GitCommitSHA)
	require.NoError(t, err)
	parsed, _, err := validate.NewParser().ParseResource(bytes.NewReader(content))
	require.NoError(t, err)
	admitted := parsed.ProductVariant.Spec
	require.Equal(t, " Assigned-01 ", admitted.SKU)
	require.Equal(t, "Exact\r\n\r\nbody\r\n", string(markdownBody(content)))
	require.False(t, admitted.Inventory.Managed)
	require.Equal(t, "backorder", admitted.Inventory.Policy)
	require.Equal(t, "warehouse", admitted.Inventory.StockLocationRefs[0].Name)
	require.Equal(t, "0009.9900", admitted.Pricing.PriceSet.Prices[0].Amount)
	require.Zero(t, admitted.Pricing.PriceSet.Prices[0].Quantity.Min)
	require.Nil(t, admitted.Pricing.PriceSet.Prices[0].Quantity.Max)
	require.Equal(t, "All", admitted.Pricing.PriceSet.Prices[0].Eligibility.Operator)
	require.Equal(t, `region.code == "EU"`, admitted.Pricing.PriceSet.Prices[0].Eligibility.Constraints[0].Expression)
	require.Equal(t, create.Spec.Pricing.PriceSet.Prices[0].ValidFromTime, admitted.Pricing.PriceSet.Prices[0].ValidFromTime)
	require.Equal(t, create.Spec.Pricing.PriceSet.Prices[0].ValidUntilTime, admitted.Pricing.PriceSet.Prices[0].ValidUntilTime)

	delete(spec, "sku")
	delete(raw, "body")
	spec["title"] = "Updated"
	var update model.UpdateProductVariantInput
	require.NoError(t, unmarshalVariantInput(t, raw, &update))
	require.False(t, update.Spec.Sku.IsSet())
	require.False(t, update.Body.IsSet())
	input := productVariantManifestInput{
		APIVersion: update.APIVersion, Kind: update.Kind, Metadata: update.Metadata, Spec: update.Spec, Body: update.Body,
	}
	updated, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", false)
	require.NoError(t, err)
	require.Equal(t, created.UID, updated.UID)
	require.Equal(t, created.SKU, updated.SKU)
	content, err = env.git.ReadFileForRepo(t.Context(), updated.RepositoryID, updated.SourcePath, updated.GitCommitSHA)
	require.NoError(t, err)
	require.Equal(t, "Exact\r\n\r\nbody\r\n", string(markdownBody(content)))

	raw["body"] = nil
	require.NoError(t, unmarshalVariantInput(t, raw, &update))
	require.True(t, update.Body.IsSet())
	input.Body = update.Body
	updated, err = env.service.commitProductVariantManifest(t.Context(), input, "alice", false)
	require.NoError(t, err)
	content, err = env.git.ReadFileForRepo(t.Context(), updated.RepositoryID, updated.SourcePath, updated.GitCommitSHA)
	require.NoError(t, err)
	require.Empty(t, markdownBody(content))

	spec["sku"] = nil
	require.NoError(t, unmarshalVariantInput(t, raw, &update))
	require.True(t, update.Spec.Sku.IsSet())
	input.Spec = update.Spec
	_, err = env.service.commitProductVariantManifest(t.Context(), input, "alice", false)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Equal(t, 3, env.git.commitCount(), "explicit removal of assigned SKU must not write Git")
}

func TestVariantTypedInputsDoNotDropMalformedPrices(t *testing.T) {
	for _, mode := range []string{"price", "strategy", "constraint"} {
		t.Run(mode, func(t *testing.T) {
			env := newCategoryLifecycleEnv(t)
			input := variantManifestInput("malformed")
			priceSet := input.Spec.Pricing.PriceSet
			switch mode {
			case "price":
				priceSet.Prices = append(priceSet.Prices, nil)
			case "strategy":
				priceSet.Prices[0].Strategy = nil
			case "constraint":
				priceSet.Prices[0].Eligibility = &model.EligibilityDefinitionInput{
					Operator: model.EligibilityOperatorAll, Constraints: []*model.PriceRuleConstraintInput{nil},
				}
			}
			returned, err := env.service.commitProductVariantManifest(t.Context(), input, "alice", true)
			require.Error(t, err)
			require.Nil(t, returned)
			require.Zero(t, env.git.commitCount())
			_, err = env.store.GetProductVariantByName(t.Context(), lifecycleNamespace, "malformed")
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func unmarshalVariantInput(t *testing.T, raw map[string]any, input any) error {
	t.Helper()
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{}))
	var decodeErr error
	called := false
	// Use the generated input registry without activating authoring mutations.
	server.AroundFields(func(ctx context.Context, _ graphql.Resolver) (any, error) {
		called = true
		decodeErr = graphql.UnmarshalInputFromContext(ctx, raw, input)
		return nil, nil
	})
	var response any
	require.NoError(t, client.New(server).Post(`query {
		productVariant(by: {id: "unread"}) { id }
	}`, &response))
	require.True(t, called)
	return decodeErr
}

func variantInputEnvelope() map[string]any {
	return map[string]any{
		"apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "ProductVariant",
		"metadata": map[string]any{"name": "variant", "namespace": "acme-store"},
		"spec": map[string]any{
			"title": "Variant", "productRef": map[string]any{"name": "parent"},
			"inventory": map[string]any{},
			"pricing": map[string]any{"priceSet": map[string]any{
				"name": "retail", "prices": []any{map[string]any{
					"name": "base", "currencyCode": "USD", "amount": "0009.9900",
					"quantity": map[string]any{}, "strategy": map[string]any{"type": "Fixed"},
				}},
			}},
		},
	}
}

func TestVariantInputSKUOmission(t *testing.T) {
	exact, empty := " AbC-01 ", ""
	for _, test := range []struct {
		name, prior, want string
		sku               graphql.Omittable[*string]
		replacement       bool
		conflict, present bool
	}{
		{name: "create omitted"},
		{name: "create null", sku: graphql.OmittableOf[*string](nil), present: true},
		{name: "create empty", sku: graphql.OmittableOf(&empty), present: true},
		{name: "create assigned", sku: graphql.OmittableOf(&exact), want: exact, present: true},
		{name: "patch omitted assigned", prior: exact, want: exact, present: true},
		{name: "patch same assigned", prior: exact, sku: graphql.OmittableOf(&exact), want: exact, present: true},
		{name: "patch clear assigned", prior: exact, sku: graphql.OmittableOf[*string](nil), conflict: true},
		{name: "patch empty assigned", prior: exact, sku: graphql.OmittableOf(&empty), conflict: true},
		{name: "patch replace assigned", prior: "old", sku: graphql.OmittableOf(&exact), conflict: true},
		{name: "replacement omitted assigned", prior: exact, replacement: true, conflict: true},
		{name: "replacement same assigned", prior: exact, sku: graphql.OmittableOf(&exact), replacement: true, want: exact, present: true},
		{name: "replacement unassigned", replacement: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			envelope := variantInputEnvelope()
			before, err := json.Marshal(envelope)
			require.NoError(t, err)
			manifest, err := renderProductVariantInput(envelope, test.prior, nil, test.sku, graphql.Omittable[*string]{}, test.replacement)
			if test.conflict {
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.Nil(t, manifest)
			} else {
				require.NoError(t, err)
				parsed, _, err := validate.NewParser().ParseResource(bytes.NewReader(manifest))
				require.NoError(t, err)
				require.Equal(t, test.want, parsed.ProductVariant.Spec.SKU)
				var emitted map[string]any
				frontmatter := strings.SplitN(string(manifest), "---\n", 3)[1]
				require.NoError(t, yaml.Unmarshal([]byte(frontmatter), &emitted))
				_, present := emitted["spec"].(map[string]any)["sku"]
				require.Equal(t, test.present, present)
			}
			after, err := json.Marshal(envelope)
			require.NoError(t, err)
			require.Equal(t, before, after, "serialization must not mutate the caller input")
		})
	}
}

func TestVariantInputBodyAndDefaults(t *testing.T) {
	empty, replacement := "", "Replacement\n\nbody\n"
	for _, test := range []struct {
		name        string
		body        graphql.Omittable[*string]
		want        string
		replacement bool
	}{
		{name: "omitted", want: "Original\r\n\r\nbody\r\n"},
		{name: "null", body: graphql.OmittableOf[*string](nil)},
		{name: "empty", body: graphql.OmittableOf(&empty)},
		{name: "replacement", body: graphql.OmittableOf(&replacement), want: replacement},
		{name: "full replacement omitted", replacement: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			priorBody := []byte("Original\r\n\r\nbody\r\n")
			before := bytes.Clone(priorBody)
			manifest, err := renderProductVariantInput(variantInputEnvelope(), "", priorBody, graphql.Omittable[*string]{}, test.body, test.replacement)
			require.NoError(t, err)
			require.Equal(t, test.want, string(markdownBody(manifest)))
			require.Equal(t, before, priorBody)
			parsed, _, err := validate.NewParser().ParseResource(bytes.NewReader(manifest))
			require.NoError(t, err)
			require.False(t, parsed.ProductVariant.Spec.Inventory.Managed)
			price := parsed.ProductVariant.Spec.Pricing.PriceSet.Prices[0]
			require.Zero(t, price.Quantity.Min)
			require.Nil(t, price.Quantity.Max)
			require.Equal(t, "0009.9900", price.Amount)
		})
	}
}

func TestVariantInputRequiresSpecObject(t *testing.T) {
	for _, envelope := range []map[string]any{nil, {}, {"spec": nil}, {"spec": "invalid"}} {
		manifest, err := renderProductVariantInput(envelope, "", nil, graphql.Omittable[*string]{}, graphql.Omittable[*string]{}, false)
		require.ErrorContains(t, err, "spec")
		require.Nil(t, manifest)
	}
}
