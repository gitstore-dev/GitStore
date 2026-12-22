// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func collectCategoryProductPage(
	ctx context.Context, namespace string, backward bool, limit int, position *categoryProductRow,
	fetch func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error),
	hydrate func(context.Context, string) (*datastore.Product, error),
) ([]*datastore.Product, error) {
	if limit <= 0 {
		return nil, datastore.ErrInvalidArgument
	}
	limit = min(limit, datastore.MaxProductPageSize)
	return collectProductProjectionPage(ctx, namespace, backward, limit, position, categoryProductShardCount, limit+1, fetch,
		func(ctx context.Context, row categoryProductRow) (*datastore.Product, error) {
			return hydrate(ctx, row.ProductUID.String())
		})
}

func TestCategoryProductUUIDNativeOrder(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	row := func(uid, scope string) categoryProductRow {
		return categoryProductRow{CreationTimestamp: created, ProductUID: mustParseUUID(uid), ScopeToken: scope}
	}
	ordered := []categoryProductRow{
		row("ffffffff-0000-1000-8000-000000000001", "a"),
		row("ffffffff-0000-1000-8000-000000000002", "a"),
		row("00000000-0001-1000-8000-000000000001", "a"),
		row("00000000-0000-4000-8000-000000000001", "a"),
		row("80000000-0000-4000-8000-000000000001", "a"),
	}
	for i := range ordered {
		for j := range ordered {
			require.Equal(t, i < j, categoryProductRowBefore(ordered[i], ordered[j]), "rows %d and %d", i, j)
		}
	}
	laterScope := ordered[0]
	laterScope.ScopeToken = "b"
	require.True(t, categoryProductPhysicalRowBefore(ordered[0], laterScope))
	require.False(t, categoryProductPhysicalRowBefore(laterScope, ordered[0]))
}

func TestProductProjectionMixedUUIDShardResume(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	// Native descending order, deliberately independent of the production comparator.
	rows := []categoryProductRow{
		{CreationTimestamp: created, ProductUID: mustParseUUID("00000000-0000-4000-8000-000000000001"), Shard: 0},
		{CreationTimestamp: created, ProductUID: mustParseUUID("00000000-0001-1000-8000-000000000001"), Shard: 1},
		{CreationTimestamp: created, ProductUID: mustParseUUID("ffffffff-0000-1000-8000-000000000001"), Shard: 0},
	}
	for _, backward := range []bool{false, true} {
		name := "forward"
		if backward {
			name = "backward"
		}
		t.Run(name, func(t *testing.T) {
			var cursor *categoryProductRow
			for step := range rows {
				want := step
				if backward {
					want = len(rows) - 1 - step
				}
				items, err := collectProductProjectionPage(t.Context(), "shop", backward, 1, cursor, 64, 1,
					func(_ context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
						bound := -1
						if backward {
							bound = len(rows)
						}
						if position != nil {
							for i := range rows {
								if rows[i].ProductUID == position.ProductUID {
									bound = i
									break
								}
							}
						}
						for offset := range rows {
							i := offset
							if backward {
								i = len(rows) - 1 - offset
							}
							if rows[i].Shard == shard && ((!backward && i > bound) || (backward && i < bound)) {
								return []categoryProductRow{rows[i]}, nil
							}
						}
						return nil, nil
					}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
						return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
					})
				require.NoError(t, err)
				require.NotEmpty(t, items)
				selected := items[0]
				if backward {
					selected = items[len(items)-1]
				}
				require.Equal(t, rows[want].ProductUID.String(), selected.UID)
				cursor = &rows[want]
			}
		})
	}
}

