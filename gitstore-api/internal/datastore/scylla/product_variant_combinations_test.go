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
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeCombinationCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	for _, state := range []string{"reserve", "unstarted", "release", "owned release", "retained grant", "retained closure"} {
		t.Run(state, func(t *testing.T) {
			namespace, product := uuid.NewString(), uuid.NewString()
			owner := scylla.ProductVariantClaimOwnerForTest{
				VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
				OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			permission := datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: namespace, ProductUID: product, Hash: combination.Hash, CanonicalBytes: combination.Bytes,
				VariantUID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp,
				OperationID: owner.OperationID, WriteFence: owner.WriteFence,
			}
			publish := func() (bool, error) {
				err := scylla.ReserveProductVariantCombinationForTest(t.Context(), second, namespace, product, combination, owner)
				return err == nil, err
			}
			if state == "unstarted" {
				publish = func() (bool, error) {
					return scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), second, permission)
				}
			}
			if strings.Contains(state, "release") {
				require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, namespace, product, combination, owner))
				if state == "owned release" {
					require.NoError(t, session.Query(`UPDATE product_variant_combinations_by_key SET operation_id=?
						WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
						"pv-claim-owned/v1/"+owner.OperationID, mustTranslationUUID(t, namespace), mustTranslationUUID(t, product), combination.Hash).Exec())
				}
				publish = func() (bool, error) {
					return scylla.CompareProductVariantCombinationReleaseForTest(t.Context(), second, namespace, product, combination.Hash, owner)
				}
			}
			if strings.HasPrefix(state, "retained ") {
				applied, err := scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), first, permission)
				require.NoError(t, err)
				require.True(t, applied)
				before := permission
				permission.VariantUID, permission.OperationID, permission.WriteFence = uuid.NewString(), uuid.NewString(), uuid.NewString()
				publish = func() (bool, error) {
					err := scylla.TransitionProductVariantRetainedCombinationForTest(t.Context(), second, permission, before, state == "retained closure")
					return err == nil, err
				}
			}
			read := func() (*scylla.ProductVariantClaimOwnerForTest, []byte, error) {
				slot, err := scylla.ReadProductVariantCombinationSlotForTest(t.Context(), first, namespace, product, combination.Hash)
				if err != nil {
					return nil, nil, err
				}
				return &slot.Owner, slot.CanonicalBytes, nil
			}
			before, canonical, beforeErr := read()
			require.True(t, beforeErr == nil || errors.Is(beforeErr, datastore.ErrNotFound))
			requireProductVariantRetainedCASAdmission(t, first, session, publish)
			held, heldCanonical, heldErr := read()
			require.ErrorIs(t, heldErr, beforeErr)
			require.Equal(t, before, held)
			require.Equal(t, canonical, heldCanonical)
			applied, err := publish()
			require.NoError(t, err)
			require.True(t, applied)
			after, afterCanonical, err := read()
			afterErr := err
			if state == "release" {
				require.ErrorIs(t, err, datastore.ErrNotFound)
			} else {
				require.NoError(t, err)
				require.Equal(t, combination.Bytes, afterCanonical)
				require.Equal(t, permission.VariantUID, after.VariantUID)
				require.Equal(t, permission.OperationID, after.OperationID)
				require.Equal(t, permission.WriteFence, after.WriteFence)
				require.Equal(t, state == "unstarted" || state == "owned release" || state == "retained closure", after.Closed)
			}
			_, err = publish()
			require.NoError(t, err, "completed grant or closure remains retryable")
			retried, retriedCanonical, retryErr := read()
			require.ErrorIs(t, retryErr, afterErr)
			require.Equal(t, after, retried)
			require.Equal(t, afterCanonical, retriedCanonical)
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
		"retained slot interrupted", "retained slot acknowledgement lost",
		"grant and retry", "grant absent abort", "grant retained abort", "grant unbound head", "grant foreign slot",
		"grant retained and retry", "grant after source abort", "grant retained changed slot",
		"grant close interrupted", "grant close acknowledgement lost", "grant close race", "grant COPY closure",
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
				if state == "grant COPY closure" {
					before, err := scylla.ReadProductVariantCombinationSlotForTest(t.Context(), first, namespace.UID, parent.UID, combination.Hash)
					require.NoError(t, err)
					requireProductVariantRetainedCASAdmission(t, first, session, func() (bool, error) {
						err := claims.CloseProductVariantNamespaceCombinationClaim(t.Context(), *coordinating)
						return err == nil, err
					})
					held, err := scylla.ReadProductVariantCombinationSlotForTest(t.Context(), second, namespace.UID, parent.UID, combination.Hash)
					require.NoError(t, err)
					require.Equal(t, before, held, "COPY cannot close the Namespace-owned combination")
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

func TestProductVariantNativeClaimCombinationUnstartedClosure(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	for _, state := range []string{"absent", "grant first", "racing grant", "invalid canonical"} {
		t.Run(state, func(t *testing.T) {
			namespace, product, id := uuid.New(), uuid.New(), uuid.New()
			owner := scylla.ProductVariantClaimOwnerForTest{
				VariantUID: id.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
				OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			permission := datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: namespace.String(), ProductUID: product.String(),
				Hash: combination.Hash, CanonicalBytes: combination.Bytes,
				VariantUID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp,
				OperationID: owner.OperationID, WriteFence: owner.WriteFence,
			}
			if state == "invalid canonical" {
				permission.CanonicalBytes = permission.CanonicalBytes[:len(permission.CanonicalBytes)-1]
				closed, err := scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), first, permission)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument)
				require.False(t, closed)
				_, err = scylla.ReadProductVariantCombinationForTest(t.Context(), second,
					namespace.String(), product.String(), combination.Hash)
				require.ErrorIs(t, err, datastore.ErrNotFound)
				return
			}
			grant := func() error {
				return scylla.ReserveProductVariantCombinationForTest(t.Context(), second,
					namespace.String(), product.String(), combination, owner)
			}
			if state == "grant first" {
				require.NoError(t, grant())
			}
			var closed bool
			var closeErr error
			if state == "racing grant" {
				type result struct {
					closed bool
					err    error
				}
				start := make(chan struct{})
				granted, closure := make(chan error, 1), make(chan result, 1)
				go func() { <-start; granted <- grant() }()
				go func() {
					<-start
					closed, err := scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), first, permission)
					closure <- result{closed, err}
				}()
				close(start)
				grantErr, outcome := <-granted, <-closure
				closed, closeErr = outcome.closed, outcome.err
				if grantErr == nil {
					state = "grant first"
				} else {
					require.ErrorIs(t, grantErr, datastore.ErrConflict)
				}
			} else {
				closed, closeErr = scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), first, permission)
			}
			if state == "grant first" {
				require.False(t, closed)
				require.ErrorIs(t, closeErr, datastore.ErrConflict)
				claim, err := scylla.ReadProductVariantCombinationForTest(t.Context(), first,
					namespace.String(), product.String(), combination.Hash)
				require.NoError(t, err)
				require.Equal(t, owner.OperationID, claim.Owner.OperationID)
				require.Equal(t, owner.WriteFence, claim.Owner.WriteFence)
				require.False(t, claim.Owner.Closed)
				return
			}
			require.NoError(t, closeErr)
			require.True(t, closed)
			closed, err := scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), second, permission)
			require.NoError(t, err)
			require.False(t, closed)
			require.ErrorIs(t, grant(), datastore.ErrConflict, "a delayed grant cannot recreate closed permission")
			_, err = scylla.ReadProductVariantCombinationForTest(t.Context(), second,
				namespace.String(), product.String(), combination.Hash)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "closed receipts never prove assigned ownership")
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.String(), ProductUID: product.String()}
			released, err := scylla.ReconcileFencedProductVariantCombinationForTest(t.Context(), first, key, combination.Hash, owner)
			require.NoError(t, err)
			require.True(t, released)
			require.ErrorIs(t, grant(), datastore.ErrConflict, "release acknowledgement must preserve the closure")
			substituted := permission
			substituted.WriteFence = uuid.NewString()
			_, err = scylla.CloseUnstartedProductVariantCombinationForTest(t.Context(), second, substituted)
			require.ErrorIs(t, err, datastore.ErrConflict)
			shard := int(crc32.ChecksumIEEE(id[:]) % 64)
			page, err := scylla.ReadProductVariantCombinationPageForTest(t.Context(), second, shard, nil, 250)
			require.NoError(t, err)
			found := false
			for _, entry := range page.Items {
				if entry.NamespaceUID == namespace.String() && entry.ProductUID == product.String() {
					found = true
					require.True(t, entry.Claim.Owner.Closed)
					require.True(t, entry.Claim.Owner.Owned)
					require.Equal(t, owner.OperationID, entry.Claim.Owner.OperationID)
				}
			}
			require.True(t, found, "bounded inventory retains the negative receipt")
			var stored string
			require.NoError(t, session.Query(`SELECT operation_id FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
				gocql.UUID(namespace), gocql.UUID(product), combination.Hash).Scan(&stored))
			require.Equal(t, "pv-claim-closed/v1/"+owner.OperationID, stored)
		})
	}
}

