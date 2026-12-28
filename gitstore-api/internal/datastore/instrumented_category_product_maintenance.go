// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"fmt"
	"time"
)

func (d *InstrumentedDatastore) CategoryProductProjectionMaintenanceStore() CategoryProductProjectionMaintenanceStore {
	capable, ok := d.next.(CategoryProductProjectionMaintenanceCapable)
	if !ok {
		return nil
	}
	next := capable.CategoryProductProjectionMaintenanceStore()
	if next == nil {
		return nil
	}
	return &instrumentedCategoryProductProjectionMaintenanceStore{next: next, parent: d}
}

type instrumentedCategoryProductProjectionMaintenanceStore struct {
	next   CategoryProductProjectionMaintenanceStore
	parent *InstrumentedDatastore
}

func (s *instrumentedCategoryProductProjectionMaintenanceStore) MaintainCategoryProductIndex(
	ctx context.Context,
	pageSize int,
) (CategoryProductProjectionMaintenanceResult, error) {
	start := time.Now()
	result, err := s.next.MaintainCategoryProductIndex(ctx, pageSize)
	s.parent.observe("MaintainCategoryProductIndex", start, err)
	return result, err
}

func (d *InstrumentedDatastore) BeginCategoryProductRead(ctx context.Context, namespace string) (string, error) {
	start := time.Now()
	readiness, ok := d.next.(CategoryProductIndexReadiness)
	if !ok {
		if err := d.categoryProductReadinessMissing(); err != nil {
			d.observe("BeginCategoryProductRead", start, err)
			return "", err
		}
		return "", nil
	}
	epoch, err := readiness.BeginCategoryProductRead(ctx, namespace)
	d.observe("BeginCategoryProductRead", start, err)
	return epoch, err
}

func (d *InstrumentedDatastore) ValidateCategoryProductRead(ctx context.Context, namespace, epoch string) error {
	start := time.Now()
	readiness, ok := d.next.(CategoryProductIndexReadiness)
	if !ok {
		if err := d.categoryProductReadinessMissing(); err != nil {
			d.observe("ValidateCategoryProductRead", start, err)
			return err
		}
		return nil
	}
	err := readiness.ValidateCategoryProductRead(ctx, namespace, epoch)
	d.observe("ValidateCategoryProductRead", start, err)
	return err
}

func (d *InstrumentedDatastore) categoryProductReadinessMissing() error {
	capable, ok := d.next.(CategoryProductProjectionMaintenanceCapable)
	if ok && capable.CategoryProductProjectionMaintenanceStore() != nil {
		return fmt.Errorf("%w: category product maintenance backend lacks read fencing", ErrProjectionNotReady)
	}
	return nil
}

var (
	_ CategoryProductProjectionMaintenanceCapable = (*InstrumentedDatastore)(nil)
	_ CategoryProductIndexReadiness               = (*InstrumentedDatastore)(nil)
)
