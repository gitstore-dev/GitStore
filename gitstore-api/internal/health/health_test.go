// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package health_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/observability"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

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

func TestDiagnosticsProbeTimeoutDoesNotChangeReadiness(t *testing.T) {
	var calls atomic.Int32
	release, exited := make(chan struct{}), make(chan struct{})
	h := health.NewHandler(health.HandlerDeps{
		Store: &testutil.StubStore{},
		ResourceWatchReady: func(context.Context) error {
			if calls.Add(1) == 1 {
				defer close(exited)
				<-release
			}

			return nil
		},
	})
	t.Cleanup(func() {
		close(release)
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Error("blocked probe did not exit")
		}
	})
	start := time.Now()
	checks := h.Diagnostics(context.Background())
	require.Less(t, time.Since(start), 1500*time.Millisecond)
	require.Equal(t, health.StatusUnknown, checks["resource_watch"].Status)
	require.Equal(t, health.StatusUnknown, h.Diagnostics(context.Background())["resource_watch"].Status)
	require.EqualValues(t, 1, calls.Load(), "a stuck probe must retain the diagnostic slot")

	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/ready", h.Ready)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ready", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.EqualValues(t, 2, calls.Load())
}

func TestDiagnosticsGitTransportReadiness(t *testing.T) {
	for _, test := range []struct {
		name  string
		probe func(context.Context) error
		want  health.Status
	}{
		{"unavailable observation", nil, health.StatusUnknown},
		{"ready", func(context.Context) error { return nil }, health.StatusHealthy},
		{"unready", func(context.Context) error { return errors.New("private upstream address") }, health.StatusUnhealthy},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := health.NewHandler(health.HandlerDeps{Store: &testutil.StubStore{}, GitTransportReady: test.probe})
			check := h.Diagnostics(context.Background())["git_transport"]
			require.Equal(t, test.want, check.Status)
			require.NotContains(t, check.Message, "private upstream address")
		})
	}
}

func TestDiagnosticsGitTransportTimeoutIsBounded(t *testing.T) {
	release, exited := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	h := health.NewHandler(health.HandlerDeps{
		Store: &testutil.StubStore{},
		GitTransportReady: func(context.Context) error {
			calls.Add(1)
			defer close(exited)
			<-release
			return nil
		},
	})
	t.Cleanup(func() {
		close(release)
		select {
		case <-exited:
		case <-time.After(time.Second):
			t.Error("blocked Git transport probe did not exit")
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.Equal(t, health.StatusUnknown, h.Diagnostics(ctx)["git_transport"].Status)
	require.Equal(t, health.StatusUnknown, h.Diagnostics(context.Background())["git_transport"].Status)
	require.EqualValues(t, 1, calls.Load())
}
