// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductParentIntentPreimageScope(t *testing.T) {
	namespace, err := gocql.RandomUUID()
	require.NoError(t, err)
	product, err := gocql.RandomUUID()
	require.NoError(t, err)
	head := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.String(), ProductUID: product.String()},
		Epoch: 3, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductUID: product, OperationID: "operation",
		Operation: "update-status", ExpectedResourceVersion: "7",
	}
	require.NoError(t, validateProductParentIntentPreimage(intent, head))
	deletion := intent
	deletion.Operation = "delete"
	require.NoError(t, validateProductParentIntentPreimage(deletion, head))
	require.Equal(t, "7", productParentTargetVersion(deletion))
	for _, tc := range []struct {
		name   string
		change func(*productMutationIntent, *datastore.ProductVariantRelationHead)
	}{
		{"recreated namespace", func(i *productMutationIntent, _ *datastore.ProductVariantRelationHead) { i.NamespaceUID = gocql.UUID{} }},
		{"different product", func(i *productMutationIntent, _ *datastore.ProductVariantRelationHead) { i.ProductUID = gocql.UUID{} }},
		{"wrong version", func(i *productMutationIntent, _ *datastore.ProductVariantRelationHead) {
			i.ExpectedResourceVersion = "8"
		}},
		{"create not supported", func(i *productMutationIntent, _ *datastore.ProductVariantRelationHead) { i.Operation = "create" }},
		{"exhausted epoch", func(_ *productMutationIntent, h *datastore.ProductVariantRelationHead) { h.Epoch = math.MaxInt64 - 1 }},
		{"pending head", func(_ *productMutationIntent, h *datastore.ProductVariantRelationHead) {
			h.Phase = datastore.ProductVariantRelationUpdating
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed, changedHead := intent, *head
			tc.change(&changed, &changedHead)
			require.ErrorIs(t, validateProductParentIntentPreimage(changed, &changedHead), datastore.ErrRepairRequired)
		})
	}
}

func TestProductParentIntentPreimagePreservesFrozenJSONNull(t *testing.T) {
	namespace, err := gocql.RandomUUID()
	require.NoError(t, err)
	product, err := gocql.RandomUUID()
	require.NoError(t, err)
	frozen := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.String(), ProductUID: product.String()},
		Epoch: 3, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
		Intent: []byte("null"),
	}
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductUID: product, OperationID: "operation",
		Operation: "update-status", ExpectedResourceVersion: "7",
	}

	require.NoError(t, validateProductParentIntentPreimage(intent, frozen))
	require.Equal(t, "null", string(frozen.Intent), "validation must not mutate the frozen payload")
}

func TestProductParentIntentComparisonNormalizesFrozenJSONNullCopy(t *testing.T) {
	namespace, err := gocql.RandomUUID()
	require.NoError(t, err)
	product, err := gocql.RandomUUID()
	require.NoError(t, err)
	frozen := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.String(), ProductUID: product.String()},
		Epoch: 3, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
		Intent: []byte("null"),
	}
	stored := *frozen
	stored.Intent = nil

	normalized := normalizedProductParentRelationHead(frozen)
	require.Nil(t, normalized.Intent)
	require.True(t, sameProductVariantRelationHead(&stored, normalized))
	require.Equal(t, "null", string(frozen.Intent), "relation comparisons must preserve frozen payload bytes")
}

func TestProductParentLifecycleRejectsOtherChanges(t *testing.T) {
	now := time.Now().UTC()
	previous := &datastore.Product{UID: "parent", NamespaceUID: "namespace", ResourceVersion: "1", Spec: []byte(`{"title":"old"}`)}
	next := *previous
	next.ResourceVersion, next.DeletionTimestamp = "2", &now
	require.NoError(t, validateProductParentLifecycle(previous, &next))
	next.Spec = []byte(`{"title":"new"}`)
	require.ErrorIs(t, validateProductParentLifecycle(previous, &next), datastore.ErrProjectionNotReady)
	next.Spec = previous.Spec
	later := now.Add(time.Second)
	previous.DeletionTimestamp = &now
	next.DeletionTimestamp = &later
	require.ErrorIs(t, validateProductParentLifecycle(previous, &next), datastore.ErrConflict)
}

