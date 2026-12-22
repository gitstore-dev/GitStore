// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"time"
)

func (d *InstrumentedDatastore) NamespaceBucketProjectionMaintenanceStore() NamespaceBucketProjectionMaintenanceStore {
	c, ok := d.next.(NamespaceBucketProjectionMaintenanceCapable)
	if !ok {
		return nil
	}
	next := c.NamespaceBucketProjectionMaintenanceStore()
	if next == nil {
		return nil
	}
	return &instrumentedNamespaceBucketProjectionMaintenanceStore{next: next, parent: d}
}

type instrumentedNamespaceBucketProjectionMaintenanceStore struct {
	next   NamespaceBucketProjectionMaintenanceStore
	parent *InstrumentedDatastore
}

func (s *instrumentedNamespaceBucketProjectionMaintenanceStore) MaintainNamespaceBucketProjection(ctx context.Context) (bool, error) {
	start := time.Now()
	done, err := s.next.MaintainNamespaceBucketProjection(ctx)
	s.parent.observe("MaintainNamespaceBucketProjection", start, err)
	return done, err
}
