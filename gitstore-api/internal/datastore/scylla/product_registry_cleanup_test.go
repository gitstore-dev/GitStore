// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productRegistryCleanupModel struct {
	current      productRegistryFence
	barrier      productRegistrySourceBarrier
	revision     int64
	held         bool
	epoch        int64
	shards       [productNamespaceShardCount]productLifecycleShardGate
	beforeSave   func()
	beforeVerify func()
	closeError   error
	releaseErr   error
	verifies     int
}

func TestProductRegistryCleanupRejectsUnacquiredClosedCheckpoint(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	store := &productRegistryCleanupModel{
		current:  productRegistryFence{Generation: 1, Phase: productRegistryCleaning},
		revision: 1,
		barrier: productRegistrySourceBarrier{
			Namespace: namespace, Operation: operation, Grant: &grant, Cleanup: true, Closed: 1,
		},
	}
	done, err := advanceProductRegistryCleanup(t.Context(), store)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.False(t, done)
	require.False(t, store.held)
}

func TestProductRegistryActiveCleanupRejectsIncompleteEvidence(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	valid := productRegistrySourceBarrier{
		Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true, Cleanup: true,
		Staged: productNamespaceShardCount, Drained: productNamespaceShardCount,
		Verified: productNamespaceShardCount, Closed: productNamespaceShardCount,
	}
	for _, tc := range []struct {
		name   string
		change func(*productRegistrySourceBarrier)
	}{
		{"staging incomplete", func(s *productRegistrySourceBarrier) { s.Staged-- }},
		{"drain incomplete", func(s *productRegistrySourceBarrier) { s.Drained-- }},
		{"verification incomplete", func(s *productRegistrySourceBarrier) { s.Verified-- }},
		{"ownership absent", func(s *productRegistrySourceBarrier) { s.Acquired = false }},
		{"grant absent", func(s *productRegistrySourceBarrier) { s.Grant = nil }},
		{"closed before cleanup", func(s *productRegistrySourceBarrier) { s.Cleanup = false }},
		{"missing reserved operation", func(s *productRegistrySourceBarrier) {
			s.Operation = registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc").String()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := cloneProductSourceBarrier(valid)
			tc.change(&state)
			store := &productRegistryCleanupModel{
				current: productRegistryFence{Generation: 1, Phase: productRegistryActive},
				barrier: state, revision: 1, held: true, epoch: 1,
			}
			done, err := advanceProductRegistryCleanup(t.Context(), store)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.False(t, done)
			require.True(t, store.held)
		})
	}
}

func TestProductRegistryCleanupReleaseChecksActualShardFences(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	state := productRegistrySourceBarrier{
		Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true, Cleanup: true,
		Staged: productNamespaceShardCount, Drained: productNamespaceShardCount,
		Verified: productNamespaceShardCount, Closed: productNamespaceShardCount,
	}
	store := &productRegistryCleanupModel{
		current: productRegistryFence{Generation: 1, Phase: productRegistryActive},
		barrier: state, revision: 1, held: true, epoch: 1,
	}
	empty := ""
	for shard := range store.shards {
		store.shards[shard] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &empty}
	}
	store.shards[17].Operation = &grant.OperationID
	done, err := advanceProductRegistryCleanup(t.Context(), store)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.False(t, done)
	require.True(t, store.held, "the release CAS must not run while a shard remains staged")

	store.shards[17].Operation = &empty
	done, err = advanceProductRegistryCleanup(t.Context(), store)
	require.NoError(t, err)
	require.False(t, done)
	require.True(t, store.held)
	done, err = advanceProductRegistryCleanup(t.Context(), store)
	require.NoError(t, err)
	require.True(t, done)
	require.False(t, store.held)
}

