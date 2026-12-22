// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func TestProductListingCursorValidation(t *testing.T) {
	codec, err := datastore.NewProductCursorCodec(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	scope := productListingCursorScope("6eb31483-dd95-48a5-b44d-1f3a5ab6f738")
	positions := productListingCursorPositions(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "5704544e-b392-4736-8ca6-14614e91926e")
	encode := func(positions []datastore.ProductShardPosition) string {
		t.Helper()
		cursor, err := codec.Encode(scope, positions)
		if err != nil {
			t.Fatal(err)
		}
		return cursor
	}
	cursor := encode(positions)
	got, err := decodeProductListingCursor(codec, cursor, scope)
	if err != nil || got.ProductUID.String() != positions[0].UID || !got.CreationTimestamp.Equal(positions[0].CreationTimestamp) {
		t.Fatalf("valid cursor: got %v, %v", got, err)
	}
	wrongKey, err := datastore.NewProductCursorCodec([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	wrongNamespace := scope
	wrongNamespace.NamespaceUID = "e70460bf-90b2-4c8c-9126-99939ceb1c45"
	wrongGeneration := scope
	wrongGeneration.SchemaGeneration++
	inconsistent := append([]datastore.ProductShardPosition(nil), positions...)
	inconsistent[63].CreationTimestamp = inconsistent[63].CreationTimestamp.Add(time.Millisecond)
	inconsistentUID := append([]datastore.ProductShardPosition(nil), positions...)
	inconsistentUID[1].UID = "6eb31483-dd95-48a5-b44d-1f3a5ab6f738"
	for _, tc := range []struct {
		name   string
		codec  *datastore.ProductCursorCodec
		cursor string
		scope  datastore.ProductCursorScope
	}{
		{"wrong namespace", codec, cursor, wrongNamespace},
		{"wrong schema", codec, cursor, wrongGeneration},
		{"wrong key", wrongKey, cursor, scope},
		{"legacy", codec, "legacy", scope},
		{"truncated", codec, cursor[:len(cursor)-2], scope},
		{"missing shard", codec, encode(positions[:63]), scope},
		{"different timestamp", codec, encode(inconsistent), scope},
		{"different UID", codec, encode(inconsistentUID), scope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeProductListingCursor(tc.codec, tc.cursor, tc.scope)
			if !errors.Is(err, datastore.ErrInvalidArgument) {
				t.Fatalf("got %v, want invalid argument", err)
			}
		})
	}
}

func TestProductListingRejectsNegativePaginationBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, page := range []datastore.PageParams{
		{First: -1}, {Last: -1},
	} {
		_, err := store.ListProducts(context.Background(), "namespace", page)
		if !errors.Is(err, datastore.ErrInvalidArgument) {
			t.Errorf("page %+v: got %v, want invalid argument", page, err)
		}
	}
	_, err := store.ListProducts(context.Background(), "", datastore.PageParams{First: 1, Last: 2})
	if !errors.Is(err, datastore.ErrInvalidArgument) {
		t.Fatalf("empty namespace should be rejected, got %v", err)
	}
}

func TestProductListingFirstAndLastUsesLastPrecedence(t *testing.T) {
	page := datastore.PageParams{First: 1, Last: 2}
	if got := page.Limit(); got != 2 {
		t.Fatalf("limit = %d, want Last value 2", got)
	}

	values := []*int{new(int), new(int), new(int)}
	*values[0], *values[1], *values[2] = 1, 2, 3
	result := buildPageResult(values, page.Limit(), page)
	if len(result.Items) != 2 || *result.Items[0] != 2 || *result.Items[1] != 3 ||
		result.HasNext || !result.HasPrevious {
		t.Fatalf("Last should control backward trimming and edge flags: %+v", result)
	}
}

func TestProductListingBoundsDecodeIndependently(t *testing.T) {
	codec, err := datastore.NewProductCursorCodec(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	namespace := "6eb31483-dd95-48a5-b44d-1f3a5ab6f738"
	cursor, err := codec.Encode(productListingCursorScope(namespace),
		productListingCursorPositions(time.Now().UTC().Truncate(time.Millisecond), "5704544e-b392-4736-8ca6-14614e91926e"))
	if err != nil {
		t.Fatal(err)
	}
	for _, page := range []datastore.PageParams{
		{First: 1, After: cursor}, {First: 1, Before: cursor},
		{Last: 1, After: cursor}, {Last: 1, Before: cursor},
		{First: 1, After: cursor, Before: cursor}, {Last: 1, After: cursor, Before: cursor},
		{First: 1, Last: 2, After: cursor, Before: cursor},
	} {
		bounds, err := decodeProductListingBounds(codec, namespace, page)
		if err != nil {
			t.Errorf("page %+v: %v", page, err)
			continue
		}
		if (bounds.after != nil) != (page.After != "") || (bounds.before != nil) != (page.Before != "") {
			t.Errorf("page %+v: bounds not preserved: %+v", page, bounds)
		}
		if bounds.after != nil && bounds.before != nil && *bounds.after != *bounds.before {
			t.Errorf("same cursor decoded to different bounds: %+v", bounds)
		}
	}
	for _, page := range []datastore.PageParams{
		{First: 1, After: cursor, Before: "invalid"}, {Last: 1, After: "invalid", Before: cursor},
	} {
		if _, err := decodeProductListingBounds(codec, namespace, page); !errors.Is(err, datastore.ErrInvalidArgument) {
			t.Errorf("page %+v: got %v, want invalid argument", page, err)
		}
	}
}

func TestProductListingBoundsCQL(t *testing.T) {
	row := func(uid string) *categoryProductRow {
		return &categoryProductRow{CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ProductUID: mustParseUUID(uid)}
	}
	newest := row("00000000-0000-0000-0000-000000000004")
	middle := row("00000000-0000-0000-0000-000000000003")
	oldest := row("00000000-0000-0000-0000-000000000001")
	for _, tc := range []struct {
		name     string
		bounds   productListingBounds
		position *categoryProductRow
		backward bool
		upper    *categoryProductRow
		lower    *categoryProductRow
	}{
		{"initial both", productListingBounds{newest, oldest}, nil, false, newest, oldest},
		{"forward refill", productListingBounds{newest, oldest}, middle, false, middle, oldest},
		{"backward refill", productListingBounds{newest, oldest}, middle, true, newest, middle},
		{"first before refill", productListingBounds{nil, oldest}, middle, false, middle, oldest},
		{"last after refill", productListingBounds{newest, nil}, middle, true, newest, middle},
		{"forward never widens", productListingBounds{middle, oldest}, newest, false, middle, oldest},
		{"backward never widens", productListingBounds{newest, middle}, oldest, true, newest, middle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statement, args := tc.bounds.appendCQL("SELECT keys WHERE namespace_uid=? AND shard=?", []any{"namespace", int8(0)}, tc.position, tc.backward)
			if strings.Count(statement, "(creation_timestamp,uid) < (?,?)") != 1 ||
				strings.Count(statement, "(creation_timestamp,uid) > (?,?)") != 1 || len(args) != 6 ||
				args[2] != tc.upper.CreationTimestamp || args[3] != tc.upper.ProductUID ||
				args[4] != tc.lower.CreationTimestamp || args[5] != tc.lower.ProductUID {
				t.Fatalf("incorrect bounds: %s %v", statement, args)
			}
		})
	}
	if !(productListingBounds{middle, middle}).empty() || !(productListingBounds{oldest, newest}).empty() ||
		(productListingBounds{newest, oldest}).empty() {
		t.Fatal("incorrect equal/reversed tuple detection")
	}
}

