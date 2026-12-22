// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productDirtyCatchupTestStore struct {
	*productDirtyRoundTestStore
	covered bool
	version int
}

type productDirtyOverlapTestStore struct {
	*productDirtyCatchupTestStore
	pending   *productDirtyPendingCoverage
	onPending func()
}

type productDirtyConcurrentRoundTestStore struct {
	*productDirtyCatchupTestStore
	onCAS func(productDirtyRound)
}

type productDirtyReplayObservationStore struct {
	*productDirtyRoundTestStore
	onSnapshot func()
}

type productDirtyRetiredReplayTestStore struct {
	*productDirtyReplayTestStore
	retention productDirtyRetentionState
	onPage    func()
}

func (s *productDirtyRetiredReplayTestStore) page(_ context.Context, progress productDirtyReplayProgress, _ int) ([]productDirtyLogEntry, error) {
	if s.onPage != nil {
		s.onPage()
	}
	return nil, productDirtyReplayRetentionError(progress, s.retention)
}

type productDirtyRetiredRoundTestStore struct {
	*productDirtyCatchupTestStore
	replayStore *productDirtyRetiredReplayTestStore
}

type productDirtySupersededCheckpointRoundTestStore struct {
	*productDirtyCatchupTestStore
	checkpoint productDirtyReplayProgress
	next       productDirtyRound
}

type productDirtyGapSuccessorRoundTestStore struct {
	*productDirtyCatchupTestStore
	t     *testing.T
	newer productCoverageSnapshot
}

func (s *productDirtyGapSuccessorRoundTestStore) replay(ctx context.Context, target productDirtyReplayProgress) (bool, error) {
	s.replayErr = errProductDirtyReplayGap
	require.NoError(s.t, advanceProductDirtyRoundStep(ctx, s.productDirtyCatchupTestStore))
	require.Equal(s.t, productDirtyRoundAuthority, s.progress.phase)
	require.Equal(s.t, target.through, s.progress.start[target.shard].revision)
	s.replayErr = nil
	s.snapshots = []productCoverageSnapshot{s.newer}
	for range 3 {
		require.NoError(s.t, advanceProductDirtyRoundStep(ctx, s.productDirtyCatchupTestStore))
	}
	require.Equal(s.t, productDirtyRoundReplay, s.progress.phase)
	checkpoint := productDirtyReplayProgress{
		round: s.progress.id, epoch: s.progress.epoch, shard: target.shard,
		generation: s.progress.start[target.shard].generation,
		after:      s.progress.start[target.shard].revision, through: s.progress.through[target.shard].revision,
	}
	replay := &productDirtyReplayTestStore{progress: checkpoint}
	return false, advanceProductDirtyReplayForRound(ctx, replay, 16, &target)
}

func (s *productDirtySupersededCheckpointRoundTestStore) replay(ctx context.Context, target productDirtyReplayProgress) (bool, error) {
	s.progress = s.next
	replay := &productDirtyReplayTestStore{progress: s.checkpoint}
	return false, advanceProductDirtyReplayForRound(ctx, replay, 16, &target)
}

func (s *productDirtyRetiredRoundTestStore) replay(ctx context.Context, _ productDirtyReplayProgress) (bool, error) {
	return false, advanceProductDirtyReplay(ctx, s.replayStore, 16)
}

func (s *productDirtyReplayObservationStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	snapshot, err := s.productDirtyRoundTestStore.snapshot(ctx)
	if s.onSnapshot != nil {
		s.onSnapshot()
	}
	return snapshot, err
}

func (s *productDirtyConcurrentRoundTestStore) save(ctx context.Context, old, next productDirtyRound) (bool, error) {
	if s.onCAS != nil {
		onCAS := s.onCAS
		s.onCAS = nil
		onCAS(next)
		return false, nil
	}
	return s.productDirtyCatchupTestStore.save(ctx, old, next)
}

func (s *productDirtyOverlapTestStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	if s.pending != nil {
		if s.onPending != nil {
			s.onPending()
			s.onPending = nil
		}
		return productCoverageSnapshot{}, s.pending
	}
	return s.productDirtyCatchupTestStore.snapshot(ctx)
}

