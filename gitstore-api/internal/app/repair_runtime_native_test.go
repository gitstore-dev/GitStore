// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	gitv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/git/v1"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
)

// This fixture isolates the Git dependency; Scylla, app construction,
// maintenance, checkpoints, CDC, listeners and readiness are real.
type repairNativeGit struct {
	gitv1.UnimplementedGitServiceServer
}

func (*repairNativeGit) CreateRepository(_ context.Context, req *gitv1.CreateRepositoryRequest) (*gitv1.CreateRepositoryResponse, error) {
	return &gitv1.CreateRepositoryResponse{StoragePath: "/repos/" + req.RepositoryId}, nil
}

func TestRepairNativeScyllaTwoAppInstancesGateReadinessOnFeedFrontier(t *testing.T) {
	addr := os.Getenv("GITSTORE_TEST_SCYLLA_ADDR")
	if addr == "" {
		t.Skip("GITSTORE_TEST_SCYLLA_ADDR must point to a test-owned Scylla fixture")
	}
	host, portText, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	ip := net.ParseIP(host)
	require.NotNil(t, ip)
	translator := gocql.AddressTranslatorFunc(func(net.IP, int) (net.IP, int) { return ip, port })
	cluster := gocql.NewCluster(host)
	cluster.Port = port
	cluster.Consistency = gocql.Quorum
	cluster.ConnectTimeout = 5 * time.Second
	cluster.Timeout = 5 * time.Second
	cluster.DisableShardAwarePort = true
	cluster.IgnorePeerAddr = true
	cluster.AddressTranslator = translator
	root, err := cluster.CreateSession()
	require.NoError(t, err)
	defer root.Close()
	keyspace := "repair_app_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Logf("isolated Scylla keyspace: %s", keyspace)
	ctx, cancel := context.WithTimeout(t.Context(), 420*time.Second)
	defer cancel()
	require.NoError(t, root.Query(fmt.Sprintf(
		"CREATE KEYSPACE %s WITH replication = {'class': 'NetworkTopologyStrategy', 'replication_factor': '1'} AND durable_writes = true",
		keyspace,
	)).WithContext(ctx).Exec())
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := root.Query("DROP KEYSPACE " + keyspace).WithContext(cleanup).Exec(); err != nil {
			if !errors.Is(err, gocql.ErrTimeoutNoResponse) && !errors.Is(err, context.DeadlineExceeded) {
				require.NoError(t, err)
			}
			var remaining string
			checkCtx, stopCheck := context.WithTimeout(context.Background(), 30*time.Second)
			defer stopCheck()
			checkErr := root.Query("SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name=?", keyspace).
				WithContext(checkCtx).Scan(&remaining)
			if !errors.Is(checkErr, gocql.ErrNotFound) {
				require.NoError(t, errors.Join(err, checkErr))
			}
		}
		require.NoError(t, root.AwaitSchemaAgreement(cleanup))
	}()
	require.NoError(t, root.AwaitSchemaAgreement(ctx))

	gitListener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	gitServer := grpc.NewServer()
	gitv1.RegisterGitServiceServer(gitServer, &repairNativeGit{})
	go func() { _ = gitServer.Serve(gitListener) }()
	defer gitServer.Stop()
	defer gitListener.Close()

	core, logs := observer.New(zap.WarnLevel)
	t.Cleanup(func() {
		if t.Failed() {
			entries := logs.All()
			if len(entries) > 0 {
				t.Logf("app warnings: %d (last: %s)", len(entries), entries[len(entries)-1].Message)
			}
		}
	})
	servers := make([]*Server, 2)
	defer func() {
		for _, server := range servers {
			if server != nil {
				server.Close()
			}
		}
	}()
	bases := make([]string, len(servers))
	pages := make([]datastore.ProductVariantPageStore, len(servers))
	for i := range servers {
		cfg := roleTestConfig(t)
		cfg.Api.Roles = []string{config.RoleAdmin}
		cfg.Api.GitService.Uri = "passthrough:///" + gitListener.Addr().String()
		cfg.Api.Datastore.Provider = "scylla"
		cfg.Api.Datastore.Scylla = config.ScyllaConfig{
			AutoMigrate: true, Hosts: []string{addr}, Keyspace: keyspace,
			DisableShardAwarePort: true, IgnorePeerAddr: true, AddressTranslator: translator,
		}
		server, err := NewServer(cfg, zap.New(core).With(zap.Int("replica", i)))
		require.NoError(t, err)
		servers[i] = server
		require.NotNil(t, server.repairEngine)
		require.NotNil(t, server.repairMetrics)
		require.Equal(t, []string{"ProductVariant"}, server.repairEngine.Families())
		require.Len(t, server.repairFeedRunners, 1)
		require.Equal(t, "ProductVariant", server.repairFeedRunners[0].Name())
		require.Error(t, server.repairEngine.CheckReady(ctx))
		require.Len(t, server.httpServers, 1)
		_, httpPort, err := net.SplitHostPort(server.httpServers[0].listener.Addr().String())
		require.NoError(t, err)
		bases[i] = "http://127.0.0.1:" + httpPort
		var ok bool
		pages[i], ok = server.store.(datastore.ProductVariantPageStore)
		require.True(t, ok)
	}
	require.NotEqual(t, bases[0], bases[1])
	require.NotSame(t, servers[0].repairEngine, servers[1].repairEngine)
	require.NotSame(t, servers[0].repairFeedRunners[0], servers[1].repairFeedRunners[0])
	for _, server := range servers {
		server.Start()
		require.NotNil(t, server.repairDone)
		require.Len(t, server.repairFeedDone, 1)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	checkHTTP := func(replica int, path string) int {
		response, err := client.Get(bases[replica] + path)
		if err != nil {
			return 0
		}
		defer response.Body.Close()
		return response.StatusCode
	}
	for i := range servers {
		require.Equal(t, http.StatusOK, checkHTTP(i, "/health"))
		require.Equal(t, http.StatusServiceUnavailable, checkHTTP(i, "/ready/admin"))
	}
	dumpStatus := func() {
		for i, server := range servers {
			last, statusErr := server.repairEngine.Status(ctx, "ProductVariant")
			t.Logf("replica %d repair status: err=%v status=%+v", i, statusErr, last)
		}
		var version, fence int64
		var holder string
		var expires time.Time
		leaseErr := root.Query("SELECT version, fence, lease_holder, lease_expires FROM "+
			keyspace+".repair_checkpoints_by_family WHERE family=?", "ProductVariant").
			WithContext(ctx).Scan(&version, &fence, &holder, &expires)
		t.Logf("root lease: err=%v version=%d fence=%d holder=%q expires=%s", leaseErr, version, fence, holder, expires)
	}
	bothScanned := func() bool {
		for _, server := range servers {
			status, err := server.repairEngine.Status(ctx, "ProductVariant")
			if err != nil || len(status.Checkpoint.Coverage.Proof) == 0 ||
				status.Checkpoint.Coverage.InvalidReason != "" ||
				len(status.Checkpoint.Lanes) != 3 || len(status.Checkpoint.Sources) == 0 {
				return false
			}
			for _, lane := range status.Checkpoint.Lanes {
				if !lane.Done || len(lane.Pending) != 0 {
					return false
				}
			}
			for _, source := range status.Checkpoint.Sources {
				if !source.CaughtUp || len(source.Pending) != 0 || source.InvalidReason != "" {
					return false
				}
			}
		}
		return true
	}
	if !assert.Eventually(t, bothScanned, 120*time.Second, 250*time.Millisecond,
		"automatic repair and private feed did not complete their initial work") {
		dumpStatus()
		return
	}
	assertBlocked := func(i int) {
		t.Helper()
		status, err := servers[i].repairEngine.Status(ctx, "ProductVariant")
		require.NoError(t, err)
		require.False(t, status.Ready)
		require.ErrorIs(t, servers[i].repairEngine.CheckReady(ctx), repair.ErrNotReady)
		require.Equal(t, http.StatusServiceUnavailable, checkHTTP(i, "/ready/admin"))
		require.Equal(t, http.StatusServiceUnavailable, checkHTTP(i, "/ready"))
		page, err := pages[i].ListProductVariantMetadata(ctx, "default", datastore.PageParams{First: 1})
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Nil(t, page)
	}
	// A live private feed with a fresh durable frontier and verified coverage
	// opens readiness and coverage-dependent reads on every replica.
	assertReady := func(i int) {
		t.Helper()
		if !assert.Eventually(t, func() bool {
			status, err := servers[i].repairEngine.Status(ctx, "ProductVariant")
			if err != nil || !status.Ready || servers[i].repairEngine.CheckReady(ctx) != nil ||
				checkHTTP(i, "/ready/admin") != http.StatusOK || checkHTTP(i, "/ready") != http.StatusOK {
				return false
			}
			_, err = pages[i].ListProductVariantMetadata(ctx, "default", datastore.PageParams{First: 1})
			return err == nil
		}, 120*time.Second, 250*time.Millisecond, "replica %d did not become ready with a live feed", i) {
			dumpStatus()
			t.FailNow()
		}
	}
	for i, server := range servers {
		assertReady(i)
		select {
		case <-server.repairDone:
			t.Fatal("automatic scheduler exited")
		case <-server.repairFeedDone[0]:
			t.Fatal("automatic private feed exited")
		default:
		}
	}
	for invalidator := range servers {
		before, err := servers[0].repairEngine.Status(ctx, "ProductVariant")
		require.NoError(t, err)
		require.NoError(t, servers[invalidator].repairEngine.Invalidate(ctx, "ProductVariant",
			fmt.Sprintf("native recurring verification from replica %d", invalidator)))
		for i := range servers {
			assertBlocked(i)
		}
		if !assert.Eventually(t, bothScanned, 120*time.Second, 250*time.Millisecond,
			"automatic repair did not complete after invalidation from replica %d", invalidator) {
			dumpStatus()
			return
		}
		for i, server := range servers {
			repeated, err := server.repairEngine.Status(ctx, "ProductVariant")
			require.NoError(t, err)
			require.NotEqual(t, before.Checkpoint.CycleID, repeated.Checkpoint.CycleID)
			assertReady(i)
		}
	}
	closeReplica := func(i int) {
		server := servers[i]
		repairDone, feedDone := server.repairDone, server.repairFeedDone[0]
		shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		server.Shutdown(shutdown)
		server.Close()
		servers[i] = nil
		for _, done := range []<-chan struct{}{repairDone, feedDone} {
			select {
			case <-done:
			default:
				t.Error("repair scheduler or private feed remained active after app close")
			}
		}
		response, err := client.Get(bases[i] + "/health")
		if response != nil {
			_ = response.Body.Close()
		}
		require.Error(t, err, "HTTP listener survived replica shutdown")
	}
	closeReplica(0)
	require.Equal(t, http.StatusOK, checkHTTP(1, "/health"))
	// The survivor takes over the released feed and keeps serving.
	assertReady(1)
	closeReplica(1)
}