func TestProductListingBoundedMergeAndFlags(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		first, last          int
		after, before        int
		deleted              int
		want                 string
		hasNext, hasPrevious bool
	}{
		{"first before", 2, 0, -1, 1, -1, "0", false, false},
		{"last after", 0, 2, 1, -1, -1, "2", false, true},
		{"first and last use Last", 1, 2, -1, -1, -1, "12", false, true},
		{"forward both", 2, 0, 0, 2, -1, "1", false, true},
		{"backward both", 0, 2, 0, 2, -1, "1", true, true},
		{"forward equal", 2, 0, 1, 1, -1, "", false, true},
		{"backward equal", 0, 2, 1, 1, -1, "", true, true},
		{"forward reversed", 2, 0, 2, 0, -1, "", false, true},
		{"backward reversed", 0, 2, 2, 0, -1, "", true, true},
		{"forward truncated", 1, 0, -1, 2, -1, "0", true, false},
		{"backward truncated", 0, 1, 0, -1, -1, "2", false, true},
		{"deleted after newest", 0, 2, 0, -1, 0, "12", false, false},
		{"deleted after newest in window", 0, 2, 0, 2, 0, "1", true, false},
		{"deleted after oldest", 2, 0, 2, 0, 2, "", false, true},
		{"deleted before oldest in window", 0, 2, 0, 2, 2, "1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			all := make([]categoryProductRow, 3)
			for i := range all {
				all[i] = categoryProductRow{
					CreationTimestamp: created,
					ProductUID:        mustParseUUID(fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i)),
				}
			}
			bounds := productListingBounds{}
			if tc.after >= 0 {
				bounds.after = &all[tc.after]
			}
			if tc.before >= 0 {
				bounds.before = &all[tc.before]
			}
			backward := tc.last > 0
			page := datastore.PageParams{First: tc.first, Last: tc.last}
			fetch := func(_ context.Context, _ int8, position *categoryProductRow) ([]categoryProductRow, error) {
				var rows []categoryProductRow
				for i := range all {
					index := i
					if backward {
						index = len(all) - 1 - i
					}
					row := all[index]
					if index == tc.deleted ||
						(bounds.after != nil && !categoryProductRowBefore(row, *bounds.after)) ||
						(bounds.before != nil && !categoryProductRowBefore(*bounds.before, row)) ||
						(position != nil && ((!backward && !categoryProductRowBefore(row, *position)) ||
							(backward && !categoryProductRowBefore(*position, row)))) {
						continue
					}
					rows = append(rows, row)
					break // One-row shard pages force a refill and exercise both bounds.
				}
				return rows, nil
			}
			var items []*datastore.Product
			if !bounds.empty() {
				var err error
				items, err = collectProductProjectionPage(t.Context(), "shop", backward, page.Limit(), nil, 1, 1, fetch,
					func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
						return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
					})
				if err != nil {
					t.Fatal(err)
				}
			}
			result, err := productListingPageResult(t.Context(), items, page, bounds,
				func(_ context.Context, position *categoryProductRow, relation string) (bool, error) {
					for i, row := range all {
						if i == tc.deleted {
							continue
						}
						if (relation == ">=" && !categoryProductRowBefore(row, *position)) ||
							(relation == "<=" && !categoryProductRowBefore(*position, row)) {
							return true, nil
						}
					}
					return false, nil
				})
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, product := range result.Items {
				for i, row := range all {
					if product.UID == row.ProductUID.String() {
						got += fmt.Sprint(i)
					}
				}
			}
			if got != tc.want || result.HasNext != tc.hasNext || result.HasPrevious != tc.hasPrevious {
				t.Fatalf("got items=%s next=%t previous=%t; want items=%s next=%t previous=%t",
					got, result.HasNext, result.HasPrevious, tc.want, tc.hasNext, tc.hasPrevious)
			}
		})
	}
}

func TestProductListingProbeFailureReturnsNoPage(t *testing.T) {
	row := &categoryProductRow{ProductUID: gocql.UUID{1}}
	items := []*datastore.Product{{UID: row.ProductUID.String()}}
	result, err := productListingPageResult(t.Context(), items, datastore.PageParams{First: 2},
		productListingBounds{after: row}, func(context.Context, *categoryProductRow, string) (bool, error) {
			return false, datastore.ErrProjectionNotReady
		})
	if result != nil || !errors.Is(err, datastore.ErrProjectionNotReady) {
		t.Fatalf("got %v, %v; want no page and readiness error", result, err)
	}
}

