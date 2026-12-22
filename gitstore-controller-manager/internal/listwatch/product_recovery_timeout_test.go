// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

type idleProductWatch struct {
	events  chan WatchEvent[categorytaxonomy.Product]
	once    sync.Once
	stopped chan struct{}
}

func newIdleProductWatch(buffer int) *idleProductWatch {
	return &idleProductWatch{events: make(chan WatchEvent[categorytaxonomy.Product], buffer), stopped: make(chan struct{})}
}

func (w *idleProductWatch) Events() <-chan WatchEvent[categorytaxonomy.Product] { return w.events }
func (w *idleProductWatch) Err() error                                          { return nil }
func (w *idleProductWatch) Stop() {
	w.once.Do(func() {
		close(w.events)
		close(w.stopped)
	})
}

func startProductRecovery(ctx context.Context, source *idleProductWatch, timeout time.Duration, buffer int) *productRecoveryWatcher {
	w := &productRecoveryWatcher{
		watchStop: newWatchStop(source.Stop),
		source:    source,
		events:    make(chan WatchEvent[categorytaxonomy.Product], buffer),
	}
	go w.run(ctx, "barrier", timeout)
	return w
}

func awaitClosed(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("watch did not stop")
	}
}

func TestProductRecoveryIdleTimeoutClosesAndExpires(t *testing.T) {
	source := newIdleProductWatch(0)
	w := startProductRecovery(t.Context(), source, 20*time.Millisecond, 1)
	select {
	case _, ok := <-w.Events():
		if ok {
			t.Fatal("idle replay published an event")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("idle replay did not time out")
	}
	if !errors.Is(w.Err(), ErrWatchExpired) {
		t.Fatalf("error = %v, want expired", w.Err())
	}
	awaitClosed(t, source.stopped)
	w.Stop()
}

func TestProductRecoveryCancellationAndStopExitIdleReplay(t *testing.T) {
	for _, cancelContext := range []bool{false, true} {
		name := "stop"
		if cancelContext {
			name = "context"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			source := newIdleProductWatch(0)
			w := startProductRecovery(ctx, source, time.Hour, 1)
			if cancelContext {
				cancel()
			} else {
				w.Stop()
			}
			select {
			case _, ok := <-w.Events():
				if ok {
					t.Fatal("idle replay published an event")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("replay goroutine did not exit")
			}
			awaitClosed(t, source.stopped)
			if cancelContext && !errors.Is(w.Err(), context.Canceled) {
				t.Fatalf("error = %v, want cancellation", w.Err())
			}
			if !cancelContext && w.Err() != nil {
				t.Fatalf("stopped replay error = %v", w.Err())
			}
		})
	}
}

func TestProductRecoveryTimeoutWhileConsumerBlocked(t *testing.T) {
	source := newIdleProductWatch(1)
	source.events <- WatchEvent[categorytaxonomy.Product]{Type: Added}
	w := startProductRecovery(t.Context(), source, 20*time.Millisecond, 0)
	awaitClosed(t, source.stopped)
	select {
	case _, ok := <-w.Events():
		if ok {
			t.Fatal("blocked replay published an event after timeout")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked replay goroutine did not exit")
	}
	if !errors.Is(w.Err(), ErrWatchExpired) {
		t.Fatalf("error = %v, want expired", w.Err())
	}
}

func TestProductRecoveryCancellationWhileConsumerBlocked(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := newIdleProductWatch(0)
	w := startProductRecovery(ctx, source, time.Hour, 0)
	sent := make(chan struct{})
	go func() {
		source.events <- WatchEvent[categorytaxonomy.Product]{Type: Added}
		close(sent)
	}()
	awaitClosed(t, sent)
	cancel()
	awaitClosed(t, source.stopped)
	select {
	case _, ok := <-w.Events():
		if ok {
			t.Fatal("canceled replay published an event")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked replay goroutine did not exit after cancellation")
	}
	if !errors.Is(w.Err(), context.Canceled) {
		t.Fatalf("error = %v, want cancellation", w.Err())
	}
}

type timeoutProductListWatch struct {
	watch  *productRecoveryWatcher
	lists  int
	relist chan struct{}
}

func (lw *timeoutProductListWatch) List(context.Context) (ListResponse[categorytaxonomy.Product], error) {
	lw.lists++
	if lw.lists == 2 {
		close(lw.relist)
	}
	return ListResponse[categorytaxonomy.Product]{ResourceVersion: "snapshot"}, nil
}
func (lw *timeoutProductListWatch) Watch(context.Context, string) (Watcher[categorytaxonomy.Product], error) {
	return lw.watch, nil
}

func TestProductRecoveryTimeoutTriggersRunnerRelist(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := newIdleProductWatch(0)
	w := startProductRecovery(ctx, source, 20*time.Millisecond, 1)
	lw := &timeoutProductListWatch{watch: w, relist: make(chan struct{})}
	runner := &Runner[categorytaxonomy.Product]{
		Kind: "Product", ListWatcher: lw, Cache: cache.New[categorytaxonomy.Product](),
		Store: checkpoint.NewMemoryStore(), WaitForWatchBookmark: true,
		KeyFunc: func(p categorytaxonomy.Product) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Product", Namespace: p.Namespace, Name: p.Name}
		},
		RevisionFunc: func(p categorytaxonomy.Product) string { return p.ResourceVersion },
	}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	awaitClosed(t, lw.relist)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runner error = %v, want cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runner did not exit after cancellation")
	}
	awaitClosed(t, source.stopped)
	if !errors.Is(w.Err(), ErrWatchExpired) {
		t.Fatalf("replay error = %v, want expired", w.Err())
	}
}
