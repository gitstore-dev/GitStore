// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func TestCategoryProductLiveOnlySixtyFourShardRelayWalk(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			const shards, total = 64, 128
			created := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			live := make([][]categoryProductRow, shards)
			for i := range total {
				var uid gocql.UUID
				uid[14], uid[15] = byte((i+1)>>8), byte(i+1)
				live[i%shards] = append(live[i%shards], categoryProductRow{
					CreationTimestamp: created, ProductUID: uid, ScopeToken: "successor", State: "ACTIVE",
				})
			}
			var position *categoryProductRow
			var seen []string
			for turn := range 20 {
				var fetched, hydrated atomic.Int64
				budget := &categoryProductPhysicalBudget{}
				page := datastore.PageParams{First: 7}
				after, before := position, (*categoryProductRow)(nil)
				if backward {
					page, after, before = datastore.PageParams{Last: 7}, nil, position
				}
				result, err := categoryProductPhysicalPage(t.Context(), page, 7, after, before, budget, shards,
					func(reverse bool, limit int, lower, upper *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
						size := limit + 1
						return collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", reverse, limit, shards, size,
							func(_ context.Context, shard int8, refill *categoryProductRow) ([]categoryProductRow, error) {
								lo, hi := lower, upper
								if refill != nil {
									if reverse {
										hi = refill
									} else {
										lo = refill
									}
								}
								var rows []categoryProductRow
								for _, row := range live[shard] {
									equal := func(bound *categoryProductRow) bool {
										return bound != nil && !categoryProductPhysicalRowBefore(row, *bound) && !categoryProductPhysicalRowBefore(*bound, row)
									}
									if lo != nil && !categoryProductPhysicalRowBefore(row, *lo) && !(inclusive && refill == nil && equal(lo)) ||
										hi != nil && !categoryProductPhysicalRowBefore(*hi, row) && !(inclusive && refill == nil && equal(hi)) {
										continue
									}
									rows = append(rows, row)
								}
								slices.SortFunc(rows, func(a, b categoryProductRow) int {
									if categoryProductPhysicalRowBefore(a, b) {
										return -1
									}
									return 1
								})
								if !reverse {
									slices.Reverse(rows)
								}
								rows = rows[:min(size, len(rows))]
								fetched.Add(int64(len(rows)))
								return rows, nil
							}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
								hydrated.Add(1)
								return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
							}, budget)
					})
				if err != nil {
					t.Fatal(err)
				}
				if len(result.Items) == 0 || len(result.ItemCursors) != len(result.Items) ||
					result.StartCursor.ID != result.ItemCursors[0].ID || result.EndCursor.ID != result.ItemCursors[len(result.Items)-1].ID {
					t.Fatalf("strict Relay edge boundaries: %+v", result)
				}
				if budget.queries > projectionListQueryBudget || fetched.Load() > projectionListLookupBudget || hydrated.Load() > projectionListLookupBudget {
					t.Fatalf("unbounded LIVE work: queries=%d fetched=%d hydrated=%d", budget.queries, fetched.Load(), hydrated.Load())
				}
				if backward {
					for i := len(result.Items) - 1; i >= 0; i-- {
						seen = append(seen, result.Items[i].UID)
					}
				} else {
					for _, item := range result.Items {
						seen = append(seen, item.UID)
					}
				}
				cursor, more := result.EndCursor, result.HasNext
				if backward {
					cursor, more = result.StartCursor, result.HasPrevious
				}
				if !more {
					break
				}
				position, err = decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(cursor))
				if err != nil {
					t.Fatal(err)
				}
				if turn == 19 {
					t.Fatal("LIVE walk did not terminate")
				}
			}
			if len(seen) != total {
				t.Fatalf("skipped LIVE successors: got %d want %d", len(seen), total)
			}
			for i, got := range seen {
				n := total - i
				if backward {
					n = i + 1
				}
				var uid gocql.UUID
				uid[14], uid[15] = byte(n>>8), byte(n)
				if got != uid.String() {
					t.Fatalf("edge %d got %s want %s", i, got, uid.String())
				}
			}
		})
	}
}

