// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"runtime"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const productRegistryRecoveryTakeoverDelay = 30 * time.Second
const productRegistryRecoveryHeartbeatInterval = 5 * time.Second
const productRegistryRecoveryMaxTakeoverDelay = 8 * productRegistryRecoveryTakeoverDelay
const productRegistryRecoveryTurnInterval = 5 * time.Second

const productRegistryListingDriftSteps = 130

type productRegistryRecoveryObservation struct {
	fence           productRegistryFence
	barrierRevision int64
	importRevision  int64
	heartbeat       int64
	hasHeartbeat    bool
}

type productRegistryRecoveryCoordinator struct {
	mu          sync.Mutex
	owner       gocql.UUID
	observed    productRegistryRecoveryObservation
	since       time.Time
	delay       time.Duration
	lastBeat    time.Time
	stable      int
	failedOwner gocql.UUID
}

func (c *productRegistryRecoveryCoordinator) takeoverDue(observed productRegistryRecoveryObservation, now time.Time) bool {
	if c.delay == 0 {
		c.delay = productRegistryRecoveryTakeoverDelay
	}
	if c.since.IsZero() || now.Before(c.since) {
		c.observed, c.since, c.lastBeat, c.stable = observed, now, now, 0
		return false
	}
	if observed.fence != c.observed.fence {
		c.delay = min(c.delay*2, productRegistryRecoveryMaxTakeoverDelay)
		c.lastBeat, c.stable = now, 0
	} else {
		if observed.barrierRevision > c.observed.barrierRevision ||
			observed.importRevision > c.observed.importRevision {
			c.delay = productRegistryRecoveryTakeoverDelay
		}
		if observed.hasHeartbeat && observed.heartbeat > c.observed.heartbeat {
			interval := now.Sub(c.lastBeat)
			if interval > 0 {
				c.stable++
				if c.stable >= 2 {
					// Observations include database polling latency. Retain
					// room for another equally slow observation.
					c.delay = max(productRegistryRecoveryTakeoverDelay,
						min(productRegistryRecoveryMaxTakeoverDelay, 2*min(interval, productRegistryRecoveryMaxTakeoverDelay)))
				}
			} else {
				c.stable = 0
			}
			c.lastBeat = now
		}
	}
	if observed != c.observed {
		c.observed, c.since = observed, now
		return false
	}
	return now.Sub(c.since) >= c.delay
}

func productRegistryRecoveryRetryOnly(err error) bool {
	if err == nil {
		return false
	}
	if unavailable, ok := err.(productRecoveryUnavailableError); ok {
		return productRegistryRecoveryRetryOnly(unavailable.cause)
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !productRegistryRecoveryRetryOnly(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return productRegistryRecoveryRetryOnly(wrapped.Unwrap())
	}
	return err == datastore.ErrProjectionNotReady || err == datastore.ErrConflict
}

func (c *productRegistryRecoveryCoordinator) abandon(fence productRegistryFence) {
	if c.owner == fence.Owner {
		c.failedOwner = c.owner
		c.owner = gocql.UUID{}
		c.observed = productRegistryRecoveryObservation{}
		c.since, c.lastBeat = time.Time{}, time.Time{}
		c.stable = 0
		c.delay = productRegistryRecoveryMaxTakeoverDelay
	}
}

func (s *scyllaDatastore) productRegistryRecoveryObservation(ctx context.Context, fence productRegistryFence) (productRegistryRecoveryObservation, error) {
	observation := productRegistryRecoveryObservation{fence: fence}
	var err error
	observation.heartbeat, observation.hasHeartbeat, err = s.readProductRegistryHeartbeat(ctx, fence)
	if err != nil {
		return observation, err
	}
	for _, item := range []struct {
		key      productRegistryKey
		revision *int64
	}{
		{productRegistrySourceBarrierKey, &observation.barrierRevision},
		{productRegistryImportKey, &observation.importRevision},
	} {
		entry, err := s.readProductRegistryEntry(ctx, item.key)
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return observation, err
		}
		*item.revision = entry.Version
	}
	return observation, nil
}

