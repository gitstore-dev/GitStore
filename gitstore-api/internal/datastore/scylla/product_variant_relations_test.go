// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeRelationHeadCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, state := range []string{"initial", "coverage", "reservation", "settlement", "unstarted closure"} {
		t.Run(state, func(t *testing.T) {
			initial := &datastore.ProductVariantRelationHead{
				Key:   datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
				Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7", Intent: json.RawMessage{},
			}
			var previous *datastore.ProductVariantRelationHead
			next := *initial
			if state != "initial" {
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, initial))
				previous = initial
				next.Epoch++
				next.CoverageEpoch, next.CoveragePhase = uuid.NewString(), datastore.ProductVariantRelationServing
			}
			if state == "reservation" || state == "settlement" || state == "unstarted closure" {
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, previous, &next))
				before := next
				previous = &before
				next.Epoch++
				if state != "unstarted closure" {
					next = before
					require.NoError(t, datastore.ReserveProductVariantRelation(&next, before.Key, before.Epoch, datastore.ProductVariantRelationIntent{
						ParentResourceVersion: before.ResourceVersion,
						Mutation: datastore.ProductVariantMutationIntent{
							OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{
								Namespace: "shop", Name: "variant", UID: uuid.NewString(),
							},
							Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "1", NextResourceVersion: "2",
							ParentUID: before.Key.ProductUID, ParentEpoch: before.Epoch + 1, CandidateDigest: strings.Repeat("a", 64),
						},
					}))
					if state == "settlement" {
						pending := next
						require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, previous, &pending))
						previous = &pending
						next = before
						next.Epoch = pending.Epoch + 1
					}
				}
			}
			publish := func() (bool, error) {
				err := scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, previous, &next)
				return err == nil, err
			}
			requireProductVariantRetainedCASAdmission(t, first, session, publish)
			held, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, next.Key)
			if previous == nil {
				require.ErrorIs(t, err, datastore.ErrNotFound, "COPY cannot bootstrap a relation head")
			} else {
				require.NoError(t, err)
				require.Equal(t, previous, held, "COPY cannot change epoch, coverage or pending relation ownership")
			}
			applied, err := publish()
			require.NoError(t, err)
			require.True(t, applied)
			after, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, next.Key)
			require.NoError(t, err)
			require.Equal(t, &next, after)
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, previous, &next))
			retried, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, next.Key)
			require.NoError(t, err)
			require.Equal(t, after, retried)
		})
	}
}

func TestProductVariantNativeHeadPermissionClosure(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	type permissionStore interface {
		CloseProductVariantUnstartedRelation(context.Context, *datastore.ProductVariantRelationHead) (*datastore.ProductVariantRelationHead, error)
	}
	closerA, supported := first.(permissionStore)
	require.True(t, supported, "upstream recovery must be able to revoke a frozen, unstarted head grant")
	closerB, supported := second.(permissionStore)
	require.True(t, supported)
	for _, state := range []string{"close first", "terminating close", "grant first", "race", "later head", "metadata drift", "epoch exhausted"} {
		t.Run(state, func(t *testing.T) {
			initial := &datastore.ProductVariantRelationHead{
				Key:   datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
				Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
			}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, initial))
			before := *initial
			before.Epoch, before.BlockingCount = 2, 3
			before.CoverageEpoch, before.CoveragePhase = uuid.NewString(), datastore.ProductVariantRelationServing
			if state == "terminating close" {
				before.Phase = datastore.ProductVariantRelationTerminating
			}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, initial, &before))
			persisted, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
			require.NoError(t, err)
			before = *persisted
			pending := before
			mutationKind := datastore.ProductVariantMutationUpdate
			if before.Phase == datastore.ProductVariantRelationTerminating {
				mutationKind = datastore.ProductVariantMutationStatus
			}
			require.NoError(t, datastore.ReserveProductVariantRelation(&pending, before.Key, before.Epoch, datastore.ProductVariantRelationIntent{
				ParentResourceVersion: before.ResourceVersion,
				Mutation: datastore.ProductVariantMutationIntent{
					OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{
						Namespace: "shop", Name: "variant", UID: uuid.NewString(),
					},
					Kind: mutationKind, ExpectedResourceVersion: "1", NextResourceVersion: "2",
					ParentUID: before.Key.ProductUID, ParentEpoch: before.Epoch + 1,
					CandidateDigest: strings.Repeat("a", 64),
				},
			}))
			switch state {
			case "grant first":
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, &before, &pending))
				closed, err := closerB.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.Nil(t, closed)
				closed, err = closerA.CloseProductVariantUnstartedRelation(t.Context(), &pending)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument)
				require.Nil(t, closed, "started authority is not an unstarted permission")
				retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
				require.NoError(t, err)
				require.Equal(t, &pending, retained)
			case "race":
				start := make(chan struct{})
				closed := make(chan error, 1)
				granted := make(chan error, 1)
				go func() {
					<-start
					_, err := closerA.CloseProductVariantUnstartedRelation(t.Context(), &before)
					closed <- err
				}()
				go func() {
					<-start
					granted <- scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, &before, &pending)
				}()
				close(start)
				closeErr, grantErr := <-closed, <-granted
				require.NotEqual(t, closeErr == nil, grantErr == nil, "head grant and permission closure cannot both win")
				if closeErr != nil {
					require.ErrorIs(t, closeErr, datastore.ErrConflict)
				}
				if grantErr != nil {
					require.ErrorIs(t, grantErr, datastore.ErrConflict)
				}
			case "epoch exhausted":
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET epoch=?
					WHERE namespace_uid=? AND product_uid=?`, int64(math.MaxInt64),
					mustTranslationUUID(t, before.Key.NamespaceUID), mustTranslationUUID(t, before.Key.ProductUID)).Exec())
				before.Epoch = math.MaxInt64
				retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
				require.NoError(t, err)
				require.Equal(t, &before, retained)
				closed, err := closerA.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.Nil(t, closed)
			case "metadata drift":
				for _, field := range []string{"blockers", "parent version", "coverage"} {
					changed := before
					switch field {
					case "blockers":
						changed.BlockingCount++
					case "parent version":
						changed.ResourceVersion = "other"
					case "coverage":
						changed.CoverageEpoch = uuid.NewString()
					}
					closed, err := closerB.CloseProductVariantUnstartedRelation(t.Context(), &changed)
					require.ErrorIs(t, err, datastore.ErrConflict, field)
					require.Nil(t, closed)
				}
				retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, before.Key)
				require.NoError(t, err)
				require.Equal(t, &before, retained, "mismatched permission metadata cannot rewrite head authority")
			default:
				expected := before
				expected.Epoch++
				closed, err := closerA.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.NoError(t, err)
				require.Equal(t, &expected, closed, "closure only advances epoch; blockers, phase, parent version and coverage survive")
				retried, err := closerB.CloseProductVariantUnstartedRelation(t.Context(), &before)
				require.NoError(t, err)
				require.Equal(t, closed, retried, "a fresh actor recognizes only the exact revoked head preimage")
				require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, &before, &pending),
					datastore.ErrConflict, "a frozen old head grant cannot be installed after upstream permission closure")
				if state == "later head" {
					later := *closed
					later.Epoch++
					later.ResourceVersion = "8"
					require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, closed, &later))
					retried, err = closerB.CloseProductVariantUnstartedRelation(t.Context(), &before)
					require.ErrorIs(t, err, datastore.ErrConflict)
					require.Nil(t, retried, "retry cannot adopt later authority as its own closure")
				}
			}
		})
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	closed, err := closerA.CloseProductVariantUnstartedRelation(canceled, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, closed)
}

func TestProductVariantNativeHeadCompareAndSwap(t *testing.T) {
	first, second := newTestStores(t)
	stable := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, stable))
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, nil, stable),
		"lost initialization acknowledgement must be idempotent")
	type result struct {
		head *datastore.ProductVariantRelationHead
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var wait sync.WaitGroup
	for _, store := range []datastore.Datastore{first, second} {
		wait.Go(func() {
			pending := *stable
			intent := datastore.ProductVariantRelationIntent{
				ParentResourceVersion: stable.ResourceVersion,
				Mutation: datastore.ProductVariantMutationIntent{
					OperationID: uuid.NewString(),
					Identity:    datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: uuid.NewString()},
					Kind:        datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "1", NextResourceVersion: "2",
					ParentUID: stable.Key.ProductUID, ParentEpoch: stable.Epoch + 1,
					CandidateDigest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
			}
			err := datastore.ReserveProductVariantRelation(&pending, stable.Key, stable.Epoch, intent)
			if err == nil {
				<-start
				err = scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, stable, &pending)
			}
			results <- result{head: &pending, err: err}
		})
	}
	close(start)
	wait.Wait()
	close(results)
	var winner *datastore.ProductVariantRelationHead
	for result := range results {
		if result.err == nil {
			require.Nil(t, winner)
			winner = result.head
		} else {
			require.ErrorIs(t, result.err, datastore.ErrConflict)
		}
	}
	require.NotNil(t, winner)
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, stable, winner),
		"an exact pending reservation retry must inspect retained authority")
	binding, err := datastore.DecodeProductVariantRelationIntent(winner, winner.Key, winner.Epoch, winner.OperationID)
	require.NoError(t, err)
	binding.VariantWriteFence = uuid.NewString()
	bound := *winner
	bound.Intent, err = json.Marshal(binding)
	require.NoError(t, err)
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, winner, &bound))
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, winner, &bound),
		"an exact token binding retry is idempotent")
	substituted := bound
	binding.VariantWriteFence = uuid.NewString()
	substituted.Intent, err = json.Marshal(binding)
	require.NoError(t, err)
	require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, &bound, &substituted), datastore.ErrInvalidArgument,
		"same-epoch storage cannot replace a bound authoritative token")
	winner = &bound
	advanced := *stable
	advanced.Epoch = winner.Epoch + 1
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, winner, &advanced))
	require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, stable, winner), datastore.ErrConflict,
		"a delayed actor cannot resurrect an old pending epoch")
	replacement := *stable
	replacement.Key.ProductUID = uuid.NewString()
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, nil, &replacement))
	require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, winner, &replacement), datastore.ErrInvalidArgument)
}

func TestProductVariantNativeHeadRetainsMalformedState(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	for _, state := range []string{"empty nullable fields", "zero epoch", "dangling operation", "invalid pending bucket"} {
		t.Run(state, func(t *testing.T) {
			key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
			epoch, operation := int64(1), ""
			switch state {
			case "zero epoch":
				epoch = 0
			case "dangling operation":
				operation = uuid.NewString()
			}
			require.NoError(t, session.Query(`INSERT INTO product_variant_relation_heads_by_product
				(namespace_uid,product_uid,epoch,phase,blocking_count,operation_id,intent,resource_version,coverage_epoch,coverage_phase)
				VALUES (?,?,?,?,?,?,?,?,?,?)`, gocql.UUID(uuid.MustParse(key.NamespaceUID)), gocql.UUID(uuid.MustParse(key.ProductUID)),
				epoch, "STABLE", int64(0), operation, "", "1", "", "").Exec())
			if state == "invalid pending bucket" {
				require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket=?
					WHERE namespace_uid=? AND product_uid=?`, "", gocql.UUID(uuid.MustParse(key.NamespaceUID)),
					gocql.UUID(uuid.MustParse(key.ProductUID))).Exec())
			}
			head := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1",
			}
			if state == "empty nullable fields" {
				next := *head
				next.Epoch, next.ResourceVersion = 2, "2"
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &next))
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &next))
			} else {
				require.ErrorIs(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, nil, head), datastore.ErrRepairRequired)
				var retainedEpoch int64
				var retainedOperation, version string
				require.NoError(t, session.Query(`SELECT epoch,operation_id,resource_version FROM product_variant_relation_heads_by_product
					WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(uuid.MustParse(key.NamespaceUID)), gocql.UUID(uuid.MustParse(key.ProductUID))).
					Scan(&retainedEpoch, &retainedOperation, &version))
				require.Equal(t, epoch, retainedEpoch)
				require.Equal(t, operation, retainedOperation)
				require.Equal(t, "1", version)
			}
		})
	}
}

func TestProductVariantNativeHeadCompletionReadsCurrentSource(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	for _, committed := range []bool{false, true} {
		t.Run(map[bool]string{false: "abort", true: "commit"}[committed], func(t *testing.T) {
			namespaceUID, uid, parentUID := uuid.New(), uuid.New(), uuid.New()
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID.String(), ProductUID: parentUID.String()}
			created := time.Now().UTC().Truncate(time.Millisecond)
			owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"parent","uid":"` + parentUID.String() + `","blockOwnerDeletion":true}]`
			proof := `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"material-token"}`
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,spec,body,owner_references,translation_source_identity)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, "shop", gocql.UUID(namespaceUID), created, gocql.UUID(uid), "blue", "7",
				int64(3), "parent", `{"productRef":{"name":"parent"}}`, "original", owners, proof).Exec())
			stable := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "5", BlockingCount: 1,
			}
			require.NoError(t, session.Query(`INSERT INTO product_variant_relation_heads_by_product
				(namespace_uid,product_uid,epoch,phase,blocking_count,resource_version) VALUES (?,?,?,?,?,?)`,
				gocql.UUID(namespaceUID), gocql.UUID(parentUID), int64(1), "STABLE", int64(1), "5").Exec())
			current, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
			require.NoError(t, err)
			candidate := *current
			candidate.ResourceVersion, candidate.Body = "8", "published"
			digest, err := datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: uid.String()},
				Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "7", NextResourceVersion: "8",
				ParentUID: key.ProductUID, ParentEpoch: 2, CandidateDigest: digest,
			}
			pending := *stable
			require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, 1,
				datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "5"}))
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, stable, &pending))
			reserved, err := scylla.ReserveProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(), mutation)
			require.NoError(t, err)
			require.ErrorIs(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID),
				datastore.ErrProjectionNotReady)
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
				gocql.UUID(uid), "wrong", created).Exec())
			require.ErrorIs(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID),
				datastore.ErrRepairRequired)
			require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET namespace=? WHERE uid=?`, "shop", gocql.UUID(uid)).Exec())
			require.NoError(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID))
			require.NoError(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), first, key, 2, mutation.OperationID))
			require.ErrorIs(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, committed),
				datastore.ErrRepairRequired, "a pending source token cannot release the head")
			version := "7"
			if committed {
				publish, err := scylla.SnapshotProductVariantSourcePublicationForTest(t.Context(), first, &candidate, "7", reserved.WriteFence)
				require.NoError(t, err)
				applied, err := publish()
				require.NoError(t, err)
				require.True(t, applied)
				version = "8"
				require.ErrorIs(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, true),
					datastore.ErrRepairRequired, "publication without token closure is not completion")
			}
			require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(),
				mutation.Identity, version, reserved.WriteFence, committed))
			if !committed {
				replacement, err := scylla.ReserveProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(), mutation)
				require.NoError(t, err)
				require.ErrorIs(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID),
					datastore.ErrConflict, "fresh authority must refuse a replacement token for the bound head")
				require.ErrorIs(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, false),
					datastore.ErrRepairRequired, "a new pending source token cannot release the old head")
				require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(),
					mutation.Identity, "7", replacement.WriteFence, false))
			}
			require.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Exec())
			require.ErrorIs(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, committed),
				datastore.ErrProjectionNotReady, "lost locator evidence must retain the pending head")
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
				gocql.UUID(uid), "shop", created).Exec())
			require.ErrorIs(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, !committed),
				datastore.ErrRepairRequired, "the opposite outcome cannot be guessed")
			require.NoError(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, committed))
			var epoch, count int64
			var phase string
			var operation, intent *string
			require.NoError(t, session.Query(`SELECT epoch,phase,blocking_count,operation_id,intent
				FROM product_variant_relation_heads_by_product WHERE namespace_uid=? AND product_uid=?`,
				gocql.UUID(namespaceUID), gocql.UUID(parentUID)).Scan(&epoch, &phase, &count, &operation, &intent))
			require.Equal(t, int64(3), epoch)
			require.Equal(t, "STABLE", phase)
			require.Equal(t, int64(1), count)
			require.Nil(t, operation)
			require.Nil(t, intent)
			require.ErrorIs(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), first, key, 2, mutation.OperationID),
				datastore.ErrConflict, "an old operation cannot bind after completion advances the epoch")
		})
	}
}

func TestProductVariantNativeHeadRemovalReadsRetirementEvidence(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	for _, state := range []string{"retired", "recover retired", "abort removal", "closed removal abort", "abort ownership drift",
		"head first abort", "head first reserved abort", "head first conflicting intent", "missing locator", "wrong locator", "missing authority", "wrong namespace proof", "discovery open",
		"pending token", "same fence", "wrong version", "not terminating", "foreign finalizer", "missing owner"} {
		t.Run(state, func(t *testing.T) {
			namespaceUID, uid, parentUID := uuid.New(), uuid.New(), uuid.New()
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID.String(), ProductUID: parentUID.String()}
			created := time.Now().UTC().Truncate(time.Millisecond)
			deleting := created.Add(time.Second)
			owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"parent","uid":"` + parentUID.String() + `","blockOwnerDeletion":true}]`
			proof := `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"material-token"}`
			parentBucket := scylla.VariantDiscoveryBucketForTest(datastore.ProductVariantCursorScope{
				Kind: "product-uid", Namespace: "shop", NamespaceUID: namespaceUID.String(), Parent: parentUID.String(),
			}, gocql.UUID(uid))
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,spec,owner_references,
				translation_source_identity,deletion_timestamp,finalizers,parent_uid_bucket)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, "shop", gocql.UUID(namespaceUID), created, gocql.UUID(uid), "blue", "7",
				int64(3), "parent", `{"productRef":{"name":"parent"}}`, owners, proof, deleting,
				[]string{datastore.ProductVariantForegroundDeletionFinalizer}, parentBucket).Exec())
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
				gocql.UUID(uid), "shop", created).Exec())
			stable := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "5", BlockingCount: 1,
			}
			headApplied, err := session.Query(`INSERT INTO product_variant_relation_heads_by_product
				(namespace_uid,product_uid,epoch,phase,blocking_count,resource_version) VALUES (?,?,?,?,?,?) IF NOT EXISTS`,
				gocql.UUID(namespaceUID), gocql.UUID(parentUID), int64(1), "STABLE", int64(1), "5").
				Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
			require.True(t, headApplied)
			// Retained pending heads must not leak into global-discovery fixtures.
			t.Cleanup(func() {
				_, err := session.Query(`DELETE FROM product_variant_relation_heads_by_product WHERE namespace_uid=? AND product_uid=? IF EXISTS`,
					gocql.UUID(namespaceUID), gocql.UUID(parentUID)).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
			})
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: uid.String()},
				Kind: datastore.ProductVariantMutationRemove, ExpectedResourceVersion: "7", ParentUID: key.ProductUID, ParentEpoch: 2,
			}
			pending := *stable
			require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, 1,
				datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "5", BlockingDelta: -1}))
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, stable, &pending))
			var delayed func() (bool, error)
			if state == "head first abort" {
				var err error
				delayed, err = scylla.SnapshotUnboundProductVariantReservationForTest(t.Context(), first, key, 2, mutation.OperationID)
				require.NoError(t, err)
			}
			var reserved *datastore.ProductVariant
			if state != "head first abort" {
				actual := mutation
				if state == "head first conflicting intent" {
					actual.OperationID = uuid.NewString()
				}
				reserved, err = scylla.ReserveProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(), actual)
				require.NoError(t, err)
			}
			if strings.HasPrefix(state, "head first") {
				committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
				require.False(t, committed)
				source, readErr := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
				require.NoError(t, readErr)
				var epoch, count int64
				var phase string
				require.NoError(t, session.Query(`SELECT epoch,phase,blocking_count FROM product_variant_relation_heads_by_product
					WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID)).Scan(&epoch, &phase, &count))
				require.Equal(t, int64(1), count)
				if state == "head first conflicting intent" {
					require.ErrorIs(t, err, datastore.ErrConflict)
					require.Equal(t, reserved.WriteFence, source.WriteFence)
					require.NotEmpty(t, source.MutationIntent)
					require.Equal(t, "UPDATING", phase)
					require.Equal(t, int64(2), epoch)
					return
				}
				require.NoError(t, err)
				require.Empty(t, source.MutationIntent)
				require.Equal(t, "7", source.ResourceVersion)
				require.Equal(t, "STABLE", phase)
				require.Equal(t, int64(3), epoch)
				if delayed != nil {
					applied, err := delayed()
					require.NoError(t, err)
					require.False(t, applied, "delayed recovery cannot reopen a closed REMOVE token")
				}
				return
			}
			require.NoError(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID))
			require.Error(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, true),
				"termination and an active REMOVE token do not prove retirement")
			retire, err := scylla.SnapshotProductVariantSourceRetirementForTest(t.Context(), first, mutation.Identity, "7", reserved.WriteFence, false)
			require.NoError(t, err)
			if state == "abort ownership drift" {
				applied, err := session.Query(`UPDATE product_variants_by_key SET owner_references=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF write_fence=?`,
					"[]", "shop", created, gocql.UUID(uid), reserved.WriteFence).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
				_, err = scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				source, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
				require.NoError(t, err)
				require.Equal(t, reserved.WriteFence, source.WriteFence)
				require.NotEmpty(t, source.MutationIntent, "ambiguous ownership cannot prematurely close the token")
				var count int64
				var phase string
				require.NoError(t, session.Query(`SELECT phase,blocking_count FROM product_variant_relation_heads_by_product
					WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID)).Scan(&phase, &count))
				require.Equal(t, "UPDATING", phase)
				require.Equal(t, int64(1), count)
				return
			}
			if state == "abort removal" || state == "closed removal abort" {
				if state == "closed removal abort" {
					require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(),
						mutation.Identity, "7", reserved.WriteFence, false))
				}
				committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
				require.NoError(t, err)
				require.False(t, committed)
				applied, err := retire()
				require.NoError(t, err)
				require.False(t, applied, "closed REMOVE token fences delayed retirement")
				source, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
				require.NoError(t, err)
				require.Empty(t, source.MutationIntent)
				require.Equal(t, "7", source.ResourceVersion)
				var epoch, count int64
				var phase string
				require.NoError(t, session.Query(`SELECT epoch,phase,blocking_count FROM product_variant_relation_heads_by_product
					WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID)).Scan(&epoch, &phase, &count))
				require.Equal(t, int64(3), epoch)
				require.Equal(t, "STABLE", phase)
				require.Equal(t, int64(1), count, "aborted removal retains the child blocker")
				return
			}
			applied, err := retire()
			require.NoError(t, err)
			require.True(t, applied)
			// Retirement completion needs only retained metadata, not authored hydration.
			applied, err = session.Query(`UPDATE product_variants_by_key SET spec=?,status=?,body=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF translation_retired=true`,
				"{invalid", "{invalid", strings.Repeat("large retained body", 4096), "shop", created, gocql.UUID(uid)).
				Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			require.NoError(t, err)
			require.True(t, applied)
			switch state {
			case "missing locator":
				require.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Exec())
			case "wrong locator":
				require.NoError(t, session.Query(`UPDATE product_variants_by_uid SET namespace=? WHERE uid=?`, "replacement", gocql.UUID(uid)).Exec())
			case "missing authority":
				applied, err = session.Query(`DELETE FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=? IF translation_retired=true`,
					"shop", created, gocql.UUID(uid)).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
			default:
				column, value := "", any(nil)
				switch state {
				case "wrong namespace proof":
					column, value = "translation_source_identity", `{"NamespaceUID":"`+uuid.NewString()+`"}`
				case "discovery open":
					column, value = "parent_uid_bucket", ""
				case "pending token":
					column, value = "mutation_intent", ""
				case "same fence":
					column, value = "write_fence", reserved.WriteFence
				case "wrong version":
					column, value = "resource_version", "8"
				case "not terminating":
					column = "deletion_timestamp"
				case "foreign finalizer":
					column, value = "finalizers", []string{"foreign/cleanup"}
				case "missing owner":
					column, value = "owner_references", "[]"
				}
				if column != "" {
					applied, err = session.Query(`UPDATE product_variants_by_key SET `+column+`=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF translation_retired=true`,
						value, "shop", created, gocql.UUID(uid)).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				}
			}
			require.NoError(t, err)
			require.True(t, applied)
			if state == "retired" {
				start := make(chan struct{})
				results := make(chan error, 2)
				var wait sync.WaitGroup
				for _, store := range []datastore.Datastore{first, second} {
					wait.Go(func() {
						<-start
						results <- scylla.FinishProductVariantRelationSourceForTest(t.Context(), store, key, 2, mutation.OperationID, true)
					})
				}
				close(start)
				wait.Wait()
				close(results)
				completed := 0
				for result := range results {
					if result == nil {
						completed++
					} else {
						require.ErrorIs(t, result, datastore.ErrConflict)
					}
				}
				require.Positive(t, completed)
			} else if state == "recover retired" {
				var committed bool
				committed, err = scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
				require.True(t, committed)
			} else {
				err = scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, true)
			}
			var epoch, count int64
			var phase string
			var headPending *string
			require.NoError(t, session.Query(`SELECT epoch,phase,blocking_count,pending_bucket FROM product_variant_relation_heads_by_product
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID)).Scan(&epoch, &phase, &count, &headPending))
			if state != "retired" && state != "recover retired" {
				expected := datastore.ErrRepairRequired
				if state == "missing locator" || state == "missing authority" {
					expected = datastore.ErrProjectionNotReady
				}
				require.ErrorIs(t, err, expected)
				require.Equal(t, int64(2), epoch)
				require.Equal(t, "UPDATING", phase)
				require.Equal(t, int64(1), count)
				require.NotNil(t, headPending)
				return
			}
			require.NoError(t, err)
			require.Equal(t, int64(3), epoch)
			require.Equal(t, "STABLE", phase)
			require.Equal(t, int64(0), count)
			require.Nil(t, headPending)
			require.ErrorIs(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), first, key, 2, mutation.OperationID, true),
				datastore.ErrConflict, "retired UID cannot be counted twice")
		})
	}
}

