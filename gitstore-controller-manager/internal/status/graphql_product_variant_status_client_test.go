// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package status_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func TestVariantCompletionRequiresExactRetiredIDResponse(t *testing.T) {
	for _, response := range []string{
		`{"data":{"completeProductVariantDeletion":{"id":"opaque-variant-id"}}}`,
		`{"data":{"completeProductVariantDeletion":{"id":"replacement-id"}}}`,
		`{"data":{"completeProductVariantDeletion":null}}`,
		`{"errors":[{"message":"conflict","extensions":{"code":"CONFLICT"}}]}`,
		`{"errors":[{"message":"not found","extensions":{"code":"NOT_FOUND"}}]}`,
	} {
		t.Run(response, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Query     string
					Variables map[string]any
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.Contains(t, request.Query, "completeProductVariantDeletion")
				require.Equal(t, map[string]any{"id": "opaque-variant-id", "name": "blue", "namespace": "shop", "resourceVersion": "8"}, request.Variables["input"])
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()
			client := status.NewGraphQLProductVariantCompletionClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			err := client.Complete(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}, "opaque-variant-id", "8")
			if response == `{"data":{"completeProductVariantDeletion":{"id":"opaque-variant-id"}}}` {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "absence or a replacement response cannot certify retirement")
			}
		})
	}
}

func TestVariantStatusApplyUsesExactOpaqueIDWithoutMonetaryFields(t *testing.T) {
	for _, version := range []string{"7", "8"} {
		t.Run("returned-version="+version, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.Contains(t, request.Query, "updateProductVariantStatus")
				require.NotContains(t, request.Query, "spec")
				require.NotContains(t, request.Query, "amount")
				require.NotContains(t, request.Query, "compiledExpressions")
				require.NotContains(t, request.Query, "status {")
				require.Equal(t, map[string]any{"name": "blue", "namespace": "shop", "id": "opaque-variant-id", "resourceVersion": "7"}, request.Variables["input"])
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"updateProductVariantStatus": map[string]any{
					"productVariant": map[string]any{
						"id": "opaque-variant-id", "metadata": map[string]any{"name": "blue", "namespace": "shop", "resourceVersion": version, "generation": 3},
					},
				}}}))
			}))
			defer server.Close()
			client := status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			require.NoError(t, client.Apply(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"},
				&status.StatusPatch{UID: "opaque-variant-id", ResourceVersion: "7"}))
		})
	}
}

func TestVariantStatusApplyRetainsOperationalAndIncompleteResponseFailures(t *testing.T) {
	for _, response := range []string{
		`{"data":{"updateProductVariantStatus":null}}`,
		`{"data":{"updateProductVariantStatus":{"productVariant":null}}}`,
		`{"data":{"updateProductVariantStatus":{"productVariant":{"id":"replacement","metadata":{"name":"blue","namespace":"shop","resourceVersion":"8","generation":3},"status":{"conditions":[{"type":"PricingAccepted","status":"TRUE","observedGeneration":3}]}}}}}`,
		`{"data":{"updateProductVariantStatus":{"productVariant":{"id":"opaque-variant-id","metadata":{"name":"blue","namespace":"elsewhere","resourceVersion":"8","generation":3},"status":{"conditions":[{"type":"PricingAccepted","status":"TRUE","observedGeneration":3}]}}}}}`,
		`{"data":{"updateProductVariantStatus":{"productVariant":{"id":"opaque-variant-id","metadata":{"name":"blue","namespace":"shop","resourceVersion":"","generation":3}}}}}`,
		`{"data":{"updateProductVariantStatus":{"productVariant":{"id":"opaque-variant-id","metadata":{"name":"blue","namespace":"shop","resourceVersion":"8","generation":0}}}}}`,
		`{"data":null,"errors":[{"message":"temporarily unavailable","extensions":{"code":"PRICING_VALIDATION_UNAVAILABLE"}}]}`,
		`{"data":null,"errors":[{"message":"full","extensions":{"code":"PRICING_VALIDATION_BACKPRESSURE"}}]}`,
		`{"data":null,"errors":[{"message":"permission denied","extensions":{"code":"FORBIDDEN"}}]}`,
	} {
		t.Run(response, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()
			client := status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			err := client.Apply(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"},
				&status.StatusPatch{UID: "opaque-variant-id", ResourceVersion: "7"})
			require.Error(t, err)
			require.NotErrorIs(t, err, types.ErrNotFound)
		})
	}
}

