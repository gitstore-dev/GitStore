// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

var productRegistrySourceBarrierKey = productRegistryKey{productRegistryProgress, "source-barrier"}

// Recovery operation IDs use a reserved UUID version so a Namespace
// retirement can never close this grant using its retirement-only release.
const productRegistryRecoveryOperationVersion = 8

// Closed also records the durable, fenced verification of every closed shard.
const productRegistryCleanupVerified = productNamespaceShardCount + 1

func isProductRegistryRecoveryOperation(id gocql.UUID) bool {
	return id[6]>>4 == productRegistryRecoveryOperationVersion
}

type productRegistrySourceBarrier struct {
	Namespace gocql.UUID                      `json:"namespace"`
	Operation string                          `json:"operation"`
	Grant     *productNamespaceLifecycleGrant `json:"grant,omitempty"`
	Acquired  bool                            `json:"acquired"`
	Staged    int                             `json:"staged"`
	Drained   int                             `json:"drained"`
	Verified  int                             `json:"verified"`
	Cleanup   bool                            `json:"cleanup,omitempty"`
	Closed    int                             `json:"closed,omitempty"`
}

func validateProductRegistrySourceBarrier(state productRegistrySourceBarrier) error {
	id, err := gocql.ParseUUID(state.Operation)
	if state.Namespace == (gocql.UUID{}) || err != nil || id == (gocql.UUID{}) ||
		(!state.Cleanup && !isProductRegistryRecoveryOperation(id)) ||
		id.String() != state.Operation || state.Staged < 0 || state.Staged > productNamespaceShardCount ||
		state.Drained < 0 || state.Drained > productNamespaceShardCount ||
		state.Verified < 0 || state.Verified > productNamespaceShardCount ||
		state.Closed < 0 || state.Closed > productRegistryCleanupVerified ||
		(!state.Cleanup && state.Closed != 0) ||
		(state.Drained > 0 && state.Staged != productNamespaceShardCount) ||
		(state.Verified > 0 && state.Drained != productNamespaceShardCount) {
		return datastore.ErrRepairRequired
	}
	if state.Grant == nil {
		if state.Acquired || state.Staged != 0 || state.Drained != 0 || state.Verified != 0 || state.Closed != 0 {
			return datastore.ErrRepairRequired
		}
		return nil
	}
	if validateProductNamespaceLifecycleGrant(*state.Grant) != nil ||
		state.Grant.NamespaceUID != state.Namespace || state.Grant.OperationID != state.Operation ||
		(!state.Acquired && (state.Staged != 0 || state.Drained != 0 || state.Verified != 0 || state.Closed != 0)) {
		return datastore.ErrRepairRequired
	}
	return nil
}

type productRegistrySourceBarrierStore interface {
	load(context.Context) (productRegistrySourceBarrier, int64, error)
	save(context.Context, productRegistryFence, productRegistrySourceBarrier, int64) error
	plan(context.Context, productRegistrySourceBarrier) (productNamespaceLifecycleGrant, error)
	acquire(context.Context, productNamespaceLifecycleGrant) (bool, bool, error)
	stage(context.Context, productNamespaceLifecycleGrant, int8) error
	drain(context.Context, productNamespaceLifecycleGrant, int8) (bool, error)
	verifyHeld(context.Context, productNamespaceLifecycleGrant) error
	shardClosed(context.Context, productNamespaceLifecycleGrant, int8) error
	verifyShard(context.Context, productNamespaceLifecycleGrant, int8) error
	check(context.Context, productRegistryFence) error
}

