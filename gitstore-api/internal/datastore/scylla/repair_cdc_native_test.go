// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
	"github.com/stretchr/testify/require"
)

type nativeRepairCDCState struct {
	mu    sync.Mutex
	store repair.CheckpointStore
	lease repair.Lease
}

func (s *nativeRepairCDCState) Load(ctx context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, err := s.store.Load(ctx, s.lease.Family)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		return nil, nil
	}
	return []byte(cp.Sources[key].Cursor), err
}

func (s *nativeRepairCDCState) Save(ctx context.Context, key string, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, ok, err := s.store.Renew(ctx, s.lease, time.Now(), 3*time.Minute)
	if err != nil {
		return fmt.Errorf("renew native CDC lease: %w", err)
	}
	if !ok {
		return repair.ErrLeaseLost
	}
	s.lease = next
	cp, err := s.store.Load(ctx, s.lease.Family)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		cp = repair.Checkpoint{}
	} else if err != nil {
		return err
	}
	if cp.Sources == nil {
		cp.Sources = make(map[string]repair.SourceProgress)
	}
	cp.Sources[key] = repair.SourceProgress{Generation: "native", Cursor: string(raw)}
	_, err = s.store.Save(ctx, s.lease, cp.Version, cp)
	if err != nil {
		return fmt.Errorf("save native CDC state %q: %w", key, err)
	}
	return nil
}

type nativeRepairCDCSink struct {
	state     *nativeRepairCDCState
	namespace string
	delivered chan scylla.RepairCDCChange
}

