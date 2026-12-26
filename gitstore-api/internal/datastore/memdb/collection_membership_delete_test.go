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

// Deleting a Collection drops its derived membership rows with it, but a
// delete that did not happen must keep them: the unchanged status still
// publishes those rows.
func TestDeleteCollectionDropsMembershipOnlyWhenTheDeleteHappens(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	members := any(store).(datastore.CollectionMembershipCapable).CollectionMembership()
	collection := &datastore.Collection{
		UID: uuid.NewString(), Namespace: "acme", Name: "summer", ResourceVersion: "1", Generation: 1, Spec: json.RawMessage(`{}`),
	}
	require.NoError(t, store.CreateCollection(t.Context(), collection))
	_, err = members.ApplyCollectionMembership(t.Context(), datastore.CollectionMembershipBatch{
		CollectionUID: collection.UID, Evaluation: 1, Add: []string{uuid.NewString(), uuid.NewString()},
	})
	require.NoError(t, err)
	count := func() int {
		page, err := members.ListCollectionMembership(t.Context(), collection.UID, datastore.CollectionMembershipLatest, "", 10)
		require.NoError(t, err)
		return len(page.ProductUIDs)
	}

	require.ErrorIs(t, store.DeleteCollectionWithResourceVersion(t.Context(), collection.UID, "stale"), datastore.ErrConflict)
	require.Equal(t, 2, count(), "a conflicted delete keeps the rows")

	require.NoError(t, store.DeleteCollection(t.Context(), collection.UID))
	require.Zero(t, count())
}
