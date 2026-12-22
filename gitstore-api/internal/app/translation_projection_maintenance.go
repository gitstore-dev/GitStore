// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"go.uber.org/zap"
)

func runTranslationProjectionMaintenance(ctx context.Context, store datastore.TranslationProjectionMaintenanceStore, log *zap.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		done, err := store.MaintainTranslationProjections(ctx)
		if ctx.Err() != nil {
			return
		}
		delay := 100 * time.Millisecond
		if err != nil {
			if !onlyMaintenanceConflicts(err) {
				log.Warn("Translation projection maintenance unavailable", zap.Error(err))
				delay = time.Second
			}
		} else if done {
			delay = time.Minute
		}
		timer.Reset(delay)
	}
}