func TestProductVariantNativeHeadPendingDiscoveryBeforeSourceReservation(t *testing.T) {
	store, _, session := newIsolatedTestStores(t)
	heads := map[string]*datastore.ProductVariantRelationHead{}
	for len(heads) < 7 {
		key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
		if scylla.PendingProductVariantRelationShardForTest(key) != 0 {
			continue
		}
		stable := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "5"}
		require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, nil, stable))
		pending := *stable
		require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, 1, datastore.ProductVariantRelationIntent{
			ParentResourceVersion: "5",
			Mutation: datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: uuid.NewString()},
				Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "1", NextResourceVersion: "2",
				ParentUID: key.ProductUID, ParentEpoch: 2, CandidateDigest: strings.Repeat("a", 64),
			},
		}))
		require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, stable, &pending))
		heads[key.ProductUID] = &pending
	}
	var expected []string
	iter := session.Query(`SELECT product_uid FROM product_variant_relation_heads_by_pending WHERE pending_bucket=?`, "pv-relation-pending-v1/00").Iter()
	var uid gocql.UUID
	for iter.Scan(&uid) {
		expected = append(expected, uid.String())
	}
	require.NoError(t, iter.Close())
	require.Len(t, expected, 7)
	var actual []string
	var after *datastore.ProductVariantRelationKey
	for {
		items, next, err := scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), store, 0, after, 2)
		require.NoError(t, err)
		require.LessOrEqual(t, len(items), 2)
		for _, head := range items {
			require.Equal(t, heads[head.Key.ProductUID], head)
			actual = append(actual, head.Key.ProductUID)
		}
		if next == nil {
			break
		}
		after = next
	}
	require.Equal(t, expected, actual, "pending head discovery cannot depend on any Variant source being present")
	items, next, err := scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), store, 1, nil, 2)
	require.NoError(t, err)
	require.Empty(t, items)
	require.Nil(t, next)
	pending := heads[expected[0]]
	stable := *pending
	stable.Epoch++
	stable.Phase, stable.OperationID, stable.Intent = datastore.ProductVariantRelationStable, "", nil
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, pending, &stable))
	items, _, err = scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), store, 0, nil, 250)
	require.NoError(t, err)
	require.Len(t, items, 6, "closing the head synchronously removes its discovery entry")
	broken := heads[expected[2]]
	require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET intent=? WHERE namespace_uid=? AND product_uid=?`,
		"{", gocql.UUID(uuid.MustParse(broken.Key.NamespaceUID)), gocql.UUID(uuid.MustParse(broken.Key.ProductUID))).Exec())
	items, next, err = scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), store, 0, nil, 1)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "corrupt lookahead cannot advertise positive continuation")
	require.Nil(t, items)
	require.Nil(t, next)
}

func TestProductVariantNativeHeadBoundSettlement(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	for _, state := range []string{"unpublished", "published", "closed publication", "closed abort", "unbound", "claim changes",
		"lost locator", "substituted intent", "wrong published data", "wrong published ownership", "replacement token", "dangling pending discovery",
		"recover head-first", "recover reserved", "recover wrong intent", "SKU abort", "closed SKU abort", "replacement SKU claim", "malformed SKU claim",
		"assigned SKU claim", "published SKU claim", "recover bound SKU abort", "recover head-first SKU abort", "recover unbound SKU reservation",
		"malformed SKU key", "old SKU claim"} {
		t.Run(state, func(t *testing.T) {
			namespaceUID, uid, parentUID := uuid.New(), uuid.New(), uuid.New()
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID.String(), ProductUID: parentUID.String()}
			created := time.Now().UTC().Truncate(time.Millisecond)
			owners := `[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"parent","uid":"` + parentUID.String() + `","blockOwnerDeletion":true}]`
			proof := `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"material-token"}`
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,generation,product_ref_name,spec,body,owner_references,translation_source_identity)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, "shop", gocql.UUID(namespaceUID), created, gocql.UUID(uid), "blue", "7",
				int64(3), "parent", `{"productRef":{"name":"parent"}}`, "original", owners, proof).Exec())
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
				gocql.UUID(uid), "shop", created).Exec())
			if state == "assigned SKU claim" {
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET sku=?,spec=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"held", `{"sku":"held","productRef":{"name":"parent"}}`, "shop", created, gocql.UUID(uid)).Exec())
			}
			stable := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "5", BlockingCount: 1,
			}
			require.NoError(t, session.Query(`INSERT INTO product_variant_relation_heads_by_product
				(namespace_uid,product_uid,epoch,phase,blocking_count,resource_version) VALUES (?,?,?,?,?,?)`,
				gocql.UUID(namespaceUID), gocql.UUID(parentUID), int64(1), "STABLE", int64(1), "5").Exec())
			current, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
			require.NoError(t, err)
			candidate := *current
			candidate.ResourceVersion, candidate.Body = "8", "published"
			digest, err := datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: uid.String()},
				Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "7", NextResourceVersion: "8",
				ParentUID: key.ProductUID, ParentEpoch: 2, CandidateDigest: digest,
			}
			if state == "claim changes" {
				mutation.NewClaimKeys = []string{"combination:unimplemented"}
			}
			skuClaim := strings.Contains(state, "SKU")
			if skuClaim {
				mutation.NewClaimKeys = []string{"sku:new"}
			}
			if state == "malformed SKU key" {
				mutation.NewClaimKeys = []string{"sku:"}
			}
			if state == "old SKU claim" {
				mutation.OldClaimKeys = []string{"sku:old"}
			}
			pending := *stable
			require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, 1,
				datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "5"}))
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, stable, &pending))
			reserved := current
			headFirst := state == "recover head-first" || state == "recover head-first SKU abort"
			if !headFirst {
				reserved, err = scylla.ReserveProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(), mutation)
				require.NoError(t, err)
			}
			if state != "unbound" && (!strings.HasPrefix(state, "recover ") || state == "recover bound SKU abort") {
				require.NoError(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID))
			}
			claimUID := uid
			if skuClaim && !headFirst {
				if state == "replacement SKU claim" {
					claimUID = uuid.New()
				}
				claimOwner := scylla.ProductVariantClaimOwnerForTest{
					VariantUID: claimUID.String(), CreationTimestamp: created,
					OperationID: mutation.OperationID, WriteFence: reserved.WriteFence,
				}
				require.NoError(t, scylla.ReserveProductVariantClaimForTest(t.Context(), first, namespaceUID.String(), "new", true, claimOwner))
				if state == "malformed SKU claim" {
					applied, err := session.Query(`UPDATE product_variant_skus_by_key SET write_fence=?
						WHERE namespace=? AND sku=? IF uid=? AND operation_id=? AND write_fence=?`,
						"", namespaceUID.String(), "new", gocql.UUID(uid), mutation.OperationID, reserved.WriteFence).
						SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
					require.NoError(t, err)
					require.True(t, applied)
				}
			}
			wantCommitted := state == "published" || state == "closed publication" || state == "wrong published ownership"
			if wantCommitted {
				publish, err := scylla.SnapshotProductVariantSourcePublicationForTest(t.Context(), first, &candidate, "7", reserved.WriteFence)
				require.NoError(t, err)
				applied, err := publish()
				require.NoError(t, err)
				require.True(t, applied)
			}
			if state == "published SKU claim" {
				applied, err := session.Query(`UPDATE product_variants_by_key SET resource_version=?,sku=?,spec=?
					WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND write_fence=?`,
					"8", "new", `{"sku":"new","productRef":{"name":"parent"}}`, "shop", created, gocql.UUID(uid), "7", reserved.WriteFence).
					SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			var wantError error
			switch state {
			case "closed abort", "closed SKU abort":
				require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(),
					mutation.Identity, "7", reserved.WriteFence, false))
			case "unbound", "claim changes":
				wantError = datastore.ErrProjectionNotReady
			case "closed publication":
				require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(),
					mutation.Identity, "8", reserved.WriteFence, true))
			case "lost locator":
				require.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "substituted intent", "recover wrong intent":
				changed := mutation
				changed.OperationID = uuid.NewString()
				raw, err := json.Marshal(changed)
				require.NoError(t, err)
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					string(raw), "shop", created, gocql.UUID(uid)).Exec())
				wantError = datastore.ErrConflict
			case "wrong published data":
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET resource_version=?,body=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"8", "not reserved", "shop", created, gocql.UUID(uid)).Exec())
				wantError = datastore.ErrRepairRequired
			case "wrong published ownership":
				applied, err := session.Query(`UPDATE product_variants_by_key SET owner_references=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
					"[]", "shop", created, gocql.UUID(uid), "8").Consistency(gocql.Quorum).
					SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
				wantError = datastore.ErrRepairRequired
			case "replacement token":
				require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(),
					mutation.Identity, "7", reserved.WriteFence, false))
				_, err := scylla.ReserveProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String(), mutation)
				require.NoError(t, err)
				wantError = datastore.ErrConflict
			case "dangling pending discovery":
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET mutation_intent=?,write_fence=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`, nil, uuid.NewString(), "shop", created, gocql.UUID(uid)).Exec())
				wantError = datastore.ErrRepairRequired
			case "malformed SKU claim", "assigned SKU claim", "published SKU claim":
				wantError = datastore.ErrRepairRequired
			case "malformed SKU key", "old SKU claim":
				wantError = datastore.ErrProjectionNotReady
			}
			var delayedPublication func() (bool, error)
			if state == "unpublished" {
				delayedPublication, err = scylla.SnapshotProductVariantSourcePublicationForTest(t.Context(), first, &candidate, "7", reserved.WriteFence)
				require.NoError(t, err)
			}
			var committed bool
			if strings.HasPrefix(state, "recover ") {
				committed, err = scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
			} else {
				committed, err = scylla.SettleBoundProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
			}
			var epoch, count int64
			var phase string
			require.NoError(t, session.Query(`SELECT epoch,phase,blocking_count FROM product_variant_relation_heads_by_product
				WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID)).Scan(&epoch, &phase, &count))
			require.Equal(t, int64(1), count)
			if wantError != nil {
				require.ErrorIs(t, err, wantError)
				require.False(t, committed)
				require.Equal(t, int64(2), epoch)
				require.Equal(t, "UPDATING", phase)
				if state == "wrong published ownership" {
					actual, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
					require.NoError(t, err)
					require.Equal(t, reserved.WriteFence, actual.WriteFence)
					require.NotEmpty(t, actual.MutationIntent, "ambiguous UPDATE ownership cannot close the token")
				}
				if state == "malformed SKU claim" {
					actual, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
					require.NoError(t, err)
					require.Empty(t, actual.MutationIntent, "source must be fenced before failed compensation retains the head")
					require.NotEqual(t, reserved.WriteFence, actual.WriteFence)
					applied, err := session.Query(`UPDATE product_variant_skus_by_key SET write_fence=?
						WHERE namespace=? AND sku=? IF uid=? AND operation_id=? AND write_fence=?`,
						reserved.WriteFence, namespaceUID.String(), "new", gocql.UUID(uid), mutation.OperationID, "").
						SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
					require.NoError(t, err)
					require.True(t, applied)
					committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
					require.NoError(t, err)
					require.False(t, committed)
					require.NoError(t, session.Query(`SELECT epoch,phase FROM product_variant_relation_heads_by_product
						WHERE namespace_uid=? AND product_uid=?`, gocql.UUID(namespaceUID), gocql.UUID(parentUID)).Scan(&epoch, &phase))
					require.Equal(t, int64(3), epoch, "resume must finish only after exact compensation")
					require.Equal(t, "STABLE", phase)
					var retained gocql.UUID
					require.ErrorIs(t, session.Query("SELECT uid FROM product_variant_skus_by_key WHERE namespace=? AND sku=?",
						namespaceUID.String(), "new").Scan(&retained), gocql.ErrNotFound)
				}
				if state == "assigned SKU claim" || state == "published SKU claim" || state == "malformed SKU key" || state == "old SKU claim" {
					actual, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
					require.NoError(t, err)
					require.Equal(t, reserved.WriteFence, actual.WriteFence)
					require.NotEmpty(t, actual.MutationIntent, "unproved claim outcomes must retain the source operation")
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, wantCommitted, committed)
			require.Equal(t, int64(3), epoch)
			require.Equal(t, "STABLE", phase)
			closed, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, "shop", created, uid.String())
			require.NoError(t, err)
			require.Empty(t, closed.MutationIntent)
			require.NotEqual(t, reserved.WriteFence, closed.WriteFence)
			require.Equal(t, owners, string(closed.OwnerReferences))
			if skuClaim {
				var retained gocql.UUID
				err := session.Query("SELECT uid FROM product_variant_skus_by_key WHERE namespace=? AND sku=?",
					namespaceUID.String(), "new").Scan(&retained)
				if state == "replacement SKU claim" {
					require.NoError(t, err)
					require.Equal(t, gocql.UUID(claimUID), retained, "closed abort cannot release a replacement claim")
				} else {
					require.ErrorIs(t, err, gocql.ErrNotFound, "proved abort must compensate before head release")
				}
				require.Empty(t, closed.SKU)
				raw, err := json.Marshal(mutation)
				require.NoError(t, err)
				applied, err := session.Query(`UPDATE product_variants_by_key SET sku=?,resource_version=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?
					IF resource_version=? AND write_fence=? AND mutation_intent=?`,
					"new", "8", "shop", created, gocql.UUID(uid), "7", reserved.WriteFence, string(raw)).
					SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.False(t, applied, "source closure fences delayed SKU publication before head release")
			}
			if delayedPublication != nil {
				applied, err := delayedPublication()
				require.NoError(t, err)
				require.False(t, applied, "settlement must fence a delayed publication before releasing the head")
			}
		})
	}
}

