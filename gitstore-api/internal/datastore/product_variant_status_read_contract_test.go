// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type variantParentPageReadStore interface {
	ReadProductVariantParentPageStatus(context.Context, []datastore.ProductVariantParentReadRequest) ([]datastore.ProductVariantParentReadResult, error)
}

func attachAnotherVariantForParentPage(t *testing.T, store datastore.Datastore, source *datastore.ProductVariant, parent *datastore.Product, head *datastore.ProductVariantRelationHead) (*datastore.ProductVariant, *datastore.ProductVariantRelationHead) {
	t.Helper()
	child := *source
	child.UID, child.Name, child.ResourceVersion = uuid.NewString(), "another-variant", "1"
	child.OwnerReferences = json.RawMessage(`[{"kind":"Repository","uid":"` + child.RepositoryID + `","name":"catalog","blockOwnerDeletion":true}]`)
	require.NoError(t, store.CreateProductVariant(t.Context(), &child))
	digest, err := datastore.ProductVariantMutationDigest(&child)
	require.NoError(t, err)
	mutation := datastore.ProductVariantMutationIntent{
		OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
		Identity:                datastore.ProductVariantIdentity{Namespace: child.Namespace, Name: child.Name, UID: child.UID},
		ExpectedResourceVersion: child.ResourceVersion, NextResourceVersion: "2",
		CandidateDigest: digest, ParentUID: parent.UID, ParentEpoch: head.Epoch + 1,
	}
	relations := store.(datastore.ProductVariantRelationStore)
	mutations := store.(datastore.ProductVariantMutationStore)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch,
		datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion, BlockingDelta: 1})
	require.NoError(t, err)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), mutation)
	require.NoError(t, err)
	child.ResourceVersion = "2"
	require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &child, "1", reserved.WriteFence))
	head, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	stored, err := store.GetProductVariant(t.Context(), child.UID)
	require.NoError(t, err)
	return stored, head
}

func variantParentReadRequest(source *datastore.ProductVariant, parent *datastore.Product) datastore.ProductVariantParentReadRequest {
	return datastore.ProductVariantParentReadRequest{
		Identity:        datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
		ResourceVersion: source.ResourceVersion, Generation: source.Generation,
		SpecDigest: sha256.Sum256(source.Spec), StatusDigest: sha256.Sum256(source.Status),
		ParentName: parent.Name, ParentUID: parent.UID,
	}
}

func TestProductVariantParentReadChecksCurrentSourceAndQualifiedEvidence(t *testing.T) {
	for _, mode := range []string{"current", "version", "generation", "spec", "status", "UID", "namespace", "parent UID", "parent name", "parent changed", "parent terminating"} {
		t.Run(mode, func(t *testing.T) {
			store, source, parent, head := attachedVariantStatusFixture(t, `{}`, `[]`)
			updated, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID,
				parentStatusPatch(t, source, parent, true))
			require.NoError(t, err)
			original := *updated
			request := variantParentReadRequest(updated, parent)
			switch mode {
			case "version":
				request.ResourceVersion = "stale"
			case "generation":
				request.Generation++
			case "spec":
				request.SpecDigest = sha256.Sum256([]byte(`{"different":true}`))
			case "status":
				request.StatusDigest = sha256.Sum256([]byte(`{}`))
			case "UID":
				request.Identity.UID = uuid.NewString()
			case "namespace":
				request.Identity.Namespace = "elsewhere"
			case "parent UID":
				request.ParentUID = uuid.NewString()
			case "parent name":
				request.ParentName = "replacement"
			case "parent changed":
				changed := *parent
				datastore.AdvanceProductSystemVersion(&changed)
				require.NoError(t, store.UpdateProduct(t.Context(), &changed, parent.ResourceVersion))
			case "parent terminating":
				_, err := store.(datastore.ProductLifecycleStore).MarkProductTerminating(t.Context(), parent.UID,
					parent.ResourceVersion, "", time.Now())
				require.NoError(t, err)
			}

			wrapped := datastore.NewInstrumentedDatastore(store, "memdb", zap.NewNop())
			reader, ok := wrapped.(datastore.ProductVariantParentReadStore)
			require.True(t, ok, "instrumentation dropped the parent-read boundary")
			result, err := reader.ReadProductVariantParentStatus(t.Context(), request)
			switch mode {
			case "current":
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantParentReadResult{Current: true}, result)
			case "parent terminating":
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantParentReadResult{Terminating: true}, result)
			default:
				require.Error(t, err)
				require.Equal(t, datastore.ProductVariantParentReadResult{}, result)
			}
			current, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, original, *current, "parent proof lookup rewrote the Variant")
			if mode != "parent changed" && mode != "parent terminating" {
				currentHead, err := store.(datastore.ProductVariantRelationStore).GetProductVariantRelationHead(t.Context(), head.Key)
				require.NoError(t, err)
				require.Equal(t, head, currentHead, "proof lookup acquired or advanced a relation intent")
			}
		})
	}
}

