// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/listwatch"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/productvariant"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func TestVariantLifecycleUsesExistingDurableWorkAndRealStatusTransport(t *testing.T) {
	var mu sync.Mutex
	var store *checkpoint.DiskStore
	version, writes := 7, 0
	node := func() map[string]any {
		return map[string]any{
			"id": "opaque-variant", "apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "ProductVariant",
			"metadata": map[string]any{"uid": "raw-metadata-uid", "namespace": "shop", "name": "blue", "generation": 3,
				"resourceVersion": strconv.Itoa(version), "revision": "accepted-source",
				"ownerReferences": []any{map[string]any{"kind": "Product", "name": "shirt", "uid": "opaque-product"}}},
			"spec": map[string]any{"productRef": map[string]any{"name": "shirt"}, "selectedOptions": []any{}},
			"status": map[string]any{"conditions": []any{
				map[string]any{"type": "AdmissionAccepted", "status": "TRUE", "observedGeneration": 3},
				map[string]any{"type": "PricingAccepted", "status": "TRUE", "observedGeneration": 3},
			}},
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var request struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.NotContains(t, request.Query, "amount")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(request.Query, "updateProductVariantStatus"):
			input := request.Variables["input"].(map[string]any)
			require.Equal(t, "opaque-variant", input["id"])
			require.Equal(t, strconv.Itoa(version), input["resourceVersion"])
			if writes == 0 {
				require.NotContains(t, input, "conditions", "pricing-only work must precede lifecycle hydration")
			} else {
				require.Equal(t, "accepted-source", input["lastAppliedRevision"])
				require.Equal(t, float64(3), input["observedGeneration"])
				require.Len(t, input["conditions"], 3)
				for _, item := range input["conditions"].([]any) {
					condition := item.(map[string]any)
					require.Equal(t, "TRUE", condition["status"])
					require.NotContains(t, []string{"AdmissionAccepted", "PricingAccepted"}, condition["type"])
				}
				parent := input["resolved"].(map[string]any)["product"].(map[string]any)
				require.Equal(t, "opaque-product", parent["uid"])
				require.Equal(t, "9", parent["resourceVersion"])
			}
			writes++
			version++
			require.NoError(t, store.Apply(r.Context(), checkpoint.DiskItem{
				Key:     types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"},
				Version: strconv.Itoa(version), Value: json.RawMessage(`{"id":"opaque-variant"}`),
			}, false, true, "variant-watch-"+strconv.Itoa(version)))
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"updateProductVariantStatus": map[string]any{"productVariant": node()},
			}}))
		case strings.Contains(request.Query, "product(by"):
			projection, found, _, err := store.Read(r.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"})
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, projection.Indexes, 2, "parent read preceded durable dependency registration")
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"product": map[string]any{
				"id": "opaque-product", "metadata": map[string]any{"namespace": "shop", "name": "shirt", "resourceVersion": "9"},
				"spec": map[string]any{"options": []any{}},
			}}}))
		default:
			require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"productVariant": node()}}))
		}
	}))
	defer server.Close()
	client := graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token"))
	reader, err := listwatch.NewProductVariantMetadataListWatcher(client)
	require.NoError(t, err)
	store, err = checkpoint.OpenDiskStore(t.TempDir(), "ProductVariant")
	require.NoError(t, err)
	defer store.Close()
	generation, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.PutSnapshotPage(t.Context(), generation, []checkpoint.DiskItem{
		{Key: types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"},
			Version: "7", Value: json.RawMessage(`{"id":"opaque-variant"}`)},
	}))
	require.NoError(t, store.FinishSnapshot(t.Context(), generation, "variant-watch-7"))
	writer := status.NewGraphQLProductVariantStatusClient(client)
	reconciler, err := productvariant.NewPricingReconciler(store, reader, writer, nil)
	require.NoError(t, err)
	reconciler.WithLifecycle(productvariant.NewReconcilerWithLookup(reader.LifecycleVariant, reader.LifecycleParent, writer, nil).
		WithDependencies(productvariant.NewDependencies(store)))
	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}))
	work, err := store.Pending(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, work, 2)
	for _, pending := range work {
		if strings.HasPrefix(pending.Key.Name, "~pricing/") {
			require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), pending.Key))
		}
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 2, writes)
	require.Equal(t, 9, version)
}

