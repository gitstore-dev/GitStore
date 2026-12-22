// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
)

const (
	productMutationRecoveryBatch         = 64
	productMutationRecoveryMaxPages      = 16
	productMutationRecoveryInterval      = 5 * time.Second
	productMutationCoverageShardsPerTurn = 4
	productMutationDriftPagesPerTurn     = 16
	productMutationDriftTurnTimeout      = 4 * time.Second
)

type productMutationRecoveryReadiness struct {
	ready               atomic.Bool
	registryWarningSent atomic.Bool
	registryDriftFailed atomic.Bool
	registryState       atomic.Int32
	check               func(context.Context) error
}

const (
	productRegistryNotRequired int32 = iota
	productRegistryPending
	productRegistrySuspended
	productRegistryReady
)

func (r *productMutationRecoveryReadiness) Ready(ctx context.Context) error {
	if r == nil || !r.ready.Load() || r.registryDriftFailed.Load() {
		return errors.New("product mutation recovery is not ready")
	}
	state := r.registryState.Load()
	if state != productRegistryNotRequired && state != productRegistryReady {
		return errors.New("product mutation recovery is not ready")
	}
	if r.check != nil {
		return r.check(ctx)
	}
	return nil
}

func (r *productMutationRecoveryReadiness) setReady(ready bool) {
	if r != nil {
		r.ready.Store(ready)
	}
}

func (r *productMutationRecoveryReadiness) observeProgress() {
	if r != nil {
		r.ready.Store(false)
	}
}

func runProductMutationRecoveryPass(
	ctx context.Context,
	recoverer productMutationIntentRecoverer,
	readiness *productMutationRecoveryReadiness,
	log *zap.Logger,
) (bool, error) {
	if readiness == nil || readiness.check == nil {
		readiness.observeProgress()
	}
	for page := 0; page < productMutationRecoveryMaxPages; page++ {
		if err := ctx.Err(); err != nil {
			readiness.setReady(false)
			return false, err
		}
		processed, err := recoverer.RecoverProductMutationIntents(ctx, productMutationRecoveryBatch)
		if err != nil {
			readiness.setReady(false)
			return false, err
		}
		if processed < 0 || processed > productMutationRecoveryBatch {
			readiness.setReady(false)
			return false, errors.New("product mutation recovery returned an invalid batch count")
		}
		if processed < productMutationRecoveryBatch {
			if err := ctx.Err(); err != nil {
				readiness.setReady(false)
				return false, err
			}
			// A short scan can skip deferred, leased, or cursor-preceding intents.
			return false, nil
		}
	}
	log.Warn("Product mutation recovery startup pass reached its page bound")
	return false, nil
}

type productMutationCoverageAdvancer interface {
	AdvanceProductMutationCoverage(context.Context, int) error
}

type productMutationDirtyCoverageAdvancer interface {
	AdvanceProductMutationDirtyCoverage(context.Context, int) error
}

type productMutationDriftAdvancer interface {
	AdvanceProductMutationDrift(context.Context) error
}

type productMutationDriftBatchAdvancer interface {
	AdvanceProductMutationDriftBatch(context.Context, int) error
}

type productMutationDriftProgressAdvancer interface {
	AdvanceProductMutationDriftBatchProgress(context.Context, int) (bool, error)
}

type productMutationDirtyAdvancer interface {
	AdvanceProductMutationDirtyRecovery(context.Context, int, int) error
	CheckProductMutationDirtyRecovery(context.Context) error
}

type productRegistryRecoveryAdvancer interface {
	AdvanceProductRegistryRecovery(context.Context, int) (bool, error)
}

type productRegistryListingDriftAdvancer interface {
	AdvanceProductRegistryListingDrift(context.Context) error
}

