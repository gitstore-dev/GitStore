// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

const projectedPricingFixture = `{"priceSet":{"name":"retail","prices":[{"name":"base","currencyCode":"USD","amount":"9007199254740993.00000001","strategy":{"type":"fixedUnitPrice"},"eligibility":{"operator":"All","constraints":[{"name":null,"expression":"region.code == \"US\""}]}}]}}`

func TestVariantOptionalSKUProjection(t *testing.T) {
	exact := " AbC-01 "
	for _, test := range []struct {
		source string
		want   *string
	}{
		{source: `{}`},
		{source: `{"sku":null}`},
		{source: `{"sku":""}`},
		{source: `{"sku":" AbC-01 "}`, want: &exact},
	} {
		t.Run(test.source, func(t *testing.T) {
			spec, err := variantSpecFromJSON(json.RawMessage(test.source))
			require.NoError(t, err)
			if test.want == nil {
				require.Nil(t, spec.Sku, "unassigned SKU must expose GraphQL null, not an empty placeholder")
			} else {
				require.Equal(t, test.want, spec.Sku, "assigned SKU text must remain exact")
			}
		})
	}
	spec, err := variantSpecFromJSON(json.RawMessage(`{"sku":123}`))
	require.Error(t, err)
	require.Nil(t, spec)
}

func TestVariantUnassignedSKUGraphQL(t *testing.T) {
	store, _ := newGlobalIDTestResolver(t)
	seedGlobalIDTestData(t, t.Context(), store)
	require.NoError(t, store.CreateNamespace(t.Context(), namespaceContractFixture("00000000-0000-0000-0000-000000000008", "test-store")))
	registry := auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
	root, err := NewResolver(ResolverDeps{Store: store, Registry: registry, Logger: zap.NewNop()})
	require.NoError(t, err)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	authorizer := security.NewAuthorizeWithStore(registry, store, zap.NewNop())
	server.AroundFields(authorizer.GraphQLFieldAuthorizer)
	for index, sku := range []string{"", `,"sku":null`, `,"sku":""`, `,"sku":" AbC-01 "`} {
		variant := &datastore.ProductVariant{UID: uuid.NewString(), Namespace: "test-store", Name: fmt.Sprintf("optional-sku-%d", index),
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", ResourceVersion: "1", Generation: 1,
			ProductRefName: "product-1", Spec: json.RawMessage(`{"title":"Variant","productRef":{"name":"product-1"}` + sku + `}`)}
		if index == 3 {
			variant.SKU = " AbC-01 "
		}
		require.NoError(t, store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(variant)))
		query := fmt.Sprintf(`{productVariant(by:{id:%q}){spec{sku}}}`, mustEncodeNodeID(nodeKindProductVariant, variant.UID))
		payload, err := json.Marshal(map[string]string{"query": query})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		request = request.WithContext(auth.ContextWithPrincipal(request.Context(), &auth.Principal{Subject: "reader", AuthMethod: "bearer"}))
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code)
		want := `{"data":{"productVariant":{"spec":{"sku":null}}}}`
		if index == 3 {
			want = `{"data":{"productVariant":{"spec":{"sku":" AbC-01 "}}}}`
		}
		require.JSONEq(t, want, response.Body.String())
	}
}

func TestVariantSpecPriceProjectionNeverDefaultsOrDrops(t *testing.T) {
	raw := `{"pricing":` + projectedPricingFixture + `}`
	spec, err := variantSpecFromJSON(json.RawMessage(raw))
	require.NoError(t, err)
	price := spec.Pricing.PriceSet.Prices[0]
	require.Equal(t, "9007199254740993.00000001", price.Amount.String())
	require.Nil(t, price.Eligibility.Constraints[0].Name)
	require.Equal(t, `region.code == "US"`, price.Eligibility.Constraints[0].Expression)
	for _, invalid := range []string{
		strings.Replace(raw, `"9007199254740993.00000001"`, `"not-money"`, 1),
		strings.Replace(raw, `"9007199254740993.00000001"`, `null`, 1),
		strings.Replace(raw, `"expression":"region.code == \"US\""`, `"expression":null`, 1),
		strings.Replace(raw, `"operator":"All"`, `"operator":"unknown"`, 1),
	} {
		projected, err := variantSpecFromJSON(json.RawMessage(invalid))
		require.ErrorContains(t, err, "spec.pricing")
		require.Nil(t, projected)
	}
}

