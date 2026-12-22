// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type productMutationRecoveryStub struct {
	cancel context.CancelFunc
	calls  chan int
}

type productDriftRecovererStub struct {
	err   error
	calls int
}

type productDriftBatchRecovererStub struct {
	productDriftRecovererStub
	limit int
}

type productDriftTimedFailureStub struct{ productDriftRecovererStub }

type productRegistryRecoveryStub struct {
	done          bool
	err           error
	recoveryCalls int
}

type productRegistryDriftFailureStub struct {
	productRegistryRecoveryStub
	err error
}

func (s *productRegistryDriftFailureStub) AdvanceProductRegistryListingDrift(context.Context) error {
	return s.err
}

func (s *productRegistryRecoveryStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	s.recoveryCalls++
	return 0, nil
}

func (s *productRegistryRecoveryStub) AdvanceProductRegistryRecovery(context.Context, int) (bool, error) {
	return s.done, s.err
}

type checkpointRegistryRecoveryStub struct {
	progress *atomic.Int32
	stopAt   int32
	cancel   context.CancelFunc
}

func (s *checkpointRegistryRecoveryStub) AdvanceProductRegistryRecovery(ctx context.Context, limit int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	progress := s.progress.Add(1)
	if progress == s.stopAt {
		s.cancel()
	}
	return progress >= 80, nil
}

func TestRegistryWorkerContinuesCheckpointsImmediatelyAcrossRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var progress atomic.Int32
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runProductRegistryRecovery(ctx, &checkpointRegistryRecoveryStub{&progress, 19, cancel}, nil, zap.NewNop())
		}()
		<-done
		require.EqualValues(t, 19, progress.Load())

		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		readiness := &productMutationRecoveryReadiness{}
		done = make(chan struct{})
		go func() {
			defer close(done)
			runProductRegistryRecovery(ctx, &checkpointRegistryRecoveryStub{&progress, 0, cancel}, readiness, zap.NewNop())
		}()
		synctest.Wait()
		require.EqualValues(t, 80, progress.Load())
		require.Equal(t, productRegistryReady, readiness.registryState.Load())
		require.Equal(t, start, time.Now(), "successful continuation must not wait for periodic ticks")
		cancel()
		<-done
	})
}

type retryRegistryRecoveryStub struct{ calls atomic.Int32 }

func (s *retryRegistryRecoveryStub) AdvanceProductRegistryRecovery(context.Context, int) (bool, error) {
	if s.calls.Add(1) == 1 {
		return false, datastore.ErrConflict
	}
	return true, nil
}

func TestRegistryWorkerBacksOffOnRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &retryRegistryRecoveryStub{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runProductRegistryRecovery(ctx, stub, nil, zap.NewNop())
		}()
		synctest.Wait()
		require.EqualValues(t, 1, stub.calls.Load())
		time.Sleep(productMutationRecoveryInterval)
		synctest.Wait()
		require.EqualValues(t, 2, stub.calls.Load())
		cancel()
		<-done
	})
}

type checkpointProductDriftStub struct {
	progress *atomic.Int32
	passes   *atomic.Int32
	stopAt   int32
	cancel   context.CancelFunc
}

func (s *checkpointProductDriftStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	s.passes.Add(1)
	return 0, nil
}

func (*checkpointProductDriftStub) AdvanceProductMutationDrift(context.Context) error { return nil }

func (s *checkpointProductDriftStub) AdvanceProductMutationDriftBatchProgress(ctx context.Context, limit int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if limit != productMutationDriftPagesPerTurn {
		return false, errors.New("wrong work bound")
	}
	progress := s.progress.Add(1)
	if progress == s.stopAt {
		s.cancel()
	}
	return progress < 80, nil
}