func TestCategoryProductPhysicalPageBoundFlags(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		first, last          int
		after, before        int
		retired              int
		want                 string
		hasNext, hasPrevious bool
	}{
		{"last after without lookahead", 0, 2, 1, -1, -1, "23", false, true},
		{"first after without lookahead", 2, 0, 1, -1, -1, "23", false, true},
		{"last before without lookahead", 0, 2, -1, 2, -1, "01", true, false},
		{"first before ignores excluded suffix", 2, 0, -1, 2, -1, "01", false, false},
		{"backward mixed", 0, 2, 0, 3, -1, "12", true, true},
		{"forward mixed", 2, 0, 0, 3, -1, "12", false, true},
		{"backward equal", 0, 2, 1, 1, -1, "", true, true},
		{"backward reversed", 0, 2, 3, 0, -1, "", true, true},
		{"retired after newest", 0, 2, 0, -1, 0, "23", false, true},
		{"retired after newest without lookahead", 0, 4, 0, -1, 0, "123", false, false},
		{"retired before oldest", 0, 2, -1, 3, 3, "12", false, true},
		{"retired before oldest without lookahead", 0, 4, -1, 3, 3, "012", false, false},
		{"empty after retired oldest", 0, 2, 3, -1, 3, "", false, true},
		{"empty before retired newest", 0, 2, -1, 0, 0, "", true, false},
		{"empty equal retired newest", 0, 2, 0, 0, 0, "", true, false},
		{"empty equal retired oldest", 0, 2, 3, 3, 3, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			rows := make([]categoryProductRow, 4)
			for i := range rows {
				rows[i] = categoryProductRow{CreationTimestamp: created, ProductUID: mustParseUUID(
					fmt.Sprintf("00000000-0000-0000-0000-%012d", 4-i)), ScopeToken: "live"}
			}
			var after, before *categoryProductRow
			if tc.after >= 0 {
				after = &rows[tc.after]
			}
			if tc.before >= 0 {
				before = &rows[tc.before]
			}
			scan := func(backward bool, limit int, lower, upper *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
				return collectCategoryProductPhysicalPage(t.Context(), "shop", backward, limit, 1, 2,
					func(_ context.Context, _ int8, position *categoryProductRow) ([]categoryProductRow, error) {
						var selected []categoryProductRow
						for i := range rows {
							index := i
							if backward {
								index = len(rows) - 1 - i
							}
							row := rows[index]
							if tc.retired >= 0 && row.ProductUID == rows[tc.retired].ProductUID {
								continue
							}
							if lower != nil && !(categoryProductRowBefore(row, *lower) || (inclusive && position == nil && row.ProductUID == lower.ProductUID)) ||
								upper != nil && !(categoryProductRowBefore(*upper, row) || (inclusive && position == nil && row.ProductUID == upper.ProductUID)) ||
								position != nil && ((!backward && !categoryProductPhysicalRowBefore(row, *position)) ||
									(backward && !categoryProductPhysicalRowBefore(*position, row))) {
								continue
							}
							selected = append(selected, row)
							if len(selected) == 2 {
								break
							}
						}
						return selected, nil
					},
					func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
						if tc.retired >= 0 && row.ProductUID == rows[tc.retired].ProductUID {
							return nil, datastore.ErrNotFound
						}
						return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
					})
			}
			page := datastore.PageParams{First: tc.first, Last: tc.last}
			items, last, more, err := scan(page.Last > 0, page.Limit(), after, before, false)
			if err != nil {
				t.Fatal(err)
			}
			result := categoryProductPhysicalPageResult(items, last, more, page.Limit(), page)
			if err := categoryProductPhysicalPageFlags(t.Context(), result, page, after, before, nil, 1, scan); err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, product := range result.Items {
				for i, row := range rows {
					if product.UID == row.ProductUID.String() {
						got += fmt.Sprint(i)
					}
				}
			}
			if got != tc.want || result.HasNext != tc.hasNext || result.HasPrevious != tc.hasPrevious {
				t.Fatalf("got items=%s next=%t previous=%t; want items=%s next=%t previous=%t",
					got, result.HasNext, result.HasPrevious, tc.want, tc.hasNext, tc.hasPrevious)
			}
		})
	}
}

func TestCategoryProductPhysicalPageProbeFailsClosed(t *testing.T) {
	position := &categoryProductRow{}
	for _, tc := range []struct {
		name string
		more bool
		err  error
		want error
	}{
		{"storage error", false, datastore.ErrConflict, datastore.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := categoryProductPhysicalPageResult(nil, nil, false, 2, datastore.PageParams{Last: 2})
			err := categoryProductPhysicalPageFlags(t.Context(), result, datastore.PageParams{Last: 2}, position, nil, nil, 1,
				func(bool, int, *categoryProductRow, *categoryProductRow, bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
					return nil, nil, tc.more, tc.err
				})
			if !errors.Is(err, tc.want) || result.HasPrevious {
				t.Fatalf("got result %+v, error %v; want %v", result, err, tc.want)
			}
		})
	}
}

func TestCategoryProductPhysicalPageEmptyProbes(t *testing.T) {
	position := &categoryProductRow{}
	page := datastore.PageParams{Last: 2}
	result := categoryProductPhysicalPageResult(nil, nil, false, 2, page)
	probes := 0
	err := categoryProductPhysicalPageFlags(t.Context(), result, page, position, position, nil, 1,
		func(_ bool, _ int, _, _ *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
			probes++
			if !inclusive {
				t.Fatal("probe must include its bound")
			}
			return nil, nil, false, nil
		})
	if err != nil || probes != 2 || result.HasPrevious || result.HasNext {
		t.Fatalf("got result %+v, probes %d, error %v", result, probes, err)
	}
}

func TestCategoryProductPhysicalPageUncertainProbe(t *testing.T) {
	position := &categoryProductRow{}
	for _, exhausted := range []bool{false, true} {
		budget := &categoryProductPhysicalBudget{}
		if exhausted {
			budget.queries = projectionListQueryBudget
		}
		result := categoryProductPhysicalPageResult(nil, nil, false, 2, datastore.PageParams{First: 2})
		err := categoryProductPhysicalPageFlags(t.Context(), result, datastore.PageParams{First: 2}, position, nil, budget, 1,
			func(bool, int, *categoryProductRow, *categoryProductRow, bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
				if exhausted {
					t.Fatal("probe ran with exhausted budget")
				}
				return nil, nil, true, nil
			})
		if exhausted {
			if !errors.Is(err, datastore.ErrProjectionNotReady) || result.HasPrevious {
				t.Fatalf("exhausted=%t: got result %+v, error %v", exhausted, result, err)
			}
		} else if err != nil || !result.HasPrevious {
			t.Fatalf("probe continuation: got result %+v, error %v", result, err)
		}
	}
}