func (s *scyllaDatastore) readProductRegistryHeartbeat(ctx context.Context, fence productRegistryFence) (int64, bool, error) {
	var generation *int64
	var owner *gocql.UUID
	var phase *string
	var heartbeat *int64
	err := s.session.Session.Query(
		"SELECT fence_generation,fence_owner,fence_phase,version FROM "+productRegistryTable+
			" WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		productRegistryID, productRegistryGuardKind, "",
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &owner, &phase, &heartbeat)
	if err != nil {
		return 0, false, err
	}
	if generation == nil || owner == nil || phase == nil ||
		(productRegistryFence{*generation, *owner, *phase}) != fence {
		return 0, false, datastore.ErrConflict
	}
	if heartbeat != nil {
		if *heartbeat < 1 {
			return 0, false, datastore.ErrRepairRequired
		}
		return *heartbeat, true, nil
	}
	return 0, false, nil
}

func (s *scyllaDatastore) readProductRegistryRecoveryFence(ctx context.Context) (productRegistryRecoveryObservation, error) {
	var observation productRegistryRecoveryObservation
	var heartbeat *int64
	err := s.session.Session.Query(
		"SELECT fence_generation,fence_owner,fence_phase,version FROM "+productRegistryTable+
			" WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		productRegistryID, productRegistryGuardKind, "",
	).WithContext(ctx).Consistency(gocql.Serial).Scan(
		&observation.fence.Generation, &observation.fence.Owner, &observation.fence.Phase, &heartbeat)
	if errors.Is(err, gocql.ErrNotFound) {
		return observation, datastore.ErrNotFound
	}
	if err != nil {
		return observation, err
	}
	if err := validateProductRegistryFence(observation.fence); err != nil {
		return observation, err
	}
	if heartbeat != nil {
		if *heartbeat < 1 {
			return observation, datastore.ErrRepairRequired
		}
		observation.heartbeat, observation.hasHeartbeat = *heartbeat, true
	}
	return observation, nil
}

func takeOverProductRegistryFence(ctx context.Context, old, next productRegistryFence, observation productRegistryRecoveryObservation, execute productRegistryExecutor) error {
	if validateProductRegistryFence(old) != nil || old.Phase != productRegistryRecovering ||
		old.Generation == math.MaxInt64 || validateProductRegistryFence(next) != nil ||
		next.Phase != productRegistryRecovering || next.Generation != old.Generation+1 ||
		next.Owner == old.Owner || observation.fence != old || execute == nil {
		return datastore.ErrInvalidArgument
	}
	var heartbeat any
	nextHeartbeat := int64(1)
	if observation.hasHeartbeat {
		if observation.heartbeat < 1 || observation.heartbeat == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		heartbeat = observation.heartbeat
		nextHeartbeat = observation.heartbeat + 1
	} else if observation.heartbeat != 0 {
		return datastore.ErrRepairRequired
	}
	applied, err := execute(ctx, []productRegistryStatement{{
		CQL: "UPDATE " + productRegistryTable + " SET fence_generation=?,fence_owner=?,fence_phase=?,version=? " +
			"WHERE registry_id=? AND entry_kind=? AND entry_key=? IF fence_generation=? AND fence_owner=? AND fence_phase=? AND version=?",
		Args: []any{next.Generation, next.Owner, next.Phase, nextHeartbeat, productRegistryID, productRegistryGuardKind, "",
			old.Generation, old.Owner, old.Phase, heartbeat},
	}})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func runProductRegistryRecoveryWithHeartbeat(
	ctx context.Context, fence productRegistryFence, read func(context.Context, productRegistryFence) (int64, bool, error),
	execute productRegistryExecutor, work func(context.Context) (bool, error),
) (bool, error) {
	return runProductRegistryRecoveryWithKnownHeartbeat(ctx, fence, nil, read, execute, work)
}

func runProductRegistryRecoveryWithKnownHeartbeat(
	ctx context.Context, fence productRegistryFence, initial *productRegistryRecoveryObservation,
	read func(context.Context, productRegistryFence) (int64, bool, error),
	execute productRegistryExecutor, work func(context.Context) (bool, error),
) (bool, error) {
	if read == nil || execute == nil || work == nil ||
		validateProductRegistryFence(fence) != nil || fence.Phase != productRegistryRecovering {
		return false, datastore.ErrInvalidArgument
	}
	var revision int64
	var exists, initialized bool
	if initial != nil {
		if initial.fence != fence {
			return false, datastore.ErrConflict
		}
		revision, exists, initialized = initial.heartbeat, initial.hasHeartbeat, true
	}
	beat := func(ctx context.Context) error {
		if !initialized {
			var err error
			revision, exists, err = read(ctx, fence)
			if err != nil {
				return err
			}
		}
		if revision < 0 || revision == math.MaxInt64 || (exists && revision == 0) || (!exists && revision != 0) {
			return datastore.ErrRepairRequired
		}
		var previous any
		if exists {
			previous = revision
		}
		applied, err := execute(ctx, []productRegistryStatement{{
			CQL: "UPDATE " + productRegistryTable + " SET version=? WHERE registry_id=? AND entry_kind=? AND entry_key=? " +
				"IF fence_generation=? AND fence_owner=? AND fence_phase=? AND version=?",
			Args: []any{revision + 1, productRegistryID, productRegistryGuardKind, "", fence.Generation, fence.Owner, fence.Phase, previous},
		}})
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		revision++
		exists, initialized = true, true
		return nil
	}
	if err := beat(ctx); err != nil {
		return false, err
	}
	workCtx, cancel := context.WithCancel(ctx)
	result := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(productRegistryRecoveryHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-workCtx.Done():
				result <- nil
				return
			case <-ticker.C:
				if err := beat(workCtx); err != nil {
					if workCtx.Err() != nil && errors.Is(err, workCtx.Err()) {
						result <- nil
					} else {
						result <- err
					}
					cancel()
					return
				}
			}
		}
	}()
	done, err := work(workCtx)
	cancel()
	return done, errors.Join(err, <-result)
}

