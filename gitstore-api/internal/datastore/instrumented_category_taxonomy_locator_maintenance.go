// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"fmt"
	"time"
)

func (d *InstrumentedDatastore) CategoryTaxonomyLocatorMaintenanceStore() CategoryTaxonomyLocatorMaintenanceStore {
	capable, ok := d.next.(CategoryTaxonomyLocatorMaintenanceCapable)
	if !ok {
		return nil
	}
	next := capable.CategoryTaxonomyLocatorMaintenanceStore()
	if next == nil {
		return nil
	}
	return &instrumentedCategoryTaxonomyLocatorMaintenanceStore{next: next, parent: d}
}

type instrumentedCategoryTaxonomyLocatorMaintenanceStore struct {
	next   CategoryTaxonomyLocatorMaintenanceStore
	parent *InstrumentedDatastore
}

func (s *instrumentedCategoryTaxonomyLocatorMaintenanceStore) MaintainCategoryTaxonomyLocators(
	ctx context.Context,
	pageSize int,
) (CategoryTaxonomyLocatorMaintenanceResult, error) {
	start := time.Now()
	result, err := s.next.MaintainCategoryTaxonomyLocators(ctx, pageSize)
	s.parent.observe("MaintainCategoryTaxonomyLocators", start, err)
	return result, err
}

func (d *InstrumentedDatastore) CategoryTaxonomyLocatorsReady(ctx context.Context) (bool, error) {
	start := time.Now()
	readiness, ok := d.next.(CategoryTaxonomyLocatorReadiness)
	if !ok {
		if capable, supported := d.next.(CategoryTaxonomyLocatorMaintenanceCapable); supported &&
			capable.CategoryTaxonomyLocatorMaintenanceStore() != nil {
			err := fmt.Errorf("%w: CategoryTaxonomy maintenance backend lacks read fencing", ErrProjectionNotReady)
			d.observe("CategoryTaxonomyLocatorsReady", start, err)
			return false, err
		}
		return true, nil
	}
	ready, err := readiness.CategoryTaxonomyLocatorsReady(ctx)
	d.observe("CategoryTaxonomyLocatorsReady", start, err)
	return ready, err
}

var (
	_ CategoryTaxonomyLocatorMaintenanceCapable = (*InstrumentedDatastore)(nil)
	_ CategoryTaxonomyLocatorReadiness          = (*InstrumentedDatastore)(nil)
)