func TestProductVariantNativeHeadCurrentParentOptions(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	authored := `{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`
	for _, state := range []string{"healthy", "no axes", "legacy flat", "mixed", "unsupported", "invalid title", "malformed spec",
		"missing spec", "stale version", "terminating", "retired"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "options-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			source := authored
			var wantError error
			switch state {
			case "no axes":
				source = `{"title":"Parent","options":[]}`
			case "legacy flat":
				source, wantError = `{"options":[{"name":"color","title":"Color","values":["black"]}]}`, datastore.ErrRepairRequired
			case "mixed":
				source, wantError = `{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[]},"name":"color"}]}`, datastore.ErrRepairRequired
			case "unsupported":
				source, wantError = `{"options":[{"key":"color","definitionRef":{"name":"color"}}]}`, datastore.ErrRepairRequired
			case "invalid title":
				source, wantError = `{"options":[{"key":"color","inline":{"title":" ","dataType":"Choice","values":[]}}]}`, datastore.ErrRepairRequired
			case "malformed spec":
				source, wantError = `{`, datastore.ErrRepairRequired
			}
			parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(source)}
			if state == "malformed spec" {
				parent.Spec = json.RawMessage(authored)
			}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			column, value := "", any(nil)
			switch state {
			case "malformed spec":
				column, value = "spec", source
			case "missing spec":
				column, wantError = "spec", datastore.ErrProjectionNotReady
			case "stale version":
				column, value, wantError = "resource_version", "8", datastore.ErrConflict
			case "terminating":
				column, value, wantError = "deletion_timestamp", parent.CreationTimestamp.Add(time.Second), datastore.ErrConflict
			case "retired":
				column, value, wantError = "translation_retired", true, datastore.ErrProjectionNotReady
			}
			if column != "" {
				applied, err := session.Query(`UPDATE products_by_key SET `+column+`=?
					WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
					value, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID)), "7").
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			actual, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), second, parent.Namespace, parent.Name, key, "7")
			if wantError != nil {
				require.ErrorIs(t, err, wantError)
				require.Nil(t, actual)
				return
			}
			require.NoError(t, err)
			require.Equal(t, parent.UID, actual.Parent.UID)
			require.Equal(t, "7", actual.Parent.ResourceVersion)
			require.Equal(t, namespace.UID, actual.Parent.TranslationTargetSource.NamespaceUID)
			require.Empty(t, actual.Parent.Spec)
			require.Empty(t, actual.Parent.Body)
			require.Empty(t, actual.Parent.Status)
			if state == "no axes" {
				require.Empty(t, actual.Options)
				return
			}
			require.Equal(t, []catalog.ProductOptionKeySet{{OptionKey: "color", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"black"}}}, actual.Options)
			change := func(spec, from, to string) {
				applied, err := session.Query(`UPDATE products_by_key SET spec=?,resource_version=?
					WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
					spec, to, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID)), from).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			change(`{"options":[{"key":"color","inline":{"title":"Renamed","dataType":"Choice","values":[{"key":"black","title":"Renamed"}]}}]}`, "7", "8")
			stale, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), first, parent.Namespace, parent.Name, key, "7")
			require.ErrorIs(t, err, datastore.ErrConflict)
			require.Nil(t, stale)
			renamed, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), first, parent.Namespace, parent.Name, key, "8")
			require.NoError(t, err)
			require.Equal(t, actual.CompatibilityHash, renamed.CompatibilityHash, "titles do not change key compatibility")
			require.Equal(t, "8", renamed.Parent.ResourceVersion, "compatibility equality does not certify old material")
			change(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"white","title":"White"}]}}]}`, "8", "9")
			removed, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), second, parent.Namespace, parent.Name, key, "9")
			require.NoError(t, err)
			require.NotEqual(t, actual.CompatibilityHash, removed.CompatibilityHash)
			_, _, err = catalog.ResolveProductVariantOptionKeys(removed.Options, []catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
			require.Error(t, err)
			change(authored, "9", "10")
			restored, err := scylla.ReadProductVariantRelationParentOptionsForTest(t.Context(), first, parent.Namespace, parent.Name, key, "10")
			require.NoError(t, err)
			require.Equal(t, actual.CompatibilityHash, restored.CompatibilityHash)
			require.Equal(t, "10", restored.Parent.ResourceVersion)
		})
	}
}

func TestProductVariantNativeCooperatingProductStatus(t *testing.T) {
	first, second := newTestStores(t)
	for _, state := range []string{"unconverted", "stable", "pending variant"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-status-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`)}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable,
				BlockingCount: 1, ResourceVersion: "7", CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing}
			if state != "unconverted" {
				initial := *head
				initial.BlockingCount, initial.CoverageEpoch, initial.CoveragePhase = 0, "", ""
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, &initial))
				head.Epoch = 2
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, &initial, head))
			}
			if state == "pending variant" {
				pending := *head
				mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(),
					Identity: datastore.ProductVariantIdentity{Namespace: namespace.Name, Name: "variant", UID: uuid.NewString()},
					Kind:     datastore.ProductVariantMutationStatus, ExpectedResourceVersion: "7", NextResourceVersion: "8",
					ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: strings.Repeat("a", 64)}
				require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, head.Epoch, datastore.ProductVariantRelationIntent{
					Mutation: mutation, ParentResourceVersion: "7",
				}))
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, head, &pending))
				head = &pending
			}
			actual, err := second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, datastore.ProductStatusPatch{
				ResourceVersion: "7", Conditions: []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse,
					ObservedGeneration: 3, Reason: "Revalidating"}},
			})
			if state == "pending variant" {
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.Nil(t, actual)
				retained, err := first.GetProduct(t.Context(), parent.UID)
				require.NoError(t, err)
				require.Equal(t, "7", retained.ResourceVersion, "pending child work must fence the parent source CAS")
			} else {
				require.NoError(t, err)
				require.Equal(t, "8", actual.ResourceVersion)
				require.Equal(t, int64(3), actual.Generation)
			}
			if state != "unconverted" {
				saved, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
				require.NoError(t, err)
				if state == "stable" {
					require.Equal(t, "8", saved.ResourceVersion)
					require.Greater(t, saved.Epoch, head.Epoch)
					require.Equal(t, datastore.ProductVariantRelationStable, saved.Phase)
					require.Empty(t, saved.Intent)
				} else {
					require.Equal(t, head, saved)
				}
				require.Equal(t, int64(1), saved.BlockingCount)
			}
		})
	}
}

func nativeProductVariantParentMaintenanceCursor(t *testing.T, session *gocql.Session, key datastore.ProductVariantRelationKey) {
	t.Helper()
	cursor, err := json.Marshal(struct{ Version, Shard int }{
		Version: 1, Shard: scylla.PendingProductVariantRelationShardForTest(key),
	})
	require.NoError(t, err)
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
		(scope,namespace_uid,cursor) VALUES ('VariantParentMutations',?,?)`, root, string(cursor)).Exec())
}

func TestProductVariantNativeParentMaintenanceProgress(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, fault := range []string{"before recovery", "before checkpoint", "after checkpoint", "captured recovery"} {
		t.Run(fault, func(t *testing.T) {
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
			pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
			require.NoError(t, err)
			late, err := scylla.SnapshotProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
			require.NoError(t, err)
			nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
			other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			var restore func()
			switch fault {
			case "before recovery":
				restore = scylla.FailMutationBeforeForTest(second, "recover-variant-parent-mutation")
			case "before checkpoint":
				restore = scylla.FailMutationBeforeForTest(second, "advance-variant-parent-mutations")
			case "after checkpoint":
				restore = scylla.FailMutationAfterForTest(second, "advance-variant-parent-mutations")
			case "captured recovery":
				restore = scylla.RunMutationBeforeForTest(second, "recover-variant-parent-mutation", func() {
					require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
				})
			}
			worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			err = worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			restore()
			if fault == "captured recovery" {
				require.ErrorIs(t, err, datastore.ErrConflict)
			} else {
				require.ErrorContains(t, err, "injected failure")
			}
			current, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			if fault == "before recovery" {
				require.Equal(t, pending, current, "failed discovery consumption must retain the operation")
			}
			for range 64 {
				require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
				current, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
				require.NoError(t, err)
				if current.Phase == datastore.ProductVariantRelationStable {
					break
				}
			}
			require.Equal(t, datastore.ProductVariantRelationStable, current.Phase)
			require.Greater(t, current.Epoch, pending.Epoch)
			require.Equal(t, head.BlockingCount, current.BlockingCount)
			require.Empty(t, current.OperationID)
			actual, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, actual, "prepared recovery preserves the complete accepted envelope")
			applied, err := late()
			require.NoError(t, err)
			require.False(t, applied, "actor replacement and lost checkpoints cannot revive the canceled writer")
		})
	}
	t.Run("invalid continuation remains derived work", func(t *testing.T) {
		parent, head, _ := nativeProductVariantParentUpdateFixture(t, first)
		root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
		for _, raw := range []string{
			`{"Version":99,"Shard":0}`,
			`{"Version":1,"Shard":64}`,
			`{"Version":1,"Shard":0,"Unknown":true}`,
			`{"Version":1,"Shard":0,"After":{"NamespaceUID":"","ProductUID":""}}`,
			strings.Repeat("x", 4097),
		} {
			require.NoError(t, session.Query(`INSERT INTO translation_target_maintenance_cursors_by_namespace
				(scope,namespace_uid,cursor) VALUES ('VariantParentMutations',?,?)`, root, raw).Exec())
			worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
			var saved string
			require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
				WHERE scope='VariantParentMutations' AND namespace_uid=?`, root).Scan(&saved))
			var cursor struct {
				Version, Shard int
				After          *datastore.ProductVariantRelationKey
			}
			require.NoError(t, json.Unmarshal([]byte(saved), &cursor))
			require.Equal(t, 1, cursor.Version)
			require.Zero(t, cursor.Shard)
			require.Nil(t, cursor.After)
			retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, head, retained)
			actual, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, actual)
		}
	})
	t.Run("unknown intent cannot authorize automatic recovery", func(t *testing.T) {
		parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
		pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
		require.NoError(t, err)
		unknown := strings.TrimSuffix(string(pending.Intent), "}") + `,"Unknown":true}`
		args := []any{gocql.UUID(uuid.MustParse(head.Key.NamespaceUID)), gocql.UUID(uuid.MustParse(head.Key.ProductUID))}
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET intent=?
			WHERE namespace_uid=? AND product_uid=?`, append([]any{unknown}, args...)...).Exec())
		nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
		worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
		var phase, operation, intent string
		var epoch int64
		require.NoError(t, session.Query(`SELECT phase,epoch,operation_id,intent FROM product_variant_relation_heads_by_product
			WHERE namespace_uid=? AND product_uid=?`, args...).Scan(&phase, &epoch, &operation, &intent))
		require.Equal(t, string(pending.Phase), phase)
		require.Equal(t, int64(pending.Epoch), epoch)
		require.Equal(t, pending.OperationID, operation)
		require.Equal(t, unknown, intent)
		actual, err := first.GetProduct(t.Context(), parent.UID)
		require.NoError(t, err)
		require.Equal(t, parent, actual)
		require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET intent=?
			WHERE namespace_uid=? AND product_uid=?`, append([]any{string(pending.Intent)}, args...)...).Exec())
		other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
		for range 64 {
			require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
		}
		settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
		require.NoError(t, err)
		require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
	})
}

func TestProductVariantNativeParentMaintenanceHeldWork(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	earlier, later := uuid.NewString(), uuid.NewString()
	for scylla.PendingProductVariantRelationShardForTest(datastore.ProductVariantRelationKey{ProductUID: earlier}) !=
		scylla.PendingProductVariantRelationShardForTest(datastore.ProductVariantRelationKey{ProductUID: later}) {
		later = uuid.NewString()
	}
	if earlier > later {
		earlier, later = later, earlier
	}
	parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
		parent.UID = earlier
	})
	held, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
	require.NoError(t, err)
	healthy, healthyHead, next := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
		parent.UID = later
	})
	_, err = scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, healthy, next)
	require.NoError(t, err)
	require.NoError(t, session.Query(`UPDATE products_by_key SET body='unproved envelope'
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
		gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	require.ErrorIs(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()), datastore.ErrRepairRequired)
	retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, held, retained)
	unprocessed, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, healthyHead.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_UPDATE"), unprocessed.Phase,
		"one turn cannot recover the lookahead head")
	other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, healthyHead.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase, "held work cannot starve the next key")
	retained, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, held, retained)
	require.NoError(t, session.Query(`UPDATE products_by_key SET body=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, parent.Body, parent.Namespace, parent.CreationTimestamp,
		gocql.UUID(uuid.MustParse(parent.UID))).Exec())
	for range 64 {
		require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	}
	settled, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase, "held work is revisited after a bounded shard cycle")

	pending := *settled
	mutation := datastore.ProductVariantMutationIntent{
		OperationID: uuid.NewString(),
		Identity:    datastore.ProductVariantIdentity{Namespace: parent.Namespace, Name: "child", UID: uuid.NewString()},
		Kind:        datastore.ProductVariantMutationStatus, ExpectedResourceVersion: "7", NextResourceVersion: "8",
		ParentUID: parent.UID, ParentEpoch: settled.Epoch + 1, CandidateDigest: strings.Repeat("a", 64),
	}
	require.NoError(t, datastore.ReserveProductVariantRelation(&pending, head.Key, settled.Epoch,
		datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: settled.ResourceVersion}))
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, settled, &pending))
	nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
	require.NoError(t, other.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	retained, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, &pending, retained, "parent recovery must not take over a Variant-owned operation")
}

