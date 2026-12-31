// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type variantRelationshipPageStore struct {
	datastore.Datastore
	datastore.ProductVariantPageStore
	parentUIDs []string
	params     []datastore.PageParams
}

func (s *variantRelationshipPageStore) ListProductVariantsByProductRef(context.Context, string, string) ([]*datastore.ProductVariant, error) {
	return nil, fmt.Errorf("whole-family hydration must not be used")
}

func (s *variantRelationshipPageStore) ListProductVariantsByProductUID(_ context.Context, namespace, uid string, params datastore.PageParams) (*datastore.ProductVariantPage, error) {
	s.parentUIDs = append(s.parentUIDs, uid)
	s.params = append(s.params, params)
	variant := &datastore.ProductVariant{UID: uid, Namespace: namespace, Name: "bound-child"}
	return &datastore.ProductVariantPage{
		PageResult:  datastore.PageResult[datastore.ProductVariant]{Items: []*datastore.ProductVariant{variant}, HasNext: true},
		ItemCursors: map[string]string{uid: "scoped-bound-cursor"},
	}, nil
}

func TestProductVariantRelationshipUsesBoundedUIDPages(t *testing.T) {
	store, root := newGlobalIDTestResolver(t)
	pages := &variantRelationshipPageStore{Datastore: store, ProductVariantPageStore: store.(datastore.ProductVariantPageStore)}
	root.store, root.service.store = pages, pages
	parentUID := uuid.NewString()
	parent := DatastoreProductToGraphQL(&datastore.Product{UID: parentUID, Namespace: "shop", Name: "same-name"})
	first := int32(1000)
	connection, err := root.Product().ProductVariants(t.Context(), parent, &first, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, []string{parentUID}, pages.parentUIDs)
	require.Equal(t, 250, pages.params[0].First, "request bounds must apply before backend hydration")
	require.Len(t, connection.Edges, 1)
	require.Equal(t, "scoped-bound-cursor", connection.Edges[0].Cursor)
	require.Equal(t, connection.Edges[0].Cursor, *connection.PageInfo.EndCursor)
	require.True(t, connection.PageInfo.HasNextPage)
	after := connection.Edges[0].Cursor
	_, err = root.Product().ProductVariants(t.Context(), parent, &first, &after, nil, nil)
	require.NoError(t, err)
	require.Equal(t, after, pages.params[1].After, "resume must preserve the backend's scoped cursor")
	replacementUID := uuid.NewString()
	replacement := DatastoreProductToGraphQL(&datastore.Product{UID: replacementUID, Namespace: "shop", Name: "same-name"})
	_, err = root.Product().ProductVariants(t.Context(), replacement, &first, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, replacementUID, pages.parentUIDs[2], "same-name replacement must not reuse old Product ownership")
	last := int32(2)
	_, err = root.Product().ProductVariants(t.Context(), parent, &first, nil, &last, nil)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Len(t, pages.params, 3, "invalid pagination must not reach storage")
	_, err = root.Product().ProductVariants(t.Context(), parent, nil, nil, &last, &after)
	require.NoError(t, err)
	require.Equal(t, after, pages.params[3].Before)
	require.Equal(t, 2, pages.params[3].Last)
	root.service.store = struct{ datastore.Datastore }{store}
	_, err = root.Product().ProductVariants(t.Context(), parent, &first, nil, nil, nil)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "missing paging capability must not fall back to loading the family")
	_, err = BuildVariantPageConnection(&datastore.ProductVariantPage{
		PageResult: datastore.PageResult[datastore.ProductVariant]{Items: []*datastore.ProductVariant{{UID: parentUID}}},
	})
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "missing scoped cursors must not be replaced with legacy keyset cursors")
}

