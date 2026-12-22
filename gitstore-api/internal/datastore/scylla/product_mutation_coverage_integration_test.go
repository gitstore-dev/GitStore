// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productCoverageAdvancer interface {
	AdvanceProductMutationCoverage(context.Context, int) error
}

func TestProductNamespaceCoverageBlockerInvalidatesEvidenceAcrossReplicas(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))
	namespace, operation, owner := mustProductUUID(t, newID()), newID(), newID()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, first, namespace, operation)
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, 0, true))
	insert := func(store datastore.Datastore, blockerOwner string) (bool, error) {
		return scylla.InsertGatedNamespaceBlockerForTest(ctx, store, grant, blockerOwner, 0)
	}
	applied, err := insert(first, owner)
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = insert(second, owner)
	require.NoError(t, err)
	require.True(t, applied, "an exact duplicate is idempotent")
	_, err = insert(second, newID())
	require.ErrorIs(t, err, datastore.ErrConflict)
	nextOwner := newID()
	applied, err = scylla.TakeoverProductNamespaceCoverageBlockerForTest(ctx, second,
		namespace, operation, owner, nextOwner, 1, 0, 1)
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = scylla.TakeoverProductNamespaceCoverageBlockerForTest(ctx, first,
		namespace, operation, owner, newID(), 1, 0, 1)
	require.NoError(t, err)
	require.False(t, applied, "a stale owner must not take over a newer lease")
	_, err = insert(first, owner)
	require.ErrorIs(t, err, datastore.ErrConflict)
	applied, err = scylla.AdvanceProductNamespaceCoverageGrantForTest(ctx, first,
		namespace, operation, owner, 1, 0, 1)
	require.NoError(t, err)
	require.False(t, applied, "a stale owner must not advance the captured grant")
	applied, err = scylla.AdvanceProductNamespaceCoverageGrantForTest(ctx, second,
		namespace, operation, nextOwner, 2, 0, 1)
	require.NoError(t, err)
	require.True(t, applied)

	var revision, verified int64
	require.NoError(t, raw.Query(
		"SELECT coverage_revision,coverage_verified_revision FROM product_mutation_intents_by_shard WHERE queue_shard=0 AND operation_id=''",
	).Consistency(gocql.Quorum).Scan(&revision, &verified))
	require.EqualValues(t, 2, revision)
	require.Zero(t, verified)
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_recovery_cursors_by_shard SET cursor_operation_id='0' WHERE queue_shard=65",
	).Exec())
	require.NoError(t, second.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))
	var current *int64
	require.NoError(t, raw.Query(
		"SELECT coverage_verified_revision FROM product_mutation_intents_by_shard WHERE queue_shard=0 AND operation_id=''",
	).Consistency(gocql.Quorum).Scan(&current))
	require.Nil(t, current, "a staged lifecycle gate must withdraw coverage")
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, second, 0), datastore.ErrProjectionNotReady)

	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET phase=? WHERE queue_shard=? AND operation_id=?",
		"CLOSED", int8(0), "!namespace/"+namespace.String()+"/"+operation,
	).Exec())
	_, err = insert(second, owner)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "an unknown lifecycle state must not be accepted as an idempotent blocker")
}

func TestProductCoverageConcurrentReplicaInsertsInvalidateProof(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))

	type result struct {
		applied bool
		err     error
	}
	const writers = 12
	results := make(chan result, writers)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for index := range writers {
		store := first
		if index%2 != 0 {
			store = second
		}
		operation := newID()
		workers.Go(func() {
			<-start
			applied, err := scylla.InsertProductCoverageIntentForTest(ctx, store, 0, operation)
			results <- result{applied: applied, err: err}
		})
	}
	close(start)
	workers.Wait()
	close(results)
	successes := int64(0)
	for result := range results {
		require.NoError(t, result.err)
		if result.applied {
			successes++
		}
	}
	require.Positive(t, successes)
	var revision, verified int64
	require.NoError(t, raw.Query(
		"SELECT coverage_revision,coverage_verified_revision FROM product_mutation_intents_by_shard WHERE queue_shard=0 AND operation_id=''",
	).Consistency(gocql.Quorum).Scan(&revision, &verified))
	require.Equal(t, successes, revision, "every successful insertion must advance the shared revision")
	require.Zero(t, verified)
	var count int64
	require.NoError(t, raw.Query(
		"SELECT count(*) FROM product_mutation_intents_by_shard "+
			"WHERE queue_shard=0 AND operation_id > '' AND operation_id < '~'",
	).Consistency(gocql.Quorum).Scan(&count))
	require.Equal(t, successes, count)
}

