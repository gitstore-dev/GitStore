// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// These tests only read an explicitly owned deployment. The published URLs must
// match the operator-approved URLs before any credential is sent to them.
// The deployment probe uses DISCOVERY_TEST_RUN, DISCOVERY_TEST_URI,
// DISCOVERY_TEST_READY_URI (the tested Admin's /ready/admin URI),
// DISCOVERY_TEST_ADMIN_URI,
// DISCOVERY_TEST_GIT_URI_TEMPLATE (the full template),
// DISCOVERY_TEST_USERNAME, DISCOVERY_TEST_PASSWORD_FILE, DISCOVERY_TEST_NAMESPACE,
// and DISCOVERY_TEST_REPOSITORY. All probes require
// DISCOVERY_TEST_OWNED_DEPLOYMENT=1.
func TestDiscoveryOwnedDeployment(t *testing.T) {
	if os.Getenv("DISCOVERY_TEST_RUN") != "1" {
		t.Skip("owned discovery deployment not selected")
	}
	require.Equal(t, "1", os.Getenv("DISCOVERY_TEST_OWNED_DEPLOYMENT"))
	discoveryURI := discoveryTestURL(t, "DISCOVERY_TEST_URI")
	readyURI := discoveryTestURL(t, "DISCOVERY_TEST_READY_URI")
	adminURI := discoveryTestURL(t, "DISCOVERY_TEST_ADMIN_URI")
	gitURITemplate := discoveryTestURL(t, "DISCOVERY_TEST_GIT_URI_TEMPLATE")
	username := os.Getenv("DISCOVERY_TEST_USERNAME")
	require.NotEmpty(t, username)
	password := rbacNativeToken(t, os.Getenv("DISCOVERY_TEST_PASSWORD_FILE"))
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}

	request := func(method, target string, headers http.Header, body io.Reader) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, target, body)
		require.NoError(t, err)
		req.Header = headers.Clone()
		resp, err := client.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	ready := request(http.MethodGet, readyURI, nil, nil)
	require.Equal(t, http.StatusOK, ready.StatusCode, "Admin must be ready before probing its discovery publication")
	resp := request(http.MethodGet, discoveryURI, nil, nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "application/json")
	require.Contains(t, resp.Header.Get("Cache-Control"), "must-revalidate")
	require.Empty(t, resp.Header.Values("Set-Cookie"))
	etag := resp.Header.Get("ETag")
	require.NotEmpty(t, etag)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256*1024+1))
	require.NoError(t, err)
	require.LessOrEqual(t, len(body), 256*1024)
	var document struct {
		Endpoints []struct {
			ID             string `json:"id"`
			Protocol       string `json:"protocol"`
			URI            string `json:"uri"`
			URITemplate    string `json:"uriTemplate"`
			Authentication struct {
				Credentials []struct {
					ProviderID string   `json:"providerId"`
					Scheme     string   `json:"scheme"`
					Deliveries []string `json:"deliveries"`
				} `json:"credentials"`
			} `json:"authentication"`
		} `json:"endpoints"`
		Authentication struct {
			Providers []struct {
				ID    string `json:"id"`
				Kind  string `json:"kind"`
				Login *struct {
					Method     string `json:"method"`
					EndpointID string `json:"endpointId"`
					Operation  string `json:"operation"`
				} `json:"login"`
			} `json:"providers"`
		} `json:"authentication"`
	}
	require.NoError(t, json.Unmarshal(body, &document))
	var adminHTTP, adminWS, gitEndpoint bool
	var adminHTTPEndpoint string
	var adminHTTPProviders, adminWSProviders, gitProviders, passwordProviders []string
	for _, endpoint := range document.Endpoints {
		for _, credential := range endpoint.Authentication.Credentials {
			switch {
			case endpoint.URI == adminURI && endpoint.Protocol == "graphql-over-http" && credential.Scheme == "BEARER":
				if containsDiscoveryDelivery(credential.Deliveries, "AUTHORIZATION_HEADER") {
					adminHTTP = true
					adminHTTPEndpoint = endpoint.ID
					adminHTTPProviders = append(adminHTTPProviders, credential.ProviderID)
				}
			case endpoint.Protocol == "graphql-transport-ws":
				u, err := url.Parse(adminURI)
				require.NoError(t, err)
				if u.Scheme == "https" {
					u.Scheme = "wss"
				} else {
					u.Scheme = "ws"
				}
				if endpoint.URI == u.String() && endpoint.Protocol == "graphql-transport-ws" && credential.Scheme == "BEARER" && containsDiscoveryDelivery(credential.Deliveries, "CONNECTION_INIT_AUTHORIZATION") {
					adminWS = true
					adminWSProviders = append(adminWSProviders, credential.ProviderID)
				}
			case endpoint.URITemplate == gitURITemplate && endpoint.Protocol == "git-smart-http" && credential.Scheme == "BASIC":
				if containsDiscoveryDelivery(credential.Deliveries, "AUTHORIZATION_HEADER") {
					gitEndpoint = true
					gitProviders = append(gitProviders, credential.ProviderID)
				}
			}
		}
	}
	for _, provider := range document.Authentication.Providers {
		if provider.Kind != "SIMPLE" || provider.Login == nil {
			continue
		}
		require.Equal(t, "PASSWORD", provider.Login.Method)
		require.NotEmpty(t, adminHTTPEndpoint)
		require.Equal(t, adminHTTPEndpoint, provider.Login.EndpointID)
		require.Equal(t, "login", provider.Login.Operation)
		passwordProviders = append(passwordProviders, provider.ID)
	}
	require.True(t, adminHTTP, "approved Admin HTTP Bearer binding missing")
	require.True(t, adminWS, "approved Admin WebSocket Bearer binding missing")
	require.True(t, gitEndpoint, "approved Git Basic binding missing")
	require.Len(t, passwordProviders, 1, "public SIMPLE password login binding missing or ambiguous")
	require.Contains(t, adminHTTPProviders, passwordProviders[0],
		"password provider is not bound to the published Admin HTTP endpoint")
	require.Contains(t, adminWSProviders, passwordProviders[0],
		"password provider is not bound to the published Admin WebSocket endpoint")
	require.Contains(t, gitProviders, passwordProviders[0],
		"password provider is not bound to the published Git endpoint")

	head := request(http.MethodHead, discoveryURI, nil, nil)
	require.Equal(t, http.StatusOK, head.StatusCode)
	require.Equal(t, etag, head.Header.Get("ETag"))
	headBody, err := io.ReadAll(head.Body)
	require.NoError(t, err)
	require.Empty(t, headBody)
	notModified := request(http.MethodGet, discoveryURI, http.Header{"If-None-Match": {etag}}, nil)
	require.Equal(t, http.StatusNotModified, notModified.StatusCode)
	withCredentials := request(http.MethodGet, discoveryURI, http.Header{"Authorization": {"Basic invalid"}, "X-Forwarded-Host": {"attacker.invalid"}}, nil)
	otherBody, err := io.ReadAll(io.LimitReader(withCredentials.Body, 256*1024+1))
	require.NoError(t, err)
	require.Equal(t, body, otherBody)

	graphql := func(pass string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, adminURI, strings.NewReader(`{"query":"{ __typename }"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.SetBasicAuth(username, pass)
		result, err := client.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = result.Body.Close() })
		return result
	}
	valid := graphql(password)
	require.Equal(t, http.StatusOK, valid.StatusCode)
	validBody, err := io.ReadAll(valid.Body)
	require.NoError(t, err)
	var validGraphQL struct {
		Data   json.RawMessage   `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(validBody, &validGraphQL))
	require.Empty(t, validGraphQL.Errors)
	require.Contains(t, string(validGraphQL.Data), `"__typename"`)
	invalid := graphql(password + "-invalid")
	require.Equal(t, http.StatusOK, invalid.StatusCode)
	invalidBody, err := io.ReadAll(invalid.Body)
	require.NoError(t, err)
	var invalidGraphQL struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Extensions struct {
				Code string `json:"code"`
			} `json:"extensions"`
		} `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(invalidBody, &invalidGraphQL))
	require.NotEmpty(t, invalidGraphQL.Errors)
	require.Equal(t, "UNAUTHENTICATED", invalidGraphQL.Errors[0].Extensions.Code)
	require.NotContains(t, string(invalidGraphQL.Data), `"__typename"`)

	passwordLogin := func(pass string) []byte {
		t.Helper()
		input, err := json.Marshal(map[string]any{
			"query": `mutation($input: LoginInput!) { login(input: $input) { token { accessToken } } }`,
			"variables": map[string]any{"input": map[string]string{
				"username": username,
				"password": pass,
			}},
		})
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, adminURI, bytes.NewReader(input))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		result, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return result
	}
	var successfulLogin struct {
		Data struct {
			Login *struct {
				Token struct {
					AccessToken string `json:"accessToken"`
				} `json:"token"`
			} `json:"login"`
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(passwordLogin(password), &successfulLogin))
	require.Empty(t, successfulLogin.Errors)
	require.NotNil(t, successfulLogin.Data.Login)
	require.NotEmpty(t, successfulLogin.Data.Login.Token.AccessToken)
	bearerReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, adminURI, strings.NewReader(`{"query":"{ __typename }"}`))
	require.NoError(t, err)
	bearerReq.Header.Set("Content-Type", "application/json")
	bearerReq.Header.Set("Authorization", "Bearer "+successfulLogin.Data.Login.Token.AccessToken)
	bearerResp, err := client.Do(bearerReq)
	require.NoError(t, err)
	defer bearerResp.Body.Close()
	require.Equal(t, http.StatusOK, bearerResp.StatusCode)
	var bearerResult struct {
		Data   json.RawMessage   `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.NewDecoder(bearerResp.Body).Decode(&bearerResult))
	require.Empty(t, bearerResult.Errors)
	require.Contains(t, string(bearerResult.Data), `"__typename"`)
	var bearerAsPassword struct {
		Data struct {
			Login *struct{} `json:"login"`
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(passwordLogin(successfulLogin.Data.Login.Token.AccessToken), &bearerAsPassword))
	require.NotEmpty(t, bearerAsPassword.Errors, "a bearer token must not be converted into a Basic password")
	require.Nil(t, bearerAsPassword.Data.Login)
	var rejectedLogin struct {
		Data struct {
			Login *struct{} `json:"login"`
		} `json:"data"`
		Errors []json.RawMessage `json:"errors"`
	}
	require.NoError(t, json.Unmarshal(passwordLogin(password+"-invalid"), &rejectedLogin))
	require.NotEmpty(t, rejectedLogin.Errors)
	require.Nil(t, rejectedLogin.Data.Login)

	wsURL, err := url.Parse(adminURI)
	require.NoError(t, err)
	if wsURL.Scheme == "https" {
		wsURL.Scheme = "wss"
	} else {
		wsURL.Scheme = "ws"
	}
	authReq, err := http.NewRequest(http.MethodGet, adminURI, nil)
	require.NoError(t, err)
	authReq.Header.Set("Authorization", "Bearer "+successfulLogin.Data.Login.Token.AccessToken)
	dialer := websocket.Dialer{Subprotocols: []string{"graphql-transport-ws"}, HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.DialContext(t.Context(), wsURL.String(), nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, conn.WriteJSON(map[string]any{"type": "connection_init", "payload": map[string]string{"Authorization": authReq.Header.Get("Authorization")}}))
	var ack map[string]any
	require.NoError(t, conn.ReadJSON(&ack))
	require.Equal(t, "connection_ack", ack["type"])
	badConn, _, err := dialer.DialContext(t.Context(), wsURL.String(), nil)
	require.NoError(t, err)
	defer badConn.Close()
	require.NoError(t, badConn.SetReadDeadline(time.Now().Add(5*time.Second)))
	authReq.Header.Set("Authorization", "Bearer invalid")
	require.NoError(t, badConn.WriteJSON(map[string]any{"type": "connection_init", "payload": map[string]string{"Authorization": authReq.Header.Get("Authorization")}}))
	var rejected map[string]any
	err = badConn.ReadJSON(&rejected)
	if err == nil {
		require.NotEqual(t, "connection_ack", rejected["type"])
	} else {
		var netErr net.Error
		require.False(t, errors.As(err, &netErr) && netErr.Timeout(), "invalid credentials must not hang")
	}
	authReq.Header.Set("Authorization", "Bearer "+successfulLogin.Data.Login.Token.AccessToken)
	upgradeOnly, _, err := dialer.DialContext(t.Context(), wsURL.String(), authReq.Header)
	require.NoError(t, err)
	defer upgradeOnly.Close()
	require.NoError(t, upgradeOnly.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, upgradeOnly.WriteJSON(map[string]any{"type": "connection_init"}))
	var upgradeResult map[string]any
	err = upgradeOnly.ReadJSON(&upgradeResult)
	if err == nil {
		require.NotEqual(t, "connection_ack", upgradeResult["type"], "upgrade credentials cannot replace connection_init")
	} else {
		var netErr net.Error
		require.False(t, errors.As(err, &netErr) && netErr.Timeout(), "missing init credentials must not hang")
	}

	namespace := os.Getenv("DISCOVERY_TEST_NAMESPACE")
	repository := os.Getenv("DISCOVERY_TEST_REPOSITORY")
	require.NotEmpty(t, namespace)
	require.NotEmpty(t, repository)
	require.NotContains(t, namespace, "/")
	require.NotContains(t, repository, "/")
	gitTarget := strings.ReplaceAll(strings.ReplaceAll(gitURITemplate, "{namespace}", url.PathEscape(namespace)), "{repository}", url.PathEscape(repository))
	gitTarget += "/info/refs?service=git-upload-pack"
	gitRequest := func(pass string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, gitTarget, nil)
		require.NoError(t, err)
		req.SetBasicAuth(username, pass)
		result, err := client.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = result.Body.Close() })
		return result
	}
	gitOK := gitRequest(password)
	require.Equal(t, http.StatusOK, gitOK.StatusCode)
	require.Contains(t, gitOK.Header.Get("Content-Type"), "application/x-git-upload-pack-advertisement")
	gitBody, err := io.ReadAll(io.LimitReader(gitOK.Body, 4096))
	require.NoError(t, err)
	require.True(t, bytes.Contains(gitBody, []byte("git-upload-pack")))
	require.NotEqual(t, http.StatusOK, gitRequest(password+"-invalid").StatusCode)
}

