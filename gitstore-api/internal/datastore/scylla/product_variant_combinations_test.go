// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeBoundCreateFrozenPermissions(t *testing.T) {
	for _, commit := range []bool{false, true} {
		t.Run(fmt.Sprintf("committed=%t", commit), func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "bound-create-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			if commit {
				require.Eventually(t, func() bool {
					ready, err := scylla.AdvanceProductVariantProjectionGenerationForTest(t.Context(), first)
					return err == nil && ready
				}, 45*time.Second, 200*time.Millisecond)
			}
			created := time.Now().UTC().Truncate(time.Millisecond)
			parent := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "7",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1, CreationTimestamp: created,
				Spec: json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`),
			}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			coverage := uuid.NewString()
			require.NoError(t, session.Query(`INSERT INTO product_variant_relation_heads_by_product
		(namespace_uid,product_uid,epoch,phase,blocking_count,resource_version,coverage_epoch,coverage_phase)
		VALUES (?,?,2,'STABLE',0,'7',?,'SERVING')`, mustTranslationUUID(t, namespace.UID),
				mustTranslationUUID(t, parent.UID), coverage).Exec())
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			head, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
			require.NoError(t, err)
			variant := newProductVariant(namespace.Name, "bound", "sku-bound", parent.Name)
			variant.Generation, variant.ResourceVersion = 7, "42"
			variant.Spec = json.RawMessage(`{"sku":"sku-bound","productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`)
			variant.OwnerReferences = json.RawMessage(`[{"uid":"` + parent.UID + `","kind":"Product","name":"parent","apiVersion":"catalog.gitstore.dev/v1beta1","blockOwnerDeletion":true}]`)
			ops := first.(datastore.ProductVariantNamespaceStore)
			owner, err := ops.ReserveProductVariantNamespaceOperation(t.Context(), datastore.ProductVariantNamespaceRequest{
				Identity:          datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
				CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
				OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationCreate,
			})
			require.NoError(t, err)
			owner, err = first.(datastore.ProductVariantNamespaceInitialClaimsStore).FreezeProductVariantNamespaceInitialClaims(t.Context(), *owner, variant)
			require.NoError(t, err)
			relations := first.(datastore.ProductVariantNamespaceRelationStore)
			require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=? WHERE namespace=?
		AND creation_timestamp=? AND uid=?`, created, parent.Namespace, parent.CreationTimestamp,
				mustTranslationUUID(t, parent.UID)).Exec())
			_, err = relations.FreezeProductVariantNamespaceRelation(t.Context(), *owner, head)
			require.ErrorIs(t, err, datastore.ErrConflict)
			require.NoError(t, session.Query(`DELETE deletion_timestamp FROM products_by_key WHERE namespace=?
		AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
				mustTranslationUUID(t, parent.UID)).Exec())
			replacement := uuid.NewString()
			require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
				mustTranslationUUID(t, replacement), parent.Namespace, parent.Name).Exec())
			_, err = relations.FreezeProductVariantNamespaceRelation(t.Context(), *owner, head)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
				mustTranslationUUID(t, parent.UID), parent.Namespace, parent.Name).Exec())
			owner, err = relations.FreezeProductVariantNamespaceRelation(t.Context(), *owner, head)
			require.NoError(t, err)
			combinations := first.(datastore.ProductVariantNamespaceCombinationClaimStore)
			combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
			require.NoError(t, err)
			retained := datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: namespace.UID, ProductUID: parent.UID, Hash: combination.Hash, CanonicalBytes: combination.Bytes,
				VariantUID: uuid.NewString(), CreationTimestamp: created, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			_, err = second.(datastore.ProductVariantCombinationClaimClosureStore).CloseProductVariantUnstartedCombinationClaim(t.Context(), retained)
			require.NoError(t, err)
			require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
				mustTranslationUUID(t, replacement), parent.Namespace, parent.Name).Exec())
			_, err = combinations.FreezeProductVariantNamespaceCombinationClaim(t.Context(), *owner)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
				mustTranslationUUID(t, parent.UID), parent.Namespace, parent.Name).Exec())
			owner, err = combinations.FreezeProductVariantNamespaceCombinationClaim(t.Context(), *owner)
			require.NoError(t, err)
			require.Equal(t, parent.UID, owner.RelationPermission.Key.ProductUID)
			require.Equal(t, parent.UID, owner.CombinationClaimPermission.ProductUID)
			require.Equal(t, variant.UID, owner.CombinationClaimPermission.VariantUID)
			require.Equal(t, &retained, owner.CombinationClaimBefore)
			digest, err := datastore.ProductVariantMutationDigest(owner.InitialCreate.Candidate)
			require.NoError(t, err)
			intent := datastore.ProductVariantMutationIntent{
				OperationID: owner.OperationID, Kind: datastore.ProductVariantMutationCreate,
				Identity: owner.Source.Identity, NextResourceVersion: variant.ResourceVersion, CandidateDigest: digest,
				ParentUID: parent.UID, ParentEpoch: head.Epoch + 1,
				NewClaimKeys: []string{"combination:" + combination.Hash},
			}
			owner, err = first.(datastore.ProductVariantNamespaceMutationStore).FreezeProductVariantNamespaceMutation(t.Context(), *owner, intent)
			require.NoError(t, err)
			saved, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
			require.NoError(t, err)
			require.Equal(t, owner, saved)
			_, err = ops.AdvanceProductVariantNamespaceOperation(t.Context(), *owner)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "bound handoff requires all frozen permissions")
			owner, err = first.(datastore.ProductVariantNamespaceSourceClockStore).FreezeProductVariantNamespaceSourceClock(t.Context(), *owner)
			require.NoError(t, err)
			owner, err = first.(datastore.ProductVariantNamespaceTargetStore).FreezeProductVariantNamespaceTarget(t.Context(), *owner)
			require.NoError(t, err)
			contentDigest, err := translation.TargetContentDigestStringSpec(t.Context(), variant.APIVersion, variant.Kind, string(variant.Spec), variant.Body)
			require.NoError(t, err)
			owner, err = first.(datastore.ProductVariantNamespaceTargetWriteStore).FreezeProductVariantNamespaceTargetWrite(t.Context(), *owner,
				datastore.TranslationTargetWriteIntent{ID: owner.OperationID, NextUID: variant.UID,
					SourceDigest: contentDigest, CreationTimestamp: variant.CreationTimestamp})
			require.NoError(t, err)
			owner, err = ops.AdvanceProductVariantNamespaceOperation(t.Context(), *owner)
			require.NoError(t, err)
			relationIntent := datastore.ProductVariantRelationIntent{Mutation: intent, ParentResourceVersion: head.ResourceVersion, BlockingDelta: 1}
			require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=? WHERE namespace=?
		AND creation_timestamp=? AND uid=?`, created, parent.Namespace, parent.CreationTimestamp,
				mustTranslationUUID(t, parent.UID)).Exec())
			_, err = relations.ReserveProductVariantNamespaceRelation(t.Context(), *owner, relationIntent)
			require.ErrorIs(t, err, datastore.ErrConflict)
			require.NoError(t, session.Query(`DELETE deletion_timestamp FROM products_by_key WHERE namespace=?
		AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
				mustTranslationUUID(t, parent.UID)).Exec())
			delayed, err := scylla.PrepareProductVariantNamespaceRelationForTest(t.Context(), first, *owner, relationIntent)
			require.NoError(t, err)
			started, err := relations.ReserveProductVariantNamespaceRelation(t.Context(), *owner, relationIntent)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationUpdating, started.Phase)
			require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
				mustTranslationUUID(t, replacement), parent.Namespace, parent.Name).Exec())
			require.ErrorIs(t, combinations.ReserveProductVariantNamespaceCombinationClaim(t.Context(), *owner), datastore.ErrRepairRequired)
			require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
				mustTranslationUUID(t, parent.UID), parent.Namespace, parent.Name).Exec())
			delayedCombination, err := scylla.PrepareProductVariantNamespaceCombinationForTest(t.Context(), first, *owner)
			require.NoError(t, err)
			require.NoError(t, combinations.ReserveProductVariantNamespaceCombinationClaim(t.Context(), *owner))
			if commit {
				require.NoError(t, first.(datastore.ProductVariantNamespaceInitialClaimsStore).ReserveProductVariantNamespaceInitialClaims(t.Context(), *owner))
				require.NoError(t, first.(datastore.ProductVariantNamespaceSourceClockStore).ReserveProductVariantNamespaceSourceClock(t.Context(), *owner))
				_, err = first.(datastore.ProductVariantNamespaceTargetWriteStore).ReserveProductVariantNamespaceTarget(t.Context(), *owner)
				require.NoError(t, err)
				require.NoError(t, first.(datastore.ProductVariantNamespaceInitialSourceStore).PublishProductVariantNamespaceInitialSource(t.Context(), *owner))
				restore := scylla.FailMutationAfterForTest(second, "close-owned-variant-initial-source")
				err = second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				restore()
				require.ErrorContains(t, err, "injected failure")
				require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=? WHERE namespace=?
					AND creation_timestamp=? AND uid=?`, created, parent.Namespace, parent.CreationTimestamp,
					mustTranslationUUID(t, parent.UID)).Exec())
				err = second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.NoError(t, session.Query(`DELETE deletion_timestamp FROM products_by_key WHERE namespace=?
					AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
					mustTranslationUUID(t, parent.UID)).Exec())
				require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
					mustTranslationUUID(t, replacement), parent.Namespace, parent.Name).Exec())
				err = second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
					mustTranslationUUID(t, parent.UID), parent.Namespace, parent.Name).Exec())
				require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, uuid.NewString(),
					mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
				err = second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				require.ErrorIs(t, err, datastore.ErrConflict)
				recovering, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantNamespaceRecovering, recovering.Phase)
				require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, owner.CombinationClaimPermission.WriteFence,
					mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
				restore = scylla.FailMutationAfterForTest(second, "settle-owned-variant-initial-relation")
				err = second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				restore()
				require.ErrorContains(t, err, "injected failure")
			}
			require.NoError(t, second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
				t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
			_, err = delayed()
			require.ErrorIs(t, err, datastore.ErrConflict)
			if commit {
				require.NoError(t, delayedCombination())
			} else {
				require.ErrorIs(t, delayedCombination(), datastore.ErrConflict)
			}
			closedHead, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
			require.NoError(t, err)
			require.Equal(t, head.Epoch+2, closedHead.Epoch)
			if commit {
				require.Equal(t, head.BlockingCount+1, closedHead.BlockingCount)
				var hash string
				require.NoError(t, session.Query(`SELECT combination_hash FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					variant.Namespace, variant.CreationTimestamp, mustTranslationUUID(t, variant.UID)).Scan(&hash))
				require.Equal(t, combination.Hash, hash)
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET deletion_timestamp=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, created, variant.Namespace,
					variant.CreationTimestamp, mustTranslationUUID(t, variant.UID)).Exec())
				removal, err := ops.ReserveProductVariantNamespaceOperation(t.Context(), datastore.ProductVariantNamespaceRequest{
					Identity:          datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
					CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
					OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationRemove,
				})
				require.NoError(t, err)
				removal, err = relations.FreezeProductVariantNamespaceRelation(t.Context(), *removal, closedHead)
				require.NoError(t, err)
				before := *removal
				retirements := first.(datastore.ProductVariantNamespaceRetirementStore)
				removal, err = retirements.FreezeProductVariantNamespaceRetirement(t.Context(), before)
				require.NoError(t, err)
				require.Equal(t, variant.UID, removal.Retirement.Source.UID)
				require.Equal(t, variant.Name, removal.Retirement.Name.Value)
				require.Equal(t, variant.SKU, removal.Retirement.SKU.Value)
				require.Equal(t, combination.Hash, removal.Retirement.Combination.Hash)
				retried, err := retirements.FreezeProductVariantNamespaceRetirement(t.Context(), before)
				require.NoError(t, err)
				require.Equal(t, removal, retried)
				removeIntent := datastore.ProductVariantMutationIntent{
					OperationID: removal.OperationID, Kind: datastore.ProductVariantMutationRemove,
					Identity: removal.Source.Identity, ExpectedResourceVersion: variant.ResourceVersion,
					ParentUID: parent.UID, ParentEpoch: closedHead.Epoch + 1,
				}
				removal, err = first.(datastore.ProductVariantNamespaceMutationStore).FreezeProductVariantNamespaceMutation(t.Context(), *removal, removeIntent)
				require.NoError(t, err)
				removal, err = first.(datastore.ProductVariantNamespaceSourceClockStore).FreezeProductVariantNamespaceSourceClock(t.Context(), *removal)
				require.NoError(t, err)
				removal, err = first.(datastore.ProductVariantNamespaceTargetStore).FreezeProductVariantNamespaceTarget(t.Context(), *removal)
				require.NoError(t, err)
				removal, err = first.(datastore.ProductVariantNamespaceTargetWriteStore).FreezeProductVariantNamespaceTargetWrite(t.Context(), *removal,
					datastore.TranslationTargetWriteIntent{ID: removal.OperationID, PreviousUID: variant.UID,
						ExpectedResourceVersion: variant.ResourceVersion, CreationTimestamp: variant.CreationTimestamp, Deleting: true})
				require.NoError(t, err)
				removal, err = ops.AdvanceProductVariantNamespaceOperation(t.Context(), *removal)
				require.NoError(t, err)
				removeRelation := datastore.ProductVariantRelationIntent{Mutation: removeIntent,
					ParentResourceVersion: closedHead.ResourceVersion, BlockingDelta: -1}
				delayedRemoveRelation, err := scylla.PrepareProductVariantNamespaceRelationForTest(t.Context(), first, *removal, removeRelation)
				require.NoError(t, err)
				_, err = relations.ReserveProductVariantNamespaceRelation(t.Context(), *removal, removeRelation)
				require.NoError(t, err)
				lateRemoveSource, err := scylla.SnapshotProductVariantNamespaceSourceReservationForTest(t.Context(), first, *removal, removeIntent)
				require.NoError(t, err)
				_, err = ops.ReserveProductVariantNamespaceSource(t.Context(), *removal, removeIntent)
				require.NoError(t, err)
				require.NoError(t, retirements.BindProductVariantNamespaceRetirementRelation(t.Context(), *removal))
				require.NoError(t, first.(datastore.ProductVariantNamespaceSourceClockStore).ReserveProductVariantNamespaceSourceClock(t.Context(), *removal))
				_, err = first.(datastore.ProductVariantNamespaceTargetWriteStore).ReserveProductVariantNamespaceTarget(t.Context(), *removal)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
					mustTranslationUUID(t, replacement), parent.Namespace, parent.Name).Exec())
				require.ErrorIs(t, retirements.PublishProductVariantNamespaceRetirement(t.Context(), *removal), datastore.ErrRepairRequired)
				require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
					mustTranslationUUID(t, parent.UID), parent.Namespace, parent.Name).Exec())
				require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=? WHERE namespace=?
					AND creation_timestamp=? AND uid=?`, created, parent.Namespace, parent.CreationTimestamp,
					mustTranslationUUID(t, parent.UID)).Exec())
				require.NoError(t, retirements.BindProductVariantNamespaceRetirementRelation(t.Context(), *removal))
				require.NoError(t, session.Query(`DELETE deletion_timestamp FROM products_by_key WHERE namespace=?
					AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
					mustTranslationUUID(t, parent.UID)).Exec())
				require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET write_fence=? WHERE namespace=? AND name=?`,
					uuid.NewString(), namespace.UID, variant.Name).Exec())
				require.ErrorIs(t, retirements.PublishProductVariantNamespaceRetirement(t.Context(), *removal), datastore.ErrConflict)
				require.NoError(t, session.Query(`UPDATE product_variant_names_by_key SET write_fence=? WHERE namespace=? AND name=?`,
					removal.Retirement.Name.WriteFence, namespace.UID, variant.Name).Exec())
				restore := scylla.FailMutationBeforeForTest(first, "publish-owned-variant-retirement")
				err = retirements.PublishProductVariantNamespaceRetirement(t.Context(), *removal)
				restore()
				require.ErrorContains(t, err, "injected failure")
				var retired bool
				require.NoError(t, session.Query(`SELECT translation_retired FROM product_variants_by_key
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, variant.Namespace, variant.CreationTimestamp,
					mustTranslationUUID(t, variant.UID)).Scan(&retired))
				require.False(t, retired)
				restore = scylla.FailMutationAfterForTest(first, "publish-owned-variant-retirement")
				err = retirements.PublishProductVariantNamespaceRetirement(t.Context(), *removal)
				restore()
				require.ErrorContains(t, err, "injected failure")
				require.NoError(t, retirements.PublishProductVariantNamespaceRetirement(t.Context(), *removal))
				require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, uuid.NewString(),
					mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
				require.Eventually(t, func() bool {
					err = second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
						t.Context(), namespace.UID, removal.Epoch, removal.OperationID)
					if err != nil && !errors.Is(err, datastore.ErrProjectionNotReady) && !errors.Is(err, datastore.ErrConflict) {
						t.Fatalf("tampered retirement recovery: %v", err)
					}
					return errors.Is(err, datastore.ErrConflict)
				}, 30*time.Second, 200*time.Millisecond)
				require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, removal.Retirement.Combination.WriteFence,
					mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
				var recoveryErr error
				require.Eventually(t, func() bool {
					recoveryErr = second.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(
						t.Context(), namespace.UID, removal.Epoch, removal.OperationID)
					if recoveryErr != nil && !errors.Is(recoveryErr, datastore.ErrProjectionNotReady) {
						t.Fatalf("retirement recovery: %v", recoveryErr)
					}
					return recoveryErr == nil
				}, 30*time.Second, 200*time.Millisecond)
				_, err = lateRemoveSource()
				require.Error(t, err)
				_, err = delayedRemoveRelation()
				require.ErrorIs(t, err, datastore.ErrConflict)
				finalHead, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
				require.NoError(t, err)
				require.Equal(t, head.BlockingCount, finalHead.BlockingCount)
			} else {
				require.Equal(t, head.BlockingCount, closedHead.BlockingCount)
			}
		})
	}
}

func TestProductVariantNativeNamespaceCombinationPermission(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	type permissionStore interface {
		FreezeProductVariantNamespaceCombinationClaim(context.Context, datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantNamespaceOperation, error)
	}
	permissionsA, supported := first.(permissionStore)
	require.True(t, supported, "complete attachment claim permission must be frozen before handoff")
	permissionsB := second.(permissionStore)
	ownersA, ownersB := first.(datastore.ProductVariantNamespaceStore), second.(datastore.ProductVariantNamespaceStore)
	for _, state := range []string{"prepare recovery", "frozen mutation prepare recovery", "started claim", "foreign claim", "retained slot",
		"retained changed slot", "retained missing slot",
		"retained slot acknowledgement lost",
		"grant and retry", "grant absent abort", "grant retained abort", "grant unbound head", "grant foreign slot",
		"grant retained and retry", "grant after source abort", "grant retained changed slot",
		"grant close interrupted", "grant close acknowledgement lost", "grant close race",
		"grant legacy slot", "grant capture close race", "grant settled receipt changed",
		"grant coordinating abort", "grant retained coordinating abort",
		"grant coordinating abort unstarted", "grant retained coordinating abort unstarted",
		"grant coordinating abort interrupted", "grant coordinating abort acknowledgement lost",
		"grant coordinating abort actors", "grant coordinating abort foreign claim", "grant coordinating abort source changed",
		"grant coordinating abort all unstarted",
		"freeze handoff race", "source changed", "head changed", "partial selections", "unknown nested", "changed nested nonce"} {
		t.Run(state, func(t *testing.T) {
			retainedSlot := strings.HasPrefix(state, "retained ") || strings.HasPrefix(state, "grant retained ")
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "combination-owner-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			created := time.Now().UTC().Truncate(time.Millisecond)
			parent := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "7",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1, CreationTimestamp: created,
				Spec: json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`),
			}
			if state == "partial selections" {
				parent.Spec = json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}},{"key":"size","inline":{"title":"Size","dataType":"Choice","values":[{"key":"small","title":"Small"}]}}]}`)
			}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			identity := datastore.ProductVariantIdentity{Namespace: namespace.Name, Name: "variant", UID: uuid.NewString()}
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,api_version,kind,resource_version,generation,
				product_ref_name,spec,combination_hash,translation_source_identity)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace.Name, mustTranslationUUID(t, namespace.UID), created,
				mustTranslationUUID(t, identity.UID), identity.Name, "catalog.gitstore.dev/v1beta1", "ProductVariant", "7", int64(1),
				parent.Name, `{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`, "",
				fmt.Sprintf(`{"NamespaceUID":%q,"WriteToken":"source-token"}`, namespace.UID)).Exec())
			require.NoError(t, session.Query(`INSERT INTO product_variant_relation_heads_by_product
				(namespace_uid,product_uid,epoch,phase,blocking_count,resource_version,coverage_epoch,coverage_phase)
				VALUES (?,?,2,'STABLE',0,'7',?,'SERVING')`, mustTranslationUUID(t, namespace.UID),
				mustTranslationUUID(t, parent.UID), uuid.NewString()).Exec())
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			head, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
			require.NoError(t, err)
			owner, err := ownersA.ReserveProductVariantNamespaceOperation(t.Context(), datastore.ProductVariantNamespaceRequest{
				Identity: identity, CreationTimestamp: created, ResourceVersion: "7",
				OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
			})
			require.NoError(t, err)
			owner, err = first.(datastore.ProductVariantNamespaceRelationStore).FreezeProductVariantNamespaceRelation(t.Context(), *owner, head)
			require.NoError(t, err)
			combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
			require.NoError(t, err)
			if state == "source changed" {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version='8'
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace.Name, created, mustTranslationUUID(t, identity.UID)).Exec())
			}
			if state == "head changed" {
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET epoch=3
					WHERE namespace_uid=? AND product_uid=?`, mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID)).Exec())
			}
			permission := datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: namespace.UID, ProductUID: parent.UID, Hash: combination.Hash, CanonicalBytes: combination.Bytes,
				VariantUID: identity.UID, CreationTimestamp: created, OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence,
			}
			retained := permission
			if retainedSlot {
				retained.VariantUID, retained.OperationID, retained.WriteFence = uuid.NewString(), uuid.NewString(), uuid.NewString()
				_, err := second.(datastore.ProductVariantCombinationClaimClosureStore).CloseProductVariantUnstartedCombinationClaim(t.Context(), retained)
				require.NoError(t, err)
			}
			if state == "freeze handoff race" {
				start := make(chan struct{})
				var freezeErr, handoffErr error
				var workers sync.WaitGroup
				workers.Go(func() {
					<-start
					_, freezeErr = permissionsA.FreezeProductVariantNamespaceCombinationClaim(t.Context(), *owner)
				})
				workers.Go(func() { <-start; _, handoffErr = ownersB.AdvanceProductVariantNamespaceOperation(t.Context(), *owner) })
				close(start)
				workers.Wait()
				require.NotEqual(t, freezeErr == nil, handoffErr == nil, "handoff cannot omit concurrently frozen permission")
				if freezeErr != nil {
					require.ErrorIs(t, freezeErr, datastore.ErrConflict)
				} else {
					require.ErrorIs(t, handoffErr, datastore.ErrConflict)
				}
				return
			}
			frozen, err := permissionsA.FreezeProductVariantNamespaceCombinationClaim(t.Context(), *owner)
			switch state {
			case "source changed", "head changed":
				require.ErrorIs(t, err, datastore.ErrConflict)
				return
			case "partial selections":
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				return
			}
			require.NoError(t, err)
			retry, err := permissionsB.FreezeProductVariantNamespaceCombinationClaim(t.Context(), *owner)
			require.NoError(t, err)
			require.Equal(t, frozen, retry)
			var raw string
			require.NoError(t, session.Query("SELECT owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?",
				mustTranslationUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&raw))
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &record))
			require.Equal(t, float64(11), record["version"])
			saved := record["operation"].(map[string]any)["combinationClaimPermission"].(map[string]any)
			expected, err := json.Marshal(permission)
			require.NoError(t, err)
			actual, err := json.Marshal(saved)
			require.NoError(t, err)
			require.JSONEq(t, string(expected), string(actual))
			if retainedSlot {
				before, err := json.Marshal(record["operation"].(map[string]any)["combinationClaimBefore"])
				require.NoError(t, err)
				expected, err := json.Marshal(retained)
				require.NoError(t, err)
				require.JSONEq(t, string(expected), string(before), "reuse must freeze the exact retained closed before-image")
				if state == "retained changed slot" || state == "retained missing slot" {
					if state == "retained missing slot" {
						require.NoError(t, session.Query(`DELETE FROM product_variant_combinations_by_key
							WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
							mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
					} else {
						require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
							WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, uuid.NewString(),
							mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
					}
					retry, err := permissionsB.FreezeProductVariantNamespaceCombinationClaim(t.Context(), *owner)
					require.NoError(t, err)
					require.Equal(t, frozen, retry, "a known retry must not adopt a newer before-image")
					err = ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
					if state == "retained missing slot" {
						require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					} else {
						require.ErrorIs(t, err, datastore.ErrConflict)
					}
					var pending int64
					require.NoError(t, session.Query("SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
						mustTranslationUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&pending))
					require.Equal(t, int64(1), pending)
					return
				}
			}
			if state == "frozen mutation prepare recovery" {
				intent := datastore.ProductVariantMutationIntent{
					OperationID: owner.OperationID, Kind: owner.Kind, Identity: identity,
					ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: strings.Repeat("a", 64),
					ParentUID: parent.UID, ParentEpoch: head.Epoch + 1,
				}
				mutations := first.(datastore.ProductVariantNamespaceMutationStore)
				_, err := mutations.FreezeProductVariantNamespaceMutation(t.Context(), *frozen, intent)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument, "the saved combination key cannot be omitted")
				intent.NewClaimKeys = []string{"combination:" + combination.Hash}
				frozen, err = mutations.FreezeProductVariantNamespaceMutation(t.Context(), *frozen, intent)
				require.NoError(t, err)
				require.Equal(t, &intent, frozen.MutationPermission)
			}
			if strings.HasPrefix(state, "grant ") {
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
					mustTranslationUUID(t, identity.UID), namespace.Name, created).Exec())
				claims, supported := second.(interface {
					ReserveProductVariantNamespaceCombinationClaim(context.Context, datastore.ProductVariantNamespaceOperation) error
					CloseProductVariantNamespaceCombinationClaim(context.Context, datastore.ProductVariantNamespaceOperation) error
				})
				require.True(t, supported, "only the frozen owned combination permission may be acquired or closed")
				intent := datastore.ProductVariantMutationIntent{
					OperationID: owner.OperationID, Kind: owner.Kind, Identity: identity,
					ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: strings.Repeat("a", 64),
					ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, NewClaimKeys: []string{"combination:" + combination.Hash},
				}
				frozen, err = first.(datastore.ProductVariantNamespaceMutationStore).FreezeProductVariantNamespaceMutation(t.Context(), *frozen, intent)
				require.NoError(t, err)
				coordinatingAbort := strings.Contains(state, "coordinating abort")
				unstartedCoordinating := coordinatingAbort && strings.HasSuffix(state, "unstarted")
				if coordinatingAbort {
					frozen, err = first.(datastore.ProductVariantNamespaceSourceClockStore).FreezeProductVariantNamespaceSourceClock(t.Context(), *frozen)
					require.NoError(t, err)
					frozen, err = first.(datastore.ProductVariantNamespaceTargetStore).FreezeProductVariantNamespaceTarget(t.Context(), *frozen)
					require.NoError(t, err)
					frozen, err = first.(datastore.ProductVariantNamespaceTargetWriteStore).FreezeProductVariantNamespaceTargetWrite(t.Context(), *frozen,
						datastore.TranslationTargetWriteIntent{ID: owner.OperationID, PreviousUID: identity.UID, NextUID: identity.UID,
							ExpectedResourceVersion: "7", SourceDigest: strings.Repeat("b", 64), CreationTimestamp: created, Backfilling: true})
					require.NoError(t, err)
				}
				coordinating, err := ownersA.AdvanceProductVariantNamespaceOperation(t.Context(), *frozen)
				require.NoError(t, err)
				relationIntent := datastore.ProductVariantRelationIntent{Mutation: intent, ParentResourceVersion: "7", BlockingDelta: 1}
				var lateHead func() (*datastore.ProductVariantRelationHead, error)
				if coordinatingAbort {
					lateHead, err = scylla.SnapshotProductVariantNamespaceRelationReservationForTest(t.Context(), first, *coordinating, relationIntent)
					require.NoError(t, err)
				}
				if strings.HasSuffix(state, "all unstarted") {
					require.NoError(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
					require.NoError(t, ownersA.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
					closed, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
					require.NoError(t, err)
					require.Equal(t, datastore.ProductVariantNamespaceClosed, closed.Phase)
					settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
					require.NoError(t, err)
					require.Equal(t, head.Epoch+1, settled.Epoch, "closing a never-granted head must fence its captured grant")
					require.Equal(t, head.BlockingCount, settled.BlockingCount)
					_, err = lateHead()
					require.ErrorIs(t, err, datastore.ErrConflict)
					_, err = scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination.Hash)
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					return
				}
				_, err = first.(datastore.ProductVariantNamespaceRelationStore).ReserveProductVariantNamespaceRelation(t.Context(), *coordinating, relationIntent)
				require.NoError(t, err)
				var lateSource func() (*datastore.ProductVariant, error)
				if coordinatingAbort {
					lateSource, err = scylla.SnapshotProductVariantNamespaceSourceReservationForTest(t.Context(), first, *coordinating, intent)
					require.NoError(t, err)
				}
				_, err = ownersA.ReserveProductVariantNamespaceSource(t.Context(), *coordinating, intent)
				require.NoError(t, err)
				if state != "grant unbound head" {
					require.NoError(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), first, key, intent.ParentEpoch, intent.OperationID))
				}
				if state == "grant foreign slot" || state == "grant legacy slot" {
					claimOwner := scylla.ProductVariantClaimOwnerForTest{VariantUID: identity.UID, CreationTimestamp: created,
						OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence}
					if state == "grant foreign slot" {
						claimOwner.VariantUID = uuid.NewString()
					}
					require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination,
						claimOwner))
				}
				if state == "grant legacy slot" {
					require.ErrorIs(t, claims.ReserveProductVariantNamespaceCombinationClaim(t.Context(), *coordinating), datastore.ErrProjectionNotReady)
					require.NoError(t, first.(datastore.ProductVariantNamespaceSourceRecoveryStore).AbortProductVariantNamespaceSource(t.Context(), *coordinating))
					require.ErrorIs(t, claims.CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating), datastore.ErrProjectionNotReady)
					_, err := first.(datastore.ProductVariantNamespaceRelationRecoveryStore).CloseProductVariantNamespaceRelation(t.Context(), *coordinating)
					require.ErrorIs(t, err, datastore.ErrConflict, "legacy permission cannot authorize head settlement")
					claim, err := scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination.Hash)
					require.NoError(t, err)
					require.False(t, claim.Owner.Owned, "matching legacy ownership must not be silently adopted")
					return
				}
				if state == "grant unbound head" || state == "grant foreign slot" {
					err = claims.ReserveProductVariantNamespaceCombinationClaim(t.Context(), *coordinating)
					require.ErrorIs(t, err, datastore.ErrConflict)
					return
				}
				captured, err := scylla.SnapshotProductVariantNamespaceCombinationClaimForTest(t.Context(), second, *coordinating)
				require.NoError(t, err)
				if state == "grant retained changed slot" {
					require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
						WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, uuid.NewString(),
						mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
					require.ErrorIs(t, captured(), datastore.ErrConflict)
					require.ErrorIs(t, claims.ReserveProductVariantNamespaceCombinationClaim(t.Context(), *coordinating), datastore.ErrConflict)
					require.NoError(t, first.(datastore.ProductVariantNamespaceSourceRecoveryStore).AbortProductVariantNamespaceSource(t.Context(), *coordinating))
					require.ErrorIs(t, claims.CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating), datastore.ErrConflict)
					return
				}
				if state != "grant absent abort" && state != "grant retained abort" && state != "grant after source abort" && state != "grant capture close race" &&
					!unstartedCoordinating {
					require.NoError(t, claims.ReserveProductVariantNamespaceCombinationClaim(t.Context(), *coordinating))
					require.NoError(t, first.(datastore.ProductVariantNamespaceCombinationClaimStore).ReserveProductVariantNamespaceCombinationClaim(t.Context(), *coordinating))
					claim, err := scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination.Hash)
					require.NoError(t, err)
					require.True(t, claim.Owner.Owned)
					require.Equal(t, owner.OperationID, claim.Owner.OperationID)
					require.Equal(t, owner.ReservationWriteFence, claim.Owner.WriteFence)
				}
				source, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, namespace.Name, created, identity.UID)
				require.NoError(t, err)
				require.Equal(t, "7", source.ResourceVersion, "claim acquisition cannot publish the attachment")
				require.Empty(t, source.OwnerReferences)
				if coordinatingAbort {
					lateClock, err := scylla.SnapshotProductVariantNamespaceSourceClockForTest(t.Context(), first, *coordinating)
					require.NoError(t, err)
					var lateTarget func() (*datastore.TranslationTargetFence, error)
					var latePending func() error
					if !unstartedCoordinating {
						require.NoError(t, first.(datastore.ProductVariantNamespaceSourceClockStore).ReserveProductVariantNamespaceSourceClock(t.Context(), *coordinating))
						lateTarget, err = scylla.SnapshotProductVariantNamespaceTargetGrantForTest(t.Context(), first, *coordinating)
						require.NoError(t, err)
						_, err := first.(datastore.ProductVariantNamespaceTargetWriteStore).ReserveProductVariantNamespaceTarget(t.Context(), *coordinating)
						require.NoError(t, err)
						latePending, err = scylla.SnapshotProductVariantNamespaceTargetPendingForTest(t.Context(), first, *coordinating)
						require.NoError(t, err)
					}
					if strings.HasSuffix(state, "foreign claim") || strings.HasSuffix(state, "source changed") {
						expectedErr := datastore.ErrConflict
						if strings.HasSuffix(state, "foreign claim") {
							require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
								WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, uuid.NewString(),
								mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
						} else {
							expectedErr = datastore.ErrRepairRequired
							require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version='8'
								WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace.Name, created, mustTranslationUUID(t, identity.UID)).Exec())
						}
						require.ErrorIs(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID), expectedErr)
						if strings.HasSuffix(state, "source changed") {
							current, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, namespace.Name, created, identity.UID)
							require.NoError(t, err)
							expected := *source
							expected.ResourceVersion = "8"
							require.Equal(t, &expected, current, "an advanced unqualified source cannot enter abort or compensation")
						}
						var pending int64
						require.NoError(t, session.Query("SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
							mustTranslationUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&pending))
						require.Equal(t, int64(1), pending)
						current, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
						require.NoError(t, err)
						_, err = datastore.DecodeProductVariantRelationIntent(current, key, intent.ParentEpoch, owner.OperationID)
						require.NoError(t, err)
						return
					}
					if strings.HasSuffix(state, "interrupted") || strings.HasSuffix(state, "acknowledgement lost") {
						restore := scylla.FailMutationBeforeForTest(second, "close-owned-variant-combination")
						if strings.HasSuffix(state, "acknowledgement lost") {
							restore()
							restore = scylla.FailMutationAfterForTest(second, "close-owned-variant-combination")
						}
						err := ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
						restore()
						require.ErrorContains(t, err, "injected failure")
						current, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
						require.NoError(t, err)
						_, err = datastore.DecodeProductVariantRelationIntent(current, key, intent.ParentEpoch, owner.OperationID)
						require.NoError(t, err, "interrupted claim closure must retain the parent")
					}
					if strings.HasSuffix(state, "actors") {
						results := make(chan error, 2)
						var workers sync.WaitGroup
						for _, ownerStore := range []datastore.ProductVariantNamespaceStore{ownersA, ownersB} {
							workers.Go(func() {
								results <- ownerStore.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
							})
						}
						workers.Wait()
						for range 2 {
							err := <-results
							require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "unexpected recovery race: %v", err)
						}
					}
					require.NoError(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID),
						"complete abort recovery must fence the owned combination before releasing the parent and Namespace")
					require.NoError(t, ownersA.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
					closed, err := second.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
					require.NoError(t, err)
					require.Equal(t, datastore.ProductVariantNamespaceClosed, closed.Phase)
					_, err = scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination.Hash)
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
					require.NoError(t, err)
					require.Equal(t, head.Epoch+2, settled.Epoch)
					require.Equal(t, head.BlockingCount, settled.BlockingCount)
					require.ErrorIs(t, captured(), datastore.ErrConflict)
					_, err = lateHead()
					require.ErrorIs(t, err, datastore.ErrConflict)
					_, err = lateSource()
					require.ErrorIs(t, err, datastore.ErrConflict)
					require.ErrorIs(t, lateClock(), datastore.ErrConflict)
					if lateTarget != nil {
						_, err = lateTarget()
						require.ErrorIs(t, err, datastore.ErrConflict)
						require.ErrorIs(t, latePending(), datastore.ErrConflict)
					}
					return
				}
				require.ErrorIs(t, claims.CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating), datastore.ErrConflict)
				require.NoError(t, first.(datastore.ProductVariantNamespaceSourceRecoveryStore).AbortProductVariantNamespaceSource(t.Context(), *coordinating))
				if state == "grant and retry" || state == "grant retained and retry" {
					_, err := first.(datastore.ProductVariantNamespaceRelationRecoveryStore).CloseProductVariantNamespaceRelation(t.Context(), *coordinating)
					require.ErrorIs(t, err, datastore.ErrConflict, "the parent head must stay held until the owned combination is closed")
				}
				if state == "grant absent abort" {
					_, err := first.(datastore.ProductVariantNamespaceRelationRecoveryStore).CloseProductVariantNamespaceRelation(t.Context(), *coordinating)
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "claim absence alone cannot authorize head settlement")
				}
				if state == "grant after source abort" {
					require.NoError(t, captured(), "revoking the source alone cannot retract an admitted slot write")
				}
				if state == "grant capture close race" {
					start, results := make(chan struct{}), make(chan error, 2)
					var workers sync.WaitGroup
					workers.Go(func() { <-start; results <- captured() })
					workers.Go(func() {
						<-start
						results <- first.(datastore.ProductVariantNamespaceCombinationClaimRecoveryStore).CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating)
					})
					close(start)
					workers.Wait()
					for range 2 {
						err := <-results
						require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "unexpected grant/closure race: %v", err)
					}
				}
				if strings.HasPrefix(state, "grant close ") && state != "grant close race" {
					restore := scylla.FailMutationBeforeForTest(second, "close-owned-variant-combination")
					if state == "grant close acknowledgement lost" {
						restore()
						restore = scylla.FailMutationAfterForTest(second, "close-owned-variant-combination")
					}
					err := claims.CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating)
					restore()
					require.ErrorContains(t, err, "injected failure")
					_, err = scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination.Hash)
					if state == "grant close interrupted" {
						require.NoError(t, err)
					} else {
						require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					}
				}
				if state == "grant close race" {
					results := make(chan error, 2)
					var workers sync.WaitGroup
					for _, store := range []datastore.Datastore{first, second} {
						workers.Go(func() {
							results <- store.(datastore.ProductVariantNamespaceCombinationClaimRecoveryStore).CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating)
						})
					}
					workers.Wait()
					require.NoError(t, <-results)
					require.NoError(t, <-results)
				}
				require.NoError(t, claims.CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating))
				require.NoError(t, first.(datastore.ProductVariantNamespaceCombinationClaimRecoveryStore).CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating))
				require.ErrorIs(t, captured(), datastore.ErrConflict, "a captured grant must not reopen an acknowledged closed permission")
				_, err = scylla.ReadProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination.Hash)
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				require.ErrorIs(t, claims.ReserveProductVariantNamespaceCombinationClaim(t.Context(), *coordinating), datastore.ErrConflict)
				require.ErrorIs(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID), datastore.ErrProjectionNotReady)
				var pending int64
				require.NoError(t, session.Query("SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
					mustTranslationUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&pending))
				require.Equal(t, int64(1), pending, "claim closure alone cannot release Namespace ownership")
				retainedHead, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
				require.NoError(t, err)
				_, err = datastore.DecodeProductVariantRelationIntent(retainedHead, key, intent.ParentEpoch, owner.OperationID)
				require.NoError(t, err, "claim closure alone cannot settle the bound parent head")
				settled, err := first.(datastore.ProductVariantNamespaceRelationRecoveryStore).CloseProductVariantNamespaceRelation(t.Context(), *coordinating)
				require.NoError(t, err)
				require.Equal(t, head.Epoch+2, settled.Epoch)
				require.Equal(t, head.BlockingCount, settled.BlockingCount)
				retry, err := second.(datastore.ProductVariantNamespaceRelationRecoveryStore).CloseProductVariantNamespaceRelation(t.Context(), *coordinating)
				require.NoError(t, err)
				require.Equal(t, settled.Epoch, retry.Epoch)
				require.Equal(t, settled.BlockingCount, retry.BlockingCount)
				require.Equal(t, head.Phase, retry.Phase)
				require.Empty(t, retry.Intent)
				require.ErrorIs(t, captured(), datastore.ErrConflict, "settling the parent cannot reopen saved slot permission")
				if state == "grant settled receipt changed" {
					require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET write_fence=?
						WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, uuid.NewString(),
						mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Exec())
					_, err := second.(datastore.ProductVariantNamespaceRelationRecoveryStore).CloseProductVariantNamespaceRelation(t.Context(), *coordinating)
					require.ErrorIs(t, err, datastore.ErrConflict, "a stable head cannot substitute for its exact claim receipt")
				}
				return
			}
			if state == "unknown nested" || state == "changed nested nonce" {
				if state == "unknown nested" {
					saved["unknown"] = true
				} else {
					saved["WriteFence"] = uuid.NewString()
				}
				changed, err := json.Marshal(record)
				require.NoError(t, err)
				require.NoError(t, session.Query("UPDATE namespace_catalog_fences_by_uid SET owner_operation=? WHERE uid=?",
					string(changed), mustTranslationUUID(t, namespace.UID)).Exec())
				require.ErrorIs(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID), datastore.ErrRepairRequired)
				return
			}
			if state == "started claim" || state == "foreign claim" {
				claim := scylla.ProductVariantClaimOwnerForTest{VariantUID: identity.UID, CreationTimestamp: created,
					OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence}
				if state == "foreign claim" {
					claim.VariantUID = uuid.NewString()
				}
				require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), second, namespace.UID, parent.UID, combination, claim))
				require.ErrorIs(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID), datastore.ErrConflict)
				var pending int64
				require.NoError(t, session.Query("SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
					mustTranslationUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&pending))
				require.Equal(t, int64(1), pending)
				return
			}
			if strings.HasPrefix(state, "retained slot ") {
				restore := scylla.FailMutationBeforeForTest(second, "close-owned-variant-retained-combination")
				if strings.HasSuffix(state, "acknowledgement lost") {
					restore()
					restore = scylla.FailMutationAfterForTest(second, "close-owned-variant-retained-combination")
				}
				err := ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID)
				restore()
				require.Error(t, err)
				var pending int64
				require.NoError(t, session.Query("SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?",
					mustTranslationUUID(t, namespace.UID)).Consistency(gocql.Serial).Scan(&pending))
				require.Equal(t, int64(1), pending)
				var operation string
				require.NoError(t, session.Query(`SELECT operation_id FROM product_variant_combinations_by_key
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
					mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID), combination.Hash).Scan(&operation))
				expected := retained.OperationID
				if strings.HasSuffix(state, "acknowledgement lost") {
					expected = owner.OperationID
				}
				require.Equal(t, "pv-claim-closed/v1/"+expected, operation)
			}
			require.NoError(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
			require.NoError(t, ownersA.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID))
			require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespace.UID, parent.UID, combination,
				scylla.ProductVariantClaimOwnerForTest{VariantUID: identity.UID, CreationTimestamp: created,
					OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence}), datastore.ErrConflict)
			after, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
			require.NoError(t, err)
			require.Equal(t, head, after, "preparation recovery must preserve a never-granted parent head")
			savedOwner, err := first.(datastore.ProductVariantNamespaceDiscoveryStore).GetProductVariantNamespaceOperation(t.Context(), namespace.UID)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantNamespaceClosed, savedOwner.Phase)
			if state == "retained slot" {
				_, err := second.(datastore.ProductVariantCombinationClaimClosureStore).CloseProductVariantUnstartedCombinationClaim(t.Context(), retained)
				require.ErrorIs(t, err, datastore.ErrConflict, "stale closure cannot rewrite an adopted retained slot")
				next, err := ownersA.ReserveProductVariantNamespaceOperation(t.Context(), datastore.ProductVariantNamespaceRequest{
					Identity: identity, CreationTimestamp: created, ResourceVersion: "7",
					OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
				})
				require.NoError(t, err)
				next, err = first.(datastore.ProductVariantNamespaceRelationStore).FreezeProductVariantNamespaceRelation(t.Context(), *next, head)
				require.NoError(t, err)
				next, err = permissionsB.FreezeProductVariantNamespaceCombinationClaim(t.Context(), *next)
				require.NoError(t, err, "retained permission must remain reusable without physical deletion")
				require.ErrorIs(t, ownersA.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, owner.Epoch, owner.OperationID),
					datastore.ErrConflict, "stale Namespace recovery cannot replace the newer frozen before-image")
				require.NoError(t, ownersB.RecoverProductVariantNamespaceOperation(t.Context(), namespace.UID, next.Epoch, next.OperationID))
			}
		})
	}
}

