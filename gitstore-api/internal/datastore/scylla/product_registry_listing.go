// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productRegistryListBounds struct {
	lower, upper                   string
	lowerInclusive, upperInclusive bool
}

const productRegistryListingBatchSize = projectionListLookupBudget / projectionListQueryBudget
const productRegistryListingCheckpointPrefix = "listing-scan/"

// Scan proofs are a renewable cache, never retained resource authority.
const productRegistryListingCheckpointTTL = 3600

type productRegistryListingBudget struct {
	queries    int
	lookups    int
	mu         sync.Mutex
	progressMu sync.Mutex
}

func (b *productRegistryListingBudget) takeLookup() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.lookups >= projectionListLookupBudget {
		return datastore.ErrProjectionNotReady
	}
	b.lookups++
	return nil
}

type productRegistryListingScan struct {
	anchor      *categoryProductRow
	initialized bool
	entry       productRegistryEntry
}

type productRegistryListingCheckpoint struct {
	Through   categoryProductRow `json:"through"`
	Exhausted bool               `json:"exhausted"`
}

func productRegistryListingCheckpointKey(
	namespace gocql.UUID, shard int8, window productRegistryListBounds, backward bool,
	snapshot productRegistryNamespaceListingSnapshot,
) productRegistryKey {
	local := snapshot.mutations[shard]
	identity := fmt.Sprintf("%v|%d|%d|%d|%d|%s|%d|%s|%t|%s|%t|%t",
		snapshot.registry, snapshot.importRevision, snapshot.barrierRevision, snapshot.namespaceBirth,
		snapshot.fences[shard], local.generation, local.revision,
		window.lower, window.lowerInclusive, window.upper, window.upperInclusive, backward)
	return productRegistryKey{productRegistryProgress,
		fmt.Sprintf("%s%s/%02d/%x", productRegistryListingCheckpointPrefix, namespace, shard, sha256.Sum256([]byte(identity)))}
}

// Only a contiguous tombstone-only interval may be skipped. Checkpoints are
// bound to the Namespace revision and lifecycle/baseline snapshot, so a new
// Product inserted inside a previously scanned interval invalidates the skip.
// Mixed batches start another interval after their last physical row: retries
// still rediscover every live row before that interval using ordinary A reads.
func readProductRegistryListingWithProgress(
	ctx context.Context, store productRegistryAuthorityStore, namespace gocql.UUID, shard int8,
	bounds productListingBounds, position *categoryProductRow, backward bool,
	snapshot productRegistryNamespaceListingSnapshot, scan *productRegistryListingScan,
	budget *productRegistryListingBudget,
	read func(context.Context, *categoryProductRow) ([]categoryProductRow, error),
) ([]categoryProductRow, error) {
	if shard < 0 || int(shard) >= productNamespaceShardCount || store == nil || scan == nil || budget == nil || read == nil {
		return nil, datastore.ErrInvalidArgument
	}
	// P receipts and their conditional registry guard share one Paxos partition.
	// Parallel turns within a page would contend with their own checkpoint CAS.
	budget.progressMu.Lock()
	defer budget.progressMu.Unlock()
	window, err := productRegistryListingBounds(namespace, shard, bounds, scan.anchor, backward)
	if err != nil {
		return nil, err
	}
	if !scan.initialized {
		if err := budget.takeLookup(); err != nil {
			return nil, err
		}
		key := productRegistryListingCheckpointKey(namespace, shard, window, backward, snapshot)
		scan.entry, err = productRegistryReadOptional(ctx, store, key)
		if err != nil {
			return nil, err
		}
		if scan.entry.Version > 0 {
			checkpoint, err := decodeProductRegistryListingCheckpoint(scan.entry, namespace, shard, window)
			if err != nil {
				return nil, err
			}
			if err := writeProductRegistryListingCheckpoint(ctx, store, namespace, shard, window, backward,
				snapshot.registry, scan, checkpoint, budget); err != nil {
				return nil, err
			}
		}
		scan.initialized = true
	}
	if scan.entry.Version > 0 {
		checkpoint, err := decodeProductRegistryListingCheckpoint(scan.entry, namespace, shard, window)
		if err != nil {
			return nil, err
		}
		if checkpoint.Exhausted {
			return nil, nil
		}
		if position == nil || productRegistryListingPositionBeyond(checkpoint.Through, *position, backward) {
			position = &checkpoint.Through
		}
	}
	rows, err := read(ctx, position)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	if len(rows) > productRegistryListingBatchSize {
		return nil, datastore.ErrRepairRequired
	}
	last := rows[len(rows)-1]
	for _, row := range rows {
		if row.State != "RETIRED" {
			scan.anchor, scan.initialized = &last, false
			return rows, nil
		}
	}
	if err := writeProductRegistryListingCheckpoint(ctx, store, namespace, shard, window, backward,
		snapshot.registry, scan,
		productRegistryListingCheckpoint{Through: last, Exhausted: len(rows) < productRegistryListingBatchSize}, budget); err != nil {
		return nil, err
	}
	return rows, nil
}

