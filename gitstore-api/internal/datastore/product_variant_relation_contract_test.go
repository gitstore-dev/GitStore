// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func variantRelationFixture() (*datastore.ProductVariantRelationHead, datastore.ProductVariantRelationIntent, *datastore.ProductVariant) {
	variant, mutation := variantMutationFixture()
	head := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: "namespace-uid", ProductUID: "parent-uid"},
		Epoch: 3, Phase: datastore.ProductVariantRelationStable,
		ResourceVersion: "12", CoveragePhase: datastore.ProductVariantRelationServing,
		CoverageEpoch: "coverage-1",
	}
	variant.TranslationTargetSource.NamespaceUID = head.Key.NamespaceUID
	mutation.ParentUID, mutation.ParentEpoch, mutation.Kind = head.Key.ProductUID, 4, datastore.ProductVariantMutationAttach
	candidate := *variant
	candidate.ResourceVersion = "8"
	digest, err := datastore.ProductVariantMutationDigest(&candidate)
	if err != nil {
		panic(err)
	}
	mutation.CandidateDigest = digest
	intent := datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "12", BlockingDelta: 1}
	return head, intent, variant
}

func TestProductVariantBoundProductUIDRequiresOneValidProductOwner(t *testing.T) {
	parentUID := uuid.NewString()
	bound, err := datastore.ProductVariantBoundProductUID(json.RawMessage(`[{"kind":"Product","uid":"` + parentUID + `"}]`))
	require.NoError(t, err)
	require.Equal(t, parentUID, bound)

	unbound, err := datastore.ProductVariantBoundProductUID(json.RawMessage(`[{"kind":"Repository","uid":"` + uuid.NewString() + `"}]`))
	require.NoError(t, err)
	require.Empty(t, unbound)

	for _, owners := range []json.RawMessage{
		json.RawMessage(`[{"kind":"Product","uid":"not-a-uuid"}]`),
		json.RawMessage(`[{"kind":"Product","uid":"` + parentUID + `"},{"kind":"Product","uid":"` + uuid.NewString() + `"}]`),
		json.RawMessage(`not-json`),
	} {
		_, err := datastore.ProductVariantBoundProductUID(owners)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

func TestProductVariantRelationPendingReservationBlocksDeletion(t *testing.T) {
	head, intent, _ := variantRelationFixture()
	assert.False(t, datastore.ProductVariantRelationBlocksDeletion(head))
	require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
	assert.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
	assert.Equal(t, uint64(4), head.Epoch)
	assert.Equal(t, int64(0), head.BlockingCount, "pending intent itself is a conservative blocker")
	before := *head
	require.ErrorIs(t, datastore.ReserveProductVariantRelation(head, head.Key, 4, intent), datastore.ErrConflict)
	assert.Equal(t, before, *head)
	head, _, _ = variantRelationFixture()
	head.CoveragePhase = ""
	assert.True(t, datastore.ProductVariantRelationBlocksDeletion(head), "unknown coverage cannot prove an empty family")
}

func TestProductVariantRelationTerminatingParent(t *testing.T) {
	for _, kind := range []datastore.ProductVariantMutationKind{
		datastore.ProductVariantMutationStatus, datastore.ProductVariantMutationTerminate, datastore.ProductVariantMutationRemove,
	} {
		for _, committed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/committed=%t", kind, committed), func(t *testing.T) {
				head, intent, variant := variantRelationFixture()
				head.Phase, head.BlockingCount = datastore.ProductVariantRelationTerminating, 1
				intent.Mutation.Kind, intent.BlockingDelta = kind, 0
				variant.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"parent-uid","blockOwnerDeletion":true}]`)
				if kind == datastore.ProductVariantMutationRemove {
					intent.BlockingDelta = -1
					intent.Mutation.NextResourceVersion, intent.Mutation.CandidateDigest = "", ""
					at := time.Now()
					variant.DeletionTimestamp = &at
				}
				require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
				require.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
				require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent.Mutation, "variant-fence"))
				require.NoError(t, datastore.BindProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant))
				require.ErrorIs(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, false), datastore.ErrRepairRequired)
				if committed && kind != datastore.ProductVariantMutationRemove {
					variant.ResourceVersion = "8"
				}
				if committed && kind == datastore.ProductVariantMutationRemove {
					variant.WriteFence, variant.MutationIntent = "closed-fence", nil
					require.NoError(t, datastore.FinishProductVariantRelationRetirement(head, head.Key, 4, intent.Mutation.OperationID,
						&datastore.ProductVariantRetirementEvidence{Source: variant, Retired: true, DiscoveryClosed: true}))
					require.Zero(t, head.BlockingCount)
					require.False(t, datastore.ProductVariantRelationBlocksDeletion(head))
				} else {
					require.NoError(t, datastore.CloseProductVariantMutation(variant, intent.Mutation.Identity, variant.ResourceVersion, "variant-fence", "closed-fence", committed))
					require.NoError(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, committed))
					require.Equal(t, int64(1), head.BlockingCount)
					require.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
				}
				require.Equal(t, datastore.ProductVariantRelationTerminating, head.Phase, "child settlement must not revive its parent")
				require.Equal(t, "12", head.ResourceVersion)
				require.Empty(t, head.Intent)
				require.Empty(t, head.OperationID)
			})
		}
	}
	for _, kind := range []datastore.ProductVariantMutationKind{datastore.ProductVariantMutationUpdate, datastore.ProductVariantMutationAttach} {
		t.Run(string(kind), func(t *testing.T) {
			head, intent, _ := variantRelationFixture()
			head.Phase, head.BlockingCount = datastore.ProductVariantRelationTerminating, 1
			intent.Mutation.Kind = kind
			if kind == datastore.ProductVariantMutationUpdate {
				intent.BlockingDelta = 0
			}
			before := *head
			require.ErrorIs(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent), datastore.ErrConflict)
			require.Equal(t, before, *head)
		})
	}
}

func TestProductVariantRelationRejectsForgedParentTermination(t *testing.T) {
	head, intent, _ := variantRelationFixture()
	intent.ParentTerminating = true
	before := *head
	require.ErrorIs(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent), datastore.ErrInvalidArgument)
	require.Equal(t, before, *head)

	intent.ParentTerminating = false
	require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(head.Intent, &raw))
	raw["parentTerminating"] = json.RawMessage(`true`)
	var err error
	head.Intent, err = json.Marshal(raw)
	require.NoError(t, err)
	before = *head
	_, err = datastore.DecodeProductVariantRelationIntent(head, head.Key, 4, intent.Mutation.OperationID)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "an attachment cannot have started under a terminating parent")
	require.Equal(t, before, *head)
}

func TestProductVariantRelationAbortRequiresClosedVariantToken(t *testing.T) {
	head, intent, variant := variantRelationFixture()
	require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent.Mutation, "variant-fence"))
	require.NoError(t, datastore.BindProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant))
	pending := append(json.RawMessage(nil), head.Intent...)
	require.ErrorIs(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, false), datastore.ErrRepairRequired)
	assert.Equal(t, pending, head.Intent)
	require.NoError(t, datastore.CloseProductVariantMutation(variant, intent.Mutation.Identity, "7", "variant-fence", "closed-fence", false))
	require.NoError(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, false))
	assert.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
	assert.Empty(t, head.Intent)
	assert.Equal(t, int64(0), head.BlockingCount)
	assert.Equal(t, "7", variant.ResourceVersion)
}

func TestProductVariantRelationCommitRequiresPublishedBlockingOwner(t *testing.T) {
	head, intent, variant := variantRelationFixture()
	require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent.Mutation, "variant-fence"))
	require.NoError(t, datastore.BindProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant))
	variant.ResourceVersion = "8"
	require.NoError(t, datastore.CloseProductVariantMutation(variant, intent.Mutation.Identity, "8", "variant-fence", "closed-fence", true))
	require.ErrorIs(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, true), datastore.ErrRepairRequired)
	variant.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"parent-uid","blockOwnerDeletion":true}]`)
	variant.Body = "substituted"
	require.ErrorIs(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, true), datastore.ErrRepairRequired)
	variant.Body = ""
	require.NoError(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, true))
	assert.Equal(t, int64(1), head.BlockingCount)
	assert.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
}