func TestVariantLifecycleLookupsPreserveOpaqueBindingAndAvoidMoneyHydration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string
			Variables map[string]any
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.NotContains(t, request.Query, "pricing")
		require.NotContains(t, request.Query, "amount")
		w.Header().Set("Content-Type", "application/json")
		by := request.Variables["by"].(map[string]any)["namespacePath"].(map[string]any)
		require.Equal(t, "shop", by["namespace"])
		if by["name"] == "blue" {
			_, _ = w.Write([]byte(`{"data":{"productVariant":{
				"id":"opaque-variant","kind":"ProductVariant","apiVersion":"catalog.gitstore.dev/v1beta1",
				"metadata":{"name":"blue","namespace":"shop","resourceVersion":"7","generation":3,"revision":"accepted-source",
					"ownerReferences":[{"kind":"Product","uid":"opaque-product","name":"shirt"}]},
				"spec":{"productRef":{"name":"shirt"},"selectedOptions":[{"optionKey":"color","valueKey":"blue"}]},
				"status":{"conditions":[{"type":"PricingAccepted","status":"TRUE","observedGeneration":3}]}
			}}}`))
			return
		}
		require.Equal(t, "shirt", by["name"])
		require.NotContains(t, request.Query, "status", "Variant readiness must not depend transitively on Product readiness")
		_, _ = w.Write([]byte(`{"data":{"product":{
			"id":"opaque-product","metadata":{"name":"shirt","namespace":"shop","resourceVersion":"9"},
			"spec":{"options":[{"key":"color","inline":{"dataType":"CHOICE","values":[{"key":"blue"}]}}]}
		}}}`))
	}))
	defer server.Close()
	reader, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
	require.NoError(t, err)
	variant, found, err := reader.LifecycleVariant(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "opaque-variant", variant.ID)
	require.Equal(t, "opaque-product", variant.BoundProductID)
	require.Equal(t, "accepted-source", variant.Revision)
	require.Equal(t, "color", variant.SelectedOptions[0].OptionKey)
	require.Equal(t, "7", variant.Status.ResourceVersion)
	parent, found, err := reader.LifecycleParent(t.Context(), types.WorkItemKey{Kind: "Product", Namespace: "shop", Name: "shirt"})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "opaque-product", parent.ID)
	require.Equal(t, []string{"blue"}, parent.Options[0].Choices)
}

func TestVariantLifecycleLookupRequiresPositiveAbsenceEvidence(t *testing.T) {
	for _, mode := range []string{"null", "not-found", "nested-not-found", "forbidden", "missing", "foreign", "missing-options"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch mode {
				case "null":
					_, _ = w.Write([]byte(`{"data":{"product":null}}`))
				case "not-found":
					_, _ = w.Write([]byte(`{"errors":[{"message":"absent","path":["product"],"extensions":{"code":"NOT_FOUND"}}]}`))
				case "nested-not-found":
					_, _ = w.Write([]byte(`{"errors":[{"message":"missing evidence","path":["product","spec"],"extensions":{"code":"NOT_FOUND"}}]}`))
				case "forbidden":
					_, _ = w.Write([]byte(`{"errors":[{"message":"forbidden","extensions":{"code":"FORBIDDEN"}}]}`))
				case "missing":
					_, _ = w.Write([]byte(`{"data":{}}`))
				case "foreign":
					_, _ = w.Write([]byte(`{"data":{"product":{"id":"opaque","metadata":{"namespace":"other","name":"shirt","resourceVersion":"9"},"spec":{"options":[]}}}}`))
				case "missing-options":
					_, _ = w.Write([]byte(`{"data":{"product":{"id":"opaque","metadata":{"namespace":"shop","name":"shirt","resourceVersion":"9"},"spec":{}}}}`))
				}
			}))
			defer server.Close()
			reader, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			require.NoError(t, err)
			_, found, err := reader.LifecycleParent(t.Context(), types.WorkItemKey{Kind: "Product", Namespace: "shop", Name: "shirt"})
			require.False(t, found)
			if mode == "null" || mode == "not-found" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestVariantMetadataListWatchPreservesOpaqueRootIDWithoutHydratingSpec(t *testing.T) {
	for _, rootID := range []string{"opaque-variant-id", ""} {
		t.Run("root-id="+rootID, func(t *testing.T) {
			node := map[string]any{
				"id": rootID, "apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "ProductVariant",
				"metadata": map[string]any{
					"uid": "different-metadata-uid", "namespace": "shop", "name": "blue",
					"resourceVersion": "7", "generation": 3, "revision": "main@pricing",
				},
			}
			server := resourceListWatchServer(t, []map[string]any{
				{"type": "MODIFIED", "namespace": "shop", "name": "blue", "resourceVersion": "journal-8", "resource": node},
			}, func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				w.Header().Set("Content-Type", "application/json")
				if _, namespaced := request.Variables["namespace"]; !namespaced {
					_, _ = w.Write([]byte(`{"data":{"namespaces":{"edges":[{"node":{"metadata":{"name":"shop"}}}],"pageInfo":{"hasNextPage":false}}}}`))
					return
				}
				require.NotContains(t, request.Query, "spec")
				require.NotContains(t, request.Query, "status")
				require.Contains(t, request.Query, "id")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
					"resources": map[string]any{"edges": []any{map[string]any{"node": node}}, "pageInfo": map[string]any{"hasNextPage": false}},
				}}))
			})
			defer server.Close()
			source, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			require.NoError(t, err)
			visited := false
			cursor, err := source.ListPages(t.Context(), func(page []listwatch.TargetMetadataResource) error {
				visited = true
				require.Len(t, page, 1)
				require.Equal(t, rootID, page[0].ID)
				require.Equal(t, "different-metadata-uid", page[0].Metadata.UID)
				require.Equal(t, "7", page[0].Metadata.ResourceVersion)
				return nil
			})
			if rootID == "" {
				require.Error(t, err)
				require.Empty(t, cursor)
				require.False(t, visited)
				return
			}
			require.NoError(t, err)
			require.True(t, visited)
			watch, err := source.Watch(t.Context(), cursor)
			require.NoError(t, err)
			defer watch.Stop()
			count := 0
			for event := range watch.Events() {
				count++
				require.Equal(t, rootID, event.Object.ID)
				require.Equal(t, "7", event.Object.Metadata.ResourceVersion)
				require.Equal(t, "journal-8", event.ResourceVersion)
			}
			require.NoError(t, watch.Err())
			require.Equal(t, 1, count)
		})
	}
}

