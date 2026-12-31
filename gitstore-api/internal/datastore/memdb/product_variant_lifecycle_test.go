// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package memdb

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func variantRelationStorageFixture(t *testing.T, customize ...func(*datastore.ProductVariant)) (*memdbDatastore, *datastore.ProductVariant, *datastore.Product, *datastore.ProductVariantRelationHead) {
	t.Helper()
	store, source := newTranslationSourceFixture(t)
	repository := &datastore.Repository{UID: uuid.NewString(), Namespace: source.Namespace, Name: "catalog"}
	require.NoError(t, store.CreateRepository(t.Context(), repository))
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: source.Namespace, Name: "blue",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		RepositoryID: repository.UID, ResourceVersion: "1", Generation: 1,
		CreationTimestamp: time.Now().UTC(), ProductRefName: "parent",
		Spec: json.RawMessage(`{"title":"Blue","productRef":{"name":"parent"}}`),
	}
	for _, customize := range customize {
		customize(variant)
	}
	require.NoError(t, store.CreateProductVariant(t.Context(), variant))
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: source.Namespace, Name: "parent",
		APIVersion: variant.APIVersion, Kind: "Product", RepositoryID: repository.UID, ResourceVersion: "1",
	}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	head, err := store.GetProductVariantRelationHead(t.Context(),
		datastore.ProductVariantRelationKey{NamespaceUID: source.NamespaceID, ProductUID: parent.UID})
	require.NoError(t, err)
	return store, variant, parent, head
}

func assignedVariantCombinationFixture(t *testing.T) (*memdbDatastore, *datastore.ProductVariant, *datastore.Product, *datastore.ProductVariantRelationHead, string) {
	t.Helper()
	store, variant, parent, head := variantRelationStorageFixture(t, func(source *datastore.ProductVariant) {
		source.Spec = json.RawMessage(`{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`)
	})
	parent.Spec = json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"},{"key":"white","title":"White"}]}}]}`)
	parent.ResourceVersion = "2"
	require.NoError(t, store.UpdateProduct(t.Context(), parent, "1"))
	head, err := store.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	digest, err := datastore.ProductVariantMutationDigest(variant)
	require.NoError(t, err)
	mutation := datastore.ProductVariantMutationIntent{
		OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
		Identity:                datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
		ExpectedResourceVersion: "1", NextResourceVersion: "2", CandidateDigest: digest,
		ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, NewClaimKeys: []string{"combination:" + canonical.Hash},
	}
	pending, err := store.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch,
		datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion, BlockingDelta: 1})
	require.NoError(t, err)
	reserved, err := store.BeginProductVariantMutation(t.Context(), mutation)
	require.NoError(t, err)
	candidate := *variant
	candidate.ResourceVersion = "2"
	require.NoError(t, store.CommitProductVariantMutation(t.Context(), &candidate, "1", reserved.WriteFence))
	head, err = store.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	variant, err = store.GetProductVariantMutation(t.Context(), mutation.Identity)
	require.NoError(t, err)
	return store, variant, parent, head, canonical.Hash
}