func TestProductVariantRelationRejectsReplacementAndStaleEpoch(t *testing.T) {
	for _, change := range []string{"namespace", "parent", "epoch", "parent version", "negative delta"} {
		t.Run(change, func(t *testing.T) {
			head, intent, _ := variantRelationFixture()
			key, epoch := head.Key, head.Epoch
			switch change {
			case "namespace":
				key.NamespaceUID = "replacement-namespace"
			case "parent":
				key.ProductUID = "replacement-parent"
			case "epoch":
				epoch--
			case "parent version":
				intent.ParentResourceVersion = "11"
			case "negative delta":
				intent.BlockingDelta = -1
			}
			before := *head
			require.Error(t, datastore.ReserveProductVariantRelation(head, key, epoch, intent))
			assert.Equal(t, before, *head)
		})
	}
}

func TestProductVariantRelationRemovalRequiresDurableRetirement(t *testing.T) {
	for _, state := range []string{"retired", "missing", "live", "discovery open", "pending token", "same fence", "wrong namespace", "wrong version", "not terminating", "foreign finalizer", "missing owner"} {
		t.Run(state, func(t *testing.T) {
			head, intent, variant := variantRelationFixture()
			head.BlockingCount = 1
			intent.Mutation.Kind = datastore.ProductVariantMutationRemove
			intent.Mutation.NextResourceVersion, intent.Mutation.CandidateDigest = "", ""
			intent.BlockingDelta = -1
			variant.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"parent-uid","blockOwnerDeletion":true}]`)
			at := time.Now()
			variant.DeletionTimestamp = &at
			require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
			require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent.Mutation, "variant-fence"))
			require.NoError(t, datastore.BindProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant))
			variant.WriteFence, variant.MutationIntent = "closed-fence", nil
			evidence := &datastore.ProductVariantRetirementEvidence{Source: variant, Retired: true, DiscoveryClosed: true}
			switch state {
			case "missing":
				evidence = nil
			case "live":
				evidence.Retired = false
			case "discovery open":
				evidence.DiscoveryClosed = false
			case "pending token":
				variant.MutationIntent = []byte(`{}`)
			case "same fence":
				variant.WriteFence = "variant-fence"
			case "wrong namespace":
				variant.TranslationTargetSource.NamespaceUID = "replacement"
			case "wrong version":
				variant.ResourceVersion = "8"
			case "not terminating":
				variant.DeletionTimestamp = nil
			case "foreign finalizer":
				variant.Finalizers = []string{"foreign/cleanup"}
			case "missing owner":
				variant.OwnerReferences = nil
			}
			before := *head
			require.Error(t, datastore.FinishProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant, true),
				"normal source DTO never proves retirement")
			require.Equal(t, before, *head)
			err := datastore.FinishProductVariantRelationRetirement(head, head.Key, 4, intent.Mutation.OperationID, evidence)
			if state != "retired" {
				require.Error(t, err)
				require.Equal(t, before, *head)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(0), head.BlockingCount)
			require.False(t, datastore.ProductVariantRelationBlocksDeletion(head))
			require.Error(t, datastore.FinishProductVariantRelationRetirement(head, head.Key, 4, intent.Mutation.OperationID, evidence),
				"one retired UID decrements its head only once")
		})
	}
}

func TestProductVariantRelationCannotBindRepeatedAttachment(t *testing.T) {
	head, intent, variant := variantRelationFixture()
	variant.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"parent-uid","blockOwnerDeletion":true}]`)
	require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent.Mutation, "variant-fence"))
	require.ErrorIs(t, datastore.BindProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant), datastore.ErrConflict,
		"replay must not count the same binding twice")
}

