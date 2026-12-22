// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func parentLifecycleFixture(t *testing.T) (datastore.Datastore, datastore.Datastore, *datastore.Product, datastore.ProductVariantRelationKey) {
	t.Helper()
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-lifecycle-" + uuid.NewString()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
	}
	require.NoError(t, first.CreateProduct(ctx, product))
	product, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, head))
	product.ResourceVersion = "2"
	now := time.Now().UTC().Truncate(time.Millisecond)
	product.DeletionTimestamp = &now
	return first, second, product, key
}

func TestProductParentLifecycleIntentRecovery(t *testing.T) {
	for _, step := range []string{"happy", "finish-parent-lifecycle-authority"} {
		t.Run(step, func(t *testing.T) {
			first, second, product, key := parentLifecycleFixture(t)
			ctx := t.Context()
			if step == "happy" {
				require.NoError(t, first.UpdateProduct(ctx, product, "1"))
			} else {
				restore := scylla.FailMutationBeforeForTest(first, step)
				err := first.UpdateProduct(ctx, product, "1")
				restore()
				require.Error(t, err)
				processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
				require.NoError(t, err)
				require.Positive(t, processed)
			}
			current, err := second.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, "2", current.ResourceVersion)
			require.NotNil(t, current.DeletionTimestamp)
			settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
			require.Equal(t, "2", settled.ResourceVersion)
		})
	}
}

func TestProductParentLifecycleRecoveryFencesDelayedAuthority(t *testing.T) {
	for _, hook := range []string{"reserve-target-source", "commit-target-source", "commit-parent-lifecycle-authority"} {
		t.Run(hook, func(t *testing.T) {
			first, second, product, key := parentLifecycleFixture(t)
			ctx := t.Context()
			paused, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(resume) }) }
			defer release()
			restore := scylla.RunMutationBeforeForTest(first, hook, func() {
				close(paused)
				<-resume
			})
			defer restore()
			done := make(chan error, 1)
			go func() { done <- first.UpdateProduct(ctx, product, "1") }()
			select {
			case <-paused:
			case err := <-done:
				t.Fatalf("writer did not reach %s: %v", hook, err)
			case <-time.After(30 * time.Second):
				t.Fatalf("writer did not reach %s", hook)
			}
			processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.Positive(t, processed)
			release()
			require.Error(t, <-done)
			current, err := second.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, "1", current.ResourceVersion)
			require.Nil(t, current.DeletionTimestamp)
			settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			require.Equal(t, "1", settled.ResourceVersion)
		})
	}
}

func TestProductParentLifecycleClockRecoveryAfterLostAck(t *testing.T) {
	first, second, product, key := parentLifecycleFixture(t)
	ctx := t.Context()
	restore := scylla.FailMutationAfterForTest(first, "reserve-target-source")
	err := first.UpdateProduct(ctx, product, "1")
	restore()
	require.Error(t, err)
	recovery := second.(interface {
		RecoverTranslationTargetMutation(context.Context, string) error
	})
	require.NoError(t, recovery.RecoverTranslationTargetMutation(ctx, key.NamespaceUID))
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", current.ResourceVersion)
	require.Nil(t, current.DeletionTimestamp)
	head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
	require.NoError(t, second.UpdateProduct(ctx, product, "1"))
}

func TestProductParentRelationRecoveryUsesFencedProductAuthority(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(map[bool]string{false: "delayed-writer", true: "committed-before-projection"}[committed], func(t *testing.T) {
			first, second, product, key := parentLifecycleFixture(t)
			ctx := t.Context()
			var done <-chan error
			var release func()
			if committed {
				restore := scylla.FailMutationBeforeForTest(first, "finish-parent-lifecycle-authority")
				err := first.UpdateProduct(ctx, product, "1")
				restore()
				require.Error(t, err)
			} else {
				paused, resume := make(chan struct{}), make(chan struct{})
				var once sync.Once
				release = func() { once.Do(func() { close(resume) }) }
				defer release()
				restore := scylla.RunMutationBeforeForTest(first, "commit-parent-lifecycle-authority", func() {
					close(paused)
					<-resume
				})
				defer restore()
				result := make(chan error, 1)
				done = result
				go func() { result <- first.UpdateProduct(ctx, product, "1") }()
				select {
				case <-paused:
				case err := <-done:
					t.Fatalf("writer did not reach authority CAS: %v", err)
				case <-time.After(30 * time.Second):
					t.Fatal("writer did not reach authority CAS")
				}
			}
			head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			applied, err := scylla.RecoverProductVariantRelationForTest(ctx, second, key, head.Epoch, head.OperationID)
			require.NoError(t, err)
			require.Equal(t, committed, applied)
			if release != nil {
				release()
				require.Error(t, <-done)
			}
			current, err := second.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			if committed {
				require.Equal(t, "2", current.ResourceVersion)
				require.NotNil(t, current.DeletionTimestamp)
				require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
			} else {
				require.Equal(t, "1", current.ResourceVersion)
				require.Nil(t, current.DeletionTimestamp)
				require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			}
			require.Equal(t, current.ResourceVersion, settled.ResourceVersion)
		})
	}
}

func TestProductParentRecoveryNormalizesFrozenNullIntent(t *testing.T) {
	first, _, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-recovery-" + uuid.NewString()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	previous := &datastore.Product{
		UID: uuid.NewString(), NamespaceUID: namespace.UID, Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
	}
	next := *previous
	next.ResourceVersion = "2"
	next.Status = json.RawMessage(`{"ready":true}`)
	frozen := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: previous.UID},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: previous.ResourceVersion,
		Intent: []byte("null"),
	}
	stored := *frozen
	stored.Intent = nil
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, &stored))

	require.NoError(t, scylla.RecoverUnstartedProductParentIntentForTest(ctx, first, previous, &next, frozen))
	require.Equal(t, "null", string(frozen.Intent), "recovery must preserve frozen payload bytes")
	head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, first, frozen.Key)
	require.NoError(t, err)
	require.Equal(t, uint64(2), head.Epoch)
	require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
	require.Equal(t, "1", head.ResourceVersion)
	require.Empty(t, head.Intent)
}
