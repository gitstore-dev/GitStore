// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"errors"
	"testing"
)

// A watch goroutine can report a stream error after its websocket context is
// gone; that must not crash the process.
func TestAddRepositoryWatchSubscriptionErrorOutsideWebsocketDoesNotPanic(t *testing.T) {
	addRepositoryWatchSubscriptionError(context.Background(), errors.New("stream failed"))
}
