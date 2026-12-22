// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"math"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const productNamespaceCoveragePrefix = "!namespace/"

func parseProductNamespaceCoverageBlockerKey(key string) (gocql.UUID, string, bool, error) {
	if !strings.HasPrefix(key, "!") {
		return gocql.UUID{}, "", false, nil
	}
	if !strings.HasPrefix(key, productNamespaceCoveragePrefix) {
		return gocql.UUID{}, "", true, datastore.ErrRepairRequired
	}
	parts := strings.Split(strings.TrimPrefix(key, productNamespaceCoveragePrefix), "/")
	if len(parts) != 2 {
		return gocql.UUID{}, "", true, datastore.ErrRepairRequired
	}
	namespace, err := gocql.ParseUUID(parts[0])
	if err != nil || namespace == (gocql.UUID{}) || namespace.String() != parts[0] {
		return gocql.UUID{}, "", true, datastore.ErrRepairRequired
	}
	operation, err := gocql.ParseUUID(parts[1])
	if err != nil || operation == (gocql.UUID{}) || operation.String() != parts[1] {
		return gocql.UUID{}, "", true, datastore.ErrRepairRequired
	}
	return namespace, parts[1], true, nil
}

type productNamespaceCoverageBlocker struct {
	NamespaceUID    gocql.UUID                      `db:"namespace_uid"`
	OperationID     string                          `db:"-"`
	OwnerToken      string                          `db:"lease_owner"`
	LeaseEpoch      int64                           `db:"lease_epoch"`
	Shard           int8                            `db:"product_shard"`
	FenceGeneration int64                           `db:"authority_fence_generation"`
	Operation       string                          `db:"operation"`
	Phase           string                          `db:"phase"`
	Gate            *productNamespaceLifecycleGrant `db:"-"`
}

func (b productNamespaceCoverageBlocker) key() (string, error) {
	operation, operationErr := gocql.ParseUUID(b.OperationID)
	owner, ownerErr := gocql.ParseUUID(b.OwnerToken)
	if b.NamespaceUID == (gocql.UUID{}) || operationErr != nil || operation == (gocql.UUID{}) ||
		operation.String() != b.OperationID || ownerErr != nil || owner == (gocql.UUID{}) ||
		owner.String() != b.OwnerToken || b.LeaseEpoch < 1 ||
		b.Shard < 0 || int(b.Shard) >= productNamespaceShardCount ||
		b.FenceGeneration < 1 || b.FenceGeneration == math.MaxInt64 {
		return "", datastore.ErrInvalidArgument
	}
	return productNamespaceCoveragePrefix + b.NamespaceUID.String() + "/" + b.OperationID, nil
}

func (b productNamespaceCoverageBlocker) matches(other productNamespaceCoverageBlocker) error {
	if b.NamespaceUID != other.NamespaceUID || b.OperationID != other.OperationID ||
		b.OwnerToken != other.OwnerToken || b.LeaseEpoch != other.LeaseEpoch ||
		b.Shard != other.Shard || b.FenceGeneration != other.FenceGeneration {
		return datastore.ErrConflict
	}
	return nil
}

func validateNamespaceCoverageTakeover(previous, next productNamespaceCoverageBlocker) error {
	if _, err := previous.key(); err != nil {
		return err
	}
	if _, err := next.key(); err != nil {
		return err
	}
	if previous.NamespaceUID != next.NamespaceUID || previous.OperationID != next.OperationID ||
		previous.Shard != next.Shard || previous.FenceGeneration != next.FenceGeneration ||
		previous.OwnerToken == next.OwnerToken || next.LeaseEpoch <= previous.LeaseEpoch {
		return datastore.ErrConflict
	}
	return nil
}

func validateNamespaceCoverageGrantAdvance(previous, next productNamespaceCoverageBlocker) error {
	if _, err := previous.key(); err != nil {
		return err
	}
	if _, err := next.key(); err != nil {
		return err
	}
	if previous.NamespaceUID != next.NamespaceUID || previous.OperationID != next.OperationID ||
		previous.Shard != next.Shard || previous.OwnerToken != next.OwnerToken ||
		previous.LeaseEpoch != next.LeaseEpoch || next.FenceGeneration != previous.FenceGeneration+1 {
		return datastore.ErrConflict
	}
	return nil
}