func TestVariantPricingGraphQLIsLazyAcrossCurrentReadEntrypoints(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		t.Run(fmt.Sprint("malformed=", malformed), func(t *testing.T) {
			store, _ := newGlobalIDTestResolver(t)
			require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
				UID: "00000000-0000-0000-0000-000000000008", Name: "test-store",
			}))
			seedGlobalIDTestData(t, t.Context(), store)
			variant, err := store.GetProductVariant(t.Context(), globalIDTestVariantUID)
			require.NoError(t, err)
			pricing := projectedPricingFixture
			if malformed {
				pricing = strings.Replace(pricing, `"9007199254740993.00000001"`, `"not-money"`, 1)
			}
			variant.Spec = json.RawMessage(`{"title":"Variant","sku":"sku-1","productRef":{"name":"product-1"},"pricing":` + pricing + `}`)
			variant.Status = json.RawMessage(`{"observedGeneration":7,"conditions":[{"type":"PricingAccepted","status":"True"},{"type":"Ready","status":"True"}]}`)
			variant.OwnerReferences = json.RawMessage(`[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"product-1","uid":"` + globalIDTestProductUID + `"}]`)
			expectedVersion := variant.ResourceVersion
			datastore.AdvanceProductVariantSystemVersion(variant)
			require.NoError(t, store.UpdateProductVariant(t.Context(), variant, expectedVersion))
			root, err := NewResolver(ResolverDeps{Store: store, Registry: auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil), Logger: zap.NewNop()})
			require.NoError(t, err)
			middleware := security.NewAuthorizeWithStore(auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil), store, zap.NewNop())
			server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
			server.AroundFields(middleware.GraphQLFieldAuthorizer)
			id := mustEncodeNodeID(nodeKindProductVariant, variant.UID)
			entries := []string{
				fmt.Sprintf(`productVariant(by:{id:%q}) { %%s }`, id),
				`productVariant(by:{namespacePath:{namespace:"test-store",name:"variant-1"}}) { %s }`,
				fmt.Sprintf(`node(id:%q) { ... on ProductVariant { %%s } }`, id),
				fmt.Sprintf(`nodes(ids:[%q]) { ... on ProductVariant { %%s } }`, id),
				`productVariants(namespace:"test-store",first:10) { edges { node { %s } } }`,
				fmt.Sprintf(`product(by:{id:%q}) { productVariants(first:10) { edges { node { %%s } } } }`, mustEncodeNodeID(nodeKindProduct, globalIDTestProductUID)),
			}
			for i, entry := range entries {
				for _, monetary := range []bool{false, true} {
					t.Run(fmt.Sprintf("entry=%d/monetary=%t", i, monetary), func(t *testing.T) {
						fields := `id metadata {name} status {observedGeneration conditions {type status reason}}`
						if monetary {
							fields += ` spec {pricing {priceSet {prices {amount}}}}`
						}
						payload, err := json.Marshal(map[string]string{"query": "{" + fmt.Sprintf(entry, fields) + "}"})
						require.NoError(t, err)
						request := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(payload))
						request.Header.Set("Content-Type", "application/json")
						request = request.WithContext(auth.ContextWithPrincipal(request.Context(), &auth.Principal{Subject: "reader", AuthMethod: "bearer"}))
						response := httptest.NewRecorder()
						server.ServeHTTP(response, request)
						require.Equal(t, http.StatusOK, response.Code)
						var result struct {
							Data   json.RawMessage `json:"data"`
							Errors gqlerror.List   `json:"errors"`
						}
						require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
						if malformed && monetary {
							require.Len(t, result.Errors, 1, response.Body.String())
							require.Contains(t, result.Errors[0].Message, "ProductVariant test-store/variant-1")
							require.Contains(t, result.Errors[0].Message, "spec.pricing")
							require.Equal(t, ast.PathName("spec"), result.Errors[0].Path[len(result.Errors[0].Path)-1])
							require.NotContains(t, string(result.Data), `"amount"`)
						} else {
							require.Empty(t, result.Errors, response.Body.String())
							require.Contains(t, string(result.Data), `"observedGeneration":7`)
							require.Contains(t, string(result.Data), `"reason":"PricingValidationRequired"`)
							require.NotContains(t, string(result.Data), `"status":"TRUE"`)
							if monetary {
								require.Contains(t, string(result.Data), `"amount":"9007199254740993.00000001"`)
							}
						}
					})
				}
			}
		})
	}
}

func TestVariantPricingTypedAndGenericWatchKeepHistoricalSourceLazy(t *testing.T) {
	_, root := newGlobalIDTestResolver(t)
	for _, malformed := range []bool{false, true} {
		pricing := projectedPricingFixture
		if malformed {
			pricing = strings.Replace(pricing, `"9007199254740993.00000001"`, `"not-money"`, 1)
		}
		variant := &datastore.ProductVariant{
			UID: globalIDTestVariantUID, Namespace: "test-store", Name: "variant-1", Kind: "ProductVariant",
			Spec: json.RawMessage(`{"pricing":` + pricing + `}`), Status: json.RawMessage(`{"observedGeneration":7}`),
		}
		payload, err := json.Marshal(variant)
		require.NoError(t, err)
		original := bytes.Clone(payload)
		event := datastore.ResourceWatchEvent{Type: datastore.ResourceWatchAdded, Kind: "ProductVariant", Namespace: variant.Namespace, Name: variant.Name, Payload: payload}
		typed, err := productVariantJournalEventToGraphQL(event)
		require.NoError(t, err)
		require.Equal(t, int32(7), typed.ProductVariant.Status.ObservedGeneration)
		require.Nil(t, typed.ProductVariant.Spec, "journal conversion must not eagerly hydrate monetary data")
		spec, err := root.ProductVariant().Spec(t.Context(), typed.ProductVariant)
		if malformed {
			require.ErrorContains(t, err, "spec.pricing")
			require.Nil(t, spec)
		} else {
			require.NoError(t, err)
			require.Equal(t, "9007199254740993.00000001", spec.Pricing.PriceSet.Prices[0].Amount.String())
		}
		generic, err := catalogTargetJournalEventToGeneric("ProductVariant", event)
		require.NoError(t, err)
		require.Equal(t, "variant-1", generic.Name)
		object, err := root.WatchEvent().Object(t.Context(), generic)
		if malformed {
			require.ErrorContains(t, err, "spec.pricing")
			require.Nil(t, object)
		} else {
			require.NoError(t, err)
			raw, err := json.Marshal(object)
			require.NoError(t, err)
			require.Contains(t, string(raw), `"amount":"9007199254740993.00000001"`)
		}
		require.Nil(t, generic.Object["spec"], "field resolution must not mutate the shared projection")
		require.Equal(t, original, []byte(event.Payload), "projection must not rewrite the durable event")
	}
}
