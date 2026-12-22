// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

type productDirtyFreshnessScanFixture struct {
	progress productDriftProgress
	err      error
}

func (s *productDirtyFreshnessScanFixture) load(context.Context) (productDriftProgress, error) {
	return s.progress, s.err
}

type productDirtyFreshnessScanFunc func(context.Context) (productDriftProgress, error)

func (f productDirtyFreshnessScanFunc) load(ctx context.Context) (productDriftProgress, error) {
	return f(ctx)
}

func TestProductDirtyFreshnessNeedsNewCompletedSweep(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{phase: productDriftScanned, epoch: 1, completed: 1}}
	freshness := &productDirtyScanFreshness{}
	var now time.Duration
	clock := func() (time.Duration, error) { return now, nil }
	snapshot := productDirtyTestSnapshot()
	read := func(context.Context) (productCoverageSnapshot, error) { return snapshot, nil }
	check := func(want error) {
		t.Helper()
		got, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
		if want != nil {
			require.ErrorIs(t, err, want)
		} else {
			require.NoError(t, err)
			require.Equal(t, snapshot, got)
		}
	}

	check(datastore.ErrProjectionNotReady)
	now = 10 * time.Second
	check(datastore.ErrProjectionNotReady)
	scan.progress = productDriftProgress{phase: productDriftAuthority, epoch: 2, completed: 1}
	now = 15 * time.Second
	check(datastore.ErrProjectionNotReady)
	scan.progress = productDriftProgress{phase: productDriftScanned, epoch: 2, completed: 2}
	now = 20 * time.Second
	check(nil)
	now = 309 * time.Second
	check(nil)
	now = 310 * time.Second
	check(datastore.ErrProjectionNotReady)
	now = 311 * time.Second
	scan.progress.epoch, scan.progress.completed = 3, 3
	check(nil)

	restarted := &productDirtyScanFreshness{}
	_, err := readFreshProductDirtyCertificate(ctx, restarted, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 4, 4
	_, err = readFreshProductDirtyCertificate(ctx, restarted, scan, clock, read)
	require.NoError(t, err)
}

func TestProductDirtyFreshnessRejectsSlowSweepAndWithdrawal(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{phase: productDriftScanned, epoch: 1, completed: 1}}
	freshness := &productDirtyScanFreshness{}
	var now time.Duration
	clock := func() (time.Duration, error) { return now, nil }
	readErr := error(nil)
	read := func(context.Context) (productCoverageSnapshot, error) {
		return productCoverageSnapshot{}, readErr
	}
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	now = 301 * time.Second
	scan.progress.epoch, scan.progress.completed = 2, 2
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	now = 302 * time.Second
	scan.progress.epoch, scan.progress.completed = 3, 3
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.NoError(t, err)
	readErr = datastore.ErrProjectionNotReady
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	readErr = nil
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 4, 4
	now++
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.NoError(t, err)
	scan.err = errors.New("scan state unavailable")
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, scan.err)
}

func TestProductDirtyFreshnessClockRegressionRequiresNewSweeps(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{phase: productDriftScanned, epoch: 1, completed: 1}}
	freshness := &productDirtyScanFreshness{}
	now := 100 * time.Second
	clock := func() (time.Duration, error) { return now, nil }
	read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	now++
	scan.progress.epoch, scan.progress.completed = 2, 2
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.NoError(t, err)
	now = 1
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	now++
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 3, 3
	now++
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.NoError(t, err)
}

func TestProductDirtyFreshnessObservationsAreProcessLocal(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{phase: productDriftScanned, epoch: 1, completed: 1}}
	first, second := &productDirtyScanFreshness{}, &productDirtyScanFreshness{}
	now := time.Second
	clock := func() (time.Duration, error) { return now, nil }
	read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
	_, err := readFreshProductDirtyCertificate(ctx, first, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 2, 2
	now++
	_, err = readFreshProductDirtyCertificate(ctx, first, scan, clock, read)
	require.NoError(t, err)
	_, err = readFreshProductDirtyCertificate(ctx, second, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 3, 3
	now++
	_, err = readFreshProductDirtyCertificate(ctx, second, scan, clock, read)
	require.NoError(t, err)
}

func TestProductDirtyFreshnessSurvivesCompetingScanCheckpoints(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{
		phase: productDriftNames, epoch: 3, completed: 2,
	}}
	freshness := &productDirtyScanFreshness{}
	var now time.Duration
	clock := func() (time.Duration, error) { return now, nil }
	read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress = productDriftProgress{phase: productDriftNames, epoch: 5, completed: 4}
	now = time.Second
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.NoError(t, err, "a completed sweep remains observable after another replica starts the next")
	now = productDirtyBaselineIntervalSeconds * time.Second
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "the same completed sweep cannot renew freshness")
}