func TestProductVariantNativeClaimCombinationFencedInventory(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	for _, state := range []string{"release", "later version", "assigned", "nonempty different selections", "active owner",
		"other active intent", "malformed source intent", "missing fence", "missing locator", "missing source", "wrong birth",
		"wrong namespace", "wrong Product", "unattached", "unattached assigned selections", "unattached different selections",
		"unattached active owner", "unattached pending", "unattached positive status", "unattached malformed status", "terminating", "legacy Spec",
		"corrupt claim", "legacy membership", "replacement", "missing claim",
		"known unassigned", "known unassigned different", "known unassigned later version",
		"known unassigned active owner", "known unassigned pending", "known assigned",
		"known assigned different", "known assigned different later version", "known assigned different active owner", "known assigned different pending"} {
		t.Run(state, func(t *testing.T) {
			namespace, product, id := uuid.New(), uuid.New(), uuid.New()
			created := time.Now().UTC().Truncate(time.Millisecond)
			owner := scylla.ProductVariantClaimOwnerForTest{VariantUID: id.String(), CreationTimestamp: created,
				OperationID: uuid.NewString(), WriteFence: "original-token"}
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.String(), ProductUID: product.String()}
			sourceNamespace, sourceProduct, sourceCreated := namespace, product, created
			if state == "wrong namespace" {
				sourceNamespace = uuid.New()
			}
			if state == "wrong Product" {
				sourceProduct = uuid.New()
			}
			if state == "wrong birth" {
				sourceCreated = created.Add(time.Millisecond)
			}
			spec := `{"productRef":{"name":"parent"},"selectedOptions":[]}`
			switch state {
			case "assigned", "unattached assigned selections":
				spec = `{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`
			case "nonempty different selections", "unattached different selections":
				spec = `{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"size","valueKey":"small"}]}`
			case "legacy Spec":
				spec = `{"productRef":{"name":"parent"},"selectedOptions":[{"name":"color","value":"black"}]}`
			}
			var assignment *string
			if strings.HasPrefix(state, "known ") {
				spec = `{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`
				empty := ""
				assignment = &empty
				if state == "known unassigned different" || strings.HasPrefix(state, "known assigned different") {
					spec = `{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"size","valueKey":"small"}]}`
				}
				if strings.HasPrefix(state, "known assigned") {
					selected, err := catalog.DecodeProductVariantOptionKeyPairs([]byte(spec))
					require.NoError(t, err)
					assigned, err := catalog.EncodeProductVariantOptions(selected)
					require.NoError(t, err)
					assignment = &assigned.Hash
				}
			}
			owners := fmt.Sprintf(`[{"kind":"Product","uid":%q,"blockOwnerDeletion":true}]`, sourceProduct.String())
			if strings.HasPrefix(state, "unattached") {
				owners = `[]`
			}
			var fence any = "closed-token"
			var intent, deleting, status any
			if state == "active owner" || state == "unattached active owner" || strings.HasSuffix(state, "active owner") {
				fence = owner.WriteFence
			}
			if state == "malformed source intent" {
				intent = `{}`
			}
			if state == "missing fence" {
				fence = nil
			}
			if state == "terminating" {
				deleting = created.Add(time.Second)
			}
			if state == "unattached positive status" {
				status = fmt.Sprintf(`{"resolved":{"product":{"uid":%q}}}`, product.String())
			} else if state == "unattached malformed status" {
				status = `[]`
			}
			version := "7"
			if strings.HasSuffix(state, "later version") {
				version = "29"
			}
			if state != "missing source" {
				applied, err := session.Query(`INSERT INTO product_variants_by_key
					(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,product_ref_name,spec,
					owner_references,translation_source_identity,write_fence,mutation_intent,deletion_timestamp,status,combination_hash)
					VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) IF NOT EXISTS`,
					"shop", gocql.UUID(sourceNamespace), sourceCreated, gocql.UUID(id), "variant", version, "parent", spec, owners,
					fmt.Sprintf(`{"NamespaceUID":%q}`, sourceNamespace.String()), fence, intent, deleting, status, assignment).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			if state != "missing locator" {
				require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
					gocql.UUID(id), "shop", sourceCreated).Exec())
			}
			if state == "other active intent" || strings.HasSuffix(state, "pending") {
				current, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", sourceCreated, id.String())
				require.NoError(t, err)
				candidate := *current
				candidate.ResourceVersion = "8"
				digest, err := datastore.ProductVariantMutationDigest(&candidate)
				require.NoError(t, err)
				_, err = scylla.ReserveProductVariantSourceForTest(t.Context(), first, "shop", sourceCreated, id.String(),
					datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
						Identity:                datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: id.String()},
						ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: digest, ParentUID: key.ProductUID, ParentEpoch: 2})
				require.NoError(t, err)
			}
			held := owner
			if state == "replacement" {
				held.OperationID, held.WriteFence = uuid.NewString(), "replacement"
			}
			if state != "missing claim" {
				require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first,
					key.NamespaceUID, key.ProductUID, combination, held), "claim may arrive after source/head settlement")
			}
			t.Cleanup(func() {
				_, err := session.Query(`DELETE FROM product_variant_combinations_by_key
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF EXISTS`,
					gocql.UUID(namespace), gocql.UUID(product), combination.Hash).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
			})
			if state == "corrupt claim" || state == "legacy membership" {
				column, value := "canonical_bytes", any([]byte("wrong"))
				if state == "legacy membership" {
					column, value = "claim_bucket", nil
				}
				applied, err := session.Query(`UPDATE product_variant_combinations_by_key SET `+column+`=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF write_fence=?`,
					value, gocql.UUID(namespace), gocql.UUID(product), combination.Hash, owner.WriteFence).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			canRelease := state == "release" || state == "later version" || state == "unattached" ||
				state == "unattached assigned selections" || state == "unattached different selections" ||
				state == "known unassigned" || state == "known unassigned different" || state == "known unassigned later version" ||
				state == "known assigned different" || state == "known assigned different later version"
			if canRelease {
				page, err := scylla.ReadProductVariantCombinationPageForTest(t.Context(), first,
					int(crc32.ChecksumIEEE(id[:])%64), nil, 250)
				require.NoError(t, err)
				require.Len(t, page.Items, 1, "independent held-claim discovery requires no pending source/head")
				require.Equal(t, owner.VariantUID, page.Items[0].Claim.Owner.VariantUID)
				var results [2]bool
				var failures [2]error
				var workers sync.WaitGroup
				start := make(chan struct{})
				for i, store := range []datastore.Datastore{first, second} {
					workers.Go(func() {
						<-start
						results[i], failures[i] = scylla.ReconcileFencedProductVariantCombinationForTest(t.Context(),
							store, key, combination.Hash, page.Items[0].Claim.Owner)
					})
				}
				close(start)
				workers.Wait()
				require.NoError(t, failures[0])
				require.NoError(t, failures[1])
				require.True(t, results[0])
				require.True(t, results[1])
			} else {
				released, err := scylla.ReconcileFencedProductVariantCombinationForTest(t.Context(), second, key, combination.Hash, owner)
				switch state {
				case "assigned", "nonempty different selections", "active owner", "unattached active owner", "replacement",
					"known assigned", "known unassigned active owner", "known assigned different active owner":
					require.NoError(t, err)
					require.False(t, released)
				case "missing claim":
					require.NoError(t, err)
					require.True(t, released)
				case "other active intent", "unattached pending", "unattached positive status", "missing fence", "missing locator", "missing source", "terminating", "legacy membership", "known unassigned pending", "known assigned different pending":
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					require.False(t, released)
				default:
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
					require.False(t, released)
				}
			}
			var token string
			err := session.Query(`SELECT write_fence FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
				gocql.UUID(namespace), gocql.UUID(product), combination.Hash).Scan(&token)
			if canRelease || state == "missing claim" {
				require.ErrorIs(t, err, gocql.ErrNotFound)
			} else {
				require.NoError(t, err)
				require.Equal(t, held.WriteFence, token, "unproved or replacement ownership remains held")
			}
		})
	}
}

func TestProductVariantNativeClaimCombinationRetirement(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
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
				if state == "owned release" {
					require.Equal(t, 1, count, "owned release must retain discoverable permission closure")
					var operation string
					require.NoError(t, session.Query(`SELECT operation_id FROM product_variant_combinations_by_key
						WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
						gocql.UUID(namespace), gocql.UUID(product), combination.Hash).Scan(&operation))
					require.Equal(t, "pv-claim-closed/v1/"+owner.OperationID, operation)
					require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first,
						scope, product.String(), combination, owner), datastore.ErrConflict, "a delayed grant cannot recreate released owned authority")
					_, err := scylla.ReadProductVariantCombinationForTest(t.Context(), second, scope, product.String(), combination.Hash)
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					return
				}
				require.Zero(t, count, "discovery membership closes synchronously")
				require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, scope, product.String(), combination, owner))
				released, err = scylla.ReleaseRetiredProductVariantCombinationForTest(t.Context(), second, identity, version, scope, product.String(), combination.Hash, owner)
				require.NoError(t, err)
				require.True(t, released, "a late retired reservation is still safely reclaimable")
				replacement := scylla.ProductVariantClaimOwnerForTest{VariantUID: uuid.NewString(), CreationTimestamp: created,
					OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
				require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, scope, product.String(), combination, replacement))
				released, err = scylla.ReleaseRetiredProductVariantCombinationForTest(t.Context(), second, identity, version, scope, product.String(), combination.Hash, owner)
				require.NoError(t, err)
				require.False(t, released, "old retirement must preserve the new winner")
				require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), first, scope, product.String(), combination, replacement))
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