func TestCategoryProductPhysicalMixedUUIDShardResume(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rows := []categoryProductRow{
		{CreationTimestamp: created, ProductUID: mustParseUUID("00000000-0000-4000-8000-000000000001"), ScopeToken: "live", Shard: 0},
		{CreationTimestamp: created, ProductUID: mustParseUUID("00000000-0001-1000-8000-000000000001"), ScopeToken: "z", Shard: 1},
		{CreationTimestamp: created, ProductUID: mustParseUUID("00000000-0001-1000-8000-000000000001"), ScopeToken: "a", Shard: 1},
		{CreationTimestamp: created, ProductUID: mustParseUUID("ffffffff-0000-1000-8000-000000000001"), ScopeToken: "live", Shard: 0},
	}
	index := func(position *categoryProductRow, fallback int) int {
		if position != nil {
			for i, row := range rows {
				if row.ProductUID == position.ProductUID && row.ScopeToken == position.ScopeToken {
					return i
				}
			}
		}
		return fallback
	}
	for _, backward := range []bool{false, true} {
		name := "forward"
		if backward {
			name = "backward"
		}
		t.Run(name, func(t *testing.T) {
			var cursor *categoryProductRow
			for step := range 3 {
				want := []int{0, 1, 3}[step]
				fallback := -1
				if backward {
					want = []int{3, 1, 0}[step]
					fallback = len(rows)
				}
				bound := index(cursor, fallback)
				budget := &categoryProductPhysicalBudget{}
				items, _, more, err := collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", backward, 1, 64, 1,
					func(_ context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
						local := index(position, fallback)
						for offset := range rows {
							i := offset
							if backward {
								i = len(rows) - 1 - offset
							}
							if rows[i].ScopeToken != "a" && rows[i].Shard == shard && ((!backward && i > bound && i > local) ||
								(backward && i < bound && i < local)) {
								return []categoryProductRow{rows[i]}, nil
							}
						}
						return nil, nil
					}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
						return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
					}, budget)
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.Equal(t, rows[want].ProductUID.String(), items[0].UID)
				require.Equal(t, step < 2, more)
				require.Len(t, budget.itemCursors, 1)
				cursor, err = decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(budget.itemCursors[0]))
				require.NoError(t, err)
				require.Equal(t, rows[want].ScopeToken, cursor.ScopeToken)
			}
		})
	}
	for _, backward := range []bool{false, true} {
		bound, want := 1, 2
		if backward {
			bound, want = 2, 1
		}
		budget := &categoryProductPhysicalBudget{}
		items, _, _, err := collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", backward, 1, 64, 1,
			func(_ context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
				fallback := -1
				if backward {
					fallback = len(rows)
				}
				local := index(position, fallback)
				for _, i := range []int{1, 2} {
					if shard == 1 && ((!backward && i > bound && i > local) ||
						(backward && i < bound && i < local)) {
						return []categoryProductRow{rows[i]}, nil
					}
				}
				return nil, nil
			}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
				return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
			}, budget)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Len(t, budget.itemCursors, 1)
		cursor, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(budget.itemCursors[0]))
		require.NoError(t, err)
		require.Equal(t, rows[want].ScopeToken, cursor.ScopeToken)
		require.Equal(t, backward, categoryProductPhysicalRowBefore(rows[bound], *cursor))
	}
}

