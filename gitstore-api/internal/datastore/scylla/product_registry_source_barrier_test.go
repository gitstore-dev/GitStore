// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productSourceBarrierModel struct {
	mu          sync.Mutex
	fence       productRegistryFence
	state       productRegistrySourceBarrier
	revision    int64
	epoch       int64
	grant       *productNamespaceLifecycleGrant
	staged      [productNamespaceShardCount]bool
	pending     bool
	recover     func() error
	verifyCalls []int8
	verifyError error
}

func cloneProductSourceBarrier(state productRegistrySourceBarrier) productRegistrySourceBarrier {
	if state.Grant != nil {
		grant := *state.Grant
		state.Grant = &grant
	}
	return state
}

func (m *productSourceBarrierModel) load(context.Context) (productRegistrySourceBarrier, int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.revision == 0 {
		return productRegistrySourceBarrier{}, 0, datastore.ErrNotFound
	}
	return cloneProductSourceBarrier(m.state), m.revision, nil
}

func (m *productSourceBarrierModel) save(_ context.Context, fence productRegistryFence, state productRegistrySourceBarrier, revision int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fence != fence || m.revision != revision {
		return datastore.ErrConflict
	}
	if err := validateProductRegistrySourceBarrier(state); err != nil {
		return err
	}
	m.state, m.revision = cloneProductSourceBarrier(state), revision+1
	return nil
}

func (m *productSourceBarrierModel) plan(_ context.Context, state productRegistrySourceBarrier) (productNamespaceLifecycleGrant, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grant != nil {
		return productNamespaceLifecycleGrant{}, datastore.ErrProjectionNotReady
	}
	return productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: m.epoch + 1,
		NamespaceUID: state.Namespace, OperationID: state.Operation}, nil
}

var registryTestUUIDValue = gocql.UUID{15: 42}

func TestProductRegistryDrainChecksItsOwnShard(t *testing.T) {
	unrelated := errors.New("another shard failed recovery")
	t.Run("already empty", func(t *testing.T) {
		done, err := drainProductRegistrySourceShard(t.Context(),
			func(context.Context) (bool, error) { return true, nil },
			func(context.Context) error { t.Fatal("unnecessary global recovery"); return nil })
		require.NoError(t, err)
		require.True(t, done)
	})
	t.Run("drained despite expected retry", func(t *testing.T) {
		checks := 0
		done, err := drainProductRegistrySourceShard(t.Context(),
			func(context.Context) (bool, error) { checks++; return checks == 2, nil },
			func(context.Context) error { return datastore.ErrProjectionNotReady })
		require.NoError(t, err)
		require.True(t, done)
	})
	t.Run("drained shard still surfaces storage failure and resumes", func(t *testing.T) {
		checks := 0
		empty := func(context.Context) (bool, error) { checks++; return checks >= 2, nil }
		done, err := drainProductRegistrySourceShard(t.Context(), empty,
			func(context.Context) error { return errors.Join(datastore.ErrConflict, unrelated) })
		require.ErrorIs(t, err, unrelated)
		require.False(t, done)
		done, err = drainProductRegistrySourceShard(t.Context(), empty,
			func(context.Context) error { t.Fatal("already drained"); return nil })
		require.NoError(t, err)
		require.True(t, done)
	})
	t.Run("pending shard keeps recovery failure", func(t *testing.T) {
		done, err := drainProductRegistrySourceShard(t.Context(),
			func(context.Context) (bool, error) { return false, nil },
			func(context.Context) error { return unrelated })
		require.ErrorIs(t, err, unrelated)
		require.False(t, done)
	})
	t.Run("lost fence is never accepted", func(t *testing.T) {
		checks := 0
		done, err := drainProductRegistrySourceShard(t.Context(),
			func(context.Context) (bool, error) {
				checks++
				if checks == 2 {
					return false, datastore.ErrProjectionNotReady
				}
				return false, nil
			}, func(context.Context) error { return unrelated })
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.ErrorIs(t, err, unrelated)
		require.False(t, done)
	})
}

type productSourceBarrierDrainStore struct {
	productRegistrySourceBarrierStore
	empty   func(context.Context) (bool, error)
	recover func(context.Context) error
}

func (s productSourceBarrierDrainStore) drain(ctx context.Context, _ productNamespaceLifecycleGrant, _ int8) (bool, error) {
	return drainProductRegistrySourceShard(ctx, s.empty, s.recover)
}

