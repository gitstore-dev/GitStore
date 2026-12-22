// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

var errProductDirtyReplayGap = errors.New("product dirty replay contains an unclassified revision")

type productDirtyReplayRetiredError struct {
	progress productDirtyReplayProgress
	retired  int64
}

type productDirtyReplaySupersededError struct {
	progress productDirtyReplayProgress
}

func (*productDirtyReplaySupersededError) Error() string {
	return "Product dirty replay checkpoint belongs to a later round"
}
func (*productDirtyReplaySupersededError) Is(target error) bool {
	return target == datastore.ErrProjectionNotReady
}

func (*productDirtyReplayRetiredError) Error() string {
	return "Product dirty replay prefix has been retired"
}
func (*productDirtyReplayRetiredError) Is(target error) bool {
	return target == datastore.ErrProjectionNotReady
}

type productDirtyReplayProgress struct {
	version    string
	round      string
	epoch      int64
	shard      int8
	generation gocql.UUID
	after      int64
	through    int64
}

type productDirtyLogEntry struct {
	revision int64
	record   productDirtyRecord
}

type productDirtyReplayStore interface {
	load(context.Context) (productDirtyReplayProgress, error)
	snapshot(context.Context) (productCoverageSnapshot, error)
	page(context.Context, productDirtyReplayProgress, int) ([]productDirtyLogEntry, error)
	verify(context.Context, productDirtyRecord) error
	save(context.Context, productDirtyReplayProgress, productDirtyReplayProgress) (bool, error)
}

func productDirtyReplayCheckpointError(target, observed productDirtyReplayProgress) error {
	if observed.epoch > target.epoch {
		return &productDirtyReplaySupersededError{progress: observed}
	}
	if observed.round != target.round || observed.epoch != target.epoch ||
		observed.shard != target.shard || observed.generation != target.generation ||
		observed.through != target.through || observed.after < target.after {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func productDirtyReplayRetentionError(progress productDirtyReplayProgress, retention productDirtyRetentionState) error {
	if retention.generation != progress.generation {
		return datastore.ErrProjectionNotReady
	}
	if retention.retired > progress.after {
		return &productDirtyReplayRetiredError{progress: progress, retired: retention.retired}
	}
	return nil
}

// A replay turn commits a bounded contiguous prefix. A concurrent mutation
// makes the whole observation retryable, including any apparent mismatch.
func advanceProductDirtyReplay(ctx context.Context, store productDirtyReplayStore, limit int) error {
	return advanceProductDirtyReplayForRound(ctx, store, limit, nil)
}

func advanceProductDirtyReplayForRound(ctx context.Context, store productDirtyReplayStore, limit int, target *productDirtyReplayProgress) error {
	if limit < 1 || limit > 256 {
		return datastore.ErrInvalidArgument
	}
	progress, err := store.load(ctx)
	if err != nil {
		return err
	}
	if target != nil {
		if err := productDirtyReplayCheckpointError(*target, progress); err != nil {
			return err
		}
	}
	if progress.shard < 0 || int(progress.shard) >= productNamespaceShardCount ||
		progress.generation == (gocql.UUID{}) || progress.after < 0 || progress.through < progress.after {
		return datastore.ErrRepairRequired
	}
	before, err := store.snapshot(ctx)
	if err != nil {
		return err
	}
	evidence := before[progress.shard]
	if evidence.generation != progress.generation || evidence.revision < progress.through {
		return datastore.ErrProjectionNotReady
	}
	entries, err := store.page(ctx, progress, limit)
	if err != nil {
		return err
	}
	if len(entries) > limit {
		return datastore.ErrRepairRequired
	}
	last := progress.after
	var verifyErr error
	for _, entry := range entries {
		if entry.revision <= last || entry.revision > progress.through {
			return datastore.ErrRepairRequired
		}
		if entry.revision != last+1 {
			return errProductDirtyReplayGap
		}
		last = entry.revision
		if err := store.verify(ctx, entry.record); err != nil {
			verifyErr = err
			break
		}
	}
	after, err := store.snapshot(ctx)
	if err != nil {
		return err
	}
	if before != after {
		return datastore.ErrProjectionNotReady
	}
	if verifyErr != nil {
		return verifyErr
	}
	if len(entries) < limit && last != progress.through {
		return errProductDirtyReplayGap
	}
	next := progress
	if len(entries) < limit {
		next.after = progress.through
	} else {
		next.after = last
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
