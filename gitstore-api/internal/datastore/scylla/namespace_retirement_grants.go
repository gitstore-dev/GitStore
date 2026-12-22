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

func namespaceRetirementGrantIndex(grants []namespaceRetirementShardGrant, shard int8) int {
	for i := range grants {
		if grants[i].Shard == shard {
			return i
		}
	}
	return -1
}

// A generation-only CAS preserves the logical shard state. Once it succeeds,
// an in-flight transition with this grant's old preimage cannot commit.
func (s *scyllaDatastore) fenceNamespaceRetirementGrant(
	ctx context.Context, lease *namespaceRetirementLease, grant namespaceRetirementShardGrant,
) error {
	uid := mustParseUUID(lease.operation.NamespaceUID)
	for attempt := 0; attempt < productCoverageCASAttempts; attempt++ {
		if err := s.requireNamespaceRetirementLease(ctx); err != nil {
			return err
		}
		state, generation, token, err := s.readProductNamespaceShardFence(ctx, uid, grant.Shard)
		if err != nil {
			return err
		}
		if generation > grant.Generation {
			return nil
		}
		if generation < grant.Generation || generation == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		applied, err := s.session.Query(
			"UPDATE products_by_namespace_uid_shard SET fence_generation=? "+
				"WHERE namespace_uid=? AND shard=? IF namespace_state=? AND fence_generation=? AND lifecycle_operation_id=?", nil,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(generation+1, uid, grant.Shard, state, generation, token).ExecCASRelease()
		if err != nil {
			// A serial re-read on the next attempt resolves a lost acknowledgement.
			if ctx.Err() != nil {
				return errors.Join(datastore.ErrProjectionNotReady, err)
			}
			continue
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrProjectionNotReady
}

func (s *scyllaDatastore) fenceNamespaceRetirementGrants(ctx context.Context, lease *namespaceRetirementLease) error {
	ctx = context.WithValue(ctx, namespaceRetirementContextKey{}, lease)
	start := lease.operation.LifecycleGrantFence
	for index := start; index < len(lease.operation.Grants); index++ {
		grant := lease.operation.Grants[index]
		if err := s.fenceNamespaceRetirementGrant(ctx, lease, grant); err != nil {
			return err
		}
		if (index+1)%productNamespaceLifecycleBatchSize == 0 || index+1 == len(lease.operation.Grants) {
			next := lease.operation
			next.LifecycleGrantFence = index + 1
			if err := s.checkpointNamespaceRetirement(ctx, lease, next); err != nil {
				return err
			}
			if err := s.mutations.injector.Inject("namespace-lifecycle-grant-fence-checkpoint", failureAfter); err != nil {
				return err
			}
		}
	}
	return nil
}

// Publishing under the exact owner raw value prevents a revoked worker from
// acquiring a new stage after takeover has frozen the last published grant.
func (s *scyllaDatastore) publishNamespaceRetirementGrant(
	ctx context.Context, lease *namespaceRetirementLease, grant namespaceRetirementShardGrant,
) error {
	if lease.operation.Phase != "WORKING" {
		return datastore.ErrConflict
	}
	if err := s.requireNamespaceRetirementLease(ctx); err != nil {
		return err
	}
	if err := s.ensureProductNamespaceCoverageBlocker(ctx, lease, grant.Shard, grant.Generation); err != nil {
		return err
	}
	index := namespaceRetirementGrantIndex(lease.operation.Grants, grant.Shard)
	if index >= 0 {
		previous := lease.operation.Grants[index]
		if previous == grant {
			return s.requireNamespaceRetirementLease(ctx)
		}
		if err := s.fenceNamespaceRetirementGrant(ctx, lease, previous); err != nil {
			return err
		}
		// The previous grant may have been fenced by incrementing this same
		// preimage. Callers must refresh the shard before publishing a grant.
		_, generation, _, err := s.readProductNamespaceShardFence(ctx, mustParseUUID(lease.operation.NamespaceUID), grant.Shard)
		if err != nil {
			return err
		}
		if generation != grant.Generation {
			return datastore.ErrConflict
		}
	}
	next := lease.operation
	next.Grants = append([]namespaceRetirementShardGrant(nil), lease.operation.Grants...)
	if index < 0 {
		next.Grants = append(next.Grants, grant)
	} else {
		next.Grants[index] = grant
	}
	updated, err := s.changeNamespaceRetirementOwner(ctx, namespaceCatalogFence{
		Epoch: lease.operation.Epoch, Pending: 1, OwnerOperation: &lease.raw,
	}, next, 1)
	if err != nil {
		return err
	}
	*lease = *updated
	return nil
}

func (s *scyllaDatastore) executeNamespaceRetirementGrant(
	ctx context.Context, lease *namespaceRetirementLease, grant namespaceRetirementShardGrant,
) error {
	if err := s.publishNamespaceRetirementGrant(ctx, lease, grant); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("namespace-retirement-grant", failureBefore); err != nil {
		return err
	}
	uid := mustParseUUID(lease.operation.NamespaceUID)
	applied, err := s.session.Query(
		"UPDATE products_by_namespace_uid_shard SET namespace_state=?,fence_generation=?,lifecycle_operation_id=? "+
			"WHERE namespace_uid=? AND shard=? IF namespace_state=? AND fence_generation=? AND lifecycle_operation_id=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(grant.NextState, grant.Generation+1, grant.NextToken, uid, grant.Shard,
			grant.State, grant.Generation, grant.Token).ExecCASRelease()
	if err == nil && applied {
		return nil
	}
	state, generation, token, readErr := s.readProductNamespaceShardFence(ctx, uid, grant.Shard)
	if readErr == nil && generation == grant.Generation+1 && state == grant.NextState && token == grant.NextToken {
		return nil
	}
	if err != nil || readErr != nil {
		return errors.Join(datastore.ErrProjectionNotReady, err, readErr)
	}
	return datastore.ErrConflict
}
