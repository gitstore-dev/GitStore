// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const namespaceContractSystemRepository = "gitstore-system"

var namespaceContractServer struct {
	mu     sync.Mutex
	refs   int
	apiURL string
	cmd    *exec.Cmd
}

type namespaceContractHarness struct {
	t      *testing.T
	apiURL string
	token  string
}

type namespaceContractNamespace struct {
	ID         string                           `json:"id"`
	APIVersion string                           `json:"apiVersion"`
	Kind       string                           `json:"kind"`
	Metadata   *namespaceContractNamespaceMeta  `json:"metadata"`
	Spec       *namespaceContractNamespaceSpec  `json:"spec"`
	Status     *namespaceContractNamespaceState `json:"status"`
	Body       *string                          `json:"body"`
}

type namespaceContractNamespaceMeta struct {
	Name              string                            `json:"name"`
	Labels            map[string]any                    `json:"labels"`
	Annotations       map[string]any                    `json:"annotations"`
	UID               string                            `json:"uid"`
	ResourceVersion   string                            `json:"resourceVersion"`
	Generation        int                               `json:"generation"`
	CreationTimestamp string                            `json:"creationTimestamp"`
	Revision          *string                           `json:"revision"`
	OwnerReferences   []namespaceContractOwnerReference `json:"ownerReferences"`
	Finalizers        []string                          `json:"finalizers"`
}

type namespaceContractOwnerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
}

type namespaceContractNamespaceSpec struct {
	Title              *string                              `json:"title"`
	Tier               string                               `json:"tier"`
	RepositoryDefaults *namespaceContractRepositoryDefaults `json:"repositoryDefaults"`
	PushPolicyDefaults *namespaceContractPushPolicyDefaults `json:"pushPolicyDefaults"`
}

type namespaceContractRepositoryDefaults struct {
	Visibility    *string `json:"visibility"`
	DefaultBranch *string `json:"defaultBranch"`
}

type namespaceContractPushPolicyDefaults struct {
	MaxPackSizeBytes *int64 `json:"maxPackSizeBytes"`
	MaxFileSizeBytes *int64 `json:"maxFileSizeBytes"`
}

type namespaceContractNamespaceState struct {
	ObservedGeneration  int                                `json:"observedGeneration"`
	LastAppliedRevision *string                            `json:"lastAppliedRevision"`
	Conditions          []namespaceContractStatusCondition `json:"conditions"`
}

type namespaceContractStatusCondition struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

func newNamespaceContractHarness(t *testing.T) *namespaceContractHarness {
	t.Helper()
	apiURL := acquireNamespaceContractAPI(t)
	return &namespaceContractHarness{
		t:      t,
		apiURL: apiURL,
		token:  namespaceContractBootstrapToken(t, apiURL),
	}
}

func acquireNamespaceContractAPI(t *testing.T) string {
	t.Helper()
	namespaceContractServer.mu.Lock()
	defer namespaceContractServer.mu.Unlock()

	if namespaceContractServer.cmd == nil {
		apiURL, cmd, _ := startNamespaceContractAPIServer(t)
		namespaceContractServer.apiURL = apiURL
		namespaceContractServer.cmd = cmd
	}
	namespaceContractServer.refs++
	t.Cleanup(func() {
		releaseNamespaceContractAPI(t)
	})
	return namespaceContractServer.apiURL
}

func releaseNamespaceContractAPI(t *testing.T) {
	t.Helper()
	namespaceContractServer.mu.Lock()
	defer namespaceContractServer.mu.Unlock()

	if namespaceContractServer.refs > 0 {
		namespaceContractServer.refs--
	}
	if namespaceContractServer.refs != 0 || namespaceContractServer.cmd == nil {
		return
	}

	cmd := namespaceContractServer.cmd
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	namespaceContractServer.apiURL = ""
	namespaceContractServer.cmd = nil
}

