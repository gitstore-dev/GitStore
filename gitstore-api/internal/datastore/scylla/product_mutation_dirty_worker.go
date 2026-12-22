// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// Dirty rounds cannot certify writes after global dirty publication is retired.
func (s *scyllaDatastore) AdvanceProductMutationDirtyRecovery(_ context.Context, shardLimit, pageLimit int) error {
	if shardLimit < 1 || shardLimit > productNamespaceShardCount || pageLimit < 1 || pageLimit > 16 {
		return datastore.ErrInvalidArgument
	}
	return datastore.ErrProjectionNotReady
}

func runProductDirtyRoundBatch(ctx context.Context, store productDirtyRoundStore, pageLimit int) error {
	for range pageLimit {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := store.load(ctx)
		if err != nil {
			return err
		}
		if err := advanceProductDirtyRoundStep(ctx, store); err != nil {
			if errors.Is(err, errProductDirtyWorkPending) {
				continue
			}
			return err
		}
		after, err := store.load(ctx)
		if err != nil {
			return err
		}
		if before.phase != productDirtyRoundCertified && after.phase == productDirtyRoundCertified {
			return nil
		}
		if before.version == after.version {
			return nil
		}
	}
	return nil
}

// CheckProductMutationDirtyRecovery validates a current, fully certified
// dirty-coverage round; callers must separately enforce deployment gates.
func (s *scyllaDatastore) CheckProductMutationDirtyRecovery(ctx context.Context) error {
	if !s.productAlphaEnabled {
		return datastore.ErrProjectionNotReady
	}
	_, err := s.productListingCoverageSnapshot(ctx)
	return err
}