func TestProductVariantRelationRejectsUnknownOrReplacementNamespaceEvidence(t *testing.T) {
	for _, namespaceUID := range []string{"", "replacement-namespace"} {
		t.Run(namespaceUID, func(t *testing.T) {
			head, intent, variant := variantRelationFixture()
			require.NoError(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent))
			require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent.Mutation, "variant-fence"))
			before := append(json.RawMessage(nil), head.Intent...)
			variant.TranslationTargetSource.NamespaceUID = namespaceUID
			require.Error(t, datastore.BindProductVariantRelation(head, head.Key, 4, intent.Mutation.OperationID, variant))
			assert.Equal(t, before, head.Intent)
		})
	}
}

func TestProductVariantRelationOversizedIntentCannotReserveHead(t *testing.T) {
	head, intent, _ := variantRelationFixture()
	intent.Mutation.Revision = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
	before := *head
	require.ErrorIs(t, datastore.ReserveProductVariantRelation(head, head.Key, 3, intent), datastore.ErrInvalidArgument)
	assert.Equal(t, before, *head)
}

func relationStoreFixture(t *testing.T) (datastore.Datastore, datastore.ProductVariantMutationStore, datastore.ProductVariantRelationStore, *datastore.ProductVariant, *datastore.Product, *datastore.ProductVariantRelationHead, datastore.ProductVariantRelationIntent) {
	t.Helper()
	store, mutations, variant, mutation := mutationStoreFixture(t)
	relations, ok := store.(datastore.ProductVariantRelationStore)
	require.True(t, ok, "memdb must persist relation coordination transactionally")
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: variant.Namespace, Name: variant.ProductRefName,
		RepositoryID: variant.RepositoryID, ResourceVersion: "12", Generation: 2,
	}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	namespace, err := store.GetNamespaceByName(t.Context(), variant.Namespace)
	require.NoError(t, err)
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head, err := relations.GetProductVariantRelationHead(t.Context(), key)
	require.NoError(t, err)
	mutation.ParentUID, mutation.ParentEpoch = parent.UID, head.Epoch+1
	intent := datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion}
	return store, mutations, relations, variant, parent, head, intent
}

func TestProductVariantRelationDeclaredFirstSKU(t *testing.T) {
	store, mutations, relations, variant, _, head, intent := relationStoreFixture(t)
	candidate := *variant
	candidate.ResourceVersion, candidate.SKU = "8", "First-SKU"
	candidate.Spec = json.RawMessage(`{"sku":"First-SKU","productRef":{"name":"not-created-yet"}}`)
	var err error
	intent.Mutation.CandidateDigest, err = datastore.ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	intent.Mutation.NewClaimKeys = []string{"sku:First-SKU"}
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
	stable, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	require.Equal(t, head.BlockingCount, stable.BlockingCount)
	owner, err := store.GetProductVariantBySKU(t.Context(), variant.Namespace, candidate.SKU)
	require.NoError(t, err)
	require.Equal(t, variant.UID, owner.UID)
	require.Equal(t, variant.OwnerReferences, owner.OwnerReferences, "first SKU does not attach an unresolved Variant")
}

func TestProductVariantTransactionalCombinationLifecycle(t *testing.T) {
	for _, initial := range []string{"empty", "unoffered", "restored"} {
		t.Run(initial, func(t *testing.T) {
			testProductVariantTransactionalCombinationLifecycle(t, initial)
		})
	}
}