// Each side effect uses a grant persisted before it is issued. A delayed
// worker can therefore only repeat a stage at the same, permanently fenced
// lifecycle epoch, never acquire a later one after a successor releases it.
func advanceProductRegistrySourceBarrier(ctx context.Context, fence productRegistryFence, store productRegistrySourceBarrierStore) (bool, error) {
	if err := validateProductRegistryFence(fence); err != nil {
		return false, err
	}
	if fence.Phase != productRegistryRecovering || store == nil {
		return false, datastore.ErrConflict
	}
	state, revision, err := store.load(ctx)
	if errors.Is(err, datastore.ErrNotFound) {
		namespace, err := gocql.RandomUUID()
		if err != nil {
			return false, err
		}
		operation, err := gocql.RandomUUID()
		if err != nil {
			return false, err
		}
		operation[6] = operation[6]&0x0f | productRegistryRecoveryOperationVersion<<4
		state = productRegistrySourceBarrier{Namespace: namespace, Operation: operation.String()}
		return false, store.save(ctx, fence, state, 0)
	}
	if err != nil {
		return false, err
	}
	if revision < 1 || validateProductRegistrySourceBarrier(state) != nil {
		return false, datastore.ErrRepairRequired
	}
	if state.Cleanup {
		return false, datastore.ErrRepairRequired
	}
	if state.Grant == nil {
		grant, err := store.plan(ctx, state)
		if err != nil {
			return false, err
		}
		state.Grant = &grant
		return false, store.save(ctx, fence, state, revision)
	}
	if !state.Acquired {
		acquired, obsolete, err := store.acquire(ctx, *state.Grant)
		if err != nil {
			return false, err
		}
		if obsolete {
			state.Grant = nil
			return false, store.save(ctx, fence, state, revision)
		}
		if !acquired {
			return false, datastore.ErrProjectionNotReady
		}
		state.Acquired = true
		return false, store.save(ctx, fence, state, revision)
	}
	if state.Staged < productNamespaceShardCount {
		if err := store.stage(ctx, *state.Grant, int8(state.Staged)); err != nil {
			return false, err
		}
		state.Staged++
		return false, store.save(ctx, fence, state, revision)
	}
	if state.Drained < productNamespaceShardCount {
		empty, err := store.drain(ctx, *state.Grant, int8(state.Drained))
		if err != nil {
			return false, err
		}
		if !empty {
			return false, datastore.ErrProjectionNotReady
		}
		state.Drained++
		return false, store.save(ctx, fence, state, revision)
	}
	if err := store.verifyHeld(ctx, *state.Grant); err != nil {
		return false, err
	}
	// Retirement cannot release a reserved recovery grant. Thus verified
	// shards stay closed and drained while this exact global grant is held.
	if state.Verified < productNamespaceShardCount {
		if err := store.verifyShard(ctx, *state.Grant, int8(state.Verified)); err != nil {
			return false, err
		}
		state.Verified++
		return false, store.save(ctx, fence, state, revision)
	}
	if err := store.check(ctx, fence); err != nil {
		return false, err
	}
	return true, nil
}

type scyllaProductRegistrySourceBarrierStore struct{ store *scyllaDatastore }

func (s scyllaProductRegistrySourceBarrierStore) load(ctx context.Context) (productRegistrySourceBarrier, int64, error) {
	entry, err := s.store.readProductRegistryEntry(ctx, productRegistrySourceBarrierKey)
	if err != nil {
		return productRegistrySourceBarrier{}, 0, err
	}
	var state productRegistrySourceBarrier
	if entry.Tombstone || json.Unmarshal(entry.Payload, &state) != nil || validateProductRegistrySourceBarrier(state) != nil {
		return state, 0, datastore.ErrRepairRequired
	}
	return state, entry.Version, nil
}

func (s scyllaProductRegistrySourceBarrierStore) save(ctx context.Context, fence productRegistryFence, state productRegistrySourceBarrier, revision int64) error {
	if revision < 0 || revision == math.MaxInt64 || validateProductRegistrySourceBarrier(state) != nil {
		return datastore.ErrRepairRequired
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.store.recoverProductRegistry(ctx, fence, []productRegistryChange{{
		Expected: revision,
		Entry:    productRegistryEntry{Key: productRegistrySourceBarrierKey, Version: revision + 1, Payload: raw},
	}})
}

func (s scyllaProductRegistrySourceBarrierStore) plan(ctx context.Context, state productRegistrySourceBarrier) (productNamespaceLifecycleGrant, error) {
	generation, epoch, err := s.store.productNamespaceLifecycleGatePreimage(ctx)
	if err != nil {
		return productNamespaceLifecycleGrant{}, err
	}
	grant := productNamespaceLifecycleGrant{
		Generation: generation, Epoch: epoch + 1, NamespaceUID: state.Namespace, OperationID: state.Operation,
	}
	_, err = collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (struct{}, error) {
		if _, _, err := s.store.productCoverageRevision(ctx, int8(shard)); err != nil {
			return struct{}{}, err
		}
		var generation *gocql.UUID
		var revision, retired *int64
		var enabled *bool
		var gate productLifecycleShardGate
		err := s.store.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision,"+
				"lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
				productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", int8(shard),
		).WithContext(ctx).Consistency(gocql.Serial).
			Scan(&generation, &revision, &enabled, &retired, &gate.Generation, &gate.Epoch, &gate.Operation)
		if err != nil {
			return struct{}{}, err
		}
		_, err = productDirtyCoverageState(generation, revision, enabled, retired)
		if err != nil {
			return struct{}{}, err
		}
		_, err = planProductLifecycleShardGate(gate, grant, true)
		return struct{}{}, err
	})
	return grant, err
}