func TestCategoryProductPhysicalPageSharedBudget(t *testing.T) {
	budget := &categoryProductPhysicalBudget{queries: projectionListQueryBudget - 1}
	fetch := func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) { return nil, nil }
	hydrate := func(context.Context, categoryProductRow) (*datastore.Product, error) {
		t.Fatal("unexpected hydration")
		return nil, nil
	}
	if _, _, _, err := collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", false, 1, 1, 1, fetch, hydrate, budget); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", true, 1, 1, 1, fetch, hydrate, budget); !errors.Is(err, datastore.ErrProjectionNotReady) {
		t.Fatalf("exhausted probe budget: got %v", err)
	}
}

func TestCategoryProductPhysicalCursorBounds(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	uid := "00000000-0000-0000-0000-000000000003"
	namespace := "00000000-0000-0000-0000-000000000001"
	legacy := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("keyset|%s|%s|%s", namespace, created.Format(time.RFC3339Nano), uid)))
	for _, cursor := range []string{encodeKeysetCursor(created, uid), legacy} {
		if position, err := decodeCategoryProductPosition(cursor); !errors.Is(err, datastore.ErrInvalidArgument) || position != nil {
			t.Fatalf("legacy cursor accepted: %+v, %v", position, err)
		}
	}
	cursor := datastore.EncodeCategoryProductPosition(&datastore.PageCursor{CreatedAt: created, ID: uid + "|token"})
	position, err := decodeCategoryProductPosition(cursor)
	if err != nil || !position.physicalCursor || position.ProductUID.String() != uid {
		t.Fatalf("decoded %+v: %v", position, err)
	}
	stmt, args := appendCategoryProductReadBound("SELECT", nil, position, ">=")
	if !strings.Contains(stmt, "(creation_timestamp,product_uid,scope_token) >= (?,?,?)") ||
		len(args) != 3 || args[2] != "token" {
		t.Fatalf("bound %q, args %v", stmt, args)
	}
}

type productPhysicalPageFixture struct {
	rows        []categoryProductRow
	live        map[string]bool
	backward    bool
	pageSize    int
	shards      int
	batch       int
	distributed bool
	liveOnly    bool
	queries     atomic.Int64
	lookups     atomic.Int64
	fetched     atomic.Int64
}

func newProductPhysicalPageFixture(backward bool, count int, liveIndexes ...int) *productPhysicalPageFixture {
	fixture := &productPhysicalPageFixture{
		rows: make([]categoryProductRow, count), live: make(map[string]bool), backward: backward, shards: categoryProductShardCount,
	}
	created := time.Date(2026, 1, 1, 0, 0, 0, 123456789, time.UTC)
	for i := range fixture.rows {
		var uid gocql.UUID
		n := i + 1
		uid[12], uid[13], uid[14], uid[15] = byte(n>>24), byte(n>>16), byte(n>>8), byte(n)
		offset := time.Duration(i) * time.Second
		if !backward {
			offset = -offset
		}
		fixture.rows[i] = categoryProductRow{CreationTimestamp: created.Add(offset), ProductUID: uid, ScopeToken: fmt.Sprintf("incarnation-%06d", i)}
	}
	for _, i := range liveIndexes {
		fixture.live[fixture.rows[i].ScopeToken] = true
	}
	return fixture
}

func (f *productPhysicalPageFixture) fetch(_ context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
	f.queries.Add(1)
	if !f.distributed && shard != 0 {
		return nil, nil
	}
	rows := make([]categoryProductRow, 0, f.pageSize)
	for i, row := range f.rows {
		// The category query selects row_kind=LIVE, not permanent GUARD rows.
		if f.liveOnly && !f.live[row.ScopeToken] {
			continue
		}
		if f.distributed && int8(i%f.shards) != shard {
			continue
		}
		if position != nil && ((!f.backward && !categoryProductPhysicalRowBefore(row, *position)) ||
			(f.backward && !categoryProductPhysicalRowBefore(*position, row))) {
			continue
		}
		rows = append(rows, row)
		if len(rows) == f.pageSize {
			break
		}
	}
	f.fetched.Add(int64(len(rows)))
	return rows, nil
}

func (f *productPhysicalPageFixture) hydrate(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
	f.lookups.Add(1)
	if !f.live[row.ScopeToken] {
		return nil, datastore.ErrNotFound
	}
	return &datastore.Product{UID: row.ProductUID.String(), Namespace: "shop", CreationTimestamp: row.CreationTimestamp}, nil
}

func readProductPhysicalPage(ctx context.Context, fixture *productPhysicalPageFixture, position *categoryProductRow, limit int) (*datastore.PageResult[datastore.Product], error) {
	fixture.pageSize = min(limit+1, projectionListLookupBudget/projectionListQueryBudget)
	if fixture.batch > 0 {
		fixture.pageSize = fixture.batch
	}
	budget := &categoryProductPhysicalBudget{}
	items, last, more, err := collectCategoryProductPhysicalPageWithBudget(ctx, "shop", fixture.backward, limit,
		fixture.shards, fixture.pageSize,
		func(ctx context.Context, shard int8, refill *categoryProductRow) ([]categoryProductRow, error) {
			if refill == nil {
				refill = position
			}
			return fixture.fetch(ctx, shard, refill)
		}, fixture.hydrate, budget)
	if err != nil {
		return nil, err
	}
	page := datastore.PageParams{First: limit}
	if fixture.backward {
		page = datastore.PageParams{Last: limit}
	}
	result := categoryProductPhysicalPageResult(items, last, more, limit, page)
	result.ItemCursors = budget.itemCursors
	if len(result.Items) > 0 {
		result.StartCursor = result.ItemCursors[0]
		result.EndCursor = result.ItemCursors[len(result.ItemCursors)-1]
	}
	return result, nil
}

