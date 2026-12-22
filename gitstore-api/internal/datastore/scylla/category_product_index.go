// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const categoryProductsByCategoryTable = "category_product_fences_by_category"
const categoryProductsByProductTable = "category_product_material_by_product"

const categoryProductShardCount = 32

func categoryProductShard(uid string) int8 {
	return catalogUIDShard(uid, categoryProductShardCount)
}

func catalogUIDShard(uid string, count uint32) int8 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(uid))
	return int8(h.Sum32() % count)
}

type categoryProductRow struct {
	CreationTimestamp time.Time  `db:"creation_timestamp"`
	ProductUID        gocql.UUID `db:"product_uid"`
	Shard             int8       `db:"shard"`
	State             string     `db:"state"`
	NamespaceUID      gocql.UUID `db:"namespace_uid"`
	ScopeToken        string     `db:"scope_token"`
	ResourceVersion   string     `db:"resource_version"`
	RecoveryEpoch     *string    `db:"recovery_epoch"`
	physicalCursor    bool
}
type categoryProductReverseRow struct {
	CategoryUID       string    `db:"category_uid"`
	Shard             int8      `db:"shard"`
	ResourceVersion   string    `db:"resource_version"`
	RecoveryEpoch     *string   `db:"recovery_epoch"`
	ScopeToken        string    `db:"scope_token"`
	CreationTimestamp time.Time `db:"creation_timestamp"`
}

// ReplaceCategoryProductMembership replaces the small, resolved ancestor set
// for one Product. Product status is the authoritative fenced write; this
// projection operation is idempotent and repairable after a partial failure.
func (s *scyllaDatastore) ReplaceCategoryProductMembership(ctx context.Context, product *datastore.Product, categoryUIDs []string) error {
	return s.replaceFencedCategoryProducts(ctx, product, categoryUIDs)
}

func (s *scyllaDatastore) replaceCategoryProductMembership(ctx context.Context, product *datastore.Product, categoryUIDs []string, recoveryEpoch string) error {
	if product == nil {
		return datastore.ErrInvalidArgument
	}
	return s.replaceFencedCategoryProductMembership(ctx, product, categoryUIDs, recoveryEpoch)
}

const categoryProductWriteAttempts = 5

func (s *scyllaDatastore) deleteCategoryProductMembership(ctx context.Context, product *datastore.Product, uid gocql.UUID, row categoryProductReverseRow) error {
	return s.deleteFencedCategoryProductMembership(ctx, product, uid, row)
}