func TestVariantTerminatingParentProofRequiresSupportedHeaders(t *testing.T) {
	for _, field := range []string{"supported", "source kind", "source API version", "parent kind", "parent API version"} {
		t.Run(field, func(t *testing.T) {
			store, source, parent, _, _ := assignedVariantCombinationFixture(t)
			txn := store.db.Txn(true)
			defer txn.Abort()
			raw, err := txn.First("product", "id", parent.UID)
			require.NoError(t, err)
			require.NotNil(t, raw)
			stored := *raw.(*datastore.Product)
			parent = &stored
			at := time.Now()
			parent.DeletionTimestamp = &at
			switch field {
			case "source kind":
				source.Kind = ""
			case "source API version":
				source.APIVersion = "unsupported"
			case "parent kind":
				parent.Kind = "unsupported"
			case "parent API version":
				parent.APIVersion = ""
			}
			require.NoError(t, txn.Insert("product_variant", source))
			require.NoError(t, txn.Insert("product", parent))
			txn.Commit()
			request := datastore.ProductVariantParentReadRequest{
				Identity:        datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
				ResourceVersion: source.ResourceVersion, Generation: source.Generation,
				SpecDigest: sha256.Sum256(source.Spec), StatusDigest: sha256.Sum256(source.Status),
				ParentName: parent.Name, ParentUID: parent.UID,
			}
			before := *source
			result, err := store.ReadProductVariantParentStatus(t.Context(), request)
			if field == "supported" {
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantParentReadResult{Terminating: true}, result)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.Equal(t, datastore.ProductVariantParentReadResult{}, result)
			}
			results, err := store.ReadProductVariantParentPageStatus(t.Context(), []datastore.ProductVariantParentReadRequest{request})
			require.NoError(t, err)
			require.Len(t, results, 1)
			if field == "supported" {
				require.Equal(t, datastore.ProductVariantParentReadResult{Terminating: true}, results[0])
			} else {
				require.Equal(t, datastore.ProductVariantParentReadResult{}, results[0])
			}
			after, err := store.GetProductVariantMutation(t.Context(), request.Identity)
			require.NoError(t, err)
			require.Equal(t, before, *after, "read masking must retain unsupported source headers")
		})
	}
}