func TestCategoryProductPhysicalPageWrapperContinuation(t *testing.T) {
	for _, backward := range []bool{false, true} {
		for _, live := range []bool{false, true} {
			t.Run(fmt.Sprintf("backward=%t/live=%t", backward, live), func(t *testing.T) {
				fixture := newProductPhysicalPageFixture(backward, 5000)
				if live {
					fixture.live[fixture.rows[4999].ScopeToken] = true
				}
				var position *categoryProductRow
				var got []string
				probes, exhaustedContinuations, turns := 0, 0, 0
				for ; turns < 30; turns++ {
					budget := &categoryProductPhysicalBudget{}
					fixture.queries.Store(0)
					fixture.lookups.Store(0)
					fixture.fetched.Store(0)
					page := datastore.PageParams{First: 2}
					var after, before *categoryProductRow
					if backward {
						page = datastore.PageParams{Last: 2}
						before = position
					} else {
						after = position
					}
					scan := func(reverse bool, limit int, lower, upper *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
						if inclusive {
							probes++
						}
						size := min(limit+1, projectionListLookupBudget/projectionListQueryBudget)
						return collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", reverse, limit, categoryProductShardCount, size,
							func(_ context.Context, shard int8, refill *categoryProductRow) ([]categoryProductRow, error) {
								fixture.queries.Add(1)
								if shard != 0 {
									return nil, nil
								}
								lo, hi := lower, upper
								if refill != nil {
									if reverse {
										hi = refill
									} else {
										lo = refill
									}
								}
								var rows []categoryProductRow
								for i := range fixture.rows {
									index := i
									if reverse != backward {
										index = len(fixture.rows) - 1 - i
									}
									row := fixture.rows[index]
									if !fixture.live[row.ScopeToken] {
										continue
									}
									inside := func(bound *categoryProductRow, less bool) bool {
										if bound == nil {
											return true
										}
										equal := !categoryProductPhysicalRowBefore(row, *bound) && !categoryProductPhysicalRowBefore(*bound, row)
										return less || (inclusive && refill == nil && equal)
									}
									if !inside(lo, lo != nil && categoryProductPhysicalRowBefore(row, *lo)) ||
										!inside(hi, hi != nil && categoryProductPhysicalRowBefore(*hi, row)) {
										continue
									}
									rows = append(rows, row)
									if len(rows) == size {
										break
									}
								}
								fixture.fetched.Add(int64(len(rows)))
								return rows, nil
							}, fixture.hydrate, budget)
					}
					result, err := categoryProductPhysicalPage(t.Context(), page, 2, after, before, budget, categoryProductShardCount, scan)
					if err != nil {
						t.Fatalf("turn %d: %v", turns, err)
					}
					if result.HasNext && result.EndCursor == nil || result.HasPrevious && result.StartCursor == nil {
						t.Fatalf("turn %d: true flag without directional cursor: %+v", turns, result)
					}
					if fixture.queries.Load() > projectionListQueryBudget || fixture.lookups.Load() > projectionListLookupBudget || fixture.fetched.Load() > projectionListLookupBudget {
						t.Fatalf("turn %d exceeded budgets: queries=%d lookups=%d fetched=%d", turns, fixture.queries.Load(), fixture.lookups.Load(), fixture.fetched.Load())
					}
					for _, item := range result.Items {
						got = append(got, item.UID)
					}
					cursor, more := result.EndCursor, result.HasNext
					if backward {
						cursor, more = result.StartCursor, result.HasPrevious
					}
					if position != nil && more && budget.queries+categoryProductShardCount > projectionListQueryBudget {
						exhaustedContinuations++
						opposite := result.HasPrevious
						if backward {
							opposite = result.HasNext
						}
						if !opposite {
							t.Fatal("exhausted opposite-direction probe falsely reported a terminal boundary")
						}
					}
					if !more {
						break
					}
					if cursor == nil {
						t.Fatal("continuation missing")
					}
					next, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(cursor))
					if err != nil || !next.physicalCursor {
						t.Fatalf("invalid continuation: %+v, %v", next, err)
					}
					if position != nil && ((!backward && !categoryProductPhysicalRowBefore(*next, *position)) ||
						(backward && !categoryProductPhysicalRowBefore(*position, *next))) {
						t.Fatal("continuation did not advance")
					}
					position = next
				}
				if turns >= 30 || exhaustedContinuations != 0 {
					t.Fatalf("turns=%d probes=%d exhausted continuations=%d", turns, probes, exhaustedContinuations)
				}
				if live && (len(got) != 1 || got[0] != fixture.rows[4999].ProductUID.String()) || !live && len(got) != 0 {
					t.Fatalf("unexpected items: %v", got)
				}
			})
		}
	}
}

// scanDistributedProductFixture models the bounds and per-shard refill used by
// the fenced reader, including physical scope ties.
func scanDistributedProductFixture(t *testing.T, fixture *productPhysicalPageFixture, page datastore.PageParams, after, before *categoryProductRow) *datastore.PageResult[datastore.Product] {
	t.Helper()
	budget := &categoryProductPhysicalBudget{}
	scan := func(backward bool, limit int, lower, upper *categoryProductRow, inclusive bool) ([]*datastore.Product, *categoryProductRow, bool, error) {
		size := min(limit+1, projectionListLookupBudget/projectionListQueryBudget)
		return collectCategoryProductPhysicalPageWithBudget(t.Context(), "shop", backward, limit, fixture.shards, size,
			func(_ context.Context, shard int8, refill *categoryProductRow) ([]categoryProductRow, error) {
				lo, hi := lower, upper
				if refill != nil {
					if backward {
						hi = refill
					} else {
						lo = refill
					}
				}
				inside := func(row categoryProductRow, bound *categoryProductRow, lower bool) bool {
					if bound == nil {
						return true
					}
					before := categoryProductRowBefore
					if bound.physicalCursor {
						before = categoryProductPhysicalRowBefore
					}
					less, greater := before(row, *bound), before(*bound, row)
					return (lower && less) || (!lower && greater) ||
						((inclusive || bound.State == cursorInclusiveState) && refill == nil && !less && !greater)
				}
				var rows []categoryProductRow
				for i := range fixture.rows {
					index := i
					if backward != fixture.backward {
						index = len(fixture.rows) - 1 - i
					}
					row := fixture.rows[index]
					if !fixture.live[row.ScopeToken] {
						continue
					}
					// All incarnations of a UID belong to the same shard.
					if int8((index/3)%fixture.shards) != shard || !inside(row, lo, true) || !inside(row, hi, false) {
						continue
					}
					rows = append(rows, row)
					if len(rows) == size {
						break
					}
				}
				return rows, nil
			}, fixture.hydrate, budget)
	}
	result, err := categoryProductPhysicalPage(t.Context(), page, page.Limit(), after, before, budget, fixture.shards, scan)
	if err != nil {
		t.Fatal(err)
	}
	if result.HasNext && result.EndCursor == nil || result.HasPrevious && result.StartCursor == nil {
		t.Fatalf("true page flag without its directional cursor: %+v", result)
	}
	return result
}

