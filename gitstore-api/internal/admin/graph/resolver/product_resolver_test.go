// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/99designs/gqlgen/client"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

func newProductResolverEnv(t *testing.T) (*queryResolver, datastore.Datastore) {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	r, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)
	return &queryResolver{Resolver: r}, store
}

func seedProduct(t *testing.T, store datastore.Datastore, ns, name string) *datastore.Product {
	t.Helper()
	p := &datastore.Product{
		UID:               uuid.New().String(),
		Namespace:         ns,
		Name:              name,
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "Product",
		CreationTimestamp: time.Now().UTC(),
	}
	require.NoError(t, store.CreateProduct(context.Background(), p))
	return p
}

// ── ProductBy.namespacePath arm ───────────────────────────────────────────────

func TestProductResolver_NamespacePath_ReturnsProduct(t *testing.T) {
	qr, store := newProductResolverEnv(t)
	p := seedProduct(t, store, "my-store", "widget")

	by := model.ProductBy{NamespacePath: &model.ProductNamespacePath{
		Namespace: "my-store",
		Name:      "widget",
	}}
	got, err := qr.Product(context.Background(), by)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, mustEncodeNodeID(nodeKindProduct, p.UID), got.ID)
}

func TestProductResolver_NamespacePath_NotFound_ReturnsError(t *testing.T) {
	qr, _ := newProductResolverEnv(t)

	by := model.ProductBy{NamespacePath: &model.ProductNamespacePath{
		Namespace: "my-store",
		Name:      "no-such-product",
	}}
	got, err := qr.Product(context.Background(), by)
	assert.Nil(t, got)
	requireReadNotFoundEnvelope(t, err, nodeKindProduct)
}

// ── ProductBy.id arm ─────────────────────────────────────────────────────────

func TestProductResolver_ID_ReturnsProduct(t *testing.T) {
	qr, store := newProductResolverEnv(t)
	p := seedProduct(t, store, "my-store", "gadget")

	encodedID := mustEncodeNodeID(nodeKindProduct, p.UID)
	by := model.ProductBy{ID: &encodedID}

	got, err := qr.Product(context.Background(), by)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, encodedID, got.ID)
}

func TestProductResolver_ID_NotFound_ReturnsError(t *testing.T) {
	qr, _ := newProductResolverEnv(t)

	nonExistent := mustEncodeNodeID(nodeKindProduct, uuid.New().String())
	by := model.ProductBy{ID: &nonExistent}

	got, err := qr.Product(context.Background(), by)
	assert.Nil(t, got)
	requireReadNotFoundEnvelope(t, err, nodeKindProduct)
}

func TestProductResolver_ID_InvalidEncoding_ReturnsError(t *testing.T) {
	qr, _ := newProductResolverEnv(t)

	invalid := "not-a-valid-global-id"
	by := model.ProductBy{ID: &invalid}

	got, err := qr.Product(context.Background(), by)
	assert.Nil(t, got)
	require.ErrorContains(t, err, "invalid global ID")
}

// ── Default arm (no selector) ────────────────────────────────────────────────

func TestProductResolver_NoSelector_ReturnsError(t *testing.T) {
	qr, _ := newProductResolverEnv(t)

	got, err := qr.Product(context.Background(), model.ProductBy{})
	assert.Nil(t, got)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "selector")
}

// ── Converter integration via resolver ───────────────────────────────────────

func TestProductResolver_SpecHydratedViaResolver(t *testing.T) {
	qr, store := newProductResolverEnv(t)
	p := seedProduct(t, store, "my-store", "spec-product")
	p.Spec = []byte(`{"title":"My Widget","tags":["featured"]}`)
	expectedResourceVersion := p.ResourceVersion
	datastore.AdvanceProductSystemVersion(p)
	require.NoError(t, store.UpdateProduct(context.Background(), p, expectedResourceVersion))

	encodedID := mustEncodeNodeID(nodeKindProduct, p.UID)
	by := model.ProductBy{ID: &encodedID}

	got, err := qr.Product(context.Background(), by)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.Spec)
	assert.Equal(t, "My Widget", got.Spec.Title)
	assert.Equal(t, []string{"featured"}, got.Spec.Tags)
}

// ── T027: Product with no status blob returns nil status (FR-011) ─────────────

