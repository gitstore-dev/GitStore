// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"math"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const productNamespaceLifecycleGateTable = "product_namespace_lifecycle_gate_by_id"
const productNamespaceLifecycleBatchSize = 1

type productNamespaceLifecycleGateContextKey struct{}

type productNamespaceLifecycleGrant struct {
	Generation   gocql.UUID `json:"generation"`
	Epoch        int64      `json:"epoch"`
	NamespaceUID gocql.UUID `json:"namespace_uid"`
	OperationID  string     `json:"operation_id"`
}

type productLifecycleShardGate struct {
	Generation *gocql.UUID
	Epoch      *int64
	Operation  *string
}

func productLifecycleShardGateIdle(gate productLifecycleShardGate) error {
	if gate.Generation == nil && gate.Epoch == nil && gate.Operation == nil {
		return nil
	}
	if gate.Generation == nil || *gate.Generation == (gocql.UUID{}) ||
		gate.Epoch == nil || *gate.Epoch < 1 || gate.Operation == nil {
		return datastore.ErrRepairRequired
	}
	if *gate.Operation != "" {
		id, err := gocql.ParseUUID(*gate.Operation)
		if err != nil || id == (gocql.UUID{}) || id.String() != *gate.Operation {
			return datastore.ErrRepairRequired
		}
		return datastore.ErrProjectionNotReady
	}
	return nil
}

// Retirement closes every shard before releasing the singleton owner. A
// publication CAS rechecks this exact shard generation, epoch and operation,
// so an owner observed here cannot be replaced without invalidating the CAS.
func productLifecycleShardGateAdmission(
	ctx context.Context, gate productLifecycleShardGate, namespaceUID gocql.UUID,
	readOwner func(context.Context) (productNamespaceLifecycleGrant, error),
) error {
	if namespaceUID == (gocql.UUID{}) {
		return datastore.ErrInvalidArgument
	}
	err := productLifecycleShardGateIdle(gate)
	if !errors.Is(err, datastore.ErrProjectionNotReady) {
		return err
	}
	operation, err := gocql.ParseUUID(*gate.Operation)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	if isProductRegistryRecoveryOperation(operation) {
		return datastore.ErrProjectionNotReady
	}
	owner, err := readOwner(ctx)
	if err != nil {
		return err
	}
	if validateProductNamespaceLifecycleGrant(owner) != nil ||
		owner.Generation != *gate.Generation || owner.Epoch != *gate.Epoch ||
		owner.OperationID != *gate.Operation || owner.NamespaceUID == namespaceUID {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) readProductNamespaceLifecycleGateOwner(ctx context.Context) (productNamespaceLifecycleGrant, error) {
	var generation *gocql.UUID
	var epoch *int64
	var namespace *gocql.UUID
	var operation *string
	err := s.session.Session.Query("SELECT generation,epoch,namespace_uid,operation_id FROM "+
		productNamespaceLifecycleGateTable+" WHERE gate_id='global'").
		WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &epoch, &namespace, &operation)
	if err != nil {
		return productNamespaceLifecycleGrant{}, err
	}
	if generation == nil || epoch == nil || namespace == nil || operation == nil {
		return productNamespaceLifecycleGrant{}, datastore.ErrProjectionNotReady
	}
	return productNamespaceLifecycleGrant{
		Generation: *generation, Epoch: *epoch, NamespaceUID: *namespace, OperationID: *operation,
	}, nil
}

func validateProductNamespaceLifecycleGrant(grant productNamespaceLifecycleGrant) error {
	id, err := gocql.ParseUUID(grant.OperationID)
	if grant.Generation == (gocql.UUID{}) || grant.Epoch < 1 ||
		grant.NamespaceUID == (gocql.UUID{}) || err != nil || id == (gocql.UUID{}) || id.String() != grant.OperationID {
		return datastore.ErrRepairRequired
	}
	return nil
}