func testProductVariantTransactionalCombinationLifecycle(t *testing.T, initial string) {
	store, mutations, first, _ := mutationStoreFixture(t, func(source *datastore.ProductVariant) {
		source.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		if initial != "empty" {
			source.Spec = json.RawMessage(`{"productRef":{"name":"not-created-yet"},"selectedOptions":[{"optionKey":"color","valueKey":"red"}]}`)
		}
	})
	second := *first
	second.UID, second.Name = uuid.NewString(), "other"
	require.NoError(t, store.CreateProductVariant(t.Context(), &second))
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: first.Namespace, Name: first.ProductRefName,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", RepositoryID: first.RepositoryID, ResourceVersion: "12",
		Spec: json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"},{"key":"white","title":"White"}]}}]}`)}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	namespace, err := store.GetNamespaceByName(t.Context(), first.Namespace)
	require.NoError(t, err)
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	relations := store.(datastore.ProductVariantRelationStore)
	for _, source := range []*datastore.ProductVariant{first, &second} {
		head, err := relations.GetProductVariantRelationHead(t.Context(), key)
		require.NoError(t, err)
		digest, err := datastore.ProductVariantMutationDigest(source)
		require.NoError(t, err)
		intent := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
			Identity:                datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
			ExpectedResourceVersion: "7", NextResourceVersion: "8", ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: digest}
		pending, err := relations.ReserveProductVariantRelationHead(t.Context(), key, head.Epoch,
			datastore.ProductVariantRelationIntent{Mutation: intent, ParentResourceVersion: parent.ResourceVersion, BlockingDelta: 1})
		require.NoError(t, err)
		reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent)
		require.NoError(t, err)
		candidate := *source
		candidate.ResourceVersion = "8"
		require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
		_, err = relations.FinishProductVariantRelationHead(t.Context(), key, pending.Epoch, pending.OperationID, true)
		require.NoError(t, err)
	}
	firstValue := "black"
	if initial == "restored" {
		parent, err = store.GetProduct(t.Context(), parent.UID)
		require.NoError(t, err)
		parent.ResourceVersion = "13"
		parent.Spec = json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"},{"key":"white","title":"White"},{"key":"red","title":"Red"}]}}]}`)
		require.NoError(t, store.UpdateProduct(t.Context(), parent, "12"))
		firstValue = "red"
	}
	publish := func(uid, value, previous, firstSKU string, want error, declared ...string) string {
		t.Helper()
		source, err := store.GetProductVariant(t.Context(), uid)
		require.NoError(t, err)
		head, err := relations.GetProductVariantRelationHead(t.Context(), key)
		require.NoError(t, err)
		candidate := *source
		version, err := strconv.Atoi(source.ResourceVersion)
		require.NoError(t, err)
		candidate.ResourceVersion = strconv.Itoa(version + 1)
		if firstSKU != "" {
			candidate.SKU = firstSKU
		}
		candidate.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":%q}]}`,
			candidate.SKU, parent.Name, value))
		if initial == "restored" && firstSKU == "" && previous == "" && want == nil {
			candidate.Spec = source.Spec
		}
		canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: value}})
		require.NoError(t, err)
		digest, err := datastore.ProductVariantMutationDigest(&candidate)
		require.NoError(t, err)
		intent := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
			Identity:                datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
			ExpectedResourceVersion: source.ResourceVersion, NextResourceVersion: candidate.ResourceVersion,
			ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: digest, NewClaimKeys: []string{"combination:" + canonical.Hash}}
		if previous != "" {
			intent.OldClaimKeys = []string{"combination:" + previous}
		}
		if firstSKU != "" {
			intent.NewClaimKeys = append(intent.NewClaimKeys, "sku:"+firstSKU)
		}
		if len(declared) != 0 {
			intent.NewClaimKeys[0] = "combination:" + declared[0]
		}
		pending, err := relations.ReserveProductVariantRelationHead(t.Context(), key, head.Epoch,
			datastore.ProductVariantRelationIntent{Mutation: intent, ParentResourceVersion: parent.ResourceVersion})
		require.NoError(t, err)
		reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent)
		require.NoError(t, err)
		journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
		before, err := journal.Bounds(t.Context())
		require.NoError(t, err)
		if want == nil {
			var failures [2]error
			var workers sync.WaitGroup
			start := make(chan struct{})
			for i := range failures {
				workers.Go(func() {
					<-start
					failures[i] = mutations.CommitProductVariantMutation(t.Context(), &candidate, source.ResourceVersion, reserved.WriteFence)
				})
			}
			close(start)
			workers.Wait()
			winners := 0
			for _, failure := range failures {
				if failure == nil {
					winners++
				} else {
					require.ErrorIs(t, failure, datastore.ErrConflict)
				}
			}
			require.Equal(t, 1, winners)
		} else {
			err = mutations.CommitProductVariantMutation(t.Context(), &candidate, source.ResourceVersion, reserved.WriteFence)
		}
		if want != nil {
			require.ErrorIs(t, err, want)
			unchanged, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, source.Spec, unchanged.Spec)
			require.Equal(t, source.ResourceVersion, unchanged.ResourceVersion)
			require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Identity, source.ResourceVersion, reserved.WriteFence))
		} else {
			require.NoError(t, err)
			actual, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, candidate.Spec, actual.Spec)
			require.Equal(t, source.OwnerReferences, actual.OwnerReferences)
			require.Equal(t, source.Status, actual.Status)
			require.Equal(t, candidate.SKU, actual.SKU)
			if string(source.Spec) == string(candidate.Spec) {
				require.Equal(t, source.Generation, actual.Generation)
			}
		}
		after, err := journal.Bounds(t.Context())
		require.NoError(t, err)
		if want == nil {
			require.Equal(t, before.HighWater+1, after.HighWater)
		} else {
			require.Equal(t, before.HighWater, after.HighWater)
		}
		_, err = relations.FinishProductVariantRelationHead(t.Context(), key, pending.Epoch, pending.OperationID, want == nil)
		require.NoError(t, err)
		return canonical.Hash
	}
	assigned := publish(first.UID, firstValue, "", "Assigned-SKU", nil)
	publish(second.UID, firstValue, "", "", datastore.ErrAlreadyExists)
	publish(first.UID, "white", "", "", datastore.ErrConflict)
	other, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "yellow"}})
	require.NoError(t, err)
	publish(first.UID, "white", assigned, "", datastore.ErrConflict, other.Hash)
	publish(first.UID, "white", assigned, "", nil)
	publish(second.UID, firstValue, "", "", nil)
	first, err = store.GetProductVariant(t.Context(), first.UID)
	require.NoError(t, err)
	terminating, err := store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(t.Context(), first.UID, first.ResourceVersion, "", time.Now())
	require.NoError(t, err)
	require.NoError(t, store.(datastore.ProductVariantLifecycleStore).CompleteProductVariantDeletion(t.Context(), first.UID, terminating.ResourceVersion))
	publish(second.UID, "white", assigned, "", nil)
}

func attachmentStoreFixture(t *testing.T, customize ...func(*datastore.ProductVariant)) (datastore.Datastore, datastore.ProductVariantMutationStore, datastore.ProductVariantRelationStore, *datastore.ProductVariant, *datastore.Product, *datastore.ProductVariantRelationHead, datastore.ProductVariantRelationIntent) {
	return attachmentStoreFixtureWithOptions(t, nil, customize...)
}

