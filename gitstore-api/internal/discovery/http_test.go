// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testConfig() Config {
	return Config{
		Enabled: true, ProfileID: "test", Disclosure: Disclosure{Admin: "https://example.test/admin/graphql"},
		Endpoints:      []Endpoint{{ID: "admin", Role: RoleAdmin, Protocol: "graphql-over-http", URI: "https://example.test/admin/graphql", Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent", Credentials: []Credential{{ProviderID: "users", Scheme: "basic", Deliveries: []string{"authorization_header"}}}}}},
		Providers:      []Provider{{ID: "users", Kind: "simple", DisplayName: "Users", Login: &PasswordLogin{Method: "password", EndpointID: "admin", Operation: "login"}}},
		AllowedOrigins: []string{"https://client.test"},
	}
}

func request(h *Handler, method string, headers map[string]string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://server/.well-known/gitstore", nil)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestPublicationRevisionTracksCurrentSnapshot(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	config.Providers[0].MetadataFreshUntil = time.Now().Add(time.Minute)
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	response := request(handler, http.MethodGet, nil)
	revision, ok := handler.PublicationRevision()
	if !ok || `"`+revision+`"` != response.Header().Get("ETag") {
		t.Fatalf("revision %q, available %t, ETag %q", revision, ok, response.Header().Get("ETag"))
	}
	if _, ok := handler.publicationRevisionAt(func() time.Time { return config.Providers[0].MetadataFreshUntil }); ok {
		t.Fatal("expired metadata reported a stale publication revision")
	}
	config.Enabled = false
	if err := handler.Update(config); err != nil {
		t.Fatal(err)
	}
	if _, ok := handler.PublicationRevision(); ok {
		t.Fatal("withdrawn publication retained a revision")
	}
	config.Enabled = true
	config.ProfileID = ""
	if err := handler.Update(config); err == nil {
		t.Fatal("invalid configuration was accepted")
	}
	if _, ok := handler.PublicationRevision(); ok {
		t.Fatal("invalid publication retained a revision")
	}
}

func TestPublicationRevisionChecksExpiryAfterAcquiringSnapshotLock(t *testing.T) {
	config := testOIDCDiscoveryConfig()
	config.Providers[0].MetadataFreshUntil = time.Now().Add(time.Minute)
	handler, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	handler.updateMu.Lock()
	clockCalled := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		_, ok := handler.publicationRevisionAt(func() time.Time {
			close(clockCalled)
			return config.Providers[0].MetadataFreshUntil
		})
		done <- ok
	}()
	select {
	case <-clockCalled:
		handler.updateMu.Unlock()
		t.Fatal("snapshot time was sampled before the lock was acquired")
	case <-time.After(30 * time.Millisecond):
	}
	handler.updateMu.Unlock()
	if <-done {
		t.Fatal("expired metadata reported a stale publication revision")
	}
}

