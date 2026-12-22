// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/99designs/gqlgen/client"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestProductRegistryListingBoundsPreserveTupleOrder(t *testing.T) {
	namespace := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	other := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	bound := &categoryProductRow{CreationTimestamp: at, ProductUID: registryTestUUID(t, "00000001-0000-1000-8000-000000000001")}
	for _, id := range []string{
		"00000000-0000-1000-8000-000000000001", "00000001-0000-1000-8000-000000000001",
		"00000001-0000-4000-8000-000000000001",
	} {
		for _, offset := range []time.Duration{-time.Millisecond, 0, time.Millisecond} {
			row := categoryProductRow{CreationTimestamp: at.Add(offset), ProductUID: registryTestUUID(t, id)}
			for shard := range productNamespaceShardCount {
				window, err := productRegistryListingBounds(namespace, int8(shard), productListingBounds{after: bound}, nil, false)
				require.NoError(t, err)
				key, err := productRegistryListingBounds(namespace, int8(shard), productListingBounds{}, &row, false)
				require.NoError(t, err)
				require.Equal(t, categoryProductRowBefore(row, *bound), key.lower > window.lower)
				otherWindow, err := productRegistryListingBounds(other, int8(shard), productListingBounds{}, nil, false)
				require.NoError(t, err)
				require.True(t, key.lower < otherWindow.lower || key.lower > otherWindow.upper)
			}
		}
	}
}

func TestProductRegistryListingSkipsTombstonesAndResumes(t *testing.T) {
	namespace := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	var entries []productRegistryEntry
	for i := 1; len(entries) < 8; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i)
		uid := registryTestUUID(t, id)
		if productNamespaceShard(uid.String()) != 0 {
			continue
		}
		image := productRegistryAuthorityFixture(t, id, id)
		image.CreationTimestamp = image.CreationTimestamp.Add(time.Duration(i) * time.Millisecond)
		key, err := productRegistryAuthorityKey(namespace, uid, image.CreationTimestamp)
		require.NoError(t, err)
		change, err := productRegistryNextChange(productRegistryEntry{Key: key}, image, false)
		require.NoError(t, err)
		entries = append(entries, change.Entry)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Key.Key < entries[j].Key.Key })
	entries[1].Tombstone, entries[2].Tombstone, entries[3].Tombstone = true, true, true
	read := func(backward bool) func(context.Context, productRegistryListBounds, int) ([]productRegistryEntry, error) {
		return func(_ context.Context, w productRegistryListBounds, limit int) ([]productRegistryEntry, error) {
			var page []productRegistryEntry
			for i := range entries {
				index := i
				if backward {
					index = len(entries) - 1 - i
				}
				entry := entries[index]
				key := entry.Key.Key
				if key < w.lower || (key == w.lower && !w.lowerInclusive) ||
					key > w.upper || (key == w.upper && !w.upperInclusive) {
					continue
				}
				page = append(page, entry)
				if len(page) == limit {
					break
				}
			}
			return page, nil
		}
	}
	first, err := scanProductRegistryListingShard(t.Context(), namespace, 0, productListingBounds{}, nil, false, 8, read(false))
	require.NoError(t, err)
	require.Len(t, first, 8)
	require.Equal(t, "RETIRED", first[1].State)
	inclusive := first[0]
	inclusive.State = cursorInclusiveState
	included, err := scanProductRegistryListingShard(t.Context(), namespace, 0,
		productListingBounds{after: &inclusive}, nil, false, 1, read(false))
	require.NoError(t, err)
	require.Len(t, included, 1)
	require.Equal(t, first[0].ProductUID, included[0].ProductUID)
	deletedKey, err := productRegistryAuthorityKey(namespace, first[1].ProductUID, first[1].CreationTimestamp)
	require.NoError(t, err)
	for i := range entries {
		if entries[i].Key == deletedKey {
			entries[i].Tombstone = true
		}
	}
	second, err := scanProductRegistryListingShard(t.Context(), namespace, 0, productListingBounds{}, &first[1], false, 2, read(false))
	require.NoError(t, err)
	require.Len(t, second, 2)
	require.True(t, categoryProductRowBefore(second[0], first[1]))
	for i := range entries {
		if entries[i].Key == deletedKey {
			entries[i].Tombstone = false
		}
	}
	back, err := scanProductRegistryListingShard(t.Context(), namespace, 0, productListingBounds{}, &second[0], true, 2, read(true))
	require.NoError(t, err)
	require.Len(t, back, 2)
	require.Equal(t, first[1].ProductUID, back[0].ProductUID)
	require.Equal(t, first[0].ProductUID, back[1].ProductUID)

	other := gocql.UUID{1}
	empty, err := scanProductRegistryListingShard(t.Context(), other, 0, productListingBounds{}, nil, false, 2, read(false))
	require.NoError(t, err)
	require.Empty(t, empty)
	_, err = scanProductRegistryListingShard(t.Context(), namespace, 0, productListingBounds{}, nil, false, 1,
		func(context.Context, productRegistryListBounds, int) ([]productRegistryEntry, error) {
			return []productRegistryEntry{entries[len(entries)-1], entries[0]}, nil
		})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestProductRegistryListingAfterDeleteAndRestart(t *testing.T) {
	namespace := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	registry := &productRegistryModel{
		fence:   productRegistryFence{1, gocql.UUID{}, productRegistryActive},
		entries: map[productRegistryKey]productRegistryEntry{},
	}
	store := &productRegistryAuthorityModel{registry: registry}
	var images []productRegistryImportedAuthority
	for i := 1; len(images) < 3; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i)
		uid := registryTestUUID(t, id)
		if productNamespaceShard(uid.String()) != 0 {
			continue
		}
		image := productRegistryAuthorityFixture(t, id, id)
		image.CreationTimestamp = image.CreationTimestamp.Add(time.Duration(i) * time.Millisecond)
		operation := fmt.Sprintf("11111111-1111-4111-8111-%012x", i)
		require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, operation))
		images = append(images, image)
	}
	uidKey, err := productRegistryUIDKey(images[1].UID)
	require.NoError(t, err)
	stale, err := readProductRegistrySnapshot(t.Context(), store, uidKey)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), store, images[1].UID, stale, nil, "1",
		"22222222-2222-4222-8222-222222222222"))
	restarted := &productRegistryAuthorityModel{registry: registry}
	next := stale.image
	next.ResourceVersion = "2"
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, images[1].UID, stale, &next, "1",
		"33333333-3333-4333-8333-333333333333"), datastore.ErrConflict)

	read := func(_ context.Context, w productRegistryListBounds, limit int) ([]productRegistryEntry, error) {
		var entries []productRegistryEntry
		for key, entry := range registry.entries {
			if key.Kind == productRegistryAuthority && key.Key > w.lower && key.Key < w.upper {
				entries = append(entries, entry)
			}
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Key.Key < entries[j].Key.Key })
		if len(entries) > limit {
			entries = entries[:limit]
		}
		return entries, nil
	}
	cursor := &categoryProductRow{CreationTimestamp: images[1].CreationTimestamp, ProductUID: images[1].UID}
	page, err := scanProductRegistryListingShard(t.Context(), namespace, 0,
		productListingBounds{after: cursor}, nil, false, 1, read)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.Equal(t, images[0].UID, page[0].ProductUID)
}

