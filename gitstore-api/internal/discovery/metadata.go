// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	metadataTimeout   = 3 * time.Second
	metadataMaxBody   = 256 << 10
	metadataValidity  = 15 * time.Minute
	metadataRefresh   = 5 * time.Minute
	metadataMaxJitter = 30 * time.Second
	metadataRetryMax  = 30 * time.Second
)

type ipResolver interface {
	LookupIPAddr(context.Context, string) ([]net.IPAddr, error)
}

type MetadataFetcher struct {
	resolver ipResolver
	now      func() time.Time
	timeout  time.Duration
	maxBody  int64
}

func NewMetadataFetcher() *MetadataFetcher {
	return &MetadataFetcher{resolver: net.DefaultResolver, now: time.Now, timeout: metadataTimeout, maxBody: metadataMaxBody}
}

type MetadataObservation struct {
	Metadata     *OIDCMetadata
	FreshUntil   time.Time
	ETag         string
	LastModified string
}

func (f *MetadataFetcher) Fetch(ctx context.Context, source MetadataSource, previous MetadataObservation) (MetadataObservation, error) {
	discoveryURI, err := validateMetadataURI(source.DiscoveryURI, source)
	if err != nil {
		return MetadataObservation{}, err
	}
	if source.IssuerURI == "" {
		return MetadataObservation{}, errors.New("OIDC issuer URI pin is required")
	}
	if _, err := validateMetadataURI(source.IssuerURI, source); err != nil {
		return MetadataObservation{}, errors.New("invalid pinned OIDC issuer URI")
	}
	timeout := f.timeout
	if timeout <= 0 || timeout > metadataTimeout {
		timeout = metadataTimeout
	}
	requestCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ips, err := f.resolve(requestCtx, discoveryURI.Hostname(), source.AllowLocalHTTP)
	if err != nil {
		return MetadataObservation{}, err
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		DisableCompression:    true,
		TLSHandshakeTimeout:   timeout / 2,
		ResponseHeaderTimeout: timeout / 2,
		DialContext: func(dialCtx context.Context, network, address string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(address)
			if splitErr != nil || !sameHost(host, discoveryURI.Hostname()) {
				return nil, errors.New("metadata dial destination changed")
			}
			dialer := net.Dialer{Timeout: timeout}
			var lastErr error
			for _, ip := range ips {
				connection, dialErr := dialer.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return connection, nil
				}
				lastErr = dialErr
			}
			if lastErr == nil {
				lastErr = errors.New("metadata URI host has no approved address")
			}
			return nil, lastErr
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, discoveryURI.String(), nil)
	if err != nil {
		return MetadataObservation{}, errors.New("invalid OIDC discovery request")
	}
	request.Header.Set("Accept", "application/json")
	if previous.Metadata != nil && previous.Metadata.Issuer == source.IssuerURI {
		if previous.ETag != "" {
			request.Header.Set("If-None-Match", previous.ETag)
		}
		if previous.LastModified != "" {
			request.Header.Set("If-Modified-Since", previous.LastModified)
		}
	}
	response, err := client.Do(request)
	if err != nil {
		return MetadataObservation{}, fmt.Errorf("OIDC discovery request failed: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified {
		if previous.Metadata == nil || previous.Metadata.Issuer != source.IssuerURI {
			return MetadataObservation{}, errors.New("OIDC discovery returned an unbound 304 response")
		}
		if err := f.validateMetadataEndpoints(requestCtx, source, previous.Metadata); err != nil {
			return MetadataObservation{}, err
		}
		previous.FreshUntil = f.now().Add(metadataValidity)
		if response.Header.Get("ETag") != "" {
			previous.ETag = response.Header.Get("ETag")
		}
		if response.Header.Get("Last-Modified") != "" {
			previous.LastModified = response.Header.Get("Last-Modified")
		}
		return previous, nil
	}
	if response.StatusCode != http.StatusOK {
		return MetadataObservation{}, fmt.Errorf("OIDC discovery returned HTTP %d", response.StatusCode)
	}
	contentType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		return MetadataObservation{}, errors.New("OIDC discovery response is not JSON")
	}
	maxBody := f.maxBody
	if maxBody <= 0 || maxBody > metadataMaxBody {
		maxBody = metadataMaxBody
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil || int64(len(body)) > maxBody {
		return MetadataObservation{}, errors.New("OIDC discovery response exceeds its size limit")
	}
	metadata, err := decodeOIDCMetadata(body)
	if err != nil {
		return MetadataObservation{}, err
	}
	if metadata.Issuer != source.IssuerURI {
		return MetadataObservation{}, errors.New("OIDC discovery issuer did not match its pin")
	}
	if err := f.validateMetadataEndpoints(requestCtx, source, metadata); err != nil {
		return MetadataObservation{}, err
	}
	return MetadataObservation{
		Metadata: metadata, FreshUntil: f.now().Add(metadataValidity),
		ETag: response.Header.Get("ETag"), LastModified: response.Header.Get("Last-Modified"),
	}, nil
}

func (f *MetadataFetcher) validateMetadataEndpoints(ctx context.Context, source MetadataSource, metadata *OIDCMetadata) error {
	for _, endpoint := range []string{
		metadata.AuthorizationEndpoint, metadata.TokenEndpoint, metadata.DeviceAuthorizationEndpoint, metadata.JWKSURI,
	} {
		if endpoint == "" {
			continue
		}
		parsed, err := validateMetadataURI(endpoint, source)
		if err != nil {
			return errors.New("OIDC discovery contains an unapproved endpoint")
		}
		if _, err := f.resolve(ctx, parsed.Hostname(), source.AllowLocalHTTP); err != nil {
			return errors.New("OIDC discovery endpoint has an unapproved destination")
		}
	}
	return nil
}

func decodeOIDCMetadata(body []byte) (*OIDCMetadata, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errors.New("OIDC discovery response is invalid JSON")
	}
	if len(raw) > 128 {
		return nil, errors.New("OIDC discovery response has too many fields")
	}
	metadata := &OIDCMetadata{}
	fields := map[string]any{
		"issuer": &metadata.Issuer, "authorization_endpoint": &metadata.AuthorizationEndpoint,
		"token_endpoint": &metadata.TokenEndpoint, "device_authorization_endpoint": &metadata.DeviceAuthorizationEndpoint,
		"jwks_uri": &metadata.JWKSURI, "grant_types_supported": &metadata.GrantTypesSupported,
		"response_types_supported": &metadata.ResponseTypesSupported, "scopes_supported": &metadata.ScopesSupported,
		"token_endpoint_auth_methods_supported": &metadata.TokenEndpointAuthMethodsSupported,
		"code_challenge_methods_supported":      &metadata.CodeChallengeMethodsSupported,
	}
	for key, destination := range fields {
		value, ok := raw[key]
		if !ok {
			continue
		}
		if err := json.Unmarshal(value, destination); err != nil {
			return nil, fmt.Errorf("OIDC discovery field %s has an invalid type", key)
		}
	}
	if metadata.Issuer == "" || len(metadata.Issuer) > 2048 {
		return nil, errors.New("OIDC discovery issuer is missing or oversized")
	}
	for _, values := range [][]string{
		metadata.GrantTypesSupported, metadata.ResponseTypesSupported, metadata.ScopesSupported,
		metadata.TokenEndpointAuthMethodsSupported, metadata.CodeChallengeMethodsSupported,
	} {
		if len(values) > 128 {
			return nil, errors.New("OIDC discovery list exceeds its size limit")
		}
		for _, value := range values {
			if value == "" || len(value) > 256 {
				return nil, errors.New("OIDC discovery list contains an invalid value")
			}
		}
	}
	slices.Sort(metadata.GrantTypesSupported)
	slices.Sort(metadata.ResponseTypesSupported)
	slices.Sort(metadata.ScopesSupported)
	slices.Sort(metadata.TokenEndpointAuthMethodsSupported)
	slices.Sort(metadata.CodeChallengeMethodsSupported)
	return metadata, nil
}