func TestVariantStatusApplyBindsObservedGeneration(t *testing.T) {
	for _, generation := range []int64{2, 3, 4} {
		t.Run(fmt.Sprint(generation), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Variables map[string]map[string]any `json:"variables"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.Equal(t, float64(3), request.Variables["input"]["observedGeneration"])
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
					"updateProductVariantStatus": map[string]any{"productVariant": map[string]any{
						"id": "opaque-variant-id", "metadata": map[string]any{
							"name": "blue", "namespace": "shop", "resourceVersion": "8", "generation": generation,
						},
					}},
				}}))
			}))
			defer server.Close()
			client := status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			observed := int64(3)
			err := client.Apply(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"},
				&status.StatusPatch{UID: "opaque-variant-id", ResourceVersion: "7", ObservedGeneration: &observed})
			if generation == observed {
				require.NoError(t, err)
			} else {
				require.Error(t, err, "another authored generation cannot acknowledge this lifecycle proposal")
			}
		})
	}
}

func TestVariantStatusApplyMapsCASAndMissingSource(t *testing.T) {
	for _, code := range []string{"CONFLICT", "NOT_FOUND"} {
		t.Run(code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"errors": []any{
					map[string]any{"message": code, "extensions": map[string]any{"code": code}},
				}}))
			}))
			defer server.Close()
			client := status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			err := client.Apply(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"},
				&status.StatusPatch{UID: "opaque-variant-id", ResourceVersion: "7"})
			expected := types.ErrConflict
			if code == "NOT_FOUND" {
				expected = types.ErrNotFound
			}
			require.ErrorIs(t, err, expected)
		})
	}
}

func TestVariantStatusApplyRejectsUnboundAndForeignPatchesBeforeHTTP(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer server.Close()
	client := status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
	for _, patch := range []*status.StatusPatch{
		nil,
		{ResourceVersion: "7"},
		{UID: "opaque-variant-id"},
		{UID: "opaque-variant-id", ResourceVersion: "7", Conditions: []*status.Condition{nil}},
		{UID: "opaque-variant-id", ResourceVersion: "7", Conditions: []*status.Condition{{Type: "PricingAccepted", Status: "TRUE"}}},
		{UID: "opaque-variant-id", ResourceVersion: "7", Resolved: json.RawMessage(`{"priceSet":{"compiledExpressions":1}}`)},
	} {
		require.Error(t, client.Apply(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}, patch))
	}
	require.Zero(t, requests.Load())
}

func TestVariantStatusApplyNormalizesExplicitLifecycleClear(t *testing.T) {
	for _, resolved := range []string{`null`, `{"product":null}`} {
		t.Run(resolved, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Variables map[string]map[string]any `json:"variables"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.Equal(t, map[string]any{"product": nil}, request.Variables["input"]["resolved"])
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"updateProductVariantStatus":{"productVariant":{"id":"opaque-variant-id","metadata":{"name":"blue","namespace":"shop","resourceVersion":"8","generation":3},"status":{"conditions":[{"type":"PricingAccepted","status":"FALSE","observedGeneration":3}]}}}}}`))
			}))
			defer server.Close()
			client := status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			require.NoError(t, client.Apply(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"},
				&status.StatusPatch{UID: "opaque-variant-id", ResourceVersion: "7", Resolved: json.RawMessage(resolved)}))
		})
	}
}
