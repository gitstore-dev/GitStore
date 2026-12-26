// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Foreground Collection removal on Scylla: termination is a CAS update that
// keeps the Collection visible, the fence closes before the final blocker
// check, the final removal drops the membership rows, and the fence is
// released afterwards. Replaying any step is harmless.
func TestCollectionForegroundTerminationAndFencedRemoval(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	namespace, repositoryID := "collection-del-"+newID()[:8], newID()
	now := time.Now().UTC().Truncate(time.Millisecond)
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: newID(), Name: namespace, CreationTimestamp: now}))
	require.NoError(t, store.CreateRepositoryInActiveNamespace(ctx, &datastore.Repository{UID: repositoryID, Namespace: namespace, Name: "catalog", CreationTimestamp: now}))
	collection := &datastore.Collection{
		UID: newID(), Namespace: namespace, RepositoryID: repositoryID, Name: "summer", Generation: 1,
		ResourceVersion: "1", CreationTimestamp: now, Spec: json.RawMessage(`{}`),
	}
	require.NoError(t, store.CreateCollection(ctx, collection))
	members := store.(datastore.CollectionMembershipCapable).CollectionMembership()
	_, err := members.ApplyCollectionMembership(ctx, datastore.CollectionMembershipBatch{CollectionUID: collection.UID, Evaluation: 1, Add: []string{newID()}})
	require.NoError(t, err)

	current, err := store.GetCollection(ctx, collection.UID)
	require.NoError(t, err)
	expected, started := datastore.MarkCollectionTerminating(current, time.Now())
	require.True(t, started)
	require.NoError(t, store.UpdateCollection(ctx, current, expected))
	terminating, err := store.GetCollection(ctx, collection.UID)
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	assert.Equal(t, []string{datastore.CollectionForegroundDeletionFinalizer}, terminating.Finalizers)

	fence := store.(datastore.OwnerReferenceFence)
	scope := datastore.OwnerReferenceScope{Namespace: namespace, RepositoryID: repositoryID}
	blocked, err := fence.CloseOwner(ctx, scope, collection.UID)
	require.NoError(t, err)
	require.False(t, blocked)

	require.ErrorIs(t, store.DeleteCollectionWithResourceVersion(ctx, collection.UID, "stale"), datastore.ErrConflict)
	require.NoError(t, store.DeleteCollectionWithResourceVersion(ctx, collection.UID, terminating.ResourceVersion))
	_, err = store.GetCollection(ctx, collection.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	page, err := members.ListCollectionMembership(ctx, collection.UID, datastore.CollectionMembershipLatest, "", 10)
	require.NoError(t, err)
	assert.Empty(t, page.ProductUIDs)
	require.NoError(t, fence.ReleaseOwnerFence(ctx, scope, collection.UID))
	require.NoError(t, fence.ReleaseOwnerFence(ctx, scope, collection.UID), "release replays")

	// The same name is free for a new identity.
	reborn := &datastore.Collection{UID: newID(), Namespace: namespace, RepositoryID: repositoryID, Name: "summer", Generation: 1,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{}`)}
	require.NoError(t, store.CreateCollection(ctx, reborn))
}