func (c *productRegistryRecoveryCoordinator) runOwned(
	ctx context.Context, fence productRegistryFence, read func(context.Context, productRegistryFence) (int64, bool, error),
	execute productRegistryExecutor, work func(context.Context) (bool, error),
) (bool, error) {
	done, err := runProductRegistryRecoveryWithHeartbeat(ctx, fence, read, execute, work)
	if err != nil && !productRegistryRecoveryRetryOnly(err) {
		c.abandon(fence)
	}
	return done, err
}

func (c *productRegistryRecoveryCoordinator) runOwnedWithHeartbeat(
	ctx context.Context, fence productRegistryFence, initial productRegistryRecoveryObservation,
	read func(context.Context, productRegistryFence) (int64, bool, error),
	execute productRegistryExecutor, work func(context.Context) (bool, error),
) (bool, error) {
	done, err := runProductRegistryRecoveryWithKnownHeartbeat(ctx, fence, &initial, read, execute, work)
	if err != nil && !productRegistryRecoveryRetryOnly(err) {
		c.abandon(fence)
	}
	return done, err
}

// Keep the heartbeat alive between bounded batches and expected retries.
func runProductRegistryRecoverySession(ctx context.Context, limit int, step func(context.Context) (bool, error)) (bool, error) {
	if limit < 1 || step == nil {
		return false, datastore.ErrInvalidArgument
	}
	for {
		retry := false
		for range limit {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			done, err := step(ctx)
			if err != nil {
				if !productRegistryRecoveryRetryOnly(err) {
					return false, err
				}
				retry = true
				break
			}
			if done {
				return true, nil
			}
		}
		if !retry {
			runtime.Gosched()
			continue
		}
		timer := time.NewTimer(productRegistryRecoveryTurnInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
		}
	}
}