func decodeProductRegistryListingCheckpoint(
	entry productRegistryEntry, namespace gocql.UUID, shard int8, window productRegistryListBounds,
) (productRegistryListingCheckpoint, error) {
	var checkpoint productRegistryListingCheckpoint
	if entry.Tombstone || json.Unmarshal(entry.Payload, &checkpoint) != nil {
		return checkpoint, datastore.ErrRepairRequired
	}
	through, err := productRegistryAuthorityKey(namespace, checkpoint.Through.ProductUID, checkpoint.Through.CreationTimestamp)
	if err != nil || checkpoint.Through.State != "RETIRED" || checkpoint.Through.Shard != shard ||
		through.Key < window.lower || through.Key > window.upper ||
		(through.Key == window.lower && !window.lowerInclusive) ||
		(through.Key == window.upper && !window.upperInclusive) {
		return checkpoint, datastore.ErrRepairRequired
	}
	return checkpoint, nil
}

func productRegistryListingPositionBeyond(current, previous categoryProductRow, backward bool) bool {
	if backward {
		return categoryProductRowBefore(previous, current)
	}
	return categoryProductRowBefore(current, previous)
}

func writeProductRegistryListingCheckpoint(
	ctx context.Context, store productRegistryAuthorityStore, namespace gocql.UUID, shard int8,
	window productRegistryListBounds, backward bool, fence productRegistryFence,
	scan *productRegistryListingScan, checkpoint productRegistryListingCheckpoint, budget *productRegistryListingBudget,
) error {
	for range 4 {
		if scan.entry.Version > 0 {
			current, err := decodeProductRegistryListingCheckpoint(scan.entry, namespace, shard, window)
			if err != nil {
				return err
			}
			if current.Exhausted || productRegistryListingPositionBeyond(current.Through, checkpoint.Through, backward) {
				checkpoint = current
			}
		}
		if err := budget.takeLookup(); err != nil {
			return err
		}
		change, err := productRegistryNextChange(scan.entry, checkpoint, false)
		if err != nil {
			return err
		}
		err = store.write(ctx, fence, []productRegistryChange{change})
		if err == nil {
			scan.entry = change.Entry
			return nil
		}
		if err != datastore.ErrConflict {
			return errors.Join(datastore.ErrProjectionNotReady, err)
		}
		// Another reader may have renewed or advanced this exact snapshot/window.
		// Reread before retrying so renewal never rolls newer progress backwards.
		if err := budget.takeLookup(); err != nil {
			return err
		}
		scan.entry, err = productRegistryReadOptional(ctx, store, scan.entry.Key)
		if err != nil {
			return err
		}
	}
	return errors.Join(datastore.ErrProjectionNotReady, datastore.ErrConflict)
}

func productRegistryListingProbeBounds(position *categoryProductRow, relation string) (productListingBounds, bool, error) {
	if position == nil {
		return productListingBounds{}, false, datastore.ErrInvalidArgument
	}
	bound := *position
	bound.State = ""
	if strings.HasSuffix(relation, "=") {
		bound.State = cursorInclusiveState
	}
	switch strings.TrimSuffix(relation, "=") {
	case ">":
		return productListingBounds{before: &bound}, true, nil
	case "<":
		return productListingBounds{after: &bound}, false, nil
	default:
		return productListingBounds{}, false, datastore.ErrInvalidArgument
	}
}