func TestCategoryProductPhysicalPageSkipsRetiredAndStaleLifetimeRows(t *testing.T) {
	namespaceUID := mustParseUUID("11111111-1111-4111-8111-111111111111")
	foreignNamespaceUID := mustParseUUID("22222222-2222-4222-8222-222222222222")
	epoch := "current-epoch"
	created := []time.Time{
		time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
	var uids [3]gocql.UUID
	rows := make([]categoryProductRow, 0, 6)
	for index, timestamp := range created {
		uids[index][15] = byte(index + 1)
		active := categoryProductRow{
			CreationTimestamp: timestamp, ProductUID: uids[index], NamespaceUID: namespaceUID,
			ScopeToken: "a-live", State: "ACTIVE", ResourceVersion: "1", RecoveryEpoch: &epoch,
		}
		rows = append(rows, active)
		switch index {
		case 0:
			retired := active
			retired.ScopeToken, retired.State = "z-retired", "RETIRED"
			retired.ResourceVersion, retired.RecoveryEpoch = "", nil
			rows = append(rows, retired)
		case 1:
			foreign := active
			foreign.NamespaceUID, foreign.ScopeToken = foreignNamespaceUID, "z-foreign"
			rows = append(rows, foreign)
		case 2:
			oldLifetime := active
			oldLifetime.ScopeToken = "z-old-lifetime"
			rows = append(rows, oldLifetime)
		}
	}

	for _, backward := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "backward"}[backward], func(t *testing.T) {
			ordered := append([]categoryProductRow(nil), rows...)
			sort.Slice(ordered, func(i, j int) bool {
				if backward {
					return categoryProductPhysicalRowBefore(ordered[i], ordered[j])
				}
				return categoryProductPhysicalRowBefore(ordered[j], ordered[i])
			})

			expected := []string{uids[0].String(), uids[1].String(), uids[2].String()}
			if backward {
				expected = []string{uids[2].String(), uids[1].String(), uids[0].String()}
			}
			var cursor *categoryProductRow
			var got []string
			for pageNumber := range len(expected) {
				budget := &categoryProductPhysicalBudget{}
				items, _, more, err := collectCategoryProductPhysicalPageWithBudget(
					t.Context(), "shop", backward, 1, 1, 2,
					func(_ context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
						if shard != 0 {
							return nil, nil
						}
						page := make([]categoryProductRow, 0, 2)
						bound := cursor
						if position != nil {
							bound = position
						}
						for _, row := range ordered {
							if bound != nil && ((!backward && !categoryProductPhysicalRowBefore(row, *bound)) ||
								(backward && !categoryProductPhysicalRowBefore(*bound, row))) {
								continue
							}
							page = append(page, row)
							if len(page) == 2 {
								break
							}
						}
						return page, nil
					},
					func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
						if err := categoryProductGuardReadEligibility(row, namespaceUID, epoch); err != nil {
							return nil, err
						}
						if row.ScopeToken != "a-live" {
							return nil, datastore.ErrNotFound
						}
						return &datastore.Product{
							UID: row.ProductUID.String(), Namespace: "shop",
							CreationTimestamp: row.CreationTimestamp, ResourceVersion: row.ResourceVersion,
						}, nil
					},
					budget,
				)
				require.NoError(t, err)
				require.Len(t, items, 1, "stale fencing rows must not hide the next live Product")
				require.Equal(t, expected[pageNumber], items[0].UID)
				got = append(got, items[0].UID)
				require.Len(t, budget.itemCursors, 1)
				cursor, err = decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(budget.itemCursors[0]))
				require.NoError(t, err)
				require.LessOrEqual(t, budget.queries, projectionListQueryBudget)
				require.LessOrEqual(t, budget.lookups, projectionListLookupBudget)
				require.Equal(t, pageNumber < len(expected)-1, more)
			}
			require.Equal(t, expected, got)
		})
	}
}

func TestCategoryProductShardIsStableAndBounded(t *testing.T) {
	uid := "00000000-0000-0000-0000-000000000001"
	got := categoryProductShard(uid)
	if got != categoryProductShard(uid) {
		t.Fatal("category product shard is not stable")
	}

	if got < 0 || got >= categoryProductShardCount {
		t.Fatalf("shard %d outside [0,%d)", got, categoryProductShardCount)
	}
}

func TestCategoryProductPendingSurvivesHeadRetry(t *testing.T) {
	head := categoryProductHead{Categories: []string{"a"}}
	pending, err := categoryProductNextPending(head, map[string]struct{}{"b": {}})
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, pending)

	head = categoryProductHead{Categories: []string{"b"}, CursorCategory: categoryProductPendingJSON(pending)}
	pending, err = categoryProductNextPending(head, map[string]struct{}{"b": {}})
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, pending, "a lost head acknowledgment must not forget the old target")
	pending, err = categoryProductNextPending(head, map[string]struct{}{"a": {}})
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, pending, "a newly wanted target must not be retired")

	head.CursorCategory = "not-json"
	_, err = categoryProductNextPending(head, nil)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	head.CursorCategory = `["a","a"]`
	_, err = categoryProductNextPending(head, nil)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductNamespaceShardsDistributeOneRepository(t *testing.T) {
	var counts [productNamespaceShardCount]int
	for i := range 100000 {
		var uid gocql.UUID
		uid[12], uid[13], uid[14], uid[15] = byte(i>>24), byte(i>>16), byte(i>>8), byte(i)
		shard := productNamespaceShard(uid.String())
		require.Equal(t, shard, productNamespaceShard(uid.String()))
		require.GreaterOrEqual(t, shard, int8(0))
		require.Less(t, int(shard), productNamespaceShardCount)
		counts[shard]++
	}
	for _, count := range counts {
		require.Greater(t, count, 1200)
		require.Less(t, count, 1900)
	}
}

