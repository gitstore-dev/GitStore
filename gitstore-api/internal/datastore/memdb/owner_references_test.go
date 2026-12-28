// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOwnerReferenceProjection_BlocksChildrenAndPagesProducts(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	owners, ok := store.(datastore.OwnerReferenceStore)
	require.True(t, ok)

	ctx := context.Background()
	scope := datastore.OwnerReferenceScope{Namespace: "acme", RepositoryID: "repo-1"}
	parentUID := "00000000-0000-0000-0000-000000000001"
	blocking, err := json.Marshal([]catalog.OwnerReference{{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy", Name: "parent", UID: parentUID, BlockOwnerDeletion: true,
	}})
	require.NoError(t, err)
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000002", Namespace: scope.Namespace, RepositoryID: scope.RepositoryID, Name: "child",
		ResourceVersion: "1", CreationTimestamp: time.Now(), OwnerReferences: blocking,
	}))

	hasBlocking, err := owners.HasBlockingOwnerDependents(ctx, scope, parentUID)
	require.NoError(t, err)
	assert.True(t, hasBlocking, "blocking lookups must stop after the first child")

	for _, uid := range []string{
		"00000000-0000-0000-0000-000000000004",
		"00000000-0000-0000-0000-000000000003",
	} {
		nonBlocking, marshalErr := json.Marshal([]catalog.OwnerReference{{
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy", Name: "parent", UID: parentUID,
		}})
		require.NoError(t, marshalErr)
		require.NoError(t, store.CreateProduct(ctx, &datastore.Product{
			UID: uid, Namespace: scope.Namespace, RepositoryID: scope.RepositoryID, Name: uid,
			ResourceVersion: "1", CreationTimestamp: time.Now(), OwnerReferences: nonBlocking,
		}))
	}

	first, err := owners.ListNonBlockingProductOwnerDependents(ctx, scope, parentUID, "", 1)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.NotEmpty(t, first.NextCursor)
	second, err := owners.ListNonBlockingProductOwnerDependents(ctx, scope, parentUID, first.NextCursor, 1)
	require.NoError(t, err)
	require.Len(t, second.Items, 1)
	assert.Empty(t, second.NextCursor)
	assert.NotEqual(t, first.Items[0].DependentUID, second.Items[0].DependentUID)

	child, err := store.GetCategoryTaxonomyByName(ctx, scope.Namespace, "child")
	require.NoError(t, err)
	child.OwnerReferences = nil
	child.ResourceVersion = "2"
	require.NoError(t, store.UpdateCategoryTaxonomy(ctx, child, "1"))
	hasBlocking, err = owners.HasBlockingOwnerDependents(ctx, scope, parentUID)
	require.NoError(t, err)
	assert.False(t, hasBlocking, "updates must replace the old projection atomically")
}

