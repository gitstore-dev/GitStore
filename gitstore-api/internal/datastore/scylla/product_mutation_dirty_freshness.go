// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

type productDirtyScanFreshness struct {
	mu          sync.Mutex
	scanOnce    sync.Once
	scanGate    chan struct{}
	catchupOnce sync.Once
	catchupGate chan struct{}
	withdrawal  uint64
	observed    int64
	observedAt  time.Duration
	pending     int64
	pendingAt   time.Duration
	completed   int64
	proofAt     time.Duration
	hasProof    bool
	lastClock   time.Duration
	hasClock    bool
}

// Cancellation of one request is not evidence that shared scan state changed.
func productDirtyRequestCanceled(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !productDirtyRequestCanceled(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return productDirtyRequestCanceled(wrapped.Unwrap())
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// All methods below require mu. In-flight observations cannot reestablish a
// proof after the evidence was withdrawn.
func (f *productDirtyScanFreshness) reset() {
	f.observed, f.pending, f.completed = 0, 0, 0
	f.observedAt, f.pendingAt, f.proofAt = 0, 0, 0
	f.hasProof, f.hasClock = false, false
	f.withdrawal++
}

func (f *productDirtyScanFreshness) sampleClock(clock func() (time.Duration, error)) (time.Duration, error) {
	now, err := clock()
	if err != nil {
		f.reset()
		return 0, fmt.Errorf("read Product scan clock: %w", err)
	}
	if now < 0 || f.hasClock && now < f.lastClock {
		f.reset()
		return 0, datastore.ErrProjectionNotReady
	}
	f.lastClock, f.hasClock = now, true
	return now, nil
}

func (f *productDirtyScanFreshness) fail(ctx context.Context, err error) {
	if err == errProductDirtyCertificatePending || productDirtyRequestCanceled(err) ||
		ctx.Err() != nil && !errors.Is(err, datastore.ErrRepairRequired) && !errors.Is(err, datastore.ErrProjectionNotReady) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// Concurrent certificate reads have no shared observation order. In
	// doubt, revoke rather than discard an observed withdrawal as stale.
	f.reset()
}

type productDirtyScanReader interface {
	load(context.Context) (productDriftProgress, error)
}

func productContinuousDuration(seconds, nanos int64) (time.Duration, error) {
	if seconds < 0 || nanos < 0 || nanos >= int64(time.Second) ||
		seconds > (math.MaxInt64-nanos)/int64(time.Second) {
		return 0, datastore.ErrProjectionNotReady
	}
	return time.Duration(seconds*int64(time.Second) + nanos), nil
}

// The active and completed epochs survive checkpoint replacement. A serial
// observation of an older epoch precedes a later sweep's start, so its local
// read-start time is a conservative age bound for that sweep.
func readFreshProductDirtyCertificate(
	ctx context.Context,
	freshness *productDirtyScanFreshness,
	scans productDirtyScanReader,
	clock func() (time.Duration, error),
	read func(context.Context) (productCoverageSnapshot, error),
) (productCoverageSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return productCoverageSnapshot{}, err
	}
	proofAt, withdrawal, err := observeProductDirtyScan(ctx, freshness, scans, clock)
	if err != nil {
		return productCoverageSnapshot{}, err
	}
	snapshot, err := read(ctx)
	if err != nil {
		freshness.fail(ctx, err)
		return productCoverageSnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return productCoverageSnapshot{}, err
	}
	freshness.mu.Lock()
	now, err := freshness.sampleClock(clock)
	if err != nil {
		freshness.mu.Unlock()
		return productCoverageSnapshot{}, err
	}
	valid := freshness.withdrawal == withdrawal && now >= proofAt &&
		now-proofAt < productDirtyBaselineIntervalSeconds*time.Second
	freshness.mu.Unlock()
	if !valid {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	if err := ctx.Err(); err != nil {
		return productCoverageSnapshot{}, err
	}
	return snapshot, nil
}

// Serialize only the single durable scan checkpoint read, not the 64
// certificate coverage reads. This orders checkpoint observations even when
// database responses from overlapping requests would arrive out of order.
func observeProductDirtyScan(
	ctx context.Context,
	freshness *productDirtyScanFreshness,
	scans productDirtyScanReader,
	clock func() (time.Duration, error),
) (time.Duration, uint64, error) {
	freshness.scanOnce.Do(func() { freshness.scanGate = make(chan struct{}, 1) })
	select {
	case freshness.scanGate <- struct{}{}:
		defer func() { <-freshness.scanGate }()
	case <-ctx.Done():
		return 0, 0, ctx.Err()
	}
	freshness.mu.Lock()
	if err := ctx.Err(); err != nil {
		freshness.mu.Unlock()
		return 0, 0, err
	}
	start, err := freshness.sampleClock(clock)
	withdrawal := freshness.withdrawal
	freshness.mu.Unlock()
	if err != nil {
		return 0, 0, err
	}
	progress, err := scans.load(ctx)
	if err != nil {
		freshness.fail(ctx, err)
		return 0, 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, 0, err
	}
	freshness.mu.Lock()
	defer freshness.mu.Unlock()
	now, err := freshness.sampleClock(clock)
	if err != nil {
		return 0, 0, err
	}
	if freshness.withdrawal != withdrawal {
		return 0, 0, datastore.ErrProjectionNotReady
	}
	if progress.epoch < 0 || progress.completed < 0 || progress.completed > progress.epoch ||
		progress.epoch < freshness.observed || progress.completed < freshness.completed {
		freshness.reset()
		return 0, 0, datastore.ErrProjectionNotReady
	}
	freshness.completed = progress.completed
	if freshness.pending > 0 && progress.completed >= freshness.pending {
		freshness.proofAt, freshness.hasProof = freshness.pendingAt, true
		freshness.pending = 0
	}
	if freshness.observed > 0 && progress.completed > freshness.observed {
		freshness.proofAt, freshness.hasProof = freshness.observedAt, true
	}
	if progress.epoch > freshness.observed {
		if freshness.observed > 0 && progress.completed < progress.epoch {
			freshness.pending, freshness.pendingAt = progress.epoch, freshness.observedAt
		} else {
			freshness.pending = 0
		}
		freshness.observed = progress.epoch
	}
	if progress.epoch > 0 {
		freshness.observedAt = start
	}
	if !freshness.hasProof || now < freshness.proofAt ||
		now-freshness.proofAt >= productDirtyBaselineIntervalSeconds*time.Second {
		return 0, 0, datastore.ErrProjectionNotReady
	}
	return freshness.proofAt, freshness.withdrawal, nil
}
