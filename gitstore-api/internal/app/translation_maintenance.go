// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"go.uber.org/zap"
)

func runTranslationTargetMaintenance(ctx context.Context, store datastore.TranslationTargetMaintenanceStore, log *zap.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		turn, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := store.RecoverTranslationTargetMaintenanceTurn(turn)
		cancel()
		if ctx.Err() != nil {
			return
		}
		delay := 100 * time.Millisecond
		if err != nil && !onlyMaintenanceConflicts(err) {
			log.Warn("Translation target maintenance turn failed", zap.Error(err))
			delay = time.Second
		}
		timer.Reset(delay)
	}
}

func onlyMaintenanceConflicts(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !onlyMaintenanceConflicts(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return onlyMaintenanceConflicts(wrapped.Unwrap())
	}
	return errors.Is(err, datastore.ErrConflict)
}
