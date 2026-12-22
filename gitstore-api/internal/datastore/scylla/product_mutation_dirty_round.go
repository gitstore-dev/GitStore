// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

type productDirtyRoundPhase uint8

const (
	productDirtyRoundUnstarted productDirtyRoundPhase = iota
	productDirtyRoundAuthority
	productDirtyRoundNames
	productDirtyRoundUIDs
	productDirtyRoundReplay
	productDirtyRoundCertified
)

type productDirtyRound struct {
	version    string
	id         string
	epoch      int64
	phase      productDirtyRoundPhase
	cursor     []byte
	shard      int8
	baselineAt int64
	start      productCoverageSnapshot
	through    productCoverageSnapshot
}

const productDirtyBaselineIntervalSeconds = 300

var errProductDirtyWorkPending = errors.New("product dirty round has bounded work remaining")
var errProductDirtyCASLost = fmt.Errorf("%w: Product dirty progress changed concurrently", datastore.ErrProjectionNotReady)

type productDirtyRoundStore interface {
	load(context.Context) (productDirtyRound, error)
	save(context.Context, productDirtyRound, productDirtyRound) (bool, error)
	snapshot(context.Context) (productCoverageSnapshot, error)
	scan(context.Context, productDriftProgress) ([]byte, error)
	replay(context.Context, productDirtyReplayProgress) (bool, error)
	retire(context.Context, productCoverageSnapshot) (bool, error)
	now() int64
}

func productDirtySnapshotExtends(start, current productCoverageSnapshot) bool {
	for i := range start {
		if start[i].generation != current[i].generation || current[i].revision < start[i].revision {
			return false
		}
	}
	return true
}

func productDirtyReplayWorkSuperseded(target productDirtyReplayProgress, replayErr error, current productDirtyRound) bool {
	// A later epoch may be a new baseline caused by a replay gap. Its start
	// revision alone does not prove that the old certificate survived.
	if target.shard < 0 || int(target.shard) >= productNamespaceShardCount ||
		current.baselineAt <= 0 || current.phase != productDirtyRoundCertified ||
		current.epoch != target.epoch || current.id != target.round {
		return false
	}
	retired, ok := replayErr.(*productDirtyReplayRetiredError)
	if !ok {
		return false
	}
	progress := retired.progress
	if progress.round != target.round || progress.epoch != target.epoch || progress.shard != target.shard ||
		progress.generation != target.generation || progress.through != target.through ||
		progress.after < target.after || progress.after > target.through || retired.retired <= progress.after {
		return false
	}
	covered := current.through[target.shard]
	return covered.generation == target.generation && covered.revision == target.through &&
		retired.retired <= covered.revision
}

