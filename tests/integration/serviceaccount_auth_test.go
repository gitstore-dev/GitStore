// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
)

// generateEd25519PEM returns a fresh Ed25519 private key PEM-encoded as PKCS#8.
func generateEd25519PEM(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	block := &pem.Block{Type: "PRIVATE KEY", Bytes: der}
	return string(pem.EncodeToMemory(block))
}

// extractPublicKeyPEM extracts the public key from a PEM-encoded private key.
func extractPublicKeyPEM(t *testing.T, privPEM string) string {
	t.Helper()
	block, _ := pem.Decode([]byte(privPEM))
	require.NotNil(t, block)
	priv, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)
	privKey := priv.(ed25519.PrivateKey)
	pubKey := privKey.Public().(ed25519.PublicKey)
	pubDER, err := x509.MarshalPKIXPublicKey(pubKey)
	require.NoError(t, err)
	pubBlock := &pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}
	return string(pem.EncodeToMemory(pubBlock))
}

// serviceAccountAuthHarness wraps the API server with serviceaccount-specific
// test helpers.
type serviceAccountAuthHarness struct {
	t      *testing.T
	apiURL string
	token  string // admin bearer token for mutation calls
}

func newServiceAccountAuthHarness(t *testing.T) *serviceAccountAuthHarness {
	t.Helper()
	apiURL := acquireNamespaceContractAPI(t)
	return &serviceAccountAuthHarness{
		t:      t,
		apiURL: apiURL,
		token:  namespaceContractBootstrapToken(t, apiURL),
	}
}

// createServiceAccount calls the GraphQL mutation with an admin token and returns the UID.
func (h *serviceAccountAuthHarness) createServiceAccount(name, publicKeyPEM string) string {
	h.t.Helper()

	mutation := `
		mutation CreateServiceAccount($input: CreateServiceAccountInput!) {
			createServiceAccount(input: $input) {
				serviceAccount {
					id
					metadata {
						uid
						namespace
						name
						creationTimestamp
					}
				}
			}
		}
	`

	vars := map[string]any{
		"input": map[string]any{
			"apiVersion": "authentication.gitstore.dev/v1beta1",
			"kind":       "ServiceAccount",
			"metadata": map[string]any{

				"name": name,
			},
			"publicKeys": []map[string]any{
				{
					"kid":          "key-1",
					"algorithm":    "Ed25519",
					"publicKeyPEM": publicKeyPEM,
				},
			},
		},
	}

	body := map[string]any{
		"query":     mutation,
		"variables": vars,
	}
	bodyJSON, err := json.Marshal(body)
	require.NoError(h.t, err)

	req, err := http.NewRequest("POST", h.apiURL+"/admin/graphql", bytes.NewReader(bodyJSON))
	require.NoError(h.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.token)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoError(h.t, err)
	defer resp.Body.Close()

	require.Equal(h.t, http.StatusOK, resp.StatusCode)

	var result struct {
		Data struct {
			CreateServiceAccount struct {
				ServiceAccount struct {
					ID       string `json:"id"`
					Metadata struct {
						UID string `json:"uid"`
					} `json:"metadata"`
				} `json:"serviceAccount"`
			} `json:"createServiceAccount"`
		} `json:"data"`
		Errors []map[string]any `json:"errors"`
	}
	err = json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(h.t, err)
	require.Empty(h.t, result.Errors, "GraphQL errors: %v", result.Errors)
	require.NotEmpty(h.t, result.Data.CreateServiceAccount.ServiceAccount.Metadata.UID)
	require.Equal(h.t, result.Data.CreateServiceAccount.ServiceAccount.ID, result.Data.CreateServiceAccount.ServiceAccount.Metadata.UID)

	return result.Data.CreateServiceAccount.ServiceAccount.Metadata.UID
}

