// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package githttp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	gitv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/git/v1"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// mockGitClient is a test double for GitClient.
type mockGitClient struct {
	infoRefsFunc    func(ctx context.Context, repoID string, service gitv1.Service) ([]byte, gitv1.Service, error)
	uploadPackFunc  func(ctx context.Context, repoID string, body []byte) (io.Reader, error)
	receivePackFunc func(ctx context.Context, repoID string, body io.Reader) ([]byte, error)
}

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	os.Exit(m.Run())
}

func newTestRegistry(t *testing.T) *auth.ProviderRegistry {
	t.Helper()

	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&stubAuthNProviderWithPrincipal{
			principal: &auth.Principal{Subject: "test-writer", AuthMethod: "basic"},
			decision:  auth.Allow("test-authn", "authenticated fixture"),
		}),
		testutil.NewAllowAllAuthZ(),
		nil,
	)
	return registry
}

func newTestStore() datastore.Datastore {
	return &testutil.StubStore{
		GetNamespaceByNameFunc: func(_ context.Context, name string) (*datastore.Namespace, error) {
			if name != "gitstore" {
				return nil, datastore.ErrNotFound
			}
			return &datastore.Namespace{UID: "test-namespace-id", Name: name}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, namespace, name string) (*datastore.NamespaceMapping, error) {
			if namespace != "gitstore" || name != "catalog" {
				return nil, datastore.ErrNotFound
			}
			return &datastore.NamespaceMapping{RepositoryID: "test-repo-id"}, nil
		},
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			if id != "test-repo-id" {
				return nil, datastore.ErrNotFound
			}
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
	}
}

func TestNewMuxRequiresDatastore(t *testing.T) {
	require.PanicsWithValue(t, "githttp: datastore is required", func() {
		NewMux(SmartHttpDeps{GitClient: &mockGitClient{}, Logger: zap.NewNop(),
			Ids: apiruntime.NewSequenceIDGenerator(), Registry: newTestRegistry(t)})
	})
}

func (m *mockGitClient) InfoRefs(ctx context.Context, repoID string, service gitv1.Service) ([]byte, gitv1.Service, error) {
	if m.infoRefsFunc != nil {
		return m.infoRefsFunc(ctx, repoID, service)
	}
	return nil, gitv1.Service_SERVICE_UNSPECIFIED, errors.New("not set up")
}

func (m *mockGitClient) UploadPack(ctx context.Context, repoID string, body []byte) (io.Reader, error) {
	if m.uploadPackFunc != nil {
		return m.uploadPackFunc(ctx, repoID, body)
	}
	return nil, errors.New("not set up")
}

func (m *mockGitClient) ReceivePack(ctx context.Context, repoID string, body io.Reader) ([]byte, error) {
	if m.receivePackFunc != nil {
		return m.receivePackFunc(ctx, repoID, body)
	}
	return nil, errors.New("not set up")
}

type requestContextKey struct{}

func requestWithContextMarker(req *http.Request) (*http.Request, string) {
	const marker = "request-context-marker"
	return req.WithContext(context.WithValue(req.Context(), requestContextKey{}, marker)), marker
}

func assertRequestContext(t *testing.T, ctx context.Context, want string) {
	t.Helper()
	if got, _ := ctx.Value(requestContextKey{}).(string); got != want {
		t.Fatalf("expected request context marker %q, got %q", want, got)
	}
}

// T006: infoRefsHandler — upload-pack advertisement
func TestInfoRefsHandler_UploadPack(t *testing.T) {
	advertisement := []byte("001e# service=git-upload-pack\n0000")
	client := &mockGitClient{
		infoRefsFunc: func(_ context.Context, _ string, svc gitv1.Service) ([]byte, gitv1.Service, error) {
			if svc != gitv1.Service_SERVICE_GIT_UPLOAD_PACK {
				t.Errorf("expected GIT_UPLOAD_PACK, got %v", svc)
			}

			return advertisement, gitv1.Service_SERVICE_GIT_UPLOAD_PACK, nil
		},
	}
	registry := newTestRegistry(t)
	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     newTestStore(),
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})

	req := httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("test-writer", "test-password")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "application/x-git-upload-pack-advertisement" {
		t.Errorf("expected upload-pack Content-Type, got %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("# service=git-upload-pack")) {
		t.Errorf("expected pkt-line service header in body, got: %q", body)
	}
}