// A separately detected integrity violation must fence any in-flight baseline
// and revoke a published certificate across replicas before verification resumes.
func invalidateProductDirtyRound(ctx context.Context, store productDirtyRoundStore) error {
	for range productCoverageCASAttempts {
		progress, err := store.load(ctx)
		if err != nil {
			return err
		}
		if progress.epoch == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		if progress.phase == productDirtyRoundUnstarted {
			// Change the durable version even without a complete snapshot: an
			// in-flight starter may already have read the preceding version.
			next := productDirtyRound{epoch: progress.epoch + 1}
			applied, err := store.save(ctx, progress, next)
			if err != nil {
				return err
			}
			if applied {
				return nil
			}
			continue
		}
		start := progress.start
		if progress.phase == productDirtyRoundCertified {
			start = progress.through
		}
		next := productDirtyRound{
			id: uuid.NewString(), epoch: progress.epoch + 1,
			phase: productDirtyRoundAuthority, start: start, baselineAt: max(store.now(), 1),
		}
		applied, err := store.save(ctx, progress, next)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

// Each baseline page is independently fenced by clean queue snapshots. Writes
// between pages are retained for replay from the original baseline snapshot.
func advanceProductDirtyRound(ctx context.Context, store productDirtyRoundStore) error {
	err := advanceProductDirtyRoundStep(ctx, store)
	if errors.Is(err, errProductDirtyWorkPending) {
		return nil
	}
	return err
}

func advanceProductDirtyRoundStep(ctx context.Context, store productDirtyRoundStore) error {
	progress, err := store.load(ctx)
	if err != nil {
		return err
	}
	before, err := store.snapshot(ctx)
	if err != nil {
		return err
	}
	next := progress
	switch progress.phase {
	case productDirtyRoundUnstarted:
		if progress.epoch == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		next.id, next.epoch = uuid.NewString(), progress.epoch+1
		next.phase, next.start = productDirtyRoundAuthority, before
		next.cursor, next.shard, next.baselineAt = nil, 0, max(store.now(), 1)
	case productDirtyRoundAuthority, productDirtyRoundNames, productDirtyRoundUIDs:
		if !productDirtySnapshotExtends(progress.start, before) {
			return datastore.ErrProjectionNotReady
		}
		drift := productDriftProgress{phase: productDriftPhase(progress.phase), cursor: progress.cursor}
		cursor, scanErr := store.scan(ctx, drift)
		after, err := store.snapshot(ctx)
		if err != nil {
			return err
		}
		if before != after {
			return datastore.ErrProjectionNotReady
		}
		if scanErr != nil {
			return scanErr
		}
		next.cursor = cursor
		if len(cursor) == 0 {
			next.phase++
			if next.phase == productDirtyRoundReplay {
				next.through = after
			}
		}
	case productDirtyRoundReplay:
		if progress.shard < 0 || int(progress.shard) >= productNamespaceShardCount ||
			!productDirtySnapshotExtends(progress.through, before) {
			return datastore.ErrProjectionNotReady
		}
		shard := progress.shard
		for int(shard) < productNamespaceShardCount &&
			progress.start[shard] == progress.through[shard] {
			shard++
		}
		if int(shard) == productNamespaceShardCount {
			next.phase, next.shard = productDirtyRoundCertified, 0
			break
		}
		target := productDirtyReplayProgress{
			round: progress.id, epoch: progress.epoch, shard: shard,
			generation: progress.start[shard].generation,
			after:      progress.start[shard].revision, through: progress.through[shard].revision,
		}
		done, err := store.replay(ctx, target)
		switch err.(type) {
		case *productDirtyReplayRetiredError, *productDirtyReplaySupersededError:
			current, loadErr := store.load(ctx)
			if loadErr != nil {
				return loadErr
			}
			if productDirtyReplayWorkSuperseded(target, err, current) {
				return errProductDirtyCASLost
			}
			return datastore.ErrProjectionNotReady
		}
		if errors.Is(err, errProductDirtyReplayGap) {
			if progress.epoch == math.MaxInt64 {
				return datastore.ErrRepairRequired
			}
			next.id, next.epoch = uuid.NewString(), progress.epoch+1
			next.phase, next.shard = productDirtyRoundAuthority, 0
			next.cursor, next.start, next.baselineAt = nil, before, max(store.now(), 1)
			next.through = productCoverageSnapshot{}
			break
		}
		if err != nil {
			return err
		}
		if !done {
			return errProductDirtyWorkPending
		}
		if int(shard)+1 == productNamespaceShardCount {
			next.phase, next.shard = productDirtyRoundCertified, 0
		} else {
			next.shard = shard + 1
		}
	case productDirtyRoundCertified:
		if !productDirtySnapshotExtends(progress.through, before) {
			return datastore.ErrProjectionNotReady
		}
		now := store.now()
		if now > 0 && (now < progress.baselineAt || now-progress.baselineAt >= productDirtyBaselineIntervalSeconds) {
			if progress.epoch == math.MaxInt64 {
				return datastore.ErrRepairRequired
			}
			next.id, next.epoch = uuid.NewString(), progress.epoch+1
			next.phase, next.start = productDirtyRoundAuthority, before
			next.cursor, next.shard, next.baselineAt = nil, 0, now
			next.through = productCoverageSnapshot{}
			break
		}
		if before == progress.through {
			retired, err := store.retire(ctx, progress.through)
			if err != nil {
				return err
			}
			if !retired {
				return errProductDirtyWorkPending
			}
			return nil
		}
		if progress.epoch == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		next.id, next.epoch = uuid.NewString(), progress.epoch+1
		next.phase, next.shard = productDirtyRoundReplay, 0
		next.start, next.through = progress.through, before
	default:
		return datastore.ErrRepairRequired
	}
	applied, err := store.save(ctx, progress, next)
	if err != nil {
		return err
	}
	if !applied {
		return errProductDirtyCASLost
	}
	return nil
}