func TestProductRegistryCleanupVerificationWithSuccessor(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	newEpoch := grant.Epoch + 1
	empty := ""
	nextOperation := registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd").String()
	shards := [productNamespaceShardCount]productLifecycleShardGate{}
	for i := range shards {
		shards[i] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &empty}
	}
	shards[0] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &newEpoch, Operation: &nextOperation}
	read := func(_ context.Context, shard int) (productLifecycleShardGate, error) { return shards[shard], nil }
	err := verifyProductRegistryCleanupShards(t.Context(), grant, true, read)
	require.NoError(t, err)

	shards[1].Operation = &grant.OperationID
	err = verifyProductRegistryCleanupShards(t.Context(), grant, true, read)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	storageErr := errors.New("shard read failed")
	err = verifyProductRegistryCleanupShards(t.Context(), grant, true,
		func(context.Context, int) (productLifecycleShardGate, error) {
			return productLifecycleShardGate{}, errors.Join(datastore.ErrRepairRequired, storageErr)
		})
	require.ErrorIs(t, err, storageErr)
}

func TestProductRegistryCleanupVerificationSurvivesRestartAndLostRelease(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	store := &productRegistryCleanupModel{
		current: productRegistryFence{Generation: 1, Phase: productRegistryActive},
		barrier: productRegistrySourceBarrier{
			Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true, Cleanup: true,
			Staged: productNamespaceShardCount, Drained: productNamespaceShardCount,
			Verified: productNamespaceShardCount, Closed: productNamespaceShardCount,
		},
		revision: 1, held: true, epoch: 1,
	}
	empty := ""
	for shard := range store.shards {
		store.shards[shard] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &empty}
	}
	// A stale writer cannot persist its proof after another checkpoint wins.
	store.beforeSave = func() { store.revision++ }
	done, err := advanceProductRegistryCleanup(t.Context(), store)
	require.False(t, done)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Equal(t, productNamespaceShardCount, store.barrier.Closed)
	done, err = advanceProductRegistryCleanup(t.Context(), store)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, productRegistryCleanupVerified, store.barrier.Closed)
	require.True(t, store.held)
	require.Equal(t, 2, store.verifies)

	// Restart after verification, then lose the release acknowledgement.
	restarted := *store
	ackErr := errors.New("release acknowledgement lost")
	restarted.releaseErr = ackErr
	done, err = advanceProductRegistryCleanup(t.Context(), &restarted)
	require.ErrorIs(t, err, ackErr)
	require.False(t, done)
	require.False(t, restarted.held)
	for range 3 {
		done, err = advanceProductRegistryCleanup(t.Context(), &restarted)
		require.NoError(t, err)
		require.True(t, done)
	}
	require.Equal(t, 2, restarted.verifies, "completed recovery must not rescan shards")
}

func TestProductRegistryCleanupVerifiesOlderReleasedCheckpointOnce(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	store := &productRegistryCleanupModel{
		current: productRegistryFence{Generation: 1, Phase: productRegistryActive},
		barrier: productRegistrySourceBarrier{
			Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true, Cleanup: true,
			Staged: productNamespaceShardCount, Drained: productNamespaceShardCount,
			Verified: productNamespaceShardCount, Closed: productNamespaceShardCount,
		},
		revision: 1, epoch: 1,
	}
	empty := ""
	for shard := range store.shards {
		store.shards[shard] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &empty}
	}
	store.shards[17].Operation = &grant.OperationID
	done, err := advanceProductRegistryCleanup(t.Context(), store)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.False(t, done)
	require.Equal(t, productNamespaceShardCount, store.barrier.Closed)
	store.shards[17].Operation = &empty
	done, err = advanceProductRegistryCleanup(t.Context(), store)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, productRegistryCleanupVerified, store.barrier.Closed)
	for range 3 {
		done, err = advanceProductRegistryCleanup(t.Context(), store)
		require.NoError(t, err)
		require.True(t, done)
	}
	require.Equal(t, 2, store.verifies)
}

func TestProductRegistryCleanupVerificationRacesSuccessor(t *testing.T) {
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	store := &productRegistryCleanupModel{
		current: productRegistryFence{Generation: 1, Phase: productRegistryActive},
		barrier: productRegistrySourceBarrier{
			Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true, Cleanup: true,
			Staged: productNamespaceShardCount, Drained: productNamespaceShardCount,
			Verified: productNamespaceShardCount, Closed: productNamespaceShardCount,
		},
		revision: 1, epoch: 1, held: true,
	}
	empty := ""
	for shard := range store.shards {
		store.shards[shard] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &empty}
	}
	nextEpoch := grant.Epoch + 1
	nextOperation := registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd").String()
	store.beforeVerify = func() {
		store.held, store.epoch = false, nextEpoch
		store.shards[0] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &nextEpoch, Operation: &nextOperation}
	}
	done, err := advanceProductRegistryCleanup(t.Context(), store)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, productRegistryCleanupVerified, store.barrier.Closed)
	done, err = advanceProductRegistryCleanup(t.Context(), store)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, 2, store.verifies)
}