func attachmentStoreFixtureWithOptions(t *testing.T, options json.RawMessage, customize ...func(*datastore.ProductVariant)) (datastore.Datastore, datastore.ProductVariantMutationStore, datastore.ProductVariantRelationStore, *datastore.ProductVariant, *datastore.Product, *datastore.ProductVariantRelationHead, datastore.ProductVariantRelationIntent) {
	t.Helper()
	store, mutations, variant, mutation := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.Status = json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True"},{"type":"Ready","status":"False"}],"foreign":{"count":9007199254740993}}`)
		variant.Finalizers = []string{"foreign/cleanup"}
		variant.OwnerReferences = json.RawMessage(`[{"kind":"Repository","uid":"` + variant.RepositoryID + `","name":"catalog","blockOwnerDeletion":true,"foreign":{"count":9007199254740993}}]`)
		for _, customize := range customize {
			customize(variant)
		}
	})
	relations := store.(datastore.ProductVariantRelationStore)
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: variant.Namespace, Name: variant.ProductRefName,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		RepositoryID: variant.RepositoryID, ResourceVersion: "12", Generation: 2,
		Spec: options,
	}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	namespace, err := store.GetNamespaceByName(t.Context(), variant.Namespace)
	require.NoError(t, err)
	head, err := relations.GetProductVariantRelationHead(t.Context(), datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID})
	require.NoError(t, err)
	mutation.Kind, mutation.ParentUID, mutation.ParentEpoch = datastore.ProductVariantMutationAttach, parent.UID, head.Epoch+1
	mutation.CandidateDigest, err = datastore.ProductVariantMutationDigest(variant)
	require.NoError(t, err)
	intent := datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion, BlockingDelta: 1}
	return store, mutations, relations, variant, parent, head, intent
}

func TestProductVariantTransactionalClaimedAttachment(t *testing.T) {
	for _, mode := range []string{"declared", "omitted", "substituted", "aborted"} {
		t.Run(mode, func(t *testing.T) {
			options := json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`)
			store, mutations, relations, source, _, head, intent := attachmentStoreFixtureWithOptions(t, options, func(source *datastore.ProductVariant) {
				source.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
				source.Spec = json.RawMessage(`{"productRef":{"name":"not-created-yet"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`)
			})
			canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
			require.NoError(t, err)
			switch mode {
			case "declared", "aborted":
				intent.Mutation.NewClaimKeys = []string{"combination:" + canonical.Hash}
			case "substituted":
				other, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "white"}})
				require.NoError(t, err)
				intent.Mutation.NewClaimKeys = []string{"combination:" + other.Hash}
			}
			journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
			before, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
			require.NoError(t, err)
			reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
			require.NoError(t, err)
			candidate := *source
			candidate.ResourceVersion = "8"
			if mode == "aborted" {
				require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Mutation.Identity, "7", reserved.WriteFence))
			}
			err = mutations.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence)
			if mode != "declared" {
				if mode == "omitted" {
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				} else {
					require.ErrorIs(t, err, datastore.ErrConflict)
				}
				actual, readErr := store.GetProductVariant(t.Context(), source.UID)
				require.NoError(t, readErr)
				require.Equal(t, source.Spec, actual.Spec)
				require.Equal(t, source.OwnerReferences, actual.OwnerReferences)
				require.Equal(t, "7", actual.ResourceVersion)
				unchanged, readErr := journal.Bounds(t.Context())
				require.NoError(t, readErr)
				require.Equal(t, before.HighWater, unchanged.HighWater)
				if mode != "aborted" {
					require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Mutation.Identity, "7", reserved.WriteFence))
				}
				head, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
				require.NoError(t, err)
				intent.Mutation.OperationID, intent.Mutation.ParentEpoch = uuid.NewString(), head.Epoch+1
				intent.Mutation.NewClaimKeys = []string{"combination:" + canonical.Hash}
				pending, err = relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
				require.NoError(t, err)
				reserved, err = mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
				require.NoError(t, err)
				err = mutations.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence)
			}
			require.NoError(t, err)
			actual, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, source.Spec, actual.Spec)
			require.Equal(t, source.Body, actual.Body)
			require.Equal(t, source.Generation, actual.Generation)
			require.Equal(t, source.Status, actual.Status)
			bound, err := datastore.ProductVariantBoundProductUID(actual.OwnerReferences)
			require.NoError(t, err)
			require.Equal(t, head.Key.ProductUID, bound)
			head, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
			require.NoError(t, err)
			require.Equal(t, int64(1), head.BlockingCount)
			after, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			require.Equal(t, before.HighWater+1, after.HighWater)
		})
	}
}

func TestProductVariantAttachmentReservesBeforePublishingAndPreservesSource(t *testing.T) {
	store, mutations, relations, variant, parent, head, intent := attachmentStoreFixture(t)
	before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	require.True(t, datastore.ProductVariantRelationBlocksDeletion(pending))
	current, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	assert.Equal(t, variant.OwnerReferences, current.OwnerReferences, "reservation does not publish a parent binding")
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	_, err = store.(datastore.ProductLifecycleStore).MarkProductTerminating(t.Context(), parent.UID, parent.ResourceVersion, "", time.Now())
	require.ErrorIs(t, err, datastore.ErrConflict)
	candidate := *variant
	candidate.ResourceVersion = intent.Mutation.NextResourceVersion
	candidate.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"injected-parent","blockOwnerDeletion":false}]`)
	candidate.Status = json.RawMessage(`{"conditions":[{"type":"Ready","status":"True"}]}`)
	candidate.Finalizers = nil
	require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, variant.ResourceVersion, reserved.WriteFence))
	committed, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	assert.Equal(t, "8", committed.ResourceVersion)
	assert.Equal(t, variant.Generation, committed.Generation)
	assert.Equal(t, variant.Spec, committed.Spec)
	assert.Equal(t, variant.Body, committed.Body)
	assert.Equal(t, variant.Status, committed.Status, "attachment is not readiness certification")
	assert.Equal(t, variant.Finalizers, committed.Finalizers)
	var owners []json.RawMessage
	require.NoError(t, json.Unmarshal(committed.OwnerReferences, &owners))
	require.Len(t, owners, 2)
	assert.JSONEq(t, `{"kind":"Repository","uid":"`+variant.RepositoryID+`","name":"catalog","blockOwnerDeletion":true,"foreign":{"count":9007199254740993}}`, string(owners[0]))
	var owner catalog.OwnerReference
	require.NoError(t, json.Unmarshal(owners[1], &owner))
	assert.Equal(t, catalog.OwnerReference{
		APIVersion: parent.APIVersion, Kind: "Product", Name: parent.Name, UID: parent.UID,
		RepositoryID: parent.RepositoryID, BlockOwnerDeletion: true,
	}, owner)
	stable, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stable.BlockingCount)
	assert.Empty(t, stable.Intent)
	assert.True(t, datastore.ProductVariantRelationBlocksDeletion(stable))
	scope := datastore.OwnerReferenceScope{Namespace: variant.Namespace, RepositoryID: parent.RepositoryID}
	blocked, err := store.(datastore.OwnerReferenceStore).HasBlockingOwnerDependents(t.Context(), scope, parent.UID)
	require.NoError(t, err)
	assert.True(t, blocked)
	after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater+1, after.HighWater)
	require.ErrorIs(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, variant.ResourceVersion, reserved.WriteFence), datastore.ErrConflict)
	intent.Mutation.ExpectedResourceVersion, intent.Mutation.NextResourceVersion = "8", "9"
	intent.Mutation.ParentEpoch, intent.Mutation.OperationID = stable.Epoch+1, uuid.NewString()
	_, err = relations.ReserveProductVariantRelationHead(t.Context(), head.Key, stable.Epoch, intent)
	require.Error(t, err, "an attached UID cannot be counted twice")
}