func TestProductResolver_StatusAbsent_ReturnsNilStatus(t *testing.T) {
	qr, store := newProductResolverEnv(t)
	p := seedProduct(t, store, "my-store", "no-status-product")
	// Explicitly leave p.Status nil (never written by controller).

	encodedID := mustEncodeNodeID(nodeKindProduct, p.UID)
	by := model.ProductBy{ID: &encodedID}

	got, err := qr.Product(context.Background(), by)
	require.NoError(t, err)
	require.NotNil(t, got)
	// status must be null, not an empty object (FR-011).
	assert.Nil(t, got.Status)
}

type signedProductListingStore struct {
	datastore.Datastore
	namespace *datastore.Namespace
	products  []*datastore.Product
	key       []byte
	keyError  error
	listCalls int
	page      *datastore.PageResult[datastore.Product]
}

func (s *signedProductListingStore) ProductCursorKey(context.Context) ([]byte, error) {
	return s.key, s.keyError
}

func (s *signedProductListingStore) GetNamespaceByName(context.Context, string) (*datastore.Namespace, error) {
	return s.namespace, nil
}

func (s *signedProductListingStore) ListProducts(_ context.Context, _ string, params datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	s.listCalls++
	if s.page != nil {
		return s.page, nil
	}
	products := append([]*datastore.Product(nil), s.products...)
	for _, bound := range []struct {
		cursor string
		after  bool
	}{
		{params.After, true},
		{params.Before, false},
	} {
		if bound.cursor == "" {
			continue
		}
		codec, err := datastore.NewProductCursorCodec(s.key)
		if err != nil {
			return nil, err
		}
		positions, err := codec.Decode(bound.cursor, datastore.ProductCursorScope{
			SchemaGeneration: datastore.ProductCursorSchemaGeneration,
			NamespaceUID:     params.NamespaceUID,
		})
		if err != nil {
			return nil, err
		}
		boundary := positions[0]
		filtered := make([]*datastore.Product, 0, len(products))
		for _, product := range products {
			older := product.CreationTimestamp.Before(boundary.CreationTimestamp) ||
				(product.CreationTimestamp.Equal(boundary.CreationTimestamp) && product.UID < boundary.UID)
			newer := product.CreationTimestamp.After(boundary.CreationTimestamp) ||
				(product.CreationTimestamp.Equal(boundary.CreationTimestamp) && product.UID > boundary.UID)
			equal := product.CreationTimestamp.Equal(boundary.CreationTimestamp) && product.UID == boundary.UID
			if (bound.after && older) || (!bound.after && newer) || (boundary.Inclusive && equal) {
				filtered = append(filtered, product)
			}
		}
		products = filtered
	}
	result := &datastore.PageResult[datastore.Product]{Items: products}
	limit := params.Limit()
	if params.Last > 0 {
		result.HasNext = params.Before != ""
		if len(products) > limit {
			result.Items, result.HasPrevious = products[len(products)-limit:], true
		}
	} else {
		result.HasPrevious = params.After != ""
		if len(products) > limit {
			result.Items, result.HasNext = products[:limit], true
		}
	}
	return result, nil
}

func newSignedProductListingEnv(t *testing.T) (*queryResolver, *signedProductListingStore) {
	t.Helper()
	store := &signedProductListingStore{
		namespace: &datastore.Namespace{UID: uuid.NewString(), Name: "shop"},
		key:       bytes.Repeat([]byte{0x79}, 32),
	}
	for i := 4; i > 0; i-- {
		store.products = append(store.products, &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", i),
			Namespace: "shop", NamespaceUID: store.namespace.UID, Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		})
	}
	root, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)
	return &queryResolver{Resolver: root}, store
}

func TestProductsGraphQLRejectsScanContinuation(t *testing.T) {
	for _, backward := range []bool{false, true} {
		for _, withEdge := range []bool{false, true} {
			t.Run(fmt.Sprintf("backward=%t/edge=%t", backward, withEdge), func(t *testing.T) {
				qr, store := newSignedProductListingEnv(t)
				position := &datastore.PageCursor{
					CreatedAt: store.products[0].CreationTimestamp,
					ID:        "00000000-0000-0000-0000-000000000003",
					Inclusive: true,
				}
				page := &datastore.PageResult[datastore.Product]{}
				if withEdge {
					page.Items = store.products[:1]
				}
				if backward {
					page.HasPrevious, page.HasNext = true, withEdge
					page.StartCursor = position
				} else {
					page.HasNext, page.HasPrevious = true, withEdge
					page.EndCursor = position
				}
				store.page = page
				server := client.New(handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: qr.Resolver})))
				args := "first:1"
				if backward {
					args = "last:1"
				}
				var response struct{ Products *model.ProductConnection }
				err := server.Post(`{products(namespace:"shop",`+args+`){
					edges{cursor node{metadata{name}}}
					pageInfo{startCursor endCursor hasNextPage hasPreviousPage}
				}}`, &response)
				require.Error(t, err)
			})
		}
	}
}