func TestCategoryProductTerminalBoundReverseContinuation(t *testing.T) {
	for _, backward := range []bool{false, true} {
		for _, physical := range []bool{true} {
			for _, deleted := range []bool{false, true} {
				t.Run(fmt.Sprintf("backward=%t/physical=%t/deleted=%t", backward, physical, deleted), func(t *testing.T) {
					fixture := newProductPhysicalPageFixture(backward, 3, 0, 1, 2)
					fixture.shards = 1
					for i := range fixture.rows {
						uid := i + 1
						if !backward {
							uid = len(fixture.rows) - i
						}
						fixture.rows[i].ProductUID = mustParseUUID(fmt.Sprintf("00000000-0000-0000-0000-%012d", uid))
						fixture.rows[i].CreationTimestamp = fixture.rows[0].CreationTimestamp
					}
					if deleted {
						// The deleted boundary and live predecessor can be
						// different physical incarnations of the same UID.
						fixture.rows[1].ProductUID = fixture.rows[2].ProductUID
						if !backward {
							fixture.rows[1].ScopeToken, fixture.rows[2].ScopeToken = fixture.rows[2].ScopeToken, fixture.rows[1].ScopeToken
						}
						delete(fixture.live, fixture.rows[2].ScopeToken)
					}
					bound := fixture.rows[2]
					bound.physicalCursor = physical
					cursorID := bound.ProductUID.String()
					if physical {
						cursorID += "|" + bound.ScopeToken
					}
					position, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(&datastore.PageCursor{CreatedAt: bound.CreationTimestamp, ID: cursorID}))
					if err != nil {
						t.Fatal(err)
					}
					page := datastore.PageParams{First: 10}
					var after, before *categoryProductRow
					after = position
					if backward {
						page = datastore.PageParams{Last: 10}
						after, before = nil, position
					}
					terminal := scanDistributedProductFixture(t, fixture, page, after, before)
					if len(terminal.Items) != 0 || terminal.HasNext || terminal.HasPrevious ||
						terminal.StartCursor != nil || terminal.EndCursor != nil {
						t.Fatalf("invalid terminal page: %+v", terminal)
					}
					page, after, before = datastore.PageParams{Last: 10}, nil, position
					if backward {
						page, after, before = datastore.PageParams{First: 10}, position, nil
					}
					opposite := scanDistributedProductFixture(t, fixture, page, after, before)
					var got, want []string
					for _, item := range opposite.Items {
						got = append(got, item.UID)
					}
					for i := range fixture.rows {
						index := i
						if backward {
							index = len(fixture.rows) - 1 - i
						}
						row := fixture.rows[index]
						if row.ProductUID == bound.ProductUID && row.ScopeToken == bound.ScopeToken {
							continue
						}
						if fixture.live[row.ScopeToken] {
							want = append(want, row.ProductUID.String())
						}
					}
					if strings.Join(got, ",") != strings.Join(want, ",") {
						t.Fatalf("reverse continuation skipped products: got %v, want %v", got, want)
					}
				})
			}
		}
	}
}

func TestCategoryProductMixedBoundsResumeExactTuple(t *testing.T) {
	for _, backward := range []bool{false, true} {
		for _, offset := range []int{0, 1} {
			t.Run(fmt.Sprintf("backward=%t/offset=%d", backward, offset), func(t *testing.T) {
				fixture := newProductPhysicalPageFixture(false, 3, 0, 1, 2)
				fixture.shards = 1
				created := fixture.rows[0].CreationTimestamp
				for i := range fixture.rows {
					fixture.rows[i].CreationTimestamp = created
					fixture.rows[i].ProductUID = mustParseUUID(fmt.Sprintf("00000000-0000-0000-0000-%012d", 3-i))
				}
				after, before := fixture.rows[offset], fixture.rows[offset+1]
				after.physicalCursor, before.physicalCursor = true, true
				page := datastore.PageParams{First: 1}
				if backward {
					page.Last, page.First = 1, 0
				}
				result := scanDistributedProductFixture(t, fixture, page, &after, &before)
				if len(result.Items) != 0 || result.HasPrevious || result.HasNext ||
					result.StartCursor != nil || result.EndCursor != nil {
					t.Fatalf("mixed bounds returned unexpected flags: %+v", result)
				}
				for _, direction := range []struct {
					cursor *datastore.PageCursor
					more   bool
					page   datastore.PageParams
					older  bool
					want   string
				}{
					{result.StartCursor, result.HasPrevious, datastore.PageParams{Last: 1}, false, after.ProductUID.String()},
					{result.EndCursor, result.HasNext, datastore.PageParams{First: 1}, true, before.ProductUID.String()},
				} {
					if !direction.more {
						continue
					}
					if direction.cursor == nil {
						t.Fatal("missing continuation")
					}
					position, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(direction.cursor))
					if err != nil {
						t.Fatal(err)
					}
					var lower, upper *categoryProductRow
					if direction.older {
						lower = position
					} else {
						upper = position
					}
					resumed := scanDistributedProductFixture(t, fixture, direction.page, lower, upper)
					if len(resumed.Items) != 1 || resumed.Items[0].UID != direction.want {
						t.Fatalf("resumed got %+v, want %s", resumed.Items, direction.want)
					}
				}
			})
		}
	}
}