func productDirtyPendingFixture(old productCoverageSnapshot, shard int) *productDirtyPendingCoverage {
	pending := &productDirtyPendingCoverage{observed: old}
	pending.verified[shard], pending.pending[shard] = old[shard].revision, true
	pending.observed[shard].revision++
	return pending
}

func TestProductDirtyAdmissionOverlapPreservesFreshnessUntilCatchup(t *testing.T) {
	old := productDirtyTestSnapshot()
	pending := productDirtyPendingFixture(old, 17)
	store := &productDirtyOverlapTestStore{
		productDirtyCatchupTestStore: &productDirtyCatchupTestStore{
			productDirtyRoundTestStore: &productDirtyRoundTestStore{
				progress:  productDirtyRound{version: "old", id: "old", epoch: 1, phase: productDirtyRoundCertified, baselineAt: 1000, through: old},
				snapshots: []productCoverageSnapshot{pending.observed}, done: true,
			},
			covered: true,
		},
		pending: pending,
	}
	freshness, scan := readyProductDirtyFreshness(t)
	read := func(ctx context.Context) (productCoverageSnapshot, error) {
		return readProductDirtyCertificate(ctx, store)
	}
	check := func(ctx context.Context) (productCoverageSnapshot, error) {
		return readFreshProductDirtyCertificate(ctx, freshness, scan,
			func() (time.Duration, error) { return time.Second, nil },
			func(ctx context.Context) (productCoverageSnapshot, error) {
				return readProductDirtyCertificateWithCatchup(ctx, freshness, read, func(ctx context.Context) error {
					return runProductDirtyRoundBatch(ctx, store, 16)
				})
			})
	}
	_, err := check(t.Context())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.ErrorIs(t, err, errProductDirtyCertificatePending)
	store.pending = nil
	got, err := check(t.Context())
	require.NoError(t, err, "the same observed sweep remains valid after managed work completes")
	require.Equal(t, pending.observed, got)
	require.Len(t, store.replays, 1)
}

func TestProductDirtyAdmissionPendingDoesNotHideWithdrawal(t *testing.T) {
	for _, changed := range []string{"round", "generation", "verified rollback"} {
		t.Run(changed, func(t *testing.T) {
			old := productDirtyTestSnapshot()
			pending := productDirtyPendingFixture(old, 17)
			store := &productDirtyOverlapTestStore{
				productDirtyCatchupTestStore: &productDirtyCatchupTestStore{
					productDirtyRoundTestStore: &productDirtyRoundTestStore{
						progress:  productDirtyRound{version: "old", id: "old", epoch: 1, phase: productDirtyRoundCertified, baselineAt: 1000, through: old},
						snapshots: []productCoverageSnapshot{old},
					},
					covered: true,
				},
				pending: pending,
			}
			switch changed {
			case "round":
				store.onPending = func() { store.progress.phase = productDirtyRoundAuthority }
			case "generation":
				pending.observed[4].generation = gocql.TimeUUID()
			case "verified rollback":
				pending.verified[17]--
			}
			freshness, scan := readyProductDirtyFreshness(t)
			_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan,
				func() (time.Duration, error) { return time.Second, nil },
				func(ctx context.Context) (productCoverageSnapshot, error) {
					return readProductDirtyCertificate(ctx, store)
				})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.NotErrorIs(t, err, errProductDirtyCertificatePending)
			_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan,
				func() (time.Duration, error) { return time.Second, nil },
				func(context.Context) (productCoverageSnapshot, error) { return old, nil })
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "withdrawal must require a newly observed sweep")
		})
	}
}