func TestCategoryProductRelayBoundaries(t *testing.T) {
	_, store := newSignedProductListingEnv(t)
	position := &datastore.PageCursor{
		CreatedAt: store.products[0].CreationTimestamp,
		ID:        "00000000-0000-0000-0000-000000000003|scope",
	}
	for _, backward := range []bool{false, true} {
		for _, withEdge := range []bool{false, true} {
			t.Run(fmt.Sprintf("backward=%t/edge=%t", backward, withEdge), func(t *testing.T) {
				page := &datastore.PageResult[datastore.Product]{}
				if withEdge {
					page.Items = store.products[:1]
				}
				if backward {
					page.HasPrevious, page.HasNext, page.StartCursor = true, withEdge, position
				} else {
					page.HasNext, page.HasPrevious, page.EndCursor = true, withEdge, position
				}
				connection := buildCategoryProductConnection("category-uid", page)
				if withEdge {
					require.Equal(t, page.HasNext, connection.PageInfo.HasNextPage)
					require.Equal(t, page.HasPrevious, connection.PageInfo.HasPreviousPage)
					require.Equal(t, connection.Edges[0].Cursor, *connection.PageInfo.StartCursor)
					require.Equal(t, connection.Edges[0].Cursor, *connection.PageInfo.EndCursor)
				} else {
					require.Empty(t, connection.Edges)
					require.Nil(t, connection.PageInfo.StartCursor)
					require.Nil(t, connection.PageInfo.EndCursor)
					require.False(t, connection.PageInfo.HasNextPage)
					require.False(t, connection.PageInfo.HasPreviousPage)
				}
			})
		}
	}
}

func TestCategoryProductEdgesUsePhysicalPositions(t *testing.T) {
	_, store := newSignedProductListingEnv(t)
	product := store.products[0]
	physical := &datastore.PageCursor{CreatedAt: product.CreationTimestamp, ID: product.UID + "|live-scope"}
	retired := &datastore.PageCursor{CreatedAt: product.CreationTimestamp, ID: product.UID + "|retired-scope"}
	for _, backward := range []bool{false, true} {
		for _, sparse := range []bool{false, true} {
			page := &datastore.PageResult[datastore.Product]{
				Items: []*datastore.Product{product}, ItemCursors: []*datastore.PageCursor{physical},
				StartCursor: physical, EndCursor: physical,
			}
			if sparse && backward {
				page.StartCursor, page.HasPrevious = retired, true
			} else if sparse {
				page.EndCursor, page.HasNext = retired, true
			}
			connection := buildCategoryProductConnection("category-uid", page)
			raw, err := decodeCategoryProductCursor("category-uid", connection.Edges[0].Cursor)
			require.NoError(t, err)
			expected := datastore.EncodeCategoryProductPosition(physical)
			require.Equal(t, expected, raw)
			decoded, err := datastore.DecodeCategoryProductPosition(raw)
			require.NoError(t, err)
			require.Equal(t, physical, decoded)
			_, err = decodeCategoryProductCursor("another-category", connection.Edges[0].Cursor)
			require.Error(t, err)
			require.Equal(t, connection.Edges[0].Cursor, *connection.PageInfo.StartCursor)
			require.Equal(t, connection.Edges[0].Cursor, *connection.PageInfo.EndCursor)
		}
	}
}

