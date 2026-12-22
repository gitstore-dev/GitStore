// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/listwatch"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

func serveProductBootstrapBookmark(t *testing.T, w http.ResponseWriter, r *http.Request, cursor string) bool {
	t.Helper()
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}

	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		t.Errorf("upgrade failed: %v", err)
		return true
	}
	defer conn.Close()
	var initMsg map[string]any
	if err := conn.ReadJSON(&initMsg); err != nil {
		t.Errorf("read connection_init failed: %v", err)
		return true
	}
	_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
	var subscribeMsg map[string]any
	if err := conn.ReadJSON(&subscribeMsg); err != nil {
		t.Errorf("read subscribe failed: %v", err)
		return true
	}
	_ = conn.WriteJSON(map[string]any{
		"id":   subscribeMsg["id"],
		"type": "next",
		"payload": map[string]any{"data": map[string]any{
			"watchProducts": map[string]any{"type": "BOOKMARK", "resourceVersion": cursor},
		}},
	})
	return true
}

func TestProductDiskRelistDoesNotPublishIncompleteAuthorityPages(t *testing.T) {
	var bootstrapCalls atomic.Int32
	retrying := make(chan struct{})
	allowRetry := make(chan struct{})
	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			var init map[string]any
			if conn.ReadJSON(&init) != nil {
				return
			}
			_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
			var sub struct {
				ID      string `json:"id"`
				Payload struct {
					Variables map[string]any `json:"variables"`
				} `json:"payload"`
			}
			if conn.ReadJSON(&sub) != nil {
				return
			}
			send := func(cursor string) {
				_ = conn.WriteJSON(map[string]any{"id": sub.ID, "type": "next",
					"payload": map[string]any{"data": map[string]any{"watchProducts": map[string]any{
						"type": "BOOKMARK", "resourceVersion": cursor,
					}}}})
			}
			switch sub.Payload.Variables["resourceVersion"] {
			case "__product_watch_bootstrap__":
				switch bootstrapCalls.Add(1) {
				case 1, 4:
					send("initial")
					send("barrier")
				case 2:
					send("failed-snapshot")
				case 3:
					send("fresh-snapshot")
				default:
					t.Error("unexpected bootstrap")
				}
			case "expired":
				_ = conn.WriteJSON(map[string]any{"id": sub.ID, "type": "error",
					"payload": []any{map[string]any{"message": "expired", "extensions": map[string]any{"code": "WATCH_EXPIRED"}}}})
			case "fresh-snapshot":
				send("barrier")
				var msg map[string]any
				_ = conn.ReadJSON(&msg)
			default:
				t.Errorf("unexpected watch cursor %v", sub.Payload.Variables["resourceVersion"])
			}
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(req.Query, "namespaces(") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"namespaces": map[string]any{
				"edges":    []any{map[string]any{"node": map[string]any{"metadata": map[string]any{"name": "shop"}}}},
				"pageInfo": map[string]any{"hasNextPage": false},
			}}})
			return
		}
		if req.Variables["namespace"] != "shop" {
			t.Errorf("unexpected namespace: %v", req.Variables)
			return
		}
		if bootstrapCalls.Load() == 2 && req.Variables["after"] != nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": "authority incomplete"}}})
			return
		}
		if bootstrapCalls.Load() == 3 {
			close(retrying)
			select {
			case <-allowRetry:
			case <-r.Context().Done():
				return
			}
		}
		failed := bootstrapCalls.Load() == 2
		name := "fresh"
		if failed {
			name = "partial"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"products": map[string]any{
			"edges":    []any{map[string]any{"node": productNodeJSON(name, name, "shop", "1", "")}},
			"pageInfo": map[string]any{"hasNextPage": failed, "endCursor": "boundary"},
		}}})
	}))
	defer srv.Close()

	store, err := checkpoint.OpenDiskStore(t.TempDir(), "Product")
	require.NoError(t, err)
	defer store.Close()
	old := categorytaxonomy.Product{UID: "old", Namespace: "shop", Name: "old", ResourceVersion: "1"}
	oldKey := types.WorkItemKey{Kind: "Product", Namespace: old.Namespace, Name: old.Name}
	data, err := json.Marshal(old)
	require.NoError(t, err)
	gen, err := store.BeginSnapshot(t.Context())
	require.NoError(t, err)
	require.NoError(t, store.PutSnapshotPage(t.Context(), gen, []checkpoint.DiskItem{{Key: oldKey, Version: "1", Value: data}}))
	require.NoError(t, store.FinishSnapshot(t.Context(), gen, "expired"))
	runner := &listwatch.Runner[categorytaxonomy.Product]{
		Kind: "Product", Disk: store, Cache: cache.New[categorytaxonomy.Product](),
		ListWatcher: listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test"))),
		KeyFunc: func(p categorytaxonomy.Product) types.WorkItemKey {
			return types.WorkItemKey{Kind: "Product", Namespace: p.Namespace, Name: p.Name}
		},
		RevisionFunc:         func(p categorytaxonomy.Product) string { return p.ResourceVersion },
		WaitForWatchBookmark: true, MaxBackoff: time.Millisecond,
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-retrying:
	case <-time.After(5 * time.Second):
		t.Fatal("failed Product relist was not retried")
	}
	require.True(t, runner.Cache.RecoveryState().Recovering)
	_, cursor, err := store.Active(t.Context())
	require.NoError(t, err)
	require.Equal(t, "expired", cursor)
	rows, _, err := store.DataPage(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, oldKey, rows[0].Key)
	close(allowRetry)
	require.Eventually(t, func() bool {
		return !runner.Cache.RecoveryState().Recovering
	}, 5*time.Second, time.Millisecond)
	rows, _, err = store.DataPage(t.Context(), "", 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "fresh", rows[0].Key.Name)
	_, cursor, err = store.Active(t.Context())
	require.NoError(t, err)
	require.Equal(t, "barrier", cursor)
}

