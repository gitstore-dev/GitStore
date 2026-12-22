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

type productRegistryCleanupStore interface {
	fence(context.Context) (productRegistryFence, error)
	initialize(context.Context) error
	fenceImport(context.Context, productRegistryFence) error
	load(context.Context) (productRegistrySourceBarrier, int64, error)
	save(context.Context, productRegistryFence, productRegistrySourceBarrier, int64) error
	acquire(context.Context, productNamespaceLifecycleGrant) (bool, bool, error)
	confirmReleased(context.Context, productNamespaceLifecycleGrant) error
	closeShard(context.Context, productNamespaceLifecycleGrant, int8) error
	verifyClosed(context.Context, productNamespaceLifecycleGrant, bool) error
	release(context.Context, productNamespaceLifecycleGrant) error
}

// Old importers cannot take over CLEANING, and closing every shard at the persisted
// epoch fences staging CAS operations already in flight. This rolls back the
// shadow barrier only; source authority is unchanged and Product admission
// remains closed.
func advanceProductRegistryCleanup(ctx context.Context, store productRegistryCleanupStore) (bool, error) {
	fence, err := store.fence(ctx)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, store.initialize(ctx)
	}
	if err != nil {
		return false, err
	}
	if err := validateProductRegistryFence(fence); err != nil {
		return false, err
	}
	if fence.Phase == productRegistryRecovering {
		return false, store.fenceImport(ctx, fence)
	}
	if fence.Phase != productRegistryCleaning && fence.Phase != productRegistryActive {
		return false, datastore.ErrRepairRequired
	}
	state, revision, err := store.load(ctx)
	if errors.Is(err, datastore.ErrNotFound) {
		if fence.Phase == productRegistryActive {
			return false, datastore.ErrRepairRequired
		}
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if revision < 1 {
		return false, datastore.ErrRepairRequired
	}
	if !state.Cleanup && state.Closed != 0 {
		return false, datastore.ErrRepairRequired
	}
	if fence.Phase == productRegistryActive {
		id, err := gocql.ParseUUID(state.Operation)
		if err != nil || !isProductRegistryRecoveryOperation(id) ||
			state.Grant == nil || !state.Acquired || state.Staged != productNamespaceShardCount ||
			state.Drained != productNamespaceShardCount || state.Verified != productNamespaceShardCount {
			return false, datastore.ErrRepairRequired
		}
	}
	if !state.Cleanup {
		state.Cleanup = true
		if err := validateProductRegistrySourceBarrier(state); err != nil {
			return false, err
		}
		return false, store.save(ctx, fence, state, revision)
	}
	if validateProductRegistrySourceBarrier(state) != nil {
		return false, datastore.ErrRepairRequired
	}
	if state.Grant == nil {
		return true, nil
	}
	acquired, obsolete, err := store.acquire(ctx, *state.Grant)
	if err != nil {
		return false, err
	}
	if obsolete {
		if state.Acquired {
			if err := store.confirmReleased(ctx, *state.Grant); err != nil {
				return false, err
			}
			if state.Closed < productNamespaceShardCount {
				_, currentRevision, err := store.load(ctx)
				if err != nil {
					return false, err
				}
				if currentRevision != revision {
					return false, datastore.ErrConflict
				}
				return false, datastore.ErrRepairRequired
			}
			if state.Closed == productNamespaceShardCount {
				if err := store.verifyClosed(ctx, *state.Grant, true); err != nil {
					return false, err
				}
				state.Closed = productRegistryCleanupVerified
				return false, store.save(ctx, fence, state, revision)
			}
		}
		return true, nil
	}
	if !acquired {
		return false, datastore.ErrProjectionNotReady
	}
	if !state.Acquired {
		state.Acquired = true
		return false, store.save(ctx, fence, state, revision)
	}
	if state.Closed < productNamespaceShardCount {
		if err := store.closeShard(ctx, *state.Grant, int8(state.Closed)); err != nil {
			return false, err
		}
		state.Closed++
		return false, store.save(ctx, fence, state, revision)
	}
	if state.Closed == productNamespaceShardCount {
		// Closed shards cannot be restaged at this grant's epoch. Persist this
		// proof under the registry fence before the separately fenced release.
		if err := store.verifyClosed(ctx, *state.Grant, false); err != nil {
			if !productRegistryDriftErrorOnly(err, datastore.ErrRepairRequired) {
				return false, err
			}
			releasedErr := store.confirmReleased(ctx, *state.Grant)
			if errors.Is(releasedErr, datastore.ErrProjectionNotReady) {
				return false, err
			}
			if releasedErr != nil {
				return false, errors.Join(err, releasedErr)
			}
			if err := store.verifyClosed(ctx, *state.Grant, true); err != nil {
				return false, err
			}
		}
		state.Closed = productRegistryCleanupVerified
		return false, store.save(ctx, fence, state, revision)
	}
	if err := store.release(ctx, *state.Grant); err != nil {
		return false, err
	}
	return true, nil
}

type scyllaProductRegistryCleanupStore struct{ store *scyllaDatastore }

func (s scyllaProductRegistryCleanupStore) fence(ctx context.Context) (productRegistryFence, error) {
	return s.store.readProductRegistryFence(ctx)
}