func TestProductVariantNativeParentMaintenanceMalformedHead(t *testing.T) {
	for _, position := range []string{"candidate", "lookahead"} {
		t.Run(position, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			earlier, later := uuid.NewString(), uuid.NewString()
			for scylla.PendingProductVariantRelationShardForTest(datastore.ProductVariantRelationKey{ProductUID: earlier}) !=
				scylla.PendingProductVariantRelationShardForTest(datastore.ProductVariantRelationKey{ProductUID: later}) {
				later = uuid.NewString()
			}
			if earlier > later {
				earlier, later = later, earlier
			}
			badUID, healthyUID := earlier, later
			if position == "lookahead" {
				badUID, healthyUID = later, earlier
			}
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
				parent.UID = badUID
			})
			pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
			require.NoError(t, err)
			healthy, healthyHead, next := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
				parent.UID = healthyUID
			})
			_, err = scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, healthy, next)
			require.NoError(t, err)
			unknown := strings.TrimSuffix(string(pending.Intent), "}") + `,"Unknown":true}`
			args := []any{gocql.UUID(uuid.MustParse(head.Key.NamespaceUID)), gocql.UUID(uuid.MustParse(head.Key.ProductUID))}
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET intent=?
				WHERE namespace_uid=? AND product_uid=?`, append([]any{unknown}, args...)...).Exec())
			_, _, err = scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), second,
				scylla.PendingProductVariantRelationShardForTest(head.Key), nil, 1)
			require.ErrorIs(t, err, datastore.ErrRepairRequired, "the qualified page must still reject malformed authority, including lookahead")
			nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
			worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			err = worker.RecoverTranslationTargetMaintenanceTurn(t.Context())
			if position == "candidate" {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				unprocessed, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, healthyHead.Key)
				require.NoError(t, err)
				require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_UPDATE"), unprocessed.Phase)
			} else {
				require.NoError(t, err, "malformed lookahead cannot prevent recovery of a healthy candidate")
			}
			other := first.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			err = other.RecoverTranslationTargetMaintenanceTurn(t.Context())
			if position == "candidate" {
				require.NoError(t, err, "a held malformed head cannot starve the next key after actor replacement")
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
			settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, healthyHead.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			var phase, operation, intent string
			var epoch int64
			require.NoError(t, session.Query(`SELECT phase,epoch,operation_id,intent FROM product_variant_relation_heads_by_product
				WHERE namespace_uid=? AND product_uid=?`, args...).Scan(&phase, &epoch, &operation, &intent))
			require.Equal(t, string(pending.Phase), phase)
			require.Equal(t, int64(pending.Epoch), epoch)
			require.Equal(t, pending.OperationID, operation)
			require.Equal(t, unknown, intent)
			actual, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, actual, "unknown authority must never authorize source mutation")
			require.NoError(t, session.Query(`UPDATE product_variant_relation_heads_by_product SET intent=?
				WHERE namespace_uid=? AND product_uid=?`, append([]any{string(pending.Intent)}, args...)...).Exec())
			for range 64 {
				require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			}
			settled, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase, "a protected head must remain discoverable for a later bounded cycle")
		})
	}
}

func TestProductVariantNativeParentClockGrantCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, state := range []string{"idle", "absent", "late idle"} {
		t.Run(state, func(t *testing.T) {
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
			pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
			require.NoError(t, err)
			if state == "absent" {
				require.NoError(t, session.Query(`DELETE FROM translation_target_mutations_by_namespace WHERE namespace=?`, parent.Namespace).Exec())
			}
			read := func() []map[string]any {
				source := make(map[string]any)
				require.NoError(t, session.Query(`SELECT * FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, mustTranslationUUID(t, parent.UID)).Consistency(gocql.Serial).MapScan(source))
				clock := make(map[string]any)
				err := session.Query(`SELECT translation_epoch,translation_owner,translation_coverage_epoch,writetime(translation_epoch),writetime(translation_owner)
					FROM translation_target_mutations_by_namespace WHERE namespace=?`, parent.Namespace).Consistency(gocql.Serial).MapScan(clock)
				if err == gocql.ErrNotFound {
					clock = nil
				} else {
					require.NoError(t, err)
				}
				return []map[string]any{source, clock}
			}
			before := read()
			publish := func() (bool, error) {
				return scylla.CompareProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
			}
			requireProductVariantRetainedCASAdmission(t, first, session, func() (bool, error) {
				restore := func() {}
				if state == "late idle" {
					root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
					var control string
					require.NoError(t, session.Query(`SELECT cursor FROM translation_target_maintenance_cursors_by_namespace
						WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Scan(&control))
					require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
						WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
					restore = scylla.RunMutationBeforeForTest(second, "reserve-target-source", func() {
						require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
							WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, control, root).Exec())
					})
				}
				applied, err := publish()
				restore()
				require.Equal(t, before, read(), "COPY cannot initialize or grant a captured cooperating parent clock")
				return applied, err
			})
			held, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, pending, held)
			applied, err := publish()
			require.NoError(t, err)
			require.True(t, applied)
			current, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, candidate.ResourceVersion, current.ResourceVersion)
			require.Equal(t, candidate.Spec, current.Spec)
			closed, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, closed.Phase)
			require.Empty(t, closed.OperationID)
			applied, err = scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
			require.Error(t, err)
			require.False(t, applied, "captured old source permission cannot republish after QUIESCING settlement")
		})
	}
}

func TestProductVariantNativeParentClockRecoveryCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, state := range []string{"owned abort", "owned commit", "idle abort", "missing clock"} {
		t.Run(state, func(t *testing.T) {
			parent, head, _ := nativeProductVariantParentUpdateFixture(t, first)
			patch := datastore.ProductStatusPatch{ResourceVersion: parent.ResourceVersion}
			step := "commit-target-source"
			if state == "owned commit" {
				step = "finish-parent-status"
			}
			restore := scylla.FailMutationBeforeForTest(first, step)
			_, err := first.UpdateProductStatus(t.Context(), parent.Namespace, parent.Name, patch)
			restore()
			require.Error(t, err)
			pending, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_STATUS"), pending.Phase)
			var late func() (bool, error)
			if state != "owned commit" {
				late, err = scylla.SnapshotProductVariantParentStatusForTest(t.Context(), first, head.Key, patch)
				require.NoError(t, err)
			}
			switch state {
			case "idle abort":
				require.NoError(t, session.Query(`UPDATE translation_target_mutations_by_namespace SET translation_owner='' WHERE namespace=?`,
					parent.Namespace).Exec())
			case "missing clock":
				require.NoError(t, session.Query(`DELETE FROM translation_target_mutations_by_namespace WHERE namespace=?`, parent.Namespace).Exec())
			}
			read := func() []map[string]any {
				source := make(map[string]any)
				require.NoError(t, session.Query(`SELECT * FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, mustTranslationUUID(t, parent.UID)).Consistency(gocql.Serial).MapScan(source))
				clock := make(map[string]any)
				err := session.Query(`SELECT translation_epoch,translation_owner,translation_coverage_epoch,writetime(translation_epoch)
					FROM translation_target_mutations_by_namespace WHERE namespace=?`, parent.Namespace).Consistency(gocql.Serial).MapScan(clock)
				if err == gocql.ErrNotFound {
					clock = nil
				} else {
					require.NoError(t, err)
				}
				return []map[string]any{source, clock}
			}
			before := read()
			recover := func() (bool, error) {
				return scylla.RecoverProductVariantParentMutationForTest(t.Context(), second, pending)
			}
			requireProductVariantRetainedCASAdmission(t, first, session, func() (bool, error) {
				applied, err := recover()
				require.Equal(t, before, read(), "COPY cannot initialize, revoke or release a cooperating parent clock")
				if state == "owned abort" || state == "owned commit" {
					sharedErr := first.(interface {
						RecoverTranslationTargetMutation(context.Context, string) error
					}).RecoverTranslationTargetMutation(t.Context(), head.Key.NamespaceUID)
					require.Equal(t, before, read(), "shared clock recovery must retain cooperating Product ownership under COPY")
					require.ErrorIs(t, sharedErr, err)
				}
				return applied, err
			})
			held, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, pending, held)
			committed, err := recover()
			require.NoError(t, err)
			require.Equal(t, state == "owned commit", committed)
			closed, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, closed.Phase)
			require.Empty(t, closed.OperationID)
			committed, err = scylla.RecoverProductVariantParentMutationForTest(t.Context(), first, pending)
			require.NoError(t, err)
			require.Equal(t, state == "owned commit", committed)
			retried, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
			require.NoError(t, err)
			require.Equal(t, closed, retried)
			if late != nil {
				applied, err := late()
				require.NoError(t, err)
				require.False(t, applied, "QUIESCING recovery still fences the captured old source CAS")
			}
		})
	}
}

func TestProductVariantNativeParentStatusRecovery(t *testing.T) {
	// Pending shards are global; unrelated fixtures deliberately retain corrupt heads.
	first, second, session := newIsolatedTestStores(t)
	for _, interruption := range []string{"commit-target-source", "finish-parent-status", "release-target-source"} {
		t.Run(interruption, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-recovery-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`)}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
			patch := datastore.ProductStatusPatch{ResourceVersion: "7", Conditions: []catalog.Condition{
				{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, ObservedGeneration: 3, Reason: "Revalidating"},
			}}
			restore := scylla.FailMutationBeforeForTest(first, interruption)
			actual, err := first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
			restore()
			require.Error(t, err)
			require.Nil(t, actual)
			pending, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
			require.NoError(t, err)
			var late func() (bool, error)
			if interruption == "commit-target-source" {
				late, err = scylla.SnapshotProductVariantParentStatusForTest(t.Context(), second, key, patch)
				require.NoError(t, err)
			}
			if interruption == "release-target-source" {
				require.Equal(t, datastore.ProductVariantRelationStable, pending.Phase)
				require.Equal(t, "8", pending.ResourceVersion)
				require.NoError(t, second.(interface {
					RecoverTranslationTargetMutation(context.Context, string) error
				}).RecoverTranslationTargetMutation(t.Context(), namespace.UID))
			} else {
				require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_STATUS"), pending.Phase)
				require.NotEmpty(t, pending.OperationID)
				require.Eventually(t, func() bool {
					found, _, err := scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), second,
						scylla.PendingProductVariantRelationShardForTest(key), nil, 250)
					if err != nil {
						return false
					}
					for _, item := range found {
						if item.Key == key {
							return item.OperationID == pending.OperationID
						}
					}
					return false
				}, 5*time.Second, 20*time.Millisecond, "parent work must share bounded pending-head discovery")
				nativeProductVariantParentMaintenanceCursor(t, session, key)
				worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			}
			settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			require.Empty(t, settled.OperationID)
			source, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, source.ResourceVersion, settled.ResourceVersion)
			require.Equal(t, int64(3), source.Generation)
			if late != nil {
				applied, err := late()
				require.NoError(t, err)
				require.False(t, applied, "recovery must fence a captured late parent source CAS before releasing the head")
				require.Equal(t, "7", source.ResourceVersion)
			} else {
				require.Equal(t, "8", source.ResourceVersion, "committed STATUS must not be rolled back")
			}
		})
	}
}

func TestProductVariantNativeParentStatusInterleaving(t *testing.T) {
	first, second := newTestStores(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-interleave-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`)}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	patch := datastore.ProductStatusPatch{ResourceVersion: "7", Conditions: []catalog.Condition{
		{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, ObservedGeneration: 3, Reason: "Revalidating"},
	}}
	restore := scylla.RunMutationBeforeForTest(first, "commit-target-source", func() {
		actual, err := second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
		assert.ErrorIs(t, err, datastore.ErrConflict)
		assert.Nil(t, actual)
		pending, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
		if !assert.NoError(t, err) {
			return
		}
		candidate := *pending
		mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(),
			Identity: datastore.ProductVariantIdentity{Namespace: namespace.Name, Name: "variant", UID: uuid.NewString()},
			Kind:     datastore.ProductVariantMutationStatus, ExpectedResourceVersion: "7", NextResourceVersion: "8",
			ParentUID: parent.UID, ParentEpoch: candidate.Epoch + 1, CandidateDigest: strings.Repeat("a", 64)}
		assert.ErrorIs(t, datastore.ReserveProductVariantRelation(&candidate, key, pending.Epoch,
			datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "7"}), datastore.ErrConflict)
	})
	actual, err := first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	restore()
	require.NoError(t, err)
	require.Equal(t, "8", actual.ResourceVersion)
	actual.Spec = json.RawMessage(`{"title":"Not yet guarded"}`)
	actual.ResourceVersion = "9"
	require.ErrorIs(t, second.UpdateProduct(t.Context(), actual, "8"), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, second.DeleteProductWithResourceVersion(t.Context(), actual.UID, "8"), datastore.ErrProjectionNotReady)
}

func TestProductVariantNativeParentOwnerReferencesCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, state := range []string{"absent", "older", "nullable"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-copy-owners-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			ownerUID := uuid.NewString()
			references, err := json.Marshal([]catalog.OwnerReference{{APIVersion: "storage.gitstore.dev/v1beta1",
				Kind: "Repository", Name: "repository", UID: ownerUID, BlockOwnerDeletion: true}})
			require.NoError(t, err)
			parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
				OwnerReferences: references}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			late, err := scylla.SnapshotProductVariantParentOwnerReferencesForTest(t.Context(), second, parent.UID)
			require.NoError(t, err)
			key := []any{namespace.Name, ownerUID, parent.UID}
			where := ` WHERE namespace=? AND repository_id='' AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?`
			switch state {
			case "absent":
				require.NoError(t, session.Query(`DELETE FROM owner_reference_dependents`+where, key...).Exec())
			case "older":
				require.NoError(t, session.Query(`UPDATE owner_reference_dependents SET resource_version='6',name='old'`+where, key...).Exec())
			case "nullable":
				require.NoError(t, session.Query(`UPDATE owner_reference_dependents SET resource_version=null,name=null`+where, key...).Exec())
			}
			read := func() map[string]any {
				row := make(map[string]any)
				err := session.Query(`SELECT name,resource_version,writetime(resource_version) FROM owner_reference_dependents`+where,
					key...).Consistency(gocql.Serial).MapScan(row)
				if err == gocql.ErrNotFound {
					return nil
				}
				require.NoError(t, err)
				return row
			}
			before := read()
			requireProductVariantRetainedCASAdmission(t, first, session, func() (bool, error) {
				err := late()
				require.Equal(t, before, read(), "COPY must preserve derived owner membership and metadata")
				return err == nil, err
			})
			require.NoError(t, late())
			closed := read()
			require.Equal(t, "7", closed["resource_version"])
			require.Equal(t, parent.Name, closed["name"])
			retry, err := scylla.SnapshotProductVariantParentOwnerReferencesForTest(t.Context(), first, parent.UID)
			require.NoError(t, err)
			require.NoError(t, retry())
			require.Equal(t, closed, read(), "matched retry remains read-only")
			require.NoError(t, session.Query(`UPDATE owner_reference_dependents SET resource_version='8'`+where, key...).Exec())
			newer := read()
			require.NoError(t, late())
			require.Equal(t, newer, read(), "captured old publisher cannot regress newer metadata")
		})
	}
}

func TestProductVariantNativeParentStatusOwnerReferences(t *testing.T) {
	first, second := newTestStores(t)
	raw := newRawSession(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-owners-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	ownerUID := uuid.NewString()
	references, err := json.Marshal([]catalog.OwnerReference{{APIVersion: "storage.gitstore.dev/v1beta1",
		Kind: "Repository", Name: "repository", UID: ownerUID, BlockOwnerDeletion: true}})
	require.NoError(t, err)
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
		OwnerReferences: references}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	_, err = first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name,
		datastore.ProductStatusPatch{ResourceVersion: "7", OwnerReferences: json.RawMessage(`[]`)})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "membership changes must wait for their cooperating adapter")
	patch := datastore.ProductStatusPatch{ResourceVersion: "7"}
	actual, err := first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	require.NoError(t, err)
	require.Equal(t, "8", actual.ResourceVersion)
	late, err := scylla.SnapshotProductVariantParentOwnerReferencesForTest(t.Context(), second, parent.UID)
	require.NoError(t, err)
	patch.ResourceVersion = "8"
	_, err = second.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	require.NoError(t, err)
	require.NoError(t, late())
	var version string
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM owner_reference_dependents WHERE namespace=? AND repository_id='' AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?",
		namespace.Name, ownerUID, parent.UID,
	).Consistency(gocql.Serial).Scan(&version))
	require.Equal(t, "9", version, "a captured old publisher must not regress newer owner metadata")
	require.NoError(t, raw.Query(
		"UPDATE owner_reference_dependents SET resource_version=null,name=null WHERE namespace=? AND repository_id='' AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?",
		namespace.Name, ownerUID, parent.UID,
	).Exec())
	patch.ResourceVersion = "9"
	_, err = first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, patch)
	require.NoError(t, err, "nullable derived metadata must converge without manual repair")
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM owner_reference_dependents WHERE namespace=? AND repository_id='' AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?",
		namespace.Name, ownerUID, parent.UID,
	).Consistency(gocql.Serial).Scan(&version))
	require.Equal(t, "10", version)
}

