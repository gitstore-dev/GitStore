// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import "context"

type CategoryProductProjectionMaintenanceResult struct {
	Scanned       int
	Repaired      int
	Conflicts     int
	SweepDone     bool
	ProgressSaved bool
}

type CategoryProductProjectionMaintenanceStore interface {
	MaintainCategoryProductIndex(context.Context, int) (CategoryProductProjectionMaintenanceResult, error)
}

type CategoryProductProjectionMaintenanceCapable interface {
	CategoryProductProjectionMaintenanceStore() CategoryProductProjectionMaintenanceStore
}

type CategoryProductIndexReadiness interface {
	BeginCategoryProductRead(context.Context, string) (string, error)
	ValidateCategoryProductRead(context.Context, string, string) error
}
