// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productDirtyRoundJob = "product-dirty-round-v1"

type productDirtyRoundData struct {
	Version    int                     `json:"version"`
	ID         string                  `json:"id"`
	Epoch      int64                   `json:"epoch"`
	Phase      productDirtyRoundPhase  `json:"phase"`
	Cursor     []byte                  `json:"cursor,omitempty"`
	Shard      int8                    `json:"shard"`
	BaselineAt int64                   `json:"baseline_at"`
	Start      []productDriftFenceData `json:"start"`
	Through    []productDriftFenceData `json:"through,omitempty"`
}

func encodeProductDirtyRound(progress productDirtyRound) ([]byte, error) {
	return encodeProductDirtyRoundVersion(progress, 2)
}

func encodeProductDirtyRoundVersion(progress productDirtyRound, version int) ([]byte, error) {
	if progress.phase == productDirtyRoundUnstarted {
		if version != 2 || progress.epoch < 1 || progress.id != "" || progress.shard != 0 ||
			progress.baselineAt != 0 || len(progress.cursor) != 0 ||
			progress.start != (productCoverageSnapshot{}) || progress.through != (productCoverageSnapshot{}) {
			return nil, datastore.ErrRepairRequired
		}
		return json.Marshal(productDirtyRoundData{Version: version, Epoch: progress.epoch})
	}
	id, err := uuid.Parse(progress.id)
	if err != nil || id == uuid.Nil || id.String() != progress.id || progress.epoch < 1 ||
		progress.phase < productDirtyRoundAuthority || progress.phase > productDirtyRoundCertified ||
		progress.shard < 0 || int(progress.shard) >= productNamespaceShardCount ||
		(progress.phase < productDirtyRoundReplay && progress.shard != 0) ||
		(progress.phase >= productDirtyRoundReplay && len(progress.cursor) != 0) ||
		(version == 1 && progress.phase < productDirtyRoundReplay && progress.baselineAt != 0) ||
		(version == 2 && progress.baselineAt <= 0) ||
		(progress.phase >= productDirtyRoundReplay && progress.baselineAt <= 0) ||
		(progress.phase == productDirtyRoundCertified && progress.shard != 0) {
		return nil, datastore.ErrRepairRequired
	}
	data := productDirtyRoundData{Version: version, ID: progress.id, Epoch: progress.epoch,
		Phase: progress.phase, Cursor: progress.cursor, Shard: progress.shard, BaselineAt: progress.baselineAt}
	for shard, entry := range progress.start {
		if entry.generation == (gocql.UUID{}) || entry.revision < 0 {
			return nil, datastore.ErrRepairRequired
		}
		data.Start = append(data.Start, productDriftFenceData{Generation: entry.generation.String(), Revision: entry.revision})
		if progress.phase >= productDirtyRoundReplay {
			high := progress.through[shard]
			if high.generation != entry.generation || high.revision < entry.revision {
				return nil, datastore.ErrRepairRequired
			}
			data.Through = append(data.Through, productDriftFenceData{Generation: high.generation.String(), Revision: high.revision})
		}
	}
	raw, err := json.Marshal(data)
	if err != nil || len(raw) > productListingProjectionMaxCursor {
		return nil, datastore.ErrRepairRequired
	}
	return raw, nil
}

func decodeProductDirtyRound(raw []byte) (productDirtyRound, error) {
	if len(raw) == 0 {
		return productDirtyRound{}, nil
	}
	var data productDirtyRoundData
	if len(raw) > productListingProjectionMaxCursor || json.Unmarshal(raw, &data) != nil {
		return productDirtyRound{}, datastore.ErrRepairRequired
	}
	if data.Phase == productDirtyRoundUnstarted {
		progress := productDirtyRound{epoch: data.Epoch}
		canonical, err := encodeProductDirtyRoundVersion(progress, data.Version)
		if err != nil || string(canonical) != string(raw) {
			return productDirtyRound{}, datastore.ErrRepairRequired
		}
		return progress, nil
	}
	if (data.Version != 1 && data.Version != 2) || len(data.Start) != productNamespaceShardCount ||
		(data.Phase >= productDirtyRoundReplay && len(data.Through) != productNamespaceShardCount) ||
		(data.Phase < productDirtyRoundReplay && len(data.Through) != 0) {
		return productDirtyRound{}, datastore.ErrRepairRequired
	}
	progress := productDirtyRound{id: data.ID, epoch: data.Epoch, phase: data.Phase, cursor: data.Cursor, shard: data.Shard, baselineAt: data.BaselineAt}
	for shard, entry := range data.Start {
		id, err := gocql.ParseUUID(entry.Generation)
		if err != nil || id.String() != entry.Generation {
			return productDirtyRound{}, datastore.ErrRepairRequired
		}
		progress.start[shard] = productCoverageEvidence{generation: id, revision: entry.Revision}
		if data.Phase >= productDirtyRoundReplay {
			high := data.Through[shard]
			id, err := gocql.ParseUUID(high.Generation)
			if err != nil || id.String() != high.Generation {
				return productDirtyRound{}, datastore.ErrRepairRequired
			}
			progress.through[shard] = productCoverageEvidence{generation: id, revision: high.Revision}
		}
	}
	canonical, err := encodeProductDirtyRoundVersion(progress, data.Version)
	if err != nil || string(canonical) != string(raw) {
		return productDirtyRound{}, datastore.ErrRepairRequired
	}
	if data.Version == 1 {
		// Version 1 dated the end of the scan, so its baseline cannot prove freshness.
		return productDirtyRound{epoch: progress.epoch}, nil
	}
	return progress, nil
}

