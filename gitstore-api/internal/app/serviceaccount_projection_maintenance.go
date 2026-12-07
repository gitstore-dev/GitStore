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

func runServiceAccountProjectionMaintenance(ctx context.Context, store datastore.ServiceAccountProjectionMaintenanceStore, log *zap.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		turn, cancel := context.WithTimeout(ctx, 5*time.Second)
		result, err := store.MaintainServiceAccountProjections(turn, 8)
		cancel()
		if ctx.Err() != nil {
			return
		}
		delay := 100 * time.Millisecond
		if err != nil {
			if errors.Is(err, datastore.ErrServiceAccountProjectionCursorRewound) {
				log.Warn("ServiceAccount projection maintenance reset cursor; restarting discovery from the first page")
			} else {
				category := "transient"
				switch {
				case errors.Is(err, datastore.ErrServiceAccountProjectionIncompatibleState):
					category = "incompatible_state"
				case errors.Is(err, datastore.ErrServiceAccountProjectionPermissionDenied):
					category = "permission_denied"
				}
				log.Warn("ServiceAccount projection maintenance failed; retrying",
					zap.String("error_category", category))
			}
			delay = time.Second
		} else if result.Complete {
			log.Info("ServiceAccount projection maintenance sweep complete; repeating discovery from the first page",
				zap.Int("scanned", result.Scanned), zap.Int("repaired", result.Repaired),
				zap.Int("conflicts", result.Conflicts), zap.Bool("progress_saved", result.ProgressSaved))
			delay = time.Minute
		} else {
			if result.Conflicts > 0 {
				log.Warn("ServiceAccount projection maintenance retained conflicts",
					zap.Int("scanned", result.Scanned), zap.Int("repaired", result.Repaired),
					zap.Int("conflicts", result.Conflicts), zap.Bool("progress_saved", result.ProgressSaved))
			} else {
				log.Debug("ServiceAccount projection maintenance progress",
					zap.Int("scanned", result.Scanned), zap.Int("repaired", result.Repaired),
					zap.Bool("progress_saved", result.ProgressSaved))
			}
		}
		timer.Reset(delay)
	}
}
