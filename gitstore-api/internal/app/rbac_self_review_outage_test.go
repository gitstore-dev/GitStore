// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2027 GitStore contributors

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gitv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/git/v1"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	grpcstatus "google.golang.org/grpc/status"
)

// A hung Git service is observable through self-review only while the last origin
// proof is still fresh. Afterwards the serving gate answers 503 before GraphQL.
func TestRBACSelfAccessReviewDuringHungGit(t *testing.T) {
	var hung atomic.Bool
	var blocked atomic.Int32
	native := &bootstrapRPCServer{repositories: map[string]*bootstrapRBACGit{}}
	rpc := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, request any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		if hung.Load() {
			blocked.Add(1)
			<-ctx.Done()
			return nil, grpcstatus.FromContextError(ctx.Err()).Err()
		}
		return next(ctx, request)
	}))
	gitv1.RegisterGitServiceServer(rpc, native)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = rpc.Serve(listener) }()
	t.Cleanup(rpc.Stop)

	var ports []int
	var reservations []net.Listener
	for range 4 {
		reserved, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		reservations = append(reservations, reserved)
		ports = append(ports, reserved.Addr().(*net.TCPAddr).Port)
	}
	for _, reservation := range reservations {
		require.NoError(t, reservation.Close())
	}

	const secret = "owned-self-review-outage-test-secret"
	configPath := filepath.Join(t.TempDir(), "opa.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf(
		"[grpc_auth]\nhmac_secret = %q\n[api.authentication.provider]\nchain = [\"simple\", \"anonymous\"]\n[api.authentication.simple.jwt]\nsecret = %q\n[api.authorization]\nprovider = \"opa\"\n", secret, secret)), 0600))
	cfg, err := config.LoadFrom(configPath)
	require.NoError(t, err)
	cfg.Api.AdminPort, cfg.Api.StorefrontPort, cfg.Api.GitPort, cfg.Api.GrpcPort = ports[0], ports[1], ports[2], ports[3]
	cfg.Api.Admin, cfg.Api.Storefront = config.DefaultEndpoint("admin"), config.DefaultEndpoint("storefront")
	cfg.Api.SmartHTTP = config.RoleBudget{InFlight: 32, Deadline: 2 * time.Minute}
	cfg.Api.Catalog = config.RoleBudget{InFlight: 32, Deadline: 30 * time.Second}
	cfg.Api.Datastore.Provider = "simple"
	cfg.Api.GitService.Uri = listener.Addr().String()
	cfg.GrpcAuth.HmacSecret = secret
	hash, err := bcrypt.GenerateFromPassword([]byte("fixture-password"), bcrypt.MinCost)
	require.NoError(t, err)
	usersPath := filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(usersPath, []byte(fmt.Sprintf("apiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n  first-admin:\n    id: 11111111-1111-4111-8111-111111111111\n    kind: Staff\n    passwordHash: %q\n    fullName: Fixture\n    primaryEmail: fixture@example.test\n    groups: []\n", hash)), 0600))
	cfg.Api.Auth.StaticUsers.UsersFile = usersPath
	cfg.Api.Auth.OPA = config.OPAConfig{WritesEnabled: true, InitialAdminSubject: "first-admin", MaxStaleness: 5 * time.Second,
		ValidationTimeout: 30 * time.Second, RebuildWorkers: 1, DirtyQueueCapacity: 8, SnapshotRetries: 1,
		SnapshotMemorySize: "16MiB", RebuildMemorySize: "1MiB"}
	cfg.Api.Watch.Journal = config.WatchJournalConfig{Retention: time.Hour, BookmarkInterval: time.Second,
		Materializer: config.MaterializerWatchConfig{LeaseTTL: time.Minute, LeaseRenewInterval: 10 * time.Second, MaxLag: 5 * time.Second},
		Read:         config.ReadWatchConfig{BatchSize: 128, MaxReplayEvents: 1000},
		Poll:         config.PollWatchConfig{Min: 5 * time.Millisecond, Max: 20 * time.Millisecond},
		Subscriber:   config.SubscriberWatchConfig{Buffer: 16, Backpressure: time.Second}}
	server, err := NewServer(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(server.Close)
	runtime := server.providerShutdown[len(server.providerShutdown)-1]
	for _, candidate := range server.providerShutdown {
		if dynamic, ok := candidate.(*rbacRuntime); ok {
			runtime = dynamic
		}
	}
	dynamic := runtime.(*rbacRuntime)
	server.Start()
	require.Eventually(t, func() bool { return dynamic.Ready(t.Context()) == nil }, 8*time.Second, 10*time.Millisecond)

	var admin http.Handler
	for _, candidate := range server.httpServers {
		if candidate.name == "admin" {
			admin = candidate.server.Handler
		}
	}
	require.NotNil(t, admin)
	review := func() *httptest.ResponseRecorder {
		body, err := json.Marshal(map[string]string{"query": `{me{selfAccessReviews(reviews:[{spec:{action:"namespace.create"}}]){status{resolved{allowed}}}}}`})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.SetBasicAuth("first-admin", "fixture-password")
		response := httptest.NewRecorder()
		admin.ServeHTTP(response, request)
		return response
	}
	baseline := review()
	require.Equal(t, http.StatusOK, baseline.Code, baseline.Body.String())
	require.NotContains(t, baseline.Body.String(), `"errors"`)
	require.Contains(t, baseline.Body.String(), `"allowed":true`)

	hung.Store(true)
	started := time.Now()
	during := review()
	t.Logf("hung Git, fresh proof: HTTP %d after %s, %d Git RPCs blocked: %s",
		during.Code, time.Since(started).Round(100*time.Millisecond), blocked.Load(), strings.TrimSpace(during.Body.String()))
	require.Equal(t, http.StatusOK, during.Code)
	require.Contains(t, during.Body.String(), `"code":"AUTHORIZATION_UNAVAILABLE"`)
	require.Contains(t, during.Body.String(), `"path":["me","selfAccessReviews"]`)
	require.Contains(t, during.Body.String(), `"retryable":true`)
	require.Positive(t, blocked.Load())

	require.Eventually(t, func() bool { return dynamic.Ready(t.Context()) != nil }, 8*time.Second, 10*time.Millisecond)
	expired := review()
	t.Logf("hung Git, expired proof: HTTP %d: %s", expired.Code, strings.TrimSpace(expired.Body.String()))
	require.Equal(t, http.StatusServiceUnavailable, expired.Code)
	require.NotContains(t, expired.Body.String(), "selfAccessReviews")

	hung.Store(false)
	require.Eventually(t, func() bool {
		return strings.Contains(review().Body.String(), `"allowed":true`)
	}, 15*time.Second, 50*time.Millisecond)
}