const productDirtyRetentionTurnCursor = int8(67)

type scyllaProductDirtyRoundStore struct{ store *scyllaDatastore }

func (s scyllaProductDirtyRoundStore) now() int64 { return time.Now().Unix() }

func (s scyllaProductDirtyRoundStore) load(ctx context.Context) (productDirtyRound, error) {
	for range productCoverageCASAttempts {
		var version string
		var raw []byte
		err := s.store.session.Session.Query(
			"SELECT version,paging_state FROM product_listing_projection_states_by_id WHERE id=?", productDirtyRoundJob,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &raw)
		if errors.Is(err, gocql.ErrNotFound) {
			_, err = s.store.session.Query(
				"INSERT INTO product_listing_projection_states_by_id (id,version) VALUES (?,?) IF NOT EXISTS", nil,
			).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
				Bind(productDirtyRoundJob, uuid.NewString()).ExecCASRelease()
			if err != nil {
				return productDirtyRound{}, err
			}
			continue
		}
		if err != nil {
			return productDirtyRound{}, err
		}
		id, err := uuid.Parse(version)
		if err != nil || id == uuid.Nil || id.String() != version {
			return productDirtyRound{}, datastore.ErrRepairRequired
		}
		progress, err := decodeProductDirtyRound(raw)
		progress.version = version
		return progress, err
	}
	return productDirtyRound{}, datastore.ErrConflict
}

func (s scyllaProductDirtyRoundStore) save(ctx context.Context, old, next productDirtyRound) (bool, error) {
	raw, err := encodeProductDirtyRound(next)
	if err != nil {
		return false, err
	}
	return s.store.session.Query(
		"UPDATE product_listing_projection_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		Bind(uuid.NewString(), raw, productDirtyRoundJob, old.version).ExecCASRelease()
}

func (s scyllaProductDirtyRoundStore) snapshot(ctx context.Context) (productCoverageSnapshot, error) {
	return s.store.readProductDirtyCoverageSnapshot(ctx)
}

func (s scyllaProductDirtyRoundStore) scan(ctx context.Context, progress productDriftProgress) ([]byte, error) {
	return scyllaProductDriftStore(s).scan(ctx, progress)
}

func (s scyllaProductDirtyRoundStore) replay(ctx context.Context, target productDirtyReplayProgress) (bool, error) {
	store := scyllaProductDirtyReplayStore{store: s.store, shard: target.shard}
	if err := store.initialize(ctx, target); err != nil {
		return false, err
	}
	progress, err := store.load(ctx)
	if err != nil {
		return false, err
	}
	if err := productDirtyReplayCheckpointError(target, progress); err != nil {
		return false, err
	}
	if progress.after == progress.through {
		return true, nil
	}
	if err := advanceProductDirtyReplayForRound(ctx, store, productDriftPageSize, &target); err != nil {
		return false, err
	}
	return false, nil
}

func (s scyllaProductDirtyRoundStore) retire(ctx context.Context, through productCoverageSnapshot) (bool, error) {
	// Reserve before work so a timeout cannot repeatedly favor early shards.
	for range productCoverageCASAttempts {
		cursor, revision, err := s.store.readProductMutationCursor(ctx, productDirtyRetentionTurnCursor)
		if err != nil {
			return false, err
		}
		shard, next, err := productCoverageTurn(cursor, 1)
		if err != nil {
			return false, err
		}
		applied, err := s.store.advanceProductMutationCursor(ctx, productDirtyRetentionTurnCursor, cursor, revision, next)
		if err != nil {
			return false, err
		}
		if applied {
			return advanceProductDirtyRetentionRound(ctx, scyllaProductDirtyRetentionStore(s), through, int8(shard))
		}
	}
	return false, datastore.ErrConflict
}

func advanceProductDirtyRetentionRound(ctx context.Context, store productDirtyRetentionStore, through productCoverageSnapshot, shard int8) (bool, error) {
	if shard < 0 || int(shard) >= productNamespaceShardCount {
		return false, datastore.ErrInvalidArgument
	}
	done, err := advanceProductDirtyRetention(ctx, store, shard, through[shard], productDriftPageSize)
	if err != nil || !done {
		return false, err
	}
	// Watermarks only advance within a generation, so separate reads can
	// establish that every shard has retired its prefix.
	states, err := collectProductCoverageShards(ctx, func(ctx context.Context, shard int) (bool, error) {
		state, err := store.load(ctx, int8(shard))
		if err != nil {
			return false, err
		}
		target := through[shard]
		if !state.enabled || state.generation != target.generation || target.generation == (gocql.UUID{}) ||
			state.retired < 0 || target.revision < 0 {
			return false, datastore.ErrProjectionNotReady
		}
		return state.retired >= target.revision, nil
	})
	if err != nil {
		return false, err
	}
	for _, retired := range states {
		if !retired {
			return false, nil
		}
	}
	return true, nil
}