func TestCategoryProductRelayPaginationIgnoresPermanentGuardPrefix(t *testing.T) {
	type physicalRow struct {
		kind string
		row  categoryProductRow
	}

	const guardCount = projectionListLookupBudget + 1
	created := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	physical := make([]physicalRow, 0, guardCount+3)
	for i := 1; i <= guardCount; i++ {
		var uid gocql.UUID
		uid[14], uid[15] = byte(i>>8), byte(i)
		physical = append(physical, physicalRow{
			kind: categoryProductGuardRowKind,
			row: categoryProductRow{
				CreationTimestamp: created, ProductUID: uid,
				ScopeToken: fmt.Sprintf("retired-%05d", i), State: "RETIRED",
			},
		})
	}
	for i := 1; i <= 3; i++ {
		var uid gocql.UUID
		uid[14], uid[15] = 0xff, byte(i)
		physical = append(physical, physicalRow{
			kind: categoryProductLiveRowKind,
			row: categoryProductRow{
				CreationTimestamp: created, ProductUID: uid,
				ScopeToken: fmt.Sprintf("live-%d", i), State: "ACTIVE",
			},
		})
	}

	// The production listing query binds row_kind=LIVE. Model that restriction
	// before the physical-page collector so permanent GUARD rows consume neither
	// scan budget nor cursor progress.
	fetch := func(reverse bool, limit int, lower, upper *categoryProductRow, inclusive bool, budget *categoryProductPhysicalBudget) ([]*datastore.Product, *categoryProductRow, bool, error) {
		return collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", reverse, limit, 1, 2,
			func(_ context.Context, _ int8, refill *categoryProductRow) ([]categoryProductRow, error) {
				lo, hi := lower, upper
				if refill != nil {
					if reverse {
						hi = refill
					} else {
						lo = refill
					}
				}
				var rows []categoryProductRow
				for _, item := range physical {
					if item.kind != categoryProductLiveRowKind {
						continue
					}
					row := item.row
					equal := func(bound *categoryProductRow) bool {
						return bound != nil &&
							!categoryProductPhysicalRowBefore(row, *bound) &&
							!categoryProductPhysicalRowBefore(*bound, row)
					}
					if lo != nil && !categoryProductPhysicalRowBefore(row, *lo) &&
						!(inclusive && refill == nil && equal(lo)) {
						continue
					}
					if hi != nil && !categoryProductPhysicalRowBefore(*hi, row) &&
						!(inclusive && refill == nil && equal(hi)) {
						continue
					}
					rows = append(rows, row)
				}
				slices.SortFunc(rows, func(a, b categoryProductRow) int {
					if categoryProductPhysicalRowBefore(a, b) {
						return -1
					}
					return 1
				})
				if !reverse {
					slices.Reverse(rows)
				}
				return rows[:min(2, len(rows))], nil
			},
			func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
				return &datastore.Product{
					UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp,
				}, nil
			}, budget)
	}

	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			var after, before *categoryProductRow
			var seen []string
			for turn := 0; turn < 3; turn++ {
				params := datastore.PageParams{First: 1}
				if backward {
					params = datastore.PageParams{Last: 1}
				}
				budget := &categoryProductPhysicalBudget{}
				page, err := categoryProductPhysicalPage(t.Context(), params, 1, after, before, budget, 1,
					func(reverse bool, limit int, lower, upper *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
						return fetch(reverse, limit, lower, upper, inclusive, budget)
					})
				if err != nil {
					t.Fatal(err)
				}
				if len(page.Items) != 1 || len(page.ItemCursors) != 1 ||
					page.StartCursor.ID != page.ItemCursors[0].ID || page.EndCursor.ID != page.ItemCursors[0].ID {
					t.Fatalf("Relay cursor must identify the returned LIVE edge: %+v", page)
				}
				if budget.queries > projectionListQueryBudget || budget.lookups > projectionListLookupBudget {
					t.Fatalf("permanent guards consumed listing budget: queries=%d lookups=%d", budget.queries, budget.lookups)
				}
				seen = append(seen, page.Items[0].UID)
				more := page.HasNext
				cursor := page.EndCursor
				if backward {
					more = page.HasPrevious
					cursor = page.StartCursor
				}
				if turn < 2 && !more {
					t.Fatalf("pagination ended after %d LIVE edges: %+v", turn+1, page)
				}
				if turn == 2 && more {
					t.Fatalf("pagination reported extra LIVE edges: %+v", page)
				}
				position, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(cursor))
				if err != nil {
					t.Fatal(err)
				}
				if backward {
					before = position
				} else {
					after = position
				}
			}
			want := []string{
				"00000000-0000-0000-0000-00000000ff03",
				"00000000-0000-0000-0000-00000000ff02",
				"00000000-0000-0000-0000-00000000ff01",
			}
			if backward {
				slices.Reverse(want)
			}
			if !slices.Equal(seen, want) {
				t.Fatalf("pagination skipped or repeated LIVE edges: got %v want %v", seen, want)
			}
		})
	}
}