func TestProductDirtyAdmissionJoinedPendingFailureWithdrawsFreshness(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	freshness.fail(t.Context(), errors.Join(errProductDirtyCertificatePending, datastore.ErrRepairRequired))
	_, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan,
		func() (time.Duration, error) { return time.Second, nil },
		func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil })
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductDirtyAdmissionPendingCancellationPreservesFreshness(t *testing.T) {
	freshness, scan := readyProductDirtyFreshness(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	read := func(context.Context) (productCoverageSnapshot, error) {
		calls++
		if calls == 3 {
			cancel()
		}
		return productCoverageSnapshot{}, errProductDirtyCertificatePending
	}
	_, err := readFreshProductDirtyCertificate(ctx, freshness, scan,
		func() (time.Duration, error) { return time.Second, nil },
		func(ctx context.Context) (productCoverageSnapshot, error) {
			return readProductDirtyCertificateWithCatchup(ctx, freshness, read,
				func(context.Context) error { return &productDirtyPendingCoverage{} })
		})
	require.ErrorIs(t, err, context.Canceled)
	_, err = readFreshProductDirtyCertificate(t.Context(), freshness, scan,
		func() (time.Duration, error) { return time.Second, nil },
		func(context.Context) (productCoverageSnapshot, error) { return productCoverageSnapshot{}, nil })
	require.NoError(t, err)
}

func TestProductDirtyAdmissionConcurrentRoundCAS(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		name := "competitor replay"
		if withdraw {
			name = "competitor withdrawal"
		}
		t.Run(name, func(t *testing.T) {
			old := productDirtyTestSnapshot()
			current := old
			current[17].revision++
			base := &productDirtyCatchupTestStore{
				productDirtyRoundTestStore: &productDirtyRoundTestStore{
					progress:  productDirtyRound{version: "old", id: "old", epoch: 1, phase: productDirtyRoundCertified, baselineAt: 1000, through: old},
					snapshots: []productCoverageSnapshot{current}, done: true,
				},
				covered: true,
			}
			store := &productDirtyConcurrentRoundTestStore{productDirtyCatchupTestStore: base}
			store.onCAS = func(winner productDirtyRound) {
				winner.version = "winner"
				if withdraw {
					winner.phase = productDirtyRoundAuthority
				}
				store.progress = winner
			}
			freshness, scan := readyProductDirtyFreshness(t)
			read := func(ctx context.Context) (productCoverageSnapshot, error) {
				return readProductDirtyCertificate(ctx, store)
			}
			check := func(ctx context.Context) (productCoverageSnapshot, error) {
				return readFreshProductDirtyCertificate(ctx, freshness, scan,
					func() (time.Duration, error) { return time.Second, nil },
					func(ctx context.Context) (productCoverageSnapshot, error) {
						return readProductDirtyCertificateWithCatchup(ctx, freshness, read,
							func(ctx context.Context) error { return runProductDirtyRoundBatch(ctx, store, 16) })
					})
			}
			_, err := check(t.Context())
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			if withdraw {
				require.NotErrorIs(t, err, errProductDirtyCertificatePending)
				store.progress = productDirtyRound{version: "restored", id: "restored", epoch: 3, phase: productDirtyRoundCertified, baselineAt: 1000, through: current}
				_, err = check(t.Context())
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "real withdrawal must clear freshness")
				return
			}
			require.ErrorIs(t, err, errProductDirtyCertificatePending)
			got, err := check(t.Context())
			require.NoError(t, err)
			require.Equal(t, current, got)
		})
	}
}

func TestProductDirtyReplayObservationDistinguishesProgressAndWithdrawal(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		t.Run(fmt.Sprint("withdraw=", withdraw), func(t *testing.T) {
			coverage := productDirtyTestSnapshot()
			store := &productDirtyReplayObservationStore{
				productDirtyRoundTestStore: &productDirtyRoundTestStore{
					progress:  productDirtyRound{version: "a", id: "round", epoch: 2, phase: productDirtyRoundReplay, baselineAt: 1000, start: coverage, through: coverage},
					snapshots: []productCoverageSnapshot{coverage},
				},
			}
			store.onSnapshot = func() {
				store.progress.version = "b"
				if withdraw {
					store.progress.phase = productDirtyRoundAuthority
					store.progress.id = "withdrawn"
				} else {
					store.progress.shard++
				}
			}
			_, err := readProductDirtyCertificate(t.Context(), store)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			if withdraw {
				require.NotErrorIs(t, err, errProductDirtyCertificatePending)
			} else {
				require.ErrorIs(t, err, errProductDirtyCertificatePending)
			}
		})
	}
}

