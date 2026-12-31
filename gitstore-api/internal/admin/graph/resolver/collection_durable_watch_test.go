// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

func receiveTypedCollectionEvent(t *testing.T, events <-chan *model.CollectionWatchEvent) *model.CollectionWatchEvent {
	t.Helper()
	timeout := time.After(time.Second)
	for {
		select {
		case event := <-events:
			if event.Type != model.WatchEventTypeBookmark {
				return event
			}
		case <-timeout:
			t.Fatal("timed out waiting for Collection event")
			return nil
		}
	}
}

func receiveGenericCollectionEvent(t *testing.T, events <-chan *model.WatchEvent) *model.WatchEvent {
	t.Helper()
	timeout := time.After(time.Second)
	for {
		select {
		case event := <-events:
			if event.Type != model.WatchEventTypeBookmark {
				return event
			}
		case <-timeout:
			t.Fatal("timed out waiting for generic Collection event")
			return nil
		}
	}
}

func TestCollectionWatchFailsClosedWithoutJournal(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	r, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)
	_, err = r.Subscription().WatchCollections(t.Context(), nil, nil, nil)
	require.Error(t, err)
	require.Equal(t, watchjournal.CodeUnavailable, err.(*gqlerror.Error).Extensions["code"])
	_, err = r.Subscription().WatchResources(t.Context(), "Collection", nil, nil, nil)
	require.Error(t, err)
	require.Equal(t, watchjournal.CodeUnavailable, err.(*gqlerror.Error).Extensions["code"])
}

// A Collection committed through replica A's datastore reaches typed and
// generic watchers on replica B through the shared journal, and a label change
// leaves the selector as a deletion.
func TestCollectionWatchIsDeliveredAcrossReplicasWithSelectorTransitions(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	appendRepositoryBookmark(t, journal, acquireRepositoryWatchLease(t, journal))

	replicaA, err := NewResolver(repositoryWatchResolverDeps(store, journal))
	require.NoError(t, err)
	replicaB, err := NewResolver(repositoryWatchResolverDeps(store, journal))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	namespace := "acme"
	selector := &model.LabelSelectorInput{MatchLabels: map[string]any{"team": "catalog"}}
	typed, err := replicaB.Subscription().WatchCollections(ctx, &namespace, selector, nil)
	require.NoError(t, err)
	generic, err := replicaB.Subscription().WatchResources(ctx, "Collection", &namespace, selector, nil)
	require.NoError(t, err)

	collection := &datastore.Collection{
		UID: uuid.NewString(), Namespace: namespace, Name: "summer", APIVersion: "catalog.gitstore.dev/v1beta1",
		Kind: "Collection", Generation: 1, ResourceVersion: "1", Spec: json.RawMessage(`{}`),
		Labels: map[string]string{"team": "catalog"}, CreationTimestamp: time.Now(),
	}
	require.NoError(t, replicaA.store.CreateCollection(ctx, collection))

	typedEvent := receiveTypedCollectionEvent(t, typed)
	genericEvent := receiveGenericCollectionEvent(t, generic)
	assert.Equal(t, model.WatchEventTypeAdded, typedEvent.Type)
	require.NotNil(t, typedEvent.Collection)
	assert.Equal(t, "summer", typedEvent.Collection.Metadata.Name)
	assert.Equal(t, typedEvent.ResourceVersion, genericEvent.ResourceVersion)
	assert.Equal(t, "Collection", genericEvent.Kind)
	require.NotNil(t, genericEvent.Object)

	collection.Labels, collection.ResourceVersion, collection.Generation = map[string]string{"team": "other"}, "2", 2
	require.NoError(t, replicaA.store.UpdateCollection(ctx, collection, "1"))
	assert.Equal(t, model.WatchEventTypeDeleted, receiveTypedCollectionEvent(t, typed).Type)
	assert.Equal(t, model.WatchEventTypeDeleted, receiveGenericCollectionEvent(t, generic).Type)
}

// Typed and generic Collection subscribers share the journal bootstrap
// bookmark, so either stream can resume from the cursor the other returned.
func TestTypedAndGenericCollectionWatchShareBootstrapBookmark(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	appendRepositoryBookmark(t, journal, acquireRepositoryWatchLease(t, journal))

	r, err := NewResolver(repositoryWatchResolverDeps(store, journal))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bootstrap := watchjournal.BootstrapCursor
	typed, err := r.Subscription().WatchCollections(ctx, nil, nil, &bootstrap)
	require.NoError(t, err)
	generic, err := r.Subscription().WatchResources(ctx, "Collection", nil, nil, &bootstrap)
	require.NoError(t, err)

	select {
	case typedBookmark := <-typed:
		genericBookmark := <-generic
		assert.Equal(t, model.WatchEventTypeBookmark, typedBookmark.Type)
		assert.Equal(t, typedBookmark.ResourceVersion, genericBookmark.ResourceVersion)
		assert.Nil(t, typedBookmark.Collection)
		assert.Nil(t, genericBookmark.Object)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Collection bootstrap bookmark")
	}
}
