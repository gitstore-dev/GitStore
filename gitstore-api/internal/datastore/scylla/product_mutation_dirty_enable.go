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

const productDirtyEnableTurnCursor = int8(66)

// Enablement requires operational exclusion of every incompatible writer.
// The revision bump fences pre-enable Product and Namespace queue inserts.
func (s *scyllaDatastore) enableProductDirtyShard(ctx context.Context, shard int8) error {
	for range productCoverageCASAttempts {
		var generation *gocql.UUID
		var revision *int64
		var enabled *bool
		var retired *int64
		err := s.session.Session.Query(
			"SELECT coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision FROM "+
				productMutationIntentTable+" WHERE queue_shard=? AND operation_id=''", shard,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &revision, &enabled, &retired)
		if errors.Is(err, gocql.ErrNotFound) {
			if _, _, err := s.productCoverageRevision(ctx, shard); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if generation == nil || *generation == (gocql.UUID{}) || revision == nil || *revision < 0 {
			return datastore.ErrRepairRequired
		}
		if enabled != nil && *enabled {
			if retired == nil || *retired < 0 || *retired > *revision {
				return datastore.ErrRepairRequired
			}
			return nil
		}
		if retired != nil || *revision == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		applied, err := s.session.Query(
			"UPDATE "+productMutationIntentTable+
				" SET coverage_revision=?,dirty_enabled=?,dirty_retired_revision=? WHERE queue_shard=? AND operation_id='' "+
				"IF coverage_generation=? AND coverage_revision=? AND dirty_enabled=? AND dirty_retired_revision=?", nil,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(*revision+1, true, *revision+1, shard, *generation, *revision, enabled, retired).ExecCASRelease()
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) advanceProductDirtyEnablement(ctx context.Context, count int) error {
	for range productCoverageCASAttempts {
		cursor, revision, err := s.readProductMutationCursor(ctx, productDirtyEnableTurnCursor)
		if err != nil {
			return err
		}
		start, next, err := productCoverageTurn(cursor, count)
		if err != nil {
			return err
		}
		applied, err := s.advanceProductMutationCursor(ctx, productDirtyEnableTurnCursor, cursor, revision, next)
		if err != nil {
			return err
		}
		if !applied {
			continue
		}
		for i := range count {
			if err := s.enableProductDirtyShard(ctx, int8((start+i)%productNamespaceShardCount)); err != nil {
				return err
			}
		}
		return nil
	}
	return datastore.ErrConflict
}