// productNodeJSON builds a products-query node fixture matching
// graphql_listwatcher.go's productNodeJSON shape.
func productNodeJSON(uid, name, namespace, rv, categoryRef string) map[string]any {
	spec := map[string]any{}
	if categoryRef != "" {
		spec["categoryRef"] = map[string]any{"name": categoryRef}
	} else {
		spec["categoryRef"] = nil
	}
	return map[string]any{
		"id": "opaque-" + uid,
		"metadata": map[string]any{
			"uid":             uid,
			"name":            name,
			"namespace":       namespace,
			"resourceVersion": rv,
		},
		"spec": spec,
	}
}

// ProductListWatcher.List captures a typed Product watch cursor before it
// enumerates namespaces and paginates products per namespace.
func TestProductList_EnumeratesNamespacesThenPaginatesProducts(t *testing.T) {
	revision := "main@sha1:" + strings.Repeat("a", 40)
	bootstrapped := atomic.Bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/graphql" {
			t.Errorf("request path = %q, want /admin/graphql", r.URL.Path)
		}
		if serveProductBootstrapBookmark(t, w, r, "42") {
			bootstrapped.Store(true)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")

		switch {
		case strings.Contains(req.Query, "namespaces("):
			if !bootstrapped.Load() {
				t.Error("namespace enumeration started before capturing the Product watch cursor")
			}
			if !strings.Contains(req.Query, "metadata { name }") {
				t.Errorf("namespace query must select declarative metadata.name: %s", req.Query)
			}
			_, _ = w.Write([]byte(`{"data":{"namespaces":{"edges":[
				{"cursor":"n1","node":{"metadata":{"name":"acme"}}}
			],"pageInfo":{"hasNextPage":false,"endCursor":"n1"}}}}`))
		case strings.Contains(req.Query, "products("):
			if !strings.Contains(req.Query, "generation revision") {
				t.Error("product list must select metadata.revision")
			}
			if !strings.Contains(req.Query, "first: 250,") {
				t.Errorf("Product recovery must request bounded 250-row pages: %s", req.Query)
			}
			ns, _ := req.Variables["namespace"].(string)
			if ns != "acme" {
				t.Errorf("unexpected namespace variable: %q", ns)
			}
			var edges []any
			for i, value := range []any{revision, nil, nil} {
				node := productNodeJSON("uid-1", "widget", "acme", "5", "electronics")
				if i < 2 {
					node["metadata"].(map[string]any)["revision"] = value
				}
				node["status"] = map[string]any{"lastAppliedRevision": "stale-status-revision"}
				edges = append(edges, map[string]any{"node": node})
			}
			resp := map[string]any{
				"data": map[string]any{
					"products": map[string]any{
						"edges":    edges,
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": "p1"},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			t.Errorf("unexpected query: %s", req.Query)
		}
	}))
	defer srv.Close()

	client := graphqlclient.New(srv.URL+"/admin/graphql", graphqlclient.NewStaticToken("test-token"))
	lw := listwatch.NewProductListWatcher(client)

	resp, err := lw.List(context.Background())
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(resp.Items) != 3 {
		t.Fatalf("len(Items) = %d, want 3", len(resp.Items))
	}
	for i, want := range []string{revision, "", ""} {
		require.Equal(t, want, resp.Items[i].Revision)
		require.Equal(t, "stale-status-revision", resp.Items[i].Status.LastAppliedRevision)
		require.Equal(t, "opaque-uid-1", resp.Items[i].ID)
		require.Equal(t, "uid-1", resp.Items[i].UID, "root and metadata identity serve different dependency contracts")
	}
	if resp.Items[0].Name != "widget" || resp.Items[0].CategoryRefName != "electronics" {
		t.Errorf("unexpected item: %+v", resp.Items[0])
	}
	if resp.ResourceVersion != "42" {
		t.Errorf("ResourceVersion = %q, want durable journal cursor %q", resp.ResourceVersion, "42")
	}
}