func TestProductDirtyFreshnessRejectsCheckpointRollback(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{
		phase: productDriftScanned, epoch: 1, completed: 1,
	}}
	freshness := &productDirtyScanFreshness{}
	clock := func() (time.Duration, error) { return time.Second, nil }
	read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 2, 2
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.NoError(t, err)
	scan.progress.completed = 1
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.completed = 2
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductDirtyFreshnessRejectsSweepAlreadyInProgressAtStartup(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{
		phase: productDriftNames, epoch: 8, completed: 7,
	}}
	freshness := &productDirtyScanFreshness{}
	clock := func() (time.Duration, error) { return time.Second, nil }
	read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.phase, scan.progress.completed = productDriftScanned, 8
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 9, 9
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.NoError(t, err)
}

func TestProductDirtyFreshnessExpiresDuringCertificateRead(t *testing.T) {
	ctx := t.Context()
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{
		phase: productDriftScanned, epoch: 1, completed: 1,
	}}
	freshness := &productDirtyScanFreshness{}
	var now time.Duration
	clock := func() (time.Duration, error) { return now, nil }
	read := func(context.Context) (productCoverageSnapshot, error) {
		now = productDirtyBaselineIntervalSeconds * time.Second
		return productCoverageSnapshot{}, nil
	}
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 2, 2
	_, err = readFreshProductDirtyCertificate(ctx, freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func readyProductDirtyFreshness(t *testing.T) (*productDirtyScanFreshness, *productDirtyFreshnessScanFixture) {
	t.Helper()
	freshness := &productDirtyScanFreshness{}
	scan := &productDirtyFreshnessScanFixture{progress: productDriftProgress{epoch: 1, completed: 1}}
	clock := func() (time.Duration, error) { return time.Second, nil }
	read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
	_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 2, 2
	_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
	require.NoError(t, err)
	return freshness, scan
}

func TestProductDirtyFreshnessCanceledReadDoesNotBlockOrEraseProof(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	clock := func() (time.Duration, error) { return time.Second, nil }
	read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, func(ctx context.Context) (productCoverageSnapshot, error) {
			close(started)
			<-ctx.Done()
			return productCoverageSnapshot{}, ctx.Err()
		})
		result <- err
	}()
	<-started
	second := make(chan error, 1)
	go func() {
		_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
		second <- err
	}()
	select {
	case err := <-second:
		require.NoError(t, err, "another request must not wait for certificate I/O")
	case <-time.After(time.Second):
		t.Fatal("certificate I/O serialized unrelated requests")
	}
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
	require.NoError(t, err, "cancellation must not erase the shared proof")
}

func TestProductDirtyFreshnessCanceledReadAlonePreservesProof(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	clock := func() (time.Duration, error) { return time.Second, nil }
	ctx, cancel := context.WithCancel(t.Context())
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, func(context.Context) (productCoverageSnapshot, error) {
		cancel()
		return productCoverageSnapshot{}, errors.New("driver request interrupted")
	})
	require.Error(t, err)
	called := false
	_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, func(context.Context) (productCoverageSnapshot, error) {
		called = true
		return productCoverageSnapshot{}, nil
	})
	require.NoError(t, err)
	require.True(t, called, "the next request must still revalidate durable evidence")
}

func TestProductDirtyFreshnessCancellationDoesNotHideWithdrawal(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	clock := func() (time.Duration, error) { return time.Second, nil }
	ctx, cancel := context.WithCancel(t.Context())
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, func(context.Context) (productCoverageSnapshot, error) {
		cancel()
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock,
		func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil })
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

type productDirtyWrappedCoverageStore struct {
	round productDirtyRound
	read  func(context.Context, int) (productCoverageEvidence, error)
}

func (s productDirtyWrappedCoverageStore) load(context.Context) (productDirtyRound, error) {
	return s.round, nil
}

func (s productDirtyWrappedCoverageStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	return collectProductCoverageShards(ctx, s.read)
}

func TestProductDirtyFreshnessWrappedShardCancellationPreservesProof(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	clock := func() (time.Duration, error) { return time.Second, nil }
	snapshot := productDirtyTestSnapshot()
	round := productDirtyRound{version: "v1", id: "round", epoch: 1, phase: productDirtyRoundCertified,
		baselineAt: 1, through: snapshot}
	started := make(chan struct{})
	var once sync.Once
	store := productDirtyWrappedCoverageStore{round: round, read: func(ctx context.Context, _ int) (productCoverageEvidence, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return productCoverageEvidence{}, productDirtyCoverageReadError(ctx.Err())
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := readFreshProductDirtyCertificate(ctx, freshness, scan, clock, func(ctx context.Context) (productCoverageSnapshot, error) {
			return readProductDirtyCertificateEvidence(ctx, store)
		})
		result <- err
	}()
	<-started
	cancel()
	err := <-result
	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, datastore.ErrProjectionNotReady)

	store.read = func(_ context.Context, shard int) (productCoverageEvidence, error) { return snapshot[shard], nil }
	_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, func(ctx context.Context) (productCoverageSnapshot, error) {
		return readProductDirtyCertificateEvidence(ctx, store)
	})
	require.NoError(t, err, "cancellation must not invalidate shared freshness")
}

