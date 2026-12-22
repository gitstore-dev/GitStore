// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import "context"

// ProductProjectionMaintenanceStore performs a bounded authority scan.
// Completion is not a projection consistency or readiness certificate.
type ProductProjectionMaintenanceStore interface {
	MaintainProductListingProjection(context.Context) (bool, error)
}

type ProductProjectionMaintenanceCapable interface {
	ProductProjectionMaintenanceStore() ProductProjectionMaintenanceStore
}