// AdvanceProductRegistryRecovery keeps the source fenced while importing.
// The observation delay only controls takeover timing; the registry CAS guard
// independently rejects every write from the displaced owner.
func (s *scyllaDatastore) AdvanceProductRegistryRecovery(ctx context.Context, limit int) (bool, error) {
	if limit < 1 || limit > 64 {
		return false, datastore.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	coordinator := &s.productRegistryRecovery
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	for coordinator.owner == (gocql.UUID{}) {
		owner, err := gocql.RandomUUID()
		if err != nil {
			return false, err
		}
		if owner != coordinator.failedOwner {
			coordinator.owner = owner
		}
	}
	initial, err := s.readProductRegistryRecoveryFence(ctx)
	fence := initial.fence
	if errors.Is(err, datastore.ErrNotFound) {
		applied, err := s.initializeProductRegistry(ctx, coordinator.owner)
		if err != nil {
			coordinator.abandon(productRegistryFence{1, coordinator.owner, productRegistryRecovering})
			return false, err
		}
		if !applied {
			return false, nil
		}
		fence = productRegistryFence{1, coordinator.owner, productRegistryRecovering}
		initial = productRegistryRecoveryObservation{fence: fence, heartbeat: 1, hasHeartbeat: true}
	} else if err != nil {
		return false, err
	}
	if fence.Phase == productRegistryActive {
		done, err := advanceProductRegistryCleanup(ctx, scyllaProductRegistryCleanupStore{store: s})
		if err != nil || !done {
			return done, err
		}
		entry, err := s.readProductRegistryEntry(ctx, productRegistryImportKey)
		if errors.Is(err, datastore.ErrNotFound) {
			return false, (scyllaProductRegistryCleanupStore{store: s}).fenceImport(ctx, fence)
		}
		if err != nil {
			return false, err
		}
		var progress productRegistryImportProgress
		if entry.Tombstone || json.Unmarshal(entry.Payload, &progress) != nil {
			return false, datastore.ErrRepairRequired
		}
		if progress.ListingRevision == 0 {
			return false, (scyllaProductRegistryCleanupStore{store: s}).fenceImport(ctx, fence)
		}
		if validateProductRegistryImportProgress(progress) != nil || progress.Phase != productRegistryImportComplete {
			return false, datastore.ErrRepairRequired
		}
		return true, nil
	}
	if fence.Phase == productRegistryCleaning {
		done, err := advanceProductRegistryCleanup(ctx, scyllaProductRegistryCleanupStore{store: s})
		if err != nil || !done {
			return false, err
		}
		if err := restartProductRegistryImport(ctx, fence, coordinator.owner,
			scyllaProductRegistryRecoveryStore{store: s}, s.executeProductRegistryBatch); err != nil {
			if !errors.Is(err, datastore.ErrConflict) {
				coordinator.abandon(productRegistryFence{fence.Generation + 1, coordinator.owner, productRegistryRecovering})
			}
			return false, err
		}
		fence = productRegistryFence{fence.Generation + 1, coordinator.owner, productRegistryRecovering}
		initial = productRegistryRecoveryObservation{fence: fence, heartbeat: 1, hasHeartbeat: true}
	}
	if fence.Phase != productRegistryRecovering {
		return false, datastore.ErrRepairRequired
	}
	if fence.Owner != coordinator.owner {
		observation, err := s.productRegistryRecoveryObservation(ctx, fence)
		if err != nil {
			return false, err
		}
		if !coordinator.takeoverDue(observation, time.Now()) {
			return false, datastore.ErrProjectionNotReady
		}
		next := productRegistryFence{Generation: fence.Generation + 1, Owner: coordinator.owner, Phase: productRegistryRecovering}
		if err := takeOverProductRegistryFence(ctx, fence, next, observation, s.executeProductRegistryBatch); err != nil {
			if !errors.Is(err, datastore.ErrConflict) {
				coordinator.abandon(next)
			}
			return false, err
		}
		fence = next
		initial = productRegistryRecoveryObservation{fence: fence, heartbeat: observation.heartbeat + 1, hasHeartbeat: true}
	}
	return coordinator.runOwnedWithHeartbeat(ctx, fence, initial, s.readProductRegistryHeartbeat, s.executeProductRegistryBatch, func(ctx context.Context) (bool, error) {
		_, err := runProductRegistryRecoverySession(ctx, limit, func(ctx context.Context) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			barrier, err := s.advanceProductRegistrySourceBarrier(ctx, fence)
			if err != nil {
				return false, err
			}
			if !barrier {
				return false, nil
			}
			done, err := advanceProductRegistryImport(ctx, fence, scyllaProductRegistryImportStore{store: s})
			if err != nil {
				return false, err
			}
			if done {
				err := publishProductRegistryImport(ctx, fence, scyllaProductRegistryRecoveryStore{store: s},
					scyllaProductRegistrySourceBarrierStore{store: s}, s.executeProductRegistryBatch)
				return err == nil, err
			}
			return false, nil
		})
		return false, err
	})
}

