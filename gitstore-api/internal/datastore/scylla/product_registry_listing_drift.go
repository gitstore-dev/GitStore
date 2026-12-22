// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func productRegistryListingDriftKey(kind string) productRegistryKey {
	return productRegistryKey{productRegistryProgress, "listing-drift-v2-" + kind}
}

const (
	productRegistryListingDriftBatchSize = 256
	productRegistryListingDriftLiveBatch = 64
)

type productRegistryListingDriftProgress struct {
	After   string   `json:"after,omitempty"`
	Pending []string `json:"pending,omitempty"`
}

// Scanned keys are durable before inspection. Repair and dequeue share one
// conditional batch, so a failed or displaced worker cannot skip a row.
func advanceProductRegistryListingDrift(
	ctx context.Context, fence productRegistryFence, kind string, store productRegistryAuthorityStore,
	scan func(context.Context, string, string, int) ([]productRegistryEntry, error),
	execute productRegistryExecutor,
) (bool, error) {
	if validateProductRegistryFence(fence) != nil || fence.Phase != productRegistryActive ||
		(kind != productRegistryAuthority && kind != productRegistryListing) || store == nil || scan == nil || execute == nil {
		return false, datastore.ErrInvalidArgument
	}
	progressKey := productRegistryListingDriftKey(kind)
	progress, err := productRegistryReadOptional(ctx, store, progressKey)
	if err != nil {
		return false, err
	}
	var state productRegistryListingDriftProgress
	if progress.Version != 0 {
		if progress.Tombstone || len(progress.Payload) > productListingProjectionMaxCursor ||
			json.Unmarshal(progress.Payload, &state) != nil ||
			len(state.After) > productListingProjectionMaxCursor || len(state.Pending) > productRegistryListingDriftLiveBatch {
			return false, datastore.ErrRepairRequired
		}
	}
	last := ""
	for _, key := range state.Pending {
		if key == "" || key <= last || key > state.After || len(key) > productListingProjectionMaxCursor {
			return false, datastore.ErrRepairRequired
		}
		last = key
	}
	if progress.Version == math.MaxInt64 {
		return false, datastore.ErrRepairRequired
	}
	change := func() (productRegistryChange, error) {
		raw, err := json.Marshal(state)
		if err != nil || len(raw) > productListingProjectionMaxCursor {
			return productRegistryChange{}, datastore.ErrRepairRequired
		}
		return productRegistryChange{Expected: progress.Version, Entry: productRegistryEntry{
			Key: progressKey, Version: progress.Version + 1, Payload: raw,
		}}, nil
	}
	if len(state.Pending) == 0 {
		limit := productRegistryListingDriftLiveBatch
		if kind == productRegistryAuthority {
			limit = productRegistryListingDriftBatchSize
		}
		entries, err := scan(ctx, kind, state.After, limit)
		if err != nil {
			return false, err
		}
		if len(entries) > limit {
			return false, datastore.ErrRepairRequired
		}
		for _, entry := range entries {
			if entry.Key.Kind != kind || entry.Key.Key <= state.After ||
				len(entry.Key.Key) > productListingProjectionMaxCursor ||
				(kind == productRegistryAuthority && entry.Version < 1) {
				return false, datastore.ErrRepairRequired
			}
			state.After = entry.Key.Key
			if kind != productRegistryAuthority || !entry.Tombstone {
				state.Pending = append(state.Pending, entry.Key.Key)
				if len(state.Pending) == productRegistryListingDriftLiveBatch {
					break
				}
			}
		}
		if len(entries) == 0 {
			state.After = ""
		}
		next, err := change()
		if err != nil {
			return false, err
		}
		err = store.write(ctx, fence, []productRegistryChange{next})
		return len(entries) == 0 && err == nil, err
	}

	key := productRegistryKey{productRegistryAuthority, state.Pending[0]}
	var authority, listing productRegistryEntry
	var authorityErr, listingErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		authority, authorityErr = productRegistryReadOptional(ctx, store, key)
	}()
	go func() {
		defer wg.Done()
		listing, listingErr = store.read(ctx, productRegistryKey{productRegistryListing, key.Key})
	}()
	wg.Wait()
	if authorityErr != nil {
		return false, authorityErr
	}
	missingListing := errors.Is(listingErr, datastore.ErrNotFound)
	malformedListing := errors.Is(listingErr, datastore.ErrRepairRequired)
	if listingErr != nil && !missingListing && !malformedListing {
		return false, listingErr
	}
	needsListing := authority.Version > 0 && !authority.Tombstone
	listingMatches := !missingListing && !malformedListing && listing.Version > 0 &&
		!listing.Tombstone && listing.Version == authority.Version && bytes.Equal(listing.Payload, authority.Payload)
	state.Pending = state.Pending[1:]
	next, err := change()
	if err != nil {
		return false, err
	}
	if (needsListing && !listingMatches) || (!needsListing && !missingListing) {
		err = repairProductRegistryListingWithProgress(ctx, fence, key, authority, &next, execute)
	} else {
		err = store.write(ctx, fence, []productRegistryChange{next})
	}
	return false, err
}

func (s *scyllaDatastore) scanProductRegistryListingDrift(ctx context.Context, kind, after string, limit int) ([]productRegistryEntry, error) {
	if (kind != productRegistryAuthority && kind != productRegistryListing) || limit < 1 || limit > productRegistryListingDriftBatchSize {
		return nil, datastore.ErrInvalidArgument
	}
	columns := "entry_key,version,tombstone"
	statement := "SELECT " + columns + " FROM " + productRegistryTable +
		" WHERE registry_id=? AND entry_kind=?"
	args := []any{productRegistryID, kind}
	if after != "" {
		statement += " AND entry_key>?"
		args = append(args, after)
	}
	args = append(args, limit)
	iter := s.session.Session.Query(statement+" LIMIT ?", args...).WithContext(ctx).
		Consistency(gocql.Serial).PageSize(limit).Iter()
	var entries []productRegistryEntry
	for {
		entry := productRegistryEntry{Key: productRegistryKey{Kind: kind}}
		if !iter.Scan(&entry.Key.Key, &entry.Version, &entry.Tombstone) {
			break
		}
		entries = append(entries, entry)
	}
	return entries, iter.Close()
}