func TestProductVariantNativeClaimCombinationInventory(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	for _, state := range []string{"paged", "malformed lookahead", "legacy retry"} {
		t.Run(state, func(t *testing.T) {
			id := uuid.New()
			owner := scylla.ProductVariantClaimOwnerForTest{VariantUID: id.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
				OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
			shard := int(crc32.ChecksumIEEE(id[:]) % 64)
			combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
			require.NoError(t, err)
			low, high := uuid.MustParse("00000000-0000-4000-8000-000000000001"), uuid.MustParse("00000000-0000-4000-8000-000000000002")
			keys := [][2]uuid.UUID{{low, low}, {low, high}, {high, low}}
			for _, key := range keys {
				require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), store, key[0].String(), key[1].String(), combination, owner))
				t.Cleanup(func() {
					_, err := session.Query(`DELETE FROM product_variant_combinations_by_key
						WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF variant_uid=?`,
						gocql.UUID(key[0]), gocql.UUID(key[1]), combination.Hash, gocql.UUID(id)).
						Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
					require.NoError(t, err)
				})
			}

			if state == "malformed lookahead" {
				applied, err := session.Query(`UPDATE product_variant_combinations_by_key SET canonical_bytes=?
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF variant_uid=?`,
					[]byte("wrong"), gocql.UUID(high), gocql.UUID(low), combination.Hash, gocql.UUID(id)).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			if state == "legacy retry" {
				applied, err := session.Query(`UPDATE product_variant_combinations_by_key SET claim_bucket=null
					WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF variant_uid=?`,
					gocql.UUID(low), gocql.UUID(low), combination.Hash, gocql.UUID(id)).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
				require.ErrorIs(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), store, low.String(), low.String(), combination, owner),
					datastore.ErrProjectionNotReady)
				return
			}
			page, err := scylla.ReadProductVariantCombinationPageForTest(t.Context(), store, shard, nil, 2)
			if state == "malformed lookahead" {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.Nil(t, page)
				return
			}
			require.NoError(t, err)
			require.Len(t, page.Items, 2)
			require.NotNil(t, page.Next)
			require.Equal(t, low.String(), page.Items[0].NamespaceUID)
			require.Equal(t, low.String(), page.Items[0].ProductUID)
			require.Equal(t, owner.OperationID, page.Items[0].Claim.Owner.OperationID)
			require.Equal(t, combination.Bytes, page.Items[0].Claim.CanonicalBytes)
			tail, err := scylla.ReadProductVariantCombinationPageForTest(t.Context(), store, shard, page.Next, 2)
			require.NoError(t, err)
			require.Len(t, tail.Items, 1)
			require.Equal(t, high.String(), tail.Items[0].NamespaceUID)
			require.Nil(t, tail.Next)
			var namespace string
			require.ErrorIs(t, session.Query(`SELECT namespace FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(id)).Scan(&namespace),
				gocql.ErrNotFound, "combination inventory must not require a source or Product head")
			applied, err := session.Query(`DELETE FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF variant_uid=? AND write_fence=?`,
				gocql.UUID(low), gocql.UUID(low), combination.Hash, gocql.UUID(id), owner.WriteFence).
				Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
			require.True(t, applied)
			var found gocql.UUID
			require.ErrorIs(t, session.Query(`SELECT namespace_uid FROM product_variant_combinations_by_bucket
				WHERE claim_bucket=? AND namespace_uid=? AND product_uid=? AND combination_hash=?`,
				fmt.Sprintf("pv-claim-v1/%02d", shard), gocql.UUID(low), gocql.UUID(low), combination.Hash).Scan(&found),
				gocql.ErrNotFound, "exact test-owned deletion synchronously removes discovery")
		})
	}
}

func TestProductVariantNativeClaimCombinationInventoryCap(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	namespace, product, id := uuid.New(), uuid.New(), uuid.New()
	owner := scylla.ProductVariantClaimOwnerForTest{VariantUID: id.String(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
	shard := int(crc32.ChecksumIEEE(id[:]) % 64)
	hashes := make(map[string]bool)
	for i := 0; i < 251; i++ {
		combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: fmt.Sprintf("v%d", i)}})
		require.NoError(t, err)
		require.NoError(t, scylla.ReserveProductVariantCombinationForTest(t.Context(), store, namespace.String(), product.String(), combination, owner))
		hashes[combination.Hash] = true
		t.Cleanup(func() {
			_, err := session.Query(`DELETE FROM product_variant_combinations_by_key
				WHERE namespace_uid=? AND product_uid=? AND combination_hash=? IF variant_uid=?`,
				gocql.UUID(namespace), gocql.UUID(product), combination.Hash, gocql.UUID(id)).
				Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
		})
	}
	page, err := scylla.ReadProductVariantCombinationPageForTest(t.Context(), store, shard, nil, 250)
	require.NoError(t, err)
	require.Len(t, page.Items, 250)
	require.NotNil(t, page.Next)
	tail, err := scylla.ReadProductVariantCombinationPageForTest(t.Context(), store, shard, page.Next, 250)
	require.NoError(t, err)
	require.Len(t, tail.Items, 1)
	require.Nil(t, tail.Next)
	for _, entry := range append(page.Items, tail.Items...) {
		require.True(t, hashes[entry.Hash], "each held claim is returned exactly once")
		delete(hashes, entry.Hash)
	}
	require.Empty(t, hashes)
}
