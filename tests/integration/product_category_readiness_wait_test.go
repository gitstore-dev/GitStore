// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProductCategoryReadinessWaitsForUpdatedGeneration(t *testing.T) {
	// A re-push can expose the old ready result, no status, then a stale ready
	// result before the controller acknowledges the new source generation.
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Query string `json:"query"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "bad request", 400)
			return
		}
		if !strings.Contains(request.Query, "observedGeneration") || !strings.Contains(request.Query, "generation") || !strings.Contains(request.Query, "title") {
			t.Error("status probe omitted source/reconcile identity")
		}
		w.Header().Set("Content-Type", "application/json")
		switch calls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(`{"data":{"product":{"metadata":{"generation":1},"spec":{"title":"Original"},"status":{"observedGeneration":1,"conditions":[{"type":"Ready","status":"TRUE"}]}}}}`))
		case 2:
			_, _ = w.Write([]byte(`{"data":{"product":{"metadata":{"generation":2},"spec":{"title":"Updated"},"status":null}}}`))
		case 3:
			_, _ = w.Write([]byte(`{"data":{"product":{"metadata":{"generation":2},"spec":{"title":"Updated"},"status":{"observedGeneration":1,"conditions":[{"type":"Ready","status":"TRUE"}]}}}}`))
		default:
			_, _ = w.Write([]byte(`{"data":{"product":{"metadata":{"generation":2},"spec":{"title":"Updated"},"status":{"observedGeneration":2,"conditions":[{"type":"Ready","status":"TRUE"}]}}}}`))
		}
	}))
	defer server.Close()
	original := apiURL
	apiURL = server.URL
	defer func() { apiURL = original }()
	integrationAdminTokens.Store(server.URL, "test-only")
	defer integrationAdminTokens.Delete(server.URL)
	status := waitForProductStatus(t, "demo", "product", 3*time.Second, func(s *productStatusResult) bool { return productReadyAtTitle(s, "Updated") })
	if calls.Load() != 4 || status.SourceGeneration != 2 || status.ObservedGeneration != 2 {
		t.Fatalf("returned before updated generation converged: calls=%d status=%+v", calls.Load(), status)
	}
}