func TestProductWatch_DecodesAuthoredRevisionAndLegacyMetadata(t *testing.T) {
	revision := "main@sha1:" + strings.Repeat("a", 40)
	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/graphql" {
			t.Errorf("request path = %q, want /admin/graphql", r.URL.Path)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		var init map[string]any
		if conn.ReadJSON(&init) != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
		var subscribe struct {
			ID      string `json:"id"`
			Payload struct {
				Query string `json:"query"`
			} `json:"payload"`
		}
		if conn.ReadJSON(&subscribe) != nil {
			return
		}
		if !strings.Contains(subscribe.Payload.Query, "generation revision") {
			t.Error("product watch must select metadata.revision")
		}
		for i, value := range []any{revision, nil, nil} {
			node := productNodeJSON("uid-1", "widget", "acme", "5", "")
			if i < 2 {
				node["metadata"].(map[string]any)["revision"] = value
			}
			node["status"] = map[string]any{"lastAppliedRevision": "stale-status-revision"}
			_ = conn.WriteJSON(map[string]any{
				"id": subscribe.ID, "type": "next",
				"payload": map[string]any{"data": map[string]any{"watchProducts": map[string]any{
					"type": "MODIFIED", "namespace": "acme", "name": "widget", "resourceVersion": "5", "product": node,
				}}},
			})
		}
	}))
	defer srv.Close()
	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL+"/admin/graphql", graphqlclient.NewStaticToken("test-token")))
	watcher, err := lw.Watch(t.Context(), "cursor")
	require.NoError(t, err)
	defer watcher.Stop()
	for _, want := range []string{revision, "", ""} {
		select {
		case event, ok := <-watcher.Events():
			require.True(t, ok)
			require.Equal(t, want, event.Object.Revision)
			require.Equal(t, "stale-status-revision", event.Object.Status.LastAppliedRevision)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for product revision")
		}
	}
}

