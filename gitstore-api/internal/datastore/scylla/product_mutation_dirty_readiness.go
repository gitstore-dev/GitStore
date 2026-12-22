// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

var errProductDirtyCertificatePending = fmt.Errorf("%w: managed Product work remains", datastore.ErrProjectionNotReady)

func productDirtyCertificateRetryable(err error) bool {
	return err == datastore.ErrProjectionNotReady || err == errProductDirtyCertificatePending
}

func readProductDirtyCertificateInContext(
	ctx context.Context,
	read func(context.Context) (productCoverageSnapshot, error),
) (productCoverageSnapshot, error) {
	snapshot, err := read(ctx)
	if ctx.Err() == nil {
		return snapshot, err
	}
	if err == nil || err == errProductDirtyCertificatePending {
		return productCoverageSnapshot{}, ctx.Err()
	}
	return productCoverageSnapshot{}, errors.Join(err, ctx.Err())
}

// A clean but newer coverage revision can be replayed immediately instead of
// waiting for the background round-robin cursor. The same durable checks
// still decide admission; contention and incomplete work remain fail-closed.
func readProductDirtyCertificateWithCatchup(
	ctx context.Context,
	freshness *productDirtyScanFreshness,
	read func(context.Context) (productCoverageSnapshot, error),
	catchup func(context.Context) error,
) (productCoverageSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return productCoverageSnapshot{}, err
	}
	snapshot, err := readProductDirtyCertificateInContext(ctx, read)
	if !productDirtyCertificateRetryable(err) {
		return snapshot, err
	}
	freshness.catchupOnce.Do(func() { freshness.catchupGate = make(chan struct{}, 1) })
	select {
	case freshness.catchupGate <- struct{}{}:
		defer func() { <-freshness.catchupGate }()
	case <-ctx.Done():
		return productCoverageSnapshot{}, ctx.Err()
	}
	snapshot, err = readProductDirtyCertificateInContext(ctx, read)
	if !productDirtyCertificateRetryable(err) {
		return snapshot, err
	}
	if err := catchup(ctx); err != nil {
		_, pending := err.(*productDirtyPendingCoverage)
		if pending || err == errProductDirtyCASLost {
			// Recheck the durable round and every shard before classifying a
			// pending revision as distinct from certificate withdrawal.
			return readProductDirtyCertificateInContext(ctx, read)
		}
		return productCoverageSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return productCoverageSnapshot{}, err
	}
	return readProductDirtyCertificateInContext(ctx, read)
}

func requireProductDirtyCertificateAdmission(enabled bool) error {
	if !enabled {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

type productDirtyReadinessStore interface {
	load(context.Context) (productDirtyRound, error)
	snapshot(context.Context) (productCoverageSnapshot, error)
}

func readProductDirtyCertificate(ctx context.Context, store productDirtyReadinessStore) (productCoverageSnapshot, error) {
	if err := requireProductDirtyCertificateAdmission(true); err != nil {
		return productCoverageSnapshot{}, err
	}
	return readProductDirtyCertificateEvidence(ctx, store)
}

// Evidence alone is not admission; callers also require process-local scan
// freshness. The timestamp schedules rescans, not admission freshness.
func readProductDirtyCertificateEvidence(ctx context.Context, store productDirtyReadinessStore) (productCoverageSnapshot, error) {
	before, err := store.load(ctx)
	if err != nil {
		return productCoverageSnapshot{}, err
	}
	if before.phase == productDirtyRoundReplay && before.baselineAt > 0 {
		return readProductDirtyReplayPending(ctx, store, before)
	}
	if before.phase != productDirtyRoundCertified || before.baselineAt <= 0 {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	snapshot, err := store.snapshot(ctx)
	if pending, ok := err.(*productDirtyPendingCoverage); ok {
		after, loadErr := store.load(ctx)
		if loadErr != nil {
			return productCoverageSnapshot{}, loadErr
		}
		if productDirtyRoundUnchanged(before, after) && pending.extends(before.through) {
			return productCoverageSnapshot{}, errProductDirtyCertificatePending
		}
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return productCoverageSnapshot{}, err
	}
	after, err := store.load(ctx)
	if err != nil {
		return productCoverageSnapshot{}, err
	}
	if !productDirtyRoundUnchanged(before, after) || snapshot != before.through {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}

	return snapshot, nil
}

func readProductDirtyReplayPending(ctx context.Context, store productDirtyReadinessStore, before productDirtyRound) (productCoverageSnapshot, error) {
	if !productDirtySnapshotExtends(before.start, before.through) {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	snapshot, err := store.snapshot(ctx)
	if pending, ok := err.(*productDirtyPendingCoverage); ok {
		if !pending.extends(before.through) {
			return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
		}
	} else if err != nil {
		return productCoverageSnapshot{}, err
	} else if !productDirtySnapshotExtends(before.through, snapshot) {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	after, err := store.load(ctx)
	if err != nil {
		return productCoverageSnapshot{}, err
	}
	if before.id != after.id || before.epoch != after.epoch || before.baselineAt != after.baselineAt ||
		before.start != after.start || before.through != after.through ||
		after.phase != productDirtyRoundReplay && after.phase != productDirtyRoundCertified ||
		after.phase == productDirtyRoundReplay && after.shard < before.shard ||
		before.version == after.version && (before.phase != after.phase || before.shard != after.shard) {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	return productCoverageSnapshot{}, errProductDirtyCertificatePending
}

func productDirtyRoundUnchanged(before, after productDirtyRound) bool {
	return before.version == after.version && after.phase == productDirtyRoundCertified &&
		before.id == after.id && before.epoch == after.epoch &&
		before.baselineAt == after.baselineAt && before.through == after.through
}