func TestProductCoverageIntentObservationRechecksRevision(t *testing.T) {
	for _, managed := range []bool{true, false} {
		t.Run(fmt.Sprint("managed=", managed), func(t *testing.T) {
			first, second, raw := newCoordinatedAlphaTestStores(t)
			ctx := t.Context()
			ensureCertifiedProductCoverage(t, first, second)
			productUID, namespaceUID := gocql.TimeUUID(), gocql.TimeUUID()
			shard := productNamespaceShardForTest(productUID.String())
			var before string
			require.NoError(t, raw.Query(
				"SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
				"product-dirty-round-v1",
			).Consistency(gocql.Serial).Scan(&before))
			operation := newID()
			restore := scylla.RunMutationBeforeForTest(first, "verify-product-coverage-intent", func() {
				if managed {
					applied, err := scylla.InsertProductDirtyIntentForTest(ctx, second, namespaceUID, productUID, operation)
					require.NoError(t, err)
					require.True(t, applied)
				} else {
					require.NoError(t, raw.Query(
						"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id) VALUES (?,?)",
						shard, operation,
					).Exec())
				}
			})
			err := scylla.VerifyProductCoverageShardForTest(ctx, first, shard)
			restore()
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			var after string
			require.NoError(t, raw.Query(
				"SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
				"product-dirty-round-v1",
			).Consistency(gocql.Serial).Scan(&after))
			if managed {
				require.Equal(t, before, after, "a covered insert must not withdraw the dirty round")
			} else {
				require.NotEqual(t, before, after, "an unexplained intent must withdraw the dirty round")
			}
		})
	}
}