func discoveryTestURL(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	u, err := url.Parse(value)
	require.NoError(t, err)
	require.Contains(t, []string{"http", "https"}, u.Scheme)
	require.NotEmpty(t, u.Host)
	require.Nil(t, u.User)
	require.Empty(t, u.RawQuery)
	require.Empty(t, u.Fragment)
	return value
}

func containsDiscoveryDelivery(deliveries []string, want string) bool {
	for _, delivery := range deliveries {
		if delivery == want {
			return true
		}
	}
	return false
}

// Run from the public network, not from inside the private listener's network.
// DISCOVERY_TEST_PROXY_RUN selects this probe with DISCOVERY_TEST_URI,
// DISCOVERY_TEST_PUBLIC_ADMIN_URI, DISCOVERY_TEST_PUBLIC_OTHER_URI and
// DISCOVERY_TEST_DIRECT_ADMIN_URI (the actual private listener IP).
func TestDiscoveryOwnedProxyIsolation(t *testing.T) {
	if os.Getenv("DISCOVERY_TEST_PROXY_RUN") != "1" {
		t.Skip("owned public proxy isolation test not selected")
	}
	require.Equal(t, "1", os.Getenv("DISCOVERY_TEST_OWNED_DEPLOYMENT"))
	discoveryURL := discoveryTestURL(t, "DISCOVERY_TEST_URI")
	publicAdmin := discoveryTestURL(t, "DISCOVERY_TEST_PUBLIC_ADMIN_URI")
	publicOther := discoveryTestURL(t, "DISCOVERY_TEST_PUBLIC_OTHER_URI")
	direct := discoveryTestURL(t, "DISCOVERY_TEST_DIRECT_ADMIN_URI")
	directURL, err := url.Parse(direct)
	require.NoError(t, err)
	require.NotNil(t, net.ParseIP(directURL.Hostname()), "direct listener must use its actual IP address")
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Timeout: 5 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	request := func(method, target string) *http.Response {
		t.Helper()
		var body io.Reader
		if method == http.MethodPost {
			body = strings.NewReader(`{"query":"{ __typename }"}`)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, target, body)
		require.NoError(t, err)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	discoveryResponse := request(http.MethodGet, discoveryURL)
	discoveryBody, err := io.ReadAll(discoveryResponse.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, discoveryResponse.StatusCode)
	var published struct {
		Endpoints []struct {
			Protocol    string `json:"protocol"`
			URI         string `json:"uri"`
			URITemplate string `json:"uriTemplate"`
		} `json:"endpoints"`
	}
	require.NoError(t, json.Unmarshal(discoveryBody, &published))
	require.NotContains(t, string(discoveryBody), directURL.Host, "private Admin listener leaked through public proxy discovery")
	require.Contains(t, published.Endpoints, struct {
		Protocol    string `json:"protocol"`
		URI         string `json:"uri"`
		URITemplate string `json:"uriTemplate"`
	}{Protocol: "graphql-over-http", URI: publicAdmin},
		"public proxy publication must retain its approved external Admin URI")
	for _, target := range []string{publicAdmin, publicOther} {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodOptions} {
			status := request(method, target).StatusCode
			require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed}, status,
				"public proxy must reject non-discovery paths")
		}
	}
	discoveryHead := request(http.MethodHead, discoveryURL)
	require.Equal(t, http.StatusOK, discoveryHead.StatusCode)
	discoveryHeadBody, err := io.ReadAll(discoveryHead.Body)
	require.NoError(t, err)
	require.Empty(t, discoveryHeadBody)
	require.Equal(t, http.StatusNoContent, request(http.MethodOptions, discoveryURL).StatusCode)
	require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed},
		request(http.MethodPost, discoveryURL).StatusCode)
	require.Equal(t, "http", directURL.Scheme, "probe the direct HTTP listener, not a TLS gateway")
	require.NotEmpty(t, directURL.Port(), "provide the actual direct listener port")
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(t.Context(), "tcp", directURL.Host)
	if conn != nil {
		_ = conn.Close()
	}
	require.Error(t, err, "direct Admin listener must be unreachable from this network")
	var networkError *net.OpError
	require.True(t, errors.As(err, &networkError), "expected network failure rather than an application error")
}

// DISCOVERY_TEST_NO_ADMIN_URI is the discovery path on a verified non-Admin
// HTTP listener; DISCOVERY_TEST_NO_ADMIN_RUN opts into this check.
func TestDiscoveryOwnedNoAdmin(t *testing.T) {
	if os.Getenv("DISCOVERY_TEST_NO_ADMIN_RUN") != "1" {
		t.Skip("owned non-Admin listener not selected")
	}
	require.Equal(t, "1", os.Getenv("DISCOVERY_TEST_OWNED_DEPLOYMENT"))
	target := discoveryTestURL(t, "DISCOVERY_TEST_NO_ADMIN_URI")
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusNotFound, resp.StatusCode)
}