func TestProductDirtyAdmissionConcurrentReplayCAS(t *testing.T) {
	old := productDirtyTestSnapshot()
	current := old
	current[17].revision++
	store := &productDirtyCatchupTestStore{
		productDirtyRoundTestStore: &productDirtyRoundTestStore{
			progress:  productDirtyRound{version: "replay", id: "round", epoch: 2, phase: productDirtyRoundReplay, baselineAt: 1000, start: old, through: current},
			snapshots: []productCoverageSnapshot{current}, replayErr: errProductDirtyCASLost, done: true,
		},
		covered: true,
	}
	freshness, scan := readyProductDirtyFreshness(t)
	read := func(ctx context.Context) (productCoverageSnapshot, error) {
		return readProductDirtyCertificate(ctx, store)
	}
	check := func(ctx context.Context) (productCoverageSnapshot, error) {
		return readFreshProductDirtyCertificate(ctx, freshness, scan,
			func() (time.Duration, error) { return time.Second, nil },
			func(ctx context.Context) (productCoverageSnapshot, error) {
				return readProductDirtyCertificateWithCatchup(ctx, freshness, read,
					func(ctx context.Context) error { return runProductDirtyRoundBatch(ctx, store, 16) })
			})
	}
	_, err := check(t.Context())
	require.ErrorIs(t, err, errProductDirtyCertificatePending)
	store.replayErr = nil
	got, err := check(t.Context())
	require.NoError(t, err)
	require.Equal(t, current, got)
}

func TestProductDirtyAdmissionStaleReplayAfterRetirement(t *testing.T) {
	for _, scenario := range []string{"certified", "newer certificate", "newer replay", "uncertified", "withdrawn", "generation", "beyond certificate", "beyond successor", "same epoch replacement"} {
		t.Run(scenario, func(t *testing.T) {
			old := productDirtyTestSnapshot()
			current := old
			current[17].revision++
			progress := productDirtyReplayProgress{
				round: "round", epoch: 2, shard: 17,
				generation: old[17].generation, after: old[17].revision, through: current[17].revision,
			}
			store := &productDirtyRetiredRoundTestStore{
				productDirtyCatchupTestStore: &productDirtyCatchupTestStore{
					productDirtyRoundTestStore: &productDirtyRoundTestStore{
						progress:  productDirtyRound{version: "replay", id: progress.round, epoch: progress.epoch, phase: productDirtyRoundReplay, baselineAt: 1000, start: old, through: current},
						snapshots: []productCoverageSnapshot{current},
					},
					covered: true,
				},
				replayStore: &productDirtyRetiredReplayTestStore{
					productDirtyReplayTestStore: &productDirtyReplayTestStore{
						progress: progress, snapshots: []productCoverageSnapshot{current},
					},
					retention: productDirtyRetentionState{generation: progress.generation, enabled: true, retired: progress.through},
				},
			}
			store.replayStore.onPage = func() {
				switch scenario {
				case "certified", "newer certificate", "newer replay", "beyond certificate", "beyond successor", "same epoch replacement":
					store.progress.version, store.progress.phase, store.progress.shard = "winner", productDirtyRoundCertified, 0
					switch scenario {
					case "newer certificate":
						store.progress.epoch++
						store.progress.id = "newer"
					case "newer replay", "beyond successor":
						store.progress.epoch++
						store.progress.id, store.progress.phase, store.progress.start = "newer", productDirtyRoundReplay, current
						if scenario == "beyond successor" {
							store.replayStore.retention.retired++
						}
					case "same epoch replacement":
						store.progress.id = "different"
					case "beyond certificate":
						store.replayStore.retention.retired++
					}
				case "withdrawn":
					store.progress.version, store.progress.phase = "withdrawn", productDirtyRoundAuthority
				case "generation":
					store.replayStore.retention.generation = gocql.TimeUUID()
				}
			}
			freshness, scan := readyProductDirtyFreshness(t)
			read := func(ctx context.Context) (productCoverageSnapshot, error) {
				return readProductDirtyCertificate(ctx, store)
			}
			check := func(ctx context.Context) (productCoverageSnapshot, error) {
				return readFreshProductDirtyCertificate(ctx, freshness, scan,
					func() (time.Duration, error) { return time.Second, nil },
					func(ctx context.Context) (productCoverageSnapshot, error) {
						return readProductDirtyCertificateWithCatchup(ctx, freshness, read,
							func(ctx context.Context) error { return runProductDirtyRoundBatch(ctx, store, 16) })
					})
			}
			got, err := check(t.Context())
			if scenario == "certified" {
				require.NoError(t, err)
				require.Equal(t, current, got)
				return
			}
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			store.progress = productDirtyRound{version: "restored", id: "restored", epoch: 3, phase: productDirtyRoundCertified, baselineAt: 1000, through: current}
			_, err = check(t.Context())
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "unproved retirement must clear freshness")
		})
	}
}

