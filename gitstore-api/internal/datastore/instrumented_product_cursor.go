// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"time"
)

// ProductCursorKey forwards the purpose-specific key capability when available.
func (d *InstrumentedDatastore) ProductCursorKey(ctx context.Context) (key []byte, err error) {
	start := time.Now()
	defer func() { d.observe("ProductCursorKey", start, err) }()
	provider, ok := d.next.(ProductCursorKeyProvider)
	if !ok {
		return nil, ErrProductCursorKeyUnavailable
	}
	return provider.ProductCursorKey(ctx)
}