func startNamespaceContractAPIServer(t *testing.T) (string, *exec.Cmd, *bytes.Buffer) {
	t.Helper()

	port := namespaceContractFreePort(t)
	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	apiDir := filepath.Join(repoRoot, "gitstore-api")
	apiURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	helperPath := filepath.Join(apiDir, "namespace_contract_server_helper.go")
	helperBinary := filepath.Join(apiDir, "namespace_contract_server_helper_bin")
	source := `package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/app"
	authpkg "github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountassertion"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountjwt"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/wsregistry"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type mockGitWriter struct {
	mu sync.Mutex
	seq int
	heads map[string]string
	trees map[string]map[string][]byte
}

// namespaceOwnerAuthZ mirrors namespace-scoped authorization: a non-admin
// subject may act on categories only in a namespace it owns.
type namespaceOwnerAuthZ struct {
	store datastore.Datastore
}

func (*namespaceOwnerAuthZ) Name() string { return "namespace-owner-test" }

func (n *namespaceOwnerAuthZ) Authorize(
	ctx context.Context,
	principal *authpkg.Principal,
	_ string,
	resource authpkg.ResourceContext,
) (authpkg.Decision, error) {
	if principal.Subject == "admin" {
		return authpkg.Allow("namespace-owner-test", "administrator"), nil
	}
	if namespace, _ := resource.Attrs["namespace"].(string); resource.Kind == "categoryTaxonomy" && namespace != "" {
		if ns, err := n.store.GetNamespaceByName(ctx, namespace); err == nil && ns.EffectiveOwnerSub() != "" && ns.EffectiveOwnerSub() != principal.Subject {
			return authpkg.Deny("namespace-owner-test", "namespace belongs to another user"), nil
		}
	}
	if resource.OwnerSub != "" && resource.OwnerSub != principal.Subject {
		return authpkg.Deny("namespace-owner-test", "resource belongs to another user"), nil
	}
	return authpkg.Allow("namespace-owner-test", "owner or unowned resource"), nil
}

func (m *mockGitWriter) CommitFile(ctx context.Context, p gitclient.CommitFileParams) (string, error) {
	return m.CommitFileForRepo(ctx, "", p)
}

func (m *mockGitWriter) write(repo, path string, content []byte) string {
	if m.heads == nil { m.heads = map[string]string{}; m.trees = map[string]map[string][]byte{} }
	tree := map[string][]byte{}
	for path, content := range m.trees[m.heads[repo]] { tree[path] = content }
	if content == nil { delete(tree, path) } else { tree[path] = append([]byte(nil), content...) }
	m.seq++
	commit := fmt.Sprintf("%040x", m.seq)
	m.trees[commit], m.heads[repo] = tree, commit
	return commit
}

func (m *mockGitWriter) CommitFileForRepo(_ context.Context, repo string, p gitclient.CommitFileParams) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.write(repo, p.Path, p.Content), nil
}

func (m *mockGitWriter) DeleteFileForRepo(_ context.Context, repo string, p gitclient.DeleteFileParams) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.ExpectedCommitSHA != "" && p.ExpectedCommitSHA != m.heads[repo] { return "", status.Error(codes.Aborted, "revision changed") }
	return m.write(repo, p.Path, nil), nil
}

func (m *mockGitWriter) ResolveRefForRepo(_ context.Context, repo string, _ string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.heads[repo], nil
}

func (m *mockGitWriter) ReadFileForRepo(_ context.Context, repo, path, ref string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.HasPrefix(ref, "refs/") || ref == "HEAD" { ref = m.heads[repo] }
	content, ok := m.trees[ref][path]
	if !ok { return nil, status.Error(codes.NotFound, "file not found") }
	return append([]byte(nil), content...), nil
}

func (m *mockGitWriter) ListFiles(_ context.Context, repo, prefix, ref string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.HasPrefix(ref, "refs/") || ref == "HEAD" { ref = m.heads[repo] }
	var paths []string
	for path := range m.trees[ref] { if strings.HasPrefix(path, prefix) { paths = append(paths, path) } }
	sort.Strings(paths)
	return paths, nil
}

func (m *mockGitWriter) ReadFile(ctx context.Context, repo, path, ref string) ([]byte, error) {
	return m.ReadFileForRepo(ctx, repo, path, ref)
}

func (m *mockGitWriter) ResolveRef(ctx context.Context, repo, ref string) (string, error) {
	return m.ResolveRefForRepo(ctx, repo, ref)
}

func (m *mockGitWriter) DeleteFile(ctx context.Context, p gitclient.DeleteFileParams) (string, error) {
	return m.DeleteFileForRepo(ctx, "", p)
}

func (m *mockGitWriter) CreateTag(_ context.Context, _ gitclient.CreateTagParams) (string, error) {
	return "tag123", nil
}

func (m *mockGitWriter) CreateRepository(_ context.Context, repositoryID, _ string) (string, error) {
	return "/data/00/00/" + repositoryID + ".git", nil
}

func (m *mockGitWriter) DeleteRepository(_ context.Context, _ string) error {
	return nil
}

func main() {
	_, signingKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		panic(err)
	}
	signingKeyDER, err := x509.MarshalPKCS8PrivateKey(signingKey)
	if err != nil {
		panic(err)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("admin123"), bcrypt.MinCost)
	if err != nil {
		panic(err)
	}
	usersFile := filepath.Join(os.TempDir(), fmt.Sprintf("gitstore-namespace-contract-users-%d.yaml", os.Getpid()))
	userHash := string(hash)
	usersYAML := "apiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n" +
		"  admin:\n    id: 00000000-0000-4000-8000-000000000001\n    kind: Staff\n    passwordHash: \"" + userHash + "\"\n    fullName: Admin\n    primaryEmail: admin@example.com\n" +
		"  alice:\n    id: 00000000-0000-4000-8000-000000000002\n    kind: Staff\n    passwordHash: \"" + userHash + "\"\n    fullName: Alice\n    primaryEmail: alice@example.com\n" +
		"  bob:\n    id: 00000000-0000-4000-8000-000000000003\n    kind: Staff\n    passwordHash: \"" + userHash + "\"\n    fullName: Bob\n    primaryEmail: bob@example.com\n"
	if err := os.WriteFile(usersFile, []byte(usersYAML), 0600); err != nil {
		panic(err)
	}
	cfg := config.AuthConfig{
		StaticUsers: config.StaticUsersConfig{
			UsersFile: usersFile,
			JWT: config.JWTConfig{
				Secret: "namespace-contract-secret",
				Issuer: "gitstore",
				TTL:    2 * time.Hour,
			},
		},
		ServiceAccount: config.ServiceAccountConfig{
			Audience:   "gitstore-api",
			SigningKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: signingKeyDER})),
		},
	}
	staticUsers, err := staticusers.New(cfg, zap.NewNop())
	if err != nil {
		panic(err)
	}
	defer staticUsers.Shutdown()

	store, err := memdb.New()
	if err != nil {
		panic(err)
	}
	assertionProvider, err := serviceaccountassertion.New(cfg.ServiceAccount, store, zap.NewNop())
	if err != nil {
		panic(err)
	}
	accessTokenProvider, err := serviceaccountjwt.New(cfg.ServiceAccount, store, zap.NewNop())
	if err != nil {
		panic(err)
	}
	defer accessTokenProvider.Shutdown()
	registry := authpkg.NewProviderRegistry(
		authpkg.NewChainedAuthN(staticUsers, assertionProvider, accessTokenProvider, anonymous.New()),
		&namespaceOwnerAuthZ{store: store},
		nil,
	)
	ids := apiruntime.NewSequenceIDGenerator()
	now := time.Now().UTC()
	systemNamespace := &datastore.Namespace{
		UID:               ids.NewID(),
		Name:              "gitstore-system",
		Title:             "GitStore System",
		Tier:              datastore.NamespaceTierOrganization,
		CreationTimestamp: now,
		CreationActor:     "system",
		UpdateTimestamp:   now,
		UpdateActor:       "system",
	}
	if err := store.CreateNamespace(context.Background(), systemNamespace); err != nil {
		panic(err)
	}
	systemRepository := &datastore.Repository{
		UID:               ids.NewID(),
		Namespace:         systemNamespace.Name,
		Name:              "gitstore-system",
		DefaultBranch:     "main",
		StorageClass:      "system",
		CreationTimestamp: now,
		CreationActor:     "system",
		UpdateTimestamp:   now,
		UpdateActor:       "system",
	}
	if err := store.CreateRepository(context.Background(), systemRepository); err != nil {
		panic(err)
	}
	if err := store.CreateNamespaceMapping(context.Background(), &datastore.NamespaceMapping{
		Namespace:    systemNamespace.Name,
		Name:         systemRepository.Name,
		RepositoryID: systemRepository.UID,
	}); err != nil {
		panic(err)
	}
	gitWriter := &mockGitWriter{}
	committedAdmitter, err := cataloggrpc.NewServer(cataloggrpc.ServerDeps{
		Registry:    registry,
		Store:       store,
		GitReader:   gitWriter,
		Logger:      zap.NewNop(),
		IDGenerator: ids,
	})
	if err != nil {
		panic(err)
	}
	handler, err := app.NewGraphQLHandler(app.GraphQLHandlerDeps{
		Store:     store,
		GitWriter: gitWriter,
		Logger:    zap.NewNop(),
		Registry:  registry,
		IDs:       ids,
		CommittedManifestAdmitter: committedAdmitter,
		ServiceAccountAudience: cfg.ServiceAccount.Audience,
		ConnectionRegistry: wsregistry.New(),
	})
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", handler)
	mux.HandleFunc("/__test/resource-body", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		namespace := r.URL.Query().Get("namespace")
		name := r.URL.Query().Get("name")
		switch r.URL.Query().Get("kind") {
		case "Namespace":
			resource, err := store.GetNamespaceByName(r.Context(), name)
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			expected := resource.ResourceVersion
			resource.Body = string(body)
			datastore.AdvanceNamespaceSpecVersion(resource)
			err = store.UpdateNamespace(r.Context(), resource, expected)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		case "Repository":
			mapping, err := store.LookupRepository(r.Context(), namespace, name)
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			resource, err := store.GetRepository(r.Context(), mapping.RepositoryID)
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			expected := resource.ResourceVersion
			resource.Body = string(body)
			datastore.AdvanceRepositorySpecVersion(resource)
			err = store.UpdateRepository(r.Context(), resource, expected)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		default:
			http.Error(w, "unknown kind", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	server := &http.Server{
		Addr:    "127.0.0.1:" + os.Getenv("NAMESPACE_CONTRACT_TEST_PORT"),
		Handler: mux,
	}
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(helperPath, []byte(source), 0o600); err != nil {
		t.Fatalf("write local GraphQL helper server: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove(helperPath)
		_ = os.Remove(helperBinary)
	})

	build := exec.Command("go", "build", "-o", helperBinary, "./namespace_contract_server_helper.go")
	build.Dir = apiDir
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build local GraphQL helper server: %v\n%s", err, out)
	}

	cmd := exec.Command(helperBinary)
	cmd.Dir = apiDir
	cmd.Env = append(os.Environ(),
		"NAMESPACE_CONTRACT_TEST_PORT="+strconv.Itoa(port),
	)
	logs := &bytes.Buffer{}
	cmd.Stdout = logs
	cmd.Stderr = logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("start current GraphQL API server: %v", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(apiURL + "/admin/playground")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return apiURL, cmd, logs
			}
		}
		if cmd.ProcessState != nil && cmd.ProcessState.Exited() {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	t.Fatalf("current GraphQL API server did not become ready at %s\n%s", apiURL, logs.String())
	return "", nil, nil
}

func namespaceContractFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate local port: %v", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func namespaceContractBootstrapToken(t *testing.T, apiURL string) string {
	t.Helper()
	return namespaceContractLoginURL(t, apiURL, "admin", "admin123")
}

func namespaceContractLogin(t *testing.T, h *namespaceContractHarness, username, password string) string {
	t.Helper()
	return namespaceContractLoginURL(t, h.apiURL, username, password)
}

func namespaceContractLoginURL(t *testing.T, apiURL, username, password string) string {
	t.Helper()
	resp := gqlQueryWithURL(t, apiURL, "", `
		mutation($input: LoginInput!) {
			login(input: $input) {
				token {
					accessToken
					tokenType
				}
			}
		}
	`, map[string]any{"input": map[string]any{
		"username": username,
		"password": password,
	}})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql login errors: %s", namespaceContractErrors(resp.Errors))
	}

	var data struct {
		Login *struct {
			Token struct {
				AccessToken string `json:"accessToken"`
				TokenType   string `json:"tokenType"`
			} `json:"token"`
		} `json:"login"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal login response: %v", err)
	}
	if data.Login == nil || data.Login.Token.AccessToken == "" {
		t.Fatal("login returned no access token")
	}
	if data.Login.Token.TokenType != "Bearer" {
		t.Fatalf("login token type = %q, want %q", data.Login.Token.TokenType, "Bearer")
	}
	return data.Login.Token.AccessToken
}

