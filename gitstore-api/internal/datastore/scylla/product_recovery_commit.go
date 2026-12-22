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

type productRecoveryAuthorityGrant struct {
	generation int64
	state      string
	operation  string
	owner      *string
}

func (s *scyllaDatastore) readProductRecoveryAuthorityGrant(ctx context.Context, intent productMutationIntent) (productRecoveryAuthorityGrant, error) {
	var grant productRecoveryAuthorityGrant
	err := s.session.Session.Query(
		"SELECT fence_generation,namespace_state,lifecycle_operation_id,product_worker_lease_owner FROM products_by_namespace_uid_shard "+
			"WHERE namespace_uid=? AND shard=? LIMIT 1", intent.NamespaceUID, intent.ProductShard,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&grant.generation, &grant.state, &grant.operation, &grant.owner)
	if err != nil {
		return grant, err
	}
	if grant.state != "ACTIVE" || grant.generation < 1 {
		return grant, datastore.ErrConflict
	}
	return grant, nil
}

func (s *scyllaDatastore) prepareProductRecoveryAuthorityFence(
	ctx context.Context, intent *productMutationIntent, grant productRecoveryAuthorityGrant,
) error {
	return applyProductRecoveryAuthorityFence(intent, grant, func(statement string, args []any) (bool, error) {
		return s.session.Query(statement, nil).
			WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(args...).ExecCASRelease()
	})
}

func applyProductRecoveryAuthorityFence(
	intent *productMutationIntent, grant productRecoveryAuthorityGrant, advance func(string, []any) (bool, error),
) error {
	if intent == nil || intent.LeaseOwner == nil || *intent.LeaseOwner == "" {
		return datastore.ErrConflict
	}
	if grant.state != "ACTIVE" || grant.generation < 1 || grant.generation == math.MaxInt64 ||
		(grant.operation != "" && grant.operation != intent.OperationID) {
		return datastore.ErrConflict
	}
	previousOwner := intent.PreviousLeaseOwner
	// A crash can leave authority owned by a worker older than the queue's
	// previous owner. Only take over such a holder for this same operation.
	if grant.owner != nil && (previousOwner == nil || *grant.owner != *previousOwner) &&
		(grant.operation == "" || grant.operation != intent.OperationID) {
		return datastore.ErrConflict
	}
	// The preimage is captured before queue acquisition. Publish the permanent
	// owner and next generation together so a successor fences either both or
	// neither, including when a CAS acknowledgement is lost.
	condition := " AND product_worker_lease_owner=null"
	args := []any{grant.generation + 1, intent.OperationID, intent.OperationID,
		intent.NameClaimGeneration, intent.UIDClaimGeneration, *intent.LeaseOwner,
		intent.NamespaceUID, intent.ProductShard, grant.generation, grant.operation}
	if grant.owner != nil {
		condition = " AND product_worker_lease_owner=?"
		args = append(args, *grant.owner)
	}
	applied, err := advance(
		"UPDATE products_by_namespace_uid_shard SET fence_generation=?,lifecycle_operation_id=?,product_worker_operation_id=?,"+
			"product_name_claim_generation=?,product_uid_claim_generation=?,product_worker_lease_owner=? WHERE namespace_uid=? AND shard=? "+
			"IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=?"+condition,
		args,
	)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	intent.AuthorityFenceGeneration = grant.generation + 1
	return nil
}