func TestProductCoverageMixedManagedAndUntrackedIntentsWithdrawsRound(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	ensureCertifiedProductCoverage(t, first, second)
	namespace, product := gocql.TimeUUID(), gocql.TimeUUID()
	shard := productNamespaceShardForTest(product.String())
	managed, untracked := newID(), newID()
	if managed > untracked {
		managed, untracked = untracked, managed
	}
	var before string
	require.NoError(t, raw.Query("SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&before))
	require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id) VALUES (?,?)",
		shard, untracked).Exec())
	applied, err := scylla.InsertProductDirtyIntentForTest(ctx, first, namespace, product, managed)
	require.NoError(t, err)
	require.True(t, applied)
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, second, shard), datastore.ErrProjectionNotReady)
	var after string
	require.NoError(t, raw.Query("SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&after))
	require.NotEqual(t, before, after, "a managed intent must not hide an unexplained later queue row")
	var verified *int64
	require.NoError(t, raw.Query("SELECT coverage_verified_revision FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=''", shard).Consistency(gocql.Serial).Scan(&verified))
	require.Nil(t, verified)
	require.NoError(t, raw.Query("DELETE FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, untracked).Exec())
	require.NoError(t, scylla.RemoveProductDirtyIntentForTest(ctx, first, shard, managed))
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, second, shard))
	require.ErrorIs(t, scylla.ProductDirtyCertificateForTest(ctx, second), datastore.ErrProjectionNotReady)
}

func TestProductCoverageIntentRetiresAfterQueueScan(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	ensureCertifiedProductCoverage(t, first, second)
	namespace, product := gocql.TimeUUID(), gocql.TimeUUID()
	shard, operation := productNamespaceShardForTest(product.String()), newID()
	applied, err := scylla.InsertProductDirtyIntentForTest(ctx, first, namespace, product, operation)
	require.NoError(t, err)
	require.True(t, applied)
	var before, after string
	require.NoError(t, raw.Query("SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&before))
	restore := scylla.RunMutationBeforeForTest(second, "verify-product-coverage-after-scan", func() {
		require.NoError(t, scylla.RemoveProductDirtyIntentForTest(ctx, first, shard, operation))
	})
	err = scylla.VerifyProductCoverageShardForTest(ctx, second, shard)
	restore()
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query("SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&after))
	require.Equal(t, before, after, "normal retirement must not withdraw the baseline")
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, second, shard))
}

func TestProductCoverageNamespaceBlockerWithdrawsRetiredRound(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	ensureCertifiedProductCoverage(t, first, second)
	namespace, operation, owner := gocql.TimeUUID(), newID(), newID()
	const shard int8 = 3
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, first, namespace, operation)
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, shard, true))
	applied, err := scylla.InsertGatedNamespaceBlockerForTest(ctx, first, grant, owner, shard)
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, raw.Query("INSERT INTO namespace_retirement_closures_by_operation "+
		"(namespace_uid,operation_id) VALUES (?,?)", namespace, operation).Exec())
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, first, grant))
	var before, after string
	require.NoError(t, raw.Query("SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&before))
	for range 3 {
		require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, second, shard), datastore.ErrProjectionNotReady)
	}
	require.NoError(t, raw.Query("SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&after))
	require.NotEqual(t, before, after, "a blocker without retired-journal records must withdraw the old round")
	require.ErrorIs(t, scylla.ProductDirtyCertificateForTest(ctx, second), datastore.ErrProjectionNotReady)
}

func TestProductCoverageIntentAdmissionFencesStagingRetry(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 2
	namespace, operation := gocql.TimeUUID(), newID()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, second, namespace, operation)
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, grant)
	require.NoError(t, err)
	require.True(t, acquired)

	admitted := newID()
	applied, err := scylla.InsertProductCoverageIntentForTest(ctx, first, shard, admitted, namespace)
	require.NoError(t, err)
	require.True(t, applied)

	delayed := newID()
	staged := false
	restore := scylla.RunMutationBeforeForTest(first, "product-intent-coverage-insert", func() {
		require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, grant, shard, true))
		staged = true
	})
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, first, shard, delayed, namespace)
	restore()
	require.True(t, staged)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, second, shard, newID(), namespace)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	otherNamespace, otherOperation := gocql.TimeUUID(), newID()
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, second, shard, otherOperation, otherNamespace)
	require.NoError(t, err)
	require.True(t, applied, "a different Namespace must remain able to publish on the staged shard")

	var stored string
	require.NoError(t, raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, admitted,
	).Consistency(gocql.Serial).Scan(&stored))
	require.Equal(t, admitted, stored, "staging must not remove an admitted intent")
	err = raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, delayed,
	).Consistency(gocql.Serial).Scan(&stored)
	require.ErrorIs(t, err, gocql.ErrNotFound, "the failed conditional batch must not insert the delayed intent")
	var markerNamespace gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT namespace_uid FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, "~namespace-mutation/"+otherNamespace.String()+"/"+otherOperation,
	).Consistency(gocql.Serial).Scan(&markerNamespace))
	require.Equal(t, otherNamespace, markerNamespace)

	require.NoError(t, raw.Query("INSERT INTO namespace_retirement_closures_by_operation (namespace_uid,operation_id) VALUES (?,?)", namespace, operation).Exec())
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, second, grant))
	require.ErrorIs(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, shard, true), datastore.ErrConflict)
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, first, shard, delayed, namespace)
	require.NoError(t, err)
	require.True(t, applied, "admission resumes after the gate closes")

	nextGrant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, second, namespace, newID())
	require.NoError(t, err)
	acquired, err = scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, nextGrant)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, nextGrant, shard, true))
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, first, grant))
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, first, shard, newID(), namespace)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a stale close must not reopen a later gate")
}

