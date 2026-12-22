// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func productAuthorityInsertArgs(row *productRow) []any {
	return []any{
		row.NamespaceUID, productNamespaceShard(row.UID.String()), row.Namespace, row.CreationTimestamp, row.UID,
		row.Name, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
		row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations,
		row.OwnerReferences, row.Finalizers, row.DeletionTimestamp, row.RepositoryID,
		row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, row.Status, row.MutationOperationID, row.TranslationSourceIdentity, row.TranslationRetired,
	}
}

// The intent freezes its grant before publication; recovery advances the
// partition generation so even a delayed first acquisition cannot succeed.
func (s *scyllaDatastore) reserveProductAuthorityFence(ctx context.Context, row *productRow, operationID string) error {
	if row == nil || row.NamespaceUID == (gocql.UUID{}) || operationID == "" {
		return datastore.ErrInvalidArgument
	}
	row.Shard = productNamespaceShard(row.UID.String())
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok || intent.LeaseOwner != nil || intent.OperationID != operationID ||
		intent.NamespaceUID != row.NamespaceUID || intent.ProductUID != row.UID || intent.ProductShard != row.Shard {
		return datastore.ErrProjectionNotReady
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.AuthorityGrant == nil || *payload.AuthorityGrant < 1 || *payload.AuthorityGrant == math.MaxInt64 {
		return datastore.ErrProjectionNotReady
	}
	generation := *payload.AuthorityGrant
	if row.FenceGeneration != 0 {
		if row.FenceGeneration == generation+1 && row.MutationOperationID == operationID {
			return nil
		}
		return datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("reserve-product-authority", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Query(
		"UPDATE products_by_namespace_uid_shard SET fence_generation=?,lifecycle_operation_id=?,product_worker_lease_owner=null "+
			"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? "+
			"AND lifecycle_operation_id=''", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(generation+1, operationID, row.NamespaceUID, row.Shard, generation).ExecCASRelease()
	if err != nil {
		return productRecoveryUnavailable("acquire Product authority fence", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	row.FenceGeneration, row.MutationOperationID = generation+1, operationID
	return nil
}

func (s *scyllaDatastore) executeProductAuthorityCAS(ctx context.Context, row *productRow, statement string, args []any) (bool, error) {
	if row == nil || row.NamespaceUID == (gocql.UUID{}) || row.FenceGeneration < 1 || row.MutationOperationID == "" {
		return false, datastore.ErrProjectionNotReady
	}
	batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.SetConsistency(gocql.Quorum)
	batch.SerialConsistency(gocql.Serial)
	batch.Query("UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id=? "+
		"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=?",
		row.MutationOperationID, row.NamespaceUID, productNamespaceShard(row.UID.String()), row.FenceGeneration, row.MutationOperationID)
	batch.Query(statement, args...)
	applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]interface{}{})
	if iter != nil {
		err = errors.Join(err, iter.Close())
	}
	if err != nil {
		return false, productRecoveryUnavailable("commit Product authority fence", err)
	}
	return applied, nil
}

func (s *scyllaDatastore) releaseProductAuthorityFence(ctx context.Context, row *productRow) error {
	if row == nil || row.FenceGeneration < 1 || row.MutationOperationID == "" {
		return datastore.ErrProjectionNotReady
	}
	applied, err := s.session.Query("UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='' "+
		"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=?", nil).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(row.NamespaceUID, productNamespaceShard(row.UID.String()), row.FenceGeneration, row.MutationOperationID).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) initializeProductNamespaceFences(ctx context.Context, namespaceUID gocql.UUID) error {
	if namespaceUID == (gocql.UUID{}) {
		return datastore.ErrInvalidArgument
	}
	for shard := int8(0); shard < productNamespaceShardCount; shard++ {
		applied, err := s.session.Query(
			"INSERT INTO products_by_namespace_uid_shard (namespace_uid,shard,namespace_state,fence_generation,lifecycle_operation_id) "+
				"VALUES (?,?,?,1,'') IF NOT EXISTS",
			nil,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(namespaceUID, shard, "ACTIVE").ExecCASRelease()
		if err != nil {
			return productRecoveryUnavailable("initialize Product Namespace shard fence", err)
		}
		if applied {
			continue
		}
		state, generation, operationID, err := s.readProductNamespaceShardFence(ctx, namespaceUID, shard)
		if err != nil {
			return productRecoveryUnavailable("read Product Namespace shard fence", err)
		}
		if state != "ACTIVE" || generation < 1 || operationID != "" {
			return fmt.Errorf("%w: Product Namespace shard %d is not safely initialized", datastore.ErrProjectionNotReady, shard)
		}
	}
	return s.requireActiveProductNamespaceShards(ctx, namespaceUID)
}

func (s *scyllaDatastore) readProductNamespaceShardFence(
	ctx context.Context,
	namespaceUID gocql.UUID,
	shard int8,
) (string, int64, string, error) {
	var state *string
	var generation *int64
	var operationID *string
	err := s.session.Session.Query(
		"SELECT namespace_state,fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard "+
			"WHERE namespace_uid=? AND shard=? LIMIT 1",
		namespaceUID, shard,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&state, &generation, &operationID)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && (state == nil || generation == nil || operationID == nil)) {
		return "", 0, "", datastore.ErrProjectionNotReady
	}
	if err != nil {
		return "", 0, "", err
	}
	if *state != "ACTIVE" && *state != "TERMINATING" && *state != "RETIRED" || *generation < 1 {
		return "", 0, "", datastore.ErrProjectionNotReady
	}
	return *state, *generation, *operationID, nil
}

func (s *scyllaDatastore) requireActiveProductNamespaceShard(ctx context.Context, namespaceUID gocql.UUID, shard int8) (int64, error) {
	if shard < 0 || int(shard) >= productNamespaceShardCount {
		return 0, datastore.ErrInvalidArgument
	}
	state, generation, _, err := s.readProductNamespaceShardFence(ctx, namespaceUID, shard)
	if err != nil {
		return 0, productRecoveryUnavailable("Product Namespace shard fence unavailable", err)
	}
	if state != "ACTIVE" {
		return 0, datastore.ErrProjectionNotReady
	}
	return generation, nil
}

func (s *scyllaDatastore) retireProductNamespaceFences(ctx context.Context, namespaceUID gocql.UUID) error {
	if namespaceUID == (gocql.UUID{}) {
		return datastore.ErrInvalidArgument
	}

	lease, owned := ctx.Value(namespaceRetirementContextKey{}).(*namespaceRetirementLease)
	if !owned {
		return datastore.ErrProjectionNotReady
	}
	return s.retireResumableProductNamespaceFences(ctx, namespaceUID, lease)
}

func (s *scyllaDatastore) retireResumableProductNamespaceFences(
	ctx context.Context, namespaceUID gocql.UUID, lease *namespaceRetirementLease,
) error {
	if !lease.operation.LifecycleInspected {
		for lease.operation.LifecycleInspect < productNamespaceShardCount {
			index := lease.operation.LifecycleInspect
			state, _, _, err := s.readProductNamespaceShardFence(ctx, namespaceUID, int8(index))
			if err != nil {
				return err
			}
			next := lease.operation
			next.LifecycleInspect = index + 1
			next.LifecycleInspectBusy = next.LifecycleInspectBusy || state == "TERMINATING" || state == "RETIRED"
			if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
				return err
			}
			if err := s.mutations.injector.Inject("namespace-lifecycle-inspect-checkpoint", failureAfter); err != nil {
				return err
			}
		}
		if !lease.operation.LifecycleInspectBusy {
			for lease.operation.LifecycleInspectEmpty < productNamespaceShardCount {
				index := lease.operation.LifecycleInspectEmpty
				if err := s.proveProductNamespaceShardEmpty(ctx, namespaceUID, int8(index)); err != nil {
					return err
				}
				next := lease.operation
				next.LifecycleInspectEmpty = index + 1
				if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
					return err
				}
				if err := s.mutations.injector.Inject("namespace-lifecycle-inspect-empty-checkpoint", failureAfter); err != nil {
					return err
				}
			}
		}
		next := lease.operation
		next.LifecycleInspected = true
		if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("namespace-lifecycle-inspection-checkpoint", failureAfter); err != nil {
			return err
		}
	}
	if err := s.ensureAllProductNamespaceCoverageBlockers(ctx, lease); err != nil {
		return err
	}
	for lease.operation.LifecycleRetireStage < productNamespaceShardCount {
		end := min(lease.operation.LifecycleRetireStage+productNamespaceLifecycleBatchSize, productNamespaceShardCount)
		for index := lease.operation.LifecycleRetireStage; index < end; index++ {
			shard := int8(index)
			state, generation, token, err := s.readProductNamespaceShardFence(ctx, namespaceUID, shard)
			if err != nil {
				return err
			}
			if err := s.requireNamespaceRetirementLease(ctx); err != nil {
				return err
			}
			operation := lease.operation.Token
			switch state {
			case "RETIRED", "TERMINATING":
				if token == operation {
					continue
				}
				if generation >= math.MaxInt64-1 {
					return datastore.ErrConflict
				}
			case "ACTIVE":
				if token != "" {
					return datastore.ErrConflict
				}
				if generation >= math.MaxInt64-1 {
					return datastore.ErrProjectionNotReady
				}
			default:
				return datastore.ErrProjectionNotReady
			}
			if err := s.executeNamespaceRetirementGrant(ctx, lease, namespaceRetirementShardGrant{
				Shard: shard, State: state, Generation: generation, Token: token,
				NextState: "TERMINATING", NextToken: operation,
			}); err != nil {
				return err
			}
			if err := s.mutations.injector.Inject("namespace-retirement-stage", failureBefore); err != nil {
				return err
			}
		}
		next := lease.operation
		next.LifecycleRetireStage = end
		if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("namespace-lifecycle-retire-stage-checkpoint", failureAfter); err != nil {
			return err
		}
	}
	for lease.operation.LifecycleRetireProof < productNamespaceShardCount {
		end := min(lease.operation.LifecycleRetireProof+productNamespaceLifecycleBatchSize, productNamespaceShardCount)
		for shard := lease.operation.LifecycleRetireProof; shard < end; shard++ {
			if err := s.proveProductNamespaceShardEmpty(ctx, namespaceUID, int8(shard)); err != nil {
				return err
			}
		}
		next := lease.operation
		next.LifecycleRetireProof = end
		if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("namespace-lifecycle-retire-proof-checkpoint", failureAfter); err != nil {
			return err
		}
	}
	for lease.operation.LifecycleRetireCommit < productNamespaceShardCount {
		end := min(lease.operation.LifecycleRetireCommit+productNamespaceLifecycleBatchSize, productNamespaceShardCount)
		for index := lease.operation.LifecycleRetireCommit; index < end; index++ {
			shard := int8(index)
			state, generation, token, err := s.readProductNamespaceShardFence(ctx, namespaceUID, shard)
			if err != nil {
				return err
			}
			operation := lease.operation.Token
			if state == "RETIRED" && token == operation {
				continue
			}
			if state != "TERMINATING" || token != operation || generation == math.MaxInt64 {
				return datastore.ErrConflict
			}
			if err := s.requireNamespaceRetirementLease(ctx); err != nil {
				return err
			}
			if err := s.executeNamespaceRetirementGrant(ctx, lease, namespaceRetirementShardGrant{
				Shard: shard, State: "TERMINATING", Generation: generation, Token: token,
				NextState: "RETIRED", NextToken: operation,
			}); err != nil {
				return err
			}
			if err := s.mutations.injector.Inject("namespace-retirement-retire", failureBefore); err != nil {
				return err
			}
		}
		next := lease.operation
		next.LifecycleRetireCommit = end
		if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
			return err
		}
		if err := s.mutations.injector.Inject("namespace-lifecycle-retire-commit-checkpoint", failureAfter); err != nil {
			return err
		}
	}
	return nil
}

func (s *scyllaDatastore) proveProductNamespaceShardEmpty(ctx context.Context, namespaceUID gocql.UUID, shard int8) error {
	var productUID *gocql.UUID
	err := s.session.Session.Query(
		"SELECT uid FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
		namespaceUID, shard,
	).WithContext(ctx).Scan(&productUID)
	if err == nil {
		if productUID == nil || *productUID == (gocql.UUID{}) {
			return nil
		}
		return datastore.ErrNamespaceNotEmpty
	}
	if !errors.Is(err, gocql.ErrNotFound) {
		return productRecoveryUnavailable("prove Product Namespace shard empty", err)
	}
	return nil
}
