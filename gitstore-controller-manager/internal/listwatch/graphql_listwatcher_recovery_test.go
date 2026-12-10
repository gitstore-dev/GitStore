// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
)

type recoveryBarrierWatcher struct {
	events <-chan WatchEvent[categorytaxonomy.Product]
	err    error
}

func (w recoveryBarrierWatcher) Events() <-chan WatchEvent[categorytaxonomy.Product] { return w.events }
func (w recoveryBarrierWatcher) Err() error                                          { return w.err }
func (recoveryBarrierWatcher) Stop()                                                 {}

func TestWaitForProductRecoveryBookmarkReturnsBarrierCloseError(t *testing.T) {
	barrierErr := errors.New("barrier failed")
	events := make(chan WatchEvent[categorytaxonomy.Product], 1)
	events <- WatchEvent[categorytaxonomy.Product]{Type: Bookmark, ResourceVersion: "initial"}
	close(events)

	_, err := waitForProductRecoveryBookmark(context.Background(), recoveryBarrierWatcher{
		events: events,
		err:    barrierErr,
	}, time.Second)
	if !errors.Is(err, barrierErr) {
		t.Fatalf("error = %v, want barrier error", err)
	}
}

func TestWaitForProductRecoveryBookmarkTimesOut(t *testing.T) {
	_, err := waitForProductRecoveryBookmark(context.Background(), recoveryBarrierWatcher{
		events: make(chan WatchEvent[categorytaxonomy.Product]),
	}, time.Millisecond)
	if !errors.Is(err, errProductRecoveryBookmarkTimeout) {
		t.Fatalf("error = %v, want recovery bookmark timeout", err)
	}
}
