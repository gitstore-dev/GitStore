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

func TestProductUpdateGrantFencesDelayedWriter(t *testing.T) {
	for _, hook := range []string{"publish-target-pending-record", "publish-target-pending-discovery", "reserve-target-head", "reserve-target-source", "commit-target-source"} {
		t.Run(hook, func(t *testing.T) {
			first, second, _ := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "update-grant-" + uuid.NewString()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			product := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", APIVersion: "catalog.gitstore.dev/v1beta1",
				Kind: "Product", ResourceVersion: "1", Generation: 1,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
			}
			require.NoError(t, first.CreateProduct(ctx, product))
			current, err := first.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			current.ResourceVersion = "2"
			current.Generation++
			current.Spec = json.RawMessage(`{"title":"Updated"}`)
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
			go func() { done <- first.UpdateProduct(ctx, current, "1") }()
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
			saved, err := second.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, "1", saved.ResourceVersion)
			require.JSONEq(t, `{"title":"Parent"}`, string(saved.Spec))
			restore()
			saved.ResourceVersion = "2"
			saved.Generation++
			saved.Spec = json.RawMessage(`{"title":"Retry"}`)
			require.NoError(t, second.UpdateProduct(ctx, saved, "1"))
		})
	}
}