func validateMetadataURI(raw string, source MetadataSource) (*url.URL, error) {
	if len(raw) > 8192 || strings.ContainsAny(raw, " \t\r\n\\") {
		return nil, errors.New("invalid metadata URI")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Opaque != "" ||
		parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return nil, errors.New("invalid metadata URI")
	}
	hostname, err := canonicalHostname(parsed.Hostname())
	if err != nil || !approvedHost(hostname, source.ApprovedHosts) {
		return nil, errors.New("metadata URI host is not approved")
	}
	port := parsed.Port()
	parsed.Host = parsed.Hostname()
	if strings.Contains(hostname, ":") {
		parsed.Host = "[" + hostname + "]"
	}
	if port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, errors.New("invalid metadata URI port")
		}
		parsed.Host = net.JoinHostPort(hostname, port)
	}
	local := isLocalHost(hostname)
	if parsed.Scheme != "https" && !(source.AllowLocalHTTP && local && parsed.Scheme == "http") {
		return nil, errors.New("metadata URI must use HTTPS")
	}
	if strings.HasSuffix(parsed.Host, ":") {
		return nil, errors.New("invalid metadata URI port")
	}
	return parsed, nil
}

func (f *MetadataFetcher) resolve(ctx context.Context, hostname string, allowLocal bool) ([]net.IP, error) {
	canonical, err := canonicalHostname(hostname)
	if err != nil {
		return nil, errors.New("invalid metadata URI hostname")
	}
	allowLocal = allowLocal && isLocalHost(canonical)
	if ip := net.ParseIP(hostname); ip != nil {
		if !approvedAddress(ip, allowLocal) {
			return nil, errors.New("metadata URI address is not public")
		}
		return []net.IP{ip}, nil
	}
	resolver := f.resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	addresses, err := resolver.LookupIPAddr(ctx, hostname)
	if err != nil || len(addresses) == 0 || len(addresses) > 32 {
		return nil, errors.New("metadata URI hostname resolution failed")
	}
	result := make([]net.IP, 0, len(addresses))
	seen := map[string]bool{}
	for _, address := range addresses {
		ip := address.IP
		if !approvedAddress(ip, allowLocal) {
			return nil, errors.New("metadata URI hostname resolved to a non-public address")
		}
		key := ip.String()
		if !seen[key] {
			seen[key] = true
			result = append(result, ip)
		}
	}
	return result, nil
}

