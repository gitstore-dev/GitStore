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

type stalledProductBootstrap struct {
	watch *stalledBootstrapWatch
}

type stalledBootstrapWatch struct {
	events  chan WatchEvent[categorytaxonomy.Product]
	stopped chan struct{}
}

func (w *stalledBootstrapWatch) Events() <-chan WatchEvent[categorytaxonomy.Product] {
	return w.events
}

func (w *stalledBootstrapWatch) Err() error { return nil }
func (w *stalledBootstrapWatch) Stop()      { close(w.stopped) }

func (s stalledProductBootstrap) ListPages(context.Context, func([]categorytaxonomy.Product) error) (string, error) {
	return "", errors.New("unexpected list")
}

func (s stalledProductBootstrap) Watch(context.Context, string) (Watcher[categorytaxonomy.Product], error) {
	return s.watch, nil
}

func TestProductBootstrapTimesOutAndStopsIdleWatch(t *testing.T) {
	source := &stalledBootstrapWatch{
		events: make(chan WatchEvent[categorytaxonomy.Product]), stopped: make(chan struct{}),
	}
	cursor, err := productBootstrapCursor(t.Context(), stalledProductBootstrap{watch: source}, 20*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || cursor != "" {
		t.Fatalf("cursor = %q, error = %v; want empty cursor and deadline exceeded", cursor, err)
	}
	select {
	case <-source.stopped:
	default:
		t.Fatal("timed-out bootstrap watch was not stopped")
	}
}
