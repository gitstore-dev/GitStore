// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductTargetGrantRecoveryAfterLostAck(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		t.Run(operation, func(t *testing.T) {
			first, second, _ := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "grant-ack-" + uuid.NewString()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			product := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", APIVersion: "catalog.gitstore.dev/v1beta1",
				Kind: "Product", ResourceVersion: "1", Generation: 1,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
			}
			if operation == "update" {
				require.NoError(t, first.CreateProduct(ctx, product))
				var err error
				product, err = first.GetProduct(ctx, product.UID)
				require.NoError(t, err)
				product.ResourceVersion = "2"
				product.Generation++
				product.Spec = json.RawMessage(`{"title":"Updated"}`)
			}
			restore := scylla.FailMutationAfterForTest(first, "reserve-target-head")
			var err error
			if operation == "create" {
				err = first.CreateProduct(ctx, product)
			} else {
				err = first.UpdateProduct(ctx, product, "1")
			}
			restore()
			require.Error(t, err)
			processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.Positive(t, processed)
			target := datastore.TranslationTargetKey{
				NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
			}
			head, err := second.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
			require.NoError(t, err)
			require.Equal(t, datastore.TranslationTargetStable, head.Phase)
			if operation == "create" {
				require.Nil(t, head.Evidence)
				require.NoError(t, second.CreateProduct(ctx, product))
			} else {
				saved, err := second.GetProduct(ctx, product.UID)
				require.NoError(t, err)
				require.Equal(t, "1", saved.ResourceVersion)
				saved.ResourceVersion = "2"
				saved.Generation++
				saved.Spec = json.RawMessage(`{"title":"Retry"}`)
				require.NoError(t, second.UpdateProduct(ctx, saved, "1"))
			}
		})
	}
}