func TestProductRecoveryDriftContinuesAcrossRestartWithoutStarvingRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var progress, passes atomic.Int32
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runProductMutationRecovery(ctx, &checkpointProductDriftStub{&progress, &passes, 19, cancel}, nil, zap.NewNop())
		}()
		<-done
		require.EqualValues(t, 19, progress.Load())

		ctx, cancel = context.WithCancel(t.Context())
		done = make(chan struct{})
		go func() {
			defer close(done)
			runProductMutationRecovery(ctx, &checkpointProductDriftStub{&progress, &passes, 0, cancel}, nil, zap.NewNop())
		}()
		synctest.Wait()
		require.EqualValues(t, 80, progress.Load())
		require.EqualValues(t, 80, passes.Load(), "intent recovery must run between bounded turns")
		require.Equal(t, start, time.Now(), "checkpoint continuation must not wait for periodic ticks")
		cancel()
		<-done
	})
}

type retryProductDriftStub struct {
	calls atomic.Int32
	err   error
}

func (*retryProductDriftStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	return 0, nil
}
func (*retryProductDriftStub) AdvanceProductMutationDrift(context.Context) error { return nil }
func (s *retryProductDriftStub) AdvanceProductMutationDriftBatchProgress(context.Context, int) (bool, error) {
	if s.calls.Add(1) == 1 {
		return false, s.err
	}
	return false, nil
}

func TestProductRecoveryDriftRetriesStallsAndErrorsOnTick(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{{"no progress", nil}, {"not ready", datastore.ErrProjectionNotReady}, {"conflict", datastore.ErrConflict}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stub := &retryProductDriftStub{err: test.err}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					runProductMutationRecovery(ctx, stub, nil, zap.NewNop())
				}()
				synctest.Wait()
				require.EqualValues(t, 1, stub.calls.Load())
				time.Sleep(productMutationRecoveryInterval)
				synctest.Wait()
				require.EqualValues(t, 2, stub.calls.Load())
				cancel()
				<-done
			})
		})
	}
}

type deadlineProductDriftStub struct{ productDriftRecovererStub }

func (*deadlineProductDriftStub) AdvanceProductMutationDriftBatchProgress(context.Context, int) (bool, error) {
	return true, context.DeadlineExceeded
}

func TestProductRecoveryDriftContinuesAfterTimedProgress(t *testing.T) {
	more, err := runProductMutationDriftTurnProgress(t.Context(), &deadlineProductDriftStub{})
	require.NoError(t, err)
	require.True(t, more)
}

func TestPendingProductRegistryDoesNotBlockIntentRecovery(t *testing.T) {
	stub := &productRegistryRecoveryStub{}
	readiness := &productMutationRecoveryReadiness{}
	readiness.registryState.Store(productRegistryPending)
	readiness.setReady(true)
	runProductRegistryRecoveryTurn(t.Context(), stub, readiness, zap.NewNop())
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Equal(t, 1, stub.recoveryCalls)
	require.Error(t, readiness.Ready(t.Context()))
	stub.done = true
	runProductRegistryRecoveryTurn(t.Context(), stub, readiness, zap.NewNop())
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Equal(t, 2, stub.recoveryCalls)
}

func TestSuspendedRegistryRecoveryDoesNotBlockOtherMaintenance(t *testing.T) {
	stub := &productRegistryRecoveryStub{err: datastore.ErrProductRegistryRecoverySuspended}
	readiness := &productMutationRecoveryReadiness{check: func(context.Context) error { return nil }}
	readiness.setReady(true)
	runProductRegistryRecoveryTurn(t.Context(), stub, readiness, zap.NewNop())
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Equal(t, 1, stub.recoveryCalls)
	require.Error(t, readiness.Ready(t.Context()))
	require.True(t, readiness.registryWarningSent.Load())
}

func TestPendingRegistryCleanupDoesNotBlockIntentRecovery(t *testing.T) {
	stub := &productRegistryRecoveryStub{err: datastore.ErrProductRegistryCleanupPending}
	readiness := &productMutationRecoveryReadiness{check: func(context.Context) error { return nil }}
	readiness.setReady(true)
	runProductRegistryRecoveryTurn(t.Context(), stub, readiness, zap.NewNop())
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Equal(t, 1, stub.recoveryCalls)
	require.Error(t, readiness.Ready(t.Context()))
}