func TestGitHTTPAuthenticatesOIDCBearerAndRejectsCredentialConfusion(t *testing.T) {
	issuer := testutil.NewOIDCIssuer(t)
	provider := issuer.Provider(t, "gitstore-git")
	good := issuer.Token(t, "gitstore-git")
	wrongAudience := issuer.Token(t, "different-audience")
	var backendCalls atomic.Int32
	principals := make(chan *auth.Principal, 1)
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(provider),
		testutil.NewAllowAllAuthZ(),
		nil,
	)
	router := NewMux(SmartHttpDeps{
		GitClient: &mockGitClient{
			infoRefsFunc: func(ctx context.Context, _ string, service gitv1.Service) ([]byte, gitv1.Service, error) {
				backendCalls.Add(1)
				principals <- auth.PrincipalFromContext(ctx)
				return []byte("001e# service=git-upload-pack\n0000"), service, nil
			},
		},
		Store: newTestStore(), Logger: zap.NewNop(),
		Ids: apiruntime.NewSequenceIDGenerator(), Registry: registry,
	})
	server := httptest.NewServer(router)
	defer server.Close()
	request := func(t *testing.T, token, scheme string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, server.URL+"/gitstore/catalog/info/refs?service=git-upload-pack", nil)
		require.NoError(t, err)
		if scheme == "basic" {
			req.SetBasicAuth("oidc-user", token)
		} else {
			req.Header.Set("Authorization", scheme+" "+token)
		}
		response, err := server.Client().Do(req)
		require.NoError(t, err)
		return response
	}

	response := request(t, good, "Bearer")
	require.Equal(t, http.StatusOK, response.StatusCode)
	require.Equal(t, "application/x-git-upload-pack-advertisement", response.Header.Get("Content-Type"))
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Contains(t, string(body), "# service=git-upload-pack")
	principal := <-principals
	require.NotNil(t, principal)
	require.Equal(t, "oidc-user", principal.Subject)
	require.Equal(t, "oidc-jwt", principal.AuthMethod)
	require.EqualValues(t, 1, backendCalls.Load())
	for _, test := range []struct {
		name, token, scheme string
	}{
		{"wrong audience", wrongAudience, "Bearer"},
		{"basic password", good, "basic"},
		{"unsupported scheme", good, "Digest"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := request(t, test.token, test.scheme)
			defer response.Body.Close()
			require.Equal(t, http.StatusUnauthorized, response.StatusCode)
			require.EqualValues(t, 1, backendCalls.Load())
		})
	}
}

// T006: infoRefsHandler — receive-pack advertisement
func TestInfoRefsHandler_ReceivePack(t *testing.T) {
	advertisement := []byte("001f# service=git-receive-pack\n0000")
	client := &mockGitClient{
		infoRefsFunc: func(_ context.Context, _ string, svc gitv1.Service) ([]byte, gitv1.Service, error) {
			return advertisement, gitv1.Service_SERVICE_GIT_RECEIVE_PACK, nil
		},
	}
	registry := newTestRegistry(t)

	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     newTestStore(),
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})
	req := httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-receive-pack", nil)
	req.SetBasicAuth("test-writer", "test-password")
	req.SetPathValue("namespace", "gitstore")
	req.SetPathValue("repo", "catalog")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "application/x-git-receive-pack-advertisement" {
		t.Errorf("expected receive-pack Content-Type, got %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("# service=git-receive-pack")) {
		t.Errorf("expected pkt-line service header in body, got: %q", body)
	}
}