func approvedAddress(ip net.IP, allowLocal bool) bool {
	if allowLocal && ip.IsLoopback() {
		return true
	}
	address, err := netip.ParseAddr(ip.String())
	if err == nil {
		address = address.Unmap()
	}
	if err != nil || !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() ||
		address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() || address.IsMulticast() || address.IsUnspecified() {
		return false
	}
	for _, block := range []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	} {
		if block.Contains(address) {
			return false
		}
	}
	return true
}

func approvedHost(host string, approved []string) bool {
	for _, item := range approved {
		candidate, err := canonicalHostname(item)
		if err == nil && candidate == host {
			return true
		}
	}
	return false
}

func isLocalHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sameHost(left, right string) bool {
	leftHost, errLeft := canonicalHostname(left)
	rightHost, errRight := canonicalHostname(right)
	return errLeft == nil && errRight == nil && leftHost == rightHost
}

type MetadataManager struct {
	mu       sync.Mutex
	fetcher  *MetadataFetcher
	sources  map[string]MetadataSource
	values   map[string]MetadataObservation
	next     map[string]time.Time
	failures map[string]int
	queued   map[string]bool
	inflight map[string]bool
	jobs     chan string
	wake     chan struct{}
	onChange func()
	started  bool
	expired  map[string]bool
	cancel   context.CancelFunc
	workers  sync.WaitGroup
}

func NewMetadataManager(fetcher *MetadataFetcher) *MetadataManager {
	if fetcher == nil {
		fetcher = NewMetadataFetcher()
	}
	return &MetadataManager{
		fetcher: fetcher, sources: map[string]MetadataSource{}, values: map[string]MetadataObservation{},
		next: map[string]time.Time{}, failures: map[string]int{}, queued: map[string]bool{}, inflight: map[string]bool{},
		jobs: make(chan string, 16), wake: make(chan struct{}, 1),
	}
}