func TestProductVariantNativeClaimCombinationPermissionFormats(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	for _, state := range []string{"closed descriptor", "owned descriptor", "closed encoding", "owned encoding",
		"unknown closed encoding", "raw closed encoding", "raw unknown closed encoding", "raw malformed closed encoding", "raw owned encoding"} {
		t.Run(state, func(t *testing.T) {
			namespace, product, id := uuid.New(), uuid.New(), uuid.New()
			owner := scylla.ProductVariantClaimOwnerForTest{
				VariantUID: id.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
				OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			operation := owner.OperationID
			switch {
			case state == "closed descriptor":
				owner.Closed = true
			case state == "owned descriptor":
				owner.Owned = true
			case strings.Contains(state, "unknown closed"):
				owner.OperationID = "pv-claim-closed/v2/" + operation
			case strings.Contains(state, "malformed closed"):
				owner.OperationID = "pv-claim-closed/v1/not-a-uuid"
			case strings.Contains(state, "closed encoding"):
				owner.OperationID = "pv-claim-closed/v1/" + operation
			case strings.Contains(state, "owned encoding"):
				owner.OperationID = "pv-claim-owned/v1/" + operation
			}
			if !strings.HasPrefix(state, "raw ") {
				require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first,
					namespace.String(), product.String(), combination, owner), datastore.ErrInvalidArgument)
				_, err := scylla.ReadProductVariantCombinationForTest(t.Context(), second, namespace.String(), product.String(), combination.Hash)
				require.ErrorIs(t, err, datastore.ErrNotFound)
				return
			}
			bucket := fmt.Sprintf("pv-claim-v1/%02d", crc32.ChecksumIEEE(id[:])%64)
			require.NoError(t, session.Query(`INSERT INTO product_variant_combinations_by_key
				(namespace_uid,product_uid,combination_hash,canonical_bytes,variant_uid,creation_timestamp,operation_id,write_fence,claim_bucket)
				VALUES (?,?,?,?,?,?,?,?,?)`, gocql.UUID(namespace), gocql.UUID(product), combination.Hash, combination.Bytes,
				gocql.UUID(id), owner.CreationTimestamp, owner.OperationID, owner.WriteFence, bucket).Exec())
			claim, err := scylla.ReadProductVariantCombinationForTest(t.Context(), second,
				namespace.String(), product.String(), combination.Hash)
			switch state {
			case "raw closed encoding":
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				require.Nil(t, claim)
			case "raw owned encoding":
				require.NoError(t, err)
				require.Equal(t, operation, claim.Owner.OperationID)
				require.True(t, claim.Owner.Owned)
			default:
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.Nil(t, claim)
			}
		})
	}
}

