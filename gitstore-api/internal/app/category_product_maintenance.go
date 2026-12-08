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

func runCategoryProductProjectionMaintenance(
	ctx context.Context,
	store datastore.CategoryProductProjectionMaintenanceStore,
	log *zap.Logger,
) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		turn, cancel := context.WithTimeout(ctx, 5*time.Second)
		result, err := store.MaintainCategoryProductIndex(turn, 8)
		cancel()
		if ctx.Err() != nil {
			return
		}
		delay := 100 * time.Millisecond
		switch {
		case err != nil:
			if onlyMaintenanceConflicts(err) {
				log.Debug("Category product projection maintenance yielded to concurrent work")
			} else {
				category := "transient"
				switch {
				case errors.Is(err, datastore.ErrRepairRequired):
					category = "repair_required"
				case errors.Is(err, datastore.ErrInvalidArgument):
					category = "invalid_argument"
				}
				log.Warn("Category product projection maintenance failed; retrying",
					zap.Error(err),
					zap.String("error_category", category))
			}
			delay = time.Second
		case result.SweepDone:
			log.Info("Category product projection maintenance sweep complete",
				zap.Int("scanned", result.Scanned), zap.Int("repaired", result.Repaired),
				zap.Int("conflicts", result.Conflicts))
			delay = time.Minute
		case result.Conflicts > 0:
			log.Warn("Category product projection maintenance retained conflicts",
				zap.Int("scanned", result.Scanned), zap.Int("repaired", result.Repaired),
				zap.Int("conflicts", result.Conflicts))
		}
		timer.Reset(delay)
	}
}
