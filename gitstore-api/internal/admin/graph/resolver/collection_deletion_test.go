// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const collectionDeleteMutation = `mutation($input: DeleteCollectionInput!) {
	result: deleteCollection(input: $input) { outcome collection { id metadata { deletionTimestamp finalizers } } }
}`

const collectionCompleteMutation = `mutation($input: CompleteCollectionDeletionInput!) {
	result: completeCollectionDeletion(input: $input) { id }
}`

func newCollectionForDeletion(t *testing.T, env *categoryLifecycleEnv, name string) *datastore.Collection {
	t.Helper()
	collection, err := env.service.commitCollectionManifest(t.Context(), validCollectionManifest(name), "alice", true)
	require.NoError(t, err)
	return collection
}

func startCollectionDeletion(t *testing.T, env *categoryLifecycleEnv, collection *datastore.Collection) *datastore.Collection {
	t.Helper()
	terminating, outcome, err := env.service.DeleteCollectionManifest(t.Context(), collection.UID, "bob")
	require.NoError(t, err)
	require.Equal(t, model.ResourceDeletionOutcomeTerminationStarted, outcome)
	return terminating
}

// blockingProductOf attaches a Product that blocks the Collection's removal.
func blockingProductOf(t *testing.T, env *categoryLifecycleEnv, collection *datastore.Collection) (*datastore.Product, error) {
	t.Helper()
	refs, err := json.Marshal([]catalog.OwnerReference{{
		APIVersion: collectionAPIVersion, Kind: collectionKind, Name: collection.Name, UID: collection.UID,
		BlockOwnerDeletion: true, RepositoryID: collection.RepositoryID,
	}})
	require.NoError(t, err)
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: collection.Namespace, RepositoryID: collection.RepositoryID,
		Name: "dep-" + uuid.NewString()[:8], ResourceVersion: "1", Generation: 1, OwnerReferences: refs,
	}
	return product, env.store.CreateProduct(t.Context(), product)
}

func TestDeleteCollectionStartsTerminationWithoutWaitingAndIsIdempotent(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root, principal := collectionRoot(env)
	collection := newCollectionForDeletion(t, env, "summer")
	id := mustEncodeNodeID(nodeKindCollection, collection.UID)

	data, rejected := managedContractRequest(t, root, principal, collectionDeleteMutation, map[string]any{"id": id})
	require.Empty(t, rejected)
	assert.Equal(t, "TERMINATION_STARTED", data["result"]["outcome"])
	stored, err := env.store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err, "foreground deletion leaves the Collection visible until the controller finalizes")
	require.NotNil(t, stored.DeletionTimestamp)
	assert.Equal(t, []string{datastore.CollectionForegroundDeletionFinalizer}, stored.Finalizers)
	assert.Equal(t, "Delete Collection summer", env.git.deletes[0].CommitMessage)
	assert.Equal(t, collection.SourcePath, env.git.deletes[0].Path)

	data, rejected = managedContractRequest(t, root, principal, collectionDeleteMutation, map[string]any{"id": id})
	require.Empty(t, rejected)
	assert.Equal(t, "ALREADY_TERMINATING", data["result"]["outcome"])
	assert.Len(t, env.git.deletes, 1, "an already-terminating Collection writes no second commit")
}

func TestDeleteCollectionRejectsUnknownAndForeignIDs(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root, principal := collectionRoot(env)
	_, rejected := managedContractRequest(t, root, principal, collectionDeleteMutation, map[string]any{"id": mustEncodeNodeID(nodeKindCollection, uuid.NewString())})
	requireRejectedCode(t, rejected, "NOT_FOUND")
	_, rejected = managedContractRequest(t, root, principal, collectionDeleteMutation, map[string]any{"id": mustEncodeNodeID(nodeKindProduct, uuid.NewString())})
	require.NotEmpty(t, rejected)
	assert.Empty(t, env.git.deletes)
}

func TestTerminatingCollectionRejectsUpdates(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root, principal := collectionRoot(env)
	collection := newCollectionForDeletion(t, env, "summer")
	startCollectionDeletion(t, env, collection)
	commits := env.git.commitCount()

	_, rejected := managedContractRequest(t, root, principal, collectionUpdateMutation, collectionInputEnvelope("summer"))
	require.NotEmpty(t, rejected)
	assert.Equal(t, commits, env.git.commitCount(), "a rejected update writes nothing to Git")
}

func TestCompleteCollectionDeletionRemovesTerminatingCollectionAndItsMembership(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	collection := startCollectionDeletion(t, env, newCollectionForDeletion(t, env, "summer"))
	products := []*datastore.Product{}
	for i := 0; i < 2; i++ {
		product := &datastore.Product{UID: uuid.NewString(), Namespace: collection.Namespace, RepositoryID: lifecycleCatalogRepo,
			Name: "p" + uuid.NewString()[:6], ResourceVersion: "1", Generation: 1}
		require.NoError(t, env.store.CreateProduct(t.Context(), product))
		products = append(products, product)
	}
	members := env.store.(datastore.CollectionMembershipCapable).CollectionMembership()
	_, err := members.ApplyCollectionMembership(t.Context(), datastore.CollectionMembershipBatch{
		CollectionUID: collection.UID, Evaluation: 1, Add: []string{products[0].UID, products[1].UID},
	})
	require.NoError(t, err)

	removed, err := env.service.CompleteCollectionDeletion(t.Context(), collection.Namespace, collection.Name, collection.ResourceVersion, collection.UID)
	require.NoError(t, err)
	assert.Equal(t, collection.UID, removed.UID)
	_, err = env.store.GetCollection(t.Context(), collection.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	page, err := members.ListCollectionMembership(t.Context(), collection.UID, datastore.CollectionMembershipLatest, "", 10)
	require.NoError(t, err)
	assert.Empty(t, page.ProductUIDs, "Collection-owned membership rows go with the Collection")
	for _, product := range products {
		current, err := env.store.GetProduct(t.Context(), product.UID)
		require.NoError(t, err)
		assert.Equal(t, product, current, "deleting a Collection never mutates or deletes a Product")
	}
}

func TestCompleteCollectionDeletionIsIdempotentAcrossReplayAndNameReuse(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	old := startCollectionDeletion(t, env, newCollectionForDeletion(t, env, "summer"))
	_, err := env.service.CompleteCollectionDeletion(t.Context(), old.Namespace, old.Name, old.ResourceVersion, old.UID)
	require.NoError(t, err)

	replayed, err := env.service.CompleteCollectionDeletion(t.Context(), old.Namespace, old.Name, old.ResourceVersion, old.UID)
	require.NoError(t, err, "a replay after restart finds nothing left to do")
	assert.Nil(t, replayed)

	reborn := newCollectionForDeletion(t, env, "summer")
	require.NotEqual(t, old.UID, reborn.UID)
	got, err := env.service.CompleteCollectionDeletion(t.Context(), old.Namespace, old.Name, old.ResourceVersion, old.UID)
	require.ErrorIs(t, err, datastore.ErrConflict, "stale cleanup cannot touch a new identity reusing the name")
	assert.Equal(t, reborn.UID, got.UID)
	current, err := env.store.GetCollection(t.Context(), reborn.UID)
	require.NoError(t, err)
	assert.Nil(t, current.DeletionTimestamp)
}

func TestCompleteCollectionDeletionRequiresTerminationAndExactVersion(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	active := newCollectionForDeletion(t, env, "active")
	_, err := env.service.CompleteCollectionDeletion(t.Context(), active.Namespace, active.Name, active.ResourceVersion, active.UID)
	require.Error(t, err, "an active Collection is never finalized")
	_, getErr := env.store.GetCollection(t.Context(), active.UID)
	require.NoError(t, getErr)

	terminating := startCollectionDeletion(t, env, newCollectionForDeletion(t, env, "going"))
	_, err = env.service.CompleteCollectionDeletion(t.Context(), terminating.Namespace, terminating.Name, "stale", terminating.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, err = env.service.CompleteCollectionDeletion(t.Context(), terminating.Namespace, terminating.Name, terminating.ResourceVersion, "")
	require.Error(t, err)
}

func TestCompleteCollectionDeletionBlocksOnDependentsAndFencesLateAttachment(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	root, principal := collectionRoot(env)
	collection := startCollectionDeletion(t, env, newCollectionForDeletion(t, env, "summer"))
	blocker, err := blockingProductOf(t, env, collection)
	require.NoError(t, err)

	input := map[string]any{"id": mustEncodeNodeID(nodeKindCollection, collection.UID), "namespace": collection.Namespace, "name": collection.Name, "resourceVersion": collection.ResourceVersion}
	_, rejected := managedContractRequest(t, root, principal, collectionCompleteMutation, input)
	requireRejectedCode(t, rejected, "BLOCKING_DEPENDENTS_PRESENT")
	_, err = env.store.GetCollection(t.Context(), collection.UID)
	require.NoError(t, err, "a blocked deletion keeps the Collection")

	// The check closed the fence: a dependent racing final removal is rejected
	// rather than recorded behind the blocker check.
	_, err = blockingProductOf(t, env, collection)
	require.ErrorIs(t, err, datastore.ErrOwnerFenceClosed)

	// Detaching the blocker (never fenced) lets the retry finish.
	current, err := env.store.GetProduct(t.Context(), blocker.UID)
	require.NoError(t, err)
	expected := current.ResourceVersion
	current.OwnerReferences = nil
	datastore.AdvanceProductSystemVersion(current)
	require.NoError(t, env.store.UpdateProduct(t.Context(), current, expected))
	data, rejected := managedContractRequest(t, root, principal, collectionCompleteMutation, input)
	require.Empty(t, rejected)
	assert.Equal(t, input["id"], data["result"]["id"])
	_, err = env.store.GetCollection(t.Context(), collection.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	retained, err := env.store.GetProduct(t.Context(), blocker.UID)
	require.NoError(t, err, "the former dependent is never deleted")
	assert.Nil(t, retained.DeletionTimestamp)
}

func TestCompleteCollectionDeletionPreservesUnrelatedFinalizers(t *testing.T) {
	env := newCategoryLifecycleEnv(t)
	terminating := startCollectionDeletion(t, env, newCollectionForDeletion(t, env, "summer"))
	withForeign := *terminating
	expected := withForeign.ResourceVersion
	withForeign.Finalizers = append([]string{"example.com/keep"}, withForeign.Finalizers...)
	datastore.AdvanceCollectionSystemVersion(&withForeign)
	require.NoError(t, env.store.UpdateCollection(t.Context(), &withForeign, expected))

	_, err := env.service.CompleteCollectionDeletion(t.Context(), withForeign.Namespace, withForeign.Name, withForeign.ResourceVersion, withForeign.UID)
	require.NoError(t, err)
	kept, err := env.store.GetCollection(t.Context(), withForeign.UID)
	require.NoError(t, err, "a foreign finalizer keeps the Collection terminating")
	assert.Equal(t, []string{"example.com/keep"}, kept.Finalizers)
	require.NotNil(t, kept.DeletionTimestamp)

	// A replay with the new version changes nothing further.
	_, err = env.service.CompleteCollectionDeletion(t.Context(), kept.Namespace, kept.Name, kept.ResourceVersion, kept.UID)
	require.NoError(t, err)
	again, err := env.store.GetCollection(t.Context(), kept.UID)
	require.NoError(t, err)
	assert.Equal(t, kept.ResourceVersion, again.ResourceVersion)
}