func TestCategoryProductResolverPassesEdgeCursor(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			base, err := memdb.New()
			require.NoError(t, err)
			product := &datastore.Product{UID: "item", Namespace: "shop", Name: "item", CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
			page := &datastore.PageResult[datastore.Product]{Items: []*datastore.Product{product}}
			id := product.UID + "|live-scope"
			page.ItemCursors = []*datastore.PageCursor{{CreatedAt: product.CreationTimestamp, ID: id}}
			store := &categoryProductContinuationStore{
				Datastore: base, CategoryProductIndex: base.(datastore.CategoryProductIndex),
				pages: []*datastore.PageResult[datastore.Product]{page, {}},
			}
			root, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
			require.NoError(t, err)
			resolver := &categoryResolver{root}
			namespace := "shop"
			category := &model.Category{ID: mustEncodeNodeID(nodeKindCategory, "category-uid"), Metadata: &model.ObjectMeta{Namespace: &namespace}}
			size := int32(1)
			var first, last *int32
			if backward {
				last = &size
			} else {
				first = &size
			}
			connection, err := resolver.Products(t.Context(), category, first, nil, last, nil)
			require.NoError(t, err)
			cursor := connection.Edges[0].Cursor
			var after, before *string
			if backward {
				before = &cursor
			} else {
				after = &cursor
			}
			_, err = resolver.Products(t.Context(), category, first, after, last, before)
			require.NoError(t, err)
			seek := store.params[1].After
			if backward {
				seek = store.params[1].Before
			}
			require.Equal(t, datastore.EncodeCategoryProductPosition(page.ItemCursors[0]), seek)
		})
	}
}

func TestProductsGraphQLRejectsEmptyNonterminalPage(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			qr, store := newSignedProductListingEnv(t)
			position := &datastore.PageCursor{CreatedAt: store.products[1].CreationTimestamp, ID: store.products[1].UID}
			store.page = &datastore.PageResult[datastore.Product]{}
			size := "first"
			if backward {
				size = "last"
				store.page.HasPrevious, store.page.StartCursor = true, position
			} else {
				store.page.HasNext, store.page.EndCursor = true, position
			}
			server := client.New(handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: qr.Resolver})))
			var response struct{ Products *model.ProductConnection }
			err := server.Post(`{products(namespace:"shop",`+size+`:1){
				edges{cursor} pageInfo{startCursor endCursor hasNextPage hasPreviousPage}
			}}`, &response)
			require.Error(t, err)
			var first, last *int32
			count := int32(1)
			if backward {
				last = &count
			} else {
				first = &count
			}
			_, err = qr.Products(t.Context(), "shop", first, nil, last, nil)
			var gqlErr *gqlerror.Error
			require.ErrorAs(t, err, &gqlErr)
			require.Equal(t, "PROJECTION_NOT_READY", gqlErr.Extensions["code"])
			require.Equal(t, true, gqlErr.Extensions["retryable"])
		})
	}
}

type categoryProductContinuationStore struct {
	datastore.Datastore
	datastore.CategoryProductIndex
	pages  []*datastore.PageResult[datastore.Product]
	params []datastore.PageParams
}

func (s *categoryProductContinuationStore) ListCategoryProducts(_ context.Context, _, _ string, params datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	s.params = append(s.params, params)
	page := s.pages[0]
	s.pages = s.pages[1:]
	return page, nil
}

func TestCategoryProductResolverEmptyPage(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			base, err := memdb.New()
			require.NoError(t, err)
			position := &datastore.PageCursor{CreatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), ID: "boundary|scope", Inclusive: true}
			empty := &datastore.PageResult[datastore.Product]{}
			if backward {
				empty.HasPrevious, empty.StartCursor = true, position
			} else {
				empty.HasNext, empty.EndCursor = true, position
			}
			store := &categoryProductContinuationStore{
				Datastore: base, CategoryProductIndex: base.(datastore.CategoryProductIndex),
				pages: []*datastore.PageResult[datastore.Product]{empty},
			}
			root, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
			require.NoError(t, err)
			resolver := &categoryResolver{root}
			namespace := "shop"
			category := &model.Category{ID: mustEncodeNodeID(nodeKindCategory, "category-uid"), Metadata: &model.ObjectMeta{Namespace: &namespace}}
			size := int32(1)
			var first, last *int32
			if backward {
				last = &size
			} else {
				first = &size
			}
			page, err := resolver.Products(t.Context(), category, first, nil, last, nil)
			require.NoError(t, err)
			require.Empty(t, page.Edges)
			require.False(t, page.PageInfo.HasNextPage)
			require.False(t, page.PageInfo.HasPreviousPage)
			require.Nil(t, page.PageInfo.StartCursor)
			require.Nil(t, page.PageInfo.EndCursor)
		})
	}
}

