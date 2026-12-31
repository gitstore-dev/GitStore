// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetadataRefreshSummaryLifecycle(t *testing.T) {
	var requests atomic.Int32
	var fail atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if fail.Load() {
			http.Error(w, "private upstream error", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"issuer": serverIssuer(r)})
	}))
	defer server.Close()
	var nanos atomic.Int64
	start := time.Now()
	nanos.Store(start.UnixNano())
	fetcher := NewMetadataFetcher()
	fetcher.now = func() time.Time { return time.Unix(0, nanos.Load()) }
	manager := NewMetadataManager(fetcher)
	source := localMetadataSource(server.URL)
	if err := manager.Configure([]MetadataSource{source}); err != nil {
		t.Fatal(err)
	}
	assert := func(want MetadataRefreshSummary) {
		t.Helper()
		if got := manager.RefreshSummary(); got != want {
			t.Fatalf("summary = %+v, want %+v", got, want)
		}
	}
	assert(MetadataRefreshSummary{Configured: 1, Pending: 1})
	fail.Store(true)
	for range 5 {
		manager.fetchOne(context.Background(), source.ID)
	}
	assert(MetadataRefreshSummary{Configured: 1, Pending: 1, Failed: 1})
	fail.Store(false)
	manager.fetchOne(context.Background(), source.ID)
	assert(MetadataRefreshSummary{Configured: 1, Fresh: 1})
	if got := manager.failures[source.ID]; got != 0 {
		t.Fatalf("failures after success = %d, want 0", got)
	}
	if next := manager.next[source.ID]; next.Before(start.Add(metadataRefresh)) || next.After(start.Add(metadataRefresh+metadataMaxJitter)) {
		t.Fatalf("next refresh after success = %s, want normal refresh cadence", next.Sub(start))
	}
	fail.Store(true)
	manager.fetchOne(context.Background(), source.ID)
	assert(MetadataRefreshSummary{Configured: 1, Fresh: 1, Failed: 1})
	if next := manager.next[source.ID]; !next.Equal(start.Add(5 * time.Second)) {
		t.Fatalf("retry after success = %s, want 5s", next.Sub(start))
	}
	nanos.Store(start.Add(metadataValidity).UnixNano())
	assert(MetadataRefreshSummary{Configured: 1, Expired: 1, Failed: 1})
	fail.Store(false)
	manager.fetchOne(context.Background(), source.ID)
	assert(MetadataRefreshSummary{Configured: 1, Fresh: 1})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	manager.fetchOne(cancelled, source.ID)
	assert(MetadataRefreshSummary{Configured: 1, Fresh: 1})
	before := requests.Load()
	var readers sync.WaitGroup
	for range 8 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for range 100 {
				manager.RefreshSummary()
			}
		}()
	}
	for range 10 {
		manager.fetchOne(context.Background(), source.ID)
	}
	readers.Wait()
	if got := requests.Load(); got != before+10 {
		t.Fatalf("summary unexpectedly fetched metadata: requests = %d, want %d", got, before+10)
	}
	if err := manager.Configure(nil); err != nil {
		t.Fatal(err)
	}
	assert(MetadataRefreshSummary{})
	if err := manager.Configure([]MetadataSource{source}); err != nil {
		t.Fatal(err)
	}
	assert(MetadataRefreshSummary{Configured: 1, Pending: 1})
}

func TestMetadataSchedulerNotifiesAtExpiryBeforeNextRefresh(t *testing.T) {
	manager := NewMetadataManager(nil)
	manager.values["company"] = MetadataObservation{FreshUntil: time.Now().Add(50 * time.Millisecond)}
	manager.next["company"] = time.Now().Add(time.Hour)
	changed := make(chan struct{}, 1)
	manager.onChange = func() { changed <- struct{}{} }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.schedule(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("metadata expiry did not notify before the next refresh")
	}
}

type staticResolver []net.IPAddr

func (r staticResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	return []net.IPAddr(r), nil
}

type resolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (f resolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return f(ctx, host)
}

