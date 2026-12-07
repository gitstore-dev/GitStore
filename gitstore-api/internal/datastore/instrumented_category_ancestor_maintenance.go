// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"fmt"
	"time"
)

func (d *InstrumentedDatastore) CategoryAncestorProjectionMaintenanceStore() CategoryAncestorProjectionMaintenanceStore {
	capable, ok := d.next.(CategoryAncestorProjectionMaintenanceCapable)
	if !ok {
		return nil
	}
	next := capable.CategoryAncestorProjectionMaintenanceStore()
	if next == nil {
		return nil
	}
	return &instrumentedCategoryAncestorProjectionMaintenanceStore{next: next, parent: d}
}

type instrumentedCategoryAncestorProjectionMaintenanceStore struct {
	next   CategoryAncestorProjectionMaintenanceStore
	parent *InstrumentedDatastore
}

func (s *instrumentedCategoryAncestorProjectionMaintenanceStore) MaintainCategoryAncestorIndex(
	ctx context.Context,
	pageSize int,
) (CategoryAncestorProjectionMaintenanceResult, error) {
	start := time.Now()
	result, err := s.next.MaintainCategoryAncestorIndex(ctx, pageSize)
	s.parent.observe("MaintainCategoryAncestorIndex", start, err)
	return result, err
}

func (d *InstrumentedDatastore) BeginCategoryAncestorRead(ctx context.Context, namespace string) (string, error) {
	start := time.Now()
	readiness, ok := d.next.(CategoryAncestorIndexReadiness)
	if !ok {
		if err := d.categoryAncestorReadinessMissing(); err != nil {
			d.observe("BeginCategoryAncestorRead", start, err)
			return "", err
		}
		return "", nil
	}
	epoch, err := readiness.BeginCategoryAncestorRead(ctx, namespace)
	d.observe("BeginCategoryAncestorRead", start, err)
	return epoch, err
}

func (d *InstrumentedDatastore) ValidateCategoryAncestorRead(ctx context.Context, namespace, epoch string) error {
	start := time.Now()
	readiness, ok := d.next.(CategoryAncestorIndexReadiness)
	if !ok {
		if err := d.categoryAncestorReadinessMissing(); err != nil {
			d.observe("ValidateCategoryAncestorRead", start, err)
			return err
		}
		return nil
	}
	err := readiness.ValidateCategoryAncestorRead(ctx, namespace, epoch)
	d.observe("ValidateCategoryAncestorRead", start, err)
	return err
}

func (d *InstrumentedDatastore) categoryAncestorReadinessMissing() error {
	capable, ok := d.next.(CategoryAncestorProjectionMaintenanceCapable)
	if ok && capable.CategoryAncestorProjectionMaintenanceStore() != nil {
		return fmt.Errorf("%w: category ancestor maintenance backend lacks read fencing", ErrProjectionNotReady)
	}
	// Legacy backends without recovery retain their existing unfenced reads.
	return nil
}

var (
	_ CategoryAncestorProjectionMaintenanceCapable = (*InstrumentedDatastore)(nil)
	_ CategoryAncestorIndexReadiness               = (*InstrumentedDatastore)(nil)
)
