// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func namespaceLifecycleProgress(t *testing.T, raw *gocql.Session, namespace gocql.UUID, field string) int {
	t.Helper()
	var owner string
	require.NoError(t, raw.Query("SELECT owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", namespace).Scan(&owner))
	require.True(t, strings.HasPrefix(owner, "namespace-retirement-v1:"))
	var operation map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(owner, "namespace-retirement-v1:")), &operation))
	value, _ := operation[field].(float64)
	return int(value)
}

func TestNamespaceRetirementAfterAutomaticProductRegistryRecovery(t *testing.T) {
	writer, raw, _ := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	recovery, ok := writer.(interface {
		AdvanceProductRegistryRecovery(context.Context, int) (bool, error)
	})
	require.True(t, ok)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	done := false
	for range 100 {
		var err error
		done, err = recovery.AdvanceProductRegistryRecovery(ctx, 64)
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done, "registry import and source barrier cleanup must complete")
	var phase string
	require.NoError(t, raw.Query("SELECT fence_phase FROM product_registry_by_key WHERE registry_id='global' AND entry_kind='G' AND entry_key=''").
		Consistency(gocql.Serial).Scan(&phase))
	require.Equal(t, "ACTIVE", phase)
	require.ErrorIs(t, writer.CreateProduct(ctx, newProduct(namespace.Name, "still-closed")), datastore.ErrProjectionNotReady)

	retirementCtx := scylla.WithProductNamespaceLifecycleGateForTest(ctx)
	require.NoError(t, writer.DeleteNamespace(retirementCtx, namespace.UID))
	_, err := writer.GetNamespace(ctx, namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	var owner *string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_namespace_lifecycle_gate_by_id WHERE gate_id='global'").Scan(&owner))
	require.Nil(t, owner)
}

func TestNamespaceRetirementAfterCleanupOfPersistedRegistryBarrier(t *testing.T) {
	writer, raw, _ := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	synthetic, err := gocql.RandomUUID()
	require.NoError(t, err)
	operation, err := gocql.RandomUUID()
	require.NoError(t, err)
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(t.Context(), writer, synthetic, operation.String())
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(t.Context(), writer, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	for shard := int8(0); shard < 3; shard++ {
		require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(t.Context(), writer, grant, shard, true))
	}
	var generation gocql.UUID
	var epoch int64
	require.NoError(t, raw.Query("SELECT generation,epoch FROM product_namespace_lifecycle_gate_by_id WHERE gate_id='global'").Scan(&generation, &epoch))
	payload, err := json.Marshal(map[string]any{
		"namespace": synthetic.String(), "operation": operation.String(), "acquired": true, "staged": 3,
		"grant": map[string]any{"generation": generation.String(), "epoch": epoch,
			"namespace_uid": synthetic.String(), "operation_id": operation.String()},
	})
	require.NoError(t, err)
	owner, err := gocql.RandomUUID()
	require.NoError(t, err)
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,fence_generation,fence_owner,fence_phase) VALUES ('global','G','',1,?,'RECOVERING')", owner).Exec())
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES ('global','P','source-barrier',1,?,false)", payload).Exec())

	done := false
	for attempt := 0; attempt < 100; attempt++ {
		done, err = scylla.AdvanceProductRegistryCleanupForTest(t.Context(), writer)
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done)
	require.Error(t, scylla.StageProductNamespaceLifecycleShardForTest(t.Context(), writer, grant, 40, true),
		"a delayed legacy importer must not restage a shard")
	ctx := scylla.WithProductNamespaceLifecycleGateForTest(t.Context())
	require.NoError(t, writer.DeleteNamespace(ctx, namespace.UID))
	_, err = writer.GetNamespace(t.Context(), namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestNamespaceLifecycleProgressSurvivesBoundedTurns(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	uid := mustProductUUID(t, namespace.UID)
	ctx, cancel := context.WithTimeout(scylla.WithProductNamespaceLifecycleGateForTest(t.Context()), 2*time.Second)
	restore := scylla.FailMutationAfterForTest(writer, "namespace-lifecycle-capacity-checkpoint")
	err := writer.DeleteNamespace(ctx, namespace.UID)
	restore()
	cancel()
	require.Error(t, err)

	for _, step := range []struct{ hook, field string }{
		{"namespace-lifecycle-capacity-checkpoint", "lifecycle_capacity"},
		{"namespace-lifecycle-stage-checkpoint", "lifecycle_stage"},
		{"namespace-lifecycle-inspect-checkpoint", "lifecycle_inspect"},
		{"namespace-lifecycle-inspect-empty-checkpoint", "lifecycle_inspect_empty"},
		{"namespace-lifecycle-blocker-checkpoint", "lifecycle_blockers"},
		{"namespace-lifecycle-retire-stage-checkpoint", "lifecycle_retire_stage"},
		{"namespace-lifecycle-retire-proof-checkpoint", "lifecycle_retire_proof"},
		{"namespace-lifecycle-retire-commit-checkpoint", "lifecycle_retire_commit"},
		{"namespace-lifecycle-cleanup-checkpoint", "lifecycle_cleanup"},
		{"namespace-lifecycle-grant-fence-checkpoint", "lifecycle_grant_fence"},
		{"namespace-lifecycle-close-checkpoint", "lifecycle_close"},
	} {
		t.Run(step.field, func(t *testing.T) {
			// A crash or deadline after a checkpoint must not restart that
			// phase at shard zero on the next independently opened replica.
			for attempt := 0; attempt < 32; attempt++ {
				if namespaceLifecycleProgress(t, raw, uid, step.field) >= 1 {
					return
				}
				replica := open()
				restore := scylla.FailMutationAfterForTest(replica, step.hook)
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				err := scylla.RecoverNamespaceRetirementForTest(ctx, replica, uid)
				cancel()
				restore()
				require.Error(t, err)
			}
			t.Fatalf("%s made no bounded progress", step.field)
		})
	}
	for attempt := 0; attempt < 32; attempt++ {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		err = scylla.RecoverNamespaceRetirementForTest(ctx, open(), uid)
		cancel()
		if err == nil {
			_, err = writer.GetNamespace(t.Context(), namespace.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			return
		}
	}
	t.Fatal("Namespace retirement did not finish in bounded turns")
}

func TestNamespaceLifecycleAbortProgressSurvivesBoundedTurns(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	product := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, writer.CreateProduct(t.Context(), product))
	uid := mustProductUUID(t, namespace.UID)
	ctx, cancel := context.WithTimeout(scylla.WithProductNamespaceLifecycleGateForTest(t.Context()), 2*time.Second)
	restore := scylla.FailMutationAfterForTest(writer, "namespace-lifecycle-abort-checkpoint")
	err := writer.DeleteNamespace(ctx, namespace.UID)
	cancel()
	restore()
	require.Error(t, err)
	for _, target := range []int{1, 2} {
		for attempt := 0; attempt < 32; attempt++ {
			if namespaceLifecycleProgress(t, raw, uid, "lifecycle_abort") >= target {
				break
			}
			replica := open()
			restore := scylla.FailMutationAfterForTest(replica, "namespace-lifecycle-abort-checkpoint")
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			_ = scylla.RecoverNamespaceRetirementForTest(ctx, replica, uid)
			cancel()
			restore()
		}
		require.GreaterOrEqual(t, namespaceLifecycleProgress(t, raw, uid, "lifecycle_abort"), target)
	}
	for attempt := 0; attempt < 64; attempt++ {
		var owner *string
		require.NoError(t, raw.Query("SELECT owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", uid).Scan(&owner))
		if owner == nil {
			_, err := writer.GetProduct(t.Context(), product.UID)
			require.NoError(t, err)
			return
		}
		replica := open()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		_ = scylla.RecoverNamespaceRetirementForTest(ctx, replica, uid)
		cancel()
	}
	t.Fatal("Namespace abort did not finish in bounded turns")
}

func TestNamespaceLifecycleUngatedProgressSurvivesBoundedTurns(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	uid := mustProductUUID(t, namespace.UID)
	restore := scylla.FailMutationAfterForTest(writer, "namespace-lifecycle-inspect-checkpoint")
	err := writer.DeleteNamespace(t.Context(), namespace.UID)
	restore()
	require.Error(t, err)
	require.Equal(t, 1, namespaceLifecycleProgress(t, raw, uid, "lifecycle_inspect"))
	for attempt := 0; attempt < 64; attempt++ {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		err = scylla.RecoverNamespaceRetirementForTest(ctx, open(), uid)
		cancel()
		if err == nil {
			_, err = writer.GetNamespace(t.Context(), namespace.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			return
		}
	}
	t.Fatal("ungated Namespace retirement did not finish in bounded turns")
}

func TestProductNamespaceLifecycleGateFencesLateStagingAndBlockers(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := gocql.TimeUUID()
	operation := newID()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, first, namespace, operation)
	require.NoError(t, err)
	competitor, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, second, gocql.TimeUUID(), newID())
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	acquired, err = scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, grant)
	require.NoError(t, err)
	require.True(t, acquired, "the same frozen grant resolves a lost acknowledgment")
	acquired, err = scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, competitor)
	require.NoError(t, err)
	require.False(t, acquired)

	const shard int8 = 2
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, shard))
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, shard, true))
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, grant, shard, true))
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, first, shard), datastore.ErrProjectionNotReady)
	var verified *int64
	require.NoError(t, raw.Query("SELECT coverage_verified_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard).Scan(&verified))
	require.Nil(t, verified)
	applied, err := scylla.InsertGatedNamespaceBlockerForTest(ctx, first, grant, newID(), shard)
	require.NoError(t, err)
	require.True(t, applied)

	const capacityShard int8 = 4
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, capacityShard))
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET coverage_revision=?,dirty_enabled=true,dirty_retired_revision=0 WHERE queue_shard=? AND operation_id=''", int64(9998), capacityShard).Exec())
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, capacityShard, true))
	applied, err = scylla.InsertGatedNamespaceBlockerForTest(ctx, first, grant, newID(), capacityShard)
	require.NoError(t, err)
	require.True(t, applied)
	require.ErrorIs(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, first, grant), datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query("INSERT INTO namespace_retirement_closures_by_operation (namespace_uid,operation_id) VALUES (?,?)", namespace, operation).Exec())
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, second, grant))
	var finalRevision int64
	require.NoError(t, raw.Query("SELECT coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", capacityShard).Scan(&finalRevision))
	require.Equal(t, int64(10001), finalRevision)
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, first, grant))
	require.ErrorIs(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, shard, true), datastore.ErrConflict)
	require.ErrorIs(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, 3, true), datastore.ErrConflict)
	_, err = scylla.InsertGatedNamespaceBlockerForTest(ctx, first, grant, newID(), shard)
	require.ErrorIs(t, err, datastore.ErrConflict)
	acquired, err = scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, grant)
	require.NoError(t, err)
	require.False(t, acquired)
	acquired, err = scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, competitor)
	require.NoError(t, err)
	require.False(t, acquired, "a delayed initial acquisition must not reuse a released epoch")
	nextOperation := newID()
	nextGrant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, second, namespace, nextOperation)
	require.NoError(t, err)
	acquired, err = scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, second, nextGrant)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, nextGrant, shard, true))
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, first, grant),
		"a delayed closer must not block or revoke a later gate")
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, first, shard), datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query("INSERT INTO namespace_retirement_closures_by_operation (namespace_uid,operation_id) VALUES (?,?)", namespace, nextOperation).Exec())
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, second, nextGrant))
	require.NoError(t, scylla.CloseProductNamespaceLifecycleGateForTest(ctx, first, grant))
}

