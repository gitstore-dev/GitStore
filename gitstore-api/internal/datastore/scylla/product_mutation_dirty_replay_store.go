// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type productDirtyReplayProgressData struct {
	Version    int    `json:"version"`
	Round      string `json:"round"`
	Epoch      int64  `json:"epoch"`
	Shard      int8   `json:"shard"`
	Generation string `json:"generation"`
	After      int64  `json:"after"`
	Through    int64  `json:"through"`
}

func encodeProductDirtyReplayProgress(progress productDirtyReplayProgress) ([]byte, error) {
	round, err := uuid.Parse(progress.round)
	if err != nil || round == uuid.Nil || round.String() != progress.round ||
		progress.epoch < 1 || progress.shard < 0 || int(progress.shard) >= productNamespaceShardCount ||
		progress.generation == (gocql.UUID{}) || progress.after < 0 || progress.through < progress.after {
		return nil, datastore.ErrRepairRequired
	}
	raw, err := json.Marshal(productDirtyReplayProgressData{
		Version: 1, Round: progress.round, Epoch: progress.epoch, Shard: progress.shard,
		Generation: progress.generation.String(), After: progress.after, Through: progress.through,
	})
	if err != nil || len(raw) > productListingProjectionMaxCursor {
		return nil, datastore.ErrRepairRequired
	}
	return raw, nil
}

func decodeProductDirtyReplayProgress(raw []byte) (productDirtyReplayProgress, error) {
	var data productDirtyReplayProgressData
	if len(raw) == 0 || len(raw) > productListingProjectionMaxCursor || json.Unmarshal(raw, &data) != nil || data.Version != 1 {
		return productDirtyReplayProgress{}, datastore.ErrRepairRequired
	}
	generation, err := gocql.ParseUUID(data.Generation)
	if err != nil || generation.String() != data.Generation {
		return productDirtyReplayProgress{}, datastore.ErrRepairRequired
	}
	progress := productDirtyReplayProgress{
		round: data.Round, epoch: data.Epoch, shard: data.Shard,
		generation: generation, after: data.After, through: data.Through,
	}
	canonical, err := encodeProductDirtyReplayProgress(progress)
	if err != nil || string(canonical) != string(raw) {
		return productDirtyReplayProgress{}, datastore.ErrRepairRequired
	}
	return progress, nil
}

type scyllaProductDirtyReplayStore struct {
	store *scyllaDatastore
	shard int8
}

func productDirtyReplayJob(shard int8) string {
	return "product-dirty-replay-v1/" + strconv.Itoa(int(shard))
}