func TestProductRegistryPublicationAndActiveCleanupResume(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: gocql.TimeUUID(), Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	fence := productRegistryFence{Generation: 1, Owner: owner, Phase: productRegistryRecovering}
	state := productRegistrySourceBarrier{Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true,
		Staged: productNamespaceShardCount, Drained: productNamespaceShardCount, Verified: productNamespaceShardCount}
	barrierPayload, err := json.Marshal(state)
	require.NoError(t, err)
	importPayload, err := json.Marshal(productRegistryImportProgress{Phase: productRegistryImportComplete, ListingRevision: productRegistryListingRevision})
	require.NoError(t, err)
	retained := productRegistryKey{productRegistryAuthority, "retained"}
	registry := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
		productRegistrySourceBarrierKey: {Key: productRegistrySourceBarrierKey, Version: 1, Payload: barrierPayload},
		productRegistryImportKey:        {Key: productRegistryImportKey, Version: 1, Payload: importPayload},
		retained:                        {Key: retained, Version: 1, Payload: []byte("retained")},
	}}
	source := &productSourceBarrierModel{fence: fence, grant: &grant}
	store := &productRegistryAuthorityModel{registry: registry}
	lost := errors.New("publication acknowledgement lost")
	err = publishProductRegistryImport(t.Context(), fence, store, source, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
		applied, err := registry.execute(ctx, statements)
		if err == nil && applied {
			return false, lost
		}
		return applied, err
	})
	require.ErrorIs(t, err, lost)
	require.Equal(t, productRegistryActive, registry.fence.Phase)
	require.Equal(t, []byte("retained"), registry.entries[retained].Payload)
	require.ErrorIs(t, publishProductRegistryImport(t.Context(), fence, store, source, registry.execute), datastore.ErrConflict)

	cleanup := &productRegistryCleanupModel{current: registry.fence, barrier: state, revision: 2, held: true, epoch: 1}
	for shard := range cleanup.shards {
		cleanup.shards[shard] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &grant.OperationID}
	}
	done, err := advanceProductRegistryCleanup(t.Context(), cleanup)
	require.NoError(t, err)
	require.False(t, done)
	require.True(t, cleanup.barrier.Cleanup)
	// A crash after a shard CAS but before its checkpoint must be retryable.
	cleanup.beforeSave = func() { cleanup.revision++ }
	_, err = advanceProductRegistryCleanup(t.Context(), cleanup)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Zero(t, cleanup.barrier.Closed)
	for range productNamespaceShardCount + 2 {
		done, err = advanceProductRegistryCleanup(t.Context(), cleanup)
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done)
	require.False(t, cleanup.held)
	for _, shard := range cleanup.shards {
		_, err := planProductLifecycleShardGate(shard, grant, true)
		require.ErrorIs(t, err, datastore.ErrConflict)
	}
	require.Equal(t, []byte("retained"), registry.entries[retained].Payload)
}