func TestProductListPagesHonorsServerCapWithoutLosingRows(t *testing.T) {
	const total = 501
	pageArgument := regexp.MustCompile(`\bfirst:\s*(\d+)`)
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveProductBootstrapBookmark(t, w, r, "snapshot-cursor") {
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		match := pageArgument.FindStringSubmatch(req.Query)
		if len(match) != 2 {
			t.Error("connection request must declare a bounded first argument")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		first, err := strconv.Atoi(match[1])
		if err != nil || first < 1 || first > 250 {
			_, _ = w.Write([]byte(`{"errors":[{"message":"page size exceeds limit","extensions":{"code":"MAX_PAGE_SIZE_EXCEEDED"}}]}`))
			return
		}
		if strings.Contains(req.Query, "namespaces(") {
			_, _ = w.Write([]byte(`{"data":{"namespaces":{"edges":[{"node":{"metadata":{"name":"acme"}}}],"pageInfo":{"hasNextPage":false,"endCursor":"ns"}}}}`))
			return
		}
		if !strings.Contains(req.Query, "products(") || req.Variables["namespace"] != "acme" {
			t.Error("unexpected query or namespace")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests.Add(1)
		start := 0
		if after, ok := req.Variables["after"].(string); ok {
			start, err = strconv.Atoi(after)
			if err != nil || start < 1 || start >= total {
				t.Error("invalid continuation cursor")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		end := min(start+first, total)
		edges := make([]any, 0, end-start)
		for i := start; i < end; i++ {
			name := fmt.Sprintf("product-%03d", i)
			edges = append(edges, map[string]any{"cursor": strconv.Itoa(i + 1),
				"node": productNodeJSON(name, name, "acme", "1", "")})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"products": map[string]any{
			"edges": edges, "pageInfo": map[string]any{"hasNextPage": end < total, "endCursor": strconv.Itoa(end)},
		}}})
	}))
	defer srv.Close()
	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
	seen := 0
	var pageSizes []int
	cursor, err := lw.ListPages(t.Context(), func(items []categorytaxonomy.Product) error {
		pageSizes = append(pageSizes, len(items))
		for _, item := range items {
			require.Equal(t, fmt.Sprintf("product-%03d", seen), item.Name, "missing or duplicated Product")
			seen++
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "snapshot-cursor", cursor)
	require.Equal(t, total, seen)
	require.Equal(t, []int{250, 250, 1}, pageSizes)
	require.EqualValues(t, 3, requests.Load())
}

func TestProductListPagesBackpressuresNamespaceAndProductPagination(t *testing.T) {
	var namespaces, products atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveProductBootstrapBookmark(t, w, r, "journal-cursor") {
			return
		}
		var req struct {
			Query string `json:"query"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "namespaces(") {
			namespaces.Add(1)
			_, _ = w.Write([]byte(`{"data":{"namespaces":{"edges":[{"node":{"metadata":{"name":"acme"}}}],"pageInfo":{"hasNextPage":true,"endCursor":"namespace-page"}}}}`))
			return
		}
		products.Add(1)
		_, _ = w.Write([]byte(`{"data":{"products":{"edges":[{"node":{"metadata":{"uid":"one","name":"widget","namespace":"acme","resourceVersion":"1"},"spec":{}}}],"pageInfo":{"hasNextPage":true,"endCursor":"product-page"}}}}`))
	}))
	defer srv.Close()
	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
	failure := errors.New("projection write failed")
	cursor, err := lw.ListPages(t.Context(), func(items []categorytaxonomy.Product) error {
		require.Len(t, items, 1)
		return failure
	})
	require.ErrorIs(t, err, failure)
	require.Empty(t, cursor, "failed streaming snapshot returned a publishable cursor")
	require.EqualValues(t, 1, namespaces.Load(), "namespace inventory was accumulated ahead of its consumer")
	require.EqualValues(t, 1, products.Load(), "product pagination ignored storage backpressure")
}

func TestProductList_EmptyDatasetReturnsNonEmptySentinelResourceVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveProductBootstrapBookmark(t, w, r, "0") {
			return
		}

		var req struct {
			Query string `json:"query"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(req.Query, "namespaces(") {
			_, _ = w.Write([]byte(`{"data":{"namespaces":{"edges":[],"pageInfo":{"hasNextPage":false,"endCursor":null}}}}`))
			return
		}
		t.Errorf("unexpected query: %s", req.Query)
	}))
	defer srv.Close()

	client := graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test-token"))
	lw := listwatch.NewProductListWatcher(client)

	resp, err := lw.List(context.Background())
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(resp.Items) != 0 {
		t.Errorf("len(Items) = %d, want 0", len(resp.Items))
	}
	if resp.ResourceVersion == "" {
		t.Error("ResourceVersion must not be empty even for a zero-item list")
	}
}