func TestProductRegistryListingLongDeletedRun(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			rows := make([]categoryProductRow, 10001)
			for i := range rows {
				offset := time.Duration(i) * time.Millisecond
				if !backward {
					offset = -offset
				}
				rows[i] = categoryProductRow{CreationTimestamp: created.Add(offset),
					ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"}
			}
			rows[len(rows)-1].State = ""
			for _, withLeadingProduct := range []bool{false, true} {
				if withLeadingProduct {
					rows[0].State = ""
				}
				budget := &productRegistryListingBudget{}
				items, _, more, err := collectProductRegistryListingPage(t.Context(), backward, 2, 1,
					projectionListQueryBudget, budget,
					func(_ context.Context, _ int8, position *categoryProductRow) ([]categoryProductRow, error) {
						var page []categoryProductRow
						for _, row := range rows {
							if position != nil && ((!backward && !categoryProductRowBefore(row, *position)) ||
								(backward && !categoryProductRowBefore(*position, row))) {
								continue
							}
							page = append(page, row)
							if len(page) == productRegistryListingBatchSize {
								break
							}
						}
						return page, nil
					}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
						return &datastore.Product{UID: row.ProductUID.String(), CreationTimestamp: row.CreationTimestamp}, nil
					})
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				require.LessOrEqual(t, budget.queries, projectionListQueryBudget)
				require.False(t, more)
				require.Nil(t, items)
			}
		})
	}
}

func TestProductRegistryListingPageInfoProbesAreBounded(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			position := &categoryProductRow{CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				ProductUID: registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")}
			relation := "<="
			if backward {
				relation = ">="
			}
			bounds, direction, err := productRegistryListingProbeBounds(position, relation)
			require.NoError(t, err)
			require.Equal(t, backward, direction)
			if backward {
				require.Equal(t, cursorInclusiveState, bounds.before.State)
			} else {
				require.Equal(t, cursorInclusiveState, bounds.after.State)
			}
			budget := &productRegistryListingBudget{}
			calls := 0
			found, err := probeProductRegistryListing(t.Context(), productNamespaceShardCount, budget,
				func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
					calls++
					rows := make([]categoryProductRow, productRegistryListingBatchSize)
					return rows, nil
				}, func(context.Context, categoryProductRow) (*datastore.Product, error) {
					return &datastore.Product{}, nil
				})
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, 1, calls)
			require.Equal(t, 1, budget.queries)
			found, err = probeProductRegistryListing(t.Context(), 2, &productRegistryListingBudget{},
				func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) { return nil, nil },
				func(context.Context, categoryProductRow) (*datastore.Product, error) {
					t.Fatal("empty live index must not hydrate")
					return nil, nil
				})
			require.NoError(t, err)
			require.False(t, found)
		})
	}
	budget := &productRegistryListingBudget{queries: projectionListQueryBudget}
	found, err := probeProductRegistryListing(t.Context(), 1, budget,
		func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
			t.Fatal("budget exceeded")
			return nil, nil
		},
		func(context.Context, categoryProductRow) (*datastore.Product, error) { return nil, nil })
	require.False(t, found)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, last, more, err := collectProductRegistryListingPage(t.Context(), false, 1, 1,
		projectionListQueryBudget, budget,
		func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
			t.Fatal("budget exceeded")
			return nil, nil
		},
		func(context.Context, categoryProductRow) (*datastore.Product, error) { return nil, nil })
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Nil(t, last)
	require.False(t, more)
}

