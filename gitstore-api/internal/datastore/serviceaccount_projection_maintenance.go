// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"errors"
)

// ErrServiceAccountProjectionCursorRewound identifies a confirmed applied
// reset of invalid nonempty paging state. Ambiguous reset or save outcomes must
// return ordinary errors and must not claim a confirmed rewind.
var ErrServiceAccountProjectionCursorRewound = errors.New("ServiceAccount projection cursor rewound")

// ErrServiceAccountProjectionIncompatibleState identifies confirmed incompatible
// schema or envelope/configuration, not an ambiguous failure or repair conflict.
// It is a diagnostic classification, not a promise of eventual convergence;
// retry alone cannot resolve a permanently incompatible state.
var ErrServiceAccountProjectionIncompatibleState = errors.New("ServiceAccount projection incompatible state")

// ErrServiceAccountProjectionPermissionDenied identifies reliably classified
// authorization denial. Backends must not infer it from arbitrary error text.
// Errors without either classification remain transient/unclassified for
// diagnostics; that fallback does not promise that retry will resolve them.
var ErrServiceAccountProjectionPermissionDenied = errors.New("ServiceAccount projection permission denied")

// ServiceAccountProjectionMaintenanceResult describes one bounded authority
// discovery turn. Complete means a sweep ended, not that enrollment is safe:
// conflicting rows are retained and retried on subsequent sweeps.
// ProgressSaved indicates saved progress generally and must not be used to
// classify an error as a cursor rewind; use errors.Is with
// ErrServiceAccountProjectionCursorRewound instead.
type ServiceAccountProjectionMaintenanceResult struct {
	Scanned       int
	Repaired      int
	Conflicts     int
	Complete      bool
	ProgressSaved bool
}

type ServiceAccountProjectionMaintenanceStore interface {
	MaintainServiceAccountProjections(context.Context, int) (ServiceAccountProjectionMaintenanceResult, error)
}

type ServiceAccountProjectionMaintenanceCapable interface {
	ServiceAccountProjectionMaintenanceStore() ServiceAccountProjectionMaintenanceStore
}