// A closed shard retains the epoch. This is the permanent fence against an
// old worker whose first staging CAS was delayed past global gate release.
func planProductLifecycleShardGate(current productLifecycleShardGate, grant productNamespaceLifecycleGrant, stage bool) (bool, error) {
	if err := validateProductNamespaceLifecycleGrant(grant); err != nil {
		return false, err
	}
	if current.Generation == nil || current.Epoch == nil || current.Operation == nil {
		if current.Generation != nil || current.Epoch != nil || current.Operation != nil {
			return false, datastore.ErrRepairRequired
		}
		return true, nil
	}
	if *current.Generation != grant.Generation || *current.Epoch < 1 || *current.Epoch > grant.Epoch {
		return false, datastore.ErrProjectionNotReady
	}
	if *current.Epoch == grant.Epoch {
		if *current.Operation == grant.OperationID {
			return !stage, nil
		}
		if *current.Operation == "" {
			if stage {
				return false, datastore.ErrConflict
			}
			return false, nil
		}
		return false, datastore.ErrRepairRequired
	}
	if *current.Operation != "" {
		return false, datastore.ErrProjectionNotReady
	}
	return true, nil
}

// The returned generation and epoch are an acquisition preimage. Callers
// must persist it in the Namespace operation before attempting the CAS.
func (s *scyllaDatastore) productNamespaceLifecycleGatePreimage(ctx context.Context) (gocql.UUID, int64, error) {
	for range productCoverageCASAttempts {
		var generation *gocql.UUID
		var epoch *int64
		var namespace *gocql.UUID
		var operation *string
		err := s.session.Session.Query(
			"SELECT generation,epoch,namespace_uid,operation_id FROM "+productNamespaceLifecycleGateTable+" WHERE gate_id='global'",
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &epoch, &namespace, &operation)
		if errors.Is(err, gocql.ErrNotFound) {
			id, idErr := gocql.RandomUUID()
			if idErr != nil {
				return gocql.UUID{}, 0, idErr
			}
			_, err = s.session.Query("INSERT INTO "+productNamespaceLifecycleGateTable+
				" (gate_id,generation,epoch) VALUES ('global',?,0) IF NOT EXISTS", nil).
				WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(id).ExecCASRelease()
			if err != nil {
				return gocql.UUID{}, 0, err
			}
			continue
		}
		if err != nil {
			return gocql.UUID{}, 0, err
		}
		if generation == nil || *generation == (gocql.UUID{}) || epoch == nil || *epoch < 0 || *epoch == math.MaxInt64 ||
			(namespace == nil) != (operation == nil) {
			return gocql.UUID{}, 0, datastore.ErrRepairRequired
		}
		if namespace != nil {
			return gocql.UUID{}, 0, datastore.ErrProjectionNotReady
		}
		return *generation, *epoch, nil
	}
	return gocql.UUID{}, 0, datastore.ErrConflict
}

func (s *scyllaDatastore) acquireProductNamespaceLifecycleGate(ctx context.Context, grant productNamespaceLifecycleGrant) (bool, error) {
	if err := validateProductNamespaceLifecycleGrant(grant); err != nil {
		return false, err
	}
	if err := s.mutations.injector.Inject("namespace-lifecycle-gate-acquire", failureBefore); err != nil {
		return false, err
	}
	applied, err := s.session.Query("UPDATE "+productNamespaceLifecycleGateTable+
		" SET epoch=?,namespace_uid=?,operation_id=? WHERE gate_id='global' "+
		"IF generation=? AND epoch=? AND namespace_uid=null AND operation_id=null", nil).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(grant.Epoch, grant.NamespaceUID, grant.OperationID, grant.Generation, grant.Epoch-1).ExecCASRelease()
	if err == nil && applied {
		return true, nil
	}
	var generation *gocql.UUID
	var epoch *int64
	var namespace *gocql.UUID
	var operation *string
	readErr := s.session.Session.Query("SELECT generation,epoch,namespace_uid,operation_id FROM "+
		productNamespaceLifecycleGateTable+" WHERE gate_id='global'").
		WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &epoch, &namespace, &operation)
	if readErr == nil && generation != nil && *generation == grant.Generation &&
		epoch != nil && *epoch == grant.Epoch && namespace != nil && *namespace == grant.NamespaceUID &&
		operation != nil && *operation == grant.OperationID {
		return true, nil
	}
	return false, errors.Join(err, readErr)
}

