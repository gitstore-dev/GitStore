// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"time"
)

func (d *InstrumentedDatastore) ServiceAccountProjectionMaintenanceStore() ServiceAccountProjectionMaintenanceStore {
	c, ok := d.next.(ServiceAccountProjectionMaintenanceCapable)
	if !ok {
		return nil
	}
	next := c.ServiceAccountProjectionMaintenanceStore()
	if next == nil {
		return nil
	}
	return &instrumentedServiceAccountProjectionMaintenanceStore{next: next, parent: d}
}

type instrumentedServiceAccountProjectionMaintenanceStore struct {
	next   ServiceAccountProjectionMaintenanceStore
	parent *InstrumentedDatastore
}

func (s *instrumentedServiceAccountProjectionMaintenanceStore) MaintainServiceAccountProjections(ctx context.Context, pageSize int) (ServiceAccountProjectionMaintenanceResult, error) {
	start := time.Now()
	result, err := s.next.MaintainServiceAccountProjections(ctx, pageSize)
	s.parent.observe("MaintainServiceAccountProjections", start, err)
	return result, err
}