func TestProductRegistryListingPageInfoUsesEdges(t *testing.T) {
	bound := &categoryProductRow{CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ProductUID: registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")}
	last := &categoryProductRow{CreationTimestamp: bound.CreationTimestamp.Add(-time.Millisecond),
		ProductUID: registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), State: "RETIRED"}
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			page := datastore.PageParams{First: 1}
			bounds := productListingBounds{after: bound}
			relation := ">="
			if backward {
				page = datastore.PageParams{Last: 1}
				bounds = productListingBounds{before: bound}
				relation = "<="
			}
			probes := 0
			product := &datastore.Product{UID: bound.ProductUID.String(), CreationTimestamp: bound.CreationTimestamp}
			result, err := productRegistryListingPageResult(t.Context(), []*datastore.Product{product}, last, true, page, bounds,
				func(_ context.Context, position *categoryProductRow, got string) (bool, error) {
					probes++
					require.Equal(t, bound, position)
					require.Equal(t, relation, got)
					return true, nil
				})
			require.NoError(t, err)
			require.Len(t, result.Items, 1)
			require.True(t, result.HasNext)
			require.True(t, result.HasPrevious)
			require.Equal(t, 1, probes)
			if backward {
				require.Equal(t, product.UID, result.StartCursor.ID)
				require.NotNil(t, result.EndCursor)
			} else {
				require.Equal(t, product.UID, result.EndCursor.ID)
				require.NotNil(t, result.StartCursor)
			}
		})
	}
	_, err := productRegistryListingPageResult(t.Context(), nil, nil, true, datastore.PageParams{First: 1},
		productListingBounds{}, nil)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductRegistryListingProbeResumesTombstoneOnlyBatch(t *testing.T) {
	rows := make([]categoryProductRow, productRegistryListingBatchSize)
	for i := range rows {
		rows[i] = categoryProductRow{CreationTimestamp: time.UnixMilli(int64(i)),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"}
	}
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("live=%t", live), func(t *testing.T) {
			budget := &productRegistryListingBudget{}
			calls := 0
			found, err := probeProductRegistryListing(t.Context(), 1, budget,
				func(_ context.Context, _ int8, position *categoryProductRow) ([]categoryProductRow, error) {
					calls++
					if calls == 1 {
						require.Nil(t, position)
						return rows, nil
					}
					require.Equal(t, rows[len(rows)-1], *position)
					if live {
						return []categoryProductRow{{ProductUID: gocql.TimeUUID()}}, nil
					}
					return nil, nil
				}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
					require.Empty(t, row.State)
					return &datastore.Product{UID: row.ProductUID.String()}, nil
				})
			require.NoError(t, err)
			require.Equal(t, live, found)
			require.Equal(t, 2, calls)
		})
	}
}

func TestProductRegistryListingPendingAuthorityDoesNotBecomePartialPage(t *testing.T) {
	for _, backward := range []bool{false, true} {
		items, last, more, err := collectProductRegistryListingPage(t.Context(), backward, 2, 1,
			projectionListQueryBudget, &productRegistryListingBudget{},
			func(context.Context, int8, *categoryProductRow) ([]categoryProductRow, error) {
				return []categoryProductRow{{State: "RETIRED"}, {ProductUID: gocql.TimeUUID()}}, nil
			}, func(context.Context, categoryProductRow) (*datastore.Product, error) {
				return nil, datastore.ErrNotFound
			})
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.ErrorIs(t, err, datastore.ErrNotFound)
		require.Nil(t, items)
		require.Nil(t, last)
		require.False(t, more)
	}
}

func TestProductRegistryListingEmptyDeletedBoundsPreserveCursorContract(t *testing.T) {
	bound := &categoryProductRow{CreationTimestamp: time.UnixMilli(1000), ProductUID: gocql.TimeUUID()}
	for _, backward := range []bool{false, true} {
		page := datastore.PageParams{First: 1}
		bounds := productListingBounds{after: bound}
		if backward {
			page = datastore.PageParams{Last: 1}
			bounds = productListingBounds{before: bound}
		}
		result, err := productRegistryListingPageResult(t.Context(), nil, nil, false, page, bounds,
			func(context.Context, *categoryProductRow, string) (bool, error) { return true, nil })
		require.NoError(t, err)
		require.Empty(t, result.Items)
		cursor := result.StartCursor
		if backward {
			cursor = result.EndCursor
		}
		require.NotNil(t, cursor)
		require.Equal(t, bound.ProductUID.String(), cursor.ID)
		require.True(t, cursor.Inclusive)
	}
}