func TestProductCoverageUnrelatedIntentRetriesDuringStaging(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 5
	retiring, other := gocql.TimeUUID(), gocql.TimeUUID()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, second, retiring, newID())
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	staged := false
	restore := scylla.RunMutationBeforeForTest(first, "product-intent-coverage-insert", func() {
		if !staged {
			staged = true
			require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, grant, shard, true))
		}
	})
	applied, err := scylla.InsertProductCoverageIntentForTest(ctx, first, shard, newID(), other)
	restore()
	require.True(t, staged)
	require.NoError(t, err)
	require.True(t, applied, "a different Namespace must retry successfully after staging wins the CAS")
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, second, shard, newID(), retiring)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductCoverageDelayedUnrelatedIntentFencesSuccessorGate(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("import=%t", recovery), func(t *testing.T) {
			first, second, raw := newIsolatedTestStores(t)
			ctx := t.Context()
			const shard int8 = 5
			retiring, other := gocql.TimeUUID(), gocql.TimeUUID()
			operation := newID()
			grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, second, retiring, operation)
			require.NoError(t, err)
			acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, grant)
			require.NoError(t, err)
			require.True(t, acquired)
			require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, grant, shard, true))
			staged := false
			restore := scylla.RunMutationBeforeForTest(first, "product-intent-coverage-insert", func() {
				if staged {
					return
				}
				staged = true
				require.NoError(t, raw.Query("INSERT INTO namespace_retirement_closures_by_operation (namespace_uid,operation_id) VALUES (?,?)", retiring, operation).Exec())
				require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, second, grant))
				nextOperation := gocql.TimeUUID()
				if recovery {
					nextOperation[6] = nextOperation[6]&0x0f | 8<<4
				}
				next, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, second, other, nextOperation.String())
				require.NoError(t, err)
				acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, next)
				require.NoError(t, err)
				require.True(t, acquired)
				require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, next, shard, true))
			})
			id := newID()
			applied, err := scylla.InsertProductCoverageIntentForTest(ctx, first, shard, id, other)
			restore()
			require.True(t, staged)
			require.False(t, applied)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			var found string
			err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, id).
				Consistency(gocql.Serial).Scan(&found)
			require.ErrorIs(t, err, gocql.ErrNotFound)
		})
	}
}

func TestProductRecoveryDrainsCompletedIntentWithoutClock(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 0
	operation, owner := newID(), newID()
	applied, err := scylla.InsertProductCoverageIntentForTest(ctx, first, shard, operation)
	require.NoError(t, err)
	require.True(t, applied)
	pending := newID()
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, first, shard, pending)
	require.NoError(t, err)
	require.True(t, applied)
	future := time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET phase='COMPLETE',lease_epoch=5,lease_owner=?,lease_expires_at=?,next_attempt_at=? "+
			"WHERE queue_shard=? AND operation_id=?", owner, future, future, shard, operation,
	).Exec())
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?", future, shard, pending,
	).Exec())
	namespace := gocql.TimeUUID()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, first, namespace, newID())
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, shard, true))
	applied, err = scylla.InsertProductCoverageIntentForTest(ctx, second, shard, newID(), namespace)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	type result struct {
		processed int
		err       error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	for _, store := range []datastore.Datastore{first, second} {
		go func() {
			<-start
			count, err := store.(interface {
				RecoverProductMutationIntents(context.Context, int) (int, error)
			}).RecoverProductMutationIntents(ctx, 32)
			results <- result{processed: count, err: err}
		}()
	}
	close(start)
	observed := []result{<-results, <-results}
	total := 0
	for _, result := range observed {
		require.NoError(t, result.err)
		total += result.processed
	}
	require.Positive(t, total)
	var stored string
	err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operation).
		Consistency(gocql.Serial).Scan(&stored)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, pending).
		Consistency(gocql.Serial).Scan(&stored))
	require.Equal(t, pending, stored, "a nonterminal intent must not be retired")
}