func TestRegistryListingDriftFailureDoesNotStarveIntents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &productRegistryDriftFailureStub{
			productRegistryRecoveryStub: productRegistryRecoveryStub{err: datastore.ErrProductRegistryRecoverySuspended},
			err:                         errors.New("storage failed"),
		}
		core, logs := observer.New(zap.WarnLevel)
		readiness := &productMutationRecoveryReadiness{check: func(context.Context) error { return nil }}
		ctx, cancel := context.WithCancel(t.Context())
		go runProductRegistryListingDrift(ctx, stub, readiness, zap.New(core))
		synctest.Wait()
		runProductMutationRecoveryCycle(ctx, stub, readiness, zap.New(core))
		require.Equal(t, 1, stub.recoveryCalls)
		readiness.setReady(true)
		require.Error(t, readiness.Ready(ctx))
		entries := logs.FilterMessage("Product registry listing drift turn failed").All()
		require.Len(t, entries, 1)
		require.Contains(t, entries[0].ContextMap()["error"], "storage failed")
		cancel()
		synctest.Wait()
	})
}

type blockedRegistryDriftStub struct {
	productRegistryRecoveryStub
	started chan struct{}
}

func (s *blockedRegistryDriftStub) AdvanceProductRegistryListingDrift(ctx context.Context) error {
	close(s.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestRegistryListingDriftDoesNotDelayRecoveryCycles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &blockedRegistryDriftStub{
			productRegistryRecoveryStub: productRegistryRecoveryStub{err: datastore.ErrProductRegistryRecoverySuspended},
			started:                     make(chan struct{}),
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runProductMutationRecovery(ctx, stub, &productMutationRecoveryReadiness{}, zap.NewNop())
		}()
		<-stub.started
		time.Sleep(3 * productMutationRecoveryInterval)
		synctest.Wait()
		require.GreaterOrEqual(t, stub.recoveryCalls, 4)
		cancel()
		<-done
	})
}

type slowRegistryRecoveryStub struct {
	intents atomic.Int32
	turns   atomic.Int32
	started chan struct{}
}

func (s *slowRegistryRecoveryStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	s.intents.Add(1)
	return 0, nil
}

func (s *slowRegistryRecoveryStub) AdvanceProductRegistryRecovery(ctx context.Context, limit int) (bool, error) {
	if limit != productMutationDriftPagesPerTurn {
		return false, errors.New("unexpected turn limit")
	}
	if s.turns.Add(1) == 1 {
		close(s.started)
	}
	for range 3 {
		request, cancel := context.WithTimeout(ctx, 45*time.Second)
		select {
		case <-time.After(44 * time.Second):
			cancel()
		case <-request.Done():
			err := request.Err()
			cancel()
			return false, err
		}
	}
	return false, datastore.ErrProductRegistryRecoverySuspended
}

func TestSlowRegistryRecoveryDoesNotStarveIntents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &slowRegistryRecoveryStub{started: make(chan struct{})}
		readiness := &productMutationRecoveryReadiness{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			runProductMutationRecovery(ctx, stub, readiness, zap.NewNop())
		}()
		<-stub.started
		time.Sleep(3*44*time.Second + time.Second)
		synctest.Wait()
		require.GreaterOrEqual(t, stub.turns.Load(), int32(2))
		require.GreaterOrEqual(t, stub.intents.Load(), int32(20))
		require.Error(t, readiness.Ready(ctx))
		cancel()
		<-done
	})
}

