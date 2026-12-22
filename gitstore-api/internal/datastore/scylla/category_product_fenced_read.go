// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func categoryProductGuardReadEligibility(row categoryProductRow, namespaceUID gocql.UUID, epoch string) error {
	if row.State == "ABSENT" || row.State == "RETIRED" || row.NamespaceUID != namespaceUID {
		return datastore.ErrNotFound
	}
	if row.State != "ACTIVE" || row.ScopeToken == "" || row.ResourceVersion == "" {
		return datastore.ErrProjectionNotReady
	}
	if epoch == "" || categoryProductEpochValue(row.RecoveryEpoch) != epoch {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func categoryProductHeadMembership(head categoryProductHead, categoryUID, resourceVersion string) error {
	if head.ResourceVersion == "" || head.ResourceVersion != resourceVersion {
		return datastore.ErrProjectionNotReady
	}
	if !slices.Contains(head.Categories, categoryUID) {
		return datastore.ErrNotFound
	}
	return nil
}

type categoryProductReadGroups struct {
	rows   []categoryProductRow
	groups int
	limit  int
}

func (g *categoryProductReadGroups) add(row categoryProductRow) (bool, error) {
	if len(g.rows) == 0 || !scyllaTimestampEqual(g.rows[len(g.rows)-1].CreationTimestamp, row.CreationTimestamp) ||
		g.rows[len(g.rows)-1].ProductUID != row.ProductUID {
		if g.groups == g.limit {
			return false, nil
		}
		g.groups++
	}
	if len(g.rows) >= projectionListLookupBudget {
		return false, fmt.Errorf("%w: too many category product lifetime guards", datastore.ErrProjectionNotReady)
	}
	g.rows = append(g.rows, row)
	return true, nil
}

// collectCategoryProductPhysicalPage stops at a physical row boundary, rather
// than requiring an unbounded run of obsolete guards to fit in one request.
func collectCategoryProductPhysicalPage(
	ctx context.Context, namespace string, backward bool, limit, shardCount, shardPageSize int,
	fetch func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error),
	hydrate func(context.Context, categoryProductRow) (*datastore.Product, error),
) ([]*datastore.Product, *categoryProductRow, bool, error) {
	return collectCategoryProductPhysicalPageWithBudget(ctx, namespace, backward, limit, shardCount, shardPageSize,
		fetch, hydrate, &categoryProductPhysicalBudget{})
}

type categoryProductPhysicalBudget struct {
	queries, lookups int
	// The most recent scan's live positions, captured before any flag probes.
	itemCursors []*datastore.PageCursor
}