func TestProductLifecycleBlockerPublicationFencesRevisions(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 3
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, shard))
	var generation gocql.UUID
	var baseline int64
	require.NoError(t, raw.Query(
		"SELECT coverage_generation,coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
	).Scan(&generation, &baseline))
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET dirty_enabled=true,dirty_retired_revision=? WHERE queue_shard=? AND operation_id=''", baseline, shard,
	).Exec())
	namespace, operation, owner := gocql.TimeUUID(), newID(), newID()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, first, namespace, operation)
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, shard, true))
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, grant, shard, true))
	_, err = scylla.InsertProductNamespaceCoverageBlockerForTest(ctx, first, namespace, operation, owner, 1, shard, 1)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "blocker publication requires the lifecycle grant")
	for range 2 {
		applied, err := scylla.InsertGatedNamespaceBlockerForTest(ctx, second, grant, owner, shard)
		require.NoError(t, err)
		require.True(t, applied)
		var revision int64
		require.NoError(t, raw.Query(
			"SELECT coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
		).Consistency(gocql.Serial).Scan(&revision))
		require.Equal(t, baseline+2, revision, "duplicate publication must not advance coverage")
	}

	var blockerNamespace, blockerGeneration gocql.UUID
	var blockerShard int8
	var fenceGeneration, leaseEpoch, blockerRevision int64
	var blockerOperation, phase, leaseOwner string
	require.NoError(t, raw.Query(
		"SELECT namespace_uid,product_shard,authority_fence_generation,operation,phase,lease_owner,lease_epoch,coverage_generation,coverage_revision "+
			"FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, "!namespace/"+namespace.String()+"/"+operation,
	).Consistency(gocql.Serial).Scan(&blockerNamespace, &blockerShard, &fenceGeneration,
		&blockerOperation, &phase, &leaseOwner, &leaseEpoch, &blockerGeneration, &blockerRevision))
	require.Equal(t, namespace, blockerNamespace)
	require.Equal(t, shard, blockerShard)
	require.EqualValues(t, 1, fenceGeneration)
	require.Equal(t, "namespace-lifecycle", blockerOperation)
	require.Equal(t, "PREPARED", phase)
	require.Equal(t, owner, leaseOwner)
	require.EqualValues(t, 1, leaseEpoch)
	require.Equal(t, generation, blockerGeneration)
	require.Equal(t, baseline+2, blockerRevision)

	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, shard, false))
	_, err = scylla.InsertGatedNamespaceBlockerForTest(ctx, second, grant, owner, shard)
	require.ErrorIs(t, err, datastore.ErrConflict, "a closed shard gate rejects a delayed blocker")

	var revision int64
	require.NoError(t, raw.Query(
		"SELECT coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
	).Consistency(gocql.Serial).Scan(&revision))
	require.Equal(t, baseline+3, revision)
	var journalKey string
	require.ErrorIs(t, raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id >= '~drift/' AND operation_id < '~drift0' LIMIT 1", shard,
	).Consistency(gocql.Serial).Scan(&journalKey), gocql.ErrNotFound)
}

