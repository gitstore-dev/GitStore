// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import "context"

// NamespaceBucketProjectionMaintenanceCapable is implemented by durable
// backends that can reconcile the global Namespace list projection.
type NamespaceBucketProjectionMaintenanceStore interface {
	MaintainNamespaceBucketProjection(context.Context) (bool, error)
}

type NamespaceBucketProjectionMaintenanceCapable interface {
	NamespaceBucketProjectionMaintenanceStore() NamespaceBucketProjectionMaintenanceStore
}