// T007: uploadPackHandler — streams response without buffering
func TestUploadPackHandler_StreamsResponse(t *testing.T) {
	chunk1 := []byte("chunk-one-data")
	chunk2 := []byte("chunk-two-data")
	client := &mockGitClient{
		uploadPackFunc: func(_ context.Context, _ string, _ []byte) (io.Reader, error) {
			return io.MultiReader(bytes.NewReader(chunk1), bytes.NewReader(chunk2)), nil
		},
	}
	registry := newTestRegistry(t)

	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     newTestStore(),
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})
	body := strings.NewReader("0011want abc123\n0000")
	req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-upload-pack", body)
	req.SetBasicAuth("test-writer", "test-password")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "application/x-git-upload-pack-result" {
		t.Errorf("expected upload-pack-result Content-Type, got %q", ct)
	}
	if te := resp.Header.Get("Transfer-Encoding"); te != "" {
		t.Errorf("expected net/http to manage transfer encoding, got header %q", te)
	}
	respBody, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(respBody, chunk1) || !bytes.Contains(respBody, chunk2) {
		t.Errorf("expected both chunks in response, got: %q", respBody)
	}
}

func TestHandler_PropagatesRequestContextToGitClient(t *testing.T) {
	registry := newTestRegistry(t)

	t.Run("info refs", func(t *testing.T) {
		client := &mockGitClient{
			infoRefsFunc: func(ctx context.Context, _ string, svc gitv1.Service) ([]byte, gitv1.Service, error) {
				assertRequestContext(t, ctx, "request-context-marker")
				return []byte("001e# service=git-upload-pack\n0000"), svc, nil
			},
		}
		router := NewMux(SmartHttpDeps{
			GitClient: client,
			Store:     newTestStore(),
			Logger:    zap.NewNop(),
			Ids:       apiruntime.NewSequenceIDGenerator(),
			Registry:  registry,
		})
		req := httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-upload-pack", nil)
		req.SetBasicAuth("test-writer", "test-password")
		req, _ = requestWithContextMarker(req)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if resp := w.Result(); resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
	})

	t.Run("upload pack", func(t *testing.T) {
		client := &mockGitClient{
			uploadPackFunc: func(ctx context.Context, _ string, _ []byte) (io.Reader, error) {
				assertRequestContext(t, ctx, "request-context-marker")
				return bytes.NewReader([]byte("pack-result")), nil
			},
		}
		router := NewMux(SmartHttpDeps{
			GitClient: client,
			Store:     newTestStore(),
			Logger:    zap.NewNop(),
			Ids:       apiruntime.NewSequenceIDGenerator(),
			Registry:  registry,
		})
		req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-upload-pack", strings.NewReader("0011want abc123\n0000"))
		req.SetBasicAuth("test-writer", "test-password")
		req, _ = requestWithContextMarker(req)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if resp := w.Result(); resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
	})

	t.Run("receive pack", func(t *testing.T) {
		client := &mockGitClient{
			receivePackFunc: func(ctx context.Context, _ string, _ io.Reader) ([]byte, error) {
				assertRequestContext(t, ctx, "request-context-marker")
				return []byte("report-status"), nil
			},
		}
		router := NewMux(SmartHttpDeps{
			GitClient: client,
			Store:     newTestStore(),
			Logger:    zap.NewNop(),
			Ids:       apiruntime.NewSequenceIDGenerator(),
			Registry:  registry,
		})
		req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-receive-pack", strings.NewReader("pack-body"))
		req.SetBasicAuth("test-writer", "test-password")
		req, _ = requestWithContextMarker(req)
		w := httptest.NewRecorder()

		router.ServeHTTP(w, req)

		if resp := w.Result(); resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
	})
}

// T008: receivePackHandler — pipes request body to gRPC without full buffering
func TestReceivePackHandler_PipesBodyToGRPC(t *testing.T) {
	var receivedBytes []byte
	reportStatus := []byte("0014unpack ok\n00000000")
	client := &mockGitClient{
		receivePackFunc: func(_ context.Context, _ string, body io.Reader) ([]byte, error) {
			receivedBytes, _ = io.ReadAll(body)
			return reportStatus, nil
		},
	}
	registry := newTestRegistry(t)

	packData := []byte("0053\x00\x00\x00\x00\x00\x00\x00\x00refs/heads/main\x00\x00PACK...")
	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     newTestStore(),
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})
	req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-receive-pack", bytes.NewReader(packData))
	req.SetBasicAuth("test-writer", "test-password")
	req.SetPathValue("namespace", "gitstore")
	req.SetPathValue("repo", "catalog")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected 200, got %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if ct != "application/x-git-receive-pack-result" {
		t.Errorf("expected receive-pack-result Content-Type, got %q", ct)
	}
	if !bytes.Equal(receivedBytes, packData) {
		t.Errorf("handler must pipe body bytes unchanged; got %d bytes, want %d", len(receivedBytes), len(packData))
	}
	respBody, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(respBody, reportStatus) {
		t.Errorf("expected report-status in response, got: %q", respBody)
	}
}