func TestHTTPAndSnapshot(t *testing.T) {
	c := testConfig()
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	first := request(h, "GET", map[string]string{"Origin": "https://client.test", "Authorization": "secret", "Cookie": "session=private", "X-Forwarded-Host": "evil.test"})
	if first.Code != 200 || first.Header().Get("Access-Control-Allow-Origin") != "https://client.test" || first.Header().Get("Set-Cookie") != "" {
		t.Fatalf("unexpected response: %#v", first.Result())
	}
	anonymous := request(h, "GET", map[string]string{"Origin": "https://client.test", "Authorization": "Bearer different", "Cookie": "session=other", "X-Forwarded-Host": "other.test"})
	if anonymous.Body.String() != first.Body.String() || anonymous.Header().Get("ETag") != first.Header().Get("ETag") || anonymous.Header().Get("Vary") != "Origin" {
		t.Fatal("credentials or forwarded headers changed the public representation")
	}
	var doc map[string]any
	if err := json.Unmarshal(first.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(first.Body.String(), "secret") || strings.Contains(first.Body.String(), "evil.test") || doc["revision"] == nil {
		t.Fatalf("invalid projection: %s", first.Body.String())
	}
	revision := doc["revision"].(string)
	delete(doc, "revision")
	canonical, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(canonical)
	if revision != "sha256:"+hex.EncodeToString(digest[:]) || first.Header().Get("ETag") != `"`+revision+`"` {
		t.Fatalf("revision and strong ETag do not identify the canonical document: revision=%q etag=%q", revision, first.Header().Get("ETag"))
	}
	etag := first.Header().Get("ETag")
	if got := request(h, "GET", map[string]string{"If-None-Match": "W/" + etag}); got.Code != 304 || got.Body.Len() != 0 {
		t.Fatalf("conditional: %d %q", got.Code, got.Body.String())
	}
	if got := request(h, "HEAD", nil); got.Code != 200 || got.Body.Len() != 0 || got.Header().Get("ETag") != etag {
		t.Fatal("incorrect HEAD")
	}
	if got := request(h, "OPTIONS", map[string]string{"Origin": "https://client.test"}); got.Code != 204 || got.Header().Get("Access-Control-Allow-Methods") == "" || got.Header().Get("Access-Control-Allow-Credentials") != "" {
		t.Fatal("incorrect preflight")
	}
	if got := request(h, "OPTIONS", map[string]string{"Origin": "https://evil.test"}); got.Code != 204 || got.Header().Get("Access-Control-Allow-Origin") != "" || got.Header().Get("Access-Control-Allow-Methods") != "" {
		t.Fatal("unconfigured origin received preflight permission")
	}
	if got := request(h, "GET", map[string]string{"Origin": "https://evil.test"}); got.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unexpected CORS permission")
	}
	// Input storage is not retained by the published snapshot.
	c.Endpoints[0].URI = "https://evil.test"
	c.Endpoints[0].Authentication.Credentials[0].ProviderID = "mutated"
	if got := request(h, "GET", nil); got.Body.String() != first.Body.String() {
		t.Fatal("snapshot mutated")
	}
	if err := h.Update(c); err == nil {
		t.Fatal("invalid reload accepted")
	}
	if got := request(h, "GET", map[string]string{"If-None-Match": etag}); got.Code != 503 || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("invalid reload served old bytes")
	}
	c.Enabled = false
	if err := h.Update(c); err != nil {
		t.Fatal(err)
	}
	if got := request(h, "GET", nil); got.Code != 404 || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("disabled route")
	}
}

func TestCacheTTLRevalidationAndETagChange(t *testing.T) {
	c := testConfig()
	c.MaxAge = 1
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	first := request(h, http.MethodGet, nil)
	if first.Code != http.StatusOK || first.Header().Get("Cache-Control") != "public,max-age=1,must-revalidate" {
		t.Fatalf("unexpected cache lifetime: %d %q", first.Code, first.Header().Get("Cache-Control"))
	}

	time.Sleep(1100 * time.Millisecond)
	revalidated := request(h, http.MethodGet, map[string]string{"If-None-Match": first.Header().Get("ETag")})
	if revalidated.Code != http.StatusNotModified || revalidated.Body.Len() != 0 {
		t.Fatalf("expired cache did not revalidate: %d %q", revalidated.Code, revalidated.Body.String())
	}

	c.ProfileID = "changed"
	if err := h.Update(c); err != nil {
		t.Fatal(err)
	}
	changed := request(h, http.MethodGet, map[string]string{"If-None-Match": first.Header().Get("ETag")})
	if changed.Code != http.StatusOK || changed.Header().Get("ETag") == first.Header().Get("ETag") {
		t.Fatal("changed public representation returned a stale validator")
	}
}

func TestConcurrentWithdrawalCannotBeOverwrittenByEarlierUpdate(t *testing.T) {
	h, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}

	buildStarted := make(chan struct{})
	continueBuild := make(chan struct{})
	updateDone := make(chan error, 1)
	go func() {
		updateDone <- h.updateWithBuilder(testConfig(), func(c Config) (*snapshot, error) {
			close(buildStarted)
			<-continueBuild
			return buildSnapshot(c)
		})
	}()
	<-buildStarted

	withdrawBuildStarted := make(chan struct{})
	withdrawDone := make(chan error, 1)
	go func() {
		withdrawDone <- h.updateWithBuilder(Config{Enabled: false}, func(c Config) (*snapshot, error) {
			close(withdrawBuildStarted)
			return buildSnapshot(c)
		})
	}()

	select {
	case <-withdrawBuildStarted:
		close(continueBuild)
		<-updateDone
		<-withdrawDone
		t.Fatal("withdrawal started building before the earlier update completed")
	case <-time.After(10 * time.Millisecond):
	}

	close(continueBuild)
	if err := <-updateDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-withdrawBuildStarted:
	case <-time.After(time.Second):
		t.Fatal("withdrawal did not resume after the earlier update")
	}
	if err := <-withdrawDone; err != nil {
		t.Fatal(err)
	}
	if got := request(h, http.MethodGet, nil); got.Code != http.StatusNotFound {
		t.Fatalf("withdrawn snapshot was republished: status=%d body=%q", got.Code, got.Body.String())
	}
}

