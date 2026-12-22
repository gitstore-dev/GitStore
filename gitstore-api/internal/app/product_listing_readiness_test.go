// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gin-gonic/gin"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/allowall"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
)

type productRecoveryPages struct {
	pages  []int
	calls  int
	err    error
	limits []int
}

type productReadinessJournal struct {
	datastore.NamespaceWatchJournal
	bounds   datastore.ResourceWatchBounds
	progress datastore.ResourceCDCProgress
	missing  bool
}

func (j *productReadinessJournal) Bounds(context.Context) (datastore.ResourceWatchBounds, error) {
	return j.bounds, nil
}

func (j *productReadinessJournal) LoadProgress(_ context.Context, key string) (datastore.ResourceCDCProgress, error) {
	if j.missing || key != watchjournal.SourceReadFrontierKey("Product") {
		return datastore.ResourceCDCProgress{}, datastore.ErrNotFound
	}
	return j.progress, nil
}

func TestProductActivationRequiresCurrentProductCDCAndRecovery(t *testing.T) {
	now := time.Now().UTC()
	journal := &productReadinessJournal{bounds: datastore.ResourceWatchBounds{Epoch: "current", ProgressAt: now}, missing: true}
	metrics, err := watchjournal.NewMetrics(otel.Meter("product-readiness-test"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, metrics.Close()) })
	runtime := &namespaceWatchRuntime{
		journal: journal, metrics: metrics,
		catalogRunner: &fakeCatalogCDCRunner{kinds: []string{"Product"}},
		cfg:           config.WatchJournalConfig{Materializer: config.MaterializerWatchConfig{MaxLag: time.Minute}},
	}
	recovery := &productMutationRecoveryReadiness{}
	recovery.setReady(true)
	require.Error(t, productActivationReadiness(t.Context(), nil, recovery, true, now))
	require.NoError(t, productActivationReadiness(t.Context(), runtime, recovery, false, now),
		"the development backend does not require a separate CDC source")
	check := func() error { return productActivationReadiness(t.Context(), runtime, recovery, true, now) }
	require.Error(t, check(), "a shared journal bookmark is not Product CDC evidence")
	journal.missing = false
	journal.progress = datastore.ResourceCDCProgress{Position: []byte("old"), UpdatedAt: now}
	require.Error(t, check(), "a frontier from an old journal epoch is not evidence")
	journal.progress = datastore.ResourceCDCProgress{Position: []byte("current"), UpdatedAt: now.Add(-2 * time.Minute)}
	require.Error(t, check(), "a stalled Product source must fail closed")
	journal.progress.UpdatedAt = now
	runtime.catalogRunner = &fakeCatalogCDCRunner{kinds: []string{"CategoryTaxonomy"}}
	require.Error(t, check(), "Product must be an active CDC source")
	runtime.catalogRunner = &fakeCatalogCDCRunner{kinds: []string{"Product"}}
	recovery.setReady(false)
	require.Error(t, check(), "healthy CDC alone cannot prove recovery")
	recovery.setReady(true)
	require.NoError(t, check())
}

func TestProductWatchClosesWhenReadinessWithdrawn(t *testing.T) {
	var ready atomic.Bool
	ready.Store(true)
	guard := productListingFieldGuard(func(context.Context) error {
		if !ready.Load() {
			return errors.New("recovery unavailable")
		}
		return nil
	})
	ctx := graphql.WithFieldContext(t.Context(), &graphql.FieldContext{
		Object: "Subscription", Field: graphql.CollectedField{Field: &ast.Field{Name: "watchProducts"}},
	})
	source := make(chan *model.ProductWatchEvent, 1)
	result, err := guard(ctx, func(context.Context) (any, error) {
		return (<-chan *model.ProductWatchEvent)(source), nil
	})
	require.NoError(t, err)
	stream := result.(<-chan *model.ProductWatchEvent)
	ready.Store(false)
	source <- &model.ProductWatchEvent{}
	select {
	case _, ok := <-stream:
		require.False(t, ok, "watch must close without delivering events after readiness is withdrawn")
	case <-time.After(time.Second * 2):
		t.Fatal("watch did not close")
	}
}

func TestProductListingReadinessEndpoint(t *testing.T) {
	ready := false
	r := &roleReadiness{cfg: config.ApiConfig{Roles: []string{config.RoleAdmin}},
		productListingReady: func(context.Context) error {
			if !ready {
				return errors.New("pending")
			}
			return nil
		}}
	router := gin.New()
	registerRuntimeRoutes(router, r)
	get := func() int {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/ready/product-listing", nil))
		return recorder.Code
	}
	require.Equal(t, http.StatusServiceUnavailable, get())
	ready = true
	require.Equal(t, http.StatusOK, get())
}