func TestVariantParentStatusPreservesUncertainBindingAndClaimAuthority(t *testing.T) {
	for _, state := range []string{"valid", "unknown assignment", "wrong assignment birth", "missing claim", "foreign claim owner", "corrupt claim bytes", "pending head", "stale parent", "terminating parent", "zero blocking count"} {
		t.Run(state, func(t *testing.T) {
			store, variant, parent, head, hash := assignedVariantCombinationFixture(t)
			txn := store.db.Txn(true)
			assignment, err := variantCombinationState(txn, variant)
			require.NoError(t, err)
			claim, err := variantCombinationClaim(txn, head.Key, hash)
			require.NoError(t, err)
			switch state {
			case "unknown assignment":
				require.NoError(t, txn.Delete("product_variant_assignment", assignment))
			case "wrong assignment birth":
				other := *assignment
				other.CreationTimestamp = other.CreationTimestamp.Add(time.Second)
				require.NoError(t, txn.Insert("product_variant_assignment", &other))
			case "missing claim":
				require.NoError(t, txn.Delete("product_variant_combination", claim))
			case "foreign claim owner", "corrupt claim bytes":
				other := *claim
				if state == "foreign claim owner" {
					other.VariantUID = uuid.NewString()
				} else {
					other.CanonicalBytes = []byte("corrupt")
				}
				require.NoError(t, txn.Insert("product_variant_combination", &other))
			case "pending head":
				head.Phase, head.OperationID = datastore.ProductVariantRelationUpdating, uuid.NewString()
				require.NoError(t, insertVariantRelationHead(txn, head))
			case "stale parent", "terminating parent":
				raw, err := txn.First("product", "id", parent.UID)
				require.NoError(t, err)
				other := *raw.(*datastore.Product)
				if state == "stale parent" {
					other.ResourceVersion = "3"
				} else {
					now := time.Now()
					other.DeletionTimestamp = &now
				}
				require.NoError(t, txn.Insert("product", &other))
			case "zero blocking count":
				head.BlockingCount = 0
				require.NoError(t, insertVariantRelationHead(txn, head))
			}
			txn.Commit()
			before, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			patch := datastore.ProductVariantStatusPatch{
				ResourceVersion: variant.ResourceVersion,
				Parent:          &datastore.ProductVariantParentObservation{Name: parent.Name, UID: parent.UID, ResourceVersion: parent.ResourceVersion},
				Conditions: []catalog.Condition{
					{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: variant.Generation},
					{Type: catalog.ConditionOptionsAccepted, Status: catalog.ConditionTrue, ObservedGeneration: variant.Generation},
					{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, ObservedGeneration: variant.Generation},
				},
			}
			updated, err := store.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
			after, readErr := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, readErr)
			if state == "valid" {
				require.NoError(t, err)
				var status catalog.ProductVariantStatus
				require.NoError(t, json.Unmarshal(updated.Status, &status))
				require.Equal(t, hash, status.Resolved.SelectedOptionsHash)
				require.Equal(t, before.HighWater+1, after.HighWater)
				return
			}
			require.Error(t, err)
			require.Nil(t, updated)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			require.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			require.Equal(t, variant.Status, current.Status)
			require.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestVariantCombinationReplacementPreservesUncertainAuthority(t *testing.T) {
	for _, state := range []string{"unknown assignment", "wrong assignment birth", "missing old claim", "foreign old owner", "corrupt old bytes"} {
		t.Run(state, func(t *testing.T) {
			store, variant, parent, head, oldHash := assignedVariantCombinationFixture(t)
			txn := store.db.Txn(true)
			assignment, err := variantCombinationState(txn, variant)
			require.NoError(t, err)
			old, err := variantCombinationClaim(txn, head.Key, oldHash)
			require.NoError(t, err)
			switch state {
			case "unknown assignment":
				require.NoError(t, txn.Delete("product_variant_assignment", assignment))
			case "wrong assignment birth":
				other := *assignment
				other.CreationTimestamp = other.CreationTimestamp.Add(time.Second)
				require.NoError(t, txn.Insert("product_variant_assignment", &other))
			case "missing old claim":
				require.NoError(t, txn.Delete("product_variant_combination", old))
			case "foreign old owner", "corrupt old bytes":
				other := *old
				if state == "foreign old owner" {
					other.VariantUID = uuid.NewString()
				} else {
					other.CanonicalBytes = []byte("corrupt")
				}
				require.NoError(t, txn.Insert("product_variant_combination", &other))
			}
			txn.Commit()
			candidate := *variant
			candidate.ResourceVersion = "3"
			candidate.Spec = json.RawMessage(`{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"white"}]}`)
			canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "white"}})
			require.NoError(t, err)
			digest, err := datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
				Identity:                datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
				ExpectedResourceVersion: "2", NextResourceVersion: "3", CandidateDigest: digest,
				ParentUID: parent.UID, ParentEpoch: head.Epoch + 1,
				OldClaimKeys: []string{"combination:" + oldHash}, NewClaimKeys: []string{"combination:" + canonical.Hash},
			}
			pending, err := store.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch,
				datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion})
			require.NoError(t, err)
			reserved, err := store.BeginProductVariantMutation(t.Context(), mutation)
			require.NoError(t, err)
			before, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			expected := datastore.ErrConflict
			switch state {
			case "unknown assignment", "missing old claim":
				expected = datastore.ErrProjectionNotReady
			case "wrong assignment birth":
				expected = datastore.ErrRepairRequired
			}
			require.ErrorIs(t, store.CommitProductVariantMutation(t.Context(), &candidate, "2", reserved.WriteFence), expected)
			actual, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			require.Equal(t, variant.Spec, actual.Spec)
			require.Equal(t, "2", actual.ResourceVersion)
			txn = store.db.Txn(false)
			newClaim, err := variantCombinationClaim(txn, head.Key, canonical.Hash)
			require.NoError(t, err)
			require.Nil(t, newClaim)
			afterOld, err := variantCombinationClaim(txn, head.Key, oldHash)
			require.NoError(t, err)
			if state == "missing old claim" {
				require.Nil(t, afterOld)
			} else {
				require.NotNil(t, afterOld)
				if state == "foreign old owner" {
					require.NotEqual(t, variant.UID, afterOld.VariantUID)
				}
			}
			txn.Abort()
			require.NoError(t, store.AbortProductVariantMutation(t.Context(), mutation.Identity, "2", reserved.WriteFence))
			_, err = store.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
			require.NoError(t, err)
			after, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			require.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestVariantCombinationRemovalPreservesUncertainAuthority(t *testing.T) {
	for _, state := range []string{"unknown assignment", "foreign owner", "corrupt bytes"} {
		t.Run(state, func(t *testing.T) {
			store, variant, _, head, hash := assignedVariantCombinationFixture(t)
			terminating, err := store.MarkProductVariantTerminating(t.Context(), variant.UID, "2", "", time.Now())
			require.NoError(t, err)
			txn := store.db.Txn(true)
			assignment, err := variantCombinationState(txn, variant)
			require.NoError(t, err)
			claim, err := variantCombinationClaim(txn, head.Key, hash)
			require.NoError(t, err)
			if state == "unknown assignment" {
				require.NoError(t, txn.Delete("product_variant_assignment", assignment))
			} else {
				other := *claim
				if state == "foreign owner" {
					other.VariantUID = uuid.NewString()
				} else {
					other.CanonicalBytes = []byte("corrupt")
				}
				require.NoError(t, txn.Insert("product_variant_combination", &other))
			}
			txn.Commit()
			before, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			expected := datastore.ErrRepairRequired
			if state == "unknown assignment" {
				expected = datastore.ErrProjectionNotReady
			}
			require.ErrorIs(t, store.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion), expected)
			actual, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			require.Equal(t, terminating.Spec, actual.Spec)
			require.Equal(t, terminating.ResourceVersion, actual.ResourceVersion)
			after, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			require.Equal(t, before.HighWater, after.HighWater)
			txn = store.db.Txn(true)
			retained, err := variantCombinationClaim(txn, head.Key, hash)
			require.NoError(t, err)
			require.NotNil(t, retained)
			require.NoError(t, txn.Insert("product_variant_assignment", assignment))
			require.NoError(t, txn.Insert("product_variant_combination", claim))
			txn.Commit()
			require.NoError(t, store.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion))
		})
	}
}