func TestProductVariantAttachmentAbortFencesLatePublication(t *testing.T) {
	store, mutations, relations, variant, _, head, intent := attachmentStoreFixture(t)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Mutation.Identity, variant.ResourceVersion, reserved.WriteFence))
	stable, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
	require.NoError(t, err)
	assert.Equal(t, int64(0), stable.BlockingCount)
	candidate := *variant
	candidate.ResourceVersion = intent.Mutation.NextResourceVersion
	require.ErrorIs(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, variant.ResourceVersion, reserved.WriteFence), datastore.ErrConflict)
	current, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
	assert.Equal(t, variant.OwnerReferences, current.OwnerReferences)
}

func TestProductVariantAttachmentRejectsUnprovedAndAuthoredSubstitution(t *testing.T) {
	for _, invalid := range []string{"terminating", "nonblocking owner", "other UID owner", "parent evidence", "authored replacement", "absent parent", "claim keys"} {
		t.Run(invalid, func(t *testing.T) {
			store, _, relations, variant, _, head, intent := attachmentStoreFixture(t, func(variant *datastore.ProductVariant) {
				switch invalid {
				case "terminating":
					at := time.Now()
					variant.DeletionTimestamp = &at
				case "nonblocking owner":
					variant.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"` + uuid.NewString() + `","blockOwnerDeletion":false}]`)
				case "other UID owner":
					variant.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"` + uuid.NewString() + `","blockOwnerDeletion":true}]`)
				case "parent evidence":
					variant.Status = json.RawMessage(`{"parentEvidence":{"parentUID":"old-uid"}}`)
				}
			})
			switch invalid {
			case "authored replacement":
				substitute := *variant
				substitute.Body = "replacement authoring is not attachment"
				var err error
				intent.Mutation.CandidateDigest, err = datastore.ProductVariantMutationDigest(&substitute)
				require.NoError(t, err)
			case "absent parent":
				intent.Mutation.ParentUID = ""
			case "claim keys":
				intent.Mutation.NewClaimKeys = []string{"unimplemented-combination"}
			}
			_, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
			require.Error(t, err)
			unchanged, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
			require.NoError(t, err)
			assert.Equal(t, head, unchanged, "invalid preflight must not strand a parent intent")
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			assert.Equal(t, variant.OwnerReferences, current.OwnerReferences)
		})
	}
}

