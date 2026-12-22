// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type scyllaProductDirtyRetentionStore struct{ store *scyllaDatastore }

type productDirtyPendingCoverage struct {
	observed productCoverageSnapshot
	verified [productNamespaceShardCount]int64
	pending  [productNamespaceShardCount]bool
}

func (*productDirtyPendingCoverage) Error() string {
	return "Product coverage has pending managed revisions"
}
func (*productDirtyPendingCoverage) Is(target error) bool {
	return target == datastore.ErrProjectionNotReady
}

func (p *productDirtyPendingCoverage) extends(before productCoverageSnapshot) bool {
	for shard, current := range p.observed {
		if current.generation != before[shard].generation || current.revision < before[shard].revision ||
			p.pending[shard] && p.verified[shard] < before[shard].revision {
			return false
		}
	}
	return true
}

func productDirtyCoverageReadError(err error) error {
	if productDirtyRequestCanceled(err) {
		return fmt.Errorf("read dirty coverage: %w", err)
	}
	return fmt.Errorf("%w: read dirty coverage: %w", datastore.ErrProjectionNotReady, err)
}

func (s *scyllaDatastore) readProductDirtyCoverageSnapshot(ctx context.Context) (productCoverageSnapshot, error) {
	pending := &productDirtyPendingCoverage{}
	snapshot, err := collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (productCoverageEvidence, error) {
		var generation *gocql.UUID
		var revision, verified, retired *int64
		var enabled *bool
		err := s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,coverage_verified_revision,dirty_enabled,dirty_retired_revision FROM "+
				productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", int8(shard),
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &revision, &verified, &enabled, &retired)
		if err != nil {
			return productCoverageEvidence{}, productDirtyCoverageReadError(err)
		}
		if enabled == nil || !*enabled || retired == nil || *retired < 0 || revision == nil || *retired > *revision {
			return productCoverageEvidence{}, datastore.ErrProjectionNotReady
		}
		if generation != nil && *generation != (gocql.UUID{}) && verified != nil &&
			*verified >= 0 && *verified < *revision {
			pending.observed[shard] = productCoverageEvidence{generation: *generation, revision: *revision}
			pending.verified[shard], pending.pending[shard] = *verified, true
			return productCoverageEvidence{}, errProductCoveragePending
		}
		evidence, err := productCoverageEvidenceFromRow(generation, revision, verified)
		if err == nil {
			pending.observed[shard] = evidence
		}
		return evidence, err
	})
	if err == errProductCoveragePending {
		return productCoverageSnapshot{}, pending
	}
	return productCoverageSnapshot(snapshot), err
}

func (s scyllaProductDirtyRetentionStore) load(ctx context.Context, shard int8) (productDirtyRetentionState, error) {
	var generation *gocql.UUID
	var enabled *bool
	var retired *int64
	err := s.store.session.Session.Query(
		"SELECT coverage_generation,dirty_enabled,dirty_retired_revision FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id=''", shard,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &enabled, &retired)
	if errors.Is(err, gocql.ErrNotFound) {
		return productDirtyRetentionState{}, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return productDirtyRetentionState{}, err
	}
	if generation == nil || *generation == (gocql.UUID{}) || enabled == nil || !*enabled || retired == nil || *retired < 0 {
		return productDirtyRetentionState{}, datastore.ErrProjectionNotReady
	}
	return productDirtyRetentionState{generation: *generation, enabled: *enabled, retired: *retired}, nil
}

func (s scyllaProductDirtyRetentionStore) page(ctx context.Context, shard int8, state productDirtyRetentionState, through int64, limit int) ([]int64, error) {
	prefix := productDirtyLogPrefix + state.generation.String() + "/"
	after := fmt.Sprintf("%s%020d", prefix, state.retired)
	high := fmt.Sprintf("%s%020d", prefix, through)
	iter := s.store.session.Session.Query(
		"SELECT operation_id FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id > ? AND operation_id <= ? LIMIT ?",
		shard, after, high, limit,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit).Iter()
	var key string
	var revisions []int64
	for iter.Scan(&key) {
		generation, revision, err := parseProductDirtyLogKey(key)
		if err != nil || generation != state.generation {
			_ = iter.Close()
			return nil, datastore.ErrRepairRequired
		}
		revisions = append(revisions, revision)
	}
	return revisions, iter.Close()
}

func (s scyllaProductDirtyRetentionStore) remove(ctx context.Context, shard int8, generation gocql.UUID, revision int64) error {
	key, err := productDirtyLogKey(generation, revision)
	if err != nil {
		return err
	}
	return s.store.session.Session.Query(
		"DELETE FROM "+productMutationIntentTable+" WHERE queue_shard=? AND operation_id=?", shard, key,
	).WithContext(ctx).Consistency(gocql.Quorum).Exec()
}

func (s scyllaProductDirtyRetentionStore) advance(ctx context.Context, shard int8, old productDirtyRetentionState, next int64) (bool, error) {
	if !old.enabled || old.retired < 0 || next < old.retired {
		return false, datastore.ErrRepairRequired
	}
	return s.store.session.Query(
		"UPDATE "+productMutationIntentTable+
			" SET dirty_retired_revision=? WHERE queue_shard=? AND operation_id='' "+
			"IF coverage_generation=? AND dirty_enabled=? AND dirty_retired_revision=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(next, shard, old.generation, true, old.retired).ExecCASRelease()
}
