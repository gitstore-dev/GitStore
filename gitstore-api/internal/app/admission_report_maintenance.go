// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"go.uber.org/zap"
	"time"
)

func runAdmissionReportMaintenance(ctx context.Context, store datastore.AdmissionReportMaintenanceCapable, log *zap.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		turn, cancel := context.WithTimeout(ctx, 5*time.Second)
		done, err := store.MaintainAdmissionReportDiscovery(turn)
		cancel()
		if ctx.Err() != nil {
			return
		}
		delay := 100 * time.Millisecond
		if err != nil {
			log.Warn("AdmissionReport discovery maintenance unavailable", zap.Error(err))
			delay = time.Second
		} else if done {
			delay = time.Minute
		}
		timer.Reset(delay)
	}
}