func TestCategoryProductPhysicalPageMissingContinuation(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			page := datastore.PageParams{First: 1}
			if backward {
				page = datastore.PageParams{Last: 1}
			}
			result, err := categoryProductPhysicalPage(context.Background(), page, 1, nil, nil, &categoryProductPhysicalBudget{}, 1,
				func(bool, int, *categoryProductRow, *categoryProductRow, bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
					return nil, nil, true, nil
				})
			if err != nil || len(result.Items) != 0 || result.HasNext || result.HasPrevious ||
				result.StartCursor != nil || result.EndCursor != nil {
				t.Fatalf("empty LIVE page must be terminal: result=%+v err=%v", result, err)
			}
		})
	}
}

func TestCategoryProductPhysicalPageStaleLiveCannotEmitProgress(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			created := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
			uid := gocql.TimeUUID()
			rows := make([]categoryProductRow, projectionListQueryBudget+2)
			for i := range rows {
				rows[i] = categoryProductRow{
					CreationTimestamp: created, ProductUID: uid,
					ScopeToken: fmt.Sprintf("%04d", i), State: "RETIRED", physicalCursor: true,
				}
			}
			live := 0
			if backward {
				live = len(rows) - 1
			}
			rows[live].State = "ACTIVE"
			bound := rows[0]
			bound.ScopeToken = "9999"
			page := datastore.PageParams{First: 1}
			after, before := &bound, (*categoryProductRow)(nil)
			if backward {
				bound.ScopeToken = ""
				page = datastore.PageParams{Last: 1}
				after, before = nil, &bound
			}
			read := func(after, before *categoryProductRow) (*datastore.PageResult[datastore.Product], error) {
				budget := &categoryProductPhysicalBudget{}
				return categoryProductPhysicalPage(context.Background(), page, 1, after, before, budget, 1,
					func(reverse bool, limit int, lower, upper *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
						return collectCategoryProductPhysicalPageWithBudget(context.Background(), "shop", reverse, limit, 1, 1,
							func(_ context.Context, _ int8, position *categoryProductRow) ([]categoryProductRow, error) {
								lo, hi := lower, upper
								if position != nil {
									if reverse {
										hi = position
									} else {
										lo = position
									}
								}
								var selected []categoryProductRow
								for _, row := range rows {
									if lo != nil && !categoryProductPhysicalRowBefore(row, *lo) &&
										!(inclusive && position == nil && row.ScopeToken == lo.ScopeToken) {
										continue
									}
									if hi != nil && !categoryProductPhysicalRowBefore(*hi, row) &&
										!(inclusive && position == nil && row.ScopeToken == hi.ScopeToken) {
										continue
									}
									selected = append(selected, row)
								}
								if !reverse {
									slices.Reverse(selected)
								}
								return selected[:min(len(selected), 1)], nil
							},
							func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
								if row.State != "ACTIVE" {
									return nil, datastore.ErrNotFound
								}
								return &datastore.Product{UID: uid.String(), Namespace: "shop", CreationTimestamp: created}, nil
							}, budget)
					})
			}
			first, err := read(after, before)
			if !errors.Is(err, datastore.ErrProjectionNotReady) || first != nil {
				t.Fatalf("a stale LIVE row must fail closed, not emit retired progress: result=%+v err=%v", first, err)
			}
		})
	}
}

