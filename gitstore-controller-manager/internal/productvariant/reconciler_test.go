// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package productvariant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/stretchr/testify/require"
)

func lifecycleVariantFixture() Variant {
	return Variant{
		ID: "opaque-variant", Namespace: "shop", Name: "blue", ResourceVersion: "7", Generation: 3,
		Revision: "accepted-source", ProductRefName: "shirt", BoundProductID: "opaque-product",
		Status: status.ResourceStatus{Conditions: []*status.Condition{
			{Type: "AdmissionAccepted", Status: "TRUE", ObservedGeneration: 3},
			{Type: "PricingAccepted", Status: "TRUE", ObservedGeneration: 3},
			{Type: "Foreign", Status: "TRUE", ObservedGeneration: 3},
		}},
	}
}

func TestVariantReconcilerDistinguishesAbsentAndUnavailableParent(t *testing.T) {
	for _, mode := range []string{"absent", "unavailable", "forbidden", "incomplete", "foreign", "contradictory"} {
		t.Run(mode, func(t *testing.T) {
			source := lifecycleVariantFixture()
			writer := &pricingStatusClientFixture{}
			parent := Parent{ID: "opaque-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9"}
			reconciler := NewReconcilerWithLookup(
				func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
				func(context.Context, types.WorkItemKey) (Parent, bool, error) {
					switch mode {
					case "absent":
						return Parent{}, false, nil
					case "unavailable", "forbidden":
						return Parent{}, false, errors.New(mode)
					case "incomplete":
						parent.ResourceVersion = ""
					case "foreign":
						parent.Namespace = "other"
					case "contradictory":
						return parent, true, types.ErrNotFound
					}
					return parent, true, nil
				}, writer, nil)
			result := reconciler.Reconcile(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"})
			require.IsType(t, types.RequeueAfter{}, result)
			if mode != "absent" {
				require.Zero(t, writer.calls, "failed or incoherent observation cannot publish absence")
				return
			}
			require.Equal(t, 1, writer.calls)
			require.Equal(t, "ProductNotFound", writer.patch.Conditions[0].Reason)
			require.Equal(t, "FALSE", writer.patch.Conditions[0].Status)
			require.Equal(t, "UNKNOWN", writer.patch.Conditions[1].Status)
			require.Equal(t, "FALSE", writer.patch.Conditions[2].Status)
			require.JSONEq(t, `{"product":null}`, string(writer.patch.Resolved))
			require.Equal(t, int64(3), *writer.patch.ObservedGeneration)
			require.Equal(t, source.Revision, *writer.patch.LastAppliedRevision)
		})
	}
}

func TestVariantReconcilerResolvesLaterWithoutChangingSourceOrForeignConditions(t *testing.T) {
	source := lifecycleVariantFixture()
	before, err := json.Marshal(source)
	require.NoError(t, err)
	parent := Parent{ID: "opaque-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9"}
	present := false
	writer := &pricingStatusClientFixture{}
	reconciler := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) { return parent, present, nil }, writer, nil)
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}
	require.IsType(t, types.RequeueAfter{}, reconciler.Reconcile(t.Context(), key))
	present = true
	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), key))
	require.Equal(t, source.ID, writer.patch.UID)
	require.Equal(t, source.ResourceVersion, writer.patch.ResourceVersion)
	require.Len(t, writer.patch.Conditions, 3)
	for _, condition := range writer.patch.Conditions {
		require.Equal(t, "TRUE", condition.Status)
		require.Equal(t, source.Generation, condition.ObservedGeneration)
		require.NotContains(t, []string{"AdmissionAccepted", "PricingAccepted", "Foreign"}, condition.Type)
	}
	require.JSONEq(t, `{"product":{"name":"shirt","uid":"opaque-product","resourceVersion":"9"}}`, string(writer.patch.Resolved))
	after, err := json.Marshal(source)
	require.NoError(t, err)
	require.Equal(t, before, after, "reconciliation must not edit source or observed status")
}