func productRegistryListingBounds(namespace gocql.UUID, shard int8, bounds productListingBounds, position *categoryProductRow, backward bool) (productRegistryListBounds, error) {
	if namespace == (gocql.UUID{}) || shard < 0 || int(shard) >= productNamespaceShardCount {
		return productRegistryListBounds{}, datastore.ErrInvalidArgument
	}
	prefix := fmt.Sprintf("%s/%02d/", namespace.String(), shard)
	result := productRegistryListBounds{lower: prefix, upper: prefix + "~"}
	key := func(row *categoryProductRow) (string, error) {
		entry, err := productRegistryAuthorityKey(namespace, row.ProductUID, row.CreationTimestamp)
		if err != nil {
			return "", err
		}
		_, suffix, ok := strings.Cut(entry.Key, "/")
		if !ok {
			return "", datastore.ErrRepairRequired
		}
		_, suffix, ok = strings.Cut(suffix, "/")
		if !ok {
			return "", datastore.ErrRepairRequired
		}
		return prefix + suffix, nil
	}
	lower := func(row *categoryProductRow, inclusive bool) error {
		if row == nil {
			return nil
		}
		candidate, err := key(row)
		if err != nil {
			return err
		}
		if candidate > result.lower || (candidate == result.lower && !inclusive) {
			result.lower, result.lowerInclusive = candidate, inclusive
		}
		return nil
	}
	upper := func(row *categoryProductRow, inclusive bool) error {
		if row == nil {
			return nil
		}
		candidate, err := key(row)
		if err != nil {
			return err
		}
		if candidate < result.upper || (candidate == result.upper && !inclusive) {
			result.upper, result.upperInclusive = candidate, inclusive
		}
		return nil
	}
	if err := lower(bounds.after, bounds.after != nil && bounds.after.State == cursorInclusiveState); err != nil {
		return result, err
	}
	if err := upper(bounds.before, bounds.before != nil && bounds.before.State == cursorInclusiveState); err != nil {
		return result, err
	}
	if backward {
		err := upper(position, false)
		return result, err
	}
	err := lower(position, false)
	return result, err
}

func (s *scyllaDatastore) readProductRegistryListingShard(
	ctx context.Context, namespace gocql.UUID, shard int8, bounds productListingBounds,
	position *categoryProductRow, backward bool, limit int,
) ([]categoryProductRow, error) {
	return scanProductRegistryListingShard(ctx, namespace, shard, bounds, position, backward, limit,
		func(ctx context.Context, window productRegistryListBounds, limit int) ([]productRegistryEntry, error) {
			lowerOp, upperOp, order := ">", "<", "ASC"
			if window.lowerInclusive {
				lowerOp = ">="
			}
			if window.upperInclusive {
				upperOp = "<="
			}
			if backward {
				order = "DESC"
			}
			query := "SELECT entry_key,version,payload,tombstone FROM " + productRegistryTable +
				" WHERE registry_id=? AND entry_kind=? AND entry_key" + lowerOp + "? AND entry_key" + upperOp +
				"? ORDER BY entry_key " + order + " LIMIT ?"
			// Quorum range reads intersect completed authority writes. The
			// namespace revision checks around the whole page exclude concurrent
			// supported writes; per-row claim snapshots still use serial reads.
			iter := s.session.Session.Query(query, productRegistryID, productRegistryAuthority, window.lower, window.upper, limit).
				WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit).Iter()
			entries := make([]productRegistryEntry, 0, limit)
			for {
				entry := productRegistryEntry{Key: productRegistryKey{Kind: productRegistryAuthority}}
				if !iter.Scan(&entry.Key.Key, &entry.Version, &entry.Payload, &entry.Tombstone) {
					break
				}
				entries = append(entries, entry)
			}
			if err := iter.Close(); err != nil {
				return nil, err
			}
			return entries, nil
		})
}

