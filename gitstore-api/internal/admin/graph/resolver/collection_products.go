// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

// collectionProductsScope is the authorized scope membership cursors are bound
// to. Reading members is authorized as a whole before the resolver runs
// (`product.list` in the Collection's namespace, see the security middleware),
// so there is no partial scope: a caller either enumerates every member or
// reaches no resolver code at all. Nothing is filtered after paging.
const collectionProductsScope = "product.list"

// collectionProductReadConcurrency bounds the keyed Product reads of one page.
const collectionProductReadConcurrency = 16

// collectionProducts serves Collection.products from the controller-published
// membership table. It never scans Products or evaluates the selector: the
// members, their count and the evaluation come from what the controller
// published (ADR 0017). The caller has already been authorized to list
// Products in the Collection's namespace.
func (r *Resolver) collectionProducts(ctx context.Context, collection *datastore.Collection, first *int32, after *string, last *int32, before *string) (*model.CollectionProductsConnection, error) {
	capable, ok := r.store.(datastore.CollectionMembershipCapable)
	if !ok || capable.CollectionMembership() == nil {
		return nil, &gqlerror.Error{Message: "collection membership storage is unavailable", Extensions: map[string]any{"code": "SERVICE_UNAVAILABLE"}}
	}
	req := CollectionMembershipRequest{Collection: collection, Scope: collectionProductsScope, Now: r.clock.Now()}
	if first != nil {
		req.First = int(*first)
	}
	if last != nil {
		req.Last = int(*last)
	}
	if after != nil {
		req.After = *after
	}
	if before != nil {
		req.Before = *before
	}
	page, err := PageCollectionMembership(ctx, capable.CollectionMembership(), req)
	switch {
	case errors.Is(err, ErrCollectionCursorInvalid), errors.Is(err, ErrCollectionCursorExpired), errors.Is(err, ErrCollectionCursorInvalidated):
		return nil, collectionCursorGraphQLError(err)
	case errors.Is(err, datastore.ErrInvalidArgument):
		return nil, &gqlerror.Error{Message: err.Error(), Extensions: map[string]any{"code": "BAD_USER_INPUT"}}
	case err != nil:
		return nil, fmt.Errorf("list collection members: %w", err)
	}

	uids := make([]string, len(page.Items))
	for i, item := range page.Items {
		uids[i] = item.ProductUID
	}
	products, err := r.readCollectionProducts(ctx, collection.Namespace, uids)
	if err != nil {
		return nil, err
	}

	// A member whose Product was deleted after the evaluation, or moved out of
	// the namespace, is omitted: the page keeps its cursors so the traversal
	// continues, and the next evaluation drops the row.
	connection := &model.CollectionProductsConnection{
		Edges:    make([]*model.ProductEdge, 0, len(page.Items)),
		PageInfo: &model.PageInfo{HasNextPage: page.HasNextPage, HasPreviousPage: page.HasPreviousPage},
		State:    model.CollectionMembershipState(page.State),
	}
	for i, item := range page.Items {
		if products[i] != nil {
			connection.Edges = append(connection.Edges, &model.ProductEdge{Cursor: item.Cursor, Node: DatastoreProductToGraphQL(products[i])})
		}
	}
	if n := len(page.Items); n > 0 {
		start, end := page.Items[0].Cursor, page.Items[n-1].Cursor
		connection.PageInfo.StartCursor, connection.PageInfo.EndCursor = &start, &end
	}
	if page.Evaluation > 0 {
		evaluation := int32(page.Evaluation)
		generation := int32(page.EvaluatedGeneration)
		connection.Evaluation, connection.EvaluatedGeneration = &evaluation, &generation
	}
	if page.MemberCount != nil {
		count := int32(*page.MemberCount)
		connection.TotalCount = &count
	}
	return connection, nil
}

// readCollectionProducts resolves one page of member UIDs to Products with a
// bounded number of concurrent keyed reads, returning them in uid order with
// nil for a Product that no longer exists in the namespace. A page is at most
// datastore.CollectionMembershipPageMax members, so this is one bounded fan-out
// per page, not a read per edge per parent.
func (r *Resolver) readCollectionProducts(ctx context.Context, namespace string, uids []string) ([]*datastore.Product, error) {
	products := make([]*datastore.Product, len(uids))
	errs := make([]error, len(uids))
	sem := make(chan struct{}, collectionProductReadConcurrency)
	var wg sync.WaitGroup
	for i, uid := range uids {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			product, err := r.store.GetProduct(ctx, uid)
			switch {
			case errors.Is(err, datastore.ErrNotFound):
			case err != nil:
				errs[i] = fmt.Errorf("read collection member %s: %w", uid, err)
			case product.Namespace == namespace:
				products[i] = product
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return products, nil
}