func TestProductsGraphQLSignedCursors(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			qr, store := newSignedProductListingEnv(t)
			server := client.New(handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: qr.Resolver})))
			size, seek := "first", "after"
			wantNames := []string{"product-4", "product-3", "product-2", "product-1"}
			if backward {
				size, seek = "last", "before"
				wantNames = []string{"product-1", "product-2", "product-3", "product-4"}
			}
			codec, err := datastore.NewProductCursorCodec(store.key)
			require.NoError(t, err)
			scope := datastore.ProductCursorScope{
				SchemaGeneration: datastore.ProductCursorSchemaGeneration,
				NamespaceUID:     store.namespace.UID,
			}
			var cursor string
			for i, name := range wantNames {
				args := size + ":1"
				if cursor != "" {
					args += fmt.Sprintf(",%s:%q", seek, cursor)
				}
				var response struct{ Products model.ProductConnection }
				require.NoError(t, server.Post(`{products(namespace:"shop",`+args+`){
					edges{cursor node{metadata{name}}}
					pageInfo{startCursor endCursor hasNextPage hasPreviousPage}
				}}`, &response))
				connection := &response.Products
				require.Len(t, connection.Edges, 1)
				require.Equal(t, name, connection.Edges[0].Node.Metadata.Name)
				cursor = connection.Edges[0].Cursor
				require.Equal(t, cursor, *connection.PageInfo.StartCursor)
				require.Equal(t, cursor, *connection.PageInfo.EndCursor)
				positions, err := codec.Decode(cursor, scope)
				require.NoError(t, err)
				require.Len(t, positions, 64)
				for shard, position := range positions {
					require.Equal(t, uint8(shard), position.Shard)
					require.Equal(t, store.products[0].CreationTimestamp, position.CreationTimestamp)
					require.Equal(t, positions[0].UID, position.UID)
				}
				if !backward {
					require.Equal(t, i < 3, connection.PageInfo.HasNextPage)
					require.Equal(t, i > 0, connection.PageInfo.HasPreviousPage)
				} else {
					require.Equal(t, i < 3, connection.PageInfo.HasPreviousPage)
					require.Equal(t, i > 0, connection.PageInfo.HasNextPage)
				}
			}
			wrongScope := scope
			wrongScope.NamespaceUID = uuid.NewString()
			_, err = codec.Decode(cursor, wrongScope)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			wrongScope = scope
			wrongScope.SchemaGeneration++
			_, err = codec.Decode(cursor, wrongScope)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			var rejected struct{ Products model.ProductConnection }
			store.namespace.UID = uuid.NewString()
			require.Error(t, server.Post(fmt.Sprintf(`{products(namespace:"shop",%s:1,%s:%q){edges{cursor}}}`,
				size, seek, cursor), &rejected))
		})
	}
}

