// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import "context"

type TranslationProjectionMaintenanceStore interface {
	MaintainTranslationProjections(context.Context) (bool, error)
}

type TranslationProjectionMaintenanceCapable interface {
	TranslationProjectionMaintenanceStore() TranslationProjectionMaintenanceStore
}