func gqlQueryWithURL(t *testing.T, apiURL, token, query string, vars map[string]any) gqlResponse {
	t.Helper()
	body, err := json.Marshal(gqlRequest{Query: query, Variables: vars})
	if err != nil {
		t.Fatalf("marshal gql request: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, apiURL+"/admin/graphql", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build graphql request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("graphql request failed: %v — is the stack up? (API_URL=%s)", err, apiURL)
	}
	defer resp.Body.Close()

	var gqlResp gqlResponse
	if err := json.NewDecoder(resp.Body).Decode(&gqlResp); err != nil {
		t.Fatalf("decode gql response: %v", err)
	}
	gqlResp.Status = resp.StatusCode
	return gqlResp
}

func (h *namespaceContractHarness) gql(query string, vars map[string]any) gqlResponse {
	h.t.Helper()
	return gqlQueryWithURL(h.t, h.apiURL, h.token, query, vars)
}

func (h *namespaceContractHarness) gqlAnonymous(query string, vars map[string]any) gqlResponse {
	h.t.Helper()
	return gqlQueryWithURL(h.t, h.apiURL, "", query, vars)
}

func (h *namespaceContractHarness) gqlWithToken(token, query string, vars map[string]any) gqlResponse {
	h.t.Helper()
	return gqlQueryWithURL(h.t, h.apiURL, token, query, vars)
}

func (h *namespaceContractHarness) setResourceBody(kind, namespace, name, body string) {
	h.t.Helper()
	endpoint := h.apiURL + "/__test/resource-body?kind=" + url.QueryEscape(kind) +
		"&namespace=" + url.QueryEscape(namespace) + "&name=" + url.QueryEscape(name)
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewBufferString(body))
	if err != nil {
		h.t.Fatalf("build body fixture request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatalf("set %s body: %v", kind, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		h.t.Fatalf("set %s body status = %d, want %d", kind, resp.StatusCode, http.StatusNoContent)
	}
}

func namespaceContractErrors(errs []json.RawMessage) string {
	if len(errs) == 0 {
		return ""
	}
	parts := make([][]byte, 0, len(errs))
	for _, err := range errs {
		parts = append(parts, err)
	}
	return string(bytes.Join(parts, []byte("; ")))
}

func namespaceContractStringPtr(s string) *string {
	return &s
}

func assertNamespaceContractShape(t *testing.T, got *namespaceContractNamespace, identifier string, title *string, tier string) {
	t.Helper()
	if got == nil {
		t.Fatal("namespace payload is nil")
	}
	if got.APIVersion != "gitstore.dev/v1beta1" {
		t.Fatalf("apiVersion = %q, want %q", got.APIVersion, "gitstore.dev/v1beta1")
	}
	if got.Kind != "Namespace" {
		t.Fatalf("kind = %q, want %q", got.Kind, "Namespace")
	}
	if got.Metadata == nil {
		t.Fatal("metadata is nil")
	}
	if got.Metadata.Name != identifier {
		t.Fatalf("metadata.name = %q, want %q", got.Metadata.Name, identifier)
	}
	if got.Metadata.UID == "" {
		t.Fatal("metadata.uid is empty")
	}
	if got.Metadata.ResourceVersion != "1" {
		t.Fatalf("metadata.resourceVersion = %q, want %q", got.Metadata.ResourceVersion, "1")
	}
	if got.Metadata.Generation != 1 {
		t.Fatalf("metadata.generation = %d, want %d", got.Metadata.Generation, 1)
	}
	if got.Metadata.CreationTimestamp == "" {
		t.Fatal("metadata.creationTimestamp is empty")
	}
	if got.Spec == nil {
		t.Fatal("spec is nil")
	}
	if got.Spec.Tier != tier {
		t.Fatalf("spec.tier = %q, want %q", got.Spec.Tier, tier)
	}
	if title != nil {
		if got.Spec.Title == nil || *got.Spec.Title != *title {
			t.Fatalf("spec.title = %v, want %q", got.Spec.Title, *title)
		}
	}
	if got.Spec.RepositoryDefaults != nil {
		t.Fatalf("spec.repositoryDefaults = %+v, want nil", got.Spec.RepositoryDefaults)
	}
	if got.Spec.PushPolicyDefaults != nil {
		t.Fatalf("spec.pushPolicyDefaults = %+v, want nil", got.Spec.PushPolicyDefaults)
	}
	if got.Status == nil {
		t.Fatal("status is nil")
	}
	if got.Status.ObservedGeneration != 1 {
		t.Fatalf("status.observedGeneration = %d, want %d", got.Status.ObservedGeneration, 1)
	}
	require.NotNil(t, got.Status.LastAppliedRevision)
	require.Regexp(t, `^main@sha1:[0-9a-f]{40}$`, *got.Status.LastAppliedRevision)
	if len(got.Status.Conditions) != 1 ||
		got.Status.Conditions[0].Type != "AdmissionAccepted" ||
		got.Status.Conditions[0].Status != "TRUE" {
		t.Fatalf("status.conditions = %+v, want AdmissionAccepted=TRUE", got.Status.Conditions)
	}
}

func (h *namespaceContractHarness) cleanupNamespace(identifier string) {
	h.t.Helper()

	namespaceID, ok := h.lookupNamespaceID(identifier)
	if !ok {
		return
	}
	resp := h.gql(`mutation($id: ID!) { deleteNamespace(input: {id: $id}) { namespace { id } outcome } }`, map[string]any{"id": namespaceID})
	if len(resp.Errors) > 0 {
		h.t.Logf("cleanup deleteNamespace(%s) errors: %s", identifier, namespaceContractErrors(resp.Errors))
	}
}

func (h *namespaceContractHarness) lookupNamespaceID(identifier string) (string, bool) {
	h.t.Helper()
	resp := h.gql(`query($name: String!) { namespace(by: {name: $name}) { id } }`, map[string]any{"name": identifier})
	if len(resp.Errors) > 0 {
		return "", false
	}
	var data struct {
		Namespace *struct {
			ID string `json:"id"`
		} `json:"namespace"`
	}
	if json.Unmarshal(resp.Data, &data) != nil || data.Namespace == nil || data.Namespace.ID == "" {
		return "", false
	}
	return data.Namespace.ID, true
}

func (h *namespaceContractHarness) lookupRepositoryID(namespace, name string) (string, bool) {
	h.t.Helper()
	resp := h.gql(`
		query($namespace: String!, $name: String!) {
			repository(by: {namespacePath: {namespace: $namespace, name: $name}}) {
				id
			}
		}
	`, map[string]any{"namespace": namespace, "name": name})
	if len(resp.Errors) > 0 {
		h.t.Logf("repository lookup errors for %s/%s: %s", namespace, name, namespaceContractErrors(resp.Errors))
		return "", false
	}

	var data struct {
		Repository *struct {
			ID string `json:"id"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		h.t.Logf("unmarshal repository lookup for %s/%s: %v", namespace, name, err)
		return "", false
	}
	if data.Repository == nil || data.Repository.ID == "" {
		return "", false
	}
	return data.Repository.ID, true
}

func (h *namespaceContractHarness) requireSystemDeletionRejected(namespace string) {
	h.t.Helper()
	repoID, ok := h.lookupRepositoryID(namespace, namespaceContractSystemRepository)
	if !ok {
		h.t.Fatalf("system repository %q not found in namespace %q", namespaceContractSystemRepository, namespace)
	}

	if errors := h.deleteRepositoryAndComplete(repoID); len(errors) == 0 {
		h.t.Fatal("direct system repository deletion unexpectedly succeeded")
	}
}

func (h *namespaceContractHarness) deleteRepositoryAndComplete(repoID string) []json.RawMessage {
	h.t.Helper()
	resp := h.gql(`
		mutation($repositoryID: ID!) {
			deleteRepository(input: {id: $repositoryID}) {
				repository { id }
			}
		}
	`, map[string]any{"repositoryID": repoID})
	if len(resp.Errors) > 0 {
		return resp.Errors
	}

	var data struct {
		DeleteRepository *struct {
			Repository *struct {
				ID string `json:"id"`
			} `json:"repository"`
		} `json:"deleteRepository"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		return []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"message":%q}`, err.Error()))}
	}
	if data.DeleteRepository == nil || data.DeleteRepository.Repository == nil || data.DeleteRepository.Repository.ID != repoID {
		return []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"message":%q}`, fmt.Sprintf("deleteRepository returned %+v, want repository.id %q", data.DeleteRepository, repoID)))}
	}

	resp = h.gql(`
		query($repositoryID: ID!) {
			repository(by: {id: $repositoryID}) {
				metadata { namespace name resourceVersion }
			}
		}
	`, map[string]any{"repositoryID": repoID})
	if len(resp.Errors) > 0 {
		return resp.Errors
	}
	var current struct {
		Repository struct {
			Metadata struct {
				Namespace       string `json:"namespace"`
				Name            string `json:"name"`
				ResourceVersion string `json:"resourceVersion"`
			} `json:"metadata"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(resp.Data, &current); err != nil {
		return []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"message":%q}`, err.Error()))}
	}
	resp = h.gql(`
		mutation($namespace: String!, $name: String!, $resourceVersion: String!, $uid: ID!) {
			completeRepositoryDeletion(input: {
				namespace: $namespace
				name: $name
				resourceVersion: $resourceVersion
				id: $uid
			}) { id }
		}
	`, map[string]any{
		"namespace":       current.Repository.Metadata.Namespace,
		"name":            current.Repository.Metadata.Name,
		"resourceVersion": current.Repository.Metadata.ResourceVersion,
		"uid":             repoID,
	})
	return resp.Errors
}