func TestProductsRejectIncompatibleArguments(t *testing.T) {
	qr, store := newSignedProductListingEnv(t)
	negative := int32(-1)
	for _, test := range []struct {
		first, last   *int32
		after, before *string
	}{
		{first: &negative}, {last: &negative},
	} {
		_, err := qr.Products(t.Context(), "shop", test.first, test.after, test.last, test.before)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	require.Zero(t, store.listCalls)
}

func TestProductsGraphQLMixedCursorBounds(t *testing.T) {
	qr, store := newProductResolverEnv(t)
	t.Cleanup(func() { _ = store.Close() })
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "shop"}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	for i := 4; i > 0; i-- {
		require.NoError(t, store.CreateProduct(t.Context(), &datastore.Product{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", i),
			Namespace: "shop", NamespaceUID: namespace.UID, Name: fmt.Sprintf("product-%d", i),
			CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		}))
	}
	server := client.New(handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: qr.Resolver})))
	query := func(args string) (*model.ProductConnection, error) {
		var response struct{ Products model.ProductConnection }
		err := server.Post(`{products(namespace:"shop"`+args+`){
			edges{cursor node{metadata{name}}}
			pageInfo{startCursor endCursor hasNextPage hasPreviousPage}
		}}`, &response)
		return &response.Products, err
	}
	forward, err := query(",first:4")
	require.NoError(t, err)
	backward, err := query(",last:4")
	require.NoError(t, err)
	require.Len(t, forward.Edges, 4)
	require.Len(t, backward.Edges, 4)
	key, err := store.(datastore.ProductCursorKeyProvider).ProductCursorKey(t.Context())
	require.NoError(t, err)
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)

	for i := range forward.Edges {
		require.Equal(t, forward.Edges[i].Cursor, backward.Edges[i].Cursor)
	}
	for _, source := range []struct {
		name       string
		connection *model.ProductConnection
	}{
		{"forward", forward},
		{"backward", backward},
	} {
		for _, boundary := range []struct {
			name   string
			cursor string
			index  int
		}{
			{"start", *source.connection.PageInfo.StartCursor, 0},
			{"interior", source.connection.Edges[1].Cursor, 1},
			{"end", *source.connection.PageInfo.EndCursor, 3},
		} {
			for _, seek := range []string{"after", "before"} {
				t.Run(source.name+"/"+boundary.name+"/"+seek, func(t *testing.T) {
					size := "first:4"
					start, end := boundary.index+1, 4
					if seek == "before" {
						size = "last:4"
						start, end = 0, boundary.index
					}
					result, err := query(fmt.Sprintf(",%s,%s:%q", size, seek, boundary.cursor))
					require.NoError(t, err)
					require.Len(t, result.Edges, end-start)
					for i, edge := range result.Edges {
						require.Equal(t, forward.Edges[start+i].Node.Metadata.Name, edge.Node.Metadata.Name)
						require.Equal(t, forward.Edges[start+i].Cursor, edge.Cursor)
					}
				})
			}
		}
	}
	positions, err := codec.Decode(forward.Edges[1].Cursor, datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration, NamespaceUID: namespace.UID,
	})
	require.NoError(t, err)
	wrongSchema, err := codec.Encode(datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration + 1, NamespaceUID: namespace.UID,
	}, positions)
	require.NoError(t, err)
	wrongNamespace, err := codec.Encode(datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration, NamespaceUID: uuid.NewString(),
	}, positions)
	require.NoError(t, err)
	for _, invalid := range []string{wrongSchema, wrongNamespace, forward.Edges[1].Cursor + "x"} {
		for _, seek := range []string{"after", "before"} {
			_, err := query(fmt.Sprintf(",first:2,%s:%q", seek, invalid))
			require.Error(t, err)
		}
	}

	for _, tt := range []struct {
		name, size           string
		after, before        int
		want                 []string
		hasNext, hasPrevious bool
	}{
		{"first before", ",first:2", -1, 2, []string{"product-4", "product-3"}, false, false},
		{"last after", ",last:2", 1, -1, []string{"product-2", "product-1"}, false, true},
		{"forward both", ",first:2", 0, 3, []string{"product-3", "product-2"}, false, true},
		{"backward both", ",last:2", 0, 3, []string{"product-3", "product-2"}, true, true},
		{"first and last", ",first:1,last:2", -1, -1, []string{"product-2", "product-1"}, false, true},
		{"first and last with both bounds", ",first:1,last:2", 0, 3, []string{"product-3", "product-2"}, true, true},
		{"cursor only before", "", -1, 2, []string{"product-4", "product-3"}, false, false},
		{"cursor only both", "", 0, 3, []string{"product-3", "product-2"}, false, true},
		{"equal bounds", ",first:2", 1, 1, nil, false, true},
		{"equal backward bounds", ",last:2", 1, 1, nil, true, true},
		{"reversed forward bounds", ",first:2", 3, 0, nil, false, true},
		{"reversed backward bounds", ",last:2", 3, 0, nil, true, true},
		{"zero first last", ",first:0,last:2", -1, -1, []string{"product-2", "product-1"}, false, true},
		{"zero last first", ",first:2,last:0", -1, -1, []string{"product-4", "product-3"}, true, false},
		{"empty cursors", `,first:2,after:"",before:""`, -1, -1, []string{"product-4", "product-3"}, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			args := tt.size
			if tt.after >= 0 {
				args += fmt.Sprintf(",after:%q", backward.Edges[tt.after].Cursor)
			}
			if tt.before >= 0 {
				args += fmt.Sprintf(",before:%q", forward.Edges[tt.before].Cursor)
			}
			result, err := query(args)
			if len(tt.want) == 0 && tt.hasPrevious && (tt.name == "equal backward bounds" || tt.name == "reversed backward bounds") {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, result.Edges, len(tt.want))
			require.Equal(t, tt.hasNext, result.PageInfo.HasNextPage)
			require.Equal(t, tt.hasPrevious, result.PageInfo.HasPreviousPage)
			if len(result.Edges) == 0 {
				require.Nil(t, result.PageInfo.StartCursor)
				require.Nil(t, result.PageInfo.EndCursor)
				return
			}
			for _, continuation := range []struct {
				more   bool
				cursor *string
				args   string
			}{
				{tt.hasPrevious, result.PageInfo.StartCursor, ",last:4,before:"},
				{tt.hasNext, result.PageInfo.EndCursor, ",first:4,after:"},
			} {
				if !continuation.more {
					continue
				}
				require.NotNil(t, continuation.cursor)
				_, err := codec.Decode(*continuation.cursor, datastore.ProductCursorScope{
					SchemaGeneration: datastore.ProductCursorSchemaGeneration,
					NamespaceUID:     namespace.UID,
				})
				require.NoError(t, err)
				resumed, err := query(continuation.args + fmt.Sprintf("%q", *continuation.cursor))
				require.NoError(t, err)
				require.NotEmpty(t, resumed.Edges)
			}
			for i, edge := range result.Edges {
				require.Equal(t, tt.want[i], edge.Node.Metadata.Name)
				_, err := codec.Decode(edge.Cursor, datastore.ProductCursorScope{
					SchemaGeneration: datastore.ProductCursorSchemaGeneration,
					NamespaceUID:     namespace.UID,
				})
				require.NoError(t, err)
			}
			require.Equal(t, result.Edges[0].Cursor, *result.PageInfo.StartCursor)
			require.Equal(t, result.Edges[len(result.Edges)-1].Cursor, *result.PageInfo.EndCursor)
		})
	}
	firstBefore, err := query(fmt.Sprintf(",first:1,before:%q", backward.Edges[3].Cursor))
	require.NoError(t, err)
	resumedForward, err := query(fmt.Sprintf(",first:1,after:%q", firstBefore.Edges[0].Cursor))
	require.NoError(t, err)
	require.Equal(t, "product-3", resumedForward.Edges[0].Node.Metadata.Name)
	lastAfter, err := query(fmt.Sprintf(",last:1,after:%q", forward.Edges[0].Cursor))
	require.NoError(t, err)
	resumedBackward, err := query(fmt.Sprintf(",last:1,before:%q", lastAfter.Edges[0].Cursor))
	require.NoError(t, err)
	require.Equal(t, "product-2", resumedBackward.Edges[0].Node.Metadata.Name)
	bothSizes, err := query(",first:1,last:2")
	require.NoError(t, err)
	resumedBackward, err = query(fmt.Sprintf(",first:2,last:1,before:%q", bothSizes.Edges[0].Cursor))
	require.NoError(t, err)
	require.Equal(t, "product-3", resumedBackward.Edges[0].Node.Metadata.Name)
}