func TestProductDirtyAdmissionSupersededCheckpoint(t *testing.T) {
	for _, scenario := range []string{"replay", "certified", "withdrawn", "lost prefix", "generation", "future checkpoint", "changed checkpoint", "replaced checkpoint"} {
		t.Run(scenario, func(t *testing.T) {
			old := productDirtyTestSnapshot()
			current := old
			current[17].revision++
			newer := current
			newer[17].revision++
			target := productDirtyReplayProgress{
				round: "old", epoch: 2, shard: 17,
				generation: old[17].generation, after: old[17].revision, through: current[17].revision,
			}
			next := productDirtyRound{version: "new", id: "new", epoch: 3, phase: productDirtyRoundReplay,
				baselineAt: 1000, start: current, through: newer}
			checkpoint := productDirtyReplayProgress{round: next.id, epoch: next.epoch, shard: target.shard,
				generation: target.generation, after: current[17].revision, through: newer[17].revision}
			switch scenario {
			case "certified":
				next.phase = productDirtyRoundCertified
			case "withdrawn":
				next.phase = productDirtyRoundAuthority
			case "lost prefix":
				next.start = old
			case "generation":
				checkpoint.generation = gocql.TimeUUID()
			case "future checkpoint":
				checkpoint.epoch++
			case "changed checkpoint":
				checkpoint.through++
			case "replaced checkpoint":
				checkpoint.round = "different"
			}
			store := &productDirtySupersededCheckpointRoundTestStore{
				productDirtyCatchupTestStore: &productDirtyCatchupTestStore{
					productDirtyRoundTestStore: &productDirtyRoundTestStore{
						progress:  productDirtyRound{version: "old", id: target.round, epoch: target.epoch, phase: productDirtyRoundReplay, baselineAt: 1000, start: old, through: current},
						snapshots: []productCoverageSnapshot{newer},
					},
					covered: true,
				},
				checkpoint: checkpoint, next: next,
			}
			freshness, scan := readyProductDirtyFreshness(t)
			read := func(ctx context.Context) (productCoverageSnapshot, error) {
				return readProductDirtyCertificate(ctx, store)
			}
			check := func(ctx context.Context) (productCoverageSnapshot, error) {
				return readFreshProductDirtyCertificate(ctx, freshness, scan,
					func() (time.Duration, error) { return time.Second, nil },
					func(ctx context.Context) (productCoverageSnapshot, error) {
						return readProductDirtyCertificateWithCatchup(ctx, freshness, read,
							func(ctx context.Context) error { return runProductDirtyRoundBatch(ctx, store, 16) })
					})
			}
			_, err := check(t.Context())
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			store.progress = productDirtyRound{version: "restored", id: "restored", epoch: 4, phase: productDirtyRoundCertified, baselineAt: 1000, through: newer}
			_, err = check(t.Context())
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "unproved successor must clear freshness")
		})
	}
}

