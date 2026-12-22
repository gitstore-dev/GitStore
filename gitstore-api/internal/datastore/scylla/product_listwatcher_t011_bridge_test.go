// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/app"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/allowall"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	t011BridgeToken    = "gitstore-t011-bridge-test"
	t011BridgeSubject  = "t011-bridge"
	t011BridgeProducts = 251
)

func TestProductControllerListWatchT011Bridge(t *testing.T) {
	checkpointRoot := strings.TrimSpace(os.Getenv("GITSTORE_T011_CHECKPOINT_ROOT"))
	if checkpointRoot == "" {
		t.Skip("set GITSTORE_T011_CHECKPOINT_ROOT to a session-owned directory")
	}
	require.NoError(t, os.MkdirAll(checkpointRoot, 0o700))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	store, _, raw := newCoordinatedAlphaTestStores(t)
	namespace := &datastore.Namespace{
		UID: newID(), Name: "t011-" + newID(),
		ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	lease, acquired, err := journal.AcquireLease(ctx, "product-t011-bridge", time.Now().UTC(), 30*time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, journal.ReleaseLease(context.Background(), lease)) })

	materializer := watchjournal.NewMaterializer(journal, watchjournal.MaterializerConfig{
		EventTTL: 7 * 24 * time.Hour,
		LabelExtractor: func(payload json.RawMessage) map[string]string {
			var product datastore.Product
			if json.Unmarshal(payload, &product) != nil {
				return nil
			}
			return product.Labels
		},
	})
	runCtx, stopCDC := context.WithCancel(ctx)
	namespaceCDCReady := make(chan struct{})
	namespaceCDCDone := make(chan error, 1)
	go func() {
		namespaceCDCDone <- store.(namespaceCDCTestRunner).RunNamespaceCDC(
			runCtx, materializer, lease, 14*24*time.Hour, 500*time.Millisecond,
			func() {
				select {
				case <-namespaceCDCReady:
				default:
					close(namespaceCDCReady)
				}
			},
		)
	}()
	t.Cleanup(func() {
		select {
		case <-namespaceCDCDone:
		case <-time.After(5 * time.Second):
			t.Error("Namespace CDC runner did not stop")
		}
	})
	cdcDone := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		cdcDone <- store.(catalogCDCTestRunner).RunCatalogCDC(
			runCtx, "Product", materializer, lease, 14*24*time.Hour, 500*time.Millisecond,
			func() {
				select {
				case <-ready:
				default:
					close(ready)
				}
			},
		)
	}()
	t.Cleanup(func() {
		stopCDC()
		select {
		case <-cdcDone:
		case <-time.After(5 * time.Second):
			t.Error("Product CDC runner did not stop")
		}
	})
	select {
	case <-namespaceCDCReady:
	case runErr := <-namespaceCDCDone:
		require.NoError(t, runErr)
	case <-ctx.Done():
		t.Fatalf("Namespace CDC runner did not become ready: %v", ctx.Err())
	}
	select {
	case <-ready:
	case runErr := <-cdcDone:
		require.NoError(t, runErr)
	case <-ctx.Done():
		t.Fatalf("Product CDC runner did not become ready: %v", ctx.Err())
	}

	bounds, err := journal.Bounds(ctx)
	require.NoError(t, err)
	cursor := datastore.ResourceWatchCursor{Epoch: bounds.Epoch, Sequence: bounds.HighWater}
	want := make(map[string]struct{}, t011BridgeProducts)
	for index := range t011BridgeProducts {
		name := fmt.Sprintf("product-%03d", index)
		product := newProduct(namespace.Name, name)
		product.ResourceVersion = "1"
		product.Generation = 1
		product.Body = fmt.Sprintf(`{"title":%q}`, name)
		require.NoError(t, store.CreateProduct(ctx, product))
		want[name] = struct{}{}
	}
	waitForT011ProductsInJournal(t, ctx, journal, cursor, namespace.Name, want)
	ensureCertifiedProductCoverage(t, store)
	namespacePage, err := store.ListNamespaces(ctx, datastore.PageParams{First: 100})
	require.NoError(t, err)
	foundNamespace := false
	for _, listed := range namespacePage.Items {
		foundNamespace = foundNamespace || listed.Name == namespace.Name
	}
	require.True(t, foundNamespace, "Scylla namespace listing must include the Product namespace")
	authorityPage, err := store.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 100})
	require.NoError(t, err)
	require.Len(t, authorityPage.Items, 100, "the authoritative Product query must expose the seeded namespace page")
	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	heartbeatErr := make(chan error, 1)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				if _, err := materializer.AppendBookmark(heartbeatCtx, lease); err != nil {
					select {
					case heartbeatErr <- err:
					default:
					}
					return
				}
			}
		}
	}()
	t.Cleanup(func() {
		stopHeartbeat()
		<-heartbeatDone
	})
	_, err = materializer.AppendBookmark(ctx, lease)
	require.NoError(t, err)

	logger := zap.NewNop()
	authn := t011BridgeAuthN{}
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(authn), allowall.New(logger), nil)
	endpoint := config.DefaultEndpoint("admin")
	endpoint.ControllerSubject = t011BridgeSubject
	handler, err := app.NewGraphQLHandler(app.GraphQLHandlerDeps{
		Endpoint: endpoint,
		Store:    store, Logger: logger, Registry: registry,
		IDs:             apiruntime.NewSequenceIDGenerator(),
		ResourceJournal: journal,
		NamespaceWatch: config.WatchJournalConfig{
			Subscriber:   config.SubscriberWatchConfig{Buffer: 16},
			Materializer: config.MaterializerWatchConfig{MaxLag: 60 * time.Second},
		},
	})
	require.NoError(t, err)
	var requestOrder t011RequestOrder
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/t011/replay" {
			if r.Method != http.MethodPost {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			var request struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !strings.HasPrefix(request.Name, "t011-replay-") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			product := newProduct(namespace.Name, request.Name)
			product.ResourceVersion = "1"
			product.Generation = 1
			product.Body = fmt.Sprintf(`{"title":%q}`, request.Name)
			if err := store.CreateProduct(r.Context(), product); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if err := certifyProductCoverage(r.Context(), store); err != nil {
				http.Error(w, err.Error(), http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		requestOrder.record(r)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	namespaceResponse := postT011GraphQL(t, ctx, server.URL+"/admin/graphql",
		`query { namespaces(first: 100) { edges { node { metadata { name } } } } }`, nil)
	namespaceData, ok := namespaceResponse["data"].(map[string]any)
	require.True(t, ok, "namespace GraphQL response must contain data: %#v", namespaceResponse)
	namespaceConnection, ok := namespaceData["namespaces"].(map[string]any)
	require.True(t, ok, "namespace GraphQL response must contain namespaces: %#v", namespaceData)
	namespaceEdges, ok := namespaceConnection["edges"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, namespaceEdges, "the namespace enumerator must include the Product namespace")
	productResponse := postT011GraphQL(t, ctx, server.URL+"/admin/graphql",
		`query($namespace: String!) { products(namespace: $namespace, first: 100) { edges { node { metadata { name } } } } }`,
		map[string]any{"namespace": namespace.Name})
	productData, ok := productResponse["data"].(map[string]any)
	require.True(t, ok, "Product GraphQL response must contain data: %#v", productResponse)
	productConnection, ok := productData["products"].(map[string]any)
	require.True(t, ok, "Product GraphQL response must contain products: %#v", productData)
	productEdges, ok := productConnection["edges"].([]any)
	require.True(t, ok)
	require.Len(t, productEdges, 100, "GraphQL must expose the authoritative Product page")
	requestOrder.reset()

	controllerDir := findT011ControllerModule(t)
	cmd := exec.CommandContext(ctx, "go", "test", "./tests/contract", "-run", "^TestProductLiveAuthorityT011Bridge$", "-count=1")
	cmd.Dir = controllerDir
	var output strings.Builder
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.Env = append(os.Environ(),
		"GITSTORE_T011_API_URL="+server.URL+"/admin/graphql",
		"GITSTORE_T011_TRIGGER_URL="+server.URL+"/t011/replay",
		"GITSTORE_T011_NAMESPACE="+namespace.Name,
		"GITSTORE_T011_CHECKPOINT_ROOT="+checkpointRoot,
		"GITSTORE_T011_TOKEN="+t011BridgeToken,
	)
	require.NoErrorf(t, cmd.Run(), "controller bridge test failed:\n%s", output.String())
	select {
	case heartbeatFailure := <-heartbeatErr:
		require.NoError(t, heartbeatFailure)
	default:
	}

	sequence := requestOrder.snapshot()
	require.NotEmpty(t, sequence)
	websocketIndex, productListIndex := -1, -1
	for index, request := range sequence {
		if request == "websocket" && websocketIndex < 0 {
			websocketIndex = index
		}
		if request == "product-list" && productListIndex < 0 {
			productListIndex = index
		}
	}
	require.NotEqual(t, -1, websocketIndex, "controller must open the journal subscription to capture its bootstrap cursor")
	require.NotEqual(t, -1, productListIndex, "controller must enumerate Products from authority")
	require.Less(t, websocketIndex, productListIndex, "the journal cursor must be established before the first Product list query")
}

func postT011GraphQL(t *testing.T, ctx context.Context, endpoint, query string, variables map[string]any) map[string]any {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+t011BridgeToken)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	require.Equalf(t, http.StatusOK, response.StatusCode, "GraphQL response: %s", raw)
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Emptyf(t, decoded["errors"], "GraphQL errors: %s", raw)
	return decoded
}

func waitForT011ProductsInJournal(
	t *testing.T,
	ctx context.Context,
	journal datastore.ResourceWatchJournal,
	cursor datastore.ResourceWatchCursor,
	namespace string,
	want map[string]struct{},
) {
	t.Helper()
	seen := make(map[string]struct{}, len(want))
	require.Eventually(t, func() bool {
		events, err := journal.ReadAfter(ctx, cursor, 512)
		if err != nil {
			return false
		}
		for _, event := range events {
			cursor.Sequence = event.Sequence
			if event.Kind != "Product" || event.Namespace != namespace {
				continue
			}
			if _, ok := want[event.Name]; ok {
				seen[event.Name] = struct{}{}
			}
		}
		return len(seen) == len(want)
	}, 90*time.Second, 100*time.Millisecond, "authority CDC must materialize the complete Product fixture")
}

func findT011ControllerModule(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "gitstore-controller-manager", "go.mod")); err == nil {
			return filepath.Join(dir, "gitstore-controller-manager")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate gitstore-controller-manager/go.mod")
		}
		dir = parent
	}
}