func TestProductVariantParentPageReadQualifiesEachSnapshot(t *testing.T) {
	for _, mode := range []string{"current", "parent changed", "parent terminating"} {
		t.Run(mode, func(t *testing.T) {
			store, source, parent, head := attachedVariantStatusFixture(t, `{}`, `[]`)
			another, head := attachAnotherVariantForParentPage(t, store, source, parent, head)
			updated, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID,
				parentStatusPatch(t, source, parent, true))
			require.NoError(t, err)
			another, err = store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), another.Namespace, another.Name, another.UID,
				parentStatusPatch(t, another, parent, true))
			require.NoError(t, err)
			request := variantParentReadRequest(updated, parent)
			stale := request
			stale.StatusDigest = sha256.Sum256([]byte(`{}`))
			missing := request
			missing.Identity.UID = uuid.NewString()
			switch mode {
			case "parent changed":
				changed := *parent
				datastore.AdvanceProductSystemVersion(&changed)
				require.NoError(t, store.UpdateProduct(t.Context(), &changed, parent.ResourceVersion))
			case "parent terminating":
				_, err := store.(datastore.ProductLifecycleStore).MarkProductTerminating(t.Context(), parent.UID,
					parent.ResourceVersion, "", time.Now())
				require.NoError(t, err)
			}
			wrapped := datastore.NewInstrumentedDatastore(store, "memdb", zap.NewNop())
			reader, ok := wrapped.(variantParentPageReadStore)
			require.True(t, ok, "the decorator must preserve shared page proof")
			journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
			before, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			results, err := reader.ReadProductVariantParentPageStatus(t.Context(),
				[]datastore.ProductVariantParentReadRequest{request, stale, missing, variantParentReadRequest(another, parent)})
			require.NoError(t, err)
			expected := datastore.ProductVariantParentReadResult{}
			if mode == "current" {
				expected.Current = true
			} else if mode == "parent terminating" {
				expected.Terminating = true
			}
			require.Equal(t, []datastore.ProductVariantParentReadResult{expected, {}, {}, expected}, results)
			current, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, updated, current, "page proof must not rewrite stored status or ownership")
			after, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, after, "page proof must not publish journal transitions")
			if mode == "current" {
				currentHead, err := store.(datastore.ProductVariantRelationStore).GetProductVariantRelationHead(t.Context(), head.Key)
				require.NoError(t, err)
				require.Equal(t, head, currentHead)
			}
		})
	}
}

func TestProductVariantParentPageReadBoundsAndScope(t *testing.T) {
	store, source, parent, _ := attachedVariantStatusFixture(t, `{}`, `[]`)
	request := variantParentReadRequest(source, parent)
	reader, ok := datastore.NewInstrumentedDatastore(store, "memdb", zap.NewNop()).(variantParentPageReadStore)
	require.True(t, ok)
	for _, field := range []string{"size", "namespace", "parent UID", "parent name"} {
		t.Run(field, func(t *testing.T) {
			requests := []datastore.ProductVariantParentReadRequest{request, request}
			switch field {
			case "size":
				requests = make([]datastore.ProductVariantParentReadRequest, 251)
				for index := range requests {
					requests[index] = request
				}
			case "namespace":
				requests[1].Identity.Namespace = "another-namespace"
			case "parent UID":
				requests[1].ParentUID = uuid.NewString()
			case "parent name":
				requests[1].ParentName = "another-parent"
			}
			result, err := reader.ReadProductVariantParentPageStatus(t.Context(), requests)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.Empty(t, result)
		})
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := reader.ReadProductVariantParentPageStatus(canceled, []datastore.ProductVariantParentReadRequest{request})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, result)
	opaque := struct{ datastore.Datastore }{store}
	unsupported := datastore.NewInstrumentedDatastore(opaque, "test", zap.NewNop()).(variantParentPageReadStore)
	result, err = unsupported.ReadProductVariantParentPageStatus(t.Context(), []datastore.ProductVariantParentReadRequest{request})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Empty(t, result, "missing shared proof must not fall back to per-item or unqualified evidence")
}
