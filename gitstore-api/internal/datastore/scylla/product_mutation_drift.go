// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productDriftPhase uint8

const (
	productDriftUnstarted productDriftPhase = iota
	productDriftAuthority
	productDriftNames
	productDriftUIDs
	productDriftScanned
)

type productDriftProgress struct {
	version   string
	phase     productDriftPhase
	cursor    []byte
	snapshot  productCoverageSnapshot
	epoch     int64
	completed int64
}

type productDriftFenceData struct {
	Generation string `json:"generation"`
	Revision   int64  `json:"revision"`
}

type productDriftProgressData struct {
	Version   int                     `json:"version"`
	Phase     productDriftPhase       `json:"phase"`
	Cursor    []byte                  `json:"cursor,omitempty"`
	Fences    []productDriftFenceData `json:"fences"`
	Epoch     int64                   `json:"epoch,omitempty"`
	Completed int64                   `json:"completed,omitempty"`
}

func encodeProductDriftProgress(progress productDriftProgress) ([]byte, error) {
	data := productDriftProgressData{Version: 1, Phase: progress.phase, Cursor: progress.cursor,
		Epoch: progress.epoch, Completed: progress.completed}
	for _, entry := range progress.snapshot {
		if entry.generation == (gocql.UUID{}) || entry.revision < 0 {
			return nil, datastore.ErrRepairRequired
		}
		data.Fences = append(data.Fences, productDriftFenceData{Generation: entry.generation.String(), Revision: entry.revision})
	}
	if data.Phase < productDriftAuthority || data.Phase > productDriftScanned ||
		data.Epoch < 0 || data.Completed < 0 || data.Completed > data.Epoch {
		return nil, datastore.ErrRepairRequired
	}
	raw, err := json.Marshal(data)
	if err != nil || len(raw) > productListingProjectionMaxCursor {
		return nil, datastore.ErrRepairRequired
	}
	return raw, nil
}

func decodeProductDriftProgress(raw []byte) (productDriftProgress, error) {
	if len(raw) == 0 {
		return productDriftProgress{}, nil
	}
	var data productDriftProgressData
	if len(raw) > productListingProjectionMaxCursor || json.Unmarshal(raw, &data) != nil ||
		data.Version != 1 || data.Phase < productDriftAuthority || data.Phase > productDriftScanned ||
		len(data.Fences) != productNamespaceShardCount || data.Epoch < 0 ||
		data.Completed < 0 || data.Completed > data.Epoch {
		return productDriftProgress{}, datastore.ErrRepairRequired
	}
	progress := productDriftProgress{phase: data.Phase, cursor: data.Cursor, epoch: data.Epoch, completed: data.Completed}
	for shard, entry := range data.Fences {
		id, err := gocql.ParseUUID(entry.Generation)
		if err != nil || id == (gocql.UUID{}) || id.String() != entry.Generation || entry.Revision < 0 {
			return productDriftProgress{}, datastore.ErrRepairRequired
		}
		progress.snapshot[shard] = productCoverageEvidence{generation: id, revision: entry.Revision}
	}
	return progress, nil
}

type productDriftStore interface {
	snapshot(context.Context) (productCoverageSnapshot, error)
	load(context.Context) (productDriftProgress, error)
	scan(context.Context, productDriftProgress) ([]byte, error)
	save(context.Context, productDriftProgress, productDriftProgress) (bool, error)
}

func advanceProductDriftBatch(ctx context.Context, limit int, page func(context.Context) (bool, bool, error)) (bool, error) {
	if limit < 1 || limit > 16 {
		return false, datastore.ErrInvalidArgument
	}
	progressed := false
	for range limit {
		done, applied, err := page(ctx)
		progressed = progressed || applied
		if err != nil || done {
			return !done && progressed, err
		}
		if !applied {
			return false, nil
		}
	}
	return progressed, nil
}

// Each page is bounded and durably committed only while all intent-partition
// revisions remain unchanged. A racing or crashed worker can only lose work.
func advanceProductDriftTurn(ctx context.Context, store productDriftStore) error {
	_, err := advanceProductDriftPage(ctx, store)
	return err
}

func advanceProductDriftPage(ctx context.Context, store productDriftStore) (bool, error) {
	done, _, err := advanceProductDriftPageProgress(ctx, store)
	return done, err
}

func advanceProductDriftPageProgress(ctx context.Context, store productDriftStore) (bool, bool, error) {
	before, err := store.snapshot(ctx)
	if err != nil {
		return false, false, err
	}
	progress, err := store.load(ctx)
	if err != nil {
		return false, false, err
	}
	if progress.phase > productDriftScanned {
		return false, false, datastore.ErrRepairRequired
	}
	next := progress
	if progress.phase == productDriftUnstarted || progress.epoch == 0 || progress.snapshot != before {
		if progress.epoch == math.MaxInt64 {
			return false, false, datastore.ErrRepairRequired
		}
		next.phase, next.cursor, next.snapshot = productDriftAuthority, nil, before
		next.epoch++
		applied, err := store.save(ctx, progress, next)
		return false, applied, err
	}
	if progress.phase == productDriftScanned {
		if progress.epoch == math.MaxInt64 {
			return false, false, datastore.ErrRepairRequired
		}
		next.phase, next.cursor = productDriftAuthority, nil
		next.epoch++
		applied, err := store.save(ctx, progress, next)
		return applied, applied, err
	}
	cursor, scanErr := store.scan(ctx, progress)
	if scanErr != nil && !errors.Is(scanErr, datastore.ErrRepairRequired) {
		return false, false, scanErr
	}
	after, err := store.snapshot(ctx)
	if err != nil {
		return false, false, err
	}
	if before != after {
		return false, false, datastore.ErrProjectionNotReady
	}
	if scanErr != nil {
		return false, false, scanErr
	}
	next.cursor = cursor
	if len(cursor) == 0 {
		next.phase++
		if next.phase == productDriftScanned {
			next.completed = progress.epoch
		}
	}
	applied, err := store.save(ctx, progress, next)
	if errors.Is(err, datastore.ErrConflict) {
		return false, false, nil
	}
	return applied && next.phase == productDriftScanned, applied, err
}

func validateProductDriftAuthority(row productRow, name, uid productClaim) error {
	if row.NamespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) ||
		row.Namespace == "" || row.Name == "" || row.CreationTimestamp.IsZero() ||
		row.ResourceVersion == "" || row.Shard != productNamespaceShard(row.UID.String()) ||
		row.NamespaceState != "ACTIVE" || row.FenceGeneration < 1 ||
		row.MutationOperationID != "" || row.TranslationRetired != nil {
		return datastore.ErrRepairRequired
	}
	if !name.Found || name.State != "LIVE" || name.Generation < 1 || name.OperationID == "" ||
		name.NamespaceUID != row.NamespaceUID || name.OwnerUID != row.UID ||
		!scyllaTimestampEqual(name.CreationTimestamp, row.CreationTimestamp) ||
		!uid.Found || uid.State != "LIVE" || uid.Generation < 1 || uid.OperationID == "" ||
		uid.NamespaceUID != row.NamespaceUID || uid.Name != row.Name ||
		!scyllaTimestampEqual(uid.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	return nil
}