func TestProductRegistrySourceGateExcludesLateQueueWriters(t *testing.T) {
	writer, recovery, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace, operation := gocql.TimeUUID(), gocql.TimeUUID()
	operation[6] = operation[6]&0x0f | 8<<4
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, recovery, namespace, operation.String())
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, recovery, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	const shard int8 = 7
	const earlierShard int8 = 8
	applied, err := scylla.InsertProductCoverageIntentForTest(ctx, writer, earlierShard, newID())
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, recovery, grant, earlierShard, true))
	empty, err := scylla.ProductRegistrySourceShardEmptyForTest(ctx, recovery, grant, earlierShard)
	require.NoError(t, err)
	require.False(t, empty, "an admitted intent must remain visible even before source rows exist")
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, writer, shard))
	lateOperation := newID()
	reached, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "product-intent-coverage-insert", func() {
		close(reached)
		<-resume
	})
	type result struct {
		applied bool
		err     error
	}
	done, finished := make(chan result, 1), make(chan struct{})
	go func() {
		defer close(finished)
		applied, err := scylla.InsertProductCoverageIntentForTest(ctx, writer, shard, lateOperation)
		done <- result{applied, err}
	}()
	defer func() { unblock(); <-finished; restore() }()
	select {
	case <-reached:
	case result := <-done:
		t.Fatalf("intent did not reach publication CAS: %+v", result)
	case <-time.After(30 * time.Second):
		t.Fatal("intent did not reach publication CAS")
	}
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, recovery, grant, shard, true))
	empty, err = scylla.ProductRegistrySourceShardEmptyForTest(ctx, recovery, grant, shard)
	require.NoError(t, err)
	require.True(t, empty)
	applied, err = scylla.InsertGatedNamespaceBlockerForTest(ctx, writer, grant, newID(), shard)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, applied)

	unblock()
	select {
	case result := <-done:
		require.False(t, result.applied)
		require.ErrorIs(t, result.err, datastore.ErrProjectionNotReady)
	case <-time.After(30 * time.Second):
		t.Fatal("delayed intent did not return")
	}
	var found string
	err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, lateOperation).Scan(&found)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	empty, err = scylla.ProductRegistrySourceShardEmptyForTest(ctx, recovery, grant, shard)
	require.NoError(t, err)
	require.True(t, empty)
}