func TestProductDirtyAdmissionGapSuccessorWithdrawsFreshness(t *testing.T) {
	old := productDirtyTestSnapshot()
	current := old
	current[17].revision++
	newer := current
	newer[17].revision++
	store := &productDirtyGapSuccessorRoundTestStore{
		productDirtyCatchupTestStore: &productDirtyCatchupTestStore{
			productDirtyRoundTestStore: &productDirtyRoundTestStore{
				progress: productDirtyRound{version: "old", id: "old", epoch: 2, phase: productDirtyRoundReplay,
					baselineAt: 1000, start: old, through: current},
				snapshots: []productCoverageSnapshot{current},
			},
			covered: true,
		},
		t: t, newer: newer,
	}
	freshness, scan := readyProductDirtyFreshness(t)
	read := func(ctx context.Context) (productCoverageSnapshot, error) {
		return readProductDirtyCertificate(ctx, store)
	}
	check := func(ctx context.Context) (productCoverageSnapshot, error) {
		return readFreshProductDirtyCertificate(ctx, freshness, scan,
			func() (time.Duration, error) { return time.Second, nil },
			func(ctx context.Context) (productCoverageSnapshot, error) {
				return readProductDirtyCertificateWithCatchup(ctx, freshness, read,
					func(ctx context.Context) error { return runProductDirtyRoundBatch(ctx, store, 16) })
			})
	}
	_, err := check(t.Context())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.NotErrorIs(t, err, errProductDirtyCertificatePending)
	store.progress.phase, store.progress.version = productDirtyRoundCertified, "finished"
	_, err = check(t.Context())
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "the gap must withdraw the old process proof")
}

func (s *productDirtyCatchupTestStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	if !s.covered {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	return s.productDirtyRoundTestStore.snapshot(ctx)
}

func (s *productDirtyCatchupTestStore) save(ctx context.Context, old, next productDirtyRound) (bool, error) {
	s.version++
	next.version = fmt.Sprint(s.version)
	return s.productDirtyRoundTestStore.save(ctx, old, next)
}

func TestProductDirtyAdmissionCatchesUpCompletedMutation(t *testing.T) {
	old := productDirtyTestSnapshot()
	current := old
	current[17].revision++
	store := &productDirtyCatchupTestStore{productDirtyRoundTestStore: &productDirtyRoundTestStore{
		progress:  productDirtyRound{version: "old", id: "old", epoch: 1, phase: productDirtyRoundCertified, baselineAt: 1000, through: old},
		snapshots: []productCoverageSnapshot{current}, done: true, retirePending: true,
	}}
	freshness, scan := readyProductDirtyFreshness(t)
	read := func(ctx context.Context) (productCoverageSnapshot, error) {
		return readProductDirtyCertificate(ctx, store)
	}
	var calls int
	got, err := readFreshProductDirtyCertificate(t.Context(), freshness, scan,
		func() (time.Duration, error) { return time.Second, nil },
		func(ctx context.Context) (productCoverageSnapshot, error) {
			return readProductDirtyCertificateWithCatchup(ctx, freshness, read, func(ctx context.Context) error {
				calls++
				store.covered = true
				return runProductDirtyRoundBatch(ctx, store, 16)
			})
		})
	require.NoError(t, err)
	require.Equal(t, current, got)
	require.Equal(t, 1, calls)
	require.Len(t, store.replays, 1)
	require.Equal(t, productDirtyRoundCertified, store.progress.phase)
	require.Zero(t, store.retireCalls)
}

func TestProductDirtyAdmissionCatchupDoesNotHideFailures(t *testing.T) {
	freshness := &productDirtyScanFreshness{}
	var calls atomic.Int32
	catchup := func(context.Context) error {
		calls.Add(1)
		return io.ErrUnexpectedEOF
	}
	read := func(context.Context) (productCoverageSnapshot, error) {
		return productCoverageSnapshot{}, errors.Join(datastore.ErrProjectionNotReady, io.ErrClosedPipe)
	}
	_, err := readProductDirtyCertificateWithCatchup(t.Context(), freshness, read, catchup)
	require.ErrorIs(t, err, io.ErrClosedPipe)
	require.Zero(t, calls.Load())
	read = func(context.Context) (productCoverageSnapshot, error) {
		return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
	}
	_, err = readProductDirtyCertificateWithCatchup(t.Context(), freshness, read, catchup)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.EqualValues(t, 1, calls.Load())
	_, err = readProductDirtyCertificateWithCatchup(t.Context(), freshness, read, func(context.Context) error { return nil })
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "incomplete replay must not become admission")
}