// initialize requires a round epoch allocated by a durable, monotonic global
// coordinator. A delayed replica may not replace a later round's checkpoint.
func (s scyllaProductDirtyReplayStore) initialize(ctx context.Context, target productDirtyReplayProgress) error {
	if target.shard != s.shard {
		return datastore.ErrRepairRequired
	}
	raw, err := encodeProductDirtyReplayProgress(target)
	if err != nil {
		return err
	}
	for range productCoverageCASAttempts {
		old, err := s.load(ctx)
		if errors.Is(err, datastore.ErrProjectionNotReady) {
			applied, insertErr := s.store.session.Query(
				"INSERT INTO product_listing_projection_states_by_id (id,version,paging_state) VALUES (?,?,?) IF NOT EXISTS", nil,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(productDirtyReplayJob(s.shard), uuid.NewString(), raw).ExecCASRelease()
			if insertErr != nil {
				return insertErr
			}
			if applied {
				return nil
			}
			continue
		}
		if err != nil {
			return err
		}
		if old.epoch > target.epoch {
			return &productDirtyReplaySupersededError{progress: old}
		}
		if old.epoch == target.epoch {
			if old.round != target.round || old.generation != target.generation ||
				old.through != target.through || old.after < target.after {
				return datastore.ErrRepairRequired
			}
			return nil
		}
		applied, err := s.store.session.Query(
			"UPDATE product_listing_projection_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?", nil,
		).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
			Bind(uuid.NewString(), raw, productDirtyReplayJob(s.shard), old.version).ExecCASRelease()
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func (s scyllaProductDirtyReplayStore) load(ctx context.Context) (productDirtyReplayProgress, error) {
	var version string
	var raw []byte
	err := s.store.session.Session.Query(
		"SELECT version,paging_state FROM product_listing_projection_states_by_id WHERE id=?", productDirtyReplayJob(s.shard),
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &raw)
	if errors.Is(err, gocql.ErrNotFound) {
		return productDirtyReplayProgress{}, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return productDirtyReplayProgress{}, err
	}
	id, err := uuid.Parse(version)
	if err != nil || id == uuid.Nil || id.String() != version {
		return productDirtyReplayProgress{}, datastore.ErrRepairRequired
	}
	progress, err := decodeProductDirtyReplayProgress(raw)
	if err != nil || progress.shard != s.shard {
		return productDirtyReplayProgress{}, datastore.ErrRepairRequired
	}
	progress.version = version
	return progress, nil
}

func (s scyllaProductDirtyReplayStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	return s.store.readProductDirtyCoverageSnapshot(ctx)
}

func (s scyllaProductDirtyReplayStore) page(ctx context.Context, progress productDirtyReplayProgress, limit int) ([]productDirtyLogEntry, error) {
	retention, err := (scyllaProductDirtyRetentionStore{store: s.store}).load(ctx, progress.shard)
	if err != nil {
		return nil, err
	}
	if err := productDirtyReplayRetentionError(progress, retention); err != nil {
		return nil, err
	}
	prefix := productDirtyLogPrefix + progress.generation.String() + "/"
	after := fmt.Sprintf("%s%020d", prefix, progress.after)
	through := fmt.Sprintf("%s%020d", prefix, progress.through)
	iter := s.store.session.Session.Query(
		"SELECT operation_id,intent_payload FROM "+productMutationIntentTable+
			" WHERE queue_shard=? AND operation_id > ? AND operation_id <= ? LIMIT ?",
		progress.shard, after, through, limit,
	).WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit).Iter()
	var key, raw string
	entries := make([]productDirtyLogEntry, 0, limit)
	for iter.Scan(&key, &raw) {
		generation, revision, err := parseProductDirtyLogKey(key)
		if err != nil || generation != progress.generation {
			_ = iter.Close()
			return nil, datastore.ErrRepairRequired
		}
		record, err := decodeProductDirtyRecord([]byte(raw))
		if err != nil {
			_ = iter.Close()
			return nil, err
		}
		if record.Kind != productDirtyNamespaceLifecycle && productNamespaceShard(record.ProductUID) != progress.shard {
			_ = iter.Close()
			return nil, datastore.ErrRepairRequired
		}
		entries = append(entries, productDirtyLogEntry{revision: revision, record: record})
	}
	return entries, iter.Close()
}

func (s scyllaProductDirtyReplayStore) verify(ctx context.Context, record productDirtyRecord) error {
	return verifyProductDirtyRecord(ctx, scyllaProductDirtyReader{store: s.store}, record)
}

func (s scyllaProductDirtyReplayStore) save(ctx context.Context, old, next productDirtyReplayProgress) (bool, error) {
	if old.shard != s.shard || next.shard != old.shard || next.version != old.version ||
		old.round != next.round || old.epoch != next.epoch ||
		old.generation != next.generation || old.through != next.through ||
		next.after < old.after || next.after > old.through {
		return false, datastore.ErrRepairRequired
	}
	raw, err := encodeProductDirtyReplayProgress(next)
	if err != nil {
		return false, err
	}
	return s.store.session.Query(
		"UPDATE product_listing_projection_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(uuid.NewString(), raw, productDirtyReplayJob(s.shard), old.version).ExecCASRelease()
}
