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
	"github.com/stretchr/testify/require"
)

func TestProductParentUpdateIntentRecovery(t *testing.T) {
	for _, step := range []string{"happy", "commit-parent-update-authority", "finish-parent-update-authority"} {
		t.Run(step, func(t *testing.T) {
			first, second, product, key := parentLifecycleFixture(t)
			ctx := t.Context()
			product.DeletionTimestamp = nil
			product.Generation++
			product.Spec = json.RawMessage(`{"title":"Updated"}`)
			if step == "happy" {
				require.NoError(t, first.UpdateProduct(ctx, product, "1"))
			} else {
				var restore func()
				if step == "commit-parent-update-authority" {
					restore = scylla.FailMutationAfterForTest(first, step)
				} else {
					restore = scylla.FailMutationBeforeForTest(first, step)
				}
				err := first.UpdateProduct(ctx, product, "1")
				restore()
				require.Error(t, err)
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
			}
			current, err := second.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, "2", current.ResourceVersion)
			require.JSONEq(t, `{"title":"Updated"}`, string(current.Spec))
			settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			require.Equal(t, "2", settled.ResourceVersion)
		})
	}
}

func TestProductParentUpdateRecoveryFencesDelayedWriter(t *testing.T) {
	for _, hook := range []string{"publish-target-pending-record", "publish-target-pending-discovery", "reserve-target-head", "reserve-target-source", "commit-parent-update-authority"} {
		t.Run(hook, func(t *testing.T) {
			first, second, product, key := parentLifecycleFixture(t)
			ctx := t.Context()
			product.DeletionTimestamp = nil
			product.Generation++
			product.Spec = json.RawMessage(`{"title":"Updated"}`)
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
			require.JSONEq(t, `{"title":"Parent"}`, string(current.Spec))
			settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			require.Equal(t, "1", settled.ResourceVersion)
			restore()
			current.ResourceVersion = "2"
			current.Generation++
			current.Spec = json.RawMessage(`{"title":"Retry"}`)
			require.NoError(t, second.UpdateProduct(ctx, current, "1"))
		})
	}
}

func TestProductParentUpdateRecoveryAfterClockReservationLostAck(t *testing.T) {
	first, second, product, key := parentLifecycleFixture(t)
	ctx := t.Context()
	product.DeletionTimestamp = nil
	product.Generation++
	product.Spec = json.RawMessage(`{"title":"Updated"}`)
	restore := scylla.FailMutationAfterForTest(first, "reserve-target-source")
	err := first.UpdateProduct(ctx, product, "1")
	restore()
	require.Error(t, err)
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	current, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", current.ResourceVersion)
	head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, second, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
	current.ResourceVersion = "2"
	current.Generation++
	current.Spec = json.RawMessage(`{"title":"Retry"}`)
	require.NoError(t, second.UpdateProduct(ctx, current, "1"))
}
