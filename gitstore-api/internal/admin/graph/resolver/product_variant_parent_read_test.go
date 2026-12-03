// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type variantParentReadStoreFixture struct {
	datastore.Datastore
	datastore.ProductVariantPageStore
	read func(context.Context, datastore.ProductVariantParentReadRequest) (datastore.ProductVariantParentReadResult, error)
	page func(context.Context, []datastore.ProductVariantParentReadRequest) ([]datastore.ProductVariantParentReadResult, error)
	list func(context.Context, string, string, datastore.PageParams) (*datastore.ProductVariantPage, error)
}

func (s *variantParentReadStoreFixture) ReadProductVariantParentStatus(ctx context.Context, request datastore.ProductVariantParentReadRequest) (datastore.ProductVariantParentReadResult, error) {
	return s.read(ctx, request)
}

func (s *variantParentReadStoreFixture) ReadProductVariantParentPageStatus(ctx context.Context, requests []datastore.ProductVariantParentReadRequest) ([]datastore.ProductVariantParentReadResult, error) {
	return s.page(ctx, requests)
}

func (s *variantParentReadStoreFixture) ListProductVariantsByProductUID(ctx context.Context, namespace, uid string, params datastore.PageParams) (*datastore.ProductVariantPage, error) {
	return s.list(ctx, namespace, uid, params)
}