func (h *namespaceContractHarness) createNamespace(identifier, title string) {
	h.t.Helper()
	resp := h.gql(`
		mutation($input: CreateNamespaceInput!) {
			createNamespace(input: $input) {
				namespace {
					metadata {
						name
					}
				}
			}
		}
	`, map[string]any{"input": map[string]any{
		"apiVersion": "gitstore.dev/v1beta1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": identifier},
		"spec":       map[string]any{"title": title, "tier": "ORGANIZATION"},
	}})
	if len(resp.Errors) > 0 {
		h.t.Fatalf("graphql errors creating namespace %q: %s", identifier, namespaceContractErrors(resp.Errors))
	}

	var data struct {
		CreateNamespace *struct {
			Namespace *struct {
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
			} `json:"namespace"`
		} `json:"createNamespace"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		h.t.Fatalf("unmarshal createNamespace response: %v", err)
	}
	if data.CreateNamespace == nil || data.CreateNamespace.Namespace == nil || data.CreateNamespace.Namespace.Metadata.Name != identifier {
		h.t.Fatalf("createNamespace returned %+v, want metadata.name %q", data.CreateNamespace, identifier)
	}

	resp = h.gql(`
		mutation($namespace: String!) {
			provisionNamespaceSystemRepository(input: {namespace: $namespace}) {
				repository { id }
			}
		}
	`, map[string]any{
		"namespace": identifier,
	})
	if len(resp.Errors) > 0 {
		h.t.Fatalf("graphql errors provisioning system repository for %q: %s", identifier, namespaceContractErrors(resp.Errors))
	}
}

func TestNamespaceContract_QueryNamespaceProjectsDeclarativeFields(t *testing.T) {
	h := newNamespaceContractHarness(t)
	identifier := uniqueName("namespace-contract-query")
	title := namespaceContractStringPtr("Namespace Contract Query")
	h.createNamespace(identifier, *title)

	resp := h.gql(`
		query($identifier: String!) {
			namespace(by: {name: $identifier}) {
				id
				apiVersion
				kind
				metadata {
					name
					uid
					resourceVersion
					generation
					creationTimestamp
					revision
					finalizers
				}
				spec {
					title
					tier
					repositoryDefaults {
						visibility
						defaultBranch
					}
					pushPolicyDefaults {
						maxPackSizeBytes
						maxFileSizeBytes
					}
				}
				status {
					observedGeneration
					lastAppliedRevision
					conditions {
						type
						status
					}
				}
			}
		}
	`, map[string]any{"identifier": identifier})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors querying namespace contract: %s", namespaceContractErrors(resp.Errors))
	}

	var data struct {
		Namespace *namespaceContractNamespace `json:"namespace"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal namespace response: %v", err)
	}
	assertNamespaceContractShape(t, data.Namespace, identifier, title, "ORGANIZATION")
}