func collectCategoryProductPhysicalPageWithBudget(
	ctx context.Context, namespace string, backward bool, limit, shardCount, shardPageSize int,
	fetch func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error),
	hydrate func(context.Context, categoryProductRow) (*datastore.Product, error),
	budget *categoryProductPhysicalBudget,
) ([]*datastore.Product, *categoryProductRow, bool, error) {
	if limit <= 0 || shardCount <= 0 || shardCount > projectionListQueryBudget || shardPageSize <= 0 {
		return nil, nil, false, datastore.ErrInvalidArgument
	}
	limit = min(limit, datastore.MaxProductPageSize)
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	if budget.queries+shardCount > projectionListQueryBudget || budget.lookups >= projectionListLookupBudget {
		return nil, nil, false, datastore.ErrProjectionNotReady
	}
	budget.queries += shardCount
	type shardPage struct {
		rows []categoryProductRow
		next int
		end  bool
	}
	shards := make([]shardPage, shardCount)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for shard := range shards {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rows, err := fetch(ctx, int8(shard), nil)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			shards[shard] = shardPage{rows: rows, end: len(rows) < shardPageSize}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, nil, false, firstErr
	}
	type workItem struct {
		row     categoryProductRow
		product *datastore.Product
		err     error
		ready   chan struct{}
	}
	var pending []*workItem
	items := make([]*datastore.Product, 0, limit+1)
	itemCursors := make([]*datastore.PageCursor, 0, limit)
	seen := make(map[string]struct{}, limit+1)
	var last *categoryProductRow
	stopped, more := false, false
	defer wg.Wait()
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, false, err
		}
		for !stopped && len(pending) < productProjectionHydrationConcurrency && len(items)+len(pending) < limit+1 {
			selected := -1
			for shard := range shards {
				state := &shards[shard]
				if state.next == len(state.rows) && !state.end {
					if budget.queries >= projectionListQueryBudget {
						return nil, nil, false, datastore.ErrProjectionNotReady
					}
					position := state.rows[len(state.rows)-1]
					position.physicalCursor = true
					rows, err := fetch(ctx, int8(shard), &position)
					budget.queries++
					if err != nil {
						return nil, nil, false, err
					}
					*state = shardPage{rows: rows, end: len(rows) < shardPageSize}
				}
				if state.next == len(state.rows) {
					continue
				}
				if selected < 0 ||
					(backward && categoryProductPhysicalRowBefore(state.rows[state.next], shards[selected].rows[shards[selected].next])) ||
					(!backward && categoryProductPhysicalRowBefore(shards[selected].rows[shards[selected].next], state.rows[state.next])) {
					selected = shard
				}
			}
			if stopped {
				break
			}
			if selected < 0 {
				stopped = true
				break
			}
			if budget.lookups >= projectionListLookupBudget {
				return nil, nil, false, datastore.ErrProjectionNotReady
			}
			state := &shards[selected]
			work := &workItem{row: state.rows[state.next], ready: make(chan struct{})}
			state.next++
			budget.lookups++
			pending = append(pending, work)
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
		pending = pending[1:]
		if work.err != nil {
			if err := ctx.Err(); err != nil {
				return nil, nil, false, err
			}
			if errors.Is(work.err, datastore.ErrNotFound) {
				row := work.row
				row.physicalCursor = true
				last = &row
				continue
			}
			return nil, nil, false, fmt.Errorf("%w: hydrate listed product: %v", datastore.ErrProjectionNotReady, work.err)
		}
		if work.product != nil && work.product.UID == work.row.ProductUID.String() &&
			work.product.Namespace == namespace && work.product.CreationTimestamp.Equal(work.row.CreationTimestamp) {
			if _, duplicate := seen[work.product.UID]; duplicate {
				return nil, nil, false, fmt.Errorf("%w: duplicate product projection; repair stale projections", datastore.ErrProjectionNotReady)
			}
			seen[work.product.UID] = struct{}{}
			if len(items) == limit {
				more = true
				break
			}
			items = append(items, work.product)
			itemCursors = append(itemCursors, categoryProductPageCursor(work.row))
		} else {
			return nil, nil, false, fmt.Errorf("%w: category product projection mismatch", datastore.ErrProjectionNotReady)
		}
		row := work.row
		row.physicalCursor = true
		last = &row
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	if backward {
		reverseRows(items)
		slices.Reverse(itemCursors)
	}
	budget.itemCursors = itemCursors
	return items, last, more, nil
}

func categoryProductPhysicalRowBefore(left, right categoryProductRow) bool {
	if left.CreationTimestamp.Equal(right.CreationTimestamp) && left.ProductUID == right.ProductUID {
		return left.ScopeToken < right.ScopeToken
	}
	return categoryProductRowBefore(left, right)
}

func appendCategoryProductReadBound(stmt string, args []any, row *categoryProductRow, relation string) (string, []any) {
	return stmt + " AND (creation_timestamp,product_uid,scope_token) " + relation + " (?,?,?)",
		append(args, row.CreationTimestamp, row.ProductUID, row.ScopeToken)
}