func (s *scyllaDatastore) ensureProductNamespaceLifecycleGate(ctx context.Context, lease *namespaceRetirementLease) error {
	if lease == nil {
		return datastore.ErrRepairRequired
	}
	ctx = context.WithValue(ctx, namespaceRetirementContextKey{}, lease)
	for range productCoverageCASAttempts {
		if err := s.requireNamespaceRetirementLease(ctx); err != nil {
			return err
		}
		if lease.operation.LifecycleGate != nil {
			applied, err := s.acquireProductNamespaceLifecycleGate(ctx, *lease.operation.LifecycleGate)
			if err != nil {
				return err
			}
			if applied {
				if err := s.checkProductNamespaceLifecycleCapacity(ctx, lease); err != nil {
					return err
				}
				for lease.operation.LifecycleStage < productNamespaceShardCount {
					end := min(lease.operation.LifecycleStage+productNamespaceLifecycleBatchSize, productNamespaceShardCount)
					for shard := lease.operation.LifecycleStage; shard < end; shard++ {
						if err := s.requireNamespaceRetirementLease(ctx); err != nil {
							return err
						}
						if err := s.stageProductNamespaceLifecycleShard(ctx, *lease.operation.LifecycleGate, int8(shard), true); err != nil {
							return err
						}
					}
					next := lease.operation
					next.LifecycleStage = end
					if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
						return err
					}
					if err := s.mutations.injector.Inject("namespace-lifecycle-stage-checkpoint", failureAfter); err != nil {
						return err
					}
				}
				return nil
			}
			if lease.operation.LifecycleCapacity != 0 || lease.operation.LifecycleStage != 0 {
				return datastore.ErrRepairRequired
			}
		}
		generation, epoch, err := s.productNamespaceLifecycleGatePreimage(ctx)
		if err != nil {
			return err
		}
		grant := productNamespaceLifecycleGrant{
			Generation: generation, Epoch: epoch + 1,
			NamespaceUID: mustParseUUID(lease.operation.NamespaceUID), OperationID: lease.operation.ID,
		}
		nextOperation := lease.operation
		nextOperation.LifecycleGate = &grant
		next, err := s.changeNamespaceRetirementOwner(ctx, namespaceCatalogFence{
			Epoch: lease.operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
		}, nextOperation, 1)
		if err != nil {
			return err
		}
		*lease = *next
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) checkProductNamespaceLifecycleCapacity(ctx context.Context, lease *namespaceRetirementLease) error {
	for lease.operation.LifecycleCapacity < productNamespaceShardCount {
		index := lease.operation.LifecycleCapacity
		shard := int8(index)
		if err := s.requireNamespaceRetirementLease(ctx); err != nil {
			return err
		}
		if _, _, err := s.productCoverageRevision(ctx, shard); err != nil {
			return err
		}
		var generation *gocql.UUID
		var revision *int64
		var enabled *bool
		var retired *int64
		var gate productLifecycleShardGate
		err := s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision,"+
				"lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
				productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", shard,
		).WithContext(ctx).Consistency(gocql.Serial).
			Scan(&generation, &revision, &enabled, &retired, &gate.Generation, &gate.Epoch, &gate.Operation)
		if err != nil {
			return err
		}
		_, err = productDirtyCoverageState(generation, revision, enabled, retired)
		if err != nil {
			return err
		}
		_, err = planProductLifecycleShardGate(gate, *lease.operation.LifecycleGate, true)
		if err != nil {
			return err
		}
		next := lease.operation
		next.LifecycleCapacity = index + 1
		if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("namespace-lifecycle-capacity-checkpoint", failureAfter); err != nil {
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) stageProductNamespaceLifecycleShard(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8, stage bool) error {
	if shard < 0 || int(shard) >= productNamespaceShardCount {
		return datastore.ErrInvalidArgument
	}
	for range productCoverageCASAttempts {
		_, _, err := s.productCoverageRevision(ctx, shard)
		if err != nil {
			return err
		}
		var generation *gocql.UUID
		var revision *int64
		var enabled *bool
		var retired *int64
		var gate productLifecycleShardGate
		err = s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision,"+
				"lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
				productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", shard,
		).WithContext(ctx).Consistency(gocql.Serial).
			Scan(&generation, &revision, &enabled, &retired, &gate.Generation, &gate.Epoch, &gate.Operation)
		if err != nil {
			return err
		}
		_, err = productDirtyCoverageState(generation, revision, enabled, retired)
		if err != nil {
			return err
		}
		change, err := planProductLifecycleShardGate(gate, grant, stage)
		if err != nil || !change {
			return err
		}
		if *revision == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		nextRevision := *revision + 1
		operation := ""
		if stage {
			operation = grant.OperationID
			if err := s.mutations.injector.Inject("namespace-lifecycle-gate-stage", failureBefore); err != nil {
				return err
			}
		}
		batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.SetConsistency(gocql.Quorum)
		batch.SerialConsistency(gocql.Serial)
		batch.Query("UPDATE "+productMutationIntentTable+
			" SET coverage_revision=?,lifecycle_gate_generation=?,lifecycle_gate_epoch=?,lifecycle_gate_operation=? "+
			"WHERE queue_shard=? AND operation_id='' IF coverage_generation=? AND coverage_revision=? "+
			"AND dirty_enabled=? AND dirty_retired_revision=? AND lifecycle_gate_generation=? AND lifecycle_gate_epoch=? AND lifecycle_gate_operation=?",
			nextRevision, grant.Generation, grant.Epoch, operation, shard, *generation, *revision,
			enabled, retired, gate.Generation, gate.Epoch, gate.Operation)
		applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) closeProductNamespaceLifecycleGateOwned(ctx context.Context, grant productNamespaceLifecycleGrant, lease *namespaceRetirementLease) error {
	if err := validateProductNamespaceLifecycleGrant(grant); err != nil {
		return err
	}
	operation, err := gocql.ParseUUID(grant.OperationID)
	if err != nil || isProductRegistryRecoveryOperation(operation) {
		return datastore.ErrRepairRequired
	}
	closed, err := s.namespaceRetirementClosed(ctx, grant.NamespaceUID, grant.OperationID)
	if err != nil {
		return err
	}
	if !closed {
		return datastore.ErrProjectionNotReady
	}
	released, err := s.productNamespaceLifecycleGateReleased(ctx, grant)
	if err != nil || released {
		return err
	}
	if lease == nil {
		_, err = collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (struct{}, error) {
			return struct{}{}, s.stageProductNamespaceLifecycleShard(ctx, grant, int8(shard), false)
		})
	} else {
		for lease.operation.LifecycleClose < productNamespaceShardCount {
			end := min(lease.operation.LifecycleClose+productNamespaceLifecycleBatchSize, productNamespaceShardCount)
			for shard := lease.operation.LifecycleClose; shard < end; shard++ {
				if err = s.stageProductNamespaceLifecycleShard(ctx, grant, int8(shard), false); err != nil {
					break
				}
			}
			if err != nil {
				break
			}
			next := lease.operation
			next.LifecycleClose = end
			if err = s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
				break
			}
			if err = s.mutations.injector.Inject("namespace-lifecycle-close-checkpoint", failureAfter); err != nil {
				break
			}
		}
	}
	if err != nil {
		if released, readErr := s.productNamespaceLifecycleGateReleased(ctx, grant); readErr == nil && released {
			return nil
		}
		return err
	}
	applied, err := s.session.Query("UPDATE "+productNamespaceLifecycleGateTable+
		" SET namespace_uid=null,operation_id=null WHERE gate_id='global' "+
		"IF generation=? AND epoch=? AND namespace_uid=? AND operation_id=?", nil).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(grant.Generation, grant.Epoch, grant.NamespaceUID, grant.OperationID).ExecCASRelease()
	if err == nil && applied {
		return nil
	}
	released, readErr := s.productNamespaceLifecycleGateReleased(ctx, grant)
	if readErr == nil && released {
		return nil
	}
	return errors.Join(datastore.ErrConflict, err, readErr)
}

func (s *scyllaDatastore) productNamespaceLifecycleGateReleased(ctx context.Context, grant productNamespaceLifecycleGrant) (bool, error) {
	var generation *gocql.UUID
	var epoch *int64
	var namespace *gocql.UUID
	var operation *string
	err := s.session.Session.Query("SELECT generation,epoch,namespace_uid,operation_id FROM "+
		productNamespaceLifecycleGateTable+" WHERE gate_id='global'").
		WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &epoch, &namespace, &operation)
	if err != nil {
		return false, err
	}
	if generation == nil || *generation != grant.Generation || epoch == nil || *epoch < 0 ||
		(namespace == nil) != (operation == nil) {
		return false, datastore.ErrRepairRequired
	}
	// A later epoch is possible only after every shard of this epoch was
	// fenced and the singleton was released, even if its owner has changed.
	if *epoch > grant.Epoch || (*epoch == grant.Epoch && namespace == nil) {
		return true, nil
	}
	if *epoch == grant.Epoch && *namespace == grant.NamespaceUID && *operation == grant.OperationID {
		return false, nil
	}
	return false, datastore.ErrProjectionNotReady
}
