// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"time"

	"golang.org/x/sys/unix"
)

func productContinuousClock() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &ts); err != nil {
		return 0, err
	}
	return productContinuousDuration(int64(ts.Sec), int64(ts.Nsec))
}