func TestProductRegistryListingMergeAcrossShards(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			var shards [2][]categoryProductRow
			var expected []string
			for i := range 40 {
				offset := -time.Duration(i) * time.Millisecond
				if backward {
					offset = -offset
				}

				row := categoryProductRow{CreationTimestamp: created.Add(offset),
					ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"}
				if i == 5 || i == 22 || i == 39 {
					row.State = ""
					expected = append(expected, row.ProductUID.String())
				}
				shards[i%2] = append(shards[i%2], row)
			}
			var cursor *categoryProductRow
			var actual []string
			for turn := 0; turn < 4; turn++ {
				budget := &productRegistryListingBudget{}
				items, last, more, err := collectProductRegistryListingPage(t.Context(), backward, 1, 2, 8, budget,
					func(_ context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
						if position == nil {
							position = cursor
						}
						var batch []categoryProductRow
						for _, row := range shards[shard] {
							if position != nil && ((!backward && !categoryProductRowBefore(row, *position)) ||
								(backward && !categoryProductRowBefore(*position, row))) {
								continue
							}
							batch = append(batch, row)
							if len(batch) == productRegistryListingBatchSize {
								break
							}
						}
						return batch, nil
					}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
						return &datastore.Product{UID: row.ProductUID.String(), CreationTimestamp: row.CreationTimestamp}, nil
					})
				require.NoError(t, err)
				require.LessOrEqual(t, budget.queries, 8)
				if backward {
					reverseRows(items)
				}
				for _, item := range items {
					actual = append(actual, item.UID)
				}
				if !more {
					break
				}
				require.NotNil(t, last)
				if cursor != nil {
					require.NotEqual(t, cursor.ProductUID, last.ProductUID)
				}
				product := items[len(items)-1]
				if backward {
					product = items[0]
				}
				cursor = &categoryProductRow{CreationTimestamp: product.CreationTimestamp}
				cursor.ProductUID = registryTestUUID(t, product.UID)
			}
			require.Equal(t, expected, actual)
		})
	}
}

type selectorRegistryListingFixture struct {
	datastore.Datastore
	namespace string
	rows      []categoryProductRow
	emptyPage bool
	progress  *productRegistryAuthorityModel
	revision  int64
	budget    *productRegistryListingBudget
}

func (s *selectorRegistryListingFixture) GetNamespaceByName(context.Context, string) (*datastore.Namespace, error) {
	return &datastore.Namespace{UID: s.namespace, Name: "shop"}, nil
}

func (s *selectorRegistryListingFixture) ProductCursorKey(context.Context) ([]byte, error) {
	return bytes.Repeat([]byte{79}, 32), nil
}

func (s *selectorRegistryListingFixture) ListProducts(ctx context.Context, _ string, page datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	if s.emptyPage {
		return &datastore.PageResult[datastore.Product]{HasNext: true}, nil
	}
	key, err := s.ProductCursorKey(ctx)
	if err != nil {
		return nil, err
	}
	codec, err := datastore.NewProductCursorCodec(key)
	if err != nil {
		return nil, err
	}
	bounds, err := decodeProductListingBounds(codec, s.namespace, page)
	if err != nil {
		return nil, err
	}
	backward := page.Last > 0
	if s.progress == nil {
		s.progress = &productRegistryAuthorityModel{registry: &productRegistryModel{
			fence:   productRegistryFence{Generation: 1, Phase: productRegistryActive},
			entries: map[productRegistryKey]productRegistryEntry{},
		}}
	}
	namespace, err := gocql.ParseUUID(s.namespace)
	if err != nil {
		return nil, err
	}
	snapshot := productRegistryNamespaceListingSnapshot{registry: s.progress.registry.fence,
		importRevision: 2, barrierRevision: 2, namespaceBirth: 1}
	for i := range snapshot.mutations {
		snapshot.mutations[i].revision = s.revision
	}
	budget := &productRegistryListingBudget{}
	s.budget = budget
	var scans [productNamespaceShardCount]productRegistryListingScan
	items, last, more, err := collectProductRegistryListingPage(ctx, backward, page.Limit(), productNamespaceShardCount,
		projectionListQueryBudget, budget,
		func(ctx context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
			return readProductRegistryListingWithProgress(ctx, s.progress, namespace, shard, bounds, position,
				backward, snapshot, &scans[shard], budget,
				func(_ context.Context, position *categoryProductRow) ([]categoryProductRow, error) {
					if position == nil {
						position = bounds.after
						if backward {
							position = bounds.before
						}
					}
					var batch []categoryProductRow
					for i := range s.rows {
						index := i
						if backward {
							index = len(s.rows) - i - 1
						}
						row := s.rows[index]
						row.Shard = productNamespaceShard(row.ProductUID.String())
						if row.Shard != shard {
							continue
						}
						if position != nil && ((!backward && !categoryProductRowBefore(row, *position)) ||
							(backward && !categoryProductRowBefore(*position, row))) {
							continue
						}
						batch = append(batch, row)
						if len(batch) == productRegistryListingBatchSize {
							break
						}
					}
					return batch, nil
				})
		}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
			return &datastore.Product{UID: row.ProductUID.String(), Name: row.ProductUID.String(),
				Namespace: "shop", NamespaceUID: s.namespace, CreationTimestamp: row.CreationTimestamp,
				Labels: map[string]string{"published": "yes"}}, nil
		})
	if err != nil {
		return nil, err
	}
	return productRegistryListingPageResult(ctx, items, last, more, page, productListingBounds{}, nil)
}