func TestProductRegistryBarrierResumesDrainedShardAfterRecoveryFailure(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	fence := productRegistryFence{Generation: 1, Owner: registryTestUUIDValue, Phase: productRegistryRecovering}
	model := &productSourceBarrierModel{
		fence: fence, revision: 1, grant: &grant,
		state: productRegistrySourceBarrier{
			Namespace: namespace, Operation: operation, Grant: &grant,
			Acquired: true, Staged: productNamespaceShardCount,
		},
	}
	storageErr := errors.New("recovery storage failure")
	checks := 0
	store := productSourceBarrierDrainStore{
		productRegistrySourceBarrierStore: model,
		empty: func(context.Context) (bool, error) {
			checks++
			return checks >= 2, nil
		},
		recover: func(context.Context) error { return storageErr },
	}
	done, err := advanceProductRegistrySourceBarrier(t.Context(), fence, store)
	require.False(t, done)
	require.ErrorIs(t, err, storageErr)
	require.Zero(t, model.state.Drained)
	require.EqualValues(t, 1, model.revision)
	done, err = advanceProductRegistrySourceBarrier(t.Context(), fence, store)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, 1, model.state.Drained)
	require.EqualValues(t, 2, model.revision)
}

func (m *productSourceBarrierModel) acquire(_ context.Context, grant productNamespaceLifecycleGrant) (bool, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grant != nil && *m.grant == grant {
		return true, false, nil
	}
	if m.epoch >= grant.Epoch {
		return false, true, nil
	}
	if m.grant != nil || m.epoch != grant.Epoch-1 {
		return false, false, nil
	}
	copy := grant
	m.grant, m.epoch = &copy, grant.Epoch
	return true, false, nil
}

func (m *productSourceBarrierModel) stage(_ context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grant == nil || *m.grant != grant {
		return datastore.ErrProjectionNotReady
	}
	m.staged[shard] = true
	return nil
}

func (m *productSourceBarrierModel) drain(_ context.Context, grant productNamespaceLifecycleGrant, shard int8) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grant == nil || *m.grant != grant || !m.staged[shard] {
		return false, datastore.ErrProjectionNotReady
	}
	if m.pending && m.recover != nil {
		if err := m.recover(); err != nil {
			return false, err
		}
		m.pending = false
	}
	return !m.pending, nil
}