func validateProductNamespaceBlockerGate(blocker productNamespaceCoverageBlocker, gate productLifecycleShardGate) error {
	if blocker.Gate == nil {
		return productLifecycleShardGateIdle(gate)
	}
	grant := *blocker.Gate
	operation, err := gocql.ParseUUID(grant.OperationID)
	if err != nil || isProductRegistryRecoveryOperation(operation) ||
		validateProductNamespaceLifecycleGrant(grant) != nil || grant.NamespaceUID != blocker.NamespaceUID ||
		grant.OperationID != blocker.OperationID || gate.Generation == nil || *gate.Generation != grant.Generation ||
		gate.Epoch == nil || *gate.Epoch != grant.Epoch || gate.Operation == nil || *gate.Operation != grant.OperationID {
		return datastore.ErrConflict
	}
	return nil
}

// A blocker belongs to the stable retirement operation, not a particular
// worker lease. After takeover an older owner's blocker still blocks coverage.
func (s *scyllaDatastore) ensureProductNamespaceCoverageBlocker(
	ctx context.Context, lease *namespaceRetirementLease, shard int8, generation int64,
) error {
	blocker := productNamespaceCoverageBlocker{
		NamespaceUID: mustParseUUID(lease.operation.NamespaceUID), OperationID: lease.operation.ID,
		OwnerToken: lease.operation.Token, LeaseEpoch: lease.operation.Epoch,
		Shard: shard, FenceGeneration: generation,
		Gate: lease.operation.LifecycleGate,
	}
	applied, err := s.insertProductNamespaceCoverageBlocker(ctx, blocker)
	if err == nil && applied {
		return nil
	}
	if err != nil && !errors.Is(err, datastore.ErrConflict) {
		return err
	}
	key, keyErr := blocker.key()
	if keyErr != nil {
		return keyErr
	}
	var current productNamespaceCoverageBlocker
	err = s.session.Query(
		"SELECT namespace_uid,product_shard,authority_fence_generation,operation,phase,lease_epoch,lease_owner "+
			"FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?", nil,
	).WithContext(ctx).Consistency(gocql.Serial).Bind(shard, key).GetRelease(&current)
	if err != nil {
		return err
	}
	current.OperationID = lease.operation.ID
	if _, err := current.key(); err != nil || current.NamespaceUID != blocker.NamespaceUID ||
		current.Shard != shard || current.Operation != "namespace-lifecycle" || current.Phase != "PREPARED" {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) ensureAllProductNamespaceCoverageBlockers(ctx context.Context, lease *namespaceRetirementLease) error {
	uid := mustParseUUID(lease.operation.NamespaceUID)
	start := lease.operation.LifecycleBlockers
	for shard := start; shard < productNamespaceShardCount; shard++ {
		if err := s.requireNamespaceRetirementLease(ctx); err != nil {
			return err
		}
		_, generation, _, err := s.readProductNamespaceShardFence(ctx, uid, int8(shard))
		if err != nil {
			return err
		}
		if err := s.ensureProductNamespaceCoverageBlocker(ctx, lease, int8(shard), generation); err != nil {
			return err
		}
		if (shard+1)%productNamespaceLifecycleBatchSize == 0 || shard+1 == productNamespaceShardCount {
			next := lease.operation
			next.LifecycleBlockers = shard + 1
			if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
				return err
			}
			if err := s.mutations.injector.Inject("namespace-lifecycle-blocker-checkpoint", failureAfter); err != nil {
				return err
			}
		}
	}
	return nil
}

// The caller must first prove the previous shard grant has been fenced and
// persist the next grant under the current Namespace retirement owner.
//
//lint:ignore U1000 exercised by Scylla-tagged coverage grant integration tests
func (s *scyllaDatastore) advanceProductNamespaceCoverageGrant(
	ctx context.Context, previous, next productNamespaceCoverageBlocker,
) (bool, error) {
	if err := validateNamespaceCoverageGrantAdvance(previous, next); err != nil {
		return false, err
	}
	key, _ := previous.key()
	return s.session.Query(
		"UPDATE "+productMutationIntentTable+" SET authority_fence_generation=? "+
			"WHERE queue_shard=? AND operation_id=? IF namespace_uid=? AND product_shard=? "+
			"AND authority_fence_generation=? AND operation='namespace-lifecycle' "+
			"AND phase='PREPARED' AND lease_owner=? AND lease_epoch=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(next.FenceGeneration, previous.Shard, key, previous.NamespaceUID,
			previous.Shard, previous.FenceGeneration, previous.OwnerToken, previous.LeaseEpoch).ExecCASRelease()
}