func TestProductVariantPendingHeadBlocksLegacyWritersBeforeTokenPublication(t *testing.T) {
	for _, writer := range []string{"create", "update", "delete", "versioned delete"} {
		t.Run(writer, func(t *testing.T) {
			store, _, relations, variant, _, head, intent := relationStoreFixture(t)
			_, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
			require.NoError(t, err)
			before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			switch writer {
			case "create":
				candidate := *variant
				candidate.UID, candidate.Name = uuid.NewString(), "additional"
				err = store.CreateProductVariant(t.Context(), &candidate)
			case "update":
				candidate := *variant
				candidate.ResourceVersion, candidate.Body = "8", "bypassing reservation"
				err = store.UpdateProductVariant(t.Context(), &candidate, variant.ResourceVersion)
			case "delete":
				err = store.DeleteProductVariant(t.Context(), variant.UID)
			case "versioned delete":
				err = store.DeleteProductVariantWithResourceVersion(t.Context(), variant.UID, variant.ResourceVersion)
			}
			require.ErrorIs(t, err, datastore.ErrConflict)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			assert.Equal(t, variant.Body, current.Body)
			after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestProductVariantLegacyReparentCannotEvadePendingHead(t *testing.T) {
	for _, pendingParent := range []string{"current", "destination"} {
		t.Run(pendingParent, func(t *testing.T) {
			store, _, relations, variant, parent, head, intent := relationStoreFixture(t)
			other := *parent
			other.UID, other.Name = uuid.NewString(), "destination"
			require.NoError(t, store.CreateProduct(t.Context(), &other))
			if pendingParent == "destination" {
				participant := *variant
				participant.UID, participant.Name, participant.SKU = uuid.NewString(), "destination-child", ""
				participant.ProductRefName, participant.Spec = other.Name, json.RawMessage(`{"productRef":{"name":"destination"}}`)
				participant.OwnerReferences = nil
				require.NoError(t, store.CreateProductVariant(t.Context(), &participant))
				head, err := relations.GetProductVariantRelationHead(t.Context(), datastore.ProductVariantRelationKey{
					NamespaceUID: head.Key.NamespaceUID, ProductUID: other.UID,
				})
				require.NoError(t, err)
				candidate := participant
				candidate.ResourceVersion, candidate.Body = "8", "committed"
				digest, err := datastore.ProductVariantMutationDigest(&candidate)
				require.NoError(t, err)
				intent.Mutation.Identity = datastore.ProductVariantIdentity{Namespace: participant.Namespace, Name: participant.Name, UID: participant.UID}
				intent.Mutation.ParentUID, intent.Mutation.ParentEpoch = other.UID, head.Epoch+1
				intent.Mutation.CandidateDigest = digest
				_, err = relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
				require.NoError(t, err)
			} else {
				_, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
				require.NoError(t, err)
			}
			before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			candidate := *variant
			candidate.ResourceVersion, candidate.Body = "8", "reparented"
			candidate.ProductRefName, candidate.Spec = other.Name, json.RawMessage(`{"productRef":{"name":"destination"}}`)
			candidate.SKU, candidate.OwnerReferences = "", nil
			require.ErrorIs(t, store.UpdateProductVariant(t.Context(), &candidate, variant.ResourceVersion), datastore.ErrConflict)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Equal(t, variant.ProductRefName, current.ProductRefName)
			assert.Equal(t, variant.OwnerReferences, current.OwnerReferences)
			after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestProductVariantRelationAbortBeforeTokenPublicationFencesDelayedActor(t *testing.T) {
	for _, kind := range []datastore.ProductVariantMutationKind{datastore.ProductVariantMutationUpdate, datastore.ProductVariantMutationAttach} {
		t.Run(string(kind), func(t *testing.T) {
			store, mutations, relations, variant, _, head, intent := attachmentStoreFixture(t)
			intent.Mutation.Kind = kind
			if kind == datastore.ProductVariantMutationUpdate {
				intent.BlockingDelta = 0
			}
			pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
			require.NoError(t, err)
			before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			privateBefore, err := mutations.GetProductVariantMutation(t.Context(), intent.Mutation.Identity)
			require.NoError(t, err)
			stable, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
			require.NoError(t, err)
			assert.Equal(t, datastore.ProductVariantRelationStable, stable.Phase)
			assert.Empty(t, stable.Intent)
			assert.Equal(t, int64(0), stable.BlockingCount)
			privateAfter, err := mutations.GetProductVariantMutation(t.Context(), intent.Mutation.Identity)
			require.NoError(t, err)
			assert.NotEmpty(t, privateAfter.WriteFence)
			assert.NotEqual(t, privateBefore.WriteFence, privateAfter.WriteFence)
			assert.Empty(t, privateAfter.MutationIntent)
			assert.Equal(t, variant.ResourceVersion, privateAfter.ResourceVersion)
			assert.Equal(t, variant.OwnerReferences, privateAfter.OwnerReferences)
			_, err = mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
			require.ErrorIs(t, err, datastore.ErrConflict)
			after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before.HighWater, after.HighWater, "recovery must not fabricate a public transition")
		})
	}
}

func TestProductVariantRelationUnpublishedCommitCannotBeGuessed(t *testing.T) {
	_, mutations, relations, _, _, head, intent := relationStoreFixture(t)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	_, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	current, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	assert.Equal(t, pending, current)
	variant, err := mutations.GetProductVariantMutation(t.Context(), intent.Mutation.Identity)
	require.NoError(t, err)
	assert.Empty(t, variant.WriteFence)
	assert.Empty(t, variant.MutationIntent)
}

func TestProductVariantPrepublicationRecoverySerializesWithDelayedBegin(t *testing.T) {
	_, mutations, relations, _, _, head, intent := relationStoreFixture(t)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	start := make(chan struct{})
	type result struct {
		operation string
		err       error
	}
	results := make(chan result, 2)
	var wait sync.WaitGroup
	wait.Go(func() {
		<-start
		_, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
		results <- result{operation: "begin", err: err}
	})
	wait.Go(func() {
		<-start
		_, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
		results <- result{operation: "recover", err: err}
	})
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for result := range results {
		if result.err == nil {
			successes++
		} else if result.operation == "begin" {
			require.ErrorIs(t, result.err, datastore.ErrConflict)
		} else {
			require.ErrorIs(t, result.err, datastore.ErrRepairRequired, "a now-bound operation must not be guessed aborted")
		}
	}
	require.Equal(t, 1, successes)
}

func TestProductVariantRelationStoreSerializesReservationsAndFencesParentWriters(t *testing.T) {
	store, mutations, relations, variant, parent, head, intent := relationStoreFixture(t)
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	assert.True(t, datastore.ProductVariantRelationBlocksDeletion(head), "initialization is not coverage certification")
	var wait sync.WaitGroup
	results := make(chan error, 2)
	start := make(chan struct{})
	for _, id := range []string{"actor-a", "actor-b"} {
		wait.Go(func() {
			request := intent
			request.Mutation.OperationID = id
			<-start
			_, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, request)
			results <- err
		})
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrConflict)
		}
	}
	require.Equal(t, 1, successes)
	pending, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	intent.Mutation.OperationID = pending.OperationID
	parentUpdate := *parent
	parentUpdate.ResourceVersion, parentUpdate.Body = "13", "unfenced parent"
	assert.ErrorIs(t, store.UpdateProduct(t.Context(), &parentUpdate, "12"), datastore.ErrConflict)
	_, err = store.UpdateProductStatus(t.Context(), parent.Namespace, parent.Name, datastore.ProductStatusPatch{ResourceVersion: "12"})
	assert.ErrorIs(t, err, datastore.ErrConflict)
	_, err = store.(datastore.ProductLifecycleStore).MarkProductTerminating(t.Context(), parent.UID, "12", datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
	assert.ErrorIs(t, err, datastore.ErrConflict)
	assert.ErrorIs(t, store.DeleteProductWithResourceVersion(t.Context(), parent.UID, "12"), datastore.ErrConflict)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	_, err = relations.BindProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID)
	require.NoError(t, err)
	current, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	assert.Equal(t, "7", current.ResourceVersion)
	require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Mutation.Identity, "7", reserved.WriteFence))
	_, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
	require.NoError(t, err)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater, after.HighWater, "all fencing and rejected writes are private")
}

func TestProductVariantRelationStoreCommitAndAbortNeedCurrentAuthority(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(map[bool]string{false: "abort", true: "commit"}[committed], func(t *testing.T) {
			store, mutations, relations, variant, parent, head, intent := relationStoreFixture(t)
			pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
			require.NoError(t, err)
			reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
			require.NoError(t, err)
			_, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, committed)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			candidate := *variant
			candidate.ResourceVersion, candidate.Body = "8", "committed"
			if committed {
				require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
			} else {
				require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Mutation.Identity, "7", reserved.WriteFence))
			}
			assert.ErrorIs(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
			_, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, !committed)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			closed, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, committed)
			require.NoError(t, err)
			assert.Empty(t, closed.Intent)
			assert.Equal(t, int64(0), closed.BlockingCount, "an update does not invent attachment")
			parentUpdate := *parent
			parentUpdate.ResourceVersion, parentUpdate.Body = "13", "coordinated parent"
			require.NoError(t, store.UpdateProduct(t.Context(), &parentUpdate, "12"))
			newHead, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
			require.NoError(t, err)
			assert.Equal(t, closed.Epoch+1, newHead.Epoch)
			assert.Equal(t, "13", newHead.ResourceVersion)
			_, err = relations.ReserveProductVariantRelationHead(t.Context(), head.Key, closed.Epoch, intent)
			require.ErrorIs(t, err, datastore.ErrConflict)
		})
	}
}