func (s *scyllaDatastore) fenceCategoryProductMembership(ctx context.Context, product *datastore.Product, uid gocql.UUID, written map[string]struct{}) error {
	if intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent); ok &&
		intent.Operation == "delete" && intent.ProductUID == uid && len(written) == 0 {
		var authorityUID gocql.UUID
		err := s.session.Session.Query("SELECT uid FROM products_by_namespace_uid_shard "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
			intent.NamespaceUID, intent.ProductShard, intent.CreationTimestamp, uid).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&authorityUID)
		if errors.Is(err, gocql.ErrNotFound) {
			return s.retireCategoryProductLifetime(ctx, product, intent.NamespaceUID, uid, intent.UIDClaimGeneration)
		}
		if err != nil {
			return err
		}
	}
	latest, err := s.getProductByKey(ctx, product.Namespace, product.CreationTimestamp, uid)
	if errors.Is(err, datastore.ErrNotFound) {
		for categoryUID := range written {
			if err := s.deleteCategoryProductMembership(ctx, product, uid, categoryProductReverseRow{
				CategoryUID: categoryUID, Shard: categoryProductShard(product.UID), ResourceVersion: product.ResourceVersion,
			}); err != nil {
				return err
			}
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("scylla: re-read product for category membership fence: %w", err)
	}
	if latest.ResourceVersion == product.ResourceVersion {
		return nil
	}
	var status catalog.ProductStatus
	if err := json.Unmarshal(latest.Status, &status); err != nil {
		return fmt.Errorf("scylla: decode product category fence status: %w", err)
	}
	current := map[string]struct{}{}
	if status.Resolved != nil && status.Resolved.Category != nil {
		for _, name := range status.Resolved.Category.Path {
			category, getErr := s.GetCategoryTaxonomyByName(ctx, latest.Namespace, name)
			if errors.Is(getErr, datastore.ErrNotFound) {
				continue
			}
			if getErr != nil {
				return fmt.Errorf("scylla: resolve category for membership fence: %w", getErr)
			}
			current[category.UID] = struct{}{}
		}
	}
	for categoryUID := range written {
		if _, retained := current[categoryUID]; !retained {
			if err := s.deleteCategoryProductMembership(ctx, latest, uid, categoryProductReverseRow{CategoryUID: categoryUID, Shard: categoryProductShard(latest.UID), ResourceVersion: product.ResourceVersion}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *scyllaDatastore) ListCategoryProducts(ctx context.Context, namespace, categoryUID string, page datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	return s.listFencedCategoryProducts(ctx, namespace, categoryUID, page)
}

func categoryProductRowBefore(left, right categoryProductRow) bool {
	if left.CreationTimestamp.Equal(right.CreationTimestamp) {
		return scyllaUUIDBefore(left.ProductUID, right.ProductUID)
	}
	return left.CreationTimestamp.Before(right.CreationTimestamp)
}

// Scylla UUIDType compares versions first; version 1 uses timestamp order.
func scyllaUUIDBefore(left, right gocql.UUID) bool {
	leftVersion, rightVersion := left[6]>>4, right[6]>>4
	if leftVersion != rightVersion {
		return leftVersion < rightVersion
	}
	if leftVersion == 1 {
		for _, part := range [][2]int{{6, 8}, {4, 6}, {0, 4}, {8, 16}} {
			if cmp := bytes.Compare(left[part[0]:part[1]], right[part[0]:part[1]]); cmp != 0 {
				return cmp < 0
			}
		}
		return false
	}
	return bytes.Compare(left[:], right[:]) < 0
}

const productProjectionHydrationConcurrency = 16

func collectProductProjectionPage(
	ctx context.Context, namespace string, backward bool, limit int, position *categoryProductRow, shardCount, shardPageSize int,
	fetch func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error),
	hydrate func(context.Context, categoryProductRow) (*datastore.Product, error),
) ([]*datastore.Product, error) {
	if limit <= 0 {
		return nil, datastore.ErrInvalidArgument
	}
	limit = min(limit, datastore.MaxProductPageSize)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type shardPage struct {
		rows []categoryProductRow
		next int
		end  bool
	}
	shards := make([]shardPage, shardCount)
	var firstErr error
	var errMu sync.Mutex
	var wg sync.WaitGroup
	for shard := range shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := fetch(ctx, int8(shard), position)
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			shards[shard] = shardPage{rows: rows, end: len(rows) < shardPageSize}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	queries, lookups := shardCount, 0
	items := make([]*datastore.Product, 0, limit+1)
	seen := make(map[string]struct{}, limit+1)
	type pendingHydration struct {
		row     categoryProductRow
		product *datastore.Product
		err     error
		ready   chan struct{}
	}
	pending := make([]*pendingHydration, 0, productProjectionHydrationConcurrency)
	exhausted := false
	defer wg.Wait()
	for len(items) < limit+1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Pending rows reserve lookahead slots even when their lookups finish out of order.
		for !exhausted && len(pending) < productProjectionHydrationConcurrency && len(items)+len(pending) < limit+1 {
			selected := -1
			for shard := range shards {
				state := &shards[shard]
				if state.next == len(state.rows) && !state.end {
					if queries >= projectionListQueryBudget {
						return nil, fmt.Errorf("%w: product projection listing exceeds query budget; repair stale projections", datastore.ErrProjectionNotReady)
					}
					last := state.rows[len(state.rows)-1]
					rows, err := fetch(ctx, int8(shard), &last)
					queries++
					if err != nil {
						return nil, err
					}
					*state = shardPage{rows: rows, end: len(rows) < shardPageSize}
				}
				if state.next == len(state.rows) {
					continue
				}
				if selected < 0 ||
					(backward && categoryProductRowBefore(state.rows[state.next], shards[selected].rows[shards[selected].next])) ||
					(!backward && categoryProductRowBefore(shards[selected].rows[shards[selected].next], state.rows[state.next])) {
					selected = shard
				}
			}
			if selected < 0 {
				exhausted = true
				break
			}
			if lookups >= projectionListLookupBudget {
				return nil, fmt.Errorf("%w: product projection listing exceeds lookup budget; repair stale projections", datastore.ErrProjectionNotReady)
			}
			state := &shards[selected]
			work := &pendingHydration{row: state.rows[state.next], ready: make(chan struct{})}
			state.next++
			pending = append(pending, work)
			lookups++
			wg.Go(func() {
				work.product, work.err = hydrate(ctx, work.row)
				close(work.ready)
			})
		}
		if len(pending) == 0 {
			break
		}
		work := pending[0]
		<-work.ready
		copy(pending, pending[1:])
		pending[len(pending)-1] = nil
		pending = pending[:len(pending)-1]
		product, err, row := work.product, work.err, work.row
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("scylla: hydrate listed product: %w", err)
		}
		if product.UID == row.ProductUID.String() && product.Namespace == namespace && product.CreationTimestamp.Equal(row.CreationTimestamp) {
			if _, duplicate := seen[product.UID]; duplicate {
				return nil, fmt.Errorf("%w: duplicate product projection; repair stale projections", datastore.ErrProjectionNotReady)
			}
			seen[product.UID] = struct{}{}
			items = append(items, product)
		}
	}
	if backward {
		reverseRows(items)
	}
	return items, nil
}
