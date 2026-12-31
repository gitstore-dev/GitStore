// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

// repairCDCConflictRetryWindow is how long a racing write gets to settle before
// a change is left pending; tests shorten it.
var repairCDCConflictRetryWindow = time.Second

const (
	repairCDCDrainInterval = time.Second
	repairCDCLeaseFamily   = "repair-cdc:ProductVariant"
	repairCDCSourceKey     = "repair-cdc"
	repairCDCStreamKey     = "repair-cdc/stream/"
	repairCDCMaxStreams    = 4096

	// repairCDCLeaseTTL bounds how long a crashed holder blocks takeover;
	// the holder renews well inside it.
	repairCDCLeaseTTL   = 10 * time.Second
	repairCDCLeaseRenew = 3 * time.Second

	// repairCDCConfidenceWindow is the minimum age of a CDC row before the
	// private reader consumes it. Replication to the CDC log is milliseconds;
	// the library's 30 s default only delays readiness.
	repairCDCConfidenceWindow = 2 * time.Second
	// repairCDCQueryWindow caps the span of one CDC log query.
	repairCDCQueryWindow = 5 * time.Second
	// repairCDCClockSkew bounds how far a replica clock may trail the CDC
	// frontier it observes; beyond it the feed fails closed as unproven.
	repairCDCClockSkew = 5 * time.Second
)

type productVariantRepairFeed struct{ datastore *scyllaDatastore }

func (s *scyllaDatastore) RepairFeedRunners() []repair.FeedRunner {
	return []repair.FeedRunner{&productVariantRepairFeed{datastore: s}}
}

func (*productVariantRepairFeed) Name() string { return repairCDCFamily }

func (f *productVariantRepairFeed) RunRepairCDC(ctx context.Context, invalidate func(context.Context, string, string) error) (retErr error) {
	if invalidate == nil {
		return errors.New("repair CDC requires engine invalidation")
	}
	store := f.datastore.RepairCheckpointStore()
	lease, acquired, err := store.Acquire(ctx, repairCDCLeaseFamily, gocql.TimeUUID().String(), time.Now(), repairCDCLeaseTTL)
	if err != nil {
		return err
	}
	if !acquired {
		// Another replica owns the feed, not its coverage.
		return nil
	}
	state := &repairCDCLeasedState{store: store, lease: lease}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer func() {
		releaseCtx, releaseCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer releaseCancel()
		state.mu.Lock()
		current := state.lease
		state.mu.Unlock()
		if err := store.Release(releaseCtx, current); err != nil && !errors.Is(err, repair.ErrLeaseLost) {
			retErr = errors.Join(retErr, fmt.Errorf("release private repair CDC lease: %w", err))
		}
	}()
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		ticker := time.NewTicker(repairCDCLeaseRenew)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := state.renew(runCtx); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err = f.run(runCtx, state, invalidate)
	cause := context.Cause(runCtx)
	cancel(nil)
	<-renewed
	if cause != nil && !errors.Is(cause, context.Canceled) {
		err = errors.Join(err, cause)
	}
	if err != nil && ctx.Err() == nil {
		invalidateCtx, invalidateCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer invalidateCancel()
		err = errors.Join(err, invalidate(invalidateCtx, repairCDCFamily, "private repair CDC stopped"))
	}
	return err
}

func (f *productVariantRepairFeed) run(ctx context.Context, state *repairCDCLeasedState, invalidate func(context.Context, string, string) error) error {
	sink := &repairCDCEngineSink{
		store: state.store, invalidate: invalidate, guard: state.renew,
		apply: f.datastore.reconcileProductVariantRepairFeedChange,
	}
	if err := sink.resume(ctx); err != nil {
		return err
	}
	metadata, err := f.datastore.VerifyRepairCDCSource(ctx)
	if err != nil {
		return repairCDCInvalidate(ctx, sink, err)
	}
	progress, err := NewRepairCDCProgressManager(metadata.Family, metadata.SourceID,
		fmt.Sprintf("%s/%s/%d", metadata.Table, metadata.SchemaVersion, metadata.Retention), metadata.Retention, sink, state, time.Now)
	if err != nil {
		return repairCDCInvalidate(ctx, sink, err)
	}
	_, err = progress.GetApplicationReadStartTime(ctx)
	if errors.Is(err, ErrRepairCDCGap) {
		// Invalidation schedules a fresh bounded forward/reverse verification.
		// Read from before it starts; neither seeding nor catch-up certifies it.
		err = progress.Seed(ctx, time.Now())
	}
	if err != nil {
		return err
	}
	drainCtx, cancelDrain := context.WithCancelCause(ctx)
	defer cancelDrain(nil)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		ticker := time.NewTicker(repairCDCDrainInterval)
		defer ticker.Stop()
		for {
			select {
			case <-drainCtx.Done():
				return
			case <-ticker.C:
				if err := sink.drainPending(drainCtx); err != nil && drainCtx.Err() == nil {
					cancelDrain(err)
					return
				}
			}
		}
	}()
	err = f.datastore.RunRepairCDC(drainCtx, sink, progress)
	cancelDrain(nil)
	<-drained
	if cause := context.Cause(drainCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		err = errors.Join(err, cause)
	}
	if err != nil && ctx.Err() == nil {
		// Missing generation metadata can be detected by the reader before it
		// reaches a stream cursor. Persist the private reset requirement too.
		err = errors.Join(err, progress.discontinue(ctx, "authoritative reader continuity lost"))
	}
	return err
}