func TestPrepublicationVariantHeadRecoveryPreservesUncertainAuthority(t *testing.T) {
	for _, state := range []string{"matching token", "competing operation", "changed version", "unknown namespace", "replacement namespace", "missing authority"} {
		t.Run(state, func(t *testing.T) {
			store, variant, parent, head := variantRelationStorageFixture(t)
			key := head.Key
			candidate := *variant
			candidate.ResourceVersion, candidate.Body = "2", "intended update"
			digest, err := datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			identity := datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID}
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Identity: identity, Kind: datastore.ProductVariantMutationUpdate,
				ExpectedResourceVersion: "1", NextResourceVersion: "2",
				ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: digest,
			}
			_, err = store.ReserveProductVariantRelationHead(t.Context(), key, head.Epoch,
				datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion})
			require.NoError(t, err)
			reserved, err := store.BeginProductVariantMutation(t.Context(), mutation)
			require.NoError(t, err)
			pending, err := store.GetProductVariantRelationHead(t.Context(), key)
			require.NoError(t, err)
			intent, err := datastore.DecodeProductVariantRelationIntent(pending, key, pending.Epoch, pending.OperationID)
			require.NoError(t, err)
			intent.VariantWriteFence, intent.WasBlocking = "", false
			pending.Intent, err = json.Marshal(intent)
			require.NoError(t, err)
			private, err := store.GetProductVariantMutation(t.Context(), identity)
			require.NoError(t, err)
			expectedError := datastore.ErrConflict
			switch state {
			case "competing operation":
				competing := mutation
				competing.OperationID = uuid.NewString()
				private.MutationIntent, err = json.Marshal(competing)
				require.NoError(t, err)
			case "changed version":
				private.ResourceVersion, private.WriteFence, private.MutationIntent = "2", uuid.NewString(), nil
				expectedError = datastore.ErrRepairRequired
			case "unknown namespace":
				private.TranslationTargetSource.NamespaceUID = ""
				expectedError = datastore.ErrRepairRequired
			case "replacement namespace":
				private.TranslationTargetSource.NamespaceUID = uuid.NewString()
			case "missing authority":
				expectedError = datastore.ErrNotFound
			}
			txn := store.db.Txn(true)
			require.NoError(t, insertVariantRelationHead(txn, pending))
			if state == "missing authority" {
				require.NoError(t, txn.Delete("product_variant", private))
			} else {
				require.NoError(t, txn.Insert("product_variant", private))
			}
			txn.Commit()
			before, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			recovered, err := store.FinishProductVariantRelationHead(t.Context(), key, pending.Epoch, pending.OperationID, false)
			if state == "matching token" {
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantRelationStable, recovered.Phase)
				require.Empty(t, recovered.Intent)
				closed, err := store.GetProductVariantMutation(t.Context(), identity)
				require.NoError(t, err)
				require.NotEqual(t, reserved.WriteFence, closed.WriteFence)
				require.Empty(t, closed.MutationIntent)
				require.Equal(t, variant.ResourceVersion, closed.ResourceVersion)
			} else {
				require.ErrorIs(t, err, expectedError)
				require.Nil(t, recovered)
				retained, err := store.GetProductVariantRelationHead(t.Context(), key)
				require.NoError(t, err)
				require.Equal(t, pending, retained)
				retainedVariant, err := store.GetProductVariantMutation(t.Context(), identity)
				if state == "missing authority" {
					require.ErrorIs(t, err, datastore.ErrNotFound)
					require.Nil(t, retainedVariant)
				} else {
					require.NoError(t, err)
					require.Equal(t, private, retainedVariant)
				}
			}

			after, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			require.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestLegacyVariantWritesInvalidateServingCoverage(t *testing.T) {
	for _, writer := range []string{"create", "update", "update during verification", "delete", "versioned delete", "duplicate create", "cancelled create"} {
		t.Run(writer, func(t *testing.T) {
			store, variant, _, head := variantRelationStorageFixture(t)
			head.CoveragePhase, head.CoverageEpoch = datastore.ProductVariantRelationServing, uuid.NewString()
			if writer == "update during verification" {
				head.CoveragePhase = "VERIFYING"
			}
			txn := store.db.Txn(true)
			require.NoError(t, insertVariantRelationHead(txn, head))
			txn.Commit()
			before, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			candidate := *variant
			switch writer {
			case "create", "duplicate create", "cancelled create":
				candidate.UID = uuid.NewString()
				if writer != "duplicate create" {
					candidate.Name = "green"
				}
				ctx := t.Context()
				if writer == "cancelled create" {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				}
				err = store.CreateProductVariant(ctx, &candidate)
			case "update", "update during verification":
				candidate.ResourceVersion, candidate.Body = "2", "updated"
				err = store.UpdateProductVariant(t.Context(), &candidate, "1")
			case "delete":
				err = store.DeleteProductVariant(t.Context(), variant.UID)
			case "versioned delete":
				err = store.DeleteProductVariantWithResourceVersion(t.Context(), variant.UID, "1")
			}
			current, readErr := store.GetProductVariantRelationHead(t.Context(), head.Key)
			require.NoError(t, readErr)
			after, readErr := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, readErr)
			if writer == "duplicate create" || writer == "cancelled create" {
				require.Error(t, err)
				require.Equal(t, head, current)
				require.Equal(t, before.HighWater, after.HighWater)
			} else {
				require.NoError(t, err)
				require.Empty(t, current.CoveragePhase)
				require.Empty(t, current.CoverageEpoch)
				require.Equal(t, head.Epoch+1, current.Epoch)
				require.Equal(t, head.ResourceVersion, current.ResourceVersion)
				require.True(t, datastore.ProductVariantRelationBlocksDeletion(current), "uncoordinated source changes cannot retain absence certification")
				require.Equal(t, before.HighWater+1, after.HighWater, "coverage invalidation adds no public event")
			}
		})
	}
}