func TestProductRecoveryWatchWaitsForPostSnapshotBookmark(t *testing.T) {
	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		var init map[string]any
		if conn.ReadJSON(&init) != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
		var subscribe struct {
			ID      string `json:"id"`
			Payload struct {
				Variables map[string]any `json:"variables"`
			} `json:"payload"`
		}
		if conn.ReadJSON(&subscribe) != nil {
			return
		}
		send := func(event map[string]any) {
			_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "next",
				"payload": map[string]any{"data": map[string]any{"watchProducts": event}}})
		}
		if subscribe.Payload.Variables["resourceVersion"] == "__product_watch_bootstrap__" {
			// The API sends a synthetic bookmark at bootstrap before the
			// subscription streams later journal events and progress bookmarks.
			send(map[string]any{"type": "BOOKMARK", "resourceVersion": "initial"})
			send(map[string]any{"type": "MODIFIED", "namespace": "shop", "name": "item",
				"resourceVersion": "intervening", "product": productNodeJSON("uid", "item", "shop", "1", "")})
			send(map[string]any{"type": "BOOKMARK", "resourceVersion": "barrier"})
			return
		}
		if subscribe.Payload.Variables["resourceVersion"] != "snapshot" {
			t.Errorf("unexpected resume cursor: %v", subscribe.Payload.Variables)
		}
		send(map[string]any{"type": "BOOKMARK", "resourceVersion": "old"})
		send(map[string]any{"type": "MODIFIED", "namespace": "shop", "name": "item",
			"resourceVersion": "change", "product": productNodeJSON("uid", "item", "shop", "2", "")})
		send(map[string]any{"type": "BOOKMARK", "resourceVersion": "barrier"})
	}))
	defer srv.Close()
	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
	watch, err := lw.WatchRecovery(t.Context(), "snapshot")
	require.NoError(t, err)
	defer watch.Stop()
	event, ok := <-watch.Events()
	require.True(t, ok)
	require.Equal(t, listwatch.Modified, event.Type)
	require.Equal(t, "2", event.Object.ResourceVersion)
	event, ok = <-watch.Events()
	require.True(t, ok)
	require.Equal(t, listwatch.Bookmark, event.Type)
	require.Equal(t, "barrier", event.ResourceVersion)
}

func TestProductRecoveryWatchFailsClosedWhenReplayEndsBeforeBarrier(t *testing.T) {
	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		var init map[string]any
		if conn.ReadJSON(&init) != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
		var subscribe struct {
			ID      string `json:"id"`
			Payload struct {
				Variables map[string]any `json:"variables"`
			} `json:"payload"`
		}
		if conn.ReadJSON(&subscribe) != nil {
			return
		}
		send := func(event map[string]any) {
			_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "next",
				"payload": map[string]any{"data": map[string]any{"watchProducts": event}}})
		}
		if subscribe.Payload.Variables["resourceVersion"] == "__product_watch_bootstrap__" {
			send(map[string]any{"type": "BOOKMARK", "resourceVersion": "initial"})
			send(map[string]any{"type": "BOOKMARK", "resourceVersion": "barrier"})
			return
		}
		require.Equal(t, "snapshot", subscribe.Payload.Variables["resourceVersion"])
		send(map[string]any{"type": "BOOKMARK", "resourceVersion": "older"})
		_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "complete"})
	}))
	defer srv.Close()

	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
	watch, err := lw.WatchRecovery(t.Context(), "snapshot")
	require.NoError(t, err)
	defer watch.Stop()
	for range watch.Events() {
		t.Fatal("an incomplete replay must not publish the recovery barrier")
	}
	require.ErrorIs(t, watch.Err(), listwatch.ErrWatchExpired,
		"an incomplete replay must request a fresh authority snapshot")
}

