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

func TestProductBirthGrantFencesDelayedWriter(t *testing.T) {
	for _, hook := range []string{"publish-target-pending-record", "publish-target-pending-discovery", "reserve-target-head", "reserve-target-source", "commit-target-source"} {
		t.Run(hook, func(t *testing.T) {
			first, second, _ := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "birth-grant-" + uuid.NewString()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			product := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", APIVersion: "catalog.gitstore.dev/v1beta1",
				Kind: "Product", ResourceVersion: "1", Generation: 1,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
			}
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
			go func() { done <- first.CreateProduct(ctx, product) }()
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
			_, err = second.GetProduct(ctx, product.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			target := datastore.TranslationTargetKey{
				NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
			}
			head, err := second.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
			require.NoError(t, err)
			require.Equal(t, datastore.TranslationTargetStable, head.Phase)
			require.Nil(t, head.Evidence)
			restore()
			require.NoError(t, second.CreateProduct(ctx, product))
		})
	}
}
