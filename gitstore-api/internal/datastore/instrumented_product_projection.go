// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"time"
)

func (d *InstrumentedDatastore) ProductProjectionMaintenanceStore() ProductProjectionMaintenanceStore {
	c, ok := d.next.(ProductProjectionMaintenanceCapable)
	if !ok {
		return nil
	}
	next := c.ProductProjectionMaintenanceStore()
	if next == nil {
		return nil
	}
	return &instrumentedProductProjectionMaintenanceStore{next: next, parent: d}
}

type instrumentedProductProjectionMaintenanceStore struct {
	next   ProductProjectionMaintenanceStore
	parent *InstrumentedDatastore
}

func (s *instrumentedProductProjectionMaintenanceStore) MaintainProductListingProjection(ctx context.Context) (bool, error) {
	start := time.Now()
	done, err := s.next.MaintainProductListingProjection(ctx)
	s.parent.observe("MaintainProductListingProjection", start, err)
	return done, err
}