func TestVariantReconcilerChecksKeyedSelectionsAndCurrentEvidence(t *testing.T) {
	for _, mode := range []string{"valid", "incomplete", "unknown-axis", "unknown-choice", "duplicate", "stale-pricing", "stale-admission", "negative-pricing", "parent-terminating", "parent-replaced", "terminating-replacement"} {
		t.Run(mode, func(t *testing.T) {
			source := lifecycleVariantFixture()
			source.SelectedOptions = []Selection{{OptionKey: "color", ValueKey: "blue"}}
			parent := Parent{ID: "opaque-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9",
				Options: []Option{{Key: "color", Choices: []string{"blue", "red"}}}}
			switch mode {
			case "incomplete":
				source.SelectedOptions = nil
			case "unknown-axis":
				source.SelectedOptions[0].OptionKey = "size"
			case "unknown-choice":
				source.SelectedOptions[0].ValueKey = "green"
			case "duplicate":
				source.SelectedOptions = append(source.SelectedOptions, source.SelectedOptions[0])
			case "stale-pricing":
				source.Status.Conditions[1].ObservedGeneration--
			case "stale-admission":
				source.Status.Conditions[0].ObservedGeneration--
			case "negative-pricing":
				source.Status.Conditions[1].Status = "FALSE"
			case "parent-terminating":
				at := time.Now()
				parent.DeletionTimestamp = &at
			case "parent-replaced":
				parent.ID = "replacement-product"
			case "terminating-replacement":
				parent.ID = "replacement-product"
				at := time.Now()
				parent.DeletionTimestamp = &at
			}
			writer := &pricingStatusClientFixture{}
			reconciler := NewReconcilerWithLookup(
				func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
				func(context.Context, types.WorkItemKey) (Parent, bool, error) { return parent, true, nil }, writer, nil)
			key := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}
			result := reconciler.Reconcile(t.Context(), key)
			require.Equal(t, 1, writer.calls)
			if mode == "valid" {
				require.IsType(t, types.Success{}, result)
				require.Equal(t, "TRUE", writer.patch.Conditions[2].Status)
			} else {
				require.IsType(t, types.RequeueAfter{}, result)
				require.Equal(t, "FALSE", writer.patch.Conditions[2].Status)
			}
			if mode == "parent-terminating" || mode == "parent-replaced" || mode == "terminating-replacement" {
				require.Equal(t, "FALSE", writer.patch.Conditions[0].Status)
				require.JSONEq(t, `{"product":null}`, string(writer.patch.Resolved))
				reason := "ProductReplaced"
				if mode == "parent-terminating" {
					reason = "ProductTerminating"
				}
				require.Equal(t, reason, writer.patch.Conditions[0].Reason)
				require.Equal(t, "opaque-product", source.BoundProductID, "replacement state cannot change established binding")
			}
		})
	}
}

func TestVariantReconcilerRetainsTransitionTimesButStillRequestsPricingCheck(t *testing.T) {
	source := lifecycleVariantFixture()
	parent := Parent{ID: "opaque-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9"}
	writer := &pricingStatusClientFixture{}
	reconciler := NewReconcilerWithLookup(
		func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
		func(context.Context, types.WorkItemKey) (Parent, bool, error) { return parent, true, nil }, writer, nil)
	key := types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}
	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), key))
	first := writer.patch
	source.Status.Conditions = append(source.Status.Conditions, first.Conditions...)
	source.Generation++
	for _, condition := range source.Status.Conditions {
		condition.ObservedGeneration = source.Generation
	}
	require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), key))
	require.Equal(t, 2, writer.calls, "matching lifecycle conditions cannot skip API-owned pricing revalidation")
	for i, condition := range first.Conditions {
		require.Equal(t, condition.LastTransitionTime, writer.patch.Conditions[i].LastTransitionTime)
	}
}