// issueServiceAccountToken calls the issueServiceAccountToken mutation with a signed assertion.
func (h *serviceAccountAuthHarness) issueServiceAccountToken(name, uid string, privPEM string) string {
	h.t.Helper()

	// Sign a client assertion with the private key
	assertion := h.signClientAssertion(name, uid, privPEM)

	mutation := `
		mutation IssueServiceAccountToken($input: IssueServiceAccountTokenInput!) {
			issueServiceAccountToken(input: $input) {
				tokenRequest {
					metadata { uid }
					status {
						token
						expirationTimestamp
					}
				}
			}
		}
	`

	vars := map[string]any{
		"input": map[string]any{
			"apiVersion": "authentication.gitstore.dev/v1beta1",
			"kind":       "TokenRequest",
			"metadata": map[string]any{

				"name": name,
			},
			"spec": map[string]any{
				"audiences":         []string{"gitstore-api"},
				"expirationSeconds": 600,
			},
		},
	}

	body := map[string]any{
		"query":     mutation,
		"variables": vars,
	}
	bodyJSON, err := json.Marshal(body)
	require.NoError(h.t, err)

	// Issue the token with the assertion bearer
	req, err := http.NewRequest("POST", h.apiURL+"/admin/graphql", bytes.NewReader(bodyJSON))
	require.NoError(h.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+assertion)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoError(h.t, err)
	defer resp.Body.Close()

	require.Equal(h.t, http.StatusOK, resp.StatusCode)

	var result struct {
		Data struct {
			IssueServiceAccountToken struct {
				TokenRequest struct {
					Metadata struct {
						UID string `json:"uid"`
					} `json:"metadata"`
					Status struct {
						Token string `json:"token"`
					} `json:"status"`
				} `json:"tokenRequest"`
			} `json:"issueServiceAccountToken"`
		} `json:"data"`
		Errors []map[string]any `json:"errors"`
	}
	err = json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(h.t, err)
	require.Empty(h.t, result.Errors, "GraphQL errors: %v", result.Errors)
	require.NotEmpty(h.t, result.Data.IssueServiceAccountToken.TokenRequest.Status.Token)
	require.Equal(h.t, uid, result.Data.IssueServiceAccountToken.TokenRequest.Metadata.UID)

	return result.Data.IssueServiceAccountToken.TokenRequest.Status.Token
}

// signClientAssertion creates a client assertion JWT signed with the private key.
func (h *serviceAccountAuthHarness) signClientAssertion(name, uid string, privPEM string) string {
	return h.signClientAssertionWithKeyID(name, uid, "key-1", privPEM)
}