// T009: unknown namespace/repo returns 404 with Git pkt-line error
func TestHandler_UnknownRepo_Returns404(t *testing.T) {
	client := &mockGitClient{}
	registry := newTestRegistry(t)

	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     newTestStore(),
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})
	req := httptest.NewRequest(http.MethodGet, "/unknown/repo/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("test-writer", "test-password")
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("ERR repository not found")) {
		t.Errorf("expected 'ERR repository not found' in body, got: %q", body)
	}
}

// T021: RepoResolver returns 404 pkt-line for unknown namespace/repo.
func TestRepoResolverNotFound(t *testing.T) {
	store := &testutil.StubStore{} // both lookups return ErrNotFound by default

	router := NewMux(SmartHttpDeps{
		GitClient: &mockGitClient{},
		Store:     store,
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  newTestRegistry(t),
	})

	req := httptest.NewRequest(http.MethodGet, "/unknown-ns/unknown-repo/info/refs?service=git-upload-pack", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("expected 404, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(body, []byte("ERR repository not found")) {
		t.Errorf("expected ERR repository not found in body, got: %q", body)
	}
}

// T022: RepoResolver stores repoID in gin context for known repo.
func TestRepoResolverSetsContext(t *testing.T) {
	const wantRepoID = "01960000-0000-7000-8000-000000000001"
	var capturedNamespace string
	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "ns-id-1", Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, namespace, _ string) (*datastore.NamespaceMapping, error) {
			capturedNamespace = namespace
			return &datastore.NamespaceMapping{RepositoryID: wantRepoID}, nil
		},
	}

	var capturedRepoID string
	client := &mockGitClient{
		infoRefsFunc: func(ctx context.Context, repoID string, _ gitv1.Service) ([]byte, gitv1.Service, error) {
			capturedRepoID = repoID
			return []byte("001e# service=git-upload-pack\n0000"), gitv1.Service_SERVICE_GIT_UPLOAD_PACK, nil
		},
	}
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&stubAuthNProviderWithPrincipal{
			principal: &auth.Principal{Subject: "reader", AuthMethod: "basic"},
			decision:  auth.Allow("stub-authn", "authenticated"),
		}),
		testutil.NewAllowAllAuthZ(),
		nil,
	)

	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     store,
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})

	req := httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("reader", "password")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d — store lookup may have failed", w.Code)
	}
	if capturedRepoID != wantRepoID {
		t.Errorf("expected repoID %q propagated to git client, got %q", wantRepoID, capturedRepoID)
	}
	if capturedNamespace != "gitstore" {
		t.Errorf("expected immutable namespace name %q, got %q", "gitstore", capturedNamespace)
	}
}

// T023: read-only principal attempting receive-pack is denied 403.
func TestGitHttpAuthorizerReadOnly(t *testing.T) {
	readOnlyPrincipal := &auth.Principal{Subject: "reader", AuthMethod: "basic"}
	stubAuthN := &stubAuthNProviderWithPrincipal{principal: readOnlyPrincipal, decision: auth.Allow("stub", "ok")}
	stubAuthZ := testutil.NewDenyAllAuthZ(t)

	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(stubAuthN),
		stubAuthZ,
		nil,
	)

	const wantRepoID = "01960000-0000-7000-8000-000000000001"
	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "ns-id-1", Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: wantRepoID}, nil
		},
	}

	router := NewMux(SmartHttpDeps{
		GitClient: &mockGitClient{},
		Store:     store,
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})

	req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-receive-pack", strings.NewReader("pack"))
	req.SetBasicAuth("reader", "password")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusForbidden {
		t.Errorf("expected 403 for read-only principal on receive-pack, got %d", w.Code)
	}
}