func (s scyllaProductRegistrySourceBarrierStore) acquire(ctx context.Context, grant productNamespaceLifecycleGrant) (bool, bool, error) {
	acquired, err := s.store.acquireProductNamespaceLifecycleGate(ctx, grant)
	if err != nil || acquired {
		return acquired, false, err
	}
	var generation *gocql.UUID
	var epoch *int64
	var namespace *gocql.UUID
	var operation *string
	err = s.store.session.Session.Query(
		"SELECT generation,epoch,namespace_uid,operation_id FROM "+productNamespaceLifecycleGateTable+" WHERE gate_id='global'",
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &epoch, &namespace, &operation)
	if err != nil {
		return false, false, err
	}
	if generation == nil || *generation != grant.Generation || epoch == nil || *epoch < 0 ||
		(namespace == nil) != (operation == nil) {
		return false, false, datastore.ErrRepairRequired
	}
	return false, *epoch >= grant.Epoch, nil
}

func (s scyllaProductRegistrySourceBarrierStore) stage(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	released, err := s.store.productNamespaceLifecycleGateReleased(ctx, grant)
	if err != nil || released {
		return errors.Join(datastore.ErrProjectionNotReady, err)
	}
	return s.store.stageProductNamespaceLifecycleShard(ctx, grant, shard, true)
}

func (s scyllaProductRegistrySourceBarrierStore) shardClosed(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	var gate productLifecycleShardGate
	err := s.store.session.Session.Query(
		"SELECT lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
			productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", shard,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&gate.Generation, &gate.Epoch, &gate.Operation)
	if err != nil {
		return err
	}
	if gate.Generation == nil || *gate.Generation != grant.Generation || gate.Epoch == nil || *gate.Epoch != grant.Epoch ||
		gate.Operation == nil || *gate.Operation != grant.OperationID {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s scyllaProductRegistrySourceBarrierStore) drain(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8) (bool, error) {
	return drainProductRegistrySourceShard(ctx,
		func(ctx context.Context) (bool, error) { return s.empty(ctx, grant, shard) },
		func(ctx context.Context) error {
			_, err := s.store.RecoverProductMutationIntents(ctx, 4)
			return err
		})
}

func drainProductRegistrySourceShard(ctx context.Context, empty func(context.Context) (bool, error), recoverIntents func(context.Context) error) (bool, error) {
	done, err := empty(ctx)
	if err != nil || done {
		return done, err
	}
	recoveryErr := recoverIntents(ctx)
	done, err = empty(ctx)
	if err != nil {
		return false, errors.Join(err, recoveryErr)
	}
	if done {
		if recoveryErr != nil && !productRegistryRecoveryRetryOnly(recoveryErr) {
			return false, recoveryErr
		}
		return true, nil
	}
	return false, recoveryErr
}

func (s scyllaProductRegistrySourceBarrierStore) empty(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8) (bool, error) {
	if err := s.shardClosed(ctx, grant, shard); err != nil {
		return false, err
	}
	var operation string
	err := s.store.session.Session.Query(
		"SELECT operation_id FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id > '' AND operation_id < '~' LIMIT 1", shard,
	).WithContext(ctx).Consistency(gocql.Quorum).Scan(&operation)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, gocql.ErrNotFound) {
		return false, err
	}
	return true, s.shardClosed(ctx, grant, shard)
}

func (s scyllaProductRegistrySourceBarrierStore) verifyHeld(ctx context.Context, grant productNamespaceLifecycleGrant) error {
	released, err := s.store.productNamespaceLifecycleGateReleased(ctx, grant)
	if err != nil || released {
		return errors.Join(datastore.ErrProjectionNotReady, err)
	}
	return nil
}

func (s scyllaProductRegistrySourceBarrierStore) verifyShard(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	empty, err := s.empty(ctx, grant, shard)
	if err != nil {
		return err
	}
	if !empty {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s scyllaProductRegistrySourceBarrierStore) check(ctx context.Context, fence productRegistryFence) error {
	applied, err := s.store.executeProductRegistryBatch(ctx, []productRegistryStatement{productRegistryGuardStatement(fence)})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) advanceProductRegistrySourceBarrier(ctx context.Context, fence productRegistryFence) (bool, error) {
	return advanceProductRegistrySourceBarrier(ctx, fence, scyllaProductRegistrySourceBarrierStore{store: s})
}