func (s scyllaProductRegistryCleanupStore) initialize(ctx context.Context) error {
	applied, err := s.store.executeProductRegistryBatch(ctx, []productRegistryStatement{{
		CQL: "INSERT INTO " + productRegistryTable +
			" (registry_id,entry_kind,entry_key,fence_generation,fence_owner,fence_phase) VALUES (?,?,?,?,?,?) IF NOT EXISTS",
		Args: []any{productRegistryID, productRegistryGuardKind, "", int64(1), gocql.UUID{}, productRegistryCleaning},
	}})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s scyllaProductRegistryCleanupStore) fenceImport(ctx context.Context, old productRegistryFence) error {
	if old.Generation == math.MaxInt64 {
		return datastore.ErrRepairRequired
	}
	applied, err := s.store.executeProductRegistryBatch(ctx, []productRegistryStatement{{
		CQL: "UPDATE " + productRegistryTable + " SET fence_generation=?,fence_owner=?,fence_phase=? " +
			"WHERE registry_id=? AND entry_kind=? AND entry_key=? IF fence_generation=? AND fence_owner=? AND fence_phase=?",
		Args: []any{old.Generation + 1, gocql.UUID{}, productRegistryCleaning, productRegistryID,
			productRegistryGuardKind, "", old.Generation, old.Owner, old.Phase},
	}})
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s scyllaProductRegistryCleanupStore) load(ctx context.Context) (productRegistrySourceBarrier, int64, error) {
	entry, err := s.store.readProductRegistryEntry(ctx, productRegistrySourceBarrierKey)
	if err != nil {
		return productRegistrySourceBarrier{}, 0, err
	}
	var state productRegistrySourceBarrier
	if entry.Tombstone || json.Unmarshal(entry.Payload, &state) != nil {
		return state, 0, datastore.ErrRepairRequired
	}
	if !state.Cleanup && state.Closed != 0 {
		return state, 0, datastore.ErrRepairRequired
	}
	checked := state
	checked.Cleanup = true
	if validateProductRegistrySourceBarrier(checked) != nil {
		return state, 0, datastore.ErrRepairRequired
	}
	return state, entry.Version, nil
}

func (s scyllaProductRegistryCleanupStore) save(ctx context.Context, fence productRegistryFence, state productRegistrySourceBarrier, revision int64) error {
	if (fence.Phase != productRegistryCleaning && fence.Phase != productRegistryActive) ||
		revision < 1 || revision == math.MaxInt64 ||
		!state.Cleanup || validateProductRegistrySourceBarrier(state) != nil {
		return datastore.ErrRepairRequired
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return applyProductRegistryChanges(ctx, fence, []productRegistryChange{{
		Expected: revision,
		Entry:    productRegistryEntry{Key: productRegistrySourceBarrierKey, Version: revision + 1, Payload: raw},
	}}, s.store.executeProductRegistryBatch)
}

func (s scyllaProductRegistryCleanupStore) acquire(ctx context.Context, grant productNamespaceLifecycleGrant) (bool, bool, error) {
	return (scyllaProductRegistrySourceBarrierStore{store: s.store}).acquire(ctx, grant)
}

func (s scyllaProductRegistryCleanupStore) confirmReleased(ctx context.Context, grant productNamespaceLifecycleGrant) error {
	released, err := s.store.productNamespaceLifecycleGateReleased(ctx, grant)
	if err != nil {
		return err
	}
	if !released {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s scyllaProductRegistryCleanupStore) closeShard(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8) error {
	return s.store.stageProductNamespaceLifecycleShard(ctx, grant, shard, false)
}

func (s scyllaProductRegistryCleanupStore) verifyClosed(ctx context.Context, grant productNamespaceLifecycleGrant, allowNewer bool) error {
	return verifyProductRegistryCleanupShards(ctx, grant, allowNewer, s.readShard)
}

func (s scyllaProductRegistryCleanupStore) release(ctx context.Context, grant productNamespaceLifecycleGrant) error {
	applied, err := s.store.session.Query("UPDATE "+productNamespaceLifecycleGateTable+
		" SET namespace_uid=null,operation_id=null WHERE gate_id='global' "+
		"IF generation=? AND epoch=? AND namespace_uid=? AND operation_id=?", nil).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(grant.Generation, grant.Epoch, grant.NamespaceUID, grant.OperationID).ExecCASRelease()
	if err == nil && applied {
		return nil
	}
	released, readErr := s.store.productNamespaceLifecycleGateReleased(ctx, grant)
	if readErr == nil && released {
		return nil
	}
	return errors.Join(datastore.ErrConflict, err, readErr)
}

func (s scyllaProductRegistryCleanupStore) readShard(ctx context.Context, shard int) (productLifecycleShardGate, error) {
	var gate productLifecycleShardGate
	err := s.store.session.Session.Query(
		"SELECT lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
			productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", int8(shard),
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&gate.Generation, &gate.Epoch, &gate.Operation)
	if errors.Is(err, gocql.ErrNotFound) {
		return gate, datastore.ErrRepairRequired
	}
	return gate, err
}

func verifyProductRegistryCleanupShards(ctx context.Context, grant productNamespaceLifecycleGrant, allowNewer bool,
	read func(context.Context, int) (productLifecycleShardGate, error),
) error {
	if validateProductNamespaceLifecycleGrant(grant) != nil || read == nil {
		return datastore.ErrRepairRequired
	}
	_, err := collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (struct{}, error) {
		gate, err := read(ctx, shard)
		if err != nil {
			return struct{}{}, err
		}
		if gate.Generation == nil || *gate.Generation != grant.Generation || gate.Epoch == nil ||
			*gate.Epoch < grant.Epoch || gate.Operation == nil {
			return struct{}{}, datastore.ErrRepairRequired
		}
		if *gate.Epoch == grant.Epoch {
			if *gate.Operation != "" {
				return struct{}{}, datastore.ErrRepairRequired
			}
		} else {
			if !allowNewer {
				return struct{}{}, datastore.ErrRepairRequired
			}
			if err := productLifecycleShardGateIdle(gate); err != nil && !errors.Is(err, datastore.ErrProjectionNotReady) {
				return struct{}{}, err
			}
		}
		return struct{}{}, nil
	})
	return err
}
