// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// A controller keeps writing the parent Product status while variants are
// created. The writes move the parent head and the namespace translation clock,
// so a create must retry its pre-commit pins and settle its post-commit
// recovery without ever leaving the Namespace fence recovering.
func TestProductVariantNativeCreateConvergesUnderParentStatusWrites(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "contend-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	require.Eventually(t, func() bool {
		ready, err := scylla.AdvanceProductVariantProjectionGenerationForTest(t.Context(), first)
		return err == nil && ready
	}, 45*time.Second, 200*time.Millisecond)
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "7",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		Spec:              json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`),
	}
	require.NoError(t, first.CreateProduct(t.Context(), parent))

	stop := make(chan struct{})
	var statusOK, statusConflict, statusOther atomic.Int64
	var swg sync.WaitGroup
	swg.Add(1)
	go func() {
		defer swg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			cur, err := second.GetProductByName(t.Context(), namespace.Name, parent.Name)
			if err != nil {
				continue
			}
			_, err = second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, datastore.ProductStatusPatch{
				ResourceVersion: cur.ResourceVersion, Conditions: []catalog.Condition{{Type: catalog.ConditionReady,
					Status: catalog.ConditionFalse, ObservedGeneration: 1, Reason: fmt.Sprintf("R%d", i)}},
			})
			switch {
			case err == nil:
				statusOK.Add(1)
			case isConflict(err):
				statusConflict.Add(1)
			default:
				statusOther.Add(1)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}()

	const workers, per = 3, 3
	var wg sync.WaitGroup
	var okN atomic.Int64
	errs := make(chan error, workers*per)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				v := newProductVariant(namespace.Name, fmt.Sprintf("v-%d-%d-%s", w, i, uuid.NewString()[:6]), "", parent.Name)
				v.Generation, v.ResourceVersion = 1, "1"
				v.Spec = json.RawMessage(`{"productRef":{"name":"parent"}}`)
				v.OwnerReferences = json.RawMessage(`[{"uid":"` + parent.UID + `","kind":"Product","name":"parent","apiVersion":"catalog.gitstore.dev/v1beta1","blockOwnerDeletion":true}]`)
				store := first
				if w%2 == 1 {
					store = second
				}
				var err error
				for try := 0; try < 20; try++ {
					if err = store.CreateProductVariant(t.Context(), v); err == nil {
						break
					}
					t.Logf("create attempt %d: %v", try, err)
					if !isConflict(err) {
						break
					}
					time.Sleep(50 * time.Millisecond)
				}
				if err != nil {
					errs <- err
				} else {
					okN.Add(1)
				}
			}
		}()
	}
	started := time.Now()
	wg.Wait()
	close(stop)
	swg.Wait()
	close(errs)
	t.Logf("creates ok=%d/%d in %s; status ok=%d conflict=%d other=%d", okN.Load(), workers*per, time.Since(started).Truncate(time.Millisecond), statusOK.Load(), statusConflict.Load(), statusOther.Load())
	require.Zero(t, statusOther.Load(), "parent status writes may only conflict, never fail")
	for err := range errs {
		t.Errorf("create failed: %v", err)
	}
	requireProductVariantNamespaceReleased(t, first, session, namespace.UID)
}

func isConflict(err error) bool { return errors.Is(err, datastore.ErrConflict) }

func TestProductVariantNativeStatusRecoveryAfterClockAdvance(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "status-clock-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "1",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		Spec:              json.RawMessage(`{"title":"Parent"}`),
	}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	head := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: parent.ResourceVersion,
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	variant := newProductVariant(namespace.Name, "variant", "", "missing-parent")
	variant.Generation, variant.ResourceVersion = 1, "1"
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))

	called := false
	var delayedGrant func() error
	restore := scylla.RunMutationBeforeForTest(first, "reserve-owned-variant-source-clock", func() {
		called = true
		owner, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
		require.NoError(t, err)
		require.NotNil(t, owner)
		delayedGrant, err = scylla.PrepareProductVariantNamespaceSourceClockForTest(t.Context(), second, *owner)
		require.NoError(t, err)
		_, err = second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, datastore.ProductStatusPatch{
			ResourceVersion: parent.ResourceVersion,
			Conditions: []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse,
				ObservedGeneration: 1, Reason: "Revalidating"}},
		})
		require.NoError(t, err)
	})
	observed := int64(1)
	_, err := first.(datastore.ProductVariantLifecycleStore).UpdateProductVariantStatus(
		t.Context(), namespace.Name, variant.Name, variant.UID,
		datastore.ProductVariantStatusPatch{ResourceVersion: variant.ResourceVersion, ObservedGeneration: &observed})
	restore()
	require.True(t, called)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.NotErrorIs(t, err, datastore.ErrRepairRequired)
	requireProductVariantNamespaceReleased(t, first, session, namespace.UID)
	require.ErrorIs(t, delayedGrant(), datastore.ErrConflict)
	got, err := second.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	require.Equal(t, variant.ResourceVersion, got.ResourceVersion)
	require.Empty(t, got.MutationIntent)
	updated, err := second.(datastore.ProductVariantLifecycleStore).UpdateProductVariantStatus(
		t.Context(), namespace.Name, variant.Name, variant.UID,
		datastore.ProductVariantStatusPatch{ResourceVersion: got.ResourceVersion, ObservedGeneration: &observed})
	require.NoError(t, err)
	require.NotEqual(t, got.ResourceVersion, updated.ResourceVersion)
	requireProductVariantNamespaceReleased(t, second, session, namespace.UID)
}