func TestProductRegistryRecoveryDoesNotMaskJoinedFailures(t *testing.T) {
	require.True(t, productRegistryRecoveryExpected(errors.Join(datastore.ErrConflict, context.DeadlineExceeded)))
	require.False(t, productRegistryRecoveryExpected(errors.Join(datastore.ErrConflict, datastore.ErrRepairRequired)))
	require.False(t, productRegistryRecoveryExpected(errors.Join(datastore.ErrProjectionNotReady, errors.New("database failure"))))
}

func TestProductRegistryRecoveryLogsUnexpectedFailures(t *testing.T) {
	stub := &productRegistryRecoveryStub{err: errors.Join(datastore.ErrConflict, errors.New("storage failed"))}
	readiness := &productMutationRecoveryReadiness{}
	readiness.registryState.Store(productRegistryReady)
	readiness.setReady(true)
	core, logs := observer.New(zap.WarnLevel)
	runProductRegistryRecoveryTurn(t.Context(), stub, readiness, zap.New(core))
	require.Error(t, readiness.Ready(t.Context()))
	entries := logs.FilterMessage("Product registry recovery turn failed").All()
	require.Len(t, entries, 1)
	require.Contains(t, entries[0].ContextMap()["error"], "storage failed")
}

func (*productDriftTimedFailureStub) AdvanceProductMutationDrift(ctx context.Context) error {
	<-ctx.Done()
	return errors.Join(datastore.ErrRepairRequired, ctx.Err())
}

type productDriftTimedUnexpectedFailureStub struct {
	productDriftRecovererStub
	err error
}

func (s *productDriftTimedUnexpectedFailureStub) AdvanceProductMutationDrift(ctx context.Context) error {
	<-ctx.Done()
	return errors.Join(s.err, ctx.Err())
}

type productDirtyRecovererStub struct {
	err        error
	checkErr   error
	shards     int
	pages      int
	checked    bool
	advanceCtx context.Context
	checkCtx   context.Context
	wait       bool
}

func (*productDirtyRecovererStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	return 0, nil
}

func (s *productDirtyRecovererStub) AdvanceProductMutationDirtyRecovery(ctx context.Context, shards, pages int) error {
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("missing dirty recovery deadline")
	}
	s.shards, s.pages = shards, pages
	s.advanceCtx = ctx
	if s.wait {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.err
}

func (s *productDirtyRecovererStub) CheckProductMutationDirtyRecovery(ctx context.Context) error {
	s.checked = true
	s.checkCtx = ctx
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.checkErr
}

func TestProductDirtyTurnRequiresCertification(t *testing.T) {
	stub := &productDirtyRecovererStub{checkErr: datastore.ErrProjectionNotReady}
	ready, err := runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.False(t, ready)
	require.True(t, stub.checked)
	require.Equal(t, productMutationCoverageShardsPerTurn, stub.shards)
	require.Equal(t, productMutationDriftPagesPerTurn, stub.pages)
	stub.checked, stub.err = false, datastore.ErrRepairRequired
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.False(t, ready)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.False(t, stub.checked)
	stub.err, stub.checkErr = nil, nil
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.True(t, ready)
}

func TestProductDirtyTurnChecksCertificateAfterAdvanceDeadline(t *testing.T) {
	stub := &productDirtyRecovererStub{err: context.DeadlineExceeded}
	ready, err := runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.True(t, stub.checked)
	require.True(t, ready)
	require.NotSame(t, stub.advanceCtx, stub.checkCtx)

	stub.checked = false
	stub.err = fmt.Errorf("advance: %w", context.DeadlineExceeded)
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.True(t, stub.checked)
	require.True(t, ready)

	stub.checked = false
	stub.checkErr = datastore.ErrProjectionNotReady
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.True(t, stub.checked)
	require.False(t, ready)

	stub.checked = false
	stub.checkErr = fmt.Errorf("check: %w", context.DeadlineExceeded)
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.True(t, stub.checked)
	require.False(t, ready)

	stub.checked = false
	stub.checkErr = datastore.ErrRepairRequired
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.True(t, stub.checked)
	require.False(t, ready)

	stub.checked = false
	stub.checkErr = context.DeadlineExceeded
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.True(t, stub.checked)
	require.False(t, ready)

	stub.checked = false
	stub.err = errors.Join(context.DeadlineExceeded, errors.New("unexpected failure"))
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.ErrorIs(t, err, stub.err)
	require.False(t, stub.checked)
	require.False(t, ready)

	stub.err = errors.Join(context.DeadlineExceeded, datastore.ErrRepairRequired)
	ready, err = runProductMutationDirtyTurn(t.Context(), stub)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.False(t, stub.checked)
	require.False(t, ready)
}

func TestProductDirtyTurnDoesNotCheckAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stub := &productDirtyRecovererStub{err: context.DeadlineExceeded}
	ready, err := runProductMutationDirtyTurn(ctx, stub)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, stub.checked)
	require.False(t, ready)
}

func TestProductDirtyTurnRechecksAfterExpiredWorkContext(t *testing.T) {
	stub := &productDirtyRecovererStub{wait: true}
	ready, err := runProductMutationDirtyTurn(t.Context(), stub)
	require.NoError(t, err)
	require.ErrorIs(t, stub.advanceCtx.Err(), context.DeadlineExceeded)
	require.True(t, stub.checked)
	require.NotSame(t, stub.advanceCtx, stub.checkCtx)
	require.True(t, ready)
}

func TestProductRecoveryCycleCannotCertifyWithoutDirtySupport(t *testing.T) {
	stub := &productCoverageRecovererStub{}
	readiness := &productMutationRecoveryReadiness{check: func(context.Context) error { return nil }}
	readiness.setReady(true)
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Equal(t, 1, stub.called)
	require.Error(t, readiness.Ready(t.Context()))
}

func TestProductRecoveryCyclePromotesOnlyLiveCertifiedEvidence(t *testing.T) {
	stub := &productDirtyRecovererStub{}
	readiness := &productMutationRecoveryReadiness{check: stub.CheckProductMutationDirtyRecovery}
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.NoError(t, readiness.Ready(t.Context()))
	require.True(t, stub.checked)

	stub.checkErr = datastore.ErrProjectionNotReady
	require.ErrorIs(t, readiness.Ready(t.Context()), datastore.ErrProjectionNotReady)
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Error(t, readiness.Ready(t.Context()))

	stub.checkErr, stub.err = nil, datastore.ErrProjectionNotReady
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Error(t, readiness.Ready(t.Context()))

	stub.err = datastore.ErrRepairRequired
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Error(t, readiness.Ready(t.Context()))

	stub.err = nil
	readiness.check = nil
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.Error(t, readiness.Ready(t.Context()))
}

type productDirtyLoopRecoverer struct {
	called chan struct{}
}

type failingProductCoverageDirtyRecoverer struct {
	productDirtyRecovererStub
}

func (*failingProductCoverageDirtyRecoverer) AdvanceProductMutationCoverage(context.Context, int) error {
	return datastore.ErrRepairRequired
}

func TestProductRecoveryCycleDoesNotCertifyAfterCoverageFailure(t *testing.T) {
	stub := &failingProductCoverageDirtyRecoverer{}
	readiness := &productMutationRecoveryReadiness{check: stub.CheckProductMutationDirtyRecovery}
	readiness.setReady(true)
	runProductMutationRecoveryCycle(t.Context(), stub, readiness, zap.NewNop())
	require.False(t, stub.checked)
	require.Error(t, readiness.Ready(t.Context()))
}

func (*productDirtyLoopRecoverer) RecoverProductMutationIntents(context.Context, int) (int, error) {
	return 0, nil
}

func (*productDirtyLoopRecoverer) AdvanceProductMutationDirtyRecovery(context.Context, int, int) error {
	return nil
}

func (s *productDirtyLoopRecoverer) CheckProductMutationDirtyRecovery(context.Context) error {
	select {
	case s.called <- struct{}{}:
	default:
	}
	return nil
}