func (s *scyllaDatastore) renewProductRecoveryAuthorityFence(ctx context.Context, intent productMutationIntent) error {
	condition := "IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=? " +
		"AND product_worker_operation_id=? AND product_name_claim_generation=? AND product_uid_claim_generation=? AND product_worker_lease_owner=?"
	args := []any{productIntentLeaseOwner(intent), intent.NamespaceUID, intent.ProductShard,
		intent.AuthorityFenceGeneration, intent.OperationID, intent.OperationID, intent.NameClaimGeneration, intent.UIDClaimGeneration,
		productIntentLeaseOwner(intent)}
	applied, err := s.session.Query(
		"UPDATE products_by_namespace_uid_shard SET product_worker_lease_owner=? "+
			"WHERE namespace_uid=? AND shard=? "+condition, nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) releaseProductRecoveryCandidate(ctx context.Context, intent productMutationIntent) error {
	if intent.AuthorityFenceGeneration < 1 {
		return nil
	}
	for range 3 {
		grant, err := s.readProductRecoveryAuthorityGrant(ctx, intent)
		if err != nil {
			return err
		}
		if grant.generation != intent.AuthorityFenceGeneration || grant.operation != intent.OperationID {
			return nil
		}
		if grant.owner != nil && *grant.owner != productIntentLeaseOwner(intent) {
			return datastore.ErrConflict
		}
		condition := " AND product_worker_lease_owner=null"
		args := []any{intent.NamespaceUID, intent.ProductShard, intent.AuthorityFenceGeneration,
			intent.OperationID, intent.OperationID}
		if grant.owner != nil {
			condition = " AND product_worker_lease_owner=?"
			args = append(args, *grant.owner)
		}
		applied, err := s.session.Query(
			"UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='',product_worker_lease_owner=null "+
				"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? "+
				"AND lifecycle_operation_id=? AND product_worker_operation_id=?"+condition, nil,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(args...).ExecCASRelease()
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) executeProductMutationCAS(ctx context.Context, row *productRow, statement string, args []any) (bool, error) {
	intent, recovering := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !recovering || intent.LeaseOwner == nil {
		return s.executeProductAuthorityCAS(ctx, row, statement, args)
	}
	if intent.LeaseOwner == nil || intent.AuthorityFenceGeneration < 1 ||
		intent.NameClaimGeneration < 1 || intent.UIDClaimGeneration < 1 ||
		row == nil || row.UID != intent.ProductUID || row.NamespaceUID != intent.NamespaceUID {
		return false, datastore.ErrConflict
	}
	batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
	batch.SetConsistency(gocql.Quorum)
	batch.SerialConsistency(gocql.Serial)
	batch.Query(
		"UPDATE products_by_namespace_uid_shard SET product_worker_operation_id=? WHERE namespace_uid=? AND shard=? "+
			"IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=? "+
			"AND product_worker_operation_id=? AND product_worker_lease_owner=? "+
			"AND product_name_claim_generation=? AND product_uid_claim_generation=?",
		intent.OperationID, intent.NamespaceUID, intent.ProductShard, intent.AuthorityFenceGeneration,
		intent.OperationID, intent.OperationID, productIntentLeaseOwner(intent),
		intent.NameClaimGeneration, intent.UIDClaimGeneration,
	)
	batch.Query(statement, args...)
	applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]interface{}{})
	if iter != nil {
		err = errors.Join(err, iter.Close())
	}
	return applied, err
}

// Retirement preparation precedes the original writer's authority
// reservation. Its frozen pre-reservation generation is revoked by either
// that reservation or a recovery takeover.
func applyProductRetirementAuthorityCAS(
	intent productMutationIntent, statement string, args []any,
	execute func(string, []any, string, []any) (bool, error),
) (bool, error) {
	if intent.Operation != "delete" || intent.NamespaceUID == (gocql.UUID{}) || intent.ProductUID == (gocql.UUID{}) ||
		intent.ProductShard != productNamespaceShard(intent.ProductUID.String()) ||
		intent.QueueShard != intent.ProductShard || intent.OperationID == "" ||
		intent.NameClaimGeneration < 1 || intent.UIDClaimGeneration < 1 || execute == nil {
		return false, datastore.ErrConflict
	}
	var guard string
	var guardArgs []any
	if intent.LeaseOwner == nil && intent.LeaseEpoch == 0 {
		payload, err := decodeProductIntentPayload(intent)
		if err != nil || payload.AuthorityGrant == nil || *payload.AuthorityGrant < 1 || *payload.AuthorityGrant == math.MaxInt64 {
			return false, datastore.ErrRepairRequired
		}
		guard = "UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='' WHERE namespace_uid=? AND shard=? " +
			"IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''"
		guardArgs = []any{intent.NamespaceUID, intent.ProductShard, *payload.AuthorityGrant}
	} else {
		if intent.LeaseOwner == nil || *intent.LeaseOwner == "" || intent.LeaseEpoch < 1 || intent.AuthorityFenceGeneration < 1 {
			return false, datastore.ErrConflict
		}
		guard = "UPDATE products_by_namespace_uid_shard SET product_worker_operation_id=? WHERE namespace_uid=? AND shard=? " +
			"IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=? " +
			"AND product_worker_operation_id=? AND product_worker_lease_owner=? " +
			"AND product_name_claim_generation=? AND product_uid_claim_generation=?"
		guardArgs = []any{intent.OperationID, intent.NamespaceUID, intent.ProductShard, intent.AuthorityFenceGeneration,
			intent.OperationID, intent.OperationID, *intent.LeaseOwner, intent.NameClaimGeneration, intent.UIDClaimGeneration}
	}
	return execute(guard, guardArgs, statement, args)
}

func (s *scyllaDatastore) executeProductRetirementAuthorityCAS(
	ctx context.Context, intent productMutationIntent, statement string, args []any,
) (bool, error) {
	return applyProductRetirementAuthorityCAS(intent, statement, args, func(guard string, guardArgs []any, statement string, args []any) (bool, error) {
		batch := s.session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.SetConsistency(gocql.Quorum)
		batch.SerialConsistency(gocql.Serial)
		batch.Query(guard, guardArgs...)
		batch.Query(statement, args...)
		applied, iter, err := s.session.MapExecuteBatchCAS(batch, map[string]interface{}{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		return applied, err
	})
}