func TestProductProjectionCapsPageBeforeMergeAllocation(t *testing.T) {
	created := time.Now().UTC().Truncate(time.Millisecond)
	for _, size := range []int{datastore.MaxProductPageSize + 1, math.MaxInt32, math.MaxInt} {
		for _, backward := range []bool{false, true} {
			items, err := collectProductProjectionPage(t.Context(), "shop", backward, size, nil, productNamespaceShardCount, datastore.MaxProductPageSize+3,
				func(_ context.Context, shard int8, _ *categoryProductRow) ([]categoryProductRow, error) {
					if shard != 0 {
						return nil, nil
					}
					rows := make([]categoryProductRow, datastore.MaxProductPageSize+2)
					for i := range rows {
						index := len(rows) - i
						if backward {
							index = i + 1
						}
						var uid gocql.UUID
						uid[14], uid[15] = byte(index>>8), byte(index)
						rows[i] = categoryProductRow{CreationTimestamp: created.Add(time.Duration(index) * time.Millisecond), ProductUID: uid}
					}
					return rows, nil
				}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
					return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
				})
			require.NoError(t, err)
			require.Len(t, items, datastore.MaxProductPageSize+1)
		}
	}
}

func TestProductPagesRejectNegativeSizesBeforeDatastoreAccess(t *testing.T) {
	store := &scyllaDatastore{}
	for _, page := range []datastore.PageParams{{First: -1}, {Last: math.MinInt}, {First: -1, Last: 1}, {First: 1, Last: -1}} {
		_, err := store.ListProducts(t.Context(), "shop", page)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		_, err = store.ListCategoryProducts(t.Context(), "shop", "category", page)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}

func TestProductPagesStillRequireProjectionReadiness(t *testing.T) {
	store := &scyllaDatastore{}
	for _, page := range []datastore.PageParams{{}, {First: 1}, {Last: 1}, {First: 1, Last: 2}, {First: math.MaxInt}} {
		_, err := store.ListProducts(t.Context(), "shop", page)
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		_, err = store.ListCategoryProducts(t.Context(), "shop", "category", page)
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	}
}

func TestProductListingRequiresNamespaceBeforeDatastoreAccess(t *testing.T) {
	store := &scyllaDatastore{}
	for _, page := range []datastore.PageParams{
		{},
		{First: 1},
		{Last: 1},
		{First: 1, NamespaceUID: "11111111-1111-4111-8111-111111111111"},
	} {
		result, err := store.ListProducts(t.Context(), "", page)
		require.Nil(t, result)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		require.ErrorContains(t, err, "Product listing requires a Namespace")
	}
}

func TestProductProjectionSmallPagesRefillSkewedShard(t *testing.T) {
	for _, backward := range []bool{false, true} {
		name := "forward"
		if backward {
			name = "backward"
		}
		t.Run(name, func(t *testing.T) {
			created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			var queries atomic.Int64
			items, err := collectProductProjectionPage(t.Context(), "shop", backward, 10, nil, productNamespaceShardCount, 2,
				func(_ context.Context, shard int8, cursor *categoryProductRow) ([]categoryProductRow, error) {
					queries.Add(1)
					if shard != 0 {
						return nil, nil
					}
					var rows []categoryProductRow
					for index := range 30 {
						i := 29 - index
						if backward {
							i = index
						}
						var uid gocql.UUID
						uid[15] = byte(i + 1)
						row := categoryProductRow{CreationTimestamp: created.Add(time.Duration(i) * time.Second), ProductUID: uid}
						if cursor != nil && ((backward && !categoryProductRowBefore(*cursor, row)) ||
							(!backward && !categoryProductRowBefore(row, *cursor))) {
							continue
						}
						rows = append(rows, row)
						if len(rows) == 2 {
							break
						}
					}
					return rows, nil
				}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
					if row.ProductUID[15] > 20 {
						return nil, datastore.ErrNotFound
					}
					return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
				})
			require.NoError(t, err)
			require.Len(t, items, 11)
			require.Greater(t, queries.Load(), int64(productNamespaceShardCount))
			require.LessOrEqual(t, queries.Load(), int64(projectionListQueryBudget))
			for i := 1; i < len(items); i++ {
				require.True(t, items[i].CreationTimestamp.Before(items[i-1].CreationTimestamp))
			}
			expected := byte(20)
			if backward {
				expected = 11
			}
			uid, err := gocql.ParseUUID(items[0].UID)
			require.NoError(t, err)
			require.Equal(t, expected, uid[15])
		})
	}
}