func TestProductVariantNativeParentStatusChangedSource(t *testing.T) {
	first, second := newTestStores(t)
	raw := newRawSession(t)
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-corrupt-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, first.CreateNamespace(t.Context(), namespace))
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`)}
	require.NoError(t, first.CreateProduct(t.Context(), parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, head))
	restore := scylla.RunMutationBeforeForTest(first, "commit-target-source", func() {
		assert.NoError(t, raw.Query(
			"UPDATE products_by_key SET spec=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
			`{"title":"Unversioned authority change"}`, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID)),
		).Exec())
	})
	actual, err := first.UpdateProductStatus(t.Context(), namespace.Name, parent.Name, datastore.ProductStatusPatch{ResourceVersion: "7"})
	restore()
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, actual)
	pending, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_STATUS"), pending.Phase,
		"candidate DTOs are not authoritative completion proof")
	_, err = scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, pending.Epoch, pending.OperationID)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
	require.NoError(t, err)
	require.Equal(t, pending, retained, "an authoritative conflict must not be guessed away")
}

func nativeProductVariantParentUpdateFixture(t *testing.T, store datastore.Datastore, customize ...func(*datastore.Product)) (*datastore.Product, *datastore.ProductVariantRelationHead, *datastore.Product) {
	t.Helper()
	namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-update-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "7", Generation: 3,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
		Body: "Original", Status: json.RawMessage(`{"conditions":[]}`)}
	for _, customize := range customize {
		customize(parent)
	}
	require.NoError(t, store.CreateProduct(t.Context(), parent))
	parent, err := store.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	head := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, nil, head))
	serving := *head
	serving.Epoch, serving.BlockingCount = 2, 1
	serving.CoverageEpoch, serving.CoveragePhase = uuid.NewString(), datastore.ProductVariantRelationServing
	if parent.DeletionTimestamp != nil {
		serving.Phase = datastore.ProductVariantRelationTerminating
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &serving))
	saved, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), store, head.Key)
	require.NoError(t, err)
	candidate := *parent
	candidate.ResourceVersion, candidate.Generation = "8", 4
	candidate.Spec, candidate.Body = json.RawMessage(`{"title":"Changed parent"}`), "Changed"
	candidate.Labels = map[string]string{"app": "catalog"}
	return parent, saved, &candidate
}

func TestProductVariantNativeParentQuiescingAdmission(t *testing.T) {
	for _, state := range []string{"update", "status", "termination", "removal"} {
		t.Run(state, func(t *testing.T) {
			first, second, session := newIsolatedTestStores(t)
			begin := prepareProductVariantNativeQuiescence(t, first, session)
			fixture := func() (*datastore.Product, *datastore.ProductVariantRelationHead, *datastore.Product) {
				if state == "removal" {
					parent, head := nativeProductVariantParentRemovalFixture(t, first)
					return parent, head, parent
				}
				parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
				if state == "termination" {
					candidate = nativeProductVariantParentTerminationCandidate(parent)
				}
				return parent, head, candidate
			}
			prepare := func(parent *datastore.Product, candidate *datastore.Product, key datastore.ProductVariantRelationKey, interrupt bool) (*datastore.ProductVariantRelationHead, error) {
				switch state {
				case "update":
					return scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
				case "termination":
					return scylla.PrepareProductVariantParentTerminationForTest(t.Context(), first, parent, candidate)
				case "removal":
					return scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
				default:
					restore := func() {}
					if interrupt {
						restore = scylla.FailMutationBeforeForTest(first, "finish-parent-status")
					}
					_, err := first.UpdateProductStatus(t.Context(), parent.Namespace, parent.Name,
						datastore.ProductStatusPatch{ResourceVersion: parent.ResourceVersion})
					restore()
					if err == nil || !strings.Contains(err.Error(), "injected failure") {
						return nil, err
					}
					return scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, key)
				}
			}
			parent, head, candidate := fixture()
			pending, err := prepare(parent, candidate, head.Key, true)
			require.NoError(t, err)
			require.NotNil(t, pending)
			if state != "status" {
				step := "finish-parent-" + state
				restore := scylla.FailMutationBeforeForTest(first, step)
				switch state {
				case "update":
					_, err = scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
				case "termination":
					_, err = scylla.CompareProductVariantParentTerminationForTest(t.Context(), first, pending, candidate)
				case "removal":
					_, err = scylla.CompareProductVariantParentRemovalForTest(t.Context(), first, pending, parent)
				}
				restore()
				require.ErrorContains(t, err, "injected failure")
			}
			quietParent, quietHead, quietCandidate := fixture()
			var unguarded *datastore.Product
			if state == "status" {
				unguarded = &datastore.Product{UID: uuid.NewString(), Namespace: quietParent.Namespace, Name: "unguarded",
					APIVersion: parent.APIVersion, Kind: "Product", ResourceVersion: "7", Generation: 1,
					CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Unguarded"}`)}
				require.NoError(t, first.CreateProduct(t.Context(), unguarded))
			}
			readSource := func() map[string]any {
				row := make(map[string]any)
				require.NoError(t, session.Query(`SELECT * FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					quietParent.Namespace, quietParent.CreationTimestamp, mustTranslationUUID(t, quietParent.UID)).
					Consistency(gocql.Serial).MapScan(row))
				return row
			}
			before := readSource()
			captured := false
			restore := scylla.RunMutationBeforeForTest(first, "reserve-variant-parent-mutation", func() {
				captured = true
				begin()
			})
			newOwner, err := prepare(quietParent, quietCandidate, quietHead.Key, false)
			restore()
			require.True(t, captured, "establish QUIESCING after new parent work was prepared but before its CAS")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "QUIESCING cannot admit new parent ownership")
			require.Nil(t, newOwner)
			newOwner, err = prepare(quietParent, quietCandidate, quietHead.Key, false)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "an existing barrier refuses preparation")
			require.Nil(t, newOwner)
			actualHead, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, quietHead.Key)
			require.NoError(t, err)
			require.Equal(t, quietHead, actualHead)
			require.Equal(t, before, readSource(), "refusal preserves complete parent authority")
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), second, pending, pending),
				"an admitted owner's exact relation-CAS retry remains read-only")
			_, err = scylla.RecoverProductVariantRelationForTest(t.Context(), second, head.Key, pending.Epoch, pending.OperationID)
			require.NoError(t, err, "an admitted parent owner remains recoverable during QUIESCING")
			settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Empty(t, settled.OperationID)
			if state == "removal" {
				require.Equal(t, datastore.ProductVariantRelationRemoved, settled.Phase)
			} else {
				require.Equal(t, "8", settled.ResourceVersion)
			}
			if unguarded != nil {
				current, err := second.UpdateProductStatus(t.Context(), unguarded.Namespace, unguarded.Name,
					datastore.ProductStatusPatch{ResourceVersion: "7"})
				require.NoError(t, err, "Products without a Variant relation head preserve ordinary status behavior")
				require.Equal(t, "8", current.ResourceVersion)
			}
		})
	}
}

func TestProductVariantNativeParentPublicationCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, state := range []string{"update", "status", "termination", "removal"} {
		t.Run(state, func(t *testing.T) {
			var parent, candidate *datastore.Product
			var head, pending *datastore.ProductVariantRelationHead
			var snapshot func(datastore.Datastore) (func() (bool, error), error)
			var err error
			switch state {
			case "removal":
				parent, head = nativeProductVariantParentRemovalFixture(t, first)
				pending, err = scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
				snapshot = func(store datastore.Datastore) (func() (bool, error), error) {
					return scylla.SnapshotProductVariantParentRemovalForTest(t.Context(), store, pending)
				}
			default:
				parent, head, candidate = nativeProductVariantParentUpdateFixture(t, first)
				switch state {
				case "update":
					pending, err = scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
					snapshot = func(store datastore.Datastore) (func() (bool, error), error) {
						return scylla.SnapshotProductVariantParentUpdateForTest(t.Context(), store, pending, candidate)
					}
				case "termination":
					candidate = nativeProductVariantParentTerminationCandidate(parent)
					pending, err = scylla.PrepareProductVariantParentTerminationForTest(t.Context(), first, parent, candidate)
					snapshot = func(store datastore.Datastore) (func() (bool, error), error) {
						return scylla.SnapshotProductVariantParentTerminationForTest(t.Context(), store, pending, candidate)
					}
				case "status":
					patch := datastore.ProductStatusPatch{ResourceVersion: parent.ResourceVersion, Conditions: []catalog.Condition{
						{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, ObservedGeneration: parent.Generation, Reason: "Revalidating"},
					}}
					restore := scylla.FailMutationBeforeForTest(first, "commit-target-source")
					_, prepareErr := first.UpdateProductStatus(t.Context(), parent.Namespace, parent.Name, patch)
					restore()
					require.ErrorContains(t, prepareErr, "injected failure")
					pending, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
					snapshot = func(store datastore.Datastore) (func() (bool, error), error) {
						return scylla.SnapshotProductVariantParentStatusForTest(t.Context(), store, head.Key, patch)
					}
				}
			}
			require.NoError(t, err)
			publish, err := snapshot(second)
			require.NoError(t, err)
			retry, err := snapshot(first)
			require.NoError(t, err)
			read := func() map[string]any {
				row := make(map[string]any)
				require.NoError(t, session.Query(`SELECT * FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, mustTranslationUUID(t, parent.UID)).MapScan(row))
				return row
			}
			receipt := func() map[string]any {
				row := make(map[string]any)
				err := session.Query(`SELECT * FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?`,
					mustTranslationUUID(t, parent.UID)).MapScan(row)
				if err == gocql.ErrNotFound {
					return nil
				}
				require.NoError(t, err)
				return row
			}
			before, beforeReceipt := read(), receipt()
			requireProductVariantRetainedCASAdmission(t, first, session, publish)
			require.Equal(t, before, read(), "COPY preserves the complete captured parent source")
			require.Equal(t, beforeReceipt, receipt(), "COPY cannot prepare parent UID retirement")
			heldHead, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
			require.NoError(t, err)
			require.Equal(t, pending, heldHead)
			applied, err := publish()
			require.NoError(t, err)
			require.True(t, applied)
			after := read()
			if state == "removal" {
				require.Equal(t, true, after["translation_retired"])
			} else {
				current, err := first.GetProduct(t.Context(), parent.UID)
				require.NoError(t, err)
				require.Equal(t, "8", current.ResourceVersion)
			}
			applied, err = retry()
			require.NoError(t, err)
			require.False(t, applied, "an independent captured retry cannot publish the old parent version")
			require.Equal(t, after, read())
		})
	}
}

func TestProductVariantNativeParentAuthoredPublication(t *testing.T) {
	first, second := newTestStores(t)
	parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
	pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_UPDATE"), pending.Phase)
	require.Equal(t, head.BlockingCount, pending.BlockingCount)
	listed := func(want bool) bool {
		found, _, err := scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), second,
			scylla.PendingProductVariantRelationShardForTest(head.Key), nil, 250)
		if err != nil {
			return false
		}
		for _, item := range found {
			if item.Key == head.Key {
				return want && item.OperationID == pending.OperationID
			}
		}
		return !want
	}
	require.Eventually(t, func() bool { return listed(true) }, 5*time.Second, 20*time.Millisecond)
	restore := scylla.RunMutationBeforeForTest(second, "commit-target-source", func() {
		actual, err := first.UpdateProductStatus(t.Context(), parent.Namespace, parent.Name,
			datastore.ProductStatusPatch{ResourceVersion: "7"})
		assert.ErrorIs(t, err, datastore.ErrConflict)
		assert.Nil(t, actual)
	})
	applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
	restore()
	require.NoError(t, err)
	require.True(t, applied)
	source, err := first.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, candidate, source)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
	require.Equal(t, "8", settled.ResourceVersion)
	require.Equal(t, head.BlockingCount, settled.BlockingCount)
	require.Equal(t, head.CoverageEpoch, settled.CoverageEpoch)
	require.Empty(t, settled.Intent)
	require.Eventually(t, func() bool { return listed(false) }, 5*time.Second, 20*time.Millisecond)
	applied, err = scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, applied)
}

func TestProductVariantNativeParentAuthoredOptionValidation(t *testing.T) {
	first, second := newTestStores(t)
	for _, change := range []string{"legacy candidate", "mixed candidate", "legacy current", "unreadable candidate"} {
		t.Run(change, func(t *testing.T) {
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
				parent.Spec = json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"red","title":"Red"}]}}]}`)
				if change == "legacy current" {
					parent.Spec = json.RawMessage(`{"options":[{"name":"Color","values":["Red"]}]}`)
				}
			})
			switch change {
			case "legacy candidate":
				candidate.Spec = json.RawMessage(`{"options":[{"name":"Color","values":["Red"]}]}`)
			case "mixed candidate":
				candidate.Spec = json.RawMessage(`{"options":[{"key":"color","name":"Color","inline":{"title":"Color","dataType":"Choice","values":[]}}]}`)
			case "unreadable candidate":
				candidate.Spec = json.RawMessage(`{"options":null}`)
			}
			pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), second, parent, candidate)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.Nil(t, pending)
			actual, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, actual)
			before, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, head, before, "refusal must precede relation ownership")
		})
	}
	t.Run("keyed edit", func(t *testing.T) {
		parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
			parent.Spec = json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"red","title":"Red"}]}}]}`)
		})
		candidate.Spec = json.RawMessage(strings.ReplaceAll(string(parent.Spec), `"red"`, `"blue"`))
		pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), second, parent, candidate)
		require.NoError(t, err)
		applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
		require.NoError(t, err)
		require.True(t, applied)
		actual, err := second.GetProduct(t.Context(), parent.UID)
		require.NoError(t, err)
		require.Equal(t, candidate, actual)
		settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
		require.NoError(t, err)
		require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
		require.Equal(t, candidate.ResourceVersion, settled.ResourceVersion)
		require.Equal(t, head.BlockingCount, settled.BlockingCount)
		require.Equal(t, head.CoverageEpoch, settled.CoverageEpoch)
		require.Empty(t, settled.Intent)
	})
}

func TestProductVariantNativeParentAuthoredPreflight(t *testing.T) {
	first, second := newTestStores(t)
	for _, change := range []string{"status", "owners", "repository", "identity", "birth", "finalizers", "termination", "generation", "version", "pending"} {
		t.Run(change, func(t *testing.T) {
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
			switch change {
			case "status":
				candidate.Status = json.RawMessage(`{"resolved":{"ready":true}}`)
			case "owners":
				candidate.OwnerReferences = json.RawMessage(`[]`)
			case "repository":
				candidate.RepositoryID = uuid.NewString()
			case "identity":
				candidate.Name = "changed"
			case "birth":
				candidate.CreationTimestamp = candidate.CreationTimestamp.Add(time.Second)
			case "finalizers":
				candidate.Finalizers = []string{"catalog.gitstore.dev/finalizer"}
			case "termination":
				now := time.Now().UTC().Truncate(time.Millisecond)
				candidate.DeletionTimestamp = &now
			case "generation":
				candidate.Generation = parent.Generation
			case "version":
				candidate.ResourceVersion = "9"
			case "pending":
				mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(),
					Identity: datastore.ProductVariantIdentity{Namespace: parent.Namespace, Name: "variant", UID: uuid.NewString()},
					Kind:     datastore.ProductVariantMutationStatus, ExpectedResourceVersion: "7", NextResourceVersion: "8",
					ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: strings.Repeat("a", 64)}
				pending := *head
				require.NoError(t, datastore.ReserveProductVariantRelation(&pending, head.Key, head.Epoch,
					datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "7"}))
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, head, &pending))
				head = &pending
			}
			prepared, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), second, parent, candidate)
			require.Error(t, err)
			require.Nil(t, prepared)
			retained, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, retained)
			saved, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, head, saved, "preflight refusal must not acquire parent ownership")
		})
	}
}

func TestProductVariantNativeParentAuthoredLegacyReplay(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	for _, legacyCurrent := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy candidate", true: "legacy current"}[legacyCurrent], func(t *testing.T) {
			legacy := json.RawMessage(`{"options":[{"name":"Color","values":["Red"]}]}`)
			parent, _, candidate := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
				if legacyCurrent {
					parent.Spec = legacy
				}
			})
			if !legacyCurrent {
				candidate.Spec = legacy
			}
			pending, err := scylla.PrepareUncheckedProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
			require.NoError(t, err, "model an intent retained from before keyed validation")
			frozen, err := scylla.SnapshotProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
			require.NoError(t, err)
			applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.False(t, applied)
			applied, err = frozen()
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.False(t, applied, "a retained source callback must not bypass keyed validation")
			source, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, source)
			retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, pending.Key)
			require.NoError(t, err)
			require.Equal(t, pending, retained, "a refused replay must retain ownership for guarded recovery")
			committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), first, pending.Key, pending.Epoch, pending.OperationID)
			require.NoError(t, err)
			require.False(t, committed, "recovery must abort an uncommitted legacy proposal, not convert or publish it")
			source, err = second.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, source)
			settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, pending.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			require.Equal(t, parent.ResourceVersion, settled.ResourceVersion)
			require.Equal(t, pending.BlockingCount, settled.BlockingCount)
			require.Equal(t, pending.CoverageEpoch, settled.CoverageEpoch)
			require.Empty(t, settled.Intent)
		})
	}
}

func TestProductVariantNativeParentAuthoredMetadata(t *testing.T) {
	first, second := newTestStores(t)
	parent, _, candidate := nativeProductVariantParentUpdateFixture(t, first)
	candidate.Spec, candidate.Body, candidate.Generation = parent.Spec, parent.Body, parent.Generation
	candidate.SourcePath = "moved/parent.md"
	pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
	require.NoError(t, err)
	applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
	require.NoError(t, err)
	require.True(t, applied)
	source, err := first.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, candidate, source)
	require.Equal(t, parent.Generation, source.Generation, "metadata/provenance-only writes preserve the shipped Generation baseline")
}

func TestProductVariantNativeParentAuthoredRecovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, interruption := range []string{"commit-target-source", "finish-parent-update", "release-target-source"} {
		t.Run(interruption, func(t *testing.T) {
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
			pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
			require.NoError(t, err)
			late, err := scylla.SnapshotProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
			require.NoError(t, err)
			restore := scylla.FailMutationBeforeForTest(first, interruption)
			_, err = scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
			restore()
			require.Error(t, err)
			if interruption == "release-target-source" {
				require.NoError(t, second.(interface {
					RecoverTranslationTargetMutation(context.Context, string) error
				}).RecoverTranslationTargetMutation(t.Context(), head.Key.NamespaceUID))
			} else {
				nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
				worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			}
			source, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			if interruption == "commit-target-source" {
				require.Equal(t, parent, source, "aborted parent publication must preserve all source fields")
			} else {
				require.Equal(t, candidate, source, "committed parent content must not be rolled back")
			}
			settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			require.Equal(t, source.ResourceVersion, settled.ResourceVersion)
			require.Equal(t, head.BlockingCount, settled.BlockingCount)
			applied, err := late()
			require.NoError(t, err)
			require.False(t, applied, "recovery must revoke a captured source CAS before releasing parent ownership")
		})
	}
}