// All private reader state lives in the authoritative repair store under one
// independently fenced lease. Generation rollover drops only obsolete cursors.
type repairCDCLeasedState struct {
	mu    sync.Mutex
	store repair.CheckpointStore
	lease repair.Lease
}

func (s *repairCDCLeasedState) renew(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.renewLocked(ctx)
}

func (s *repairCDCLeasedState) renewLocked(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	next, ok, err := s.store.Renew(ctx, s.lease, time.Now(), repairCDCLeaseTTL)
	if err != nil {
		return err
	}
	if !ok {
		return repair.ErrLeaseLost
	}
	s.lease = next
	return nil
}

func (s *repairCDCLeasedState) Load(ctx context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, err := s.store.Load(ctx, s.lease.Family)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []byte(cp.Sources[key].Cursor), nil
}

func (s *repairCDCLeasedState) Save(ctx context.Context, key string, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, err := s.store.Load(ctx, s.lease.Family)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		cp = repair.Checkpoint{}
	} else if err != nil {
		return err
	}
	if cp.Sources == nil {
		cp.Sources = make(map[string]repair.SourceProgress)
	}
	var cursor repairCDCCursor
	if json.Unmarshal(raw, &cursor) == nil && cursor.Time.Version() == 1 &&
		cp.Sources[key].Cursor == string(raw) {
		// An identical frontier needs no new checkpoint, but still requires
		// authoritative lease validation before acknowledging the query.
		return s.renewLocked(ctx)
	}
	var current repairCDCState
	if json.Unmarshal(raw, &current) == nil && current.Epoch != 0 {
		var previous repairCDCState
		if old := cp.Sources[key].Cursor; old != "" {
			if err := json.Unmarshal([]byte(old), &previous); err != nil {
				return fmt.Errorf("decode private repair CDC state: %w", err)
			}
		}
		if previous.Epoch != current.Epoch || !previous.Generation.Equal(current.Generation) {
			cp.Sources = make(map[string]repair.SourceProgress)
		}
	}
	if _, exists := cp.Sources[key]; !exists && len(cp.Sources) >= repairCDCMaxStreams+1 {
		return errors.New("private repair CDC checkpoint stream limit exceeded")
	}
	cp.Sources[key] = repair.SourceProgress{Generation: "private", Cursor: string(raw)}
	cp.UpdatedAt = time.Now()
	_, err = s.store.Save(ctx, s.lease, cp.Version, cp)
	return err
}

type repairCDCEngineSink struct {
	mu         sync.Mutex
	store      repair.CheckpointStore
	invalidate func(context.Context, string, string) error
	apply      func(context.Context, string, time.Time, string) error
	guard      func(context.Context) error
}

type repairCDCCatchupState struct {
	Boundary time.Time
	Catching bool
}