func TestCacheTTLBounds(t *testing.T) {
	for _, maxAge := range []int{-1, 61} {
		c := testConfig()
		c.MaxAge = maxAge
		if _, err := New(c); err == nil {
			t.Errorf("invalid max-age %d was accepted", maxAge)
		}
	}
}

func TestExpiredMetadataRefreshIsAdmittedAndOnlyRebuiltOnce(t *testing.T) {
	c := testOIDCDiscoveryConfig()
	c.Providers[0].MetadataFreshUntil = time.Now().Add(300 * time.Millisecond)
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	before := h.current.Load()
	h.mu.Lock()
	h.maxConcurrent = 1
	h.mu.Unlock()
	if !h.admit() {
		t.Fatal("failed to hold the only admission slot")
	}
	if got := request(h, http.MethodGet, nil); got.Code != http.StatusTooManyRequests {
		t.Fatalf("request bypassed admission: %d", got.Code)
	}
	if got := h.current.Load(); got != before {
		t.Fatal("rejected request rebuilt expired metadata before admission")
	}
	h.release()

	time.Sleep(time.Until(c.Providers[0].MetadataFreshUntil) + 10*time.Millisecond)
	if got := request(h, http.MethodGet, nil); got.Code != http.StatusOK {
		t.Fatalf("admitted request failed: %d", got.Code)
	}
	rebuilt := h.current.Load()
	if rebuilt == before || !rebuilt.metadataExpiry.IsZero() {
		t.Fatal("expired metadata was not marked as processed after one rebuild")
	}
	if got := request(h, http.MethodGet, nil); got.Code != http.StatusOK || h.current.Load() != rebuilt {
		t.Fatal("subsequent request rebuilt an already-expired snapshot")
	}
}

func TestMetadataExpiryUsesOneSelectionInstantForResponse(t *testing.T) {
	for _, tc := range []struct {
		name        string
		method      string
		conditional bool
	}{
		{"GET", http.MethodGet, false},
		{"conditional GET", http.MethodGet, true},
		{"conditional HEAD", http.MethodHead, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testOIDCDiscoveryConfig()
			expiry := time.Now().Add(time.Minute)
			c.Providers[0].MetadataFreshUntil = expiry
			h, err := New(c)
			if err != nil {
				t.Fatal(err)
			}
			old := h.current.Load()

			calls := 0
			now := func() time.Time {
				calls++
				if calls > 1 {
					return expiry
				}
				return expiry.Add(-time.Nanosecond)
			}
			r := httptest.NewRequest(tc.method, "http://server/.well-known/gitstore", nil)
			if tc.conditional {
				r.Header.Set("If-None-Match", old.etag)
			}
			w := httptest.NewRecorder()
			h.serveHTTP(w, r, now)
			want := http.StatusOK
			if tc.conditional {
				want = http.StatusNotModified
			}
			if w.Code != want || w.Header().Get("ETag") != old.etag {
				t.Fatalf("response crossed its selection boundary: status=%d etag=%q", w.Code, w.Header().Get("ETag"))
			}
			if calls != 1 || w.Header().Get("Cache-Control") != "public,max-age=0,must-revalidate" {
				t.Fatalf("selection and cache lifetime used different instants: calls=%d cache=%q", calls, w.Header().Get("Cache-Control"))
			}
			if tc.method == http.MethodHead && w.Body.Len() != 0 {
				t.Fatalf("HEAD returned a body: %s", w.Body.String())
			}

			r = httptest.NewRequest(tc.method, "http://server/.well-known/gitstore", nil)
			if tc.conditional {
				r.Header.Set("If-None-Match", old.etag)
			}
			w = httptest.NewRecorder()
			h.serveHTTP(w, r, func() time.Time { return expiry })
			if w.Code != http.StatusOK || w.Header().Get("ETag") == old.etag {
				t.Fatalf("expired snapshot was reused after the boundary: status=%d etag=%q", w.Code, w.Header().Get("ETag"))
			}
			if tc.method == http.MethodGet && !strings.Contains(w.Body.String(), `"metadataState":"unavailable"`) {
				t.Fatalf("expired metadata remained available: %s", w.Body.String())
			}
		})
	}
}