func TestProductVariantNativeParentAuthoredAdmissionRecovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
	provider, supported := first.(datastore.ProductVariantOperationBudgetProvider)
	require.True(t, supported)
	var releases []func()
	for range 31 {
		_, release, err := provider.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(release)
		releases = append(releases, release)
	}
	pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
	require.NoError(t, err, "serial parent preparation must reuse the final admission")
	late, err := scylla.SnapshotProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
	require.NoError(t, err)
	_, release, err := provider.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(release)
	releases = append(releases, release)
	applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.False(t, applied)
	retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
	require.NoError(t, err)
	require.Equal(t, pending, retained, "overload must retain accepted parent ownership")
	source, err := second.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, parent, source)
	for _, release := range releases {
		release()
	}
	nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
	worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
	source, err = first.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, parent, source, "fresh-actor recovery must not invent a rejected publication")
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
	require.Equal(t, parent.ResourceVersion, settled.ResourceVersion)
	require.Equal(t, head.BlockingCount, settled.BlockingCount)
	require.Equal(t, head.CoverageEpoch, settled.CoverageEpoch)
	require.Empty(t, settled.Intent)
	applied, err = late()
	require.NoError(t, err)
	require.False(t, applied, "recovery must revoke the captured parent CAS before releasing ownership")
}

func TestProductVariantNativeParentAuthoredConcurrentPreparation(t *testing.T) {
	first, second := newTestStores(t)
	parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
	start := make(chan struct{})
	type outcome struct {
		head *datastore.ProductVariantRelationHead
		err  error
	}
	results := make(chan outcome, 2)
	for _, store := range []datastore.Datastore{first, second} {
		go func() {
			<-start
			pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), store, parent, candidate)
			results <- outcome{pending, err}
		}()
	}
	close(start)
	var winner *datastore.ProductVariantRelationHead
	for range 2 {
		result := <-results
		if result.err != nil {
			require.ErrorIs(t, result.err, datastore.ErrConflict)
		} else {
			require.Nil(t, winner, "one conditional parent owner must win")
			winner = result.head
		}
	}
	require.NotNil(t, winner)
	applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), second, winner, candidate)
	require.NoError(t, err)
	require.True(t, applied)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, "8", settled.ResourceVersion)
	require.Equal(t, head.BlockingCount, settled.BlockingCount)
}

func TestProductVariantNativeParentAuthoredChangedSource(t *testing.T) {
	first, second := newTestStores(t)
	raw := newRawSession(t)
	for _, change := range []string{"before publication", "after publication", "changed incarnation", "candidate substitution"} {
		t.Run(change, func(t *testing.T) {
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
			pending, err := scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
			require.NoError(t, err)
			late, err := scylla.SnapshotProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
			require.NoError(t, err)
			var proof string
			args := []any{parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))}
			require.NoError(t, raw.Query(
				"SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?", args...,
			).Consistency(gocql.Serial).Scan(&proof))
			corruptSpec := func() {
				assert.NoError(t, raw.Query(
					"UPDATE products_by_key SET spec=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
					append([]any{`{"title":"Unexpected same-version authority"}`}, args...)...,
				).Exec())
			}
			restore := func() {}
			switch change {
			case "before publication":
				corruptSpec()
			case "after publication":
				restore = scylla.RunMutationBeforeForTest(first, "finish-parent-update", corruptSpec)
			case "changed incarnation":
				require.NoError(t, raw.Query(
					"UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
					append([]any{`{"NamespaceUID":"` + uuid.NewString() + `"}`}, args...)...,
				).Exec())
			case "candidate substitution":
				changed := *candidate
				changed.Body = "Not the reserved candidate"
				applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, &changed)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.False(t, applied)
			}
			if change != "candidate substitution" {
				applied, err := scylla.CompareProductVariantParentUpdateForTest(t.Context(), first, pending, candidate)
				if change == "changed incarnation" {
					require.NoError(t, err)
					require.False(t, applied)
				} else {
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
					require.Equal(t, change == "after publication", applied)
				}
			}
			restore()
			if change != "candidate substitution" {
				_, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, head.Key, pending.Epoch, pending.OperationID)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
				require.NoError(t, err)
				require.Equal(t, pending, retained, "uncertain authority must retain its parent intent")
				if change == "changed incarnation" {
					require.NoError(t, raw.Query(
						"UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
						append([]any{proof}, args...)...,
					).Exec())
				} else {
					spec := parent.Spec
					if change == "after publication" {
						spec = candidate.Spec
					}
					require.NoError(t, raw.Query(
						"UPDATE products_by_key SET spec=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
						append([]any{string(spec)}, args...)...,
					).Exec())
				}
			}
			committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, head.Key, pending.Epoch, pending.OperationID)
			require.NoError(t, err)
			require.Equal(t, change == "after publication", committed)
			applied, err := late()
			require.NoError(t, err)
			require.False(t, applied)
		})
	}
}

func nativeProductVariantParentTerminationCandidate(parent *datastore.Product) *datastore.Product {
	candidate := *parent
	when := time.Now().UTC().Truncate(time.Millisecond)
	candidate.DeletionTimestamp, candidate.UpdateTimestamp, candidate.UpdateActor = &when, when, "deletion"
	candidate.Finalizers = append(append([]string(nil), parent.Finalizers...), "catalog.gitstore.dev/product-finalizer")
	datastore.AdvanceProductSystemVersion(&candidate)
	return &candidate
}

func nativeProductVariantParentRemovalFixture(t *testing.T, store datastore.Datastore) (*datastore.Product, *datastore.ProductVariantRelationHead) {
	t.Helper()
	source, head, _ := nativeProductVariantParentUpdateFixture(t, store, func(parent *datastore.Product) {
		when := time.Now().UTC().Truncate(time.Millisecond)
		parent.DeletionTimestamp, parent.Finalizers = &when, nil
	})
	empty := *head
	empty.Epoch++
	empty.BlockingCount = 0
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), store, head, &empty))
	return source, &empty
}

func TestProductVariantNativeParentRemoval(t *testing.T) {
	first, second := newTestStores(t)
	parent, head := nativeProductVariantParentRemovalFixture(t, first)
	raw := newRawSession(t)
	var coverageBefore string
	require.NoError(t, raw.Query(
		"SELECT translation_coverage_epoch FROM translation_target_mutations_by_namespace WHERE namespace=?", parent.Namespace,
	).Consistency(gocql.Serial).Scan(&coverageBefore))
	pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_REMOVE"), pending.Phase)
	listed := func(want bool) bool {
		items, _, err := scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), second,
			scylla.PendingProductVariantRelationShardForTest(head.Key), nil, 250)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Key == head.Key {
				return want && item.OperationID == pending.OperationID
			}
		}
		return !want
	}
	require.Eventually(t, func() bool { return listed(true) }, 5*time.Second, 20*time.Millisecond)
	applied, err := scylla.CompareProductVariantParentTerminationForTest(t.Context(), second, pending, parent)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "metadata cleanup cannot publish final removal")
	require.False(t, applied)
	restore := scylla.RunMutationBeforeForTest(second, "commit-target-source", func() {
		source, err := first.UpdateProductStatus(t.Context(), parent.Namespace, parent.Name,
			datastore.ProductStatusPatch{ResourceVersion: parent.ResourceVersion})
		assert.ErrorIs(t, err, datastore.ErrConflict)
		assert.Nil(t, source)
	})
	applied, err = scylla.CompareProductVariantParentRemovalForTest(t.Context(), second, pending, parent)
	restore()
	require.NoError(t, err)
	require.True(t, applied)
	_, err = first.GetProduct(t.Context(), parent.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationRemoved, settled.Phase)
	require.Equal(t, parent.ResourceVersion, settled.ResourceVersion)
	require.Equal(t, head.CoverageEpoch, settled.CoverageEpoch)
	require.Zero(t, settled.BlockingCount)
	require.NotEmpty(t, settled.Intent, "retain closed removal identity after source cleanup")
	require.Empty(t, settled.OperationID)
	require.Eventually(t, func() bool { return listed(false) }, 5*time.Second, 20*time.Millisecond)
	var coverageAfter, owner string
	require.NoError(t, raw.Query(
		"SELECT translation_coverage_epoch,translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?", parent.Namespace,
	).Consistency(gocql.Serial).Scan(&coverageAfter, &owner))
	require.Empty(t, owner)
	require.NotEqual(t, coverageBefore, coverageAfter, "retirement cannot certify target material")
	reused := *parent
	reused.DeletionTimestamp = nil
	require.Error(t, first.CreateProduct(t.Context(), &reused), "retired Product UID cannot be reused")
	var retired, retained bool
	require.NoError(t, raw.Query("SELECT translation_retired FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Consistency(gocql.Serial).Scan(&retained))
	require.True(t, retained, "retain source evidence until guarded projection/domain cleanup")
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", gocql.UUID(uuid.MustParse(parent.UID))).Consistency(gocql.Serial).Scan(&retired))
	require.True(t, retired, "permanent UID retirement precedes head release")
}

func TestProductVariantNativeParentRemovalPreflight(t *testing.T) {
	first, second := newTestStores(t)
	for _, change := range []string{"active", "finalizer", "blocking count", "uncovered", "stale source", "pending"} {
		t.Run(change, func(t *testing.T) {
			parent, head := nativeProductVariantParentRemovalFixture(t, first)
			before := *head
			switch change {
			case "active":
				parent.DeletionTimestamp = nil
			case "finalizer":
				parent.Finalizers = []string{"test/foreign"}
			case "blocking count":
				head.Epoch++
				head.BlockingCount = 1
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, &before, head))
			case "uncovered":
				head.Epoch++
				head.CoverageEpoch, head.CoveragePhase = "", ""
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, &before, head))
			case "stale source":
				parent.Body = "not authoritative"
			case "pending":
				var err error
				head, err = scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
				require.NoError(t, err)
			}
			_, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), second, parent)
			require.Error(t, err)
			actual, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, head, actual)
		})
	}
}

func TestProductVariantNativeRetiredTargetCleanupCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, kind := range []string{"ProductVariant", "Product"} {
		for _, state := range []string{"absent", "live", "retired"} {
			t.Run(kind+"/"+state, func(t *testing.T) {
				row := scylla.AuthoritativeResource{Kind: kind, UID: uuid.NewString(), Namespace: "retired-copy-" + uuid.NewString(),
					Name: "retired", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
				table := "product_variants_by_namespace"
				var closed *datastore.ProductVariantRelationHead
				if kind == "Product" {
					table = "products_by_key"
					parent, head := nativeProductVariantParentRemovalFixture(t, first)
					pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
					require.NoError(t, err)
					applied, err := scylla.CompareProductVariantParentRemovalForTest(t.Context(), first, pending, parent)
					require.NoError(t, err)
					require.True(t, applied)
					row.UID, row.Namespace, row.Name, row.CreationTimestamp = parent.UID, parent.Namespace, parent.Name, parent.CreationTimestamp
					closed, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
					require.NoError(t, err)
				} else {
					require.NoError(t, session.Query(`INSERT INTO product_variants_by_namespace
						(namespace,creation_timestamp,uid,name,api_version,kind,translation_retired)
						VALUES (?,?,?,?,?,?,true)`, row.Namespace, row.CreationTimestamp, mustTranslationUUID(t, row.UID),
						row.Name, "catalog.gitstore.dev/v1beta1", kind).Exec())
				}
				uid := mustTranslationUUID(t, row.UID)
				if state == "absent" {
					require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`, kind, uid).Exec())
				} else {
					require.NoError(t, session.Query(`INSERT INTO translation_target_tombstones_by_uid (kind,uid,namespace,creation_timestamp,retired) VALUES (?,?,?,?,?)`,
						kind, uid, row.Namespace, row.CreationTimestamp, state == "retired").Exec())
				}
				read := func() []map[string]any {
					source := make(map[string]any)
					err := session.Query(`SELECT * FROM `+table+` WHERE namespace=? AND creation_timestamp=? AND uid=?`,
						row.Namespace, row.CreationTimestamp, uid).Consistency(gocql.Serial).MapScan(source)
					if err == gocql.ErrNotFound {
						source = nil
					} else {
						require.NoError(t, err)
					}
					receipt := make(map[string]any)
					err = session.Query(`SELECT namespace,creation_timestamp,retired,writetime(retired) FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`,
						kind, uid).Consistency(gocql.Serial).MapScan(receipt)
					if err == gocql.ErrNotFound {
						receipt = nil
					} else {
						require.NoError(t, err)
					}
					return []map[string]any{source, receipt}
				}
				before := read()
				cleanup := func() error {
					return scylla.CleanupRetiredTranslationTargetForTest(t.Context(), second, row)
				}
				requireProductVariantRetainedCASAdmission(t, first, session, func() (bool, error) {
					err := cleanup()
					require.Equal(t, before, read(), "COPY must preserve retained source authority and UID retirement cells")
					return err == nil, err
				})
				require.NoError(t, cleanup())
				after := read()
				require.Nil(t, after[0])
				require.Equal(t, true, after[1]["retired"])
				if closed != nil {
					actual, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, closed.Key)
					require.NoError(t, err)
					require.Equal(t, closed, actual, "source reclamation retains frozen parent retirement authority")
				}
			})
		}
	}
}

func TestProductVariantNativeParentUIDRetirementCopyExclusion(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, state := range []string{"absent", "live", "retired"} {
		t.Run(state, func(t *testing.T) {
			parent, head := nativeProductVariantParentRemovalFixture(t, first)
			pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
			require.NoError(t, err)
			restore := scylla.FailMutationBeforeForTest(first, "finish-parent-removal")
			applied, err := scylla.CompareProductVariantParentRemovalForTest(t.Context(), first, pending, parent)
			restore()
			require.ErrorContains(t, err, "injected failure")
			require.True(t, applied, "retired parent source must remain recoverable before UID/head settlement")
			if state == "absent" {
				require.NoError(t, session.Query(`DELETE FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?`,
					mustTranslationUUID(t, parent.UID)).Exec())
			} else if state == "retired" {
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true WHERE kind='Product' AND uid=?`,
					mustTranslationUUID(t, parent.UID)).Exec())
			}
			read := func() map[string]any {
				row := make(map[string]any)
				err := session.Query(`SELECT namespace,creation_timestamp,retired,writetime(retired) FROM translation_target_tombstones_by_uid
					WHERE kind='Product' AND uid=?`, mustTranslationUUID(t, parent.UID)).MapScan(row)
				if err == gocql.ErrNotFound {
					return nil
				}
				require.NoError(t, err)
				return row
			}
			before := read()
			finish := func() (bool, error) {
				return scylla.FinishProductVariantParentRemovalForTest(t.Context(), second, pending)
			}
			requireProductVariantRetainedCASAdmission(t, first, session, func() (bool, error) {
				applied, err := finish()
				require.Equal(t, before, read(), "rejected settlement must not create or retire a UID receipt")
				recovered, recoveryErr := scylla.RecoverProductVariantParentMutationForTest(t.Context(), first, pending)
				require.False(t, recovered)
				require.ErrorIs(t, recoveryErr, err)
				require.Equal(t, before, read(), "recovery must not prepare a receipt before held clock closure")
				return applied, err
			})
			require.Equal(t, before, read(), "COPY preserves absent/live/retired parent UID receipt and write time")
			held, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, pending, held)
			applied, err = finish()
			require.NoError(t, err)
			require.True(t, applied)
			require.Equal(t, true, read()["retired"])
			closed, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationRemoved, closed.Phase)
			applied, err = scylla.FinishProductVariantParentRemovalForTest(t.Context(), first, pending)
			require.NoError(t, err)
			require.True(t, applied)
			retried, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
			require.NoError(t, err)
			require.Equal(t, closed, retried)
		})
	}
}

func TestProductVariantNativeParentRemovalRecovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, step := range []string{"commit-target-source", "finish-parent-removal", "finish-parent-removal-head", "release-target-source"} {
		t.Run(step, func(t *testing.T) {
			parent, head := nativeProductVariantParentRemovalFixture(t, first)
			pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
			require.NoError(t, err)
			late, err := scylla.SnapshotProductVariantParentRemovalForTest(t.Context(), first, pending)
			require.NoError(t, err)
			restore := scylla.FailMutationBeforeForTest(first, step)
			_, err = scylla.CompareProductVariantParentRemovalForTest(t.Context(), first, pending, parent)
			restore()
			require.Error(t, err)
			if step != "release-target-source" {
				nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
				worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			} else {
				require.NoError(t, second.(interface {
					RecoverTranslationTargetMutation(context.Context, string) error
				}).RecoverTranslationTargetMutation(t.Context(), head.Key.NamespaceUID))
			}

			applied, err := late()
			require.NoError(t, err)
			require.False(t, applied, "recovery must revoke an aborted captured CAS or retain a retired source")
			actual, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			if step == "commit-target-source" {
				require.Equal(t, datastore.ProductVariantRelationTerminating, actual.Phase)
				source, err := first.GetProduct(t.Context(), parent.UID)
				require.NoError(t, err)
				require.Equal(t, parent, source)
			} else {
				require.Equal(t, datastore.ProductVariantRelationRemoved, actual.Phase)
				_, err := first.GetProduct(t.Context(), parent.UID)
				require.ErrorIs(t, err, datastore.ErrNotFound)
			}
			require.Empty(t, actual.OperationID)
			require.Equal(t, head.CoverageEpoch, actual.CoverageEpoch)
		})
	}
}

func TestProductVariantNativeParentRemovalLateBlocker(t *testing.T) {
	first, second := newTestStores(t)
	parent, head := nativeProductVariantParentRemovalFixture(t, first)
	pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
	require.NoError(t, err)
	raw := newRawSession(t)
	dependent := uuid.NewString()
	require.NoError(t, raw.Query(
		"INSERT INTO owner_reference_dependents (namespace,repository_id,owner_uid,block_owner_deletion,dependent_kind,dependent_uid,name,resource_version) VALUES (?,?,?,?,?,?,?,?)",
		parent.Namespace, parent.RepositoryID, parent.UID, true, "Collection", dependent, "blocker", "1",
	).Exec())
	applied, err := scylla.CompareProductVariantParentRemovalForTest(t.Context(), second, pending, parent)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, applied)
	source, err := first.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, parent, source)
	committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), first, head.Key, pending.Epoch, pending.OperationID)
	require.NoError(t, err)
	require.False(t, committed, "a refused retirement may safely abort without deleting its blocker")
	blocked, err := first.(datastore.OwnerReferenceStore).HasBlockingOwnerDependents(t.Context(),
		datastore.OwnerReferenceScope{Namespace: parent.Namespace, RepositoryID: parent.RepositoryID}, parent.UID)
	require.NoError(t, err)
	require.True(t, blocked)
}