func TestProductProjectionHydrationIsBoundedAndOrdered(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "backward"}[backward], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			var calls, active, peak atomic.Int64
			started := make(chan struct{})
			items, err := collectProductProjectionPage(ctx, "shop", backward, 33, nil, productNamespaceShardCount, 64,
				func(_ context.Context, shard int8, _ *categoryProductRow) ([]categoryProductRow, error) {
					if shard != 0 {
						return nil, nil
					}
					rows := make([]categoryProductRow, 64)
					for i := range rows {
						rows[i].ProductUID[15] = byte(i + 1)
						rows[i].CreationTimestamp = created.Add(-time.Duration(i) * time.Second)
					}
					if backward {
						sort.Slice(rows, func(i, j int) bool { return categoryProductRowBefore(rows[i], rows[j]) })
					}
					return rows, nil
				}, func(ctx context.Context, row categoryProductRow) (*datastore.Product, error) {
					current := active.Add(1)
					defer active.Add(-1)
					for previous := peak.Load(); current > previous; previous = peak.Load() {
						if peak.CompareAndSwap(previous, current) {
							break
						}
					}
					call := calls.Add(1)
					if call == productProjectionHydrationConcurrency {
						close(started)
					}
					select {
					case <-started:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					select {
					case <-time.After(time.Duration(row.ProductUID[15]%3) * time.Millisecond):
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
				})
			require.NoError(t, err)
			require.Len(t, items, 34)
			require.Equal(t, int64(34), calls.Load(), "do not hydrate beyond the requested lookahead")
			require.Equal(t, int64(productProjectionHydrationConcurrency), peak.Load())
			require.Zero(t, active.Load(), "all hydration work must finish before returning")
			for i := 1; i < len(items); i++ {
				require.True(t, items[i].CreationTimestamp.Before(items[i-1].CreationTimestamp))
			}
		})
	}
}

func TestProductProjectionHydrationDoesNotWaitForSlowBatchTail(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "backward"}[backward], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			release := make(chan struct{})
			releaseTail := sync.OnceFunc(func() { close(release) })
			defer releaseTail()
			tailStarted, nextStarted := make(chan struct{}), make(chan struct{})
			uidAt := func(index int) byte {
				if backward {
					return byte(64 - index)
				}
				return byte(index + 1)
			}
			var calls, active atomic.Int64
			type outcome struct {
				items []*datastore.Product
				err   error
			}
			done := make(chan outcome, 1)
			go func() {
				items, err := collectProductProjectionPage(ctx, "shop", backward, 33, nil, 1, 64,
					func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
						rows := make([]categoryProductRow, 64)
						for index := range rows {
							rows[index].ProductUID[15] = uidAt(index)
							rows[index].CreationTimestamp = time.Unix(int64(64-uidAt(index)), 0)
						}
						return rows, nil
					}, func(ctx context.Context, row categoryProductRow) (*datastore.Product, error) {
						calls.Add(1)
						active.Add(1)
						defer active.Add(-1)
						if row.ProductUID[15] == uidAt(productProjectionHydrationConcurrency-1) {
							close(tailStarted)
							select {
							case <-release:
							case <-ctx.Done():
								return nil, ctx.Err()
							}
						}
						if row.ProductUID[15] == uidAt(productProjectionHydrationConcurrency) {
							close(nextStarted)
						}
						return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
					})
				done <- outcome{items: items, err: err}
			}()
			select {
			case <-tailStarted:
			case <-ctx.Done():
				t.Fatal("slow tail did not start")
			}
			select {
			case <-nextStarted:
			case <-time.After(time.Second):
				t.Error("completed hydration slots were not reused while the batch tail was blocked")
			}
			releaseTail()
			select {
			case result := <-done:
				require.NoError(t, result.err)
				require.Len(t, result.items, 34)
				require.Equal(t, int64(34), calls.Load(), "do not hydrate past the requested lookahead")
				require.Zero(t, active.Load())
				for index, product := range result.items {
					expected := index
					if backward {
						expected = 33 - index
					}
					var uid gocql.UUID
					uid[15] = uidAt(expected)
					require.Equal(t, uid.String(), product.UID)
				}
			case <-ctx.Done():
				t.Fatal("hydration did not finish after releasing the tail")
			}
		})
	}
}