type t011BridgeAuthN struct{}

func (t011BridgeAuthN) Name() string                  { return "t011-bridge-test" }
func (t011BridgeAuthN) Capabilities() auth.Capability { return auth.CapAuthenticate }
func (t011BridgeAuthN) Authenticate(context.Context, auth.AuthRequest) (*auth.Principal, auth.Decision, error) {
	return &auth.Principal{Subject: t011BridgeSubject, AuthMethod: "t011-bridge-test"},
		auth.Allow("t011-bridge-test", "isolated integration test"), nil
}
func (t011BridgeAuthN) RevokeSession(context.Context, string, time.Time) error {
	return auth.ErrNotSupported
}
func (t011BridgeAuthN) RefreshSession(context.Context, string) (string, time.Time, error) {
	return "", time.Time{}, auth.ErrNotSupported
}
func (t011BridgeAuthN) IssueSession(context.Context, string) (string, time.Time, error) {
	return "", time.Time{}, auth.ErrNotSupported
}

type t011RequestOrder struct {
	mu       sync.Mutex
	sequence []string
}

func (o *t011RequestOrder) record(r *http.Request) {
	if r.URL.Path != "/admin/graphql" {
		return
	}
	entry := "http"
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		entry = "websocket"
	} else if r.Method == http.MethodPost {
		body, err := io.ReadAll(r.Body)
		if err == nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			var request struct {
				Query string `json:"query"`
			}
			if json.Unmarshal(body, &request) == nil && strings.Contains(request.Query, "products(") {
				entry = "product-list"
			}
		}
	}
	o.mu.Lock()
	o.sequence = append(o.sequence, entry)
	o.mu.Unlock()
}

func (o *t011RequestOrder) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.sequence...)
}

func (o *t011RequestOrder) reset() {
	o.mu.Lock()
	o.sequence = nil
	o.mu.Unlock()
}
