// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	repairFeedChildEnv    = "GITSTORE_TEST_REPAIR_FEED_CHILD"
	repairFeedKeyspaceEnv = "GITSTORE_TEST_REPAIR_FEED_KEYSPACE"
	repairFeedLeaseFamily = "repair-cdc:ProductVariant"
	repairFeedFamily      = "ProductVariant"
)

func openRepairFeedStore(t *testing.T, cfg config.ScyllaConfig) datastore.Datastore {
	t.Helper()
	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// runRepairFeedLoop mirrors the server: retry the production runner until it
// owns the private lease, and keep it running until ctx ends.
func runRepairFeedLoop(ctx context.Context, store datastore.Datastore) error {
	provider := store.(repair.Provider)
	registry := &repair.Registry{}
	for _, adapter := range provider.RepairAdapters() {
		if err := registry.Register(adapter); err != nil {
			return err
		}
	}
	engine, err := repair.NewEngine(provider.RepairCheckpointStore(), registry, repair.DefaultConfig(gocql.TimeUUID().String()))
	if err != nil {
		return err
	}
	feed := store.(repair.FeedProvider).RepairFeedRunners()[0]
	for ctx.Err() == nil {
		if err := feed.RunRepairCDC(ctx, engine.Invalidate); err != nil && ctx.Err() == nil {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return nil
}

type repairFeedLeaseRow struct {
	fence   int64
	holder  *string
	expires *time.Time
}

func readRepairFeedLease(t *testing.T, session *gocql.Session) repairFeedLeaseRow {
	t.Helper()
	var row repairFeedLeaseRow
	require.NoError(t, session.Query("SELECT fence,lease_holder,lease_expires FROM repair_checkpoints_by_family WHERE family=?",
		repairFeedLeaseFamily).Consistency(gocql.Serial).Scan(&row.fence, &row.holder, &row.expires))
	return row
}

// waitRepairFeedLiveness polls until CheckFeedLiveness matches want.
func waitRepairFeedLiveness(ctx context.Context, t *testing.T, store repair.CheckpointStore, live bool, within time.Duration, exited <-chan error) time.Duration {
	t.Helper()
	started := time.Now()
	var last error
	for time.Since(started) < within {
		last = store.CheckFeedLiveness(ctx, repairFeedFamily)
		if live && last == nil {
			return time.Since(started)
		}
		if !live && errors.Is(last, repair.ErrFeedLivenessUnproven) {
			t.Logf("feed reported unproven after %s: %v", time.Since(started).Truncate(time.Millisecond), last)
			return time.Since(started)
		}
		select {
		case err := <-exited:
			t.Fatalf("feed runner exited while waiting for live=%v: %v", live, err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
	t.Fatalf("feed liveness did not become live=%v within %s; last: %v", live, within, last)
	return 0
}

func requireRepairFeedLiveFor(ctx context.Context, t *testing.T, store repair.CheckpointStore, d time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); {
		require.NoError(t, store.CheckFeedLiveness(ctx, repairFeedFamily))
		time.Sleep(250 * time.Millisecond)
	}
}

// TestRepairFeedNativeCrashAndTakeover proves feed liveness against a real
// SIGKILL crash, a resurrected lease, a successor and a graceful handover.
// Liveness comes only from the durable CDC frontier, never from lease state.
func TestRepairFeedNativeCrashAndTakeover(t *testing.T) {
	if os.Getenv(repairFeedChildEnv) == "1" {
		cfg := testScyllaConfigForKeyspace(os.Getenv(repairFeedKeyspaceEnv))
		cfg.AutoMigrate = false
		store := openRepairFeedStore(t, cfg)
		require.NoError(t, runRepairFeedLoop(context.Background(), store))
		return
	}
	if os.Getenv("SCYLLA_TEST_TIER") != "full" {
		t.Skip("full native CDC tier includes the unchanged confidence window and lease expiry")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	cfg := newIsolatedTestKeyspace(t)
	session := newRawSessionForKeyspace(t, cfg.Keyspace)
	observer := openRepairFeedStore(t, cfg).(repair.Provider).RepairCheckpointStore()
	maxLag := scylla.RepairFeedMaxLagForTest

	// 1. A real holder process becomes live as seen from another replica.
	var output bytes.Buffer
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRepairFeedNativeCrashAndTakeover$", "-test.timeout=0")
	child.Env = append(os.Environ(), repairFeedChildEnv+"=1", repairFeedKeyspaceEnv+"="+cfg.Keyspace)
	child.Stdout, child.Stderr = &output, &output
	require.NoError(t, child.Start())
	childExited := make(chan error, 1)
	go func() { childExited <- child.Wait() }()
	t.Cleanup(func() {
		_ = child.Process.Kill()
		if t.Failed() {
			t.Logf("crashed holder output:\n%s", output.String())
		}
	})
	waitRepairFeedLiveness(ctx, t, observer, true, 90*time.Second, childExited)
	requireRepairFeedLiveFor(ctx, t, observer, 15*time.Second)
	crashed := readRepairFeedLease(t, session)
	require.NotNil(t, crashed.holder)

	// 2. SIGKILL: no release, no invalidation, lease row left behind.
	require.NoError(t, child.Process.Kill())
	<-childExited
	killedAt := time.Now()

	// 3. After its expiry, replay the crashed holder's renewal CAS so the dead
	// lease looks valid at the same fence for longer than the lag bound.
	time.Sleep(time.Until(*crashed.expires) + time.Second)
	current := readRepairFeedLease(t, session)
	require.Equal(t, crashed.fence, current.fence, "no successor may run before the resurrection")
	revived := time.Now().Add(maxLag + 2*time.Minute).UTC().Truncate(time.Millisecond)
	applied, err := session.Query(
		"UPDATE repair_checkpoints_by_family SET lease_expires=? WHERE family=? IF fence=? AND lease_holder=? AND lease_expires=?",
		revived, repairFeedLeaseFamily, current.fence, *current.holder, *current.expires,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied, "delayed renewal must reproduce the lease resurrection")

	// 4. Every replica must still fail closed while the revived lease is valid.
	waitRepairFeedLiveness(ctx, t, observer, false, maxLag+time.Minute, nil)
	sinceKill := time.Since(killedAt)
	t.Logf("crash to unproven: %s (bound %s)", sinceKill.Truncate(time.Millisecond), maxLag)
	require.LessOrEqual(t, sinceKill, maxLag+45*time.Second)
	current = readRepairFeedLease(t, session)
	require.Equal(t, crashed.fence, current.fence)
	require.Equal(t, *crashed.holder, *current.holder)
	require.True(t, current.expires.After(time.Now()), "the revived lease must still look live")
	second := openRepairFeedStore(t, cfg).(repair.Provider).RepairCheckpointStore()
	require.ErrorIs(t, second.CheckFeedLiveness(ctx, repairFeedFamily), repair.ErrFeedLivenessUnproven)

	// 5. Let the revived lease lapse (a real one ends after one TTL), then a
	// successor takes a higher fence, resumes from saved cursors and is live.
	applied, err = session.Query(
		"UPDATE repair_checkpoints_by_family SET lease_expires=? WHERE family=? IF fence=? AND lease_holder=? AND lease_expires=?",
		time.Now().Add(-time.Second).UTC().Truncate(time.Millisecond), repairFeedLeaseFamily, current.fence, *current.holder, *current.expires,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	require.NoError(t, err)
	require.True(t, applied)
	successorCtx, stopSuccessor := context.WithCancel(ctx)
	successorDone := make(chan error, 1)
	go func() { successorDone <- runRepairFeedLoop(successorCtx, openRepairFeedStore(t, cfg)) }()
	took := waitRepairFeedLiveness(ctx, t, observer, true, 90*time.Second, successorDone)
	t.Logf("successor live after %s", took.Truncate(time.Millisecond))
	successor := readRepairFeedLease(t, session)
	require.Greater(t, successor.fence, crashed.fence)
	root, err := observer.Load(ctx, repairFeedFamily)
	require.NoError(t, err)
	require.Empty(t, root.Sources["repair-cdc"].Pending)

	// 6. Graceful handover to a standby keeps the frontier advancing.
	standbyCtx, stopStandby := context.WithCancel(ctx)
	defer stopStandby()
	standbyDone := make(chan error, 1)
	go func() { standbyDone <- runRepairFeedLoop(standbyCtx, openRepairFeedStore(t, cfg)) }()
	requireRepairFeedLiveFor(ctx, t, observer, 5*time.Second)
	stopSuccessor()
	require.NoError(t, <-successorDone)
	for deadline := time.Now().Add(30 * time.Second); ; {
		if readRepairFeedLease(t, session).fence > successor.fence {
			break
		}
		require.True(t, time.Now().Before(deadline), "standby must acquire after graceful release")
		time.Sleep(250 * time.Millisecond)
	}
	requireRepairFeedLiveFor(ctx, t, observer, 20*time.Second)
	stopStandby()
	require.NoError(t, <-standbyDone)
}
