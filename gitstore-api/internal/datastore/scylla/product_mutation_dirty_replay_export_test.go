// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla

import (
	"context"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func InitializeProductDirtyReplayForTest(ctx context.Context, backend datastore.Datastore, round string, epoch int64, shard int8, generation gocql.UUID, after, through int64) error {
	return (scyllaProductDirtyReplayStore{store: backend.(*scyllaDatastore), shard: shard}).initialize(ctx, productDirtyReplayProgress{
		round: round, epoch: epoch, shard: shard, generation: generation, after: after, through: through,
	})
}

func LoadProductDirtyReplayForTest(ctx context.Context, backend datastore.Datastore, shard int8) (int64, int64, int64, error) {
	progress, err := (scyllaProductDirtyReplayStore{store: backend.(*scyllaDatastore), shard: shard}).load(ctx)
	return progress.epoch, progress.after, progress.through, err
}

type ProductDirtyReplayCheckpointForTest struct{ progress productDirtyReplayProgress }

func ReadProductDirtyReplayCheckpointForTest(ctx context.Context, backend datastore.Datastore, shard int8) (ProductDirtyReplayCheckpointForTest, error) {
	progress, err := (scyllaProductDirtyReplayStore{store: backend.(*scyllaDatastore), shard: shard}).load(ctx)
	return ProductDirtyReplayCheckpointForTest{progress: progress}, err
}

func SaveProductDirtyReplayCheckpointForTest(ctx context.Context, backend datastore.Datastore, checkpoint ProductDirtyReplayCheckpointForTest, after int64) (bool, error) {
	next := checkpoint.progress
	next.after = after
	return (scyllaProductDirtyReplayStore{store: backend.(*scyllaDatastore), shard: next.shard}).save(ctx, checkpoint.progress, next)
}

func PageProductDirtyReplayForTest(ctx context.Context, backend datastore.Datastore, shard int8, limit int) ([]int64, error) {
	store := scyllaProductDirtyReplayStore{store: backend.(*scyllaDatastore), shard: shard}
	progress, err := store.load(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := store.page(ctx, progress, limit)
	if err != nil {
		return nil, err
	}
	revisions := make([]int64, len(entries))
	for i, entry := range entries {
		revisions[i] = entry.revision
	}
	return revisions, nil
}

func EnableProductDirtyForTest(ctx context.Context, backend datastore.Datastore, count int) error {
	return backend.(*scyllaDatastore).advanceProductDirtyEnablement(ctx, count)
}

func AdvanceProductDirtyRoundForTest(ctx context.Context, backend datastore.Datastore) error {
	return advanceProductDirtyRound(ctx, scyllaProductDirtyRoundStore{store: backend.(*scyllaDatastore)})
}

func ProductDirtyRoundCertifiedForTest(ctx context.Context, backend datastore.Datastore) (bool, error) {
	round, err := (scyllaProductDirtyRoundStore{store: backend.(*scyllaDatastore)}).load(ctx)
	return round.phase == productDirtyRoundCertified, err
}

func ProductDirtyCertificateForTest(ctx context.Context, backend datastore.Datastore) error {
	_, err := readProductDirtyCertificate(ctx, scyllaProductDirtyRoundStore{store: backend.(*scyllaDatastore)})
	return err
}

func ExpireProductDirtyRoundForTest(ctx context.Context, backend datastore.Datastore) error {
	store := scyllaProductDirtyRoundStore{store: backend.(*scyllaDatastore)}
	old, err := store.load(ctx)
	if err != nil {
		return err
	}
	next := old
	next.baselineAt = store.now() - productDirtyBaselineIntervalSeconds
	applied, err := store.save(ctx, old, next)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func AdvanceProductDirtyRetentionForTest(ctx context.Context, backend datastore.Datastore, shard int8, generation gocql.UUID, through int64, limit int) (bool, error) {
	return advanceProductDirtyRetention(ctx, scyllaProductDirtyRetentionStore{store: backend.(*scyllaDatastore)},
		shard, productCoverageEvidence{generation: generation, revision: through}, limit)
}