func TestProductVariantNativeClaimCombinationRetirement(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	t.Run("missing claim is not closure", func(t *testing.T) {
		owner := scylla.ProductVariantClaimOwnerForTest{
			VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
		}
		closed, err := scylla.CompareProductVariantCombinationReleaseForTest(t.Context(), first,
			uuid.NewString(), uuid.NewString(), combination.Hash, owner)
		require.False(t, closed)
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	})
	for _, state := range []string{"release", "owned release", "live source", "missing source", "missing locator", "missing UID retirement",
		"pending UID retirement", "wrong UID birth", "wrong source birth", "stale version", "foreign namespace",
		"discovery open", "pending intent", "foreign finalizer", "missing fence", "replacement owner",
		"changed operation", "changed token", "changed birth", "corrupt canonical", "legacy membership"} {
		t.Run(state, func(t *testing.T) {
			namespace, product, id := uuid.New(), uuid.New(), uuid.New()
			created := time.Now().UTC().Truncate(time.Millisecond)
			sourceCreated := created
			if state == "wrong source birth" {
				sourceCreated = created.Add(time.Millisecond)
			}
			identity := datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant-" + id.String(), UID: id.String()}
			deleting := sourceCreated.Add(time.Second)
			var bucket, intent *string
			fence := "closed-token"
			writeFence := &fence
			if state == "discovery open" {
				value := "stale-membership"
				bucket = &value
			}
			if state == "pending intent" {
				value := "{}"
				intent = &value
			}
			if state == "missing fence" {
				writeFence = nil
			}
			var finalizers []string
			if state == "foreign finalizer" {
				finalizers = []string{"foreign/finalizer"}
			}
			if state != "missing source" {
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
					(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,translation_source_identity,
					translation_retired,write_fence,deletion_timestamp,namespace_bucket,mutation_intent,finalizers)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, "shop", gocql.UUID(namespace), sourceCreated, gocql.UUID(id),
					identity.Name, "7", `{"NamespaceUID":"`+namespace.String()+`"}`, state != "live source", writeFence,
					deleting, bucket, intent, finalizers).Exec())
			}
			if state != "missing locator" {
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
					gocql.UUID(id), "shop", sourceCreated).Exec())
			}
			if state != "missing UID retirement" {
				birth := sourceCreated
				if state == "wrong UID birth" {
					birth = birth.Add(time.Millisecond)
				}
				require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid
					(kind,uid,retired,namespace,creation_timestamp) VALUES (?,?,?,?,?)`,
					"ProductVariant", gocql.UUID(id), state != "pending UID retirement", "shop", birth).Exec())
			}
			owner := scylla.ProductVariantClaimOwnerForTest{
				VariantUID: id.String(), CreationTimestamp: created, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespace.String(), product.String(), combination, owner))
			t.Cleanup(func() {
				_, err := session.Query(`DELETE FROM product_variant_combinations_by_key
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF EXISTS`,
					gocql.UUID(namespace), gocql.UUID(product), combination.Hash).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
			})
			column, changed := "", any(nil)
			switch state {
			case "owned release":
				column, changed = "operation_id", "pv-claim-owned/v1/"+owner.OperationID
			case "changed operation":
				column, changed = "operation_id", uuid.NewString()
			case "changed token":
				column, changed = "write_fence", uuid.NewString()
			case "changed birth":
				column, changed = "creation_timestamp", created.Add(time.Millisecond)
			case "corrupt canonical":
				column, changed = "canonical_bytes", []byte("wrong")
			case "legacy membership":
				column = "claim_bucket"
			}
			if column != "" {
				applied, err := session.Query(`UPDATE product_variant_combinations_by_key SET `+column+`=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF write_fence=?`,
					changed, gocql.UUID(namespace), gocql.UUID(product), combination.Hash, owner.WriteFence).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			if state == "replacement owner" {
				replacement := uuid.New()
				bucket := fmt.Sprintf("pv-claim-v1/%02d", crc32.ChecksumIEEE(replacement[:])%64)
				applied, err := session.Query(`UPDATE product_variant_combinations_by_key SET variant_uid=?,claim_bucket=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF write_fence=?`,
					gocql.UUID(replacement), bucket, gocql.UUID(namespace), gocql.UUID(product), combination.Hash, owner.WriteFence).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			scope, version := namespace.String(), "7"
			if state == "foreign namespace" {
				scope = uuid.NewString()
			}
			if state == "stale version" {
				version = "8"
			}
			var released bool
			var err error
			if state == "release" || state == "owned release" {
				var results [2]bool
				var failures [2]error
				start := make(chan struct{})
				var workers sync.WaitGroup
				for i, store := range []datastore.Datastore{first, second} {
					workers.Go(func() {
						<-start
						results[i], failures[i] = scylla.ReleaseRetiredProductVariantCombinationForTest(t.Context(), store, identity, version, scope, product.String(), combination.Hash, owner)
					})
				}
				close(start)
				workers.Wait()
				for i := range results {
					require.NoError(t, failures[i])
					require.True(t, results[i], "concurrent cleanup converges to the same absence")
				}
				released, err = results[0], failures[0]
			} else {
				released, err = scylla.ReleaseRetiredProductVariantCombinationForTest(t.Context(), second, identity, version, scope, product.String(), combination.Hash, owner)
			}
			if state == "release" || state == "owned release" {
				require.NoError(t, err)
				require.True(t, released)
				released, err = scylla.ReleaseRetiredProductVariantCombinationForTest(t.Context(), first, identity, version, scope, product.String(), combination.Hash, owner)
				require.NoError(t, err)
				require.True(t, released, "lost acknowledgement is recoverable")
				var count int
				require.NoError(t, session.Query(`SELECT count(*) FROM product_variant_combinations_by_bucket
					WHERE claim_bucket=? AND namespace_uid=? AND product_uid=? AND combination_hash=?`,
					fmt.Sprintf("pv-claim-v1/%02d", crc32.ChecksumIEEE(id[:])%64), gocql.UUID(namespace), gocql.UUID(product), combination.Hash).Scan(&count))
				require.Equal(t, 1, count, "release must retain discoverable permission closure")
				var operation string
				require.NoError(t, session.Query(`SELECT operation_id FROM product_variant_combinations_by_key
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
					gocql.UUID(namespace), gocql.UUID(product), combination.Hash).Scan(&operation))
				require.Equal(t, "pv-claim-closed/v1/"+owner.OperationID, operation)
				require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first,
					scope, product.String(), combination, owner), datastore.ErrConflict, "a delayed grant cannot recreate released authority")
				_, err := scylla.ReadProductVariantCombinationForTest(t.Context(), second, scope, product.String(), combination.Hash)
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
				replacement := scylla.ProductVariantClaimOwnerForTest{VariantUID: uuid.NewString(), CreationTimestamp: created,
					OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
				before := datastore.ProductVariantCombinationClaimEvidence{
					NamespaceUID: scope, ProductUID: product.String(), Hash: combination.Hash, CanonicalBytes: combination.Bytes,
					VariantUID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp,
					OperationID: owner.OperationID, WriteFence: owner.WriteFence,
				}
				next := before
				next.VariantUID, next.CreationTimestamp = replacement.VariantUID, replacement.CreationTimestamp
				next.OperationID, next.WriteFence = replacement.OperationID, replacement.WriteFence
				require.NoError(t, scylla.TransitionProductVariantRetainedCombinationForTest(t.Context(), first, next, before, false))
				released, err = scylla.ReleaseRetiredProductVariantCombinationForTest(t.Context(), second, identity, version, scope, product.String(), combination.Hash, owner)
				require.NoError(t, err)
				require.False(t, released, "old retirement must preserve the new winner")
				require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, scope, product.String(), combination, owner), datastore.ErrConflict)
				return
			}
			require.False(t, released)
			switch state {
			case "replacement owner", "changed operation", "changed token", "changed birth":
				require.NoError(t, err)
			case "live source", "missing source", "missing locator", "missing UID retirement", "pending UID retirement", "legacy membership":
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			case "stale version", "wrong source birth", "foreign namespace":
				require.ErrorIs(t, err, datastore.ErrConflict)
			default:
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
			var retained gocql.UUID
			require.NoError(t, session.Query(`SELECT variant_uid FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, gocql.UUID(namespace), gocql.UUID(product), combination.Hash).Scan(&retained))
		})
	}
}

func TestProductVariantNativeClaimCombinationOwnership(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	namespaceUID, parentUID := uuid.New(), uuid.New()
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	scopes := [][2]string{{namespaceUID.String(), parentUID.String()}}
	t.Cleanup(func() {
		for _, scope := range scopes {
			_, err := session.Query(`DELETE FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF EXISTS`,
				gocql.UUID(uuid.MustParse(scope[0])), gocql.UUID(uuid.MustParse(scope[1])), combination.Hash).
				Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
		}
	})
	owners := [2]scylla.ProductVariantClaimOwnerForTest{}
	for i := range owners {
		owners[i] = scylla.ProductVariantClaimOwnerForTest{
			VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
		}
	}
	var results [2]error
	var workers sync.WaitGroup
	start := make(chan struct{})
	for i, store := range []datastore.Datastore{first, second} {
		workers.Go(func() {
			<-start
			results[i] = scylla.ReserveProductVariantCombinationForTest(t.Context(), store, namespaceUID.String(), parentUID.String(), combination, owners[i])
		})
	}
	close(start)
	workers.Wait()
	winner := 0
	if results[0] != nil {
		winner = 1
	}
	require.NoError(t, results[winner])
	require.ErrorIs(t, results[1-winner], datastore.ErrConflict)
	require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), second, namespaceUID.String(), parentUID.String(), combination, owners[winner]))
	for _, field := range []string{"birth", "operation", "token"} {
		changed := owners[winner]
		switch field {
		case "birth":
			changed.CreationTimestamp = changed.CreationTimestamp.Add(time.Second)
		case "operation":
			changed.OperationID = uuid.NewString()
		case "token":
			changed.WriteFence = uuid.NewString()
		}
		require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), second,
			namespaceUID.String(), parentUID.String(), combination, changed), datastore.ErrConflict)
	}
	var held gocql.UUID
	var canonical []byte
	require.NoError(t, session.Query(`SELECT variant_uid,canonical_bytes FROM product_variant_combinations_by_key
		WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID), combination.Hash).
		Scan(&held, &canonical))
	require.Equal(t, owners[winner].VariantUID, held.String())
	require.Equal(t, combination.Bytes, canonical)
	t.Run("contradictory retained canonical bytes", func(t *testing.T) {
		require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET canonical_bytes=?
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
			[]byte("contradictory"), gocql.UUID(namespaceUID), gocql.UUID(parentUID), combination.Hash).Exec())
		require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), second,
			namespaceUID.String(), parentUID.String(), combination, owners[winner]), datastore.ErrRepairRequired)
		require.NoError(t, session.Query(`SELECT variant_uid,canonical_bytes FROM product_variant_combinations_by_key
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID), combination.Hash).
			Scan(&held, &canonical))
		require.Equal(t, owners[winner].VariantUID, held.String())
		require.Equal(t, []byte("contradictory"), canonical, "reservation cannot replace contradictory retained authority")
		require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET canonical_bytes=?
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
			combination.Bytes, gocql.UUID(namespaceUID), gocql.UUID(parentUID), combination.Hash).Exec())
	})
	replacementUID := uuid.NewString()
	scopes = append(scopes, [2]string{namespaceUID.String(), replacementUID})
	require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespaceUID.String(), replacementUID, combination, owners[1-winner]),
		"a replacement Product UID has a distinct combination namespace")
	otherNamespace := uuid.NewString()
	scopes = append(scopes, [2]string{otherNamespace, parentUID.String()})
	require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, otherNamespace, parentUID.String(), combination, owners[1-winner]))
}

// A bound create whose selections resolve to no combination binds without a
// combination claim: the Product offers options the variant does not select.
func TestProductVariantNativeBoundCreateWithoutCombinationClaim(t *testing.T) {
	first, _, session := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "bound-bare-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	require.Eventually(t, func() bool {
		ready, err := scylla.AdvanceProductVariantProjectionGenerationForTest(t.Context(), first)
		return err == nil && ready
	}, 45*time.Second, 200*time.Millisecond)
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "7",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		Spec:              json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`),
	}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	variant := newProductVariant(namespace.Name, "bare", "", parent.Name)
	variant.Generation, variant.ResourceVersion = 1, "1"
	variant.Spec = json.RawMessage(`{"productRef":{"name":"parent"}}`)
	variant.OwnerReferences = json.RawMessage(`[{"uid":"` + parent.UID + `","kind":"Product","name":"parent","apiVersion":"catalog.gitstore.dev/v1beta1","blockOwnerDeletion":true}]`)
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))

	var hash *string
	require.NoError(t, session.Query(`SELECT combination_hash FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		variant.Namespace, variant.CreationTimestamp, mustTranslationUUID(t, variant.UID)).Consistency(gocql.Serial).Scan(&hash))
	require.NotNil(t, hash)
	require.Empty(t, *hash)
	var claims int
	require.NoError(t, session.Query(`SELECT count(*) FROM product_variant_combinations_by_key WHERE namespace_uid=? AND product_uid=? ALLOW FILTERING`,
		mustTranslationUUID(t, namespace.UID), mustTranslationUUID(t, parent.UID)).Consistency(gocql.Quorum).Scan(&claims))
	require.Zero(t, claims)
	requireProductVariantNamespaceReleased(t, first, session, namespace.UID)
}

// A reservation that meets a busy Namespace catalog fence waits for the holder
// to close instead of failing the write; with no holder closing it, it still
// reports the conflict.
func TestProductVariantNativeReserveRetriesBusyFence(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "busy-fence-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	require.Eventually(t, func() bool {
		ready, err := scylla.AdvanceProductVariantProjectionGenerationForTest(t.Context(), first)
		return err == nil && ready
	}, 45*time.Second, 200*time.Millisecond)
	request := func() datastore.ProductVariantNamespaceRequest {
		variant := newProductVariant(namespace.Name, "v-"+uuid.NewString()[:8], "", "")
		return datastore.ProductVariantNamespaceRequest{
			Identity:          datastore.ProductVariantIdentity{Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID},
			CreationTimestamp: variant.CreationTimestamp, ResourceVersion: "1",
			OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationCreate,
		}
	}
	holder, err := first.(datastore.ProductVariantNamespaceStore).ReserveProductVariantNamespaceOperation(t.Context(), request())
	require.NoError(t, err)

	time.AfterFunc(150*time.Millisecond, func() {
		_ = first.(datastore.ProductVariantNamespaceStore).RecoverProductVariantNamespaceOperation(context.Background(), holder.Source.NamespaceUID, holder.Epoch, holder.OperationID)
	})
	started := time.Now()
	waiter, err := second.(datastore.ProductVariantNamespaceStore).ReserveProductVariantNamespaceOperation(t.Context(), request())
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(started), 100*time.Millisecond)
	require.Greater(t, waiter.Epoch, holder.Epoch)

	_, err = first.(datastore.ProductVariantNamespaceStore).ReserveProductVariantNamespaceOperation(t.Context(), request())
	require.ErrorIs(t, err, datastore.ErrConflict)
}

// Admission stamps UpdateTimestamp at nanosecond precision and sends empty
// label and annotation maps, while Scylla keeps milliseconds and stores empty
// maps as null; the frozen create candidate must still match the stored source.
func TestProductVariantNativeCreateWithAdmissionStamps(t *testing.T) {
	first, _, session := newIsolatedTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "submilli-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	require.Eventually(t, func() bool {
		ready, err := scylla.AdvanceProductVariantProjectionGenerationForTest(t.Context(), first)
		return err == nil && ready
	}, 45*time.Second, 200*time.Millisecond)
	variant := newProductVariant(namespace.Name, "stamped", "", "")
	variant.Generation, variant.ResourceVersion = 1, "1"
	variant.UpdateTimestamp = time.Date(2026, 12, 24, 0, 54, 34, 179622469, time.UTC)
	variant.Labels, variant.Annotations = map[string]string{}, map[string]string{}
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	requireProductVariantNamespaceReleased(t, first, session, namespace.UID)
}