func TestCategoryProductPhysicalEdgeContinuation(t *testing.T) {
	created := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var uids []gocql.UUID
	for i := 1; i <= 3; i++ {
		uid, err := gocql.ParseUUID(fmt.Sprintf("00000000-0000-0000-0000-%012d", i))
		if err != nil {
			t.Fatal(err)
		}
		uids = append(uids, uid)
	}
	var rows []categoryProductRow
	for _, uid := range uids {
		for _, token := range []string{"a", "b", "c"} {
			state := "RETIRED"
			if token == "b" {
				state = "ACTIVE"
			}
			rows = append(rows, categoryProductRow{CreationTimestamp: created, ProductUID: uid, ScopeToken: token, State: state})
		}
	}
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			var after, before *categoryProductRow
			var seen []string
			for turn := 0; turn < 4; turn++ {
				page := datastore.PageParams{First: 1}
				if backward {
					page = datastore.PageParams{Last: 1}
				}
				budget := &categoryProductPhysicalBudget{}
				result, err := categoryProductPhysicalPage(t.Context(), page, 1, after, before, budget, 1,
					func(reverse bool, limit int, lower, upper *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
						return collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", reverse, limit, 1, 2,
							func(_ context.Context, _ int8, position *categoryProductRow) ([]categoryProductRow, error) {
								lo, hi := lower, upper
								if position != nil {
									if reverse {
										hi = position
									} else {
										lo = position
									}
								}
								var selected []categoryProductRow
								for _, row := range rows {
									if row.State != "ACTIVE" {
										continue
									}
									equal := func(a, b categoryProductRow) bool {
										return !categoryProductPhysicalRowBefore(a, b) && !categoryProductPhysicalRowBefore(b, a)
									}
									if lo != nil && !categoryProductPhysicalRowBefore(row, *lo) && !(inclusive && position == nil && equal(row, *lo)) {
										continue
									}
									if hi != nil && !categoryProductPhysicalRowBefore(*hi, row) && !(inclusive && position == nil && equal(row, *hi)) {
										continue
									}
									selected = append(selected, row)
								}
								if !reverse {
									slices.Reverse(selected)
								}
								return selected[:min(2, len(selected))], nil
							},
							func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
								if row.State != "ACTIVE" {
									return nil, datastore.ErrNotFound
								}
								return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: created}, nil
							}, budget)
					})
				if err != nil {
					t.Fatal(err)
				}
				assertCategoryProductContinuationCursors(t, result)
				if len(result.Items) == 0 {
					break
				}
				if len(result.ItemCursors) != 1 || result.ItemCursors[0].ID != result.Items[0].UID+"|b" {
					t.Fatalf("edge must carry its live physical scope: %+v", result)
				}
				seen = append(seen, result.Items[0].UID)
				position, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(result.ItemCursors[0]))
				if err != nil {
					t.Fatal(err)
				}
				if backward {
					before = position
				} else {
					after = position
				}
			}
			want := []string{uids[2].String(), uids[1].String(), uids[0].String()}
			if backward {
				slices.Reverse(want)
			}
			if !slices.Equal(seen, want) {
				t.Fatalf("edge continuation skipped or repeated items: got %v want %v", seen, want)
			}
		})
	}
}

func TestCategoryProductBackwardItemCursorAlignment(t *testing.T) {
	created := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	var rows []categoryProductRow
	for i := 1; i <= 3; i++ {
		uid, err := gocql.ParseUUID(fmt.Sprintf("00000000-0000-0000-0000-%012d", i))
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, categoryProductRow{CreationTimestamp: created, ProductUID: uid, ScopeToken: fmt.Sprintf("scope-%d", i)})
	}
	budget := &categoryProductPhysicalBudget{}
	page, err := categoryProductPhysicalPage(t.Context(), datastore.PageParams{Last: 2}, 2, nil, nil, budget, 1,
		func(reverse bool, limit int, _, _ *categoryProductRow, _ bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
			return collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", reverse, limit, 1, 4,
				func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) { return rows, nil },
				func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
					return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: created}, nil
				}, budget)
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || len(page.ItemCursors) != 2 {
		t.Fatalf("unexpected page: %+v", page)
	}
	for i, item := range page.Items {
		want := item.UID + fmt.Sprintf("|scope-%d", 2-i)
		if page.ItemCursors[i].ID != want {
			t.Fatalf("item %d cursor = %q, want %q", i, page.ItemCursors[i].ID, want)
		}
	}
	if page.StartCursor.ID != page.ItemCursors[0].ID || page.EndCursor.ID != page.ItemCursors[1].ID {
		t.Fatalf("live boundaries differ from edge cursors: %+v", page)
	}
}