func TestVariantReconcilerPreservesExactIncarnationAndOperationalWork(t *testing.T) {
	for _, mode := range []string{"absent", "lookup-error", "wrong-source", "old-uid", "missing-revision", "status-error", "terminating", "completion-error"} {
		t.Run(mode, func(t *testing.T) {
			source := lifecycleVariantFixture()
			writer := &pricingStatusClientFixture{}
			completion := &variantCompletionFixture{}
			if mode == "status-error" {
				writer.err = types.ErrConflict
			}
			if mode == "terminating" || mode == "completion-error" {
				at := time.Now()
				source.DeletionTimestamp = &at
			}
			if mode == "completion-error" {
				completion.err = types.ErrAPIUnavailable
			}
			if mode == "wrong-source" {
				source.Name = "other"
			}
			if mode == "missing-revision" {
				source.Revision = ""
			}
			parentCalls := 0
			lookup := cache.LookupFunc[Variant](func(context.Context, types.WorkItemKey) (Variant, bool, error) {
				if mode == "absent" {
					return Variant{}, false, nil
				}
				if mode == "lookup-error" {
					return Variant{}, false, errors.New("checkpoint unavailable")
				}
				return source, true, nil
			})
			reconciler := NewReconcilerWithLookup(lookup,
				func(context.Context, types.WorkItemKey) (Parent, bool, error) {
					parentCalls++
					return Parent{ID: "opaque-product", Namespace: "shop", Name: "shirt", ResourceVersion: "9"}, true, nil
				}, writer, completion)
			id := source.ID
			if mode == "old-uid" {
				id = "old-opaque-variant"
			}
			result := reconciler.ReconcileExact(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}, id)
			if mode == "terminating" {
				require.IsType(t, types.Success{}, result)
			} else {
				require.IsType(t, types.RequeueAfter{}, result)
			}
			if mode != "status-error" {
				require.Zero(t, writer.calls)
				require.Zero(t, parentCalls)
			}
			if mode == "terminating" || mode == "completion-error" {
				require.Equal(t, 1, completion.calls)
				require.Equal(t, source.ID, completion.id)
				require.Equal(t, source.ResourceVersion, completion.version)
			}
			if mode == "absent" {
				require.IsType(t, types.Success{}, reconciler.Reconcile(t.Context(), types.WorkItemKey{Kind: "ProductVariant", Namespace: "shop", Name: "blue"}),
					"name-only observation may complete absence; an existing UID obligation cannot")
			}
		})
	}
}

func TestVariantReconcilerRetainsWorkAcrossStatusGenerationDrift(t *testing.T) {
	for _, generation := range []int64{2, 3, 4} {
		t.Run(fmt.Sprint(generation), func(t *testing.T) {
			source := lifecycleVariantFixture()
			before, err := json.Marshal(source)
			require.NoError(t, err)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Variables map[string]map[string]any `json:"variables"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.Equal(t, source.ID, request.Variables["input"]["id"])
				require.Equal(t, source.ResourceVersion, request.Variables["input"]["resourceVersion"])
				require.Equal(t, float64(source.Generation), request.Variables["input"]["observedGeneration"])
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
					"updateProductVariantStatus": map[string]any{"productVariant": map[string]any{
						"id": source.ID, "metadata": map[string]any{
							"name": source.Name, "namespace": source.Namespace, "resourceVersion": "8", "generation": generation,
						},
					}},
				}}))
			}))
			defer server.Close()
			writer := status.NewGraphQLProductVariantStatusClient(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("token")))
			reconciler := NewReconcilerWithLookup(
				func(context.Context, types.WorkItemKey) (Variant, bool, error) { return source, true, nil },
				func(context.Context, types.WorkItemKey) (Parent, bool, error) {
					return Parent{ID: source.BoundProductID, Namespace: source.Namespace,
						Name: source.ProductRefName, ResourceVersion: "9"}, true, nil
				}, writer, nil)
			result := reconciler.ReconcileExact(t.Context(), types.WorkItemKey{Kind: "ProductVariant",
				Namespace: source.Namespace, Name: source.Name}, source.ID)
			if generation == source.Generation {
				require.IsType(t, types.Success{}, result)
			} else {
				require.IsType(t, types.RequeueAfter{}, result)
			}
			after, err := json.Marshal(source)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}