func TestProductDirtyFreshnessShardCancellationDoesNotHideWithdrawal(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	clock := func() (time.Duration, error) { return time.Second, nil }
	snapshot := productDirtyTestSnapshot()
	round := productDirtyRound{version: "v1", id: "round", epoch: 1, phase: productDirtyRoundCertified,
		baselineAt: 1, through: snapshot}
	started := make(chan struct{})
	store := productDirtyWrappedCoverageStore{round: round, read: func(ctx context.Context, shard int) (productCoverageEvidence, error) {
		switch shard {
		case 0:
			<-started
			return productCoverageEvidence{}, productDirtyCoverageReadError(context.Canceled)
		case 1:
			close(started)
			<-ctx.Done()
			return productCoverageEvidence{}, datastore.ErrProjectionNotReady
		default:
			<-ctx.Done()
			return productCoverageEvidence{}, productDirtyCoverageReadError(ctx.Err())
		}
	}}
	_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, func(ctx context.Context) (productCoverageSnapshot, error) {
		return readProductDirtyCertificateEvidence(ctx, store)
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock,
		func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil })
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "withdrawal must invalidate the shared proof")
}

func TestProductDirtyCoverageReadErrorPreservesCauses(t *testing.T) {
	for _, cancellation := range []error{context.Canceled, context.DeadlineExceeded} {
		err := productDirtyCoverageReadError(cancellation)
		require.ErrorIs(t, err, cancellation)
		require.NotErrorIs(t, err, datastore.ErrProjectionNotReady)
	}
	mixed := productDirtyCoverageReadError(errors.Join(context.Canceled, datastore.ErrRepairRequired))
	require.ErrorIs(t, mixed, datastore.ErrRepairRequired)
	require.ErrorIs(t, mixed, datastore.ErrProjectionNotReady)
}

func TestProductDirtyFreshnessConservativelyWithdrawsOnConcurrentFailure(t *testing.T) {
	for _, newerWithdraws := range []bool{false, true} {
		t.Run(map[bool]string{false: "stale failure", true: "newer withdrawal"}[newerWithdraws], func(t *testing.T) {
			freshness, scan := readyProductDirtyFreshness(t)
			clock := func() (time.Duration, error) { return time.Second, nil }
			started, release := make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			go func() {
				_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, func(context.Context) (productCoverageSnapshot, error) {
					close(started)
					<-release
					if !newerWithdraws {
						return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
					}
					return productCoverageSnapshot{}, nil
				})
				result <- err
			}()
			<-started
			read := func(context.Context) (productCoverageSnapshot, error) {
				if newerWithdraws {
					return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
				}
				return productCoverageSnapshot{}, nil
			}
			_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
			if newerWithdraws {
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			} else {
				require.NoError(t, err)
			}
			close(release)
			require.ErrorIs(t, <-result, datastore.ErrProjectionNotReady)
			_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock,
				func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil })
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
				"an unordered failure must not leave the shared proof usable")
		})
	}
}

func TestProductDirtyFreshnessSerializesScanObservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		freshness, _ := readyProductDirtyFreshness(t)
		var calls atomic.Int32
		started, release := make(chan struct{}), make(chan struct{})
		scan := productDirtyFreshnessScanFunc(func(context.Context) (productDriftProgress, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				return productDriftProgress{epoch: 2, completed: 2}, nil
			}
			return productDriftProgress{epoch: 3, completed: 3}, nil
		})
		clock := func() (time.Duration, error) { return time.Second, nil }
		read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
		result := make(chan error, 2)
		run := func() {
			_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
			result <- err
		}
		go run()
		<-started
		go run()
		synctest.Wait()
		require.EqualValues(t, 1, calls.Load(), "a second checkpoint read cannot overtake the first")
		close(release)
		require.NoError(t, <-result)
		require.NoError(t, <-result)
		_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
		require.NoError(t, err, "overlapping requests must not produce a false rollback")
	})
}