func TestProductDirtyAdmissionCatchupSharesWorkAndRespectsCancellation(t *testing.T) {
	freshness := &productDirtyScanFreshness{}
	var ready atomic.Bool
	var calls, reads atomic.Int32
	started, release, waiting := make(chan struct{}), make(chan struct{}), make(chan struct{})
	read := func(context.Context) (productCoverageSnapshot, error) {
		if !ready.Load() {
			if reads.Add(1) == 3 {
				close(waiting)
			}
			return productCoverageSnapshot{}, datastore.ErrProjectionNotReady
		}
		return productCoverageSnapshot{}, nil
	}
	catchup := func(context.Context) error {
		calls.Add(1)
		close(started)
		<-release
		ready.Store(true)
		return nil
	}
	done := make(chan error, 2)
	go func() {
		_, err := readProductDirtyCertificateWithCatchup(t.Context(), freshness, read, catchup)
		done <- err
	}()
	<-started
	go func() {
		_, err := readProductDirtyCertificateWithCatchup(t.Context(), freshness, read, catchup)
		done <- err
	}()
	<-waiting
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := readProductDirtyCertificateWithCatchup(ctx, freshness, read, catchup)
	require.ErrorIs(t, err, context.Canceled)
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	require.EqualValues(t, 1, calls.Load())
}

type productDirtyAdmissionClockStore struct {
	productDirtyReadinessTestStore
	loadCalls     int
	snapshotCalls int
	nowCalls      int
}

type productDirtyAdmissionRaceStore struct {
	*productDirtyRoundTestStore
	onSnapshot func(context.Context)
}

func (s *productDirtyAdmissionRaceStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	if f := s.onSnapshot; f != nil {
		s.onSnapshot = nil
		f(ctx)
	}
	return s.productDirtyRoundTestStore.snapshot(ctx)
}

func (s *productDirtyAdmissionRaceStore) save(ctx context.Context, old, next productDirtyRound) (bool, error) {
	next.version = "new-round-version"
	return s.productDirtyRoundTestStore.save(ctx, old, next)
}

func (s *productDirtyAdmissionClockStore) load(ctx context.Context) (productDirtyRound, error) {
	s.loadCalls++
	return s.productDirtyReadinessTestStore.load(ctx)
}

func (s *productDirtyAdmissionClockStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	s.snapshotCalls++
	return s.productDirtyReadinessTestStore.snapshot(ctx)
}

func (s *productDirtyAdmissionClockStore) now() int64 {
	s.nowCalls++
	return s.clock
}

func TestProductDirtyCertificateEvidenceDoesNotReadReplicaClock(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	newStore := func(now int64) *productDirtyAdmissionClockStore {
		return &productDirtyAdmissionClockStore{
			productDirtyReadinessTestStore: productDirtyReadinessTestStore{
				rounds: []productDirtyRound{{
					version: "existing", id: "existing", epoch: 1, phase: productDirtyRoundCertified,
					baselineAt: 1000, through: snapshot,
				}},
				snapshotValue: snapshot,
				clock:         now,
			},
		}
	}

	store := newStore(1300)
	_, err := readProductDirtyCertificate(t.Context(), store)
	require.NoError(t, err)
	require.Equal(t, 2, store.loadCalls)
	require.Equal(t, 1, store.snapshotCalls)
	require.Zero(t, store.nowCalls)

	store.clock = 1050
	_, err = readProductDirtyCertificate(t.Context(), store)
	require.NoError(t, err)
	require.Zero(t, store.nowCalls)

	oppositeReplica := newStore(900)
	_, err = readProductDirtyCertificate(t.Context(), oppositeReplica)
	require.NoError(t, err)
	require.Zero(t, oppositeReplica.nowCalls)
}

func TestProductDirtyCertificateAdmissionRequiresEnabledBackend(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	round := productDirtyRound{
		version: "existing", id: "existing", epoch: 1, phase: productDirtyRoundCertified,
		baselineAt: 1000, through: snapshot,
	}
	store := &productDirtyReadinessTestStore{
		rounds: []productDirtyRound{round}, snapshotValue: snapshot, clock: 1050,
	}

	_, err := readProductDirtyCertificate(t.Context(), store)
	require.NoError(t, err)
	store.clock = 999
	_, err = readProductDirtyCertificate(t.Context(), store)
	require.NoError(t, err)
	require.ErrorIs(t, requireProductDirtyCertificateAdmission(false), datastore.ErrProjectionNotReady)
	require.NoError(t, requireProductDirtyCertificateAdmission(true))
	unconfigured := &scyllaDatastore{}
	_, err = unconfigured.GetProduct(t.Context(), "not-a-uuid")
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.ErrorIs(t, unconfigured.CreateProduct(t.Context(), &datastore.Product{
		UID: "uid", Namespace: "namespace", Name: "product",
	}), datastore.ErrProjectionNotReady)
}