func (s *repairCDCEngineSink) update(ctx context.Context, edit func(*repair.Checkpoint) error) error {
	for attempt := 0; attempt < 64; attempt++ {
		if s.guard != nil {
			if err := s.guard(ctx); err != nil {
				return err
			}
		}
		lease, acquired, err := s.store.Acquire(ctx, repairCDCFamily, gocql.TimeUUID().String(), time.Now(), repairCDCLeaseTTL)
		if err != nil {
			return err
		}
		if acquired {
			err = s.commitUpdate(ctx, lease, edit)
		}
		if acquired && err == nil {
			return nil
		} else if acquired && !errors.Is(err, repair.ErrCheckpointConflict) {
			return err
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return repair.ErrCheckpointConflict
}

func (s *repairCDCEngineSink) commitUpdate(ctx context.Context, lease repair.Lease, edit func(*repair.Checkpoint) error) (retErr error) {
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		err := s.store.Release(releaseCtx, lease)
		if !errors.Is(err, repair.ErrLeaseLost) {
			retErr = errors.Join(retErr, err)
		}
	}()
	// Recheck the lifetime source lease after acquiring the family lease. Both
	// the source owner and this particular mutation must still be fenced.
	if s.guard != nil {
		if err := s.guard(ctx); err != nil {
			return err
		}
	}
	cp, err := s.store.Load(ctx, repairCDCFamily)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		cp = repair.Checkpoint{}
	} else if err != nil {
		return err
	}
	if cp.Sources == nil {
		cp.Sources = make(map[string]repair.SourceProgress)
	}
	if err := edit(&cp); err != nil {
		return err
	}
	cp.UpdatedAt = time.Now()
	_, err = s.store.Save(ctx, lease, cp.Version, cp)
	return err
}

func (s *repairCDCEngineSink) InvalidateRepairCoverage(ctx context.Context, family, reason string) error {
	if family != repairCDCFamily || reason == "" {
		return errors.New("invalid private repair CDC invalidation")
	}
	if len(reason) > 4096 {
		reason = reason[:4096]
	}
	if err := s.update(ctx, func(cp *repair.Checkpoint) error {
		source := cp.Sources[repairCDCSourceKey]
		source.InvalidReason = reason
		source.CaughtUp = false
		var catchup repairCDCCatchupState
		if source.Cursor != "" {
			if err := json.Unmarshal([]byte(source.Cursor), &catchup); err != nil {
				return fmt.Errorf("decode repair CDC catch-up state: %w", err)
			}
			catchup.Catching = false
			raw, err := json.Marshal(catchup)
			if err != nil {
				return err
			}
			source.Cursor = string(raw)
		}
		cp.Sources[repairCDCSourceKey] = source
		for key, stream := range cp.Sources {
			if strings.HasPrefix(key, repairCDCStreamKey) {
				stream.CaughtUp = false
				stream.InvalidReason = reason
				cp.Sources[key] = stream
			}
		}
		cp.Coverage = repair.CoverageState{InvalidReason: reason}
		return nil
	}); err != nil {
		return err
	}
	return s.invalidate(ctx, family, reason)
}

// ApplyRepairChange verifies the changed key inline. A change that verifies
// leaves coverage and the scan alone: the reader cursor advances only after this
// returns, so a crash redelivers it, and the periodic full verification still
// bounds anything the key check cannot see. Only a change that stays contended
// is recorded durably, invalidates coverage and restarts the scan; the feed
// drains it once the writer settles.
func (s *repairCDCEngineSink) ApplyRepairChange(ctx context.Context, change RepairCDCChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.applyRetryingConflict(ctx, change)
	if !errors.Is(err, datastore.ErrConflict) {
		return err
	}
	raw, err := json.Marshal(change)
	if err != nil {
		return err
	}
	key := change.Generation.Format(time.RFC3339Nano) + "/" + change.StreamID + "/" + change.Position.String() +
		"/" + change.Namespace + "/" + change.CreationTimestamp.Format(time.RFC3339Nano) + "/" + change.UID
	if err := s.update(ctx, func(cp *repair.Checkpoint) error {
		source := cp.Sources[repairCDCSourceKey]
		for _, pending := range source.Pending {
			if pending.Key == key {
				return nil
			}
		}
		if len(source.Pending) >= repairCDCFrameLimit {
			return errors.New("private repair CDC pending limit exceeded")
		}
		source.Pending = append(source.Pending, repair.Candidate{Key: key, Payload: raw})
		source.InvalidReason = "authoritative change awaiting repair"
		source.CaughtUp = false
		cp.Sources[repairCDCSourceKey] = source
		if stream, ok := cp.Sources[repairCDCStreamKey+change.StreamID]; ok {
			stream.CaughtUp = false
			stream.InvalidReason = "authoritative change awaiting query completion"
			cp.Sources[repairCDCStreamKey+change.StreamID] = stream
		}
		cp.Coverage = repair.CoverageState{InvalidReason: source.InvalidReason}
		return nil
	}); err != nil {
		return err
	}
	// A concurrent writer owns the resource right now; stopping the reader would
	// only lose its continuity. The pending change blocks coverage until drained.
	return s.invalidate(ctx, repairCDCFamily, "authoritative change requires verification")
}

