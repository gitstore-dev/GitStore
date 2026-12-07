// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import "context"

type CategoryAncestorProjectionMaintenanceResult struct {
	Scanned       int
	Repaired      int
	Conflicts     int
	SweepDone     bool
	ProgressSaved bool
}

type CategoryAncestorProjectionMaintenanceStore interface {
	MaintainCategoryAncestorIndex(context.Context, int) (CategoryAncestorProjectionMaintenanceResult, error)
}

type CategoryAncestorProjectionMaintenanceCapable interface {
	CategoryAncestorProjectionMaintenanceStore() CategoryAncestorProjectionMaintenanceStore
}