func TestProductsGraphQLSingleProductTerminalResume(t *testing.T) {
	qr, store := newProductResolverEnv(t)
	t.Cleanup(func() { _ = store.Close() })
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "shop"}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, NamespaceUID: namespace.UID, Name: "only",
		CreationTimestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	require.NoError(t, store.CreateProduct(t.Context(), product))
	server := client.New(handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: qr.Resolver})))
	query := func(args string) *model.ProductConnection {
		var response struct{ Products model.ProductConnection }
		require.NoError(t, server.Post(`{products(namespace:"shop",`+args+`){
			edges{cursor node{metadata{name}}}
			pageInfo{startCursor endCursor hasNextPage hasPreviousPage}
		}}`, &response))
		return &response.Products
	}
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			size, seek := "first", "after"
			if backward {
				size, seek = "last", "before"
			}
			initial := query(size + ":1")
			require.Len(t, initial.Edges, 1)
			require.False(t, initial.PageInfo.HasNextPage)
			require.False(t, initial.PageInfo.HasPreviousPage)
			cursor := initial.PageInfo.EndCursor
			if backward {
				cursor = initial.PageInfo.StartCursor
			}
			require.NotNil(t, cursor)
			terminal := query(fmt.Sprintf("%s:1,%s:%q", size, seek, *cursor))
			require.Empty(t, terminal.Edges)
			require.Equal(t, backward, terminal.PageInfo.HasNextPage)
			require.Equal(t, !backward, terminal.PageInfo.HasPreviousPage)
			require.Nil(t, terminal.PageInfo.StartCursor)
			require.Nil(t, terminal.PageInfo.EndCursor)
		})
	}
}