func TestVariantProductPageSharesAuthorizedCurrentProof(t *testing.T) {
	for _, mode := range []string{"current", "large-page", "foreign-child", "earlier-deadline", "terminating", "unknown", "backend-error", "malformed-results", "denied", "authorization-unavailable", "unsupported", "busy", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			store, root := newGlobalIDTestResolver(t)
			provider := testutil.NewAllowAllAuthZ()
			if mode == "denied" {
				provider = testutil.NewDenyAllAuthZ(t)
			}
			root.registry = auth.NewProviderRegistry(nil, provider, nil)
			if mode == "authorization-unavailable" {
				root.registry = auth.NewProviderRegistry(nil, nil, nil)
			}
			var sources []*datastore.ProductVariant
			uids := []string{globalIDTestVariantUID, uuid.NewString()}
			if mode == "large-page" {
				for len(uids) < 250 {
					uids = append(uids, uuid.NewString())
				}
			}
			for index, uid := range uids {
				check, err := validate.CheckPricing(t.Context(), nil, nil)
				require.NoError(t, err)
				pricing, err := check.Bind(uid, nil)
				require.NoError(t, err)
				parent := &catalog.ResolvedProductRef{Name: "shirt", UID: globalIDTestProductUID}
				if mode == "foreign-child" && index == 1 {
					parent = &catalog.ResolvedProductRef{Name: "different-parent", UID: uuid.NewString()}
				}
				status, err := json.Marshal(catalog.ProductVariantStatus{
					PricingEvidence: pricing,
					Resolved:        &catalog.ResolvedProductVariantDefinition{Product: parent},
					Conditions: []catalog.Condition{
						{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: 3},
						{Type: catalog.ConditionOptionsAccepted, Status: catalog.ConditionTrue, ObservedGeneration: 3},
					},
				})
				require.NoError(t, err)
				sources = append(sources, &datastore.ProductVariant{UID: uid, Namespace: "shop", Name: uid, ResourceVersion: "7",
					Generation: 3, Spec: []byte(`{"productRef":{"name":"shirt"}}`), Status: status})
			}
			pageCalls, singleCalls := 0, 0
			fixture := &variantParentReadStoreFixture{Datastore: store, ProductVariantPageStore: store.(datastore.ProductVariantPageStore)}
			fixture.list = func(_ context.Context, namespace, uid string, _ datastore.PageParams) (*datastore.ProductVariantPage, error) {
				require.Equal(t, "shop", namespace)
				require.Equal(t, globalIDTestProductUID, uid)
				cursors := make(map[string]string, len(sources))
				for _, source := range sources {
					cursors[source.UID] = source.UID
				}
				return &datastore.ProductVariantPage{PageResult: datastore.PageResult[datastore.ProductVariant]{Items: sources},
					ItemCursors: cursors}, nil
			}
			fixture.read = func(context.Context, datastore.ProductVariantParentReadRequest) (datastore.ProductVariantParentReadResult, error) {
				singleCalls++
				return datastore.ProductVariantParentReadResult{}, nil
			}
			fixture.page = func(ctx context.Context, requests []datastore.ProductVariantParentReadRequest) ([]datastore.ProductVariantParentReadResult, error) {
				pageCalls++
				require.Len(t, provider.Calls, 1, "authorize the common parent before shared storage proof")
				expected := len(sources)
				if mode == "foreign-child" {
					expected--
				}
				require.Len(t, requests, expected)
				for index, request := range requests {
					require.Equal(t, sources[index].UID, request.Identity.UID)
					require.Equal(t, "shop", request.Identity.Namespace)
					require.Equal(t, sources[index].Name, request.Identity.Name)
					require.Equal(t, "7", request.ResourceVersion)
					require.Equal(t, int64(3), request.Generation)
					require.Equal(t, sha256.Sum256(sources[index].Spec), request.SpecDigest)
					require.Equal(t, sha256.Sum256(sources[index].Status), request.StatusDigest)
					require.Equal(t, "shirt", request.ParentName)
					require.Equal(t, globalIDTestProductUID, request.ParentUID)
				}
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 2*time.Second)
				if mode == "earlier-deadline" {
					require.LessOrEqual(t, time.Until(deadline), 500*time.Millisecond)
				}
				results := make([]datastore.ProductVariantParentReadResult, len(requests))
				switch mode {
				case "current", "large-page", "foreign-child", "earlier-deadline":
					results[0].Current = true
				case "terminating":
					results[0].Terminating = true
				case "backend-error":
					results[0].Current = true
					return results, errors.New("unavailable")
				case "malformed-results":
					return []datastore.ProductVariantParentReadResult{{Current: true}}, nil
				}
				return results, nil
			}
			root.store, root.service.store = fixture, fixture
			if mode == "unsupported" {
				root.store = struct{ datastore.Datastore }{store}
			}
			ctx, cancel := context.WithCancel(graphql.WithOperationContext(t.Context(), &graphql.OperationContext{}))
			defer cancel()
			if mode == "earlier-deadline" {
				var finish context.CancelFunc
				ctx, finish = context.WithTimeout(ctx, 500*time.Millisecond)
				defer finish()
			}
			if mode == "canceled" {
				cancel()
			}
			if mode == "busy" {
				for range 16 {
					variantParentReadSlots <- struct{}{}
				}
				defer func() {
					for range 16 {
						<-variantParentReadSlots
					}
				}()
			}
			parent := DatastoreProductToGraphQL(&datastore.Product{UID: globalIDTestProductUID, Namespace: "shop", Name: "shirt"})
			connection, err := root.Product().ProductVariants(ctx, parent, nil, nil, nil, nil)
			require.NoError(t, err)
			require.Len(t, connection.Edges, len(sources))
			for index, edge := range connection.Edges {
				status, err := root.ProductVariant().Status(ctx, edge.Node)
				require.NoError(t, err)
				positive := mode == "current" || mode == "large-page" || mode == "foreign-child" || mode == "earlier-deadline"
				require.Equal(t, positive && index == 0, status.Resolved.Product != nil)
				if mode == "terminating" && index == 0 {
					require.Equal(t, stringPointer("ProductTerminating"), status.Conditions[0].Reason)
				}
				require.Equal(t, []byte(sources[index].Status), []byte(edge.Node.RawStatus), "response proof cannot persist masking")
			}
			require.Zero(t, singleCalls, "a Product-scoped page cannot fall back to N individual parent proofs")
			if mode == "denied" || mode == "authorization-unavailable" || mode == "unsupported" || mode == "busy" || mode == "canceled" {
				require.Zero(t, pageCalls)
			} else {
				require.Equal(t, 1, pageCalls)
			}
			if pageCalls == 1 || mode == "denied" {
				require.Len(t, provider.Calls, 1)
				require.Equal(t, auth.ActionProductRead, provider.Calls[0].Action)
				require.Equal(t, "shirt", provider.Calls[0].Resource.Name)
				require.Equal(t, "shop", provider.Calls[0].Resource.Attrs["namespace"])
			}
			if mode == "current" {
				require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: "shop", ResourceVersion: "1"}))
				require.NoError(t, store.CreateProduct(t.Context(), &datastore.Product{UID: globalIDTestProductUID, Namespace: "shop", Name: "shirt",
					APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", CreationTimestamp: time.Now()}))
				provider.Calls = nil
				server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
				query := fmt.Sprintf(`{ product(by:{id:%q}) { productVariants { edges { node { status { resolved { product { name } } } } } } } }`, parent.ID)
				body, err := json.Marshal(map[string]string{"query": query})
				require.NoError(t, err)
				request := httptest.NewRequest("POST", "/graphql", bytes.NewReader(body))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				server.ServeHTTP(response, request)
				require.Equal(t, 200, response.Code)
				require.NotContains(t, response.Body.String(), `"errors"`)
				require.Contains(t, response.Body.String(), `"product":{"name":"shirt"}`)
				require.Contains(t, response.Body.String(), `"product":null`)
				require.Equal(t, 2, pageCalls, "nested transport status fields share one proof per page")
				require.Zero(t, singleCalls)
				node := connection.Edges[0].Node
				node.RawSpec = append(node.RawSpec, ' ')
				status, err := root.ProductVariant().Status(ctx, node)
				require.NoError(t, err)
				require.Nil(t, status.Resolved.Product, "proof cannot certify changed response source content")
				require.Zero(t, singleCalls)
				node.RawSpec = sources[0].Spec
				status, err = root.ProductVariant().Status(graphql.WithOperationContext(t.Context(), &graphql.OperationContext{}), node)
				require.NoError(t, err)
				require.Nil(t, status.Resolved.Product, "page proof is not a cross-request freshness lease")
				require.Equal(t, 1, singleCalls, "another operation must obtain fresh proof")
			}
		})
	}
}