func TestProductRegistryPublicationRejectsChangedProof(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-8ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: gocql.TimeUUID(), Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	fence := productRegistryFence{Generation: 1, Owner: owner, Phase: productRegistryRecovering}
	state := productRegistrySourceBarrier{Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true,
		Staged: productNamespaceShardCount, Drained: productNamespaceShardCount, Verified: productNamespaceShardCount}
	barrierPayload, err := json.Marshal(state)
	require.NoError(t, err)
	importPayload, err := json.Marshal(productRegistryImportProgress{Phase: productRegistryImportComplete, ListingRevision: productRegistryListingRevision})
	require.NoError(t, err)
	registry := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
		productRegistrySourceBarrierKey: {Key: productRegistrySourceBarrierKey, Version: 1, Payload: barrierPayload},
		productRegistryImportKey:        {Key: productRegistryImportKey, Version: 1, Payload: importPayload},
	}}
	store := &productRegistryAuthorityModel{registry: registry}
	source := &productSourceBarrierModel{fence: fence, grant: &grant}
	incomplete := state
	incomplete.Verified--
	incompletePayload, err := json.Marshal(incomplete)
	require.NoError(t, err)
	entry := registry.entries[productRegistrySourceBarrierKey]
	entry.Payload = incompletePayload
	registry.entries[entry.Key] = entry
	err = publishProductRegistryImport(t.Context(), fence, store, source, registry.execute)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	entry.Payload = barrierPayload
	registry.entries[entry.Key] = entry
	err = publishProductRegistryImport(t.Context(), fence, store, source, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
		entry := registry.entries[productRegistryImportKey]
		entry.Version++
		registry.entries[entry.Key] = entry
		return registry.execute(ctx, statements)
	})
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Equal(t, fence, registry.fence)
	source.grant = nil
	err = publishProductRegistryImport(t.Context(), fence, store, source, registry.execute)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Equal(t, fence, registry.fence)
}

func (m *productRegistryCleanupModel) fence(context.Context) (productRegistryFence, error) {
	if m.current.Generation == 0 {
		return m.current, datastore.ErrNotFound
	}
	return m.current, nil
}

func (m *productRegistryCleanupModel) initialize(context.Context) error {
	if m.current.Generation != 0 {
		return datastore.ErrConflict
	}
	m.current = productRegistryFence{Generation: 1, Phase: productRegistryCleaning}
	return nil
}

func (m *productRegistryCleanupModel) fenceImport(_ context.Context, old productRegistryFence) error {
	if m.current != old {
		return datastore.ErrConflict
	}
	m.current = productRegistryFence{Generation: old.Generation + 1, Phase: productRegistryCleaning}
	return nil
}

func (m *productRegistryCleanupModel) load(context.Context) (productRegistrySourceBarrier, int64, error) {
	if m.revision == 0 {
		return productRegistrySourceBarrier{}, 0, datastore.ErrNotFound
	}
	return cloneProductSourceBarrier(m.barrier), m.revision, nil
}

func (m *productRegistryCleanupModel) save(_ context.Context, fence productRegistryFence, state productRegistrySourceBarrier, revision int64) error {
	if m.beforeSave != nil {
		fn := m.beforeSave
		m.beforeSave = nil
		fn()
	}
	if m.current != fence || m.revision != revision {
		return datastore.ErrConflict
	}
	m.barrier, m.revision = cloneProductSourceBarrier(state), revision+1
	return nil
}

func (m *productRegistryCleanupModel) acquire(_ context.Context, grant productNamespaceLifecycleGrant) (bool, bool, error) {
	if m.held {
		return true, false, nil
	}
	if m.epoch >= grant.Epoch {
		return false, true, nil
	}
	m.held, m.epoch = true, grant.Epoch
	return true, false, nil
}