func TestBoundVariantRetirementValidatesCurrentParentAuthority(t *testing.T) {
	for _, state := range []string{"terminating parent", "pending head", "pending completion", "zero blocking count", "stale parent", "replacement parent"} {
		t.Run(state, func(t *testing.T) {
			store, variant, parent, head := variantRelationStorageFixture(t)
			digest, err := datastore.ProductVariantMutationDigest(variant)
			require.NoError(t, err)
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(),
				Identity:    datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
				Kind:        datastore.ProductVariantMutationAttach, ExpectedResourceVersion: "1", NextResourceVersion: "2",
				ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: digest,
			}
			pending, err := store.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch,
				datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion, BlockingDelta: 1})
			require.NoError(t, err)
			reserved, err := store.BeginProductVariantMutation(t.Context(), mutation)
			require.NoError(t, err)
			candidate := *variant
			candidate.ResourceVersion = "2"
			require.NoError(t, store.CommitProductVariantMutation(t.Context(), &candidate, "1", reserved.WriteFence))
			stable, err := store.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
			require.NoError(t, err)
			expectedVersion := "2"
			if state == "pending completion" {
				terminating, err := store.MarkProductVariantTerminating(t.Context(), variant.UID, expectedVersion, "", time.Now())
				require.NoError(t, err)
				expectedVersion = terminating.ResourceVersion
				stable, err = store.GetProductVariantRelationHead(t.Context(), head.Key)
				require.NoError(t, err)
			}
			txn := store.db.Txn(true)
			raw, err := txn.First("product", "id", parent.UID)
			require.NoError(t, err)
			currentParent := *raw.(*datastore.Product)
			expectedError := datastore.ErrConflict
			switch state {
			case "terminating parent":
				now := time.Now().UTC()
				currentParent.DeletionTimestamp = &now
				currentParent.ResourceVersion, stable.ResourceVersion = "2", "2"
				stable.Phase = datastore.ProductVariantRelationTerminating
			case "pending head", "pending completion":
				stable.Phase, stable.OperationID = datastore.ProductVariantRelationUpdating, uuid.NewString()
			case "zero blocking count":
				stable.BlockingCount = 0
				expectedError = datastore.ErrRepairRequired
			case "stale parent":
				currentParent.ResourceVersion = "2"
			case "replacement parent":
				require.NoError(t, txn.Delete("product", &currentParent))
				currentParent.UID = uuid.NewString()
				expectedError = datastore.ErrNotFound
			}
			require.NoError(t, txn.Insert("product", &currentParent))
			require.NoError(t, insertVariantRelationHead(txn, stable))
			txn.Commit()
			before, err := store.ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			var terminating *datastore.ProductVariant
			if state == "pending completion" {
				err = store.CompleteProductVariantDeletion(t.Context(), variant.UID, expectedVersion)
			} else {
				terminating, err = store.MarkProductVariantTerminating(t.Context(), variant.UID, expectedVersion, "", time.Now())
			}
			if state == "terminating parent" {
				require.NoError(t, err)
				require.NoError(t, store.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion))
				removedHead, err := store.GetProductVariantRelationHead(t.Context(), stable.Key)
				require.NoError(t, err)
				require.Zero(t, removedHead.BlockingCount)
				require.Equal(t, datastore.ProductVariantRelationTerminating, removedHead.Phase)
				require.Equal(t, "2", removedHead.ResourceVersion)
			} else {
				require.ErrorIs(t, err, expectedError)
				require.Nil(t, terminating)
				retained, err := store.GetProductVariantRelationHead(t.Context(), stable.Key)
				require.NoError(t, err)
				require.Equal(t, stable, retained)
				current, err := store.GetProductVariant(t.Context(), variant.UID)
				require.NoError(t, err)
				if state == "pending completion" {
					require.NotNil(t, current.DeletionTimestamp)
				} else {
					require.Nil(t, current.DeletionTimestamp)
				}
				require.Equal(t, expectedVersion, current.ResourceVersion)
				after, err := store.ResourceWatchJournal().Bounds(t.Context())
				require.NoError(t, err)
				require.Equal(t, before.HighWater, after.HighWater)
			}
		})
	}
}