func (s *scyllaDatastore) listFencedCategoryProducts(ctx context.Context, namespace, categoryUID string, page datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	page, err := page.BoundedProductPage()
	if err != nil {
		return nil, err
	}
	if err := s.requireProductDirtyAdmission(ctx); err != nil {
		return nil, err
	}
	epoch, err := s.BeginCategoryProductRead(ctx, namespace)
	if err != nil {
		return nil, err
	}
	namespaceUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if err != nil {
		return nil, err
	}
	limit := min(page.Limit(), datastore.DefaultPageSize)
	var after, before *categoryProductRow
	for _, bound := range []struct {
		cursor string
		dest   **categoryProductRow
	}{{page.After, &after}, {page.Before, &before}} {
		if bound.cursor == "" {
			continue
		}
		position, err := decodeCategoryProductPosition(bound.cursor)
		if err != nil {
			return nil, datastore.ErrInvalidArgument
		}
		*bound.dest = position
	}
	// All shard reads together return at most the fixed physical-row budget.
	budget := &categoryProductPhysicalBudget{}
	scan := func(backward bool, scanLimit int, after, before *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
		order := "DESC"
		if backward {
			order = "ASC"
		}
		shardPageSize := min(scanLimit+1, projectionListLookupBudget/projectionListQueryBudget)
		return collectCategoryProductPhysicalPageWithBudget(ctx, namespace, backward, scanLimit,
			categoryProductShardCount, shardPageSize,
			func(ctx context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
				stmt := "SELECT creation_timestamp,product_uid,namespace_uid,scope_token,state,resource_version,recovery_epoch FROM " +
					categoryProductsByCategoryTable + " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind=?"
				args := []any{namespace, categoryUID, shard, categoryProductLiveRowKind}
				lower, upper := after, before
				if position != nil {
					if backward {
						upper = position
					} else {
						lower = position
					}
				}
				for _, bound := range []struct {
					row      *categoryProductRow
					relation string
				}{{lower, "<"}, {upper, ">"}} {
					if bound.row == nil {
						continue
					}
					relation := bound.relation
					isRefillBound := position != nil && bound.row == position
					if !isRefillBound && inclusive {
						relation += "="
					}
					stmt, args = appendCategoryProductReadBound(stmt, args, bound.row, relation)
				}
				stmt += " ORDER BY creation_timestamp " + order + ",product_uid " + order + ",scope_token " + order + " LIMIT ?"
				args = append(args, shardPageSize)
				iter := s.session.Session.Query(stmt, args...).WithContext(ctx).Consistency(gocql.Quorum).PageSize(shardPageSize).Iter()
				rows := make([]categoryProductRow, 0, shardPageSize)
				var row categoryProductRow
				for iter.Scan(&row.CreationTimestamp, &row.ProductUID, &row.NamespaceUID, &row.ScopeToken, &row.State, &row.ResourceVersion, &row.RecoveryEpoch) {
					rows = append(rows, row)
					row = categoryProductRow{}
				}
				if err := iter.Close(); err != nil {
					return nil, fmt.Errorf("scylla: list fenced category product shard: %w", err)
				}
				return rows, nil
			},
			func(ctx context.Context, row categoryProductRow) (*datastore.Product, error) {
				if err := categoryProductGuardReadEligibility(row, namespaceUID, epoch); err != nil {
					return nil, err
				}
				head, err := s.readCategoryProductHead(ctx, namespaceUID, row.ProductUID)
				if err != nil {
					return nil, err
				}
				if head.ScopeToken != row.ScopeToken {
					return nil, datastore.ErrNotFound
				}
				if head.State != "LIVE" || head.ClaimGeneration < 1 || head.RegistrationRevision == "" ||
					!scyllaTimestampEqual(head.CreationTimestamp, row.CreationTimestamp) || head.Name == "" {
					return nil, datastore.ErrProjectionNotReady
				}
				product, err := s.getProductByKey(ctx, namespace, row.CreationTimestamp, row.ProductUID)
				if err != nil {
					return nil, err
				}
				if product.NamespaceUID != namespaceUID.String() || product.Name != head.Name ||
					!scyllaTimestampEqual(product.CreationTimestamp, row.CreationTimestamp) ||
					product.ResourceVersion != row.ResourceVersion {
					return nil, datastore.ErrProjectionNotReady
				}
				if err := categoryProductHeadMembership(head, categoryUID, product.ResourceVersion); err != nil {
					return nil, err
				}
				return product, nil
			}, budget)
	}
	result, err := categoryProductPhysicalPage(ctx, page, limit, after, before, budget, categoryProductShardCount, scan)
	if err != nil {
		return nil, err
	}
	if err := s.ValidateCategoryProductRead(ctx, namespace, epoch); err != nil {
		return nil, err
	}
	currentUID, err := s.categoryAncestorNamespaceUID(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if currentUID != namespaceUID {
		return nil, datastore.ErrConflict
	}
	return result, nil
}

func categoryProductPhysicalPage(
	ctx context.Context, page datastore.PageParams, limit int, after, before *categoryProductRow,
	budget *categoryProductPhysicalBudget, shardCount int,
	scan func(bool, int, *categoryProductRow, *categoryProductRow, bool) ([]*datastore.Product, *categoryProductRow, bool, error),
) (*datastore.PageResult[datastore.Product], error) {
	items, last, more, err := scan(page.Last > 0, limit, after, before, false)
	if err != nil {
		return nil, err
	}
	result := categoryProductPhysicalPageResult(items, last, more, limit, page)
	if budget != nil && len(items) > 0 && len(budget.itemCursors) == len(items) {
		result.ItemCursors = budget.itemCursors
		result.StartCursor = result.ItemCursors[0]
		result.EndCursor = result.ItemCursors[len(items)-1]
	}
	if len(items) == 0 {
		result.HasNext, result.HasPrevious = false, false
		return result, nil
	}
	if err := categoryProductPhysicalPageFlags(ctx, result, page, after, before, budget, shardCount, scan); err != nil {
		return nil, err
	}
	return result, nil
}

func categoryProductPhysicalPageResult(items []*datastore.Product, last *categoryProductRow, more bool, limit int, page datastore.PageParams) *datastore.PageResult[datastore.Product] {
	result := buildPageResult(items, limit, datastore.PageParams{First: page.First, Last: page.Last})
	if len(result.Items) != 0 {
		first, final := result.Items[0], result.Items[len(result.Items)-1]
		result.StartCursor = &datastore.PageCursor{CreatedAt: first.CreationTimestamp, ID: first.UID}
		result.EndCursor = &datastore.PageCursor{CreatedAt: final.CreationTimestamp, ID: final.UID}
	}
	if page.Last > 0 {
		result.HasPrevious = more
	} else {
		result.HasNext = more
	}
	return result
}

func categoryProductPhysicalPageFlags(
	ctx context.Context, result *datastore.PageResult[datastore.Product], page datastore.PageParams,
	after, before *categoryProductRow,
	budget *categoryProductPhysicalBudget, shardCount int,
	scan func(bool, int, *categoryProductRow, *categoryProductRow, bool) ([]*datastore.Product, *categoryProductRow, bool, error),
) error {
	for _, probe := range []struct {
		position *categoryProductRow
		backward bool
		flag     *bool
	}{
		{after, true, &result.HasPrevious},
		{before, false, &result.HasNext},
	} {
		if probe.position == nil || (!probe.backward && page.Last == 0) || *probe.flag {
			continue
		}
		// Exhaustion cannot establish absence; the caller requires a safe
		// main-scan boundary before returning this conservative flag.
		if budget != nil && (budget.queries+shardCount > projectionListQueryBudget || budget.lookups >= projectionListLookupBudget) {
			return datastore.ErrProjectionNotReady
		}
		var lower, upper *categoryProductRow
		position := *probe.position
		position.State = ""
		if probe.backward {
			upper = &position
		} else {
			lower = &position
		}
		found, _, more, err := scan(probe.backward, 1, lower, upper, true)
		if err != nil {
			return err
		}
		*probe.flag = len(found) != 0 || more
	}
	return ctx.Err()
}