func TestCategoryProductEdgeRejectsStaleLiveScanBoundary(t *testing.T) {
	uid, err := gocql.ParseUUID("00000000-0000-0000-0000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			active, retired := "c", "b"
			params := datastore.PageParams{First: 1}
			if backward {
				active, retired = "a", "b"
				params = datastore.PageParams{Last: 1}
			}
			rows := []categoryProductRow{
				{CreationTimestamp: created, ProductUID: uid, ScopeToken: active, State: "ACTIVE"},
				{CreationTimestamp: created, ProductUID: uid, ScopeToken: retired, State: "RETIRED"},
			}
			budget := &categoryProductPhysicalBudget{}
			calls := 0
			page, err := categoryProductPhysicalPage(t.Context(), params, 1, nil, nil, budget, 1,
				func(reverse bool, limit int, _, _ *categoryProductRow, _ bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
					return collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", reverse, limit, 1, 1,
						func(_ context.Context, _ int8, _ *categoryProductRow) ([]categoryProductRow, error) {
							row := rows[calls]
							calls++
							if calls == 2 {
								budget.queries = projectionListQueryBudget
							}
							return []categoryProductRow{row}, nil
						},
						func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
							if row.State != "ACTIVE" {
								return nil, datastore.ErrNotFound
							}
							return &datastore.Product{UID: uid.String(), Namespace: "shop", CreationTimestamp: created}, nil
						}, budget)
				})
			if !errors.Is(err, datastore.ErrProjectionNotReady) || page != nil {
				t.Fatalf("stale LIVE material must not change the edge boundary: page=%+v err=%v", page, err)
			}
		})
	}
}

func TestCategoryProductPhysicalPageEmptyTerminalBounds(t *testing.T) {
	position := &categoryProductRow{
		CreationTimestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		ProductUID:        gocql.TimeUUID(), ScopeToken: "deleted", physicalCursor: true,
	}
	for _, backward := range []bool{false, true} {
		for _, both := range []bool{false, true} {
			t.Run(fmt.Sprintf("backward=%v/both=%v", backward, both), func(t *testing.T) {
				page := datastore.PageParams{First: 1}
				after, before := position, (*categoryProductRow)(nil)
				if backward {
					page = datastore.PageParams{Last: 1}
					after, before = nil, position
				}
				if both {
					after, before = position, position
				}
				for _, retired := range []bool{false, true} {
					result, err := categoryProductPhysicalPage(context.Background(), page, 1, after, before,
						&categoryProductPhysicalBudget{}, 1,
						func(bool, int, *categoryProductRow, *categoryProductRow, bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
							if retired {
								return nil, position, false, nil
							}
							return nil, nil, false, nil
						})
					if err != nil || result.HasNext || result.HasPrevious {
						t.Fatalf("deleted/all-retired terminal bounds: result=%+v err=%v", result, err)
					}
				}
			})
		}
	}
}

func TestCategoryProductTerminalBoundHasNoEmptyContinuation(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			bound := &categoryProductRow{
				CreationTimestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
				ProductUID:        gocql.TimeUUID(), ScopeToken: "live", physicalCursor: true,
			}
			page := datastore.PageParams{First: 1}
			after, before := bound, (*categoryProductRow)(nil)
			if backward {
				page, after, before = datastore.PageParams{Last: 1}, nil, bound
			}
			budget := &categoryProductPhysicalBudget{}
			result, err := categoryProductPhysicalPage(t.Context(), page, 1, after, before, budget, 1,
				func(bool, int, *categoryProductRow, *categoryProductRow, bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
					budget.queries = projectionListQueryBudget
					return nil, nil, false, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			if result.HasPrevious || result.HasNext || result.StartCursor != nil || result.EndCursor != nil {
				t.Fatalf("empty LIVE page must not invent conservative continuations: %+v", result)
			}
			assertCategoryProductContinuationCursors(t, result)
		})
	}
}

func TestCategoryProductTerminalBoundOutsideCursorRangeHasNoContinuation(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%v", backward), func(t *testing.T) {
			created := time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC)
			if backward {
				created = time.Date(9999, 12, 31, 23, 59, 59, 999000000, time.UTC)
			}
			bound := &categoryProductRow{CreationTimestamp: created, ProductUID: gocql.TimeUUID(), ScopeToken: "live", physicalCursor: true}
			page, after, before := datastore.PageParams{First: 1}, bound, (*categoryProductRow)(nil)
			if backward {
				page, after, before = datastore.PageParams{Last: 1}, nil, bound
			}
			result, err := categoryProductPhysicalPage(t.Context(), page, 1, after, before, &categoryProductPhysicalBudget{}, 1,
				func(_ bool, _ int, _, _ *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
					if inclusive {
						return []*datastore.Product{{UID: bound.ProductUID.String(), CreationTimestamp: created}}, bound, false, nil
					}
					return nil, nil, false, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			if result.StartCursor != nil || result.EndCursor != nil || result.HasNext || result.HasPrevious {
				t.Fatalf("empty LIVE page must not synthesize an inclusive boundary: %+v", result)
			}
		})
	}
}