func TestProductBootstrapReplaysMutationsBeforePageCursors(t *testing.T) {
	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	var namespaceInserted, productInserted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			var init map[string]any
			if conn.ReadJSON(&init) != nil {
				return
			}
			_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
			var subscribe struct {
				ID      string `json:"id"`
				Payload struct {
					Variables map[string]any `json:"variables"`
				} `json:"payload"`
			}
			if conn.ReadJSON(&subscribe) != nil {
				return
			}
			send := func(event map[string]any) {
				_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "next",
					"payload": map[string]any{"data": map[string]any{"watchProducts": event}}})
			}
			if subscribe.Payload.Variables["resourceVersion"] == "__product_watch_bootstrap__" {
				send(map[string]any{"type": "BOOKMARK", "resourceVersion": "start"})
				return
			}
			if subscribe.Payload.Variables["resourceVersion"] != "start" {
				t.Errorf("unexpected replay cursor %v", subscribe.Payload.Variables)
			}
			if !namespaceInserted.Load() || !productInserted.Load() {
				t.Error("replay started before the paged mutations")
			}
			for i, ns := range []string{"ns000", "new-namespace"} {
				name := fmt.Sprintf("new-%d", i)
				send(map[string]any{"type": "ADDED", "name": name, "namespace": ns,
					"resourceVersion": fmt.Sprintf("event-%d", i), "product": productNodeJSON(name, name, ns, "2", "")})
			}
			send(map[string]any{"type": "MODIFIED", "name": "product-000", "namespace": "ns000",
				"resourceVersion": "event-2", "product": productNodeJSON("product-000", "product-000", "ns000", "2", "")})
			send(map[string]any{"type": "DELETED", "name": "product-001", "namespace": "ns000",
				"resourceVersion": "event-3", "product": nil})
			_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "complete"})
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var edges []any
		var hasNext bool
		var end string
		connection := "products"
		if strings.Contains(req.Query, "namespaces(") {
			connection = "namespaces"
			start, stop := 0, 100
			if req.Variables["after"] != nil {
				if req.Variables["after"] != "namespace-boundary" {
					t.Errorf("namespace continuation changed: %v", req.Variables["after"])
				}
				start, stop = 100, 101
			}
			for i := start; i < stop; i++ {
				edges = append(edges, map[string]any{"node": map[string]any{"metadata": map[string]any{"name": fmt.Sprintf("ns%03d", i)}}})
			}
			if stop == 100 {
				namespaceInserted.Store(true)
			}
			hasNext, end = stop == 100, "namespace-boundary"
		} else if req.Variables["namespace"] == "ns000" {
			start, stop := 0, 250
			if req.Variables["after"] != nil {
				if req.Variables["after"] != "product-boundary" {
					t.Errorf("product continuation changed: %v", req.Variables["after"])
				}
				start, stop = 250, 251
			}
			for i := start; i < stop; i++ {
				name := fmt.Sprintf("product-%03d", i)
				edges = append(edges, map[string]any{"node": productNodeJSON(name, name, "ns000", "1", "")})
			}
			if stop == 250 {
				productInserted.Store(true)
			}
			hasNext, end = stop == 250, "product-boundary"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{connection: map[string]any{
			"edges": edges, "pageInfo": map[string]any{"hasNextPage": hasNext, "endCursor": end},
		}}})
	}))
	defer srv.Close()
	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
	seen := map[string]string{}
	cursor, err := lw.ListPages(t.Context(), func(products []categorytaxonomy.Product) error {
		for _, product := range products {
			seen[product.Namespace+"/"+product.Name] = product.ResourceVersion
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "start", cursor)
	require.Len(t, seen, 251)
	watch, err := lw.Watch(t.Context(), cursor)
	require.NoError(t, err)
	defer watch.Stop()
	for event := range watch.Events() {
		key := event.Object.Namespace + "/" + event.Object.Name
		if event.Type == listwatch.Deleted {
			delete(seen, key)
		} else {
			seen[key] = event.Object.ResourceVersion
		}
	}
	require.NoError(t, watch.Err())
	require.Equal(t, "2", seen["ns000/new-0"])
	require.Equal(t, "2", seen["new-namespace/new-1"])
	require.Equal(t, "2", seen["ns000/product-000"])
	require.NotContains(t, seen, "ns000/product-001")
}

func TestProductBootstrapRejectsRepeatedPageBoundary(t *testing.T) {
	for _, stalled := range []string{"namespaces", "products"} {
		t.Run(stalled, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveProductBootstrapBookmark(t, w, r, "start") {
					return
				}

				var req struct {
					Query string `json:"query"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				if strings.Contains(req.Query, "namespaces(") {
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"namespaces": map[string]any{
						"edges":    []any{map[string]any{"node": map[string]any{"metadata": map[string]any{"name": "shop"}}}},
						"pageInfo": map[string]any{"hasNextPage": stalled == "namespaces", "endCursor": "same"},
					}}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"products": map[string]any{
					"edges": []any{}, "pageInfo": map[string]any{"hasNextPage": stalled == "products", "endCursor": "same"},
				}}})
			}))
			defer srv.Close()
			lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
			cursor, err := lw.ListPages(t.Context(), func([]categorytaxonomy.Product) error { return nil })
			require.ErrorContains(t, err, "pagination did not advance")
			require.Empty(t, cursor)
		})
	}
}

func TestProductRecoveryWatchPropagatesExpiredResume(t *testing.T) {
	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		var init map[string]any
		if conn.ReadJSON(&init) != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
		var subscribe struct {
			ID      string `json:"id"`
			Payload struct {
				Variables map[string]any `json:"variables"`
			} `json:"payload"`
		}
		if conn.ReadJSON(&subscribe) != nil {
			return
		}
		if subscribe.Payload.Variables["resourceVersion"] == "__product_watch_bootstrap__" {
			for _, cursor := range []string{"initial", "barrier"} {
				_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "next",
					"payload": map[string]any{"data": map[string]any{"watchProducts": map[string]any{
						"type": "BOOKMARK", "resourceVersion": cursor,
					}}}})
			}
			return
		}
		_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "error",
			"payload": []any{map[string]any{"message": "expired", "extensions": map[string]any{"code": "WATCH_EXPIRED"}}}})
	}))
	defer srv.Close()
	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
	watch, err := lw.WatchRecovery(t.Context(), "expired")
	require.NoError(t, err)
	defer watch.Stop()
	_, ok := <-watch.Events()
	require.False(t, ok)
	require.ErrorIs(t, watch.Err(), listwatch.ErrWatchExpired)
}

func TestProductListPagesFailureDiscardsCursorAndRetryReplaysChanges(t *testing.T) {
	upgrader := websocket.Upgrader{Subprotocols: []string{"graphql-transport-ws"}}
	var bootstrapCalls, productPages atomic.Int32
	var racingChangeObserved atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			var init map[string]any
			if conn.ReadJSON(&init) != nil {
				return
			}
			_ = conn.WriteJSON(map[string]any{"type": "connection_ack"})
			var subscribe struct {
				ID      string `json:"id"`
				Payload struct {
					Variables map[string]any `json:"variables"`
				} `json:"payload"`
			}
			if conn.ReadJSON(&subscribe) != nil {
				return
			}
			cursor, _ := subscribe.Payload.Variables["resourceVersion"].(string)
			if cursor == "__product_watch_bootstrap__" {
				bootstraps := bootstrapCalls.Add(1)
				snapshotCursor := "failed-snapshot-cursor"
				if bootstraps == 2 {
					snapshotCursor = "retry-snapshot-cursor"
				}
				_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "next",
					"payload": map[string]any{"data": map[string]any{"watchProducts": map[string]any{
						"type": "BOOKMARK", "resourceVersion": snapshotCursor,
					}}}})
				return
			}
			if cursor != "retry-snapshot-cursor" {
				t.Errorf("watch used unexpected cursor %q", cursor)
			}
			_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "next",
				"payload": map[string]any{"data": map[string]any{"watchProducts": map[string]any{
					"type": "MODIFIED", "namespace": "shop", "name": "item",
					"resourceVersion": "3", "product": productNodeJSON("uid", "item", "shop", "3", ""),
				}}}})
			_ = conn.WriteJSON(map[string]any{"id": subscribe.ID, "type": "complete"})
			return
		}

		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(req.Query, "namespaces(") {
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"namespaces": map[string]any{
				"edges":    []any{map[string]any{"node": map[string]any{"metadata": map[string]any{"name": "shop"}}}},
				"pageInfo": map[string]any{"hasNextPage": false, "endCursor": "namespace-end"},
			}}})
			return
		}
		if !strings.Contains(req.Query, "products(") || req.Variables["namespace"] != "shop" {
			t.Errorf("unexpected Product page request: %s (%v)", req.Query, req.Variables)
			return
		}
		if !strings.Contains(req.Query, "first: 250,") {
			t.Errorf("Product page size changed: %s", req.Query)
		}
		if productPages.Add(1) == 1 {
			// A Product changes while this snapshot is being abandoned. The retry
			// must take a new snapshot rather than publish this attempt's cursor.
			racingChangeObserved.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{
				map[string]any{"message": "Product page snapshot failed"},
			}})
			return
		}
		if !racingChangeObserved.Load() {
			t.Error("retry began before the failed snapshot's racing change")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"products": map[string]any{
			"edges":    []any{map[string]any{"node": productNodeJSON("uid", "item", "shop", "2", "")}},
			"pageInfo": map[string]any{"hasNextPage": false, "endCursor": "product-end"},
		}}})
	}))
	defer srv.Close()

	lw := listwatch.NewProductListWatcher(graphqlclient.New(srv.URL, graphqlclient.NewStaticToken("test")))
	failedCursor, err := lw.ListPages(t.Context(), func([]categorytaxonomy.Product) error { return nil })
	require.Error(t, err)
	require.Empty(t, failedCursor, "a partial Product snapshot must not publish its bootstrap cursor")

	var retriedProducts []categorytaxonomy.Product
	retryCursor, err := lw.ListPages(t.Context(), func(items []categorytaxonomy.Product) error {
		retriedProducts = append(retriedProducts, items...)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "retry-snapshot-cursor", retryCursor, "retry must capture a fresh cursor")
	require.Len(t, retriedProducts, 1)
	require.Equal(t, "2", retriedProducts[0].ResourceVersion, "retry snapshot must include the change racing the failed snapshot")

	watch, err := lw.Watch(t.Context(), retryCursor)
	require.NoError(t, err)
	defer watch.Stop()
	var events []listwatch.WatchEvent[categorytaxonomy.Product]
	for event := range watch.Events() {
		events = append(events, event)
	}
	require.Len(t, events, 1)
	require.Equal(t, listwatch.Modified, events[0].Type)
	require.Equal(t, "3", events[0].Object.ResourceVersion)
	require.NoError(t, watch.Err())
	require.EqualValues(t, 2, bootstrapCalls.Load())
}