func productRegistryRecoveryExpected(err error) bool {
	if err == nil {
		return true
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !productRegistryRecoveryExpected(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return productRegistryRecoveryExpected(wrapped.Unwrap())
	}
	return err == datastore.ErrProjectionNotReady || err == datastore.ErrConflict || err == context.DeadlineExceeded
}

// A joined error can contain both a timeout and an unrelated failure.
func productRecoveryDeadlineOnly(err error) bool {
	if !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !productRecoveryDeadlineOnly(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return productRecoveryDeadlineOnly(wrapped.Unwrap())
	}
	return true
}

func runProductMutationDirtyTurn(ctx context.Context, recoverer productMutationIntentRecoverer) (bool, error) {
	dirty, ok := recoverer.(productMutationDirtyAdvancer)
	if !ok {
		return false, nil
	}
	turn, cancel := context.WithTimeout(ctx, productMutationDriftTurnTimeout)
	err := dirty.AdvanceProductMutationDirtyRecovery(turn, productMutationCoverageShardsPerTurn, productMutationDriftPagesPerTurn)
	cancel()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if errors.Is(err, datastore.ErrRepairRequired) {
		return false, err
	}
	if errors.Is(err, datastore.ErrProjectionNotReady) {
		return false, nil
	}
	if err != nil && !productRecoveryDeadlineOnly(err) {
		return false, err
	}

	// A maintenance timeout does not revoke a certificate. Recheck it with
	// its own bounded context rather than reusing the expired work deadline.
	check, cancel := context.WithTimeout(ctx, productMutationDriftTurnTimeout)
	defer cancel()
	err = dirty.CheckProductMutationDirtyRecovery(check)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if errors.Is(err, datastore.ErrRepairRequired) {
		return false, err
	}
	if errors.Is(err, datastore.ErrProjectionNotReady) || productRecoveryDeadlineOnly(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if check.Err() != nil {
		return false, nil
	}
	return true, nil
}

func runProductMutationCoverageTurn(ctx context.Context, recoverer productMutationIntentRecoverer) error {
	if coverage, ok := recoverer.(productMutationDirtyCoverageAdvancer); ok {
		return coverage.AdvanceProductMutationDirtyCoverage(ctx, productMutationCoverageShardsPerTurn)
	}
	if coverage, ok := recoverer.(productMutationCoverageAdvancer); ok {
		return coverage.AdvanceProductMutationCoverage(ctx, productMutationCoverageShardsPerTurn)
	}
	return nil
}

func runProductMutationDriftTurn(ctx context.Context, recoverer productMutationIntentRecoverer) error {
	_, err := runProductMutationDriftTurnProgress(ctx, recoverer)
	return err
}

func runProductMutationDriftTurnProgress(ctx context.Context, recoverer productMutationIntentRecoverer) (bool, error) {
	if drift, ok := recoverer.(productMutationDriftAdvancer); ok {
		turn, cancel := context.WithTimeout(ctx, productMutationDriftTurnTimeout)
		defer cancel()
		var err error
		var more bool
		if batch, ok := recoverer.(productMutationDriftProgressAdvancer); ok {
			more, err = batch.AdvanceProductMutationDriftBatchProgress(turn, productMutationDriftPagesPerTurn)
		} else if batch, ok := recoverer.(productMutationDriftBatchAdvancer); ok {
			err = batch.AdvanceProductMutationDriftBatch(turn, productMutationDriftPagesPerTurn)
		} else {
			err = drift.AdvanceProductMutationDrift(turn)
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if errors.Is(err, datastore.ErrRepairRequired) {
			return false, err
		}
		if errors.Is(err, datastore.ErrProjectionNotReady) {
			return false, nil
		}
		if productRecoveryDeadlineOnly(err) {
			return more, nil
		}
		return more && err == nil, err
	}
	return false, nil
}

func runProductMutationRecoveryCycle(
	ctx context.Context,
	recoverer productMutationIntentRecoverer,
	readiness *productMutationRecoveryReadiness,
	log *zap.Logger,
) bool {
	_, err := runProductMutationRecoveryPass(ctx, recoverer, readiness, log)
	if err != nil {
		log.Warn("Product mutation recovery pass failed", zap.Error(err))
		return false
	}
	if readiness != nil && readiness.registryState.Load() == productRegistryPending {
		readiness.setReady(false)
		return false
	}
	if err := runProductMutationCoverageTurn(ctx, recoverer); err != nil {
		readiness.setReady(false)
		log.Warn("Product mutation coverage turn failed", zap.Error(err))
		return false
	}
	moreDrift, err := runProductMutationDriftTurnProgress(ctx, recoverer)
	if err != nil {
		readiness.setReady(false)
		log.Warn("Product mutation drift turn failed", zap.Error(err))
		return false
	}
	ready, err := runProductMutationDirtyTurn(ctx, recoverer)
	if err != nil {
		readiness.setReady(false)
		log.Warn("Product mutation dirty recovery turn failed", zap.Error(err))
		return false
	}
	if ctx.Err() == nil && readiness != nil && readiness.check != nil {
		readiness.setReady(ready && readiness.registryState.Load() != productRegistrySuspended)
	}
	return moreDrift && ctx.Err() == nil
}

func runProductRegistryRecoveryTurn(ctx context.Context, registry productRegistryRecoveryAdvancer, readiness *productMutationRecoveryReadiness, log *zap.Logger) bool {
	done, err := registry.AdvanceProductRegistryRecovery(ctx, productMutationDriftPagesPerTurn)
	if ctx.Err() != nil {
		return false
	}
	state := productRegistryPending
	switch {
	case err == datastore.ErrProductRegistryCleanupPending:
		state = productRegistrySuspended
	case err == datastore.ErrProductRegistryRecoverySuspended:
		state = productRegistrySuspended
		if readiness == nil || !readiness.registryWarningSent.Swap(true) {
			log.Warn("Product registry recovery suspended pending safe cutover", zap.Error(err))
		}
	case !productRegistryRecoveryExpected(err):
		log.Warn("Product registry recovery turn failed", zap.Error(err))
	case errors.Is(err, context.DeadlineExceeded):
		log.Warn("Product registry recovery request timed out", zap.Error(err))
	case err == nil && done:
		state = productRegistryReady
		if readiness != nil {
			readiness.registryWarningSent.Store(false)
		}
	}
	if readiness != nil {
		readiness.registryState.Store(state)
		if state != productRegistryReady {
			readiness.setReady(false)
		}
	}
	return err == nil && !done
}

func runProductRegistryRecovery(ctx context.Context, registry productRegistryRecoveryAdvancer, readiness *productMutationRecoveryReadiness, log *zap.Logger) {
	ticker := time.NewTicker(productMutationRecoveryInterval)
	defer ticker.Stop()
	for {
		immediate := runProductRegistryRecoveryTurn(ctx, registry, readiness, log)
		if immediate {
			select {
			case <-ctx.Done():
				return
			default:
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Drift has a work bound, not a deadline spanning multiple Scylla requests.
// The driver's request timeout still applies, independently of intent recovery.
func runProductRegistryListingDrift(ctx context.Context, drift productRegistryListingDriftAdvancer, readiness *productMutationRecoveryReadiness, log *zap.Logger) {
	ticker := time.NewTicker(productMutationRecoveryInterval)
	defer ticker.Stop()
	for {
		err := drift.AdvanceProductRegistryListingDrift(ctx)
		if ctx.Err() != nil {
			return
		}
		if readiness != nil {
			readiness.registryDriftFailed.Store(err != nil)
		}
		if err != nil {
			log.Warn("Product registry listing drift turn failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func runProductMutationRecovery(
	ctx context.Context,
	recoverer productMutationIntentRecoverer,
	readiness *productMutationRecoveryReadiness,
	log *zap.Logger,
) {
	ticker := time.NewTicker(productMutationRecoveryInterval)
	defer ticker.Stop()
	metrics := newProductMutationSampleMetrics(otel.Meter("gitstore/api/product-recovery"))
	shard := 0
	var registryDone chan struct{}
	if registry, ok := recoverer.(productRegistryRecoveryAdvancer); ok {
		if readiness != nil {
			readiness.registryState.Store(productRegistryPending)
			readiness.setReady(false)
		}
		registryDone = make(chan struct{})
		go func() {
			defer close(registryDone)
			runProductRegistryRecovery(ctx, registry, readiness, log)
		}()
	}
	var driftDone chan struct{}
	defer func() {
		if registryDone != nil {
			<-registryDone
		}
		if driftDone != nil {
			<-driftDone
		}
	}()
	for {
		immediate := runProductMutationRecoveryCycle(ctx, recoverer, readiness, log)
		if driftDone == nil && ctx.Err() == nil {
			if drift, ok := recoverer.(productRegistryListingDriftAdvancer); ok {
				driftDone = make(chan struct{})
				go func() {
					defer close(driftDone)
					runProductRegistryListingDrift(ctx, drift, readiness, log)
				}()
			}
		}
		if ctx.Err() == nil {
			metrics.observe(ctx, recoverer, shard)
			shard = (shard + 1) % 64
		}
		if immediate {
			select {
			case <-ctx.Done():
				readiness.setReady(false)
				return
			default:
				continue
			}
		}
		select {
		case <-ctx.Done():
			readiness.setReady(false)
			return
		case <-ticker.C:
		}
	}
}