func TestProductRegistrySourceShardDetectsNamespaceBlocker(t *testing.T) {
	writer, _, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, writer, gocql.TimeUUID(), newID())
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, writer, grant)
	require.NoError(t, err)
	require.True(t, acquired)
	const shard int8 = 9
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, writer, grant, shard, true))
	applied, err := scylla.InsertGatedNamespaceBlockerForTest(ctx, writer, grant, newID(), shard)
	require.NoError(t, err)
	require.True(t, applied)
	empty, err := scylla.ProductRegistrySourceShardEmptyForTest(ctx, writer, grant, shard)
	require.NoError(t, err)
	require.False(t, empty)
}

func TestProductDirtyEnablementRacesNamespaceLifecycleGate(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	grant, err := scylla.PlanProductNamespaceLifecycleGrantForTest(ctx, first, gocql.TimeUUID(), newID())
	require.NoError(t, err)
	acquired, err := scylla.AcquireProductNamespaceLifecycleGateForTest(ctx, first, grant)
	require.NoError(t, err)
	require.True(t, acquired)

	const firstShard int8 = 0
	coverage := first.(interface {
		AdvanceProductMutationDirtyCoverage(context.Context, int) error
	})
	require.NoError(t, coverage.AdvanceProductMutationDirtyCoverage(ctx, 1))
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, firstShard))
	var generation gocql.UUID
	var revision int64
	var enabled *bool
	var retired *int64
	read := func(shard int8) {
		t.Helper()
		require.NoError(t, raw.Query(
			"SELECT coverage_generation,coverage_revision,dirty_enabled,dirty_retired_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
		).Scan(&generation, &revision, &enabled, &retired))
	}
	read(firstShard)
	require.Nil(t, enabled, "an unactivated recovery replica must not enable dirty tracking")
	_, err = scylla.AdvanceProductDirtyRetentionForTest(ctx, first, firstShard, generation, revision, 1)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	read(firstShard)
	require.Nil(t, retired, "retention cannot advance before dirty enablement")

	paused, resume := make(chan struct{}), make(chan struct{})
	var pauseOnce, resumeOnce sync.Once
	release := func() { resumeOnce.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(first, "namespace-lifecycle-gate-stage", func() {
		pauseOnce.Do(func() {
			close(paused)
			<-resume
		})
	})
	done := make(chan error, 1)
	go func() {
		done <- scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, firstShard, true)
	}()
	finished := false
	defer func() {
		release()
		if !finished {
			<-done
		}
		restore()
	}()
	select {
	case <-paused:
	case <-time.After(60 * time.Second):
		t.Fatal("lifecycle staging did not reach its conditional update")
	}
	require.NoError(t, scylla.EnableProductDirtyForTest(ctx, second, 1))
	read(firstShard)
	require.NotNil(t, enabled)
	require.True(t, *enabled)
	require.NotNil(t, retired)
	require.EqualValues(t, 1, revision)
	require.Equal(t, revision, *retired)
	release()
	stageErr := <-done
	finished = true
	require.NoError(t, stageErr)
	restore()
	read(firstShard)
	require.EqualValues(t, 2, revision)
	require.NotNil(t, retired)
	require.EqualValues(t, 1, *retired)
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, second, firstShard), datastore.ErrProjectionNotReady)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, grant, firstShard, false))
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, firstShard))

	const secondShard int8 = 1
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, secondShard))
	read(secondShard)
	oldGeneration, oldRevision := generation, revision
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, first, grant, secondShard, true))
	stale, err := raw.Query(
		"UPDATE product_mutation_intents_by_shard SET coverage_revision=?,dirty_enabled=true,dirty_retired_revision=? "+
			"WHERE queue_shard=? AND operation_id='' IF coverage_generation=? AND coverage_revision=? AND dirty_enabled=null AND dirty_retired_revision=null",
		oldRevision+1, oldRevision+1, secondShard, oldGeneration, oldRevision,
	).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.False(t, stale, "a stale enablement CAS cannot erase a lifecycle revision")
	require.NoError(t, scylla.EnableProductDirtyForTest(ctx, second, 1))
	read(secondShard)
	require.NotNil(t, enabled)
	require.True(t, *enabled)
	require.NotNil(t, retired)
	require.Equal(t, oldRevision+2, revision)
	require.Equal(t, revision, *retired)
	require.ErrorIs(t, scylla.VerifyProductCoverageShardForTest(ctx, second, secondShard), datastore.ErrProjectionNotReady)
	require.NoError(t, scylla.StageProductNamespaceLifecycleShardForTest(ctx, second, grant, secondShard, false))
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(ctx, first, secondShard))
}