func TestProductCoverageBlocksDeferredIntentAndInvalidatesAfterCreate(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 0
	operation := newID()
	require.NoError(t, raw.Query(
		"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,next_attempt_at,lease_owner,lease_expires_at) VALUES (?,?,?,?,?)",
		shard, operation, time.Now().Add(time.Hour), newID(), time.Now().Add(time.Hour),
	).Exec())
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))
	var revision, verified *int64
	readEvidence := func() {
		t.Helper()
		revision, verified = nil, nil
		require.NoError(t, raw.Query(
			"SELECT coverage_revision,coverage_verified_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
		).Consistency(gocql.Quorum).Scan(&revision, &verified))
	}
	readEvidence()
	require.NotNil(t, revision)
	require.Nil(t, verified, "leased and deferred intents must prevent certification")

	require.NoError(t, raw.Query(
		"DELETE FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operation,
	).Exec())
	resetTurn := func() {
		t.Helper()
		require.NoError(t, raw.Query(
			"UPDATE product_mutation_recovery_cursors_by_shard SET cursor_operation_id=? WHERE queue_shard=65", strconv.Itoa(int(shard)),
		).Exec())
	}
	resetTurn()
	require.NoError(t, second.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))
	readEvidence()
	require.NotNil(t, verified)
	require.Equal(t, *revision, *verified)
	initialRevision := *revision

	// Even an incompatible writer that did not advance the revision must
	// cause already-published evidence to be withdrawn when detected.
	require.NoError(t, raw.Query(
		"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,next_attempt_at) VALUES (?,?,?)",
		shard, operation, time.Now().Add(time.Hour),
	).Exec())
	resetTurn()
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))
	readEvidence()
	require.Nil(t, verified)
	require.NoError(t, raw.Query(
		"DELETE FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operation,
	).Exec())
	resetTurn()
	require.NoError(t, second.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))
	readEvidence()
	require.NotNil(t, verified)
	require.Equal(t, *revision, *verified)
	initialRevision = *revision

	namespace := &datastore.Namespace{UID: newID(), Name: "coverage-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "coverage-product")
	for productNamespaceShardForTest(product.UID) != shard {
		product.UID = newID()
	}
	product.ResourceVersion, product.Generation = "1", 1
	product.NamespaceUID = namespace.UID
	require.ErrorIs(t, first.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
	seedAndRecoverProductCreate(t, first, second, raw, product)
	readEvidence()
	require.Equal(t, initialRevision+1, *revision)
	require.Equal(t, initialRevision, *verified, "a completed new intent must invalidate old coverage")
	_, err := second.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "queue coverage alone is not activation proof")

	resetTurn()
	require.NoError(t, second.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 1))
	readEvidence()
	require.Equal(t, *revision, *verified)
}

func TestUnexpectedProductIntentWithdrawsUnstartedRoundWithPartialEnablement(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 0
	require.NoError(t, scylla.EnableProductDirtyForTest(ctx, first, 1))
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, shard))
	require.ErrorIs(t, scylla.AdvanceProductDirtyRoundForTest(ctx, first), datastore.ErrProjectionNotReady)
	var oldVersion string
	require.NoError(t, raw.Query("SELECT version FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&oldVersion))
	operation := newID()
	require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id) VALUES (?,?)",
		shard, operation).Exec())
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, second, shard), datastore.ErrProjectionNotReady)
	var revision int64
	var verified *int64
	require.NoError(t, raw.Query("SELECT coverage_revision,coverage_verified_revision FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=''", shard).Consistency(gocql.Serial).Scan(&revision, &verified))
	require.EqualValues(t, 2, revision)
	require.Nil(t, verified)
	var newVersion string
	var payload []byte
	require.NoError(t, raw.Query("SELECT version,paging_state FROM product_listing_projection_states_by_id WHERE id=?",
		"product-dirty-round-v1").Consistency(gocql.Serial).Scan(&newVersion, &payload))
	require.NotEqual(t, oldVersion, newVersion)
	var progress struct {
		Epoch int64 `json:"epoch"`
		Phase int   `json:"phase"`
	}
	require.NoError(t, json.Unmarshal(payload, &progress))
	require.EqualValues(t, 1, progress.Epoch)
	require.Zero(t, progress.Phase)
	applied, err := raw.Query("UPDATE product_listing_projection_states_by_id SET version=? WHERE id=? IF version=?",
		newID(), "product-dirty-round-v1", oldVersion).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.False(t, applied, "a round starter holding the old version must be fenced")
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, first, shard), datastore.ErrProjectionNotReady)
}
