// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A pushed Collection removal starts foreground termination instead of deleting
// the Collection: it stays visible and terminating until the controller
// finalizes it, and a later push cannot change or recreate it meanwhile.
func TestPushedCollectionDeletionStartsForegroundTermination(t *testing.T) {
	f := newTranslationProjectionFixture(t)
	server, store, admCtx := f.server, f.store, f.admCtx
	ctx := f.ctx
	resource := &catalog.CollectionResource{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Collection",
		Metadata: catalog.ObjectMeta{Name: "summer", Namespace: "gitstore"},
	}
	require.NoError(t, server.admitCollection(ctx, resource, nil, admCtx, "collections/summer.md", admission.OperationCreate, nil))
	created, err := store.GetCollectionByName(ctx, "gitstore", "summer")
	require.NoError(t, err)
	require.Nil(t, created.DeletionTimestamp)

	identity := resourceIdentity{Kind: "Collection", Namespace: "gitstore", Name: "summer"}
	require.NoError(t, server.deleteResource(ctx, identity, admCtx.RepositoryID, admCtx.RefName, "collections/summer.md", "alice"))
	terminating, err := store.GetCollectionByName(ctx, "gitstore", "summer")
	require.NoError(t, err, "the Collection is not hard-deleted")
	require.NotNil(t, terminating.DeletionTimestamp)
	assert.Equal(t, []string{datastore.CollectionForegroundDeletionFinalizer}, terminating.Finalizers)
	assert.Equal(t, created.Generation, terminating.Generation)
	assert.NotEqual(t, created.ResourceVersion, terminating.ResourceVersion)

	require.NoError(t, server.deleteResource(ctx, identity, admCtx.RepositoryID, admCtx.RefName, "collections/summer.md", "alice"))
	again, err := store.GetCollectionByName(ctx, "gitstore", "summer")
	require.NoError(t, err)
	assert.Equal(t, terminating.ResourceVersion, again.ResourceVersion, "repeated deletion is a no-op")

	err = server.admitCollection(ctx, resource, nil, admCtx, "collections/summer.md", admission.OperationUpdate, terminating)
	var rejected *admission.Error
	require.True(t, errors.As(err, &rejected), "a terminating Collection rejects authored updates: %v", err)
	unchanged, err := store.GetCollectionByName(ctx, "gitstore", "summer")
	require.NoError(t, err)
	assert.Equal(t, again.ResourceVersion, unchanged.ResourceVersion)
}