func TestGitHttpAuthorizerAnonymousDenyChallengesForCredentials(t *testing.T) {
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(anonymous.New()),
		testutil.NewDenyAllAuthZ(t),
		nil,
	)

	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "ns-id-1", Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: "01960000-0000-7000-8000-000000000001"}, nil
		},
	}

	router := NewMux(SmartHttpDeps{
		GitClient: &mockGitClient{}, Store: store, Logger: zap.NewNop(),
		Ids: apiruntime.NewSequenceIDGenerator(), Registry: registry,
	})
	req := httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-upload-pack", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, `Basic realm="GitStore"`, w.Header().Get("WWW-Authenticate"))
}

// TestGitHttpAuthorizerAnonymousReceivePackDiscoveryChallengesForCredentials
// covers the info/refs discovery request for git-receive-pack (used by
// `git push` before the actual push), which is disambiguated from
// git-upload-pack discovery by the ?service= query param rather than the
// URL path. An anonymous request must be classified as a write and receive
// a 401 (so Git retries with embedded credentials), never a 503 — a
// regression previously missed because existing coverage only exercised
// anonymous-deny for the upload-pack (?service=git-upload-pack) discovery
// path and the standalone infoRefsHandler in isolation from the authorizer.
func TestGitHttpAuthorizerAnonymousReceivePackDiscoveryChallengesForCredentials(t *testing.T) {
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(anonymous.New()),
		testutil.NewDenyAllAuthZ(t),
		nil,
	)

	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "ns-id-1", Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: "01960000-0000-7000-8000-000000000001"}, nil
		},
	}

	router := NewMux(SmartHttpDeps{
		GitClient: &mockGitClient{}, Store: store, Logger: zap.NewNop(),
		Ids: apiruntime.NewSequenceIDGenerator(), Registry: registry,
	})
	req := httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-receive-pack", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, `Basic realm="GitStore"`, w.Header().Get("WWW-Authenticate"))
}

func TestGitHttpAuthorizerMarksPolicyApprovedAnonymousRead(t *testing.T) {
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(anonymous.New()),
		testutil.NewAllowAllAuthZ(),
		nil,
	)
	const wantRepoID = "01960000-0000-7000-8000-000000000001"
	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "ns-id-1", Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: wantRepoID}, nil
		},
	}
	client := &mockGitClient{
		infoRefsFunc: func(ctx context.Context, _ string, _ gitv1.Service) ([]byte, gitv1.Service, error) {
			assert.True(t, auth.AuthorizedAnonymousFromContext(ctx))
			return []byte("001e# service=git-upload-pack\n0000"), gitv1.Service_SERVICE_GIT_UPLOAD_PACK, nil
		},
	}
	router := NewMux(SmartHttpDeps{
		GitClient: client, Store: store, Logger: zap.NewNop(),
		Ids: apiruntime.NewSequenceIDGenerator(), Registry: registry,
	})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-upload-pack", nil))
	assert.Equal(t, http.StatusOK, w.Code)
}