func TestNamespaceLifecycleIgnoresRetiredDirtyCapacity(t *testing.T) {
	writer, raw, _ := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	const shard int8 = 4
	require.NoError(t, scylla.VerifyProductCoverageShardForTest(t.Context(), writer, shard))
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET coverage_revision=?,dirty_enabled=true,dirty_retired_revision=0 WHERE queue_shard=? AND operation_id=''", int64(9998), shard).Exec())
	ctx := scylla.WithProductNamespaceLifecycleGateForTest(t.Context())
	require.NoError(t, writer.DeleteNamespace(ctx, namespace.UID))
	_, err := writer.GetNamespace(t.Context(), namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestNamespaceDeletionPreservesRetiredDirtyJournal(t *testing.T) {
	writer, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	first := newRetirementRaceNamespace(t, writer)
	second := newRetirementRaceNamespace(t, writer)
	for range 16 {
		require.NoError(t, scylla.EnableProductDirtyForTest(ctx, writer, 4))
	}

	shards := []int8{0, 1}
	baselines := make(map[int8]int64, len(shards))
	generations := make(map[int8]gocql.UUID, len(shards))
	payload := fmt.Sprintf(`{"namespace_uid":%q,"product_uid":"","operation_id":%q,"created":"0001-01-01T00:00:00Z","names":null,"kind":"namespace-lifecycle"}`, first.UID, newID())
	for _, shard := range shards {
		var generation gocql.UUID
		var retired int64
		require.NoError(t, raw.Query(
			"SELECT coverage_generation,dirty_retired_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
		).Scan(&generation, &retired))
		baselines[shard] = retired
		generations[shard] = generation
		for start := int64(1); start <= 9997; start += 32 {
			batch := raw.NewBatch(gocql.UnloggedBatch).WithContext(ctx)
			for offset := int64(0); offset < 32 && start+offset <= 9997; offset++ {
				key := fmt.Sprintf("~drift/%s/%020d", generation, retired+start+offset)
				batch.Query("INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,intent_payload) VALUES (?,?,?)", shard, key, payload)
			}
			require.NoError(t, raw.ExecuteBatch(batch))
		}
		require.NoError(t, raw.Query(
			"UPDATE product_mutation_intents_by_shard SET coverage_revision=? WHERE queue_shard=? AND operation_id=''",
			retired+9997, shard,
		).Exec())
	}
	deleteCtx := scylla.WithProductNamespaceLifecycleGateForTest(ctx)
	require.NoError(t, writer.DeleteNamespace(deleteCtx, first.UID))
	for _, shard := range shards {
		var revision int64
		require.NoError(t, raw.Query(
			"SELECT coverage_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
		).Scan(&revision))
		require.Equal(t, baselines[shard]+10000, revision)
	}

	for _, shard := range shards {
		var retired int64
		require.NoError(t, raw.Query(
			"SELECT dirty_retired_revision FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=''", shard,
		).Scan(&retired))
		require.Equal(t, baselines[shard], retired)
		var key string
		require.NoError(t, raw.Query(
			"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, fmt.Sprintf("~drift/%s/%020d", generations[shard], baselines[shard]+1),
		).Scan(&key))
		require.NoError(t, raw.Query(
			"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, fmt.Sprintf("~drift/%s/%020d", generations[shard], baselines[shard]+33),
		).Scan(&key))
	}

	require.NoError(t, writer.DeleteNamespace(deleteCtx, second.UID))
	_, err := writer.GetNamespace(ctx, second.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestNamespaceLifecycleGateTakeoverFencesDelayedStage(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "namespace-lifecycle-gate-stage", func() {
		close(paused)
		<-resume
	})
	done := make(chan error, 1)
	ctx := scylla.WithProductNamespaceLifecycleGateForTest(t.Context())
	go func() { done <- writer.DeleteNamespace(ctx, namespace.UID) }()
	finished := false
	defer func() {
		release()
		if !finished {
			<-done
		}
		restore()
	}()
	select {
	case <-paused:
	case <-time.After(60 * time.Second):
		t.Fatal("lifecycle gate stage did not pause")
	}
	recovery := open()
	recoverAutomaticNamespaceSweep(t, recovery)
	_, err := recovery.GetNamespace(t.Context(), namespace.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	release()
	err = <-done
	finished = true
	require.Error(t, err, "delayed staging must not restore a closed gate")
	var owner *string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_namespace_lifecycle_gate_by_id WHERE gate_id='global'").Scan(&owner))
	require.Nil(t, owner)
}

func TestNamespaceRetirementAllowsUnrelatedIntentOnStagedShard(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	retiring := newRetirementRaceNamespace(t, writer)
	other := newRetirementRaceNamespace(t, writer)
	ctx := scylla.WithProductNamespaceLifecycleGateForTest(t.Context())
	restore := scylla.FailMutationAfterForTest(writer, "namespace-lifecycle-stage-checkpoint")
	err := writer.DeleteNamespace(ctx, retiring.UID)
	restore()
	require.Error(t, err)

	retiringUID, err := gocql.ParseUUID(retiring.UID)
	require.NoError(t, err)
	otherUID, err := gocql.ParseUUID(other.UID)
	require.NoError(t, err)
	const shard int8 = 0
	applied, err := scylla.InsertProductCoverageIntentForTest(t.Context(), writer, shard, newID(), retiringUID)
	require.False(t, applied)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	otherOperation := newID()
	applied, err = scylla.InsertProductCoverageIntentForTest(t.Context(), writer, shard, otherOperation, otherUID)
	require.NoError(t, err)
	require.True(t, applied)

	recovery := open()
	recoverAutomaticNamespaceSweep(t, recovery)
	_, err = recovery.GetNamespace(t.Context(), retiring.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	_, err = recovery.GetNamespace(t.Context(), other.UID)
	require.NoError(t, err)
	var markerNamespace gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT namespace_uid FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, "~namespace-mutation/"+other.UID+"/"+otherOperation,
	).Consistency(gocql.Serial).Scan(&markerNamespace))
	require.Equal(t, otherUID, markerNamespace)
}

func TestNamespaceLifecycleGateClosesOnAbortAndRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := scylla.WithProductNamespaceLifecycleGateForTest(t.Context())
	namespace := newRetirementRaceNamespace(t, writer)
	product := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, writer.CreateProduct(t.Context(), product))
	require.ErrorIs(t, writer.DeleteNamespace(ctx, namespace.UID), datastore.ErrNamespaceNotEmpty)
	_, err := writer.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	var owner *string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_namespace_lifecycle_gate_by_id WHERE gate_id='global'").Scan(&owner))
	require.Nil(t, owner)

	empty := newRetirementRaceNamespace(t, writer)
	restore := scylla.FailMutationBeforeForTest(writer, "namespace-retirement-closed")
	require.Error(t, writer.DeleteNamespace(ctx, empty.UID))
	restore()
	recoverAutomaticNamespaceSweep(t, open())
	_, err = writer.GetNamespace(t.Context(), empty.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, raw.Query("SELECT operation_id FROM product_namespace_lifecycle_gate_by_id WHERE gate_id='global'").Scan(&owner))
	require.Nil(t, owner)
}
