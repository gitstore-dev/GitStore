// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"go.uber.org/zap"
)

func runNamespaceBucketProjectionMaintenance(ctx context.Context, store datastore.NamespaceBucketProjectionMaintenanceStore, log *zap.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		turn, cancel := context.WithTimeout(ctx, 5*time.Second)
		done, err := store.MaintainNamespaceBucketProjection(turn)
		cancel()
		if ctx.Err() != nil {
			return
		}
		delay := 100 * time.Millisecond
		if err != nil {
			log.Warn("Namespace bucket projection maintenance unavailable", zap.Error(err))
			delay = time.Second
		} else if done {
			delay = time.Minute
		}
		timer.Reset(delay)
	}
}
