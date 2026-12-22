// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductParentStatusIntentAuthority(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-intent-" + uuid.NewString()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
	}
	require.NoError(t, first.CreateProduct(ctx, product))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, head))

	updated, err := first.UpdateProductStatus(ctx, namespace.Name, product.Name,
		datastore.ProductStatusPatch{ResourceVersion: "1"})
	require.NoError(t, err)
	require.Equal(t, "2", updated.ResourceVersion)
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "2", current.ResourceVersion)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
	require.Equal(t, "2", settled.ResourceVersion)
	require.Equal(t, uint64(3), settled.Epoch)
}

func TestProductParentStatusRecoveryClosesDelayedReservation(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-delay-" + uuid.NewString()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
	}
	require.NoError(t, first.CreateProduct(ctx, product))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, head))

	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	restore := scylla.RunMutationBeforeForTest(first, "reserve-variant-parent-mutation", func() {
		close(paused)
		<-resume
	})
	defer restore()
	done := make(chan error, 1)
	go func() {
		_, err := first.UpdateProductStatus(ctx, namespace.Name, product.Name,
			datastore.ProductStatusPatch{ResourceVersion: "1"})
		done <- err
	}()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("writer did not reach relation reservation: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach relation reservation")
	}
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	closed, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
	require.NoError(t, err)
	require.Equal(t, uint64(2), closed.Epoch)
	require.Equal(t, datastore.ProductVariantRelationStable, closed.Phase)
	release()
	require.ErrorIs(t, <-done, datastore.ErrConflict)
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", current.ResourceVersion)
}

func TestProductParentStatusRecoveryAfterAuthorityCommit(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-commit-" + uuid.NewString()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
	}
	require.NoError(t, first.CreateProduct(ctx, product))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, head))
	restore := scylla.FailMutationBeforeForTest(first, "finish-parent-status-authority")
	_, err := first.UpdateProductStatus(ctx, namespace.Name, product.Name,
		datastore.ProductStatusPatch{ResourceVersion: "1"})
	restore()
	require.Error(t, err)
	start := make(chan struct{})
	type recoveryResult struct {
		processed int
		err       error
	}
	results := make(chan recoveryResult, 2)
	for _, store := range []productMutationIntentRecoverer{
		first.(productMutationIntentRecoverer), second.(productMutationIntentRecoverer),
	} {
		go func() {
			<-start
			processed, err := store.RecoverProductMutationIntents(ctx, 32)
			results <- recoveryResult{processed: processed, err: err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	require.True(t, a.err == nil || b.err == nil, "both recoverers failed: %v; %v", a.err, b.err)
	require.Positive(t, a.processed+b.processed)
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "2", current.ResourceVersion)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
	require.Equal(t, "2", settled.ResourceVersion)
	require.Equal(t, uint64(3), settled.Epoch)
}

func TestProductParentStatusRecoveryFencesDelayedAuthority(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-late-" + uuid.NewString()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
	}

	require.NoError(t, first.CreateProduct(ctx, product))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, head))
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	restore := scylla.RunMutationBeforeForTest(first, "commit-parent-status-authority", func() {
		close(paused)
		<-resume
	})
	defer restore()
	done := make(chan error, 1)
	go func() {
		_, err := first.UpdateProductStatus(ctx, namespace.Name, product.Name,
			datastore.ProductStatusPatch{ResourceVersion: "1"})
		done <- err
	}()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("writer did not reach authority CAS: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach authority CAS")
	}
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
	require.NoError(t, err)
	require.Equal(t, uint64(3), settled.Epoch)
	require.Equal(t, "1", settled.ResourceVersion)
	release()
	require.Error(t, <-done)
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", current.ResourceVersion)
}

func TestProductParentRemovalIntentRecovery(t *testing.T) {
	for _, step := range []string{"", "finish-parent-removal-authority", "relation-committed", "relation-aborted"} {
		t.Run(step, func(t *testing.T) {
			first, second, _ := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-remove-" + uuid.NewString()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			now := time.Now().UTC().Truncate(time.Millisecond)
			product := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
				CreationTimestamp: now, DeletionTimestamp: &now, Spec: json.RawMessage(`{"title":"Parent"}`),
			}

			require.NoError(t, first.CreateProduct(ctx, product))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
			initial := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, initial))
			head := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 2, Phase: datastore.ProductVariantRelationTerminating, ResourceVersion: "1",
				CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing,
			}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, initial, head))
			if step != "" {
				hook := step
				if step == "relation-committed" {
					hook = "finish-parent-removal-authority"
				} else if step == "relation-aborted" {
					hook = "commit-parent-removal-authority"
				}
				restore := scylla.FailMutationBeforeForTest(first, hook)
				err := first.DeleteProduct(ctx, product.UID)
				restore()
				require.Error(t, err)
				if step == "relation-committed" || step == "relation-aborted" {
					pending, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
					require.NoError(t, err)
					applied, err := scylla.RecoverProductVariantRelationForTest(ctx, second, key, pending.Epoch, pending.OperationID)
					require.NoError(t, err)
					require.Equal(t, step == "relation-committed", applied)
					settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
					require.NoError(t, err)
					if step == "relation-aborted" {
						require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
						_, err = second.GetProduct(ctx, product.UID)
						require.NoError(t, err)
						return
					}
					require.Equal(t, datastore.ProductVariantRelationRemoved, settled.Phase)
					_, err = second.GetProduct(ctx, product.UID)
					require.ErrorIs(t, err, datastore.ErrNotFound)
					return
				}
				start := make(chan struct{})
				type result struct {
					count int
					err   error
				}
				results := make(chan result, 2)
				for _, store := range []productMutationIntentRecoverer{
					first.(productMutationIntentRecoverer), second.(productMutationIntentRecoverer),
				} {
					go func() {
						<-start
						count, err := store.RecoverProductMutationIntents(ctx, 32)
						results <- result{count: count, err: err}
					}()
				}
				close(start)
				a, b := <-results, <-results
				require.True(t, a.err == nil || b.err == nil, "both recoverers failed: %v; %v", a.err, b.err)
				require.Positive(t, a.count+b.count)
			} else {
				require.NoError(t, first.DeleteProduct(ctx, product.UID))
			}
			settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationRemoved, settled.Phase)
			require.NotEmpty(t, settled.Intent)
			_, err = second.GetProduct(ctx, product.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestProductParentRemovalRecoveryFencesDelayedAuthority(t *testing.T) {
	for _, hook := range []string{"commit-parent-removal-authority", "reserve-target-source"} {
		t.Run(hook, func(t *testing.T) {
			first, second, _ := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-remove-late-" + uuid.NewString()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			now := time.Now().UTC().Truncate(time.Millisecond)
			product := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
				CreationTimestamp: now, DeletionTimestamp: &now, Spec: json.RawMessage(`{"title":"Parent"}`),
			}
			require.NoError(t, first.CreateProduct(ctx, product))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
			initial := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, nil, initial))
			head := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 2, Phase: datastore.ProductVariantRelationTerminating, ResourceVersion: "1",
				CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing,
			}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, first, initial, head))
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
			go func() { done <- first.DeleteProduct(ctx, product.UID) }()
			select {
			case <-paused:
			case err := <-done:
				t.Fatalf("writer did not reach authority CAS: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("writer did not reach authority CAS")
			}
			processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.Positive(t, processed)
			release()
			require.Error(t, <-done)
			current, err := second.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, "1", current.ResourceVersion)
			settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
			require.Equal(t, "1", settled.ResourceVersion)
			restore()
			require.NoError(t, first.DeleteProduct(ctx, product.UID))
		})
	}
}