func TestProductDirtyEvidenceSeparatesAdmissionFromIntentContinuation(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	round := productDirtyRound{
		version: "round", id: "round", epoch: 1, phase: productDirtyRoundCertified,
		baselineAt: 1000, through: snapshot,
	}
	evidence := &productDirtyReadinessTestStore{
		rounds: []productDirtyRound{round}, snapshotValue: snapshot, clock: 1050,
	}

	_, err := readProductDirtyCertificateEvidence(t.Context(), evidence)
	require.NoError(t, err)

	registry, intent, payload := productRegistryBackfillFixture(t)
	evidence.snapshotValue[0].revision++
	_, err = readProductDirtyCertificateEvidence(t.Context(), evidence)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a competing admission must revalidate")

	writer := &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
	ctx := productIntentContext(t.Context(), intent)
	require.Error(t, commitProductRegistryMutation(ctx, writer, intent, payload.Next))

	restarted := &productRegistryAuthorityModel{registry: registry}
	decision, err := resolveProductRegistryMutation(ctx, restarted, intent, payload)
	require.NoError(t, err)
	require.True(t, decision.Committed)
	require.NoError(t, commitProductRegistryMutation(ctx, restarted, intent, payload.Next))
	_, err = readProductDirtyCertificateEvidence(t.Context(), evidence)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "recovery must not make stale evidence admissible")
}

func TestProductDirtyEvidenceRejectsRoundReplacementDuringAdmission(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	round := productDirtyRound{
		version: "before", id: "before", epoch: 1, phase: productDirtyRoundCertified,
		baselineAt: 1000, through: snapshot,
	}
	after := round
	after.version, after.id, after.epoch = "after", "after", 2
	store := &productDirtyReadinessTestStore{
		rounds: []productDirtyRound{round, after}, snapshotValue: snapshot, clock: 1050,
	}
	_, err := readProductDirtyCertificateEvidence(t.Context(), store)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductDirtyEvidenceUsesRevisionsNotReplicaClocks(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	round := productDirtyRound{
		version: "round", id: "round", epoch: 1, phase: productDirtyRoundCertified,
		baselineAt: 1000, through: snapshot,
	}
	store := &productDirtyAdmissionClockStore{
		productDirtyReadinessTestStore: productDirtyReadinessTestStore{
			rounds: []productDirtyRound{round}, snapshotValue: snapshot,
		},
	}
	for _, clock := range []int64{1050, 1300, 1050, 1, -1, 2000000000} {
		store.clock = clock
		got, err := readProductDirtyCertificateEvidence(t.Context(), store)
		require.NoError(t, err)
		require.Equal(t, snapshot, got)
	}
	require.Zero(t, store.nowCalls, "certificate evidence must not depend on replica clocks")

	store.snapshotValue[5].revision++
	store.clock = 1050
	_, err := readProductDirtyCertificateEvidence(t.Context(), store)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"clock rollback must not revive an older revision vector")
}

func TestProductDirtyEvidenceRejectsConcurrentWithdrawal(t *testing.T) {
	snapshot := productDirtyTestSnapshot()
	store := &productDirtyAdmissionRaceStore{
		productDirtyRoundTestStore: &productDirtyRoundTestStore{
			progress: productDirtyRound{
				version: "old-round-version", id: "round", epoch: 1,
				phase: productDirtyRoundCertified, baselineAt: 1000, through: snapshot,
			},
			snapshots: []productCoverageSnapshot{snapshot},
		},
	}
	store.onSnapshot = func(ctx context.Context) {
		require.NoError(t, invalidateProductDirtyRound(ctx, store))
	}
	_, err := readProductDirtyCertificateEvidence(t.Context(), store)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Equal(t, productDirtyRoundAuthority, store.progress.phase)
	require.Equal(t, snapshot, store.progress.start)
}