// TestGitHttpAuthorizerAllowAllAnonymousWriteChallengesForCredentials reproduces
// the scenario where the configured AuthZ provider is misconfigured (or
// intentionally permissive, e.g. "allow-all" in local dev) and approves an
// anonymous write at the GitHttpAuthorizer layer. gitclient.RequestAuthorization
// enforces a defense-in-depth invariant that anonymous principals are never
// approved for a write action regardless of that upstream decision, and the
// resulting error must surface as 401 (prompting Git to retry with
// credentials) rather than a blanket 503, or a plain `git push` against a
// dev stack with an over-permissive AuthZ provider hangs on a 503 that Git
// cannot recover from.
func TestGitHttpAuthorizerAllowAllAnonymousWriteChallengesForCredentials(t *testing.T) {
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(anonymous.New()),
		testutil.NewAllowAllAuthZ(),
		nil,
	)
	const wantRepoID = "01960000-0000-7000-8000-000000000001"
	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "ns-id-1", Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: wantRepoID}, nil
		},
	}
	// Calls the real gitclient.RequestAuthorization so this test exercises the
	// actual defense-in-depth invariant rather than a stubbed-out approximation.
	client := &mockGitClient{
		infoRefsFunc: func(ctx context.Context, repoID string, service gitv1.Service) ([]byte, gitv1.Service, error) {
			action := "repository.contents.read"
			if service == gitv1.Service_SERVICE_GIT_RECEIVE_PACK {
				action = "repository.contents.write"
			}
			if _, err := gitclient.RequestAuthorization(ctx, action, repoID); err != nil {
				return nil, gitv1.Service_SERVICE_UNSPECIFIED, err
			}
			return []byte("001e# service=git-receive-pack\n0000"), gitv1.Service_SERVICE_GIT_RECEIVE_PACK, nil
		},
	}
	router := NewMux(SmartHttpDeps{
		GitClient: client, Store: store, Logger: zap.NewNop(),
		Ids: apiruntime.NewSequenceIDGenerator(), Registry: registry,
	})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-receive-pack", nil))

	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, `Basic realm="GitStore"`, w.Header().Get("WWW-Authenticate"))
}

// T024: write-capable principal on receive-pack passes through.
func TestGitHttpAuthorizerWriteAllowed(t *testing.T) {
	writePrincipal := &auth.Principal{Subject: "writer", AuthMethod: "basic"}
	stubAuthN := &stubAuthNProviderWithPrincipal{principal: writePrincipal, decision: auth.Allow("stub", "ok")}
	stubAuthZ := testutil.NewAllowAllAuthZ()

	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(stubAuthN),
		stubAuthZ,
		nil,
	)

	const wantRepoID = "01960000-0000-7000-8000-000000000001"
	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			return &datastore.Repository{UID: id, Name: "catalog", Namespace: "gitstore"}, nil
		},
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: "ns-id-1", Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: wantRepoID}, nil
		},
	}

	client := &mockGitClient{
		receivePackFunc: func(_ context.Context, _ string, _ io.Reader) ([]byte, error) {
			return []byte("0014unpack ok\n00000000"), nil
		},
	}

	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     store,
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})

	req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-receive-pack", strings.NewReader("pack"))
	req.SetBasicAuth("writer", "password")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("expected 200 for write-capable principal on receive-pack, got %d", w.Code)
	}
}

// T025: GitHttpAuthorizer without RepoResolver having run returns 500.
// This test exercises the middleware directly without RepoResolver in chain.
func TestGitHttpAuthorizerMissingContext(t *testing.T) {
	stubAuthZ := testutil.NewAllowAllAuthZ()
	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(anonymous.New()),
		stubAuthZ,
		nil,
	)

	authMiddleware := security.NewAuthorize(registry, zap.NewNop())
	r := gin.New()
	r.POST("/:namespace/:repo/git-receive-pack", authMiddleware.GitHttpAuthorizer, func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-receive-pack", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusInternalServerError {
		t.Errorf("expected 500 when repoID not set in context, got %d", w.Code)
	}
}

// stubAuthNProviderWithPrincipal always returns a fixed principal.
type stubAuthNProviderWithPrincipal struct {
	principal *auth.Principal
	decision  auth.Decision
}

func (s *stubAuthNProviderWithPrincipal) Name() string { return "stub-authn" }
func (s *stubAuthNProviderWithPrincipal) Capabilities() auth.Capability {
	return auth.CapAuthenticate
}
func (s *stubAuthNProviderWithPrincipal) Authenticate(_ context.Context, _ auth.AuthRequest) (*auth.Principal, auth.Decision, error) {
	return s.principal, s.decision, nil
}
func (s *stubAuthNProviderWithPrincipal) RevokeSession(_ context.Context, _ string, _ time.Time) error {
	return nil
}
func (s *stubAuthNProviderWithPrincipal) RefreshSession(_ context.Context, _ string) (string, time.Time, error) {
	return "", time.Time{}, auth.ErrNotSupported
}
func (s *stubAuthNProviderWithPrincipal) IssueSession(_ context.Context, _ string) (string, time.Time, error) {
	return "", time.Time{}, auth.ErrNotSupported
}