func (m *productRegistryCleanupModel) confirmReleased(_ context.Context, grant productNamespaceLifecycleGrant) error {
	if m.held || m.epoch < grant.Epoch {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (m *productRegistryCleanupModel) closeShard(_ context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	if m.closeError != nil {
		return m.closeError
	}
	change, err := planProductLifecycleShardGate(m.shards[shard], grant, false)
	if err != nil || !change {
		return err
	}
	empty := ""
	m.shards[shard] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &empty}
	return nil
}

func (m *productRegistryCleanupModel) verifyClosed(ctx context.Context, grant productNamespaceLifecycleGrant, allowNewer bool) error {
	m.verifies++
	if m.beforeVerify != nil {
		fn := m.beforeVerify
		m.beforeVerify = nil
		fn()
	}
	return verifyProductRegistryCleanupShards(ctx, grant, allowNewer,
		func(_ context.Context, shard int) (productLifecycleShardGate, error) { return m.shards[shard], nil },
	)
}

func (m *productRegistryCleanupModel) release(_ context.Context, _ productNamespaceLifecycleGrant) error {
	m.held = false
	err := m.releaseErr
	m.releaseErr = nil
	return err
}

func TestProductRegistryCleanupFencesLegacyImporterAndResumes(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: gocql.TimeUUID(), Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	old := productRegistryFence{Generation: 1, Owner: owner, Phase: productRegistryRecovering}
	m := &productRegistryCleanupModel{
		current: old, held: true, epoch: 1, revision: 1,
		barrier: productRegistrySourceBarrier{Namespace: namespace, Operation: operation, Grant: &grant, Acquired: true, Staged: 3},
	}
	for shard := range 3 {
		m.shards[shard] = productLifecycleShardGate{Generation: &grant.Generation, Epoch: &grant.Epoch, Operation: &grant.OperationID}
	}
	done, err := advanceProductRegistryCleanup(t.Context(), m)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, productRegistryCleaning, m.current.Phase)
	registry := &productRegistryModel{fence: m.current, entries: map[productRegistryKey]productRegistryEntry{}}
	delayed := []productRegistryChange{{Entry: productRegistryEntry{
		Key: productRegistryKey{productRegistryName, "delayed"}, Version: 1, Payload: []byte("stale"),
	}}}
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), old, delayed, registry.execute), datastore.ErrConflict)
	err = advanceProductRegistryFence(t.Context(), m.current, productRegistryFence{Generation: 3, Owner: owner, Phase: productRegistryRecovering},
		func(context.Context, []productRegistryStatement) (bool, error) {
			t.Fatal("cleanup fence was bypassed")
			return true, nil
		})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)

	_, err = advanceProductRegistryCleanup(t.Context(), m)
	require.NoError(t, err)
	m.closeError = datastore.ErrRepairRequired
	_, err = advanceProductRegistryCleanup(t.Context(), m)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Zero(t, m.barrier.Closed)
	m.closeError = nil
	m.beforeSave = func() { m.revision++ }
	_, err = advanceProductRegistryCleanup(t.Context(), m)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Equal(t, 0, m.barrier.Closed)
	for turn := 0; turn < productNamespaceShardCount+2; turn++ {
		done, err = advanceProductRegistryCleanup(t.Context(), m)
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done)
	require.False(t, m.held)
	for _, gate := range m.shards {
		_, err = planProductLifecycleShardGate(gate, grant, true)
		require.ErrorIs(t, err, datastore.ErrConflict)
	}
	next := grant
	next.Epoch++
	next.OperationID = registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd").String()
	change, err := planProductLifecycleShardGate(m.shards[0], next, true)
	require.NoError(t, err)
	require.True(t, change, "a later Namespace retirement must be able to acquire the shard")
}

func TestProductRegistryCleanupInitializesPermanentFence(t *testing.T) {
	m := &productRegistryCleanupModel{}
	done, err := advanceProductRegistryCleanup(t.Context(), m)
	require.NoError(t, err)
	require.False(t, done)
	done, err = advanceProductRegistryCleanup(t.Context(), m)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, productRegistryCleaning, m.current.Phase)
	m.current = productRegistryFence{Generation: 2, Phase: productRegistryActive}
	done, err = advanceProductRegistryCleanup(t.Context(), m)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.False(t, done)
	require.Equal(t, productRegistryFence{Generation: 2, Phase: productRegistryActive}, m.current)
}

func TestProductRegistryCleanupFencesPlannedButUnacquiredGrant(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	namespace := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	operation := registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc").String()
	grant := productNamespaceLifecycleGrant{Generation: gocql.TimeUUID(), Epoch: 1, NamespaceUID: namespace, OperationID: operation}
	m := &productRegistryCleanupModel{
		current:  productRegistryFence{Generation: 1, Owner: owner, Phase: productRegistryRecovering},
		revision: 1, barrier: productRegistrySourceBarrier{Namespace: namespace, Operation: operation, Grant: &grant},
	}
	var done bool
	var err error
	for turn := 0; turn < productNamespaceShardCount+5; turn++ {
		done, err = advanceProductRegistryCleanup(t.Context(), m)
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done)
	require.False(t, m.held)
	acquired, obsolete, err := m.acquire(t.Context(), grant)
	require.NoError(t, err)
	require.False(t, acquired)
	require.True(t, obsolete)
}