func TestProductListingReadinessIsScopedInGraphQL(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: "f009571c-4882-4c54-9828-b45c7f1be834", Name: "shop",
	}))
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(&webSocketAuthProvider{
		store: store, expiresAt: time.Now().Add(time.Minute),
	}), allowall.New(zap.NewNop()), nil)
	ready := false
	router, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Store: store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
		ProductListingReady: func(context.Context) error {
			if !ready {
				return errors.New("pending")
			}
			return nil
		},
	})
	require.NoError(t, err)
	query := func(body string) string {
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer file-pool-test")
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		return recorder.Body.String()
	}
	require.Contains(t, query(`{"query":"{ __typename }"}`), `"__typename":"Query"`)
	require.Contains(t, query(`{"query":"{ alias: products(namespace:\"shop\") { edges { node { id } } } }"}`), `"code":"PROJECTION_NOT_READY"`)
	ready = true
	require.Contains(t, query(`{"query":"{ products(namespace:\"shop\") { edges { node { id } } } }"}`), `"edges":[]`)
}

func TestProductWatchReadinessIsEnforcedOverWebSocket(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.CreateServiceAccount(t.Context(), &datastore.ServiceAccount{
		UID: webSocketTestUID, Name: webSocketTestName, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC(), UpdateTimestamp: time.Now().UTC(),
	}))
	registry := auth.NewProviderRegistry(auth.NewChainedAuthN(&webSocketAuthProvider{
		store: store, expiresAt: time.Now().Add(time.Minute),
	}), allowall.New(zap.NewNop()), nil)
	router, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Store: store, Registry: registry, Logger: zap.NewNop(), IDs: apiruntime.NewSequenceIDGenerator(),
		ResourceJournal:     store.(datastore.ResourceWatchCapable).ResourceWatchJournal(),
		NamespaceWatch:      config.WatchJournalConfig{Subscriber: config.SubscriberWatchConfig{Buffer: 16}},
		ProductListingReady: func(context.Context) error { return errors.New("pending") },
	})
	require.NoError(t, err)
	server := httptest.NewServer(router)
	defer server.Close()
	dialer := websocket.Dialer{Subprotocols: []string{"graphql-transport-ws"}}
	conn, _, err := dialer.Dial(strings.Replace(server.URL, "http", "ws", 1)+"/admin/graphql", nil)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	require.Equal(t, "connection_ack", initWebSocket(t, conn, map[string]any{"Authorization": "Bearer valid"})["type"])
	for _, query := range []string{
		`subscription { watchProducts { type resourceVersion } }`,
		`subscription { watchResources(kind:"Product") { type resourceVersion } }`,
	} {
		require.NoError(t, conn.WriteJSON(map[string]any{
			"id": query, "type": "subscribe", "payload": map[string]any{"query": query},
		}))
		var response map[string]any
		require.NoError(t, conn.ReadJSON(&response))
		require.Contains(t, fmt.Sprint(response), "PROJECTION_NOT_READY")
	}
}

func TestProductMutationRecoveryShortPageIsNotReadinessProof(t *testing.T) {
	readiness := &productMutationRecoveryReadiness{}
	recoverer := &productRecoveryPages{pages: []int{0}}
	_, err := runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
	require.NoError(t, err)
	require.Error(t, readiness.Ready(t.Context()), "a short scan can skip deferred, leased, or cursor-preceding intents")
}

func TestProductMutationRecoveryRepeatedEmptyScansDoNotProveCoverage(t *testing.T) {
	readiness := &productMutationRecoveryReadiness{}
	readiness.setReady(true)
	recoverer := &productRecoveryPages{pages: []int{0, 0, 0}}

	for range 3 {
		drained, err := runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
		require.NoError(t, err)
		require.False(t, drained)
		require.Error(t, readiness.Ready(t.Context()), "empty scans do not prove coverage of deferred or leased intents")
	}
}

func (r *productRecoveryPages) RecoverProductMutationIntents(_ context.Context, limit int) (int, error) {
	r.limits = append(r.limits, limit)
	if r.err != nil {
		return 0, r.err
	}
	if r.calls >= len(r.pages) {
		return 0, nil
	}
	count := r.pages[r.calls]
	r.calls++
	return count, nil
}

func TestProductMutationRecoveryReadinessRequiresCoverageProof(t *testing.T) {
	readiness := &productMutationRecoveryReadiness{}
	require.Error(t, readiness.Ready(t.Context()))

	recoverer := &productRecoveryPages{pages: []int{
		productMutationRecoveryBatch,
		productMutationRecoveryBatch,
		3,
	}}
	drained, err := runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
	require.NoError(t, err)
	require.False(t, drained)
	require.Equal(t, 3, recoverer.calls)
	require.Equal(t, []int{productMutationRecoveryBatch, productMutationRecoveryBatch, productMutationRecoveryBatch}, recoverer.limits)
	require.Error(t, readiness.Ready(t.Context()))

	recoverer.err = errors.New("recovery unavailable")
	drained, err = runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
	require.Error(t, err)
	require.False(t, drained)
	require.Error(t, readiness.Ready(t.Context()), "recovery errors must withdraw readiness")
}