func TestResponseCacheLifetimeUsesRemainingMetadataValidity(t *testing.T) {
	c := testOIDCDiscoveryConfig()
	c.Providers[0].MetadataFreshUntil = time.Now().Add(1900 * time.Millisecond)
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	h.serveHTTP(response, httptest.NewRequest(http.MethodGet, "http://server/.well-known/gitstore", nil),
		func() time.Time { return c.Providers[0].MetadataFreshUntil.Add(-900 * time.Millisecond) })
	if response.Code != http.StatusOK || response.Header().Get("Cache-Control") != "public,max-age=0,must-revalidate" {
		t.Fatalf("cache lifetime exceeded remaining metadata validity: %d %q", response.Code, response.Header().Get("Cache-Control"))
	}
}

func TestDisclosureAndBindings(t *testing.T) {
	c := testConfig()
	c.Disclosure.Admin = ""
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	body := request(h, http.MethodGet, nil).Body.String()
	if strings.Contains(body, "example.test") || strings.Contains(body, `"login"`) || strings.Contains(body, `"endpointId"`) {
		t.Fatalf("undisclosed endpoint leaked: %s", body)
	}
	for _, bad := range []func(*Config){
		func(c *Config) { c.Endpoints[0].Authentication.Credentials[0].Deliveries = []string{"COOKIE"} },
		func(c *Config) { c.Endpoints[0].Authentication.Credentials[0].ProviderID = "unknown" },
		func(c *Config) {
			c.Endpoints[0].Authentication.Credentials = append(c.Endpoints[0].Authentication.Credentials, c.Endpoints[0].Authentication.Credentials[0])
		},
		func(c *Config) { c.Endpoints = append(c.Endpoints, c.Endpoints[0]) },
		func(c *Config) { c.RequiredFeatures = []string{"admin.self-access-review@1"} },
		func(c *Config) {
			c.Features = []string{"admin.self-access-review@1"}
			c.RequiredFeatures = c.Features
		},
		func(c *Config) { c.Endpoints[0].URI = "https://user:pass@example.test/admin/graphql" },
	} {
		c := testConfig()
		bad(&c)
		if _, err := New(c); err == nil {
			t.Fatalf("invalid configuration accepted: %+v", c)
		}
	}
}

func TestGitDisclosureCannotAliasUndisclosedAdminEndpoint(t *testing.T) {
	c := testConfig()
	adminURL := c.Endpoints[0].URI
	c.Disclosure.Admin = ""
	c.Disclosure.Git = adminURL
	c.Endpoints = append(c.Endpoints, Endpoint{
		ID: "git", Role: RoleGit, Protocol: "git-smart-http",
		URITemplate: adminURL + "/{namespace}/{repository}",
		Variables:   []string{"namespace", "repository"},
		Authentication: EndpointAuthentication{
			AnonymousAccess: "operation_dependent",
		},
	})
	if _, err := New(c); err == nil {
		t.Fatal("git endpoint aliasing undisclosed admin endpoint accepted")
	}
}

func TestCredentialIdentitySetHasCanonicalOrder(t *testing.T) {
	c := testConfig()
	first := c.Endpoints[0].Authentication.Credentials[0]
	second := Credential{ProviderID: "users", Scheme: "bearer", Deliveries: []string{"authorization_header"}}
	c.Endpoints[0].Authentication.Credentials = []Credential{first, second}
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	initial := request(h, http.MethodGet, nil)

	c.Endpoints[0].Authentication.Credentials = []Credential{second, first}
	if err := h.Update(c); err != nil {
		t.Fatal(err)
	}
	if next := request(h, http.MethodGet, nil); next.Header().Get("ETag") != initial.Header().Get("ETag") || next.Body.String() != initial.Body.String() {
		t.Fatal("equivalent credential identity sets are not canonical")
	}
}