func TestProductVariantRelationStoreRejectsReplacementScopeAndWrongParent(t *testing.T) {
	store, _, relations, variant, parent, head, intent := relationStoreFixture(t)
	replacement := head.Key
	replacement.NamespaceUID = uuid.NewString()
	_, err := relations.GetProductVariantRelationHead(t.Context(), replacement)
	require.ErrorIs(t, err, datastore.ErrConflict)
	absent := head.Key
	absent.ProductUID = uuid.NewString()
	_, err = relations.GetProductVariantRelationHead(t.Context(), absent)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	other := *parent
	other.UID, other.Name = uuid.NewString(), "another-parent"
	require.NoError(t, store.CreateProduct(t.Context(), &other))
	otherKey := head.Key
	otherKey.ProductUID = other.UID
	otherHead, err := relations.GetProductVariantRelationHead(t.Context(), otherKey)
	require.NoError(t, err)
	intent.Mutation.ParentUID, intent.Mutation.ParentEpoch = other.UID, otherHead.Epoch+1
	_, err = relations.ReserveProductVariantRelationHead(t.Context(), otherKey, otherHead.Epoch, intent)
	require.ErrorIs(t, err, datastore.ErrConflict)
	current, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
}

func TestProductVariantRelationStoreCannotBindMismatchedSourceIndex(t *testing.T) {
	store, mutations, variant, mutation := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.Spec = json.RawMessage(`{"productRef":{"name":"different-authored-parent"}}`)
	})
	_, err := mutations.BeginProductVariantMutation(t.Context(), mutation)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	current, err := mutations.GetProductVariantMutation(t.Context(), mutation.Identity)
	require.NoError(t, err)
	assert.Empty(t, current.MutationIntent)
	parent := &datastore.Product{
		UID: uuid.NewString(), Name: variant.ProductRefName, Namespace: variant.Namespace,
		RepositoryID: variant.RepositoryID, ResourceVersion: "12",
	}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	namespace, err := store.GetNamespaceByName(t.Context(), variant.Namespace)
	require.NoError(t, err)
	relations := store.(datastore.ProductVariantRelationStore)
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head, err := relations.GetProductVariantRelationHead(t.Context(), key)
	require.NoError(t, err)
	mutation.ParentUID, mutation.ParentEpoch = parent.UID, head.Epoch+1
	_, err = relations.ReserveProductVariantRelationHead(t.Context(), key, head.Epoch, datastore.ProductVariantRelationIntent{
		Mutation: mutation, ParentResourceVersion: parent.ResourceVersion,
	})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	currentHead, err := relations.GetProductVariantRelationHead(t.Context(), key)
	require.NoError(t, err)
	assert.Equal(t, head, currentHead, "invalid source cannot strand a relation reservation")
}