func TestCategoryProductPhysicalPageBoundedMissingContinuation(t *testing.T) {
	position := &categoryProductRow{
		CreationTimestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		ProductUID:        gocql.TimeUUID(), ScopeToken: "deleted", physicalCursor: true,
	}
	for _, backward := range []bool{false, true} {
		for _, equal := range []bool{false, true} {
			t.Run(fmt.Sprintf("backward=%v/equal=%v", backward, equal), func(t *testing.T) {
				upper := *position
				if !equal {
					upper.CreationTimestamp = upper.CreationTimestamp.Add(time.Second)
				}
				page := datastore.PageParams{First: 1}
				if backward {
					page = datastore.PageParams{Last: 1}
				}
				result, err := categoryProductPhysicalPage(context.Background(), page, 1, position, &upper,
					&categoryProductPhysicalBudget{}, 1,
					func(_ bool, _ int, _, _ *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
						if !inclusive {
							return nil, nil, false, nil
						}
						return []*datastore.Product{{UID: position.ProductUID.String(), CreationTimestamp: position.CreationTimestamp}},
							position, false, nil
					})
				if err != nil || len(result.Items) != 0 || result.HasPrevious || result.HasNext ||
					result.StartCursor != nil || result.EndCursor != nil {
					t.Fatalf("empty bounded LIVE page must be terminal: result=%+v err=%v", result, err)
				}
			})
		}
	}
}

func TestCategoryProductPhysicalPageNonemptyContinuation(t *testing.T) {
	position := &categoryProductRow{
		CreationTimestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		ProductUID:        gocql.TimeUUID(), ScopeToken: "active", physicalCursor: true,
	}
	product := &datastore.Product{UID: position.ProductUID.String(), CreationTimestamp: position.CreationTimestamp}
	for _, backward := range []bool{false, true} {
		for _, more := range []bool{false, true} {
			t.Run(fmt.Sprintf("backward=%v/more=%v", backward, more), func(t *testing.T) {
				page := datastore.PageParams{First: 1}
				after, before := position, (*categoryProductRow)(nil)
				if backward {
					page = datastore.PageParams{Last: 1}
					after, before = nil, position
				}
				budget := &categoryProductPhysicalBudget{}
				result, err := categoryProductPhysicalPage(context.Background(), page, 1, after, before,
					budget, 1,
					func(_ bool, _ int, _, _ *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
						if !inclusive {
							budget.itemCursors = []*datastore.PageCursor{categoryProductPageCursor(*position)}
						}
						return []*datastore.Product{product}, position, more && !inclusive, nil
					})
				if err != nil || len(result.Items) != 1 {
					t.Fatalf("nonempty continuation: result=%+v err=%v", result, err)
				}
				assertCategoryProductContinuationCursors(t, result)
				if (!backward && !result.HasPrevious) || (backward && !result.HasNext) {
					t.Fatalf("live opposite probe must set its flag: %+v", result)
				}
				if more && (!result.HasNext || !result.HasPrevious) {
					t.Fatalf("both continuations must be retained: %+v", result)
				}
			})
		}
	}
}

func assertCategoryProductContinuationCursors(t *testing.T, result *datastore.PageResult[datastore.Product]) {
	t.Helper()
	for _, direction := range []struct {
		more   bool
		cursor *datastore.PageCursor
	}{{result.HasNext, result.EndCursor}, {result.HasPrevious, result.StartCursor}} {
		if !direction.more {
			continue
		}
		if direction.cursor == nil {
			t.Fatalf("true directional flag has no datastore cursor: %+v", result)
		}
		if _, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(direction.cursor)); err != nil {
			t.Fatalf("continuation cursor is not decodable: %v", err)
		}
	}
}