func TestVariantParentCurrentReadRequiresAuthorizedCurrentProof(t *testing.T) {
	for _, mode := range []string{"current", "terminating", "unknown", "lookup-error", "denied", "authorization-unavailable", "historical", "busy"} {
		t.Run(mode, func(t *testing.T) {
			store, root := newGlobalIDTestResolver(t)
			check, err := validate.CheckPricing(t.Context(), nil, nil)
			require.NoError(t, err)
			pricing, err := check.Bind(globalIDTestVariantUID, nil)
			require.NoError(t, err)
			persisted := catalog.ProductVariantStatus{
				PricingEvidence: pricing,
				Conditions: []catalog.Condition{
					{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: 3},
					{Type: catalog.ConditionOptionsAccepted, Status: catalog.ConditionTrue, ObservedGeneration: 3},
					{Type: catalog.ConditionReady, Status: catalog.ConditionTrue, ObservedGeneration: 3},
					{Type: catalog.ConditionAdmissionAccepted, Status: catalog.ConditionTrue, ObservedGeneration: 3},
				},
				Resolved: &catalog.ResolvedProductVariantDefinition{
					Product:             &catalog.ResolvedProductRef{Name: "shirt", UID: globalIDTestProductUID},
					SelectedOptionsHash: "selected",
					Inventory:           &catalog.ResolvedInventoryDefinition{Managed: true},
				},
			}
			raw, err := json.Marshal(persisted)
			require.NoError(t, err)
			source := &datastore.ProductVariant{
				UID: globalIDTestVariantUID, Namespace: "shop", Name: "blue", Generation: 3, ResourceVersion: "7",
				Spec: []byte(`{"productRef":{"name":"shirt"}}`), Status: raw,
			}
			calls := 0
			root.store = &variantParentReadStoreFixture{Datastore: store, read: func(ctx context.Context, request datastore.ProductVariantParentReadRequest) (datastore.ProductVariantParentReadResult, error) {
				calls++
				require.Equal(t, datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: source.UID}, request.Identity)
				require.Equal(t, "7", request.ResourceVersion)
				require.Equal(t, sha256.Sum256(source.Spec), request.SpecDigest)
				require.Equal(t, sha256.Sum256(source.Status), request.StatusDigest)
				require.Equal(t, "shirt", request.ParentName)
				require.Equal(t, globalIDTestProductUID, request.ParentUID)
				deadline, ok := ctx.Deadline()
				require.True(t, ok)
				require.LessOrEqual(t, time.Until(deadline), 2*time.Second)
				switch mode {
				case "current":
					return datastore.ProductVariantParentReadResult{Current: true}, nil
				case "terminating":
					return datastore.ProductVariantParentReadResult{Terminating: true}, nil
				case "lookup-error":
					return datastore.ProductVariantParentReadResult{Terminating: true}, errors.New("unavailable parent proof")
				}
				return datastore.ProductVariantParentReadResult{}, nil
			}}
			if mode == "denied" {
				root.registry = auth.NewProviderRegistry(nil, testutil.NewDenyAllAuthZ(t), nil)
			} else if mode == "authorization-unavailable" {
				root.registry = auth.NewProviderRegistry(nil, nil, nil)
			}
			variant := DatastoreVariantToGraphQL(source)
			variant.Historical = mode == "historical"
			if mode == "busy" {
				for range 16 {
					variantParentReadSlots <- struct{}{}
				}
				defer func() {
					for range 16 {
						<-variantParentReadSlots
					}
				}()
			}
			status, err := root.ProductVariant().Status(t.Context(), variant)
			require.NoError(t, err)
			positive := mode == "current" || mode == "historical"
			require.Equal(t, positive, status.Resolved.Product != nil)
			require.Equal(t, positive, status.Resolved.SelectedOptionsHash != nil)
			require.NotNil(t, status.Resolved.Inventory)
			for _, condition := range status.Conditions {
				if condition.Type == catalog.ConditionAdmissionAccepted {
					require.Equal(t, model.ConditionStatusTrue, condition.Status)
					continue
				}
				require.Equal(t, positive, condition.Status == model.ConditionStatusTrue)
				if !positive && condition.Type == catalog.ConditionProductResolved {
					reason, want := "ParentResolutionUnverified", model.ConditionStatusUnknown
					if mode == "terminating" {
						reason, want = "ProductTerminating", model.ConditionStatusFalse
					}
					require.Equal(t, stringPointer(reason), condition.Reason)
					require.Equal(t, want, condition.Status, "only a terminating parent is a definite False; an unproven parent is Unknown")
				}
			}
			if mode == "denied" || mode == "authorization-unavailable" || mode == "historical" || mode == "busy" {
				require.Zero(t, calls, "denied or historical status must not inspect current parent")
			} else {
				require.Equal(t, 1, calls)
			}
			require.Equal(t, raw, []byte(source.Status), "response masking mutated persisted status")
		})
	}
}