func TestMetadataFetcherPinsAndRevalidatesSanitizedMetadata(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == `"provider-v1"` {
			w.Header().Set("ETag", `"provider-v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"provider-v1"`)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                serverIssuer(r),
			"authorization_endpoint":                serverIssuer(r) + "/authorize",
			"token_endpoint":                        serverIssuer(r) + "/token",
			"device_authorization_endpoint":         serverIssuer(r) + "/device",
			"jwks_uri":                              serverIssuer(r) + "/keys",
			"grant_types_supported":                 []string{"urn:ietf:params:oauth:grant-type:device_code", "authorization_code"},
			"response_types_supported":              []string{"code"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"code_challenge_methods_supported":      []string{"S256"},
			"private_key":                           "must-not-be-published",
		})
	}))
	defer server.Close()
	source := localMetadataSource(server.URL)
	source.DiscoveryURI = server.URL + "/.well-known/openid-configuration"

	fetcher := NewMetadataFetcher()
	first, err := fetcher.Fetch(context.Background(), source, MetadataObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Metadata.Issuer != source.IssuerURI || first.ETag != `"provider-v1"` || !first.FreshUntil.After(time.Now()) {
		t.Fatalf("unexpected pinned observation: %#v", first)
	}
	serialized, err := json.Marshal(first.Metadata)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(serialized), "private_key") || strings.Contains(string(serialized), "must-not-be-published") {
		t.Fatalf("unrecognized upstream fields escaped the allowlist: %s", serialized)
	}
	before := first.FreshUntil
	second, err := fetcher.Fetch(context.Background(), source, first)
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || !second.FreshUntil.After(before) || second.Metadata.Issuer != source.IssuerURI {
		t.Fatalf("conditional refresh did not recover the pinned observation: %#v", second)
	}
	notModified := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	}))
	defer notModified.Close()
	unbound := source
	unbound.DiscoveryURI = notModified.URL + "/discovery"
	if _, err := fetcher.Fetch(context.Background(), unbound, MetadataObservation{}); err == nil {
		t.Fatal("unbound 304 response accepted")
	}
}

func TestMetadataFetcherRevalidatesEndpointDNSOn304(t *testing.T) {
	var endpointLookups atomic.Int32
	var conditionalRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			conditionalRequests.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"provider-v1"`)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":         serverIssuer(r),
			"token_endpoint": "https://idp.example.test/token",
		})
	}))
	defer server.Close()
	source := localMetadataSource(server.URL)
	source.DiscoveryURI = server.URL + "/discovery"
	source.ApprovedHosts = append(source.ApprovedHosts, "idp.example.test")
	fetcher := NewMetadataFetcher()
	fetcher.resolver = resolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != "idp.example.test" {
			return nil, fmt.Errorf("unexpected lookup host %q", host)
		}
		if endpointLookups.Add(1) == 1 {
			return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	})
	first, err := fetcher.Fetch(context.Background(), source, MetadataObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fetcher.Fetch(context.Background(), source, first); err == nil {
		t.Fatal("304 renewed metadata after an endpoint hostname rebound to a private address")
	}
	if endpointLookups.Load() != 2 {
		t.Fatalf("cached endpoint was resolved %d times, want one check per fetch", endpointLookups.Load())
	}
	if conditionalRequests.Load() != 1 {
		t.Fatalf("conditional requests = %d, want 1", conditionalRequests.Load())
	}
}

func TestMetadataFetcherRejectsIssuerMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"issuer":"https://other.example"}`)
	}))
	defer server.Close()
	if _, err := NewMetadataFetcher().Fetch(context.Background(), localMetadataSource(server.URL), MetadataObservation{}); err == nil {
		t.Fatal("metadata with a different issuer was accepted")
	}
}

func TestMetadataFetcherDialsOnlyResolvedAddress(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer server.Close()
	source := localMetadataSource(strings.Replace(server.URL, "127.0.0.1", "localhost", 1))
	source.ApprovedHosts = []string{"localhost"}
	fetcher := NewMetadataFetcher()
	fetcher.resolver = staticResolver{{IP: net.ParseIP("127.0.0.2")}}
	if _, err := fetcher.Fetch(context.Background(), source, MetadataObservation{}); err == nil {
		t.Fatal("fetch connected despite the approved address not serving the provider")
	}
	if requests.Load() != 0 {
		t.Fatal("fetch fell back to resolving the hostname while dialing")
	}
}

func serverIssuer(r *http.Request) string {
	return "http://" + r.Host
}

func localMetadataSource(issuer string) MetadataSource {
	return MetadataSource{
		ID: "company", DiscoveryURI: issuer, IssuerURI: issuer, ExpectedAudience: "gitstore-api",
		ApprovedHosts: []string{"127.0.0.1"}, AllowLocalHTTP: true,
	}
}

