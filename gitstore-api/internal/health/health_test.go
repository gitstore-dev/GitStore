// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package health_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type probeStore struct {
	testutil.StubStore
	get func(context.Context, string) (*datastore.Namespace, error)
}

func (s *probeStore) GetNamespace(ctx context.Context, id string) (*datastore.Namespace, error) {
	return s.get(ctx, id)
}

func (s *probeStore) ListProducts(context.Context, string, datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	panic("readiness must not list Products")
}

func TestReadyDatastoreProbe(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		get  func(context.Context, string) (*datastore.Namespace, error)
		want int
	}{
		{"missing namespace", func(context.Context, string) (*datastore.Namespace, error) {
			return nil, datastore.ErrNotFound
		}, http.StatusOK},
		{"existing namespace", func(context.Context, string) (*datastore.Namespace, error) {
			return &datastore.Namespace{}, nil
		}, http.StatusOK},
		{"failed read", func(context.Context, string) (*datastore.Namespace, error) {
			return nil, errors.New("datastore unavailable")
		}, http.StatusServiceUnavailable},
		{"deadline", func(ctx context.Context, _ string) (*datastore.Namespace, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &probeStore{get: func(ctx context.Context, id string) (*datastore.Namespace, error) {
				assert.Equal(t, "00000000-0000-0000-0000-000000000000", id)
				return tc.get(ctx, id)
			}}
			h := health.NewHandler(health.HandlerDeps{Store: store})
			router := gin.New()
			router.GET("/ready", h.Ready)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			request := httptest.NewRequest(http.MethodGet, "/ready", nil).WithContext(ctx)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, tc.want, response.Code)
		})
	}
}

func TestProbeDatastoreFailsWithoutStoreOrWithCanceledContext(t *testing.T) {
	require.Error(t, health.ProbeDatastore(t.Context(), nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, health.ProbeDatastore(ctx, &testutil.StubStore{}), context.Canceled)
}

func TestProbeDatastoreWithEmptyMemdb(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	require.NoError(t, health.ProbeDatastore(t.Context(), store))
}

// T014: GET /metrics returns 200 and content-type text/plain (Prometheus exposition format).
func TestMetricsEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := health.NewHandler(health.HandlerDeps{})
	router := gin.New()
	router.GET("/metrics", h.Metrics)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	ct := w.Header().Get("Content-Type")
	assert.True(t, strings.HasPrefix(ct, "text/plain"),
		"expected text/plain content-type, got %q", ct)
}

func TestMetricsEndpointExposesProcessInstanceIdentity(t *testing.T) {
	_, shutdown, err := observability.InitTelemetry(t.Context(), observability.OTLPConfig{}, observability.APIService, "test", zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, shutdown(context.Background())) })

	gin.SetMode(gin.TestMode)
	h := health.NewHandler(health.HandlerDeps{InstanceID: "replica-unique-id"})
	t.Cleanup(h.Close)
	router := gin.New()
	router.GET("/metrics", h.Metrics)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `gitstore_api_process_instance_info{instance_id="replica-unique-id"} 1`)
}

func TestReadyFailsClosedWhenNamespaceWatchIsNotReady(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := health.NewHandler(health.HandlerDeps{
		Store: &testutil.StubStore{},
		ResourceWatchReady: func(context.Context) error {
			return errors.New("materializer lag")
		},
	})
	router := gin.New()
	router.GET("/ready", h.Ready)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), `"resource_watch"`)
	assert.Contains(t, w.Body.String(), `"unhealthy"`)
}
