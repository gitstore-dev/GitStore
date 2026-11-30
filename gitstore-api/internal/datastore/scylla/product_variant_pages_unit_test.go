// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativePagePreflightWithoutStorage(t *testing.T) {
	store := &scyllaDatastore{}
	valid := datastore.ProductVariantCursorScope{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: "metadata"}
	for _, invalid := range []string{"namespace", "incarnation", "kind", "parent", "cursor", "direction"} {
		t.Run(invalid, func(t *testing.T) {
			scope, params := valid, datastore.PageParams{First: 1}
			switch invalid {
			case "namespace":
				scope.Namespace = ""
			case "incarnation":
				scope.NamespaceUID = uuid.Nil.String()
			case "kind":
				scope.Kind = "unsupported"
			case "parent":
				scope.Parent = "unexpected"
			case "cursor":
				params.After = datastore.EncodeProductVariantCursor(scope, datastore.PageCursor{ID: uuid.NewString()})
			case "direction":
				params.Last = 1
			}
			_, err := store.readProductVariantMetadataPage(t.Context(), scope, params)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.readProductVariantMetadataPage(ctx, valid, datastore.PageParams{First: 1})
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.readProductVariantSourcePage(ctx, valid, datastore.PageParams{First: 1})
	require.ErrorIs(t, err, context.Canceled)
}

func syntheticVariantPageFetch(count int, calls *int) func(int, *datastore.PageCursor, bool) (*datastore.ProductVariantMetadata, error) {
	return func(shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
		*calls++
		index := count - 1
		if backward {
			index = 0
		}
		if position != nil {
			index = int(position.CreatedAt.Unix()) - 1
			if backward {
				index += 2
			}
		}
		if index < 0 || index >= count {
			return nil, nil
		}
		if backward {
			index += (shard - index%64 + 64) % 64
		} else {
			index -= (index - shard + 64) % 64
		}
		if index < 0 || index >= count {
			return nil, nil
		}
		id := uuid.UUID{}
		binary.BigEndian.PutUint64(id[8:], uint64(index+1))
		id[6], id[8] = 0x40, id[8]|0x80
		return &datastore.ProductVariantMetadata{UID: id.String(), CreationTimestamp: time.Unix(int64(index), 0)}, nil
	}
}

func TestProductVariantNativePageWorkIndependentOfFamilySize(t *testing.T) {
	for _, scope := range []datastore.ProductVariantCursorScope{
		{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: "metadata"},
		{Kind: "metadata"},
	} {
		t.Run("namespace="+scope.Namespace, func(t *testing.T) {
			var baseline float64
			for _, count := range []int{128, 1_000_000} {
				calls := 0
				output, err := collectProductVariantMetadataPage(t.Context(), scope, datastore.PageParams{First: 5}, syntheticVariantPageFetch(count, &calls))
				require.NoError(t, err)
				require.Len(t, output.Items, 5)
				require.True(t, output.HasNext)
				require.LessOrEqual(t, calls, 64+5+64)
				require.Equal(t, int64(count-1), output.Items[0].CreationTimestamp.Unix())
				allocs := testing.AllocsPerRun(10, func() {
					calls = 0
					_, err := collectProductVariantMetadataPage(t.Context(), scope, datastore.PageParams{First: 5}, syntheticVariantPageFetch(count, &calls))
					if err != nil {
						panic(err)
					}
				})
				if baseline == 0 {
					baseline = allocs
				} else {
					require.LessOrEqual(t, allocs, baseline+10, "allocation must depend on fixed shards/page, not catalog size")
				}
			}
		})
	}
}

func TestProductVariantNativePageDuplicateIdentityRequiresRepair(t *testing.T) {
	scope := datastore.ProductVariantCursorScope{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: "metadata"}
	calls := 0
	fetch := syntheticVariantPageFetch(128, &calls)
	uid := uuid.NewString()
	output, err := collectProductVariantMetadataPage(t.Context(), scope, datastore.PageParams{First: 5}, func(shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
		item, err := fetch(shard, position, backward)
		if item != nil {
			item.UID = uid
		}
		return item, err
	})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, output)
}

func TestProductVariantNativePageCancellationReturnsNoPartialPage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	scope := datastore.ProductVariantCursorScope{Namespace: "shop", NamespaceUID: uuid.NewString(), Kind: "metadata"}
	calls := 0
	fetch := syntheticVariantPageFetch(1000, &calls)
	output, err := collectProductVariantMetadataPage(ctx, scope, datastore.PageParams{First: 5}, func(shard int, position *datastore.PageCursor, backward bool) (*datastore.ProductVariantMetadata, error) {
		item, err := fetch(shard, position, backward)
		if calls == 65 {
			cancel()
		}
		return item, err
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, output)
	require.Equal(t, 65, calls)
}