func TestMetadataFetcherRejectsUnsafeNetworkBehavior(t *testing.T) {
	t.Run("redirect", func(t *testing.T) {
		redirected := atomic.Bool{}
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			redirected.Store(true)
			_, _ = w.Write([]byte(`{}`))
		}))
		defer target.Close()
		sourceServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		defer sourceServer.Close()
		source := localMetadataSource(sourceServer.URL)
		source.DiscoveryURI = sourceServer.URL + "/discovery"
		_, err := NewMetadataFetcher().Fetch(context.Background(), source, MetadataObservation{})
		if err == nil || redirected.Load() {
			t.Fatalf("redirect followed or accepted: err=%v targetHit=%t", err, redirected.Load())
		}
	})

	t.Run("oversized response", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"issuer":"`+strings.Repeat("x", metadataMaxBody+1)+`"}`)
		}))
		defer server.Close()
		source := localMetadataSource(server.URL)
		source.DiscoveryURI = server.URL + "/discovery"
		fetcher := NewMetadataFetcher()
		fetcher.maxBody = 128
		if _, err := fetcher.Fetch(context.Background(), source, MetadataObservation{}); err == nil {
			t.Fatal("oversized body accepted")
		}
	})

	t.Run("timeout", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(150 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{}`)
		}))
		defer server.Close()
		source := localMetadataSource(server.URL)
		source.DiscoveryURI = server.URL + "/discovery"
		fetcher := NewMetadataFetcher()
		fetcher.timeout = 20 * time.Millisecond
		if _, err := fetcher.Fetch(context.Background(), source, MetadataObservation{}); err == nil {
			t.Fatal("slow metadata server exceeded its deadline")
		}
	})

	t.Run("private DNS answer", func(t *testing.T) {
		fetcher := NewMetadataFetcher()
		fetcher.resolver = staticResolver{
			{IP: net.ParseIP("8.8.8.8")},
			{IP: net.ParseIP("127.0.0.1")},
		}
		if _, err := fetcher.resolve(context.Background(), "idp.example.test", false); err == nil {
			t.Fatal("mixed public and private DNS answer accepted")
		}
	})

	t.Run("local exception does not permit rebinding", func(t *testing.T) {
		fetcher := NewMetadataFetcher()
		fetcher.resolver = staticResolver{{IP: net.ParseIP("127.0.0.1")}}
		if _, err := fetcher.resolve(context.Background(), "idp.example.test", true); err == nil {
			t.Fatal("non-local hostname resolving to loopback accepted with local exception")
		}
		if _, err := fetcher.resolve(context.Background(), "LOCALHOST.", true); err != nil {
			t.Fatalf("explicit localhost rejected with local exception: %v", err)
		}
		if _, err := fetcher.resolve(context.Background(), "localhost", false); err == nil {
			t.Fatal("localhost accepted without local exception")
		}
	})

	t.Run("local exception is explicit", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		defer server.Close()
		source := localMetadataSource(server.URL)
		source.AllowLocalHTTP = false
		if _, err := NewMetadataFetcher().Fetch(context.Background(), source, MetadataObservation{}); err == nil {
			t.Fatal("local HTTP destination accepted without the development exception")
		}
	})
}

func TestMetadataManagerBoundsWorkersQueueAndCancels(t *testing.T) {
	var active, maxActive atomic.Int32
	entered := make(chan struct{}, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		for {
			observed := maxActive.Load()
			if current <= observed || maxActive.CompareAndSwap(observed, current) {
				break
			}
		}
		entered <- struct{}{}
		<-r.Context().Done()
		active.Add(-1)
	}))
	defer server.Close()
	manager := NewMetadataManager(NewMetadataFetcher())
	sources := make([]MetadataSource, 16)
	for i := range sources {
		sources[i] = localMetadataSource(server.URL)
		sources[i].ID = fmt.Sprintf("provider-%02d", i)
		sources[i].DiscoveryURI = server.URL + "/discovery"
	}
	if err := manager.Configure(sources); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager.Start(ctx, nil)
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			cancel()
			manager.Close()
			t.Fatal("metadata worker did not start")
		}
	}
	time.Sleep(20 * time.Millisecond)
	if maxActive.Load() > 2 || len(manager.jobs) > 16 {
		cancel()
		manager.Close()
		t.Fatalf("metadata bounds exceeded: concurrent=%d queued=%d", maxActive.Load(), len(manager.jobs))
	}
	cancel()
	manager.Close()
	deadline := time.Now().Add(time.Second)
	for active.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if active.Load() != 0 {
		t.Fatalf("metadata requests remained active after cancellation: %d", active.Load())
	}
}

func TestMetadataManagerDeduplicatesQueuedAndInflightRefreshes(t *testing.T) {
	entered := make(chan struct{}, 1)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		entered <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	manager := NewMetadataManager(NewMetadataFetcher())
	source := localMetadataSource(server.URL)
	if err := manager.Configure([]MetadataSource{source}); err != nil {
		t.Fatal(err)
	}
	manager.enqueueDue(time.Now().Add(time.Minute))
	manager.enqueueDue(time.Now().Add(time.Minute))
	if got := len(manager.jobs); got != 1 {
		t.Fatalf("queued refreshes = %d, want 1", got)
	}
	manager.Start(context.Background(), nil)
	defer manager.Close()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("metadata fetch did not start")
	}
	for range 10 {
		manager.enqueueDue(time.Now().Add(time.Minute))
	}
	if got := len(manager.jobs); got != 0 || requests.Load() != 1 {
		t.Fatalf("duplicate inflight refresh: queued=%d requests=%d", got, requests.Load())
	}
}

func TestMetadataRetryScheduleIsBounded(t *testing.T) {
	want := []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, metadataRetryMax}
	for i, delay := range want {
		if got := retryDelay(i + 1); got != delay {
			t.Errorf("retry %d = %s, want %s", i+1, got, delay)
		}
	}
	for _, failures := range []int{5, 6, 100} {
		if got := retryDelay(failures); got != metadataRetryMax {
			t.Errorf("retry %d = %s, want %s", failures, got, metadataRetryMax)
		}
	}
}
