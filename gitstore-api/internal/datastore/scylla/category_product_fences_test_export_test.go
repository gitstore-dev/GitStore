// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func CaptureCategoryProductMutationForTest(store datastore.Datastore, product *datastore.Product, category, state string) (func(context.Context) error, error) {
	s := store.(*scyllaDatastore)
	uid, err := gocql.ParseUUID(product.UID)
	if err != nil {
		return nil, err
	}
	namespaceUID, err := gocql.ParseUUID(product.NamespaceUID)
	if err != nil {
		return nil, err
	}
	head, err := s.readCategoryProductHead(context.Background(), namespaceUID, uid)
	if err != nil {
		return nil, err
	}
	operation := categoryProductOperation{NamespaceUID: namespaceUID, ProductUID: uid, Head: head}
	return func(ctx context.Context) error {
		ctx = context.WithValue(ctx, categoryProductOperationKey{}, operation)
		if state == "ACTIVE" {
			return s.upsertFencedCategoryProductMembership(ctx, product, uid, category, categoryProductShard(product.UID), "")
		}
		if err := s.removeCategoryProductForward(ctx, product, uid, category, categoryProductShard(product.UID),
			namespaceUID, head.ScopeToken, state); err != nil {
			return err
		}
		return s.removeCategoryProductMaterial(ctx, product, uid, category, namespaceUID, head.ScopeToken, state)
	}, nil
}

type categoryProductCheckpointInterruption struct {
	base interface {
		Inject(string, failurePoint) error
	}
	cancel func()
}

func (i categoryProductCheckpointInterruption) Inject(step string, point failurePoint) error {
	if step == "retire-category-product-page" && point == failureAfter {
		i.cancel()
		return context.Canceled
	}
	return i.base.Inject(step, point)
}

func InterruptCategoryProductRetirementPageForTest(store datastore.Datastore, cancel func()) func() {
	s := store.(*scyllaDatastore)
	previous := s.mutations.injector
	s.mutations.injector = categoryProductCheckpointInterruption{base: previous, cancel: cancel}
	return func() { s.mutations.injector = previous }
}
