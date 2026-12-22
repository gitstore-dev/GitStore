// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const namespaceRetirementClosuresTable = "namespace_retirement_closures_by_operation"

func (s *scyllaDatastore) namespaceRetirementClosed(ctx context.Context, namespaceUID gocql.UUID, operationID string) (bool, error) {
	var found string
	err := s.session.Session.Query(
		"SELECT operation_id FROM "+namespaceRetirementClosuresTable+" WHERE namespace_uid=? AND operation_id=?",
		namespaceUID, operationID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&found)
	if errors.Is(err, gocql.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if found != operationID {
		return false, datastore.ErrRepairRequired
	}
	return true, nil
}

// CLOSED is published only after every grant is fenced; the owner cannot be
// released until this permanent evidence has been recorded.
func (s *scyllaDatastore) recordClosedNamespaceRetirement(ctx context.Context, lease *namespaceRetirementLease) error {
	if lease == nil || lease.operation.Phase != "CLOSED" {
		return datastore.ErrRepairRequired
	}
	raw, err := encodeNamespaceRetirementOperation(lease.operation)
	if err != nil || raw != lease.raw {
		return datastore.ErrRepairRequired
	}
	namespaceUID, err := gocql.ParseUUID(lease.operation.NamespaceUID)
	if err != nil || namespaceUID == (gocql.UUID{}) {
		return datastore.ErrRepairRequired
	}
	closed, err := s.namespaceRetirementClosed(ctx, namespaceUID, lease.operation.ID)
	if err != nil || closed {
		return err
	}
	if err := s.requireNamespaceRetirementLease(context.WithValue(ctx, namespaceRetirementContextKey{}, lease)); err != nil {
		return err
	}
	_, err = s.session.Query(
		"INSERT INTO "+namespaceRetirementClosuresTable+" (namespace_uid,operation_id) VALUES (?,?) IF NOT EXISTS", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(namespaceUID, lease.operation.ID).ExecCASRelease()
	return err
}

func (s *scyllaDatastore) recoverProductNamespaceCoverageBlocker(
	ctx context.Context, intent productMutationIntent, namespaceUID gocql.UUID, operationID string,
) error {
	if intent.NamespaceUID != namespaceUID || intent.QueueShard != intent.ProductShard ||
		intent.Operation != "namespace-lifecycle" || intent.Phase != "PREPARED" || intent.LeaseOwner == nil {
		return datastore.ErrRepairRequired
	}
	blocker := productNamespaceCoverageBlocker{
		NamespaceUID: namespaceUID, OperationID: operationID, OwnerToken: *intent.LeaseOwner,
		LeaseEpoch: intent.LeaseEpoch, Shard: intent.QueueShard, FenceGeneration: intent.AuthorityFenceGeneration,
	}
	key, err := blocker.key()
	if err != nil || key != intent.OperationID {
		return datastore.ErrRepairRequired
	}
	closed, err := s.namespaceRetirementClosed(ctx, namespaceUID, operationID)
	if err != nil {
		return err
	}
	if !closed {
		fence, err := s.readNamespaceCatalogFence(ctx, namespaceUID)
		if err != nil {
			return err
		}
		if fence.Pending != 1 || fence.OwnerOperation == nil {
			return datastore.ErrProjectionNotReady
		}
		operation, err := decodeNamespaceRetirementOperation(*fence.OwnerOperation)
		if err != nil || operation.NamespaceUID != namespaceUID.String() || operation.Epoch != fence.Epoch {
			return datastore.ErrRepairRequired
		}
		if operation.ID != operationID {
			return datastore.ErrProjectionNotReady
		}
		return s.recoverNamespaceRetirement(ctx, fence)
	}
	if err := s.mutations.injector.Inject("reap-namespace-coverage-blocker", failureBefore); err != nil {
		return err
	}
	_, err = s.session.Query(
		"DELETE FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=? "+
			"IF namespace_uid=? AND product_shard=? AND authority_fence_generation=? "+
			"AND operation='namespace-lifecycle' AND phase='PREPARED' AND lease_owner=? AND lease_epoch=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(blocker.Shard, key, blocker.NamespaceUID, blocker.Shard, blocker.FenceGeneration,
			blocker.OwnerToken, blocker.LeaseEpoch).ExecCASRelease()
	return err
}