func TestVariantPricingMetadataSourceBoundsPagesAndPreservesCursors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
		require.NotContains(t, request.Query, "spec")
		require.NotContains(t, request.Query, "status")
		w.Header().Set("Content-Type", "application/json")
		if _, namespaced := request.Variables["namespace"]; !namespaced {
			require.Equal(t, "opaque-namespace-cursor", request.Variables["after"])
			require.Contains(t, request.Query, "first: 1")
			_, _ = w.Write([]byte(`{"data":{"namespaces":{"edges":[{"node":{"metadata":{"name":"shop"}}}],"pageInfo":{"hasNextPage":true,"endCursor":"next-namespace"}}}}`))
			return
		}
		require.Equal(t, "shop", request.Variables["namespace"])
		require.Equal(t, "opaque-variant-cursor", request.Variables["after"])
		require.EqualValues(t, 100, request.Variables["first"])
		_, _ = w.Write([]byte(`{"data":{"resources":{"edges":[{"node":{"id":"exact-root-id","kind":"ProductVariant","apiVersion":"catalog.gitstore.dev/v1beta1","metadata":{"uid":"different-metadata-id","name":"blue","namespace":"shop","resourceVersion":"7","generation":3}}}],"pageInfo":{"hasNextPage":true,"endCursor":"next-variant"}}}}`))
	}))
	defer server.Close()
	source, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
	require.NoError(t, err)
	namespace, err := source.NextNamespace(t.Context(), "opaque-namespace-cursor")
	require.NoError(t, err)
	require.Equal(t, "shop", namespace.Namespace)
	require.Equal(t, "next-namespace", namespace.EndCursor)
	require.True(t, namespace.HasNextPage)
	variants, err := source.ListVariants(t.Context(), "shop", "opaque-variant-cursor", 250)
	require.NoError(t, err)
	require.Len(t, variants.Items, 1)
	require.Equal(t, "exact-root-id", variants.Items[0].ID)
	require.Equal(t, "shop", variants.Items[0].Namespace)
	require.Equal(t, "blue", variants.Items[0].Name)
	require.Equal(t, "7", variants.Items[0].ResourceVersion)
	require.Equal(t, "next-variant", variants.EndCursor)
	require.True(t, variants.HasNextPage)
}

