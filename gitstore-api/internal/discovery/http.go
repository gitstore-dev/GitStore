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
	latest        Config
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
	return h.updateWithBuilderMode(c, buildSnapshot, false)
}

// UpdateMetadata atomically replaces metadata-dependent publication while
// preserving aggregate admission state already accumulated for the handler.
func (h *Handler) UpdateMetadata(c Config) error {
	return h.updateWithBuilderMode(c, buildSnapshot, true)
}

func (h *Handler) updateWithBuilder(c Config, build func(Config) (*snapshot, error)) error {
	return h.updateWithBuilderMode(c, build, false)
}

func (h *Handler) updateWithBuilderMode(c Config, build func(Config) (*snapshot, error), preserveAdmission bool) error {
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
		h.latest = Config{}
		return err
	}
	if !preserveAdmission {
		h.rate, h.burst, h.maxConcurrent = rate, burst, concurrent
		h.tokens = float64(burst)
		h.last = time.Now()
	}
	h.latest = cloneConfig(c)
	h.current.Store(s)
	return nil
}

func cloneConfig(c Config) Config {
	c.RequiredFeatures = append([]string(nil), c.RequiredFeatures...)
	c.AllowedOrigins = append([]string(nil), c.AllowedOrigins...)
	c.Features = append([]string(nil), c.Features...)
	c.SelfAccessReview = cloneSelfAccessReview(c.SelfAccessReview)
	c.Endpoints = append([]Endpoint(nil), c.Endpoints...)
	for i := range c.Endpoints {
		c.Endpoints[i].Variables = append([]string(nil), c.Endpoints[i].Variables...)
		c.Endpoints[i].Authentication.Credentials = append([]Credential(nil), c.Endpoints[i].Authentication.Credentials...)
		for j := range c.Endpoints[i].Authentication.Credentials {
			credential := &c.Endpoints[i].Authentication.Credentials[j]
			credential.Deliveries = append([]string(nil), credential.Deliveries...)
			credential.ClientProfileIDs = append([]string(nil), credential.ClientProfileIDs...)
			credential.AcceptedAudiences = append([]string(nil), credential.AcceptedAudiences...)
		}
	}
	c.Providers = append([]Provider(nil), c.Providers...)
	for i := range c.Providers {
		provider := &c.Providers[i]
		if provider.Login != nil {
			login := *provider.Login
			provider.Login = &login
		}
		if provider.MetadataSource != nil {
			source := cloneMetadataSource(*provider.MetadataSource)
			provider.MetadataSource = &source
		}
		*provider = cloneProvider(*provider)
	}
	c.Extensions = append([]Extension(nil), c.Extensions...)
	c.Search = append([]Search(nil), c.Search...)
	for i := range c.Search {
		c.Search[i].SupportedTerms = append([]string(nil), c.Search[i].SupportedTerms...)
	}
	c.Registered.Extensions = append([]Extension(nil), c.Registered.Extensions...)
	c.Registered.Search = append([]Search(nil), c.Registered.Search...)
	for i := range c.Registered.Search {
		c.Registered.Search[i].SupportedTerms = append([]string(nil), c.Registered.Search[i].SupportedTerms...)
	}
	return c
}

func cloneSelfAccessReview(review *SelfAccessReview) *SelfAccessReview {
	if review == nil {
		return nil
	}
	copy := *review
	copy.SupportedChecks = append([]SelfAccessReviewCheck(nil), review.SupportedChecks...)
	return &copy
}

func cloneProvider(provider Provider) Provider {
	provider.ClientProfiles = append([]ClientProfile(nil), provider.ClientProfiles...)
	for i := range provider.ClientProfiles {
		profile := &provider.ClientProfiles[i]
		profile.Scopes = append([]string(nil), profile.Scopes...)
		profile.Flows = append([]FlowDescriptor(nil), profile.Flows...)
		profile.ConfiguredFlows = append([]string(nil), profile.ConfiguredFlows...)
		if profile.Callback != nil {
			callback := *profile.Callback
			profile.Callback = &callback
		}
		if profile.ResourceTarget != nil {
			target := *profile.ResourceTarget
			target.Grants = append([]string(nil), target.Grants...)
			profile.ResourceTarget = &target
		}
	}
	provider.Metadata = cloneObservation(MetadataObservation{Metadata: provider.Metadata}).Metadata
	if provider.MetadataSource != nil {
		source := cloneMetadataSource(*provider.MetadataSource)
		provider.MetadataSource = &source
	}
	return provider
}

func metadataExpired(s *snapshot, now time.Time) bool {
	return s != nil && !s.metadataExpiry.IsZero() && !now.Before(s.metadataExpiry)
}

// PublicationRevision reports the current usable snapshot without fetching metadata.
func (h *Handler) PublicationRevision() (string, bool) {
	return h.publicationRevisionAt(time.Now)
}

func (h *Handler) publicationRevisionAt(now func() time.Time) (string, bool) {
	h.updateMu.RLock()
	defer h.updateMu.RUnlock()
	s := h.current.Load()
	if s == nil || !s.valid || !s.enabled || metadataExpired(s, now()) {
		return "", false
	}
	return strings.Trim(s.etag, `"`), true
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
	h.serveHTTP(w, r, time.Now)
}

func (h *Handler) serveHTTP(w http.ResponseWriter, r *http.Request, now func() time.Time) {
	if !h.admit() {
		errorResponse(w, r, http.StatusTooManyRequests, "RATE_LIMITED")
		return
	}
	defer h.release()
	h.updateMu.RLock()
	selectedAt := now()
	s := h.current.Load()
	if metadataExpired(s, selectedAt) {
		h.updateMu.RUnlock()
		h.updateMu.Lock()
		selectedAt = now()
		s = h.current.Load()
		if metadataExpired(s, selectedAt) {
			next, err := buildSnapshotAt(h.latest, selectedAt)
			if err == nil {
				s = next
				h.current.Store(next)
			} else {
				h.current.Store(&snapshot{})
				s = h.current.Load()
			}
		}
		defer h.updateMu.Unlock()
	} else {
		defer h.updateMu.RUnlock()
	}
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
		maxAge := s.maxAge
		if !s.metadataExpiry.IsZero() {
			remaining := int(s.metadataExpiry.Sub(selectedAt).Seconds())
			if remaining < 0 {
				remaining = 0
			}
			if maxAge > remaining {
				maxAge = remaining
			}
		}
		w.Header().Set("Cache-Control", "public,max-age="+strconv.Itoa(maxAge)+",must-revalidate")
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
