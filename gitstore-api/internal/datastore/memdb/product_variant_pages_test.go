// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func variantPageFixture(t *testing.T, count int, specSize int) (datastore.Datastore, []*datastore.ProductVariant, string) {
	t.Helper()
	store, err := New()
	require.NoError(t, err)
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: "catalog"}))
	repositoryUID := uuid.NewString()
	require.NoError(t, store.CreateRepository(t.Context(), &datastore.Repository{UID: repositoryUID, Name: "source", Namespace: "catalog"}))
	parentUID := uuid.NewString()
	var variants []*datastore.ProductVariant
	for i := range count {
		variant := &datastore.ProductVariant{
			UID:       fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1),
			Namespace: "catalog", Name: fmt.Sprintf("variant-%03d", i),
			RepositoryID: repositoryUID, ResourceVersion: "1", Generation: 1,
			ProductRefName: "parent", CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, i/2, time.UTC),
			Spec:   json.RawMessage(`{"productRef":{"name":"parent"},"payload":"` + strings.Repeat("x", specSize) + `"}`),
			Status: json.RawMessage(`{"resolved":{"priceSet":{"quantity":{"min":"invalid-money"}}}}`),
		}
		if i%2 == 0 {
			variant.OwnerReferences = json.RawMessage(fmt.Sprintf(`[{"kind":"Product","uid":%q,"blockOwnerDeletion":true}]`, parentUID))
		}
		require.NoError(t, store.CreateProductVariant(t.Context(), variant))
		variants = append([]*datastore.ProductVariant{variant}, variants...)
	}
	return store, variants, parentUID
}

func TestProductVariantPagesResumeAndRejectScopeReuse(t *testing.T) {
	store, expected, parentUID := variantPageFixture(t, 7, 0)
	pages, ok := store.(datastore.ProductVariantPageStore)
	require.True(t, ok, "memdb must expose bounded family/discovery pages")
	first, err := pages.ListProductVariantsByParentName(t.Context(), "catalog", "parent", datastore.PageParams{First: 2})
	require.NoError(t, err)
	require.Len(t, first.Items, 2)
	assert.Equal(t, expected[0].UID, first.Items[0].UID)
	assert.Equal(t, expected[1].UID, first.Items[1].UID)
	require.NotEmpty(t, first.NextCursor)
	second, err := pages.ListProductVariantsByParentName(t.Context(), "catalog", "parent", datastore.PageParams{First: 2, After: first.NextCursor})
	require.NoError(t, err)
	require.Len(t, second.Items, 2)
	assert.Equal(t, expected[2].UID, second.Items[0].UID)
	back, err := pages.ListProductVariantsByParentName(t.Context(), "catalog", "parent", datastore.PageParams{Last: 2, Before: second.ItemCursors[second.Items[0].UID]})
	require.NoError(t, err)
	require.Len(t, back.Items, 2)
	assert.Equal(t, first.Items, back.Items)
	_, err = pages.ListProductVariantsByProductUID(t.Context(), "catalog", parentUID, datastore.PageParams{After: first.NextCursor})
	assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
	_, err = pages.ListProductVariantsByParentName(t.Context(), "catalog", "other", datastore.PageParams{After: first.NextCursor})
	assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
	bound, err := pages.ListProductVariantsByProductUID(t.Context(), "catalog", parentUID, datastore.PageParams{First: 250})
	require.NoError(t, err)
	require.Len(t, bound.Items, 4)
	for _, item := range bound.Items {
		assert.NotEmpty(t, item.OwnerReferences)
		assert.Empty(t, item.WriteFence)
	}
	replacement, err := pages.ListProductVariantsByProductUID(t.Context(), "catalog", uuid.NewString(), datastore.PageParams{})
	require.NoError(t, err)
	assert.Empty(t, replacement.Items, "same-name replacement UID cannot acquire the old family")
}