// A takeover changes only the owner and epoch, not the captured shard grant.
//
//lint:ignore U1000 exercised by Scylla-tagged coverage takeover integration tests
func (s *scyllaDatastore) takeoverProductNamespaceCoverageBlocker(
	ctx context.Context, previous, next productNamespaceCoverageBlocker,
) (bool, error) {
	if err := validateNamespaceCoverageTakeover(previous, next); err != nil {
		return false, err
	}
	key, _ := previous.key()
	return s.session.Query(
		"UPDATE "+productMutationIntentTable+" SET lease_owner=?,lease_epoch=? "+
			"WHERE queue_shard=? AND operation_id=? IF namespace_uid=? AND product_shard=? "+
			"AND authority_fence_generation=? AND operation='namespace-lifecycle' "+
			"AND phase='PREPARED' AND lease_owner=? AND lease_epoch=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(next.OwnerToken, next.LeaseEpoch, previous.Shard, key, previous.NamespaceUID,
			previous.Shard, previous.FenceGeneration, previous.OwnerToken, previous.LeaseEpoch).ExecCASRelease()
}

// insertProductNamespaceCoverageBlocker publishes the initial frozen grant
// and invalidates the queue shard's previous coverage atomically. Callers must
// freeze the complete operation before insertion and may not execute lifecycle
// CAS operations until all 64 blockers are durable. Later grants require the
// durable owner protocol described by advanceProductNamespaceCoverageGrant.
func (s *scyllaDatastore) insertProductNamespaceCoverageBlocker(ctx context.Context, blocker productNamespaceCoverageBlocker) (bool, error) {
	key, err := blocker.key()
	if err != nil {
		return false, err
	}
	for range productCoverageCASAttempts {
		_, _, err := s.productCoverageRevision(ctx, blocker.Shard)
		if err != nil {
			return false, err
		}
		var generation *gocql.UUID
		var revision *int64
		var enabled *bool
		var retired *int64
		var gate productLifecycleShardGate
		err = s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision,"+
				"lifecycle_gate_generation,lifecycle_gate_epoch,lifecycle_gate_operation FROM "+
				productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", blocker.Shard,
		).WithContext(ctx).Consistency(gocql.Serial).
			Scan(&generation, &revision, &enabled, &retired, &gate.Generation, &gate.Epoch, &gate.Operation)
		if err != nil {
			return false, err
		}
		_, err = productDirtyCoverageState(generation, revision, enabled, retired)
		if err != nil {
			return false, err
		}
		if blocker.Gate == nil {
			return false, datastore.ErrProjectionNotReady
		}
		// Registry import owns its staged gate exclusively: unlike a Namespace
		// retirement, it must never admit a new blocker after observing empty.
		if err := validateProductNamespaceBlockerGate(blocker, gate); err != nil {
			return false, err
		}
		batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.SetConsistency(gocql.Quorum)
		batch.SerialConsistency(gocql.Serial)
		batch.Query("UPDATE "+productMutationIntentTable+
			" SET coverage_revision=? WHERE queue_shard=? AND operation_id='' "+
			"IF coverage_generation=? AND coverage_revision=? AND dirty_enabled=? AND dirty_retired_revision=? "+
			"AND lifecycle_gate_generation=? AND lifecycle_gate_epoch=? AND lifecycle_gate_operation=?",
			*revision+1, blocker.Shard, *generation, *revision, enabled, retired,
			gate.Generation, gate.Epoch, gate.Operation)
		batch.Query("INSERT INTO "+productMutationIntentTable+
			" (queue_shard,operation_id,namespace_uid,product_shard,authority_fence_generation,operation,phase,lease_epoch,lease_owner,coverage_generation,coverage_revision) "+
			"VALUES (?,?,?,?,?,'namespace-lifecycle','PREPARED',?,?,?,?) IF NOT EXISTS",
			blocker.Shard, key, blocker.NamespaceUID, blocker.Shard,
			blocker.FenceGeneration, blocker.LeaseEpoch, blocker.OwnerToken, *generation, *revision+1)
		applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		if err != nil || applied {
			return applied, err
		}
		var current productNamespaceCoverageBlocker
		err = s.session.Query(
			"SELECT namespace_uid,product_shard,authority_fence_generation,operation,phase,lease_epoch,lease_owner "+
				"FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?", nil,
		).WithContext(ctx).Consistency(gocql.Serial).Bind(blocker.Shard, key).GetRelease(&current)
		if errors.Is(err, gocql.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		current.OperationID = blocker.OperationID
		if current.Operation != "namespace-lifecycle" || current.Phase != "PREPARED" {
			return false, datastore.ErrRepairRequired
		}
		if err := blocker.matches(current); err != nil {
			return false, err
		}
		return true, nil
	}
	return false, datastore.ErrConflict
}