func TestCategoryProductEqualBoundsResumeSingleLiveTuple(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			fixture := newProductPhysicalPageFixture(false, 1, 0)
			fixture.shards = 1
			bound := fixture.rows[0]
			bound.physicalCursor = true
			page := datastore.PageParams{First: 1}
			if backward {
				page = datastore.PageParams{Last: 1}
			}
			result := scanDistributedProductFixture(t, fixture, page, &bound, &bound)
			if len(result.Items) != 0 || result.HasPrevious || result.HasNext ||
				result.StartCursor != nil || result.EndCursor != nil {
				t.Fatalf("equal bounds returned unexpected flags: %+v", result)
			}
			for _, direction := range []struct {
				cursor *datastore.PageCursor
				more   bool
				page   datastore.PageParams
				older  bool
			}{
				{result.StartCursor, result.HasPrevious, datastore.PageParams{Last: 1}, false},
				{result.EndCursor, result.HasNext, datastore.PageParams{First: 1}, true},
			} {
				if !direction.more {
					continue
				}
				if direction.cursor == nil {
					t.Fatal("missing continuation")
				}
				position, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(direction.cursor))
				if err != nil {
					t.Fatal(err)
				}
				var after, before *categoryProductRow
				if direction.older {
					after = position
				} else {
					before = position
				}
				resumed := scanDistributedProductFixture(t, fixture, direction.page, after, before)
				if len(resumed.Items) != 1 || resumed.Items[0].UID != bound.ProductUID.String() {
					t.Fatalf("continuation skipped the live bound: %+v", resumed.Items)
				}
			}
		})
	}
}

func TestCategoryProductDistributedWrapperContinuations(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			fixture := newProductPhysicalPageFixture(backward, 4105)
			fixture.shards = 8
			created := fixture.rows[0].CreationTimestamp
			for i := range fixture.rows {
				group := i / 3
				if !backward {
					group = (len(fixture.rows)-1)/3 - group
				}
				offset := time.Duration(i/192) * time.Millisecond
				if !backward {
					offset = -offset
				}
				fixture.rows[i].CreationTimestamp = created.Add(offset)
				fixture.rows[i].ProductUID = mustParseUUID(fmt.Sprintf("00000000-0000-0000-0000-%012d", group+1))
				token := i % 3
				if !backward {
					token = 2 - token
				}
				fixture.rows[i].ScopeToken = fmt.Sprintf("scope-%d", token)
			}
			// More than 4096 retired rows, with live lookahead on different shards.
			live := make(map[gocql.UUID]bool)
			for _, i := range []int{4098, 4101, 4104} {
				live[fixture.rows[i].ProductUID] = true
				fixture.live[fixture.rows[i].ScopeToken] = true
			}
			// Scope tokens repeat across UIDs; hydrate by both physical identity and UID.
			fixture.live = make(map[string]bool)
			for i := range fixture.rows {
				fixture.rows[i].ScopeToken = fmt.Sprintf("%s-%012d", fixture.rows[i].ScopeToken, i/3)
				if live[fixture.rows[i].ProductUID] && i%3 == 0 {
					fixture.live[fixture.rows[i].ScopeToken] = true
				}
			}
			decode := func(cursor *datastore.PageCursor) *categoryProductRow {
				t.Helper()
				if cursor == nil {
					t.Fatal("missing continuation")
				}
				position, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(cursor))
				if err != nil {
					t.Fatalf("invalid continuation: %v", err)
				}
				return position
			}
			// Resume a direction to exhaustion, checking every wrapper response.
			walk := func(reverse bool, start *categoryProductRow) []string {
				t.Helper()
				var got []string
				position := start
				for turn := 0; turn < 100; turn++ {
					page := datastore.PageParams{First: 2}
					var after, before *categoryProductRow
					if reverse {
						page = datastore.PageParams{Last: 2}
						before = position
					} else {
						after = position
					}
					result := scanDistributedProductFixture(t, fixture, page, after, before)
					if reverse {
						for i := len(result.Items) - 1; i >= 0; i-- {
							got = append(got, result.Items[i].UID)
						}
						if !result.HasPrevious {
							return got
						}
						position = decode(result.StartCursor)
					} else {
						for _, item := range result.Items {
							got = append(got, item.UID)
						}
						if !result.HasNext {
							return got
						}
						position = decode(result.EndCursor)
					}
				}
				t.Fatal("listing did not terminate")
				return nil
			}
			expected := func(reverse bool, position *categoryProductRow) []string {
				t.Helper()
				var want []string
				for i := range fixture.rows {
					index := i
					if reverse != backward {
						index = len(fixture.rows) - 1 - i
					}
					row := fixture.rows[index]
					if !fixture.live[row.ScopeToken] {
						continue
					}
					if position != nil {
						before := categoryProductRowBefore
						if position.physicalCursor {
							before = categoryProductPhysicalRowBefore
						}
						equal := !before(row, *position) && !before(*position, row)
						if ((!reverse && !before(row, *position)) || (reverse && !before(*position, row))) &&
							!(equal && position.State == cursorInclusiveState) {
							continue
						}
					}
					want = append(want, row.ProductUID.String())
				}
				return want
			}
			var position *categoryProductRow
			var got []string
			oppositeChecks := 0
			for turn := 0; turn < 100; turn++ {
				page := datastore.PageParams{First: 2}
				var after, before *categoryProductRow
				if backward {
					page = datastore.PageParams{Last: 2}
					before = position
				} else {
					after = position
				}
				result := scanDistributedProductFixture(t, fixture, page, after, before)
				if backward {
					for i := len(result.Items) - 1; i >= 0; i-- {
						got = append(got, result.Items[i].UID)
					}
				} else {
					for _, item := range result.Items {
						got = append(got, item.UID)
					}
				}
				opposite, cursor := result.HasPrevious, result.StartCursor
				if backward {
					opposite, cursor = result.HasNext, result.EndCursor
				}
				if opposite {
					bound := decode(cursor)
					resumed, want := walk(!backward, bound), expected(!backward, bound)
					if strings.Join(resumed, ",") != strings.Join(want, ",") {
						t.Fatalf("opposite resume got %v, want %v", resumed, want)
					}
					oppositeChecks++
				}
				more, cursor := result.HasNext, result.EndCursor
				if backward {
					more, cursor = result.HasPrevious, result.StartCursor
				}
				if !more {
					if want := expected(backward, nil); strings.Join(got, ",") != strings.Join(want, ",") {
						t.Fatalf("got %v, want %v", got, want)
					}
					if oppositeChecks == 0 {
						t.Fatal("no opposite-direction continuation exercised")
					}
					edge := fixture.rows[4098]
					legacy, err := decodeCategoryProductPosition(encodeKeysetCursor(edge.CreationTimestamp, edge.ProductUID.String()))
					if !errors.Is(err, datastore.ErrInvalidArgument) || legacy != nil {
						t.Fatalf("legacy edge cursor must be rejected: %+v, %v", legacy, err)
					}
					return
				}
				position = decode(cursor)
			}
			t.Fatal("listing did not terminate")
		})
	}
}

