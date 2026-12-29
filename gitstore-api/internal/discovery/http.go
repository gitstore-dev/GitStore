// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Handler is an independent, per-process public admission boundary.
type Handler struct {
	current       atomic.Pointer[snapshot]
	updateMu      sync.RWMutex
	mu            sync.Mutex
	tokens        float64
	last          time.Time
	rate          float64
	burst         int
	inflight      int
	maxConcurrent int
}

// New validates and builds the initial snapshot. On an error the returned
// handler remains usable and responds 503 until a valid Update.
func New(c Config) (*Handler, error) {
	h := &Handler{rate: 200, burst: 400, maxConcurrent: 128, tokens: 400, last: time.Now()}
	err := h.Update(c)
	return h, err
}

// Update atomically replaces the public snapshot; invalid reloads fail closed.
func (h *Handler) Update(c Config) error {
	return h.updateWithBuilder(c, buildSnapshot)
}

func (h *Handler) updateWithBuilder(c Config, build func(Config) (*snapshot, error)) error {
	h.updateMu.Lock()
	defer h.updateMu.Unlock()

	rate, burst, concurrent := c.RatePerSecond, c.Burst, c.MaxConcurrent
	if rate == 0 {
		rate = 200
	}
	if burst == 0 {
		burst = 400
	}
	if concurrent == 0 {
		concurrent = 128
	}
	s, err := build(c)
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 || rate > 100000 || burst < 1 || burst > 100000 || concurrent < 1 || concurrent > 1024 {
		err = fmt.Errorf("invalid discovery admission limits")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		h.current.Store(&snapshot{})
		return err
	}
	h.rate, h.burst, h.maxConcurrent = rate, burst, concurrent
	h.tokens = float64(burst)
	h.last = time.Now()
	h.current.Store(s)
	return nil
}

func (h *Handler) admit() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	if h.rate <= 0 || h.inflight >= h.maxConcurrent {
		return false
	}
	h.tokens += now.Sub(h.last).Seconds() * h.rate
	if h.tokens > float64(h.burst) {
		h.tokens = float64(h.burst)
	}
	h.last = now
	if h.tokens < 1 {
		return false
	}
	h.tokens--
	h.inflight++
	return true
}

func (h *Handler) release() { h.mu.Lock(); h.inflight--; h.mu.Unlock() }

// AdmissionHandler wraps a handler in this discovery handler's aggregate
// rate and concurrency limits. It lets callers apply the same admission
// boundary to discovery-specific responses produced before ServeHTTP runs.
func (h *Handler) AdmissionHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.admit() {
			errorResponse(w, r, http.StatusTooManyRequests, "RATE_LIMITED")
			return
		}
		defer h.release()
		next.ServeHTTP(w, r)
	})
}

func errorResponse(w http.ResponseWriter, r *http.Request, status int, code string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	if status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(`{"code":"` + code + `"}`))
	}
}

func matchesETag(header, etag string) bool {
	for _, v := range strings.Split(header, ",") {
		v = strings.TrimSpace(v)
		if v == "*" || strings.TrimPrefix(v, "W/") == etag {
			return true
		}
	}
	return false
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.admit() {
		errorResponse(w, r, http.StatusTooManyRequests, "RATE_LIMITED")
		return
	}
	defer h.release()
	h.updateMu.RLock()
	defer h.updateMu.RUnlock()
	s := h.current.Load()
	if s == nil || !s.valid {
		errorResponse(w, r, http.StatusServiceUnavailable, "DISCOVERY_UNAVAILABLE")
		return
	}
	if !s.enabled {
		errorResponse(w, r, http.StatusNotFound, "DISCOVERY_UNAVAILABLE")
		return
	}
	w.Header().Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	if s.origins[origin] && origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
	}
	switch r.Method {
	case http.MethodOptions:
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		if s.origins[origin] && origin != "" {
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "If-None-Match")
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet, http.MethodHead:
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", s.etag)
		w.Header().Set("Cache-Control", "public,max-age="+strconv.Itoa(s.maxAge)+",must-revalidate")
		if matchesETag(r.Header.Get("If-None-Match"), s.etag) {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(s.body)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(s.body)
		}
	default:
		w.Header().Set("Allow", "GET, HEAD, OPTIONS")
		errorResponse(w, r, http.StatusMethodNotAllowed, "DISCOVERY_UNAVAILABLE")
	}
}