func TestCategoryProductGuardReadEligibility(t *testing.T) {
	namespace := gocql.TimeUUID()
	otherNamespace := gocql.TimeUUID()
	epoch := "epoch"
	oldEpoch := "old"
	active := categoryProductRow{NamespaceUID: namespace, ScopeToken: "scope", State: "ACTIVE", ResourceVersion: "1", RecoveryEpoch: &epoch}
	tests := []struct {
		name string
		row  categoryProductRow
		want error
	}{
		{"active", active, nil},
		{"foreign namespace", categoryProductRow{NamespaceUID: otherNamespace, ScopeToken: "scope", State: "ACTIVE", ResourceVersion: "1"}, datastore.ErrNotFound},
		{"absent", categoryProductRow{NamespaceUID: namespace, State: "ABSENT"}, datastore.ErrNotFound},
		{"retired", categoryProductRow{NamespaceUID: namespace, State: "RETIRED"}, datastore.ErrNotFound},
		{"unknown state", categoryProductRow{NamespaceUID: namespace, State: "UNKNOWN"}, datastore.ErrProjectionNotReady},
		{"missing token", categoryProductRow{NamespaceUID: namespace, State: "ACTIVE", ResourceVersion: "1"}, datastore.ErrProjectionNotReady},
		{"missing version", categoryProductRow{NamespaceUID: namespace, State: "ACTIVE", ScopeToken: "scope"}, datastore.ErrProjectionNotReady},
		{"previous epoch", categoryProductRow{NamespaceUID: namespace, ScopeToken: "scope", State: "ACTIVE", ResourceVersion: "1", RecoveryEpoch: &oldEpoch}, datastore.ErrProjectionNotReady},
		{"missing epoch", categoryProductRow{NamespaceUID: namespace, ScopeToken: "scope", State: "ACTIVE", ResourceVersion: "1"}, datastore.ErrProjectionNotReady},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := categoryProductGuardReadEligibility(test.row, namespace, epoch); !errors.Is(got, test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestCategoryProductHeadMembership(t *testing.T) {
	head := categoryProductHead{ResourceVersion: "2", Categories: []string{"current"}}
	for _, test := range []struct {
		name, category, version string
		want                    error
	}{
		{"current", "current", "2", nil},
		{"old category", "old", "2", datastore.ErrNotFound},
		{"old source", "current", "1", datastore.ErrProjectionNotReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := categoryProductHeadMembership(head, test.category, test.version); !errors.Is(got, test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
		})
	}
}

func TestCategoryProductReadGroupsKeepAllLifetimes(t *testing.T) {
	first, second := gocql.TimeUUID(), gocql.TimeUUID()
	groups := categoryProductReadGroups{limit: 1}
	for _, row := range []categoryProductRow{
		{ProductUID: first, ScopeToken: "retired", State: "RETIRED"},
		{ProductUID: first, ScopeToken: "current", State: "ACTIVE"},
	} {
		added, err := groups.add(row)
		if err != nil || !added {
			t.Fatalf("same prefix must be retained: added=%v err=%v", added, err)
		}
	}
	added, err := groups.add(categoryProductRow{ProductUID: second})
	if err != nil || added || len(groups.rows) != 2 {
		t.Fatalf("next prefix should be deferred: added=%v rows=%d err=%v", added, len(groups.rows), err)
	}
}

func TestCategoryProductReverseNonmembership(t *testing.T) {
	product := &datastore.Product{ResourceVersion: "2"}
	for _, test := range []struct {
		name       string
		head       categoryProductHead
		source     []string
		wantAbsent bool
		wantErr    error
	}{
		{"proved absent", categoryProductHead{ResourceVersion: "2"}, nil, true, nil},
		{"source member", categoryProductHead{ResourceVersion: "2"}, []string{"category"}, false, nil},
		{"header disagrees", categoryProductHead{ResourceVersion: "2", Categories: []string{"category"}}, nil, false, datastore.ErrConflict},
		{"stale header", categoryProductHead{ResourceVersion: "1"}, nil, false, datastore.ErrConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			absent, err := categoryProductReverseNonmembership(test.head, product, "category", test.source)
			if absent != test.wantAbsent || !errors.Is(err, test.wantErr) {
				t.Fatalf("absent=%v err=%v, want %v %v", absent, err, test.wantAbsent, test.wantErr)
			}
		})
	}
}