func (s *scyllaDatastore) AdvanceProductRegistryListingDrift(ctx context.Context) error {
	fence, err := s.readProductRegistryFence(ctx)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if fence.Phase != productRegistryActive {
		return nil
	}
	store := scyllaProductRegistryRecoveryStore{store: s}
	return runProductRegistryListingDriftTurn(ctx, func(ctx context.Context, kind string) (bool, error) {
		return advanceProductRegistryListingDrift(ctx, fence, kind, store, s.scanProductRegistryListingDrift, s.executeProductRegistryBatch)
	})
}

func runProductRegistryListingDriftTurn(ctx context.Context, advance func(context.Context, string) (bool, error)) error {
	if advance == nil {
		return datastore.ErrInvalidArgument
	}
	kinds := [...]string{productRegistryListing, productRegistryAuthority}
	var finished [2]bool
	var failures []error
	for range productRegistryListingDriftSteps {
		for i, kind := range kinds {
			if finished[i] {
				continue
			}
			if ctx.Err() != nil {
				return errors.Join(append(failures, ctx.Err())...)
			}
			done, err := advance(ctx, kind)
			if err != nil && !productRegistryDriftErrorOnly(err, datastore.ErrConflict) {
				failures = append(failures, err)
			}
			finished[i] = done || err != nil
		}
	}
	if err := ctx.Err(); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func productRegistryDriftErrorOnly(err, target error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !productRegistryDriftErrorOnly(cause, target) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return productRegistryDriftErrorOnly(wrapped.Unwrap(), target)
	}
	return err == target
}