func scanProductRegistryListingShard(
	ctx context.Context, namespace gocql.UUID, shard int8, bounds productListingBounds,
	position *categoryProductRow, backward bool, limit int,
	read func(context.Context, productRegistryListBounds, int) ([]productRegistryEntry, error),
) ([]categoryProductRow, error) {
	window, err := productRegistryListingBounds(namespace, shard, bounds, position, backward)
	if err != nil {
		return nil, err
	}
	if limit < 1 || limit > 256 || read == nil {
		return nil, datastore.ErrInvalidArgument
	}
	if window.lower > window.upper || (window.lower == window.upper && (!window.lowerInclusive || !window.upperInclusive)) {
		return nil, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := read(ctx, window, limit)
	if err != nil {
		return nil, err
	}
	if len(entries) > limit {
		return nil, datastore.ErrRepairRequired
	}
	rows := make([]categoryProductRow, 0, len(entries))
	last := ""
	for _, entry := range entries {
		if entry.Key.Kind != productRegistryAuthority || entry.Version < 1 ||
			entry.Key.Key < window.lower || entry.Key.Key > window.upper ||
			(entry.Key.Key == window.lower && !window.lowerInclusive) ||
			(entry.Key.Key == window.upper && !window.upperInclusive) ||
			(last != "" && ((!backward && entry.Key.Key <= last) || (backward && entry.Key.Key >= last))) {
			return nil, datastore.ErrRepairRequired
		}
		last = entry.Key.Key
		image, err := productRegistryDecodeAuthority(entry)
		if err != nil || image.NamespaceUID != namespace || image.Shard != shard {
			return nil, datastore.ErrRepairRequired
		}
		row := categoryProductRow{CreationTimestamp: image.CreationTimestamp, ProductUID: image.UID, Shard: shard}
		if entry.Tombstone {
			row.State = "RETIRED"
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// Exhaustion and refill positions refer to physical authority rows, including
// retained tombstones. API cursors still refer to returned live Products.
func collectProductRegistryListingPage(
	ctx context.Context, backward bool, limit, shards, queryLimit int, budget *productRegistryListingBudget,
	fetch func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error),
	hydrate func(context.Context, categoryProductRow) (*datastore.Product, error),
) ([]*datastore.Product, *categoryProductRow, bool, error) {
	if limit < 1 || shards < 1 || queryLimit > projectionListQueryBudget || budget == nil ||
		budget.queries+shards > queryLimit {
		return nil, nil, false, datastore.ErrProjectionNotReady
	}
	type shardPage struct {
		rows []categoryProductRow
		next int
		end  bool
	}
	pages := make([]shardPage, shards)
	budget.queries += shards
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for shard := range pages {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := fetch(ctx, int8(shard), nil)
			if err == nil && len(rows) > productRegistryListingBatchSize {
				err = datastore.ErrRepairRequired
			}
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			pages[shard] = shardPage{rows: rows, end: len(rows) < productRegistryListingBatchSize}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, nil, false, firstErr
	}
	var items []*datastore.Product
	seen := make(map[string]struct{}, limit)
	var last *categoryProductRow
	finish := func(more bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
		if backward {
			reverseRows(items)
		}
		return items, last, more, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		selected := -1
		for shard := range pages {
			page := &pages[shard]
			if page.next == len(page.rows) && !page.end {
				if budget.queries >= queryLimit {
					return nil, nil, false, fmt.Errorf("%w: Product listing scan budget exhausted", datastore.ErrProjectionNotReady)
				}
				position := page.rows[len(page.rows)-1]
				rows, err := fetch(ctx, int8(shard), &position)
				budget.queries++
				if err != nil {
					return nil, nil, false, err
				}
				if len(rows) > productRegistryListingBatchSize {
					return nil, nil, false, datastore.ErrRepairRequired
				}
				*page = shardPage{rows: rows, end: len(rows) < productRegistryListingBatchSize}
			}
			if page.next == len(page.rows) {
				continue
			}
			if selected < 0 ||
				(backward && categoryProductRowBefore(page.rows[page.next], pages[selected].rows[pages[selected].next])) ||
				(!backward && categoryProductRowBefore(pages[selected].rows[pages[selected].next], page.rows[page.next])) {
				selected = shard
			}
		}

		if selected < 0 {
			return finish(false)
		}
		page := &pages[selected]
		row := page.rows[page.next]
		if row.State == "RETIRED" {
			page.next++
			continue
		}
		if row.State != "" {
			return nil, nil, false, datastore.ErrRepairRequired
		}
		if len(items) == limit {
			return finish(true)
		}
		page.next++
		if err := budget.takeLookup(); err != nil {
			return nil, nil, false, err
		}
		product, err := hydrate(ctx, row)
		if err != nil || product == nil {
			return nil, nil, false, errors.Join(datastore.ErrProjectionNotReady, err)
		}
		if _, duplicate := seen[product.UID]; duplicate {
			return nil, nil, false, datastore.ErrProjectionNotReady
		}
		seen[product.UID] = struct{}{}
		items = append(items, product)
		last = &row
	}
}

func probeProductRegistryListing(
	ctx context.Context, shards int, budget *productRegistryListingBudget,
	fetch func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error),
	hydrate func(context.Context, categoryProductRow) (*datastore.Product, error),
) (bool, error) {
	if shards < 1 || budget == nil || fetch == nil || hydrate == nil {
		return false, datastore.ErrInvalidArgument
	}
	for shard := range shards {
		var position *categoryProductRow
		for {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if budget.queries >= projectionListQueryBudget {
				return false, datastore.ErrProjectionNotReady
			}
			rows, err := fetch(ctx, int8(shard), position)
			budget.queries++
			if err != nil {
				return false, err
			}
			if len(rows) > productRegistryListingBatchSize {
				return false, datastore.ErrRepairRequired
			}
			for _, row := range rows {
				if row.State == "RETIRED" {
					continue
				}
				if row.State != "" {
					return false, datastore.ErrRepairRequired
				}
				if err := budget.takeLookup(); err != nil {
					return false, err
				}
				product, err := hydrate(ctx, row)
				if err != nil || product == nil {
					return false, errors.Join(datastore.ErrProjectionNotReady, err)
				}
				return true, nil
			}
			if len(rows) < productRegistryListingBatchSize {
				break
			}
			last := rows[len(rows)-1]
			position = &last
		}
	}
	return false, nil
}

func productRegistryListingPageResult(
	ctx context.Context, items []*datastore.Product, _ *categoryProductRow, more bool,
	page datastore.PageParams, bounds productListingBounds,
	probe func(context.Context, *categoryProductRow, string) (bool, error),
) (*datastore.PageResult[datastore.Product], error) {
	result := buildPageResult(items, page.Limit(), datastore.PageParams{First: page.First, Last: page.Last})
	if len(items) != 0 {
		result.StartCursor = &datastore.PageCursor{CreatedAt: items[0].CreationTimestamp, ID: items[0].UID}
		end := items[len(items)-1]
		result.EndCursor = &datastore.PageCursor{CreatedAt: end.CreationTimestamp, ID: end.UID}
	}
	if more {
		if len(items) == 0 {
			return nil, datastore.ErrProjectionNotReady
		}
		if page.Last > 0 {
			result.HasPrevious = true
		} else {
			result.HasNext = true
		}
	}
	for _, item := range []struct {
		position *categoryProductRow
		relation string
		flag     *bool
	}{
		{bounds.after, ">=", &result.HasPrevious},
		{bounds.before, "<=", &result.HasNext},
	} {
		if item.position == nil || (item.relation == "<=" && page.Last == 0) || *item.flag {
			continue
		}
		relation := item.relation
		if item.position.State == cursorInclusiveState {
			relation = strings.TrimSuffix(relation, "=")
		}
		if probe == nil {
			return nil, datastore.ErrInvalidArgument
		}
		found, err := probe(ctx, item.position, relation)
		if err != nil {
			return nil, err
		}
		*item.flag = found
	}
	if len(items) == 0 {
		if result.HasPrevious && bounds.after != nil {
			result.StartCursor = inclusiveProductListingBound(bounds.after, true)
		}
		if result.HasNext && bounds.before != nil {
			result.EndCursor = inclusiveProductListingBound(bounds.before, false)
		}
	}
	if (result.HasPrevious && result.StartCursor == nil) || (result.HasNext && result.EndCursor == nil) {
		return nil, datastore.ErrProjectionNotReady
	}
	return result, ctx.Err()
}