func TestProductParentIntentPreimageIsFrozen(t *testing.T) {
	head := &datastore.ProductVariantRelationHead{Intent: []byte("original")}
	ctx := withProductParentRelationPreimage(context.Background(), head)
	head.Intent[0] = 'x'
	first := productParentRelationPreimage(ctx)
	require.Equal(t, "original", string(first.Intent))
	first.Intent[0] = 'x'
	require.Equal(t, "original", string(productParentRelationPreimage(ctx).Intent))
}

func TestProductParentGrantSuperseded(t *testing.T) {
	key := datastore.ProductVariantRelationKey{NamespaceUID: "namespace", ProductUID: "product"}
	frozen := &datastore.ProductVariantRelationHead{Key: key, Epoch: 5}
	intent := productMutationIntent{OperationID: "operation"}
	current := *frozen
	require.False(t, productParentGrantSuperseded(intent, frozen, &current))
	current.Epoch++
	current.Phase, current.OperationID = datastore.ProductVariantRelationUpdating, "other"
	require.True(t, productParentGrantSuperseded(intent, frozen, &current))
	current.Phase, current.OperationID = productVariantRelationParentStatus, intent.OperationID
	require.False(t, productParentGrantSuperseded(intent, frozen, &current))
	current.OperationID = "other"
	require.True(t, productParentGrantSuperseded(intent, frozen, &current))
	current.Key.NamespaceUID = "replacement"
	require.False(t, productParentGrantSuperseded(intent, frozen, &current))
}

func TestProductParentDigestIgnoresInternalMutationMarker(t *testing.T) {
	product := &datastore.Product{UID: "product", NamespaceUID: "namespace", ResourceVersion: "2"}
	want, err := productVariantParentStatusDigest(product)
	require.NoError(t, err)
	product.MutationOperationID = "in-flight"
	got, err := productVariantParentStatusDigest(product)
	require.NoError(t, err)
	require.Equal(t, want, got)
	product.NamespaceUID = "replacement"
	got, err = productVariantParentStatusDigest(product)
	require.NoError(t, err)
	require.NotEqual(t, want, got)
}

func TestProductParentIntentPayloadRoundTrip(t *testing.T) {
	namespace, err := gocql.RandomUUID()
	require.NoError(t, err)
	uid, err := gocql.RandomUUID()
	require.NoError(t, err)
	product := &datastore.Product{
		UID: uid.String(), NamespaceUID: namespace.String(), Namespace: "shop", Name: "parent",
		ResourceVersion: "1", APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
	}
	next := *product
	next.ResourceVersion = "2"
	previousRow, nextRow := toProductRow(product), toProductRow(&next)
	nextRow.MutationOperationID = "operation"
	head := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.String(), ProductUID: uid.String()},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1",
	}
	raw, err := json.Marshal(productMutationPayload{Previous: previousRow, Next: nextRow, ParentRelation: head})
	require.NoError(t, err)
	intent := productMutationIntent{
		NamespaceUID: namespace, ProductUID: uid, OperationID: "operation", Operation: "update-status",
		ExpectedResourceVersion: "1", TargetResourceVersion: "2", Payload: string(raw),
	}
	decoded, err := decodeProductIntentPayload(intent)
	require.NoError(t, err)
	require.NoError(t, validateProductParentIntentPreimage(intent, decoded.ParentRelation))
	want, err := productVariantParentStatusDigest(&next)
	require.NoError(t, err)
	got, err := productVariantParentStatusDigest(fromProductRow(decoded.Next))
	require.NoError(t, err)
	require.Equal(t, want, got)
}
