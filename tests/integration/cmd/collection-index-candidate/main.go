// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Command collection-index-candidate serves the diagnostic inverted label index
// to the Collection lifecycle capacity profile. It is an evidence prototype for
// spec 068, not a GitStore component: it is in-memory, capacity-bounded and
// binds to loopback unless told otherwise.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/tests/integration/internal/membershipindex"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:18080", "listen address")
	capacity := flag.Int("max-products", 1_000_000, "maximum Products held in memory")
	flag.Parse()
	index := membershipindex.New(*capacity)

	mux := http.NewServeMux()
	mux.HandleFunc("PUT /products/{id}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Labels map[string]string `json:"labels"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := index.Upsert(r.PathValue("id"), body.Labels); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, membershipindex.ErrFull) {
				status = http.StatusInsufficientStorage
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /products/{id}", func(w http.ResponseWriter, r *http.Request) {
		index.Delete(r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /members", func(w http.ResponseWriter, r *http.Request) {
		var selector membershipindex.Selector
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&selector); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, map[string]int{"count": len(index.Match(selector))})
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		var memory runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&memory)
		stats := index.Stats()
		writeJSON(w, map[string]uint64{"products": uint64(stats.Products), "postings": uint64(stats.Postings), "heapBytes": memory.HeapAlloc})
	})

	if !strings.HasPrefix(*listen, "127.0.0.1:") && !strings.HasPrefix(*listen, "localhost:") {
		log.Printf("warning: diagnostic candidate is unauthenticated and listening on %s", *listen)
	}
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(server.ListenAndServe())
}

func writeJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