func TestFeatureFloorAndCanonicalRevision(t *testing.T) {
	c := testConfig()
	c.Features = []string{"discovery@1"}
	c.RequiredFeatures = []string{"discovery@1"}
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	first := request(h, "GET", nil)
	if err := h.Update(c); err != nil {
		t.Fatal(err)
	}
	if next := request(h, "GET", nil); next.Header().Get("ETag") != first.Header().Get("ETag") || next.Body.String() != first.Body.String() {
		t.Fatal("equivalent snapshots are not canonical")
	}
	c.ProfileID = "changed"
	if err := h.Update(c); err != nil {
		t.Fatal(err)
	}
	if next := request(h, "GET", map[string]string{"If-None-Match": first.Header().Get("ETag")}); next.Code != 200 || next.Header().Get("ETag") == first.Header().Get("ETag") {
		t.Fatal("changed snapshot returned stale validator")
	}
}

func TestSelfReviewFeatureFloorRequiresItsProviderDescriptor(t *testing.T) {
	c := testConfig()
	c.Features = []string{"discovery@1", "admin.self-access-review@1"}
	c.RequiredFeatures = []string{"admin.self-access-review@1"}
	c.SelfAccessReview = &SelfAccessReview{
		Feature: "admin.self-access-review@1",
		SupportedChecks: []SelfAccessReviewCheck{{
			Action: "product.list", Selector: "in_namespace",
		}},
	}
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if response := request(h, http.MethodGet, nil); response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"selfAccessReview"`) ||
		!strings.Contains(response.Body.String(), `"action":"product.list"`) ||
		!strings.Contains(response.Body.String(), `"selector":"in_namespace"`) {
		t.Fatalf("self-review capability was not published: %s", response.Body.String())
	}

	for _, invalid := range []func(*Config){
		func(c *Config) { c.SelfAccessReview = nil },
		func(c *Config) { c.RequiredFeatures = nil },
		func(c *Config) { c.SelfAccessReview.Feature = "other@1" },
		func(c *Config) { c.SelfAccessReview.SupportedChecks[0].Selector = "unknown" },
		func(c *Config) { c.SelfAccessReview.SupportedChecks[0].Selector = "inNamespace" },
		func(c *Config) { c.SelfAccessReview.SupportedChecks[0].Selector = "namespacePath" },
		func(c *Config) { c.SelfAccessReview.SupportedChecks[0].Selector = "IN_NAMESPACE" },
	} {
		candidate := cloneConfig(c)
		invalid(&candidate)
		if _, err := New(candidate); err == nil {
			t.Fatal("invalid self-review feature descriptor was accepted")
		}
	}
}

func TestAggregateAdmissionAndConcurrency(t *testing.T) {
	c := testConfig()
	c.Burst = 2
	c.RatePerSecond = 0.001
	c.MaxConcurrent = 1
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}

	if !h.admit() {
		t.Fatal("first admission rejected")
	}
	if got := request(h, "GET", nil); got.Code != 429 || got.Header().Get("Retry-After") != "1" {
		t.Fatal("concurrency limit not enforced")
	}
	h.release()
	remoteRequest := func(remote string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil)
		r.RemoteAddr = remote + ":1234"
		r.Header.Set("X-Forwarded-For", remote)
		r.Header.Set("Authorization", "Bearer "+remote)
		r.Header.Set("Cookie", "session="+remote)
		response := httptest.NewRecorder()
		h.ServeHTTP(response, r)
		return response
	}
	if got := remoteRequest("1.1.1.1"); got.Code != 200 {
		t.Fatal("second token rejected")
	}
	if got := remoteRequest("2.2.2.2"); got.Code != 429 || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("aggregate limit bypassed")
	}
}

func TestAggregateAdmissionMiddleware(t *testing.T) {
	c := testConfig()
	c.Burst = 1
	c.RatePerSecond = 0.001
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}

	called := 0
	pending := h.AdmissionHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called++
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	first := httptest.NewRecorder()
	pending.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/", nil))
	second := httptest.NewRecorder()
	pending.ServeHTTP(second, httptest.NewRequest(http.MethodGet, "/", nil))

	if first.Code != http.StatusServiceUnavailable || second.Code != http.StatusTooManyRequests || called != 1 {
		t.Fatalf("aggregate admission was bypassed: first=%d second=%d called=%d", first.Code, second.Code, called)
	}
}

func TestProtocolAliasesAndGitTemplate(t *testing.T) {
	c := testConfig()
	c.Disclosure.Git = "https://example.test/platform/git"
	c.Endpoints = append(c.Endpoints,
		Endpoint{ID: "ws", Role: RoleAdmin, Protocol: "graphql-transport-ws", URI: "wss://example.test/admin/graphql", Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent", Credentials: []Credential{{ProviderID: "users", Scheme: "bearer", Deliveries: []string{"connection_init_authorization"}}}}},
		Endpoint{ID: "git", Role: RoleGit, Protocol: "git-smart-http", URITemplate: "https://example.test/platform/git/{namespace}/{repository}", Variables: []string{"namespace", "repository"}, Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent"}},
		Endpoint{ID: "admin-alias", Role: RoleAdmin, Protocol: "graphql-over-http", URI: c.Disclosure.Admin, Authentication: EndpointAuthentication{AnonymousAccess: "operation_dependent"}},
	)
	h, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	if body := request(h, "GET", nil).Body.String(); !strings.Contains(body, "wss://example.test") || !strings.Contains(body, "{namespace}/{repository}") {
		t.Fatal("configured protocols missing")
	}
	c.Disclosure.Admin = ""
	if err := h.Update(c); err != nil {
		t.Fatal(err)
	}
	if body := request(h, "GET", nil).Body.String(); strings.Contains(body, "/admin/graphql") || strings.Contains(body, `"login"`) || !strings.Contains(body, `"git"`) {
		t.Fatalf("incorrect alias disclosure: %s", body)
	}
	c.Endpoints[2].URITemplate = "https://example.test/platform/git/{namespace}/{repository}/{other}"
	if err := h.Update(c); err == nil {
		t.Fatal("ambiguous template accepted")
	}
}

type blockingResponseWriter struct {
	header    http.Header
	started   chan struct{}
	release   chan struct{}
	status    int
	blockBody bool
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }

func (w *blockingResponseWriter) WriteHeader(status int) {
	w.status = status
	if !w.blockBody {
		close(w.started)
		<-w.release
	}
}

func (w *blockingResponseWriter) Write(body []byte) (int, error) {
	if w.blockBody {
		close(w.started)
		<-w.release
	}
	return len(body), nil
}

func TestWithdrawalWaitsForInFlightResponse(t *testing.T) {
	for _, conditional := range []bool{false, true} {
		t.Run(fmt.Sprintf("conditional=%t", conditional), func(t *testing.T) {
			h, err := New(testConfig())
			if err != nil {
				t.Fatal(err)
			}
			etag := request(h, http.MethodGet, nil).Header().Get("ETag")
			writer := &blockingResponseWriter{header: make(http.Header), started: make(chan struct{}), release: make(chan struct{}), blockBody: !conditional}
			req := httptest.NewRequest(http.MethodGet, "/.well-known/gitstore", nil)
			if conditional {
				req.Header.Set("If-None-Match", etag)
			}
			served := make(chan struct{})
			go func() {
				h.ServeHTTP(writer, req)
				close(served)
			}()
			<-writer.started

			withdrawn := make(chan error, 1)
			go func() { withdrawn <- h.Update(Config{Enabled: false}) }()
			select {
			case err := <-withdrawn:
				t.Fatalf("withdrawal completed before the in-flight response: %v", err)
			case <-time.After(20 * time.Millisecond):
			}

			close(writer.release)
			<-served
			wantStatus := http.StatusOK
			if conditional {
				wantStatus = http.StatusNotModified
			}
			if writer.status != wantStatus {
				t.Fatalf("response status: got %d, want %d", writer.status, wantStatus)
			}
			if err := <-withdrawn; err != nil {
				t.Fatal(err)
			}
			if got := request(h, http.MethodGet, map[string]string{"If-None-Match": etag}); got.Code != http.StatusNotFound || got.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("withdrawn discovery remained available: %d %q", got.Code, got.Header().Get("Cache-Control"))
			}
		})
	}
}