func TestProductVariantNativeParentRemovalRetainsUncertainty(t *testing.T) {
	first, second := newTestStores(t)
	raw := newRawSession(t)
	for _, change := range []string{"absent", "corrupt live source", "corrupt retired source", "wrong incarnation", "false retirement"} {
		t.Run(change, func(t *testing.T) {
			parent, head := nativeProductVariantParentRemovalFixture(t, first)
			pending, err := scylla.PrepareProductVariantParentRemovalForTest(t.Context(), first, parent)
			require.NoError(t, err)
			step := "commit-target-source"
			if change == "corrupt retired source" || change == "false retirement" {
				step = "finish-parent-removal"
			}
			restore := scylla.FailMutationBeforeForTest(first, step)
			_, err = scylla.CompareProductVariantParentRemovalForTest(t.Context(), first, pending, parent)
			restore()
			require.Error(t, err)
			args := []any{parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))}
			statement := "UPDATE products_by_key SET body=? WHERE namespace=? AND creation_timestamp=? AND uid=?"
			values := append([]any{"unproved source"}, args...)
			switch change {
			case "absent":
				statement, values = "DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?", args
			case "wrong incarnation":
				statement = "UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?"
				values = append([]any{`{"NamespaceUID":"` + uuid.NewString() + `"}`}, args...)
			case "false retirement":
				statement = "UPDATE products_by_key SET translation_retired=false WHERE namespace=? AND creation_timestamp=? AND uid=?"
				values = args
			}
			require.NoError(t, raw.Query(statement, values...).Exec())
			committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, head.Key, pending.Epoch, pending.OperationID)
			require.Error(t, err, "missing or corrupt source must never prove removal or abort")
			require.False(t, committed)
			retained, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, pending, retained)
		})
	}
}

func TestProductVariantNativeParentTermination(t *testing.T) {
	first, second := newTestStores(t)
	raw := newRawSession(t)
	parent, head, _ := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
		parent.Finalizers = []string{"test/foreign-finalizer"}
	})
	candidate := nativeProductVariantParentTerminationCandidate(parent)
	pending, err := scylla.PrepareProductVariantParentTerminationForTest(t.Context(), first, parent, candidate)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationPhase("PARENT_LIFECYCLE"), pending.Phase)
	require.Eventually(t, func() bool {
		items, _, err := scylla.ReadPendingProductVariantRelationShardForTest(t.Context(), second,
			scylla.PendingProductVariantRelationShardForTest(head.Key), nil, 250)
		if err != nil {
			return false
		}
		for _, item := range items {
			if item.Key == head.Key {
				return item.OperationID == pending.OperationID
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	var coverageBefore string
	require.NoError(t, raw.Query(
		"SELECT translation_coverage_epoch FROM translation_target_mutations_by_namespace WHERE namespace=?", parent.Namespace,
	).Consistency(gocql.Serial).Scan(&coverageBefore))
	restore := scylla.RunMutationBeforeForTest(second, "commit-target-source", func() {
		actual, err := first.UpdateProductStatus(t.Context(), parent.Namespace, parent.Name,
			datastore.ProductStatusPatch{ResourceVersion: parent.ResourceVersion})
		assert.ErrorIs(t, err, datastore.ErrConflict)
		assert.Nil(t, actual)
	})
	applied, err := scylla.CompareProductVariantParentTerminationForTest(t.Context(), second, pending, candidate)
	restore()
	require.NoError(t, err)
	require.True(t, applied, "blocking children must not prevent visible parent termination")
	var coverageAfter, owner string
	require.NoError(t, raw.Query(
		"SELECT translation_coverage_epoch,translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?", parent.Namespace,
	).Consistency(gocql.Serial).Scan(&coverageAfter, &owner))
	require.Empty(t, owner)
	require.NotEqual(t, coverageBefore, coverageAfter, "source-only lifecycle grants cannot certify target material")
	source, err := first.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, candidate, source)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
	require.Equal(t, source.ResourceVersion, settled.ResourceVersion)
	require.Equal(t, head.BlockingCount, settled.BlockingCount)
	require.Equal(t, head.CoverageEpoch, settled.CoverageEpoch)
	require.Equal(t, head.CoveragePhase, settled.CoveragePhase)
	require.Empty(t, settled.Intent)
	require.ErrorIs(t, first.(datastore.ProductLifecycleStore).CompleteProductDeletion(t.Context(), parent.UID,
		source.ResourceVersion), datastore.ErrProjectionNotReady)
	observed, err := second.UpdateProductStatus(t.Context(), source.Namespace, source.Name,
		datastore.ProductStatusPatch{ResourceVersion: source.ResourceVersion})
	require.NoError(t, err, "termination must not prevent cooperating status work")
	require.Equal(t, source.DeletionTimestamp, observed.DeletionTimestamp)
	require.Equal(t, source.Finalizers, observed.Finalizers)
	cleanup := *observed
	cleanup.Finalizers = []string{"test/foreign-finalizer"}
	datastore.AdvanceProductSystemVersion(&cleanup)
	pending, err = scylla.PrepareProductVariantParentTerminationForTest(t.Context(), first, observed, &cleanup)
	require.NoError(t, err)
	applied, err = scylla.CompareProductVariantParentTerminationForTest(t.Context(), second, pending, &cleanup)
	require.NoError(t, err)
	require.True(t, applied)
	source, err = second.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, &cleanup, source)
	require.Equal(t, parent.Generation, source.Generation)
	settled, err = scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
	require.Equal(t, head.BlockingCount, settled.BlockingCount)
	require.Equal(t, source.ResourceVersion, settled.ResourceVersion)
}

func TestProductVariantNativeParentTerminationPreflight(t *testing.T) {
	first, second := newTestStores(t)
	for _, change := range []string{"missing timestamp", "zero timestamp", "authored change", "status change", "lost finalizer", "resurrection", "moved timestamp", "pending variant"} {
		t.Run(change, func(t *testing.T) {
			parent, head, _ := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
				parent.Finalizers = []string{"test/foreign-finalizer"}
				if change == "resurrection" || change == "moved timestamp" {
					when := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
					parent.DeletionTimestamp = &when
				}
			})
			candidate := nativeProductVariantParentTerminationCandidate(parent)
			switch change {
			case "missing timestamp", "resurrection":
				candidate.DeletionTimestamp = nil
			case "zero timestamp":
				zero := time.Time{}
				candidate.DeletionTimestamp = &zero
			case "authored change":
				candidate.Body = "Forbidden authored change"
			case "status change":
				candidate.Status = json.RawMessage(`{"conditions":null}`)
			case "lost finalizer":
				candidate.Finalizers = []string{"catalog.gitstore.dev/product-finalizer"}
			case "pending variant":
				pending := *head
				mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(),
					Identity: datastore.ProductVariantIdentity{Namespace: parent.Namespace, Name: "variant", UID: uuid.NewString()},
					Kind:     datastore.ProductVariantMutationStatus, ExpectedResourceVersion: "7", NextResourceVersion: "8",
					ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: strings.Repeat("a", 64)}
				require.NoError(t, datastore.ReserveProductVariantRelation(&pending, head.Key, head.Epoch,
					datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: head.ResourceVersion}))
				require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, head, &pending))
				head = &pending
			}
			pending, err := scylla.PrepareProductVariantParentTerminationForTest(t.Context(), second, parent, candidate)
			require.Error(t, err)
			require.Nil(t, pending)
			saved, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), first, head.Key)
			require.NoError(t, err)
			require.Equal(t, head, saved)
			source, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, parent, source)
		})
	}
}

func TestProductVariantNativeParentTerminationRecovery(t *testing.T) {
	first, second, session := newIsolatedTestStores(t)
	for _, interruption := range []string{"commit-target-source", "finish-parent-termination", "release-target-source"} {
		t.Run(interruption, func(t *testing.T) {
			parent, head, _ := nativeProductVariantParentUpdateFixture(t, first)
			candidate := nativeProductVariantParentTerminationCandidate(parent)
			pending, err := scylla.PrepareProductVariantParentTerminationForTest(t.Context(), first, parent, candidate)
			require.NoError(t, err)
			late, err := scylla.SnapshotProductVariantParentTerminationForTest(t.Context(), second, pending, candidate)
			require.NoError(t, err)
			restore := scylla.FailMutationBeforeForTest(first, interruption)
			_, err = scylla.CompareProductVariantParentTerminationForTest(t.Context(), first, pending, candidate)
			restore()
			require.Error(t, err)
			if interruption == "release-target-source" {
				require.NoError(t, second.(interface {
					RecoverTranslationTargetMutation(context.Context, string) error
				}).RecoverTranslationTargetMutation(t.Context(), head.Key.NamespaceUID))
			} else {
				nativeProductVariantParentMaintenanceCursor(t, session, head.Key)
				worker := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
				require.NoError(t, worker.RecoverTranslationTargetMaintenanceTurn(t.Context()))
			}
			source, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
			require.NoError(t, err)
			if interruption == "commit-target-source" {
				require.Equal(t, parent, source)
				require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
			} else {
				require.Equal(t, candidate, source)
				require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
			}
			require.Equal(t, source.ResourceVersion, settled.ResourceVersion)
			require.Equal(t, head.BlockingCount, settled.BlockingCount)
			applied, err := late()
			require.NoError(t, err)
			require.False(t, applied, "recovery must revoke a captured terminating source writer")
		})
	}
}

func TestProductVariantNativeParentTimestampPrecision(t *testing.T) {
	first, second := newTestStores(t)
	for _, mode := range []string{"authored", "termination"} {
		t.Run(mode, func(t *testing.T) {
			parent, head, candidate := nativeProductVariantParentUpdateFixture(t, first)
			when := time.Now().UTC().Truncate(time.Millisecond).Add(123 * time.Microsecond)
			var pending *datastore.ProductVariantRelationHead
			var err error
			if mode == "termination" {
				candidate = nativeProductVariantParentTerminationCandidate(parent)
				candidate.UpdateTimestamp, candidate.DeletionTimestamp = when, &when
				pending, err = scylla.PrepareProductVariantParentTerminationForTest(t.Context(), first, parent, candidate)
			} else {
				candidate.UpdateTimestamp = when
				pending, err = scylla.PrepareProductVariantParentUpdateForTest(t.Context(), first, parent, candidate)
			}
			require.NoError(t, err)
			var applied bool
			if mode == "termination" {
				applied, err = scylla.CompareProductVariantParentTerminationForTest(t.Context(), second, pending, candidate)
			} else {
				applied, err = scylla.CompareProductVariantParentUpdateForTest(t.Context(), second, pending, candidate)
			}
			require.NoError(t, err, "source completion must compare persisted Scylla timestamp precision")
			require.True(t, applied)
			source, err := first.GetProduct(t.Context(), parent.UID)
			require.NoError(t, err)
			require.Equal(t, when.Truncate(time.Millisecond), source.UpdateTimestamp)
			settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
			require.NoError(t, err)
			require.Empty(t, settled.Intent)
			require.Equal(t, source.ResourceVersion, settled.ResourceVersion)
		})
	}
}

func TestProductVariantNativeParentCleanupAbort(t *testing.T) {
	first, second := newTestStores(t)
	parent, head, _ := nativeProductVariantParentUpdateFixture(t, first, func(parent *datastore.Product) {
		when := time.Now().UTC().Truncate(time.Millisecond)
		parent.DeletionTimestamp = &when
		parent.Finalizers = []string{"test/retained-finalizer"}
	})
	candidate := *parent
	candidate.Finalizers = nil
	datastore.AdvanceProductSystemVersion(&candidate)
	pending, err := scylla.PrepareProductVariantParentTerminationForTest(t.Context(), first, parent, &candidate)
	require.NoError(t, err)
	late, err := scylla.SnapshotProductVariantParentTerminationForTest(t.Context(), first, pending, &candidate)
	require.NoError(t, err)
	committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, head.Key, pending.Epoch, pending.OperationID)
	require.NoError(t, err)
	require.False(t, committed)
	source, err := first.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, parent, source, "aborting cleanup must retain the original finalizers and timestamp")
	settled, err := scylla.ReadProductVariantRelationHeadForTest(t.Context(), second, head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationTerminating, settled.Phase)
	require.Equal(t, head.BlockingCount, settled.BlockingCount)
	applied, err := late()
	require.NoError(t, err)
	require.False(t, applied)
}