func TestProductDirtyFreshnessCanceledScanWaitPreservesProof(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		freshness, fixture := readyProductDirtyFreshness(t)
		started, release := make(chan struct{}), make(chan struct{})
		scan := productDirtyFreshnessScanFunc(func(ctx context.Context) (productDriftProgress, error) {
			close(started)
			select {
			case <-release:
				return fixture.progress, nil
			case <-ctx.Done():
				return productDriftProgress{}, ctx.Err()
			}
		})
		clock := func() (time.Duration, error) { return time.Second, nil }
		read := func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil }
		first := make(chan error, 1)
		go func() {
			_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, read)
			first <- err
		}()
		<-started
		ctx, cancel := context.WithCancel(t.Context())
		second := make(chan error, 1)
		go func() {
			_, err := readFreshProductDirtyCertificate(ctx, freshness, fixture, clock, read)
			second <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-second, context.Canceled)
		close(release)
		require.NoError(t, <-first)
		_, err := readFreshProductDirtyCertificate(t.Context(), freshness, fixture, clock, read)
		require.NoError(t, err)
	})
}

func TestProductDirtyFreshnessWithdrawalFencesInFlightScan(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	clock := func() (time.Duration, error) { return time.Second, nil }
	readStarted, withdraw := make(chan struct{}), make(chan struct{})
	readResult := make(chan error, 1)
	go func() {
		_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, func(context.Context) (productCoverageSnapshot, error) {
			close(readStarted)
			<-withdraw
			return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
		})
		readResult <- err
	}()
	<-readStarted
	scanStarted, finishScan := make(chan struct{}), make(chan struct{})
	laterScan := productDirtyFreshnessScanFunc(func(context.Context) (productDriftProgress, error) {
		close(scanStarted)
		<-finishScan
		return productDriftProgress{epoch: 3, completed: 3}, nil
	})
	scanResult := make(chan error, 1)
	go func() {
		_, err := readFreshProductDirtyCertificate(t.Context(), freshness, laterScan, clock,
			func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil })
		scanResult <- err
	}()
	<-scanStarted
	close(withdraw)
	require.ErrorIs(t, <-readResult, datastore.ErrProjectionNotReady)
	close(finishScan)
	require.ErrorIs(t, <-scanResult, datastore.ErrProjectionNotReady)
	scan.progress.epoch, scan.progress.completed = 3, 3
	_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock,
		func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil })
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"a pre-withdrawal observation cannot seed a new proof")
}

type interleavedProductDirtyEvidence struct {
	round     productDirtyRound
	withdrawn *atomic.Bool
	waiting   chan struct{}
	release   chan struct{}
}

func (s *interleavedProductDirtyEvidence) load(ctx context.Context) (productDirtyRound, error) {
	if s.waiting != nil {
		close(s.waiting)
		s.waiting = nil
		select {
		case <-s.release:
		case <-ctx.Done():
			return productDirtyRound{}, ctx.Err()
		}
	}
	if s.withdrawn.Load() {
		return productDirtyRound{phase: productDirtyRoundAuthority}, nil
	}
	return s.round, nil
}

func (s *interleavedProductDirtyEvidence) snapshot(context.Context) (productCoverageSnapshot, error) {
	return s.round.through, nil
}

func TestProductDirtyFreshnessOlderRequestObservesLaterWithdrawal(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	clock := func() (time.Duration, error) { return time.Second, nil }
	coverage := productDirtyTestSnapshot()
	round := productDirtyRound{version: "v1", id: "round", epoch: 1, phase: productDirtyRoundCertified,
		baselineAt: 1, through: coverage}
	var withdrawn atomic.Bool
	oldStarted, oldRelease := make(chan struct{}), make(chan struct{})
	oldStore := &interleavedProductDirtyEvidence{round: round, withdrawn: &withdrawn, waiting: oldStarted, release: oldRelease}
	newStore := &interleavedProductDirtyEvidence{round: round, withdrawn: &withdrawn}
	oldResult, newResult := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, func(ctx context.Context) (productCoverageSnapshot, error) {
			return readProductDirtyCertificateEvidence(ctx, oldStore)
		})
		oldResult <- err
	}()
	<-oldStarted
	validObserved, finishNew := make(chan struct{}), make(chan struct{})
	go func() {
		_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan, clock, func(ctx context.Context) (productCoverageSnapshot, error) {
			value, err := readProductDirtyCertificateEvidence(ctx, newStore)
			close(validObserved)
			<-finishNew
			return value, err
		})
		newResult <- err
	}()
	<-validObserved
	withdrawn.Store(true)
	close(oldRelease)
	require.ErrorIs(t, <-oldResult, datastore.ErrProjectionNotReady)
	close(finishNew)
	require.ErrorIs(t, <-newResult, datastore.ErrProjectionNotReady,
		"a withdrawal observed by an older request must fence the concurrent valid read")
}

func TestProductContinuousClock(t *testing.T) {
	first, err := productContinuousClock()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		return
	}
	require.NoError(t, err)
	second, err := productContinuousClock()
	require.NoError(t, err)
	require.GreaterOrEqual(t, second, first)
	_, err = productContinuousDuration(math.MaxInt64, 0)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = productContinuousDuration(0, int64(time.Second))
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}