func (m *MetadataManager) Configure(sources []MetadataSource) error {
	if len(sources) > 16 {
		return errors.New("OIDC metadata provider limit exceeded")
	}
	nextSources := make(map[string]MetadataSource, len(sources))
	for _, source := range sources {
		if source.ID == "" {
			return errors.New("OIDC metadata source has no provider ID")
		}
		if _, exists := nextSources[source.ID]; exists {
			return errors.New("duplicate OIDC metadata source")
		}
		nextSources[source.ID] = cloneMetadataSource(source)
	}
	m.mu.Lock()
	now := m.fetcher.now()
	for id, source := range nextSources {
		if old, exists := m.sources[id]; !exists || !sameMetadataSource(old, source) {
			delete(m.values, id)
			m.failures[id] = 0
			m.next[id] = now
		}
	}
	for id := range m.sources {
		if _, exists := nextSources[id]; !exists {
			delete(m.values, id)
			delete(m.next, id)
			delete(m.failures, id)
			delete(m.queued, id)
			delete(m.expired, id)
		}
	}
	m.sources = nextSources
	started := m.started
	m.mu.Unlock()
	if started {
		m.signal()
	}
	return nil
}

func (m *MetadataManager) Start(ctx context.Context, onChange func()) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	m.onChange = onChange
	workerCtx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	now := m.fetcher.now()
	for id := range m.sources {
		m.next[id] = now
	}
	m.workers.Add(3)
	m.mu.Unlock()
	for range 2 {
		go func() {
			defer m.workers.Done()
			m.worker(workerCtx)
		}()
	}
	go func() {
		defer m.workers.Done()
		m.schedule(workerCtx)
	}()
	m.signal()
}

func (m *MetadataManager) Observation(id string) MetadataObservation {
	m.mu.Lock()
	defer m.mu.Unlock()
	value := m.values[id]
	return cloneObservation(value)
}

// MetadataRefreshSummary is a redacted snapshot of local refresh state.
type MetadataRefreshSummary struct {
	Configured int
	Fresh      int
	Expired    int
	Pending    int
	Failed     int
}

func (m *MetadataManager) RefreshSummary() MetadataRefreshSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.fetcher.now()
	summary := MetadataRefreshSummary{Configured: len(m.sources)}
	for id := range m.sources {
		value := m.values[id]
		switch {
		case value.Metadata == nil:
			summary.Pending++
		case value.FreshUntil.After(now):
			summary.Fresh++
		default:
			summary.Expired++
		}
		if m.failures[id] > 0 {
			summary.Failed++
		}
	}
	return summary
}

func (m *MetadataManager) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-m.jobs:
			m.fetchOne(ctx, id)
		}
	}
}