func (s *nativeRepairCDCSink) ApplyRepairChange(ctx context.Context, change scylla.RepairCDCChange) error {
	if change.Namespace != s.namespace {
		return nil
	}
	raw, err := json.Marshal(change)
	if err != nil {
		return err
	}
	if err := s.state.Save(ctx, "receipt/"+change.Position.String()+"/"+change.UID, raw); err != nil {
		return err
	}
	select {
	case s.delivered <- change:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *nativeRepairCDCSink) InvalidateRepairCoverage(ctx context.Context, _, reason string) error {
	return s.state.Save(ctx, "invalidated", []byte(reason))
}

type nativeRepairCDCInvalidator struct {
	invalidate func(context.Context, string, string) error
}

func (s nativeRepairCDCInvalidator) InvalidateRepairCoverage(ctx context.Context, family, reason string) error {
	return s.invalidate(ctx, family, reason)
}

func (nativeRepairCDCInvalidator) ApplyRepairChange(context.Context, scylla.RepairCDCChange) error {
	return errors.New("seed invalidator must not receive changes")
}

func TestRepairCDCNativeProviderRetentionGapAndCatchUp(t *testing.T) {
	if os.Getenv("SCYLLA_TEST_TIER") != "full" {
		t.Skip("full native CDC tier includes the unchanged confidence window")
	}
	store, _, session := newIsolatedTestStores(t)
	provider := store.(repair.Provider)
	feeds := store.(repair.FeedProvider).RepairFeedRunners()
	require.Len(t, feeds, 1, "production datastore must expose its real private runner")
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	registry := &repair.Registry{}
	for _, adapter := range provider.RepairAdapters() {
		require.NoError(t, registry.Register(adapter))
	}
	cfg := repair.DefaultConfig("native-gap")
	engine, err := repair.NewEngine(provider.RepairCheckpointStore(), registry, cfg)
	require.NoError(t, err)
	require.False(t, engine.Ready(ctx))
	var watchedBefore int
	require.NoError(t, session.Query("SELECT COUNT(*) FROM resource_watch_clock").WithContext(ctx).Scan(&watchedBefore))
	cp := repair.Checkpoint{
		Lanes: make(map[string]repair.LaneProgress),
		Coverage: repair.CoverageState{
			Epoch: "injected-before-gap", VerifiedAt: time.Now(), Proof: []byte(`{"fixture":"pre-gap"}`),
		},
	}
	for _, adapter := range provider.RepairAdapters() {
		for _, direction := range adapter.Directions() {
			cp.Lanes[direction] = repair.LaneProgress{Done: true, Cursor: "injected-before-gap"}
		}
	}
	_, err = provider.RepairCheckpointStore().CompareAndSwap(ctx, feeds[0].Name(), 0, cp)
	require.NoError(t, err)
	source := store.(interface {
		VerifyRepairCDCSource(context.Context) (scylla.RepairCDCSourceMetadata, error)
	})
	metadata, err := source.VerifyRepairCDCSource(ctx)
	require.NoError(t, err)
	lease, ok, err := provider.RepairCheckpointStore().Acquire(ctx, "repair-cdc:ProductVariant", "old-reader", time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	state := &nativeRepairCDCState{store: provider.RepairCheckpointStore(), lease: lease}
	oldNow := time.Now().Add(-metadata.Retention - time.Hour)
	progress, err := scylla.NewRepairCDCProgressManager(metadata.Family, metadata.SourceID,
		fmt.Sprintf("%s/%s/%d", metadata.Table, metadata.SchemaVersion, metadata.Retention),
		metadata.Retention, nativeRepairCDCInvalidator{invalidate: engine.Invalidate}, state, func() time.Time { return oldNow })
	require.NoError(t, err)
	require.NoError(t, progress.Seed(ctx, oldNow))
	require.NoError(t, progress.StartGeneration(ctx, oldNow.Add(-time.Second)))
	require.NoError(t, provider.RepairCheckpointStore().Release(ctx, state.lease))
	// The production runner must reject absent historical generation metadata,
	// durably invalidate the root, and preserve the private reset requirement.
	err = feeds[0].RunRepairCDC(ctx, engine.Invalidate)
	require.Error(t, err)
	require.ErrorIs(t, err, scylla.ErrRepairCDCGap)
	cp, err = provider.RepairCheckpointStore().Load(ctx, feeds[0].Name())
	require.NoError(t, err)
	require.NotEmpty(t, cp.Coverage.InvalidReason)
	require.False(t, cp.Sources["repair-cdc"].CaughtUp)
	for _, lane := range cp.Lanes {
		require.False(t, lane.Done, "gap must reset completed scans")
		require.Empty(t, lane.Cursor, "gap must invalidate old scan continuation")
	}
	require.False(t, engine.Ready(ctx))
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- feeds[0].RunRepairCDC(runCtx, engine.Invalidate)
	}()
	defer func() { stop(); <-done }()
	caughtUp := false
	for deadline := time.Now().Add(75 * time.Second); time.Now().Before(deadline); {
		current, err := provider.RepairCheckpointStore().Load(ctx, feeds[0].Name())
		if err == nil && current.Sources["repair-cdc"].CaughtUp &&
			current.Sources["repair-cdc"].InvalidReason == "" {
			caughtUp = true
			break
		}
		select {
		case err := <-done:
			t.Fatalf("restarted production provider failed before catch-up: %v checkpoint=%+v", err, current)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
	require.True(t, caughtUp, "restarted production provider must catch up every actual stream")
	cp, err = provider.RepairCheckpointStore().Load(ctx, feeds[0].Name())
	require.NoError(t, err)
	require.NotEmpty(t, cp.Coverage.InvalidReason, "catch-up alone must not restore scan coverage")
	privateCheckpoint, err := provider.RepairCheckpointStore().Load(ctx, "repair-cdc:ProductVariant")
	require.NoError(t, err)
	privateMetadataKey := "repair-cdc/" + hex.EncodeToString([]byte(metadata.Family))
	require.Contains(t, privateCheckpoint.Sources, privateMetadataKey)
	require.NotContains(t, cp.Sources, privateMetadataKey, "generation metadata must not share the root family")
	for key, source := range cp.Sources {
		require.NotContains(t, privateCheckpoint.Sources, key, "private generation pruning must not touch root inventory")
		require.True(t, source.CaughtUp, "stream %s not caught up", key)
		require.Empty(t, source.Pending)
		require.Empty(t, source.PendingNextCursor)
	}
	require.False(t, engine.Ready(ctx), "source catch-up must not bypass authoritative adapter verification")
	quietRootVersion := cp.Version
	quietPrivateVersion := privateCheckpoint.Version
	var quietFence int64
	require.NoError(t, session.Query("SELECT fence FROM repair_checkpoints_by_family WHERE family=?",
		feeds[0].Name()).WithContext(ctx).Scan(&quietFence))
	select {
	case err := <-done:
		t.Fatalf("private feed failed during caught-up empty polling: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(3 * time.Second):
	}
	cp, err = provider.RepairCheckpointStore().Load(ctx, feeds[0].Name())
	require.NoError(t, err)
	privateCheckpoint, err = provider.RepairCheckpointStore().Load(ctx, "repair-cdc:ProductVariant")
	require.NoError(t, err)
	var afterFence int64
	require.NoError(t, session.Query("SELECT fence FROM repair_checkpoints_by_family WHERE family=?",
		feeds[0].Name()).WithContext(ctx).Scan(&afterFence))
	require.Equal(t, quietRootVersion, cp.Version, "caught-up empty polls must not rewrite root evidence")
	require.Equal(t, quietFence, afterFence, "caught-up empty polls must not contend for the root lease")
	require.Greater(t, privateCheckpoint.Version, quietPrivateVersion, "every advancing reader frontier remains durable")
	t.Logf("native 3s caught-up empty polling: root writes=%d root lease acquisitions=%d private writes=%d",
		cp.Version-quietRootVersion, afterFence-quietFence, privateCheckpoint.Version-quietPrivateVersion)
	maintenance := store.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	verify := func() repair.Checkpoint {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		var lastErr error
		for time.Now().Before(deadline) && ctx.Err() == nil {
			// This is the same production initialization/revalidation worker
			// started by Server.Start, not fabricated projection-control data.
			if err := maintenance.RecoverTranslationTargetMaintenanceTurn(ctx); err != nil {
				lastErr = err
			}
			if err := engine.RunOnce(ctx); err != nil {
				lastErr = err
			}
			current, err := provider.RepairCheckpointStore().Load(ctx, feeds[0].Name())
			if err != nil {
				lastErr = err
			} else if current.CycleID != "" && current.Coverage.Epoch != "" &&
				current.Coverage.InvalidReason == "" && json.Valid(current.Coverage.Proof) &&
				len(current.Coverage.Proof) > 0 && !current.Coverage.VerifiedAt.IsZero() &&
				!current.Coverage.VerifiedAt.After(time.Now()) && time.Since(current.Coverage.VerifiedAt) <= cfg.MaxCoverageAge {
				complete := len(current.Sources) > 0
				for _, adapter := range provider.RepairAdapters() {
					for _, direction := range adapter.Directions() {
						lane, ok := current.Lanes[direction]
						if !ok || !lane.Done || len(lane.Pending) != 0 || lane.PendingNextCursor != "" || lane.RetryExhausted {
							complete = false
						}
					}
				}
				for _, source := range current.Sources {
					if !source.CaughtUp || source.Generation == "" || source.InvalidReason != "" ||
						len(source.Pending) != 0 || source.PendingNextCursor != "" {
						complete = false
					}
				}
				if complete {
					status, statusErr := engine.Status(ctx, feeds[0].Name())
					require.NoError(t, statusErr)
					require.False(t, status.Ready)
					require.Contains(t, status.Reason, repair.ErrFeedLivenessUnproven.Error())
					require.ErrorIs(t, engine.CheckReady(ctx), repair.ErrFeedLivenessUnproven)
					_, err := engine.CaptureCoverage(ctx, feeds[0].Name())
					require.ErrorIs(t, err, repair.ErrFeedLivenessUnproven)
					require.ErrorIs(t, engine.CheckCoverage(ctx, feeds[0].Name(), repair.CoverageToken{}), repair.ErrFeedLivenessUnproven)
					return current
				}
			}
			select {
			case err := <-done:
				t.Fatalf("private feed stopped during scan verification: %v", err)
			default:
			}
			time.Sleep(100 * time.Millisecond)
		}
		status, statusErr := engine.Status(ctx, feeds[0].Name())
		t.Fatalf("production scan/claim verification did not complete: last=%v status=%+v err=%v", lastErr, status, statusErr)
		return repair.Checkpoint{}
	}
	initialVerified := verify()
	require.NoError(t, engine.Invalidate(ctx, feeds[0].Name(), "native recurring verification"))
	require.False(t, engine.Ready(ctx))
	recurringVerified := verify()
	require.NotEqual(t, initialVerified.CycleID, recurringVerified.CycleID)
	var watchedAfter int
	require.NoError(t, session.Query("SELECT COUNT(*) FROM resource_watch_clock").WithContext(ctx).Scan(&watchedAfter))
	require.Equal(t, watchedBefore, watchedAfter, "private progress must not create watch-journal checkpoints")
	stop()
	require.ErrorIs(t, <-done, context.Canceled)
	// Keep the current generation but expire one retained stream cursor. This
	// exercises actual retention rejection independently of missing topology.
	lease, ok, err = provider.RepairCheckpointStore().Acquire(ctx, "repair-cdc:ProductVariant", "expired-stream", time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	state = &nativeRepairCDCState{store: provider.RepairCheckpointStore(), lease: lease}
	base := "repair-cdc/" + hex.EncodeToString([]byte(metadata.Family))
	raw, err := state.Load(ctx, base)
	require.NoError(t, err)
	var retained struct {
		Epoch      uint64
		Generation time.Time
	}
	require.NoError(t, json.Unmarshal(raw, &retained))
	require.NotZero(t, retained.Epoch)
	var stream string
	for key := range cp.Sources {
		if strings.HasPrefix(key, "repair-cdc/stream/") {
			stream = strings.TrimPrefix(key, "repair-cdc/stream/")
			break
		}
	}
	require.NotEmpty(t, stream)
	cursorKey := fmt.Sprintf("%s/%d/%d/%s/%s", base, retained.Epoch, retained.Generation.UnixNano(),
		hex.EncodeToString([]byte(metadata.Table)), stream)
	expired, err := json.Marshal(struct {
		Time gocql.UUID `json:"time"`
	}{Time: gocql.MinTimeUUID(time.Now().Add(-metadata.Retention - time.Hour))})
	require.NoError(t, err)
	require.NoError(t, state.Save(ctx, cursorKey, expired))
	require.NoError(t, provider.RepairCheckpointStore().Release(ctx, state.lease))
	err = feeds[0].RunRepairCDC(ctx, engine.Invalidate)
	require.ErrorIs(t, err, scylla.ErrRepairCDCGap)
	require.ErrorContains(t, err, "outside CDC retention")
	cp, err = provider.RepairCheckpointStore().Load(ctx, feeds[0].Name())
	require.NoError(t, err)
	require.NotEmpty(t, cp.Coverage.InvalidReason)
	require.False(t, cp.Sources["repair-cdc"].CaughtUp)
	require.False(t, engine.Ready(ctx))
}

func TestRepairCDCNativeAuthoritativeDeliveryAndRestart(t *testing.T) {
	if os.Getenv("SCYLLA_TEST_TIER") != "full" {
		t.Skip("full native CDC tier includes the unchanged 30-second confidence window")
	}
	store, _, session := newIsolatedTestStores(t)
	source := store.(interface {
		VerifyRepairCDCSource(context.Context) (scylla.RepairCDCSourceMetadata, error)
		RunRepairCDC(context.Context, scylla.RepairCDCSink, scylla.RepairCDCProgressManager) error
	})
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	defer cancel()
	metadata, err := source.VerifyRepairCDCSource(ctx)
	require.NoError(t, err)
	checkpoints := store.(repair.Provider).RepairCheckpointStore()
	lease, ok, err := checkpoints.Acquire(ctx, "native-cdc-"+uuid.NewString(), "native", time.Now(), 3*time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	state := &nativeRepairCDCState{store: checkpoints, lease: lease}
	sink := &nativeRepairCDCSink{state: state, namespace: "native-cdc-" + uuid.NewString(), delivered: make(chan scylla.RepairCDCChange, 32)}
	newProgress := func() *scylla.RepairCDCProgress {
		t.Helper()
		progress, err := scylla.NewRepairCDCProgressManager(metadata.Family, metadata.SourceID, metadata.SchemaVersion, metadata.Retention, sink, state, time.Now)
		require.NoError(t, err)
		return progress
	}
	progress := newProgress()
	require.NoError(t, progress.Seed(ctx, time.Now()))
	run := func(progress *scylla.RepairCDCProgress) (context.CancelFunc, <-chan error) {
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			defer close(done)
			done <- source.RunRepairCDC(runCtx, sink, progress)
		}()
		return stop, done
	}
	stop, done := run(progress)
	defer func() { stop(); <-done }()
	created := time.Now().UTC().Truncate(time.Millisecond)
	uid := gocql.UUID(uuid.New())
	insert := func(uid gocql.UUID) {
		t.Helper()
		require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
			(namespace,creation_timestamp,uid,name,resource_version)
			VALUES (?,?,?,?,?)`, sink.namespace, created, uid, "native-cdc", "1").WithContext(ctx).Exec())
	}
	insert(uid)
	require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, "2", sink.namespace, created, uid).WithContext(ctx).Exec())
	require.NoError(t, session.Query(`DELETE FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, sink.namespace, created, uid).WithContext(ctx).Exec())
	seen := make(map[string]bool)
	var last scylla.RepairCDCChange
	for len(seen) < 3 {
		select {
		case change := <-sink.delivered:
			require.Equal(t, uid.String(), change.UID)
			require.Equal(t, metadata.Table, change.Table)
			seen[change.Position.String()] = true
			last = change
			raw, err := state.Load(ctx, "receipt/"+change.Position.String()+"/"+change.UID)
			require.NoError(t, err)
			require.NotEmpty(t, raw)
		case err := <-done:
			t.Fatalf("native source stopped before delivery: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	stream, err := hex.DecodeString(last.StreamID)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		position, err := progress.GetProgress(ctx, last.Generation, last.Table, scyllacdc.StreamID(stream))
		return err == nil && position.LastProcessedRecordTime != (gocql.UUID{}) &&
			scyllacdc.CompareTimeUUID(position.LastProcessedRecordTime, last.Position) >= 0
	}, 10*time.Second, 100*time.Millisecond, "source cursor must be durable before testing restart")
	stop()
	require.ErrorIs(t, <-done, context.Canceled)
	stop, done = run(newProgress())
	recreated := gocql.UUID(uuid.New())
	insert(recreated)
	select {
	case change := <-sink.delivered:
		require.Equal(t, recreated.String(), change.UID, "restart replayed already checkpointed authority changes")
	case err := <-done:
		t.Fatalf("restarted native source stopped: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
