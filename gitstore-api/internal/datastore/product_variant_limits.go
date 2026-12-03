// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

const (
	productVariantConcurrentOperations = 32
	productVariantOperationTimeout     = 5 * time.Second
	productVariantParentReadTimeout    = 2 * time.Second
	productVariantRecoveryTurnTimeout  = 10 * time.Second
)

// ProductVariantOperationBudgetProvider shares one backend admission budget
// with decorators and direct native primitives.
type ProductVariantOperationBudgetProvider interface {
	ProductVariantOperationBudget() *ProductVariantOperationBudget
}

// ProductVariantOperationBudget is a zero-value-ready, per-backend admission
// budget shared by API calls and native claim primitives.
type ProductVariantOperationBudget struct {
	once  sync.Once
	slots chan struct{}
}

type productVariantOperationToken struct {
	budget *ProductVariantOperationBudget
	child  atomic.Bool
}

type productVariantOperationContextKey struct{}

// Begin preserves earlier deadlines and returns an idempotent release function.
func (b *ProductVariantOperationBudget) Begin(ctx context.Context, timeout time.Duration) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if timeout <= 0 {
		return nil, nil, ErrInvalidArgument
	}
	b.once.Do(func() {
		b.slots = make(chan struct{}, productVariantConcurrentOperations)
	})
	bounded, cancel := context.WithTimeout(ctx, timeout)
	token, _ := ctx.Value(productVariantOperationContextKey{}).(*productVariantOperationToken)
	// A serial child shares its parent's slot. Concurrent children cannot
	// share that same admission and must acquire another backend slot.
	if token != nil && token.budget == b && token.child.CompareAndSwap(false, true) {
		if err := bounded.Err(); err != nil {
			token.child.Store(false)
			cancel()
			return nil, nil, err
		}
		bounded = context.WithValue(bounded, productVariantOperationContextKey{}, &productVariantOperationToken{budget: b})
		return bounded, sync.OnceFunc(func() {
			cancel()
			token.child.Store(false)
		}), nil
	}
	select {
	case b.slots <- struct{}{}:
		if err := bounded.Err(); err != nil {
			cancel()
			<-b.slots
			return nil, nil, err
		}
		bounded = context.WithValue(bounded, productVariantOperationContextKey{}, &productVariantOperationToken{budget: b})
		return bounded, sync.OnceFunc(func() {
			cancel()
			<-b.slots
		}), nil
	default:
		err := bounded.Err()
		cancel()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("%w: ProductVariant operation capacity exhausted", ErrProjectionNotReady)
	}
}

func (d *InstrumentedDatastore) beginProductVariantOperation(ctx context.Context, timeout time.Duration) (context.Context, func(), error) {
	return d.variantOperations.Begin(ctx, timeout)
}
