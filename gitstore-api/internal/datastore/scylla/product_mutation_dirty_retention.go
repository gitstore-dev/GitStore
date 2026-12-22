// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productDirtyRetentionState struct {
	generation gocql.UUID
	enabled    bool
	retired    int64
}

type productDirtyRetentionStore interface {
	load(context.Context, int8) (productDirtyRetentionState, error)
	page(context.Context, int8, productDirtyRetentionState, int64, int) ([]int64, error)
	remove(context.Context, int8, gocql.UUID, int64) error
	advance(context.Context, int8, productDirtyRetentionState, int64) (bool, error)
}

// Only a durably certified prefix may be retired. Delete each immutable log
// row before moving the admission watermark, so a crash can only repeat work.
func advanceProductDirtyRetention(ctx context.Context, store productDirtyRetentionStore, shard int8, certified productCoverageEvidence, limit int) (bool, error) {
	if shard < 0 || int(shard) >= productNamespaceShardCount || limit < 1 || limit > 256 ||
		certified.generation == (gocql.UUID{}) || certified.revision < 0 {
		return false, datastore.ErrInvalidArgument
	}
	state, err := store.load(ctx, shard)
	if err != nil {
		return false, err
	}
	if !state.enabled || state.generation != certified.generation || state.retired < 0 {
		return false, datastore.ErrProjectionNotReady
	}
	if state.retired >= certified.revision {
		return true, nil
	}
	revisions, err := store.page(ctx, shard, state, certified.revision, limit)
	if err != nil {
		return false, err
	}
	if len(revisions) > limit {
		return false, datastore.ErrRepairRequired
	}
	last := state.retired
	for _, revision := range revisions {
		if revision <= last || revision > certified.revision {
			return false, datastore.ErrRepairRequired
		}
		last = revision
	}
	for _, revision := range revisions {
		if err := store.remove(ctx, shard, state.generation, revision); err != nil {
			return false, err
		}
	}
	if len(revisions) < limit {
		last = certified.revision
	}
	applied, err := store.advance(ctx, shard, state, last)
	if err != nil {
		return false, err
	}
	if !applied {
		return false, datastore.ErrProjectionNotReady
	}
	return last == certified.revision, nil
}