func TestCollectionSelectorRegistryListingDoesNotOmitProducts(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fixture := &selectorRegistryListingFixture{namespace: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	selector := catalog.LabelSelector{MatchLabels: map[string]string{"published": "yes"}}
	for i := range 650 {
		row := categoryProductRow{CreationTimestamp: base.Add(-time.Duration(i) * time.Millisecond),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1))}
		if i >= 250 && i < 350 {
			row.State = "RETIRED"
		}

		fixture.rows = append(fixture.rows, row)
	}
	products, err := listProductsByLabelSelector(t.Context(), fixture, "shop", selector)
	require.NoError(t, err)
	require.Len(t, products, 550)

	for i := 1; i < len(fixture.rows); i++ {
		fixture.rows[i].State = "RETIRED"
	}
	for i := 650; i < 10000; i++ {
		fixture.rows = append(fixture.rows, categoryProductRow{CreationTimestamp: base.Add(-time.Duration(i) * time.Millisecond),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"})
	}
	fixture.rows[len(fixture.rows)-1].State = ""
	fixture.revision += 2
	for attempt := range 32 {
		products, err = listProductsByLabelSelector(t.Context(), fixture, "shop", selector)
		if err == nil {
			break
		}
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Nil(t, products)
		require.Less(t, attempt, 31, "retained tombstone scan never progressed")
	}
	require.NoError(t, err)
	require.Len(t, products, 2)
	fixture.emptyPage = true
	products, err = listProductsByLabelSelector(t.Context(), fixture, "shop", selector)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Nil(t, products)
}

func TestRegistryListingGraphQLEdgeCursorsAcrossTombstones(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fixture := &selectorRegistryListingFixture{namespace: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	for i := range 502 {
		row := categoryProductRow{CreationTimestamp: base.Add(-time.Duration(i) * time.Millisecond),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"}
		if i == 0 || i == 501 {
			row.State = ""
		}
		fixture.rows = append(fixture.rows, row)
	}
	root, err := resolver.NewResolver(resolver.ResolverDeps{Store: fixture, Logger: zap.NewNop()})
	require.NoError(t, err)
	server := client.New(handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root})))
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			size, seek := "first", "after"
			expected := []string{fixture.rows[0].ProductUID.String(), fixture.rows[501].ProductUID.String()}
			if backward {
				size, seek = "last", "before"
				expected[0], expected[1] = expected[1], expected[0]
			}
			cursor := ""
			for _, name := range expected {
				args := size + ":1"
				if cursor != "" {
					args += fmt.Sprintf(",%s:%q", seek, cursor)
				}
				var response struct{ Products model.ProductConnection }
				require.NoError(t, server.Post(`{products(namespace:"shop",`+args+`){
					edges{cursor node{metadata{name}}} pageInfo{startCursor endCursor}
				}}`, &response))
				require.Len(t, response.Products.Edges, 1)
				edge := response.Products.Edges[0]
				require.Equal(t, name, edge.Node.Metadata.Name)
				require.Equal(t, edge.Cursor, *response.Products.PageInfo.StartCursor)
				require.Equal(t, edge.Cursor, *response.Products.PageInfo.EndCursor)
				cursor = edge.Cursor
			}
		})
	}
	for i := 501; i < 10000; i++ {
		fixture.rows = append(fixture.rows, categoryProductRow{CreationTimestamp: base.Add(-time.Duration(i+1) * time.Millisecond),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+2)), State: "RETIRED"})
	}
	fixture.rows[501].State = "RETIRED"
	fixture.rows[len(fixture.rows)-1].State = ""
	fixture.revision += 2
	for _, size := range []string{"first", "last"} {
		var response struct{ Products model.ProductConnection }
		for attempt := range 32 {
			err := server.Post(`{products(namespace:"shop",`+size+`:1){edges{cursor}}}`, &response)
			require.LessOrEqual(t, fixture.budget.queries, projectionListQueryBudget)
			require.LessOrEqual(t, fixture.budget.lookups, projectionListLookupBudget)
			if err == nil {
				break
			}
			require.ErrorContains(t, err, "PROJECTION_NOT_READY")
			require.Empty(t, response.Products.Edges)
			require.Less(t, attempt, 31, "retained tombstone scan never progressed")
		}
		require.Len(t, response.Products.Edges, 1)
	}
}