// applyRetryingConflict gives a racing status or authoring write a short
// bounded chance to settle before the change is left to the engine.
func (s *repairCDCEngineSink) applyRetryingConflict(ctx context.Context, change RepairCDCChange) error {
	deadline := time.Now().Add(repairCDCConflictRetryWindow)
	for {
		err := s.apply(ctx, change.Namespace, change.CreationTimestamp, change.UID)
		if !errors.Is(err, datastore.ErrConflict) || !time.Now().Before(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (s *repairCDCEngineSink) acknowledge(ctx context.Context, key string) error {
	return s.update(ctx, func(cp *repair.Checkpoint) error {
		source := cp.Sources[repairCDCSourceKey]
		pending := make([]repair.Candidate, 0, len(source.Pending))
		for _, candidate := range source.Pending {
			if candidate.Key != key {
				pending = append(pending, candidate)
			}
		}
		source.Pending = pending
		cp.Sources[repairCDCSourceKey] = source
		repairCDCClearCaughtUp(cp)
		return nil
	})
}

// resume re-verifies changes left pending by a previous process or a contended
// writer. It never blocks the reader: a still-contended key stays pending.
func (s *repairCDCEngineSink) resume(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, err := s.store.Load(ctx, repairCDCFamily)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	pendingChanges := cp.Sources[repairCDCSourceKey].Pending
	if len(pendingChanges) == 0 {
		return nil
	}
	if err := s.invalidate(ctx, repairCDCFamily, "resuming pending authoritative change"); err != nil {
		return err
	}
	return s.drain(ctx, pendingChanges)
}

// drainPending retries the durable pending changes once each.
func (s *repairCDCEngineSink) drainPending(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, err := s.store.Load(ctx, repairCDCFamily)
	if errors.Is(err, repair.ErrCheckpointNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.drain(ctx, cp.Sources[repairCDCSourceKey].Pending)
}

func (s *repairCDCEngineSink) drain(ctx context.Context, pendingChanges []repair.Candidate) error {
	for _, pending := range pendingChanges {
		var change RepairCDCChange
		if err := json.Unmarshal(pending.Payload, &change); err != nil {
			return fmt.Errorf("decode pending repair CDC change: %w", err)
		}
		if change.Family != repairCDCFamily || change.Namespace == "" || change.UID == "" || change.CreationTimestamp.IsZero() {
			return errors.New("invalid pending repair CDC identity")
		}
		if err := s.apply(ctx, change.Namespace, change.CreationTimestamp, change.UID); errors.Is(err, datastore.ErrConflict) {
			continue
		} else if err != nil {
			return err
		}
		if err := s.acknowledge(ctx, pending.Key); err != nil {
			return err
		}
	}
	return nil
}

func (s *repairCDCEngineSink) OnRepairCDCGeneration(ctx context.Context, generation time.Time, _ string, streams []string) error {
	if len(streams) == 0 || len(streams) > repairCDCMaxStreams {
		return errors.New("invalid repair CDC generation stream inventory")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.update(ctx, func(cp *repair.Checkpoint) error {
		for key := range cp.Sources {
			if strings.HasPrefix(key, repairCDCStreamKey) {
				delete(cp.Sources, key)
			}
		}
		source := cp.Sources[repairCDCSourceKey]
		source.Generation = generation.Format(time.RFC3339Nano)
		raw, err := json.Marshal(repairCDCCatchupState{Boundary: time.Now().Add(-repairCDCConfidenceWindow)})
		if err != nil {
			return err
		}
		source.Cursor = string(raw)
		source.InvalidReason = "generation requires catch-up and authoritative verification"
		source.CaughtUp = false
		cp.Sources[repairCDCSourceKey] = source
		for _, stream := range streams {
			key := repairCDCStreamKey + stream
			if stream == "" {
				return errors.New("empty repair CDC stream")
			}
			if _, exists := cp.Sources[key]; exists {
				return errors.New("duplicate repair CDC generation stream")
			}
			cp.Sources[key] = repair.SourceProgress{Generation: source.Generation, InvalidReason: "stream awaiting catch-up"}
		}
		cp.Coverage = repair.CoverageState{InvalidReason: source.InvalidReason}
		return nil
	}); err != nil {
		return err
	}
	if err := s.invalidate(ctx, repairCDCFamily, "repair CDC generation requires authoritative verification"); err != nil {
		return err
	}
	return s.update(ctx, func(cp *repair.Checkpoint) error {
		source := cp.Sources[repairCDCSourceKey]
		if source.Generation != generation.Format(time.RFC3339Nano) {
			return errors.New("repair CDC generation changed during invalidation")
		}
		var catchup repairCDCCatchupState
		if err := json.Unmarshal([]byte(source.Cursor), &catchup); err != nil {
			return err
		}
		catchup.Catching = true
		raw, err := json.Marshal(catchup)
		if err != nil {
			return err
		}
		source.Cursor = string(raw)
		cp.Sources[repairCDCSourceKey] = source
		return nil
	})
}

func (s *repairCDCEngineSink) OnRepairCDCQueryCompleted(ctx context.Context, generation time.Time, _, stream string, end gocql.UUID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.guard != nil {
		if err := s.guard(ctx); err != nil {
			return err
		}
	}
	cp, err := s.store.Load(ctx, repairCDCFamily)
	if err != nil {
		return err
	}
	catchup, err := repairCDCValidateCompletion(cp, generation, stream, end)
	if err != nil {
		return err
	}
	global := cp.Sources[repairCDCSourceKey]
	source := cp.Sources[repairCDCStreamKey+stream]
	if catchup.Catching && !end.Time().Before(catchup.Boundary) && source.Cursor != "" &&
		global.CaughtUp && source.CaughtUp && global.InvalidReason == "" && source.InvalidReason == "" &&
		len(global.Pending) == 0 && len(source.Pending) == 0 &&
		global.PendingNextCursor == "" && source.PendingNextCursor == "" {
		// Private progress already durably advanced before this callback.
		// Reloading, rather than caching catch-up, observes new work and resets;
		// skipping a write can never restore concurrently invalidated evidence.
		return nil
	}
	return s.update(ctx, func(cp *repair.Checkpoint) error {
		catchup, err := repairCDCValidateCompletion(*cp, generation, stream, end)
		if err != nil {
			return err
		}
		source := cp.Sources[repairCDCStreamKey+stream]
		source.Cursor = end.String()
		if catchup.Catching && !end.Time().Before(catchup.Boundary) {
			source.InvalidReason = ""
			source.CaughtUp = true
		}
		cp.Sources[repairCDCStreamKey+stream] = source
		repairCDCClearCaughtUp(cp)
		return nil
	})
}

func repairCDCValidateCompletion(cp repair.Checkpoint, generation time.Time, stream string, end gocql.UUID) (repairCDCCatchupState, error) {
	var catchup repairCDCCatchupState
	global := cp.Sources[repairCDCSourceKey]
	source, ok := cp.Sources[repairCDCStreamKey+stream]
	if generation.IsZero() || !ok || global.Generation != generation.Format(time.RFC3339Nano) ||
		source.Generation != global.Generation {
		return catchup, errors.New("repair CDC completion outside registered generation")
	}
	if json.Unmarshal([]byte(global.Cursor), &catchup) != nil || catchup.Boundary.IsZero() {
		return catchup, errors.New("repair CDC catch-up boundary is absent or invalid")
	}
	if end.Version() != 1 {
		return catchup, errors.New("invalid repair CDC query frontier")
	}
	if source.Cursor != "" {
		previous, err := gocql.ParseUUID(source.Cursor)
		if err != nil || previous.Version() != 1 {
			return catchup, errors.New("invalid retained repair CDC query frontier")
		}
		if scyllacdc.CompareTimeUUID(end, previous) < 0 {
			return catchup, errors.New("backwards repair CDC query frontier")
		}
	}
	return catchup, nil
}

func repairCDCClearCaughtUp(cp *repair.Checkpoint) {
	source := cp.Sources[repairCDCSourceKey]
	var catchup repairCDCCatchupState
	if source.Generation == "" || len(source.Pending) != 0 ||
		json.Unmarshal([]byte(source.Cursor), &catchup) != nil || !catchup.Catching {
		return
	}
	count := 0
	for key, stream := range cp.Sources {
		if strings.HasPrefix(key, repairCDCStreamKey) {
			count++
			if stream.Generation != source.Generation || stream.InvalidReason != "" || !stream.CaughtUp {
				return
			}
		}
	}
	if count != 0 {
		// Projection verification remains the engine's separate responsibility.
		source.InvalidReason = ""
		source.CaughtUp = true
		cp.Sources[repairCDCSourceKey] = source
	}
}