func TestProductProjectionHydrationKeepsLateErrorsInProjectionOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstFailure, laterFailure := errors.New("earlier authority lookup"), errors.New("later authority lookup")
	release := make(chan struct{})
	releaseEarlier := sync.OnceFunc(func() { close(release) })
	defer releaseEarlier()
	laterFinished := make(chan struct{})
	var active atomic.Int64
	done := make(chan error, 1)
	go func() {
		items, err := collectProductProjectionPage(ctx, "shop", false, 33, nil, 1, 64,
			func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
				rows := make([]categoryProductRow, 64)
				for index := range rows {
					rows[index].ProductUID[15] = byte(index + 1)
					rows[index].CreationTimestamp = time.Unix(int64(64-index), 0)
				}
				return rows, nil
			}, func(ctx context.Context, row categoryProductRow) (*datastore.Product, error) {
				active.Add(1)
				defer active.Add(-1)
				switch row.ProductUID[15] {
				case productProjectionHydrationConcurrency + 1:
					select {
					case <-release:
						return nil, firstFailure
					case <-ctx.Done():
						return nil, ctx.Err()
					}
				case productProjectionHydrationConcurrency + 2:
					close(laterFinished)
					return nil, laterFailure
				default:
					return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
				}
			})
		if items != nil {
			err = errors.Join(err, errors.New("failed hydration returned a partial page"))
		}
		done <- err
	}()
	select {
	case <-laterFinished:
	case <-ctx.Done():
		t.Fatal("later failure did not finish before the earlier lookup")
	}
	select {
	case <-done:
		t.Fatal("hydration chose an out-of-order failure")
	default:
	}
	releaseEarlier()
	select {
	case err := <-done:
		require.ErrorIs(t, err, firstFailure)
		require.NotErrorIs(t, err, laterFailure)
		require.NotContains(t, err.Error(), "partial page")
		require.Zero(t, active.Load())
	case <-ctx.Done():
		t.Fatal("failed hydration did not join its callbacks")
	}
}

func TestProductProjectionHydrationJoinsCancellationAndErrors(t *testing.T) {
	failure := errors.New("authority unavailable")
	for _, cancelRequest := range []bool{false, true} {
		t.Run(map[bool]string{false: "failure", true: "cancelled"}[cancelRequest], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var active atomic.Int64
			started := make(chan struct{}, productProjectionHydrationConcurrency)
			release := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				items, err := collectProductProjectionPage(ctx, "shop", false, 33, nil, productNamespaceShardCount, 64,
					func(_ context.Context, shard int8, _ *categoryProductRow) ([]categoryProductRow, error) {
						if shard != 0 {
							return nil, nil
						}
						rows := make([]categoryProductRow, 64)
						for i := range rows {
							rows[i].ProductUID[15] = byte(i + 1)
							rows[i].CreationTimestamp = time.Unix(int64(64-i), 0)
						}
						return rows, nil
					}, func(ctx context.Context, row categoryProductRow) (*datastore.Product, error) {
						active.Add(1)
						defer active.Add(-1)
						started <- struct{}{}
						if !cancelRequest && row.ProductUID[15] == 1 {
							return nil, failure
						}
						select {
						case <-release:
							return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					})
				if items != nil {
					err = errors.Join(err, errors.New("failed hydration returned a partial page"))
				}
				done <- err
			}()
			for range productProjectionHydrationConcurrency {
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("bounded hydration cohort did not start")
				}
			}
			select {
			case <-done:
				t.Fatal("hydration returned while its callbacks were still running")
			default:
			}
			expected := failure
			if cancelRequest {
				expected = context.Canceled
				cancel()
			} else {
				close(release)
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, expected)
				require.NotContains(t, err.Error(), "partial page")
			case <-time.After(5 * time.Second):
				t.Fatal("hydration callbacks did not finish")
			}
			require.Zero(t, active.Load())
		})
	}
}