func TestProductsSignedInteriorEdgesAndCursorOnlyArguments(t *testing.T) {
	qr, store := newSignedProductListingEnv(t)
	two := int32(2)
	codec, err := datastore.NewProductCursorCodec(store.key)
	require.NoError(t, err)
	for _, backward := range []bool{false, true} {
		first, last := &two, (*int32)(nil)
		expected := store.products[:2]
		if backward {
			first, last = nil, &two
			expected = store.products[2:]
		}
		connection, err := qr.Products(t.Context(), "shop", first, nil, last, nil)
		require.NoError(t, err)
		require.Len(t, connection.Edges, 2)
		for i, edge := range connection.Edges {
			positions, err := codec.Decode(edge.Cursor, datastore.ProductCursorScope{
				SchemaGeneration: datastore.ProductCursorSchemaGeneration,
				NamespaceUID:     store.namespace.UID,
			})
			require.NoError(t, err)
			for _, position := range positions {
				require.Equal(t, expected[i].UID, position.UID)
			}
			var resumed *model.ProductConnection
			if !backward {
				resumed, err = qr.Products(t.Context(), "shop", nil, &edge.Cursor, nil, nil)
				require.NoError(t, err)
				require.Equal(t, store.products[i+1].Name, resumed.Edges[0].Node.Metadata.Name)
			} else {
				resumed, err = qr.Products(t.Context(), "shop", nil, nil, nil, &edge.Cursor)
				require.NoError(t, err)
				require.Equal(t, store.products[i+1].Name, resumed.Edges[len(resumed.Edges)-1].Node.Metadata.Name)
			}
		}
	}
	connection, err := qr.Products(t.Context(), "shop", nil, nil, nil, nil)
	require.NoError(t, err)
	_, err = codec.Decode(connection.Edges[0].Cursor, datastore.ProductCursorScope{
		SchemaGeneration: datastore.ProductCursorSchemaGeneration,
		NamespaceUID:     store.namespace.UID,
	})
	require.NoError(t, err)
	store.products[0].NamespaceUID = uuid.NewString()
	_, err = qr.Products(t.Context(), "shop", nil, nil, nil, nil)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductsSigningFailsClosedAndEmptyPages(t *testing.T) {
	qr, store := newSignedProductListingEnv(t)
	for _, key := range [][]byte{nil, bytes.Repeat([]byte{1}, 31)} {
		store.key = key
		_, err := qr.Products(t.Context(), "shop", nil, nil, nil, nil)
		require.ErrorIs(t, err, datastore.ErrProductCursorKeyUnavailable)
	}
	store.keyError = errors.New("key storage unavailable")
	_, err := qr.Products(t.Context(), "shop", nil, nil, nil, nil)
	require.ErrorIs(t, err, datastore.ErrProductCursorKeyUnavailable)
	require.ErrorIs(t, err, store.keyError)
	require.Zero(t, store.listCalls)
	store.keyError, store.key = nil, bytes.Repeat([]byte{0x79}, 32)
	store.products = nil
	connection, err := qr.Products(t.Context(), "shop", nil, nil, nil, nil)
	require.NoError(t, err)
	require.Empty(t, connection.Edges)
	require.Nil(t, connection.PageInfo.StartCursor)
	require.Nil(t, connection.PageInfo.EndCursor)
	qr.service.store = struct{ datastore.Datastore }{store}
	_, err = qr.Products(t.Context(), "shop", nil, nil, nil, nil)
	require.ErrorIs(t, err, datastore.ErrProductCursorKeyUnavailable)
}

func TestProductSigningPreservesOtherConnectionCursors(t *testing.T) {
	_, store := newSignedProductListingEnv(t)
	first := store.products[0]
	legacyCursor := EncodeKeysetCursor(first.CreationTimestamp, first.UID)
	collection := BuildProductConnectionFromSlice(store.products, datastore.PageParams{First: 1})
	require.Equal(t, legacyCursor, collection.Edges[0].Cursor)
	next := BuildProductConnectionFromSlice(store.products, datastore.PageParams{First: 1, After: legacyCursor})
	require.Equal(t, store.products[1].Name, next.Edges[0].Node.Metadata.Name)
	files := BuildFileConnection(&datastore.PageResult[datastore.File]{Items: []*datastore.File{{
		UID: first.UID, CreationTimestamp: first.CreationTimestamp,
	}}})
	require.Equal(t, legacyCursor, files.Edges[0].Cursor)
	categories := BuildCategoryConnection(&datastore.PageResult[datastore.CategoryTaxonomy]{Items: []*datastore.CategoryTaxonomy{{
		UID: first.UID, CreationTimestamp: first.CreationTimestamp,
	}}})
	require.Equal(t, legacyCursor, categories.Edges[0].Cursor)
}