// T036: receivePackHandler passes PushContext (stored in gin context by PushContextInserter) to ReceivePack.
func TestReceivePackAttachesPushContext(t *testing.T) {
	const repoID = "01960000-0000-7000-8000-000000000001"
	const nsID = "ns-id-1"

	store := &testutil.StubStore{
		GetNamespaceByNameFunc: func(_ context.Context, id string) (*datastore.Namespace, error) {
			return &datastore.Namespace{UID: nsID, Name: id}, nil
		},
		LookupRepositoryFunc: func(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
			return &datastore.NamespaceMapping{RepositoryID: repoID}, nil
		},
		GetRepositoryFunc: func(_ context.Context, _ string) (*datastore.Repository, error) {
			return &datastore.Repository{
				UID:              repoID,
				Namespace:        nsID,
				Name:             "catalog",
				MaxPackSizeBytes: 52428800,
				MaxFileSizeBytes: 10485760,
			}, nil
		},
	}

	var capturedCtx context.Context
	client := &mockGitClient{
		receivePackFunc: func(ctx context.Context, _ string, _ io.Reader) ([]byte, error) {
			capturedCtx = ctx
			return []byte("0014unpack ok\n00000000"), nil
		},
	}

	writePrincipal := &auth.Principal{Subject: "writer", AuthMethod: "basic"}
	stubAuthN := &stubAuthNProviderWithPrincipal{principal: writePrincipal, decision: auth.Allow("stub", "ok")}
	stubAuthZ := testutil.NewAllowAllAuthZ()

	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(stubAuthN),
		stubAuthZ,
		nil,
	)

	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     store,
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})

	req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-receive-pack", strings.NewReader("pack-body"))
	req.SetBasicAuth("writer", "password")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	require.NotNil(t, capturedCtx, "ReceivePack must have been called")
	pc := gitclient.PushContextFromContext(capturedCtx)
	require.NotNil(t, pc, "PushContext must be in context passed to ReceivePack")
	assert.Equal(t, repoID, pc.RepositoryId)
	require.NotNil(t, pc.Authorization)
	require.NotNil(t, pc.Authorization.Actor)
	assert.Equal(t, "writer", pc.Authorization.Actor.Subject)
	assert.Equal(t, "basic", pc.Authorization.Actor.AuthMethod)
	assert.Equal(t, repoID, pc.Authorization.RepositoryId)
	assert.Equal(t, "repository.contents.write", pc.Authorization.Action)
	assert.Equal(t, "gitstore", pc.Namespace)
	assert.Equal(t, "catalog", pc.RepositoryName)
	assert.Equal(t, int64(52428800), pc.Policy.MaxPackSizeBytes)
	assert.Equal(t, int64(10485760), pc.Policy.MaxFileSizeBytes)
}

// T010: gRPC unavailability returns 503 with Git pkt-line error, no retry
func TestHandler_GRPCUnavailable_Returns503(t *testing.T) {
	callCount := 0
	client := &mockGitClient{
		infoRefsFunc: func(_ context.Context, _ string, _ gitv1.Service) ([]byte, gitv1.Service, error) {
			callCount++
			return nil, gitv1.Service_SERVICE_UNSPECIFIED, errors.New("connection refused")
		},
	}
	registry := newTestRegistry(t)

	router := NewMux(SmartHttpDeps{
		GitClient: client,
		Store:     newTestStore(),
		Logger:    zap.NewNop(),
		Ids:       apiruntime.NewSequenceIDGenerator(),
		Registry:  registry,
	})
	req := httptest.NewRequest(http.MethodGet, "/gitstore/catalog/info/refs?service=git-upload-pack", nil)
	w := httptest.NewRecorder()

	router.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("expected 503, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	defer func(Body io.ReadCloser) {
		err := Body.Close()
		if err != nil {
			t.Error(err)
		}
	}(resp.Body)
	if !bytes.Contains(body, []byte("ERR service unavailable")) {
		t.Errorf("expected 'ERR service unavailable' in body, got: %q", body)
	}
	if callCount != 1 {
		t.Errorf("expected exactly 1 attempt (no retry), got %d", callCount)
	}
}