func (m *productSourceBarrierModel) verifyHeld(_ context.Context, grant productNamespaceLifecycleGrant) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grant == nil || *m.grant != grant {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (m *productSourceBarrierModel) shardClosed(_ context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grant == nil || *m.grant != grant || shard < 0 || int(shard) >= len(m.staged) || !m.staged[shard] {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (m *productSourceBarrierModel) verifyShard(_ context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.verifyCalls = append(m.verifyCalls, shard)
	if m.verifyError != nil {
		err := m.verifyError
		m.verifyError = nil
		return err
	}
	if m.grant == nil || *m.grant != grant || m.pending || !m.staged[shard] {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (m *productSourceBarrierModel) check(_ context.Context, fence productRegistryFence) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fence != fence {
		return datastore.ErrConflict
	}
	return nil
}

func TestProductRegistryBarrierResumesStagedShardAfterTakeover(t *testing.T) {
	a := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	b := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	old := productRegistryFence{1, a, productRegistryRecovering}
	next := productRegistryFence{2, b, productRegistryRecovering}
	m := &productSourceBarrierModel{fence: old}
	for range 13 {
		done, err := advanceProductRegistrySourceBarrier(t.Context(), old, m)
		require.NoError(t, err)
		require.False(t, done)
	}
	state, revision, err := m.load(t.Context())
	require.NoError(t, err)
	require.Equal(t, 10, state.Staged)
	// A stages its next shard but loses its registry lease before checkpointing.
	require.NoError(t, m.stage(t.Context(), *state.Grant, int8(state.Staged)))
	m.fence = next
	state.Staged++
	require.ErrorIs(t, m.save(t.Context(), old, state, revision), datastore.ErrConflict)
	for turns := 0; turns < 200; turns++ {
		done, err := advanceProductRegistrySourceBarrier(t.Context(), next, m)
		require.NoError(t, err)
		if done {
			require.ErrorIs(t, m.check(t.Context(), old), datastore.ErrConflict)
			return
		}
	}
	t.Fatal("successor did not finish the durable barrier")
}

func TestProductRegistryBarrierFencesStalePlannedAcquisition(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	fence := productRegistryFence{1, owner, productRegistryRecovering}
	m := &productSourceBarrierModel{fence: fence}
	for range 2 {
		_, err := advanceProductRegistrySourceBarrier(t.Context(), fence, m)
		require.NoError(t, err)
	}
	state, _, err := m.load(t.Context())
	require.NoError(t, err)
	stale := *state.Grant
	// Another lifecycle owns and releases the epoch before our persisted CAS.
	m.epoch = stale.Epoch
	_, err = advanceProductRegistrySourceBarrier(t.Context(), fence, m)
	require.NoError(t, err)
	_, err = advanceProductRegistrySourceBarrier(t.Context(), fence, m)
	require.NoError(t, err)
	_, err = advanceProductRegistrySourceBarrier(t.Context(), fence, m)
	require.NoError(t, err)
	acquired, obsolete, err := m.acquire(t.Context(), stale)
	require.NoError(t, err)
	require.False(t, acquired)
	require.True(t, obsolete)
}

func TestProductRegistryBarrierVerificationResumesAfterInterruptionAndTakeover(t *testing.T) {
	old := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	next := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
	m := &productSourceBarrierModel{fence: old}
	for m.state.Verified < 7 {
		done, err := advanceProductRegistrySourceBarrier(t.Context(), old, m)
		require.NoError(t, err)
		require.False(t, done)
	}
	m.verifyError = context.DeadlineExceeded
	_, err := advanceProductRegistrySourceBarrier(t.Context(), old, m)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, 7, m.state.Verified)
	failure := errors.New("verification failed")
	m.verifyError = errors.Join(datastore.ErrProjectionNotReady, failure)
	_, err = advanceProductRegistrySourceBarrier(t.Context(), old, m)
	require.ErrorIs(t, err, failure)
	require.Equal(t, 7, m.state.Verified)
	m.fence = next
	for turns := 0; turns < productNamespaceShardCount+2; turns++ {
		done, err := advanceProductRegistrySourceBarrier(t.Context(), next, m)
		require.NoError(t, err)
		if done {
			require.Equal(t, productNamespaceShardCount, m.state.Verified)
			require.Equal(t, 7, int(m.verifyCalls[7]))
			require.Equal(t, 7, int(m.verifyCalls[8]))
			require.Equal(t, 7, int(m.verifyCalls[9]))
			require.Len(t, m.verifyCalls, productNamespaceShardCount+2)
			_, err = advanceProductRegistrySourceBarrier(t.Context(), old, m)
			require.ErrorIs(t, err, datastore.ErrConflict)
			m.grant = nil
			_, err = advanceProductRegistrySourceBarrier(t.Context(), next, m)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			return
		}
	}
	t.Fatal("verification did not resume")
}

func TestProductRegistryRecoveryGrantCannotUseRetirementRelease(t *testing.T) {
	operation := gocql.TimeUUID()
	operation[6] = operation[6]&0x0f | productRegistryRecoveryOperationVersion<<4
	grant := productNamespaceLifecycleGrant{
		Generation: gocql.TimeUUID(), Epoch: 1, NamespaceUID: gocql.TimeUUID(), OperationID: operation.String(),
	}
	// A zero datastore proves the reserved grant is rejected before any query.
	err := (&scyllaDatastore{}).closeProductNamespaceLifecycleGateOwned(t.Context(), grant, nil)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductRegistryBarrierCompetingDrainers(t *testing.T) {
	a := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	b := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	old := productRegistryFence{1, a, productRegistryRecovering}
	next := productRegistryFence{2, b, productRegistryRecovering}
	m := &productSourceBarrierModel{fence: old}
	for range 3 {
		_, err := advanceProductRegistrySourceBarrier(t.Context(), old, m)
		require.NoError(t, err)
	}
	m.fence = next
	results := make(chan error, 2)
	for _, fence := range []productRegistryFence{old, next} {
		go func(fence productRegistryFence) {
			_, err := advanceProductRegistrySourceBarrier(t.Context(), fence, m)
			results <- err
		}(fence)
	}
	left, right := <-results, <-results
	require.True(t, (left == nil && errors.Is(right, datastore.ErrConflict)) ||
		(right == nil && errors.Is(left, datastore.ErrConflict)))
	require.GreaterOrEqual(t, m.state.Staged, 1)
}

func TestProductRegistryBarrierWaitsForEverySourceFence(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	fence := productRegistryFence{1, owner, productRegistryRecovering}
	m := &productSourceBarrierModel{fence: fence, pending: true}
	for range 67 {
		done, err := advanceProductRegistrySourceBarrier(t.Context(), fence, m)
		require.NoError(t, err)
		require.False(t, done)
	}
	_, err := advanceProductRegistrySourceBarrier(t.Context(), fence, m)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)

	operation := registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc").String()
	a, b, c := "old-worker", "first-recovery", "successor"
	authority := productAuthorityFenceTestStore{t: t, current: productRecoveryAuthorityGrant{
		generation: 10, state: "ACTIVE", operation: operation, owner: &a,
	}}
	oldEpoch := int64(1)
	name := productClaimFenceTestStore{t: t, claim: productClaim{Generation: 1, OperationID: operation, State: "LIVE", LeaseEpoch: &oldEpoch, LeaseOwner: &a}, keyLen: 3}
	uid := productClaimFenceTestStore{t: t, claim: productClaim{Generation: 1, OperationID: operation, State: "LIVE", LeaseEpoch: &oldEpoch, LeaseOwner: &a}, keyLen: 1}
	first := productMutationIntent{OperationID: operation, LeaseEpoch: 2, LeaseOwner: &b, PreviousLeaseOwner: &a}
	second := productMutationIntent{OperationID: operation, LeaseEpoch: 3, LeaseOwner: &c, PreviousLeaseOwner: &b}
	attempt := 0
	m.recover = func() error {
		attempt++
		if attempt == 1 {
			require.NoError(t, applyProductRecoveryAuthorityFence(&first, authority.current, authority.advance))
			require.NoError(t, applyProductClaimRecoveryFence(first, name.claim, 1, "name_claim", "name_key", []any{"ns", int8(0), "name"}, true, name.execute))
			return errors.New("interrupted before UID fence")
		}
		require.NoError(t, applyProductRecoveryAuthorityFence(&second, authority.current, authority.advance))
		require.NoError(t, applyProductClaimRecoveryFence(second, name.claim, 1, "name_claim", "name_key", []any{"ns", int8(0), "name"}, true, name.execute))
		require.NoError(t, applyProductClaimRecoveryFence(second, uid.claim, 1, "uid_claim", "uid_key", []any{"uid"}, true, uid.execute))
		return nil
	}
	_, err = advanceProductRegistrySourceBarrier(t.Context(), fence, m)
	require.ErrorContains(t, err, "interrupted")
	require.True(t, m.pending)
	require.Equal(t, 0, m.state.Drained)
	_, err = advanceProductRegistrySourceBarrier(t.Context(), fence, m)
	require.NoError(t, err)
	require.False(t, m.pending)
	require.NotEqual(t, int64(10), authority.current.generation)
	require.ErrorIs(t, applyProductClaimRecoveryFence(first, name.claim, 1, "name_claim", "name_key", []any{"ns", int8(0), "name"}, false, name.execute), datastore.ErrConflict)
	require.ErrorIs(t, applyProductClaimRecoveryFence(first, uid.claim, 1, "uid_claim", "uid_key", []any{"uid"}, false, uid.execute), datastore.ErrConflict)

	row := &productRow{NamespaceUID: registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd"),
		UID: registryTestUUID(t, "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"), Name: "name", ResourceVersion: "1"}
	first.NameClaimGeneration, first.UIDClaimGeneration = 1, 1
	publication := &productPublicationTestStore{t: t, row: row, name: name.claim, uid: uid.claim,
		marker: operation, authorityEpoch: 3, authorityOwner: c}
	var delayed []struct {
		statement string
		args      []any
	}
	require.NoError(t, applyProductIntentClaimTransitions(t.Context(), first, row, "RELEASED", [2]string{name.claim.State, uid.claim.State}, func(_ context.Context, statement string, args []any) (bool, error) {
		delayed = append(delayed, struct {
			statement string
			args      []any
		}{statement, args})
		return true, nil
	}))
	require.Len(t, delayed, 2)
	for _, write := range delayed {
		applied, err := publication.claimCAS(t.Context(), write.statement, write.args)
		require.NoError(t, err)
		require.False(t, applied, "a delayed final claim write must fail")
	}
	applied, err := publication.executeProductMutationCAS(productIntentContext(t.Context(), first), row, "", nil)
	require.NoError(t, err)
	require.False(t, applied, "a delayed authority write must fail")
}