func TestProductProjectionHydrationExactLookupBudget(t *testing.T) {
	for _, extra := range []int{0, 1} {
		t.Run(map[int]string{0: "exhausted", 1: "more-candidates"}[extra], func(t *testing.T) {
			var lookups atomic.Int64
			items, err := collectProductProjectionPage(t.Context(), "shop", false, 10, nil, 1, projectionListLookupBudget+2,
				func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
					return make([]categoryProductRow, projectionListLookupBudget+extra), nil
				}, func(context.Context, categoryProductRow) (*datastore.Product, error) {
					lookups.Add(1)
					return nil, datastore.ErrNotFound
				})
			require.Equal(t, int64(projectionListLookupBudget), lookups.Load())
			if extra == 0 {
				require.NoError(t, err)
				require.Empty(t, items)
			} else {
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				require.Nil(t, items)
			}
		})
	}
}

func TestCategoryProductPageRefillsStaleShards(t *testing.T) {
	var rows [categoryProductShardCount][]categoryProductRow
	products := map[string]*datastore.Product{}
	created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for i := range 30 {
		var uid gocql.UUID
		uid[15] = byte(i + 1)
		row := categoryProductRow{CreationTimestamp: created.Add(-time.Duration(i) * time.Second), ProductUID: uid}
		shard := 0
		if i >= 12 {
			shard = i % 3
		}
		rows[shard] = append(rows[shard], row)
		if i < 10 {
			continue
		}
		products[uid.String()] = &datastore.Product{UID: uid.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}
		if i == 10 {
			products[uid.String()].Namespace = "foreign"
		}
		if i == 11 {
			products[uid.String()].CreationTimestamp = created
		}
	}
	read := func(page datastore.PageParams) *datastore.PageResult[datastore.Product] {
		t.Helper()
		var position *categoryProductRow
		cursor := page.After
		if page.Last > 0 {
			cursor = page.Before
		}
		if cursor != "" {
			parsed, err := parsePageCursor(cursor)
			require.NoError(t, err)
			uid, err := gocql.ParseUUID(parsed.ID)
			require.NoError(t, err)
			position = &categoryProductRow{CreationTimestamp: parsed.CreatedAt, ProductUID: uid}
		}
		var mu sync.Mutex
		queries := 0
		items, err := collectCategoryProductPage(t.Context(), "shop", page.Last > 0, page.Limit(), position,
			func(_ context.Context, shard int8, cursor *categoryProductRow) ([]categoryProductRow, error) {
				mu.Lock()
				queries++
				mu.Unlock()
				candidates := append([]categoryProductRow(nil), rows[shard]...)
				sort.Slice(candidates, func(i, j int) bool {
					if page.Last > 0 {
						return categoryProductRowBefore(candidates[i], candidates[j])
					}
					return categoryProductRowBefore(candidates[j], candidates[i])
				})
				result := make([]categoryProductRow, 0, page.Limit()+1)
				for _, row := range candidates {
					if cursor != nil && ((page.Last > 0 && !categoryProductRowBefore(*cursor, row)) ||
						(page.Last == 0 && !categoryProductRowBefore(row, *cursor))) {
						continue
					}
					result = append(result, row)
					if len(result) == page.Limit()+1 {
						break
					}
				}
				return result, nil
			}, func(_ context.Context, uid string) (*datastore.Product, error) {
				product, ok := products[uid]
				if !ok {
					return nil, datastore.ErrNotFound
				}
				return product, nil
			})
		require.NoError(t, err)
		require.GreaterOrEqual(t, queries, categoryProductShardCount)
		if cursor == "" && page.First > 0 {
			require.Greater(t, queries, categoryProductShardCount, "a stale hot shard must be refilled without skipping its live tail")
		}
		return buildPageResult(items, page.Limit(), page)
	}
	first := read(datastore.PageParams{First: 2})
	require.Len(t, first.Items, 2)
	require.True(t, first.HasNext)
	require.Equal(t, byte(13), mustParseUUID(first.Items[0].UID)[15])
	require.Equal(t, byte(14), mustParseUUID(first.Items[1].UID)[15])
	last := first.Items[1]
	second := read(datastore.PageParams{First: 2, After: encodeKeysetCursor(last.CreationTimestamp, last.UID)})
	require.Len(t, second.Items, 2)
	require.Equal(t, byte(15), mustParseUUID(second.Items[0].UID)[15])
	before := second.Items[0]
	backward := read(datastore.PageParams{Last: 2, Before: encodeKeysetCursor(before.CreationTimestamp, before.UID)})
	require.Equal(t, first.Items, backward.Items, "backward pagination must recover the exact forward window")
	require.False(t, backward.HasPrevious, "deleted rows are not evidence of another live page")
}