func TestCategoryTaxonomyDeletionLifecycleUsesResourceVersionPreconditions(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	lifecycle, ok := store.(datastore.CategoryTaxonomyDeletionStore)
	require.True(t, ok)

	ctx := context.Background()
	category := &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000010", Namespace: "acme", Name: "parent",
		ResourceVersion: "1", CreationTimestamp: time.Now(),
	}

	require.NoError(t, store.CreateCategoryTaxonomy(ctx, category))

	_, err = lifecycle.MarkCategoryTaxonomyDeletion(ctx, category.Namespace, category.Name, "stale", time.Now())
	require.ErrorIs(t, err, datastore.ErrConflict)
	terminating, err := lifecycle.MarkCategoryTaxonomyDeletion(ctx, category.Namespace, category.Name, "1", time.Now())
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	assert.Contains(t, terminating.Finalizers, datastore.CategoryTaxonomyForegroundDeletionFinalizer)

	_, err = lifecycle.CompleteCategoryTaxonomyDeletion(ctx, category.Namespace, category.Name, "1", category.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, err = lifecycle.CompleteCategoryTaxonomyDeletion(ctx, category.Namespace, category.Name, terminating.ResourceVersion, category.UID)
	require.NoError(t, err)
	_, err = store.GetCategoryTaxonomyByName(ctx, category.Namespace, category.Name)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestCategoryTaxonomyCompletionFencesSameNameReplacement(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	lifecycle := store.(datastore.CategoryTaxonomyDeletionStore)
	now := time.Now().UTC().Truncate(time.Millisecond)
	old := &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000060", Namespace: "acme", Name: "child", RepositoryID: "catalog",
		ResourceVersion: "7", CreationTimestamp: now, DeletionTimestamp: &now,
		Finalizers: []string{datastore.CategoryTaxonomyForegroundDeletionFinalizer},
	}
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, old))
	observed, err := store.GetCategoryTaxonomyByName(ctx, old.Namespace, old.Name)
	require.NoError(t, err)
	_, err = lifecycle.CompleteCategoryTaxonomyDeletion(ctx, old.Namespace, old.Name, old.ResourceVersion, old.UID)
	require.NoError(t, err)
	replacement := *old
	replacement.UID = "00000000-0000-0000-0000-000000000061"
	replacement.OwnerReferences = json.RawMessage(`[{"kind":"CategoryTaxonomy","name":"parent","uid":"00000000-0000-0000-0000-000000000062","blockOwnerDeletion":true}]`)
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, &replacement))

	// Another replica has already deleted the observed incarnation and created
	// a same-name replacement before this replica enters its write transaction.
	for _, uid := range []string{observed.UID, ""} {
		_, err = lifecycle.CompleteCategoryTaxonomyDeletion(ctx, observed.Namespace, observed.Name, observed.ResourceVersion, uid)
		require.ErrorIs(t, err, datastore.ErrConflict)
	}
	current, err := store.GetCategoryTaxonomyByName(ctx, replacement.Namespace, replacement.Name)
	require.NoError(t, err)
	require.Equal(t, replacement, *current)
	blocked, err := store.(datastore.OwnerReferenceStore).HasBlockingOwnerDependents(ctx,
		datastore.OwnerReferenceScope{Namespace: replacement.Namespace, RepositoryID: replacement.RepositoryID},
		"00000000-0000-0000-0000-000000000062")
	require.NoError(t, err)
	require.True(t, blocked, "a rejected completion must leave replacement projections untouched")
	_, err = lifecycle.CompleteCategoryTaxonomyDeletion(ctx, current.Namespace, current.Name, "stale", current.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, err = lifecycle.CompleteCategoryTaxonomyDeletion(ctx, current.Namespace, current.Name, current.ResourceVersion, current.UID)
	require.NoError(t, err)
}

func TestProductCompletionFencesSameNameReplacement(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	lifecycle := store.(datastore.ProductLifecycleStore)
	now := time.Now().UTC()
	old := &datastore.Product{
		UID: "00000000-0000-0000-0000-000000000070", Namespace: "acme", Name: "widget", ResourceVersion: "7",
		CreationTimestamp: now, DeletionTimestamp: &now, Finalizers: []string{"gitstore.dev/foreground-deletion"},
	}
	require.NoError(t, store.CreateProduct(ctx, old))
	require.NoError(t, lifecycle.CompleteProductDeletion(ctx, old.UID, old.ResourceVersion))
	replacement := *old
	replacement.UID = "00000000-0000-0000-0000-000000000071"
	require.NoError(t, store.CreateProduct(ctx, &replacement))
	require.ErrorIs(t, lifecycle.CompleteProductDeletion(ctx, old.UID, old.ResourceVersion), datastore.ErrNotFound)
	require.ErrorIs(t, lifecycle.CompleteProductDeletion(ctx, replacement.UID, "stale"), datastore.ErrConflict)
	current, err := store.GetProductByName(ctx, replacement.Namespace, replacement.Name)
	require.NoError(t, err)
	require.Equal(t, replacement, *current)
	require.NoError(t, lifecycle.CompleteProductDeletion(ctx, current.UID, current.ResourceVersion))
}

func TestOwnerReferenceProjectionUsesOwnerRepositoryScope(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	owners := store.(datastore.OwnerReferenceStore)
	ctx := context.Background()
	parentUID := "00000000-0000-0000-0000-000000000050"
	references, err := json.Marshal([]catalog.OwnerReference{{
		Kind: "CategoryTaxonomy", Name: "parent", UID: parentUID,
		BlockOwnerDeletion: true, RepositoryID: "owner-repo",
	}})
	require.NoError(t, err)
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000051", Namespace: "acme",
		RepositoryID: "dependent-repo", Name: "child", ResourceVersion: "1",
		CreationTimestamp: time.Now(), OwnerReferences: references,
	}))

	blocked, err := owners.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{Namespace: "acme", RepositoryID: "owner-repo"}, parentUID)
	require.NoError(t, err)
	assert.True(t, blocked)
	blocked, err = owners.HasBlockingOwnerDependents(ctx, datastore.OwnerReferenceScope{Namespace: "acme", RepositoryID: "dependent-repo"}, parentUID)
	require.NoError(t, err)
	assert.False(t, blocked)
}