func TestProductVariantNativeHeadCurrentParentMetadata(t *testing.T) {
	store := newTestStore(t)
	session := newRawSession(t)
	for _, state := range []string{"healthy", "missing UID locator", "missing name locator", "replacement name owner", "wrong source name",
		"wrong source incarnation", "replacement namespace", "uncommitted namespace", "stale version", "retired", "false retirement",
		"retired UID", "missing authority", "terminating"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "parent-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, store.CreateNamespace(t.Context(), namespace))
			parent := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "7", Generation: 3,
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"title":"Parent"}`),
			}
			require.NoError(t, store.CreateProduct(t.Context(), parent))
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			require.NoError(t, session.Query(`UPDATE products_by_key SET spec=?,body=?,status=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`, "{", strings.Repeat("large authored body", 1024), "{",
				parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
			var wantError error
			switch state {
			case "missing UID locator":
				require.NoError(t, session.Query(`DELETE FROM products_by_uid WHERE uid=?`, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "missing name locator":
				require.NoError(t, session.Query(`DELETE FROM products_by_identity WHERE namespace=? AND name=?`, parent.Namespace, parent.Name).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "replacement name owner":
				require.NoError(t, session.Query(`UPDATE products_by_identity SET uid=? WHERE namespace=? AND name=?`,
					gocql.UUID(uuid.New()), parent.Namespace, parent.Name).Exec())
				wantError = datastore.ErrRepairRequired
			case "wrong source name":
				require.NoError(t, session.Query(`UPDATE products_by_key SET name=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"another", parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "wrong source incarnation":
				proof := `{"NamespaceUID":"` + uuid.NewString() + `","WriteToken":"wrong"}`
				require.NoError(t, session.Query(`UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					proof, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "replacement namespace":
				replacementUID := uuid.New()
				require.NoError(t, session.Query(`INSERT INTO namespaces_by_uid (uid,name,resource_version,watch_committed) VALUES (?,?,?,?)`,
					gocql.UUID(replacementUID), namespace.Name, "1", true).Exec())
				require.NoError(t, session.Query(`UPDATE namespaces_by_name SET uid=? WHERE name=?`, gocql.UUID(replacementUID), namespace.Name).Exec())
				wantError = datastore.ErrConflict
			case "uncommitted namespace":
				require.NoError(t, session.Query(`UPDATE namespaces_by_uid SET watch_committed=false WHERE uid=?`,
					gocql.UUID(uuid.MustParse(namespace.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "stale version":
				require.NoError(t, session.Query(`UPDATE products_by_key SET resource_version=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"8", parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrConflict
			case "retired":
				require.NoError(t, session.Query(`UPDATE products_by_key SET translation_retired=true WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "false retirement":
				require.NoError(t, session.Query(`UPDATE products_by_key SET translation_retired=false WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrRepairRequired
			case "retired UID":
				require.NoError(t, session.Query(`UPDATE translation_target_tombstones_by_uid SET retired=true WHERE kind=? AND uid=?`,
					"Product", gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "missing authority":
				require.NoError(t, session.Query(`DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "terminating":
				require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					parent.CreationTimestamp.Add(time.Second), parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrConflict
			}
			actual, err := scylla.ReadProductVariantRelationParentForTest(t.Context(), store, parent.Namespace, parent.Name, key, "7", false)
			if wantError != nil {
				require.ErrorIs(t, err, wantError)
				require.Nil(t, actual)
				if state != "terminating" {
					return
				}
				actual, err = scylla.ReadProductVariantRelationParentForTest(t.Context(), store, parent.Namespace, parent.Name, key, "7", true)
				require.NoError(t, err)
				require.NotNil(t, actual.DeletionTimestamp)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, parent.UID, actual.UID)
			require.Equal(t, parent.Name, actual.Name)
			require.Equal(t, namespace.UID, actual.TranslationTargetSource.NamespaceUID)
			require.Equal(t, parent.ResourceVersion, actual.ResourceVersion)
			require.Empty(t, actual.Spec)
			require.Empty(t, actual.Body)
			require.Empty(t, actual.Status)
			for _, terminating := range []bool{false, true} {
				for _, frozenNamespace := range []string{parent.Namespace, "replacement"} {
					head := &datastore.ProductVariantRelationHead{
						Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
					}
					if terminating {
						head.Phase = datastore.ProductVariantRelationTerminating
					}
					require.NoError(t, datastore.ReserveProductVariantRelation(head, key, head.Epoch, datastore.ProductVariantRelationIntent{
						ParentResourceVersion: "7",
						Mutation: datastore.ProductVariantMutationIntent{
							OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationStatus,
							Identity: datastore.ProductVariantIdentity{
								Namespace: frozenNamespace, Name: "variant", UID: uuid.NewString(),
							},
							ExpectedResourceVersion: "1", NextResourceVersion: "2", ParentUID: parent.UID, ParentEpoch: 2,
						},
					}))
					before, err := json.Marshal(head)
					require.NoError(t, err)
					projected, outcome, err := scylla.ReadProductVariantProjectionHeadParentForTest(t.Context(), store, head)
					require.NoError(t, err)
					if frozenNamespace != parent.Namespace || terminating != (actual.DeletionTimestamp != nil) {
						require.Equal(t, "PARENT_UNVERIFIED", outcome)
						require.Nil(t, projected)
					} else {
						require.Equal(t, "MATCH", outcome)
						require.Equal(t, actual, projected)
					}
					after, err := json.Marshal(head)
					require.NoError(t, err)
					require.Equal(t, string(before), string(after), "parent correspondence cannot complete or rewrite the child intent")
				}
			}
		})
	}
}

func TestProductVariantNativeHeadAttachmentPreparation(t *testing.T) {
	first, second := newTestStores(t)
	session := newRawSession(t)
	for _, state := range []string{"healthy", "empty status", "null status", "unbound", "replacement source token", "stale parent", "terminating parent", "ready child", "changed authored data",
		"settled publication", "settled abort", "settled closed publication", "settled closed abort", "settled ambiguous publication",
		"recover head-first", "recover reserved", "recover lost locator", "recover delayed reservation"} {
		t.Run(state, func(t *testing.T) {
			namespace := &datastore.Namespace{UID: uuid.NewString(), Name: "attach-" + uuid.NewString(), ResourceVersion: "1"}
			require.NoError(t, first.CreateNamespace(t.Context(), namespace))
			parent := &datastore.Product{
				UID: uuid.NewString(), Namespace: namespace.Name, Name: "parent", ResourceVersion: "5",
				APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
				CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			}
			require.NoError(t, first.CreateProduct(t.Context(), parent))
			uid := uuid.New()
			created := parent.CreationTimestamp.Add(time.Millisecond)
			owners := `[{"kind":"Repository","uid":"` + uuid.NewString() + `","foreign":{"count":9007199254740993}}]`
			status := `{"foreign":{"count":9007199254740993}}`
			var statusValue any = status
			if state == "empty status" || state == "null status" {
				status = ""
				statusValue = ""
				if state == "null status" {
					statusValue = nil
				}
			}
			proof := `{"NamespaceUID":"` + namespace.UID + `","WriteToken":"material-token"}`
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_key
				(namespace,namespace_uid,creation_timestamp,uid,name,api_version,kind,resource_version,generation,product_ref_name,spec,body,owner_references,status,translation_source_identity)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace.Name, gocql.UUID(uuid.MustParse(namespace.UID)), created, gocql.UUID(uid),
				"blue", "catalog.gitstore.dev/v1beta1", "ProductVariant", "7", int64(3), "parent", `{"productRef":{"name":"parent"}}`,
				"original", owners, statusValue, proof).Exec())
			require.NoError(t, session.Query(`INSERT INTO product_variants_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)`,
				gocql.UUID(uid), namespace.Name, created).Exec())
			current, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String())
			require.NoError(t, err)
			candidate := *current
			candidate.ResourceVersion, candidate.Generation = "8", 999
			candidate.OwnerReferences, candidate.Status = json.RawMessage(`[]`), json.RawMessage(`{"forged":true}`)
			digest, err := datastore.ProductVariantMutationDigest(current)
			require.NoError(t, err)
			key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
			stable := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "5",
			}
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, nil, stable))
			mutation := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
				Identity:                datastore.ProductVariantIdentity{Namespace: namespace.Name, Name: "blue", UID: uid.String()},
				ExpectedResourceVersion: "7", NextResourceVersion: "8", ParentUID: parent.UID, ParentEpoch: 2, CandidateDigest: digest,
			}
			pending := *stable
			require.NoError(t, datastore.ReserveProductVariantRelation(&pending, key, 1,
				datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: "5", BlockingDelta: 1}))
			require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(t.Context(), first, stable, &pending))
			if strings.HasPrefix(state, "recover ") {
				if state == "recover reserved" || state == "recover lost locator" {
					_, err := scylla.ReserveProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String(), mutation)
					require.NoError(t, err)
				}
				var delayed func() (bool, error)
				if state == "recover delayed reservation" {
					delayed, err = scylla.SnapshotUnboundProductVariantReservationForTest(t.Context(), first, key, 2, mutation.OperationID)
					require.NoError(t, err)
				}
				if state == "recover lost locator" {
					require.NoError(t, session.Query(`DELETE FROM product_variants_by_uid WHERE uid=?`, gocql.UUID(uid)).Exec())
				}
				committed, err := scylla.RecoverProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
				var epoch, count int64
				var phase string
				require.NoError(t, session.Query(`SELECT epoch,phase,blocking_count FROM product_variant_relation_heads_by_product WHERE namespace_uid=? AND product_uid=?`,
					gocql.UUID(uuid.MustParse(namespace.UID)), gocql.UUID(uuid.MustParse(parent.UID))).Scan(&epoch, &phase, &count))
				require.False(t, committed)
				require.Equal(t, int64(0), count)
				if state == "recover lost locator" {
					require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
					require.Equal(t, int64(2), epoch)
					require.Equal(t, "UPDATING", phase)
					return
				}
				require.NoError(t, err)
				require.Equal(t, int64(3), epoch)
				require.Equal(t, "STABLE", phase)
				closed, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String())
				require.NoError(t, err)
				require.Equal(t, "7", closed.ResourceVersion)
				require.Empty(t, closed.MutationIntent)
				require.NotEmpty(t, closed.WriteFence)
				require.JSONEq(t, owners, string(closed.OwnerReferences))
				if delayed != nil {
					applied, err := delayed()
					require.NoError(t, err)
					require.False(t, applied, "a late recovery cannot resurrect a source intent after head completion")
				}
				return
			}
			reserved, err := scylla.ReserveProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String(), mutation)
			require.NoError(t, err)
			if state != "unbound" {
				require.NoError(t, scylla.BindProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID))
			}
			var wantError error
			switch state {
			case "unbound":
				wantError = datastore.ErrProjectionNotReady
			case "replacement source token":
				require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String(),
					mutation.Identity, "7", reserved.WriteFence, false))
				reserved, err = scylla.ReserveProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String(), mutation)
				require.NoError(t, err)
				wantError = datastore.ErrConflict
			case "stale parent":
				require.NoError(t, session.Query(`UPDATE products_by_key SET resource_version=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"6", parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrConflict
			case "terminating parent":
				require.NoError(t, session.Query(`UPDATE products_by_key SET deletion_timestamp=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					created, parent.Namespace, parent.CreationTimestamp, gocql.UUID(uuid.MustParse(parent.UID))).Exec())
				wantError = datastore.ErrConflict
			case "ready child":
				require.NoError(t, session.Query(`UPDATE product_variants_by_key SET status=? WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					`{"conditions":[{"type":"Ready","status":"True"}]}`, namespace.Name, created, gocql.UUID(uid)).Exec())
				wantError = datastore.ErrProjectionNotReady
			case "changed authored data":
				candidate.Body = "changed"
				wantError = datastore.ErrConflict
			}
			next, err := scylla.PrepareProductVariantSourceAttachmentForTest(t.Context(), second, &candidate, "7", reserved.WriteFence)
			if wantError != nil {
				require.ErrorIs(t, err, wantError)
				require.Nil(t, next)
				return
			}
			require.NoError(t, err)
			var nextOwners []json.RawMessage
			require.NoError(t, json.Unmarshal(next.OwnerReferences, &nextOwners))
			require.Len(t, nextOwners, 2)
			require.Contains(t, string(nextOwners[0]), "9007199254740993")
			var productOwner struct {
				UID, Name          string
				BlockOwnerDeletion bool
			}
			require.NoError(t, json.Unmarshal(nextOwners[1], &productOwner))
			require.Equal(t, parent.UID, productOwner.UID)
			require.Equal(t, parent.Name, productOwner.Name)
			require.True(t, productOwner.BlockOwnerDeletion)
			require.Equal(t, int64(3), next.Generation)
			if status == "" {
				require.Empty(t, next.Status)
			} else {
				require.JSONEq(t, status, string(next.Status))
			}
			actual, err := scylla.ReadProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String())
			require.NoError(t, err)
			require.JSONEq(t, owners, string(actual.OwnerReferences), "preparation cannot publish ownership")
			require.Equal(t, "7", actual.ResourceVersion)
			require.Equal(t, reserved.WriteFence, actual.WriteFence)
			require.NotEmpty(t, actual.MutationIntent)
			parentProof, err := scylla.ReadProductVariantRelationParentForTest(t.Context(), second, parent.Namespace, parent.Name, key, "5", false)
			require.NoError(t, err)
			publishFirst, err := scylla.SnapshotProductVariantSourceAttachmentForTest(t.Context(), first, &candidate, parentProof, "7", reserved.WriteFence)
			require.NoError(t, err)
			if strings.HasPrefix(state, "settled ") {
				wantCommitted := strings.Contains(state, "publication")
				version := "7"
				if wantCommitted {
					applied, err := publishFirst()
					require.NoError(t, err)
					require.True(t, applied)
					version = "8"
				}
				if strings.Contains(state, "closed") {
					require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String(),
						mutation.Identity, version, reserved.WriteFence, wantCommitted))
				}
				if state == "settled ambiguous publication" {
					applied, err := session.Query(`UPDATE product_variants_by_key SET owner_references=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
						owners, namespace.Name, created, gocql.UUID(uid), "8").Consistency(gocql.Quorum).
						SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
					require.NoError(t, err)
					require.True(t, applied)
				}
				committed, err := scylla.SettleBoundProductVariantRelationForTest(t.Context(), second, key, 2, mutation.OperationID)
				var epoch, count int64
				var phase string
				require.NoError(t, session.Query(`SELECT epoch,phase,blocking_count FROM product_variant_relation_heads_by_product WHERE namespace_uid=? AND product_uid=?`,
					gocql.UUID(uuid.MustParse(namespace.UID)), gocql.UUID(uuid.MustParse(parent.UID))).Scan(&epoch, &phase, &count))
				actual, readErr := scylla.ReadProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String())
				require.NoError(t, readErr)
				if state == "settled ambiguous publication" {
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
					require.False(t, committed)
					require.Equal(t, "UPDATING", phase)
					require.Equal(t, int64(0), count)
					require.Equal(t, reserved.WriteFence, actual.WriteFence, "ambiguity cannot close the owned source token")
					require.NotEmpty(t, actual.MutationIntent)
					return
				}
				require.NoError(t, err)
				require.Equal(t, wantCommitted, committed)
				require.Equal(t, "STABLE", phase)
				require.Equal(t, int64(3), epoch)
				expectedCount := int64(0)
				expectedOwners := current.OwnerReferences
				if wantCommitted {
					expectedCount, expectedOwners = 1, next.OwnerReferences
				}
				require.Equal(t, expectedCount, count)
				require.Equal(t, expectedOwners, actual.OwnerReferences)
				require.Equal(t, version, actual.ResourceVersion)
				require.Empty(t, actual.MutationIntent)
				require.NotEqual(t, reserved.WriteFence, actual.WriteFence)
				applied, err := publishFirst()
				require.NoError(t, err)
				require.False(t, applied, "settlement fences delayed ATTACH publication before releasing the head")
				return
			}
			publishSecond, err := scylla.SnapshotProductVariantSourceAttachmentForTest(t.Context(), second, &candidate, parentProof, "7", reserved.WriteFence)
			require.NoError(t, err)
			changeProtected := func(query string, values ...any) {
				applied, err := session.Query(query, values...).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
				require.NoError(t, err)
				require.True(t, applied)
			}
			changeProtected(`UPDATE product_variants_by_key SET status=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
				`{"conditions":[{"type":"Ready","status":"True"}]}`, namespace.Name, created, gocql.UUID(uid), "7")
			applied, err := publishFirst()
			require.NoError(t, err)
			require.False(t, applied, "a delayed attachment cannot overwrite new status evidence")
			changeProtected(`UPDATE product_variants_by_key SET status=?,owner_references=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
				statusValue, "[]", namespace.Name, created, gocql.UUID(uid), "7")
			applied, err = publishFirst()
			require.NoError(t, err)
			require.False(t, applied, "a delayed attachment cannot overwrite changed foreign ownership")
			changeProtected(`UPDATE product_variants_by_key SET owner_references=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=?`,
				owners, namespace.Name, created, gocql.UUID(uid), "7")
			applied, err = publishFirst()
			require.NoError(t, err)
			require.True(t, applied)
			applied, err = publishSecond()
			require.NoError(t, err)
			require.False(t, applied, "a competing snapshot cannot publish twice")
			applied, err = publishFirst()
			require.NoError(t, err)
			require.False(t, applied, "a lost-ack replay cannot republish")
			actual, err = scylla.ReadProductVariantSourceForTest(t.Context(), second, namespace.Name, created, uid.String())
			require.NoError(t, err)
			require.Equal(t, next.OwnerReferences, actual.OwnerReferences)
			require.Equal(t, next.Status, actual.Status)
			require.Equal(t, int64(3), actual.Generation)
			require.Equal(t, "8", actual.ResourceVersion)
			require.Equal(t, reserved.WriteFence, actual.WriteFence)
			var bucket string
			require.NoError(t, session.Query(`SELECT parent_uid_bucket FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				namespace.Name, created, gocql.UUID(uid)).Scan(&bucket))
			require.Contains(t, bucket, "/"+parent.UID+"/")
			var discovered gocql.UUID
			require.NoError(t, session.Query(`SELECT uid FROM product_variants_by_product_uid WHERE parent_uid_bucket=?`, bucket).Scan(&discovered))
			require.Equal(t, gocql.UUID(uid), discovered)
			require.ErrorIs(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, true),
				datastore.ErrRepairRequired, "publication is not token closure")
			require.NoError(t, scylla.CloseProductVariantSourceForTest(t.Context(), first, namespace.Name, created, uid.String(),
				mutation.Identity, "8", reserved.WriteFence, true))
			require.NoError(t, scylla.FinishProductVariantRelationSourceForTest(t.Context(), second, key, 2, mutation.OperationID, true))
			var count int64
			require.NoError(t, session.Query(`SELECT blocking_count FROM product_variant_relation_heads_by_product WHERE namespace_uid=? AND product_uid=?`,
				gocql.UUID(uuid.MustParse(namespace.UID)), gocql.UUID(uuid.MustParse(parent.UID))).Scan(&count))
			require.Equal(t, int64(1), count)
		})
	}
}

func nativeVariantMutationFixture(t *testing.T) (datastore.Datastore, datastore.Datastore, datastore.ProductVariantMutationStore, datastore.ProductVariantMutationStore, *datastore.ProductVariant, datastore.ProductVariantMutationIntent) {
	t.Helper()
	first, second := newTestStores(t)
	actorA, ok := first.(datastore.ProductVariantMutationStore)
	require.True(t, ok, "native storage must implement authoritative version/write-fence CAS")
	actorB, ok := second.(datastore.ProductVariantMutationStore)
	require.True(t, ok)
	namespace := "pv-native-" + uuid.NewString()
	require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
	}))
	repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace, Name: "catalog", ResourceVersion: "1"}
	require.NoError(t, first.CreateRepository(t.Context(), repository))
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: namespace, Name: "blue",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		RepositoryID: repository.UID, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		ResourceVersion: "7", Generation: 3, ProductRefName: "not-created-yet",
		Spec: json.RawMessage(`{"productRef":{"name":"not-created-yet"}}`), Body: "original",
	}
	require.NoError(t, first.CreateProductVariant(t.Context(), variant))
	candidate := *variant
	candidate.ResourceVersion, candidate.Body = "8", "committed"
	digest, err := datastore.ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	intent := datastore.ProductVariantMutationIntent{
		OperationID: uuid.NewString(),
		Identity: datastore.ProductVariantIdentity{
			Namespace: variant.Namespace, Name: variant.Name, UID: variant.UID,
		},
		Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "7", NextResourceVersion: "8",
		CandidateDigest: digest,
	}
	return first, second, actorA, actorB, variant, intent
}

func TestProductVariantNativeOnlyOneReplicaReserves(t *testing.T) {
	_, _, actorA, actorB, _, intent := nativeVariantMutationFixture(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for _, actor := range []datastore.ProductVariantMutationStore{actorA, actorB} {
		wait.Go(func() {
			operation := intent
			operation.OperationID = uuid.NewString()
			<-start
			_, err := actor.BeginProductVariantMutation(t.Context(), operation)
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
	assert.Equal(t, 1, successes)
}

func TestProductVariantNativeAbortFencesDelayedReplica(t *testing.T) {
	first, second, actorA, actorB, original, intent := nativeVariantMutationFixture(t)
	reserved, err := actorA.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	ordinary, err := second.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Empty(t, ordinary.WriteFence)
	assert.Empty(t, ordinary.MutationIntent)
	candidate := *original
	candidate.ResourceVersion, candidate.Body = "8", "committed"
	require.ErrorIs(t, second.UpdateProductVariant(t.Context(), &candidate, "7"), datastore.ErrConflict)
	require.NoError(t, actorB.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
	require.ErrorIs(t, actorA.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
	current, err := first.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, original.ResourceVersion, current.ResourceVersion)
	assert.Equal(t, original.Body, current.Body)
	closed, err := actorA.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	assert.Empty(t, closed.MutationIntent)
	assert.NotEqual(t, reserved.WriteFence, closed.WriteFence)
}

func TestProductVariantNativeLostCommitResponseDoesNotPermitCompensation(t *testing.T) {
	_, second, actorA, actorB, original, intent := nativeVariantMutationFixture(t)
	reserved, err := actorA.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	candidate := *original
	candidate.ResourceVersion, candidate.Body = "8", "committed"
	// The second actor has no acknowledgement; it must inspect authority,
	// not interpret that transport uncertainty as permission to abort.
	require.NoError(t, actorA.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
	current, err := second.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, "8", current.ResourceVersion)
	assert.Equal(t, "committed", current.Body)
	assert.Equal(t, original.Generation+1, current.Generation)
	require.ErrorIs(t, actorB.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence), datastore.ErrConflict)
	require.ErrorIs(t, actorB.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
	confirmed, err := second.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, current.ResourceVersion, confirmed.ResourceVersion)
	assert.Equal(t, current.Body, confirmed.Body)
}