func TestNamespaceContract_NamespacesConnectionProjectsDeclarativeFields(t *testing.T) {
	h := newNamespaceContractHarness(t)
	identifier := uniqueName("namespace-contract-list")
	title := namespaceContractStringPtr("Namespace Contract List")
	h.createNamespace(identifier, *title)

	resp := h.gqlAnonymous(`
		query {
			namespaces(first: 20) {
				edges {
					node {
						id
						apiVersion
						kind
						metadata {
							name
							uid
							resourceVersion
							generation
							creationTimestamp
							revision
							finalizers
						}
						spec {
							title
							tier
							repositoryDefaults {
								visibility
								defaultBranch
							}
							pushPolicyDefaults {
								maxPackSizeBytes
								maxFileSizeBytes
							}
						}
						status {
							observedGeneration
							lastAppliedRevision
							conditions {
								type
								status
							}
						}
					}
				}
				pageInfo {
					hasNextPage
					endCursor
				}
			}
		}
	`, nil)
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors listing namespaces contract: %s", namespaceContractErrors(resp.Errors))
	}

	var data struct {
		Namespaces *struct {
			Edges []struct {
				Node *namespaceContractNamespace `json:"node"`
			} `json:"edges"`
		} `json:"namespaces"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal namespaces response: %v", err)
	}
	if data.Namespaces == nil {
		t.Fatal("namespaces connection is nil")
	}
	if len(data.Namespaces.Edges) < 1 {
		t.Fatalf("namespaces.edges = %d, want at least 1", len(data.Namespaces.Edges))
	}

	for _, edge := range data.Namespaces.Edges {
		if edge.Node != nil && edge.Node.Metadata != nil && edge.Node.Metadata.Name == identifier {
			assertNamespaceContractShape(t, edge.Node, identifier, title, "ORGANIZATION")
			return
		}
	}
	t.Fatalf("namespace %q not found in namespaces connection", identifier)
}

func TestNamespaceContract_DirectAndConnectionEnvelopeBodyParity(t *testing.T) {
	h := newNamespaceContractHarness(t)
	identifier := uniqueName("namespace-envelope-parity")
	h.createNamespace(identifier, "Namespace Envelope Parity")
	t.Cleanup(func() {
		h.cleanupNamespace(identifier)
	})
	body := "# Namespace body\n\nRaw **Markdown** is preserved.\n"
	h.setResourceBody("Namespace", "", identifier, body)

	selection := `{
		id
		apiVersion
		kind
		metadata {
			name
			labels
			annotations
			uid
			resourceVersion
			generation
			creationTimestamp
			revision
			ownerReferences {
				apiVersion
				kind
				name
				uid
			}
			finalizers
		}
		spec {
			title
			tier
			repositoryDefaults {
				visibility
				defaultBranch
			}
			pushPolicyDefaults {
				maxPackSizeBytes
				maxFileSizeBytes
			}
		}
		status {
			observedGeneration
			lastAppliedRevision
			conditions {
				type
				status
			}
		}
		body
	}`

	directResponse := h.gql(
		`query($identifier: String!) {
			namespace(by: {name: $identifier}) `+selection+`
		}`,
		map[string]any{"identifier": identifier},
	)
	if len(directResponse.Errors) > 0 {
		t.Fatalf("graphql errors querying namespace parity: %s", namespaceContractErrors(directResponse.Errors))
	}
	var directData struct {
		Namespace *namespaceContractNamespace `json:"namespace"`
	}
	if err := json.Unmarshal(directResponse.Data, &directData); err != nil {
		t.Fatalf("unmarshal direct namespace parity response: %v", err)
	}
	if directData.Namespace == nil {
		t.Fatal("direct namespace is nil")
	}
	if directData.Namespace.Metadata == nil {
		t.Fatal("direct namespace metadata is nil")
	}

	connectionResponse := h.gql(
		`query {
			namespaces(first: 100) {
				edges {
					node `+selection+`
				}
			}
		}`,
		nil,
	)
	if len(connectionResponse.Errors) > 0 {
		t.Fatalf("graphql errors querying namespace connection parity: %s", namespaceContractErrors(connectionResponse.Errors))
	}
	var connectionData struct {
		Namespaces struct {
			Edges []struct {
				Node *namespaceContractNamespace `json:"node"`
			} `json:"edges"`
		} `json:"namespaces"`
	}
	if err := json.Unmarshal(connectionResponse.Data, &connectionData); err != nil {
		t.Fatalf("unmarshal namespace connection parity response: %v", err)
	}
	var connected *namespaceContractNamespace
	for _, edge := range connectionData.Namespaces.Edges {
		if edge.Node != nil && edge.Node.Metadata != nil && edge.Node.Metadata.Name == identifier {
			connected = edge.Node
			break
		}
	}
	if connected == nil {
		t.Fatalf("namespace %q not found in connection", identifier)
	}

	if !reflect.DeepEqual(directData.Namespace, connected) {
		t.Fatalf("direct namespace and connection edge differ:\ndirect: %+v\nedge: %+v", directData.Namespace, connected)
	}
	if directData.Namespace.Metadata.UID == "" {
		t.Fatal("metadata.uid is empty")
	}
	if directData.Namespace.ID != directData.Namespace.Metadata.UID {
		t.Fatalf("metadata.uid %q must use the Namespace Relay encoding, matching id %q", directData.Namespace.Metadata.UID, directData.Namespace.ID)
	}
	if directData.Namespace.Metadata.Labels == nil || directData.Namespace.Metadata.Annotations == nil {
		t.Fatalf("metadata maps must be present: labels=%v annotations=%v",
			directData.Namespace.Metadata.Labels, directData.Namespace.Metadata.Annotations)
	}
	if directData.Namespace.Metadata.OwnerReferences == nil || directData.Namespace.Metadata.Finalizers == nil {
		t.Fatalf("lifecycle fields must be present: ownerReferences=%v finalizers=%v",
			directData.Namespace.Metadata.OwnerReferences, directData.Namespace.Metadata.Finalizers)
	}
	if directData.Namespace.Body == nil || *directData.Namespace.Body != body {
		t.Fatalf("body = %v, want raw Markdown %q", directData.Namespace.Body, body)
	}
}

func TestNamespaceContract_CreateNamespaceReturnsAdditiveContract(t *testing.T) {
	h := newNamespaceContractHarness(t)
	identifier := uniqueName("namespace-contract-create")
	title := "Namespace Contract Create"
	created := false
	t.Cleanup(func() {
		if created {
			h.cleanupNamespace(identifier)
		}
	})

	resp := h.gql(`
		mutation($input: CreateNamespaceInput!) {
			createNamespace(input: $input) {
				namespace {
					id
					apiVersion
					kind
					metadata {
						name
						uid
						resourceVersion
						generation
						creationTimestamp
						revision
						finalizers
					}
					spec {
						title
						tier
						repositoryDefaults {
							visibility
							defaultBranch
						}
						pushPolicyDefaults {
							maxPackSizeBytes
							maxFileSizeBytes
						}
					}
					status {
						observedGeneration
						lastAppliedRevision
						conditions {
							type
							status
						}
					}
				}
			}
		}
	`, map[string]any{"input": map[string]any{
		"apiVersion": "gitstore.dev/v1beta1",
		"kind":       "Namespace",
		"metadata":   map[string]any{"name": identifier},
		"spec":       map[string]any{"title": title, "tier": "ORGANIZATION"},
	}})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors creating namespace additive contract: %s", namespaceContractErrors(resp.Errors))
	}

	var data struct {
		CreateNamespace *struct {
			Namespace *namespaceContractNamespace `json:"namespace"`
		} `json:"createNamespace"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal createNamespace response: %v", err)
	}
	if data.CreateNamespace == nil {
		t.Fatal("createNamespace payload is nil")
	}
	created = true
	assertNamespaceContractShape(t, data.CreateNamespace.Namespace, identifier, namespaceContractStringPtr(title), "ORGANIZATION")
}