func TestCategoryProductPageRejectsDuplicateMembership(t *testing.T) {
	var uid gocql.UUID
	uid[15] = 1
	created := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	product := &datastore.Product{UID: uid.String(), Namespace: "shop", CreationTimestamp: created}
	for _, backward := range []bool{false, true} {
		items, err := collectCategoryProductPage(t.Context(), "shop", backward, 1, nil,
			func(_ context.Context, shard int8, _ *categoryProductRow) ([]categoryProductRow, error) {
				if shard < 2 {
					return []categoryProductRow{{ProductUID: uid, CreationTimestamp: created}}, nil
				}
				return nil, nil
			}, func(context.Context, string) (*datastore.Product, error) { return product, nil })
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.ErrorContains(t, err, "duplicate")
		require.Nil(t, items, "a duplicate lookahead cannot create a truncated page or false next-page flag")
	}
}

func TestCategoryProductPageErrorsAndWorkBudgets(t *testing.T) {
	for _, limit := range []int{1, datastore.DefaultPageSize} {
		t.Run(map[int]string{1: "query-budget", datastore.DefaultPageSize: "lookup-budget"}[limit], func(t *testing.T) {
			var queries, lookups atomic.Int64
			items, err := collectCategoryProductPage(t.Context(), "shop", false, limit, nil,
				func(_ context.Context, shard int8, _ *categoryProductRow) ([]categoryProductRow, error) {
					queries.Add(1)
					if shard != 0 {
						return nil, nil
					}
					// Persistently stale projections cannot create an unbounded scan.
					return make([]categoryProductRow, limit+1), nil
				}, func(context.Context, string) (*datastore.Product, error) {
					lookups.Add(1)
					return nil, datastore.ErrNotFound
				})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.Nil(t, items, "budget exhaustion must not return a success-shaped partial page")
			require.LessOrEqual(t, queries.Load(), int64(projectionListQueryBudget))
			require.LessOrEqual(t, lookups.Load(), int64(projectionListLookupBudget))
			if limit == 1 {
				require.Equal(t, int64(projectionListQueryBudget), queries.Load())
				require.ErrorContains(t, err, "query budget")
			} else {
				require.Equal(t, int64(projectionListLookupBudget), lookups.Load())
				require.ErrorContains(t, err, "lookup budget")
			}
		})
	}
	failure := errors.New("datastore unavailable")
	for _, failingStage := range []string{"shard", "hydrate"} {
		t.Run(failingStage, func(t *testing.T) {
			_, err := collectCategoryProductPage(t.Context(), "shop", false, 1, nil,
				func(_ context.Context, shard int8, _ *categoryProductRow) ([]categoryProductRow, error) {
					if failingStage == "shard" {
						return nil, failure
					}
					if shard == 0 {
						return []categoryProductRow{{}}, nil
					}
					return nil, nil
				}, func(context.Context, string) (*datastore.Product, error) { return nil, failure })
			require.ErrorIs(t, err, failure)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := collectCategoryProductPage(ctx, "shop", false, 1, nil,
		func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
			t.Fatal("cancelled reads must not start shard work")
			return nil, nil
		}, nil)
	require.ErrorIs(t, err, context.Canceled)
}