func TestProductRecoveryLoopAdvancesAndWithdrawsCertifiedReadiness(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stub := &productDirtyLoopRecoverer{called: make(chan struct{}, 1)}
	readiness := &productMutationRecoveryReadiness{check: stub.CheckProductMutationDirtyRecovery}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runProductMutationRecovery(ctx, stub, readiness, zap.NewNop())
	}()
	select {
	case <-stub.called:
	case <-time.After(5 * time.Second):
		t.Fatal("dirty recovery was not invoked")
	}
	require.Eventually(t, func() bool { return readiness.Ready(t.Context()) == nil }, 5*time.Second, time.Millisecond)
	cancel()
	<-done
	require.Error(t, readiness.Ready(t.Context()))
}

func TestProductRecoveryReadinessRechecksDurableEvidence(t *testing.T) {
	stale := false
	readiness := &productMutationRecoveryReadiness{check: func(context.Context) error {
		if stale {
			return datastore.ErrProjectionNotReady
		}
		return nil
	}}
	readiness.setReady(true)
	require.NoError(t, readiness.Ready(t.Context()))
	stale = true
	require.ErrorIs(t, readiness.Ready(t.Context()), datastore.ErrProjectionNotReady)
}

func (s *productDriftBatchRecovererStub) AdvanceProductMutationDriftBatch(_ context.Context, limit int) error {
	s.limit = limit
	return s.err
}

func (*productDriftRecovererStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	return 0, nil
}

func (s *productDriftRecovererStub) AdvanceProductMutationDrift(ctx context.Context) error {
	s.calls++
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("missing drift deadline")
	}
	return s.err
}

func TestProductDriftTurnIsTimedAndIncompleteCoverageIsNotAnError(t *testing.T) {
	stub := &productDriftRecovererStub{err: datastore.ErrProjectionNotReady}
	require.NoError(t, runProductMutationDriftTurn(t.Context(), stub))
	require.Equal(t, 1, stub.calls)
	stub.err = datastore.ErrRepairRequired
	require.ErrorIs(t, runProductMutationDriftTurn(t.Context(), stub), datastore.ErrRepairRequired)
	stub.err, stub.calls = nil, 0
	require.NoError(t, runProductMutationDriftTurn(t.Context(), stub))
	require.Equal(t, 1, stub.calls)
	batch := &productDriftBatchRecovererStub{}
	require.NoError(t, runProductMutationDriftTurn(t.Context(), batch))
	require.Equal(t, productMutationDriftPagesPerTurn, batch.limit)
	require.Zero(t, batch.calls)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, runProductMutationDriftTurn(ctx, stub), context.Canceled)
}

func TestProductDriftTimeoutDoesNotHideIntegrityFailure(t *testing.T) {
	require.ErrorIs(t, runProductMutationDriftTurn(t.Context(), &productDriftTimedFailureStub{}), datastore.ErrRepairRequired)
}

func TestProductDriftTimeoutDoesNotHideUnexpectedFailure(t *testing.T) {
	unexpected := errors.New("unexpected drift failure")
	err := runProductMutationDriftTurn(t.Context(), &productDriftTimedUnexpectedFailureStub{err: unexpected})
	require.ErrorIs(t, err, unexpected)
}

type productCoverageRecovererStub struct {
	called int
	limit  int
	err    error
}

type productCoverageLoopRecoverer struct {
	called chan int
	cancel context.CancelFunc
}

func (*productCoverageLoopRecoverer) RecoverProductMutationIntents(context.Context, int) (int, error) {
	return 0, nil
}

func (s *productCoverageLoopRecoverer) AdvanceProductMutationCoverage(_ context.Context, limit int) error {
	s.called <- limit
	s.cancel()
	return nil
}