func TestNamespaceContract_DeleteNamespaceFinalizesEmptySystemRepository(t *testing.T) {
	h := newNamespaceContractHarness(t)
	identifier := uniqueName("namespace-contract-delete")
	displayName := fmt.Sprintf("Delete %s", identifier)
	created := false
	t.Cleanup(func() {
		if created {
			h.cleanupNamespace(identifier)
		}
	})

	h.createNamespace(identifier, displayName)
	created = true
	h.requireSystemDeletionRejected(identifier)

	namespaceID, ok := h.lookupNamespaceID(identifier)
	require.True(t, ok)
	resp := h.gql(`mutation($id: ID!) { deleteNamespace(input: {id: $id}) { namespace { id metadata { resourceVersion } } outcome } }`, map[string]any{"id": namespaceID})
	if len(resp.Errors) > 0 {
		t.Fatalf("graphql errors deleting namespace: %s", namespaceContractErrors(resp.Errors))
	}

	var data struct {
		DeleteNamespace *struct {
			Namespace *struct {
				ID       string `json:"id"`
				Metadata struct {
					ResourceVersion string `json:"resourceVersion"`
				} `json:"metadata"`
			} `json:"namespace"`
		} `json:"deleteNamespace"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		t.Fatalf("unmarshal deleteNamespace response: %v", err)
	}
	if data.DeleteNamespace == nil {
		t.Fatal("deleteNamespace payload is nil")
	}
	if data.DeleteNamespace.Namespace == nil || data.DeleteNamespace.Namespace.ID != namespaceID {
		t.Fatalf("namespace ID = %+v, want %q", data.DeleteNamespace.Namespace, namespaceID)
	}
	resp = h.gql(`mutation($name: String!, $uid: ID!, $rv: String!) { completeNamespaceDeletion(input: {name: $name, id: $uid, resourceVersion: $rv}) { id } }`,
		map[string]any{"name": identifier, "uid": namespaceID, "rv": data.DeleteNamespace.Namespace.Metadata.ResourceVersion})
	require.Empty(t, resp.Errors)
	_, exists := h.lookupNamespaceID(identifier)
	require.False(t, exists)
	_, exists = h.lookupRepositoryID(identifier, namespaceContractSystemRepository)
	require.False(t, exists)
	created = false
}
