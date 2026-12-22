// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build !linux && !darwin

package scylla

import (
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func productContinuousClock() (time.Duration, error) {
	return 0, datastore.ErrProjectionNotReady
}
