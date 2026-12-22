// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gorilla/websocket"
)

type productChannelWatcher struct {
	events   chan WatchEvent[categorytaxonomy.Product]
	stopOnce sync.Once
}

func (w *productChannelWatcher) Events() <-chan WatchEvent[categorytaxonomy.Product] {
	return w.events
}

func (w *productChannelWatcher) Err() error { return nil }

func (w *productChannelWatcher) Stop() {
	w.stopOnce.Do(func() { close(w.events) })
}

func TestProductListPagesBoundStalledPageRequests(t *testing.T) {
	for _, stalledQuery := range []string{"namespaces(", "products("} {
		t.Run(stalledQuery, func(t *testing.T) {
			requestStarted := make(chan struct{}, 1)
			upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if websocket.IsWebSocketUpgrade(r) {
					conn, err := upgrader.Upgrade(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					var init map[string]any
					if err := conn.ReadJSON(&init); err != nil {
						return
					}
					_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
					var subscribe struct {
						ID string `json:"id"`
					}
					if err := conn.ReadJSON(&subscribe); err != nil {
						return
					}
					_ = conn.WriteJSON(map[string]any{
						"id": subscribe.ID, "type": "next",
						"payload": map[string]any{"data": map[string]any{"watchProducts": map[string]any{
							"type": "BOOKMARK", "resourceVersion": "snapshot",
						}}},
					})
					return
				}

				var request struct {
					Query string `json:"query"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					return
				}
				if strings.Contains(request.Query, stalledQuery) {
					requestStarted <- struct{}{}
					<-r.Context().Done()
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"namespaces": map[string]any{
					"edges":    []any{map[string]any{"node": map[string]any{"metadata": map[string]any{"name": "shop"}}}},
					"pageInfo": map[string]any{"hasNextPage": false},
				}}})
			}))
			defer server.Close()

			watcher := NewProductListWatcher(graphqlclient.New(server.URL, graphqlclient.NewStaticToken("test")))
			_, err := watcher.listPages(t.Context(), func([]categorytaxonomy.Product) error { return nil }, 20*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ListPages error = %v, want request deadline exceeded", err)
			}
			select {
			case <-requestStarted:
			case <-time.After(time.Second):
				t.Fatal("stalled page request was not reached")
			}
		})
	}
}

func TestProductRecoveryWatcherRemainsHealthyWhileIdleAfterBarrier(t *testing.T) {
	const timeout = 20 * time.Millisecond
	source := &productChannelWatcher{events: make(chan WatchEvent[categorytaxonomy.Product], 1)}
	watcher := &productRecoveryWatcher{
		watchStop: newWatchStop(source.Stop),
		source:    source,
		events:    make(chan WatchEvent[categorytaxonomy.Product], 1),
	}
	done := make(chan struct{})
	go func() {
		watcher.run(t.Context(), "barrier", timeout)
		close(done)
	}()

	source.events <- WatchEvent[categorytaxonomy.Product]{Type: Bookmark, ResourceVersion: "barrier"}
	select {
	case event := <-watcher.Events():
		if event.ResourceVersion != "barrier" {
			t.Fatalf("first bookmark = %q, want barrier", event.ResourceVersion)
		}
	case <-time.After(time.Second):
		t.Fatal("recovery barrier was not forwarded")
	}

	time.Sleep(2 * timeout)
	if err := watcher.Err(); err != nil {
		t.Fatalf("healthy idle recovery watch failed: %v", err)
	}
	select {
	case _, ok := <-watcher.Events():
		if !ok {
			t.Fatal("healthy idle recovery watch closed after its barrier")
		}
	default:
	}

	source.events <- WatchEvent[categorytaxonomy.Product]{Type: Bookmark, ResourceVersion: "heartbeat"}
	select {
	case event := <-watcher.Events():
		if event.ResourceVersion != "heartbeat" {
			t.Fatalf("periodic bookmark = %q, want heartbeat", event.ResourceVersion)
		}
	case <-time.After(time.Second):
		t.Fatal("periodic recovery bookmark was not forwarded")
	}
	watcher.Stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("stopped recovery watcher did not exit")
	}
}
