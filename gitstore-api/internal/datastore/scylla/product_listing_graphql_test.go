// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestScyllaProductsGraphQLSignedPagination(t *testing.T) {
	writer, reader, _ := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: newID(), Name: "graphql-products-" + newID()[:8]}
	require.NoError(t, writer.CreateNamespace(t.Context(), namespace))

	products := make([]*datastore.Product, 0, 5)
	for i := 0; i < 5; i++ {
		product := newProduct(namespace.Name, fmt.Sprintf("product-%d", i))
		// Include timestamp ties so paging must also preserve UID ordering.
		product.CreationTimestamp = time.Date(2026, 12, 10, 0, 0, i/2, 0, time.UTC)
		product.Generation, product.ResourceVersion = 1, "1"
		require.NoError(t, writer.CreateProduct(t.Context(), product))
		products = append(products, product)
	}
	sort.Slice(products, func(i, j int) bool {
		if products[i].CreationTimestamp.Equal(products[j].CreationTimestamp) {
			return products[i].UID > products[j].UID
		}
		return products[i].CreationTimestamp.After(products[j].CreationTimestamp)
	})
	root, err := resolver.NewResolver(resolver.ResolverDeps{Store: reader, Logger: zap.NewNop()})
	require.NoError(t, err)
	server := httptest.NewServer(handler.NewDefaultServer(
		generated.NewExecutableSchema(generated.Config{Resolvers: root}),
	))
	t.Cleanup(server.Close)
	key, err := reader.(datastore.ProductCursorKeyProvider).ProductCursorKey(t.Context())
	require.NoError(t, err)
	codec, err := datastore.NewProductCursorCodec(key)
	require.NoError(t, err)

	post := func(t *testing.T, args string) (*model.ProductConnection, []struct{ Message string }) {
		t.Helper()
		query := fmt.Sprintf(`{products(namespace:%q,%s){
			edges{cursor node{metadata{name}}}
			pageInfo{startCursor endCursor hasNextPage hasPreviousPage}
		}}`, namespace.Name, args)
		body, err := json.Marshal(map[string]string{"query": query})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
		var envelope struct {
			Data struct {
				Products *model.ProductConnection
			}
			Errors []struct{ Message string }
		}
		require.NoError(t, json.NewDecoder(response.Body).Decode(&envelope))
		return envelope.Data.Products, envelope.Errors
	}

	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			size, seek := "first", "after"
			if backward {
				size, seek = "last", "before"
			}
			scope := datastore.ProductCursorScope{
				SchemaGeneration: datastore.ProductCursorSchemaGeneration,
				NamespaceUID:     namespace.UID,
			}
			cursor := ""
			var actual []string
			for page := 0; page < 3; page++ {
				args := size + ":2"
				if cursor != "" {
					args += fmt.Sprintf(",%s:%q", seek, cursor)
				}
				connection, errors := post(t, args)
				require.Empty(t, errors)
				require.NotNil(t, connection)
				start, end := page*2, min(page*2+2, len(products))
				if backward {
					start, end = max(len(products)-(page+1)*2, 0), len(products)-page*2
				}
				require.Len(t, connection.Edges, end-start)
				var names []string
				for i, edge := range connection.Edges {
					expected := products[start+i]
					require.Equal(t, expected.Name, edge.Node.Metadata.Name)
					names = append(names, edge.Node.Metadata.Name)
					positions, err := codec.Decode(edge.Cursor, scope)
					require.NoError(t, err, "GraphQL must emit authenticated, namespace-bound cursors")
					require.Len(t, positions, datastore.ProductCursorShardCount)
					for shard, position := range positions {
						require.Equal(t, uint8(shard), position.Shard)
						require.Equal(t, expected.UID, position.UID)
						require.Equal(t, expected.CreationTimestamp, position.CreationTimestamp)
					}
					if start+i == 2 {
						for _, tc := range []struct {
							args string
							want int
						}{
							{fmt.Sprintf("first:1,after:%q", edge.Cursor), 3},
							{fmt.Sprintf("last:1,before:%q", edge.Cursor), 1},
						} {
							other, errors := post(t, tc.args)
							require.Empty(t, errors)
							require.NotNil(t, other)
							require.Len(t, other.Edges, 1)
							require.Equal(t, products[tc.want].Name, other.Edges[0].Node.Metadata.Name)
						}
					}
				}
				require.NotNil(t, connection.PageInfo.StartCursor)
				require.NotNil(t, connection.PageInfo.EndCursor)
				require.Equal(t, connection.Edges[0].Cursor, *connection.PageInfo.StartCursor)
				require.Equal(t, connection.Edges[len(connection.Edges)-1].Cursor, *connection.PageInfo.EndCursor)
				if !backward {
					require.Equal(t, page < 2, connection.PageInfo.HasNextPage)
					require.Equal(t, page > 0, connection.PageInfo.HasPreviousPage)
					actual = append(actual, names...)
					cursor = *connection.PageInfo.EndCursor
				} else {
					require.Equal(t, page < 2, connection.PageInfo.HasPreviousPage)
					require.Equal(t, page > 0, connection.PageInfo.HasNextPage)
					actual = append(names, actual...)
					cursor = *connection.PageInfo.StartCursor
				}
			}
			expectedNames := make([]string, len(products))
			for i, product := range products {
				expectedNames[i] = product.Name
			}
			require.Equal(t, expectedNames, actual, "pages must reconstruct the exact namespace listing")

		})
	}

	signedCursor := func(t *testing.T, index int) string {
		t.Helper()
		product := products[index]
		positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
		for shard := range positions {
			positions[shard] = datastore.ProductShardPosition{
				Shard: uint8(shard), CreationTimestamp: product.CreationTimestamp, UID: product.UID,
			}
		}
		cursor, err := codec.Encode(datastore.ProductCursorScope{
			SchemaGeneration: datastore.ProductCursorSchemaGeneration,
			NamespaceUID:     namespace.UID,
		}, positions)
		require.NoError(t, err)
		return cursor
	}

	for _, tc := range []struct {
		name, size           string
		after, before        int
		want                 []int
		hasNext, hasPrevious bool
	}{
		{"first before", "first:2", -1, 2, []int{0, 1}, false, false},
		{"last after", "last:2", 1, -1, []int{3, 4}, false, true},
		{"forward both", "first:2", 0, 4, []int{1, 2}, true, true},
		{"backward both", "last:2", 0, 4, []int{2, 3}, true, true},
		{"first and last", "first:1,last:2", -1, -1, []int{3, 4}, false, true},
		{"first and last with bounds", "first:1,last:2", 0, 4, []int{2, 3}, true, true},
		{"forward equal", "first:2", 1, 1, nil, false, true},
		{"backward equal", "last:2", 1, 1, nil, true, true},
		{"forward reversed", "first:2", 3, 0, nil, false, true},
		{"backward reversed", "last:2", 3, 0, nil, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.size
			if tc.after >= 0 {
				args += fmt.Sprintf(",after:%q", signedCursor(t, tc.after))
			}
			if tc.before >= 0 {
				args += fmt.Sprintf(",before:%q", signedCursor(t, tc.before))
			}
			connection, errors := post(t, args)
			require.Empty(t, errors)
			require.NotNil(t, connection)
			require.Len(t, connection.Edges, len(tc.want))
			require.Equal(t, tc.hasNext, connection.PageInfo.HasNextPage)
			require.Equal(t, tc.hasPrevious, connection.PageInfo.HasPreviousPage)
			for i, edge := range connection.Edges {
				product := products[tc.want[i]]
				require.Equal(t, product.Name, edge.Node.Metadata.Name)
				positions, err := codec.Decode(edge.Cursor, datastore.ProductCursorScope{
					SchemaGeneration: datastore.ProductCursorSchemaGeneration,
					NamespaceUID:     namespace.UID,
				})
				require.NoError(t, err)
				require.Len(t, positions, datastore.ProductCursorShardCount)
				for shard, position := range positions {
					require.Equal(t, uint8(shard), position.Shard)
					require.Equal(t, product.UID, position.UID)
					require.Equal(t, product.CreationTimestamp, position.CreationTimestamp)
				}
			}
			if len(connection.Edges) == 0 {
				require.Nil(t, connection.PageInfo.StartCursor)
				require.Nil(t, connection.PageInfo.EndCursor)
			} else {
				require.NotNil(t, connection.PageInfo.StartCursor)
				require.NotNil(t, connection.PageInfo.EndCursor)
				require.Equal(t, connection.Edges[0].Cursor, *connection.PageInfo.StartCursor)
				require.Equal(t, connection.Edges[len(connection.Edges)-1].Cursor, *connection.PageInfo.EndCursor)
			}
		})
	}

}