func TestVariantPricingMetadataSourcePreservesSparseNamespaceProgress(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"namespaces":{"edges":[],"pageInfo":{"hasNextPage":true,"endCursor":"opaque-filtered-page"}}}}`))
	}))
	defer server.Close()
	source, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
	require.NoError(t, err)
	page, err := source.NextNamespace(t.Context(), "")
	require.NoError(t, err)
	require.Empty(t, page.Namespace)
	require.Equal(t, "opaque-filtered-page", page.EndCursor)
	require.True(t, page.HasNextPage)
}

func TestVariantPricingMetadataLookupPreservesExactIdentityAndUnknownResponses(t *testing.T) {
	for _, mode := range []string{"current", "terminating", "absent", "missing-field", "wrong-id", "wrong-namespace", "forbidden"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Query     string         `json:"query"`
					Variables map[string]any `json:"variables"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.NotContains(t, request.Query, "spec")
				require.NotContains(t, request.Query, "status")
				require.Equal(t, map[string]any{"id": "opaque-variant"}, request.Variables["by"])
				w.Header().Set("Content-Type", "application/json")
				if mode == "absent" {
					_, _ = w.Write([]byte(`{"data":{"productVariant":null}}`))
					return
				}
				if mode == "missing-field" {
					_, _ = w.Write([]byte(`{"data":{}}`))
					return
				}
				if mode == "forbidden" {
					_, _ = w.Write([]byte(`{"errors":[{"message":"denied","extensions":{"code":"FORBIDDEN"}}]}`))
					return
				}
				id, namespace := "opaque-variant", "shop"
				if mode == "wrong-id" {
					id = "opaque-replacement"
				}
				if mode == "wrong-namespace" {
					namespace = "elsewhere"
				}
				metadata := map[string]any{"uid": "different-metadata-id", "namespace": namespace, "name": "blue", "resourceVersion": "8", "generation": 3}
				if mode == "terminating" {
					metadata["deletionTimestamp"] = "2026-11-25T00:00:00.000Z"
				}
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"productVariant": map[string]any{
					"id": id, "kind": "ProductVariant", "apiVersion": "catalog.gitstore.dev/v1beta1",
					"metadata": metadata,
				}}}))
			}))
			defer server.Close()
			source, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			require.NoError(t, err)
			current, err := source.PricingMetadataByID(t.Context(), "shop", "opaque-variant")
			if mode == "current" || mode == "terminating" {
				require.NoError(t, err)
				require.Equal(t, "opaque-variant", current.ID)
				require.Equal(t, "shop", current.Namespace)
				require.Equal(t, "blue", current.Name)
				require.Equal(t, "8", current.ResourceVersion)
				require.Equal(t, mode == "terminating", current.Terminating)
			} else if mode == "absent" {
				require.NoError(t, err)
				require.Nil(t, current)
			} else {
				require.Error(t, err)
				require.Nil(t, current)
			}
		})
	}
}

func TestVariantPricingMetadataNameLookupRequiresExactNamespacePath(t *testing.T) {
	for _, name := range []string{"blue", "wrong-name"} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Variables map[string]any `json:"variables"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.Equal(t, map[string]any{"namespacePath": map[string]any{"namespace": "shop", "name": "blue"}}, request.Variables["by"])
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"productVariant": map[string]any{
					"id": "opaque-variant", "kind": "ProductVariant", "apiVersion": "catalog.gitstore.dev/v1beta1",
					"metadata": map[string]any{"uid": "different-metadata-id", "namespace": "shop", "name": name, "resourceVersion": "8", "generation": 3},
				}}}))
			}))
			defer server.Close()
			source, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			require.NoError(t, err)
			current, err := source.PricingMetadataByName(t.Context(), "shop", "blue")
			if name == "blue" {
				require.NoError(t, err)
				require.Equal(t, "opaque-variant", current.ID)
			} else {
				require.Error(t, err)
				require.Nil(t, current)
			}
		})
	}
}

func TestVariantPricingMetadataSourceDoesNotInventEmptyPages(t *testing.T) {
	for _, response := range []string{
		`{"data":null}`,
		`{"data":{"resources":null,"namespaces":null}}`,
		`{"data":{"resources":{"edges":[]},"namespaces":{"edges":[]}}}`,
		`{"data":{"resources":{"edges":[],"pageInfo":{}},"namespaces":{"edges":[],"pageInfo":{}}}}`,
		`{"data":{"resources":{"edges":[],"pageInfo":{"hasNextPage":true}},"namespaces":{"edges":[],"pageInfo":{"hasNextPage":true}}}}`,
		`{"data":null,"errors":[{"message":"permission denied","extensions":{"code":"FORBIDDEN"}}]}`,
		`{"data":null,"errors":[{"message":"storage unavailable","extensions":{"code":"INTERNAL"}}]}`,
	} {
		t.Run(response, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(response))
			}))
			defer server.Close()
			source, err := listwatch.NewProductVariantMetadataListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			require.NoError(t, err)
			_, err = source.NextNamespace(t.Context(), "")
			require.Error(t, err)
			_, err = source.ListVariants(t.Context(), "shop", "", 250)
			require.Error(t, err)
		})
	}
}