func TestOwnerReferenceProjectionCapsProductPagesAndIgnoresLegacyRecords(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	owners := store.(datastore.OwnerReferenceStore)
	ctx := context.Background()
	scope := datastore.OwnerReferenceScope{Namespace: "acme", RepositoryID: "repo-1"}
	parentUID := "00000000-0000-0000-0000-000000000100"

	// A pre-ownerReferences record from a rolling upgrade remains readable and
	// does not create a false blocking dependent.
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000101", Namespace: scope.Namespace,
		RepositoryID: scope.RepositoryID, Name: "legacy", ResourceVersion: "1",
		CreationTimestamp: time.Now(),
	}))
	blocking, err := owners.HasBlockingOwnerDependents(ctx, scope, parentUID)
	require.NoError(t, err)
	assert.False(t, blocking)

	references, err := json.Marshal([]catalog.OwnerReference{{
		Kind: "CategoryTaxonomy", Name: "parent", UID: parentUID,
	}})
	require.NoError(t, err)
	for i := 0; i < datastore.MaxOwnerDependentPageSize+1; i++ {
		uid := fmt.Sprintf("00000000-0000-0000-0000-%012d", 200+i)
		require.NoError(t, store.CreateProduct(ctx, &datastore.Product{
			UID: uid, Namespace: scope.Namespace, RepositoryID: scope.RepositoryID,
			Name: uid, ResourceVersion: "1", CreationTimestamp: time.Now(),
			OwnerReferences: references,
		}))
	}
	page, err := owners.ListNonBlockingProductOwnerDependents(ctx, scope, parentUID, "", datastore.MaxOwnerDependentPageSize+100)
	require.NoError(t, err)
	assert.Len(t, page.Items, datastore.MaxOwnerDependentPageSize)
	assert.NotEmpty(t, page.NextCursor)
}

func TestCollectionOwnerReferenceProjectionCreateUpdateAndDelete(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	owners := store.(datastore.OwnerReferenceStore)
	ctx := context.Background()
	scope := datastore.OwnerReferenceScope{Namespace: "acme", RepositoryID: "owner-repo"}
	ownerUID := "00000000-0000-0000-0000-000000000300"
	references, err := json.Marshal([]catalog.OwnerReference{{
		APIVersion: "gitstore.dev/v1beta1", Kind: "Repository",
		Name: "catalog", UID: ownerUID, BlockOwnerDeletion: true, RepositoryID: scope.RepositoryID,
	}})
	require.NoError(t, err)
	collection := &datastore.Collection{
		UID: "00000000-0000-0000-0000-000000000301", Namespace: scope.Namespace,
		RepositoryID: "dependent-repo", Name: "sale", ResourceVersion: "1",
		CreationTimestamp: time.Now(), OwnerReferences: references,
	}
	require.NoError(t, store.CreateCollection(ctx, collection))

	blocked, err := owners.HasBlockingOwnerDependents(ctx, scope, ownerUID)
	require.NoError(t, err)
	assert.True(t, blocked, "Collection create must publish its owner-reference projection")

	collection.ResourceVersion = "2"
	collection.OwnerReferences = nil
	require.NoError(t, store.UpdateCollection(ctx, collection, "1"))
	blocked, err = owners.HasBlockingOwnerDependents(ctx, scope, ownerUID)
	require.NoError(t, err)
	assert.False(t, blocked, "Collection update must remove obsolete owner projections")

	collection.ResourceVersion = "3"
	collection.OwnerReferences = references
	require.NoError(t, store.UpdateCollection(ctx, collection, "2"))
	require.NoError(t, store.DeleteCollection(ctx, collection.UID))
	blocked, err = owners.HasBlockingOwnerDependents(ctx, scope, ownerUID)
	require.NoError(t, err)
	assert.False(t, blocked, "Collection delete must remove owner projections")
}

func TestOwnerReferenceFenceContract(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	testutil.RunOwnerReferenceFenceContract(t, store, datastore.OwnerReferenceScope{Namespace: "acme", RepositoryID: "repo-1"})
}