func TestProductListingPhysicalContinuation(t *testing.T) {
	for _, backward := range []bool{false, true} {
		direction := "forward"
		if backward {
			direction = "backward"
		}
		for _, tc := range []struct {
			name        string
			count       int
			live        []int
			limit       int
			sameKey     bool
			budget      bool
			distributed bool
		}{
			{"retired-before-live", 4100, []int{4097, 4098, 4099}, 2, false, false, false},
			{"all-retired", 4100, nil, 2, false, false, false},
			{"all-retired-exact-budget", 4096, nil, 2, false, true, false},
			{"live-lookahead", 3, []int{0, 1, 2}, 1, false, false, false},
			{"budget-adjacent-live", 4098, []int{0, 4096, 4097}, 2, false, false, false},
			{"lookup-budget-live", 4098, []int{4096, 4097}, 2, false, true, false},
			{"same-key-retired-incarnations", 4100, []int{4097}, 2, true, false, false},
			{"distributed-order", 160, []int{1, 2, 31, 32, 63, 64, 100, 159}, 2, false, false, true},
		} {
			t.Run(direction+"/"+tc.name, func(t *testing.T) {
				fixture := newProductPhysicalPageFixture(backward, tc.count, tc.live...)
				fixture.liveOnly = true
				fixture.distributed = tc.distributed
				if tc.budget {
					fixture.shards = 1
					fixture.batch = projectionListLookupBudget / projectionListQueryBudget
				}
				if tc.sameKey {
					fixture.live = make(map[string]bool)
					for i := range fixture.rows {
						fixture.rows[i].CreationTimestamp = fixture.rows[0].CreationTimestamp
						fixture.rows[i].ProductUID = fixture.rows[0].ProductUID
						tokenIndex := i
						if !backward {
							tokenIndex = len(fixture.rows) - i
						}
						fixture.rows[i].ScopeToken = fmt.Sprintf("incarnation-%06d", tokenIndex)
					}
					for _, i := range tc.live {
						fixture.live[fixture.rows[i].ScopeToken] = true
					}
				}
				var position *categoryProductRow
				var got []string
				completed := false
				for turn := 0; turn < 20; turn++ {
					fixture.queries.Store(0)
					fixture.lookups.Store(0)
					fixture.fetched.Store(0)
					result, err := readProductPhysicalPage(t.Context(), fixture, position, tc.limit)
					if err != nil {
						t.Fatalf("turn %d: %v", turn, err)
					}
					if fixture.queries.Load() > projectionListQueryBudget || fixture.lookups.Load() > projectionListLookupBudget ||
						fixture.fetched.Load() > projectionListLookupBudget {
						t.Fatalf("turn %d exceeded budgets: queries=%d lookups=%d fetched=%d", turn, fixture.queries.Load(), fixture.lookups.Load(), fixture.fetched.Load())
					}
					if fixture.lookups.Load() > int64(len(tc.live)) || fixture.fetched.Load() > int64(len(tc.live)) {
						t.Fatalf("GUARD rows entered the LIVE query: lookups=%d fetched=%d live=%d", fixture.lookups.Load(), fixture.fetched.Load(), len(tc.live))
					}
					items := result.Items
					if len(items) > tc.limit {
						t.Fatalf("turn %d returned %d items for limit %d", turn, len(items), tc.limit)
					}
					if len(items) == 0 {
						if result.StartCursor != nil || result.EndCursor != nil || result.HasNext || result.HasPrevious {
							t.Fatalf("empty page must have null cursors and false flags: %+v", result)
						}
					} else {
						if len(result.ItemCursors) != len(items) {
							t.Fatalf("turn %d missing exact edge cursors", turn)
						}
						for i, item := range items {
							edge, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(result.ItemCursors[i]))
							if err != nil || edge.ProductUID.String() != item.UID || !edge.CreationTimestamp.Equal(item.CreationTimestamp) || edge.ScopeToken == "" {
								t.Fatalf("turn %d edge %d lost full tuple: %+v, %v", turn, i, edge, err)
							}
							matched := false
							for _, liveIndex := range tc.live {
								row := fixture.rows[liveIndex]
								if row.ProductUID == edge.ProductUID && row.ScopeToken == edge.ScopeToken && row.CreationTimestamp.Equal(edge.CreationTimestamp) {
									matched = true
									break
								}
							}
							if !matched {
								t.Fatalf("turn %d edge %d does not match a LIVE tuple: %+v", turn, i, edge)
							}
						}
						if *result.StartCursor != *result.ItemCursors[0] || *result.EndCursor != *result.ItemCursors[len(items)-1] {
							t.Fatalf("turn %d page bounds do not match actual edges", turn)
						}
					}
					if backward {
						for i := len(items) - 1; i >= 0; i-- {
							got = append(got, items[i].UID)
						}
					} else {
						for _, item := range items {
							got = append(got, item.UID)
						}
					}
					cursor, more := result.EndCursor, result.HasNext
					if backward {
						cursor, more = result.StartCursor, result.HasPrevious
					}
					if !more {
						completed = true
						break
					}
					if cursor == nil {
						t.Fatalf("turn %d advertises more without a continuation", turn)
					}
					next, err := decodeCategoryProductPosition(datastore.EncodeCategoryProductPosition(cursor))
					if err != nil {
						t.Fatalf("turn %d invalid continuation: %v", turn, err)
					}
					if !next.physicalCursor || next.ScopeToken == "" || !next.CreationTimestamp.Equal(cursor.CreatedAt) {
						t.Fatalf("turn %d lost physical cursor identity: %+v", turn, next)
					}
					if position != nil && ((!backward && !categoryProductPhysicalRowBefore(*next, *position)) ||
						(backward && !categoryProductPhysicalRowBefore(*position, *next))) {
						t.Fatalf("turn %d did not advance: %v -> %v", turn, position, next)
					}
					position = next
				}
				if !completed {
					t.Fatal("listing did not terminate")
				}
				want := make([]string, 0, len(tc.live))
				for _, index := range tc.live {
					want = append(want, fixture.rows[index].ProductUID.String())
				}
				if strings.Join(got, ",") != strings.Join(want, ",") {
					t.Fatalf("got %v, want %v", got, want)
				}
			})
		}
	}
}
