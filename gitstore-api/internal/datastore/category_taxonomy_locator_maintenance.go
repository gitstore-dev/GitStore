// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import "context"

type CategoryTaxonomyLocatorMaintenanceResult struct {
	Scanned       int
	Repaired      int
	Conflicts     int
	SweepDone     bool
	ProgressSaved bool
}

type CategoryTaxonomyLocatorMaintenanceStore interface {
	MaintainCategoryTaxonomyLocators(context.Context, int) (CategoryTaxonomyLocatorMaintenanceResult, error)
}

type CategoryTaxonomyLocatorMaintenanceCapable interface {
	CategoryTaxonomyLocatorMaintenanceStore() CategoryTaxonomyLocatorMaintenanceStore
}

type CategoryTaxonomyLocatorReadiness interface {
	CategoryTaxonomyLocatorsReady(context.Context) (bool, error)
}