func TestProductMutationRecoveryReadinessRetainsBoundedProgress(t *testing.T) {
	readiness := &productMutationRecoveryReadiness{}
	recoverer := &productRecoveryPages{pages: make([]int, productMutationRecoveryMaxPages)}
	for index := range recoverer.pages {
		recoverer.pages[index] = productMutationRecoveryBatch
	}

	drained, err := runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
	require.NoError(t, err)
	require.False(t, drained)
	require.Equal(t, productMutationRecoveryMaxPages, recoverer.calls)
	require.Error(t, readiness.Ready(t.Context()), "a bounded pass cannot claim readiness with more work")

	drained, err = runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
	require.NoError(t, err)
	require.False(t, drained)
	require.Error(t, readiness.Ready(t.Context()))
}

func TestAdminRoleReadinessIsIndependentOfProductRecovery(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	grpcServer := grpc.NewServer()
	go func() { _ = grpcServer.Serve(listener) }()
	t.Cleanup(grpcServer.Stop)

	conn, err := grpc.NewClient("passthrough:///git",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	conn.Connect()
	require.Eventually(t, func() bool { return conn.GetState() == connectivity.Ready }, time.Second, time.Millisecond)

	store := &testutil.StubStore{GetNamespaceFunc: func(context.Context, string) (*datastore.Namespace, error) {
		return nil, datastore.ErrNotFound
	}}
	bootstrap := newBootstrapRuntime(nil, zap.NewNop())
	bootstrap.complete.Store(true)
	recoveryReady := errors.New("mutation recovery pending")
	cdcReady := errors.New("Product CDC source pending")
	readiness := &roleReadiness{
		cfg:                 config.ApiConfig{Roles: []string{config.RoleAdmin}},
		store:               store,
		git:                 gitclient.NewClientFromConn(conn, "test"),
		bootstrap:           bootstrap,
		journal:             func(context.Context) error { return cdcReady },
		productListingReady: func(context.Context) error { return recoveryReady },
	}
	require.ErrorIs(t, readiness.check(t.Context(), config.RoleAdmin), errRoleUnavailable)

	cdcReady = nil
	require.NoError(t, readiness.check(t.Context(), config.RoleAdmin), "unrelated admin operations stay available")
	recoveryReady = nil
	require.NoError(t, readiness.check(t.Context(), config.RoleAdmin))
}

func TestProductListingFieldsFailClosedUntilReady(t *testing.T) {
	readyErr := errors.New("Product listing is not ready")
	guard := productListingFieldGuard(func(context.Context) error { return readyErr })
	for _, tc := range []struct {
		object, field string
		args          map[string]any
		blocked       bool
	}{
		{object: "Query", field: "products", blocked: true},
		{object: "Category", field: "products", blocked: true},
		{object: "Collection", field: "products", blocked: true},
		{object: "Subscription", field: "watchProducts", blocked: true},
		{object: "Subscription", field: "watchResources", args: map[string]any{"kind": "Product"}, blocked: true},
		{object: "Subscription", field: "watchResources", args: map[string]any{"kind": "Namespace"}},
		{object: "Query", field: "namespaces"},
		{object: "Mutation", field: "createNamespace"},
	} {
		t.Run(tc.object+"/"+tc.field+"/"+fmt.Sprint(tc.args["kind"]), func(t *testing.T) {
			ctx := graphql.WithFieldContext(t.Context(), &graphql.FieldContext{
				Object: tc.object, Args: tc.args,
				Field: graphql.CollectedField{Field: &ast.Field{Name: tc.field, Alias: "alias"}},
			})
			called := false
			next := func(context.Context) (any, error) {
				called = true
				if tc.object == "Subscription" && tc.blocked {
					stream := make(chan *model.ProductWatchEvent)
					close(stream)
					return (<-chan *model.ProductWatchEvent)(stream), nil
				}
				return "ok", nil
			}
			result, err := guard(ctx, next)
			if tc.blocked {
				var gqlErr *gqlerror.Error
				require.ErrorAs(t, err, &gqlErr)
				require.Equal(t, "PROJECTION_NOT_READY", gqlErr.Extensions["code"])
				require.False(t, called)
				readyErr = nil
				result, err = guard(ctx, next)
				require.NoError(t, err)
				if tc.object != "Subscription" {
					require.Equal(t, "ok", result)
				}
				readyErr = errors.New("Product listing is not ready")
			} else {
				require.NoError(t, err)
				require.Equal(t, "ok", result)
				require.True(t, called)
			}
		})
	}
}