func TestVariantCurrentReadsMaskUnprovedPricingButPreserveHistory(t *testing.T) {
	pricing, err := validate.DecodeStoredPricing([]byte(projectedPricingFixture))
	require.NoError(t, err)
	validator, err := validate.NewPricingValidator()
	require.NoError(t, err)
	evidence, err := validator.CheckPricing(t.Context(), globalIDTestVariantUID, pricing)
	require.NoError(t, err)
	for _, mode := range []string{"current", "missing", "owner", "content", "profile", "count", "summary-count", "summary-hash", "summary-currencies", "summary-strategies", "invalid-price"} {
		t.Run(mode, func(t *testing.T) {
			proof := *evidence
			status := catalog.ProductVariantStatus{
				ObservedGeneration: 7, PricingEvidence: &proof,
				Conditions: []catalog.Condition{
					{Type: catalog.ConditionPricingAccepted, Status: catalog.ConditionTrue},
					{Type: catalog.ConditionReady, Status: catalog.ConditionTrue},
					{Type: catalog.ConditionAdmissionAccepted, Status: catalog.ConditionTrue},
					{Type: catalog.ConditionProductResolved, Status: catalog.ConditionFalse, Reason: "DependencyNotFound"},
				},
				Resolved: &catalog.ResolvedProductVariantDefinition{
					PriceSet: &catalog.ResolvedPriceSetDefinition{
						Name: "retail", Hash: evidence.PricingDigest, CompiledExpressions: 1, PriceCount: 1,
						Currencies: []string{"USD"}, Strategies: []string{"fixedUnitPrice"},
					},
					Inventory: &catalog.ResolvedInventoryDefinition{Managed: true},
				},
			}
			spec := []byte(`{"pricing":` + projectedPricingFixture + `}`)
			switch mode {
			case "missing":
				status.PricingEvidence = nil
			case "owner":
				proof.VariantUID = globalIDTestProductUID
			case "content":
				proof.PricingDigest = "old"
			case "profile":
				proof.ProfileDigest = "old"
			case "count":
				proof.CheckedExpressions++
			case "summary-count":
				status.Resolved.PriceSet.CompiledExpressions++
			case "summary-hash":
				status.Resolved.PriceSet.Hash = "old"
			case "summary-currencies":
				status.Resolved.PriceSet.Currencies = []string{"EUR"}
			case "summary-strategies":
				status.Resolved.PriceSet.Strategies = []string{"percentage"}
			case "invalid-price":
				spec = bytes.Replace(spec, []byte("9007199254740993.00000001"), []byte("not-money"), 1)
			}
			rawStatus, err := json.Marshal(status)
			require.NoError(t, err)
			variant := &datastore.ProductVariant{
				UID: globalIDTestVariantUID, Namespace: "test-store", Name: "priced", Kind: "ProductVariant",
				Spec: spec, Status: rawStatus,
			}
			current := DatastoreVariantToGraphQL(variant)
			_, root := newGlobalIDTestResolver(t)
			current.Status, err = root.ProductVariant().Status(t.Context(), current)
			require.NoError(t, err)
			require.NotNil(t, current.Status)
			require.NotNil(t, current.Status.Resolved.Inventory)
			for _, condition := range current.Status.Conditions {
				if condition.Type == catalog.ConditionPricingAccepted || condition.Type == catalog.ConditionReady {
					require.Equal(t, mode == "current" && condition.Type == catalog.ConditionPricingAccepted,
						condition.Status == model.ConditionStatusTrue, mode)
					if mode != "current" {
						require.Equal(t, stringPointer("PricingValidationRequired"), condition.Reason)
					} else if condition.Type == catalog.ConditionReady {
						require.Equal(t, stringPointer("ParentResolutionUnverified"), condition.Reason)
					}
				}
				if condition.Type == catalog.ConditionAdmissionAccepted {
					require.Equal(t, model.ConditionStatusTrue, condition.Status)
				}
				if condition.Type == catalog.ConditionProductResolved {
					require.Equal(t, stringPointer("DependencyNotFound"), condition.Reason)
				}
			}
			require.Equal(t, mode == "current", current.Status.Resolved.PriceSet != nil)
			payload, err := json.Marshal(variant)
			require.NoError(t, err)
			event := datastore.ResourceWatchEvent{
				Type: datastore.ResourceWatchAdded, Kind: "ProductVariant", Namespace: variant.Namespace, Name: variant.Name, Payload: payload,
			}
			historical, err := productVariantJournalEventToGraphQL(event)
			require.NoError(t, err)
			historicalStatus, err := root.ProductVariant().Status(t.Context(), historical.ProductVariant)
			require.NoError(t, err)
			require.Equal(t, model.ConditionStatusTrue, historicalStatus.Conditions[0].Status)
			require.NotNil(t, historicalStatus.Resolved.PriceSet)
			generic, err := catalogTargetJournalEventToGeneric("ProductVariant", event)
			require.NoError(t, err)
			encoded, err := json.Marshal(generic.Object["status"])
			require.NoError(t, err)
			require.Contains(t, string(encoded), `"status":"TRUE"`)
			require.Equal(t, rawStatus, []byte(variant.Status), "read masking cannot persist status")
		})
	}
}

func TestVariantCurrentReadsPreserveNegativeDiagnosticsAndAbsentStatus(t *testing.T) {
	_, root := newGlobalIDTestResolver(t)
	variant := &datastore.ProductVariant{UID: globalIDTestVariantUID, Spec: []byte(`{"pricing":{"invalid":true}}`)}
	require.Nil(t, DatastoreVariantToGraphQL(variant).Status)
	variant.Status = []byte(`{"conditions":[{"type":"PricingAccepted","status":"False","reason":"InvalidAuthoredPrice"},{"type":"Ready","status":"Unknown","reason":"DependencyPending"}]}`)
	status, err := root.ProductVariant().Status(t.Context(), DatastoreVariantToGraphQL(variant))
	require.NoError(t, err)
	require.Equal(t, stringPointer("InvalidAuthoredPrice"), status.Conditions[0].Reason)
	require.Equal(t, stringPointer("DependencyPending"), status.Conditions[1].Reason)
}
