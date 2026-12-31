// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"go.uber.org/zap"
)

type categoryTaxonomyLocatorMaintenanceFunc func(context.Context, int) (datastore.CategoryTaxonomyLocatorMaintenanceResult, error)

func (f categoryTaxonomyLocatorMaintenanceFunc) MaintainCategoryTaxonomyLocators(
	ctx context.Context,
	pageSize int,
) (datastore.CategoryTaxonomyLocatorMaintenanceResult, error) {
	return f(ctx, pageSize)
}

func TestCategoryTaxonomyLocatorMaintenanceStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	called := make(chan struct{}, 1)
	store := categoryTaxonomyLocatorMaintenanceFunc(func(context.Context, int) (datastore.CategoryTaxonomyLocatorMaintenanceResult, error) {
		called <- struct{}{}
		cancel()
		return datastore.CategoryTaxonomyLocatorMaintenanceResult{}, nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runCategoryTaxonomyLocatorMaintenance(ctx, store, zap.NewNop())
	}()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not run")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("maintenance did not stop after cancellation")
	}
}