func TestProductRegistryListingProgressEventuallyProvesEmptyNamespace(t *testing.T) {
	fixture := &selectorRegistryListingFixture{namespace: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	for i := range 10000 {
		fixture.rows = append(fixture.rows, categoryProductRow{CreationTimestamp: time.UnixMilli(int64(10000 - i)),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"})
	}
	for _, backward := range []bool{false, true} {
		page := datastore.PageParams{First: 1}
		if backward {
			page = datastore.PageParams{Last: 1}
		}
		for attempt := range 32 {
			result, err := fixture.ListProducts(t.Context(), "shop", page)
			require.LessOrEqual(t, fixture.budget.queries, projectionListQueryBudget)
			require.LessOrEqual(t, fixture.budget.lookups, projectionListLookupBudget)
			if err == nil {
				require.Empty(t, result.Items)
				require.False(t, result.HasNext)
				require.False(t, result.HasPrevious)
				require.Nil(t, result.StartCursor)
				require.Nil(t, result.EndCursor)
				break
			}
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.Nil(t, result)
			require.Less(t, attempt, 31, "empty namespace never reached a proved terminal page")
		}
	}
}

func TestProductRegistryListingExpiredCheckpointsRestartWithoutFalseCompleteness(t *testing.T) {
	fixture := &selectorRegistryListingFixture{namespace: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	for i := range 10000 {
		fixture.rows = append(fixture.rows, categoryProductRow{CreationTimestamp: time.UnixMilli(int64(10000 - i)),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"})
	}
	page := datastore.PageParams{First: 1}
	result, err := fixture.ListProducts(t.Context(), "shop", page)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Nil(t, result)
	fixture.progress.registry.mu.Lock()
	require.NotEmpty(t, fixture.progress.registry.entries)
	for key := range fixture.progress.registry.entries {
		require.Equal(t, productRegistryProgress, key.Kind)
	}
	fixture.progress.registry.entries = map[productRegistryKey]productRegistryEntry{}
	fixture.progress.registry.mu.Unlock()
	result, err = fixture.ListProducts(t.Context(), "shop", page)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Nil(t, result)
	for attempt := range 32 {
		result, err = fixture.ListProducts(t.Context(), "shop", page)
		if err == nil {
			require.Empty(t, result.Items)
			require.False(t, result.HasNext)
			return
		}
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Less(t, attempt, 31)
	}
}

func TestProductRegistryListingLostCheckpointResponseSurvivesReopen(t *testing.T) {
	fixture := &selectorRegistryListingFixture{namespace: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		progress: &productRegistryAuthorityModel{registry: &productRegistryModel{
			fence:   productRegistryFence{Generation: 1, Phase: productRegistryActive},
			entries: map[productRegistryKey]productRegistryEntry{},
		}, loseAck: true}}
	for i := range 5000 {
		fixture.rows = append(fixture.rows, categoryProductRow{CreationTimestamp: time.UnixMilli(int64(5000 - i)),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"})
	}
	result, err := fixture.ListProducts(t.Context(), "shop", datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Nil(t, result)
	require.NotEmpty(t, fixture.progress.registry.entries)
	fixture.progress = &productRegistryAuthorityModel{registry: fixture.progress.registry}
	for attempt := range 32 {
		result, err = fixture.ListProducts(t.Context(), "shop", datastore.PageParams{First: 1})
		if err == nil {
			require.Empty(t, result.Items)
			require.False(t, result.HasNext)
			return
		}
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Less(t, attempt, 31)
	}
}

func TestProductRegistryListingProgressInvalidatesOnNamespaceMutation(t *testing.T) {
	fixture := &selectorRegistryListingFixture{namespace: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}
	for i := range 10000 {
		fixture.rows = append(fixture.rows, categoryProductRow{CreationTimestamp: time.UnixMilli(int64(10000 - i)),
			ProductUID: registryTestUUID(t, fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)), State: "RETIRED"})
	}

	_, err := fixture.ListProducts(t.Context(), "shop", datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	inserted := categoryProductRow{CreationTimestamp: fixture.rows[1].CreationTimestamp,
		ProductUID: registryTestUUID(t, "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee")}
	fixture.rows = append(fixture.rows, inserted)
	sort.Slice(fixture.rows, func(i, j int) bool { return categoryProductRowBefore(fixture.rows[j], fixture.rows[i]) })
	fixture.revision += 2
	for attempt := range 32 {
		result, err := fixture.ListProducts(t.Context(), "shop", datastore.PageParams{First: 1})
		if err == nil {
			require.Len(t, result.Items, 1)
			require.Equal(t, inserted.ProductUID.String(), result.Items[0].UID)
			return
		}
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Less(t, attempt, 31)
	}
}

func TestProductRegistryListingConcurrentCheckpointReaders(t *testing.T) {
	for _, backward := range []bool{false, true} {
		for _, renew := range []bool{false, true} {
			t.Run(fmt.Sprintf("backward=%t/renew=%t", backward, renew), func(t *testing.T) {
				namespace := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
				uid := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
				shard := productNamespaceShard(uid.String())
				registry := &productRegistryModel{fence: productRegistryFence{Generation: 1, Phase: productRegistryActive},
					entries: map[productRegistryKey]productRegistryEntry{}}
				snapshot := productRegistryNamespaceListingSnapshot{registry: registry.fence, namespaceBirth: 1}
				row := categoryProductRow{ProductUID: uid, Shard: shard, CreationTimestamp: time.UnixMilli(100), State: "RETIRED"}
				read := func(context.Context, *categoryProductRow) ([]categoryProductRow, error) {
					return []categoryProductRow{row}, nil
				}
				if renew {
					_, err := readProductRegistryListingWithProgress(t.Context(), &productRegistryAuthorityModel{registry: registry},
						namespace, shard, productListingBounds{}, nil, backward, snapshot,
						&productRegistryListingScan{}, &productRegistryListingBudget{}, read)
					require.NoError(t, err)
				}
				ready, release := make(chan struct{}, 2), make(chan struct{})
				t.Cleanup(func() {
					select {
					case <-release:
					default:
						close(release)
					}
				})
				results := make(chan error, 2)
				for range 2 {
					var once sync.Once
					store := &productRegistryAuthorityModel{registry: registry}
					store.afterRead = func(key productRegistryKey) {
						once.Do(func() {
							ready <- struct{}{}
							<-release
						})
					}
					go func() {
						_, err := readProductRegistryListingWithProgress(t.Context(), store, namespace, shard,
							productListingBounds{}, nil, backward, snapshot,
							&productRegistryListingScan{}, &productRegistryListingBudget{}, read)
						results <- err
					}()
				}
				for range 2 {
					<-ready
				}
				close(release)
				for range 2 {
					require.NoError(t, <-results, "checkpoint contention is not a Product mutation")
				}
			})
		}
	}
}

func TestProductRegistryListingRenewalPreservesConcurrentProgress(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			namespace := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
			uid := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
			shard := productNamespaceShard(uid.String())
			registry := &productRegistryModel{fence: productRegistryFence{Generation: 1, Phase: productRegistryActive},
				entries: map[productRegistryKey]productRegistryEntry{}}
			store := &productRegistryAuthorityModel{registry: registry}
			snapshot := productRegistryNamespaceListingSnapshot{registry: registry.fence, namespaceBirth: 1}
			var rows []categoryProductRow
			for i := range 2 * productRegistryListingBatchSize {
				at := int64(100 - i)
				if backward {
					at = int64(i + 1)
				}
				rows = append(rows, categoryProductRow{ProductUID: uid, Shard: shard,
					CreationTimestamp: time.UnixMilli(at), State: "RETIRED"})
			}
			_, err := readProductRegistryListingWithProgress(t.Context(), store, namespace, shard,
				productListingBounds{}, nil, backward, snapshot, &productRegistryListingScan{},
				&productRegistryListingBudget{}, func(context.Context, *categoryProductRow) ([]categoryProductRow, error) {
					return rows[:productRegistryListingBatchSize], nil
				})
			require.NoError(t, err)
			ready, release := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			var once sync.Once
			delayed := &productRegistryAuthorityModel{registry: registry, afterRead: func(productRegistryKey) {
				once.Do(func() {
					close(ready)
					<-release
				})
			}}
			result := make(chan error, 1)
			var resumed *categoryProductRow
			go func() {
				_, err := readProductRegistryListingWithProgress(t.Context(), delayed, namespace, shard,
					productListingBounds{}, nil, backward, snapshot, &productRegistryListingScan{},
					&productRegistryListingBudget{}, func(_ context.Context, position *categoryProductRow) ([]categoryProductRow, error) {
						resumed = position
						return []categoryProductRow{{ProductUID: uid, Shard: shard}}, nil
					})
				result <- err
			}()
			<-ready
			_, err = readProductRegistryListingWithProgress(t.Context(), store, namespace, shard,
				productListingBounds{}, nil, backward, snapshot, &productRegistryListingScan{},
				&productRegistryListingBudget{}, func(context.Context, *categoryProductRow) ([]categoryProductRow, error) {
					return rows[productRegistryListingBatchSize:], nil
				})
			close(release)
			require.NoError(t, err)
			require.NoError(t, <-result)
			require.Equal(t, rows[len(rows)-1], *resumed, "stale renewal must resume the newer tombstone proof")
			window, err := productRegistryListingBounds(namespace, shard, productListingBounds{}, nil, backward)
			require.NoError(t, err)
			entry, err := store.read(t.Context(), productRegistryListingCheckpointKey(namespace, shard, window, backward, snapshot))
			require.NoError(t, err)
			checkpoint, err := decodeProductRegistryListingCheckpoint(entry, namespace, shard, window)
			require.NoError(t, err)
			require.Equal(t, *resumed, checkpoint.Through, "renewal must not overwrite newer progress")
		})
	}
}

func TestProductRegistryListingRenewalRejectsExpiredCheckpointVersionABA(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(fmt.Sprintf("backward=%t", backward), func(t *testing.T) {
			namespace := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
			uid := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
			shard := productNamespaceShard(uid.String())
			registry := &productRegistryModel{fence: productRegistryFence{Generation: 1, Phase: productRegistryActive},
				entries: map[productRegistryKey]productRegistryEntry{}}
			store := &productRegistryAuthorityModel{registry: registry}
			snapshot := productRegistryNamespaceListingSnapshot{registry: registry.fence, namespaceBirth: 1}
			window, err := productRegistryListingBounds(namespace, shard, productListingBounds{}, nil, backward)
			require.NoError(t, err)
			key := productRegistryListingCheckpointKey(namespace, shard, window, backward, snapshot)
			old := categoryProductRow{ProductUID: uid, Shard: shard, CreationTimestamp: time.UnixMilli(100), State: "RETIRED"}
			newer := old
			newer.CreationTimestamp = time.UnixMilli(50)
			if backward {
				newer.CreationTimestamp = time.UnixMilli(150)
			}
			publish := func(through categoryProductRow) {
				t.Helper()
				entry := productRegistryEntry{Key: key}
				for range 2 {
					change, err := productRegistryNextChange(entry, productRegistryListingCheckpoint{Through: through}, false)
					require.NoError(t, err)
					require.NoError(t, store.write(t.Context(), registry.fence, []productRegistryChange{change}))
					entry = change.Entry
				}
			}
			publish(old)
			ready, release := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			var once sync.Once
			delayed := &productRegistryAuthorityModel{registry: registry, afterRead: func(productRegistryKey) {
				once.Do(func() {
					close(ready)
					<-release
				})
			}}
			result := make(chan error, 1)
			var resumed *categoryProductRow
			go func() {
				_, err := readProductRegistryListingWithProgress(t.Context(), delayed, namespace, shard,
					productListingBounds{}, nil, backward, snapshot, &productRegistryListingScan{},
					&productRegistryListingBudget{}, func(_ context.Context, position *categoryProductRow) ([]categoryProductRow, error) {
						resumed = position
						return nil, nil
					})
				result <- err
			}()
			<-ready
			registry.mu.Lock()
			delete(registry.entries, key)
			registry.mu.Unlock()
			publish(newer)
			close(release)
			require.NoError(t, <-result)
			require.NotNil(t, resumed)
			require.Equal(t, newer, *resumed, "an expired version must not match a recreated, newer checkpoint")
			entry, err := store.read(t.Context(), key)
			require.NoError(t, err)
			checkpoint, err := decodeProductRegistryListingCheckpoint(entry, namespace, shard, window)
			require.NoError(t, err)
			require.Equal(t, newer, checkpoint.Through, "TTL version ABA must never overwrite newer progress")
		})
	}
}

func ProductRegistryListingEntryForTest(namespace, uid gocql.UUID, at time.Time) (string, []byte, error) {
	key, err := productRegistryAuthorityKey(namespace, uid, at)
	if err != nil {
		return "", nil, err
	}
	payload, err := json.Marshal(productRegistryImportedAuthority{productRow: productRow{
		NamespaceUID: namespace, UID: uid, Shard: productNamespaceShard(uid.String()),
		Namespace: "shop", Name: uid.String(), CreationTimestamp: at, ResourceVersion: "1",
	}})
	return key.Key, payload, err
}

// This exercises the native A scanner/checkpoint CAS, not admission, hydration
// or the independently required namespace/import baseline.
func ProductRegistryListingScanForTest(
	ctx context.Context, backend datastore.Datastore, namespace gocql.UUID, revision int64, backward bool,
) (*datastore.PageResult[datastore.Product], int, int, error) {
	return ProductRegistryListingScanWithCheckpointReadForTest(ctx, backend, namespace, revision, backward, nil)
}

type productRegistryListingCheckpointReadStore struct {
	productRegistryAuthorityStore
	afterRead func()
}

func (s productRegistryListingCheckpointReadStore) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	entry, err := s.productRegistryAuthorityStore.read(ctx, key)
	if err == nil && entry.Version > 0 && key.Kind == productRegistryProgress && s.afterRead != nil {
		s.afterRead()
	}
	return entry, err
}

func ProductRegistryListingScanWithCheckpointReadForTest(
	ctx context.Context, backend datastore.Datastore, namespace gocql.UUID, revision int64, backward bool, afterRead func(),
) (*datastore.PageResult[datastore.Product], int, int, error) {
	s := backend.(*scyllaDatastore)
	fence, err := s.readProductRegistryFence(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	snapshot := productRegistryNamespaceListingSnapshot{registry: fence, importRevision: 2, barrierRevision: 2, namespaceBirth: 1}
	for i := range snapshot.mutations {
		snapshot.mutations[i] = productNamespaceMutationCoverageEvidence{generation: namespace, revision: revision}
		snapshot.fences[i] = 1
	}
	var scans [productNamespaceShardCount]productRegistryListingScan
	budget := &productRegistryListingBudget{}
	store := productRegistryListingCheckpointReadStore{productRegistryAuthorityStore: scyllaProductRegistryAuthorityStore{s}, afterRead: afterRead}
	items, last, more, err := collectProductRegistryListingPage(ctx, backward, 1, productNamespaceShardCount,
		projectionListQueryBudget, budget, func(ctx context.Context, shard int8, position *categoryProductRow) ([]categoryProductRow, error) {
			return readProductRegistryListingWithProgress(ctx, store,
				namespace, shard, productListingBounds{}, position, backward, snapshot, &scans[shard], budget,
				func(ctx context.Context, after *categoryProductRow) ([]categoryProductRow, error) {
					return s.readProductRegistryListingShard(ctx, namespace, shard, productListingBounds{}, after, backward, productRegistryListingBatchSize)
				})
		}, func(_ context.Context, row categoryProductRow) (*datastore.Product, error) {
			return &datastore.Product{UID: row.ProductUID.String(), CreationTimestamp: row.CreationTimestamp}, nil
		})
	if err != nil {
		return nil, budget.queries, budget.lookups, err
	}
	page := datastore.PageParams{First: 1}
	if backward {
		page = datastore.PageParams{Last: 1}
	}
	result, err := productRegistryListingPageResult(ctx, items, last, more, page, productListingBounds{}, nil)
	return result, budget.queries, budget.lookups, err
}