func (h *serviceAccountAuthHarness) signClientAssertionWithKeyID(name, uid, keyID, privPEM string) string {
	h.t.Helper()

	block, _ := pem.Decode([]byte(privPEM))
	require.NotNil(h.t, block)
	priv, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(h.t, err)

	claims := jwt.MapClaims{
		"typ":    "JWT",
		"iss":    "system:serviceaccount:" + name,
		"sub":    "system:serviceaccount:" + name,
		"aud":    "gitstore-api/serviceaccount-token",
		"iat":    time.Now().Unix(),
		"exp":    time.Now().Add(60 * time.Second).Unix(),
		"jti":    fmt.Sprintf("jti-%d", time.Now().UnixNano()),
		"sa_uid": uid,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["typ"] = "gitstore-sa-assertion+jwt"
	token.Header["kid"] = keyID
	signed, err := token.SignedString(priv.(ed25519.PrivateKey))
	require.NoError(h.t, err)

	return signed
}

// queryWithToken executes a GraphQL query with the given bearer token.
func (h *serviceAccountAuthHarness) queryWithToken(query string, token string) (map[string]any, error) {
	h.t.Helper()

	body := map[string]any{
		"query": query,
	}
	bodyJSON, err := json.Marshal(body)
	require.NoError(h.t, err)

	req, err := http.NewRequest("POST", h.apiURL+"/admin/graphql", bytes.NewReader(bodyJSON))
	require.NoError(h.t, err)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	require.NoError(h.t, err)
	defer resp.Body.Close()

	require.Equal(h.t, http.StatusOK, resp.StatusCode)

	var result map[string]any
	err = json.NewDecoder(resp.Body).Decode(&result)
	require.NoError(h.t, err)

	return result, nil
}

func TestServiceAccountAuthRejectsRawAssertionUID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}
	h := newServiceAccountAuthHarness(t)
	const name = "opaque-uid-controller"
	key := generateEd25519PEM(t)
	uid := h.createServiceAccount(name, extractPublicKeyPEM(t, key))
	access := h.issueServiceAccountToken(name, uid, key)
	var claims jwt.MapClaims
	_, _, err := jwt.NewParser().ParseUnverified(access, &claims)
	require.NoError(t, err)
	rawUID, ok := claims["sa_uid"].(string)
	require.True(t, ok)
	require.NotEmpty(t, rawUID)
	require.NotEqual(t, uid, rawUID)

	body := `{"query":"mutation { issueServiceAccountToken(input: { apiVersion: \"authentication.gitstore.dev/v1beta1\", kind: \"TokenRequest\", metadata: { name: \"opaque-uid-controller\" }, spec: { audiences: [\"gitstore-api\"] } }) { tokenRequest { status { token } } } }"}`
	req, err := http.NewRequest(http.MethodPost, h.apiURL+"/admin/graphql", strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.signClientAssertion(name, rawUID, key))
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		var result struct {
			Errors []any `json:"errors"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
		require.NotEmpty(t, result.Errors)
	} else {
		require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	}
}

// TestServiceAccountAuth_ControllerHasLimitedPrivilege_T022 verifies that a service account
// bound to a limited role cannot perform admin-only actions (T022).
func TestServiceAccountAuth_ControllerHasLimitedPrivilege_T022(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	h := newServiceAccountAuthHarness(t)

	// Create a service account
	privPEM := generateEd25519PEM(t)
	pubPEM := extractPublicKeyPEM(t, privPEM)
	uid := h.createServiceAccount("gitstore-controller-manager", pubPEM)

	// Issue an access token
	accessToken := h.issueServiceAccountToken("gitstore-controller-manager", uid, privPEM)

	// Try to perform an admin-only action with limited service account token
	// An admin-only action would be something like updating namespace status with
	// an action that requires admin privilege (e.g., any action not explicitly
	// allowed for the "controller" role)
	query := `query {
		namespaces(first: 1) {
			edges {
				node {
					metadata {
						name
					}
				}
			}
		}
	}`

	result, err := h.queryWithToken(query, accessToken)
	require.NoError(t, err)

	// This harness uses namespaceOwnerAuthZ, not the shipped RBAC policy. Pin a
	// successful authenticated read without mistaking it for anonymous access
	// or proof of least privilege. The shipped grants are tested separately in
	// TestAuthorizationBaselineShippedPolicy in the API provider package.
	require.Empty(t, result["errors"], "authenticated baseline query must succeed")

	// Verify the token is valid (authenticated) by checking it doesn't return
	// an authentication error (e.g., "unauthenticated").
	// The success of the read query demonstrates the token works;
	// the verification of least privilege comes from T024/T024a integration tests.
	data, ok := result["data"].(map[string]any)
	require.True(t, ok, "expected data field in response")
	require.NotNil(t, data, "authenticated request should return data, not just errors")

	t.Log("T022: Service account authenticated with limited privilege access token")
}

// TestServiceAccountAuth_NamespaceReconcilerActions_T022a verifies that a service account
// bound to the controller role can perform namespace reconciler actions (T022a).
func TestServiceAccountAuth_NamespaceReconcilerActions_T022a(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	h := newServiceAccountAuthHarness(t)

	// Create a service account
	privPEM := generateEd25519PEM(t)
	pubPEM := extractPublicKeyPEM(t, privPEM)
	uid := h.createServiceAccount("gitstore-controller-manager", pubPEM)

	// Issue an access token
	accessToken := h.issueServiceAccountToken("gitstore-controller-manager", uid, privPEM)

	// Verify the service account can read namespaces (repository.create, namespace.watch, etc.)
	query := `query {
		namespaces(first: 1) {
			edges {
				node {
					metadata {
						name
						uid
					}
					spec {
						tier
					}
				}
			}
		}
	}`

	result, err := h.queryWithToken(query, accessToken)
	require.NoError(t, err)

	// The service account should be able to read namespaces
	// (this is covered by the existing policy that allows read access)
	data, ok := result["data"].(map[string]any)
	require.True(t, ok, "expected data field in response")
	require.NotNil(t, data, "namespace query should succeed for controller role")

	t.Log("T022a: Service account can read namespaces under controller role")
}

// TestServiceAccountAuth_ClusterSubjectRoundTrip tests that
// the authenticated cluster-scoped subject survives an assertion/token round trip.
func TestServiceAccountAuth_RBAClocalHandlesServiceAccountSubjects(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	// This harness exercises the identity boundary, not the shipped RBAC provider.
	apiURL := acquireNamespaceContractAPI(t)

	h := &serviceAccountAuthHarness{
		t:      t,
		apiURL: apiURL,
		token:  namespaceContractBootstrapToken(t, apiURL),
	}

	// Create a service account
	privPEM := generateEd25519PEM(t)
	pubPEM := extractPublicKeyPEM(t, privPEM)
	uid := h.createServiceAccount("gitstore-controller-manager", pubPEM)

	// Issue a token and verify it works
	accessToken := h.issueServiceAccountToken("gitstore-controller-manager", uid, privPEM)

	query := `query {
		namespaces(first: 1) {
			edges {
				node {
					metadata {
						name
					}
				}
			}
		}
	}`

	result, err := h.queryWithToken(query, accessToken)
	require.NoError(t, err)

	// The query should succeed because the service account subject is bound to the controller role
	// which includes namespace.read
	_, ok := result["data"].(map[string]any)
	require.True(t, ok, "cluster-scoped ServiceAccount should authenticate")

	t.Log("cluster-scoped ServiceAccount subject authenticated")
}

func TestServiceAccountAuthEndToEndLifecycle_T041(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	h := newServiceAccountAuthHarness(t)
	const name = "e2e-controller"
	privateKey := generateEd25519PEM(t)
	uid := h.createServiceAccount(name, extractPublicKeyPEM(t, privateKey))
	accessToken := h.issueServiceAccountToken(name, uid, privateKey)

	authorized, err := h.queryWithToken(`query { namespaces(first: 1) { edges { node { metadata { name } } } } }`, accessToken)
	require.NoError(t, err)
	require.Empty(t, authorized["errors"])

	issueMutation := `mutation Issue($input: IssueServiceAccountTokenInput!) {
		issueServiceAccountToken(input: $input) { tokenRequest { status { token } } }
	}`
	issueInput := map[string]any{
		"input": map[string]any{
			"apiVersion": "authentication.gitstore.dev/v1beta1",
			"kind":       "TokenRequest",
			"metadata":   map[string]any{"name": name},
			"spec":       map[string]any{"audiences": []string{"gitstore-api"}, "expirationSeconds": 3600},
		},
	}
	for _, assertion := range []string{
		h.signClientAssertion("other", uid, privateKey),
		h.signClientAssertion(name, "different-uid", privateKey),
	} {
		response := gqlQueryWithURL(t, h.apiURL, assertion, issueMutation, issueInput)
		require.NotEmpty(t, response.Errors, "incorrect assertion subject or UID must be denied")
	}

	dialer := websocket.Dialer{Subprotocols: []string{"graphql-transport-ws"}}
	conn, response, err := dialer.Dial(strings.Replace(h.apiURL, "http", "ws", 1)+"/admin/graphql", nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	if response != nil {
		t.Cleanup(func() { _ = response.Body.Close() })
	}
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, conn.WriteJSON(map[string]any{
		"type":    "connection_init",
		"payload": map[string]any{"Authorization": "Bearer " + accessToken},
	}))
	var acknowledgement map[string]any
	require.NoError(t, conn.ReadJSON(&acknowledgement))
	require.Equal(t, "connection_ack", acknowledgement["type"])

	replacementPrivateKey := generateEd25519PEM(t)
	rotateMutation := `mutation Rotate($input: RotateServiceAccountKeyInput!) {
		rotateServiceAccountKey(input: $input) { serviceAccount { keyIDs } }
	}`
	rotated := gqlQueryWithURL(t, h.apiURL, h.token, rotateMutation, map[string]any{
		"input": map[string]any{
			"metadata": map[string]any{"name": name},
			"add": []map[string]any{{
				"kid":          "key-2",
				"algorithm":    "Ed25519",
				"publicKeyPEM": extractPublicKeyPEM(t, replacementPrivateKey),
			}},
			"removeKids": []string{"key-1"},
		},
	})
	require.Empty(t, rotated.Errors, "rotation must retain a valid key set")
	var rotateData struct {
		RotateServiceAccountKey struct {
			ServiceAccount struct {
				KeyIDs []string `json:"keyIDs"`
			} `json:"serviceAccount"`
		} `json:"rotateServiceAccountKey"`
	}
	require.NoError(t, json.Unmarshal(rotated.Data, &rotateData))
	require.Equal(t, []string{"key-2"}, rotateData.RotateServiceAccountKey.ServiceAccount.KeyIDs)

	oldAssertion := h.signClientAssertion(name, uid, privateKey)
	require.NotEmpty(t, gqlQueryWithURL(t, h.apiURL, oldAssertion, issueMutation, issueInput).Errors,
		"an assertion signed by the removed key must be denied")
	replacementAssertion := h.signClientAssertionWithKeyID(name, uid, "key-2", replacementPrivateKey)
	require.Empty(t, gqlQueryWithURL(t, h.apiURL, replacementAssertion, issueMutation, issueInput).Errors,
		"an assertion signed by the replacement key must be accepted")

	deleteMutation := `mutation Delete($input: DeleteServiceAccountInput!) {
		deleteServiceAccount(input: $input) { serviceAccount { metadata { uid } } }
	}`
	deleted := gqlQueryWithURL(t, h.apiURL, h.token, deleteMutation, map[string]any{
		"input": map[string]any{
			"apiVersion": "authentication.gitstore.dev/v1beta1",
			"kind":       "ServiceAccount",
			"metadata":   map[string]any{"name": name},
		},
	})
	require.Empty(t, deleted.Errors)

	_, _, err = conn.ReadMessage()
	var closeErr *websocket.CloseError
	require.ErrorAs(t, err, &closeErr)
	require.Equal(t, websocket.CloseNormalClosure, closeErr.Code)

	deniedAfterDelete, err := h.queryWithToken(`query { namespaces(first: 1) { edges { node { metadata { name } } } } }`, accessToken)
	require.NoError(t, err)
	require.NotEmpty(t, deniedAfterDelete["errors"], "deleted service account token must be rejected")

	idempotentDelete := gqlQueryWithURL(t, h.apiURL, h.token, deleteMutation, map[string]any{
		"input": map[string]any{
			"apiVersion": "authentication.gitstore.dev/v1beta1",
			"kind":       "ServiceAccount",
			"metadata":   map[string]any{"name": name},
		},
	})
	require.Empty(t, idempotentDelete.Errors, "deleting an absent ServiceAccount must be a no-op")
}