func TestProductVariantPagesBoundMetadataAndLegacyHydration(t *testing.T) {
	store, _, parentUID := variantPageFixture(t, 60, 64<<10)
	pages, ok := store.(datastore.ProductVariantPageStore)
	require.True(t, ok)
	metadata, err := pages.ListProductVariantMetadata(t.Context(), "catalog", datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, metadata.Items, 1)
	assert.True(t, metadata.HasNext)
	assert.Empty(t, metadata.Items[0].ResolvedProductUID)
	next, err := pages.ListProductVariantMetadata(t.Context(), "catalog", datastore.PageParams{First: 1, After: metadata.NextCursor})
	require.NoError(t, err)
	require.Len(t, next.Items, 1)
	assert.Equal(t, parentUID, next.Items[0].ResolvedProductUID)
	metadataBench := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			_, err := pages.ListProductVariantMetadata(t.Context(), "catalog", datastore.PageParams{First: 1})
			if err != nil {
				b.Fatal(err)
			}
		}
	})
	assert.Less(t, metadataBench.AllocedBytesPerOp(), int64(64<<10), "metadata discovery must not copy authored payloads")
	legacyBench := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			_, err := store.ListProductVariants(t.Context(), "catalog", datastore.PageParams{First: 1})
			if err != nil {
				b.Fatal(err)
			}
		}
	})
	assert.Less(t, legacyBench.AllocedBytesPerOp(), int64(512<<10), "one requested row cannot hydrate the family")
}

func TestProductVariantPagesLegacyCursorAndMalformedCursor(t *testing.T) {
	store, expected, _ := variantPageFixture(t, 5, 0)
	cursor := base64.StdEncoding.EncodeToString([]byte("keyset|" + expected[1].CreationTimestamp.Format(time.RFC3339Nano) + "|" + expected[1].UID))
	result, err := store.ListProductVariants(t.Context(), "catalog", datastore.PageParams{First: 2, After: cursor})
	require.NoError(t, err)
	require.Len(t, result.Items, 2)
	assert.Equal(t, expected[2].UID, result.Items[0].UID)
	_, err = store.ListProductVariants(t.Context(), "catalog", datastore.PageParams{After: "invalid"})
	assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantPagesClampAndResumeToEnd(t *testing.T) {
	store, expected, _ := variantPageFixture(t, 257, 0)
	pages := store.(datastore.ProductVariantPageStore)
	first, err := pages.ListProductVariantsByParentName(t.Context(), "catalog", "parent", datastore.PageParams{First: 1000})
	require.NoError(t, err)
	require.Len(t, first.Items, 250)
	assert.True(t, first.HasNext)
	assert.False(t, first.HasPrevious)
	last, err := pages.ListProductVariantsByParentName(t.Context(), "catalog", "parent", datastore.PageParams{First: 250, After: first.NextCursor})
	require.NoError(t, err)
	require.Len(t, last.Items, 7)
	assert.False(t, last.HasNext)
	assert.True(t, last.HasPrevious)
	assert.Equal(t, expected[250].UID, last.Items[0].UID)
	cursor := last.ItemCursors[last.Items[len(last.Items)-1].UID]
	empty, err := pages.ListProductVariantsByParentName(t.Context(), "catalog", "parent", datastore.PageParams{After: cursor})
	require.NoError(t, err)
	assert.Empty(t, empty.Items)
	assert.False(t, empty.HasNext)
	assert.True(t, empty.HasPrevious)
}

func TestProductVariantPagesWrongIncarnationLookaheadRequiresRepair(t *testing.T) {
	store, expected, _ := variantPageFixture(t, 3, 0)
	backend := store.(*memdbDatastore)
	txn := backend.db.Txn(true)
	raw, err := txn.First("product_variant", "id", expected[1].UID)
	require.NoError(t, err)
	row := cloneVariantMutation(raw.(*datastore.ProductVariant))
	row.TranslationTargetSource.NamespaceUID = uuid.NewString()
	require.NoError(t, txn.Insert("product_variant", row))
	txn.Commit()
	result, err := store.(datastore.ProductVariantPageStore).ListProductVariantMetadata(t.Context(), "catalog", datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	assert.Nil(t, result, "stale lookahead cannot become positive continuation evidence")
}
