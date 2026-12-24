// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb_test

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A label change must publish both label sets so the selector-filtered stream
// can emit entry and exit transitions for Collection exactly like Product.
func TestCollectionLabelChangePublishesPreviousSelectorLabels(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	uid := uuid.NewString()
	collection := &datastore.Collection{
		UID: uid, Namespace: "acme", Name: "summer", ResourceVersion: "1", Generation: 1,
		Labels: map[string]string{"team": "catalog"}, Spec: json.RawMessage(`{}`),
	}
	require.NoError(t, store.CreateCollection(t.Context(), collection))
	collection.Labels, collection.ResourceVersion, collection.Generation = map[string]string{"team": "other"}, "2", 2
	require.NoError(t, store.UpdateCollection(t.Context(), collection, "1"))

	journal := any(store).(datastore.ResourceWatchCapable).ResourceWatchJournal()
	events, err := journal.ReadAfter(t.Context(), datastore.ResourceWatchCursor{}, 10)
	require.NoError(t, err)
	require.Len(t, events, 2)
	require.Equal(t, map[string]string{"team": "catalog"}, events[0].SelectorLabels)
	require.Equal(t, map[string]string{"team": "other"}, events[1].SelectorLabels)
	require.Equal(t, map[string]string{"team": "catalog"}, events[1].PreviousSelectorLabels)
}

// A status-only write publishes exactly one Modified event carrying the new
// status, and an unchanged result publishes none.
func TestCollectionStatusWritePublishesOneModifiedEventOnlyWhenChanged(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	collection := &datastore.Collection{
		UID: uuid.NewString(), Namespace: "acme", Name: "summer", ResourceVersion: "1", Generation: 1,
		Labels: map[string]string{"team": "catalog"}, Spec: json.RawMessage(`{}`),
	}
	require.NoError(t, store.CreateCollection(t.Context(), collection))

	patch := datastore.CollectionStatusPatch{ResourceVersion: "1", Resolved: &datastore.CollectionResolvedStatus{MemberCount: 2}}
	_, err = store.UpdateCollectionStatus(t.Context(), "acme", "summer", patch)
	require.NoError(t, err)
	patch.ResourceVersion = "2"
	_, err = store.UpdateCollectionStatus(t.Context(), "acme", "summer", patch)
	require.NoError(t, err)

	journal := any(store).(datastore.ResourceWatchCapable).ResourceWatchJournal()
	events, err := journal.ReadAfter(t.Context(), datastore.ResourceWatchCursor{}, 10)
	require.NoError(t, err)
	require.Len(t, events, 2, "create plus one status write; the unchanged retry emits nothing")
	require.Equal(t, datastore.ResourceWatchModified, events[1].Type)
	require.Equal(t, map[string]string{"team": "catalog"}, events[1].SelectorLabels)
	require.Contains(t, string(events[1].Payload), `"memberCount":2`)
}