func TestProductMutationRecoveryStartsCoverageWithoutCertifying(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stub := &productCoverageLoopRecoverer{called: make(chan int, 1), cancel: cancel}
	readiness := &productMutationRecoveryReadiness{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runProductMutationRecovery(ctx, stub, readiness, zap.NewNop())
	}()
	require.Equal(t, productMutationCoverageShardsPerTurn, <-stub.called)
	<-done
	require.Error(t, readiness.Ready(t.Context()))
}

func (*productCoverageRecovererStub) RecoverProductMutationIntents(context.Context, int) (int, error) {
	return 0, nil
}

func (s *productCoverageRecovererStub) AdvanceProductMutationCoverage(_ context.Context, limit int) error {
	s.called++
	s.limit = limit
	return s.err
}

func TestProductMutationCoverageTurnIsBoundedAndDoesNotCertifyReadiness(t *testing.T) {
	stub := &productCoverageRecovererStub{}
	readiness := &productMutationRecoveryReadiness{}
	require.NoError(t, runProductMutationCoverageTurn(t.Context(), stub))
	require.Equal(t, 1, stub.called)
	require.Equal(t, productMutationCoverageShardsPerTurn, stub.limit)
	require.Error(t, readiness.Ready(t.Context()))
	stub.err = errors.New("unavailable")
	require.ErrorIs(t, runProductMutationCoverageTurn(t.Context(), stub), stub.err)
	require.Error(t, readiness.Ready(t.Context()))
}

func (s productMutationRecoveryStub) RecoverProductMutationIntents(_ context.Context, limit int) (int, error) {
	s.calls <- limit
	s.cancel()
	return 1, nil
}

func TestProductMutationRecoveryRunsBoundedStartupPass(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	recoverer := productMutationRecoveryStub{cancel: cancel, calls: make(chan int, 1)}
	readiness := &productMutationRecoveryReadiness{}
	done := make(chan struct{})
	go func() {
		runProductMutationRecovery(ctx, recoverer, readiness, zap.NewNop())
		close(done)
	}()

	require.Equal(t, productMutationRecoveryBatch, <-recoverer.calls)
	<-done
}

type blockingProductMutationRecoverer struct {
	started chan struct{}
	release chan struct{}
}

func (s blockingProductMutationRecoverer) RecoverProductMutationIntents(ctx context.Context, _ int) (int, error) {
	close(s.started)
	select {
	case <-s.release:
		return 0, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestProductMutationRecoveryWithdrawsReadinessBeforeScan(t *testing.T) {
	readiness := &productMutationRecoveryReadiness{}
	readiness.setReady(true)
	recoverer := blockingProductMutationRecoverer{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
	}()
	<-recoverer.started
	err := readiness.Ready(t.Context())
	close(recoverer.release)
	<-done
	require.Error(t, err, "a blocked scan must not retain stale readiness")
}

func TestProductMutationRecoveryRetainsOnlyLiveCertificateDuringScan(t *testing.T) {
	var valid atomic.Bool
	valid.Store(true)
	readiness := &productMutationRecoveryReadiness{check: func(context.Context) error {
		if !valid.Load() {
			return datastore.ErrProjectionNotReady
		}
		return nil
	}}
	readiness.setReady(true)
	recoverer := blockingProductMutationRecoverer{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = runProductMutationRecoveryPass(t.Context(), recoverer, readiness, zap.NewNop())
	}()
	<-recoverer.started
	require.NoError(t, readiness.Ready(t.Context()))
	valid.Store(false)
	require.ErrorIs(t, readiness.Ready(t.Context()), datastore.ErrProjectionNotReady)
	close(recoverer.release)
	<-done
}

func TestProductMutationRecoveryCancellationWithdrawsReadiness(t *testing.T) {
	readiness := &productMutationRecoveryReadiness{}
	readiness.setReady(true)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := runProductMutationRecoveryPass(ctx, &productRecoveryPages{}, readiness, zap.NewNop())
	require.ErrorIs(t, err, context.Canceled)
	require.Error(t, readiness.Ready(t.Context()))
}
