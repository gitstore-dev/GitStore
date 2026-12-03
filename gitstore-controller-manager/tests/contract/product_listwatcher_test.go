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

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/graphqlclient"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/listwatch"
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/graphql" {
			t.Errorf("request path = %q, want /admin/graphql", r.URL.Path)
		}
		if serveProductBootstrapBookmark(t, w, r, "42") {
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