// Publication fences both durable proofs in the same partition as the phase
// change. ACTIVE cleanup can then close shards and release the persisted
// grant after a crash, without permitting a delayed importer to publish.
func publishProductRegistryImport(
	ctx context.Context, fence productRegistryFence, store productRegistryAuthorityStore,
	barrier productRegistrySourceBarrierStore, execute productRegistryExecutor,
) error {
	if validateProductRegistryFence(fence) != nil || fence.Phase != productRegistryRecovering ||
		store == nil || barrier == nil || execute == nil {
		return datastore.ErrInvalidArgument
	}
	barrierEntry, err := productRegistryReadOptional(ctx, store, productRegistrySourceBarrierKey)
	if err != nil {
		return err
	}
	var state productRegistrySourceBarrier
	if barrierEntry.Version < 1 || barrierEntry.Tombstone || json.Unmarshal(barrierEntry.Payload, &state) != nil ||
		validateProductRegistrySourceBarrier(state) != nil || state.Cleanup || !state.Acquired || state.Grant == nil ||
		state.Staged != productNamespaceShardCount || state.Drained != productNamespaceShardCount ||
		state.Verified != productNamespaceShardCount {
		return datastore.ErrProjectionNotReady
	}
	importEntry, err := productRegistryReadOptional(ctx, store, productRegistryImportKey)
	if err != nil {
		return err
	}
	var progress productRegistryImportProgress
	if importEntry.Version < 1 || importEntry.Tombstone || json.Unmarshal(importEntry.Payload, &progress) != nil ||
		validateProductRegistryImportProgress(progress) != nil || progress.Phase != productRegistryImportComplete {
		return datastore.ErrProjectionNotReady
	}
	if err := barrier.verifyHeld(ctx, *state.Grant); err != nil {
		return err
	}
	statements := []productRegistryStatement{{
		CQL: "UPDATE " + productRegistryTable + " SET fence_generation=?,fence_owner=?,fence_phase=? " +
			"WHERE registry_id=? AND entry_kind=? AND entry_key=? IF fence_generation=? AND fence_owner=? AND fence_phase=?",
		Args: []any{fence.Generation, gocql.UUID{}, productRegistryActive, productRegistryID,
			productRegistryGuardKind, "", fence.Generation, fence.Owner, fence.Phase},
	}}
	for _, entry := range []productRegistryEntry{barrierEntry, importEntry} {
		if entry.Version == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		statements = append(statements, productRegistryStatement{
			CQL: "UPDATE " + productRegistryTable + " SET version=?,payload=?,tombstone=? " +
				"WHERE registry_id=? AND entry_kind=? AND entry_key=? IF version=?",
			Args: []any{entry.Version + 1, entry.Payload, entry.Tombstone,
				productRegistryID, entry.Key.Kind, entry.Key.Key, entry.Version},
		})
	}
	applied, err := execute(ctx, statements)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

// Cleanup must have closed and released its source grant before this CAS.
// Resetting both cursors with the fence transition makes every crash resumable.
func restartProductRegistryImport(ctx context.Context, old productRegistryFence, owner gocql.UUID, store productRegistryAuthorityStore, execute productRegistryExecutor) error {
	if validateProductRegistryFence(old) != nil || old.Phase != productRegistryCleaning ||
		old.Generation == math.MaxInt64 || owner == (gocql.UUID{}) || store == nil || execute == nil {
		return datastore.ErrInvalidArgument
	}
	barrierEntry, err := productRegistryReadOptional(ctx, store, productRegistrySourceBarrierKey)
	if err != nil {
		return err
	}
	if barrierEntry.Version != 0 {
		var barrier productRegistrySourceBarrier
		if barrierEntry.Tombstone || json.Unmarshal(barrierEntry.Payload, &barrier) != nil ||
			!barrier.Cleanup || validateProductRegistrySourceBarrier(barrier) != nil {
			return datastore.ErrRepairRequired
		}
	}
	importEntry, err := productRegistryReadOptional(ctx, store, productRegistryImportKey)
	if err != nil {
		return err
	}
	if importEntry.Version != 0 {
		var progress productRegistryImportProgress
		if importEntry.Tombstone || json.Unmarshal(importEntry.Payload, &progress) != nil ||
			validateProductRegistryImportProgress(progress) != nil {
			return datastore.ErrRepairRequired
		}
	}
	namespace, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	operation, err := gocql.RandomUUID()
	if err != nil {
		return err
	}
	operation[6] = operation[6]&0x0f | productRegistryRecoveryOperationVersion<<4
	barrier := productRegistrySourceBarrier{Namespace: namespace, Operation: operation.String()}
	progress := productRegistryImportProgress{Phase: productRegistryImportAuthority, ListingRevision: productRegistryListingRevision}
	changes := make([]productRegistryChange, 0, 2)
	for _, item := range []struct {
		entry productRegistryEntry
		value any
	}{{barrierEntry, barrier}, {importEntry, progress}} {
		change, err := productRegistryNextChange(item.entry, item.value, false)
		if err != nil {
			return err
		}
		changes = append(changes, change)
	}
	statements := []productRegistryStatement{{
		CQL: "UPDATE " + productRegistryTable + " SET fence_generation=?,fence_owner=?,fence_phase=?,version=? " +
			"WHERE registry_id=? AND entry_kind=? AND entry_key=? IF fence_generation=? AND fence_owner=? AND fence_phase=?",
		Args: []any{old.Generation + 1, owner, productRegistryRecovering, int64(1), productRegistryID,
			productRegistryGuardKind, "", old.Generation, old.Owner, old.Phase},
	}}
	for _, change := range changes {
		entry := change.Entry
		if change.Expected == 0 {
			statements = append(statements, productRegistryStatement{
				CQL:  "INSERT INTO " + productRegistryTable + " (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?) IF NOT EXISTS",
				Args: []any{productRegistryID, entry.Key.Kind, entry.Key.Key, entry.Version, entry.Payload, entry.Tombstone},
			})
		} else {
			statements = append(statements, productRegistryStatement{
				CQL:  "UPDATE " + productRegistryTable + " SET version=?,payload=?,tombstone=? WHERE registry_id=? AND entry_kind=? AND entry_key=? IF version=?",
				Args: []any{entry.Version, entry.Payload, entry.Tombstone, productRegistryID, entry.Key.Kind, entry.Key.Key, change.Expected},
			})
		}
	}
	applied, err := execute(ctx, statements)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}
