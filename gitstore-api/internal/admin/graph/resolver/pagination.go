// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Relay-style connection builders powered by generic datastore.PageResult.

package resolver

import (
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// toPageParams converts GraphQL pagination arguments to datastore.PageParams.
func toPageParams(first *int32, after *string, last *int32, before *string) datastore.PageParams {
	p := datastore.PageParams{}
	if first != nil {
		p.First = int(*first)
	}
	if after != nil {
		p.After = *after
	}
	if last != nil {
		p.Last = int(*last)
	}
	if before != nil {
		p.Before = *before
	}
	return p
}

// buildPageInfo constructs PageInfo from a PageResult.
func buildPageInfo[T any](result *datastore.PageResult[T], cursorFn func(*T) string) *model.PageInfo {
	pi := &model.PageInfo{
		HasNextPage:     result.HasNext,
		HasPreviousPage: result.HasPrevious,
	}
	if len(result.Items) > 0 {
		sc := cursorFn(result.Items[0])
		ec := cursorFn(result.Items[len(result.Items)-1])
		pi.StartCursor = &sc
		pi.EndCursor = &ec
	}
	return pi
}

// BuildProductConnectionFromSlice builds a paginated ProductConnection from a flat slice.
// It applies cursor-based keyset pagination (after/before) and honours first/last limits.
// Products must be pre-sorted by (CreationTimestamp DESC, UID DESC) for cursor seeks to be stable.
func BuildProductConnectionFromSlice(products []*datastore.Product, params datastore.PageParams) *model.ProductConnection {
	// Apply cursor filter
	if params.After != "" {
		if c, err := DecodeKeysetCursor(params.After); err == nil {
			for i, p := range products {
				if p.CreationTimestamp.Equal(c.CreatedAt) && p.UID == c.ID {
					products = products[i+1:]
					break
				}
			}
		}
	} else if params.Before != "" {
		if c, err := DecodeKeysetCursor(params.Before); err == nil {
			for i, p := range products {
				if p.CreationTimestamp.Equal(c.CreatedAt) && p.UID == c.ID {
					products = products[:i]
					break
				}
			}
		}
	}

	limit := params.Limit()
	hasNext, hasPrevious := false, false

	if params.Last > 0 {
		if len(products) > limit {
			products = products[len(products)-limit:]
			hasPrevious = true
		}
		hasNext = params.Before != ""
	} else {
		if len(products) > limit {
			products = products[:limit]
			hasNext = true
		}
		hasPrevious = params.After != ""
	}

	edges := make([]*model.ProductEdge, len(products))
	for i, p := range products {
		edges[i] = &model.ProductEdge{
			Cursor: EncodeKeysetCursor(p.CreationTimestamp, p.UID),
			Node:   DatastoreProductToGraphQL(p),
		}
	}
	pi := &model.PageInfo{HasNextPage: hasNext, HasPreviousPage: hasPrevious}
	if len(products) > 0 {
		sc := EncodeKeysetCursor(products[0].CreationTimestamp, products[0].UID)
		ec := EncodeKeysetCursor(products[len(products)-1].CreationTimestamp, products[len(products)-1].UID)
		pi.StartCursor = &sc
		pi.EndCursor = &ec
	}
	return &model.ProductConnection{
		Edges:    edges,
		PageInfo: pi,
	}
}

// BuildProductConnection locks every edge to the requested signed listing scope.
func BuildProductConnection(result *datastore.PageResult[datastore.Product], codec *datastore.ProductCursorCodec, scope datastore.ProductCursorScope) (*model.ProductConnection, error) {
	if len(result.Items) > 0 {
		for _, boundary := range []struct {
			position *datastore.PageCursor
			product  *datastore.Product
		}{{result.StartCursor, result.Items[0]}, {result.EndCursor, result.Items[len(result.Items)-1]}} {
			if boundary.position != nil && (boundary.position.Inclusive ||
				boundary.position.ID != boundary.product.UID ||
				!boundary.position.CreatedAt.Equal(boundary.product.CreationTimestamp)) {
				return nil, datastore.ErrProjectionNotReady
			}
		}
	}
	encodePosition := func(position *datastore.PageCursor) (string, error) {
		// A global edge boundary applies to every shard, including empty shards.
		positions := make([]datastore.ProductShardPosition, datastore.ProductCursorShardCount)
		for shard := range positions {
			positions[shard] = datastore.ProductShardPosition{
				Shard: uint8(shard), CreationTimestamp: position.CreatedAt, UID: position.ID, Inclusive: position.Inclusive,
			}
		}
		return codec.Encode(scope, positions)
	}
	edges := make([]*model.ProductEdge, len(result.Items))
	for i, product := range result.Items {
		cursor, err := encodePosition(&datastore.PageCursor{CreatedAt: product.CreationTimestamp, ID: product.UID})
		if err != nil {
			return nil, err
		}
		edges[i] = &model.ProductEdge{Cursor: cursor, Node: DatastoreProductToGraphQL(product)}
	}
	pageInfo := &model.PageInfo{HasNextPage: result.HasNext, HasPreviousPage: result.HasPrevious}
	if len(edges) > 0 {
		pageInfo.StartCursor = &edges[0].Cursor
		pageInfo.EndCursor = &edges[len(edges)-1].Cursor
	}
	return &model.ProductConnection{Edges: edges, PageInfo: pageInfo}, nil
}

func BuildFileConnection(result *datastore.PageResult[datastore.File]) *model.FileConnection {
	edges := make([]*model.FileEdge, len(result.Items))
	for i, file := range result.Items {
		edges[i] = &model.FileEdge{
			Cursor: EncodeKeysetCursor(file.CreationTimestamp, file.UID),
			Node:   DatastoreFileToGraphQL(file),
		}
	}
	return &model.FileConnection{
		Edges:    edges,
		PageInfo: buildPageInfo(result, func(file *datastore.File) string { return EncodeKeysetCursor(file.CreationTimestamp, file.UID) }),
	}
}

// BuildCategoryConnection converts a PageResult[CategoryTaxonomy] into a GraphQL CategoryConnection.
func BuildCategoryConnection(result *datastore.PageResult[datastore.CategoryTaxonomy]) *model.CategoryConnection {
	edges := make([]*model.CategoryEdge, len(result.Items))
	for i, c := range result.Items {
		edges[i] = &model.CategoryEdge{
			Cursor: EncodeKeysetCursor(c.CreationTimestamp, c.UID),
			Node:   DatastoreCategoryTaxonomyToGraphQL(c),
		}
	}
	return &model.CategoryConnection{
		Edges:    edges,
		PageInfo: buildPageInfo(result, func(c *datastore.CategoryTaxonomy) string { return EncodeKeysetCursor(c.CreationTimestamp, c.UID) }),
	}
}

// BuildCollectionConnection converts a PageResult[Collection] into a GraphQL CollectionConnection.
func BuildCollectionConnection(result *datastore.PageResult[datastore.Collection]) *model.CollectionConnection {
	edges := make([]*model.CollectionEdge, len(result.Items))
	for i, c := range result.Items {
		edges[i] = &model.CollectionEdge{
			Cursor: EncodeKeysetCursor(c.CreationTimestamp, c.UID),
			Node:   DatastoreCollectionToGraphQL(c),
		}
	}
	return &model.CollectionConnection{
		Edges:    edges,
		PageInfo: buildPageInfo(result, func(c *datastore.Collection) string { return EncodeKeysetCursor(c.CreationTimestamp, c.UID) }),
	}
}

// BuildVariantConnectionFromSlice builds a ProductVariantConnection from a flat slice with
// cursor-based keyset pagination (after/before) and first/last limits.
// Variants must be pre-sorted by (CreationTimestamp DESC, UID DESC).
func BuildVariantConnectionFromSlice(variants []*datastore.ProductVariant, params datastore.PageParams) *model.ProductVariantConnection {
	if params.After != "" {
		if c, err := DecodeKeysetCursor(params.After); err == nil {
			for i, v := range variants {
				if v.CreationTimestamp.Equal(c.CreatedAt) && v.UID == c.ID {
					variants = variants[i+1:]
					break
				}
			}
		}
	} else if params.Before != "" {
		if c, err := DecodeKeysetCursor(params.Before); err == nil {
			for i, v := range variants {
				if v.CreationTimestamp.Equal(c.CreatedAt) && v.UID == c.ID {
					variants = variants[:i]
					break
				}
			}
		}
	}

	limit := params.Limit()
	hasNext, hasPrevious := false, false

	if params.Last > 0 {
		if len(variants) > limit {
			variants = variants[len(variants)-limit:]
			hasPrevious = true
		}
		hasNext = params.Before != ""
	} else {
		if len(variants) > limit {
			variants = variants[:limit]
			hasNext = true
		}
		hasPrevious = params.After != ""
	}

	edges := make([]*model.ProductVariantEdge, len(variants))
	for i, v := range variants {
		edges[i] = &model.ProductVariantEdge{
			Cursor: EncodeKeysetCursor(v.CreationTimestamp, v.UID),
			Node:   DatastoreVariantToGraphQL(v),
		}
	}
	pi := &model.PageInfo{HasNextPage: hasNext, HasPreviousPage: hasPrevious}
	if len(variants) > 0 {
		sc := EncodeKeysetCursor(variants[0].CreationTimestamp, variants[0].UID)
		ec := EncodeKeysetCursor(variants[len(variants)-1].CreationTimestamp, variants[len(variants)-1].UID)
		pi.StartCursor = &sc
		pi.EndCursor = &ec
	}
	return &model.ProductVariantConnection{
		Edges:    edges,
		PageInfo: pi,
	}
}

// BuildVariantConnection converts a PageResult[ProductVariant] into a GraphQL ProductVariantConnection.
func BuildVariantConnection(result *datastore.PageResult[datastore.ProductVariant]) *model.ProductVariantConnection {
	edges := make([]*model.ProductVariantEdge, len(result.Items))
	for i, v := range result.Items {
		edges[i] = &model.ProductVariantEdge{
			Cursor: EncodeKeysetCursor(v.CreationTimestamp, v.UID),
			Node:   DatastoreVariantToGraphQL(v),
		}
	}
	return &model.ProductVariantConnection{
		Edges:    edges,
		PageInfo: buildPageInfo(result, func(v *datastore.ProductVariant) string { return EncodeKeysetCursor(v.CreationTimestamp, v.UID) }),
	}
}

// BuildVariantPageConnection preserves the backend's scoped cursors.
func BuildVariantPageConnection(result *datastore.ProductVariantPage) (*model.ProductVariantConnection, error) {
	if result == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	connection := BuildVariantConnection(&result.PageResult)
	for i, variant := range result.Items {
		cursor := result.ItemCursors[variant.UID]
		if cursor == "" {
			return nil, datastore.ErrRepairRequired
		}
		connection.Edges[i].Cursor = cursor
	}
	if len(connection.Edges) > 0 {
		connection.PageInfo.StartCursor = &connection.Edges[0].Cursor
		connection.PageInfo.EndCursor = &connection.Edges[len(connection.Edges)-1].Cursor
	}
	return connection, nil
}

// BuildNamespaceConnection converts a PageResult[Namespace] into a GraphQL NamespaceConnection.
func BuildNamespaceConnection(result *datastore.PageResult[datastore.Namespace]) *model.NamespaceConnection {
	edges := make([]*model.NamespaceEdge, len(result.Items))
	for i, ns := range result.Items {
		edges[i] = &model.NamespaceEdge{
			Cursor: EncodeKeysetCursor(ns.CreationTimestamp, ns.UID),
			Node:   DatastoreNamespaceToGraphQL(ns),
		}
	}
	return &model.NamespaceConnection{
		Edges:    edges,
		PageInfo: buildPageInfo(result, func(ns *datastore.Namespace) string { return EncodeKeysetCursor(ns.CreationTimestamp, ns.UID) }),
	}
}

// BuildRepositoryConnection converts repositories using namespace context
// resolved once by the list resolver.
func BuildRepositoryConnection(
	result *datastore.PageResult[datastore.Repository],
	namespace *datastore.Namespace,
	dataDir string,
) (*model.RepositoryConnection, error) {
	edges := make([]*model.RepositoryEdge, len(result.Items))
	for i, r := range result.Items {
		node, err := datastoreRepositoryToModelStrict(r, namespace, dataDir)
		if err != nil {
			return nil, err
		}
		edges[i] = &model.RepositoryEdge{
			Cursor: EncodeKeysetCursor(r.CreationTimestamp, r.UID),
			Node:   node,
		}
	}
	return &model.RepositoryConnection{
		Edges:    edges,
		PageInfo: buildPageInfo(result, func(r *datastore.Repository) string { return EncodeKeysetCursor(r.CreationTimestamp, r.UID) }),
	}, nil
}