func (m *MetadataManager) schedule(ctx context.Context) {
	for {
		m.mu.Lock()
		now := m.fetcher.now()
		var due time.Time
		expired := false
		for id, at := range m.next {
			if !m.queued[id] && !m.inflight[id] && (due.IsZero() || at.Before(due)) {
				due = at
			}
		}
		for id, value := range m.values {
			if !value.FreshUntil.IsZero() && !m.expiredNotified(id) {
				if !value.FreshUntil.After(now) {
					m.setExpiredNotified(id)
					expired = true
				} else if due.IsZero() || value.FreshUntil.Before(due) {
					due = value.FreshUntil
				}
			}
		}
		onChange := m.onChange
		m.mu.Unlock()
		if expired && onChange != nil {
			onChange()
		}
		if !due.IsZero() && !due.After(now) {
			m.enqueueDue(now)
			continue
		}
		var timer *time.Timer
		var timerC <-chan time.Time
		if !due.IsZero() {
			delay := time.Until(due)
			if delay < 0 {
				delay = 0
			}
			timer = time.NewTimer(delay)
			timerC = timer.C
		}
		select {
		case <-ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-m.wake:
		case <-timerC:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (m *MetadataManager) fetchOne(ctx context.Context, id string) {
	m.mu.Lock()
	source, exists := m.sources[id]
	previous := cloneObservation(m.values[id])
	if !exists {
		delete(m.queued, id)
		m.mu.Unlock()
		return
	}
	delete(m.queued, id)
	m.inflight[id] = true
	m.mu.Unlock()

	requestCtx, cancel := context.WithTimeout(ctx, metadataTimeout)
	observation, err := m.fetcher.Fetch(requestCtx, source, previous)
	cancel()

	m.mu.Lock()
	delete(m.inflight, id)
	if current, ok := m.sources[id]; ok && sameMetadataSource(source, current) && ctx.Err() == nil {
		now := m.fetcher.now()
		if err == nil {
			m.values[id] = cloneObservation(observation)
			m.failures[id] = 0
			m.next[id] = now.Add(metadataRefresh + time.Duration(rand.Int63n(int64(metadataMaxJitter)+1)))
			delete(m.expired, id)
		} else {
			m.failures[id]++
			m.next[id] = now.Add(retryDelay(m.failures[id]))
		}
	}
	onChange := m.onChange
	m.mu.Unlock()
	if onChange != nil {
		onChange()
	}
	m.signal()
}

func retryDelay(failures int) time.Duration {
	switch failures {
	case 1:
		return 5 * time.Second
	case 2:
		return 15 * time.Second
	case 3:
		return 30 * time.Second
	default:
		return metadataRetryMax
	}
}

func (m *MetadataManager) enqueueDue(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, at := range m.next {
		if at.After(now) || m.queued[id] || m.inflight[id] {
			continue
		}
		select {
		case m.jobs <- id:
			m.queued[id] = true
			delete(m.next, id)
		default:
			return
		}
	}
}

func (m *MetadataManager) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *MetadataManager) expiredNotified(id string) bool {
	if m.expired == nil {
		m.expired = map[string]bool{}
	}
	return m.expired[id]
}

func (m *MetadataManager) setExpiredNotified(id string) {
	if m.expired == nil {
		m.expired = map[string]bool{}
	}
	m.expired[id] = true
}

func (m *MetadataManager) Sources() []MetadataSource {
	m.mu.Lock()
	defer m.mu.Unlock()
	result := make([]MetadataSource, 0, len(m.sources))
	for _, source := range m.sources {
		result = append(result, cloneMetadataSource(source))
	}
	slices.SortFunc(result, func(a, b MetadataSource) int { return strings.Compare(a.ID, b.ID) })
	return result
}

func (m *MetadataManager) Close() {
	m.mu.Lock()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
		m.workers.Wait()
	}
}

func cloneMetadataSource(source MetadataSource) MetadataSource {
	source.ApprovedHosts = slices.Clone(source.ApprovedHosts)
	return source
}

func sameMetadataSource(a, b MetadataSource) bool {
	return a.ID == b.ID && a.DiscoveryURI == b.DiscoveryURI && a.IssuerURI == b.IssuerURI &&
		a.ExpectedAudience == b.ExpectedAudience && a.AllowLocalHTTP == b.AllowLocalHTTP &&
		slices.Equal(a.ApprovedHosts, b.ApprovedHosts)
}

func cloneObservation(observation MetadataObservation) MetadataObservation {
	if observation.Metadata != nil {
		metadata := *observation.Metadata
		metadata.GrantTypesSupported = slices.Clone(metadata.GrantTypesSupported)
		metadata.ResponseTypesSupported = slices.Clone(metadata.ResponseTypesSupported)
		metadata.ScopesSupported = slices.Clone(metadata.ScopesSupported)
		metadata.TokenEndpointAuthMethodsSupported = slices.Clone(metadata.TokenEndpointAuthMethodsSupported)
		metadata.CodeChallengeMethodsSupported = slices.Clone(metadata.CodeChallengeMethodsSupported)
		observation.Metadata = &metadata
	}
	return observation
}

var _ = strconv.IntSize
