// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestProductNamespaceRetirementRacesProductCreate(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := newRetirementRaceNamespace(t, first)
	product := newRetirementRaceProduct(namespace.Name)

	createErr, retireErr := raceProductNamespaceDelete(
		t,
		func() error { return second.CreateProduct(t.Context(), product) },
		func() error { return first.DeleteNamespace(t.Context(), namespace.UID) },
	)
	require.True(t, createErr == nil || retireErr == nil, "both racing operations failed: create=%v retirement=%v", createErr, retireErr)

	gotNamespace, gotProduct := readRetirementRaceState(t, second, namespace.UID, product.UID)
	if createErr == nil {
		require.Error(t, retireErr, "retirement must not complete while a successful Product create remains undrained")
		require.NotNil(t, gotNamespace)
		require.NotNil(t, gotProduct)
	} else {
		require.NoError(t, retireErr, "a rejected Product create should leave retirement as the winning operation")
		require.Nil(t, gotNamespace)
		require.Nil(t, gotProduct, "a rejected create must not leave a row attached to the retired Namespace incarnation")
	}
}

func TestProductNamespaceRetirementRacesProductDelete(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := newRetirementRaceNamespace(t, first)
	product := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, first.CreateProduct(t.Context(), product))

	deleteErr, retireErr := raceProductNamespaceDelete(
		t,
		func() error { return second.DeleteProduct(t.Context(), product.UID) },
		func() error { return first.DeleteNamespace(t.Context(), namespace.UID) },
	)
	require.True(t, deleteErr == nil || retireErr == nil, "both racing operations failed: delete=%v retirement=%v", deleteErr, retireErr)

	gotNamespace, gotProduct := readRetirementRaceState(t, second, namespace.UID, product.UID)
	if deleteErr == nil {
		require.Nil(t, gotProduct, "a successful Product delete must be visible across datastore instances")
	}
	if retireErr == nil {
		require.Nil(t, gotNamespace)
		require.Nil(t, gotProduct, "retirement may complete only after the Product row is safely drained")
	}
	if gotProduct != nil {
		require.NotNil(t, gotNamespace)
		require.Equal(t, namespace.UID, gotProduct.NamespaceUID)
	}
}

func TestProductNamespaceRetirementRacesTranslationTargetWriter(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := newRetirementRaceNamespace(t, first)
	product := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, first.CreateProduct(t.Context(), product))
	current, err := second.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	updated := *current
	updated.Generation++
	updated.ResourceVersion = "2"
	updated.Body = `{"source":"namespace-retirement-race"}`

	writeErr, retireErr := raceProductNamespaceDelete(
		t,
		func() error { return second.UpdateProduct(t.Context(), &updated, current.ResourceVersion) },
		func() error { return first.DeleteNamespace(t.Context(), namespace.UID) },
	)
	require.True(t, writeErr == nil || retireErr == nil, "both racing operations failed: translation target write=%v retirement=%v", writeErr, retireErr)

	gotNamespace, gotProduct := readRetirementRaceState(t, second, namespace.UID, product.UID)
	if writeErr == nil {
		require.Error(t, retireErr, "retirement must refuse or safely drain while the Product translation target is being published")
		require.NotNil(t, gotNamespace)
		require.NotNil(t, gotProduct)
		require.Equal(t, updated.Body, gotProduct.Body)
		fence, err := second.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(t.Context(), datastore.TranslationTargetKey{
			NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
		})
		require.NoError(t, err)
		require.Equal(t, datastore.TranslationTargetStable, fence.Phase)
		require.NotNil(t, fence.Evidence)
		require.Equal(t, product.UID, fence.Evidence.UID)
	} else {
		require.NoError(t, retireErr, "a rejected target write should leave retirement as the winning operation")
		require.Nil(t, gotNamespace)
		require.Nil(t, gotProduct, "a rejected target write must not attach to a retired Namespace incarnation")
	}
}

func TestProductNamespaceRetirementRacesParentStatusWriter(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := newRetirementRaceNamespace(t, first)
	product := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, first.CreateProduct(t.Context(), product))
	current, err := second.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	revision := "namespace-retirement-race"

	writeErr, retireErr := raceProductNamespaceDelete(
		t,
		func() error {
			_, err := second.UpdateProductStatus(t.Context(), namespace.Name, product.Name, datastore.ProductStatusPatch{
				ResourceVersion:     current.ResourceVersion,
				LastAppliedRevision: &revision,
			})
			return err
		},
		func() error { return first.DeleteNamespace(t.Context(), namespace.UID) },
	)
	require.True(t, writeErr == nil || retireErr == nil, "both racing operations failed: parent status write=%v retirement=%v", writeErr, retireErr)

	gotNamespace, gotProduct := readRetirementRaceState(t, second, namespace.UID, product.UID)
	if writeErr == nil {
		require.Error(t, retireErr, "retirement must refuse or safely drain while parent status is being written")
		require.NotNil(t, gotNamespace)
		require.NotNil(t, gotProduct)
		require.NotEmpty(t, gotProduct.Status, "the status write must be visible across datastore instances")
	} else {
		require.NoError(t, retireErr, "a rejected parent-status write should leave retirement as the winning operation")
		require.Nil(t, gotNamespace)
		require.Nil(t, gotProduct, "a rejected status write must not leave a Product attached to a retired Namespace incarnation")
	}
}

func newRetirementRaceNamespace(t *testing.T, store datastore.Datastore) *datastore.Namespace {
	t.Helper()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "namespace-retirement-race-" + newID(),
		Tier: datastore.NamespaceTierOrganization, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	return namespace
}

func newRetirementRaceProduct(namespace string) *datastore.Product {
	product := newProduct(namespace, "retirement-race-"+newID())
	product.Generation = 1
	product.ResourceVersion = "1"
	return product
}

func raceProductNamespaceDelete(t *testing.T, write, retire func() error) (error, error) {
	t.Helper()
	start := make(chan struct{})
	ready := make(chan struct{}, 2)
	writeResult := make(chan error, 1)
	retireResult := make(chan error, 1)
	run := func(operation func() error, result chan<- error) {
		go func() {
			ready <- struct{}{}
			<-start
			result <- operation()
		}()
	}
	run(write, writeResult)
	run(retire, retireResult)
	<-ready
	<-ready
	close(start)
	return <-writeResult, <-retireResult
}

func readRetirementRaceState(
	t *testing.T,
	store datastore.Datastore,
	namespaceUID, productUID string,
) (*datastore.Namespace, *datastore.Product) {
	t.Helper()
	namespace, namespaceErr := store.GetNamespace(t.Context(), namespaceUID)
	if namespaceErr != nil {
		require.ErrorIs(t, namespaceErr, datastore.ErrNotFound)
		namespace = nil
	}
	product, productErr := store.GetProduct(t.Context(), productUID)
	if productErr != nil {
		require.ErrorIs(t, productErr, datastore.ErrNotFound)
		product = nil
	}
	if product != nil {
		require.NotNil(t, namespace, "a Product must not remain attached after its Namespace incarnation retires")
		require.Equal(t, namespaceUID, product.NamespaceUID)
	}
	return namespace, product
}
