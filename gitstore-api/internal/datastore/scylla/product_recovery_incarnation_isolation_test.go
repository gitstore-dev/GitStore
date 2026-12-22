// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductRecoveryTakeoverFencesDelayedRetirement(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "delayed-retirement-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, ns))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
	product := newProduct(ns.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	restoreFailure := scylla.FailMutationBeforeForTest(writer, "publish-target-retirement")
	err := writer.DeleteProduct(ctx, product.UID)
	restoreFailure()
	require.Error(t, err)
	shard, uid := productNamespaceShardForTest(product.UID), mustProductUUID(t, product.UID)
	var operationID string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID))
	var setupRetired bool
	require.NoError(t, raw.Query("SELECT translation_retired FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		ns.Name, product.CreationTimestamp, uid).Scan(&setupRetired))
	require.True(t, setupRetired, "setup must stop exactly at the retirement publish boundary")
	require.NoError(t, writer.Close())

	type intentState struct {
		phase string
		epoch int64
		owner string
	}
	readIntent := func() (intentState, error) {
		t.Helper()
		var state intentState
		var owner *string
		err := raw.Query("SELECT phase,lease_epoch,lease_owner FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, operationID).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Scan(&state.phase, &state.epoch, &owner)
		if owner != nil {
			state.owner = *owner
		}
		return state, err
	}
	type tombstoneState struct {
		retired   bool
		namespace string
		created   time.Time
	}
	readTombstone := func(target gocql.UUID) (tombstoneState, error) {
		t.Helper()
		var state tombstoneState
		err := raw.Query("SELECT retired,namespace,creation_timestamp FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?", "Product", target).
			SerialConsistency(gocql.Serial).Scan(&state.retired, &state.namespace, &state.created)
		return state, err
	}
	type sourceState struct {
		version  string
		identity string
		retired  bool
	}
	readSource := func() (sourceState, error) {
		t.Helper()
		var state sourceState
		err := raw.Query("SELECT resource_version,translation_source_identity,translation_retired FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
			ns.Name, product.CreationTimestamp, uid).Scan(&state.version, &state.identity, &state.retired)
		return state, err
	}
	target := datastore.TranslationTargetKey{NamespaceUID: ns.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name}

	oldWorker, newWorker := open(), open()
	snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, oldWorker, shard, operationID)
	require.NoError(t, err)
	oldClaim, ok, err := scylla.ClaimProductMutationForTest(ctx, oldWorker, snapshot)
	require.NoError(t, err)
	require.True(t, ok)

	// Pause the old worker after its final lease renewal and immediately before
	// the tombstone LWT that publishes the retirement.
	reached, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	restoreBarrier := scylla.RunMutationBeforeForTest(oldWorker, "publish-target-retirement", func() {
		close(reached)
		<-release
	})
	finished := make(chan struct{})
	var oldErr error
	go func() {
		defer close(finished)
		oldErr = scylla.RecoverProductMutationClaimForTest(ctx, oldWorker, oldClaim)
	}()
	t.Cleanup(func() {
		unblock()
		<-finished
		restoreBarrier()
	})
	select {
	case <-reached:
	case <-finished:
		t.Fatalf("old recovery finished before the retirement barrier: %v", oldErr)
	case <-time.After(30 * time.Second):
		t.Fatal("old recovery did not reach retirement barrier")
	}

	pausedIntent, err := readIntent()
	require.NoError(t, err)
	require.NotEmpty(t, pausedIntent.owner)
	pausedTombstone, err := readTombstone(uid)
	require.NoError(t, err)
	require.Equal(t, tombstoneState{retired: false, namespace: ns.Name}, tombstoneState{retired: pausedTombstone.retired, namespace: pausedTombstone.namespace})
	require.True(t, pausedTombstone.created.Equal(product.CreationTimestamp))
	pausedSource, err := readSource()
	require.NoError(t, err)
	require.Equal(t, product.ResourceVersion, pausedSource.version)
	require.NotEmpty(t, pausedSource.identity)
	require.True(t, pausedSource.retired)
	pausedHead, err := newWorker.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)

	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().UTC().Add(-time.Minute), shard, operationID).Exec())
	snapshot, err = scylla.ProductMutationClaimSnapshotForTest(ctx, newWorker, shard, operationID)
	require.NoError(t, err)
	newClaim, ok, err := scylla.ClaimProductMutationForTest(ctx, newWorker, snapshot)
	require.NoError(t, err)
	require.True(t, ok)
	takenOver, err := readIntent()
	require.NoError(t, err)
	require.Equal(t, pausedIntent.phase, takenOver.phase)
	require.Greater(t, takenOver.epoch, pausedIntent.epoch)
	require.NotEqual(t, pausedIntent.owner, takenOver.owner)

	unblock()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("old recovery did not return after release")
	}
	require.ErrorIs(t, oldErr, datastore.ErrConflict)

	// The stale commit must leave every persisted retirement record untouched.
	afterStale, err := readTombstone(uid)
	require.NoError(t, err)
	require.False(t, afterStale.retired, "a worker delayed after validation must not publish after takeover")
	require.Equal(t, pausedTombstone.namespace, afterStale.namespace)
	require.True(t, afterStale.created.Equal(pausedTombstone.created))
	sourceAfterStale, err := readSource()
	require.NoError(t, err)
	require.Equal(t, pausedSource, sourceAfterStale)
	headAfterStale, err := newWorker.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, pausedHead, headAfterStale)
	intentAfterStale, err := readIntent()
	require.NoError(t, err)
	require.Equal(t, takenOver, intentAfterStale)

	// The takeover owner explicitly resumes and completes the deletion retirement.
	restoreBarrier()
	require.NoError(t, scylla.RecoverProductMutationClaimForTest(ctx, newWorker, newClaim))
	completed, err := readTombstone(uid)
	require.NoError(t, err)
	require.True(t, completed.retired)
	require.Equal(t, ns.Name, completed.namespace)
	require.True(t, completed.created.Equal(product.CreationTimestamp))
	requireProductProjectionRetirementSentinel(t, raw, product)
	_, err = readIntent()
	require.ErrorIs(t, err, gocql.ErrNotFound)
	head, err := newWorker.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, head.Phase)
	require.Nil(t, head.Evidence)
	require.Nil(t, head.Intent)
	_, err = newWorker.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	// Actual restart: close both workers and reopen from durable state only.
	require.NoError(t, oldWorker.Close())
	require.NoError(t, newWorker.Close())
	restarted := open()
	processed, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Zero(t, processed)
	restartedHead, err := restarted.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, head, restartedHead)
	_, err = restarted.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	// A replacement Namespace incarnation must be unaffected by the stale claim.
	require.NoError(t, restarted.DeleteNamespace(ctx, ns.UID))
	for range 3 {
		_, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 256)
		require.NoError(t, err)
	}
	replacementNS := &datastore.Namespace{UID: newID(), Name: ns.Name}
	require.NoError(t, restarted.CreateNamespace(ctx, replacementNS))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, replacementNS.UID))
	replacement := newProduct(ns.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation, replacement.Body = "1", 1, `{"source":"replacement"}`
	require.NoError(t, restarted.CreateProduct(ctx, replacement))
	replacementUID := mustProductUUID(t, replacement.UID)
	replacementTarget := datastore.TranslationTargetKey{NamespaceUID: replacementNS.UID, APIVersion: replacement.APIVersion, Kind: "Product", Name: replacement.Name}
	fences := restarted.(datastore.TranslationTargetWriteFenceStore)
	replacementBefore, err := restarted.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	replacementHeadBefore, err := fences.GetTranslationTargetFence(ctx, replacementTarget)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, replacementHeadBefore.Phase)
	require.NotNil(t, replacementHeadBefore.Evidence)
	require.Equal(t, replacement.UID, replacementHeadBefore.Evidence.UID)
	replacementTombstoneBefore, replacementTombstoneErr := readTombstone(replacementUID)

	require.ErrorIs(t, scylla.RecoverProductMutationClaimForTest(ctx, restarted, oldClaim), datastore.ErrConflict)
	processed, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Zero(t, processed)

	replacementAfter, err := restarted.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	require.Equal(t, replacementBefore, replacementAfter)
	require.Equal(t, replacementNS.UID, replacementAfter.NamespaceUID)
	byName, err := restarted.GetProductByName(ctx, ns.Name, product.Name)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, byName.UID)
	replacementHeadAfter, err := fences.GetTranslationTargetFence(ctx, replacementTarget)
	require.NoError(t, err)
	require.Equal(t, replacementHeadBefore, replacementHeadAfter)
	replacementTombstoneAfter, err := readTombstone(replacementUID)
	require.Equal(t, replacementTombstoneErr, err)
	require.Equal(t, replacementTombstoneBefore.retired, replacementTombstoneAfter.retired)
	oldTombstone, err := readTombstone(uid)
	require.NoError(t, err)
	require.True(t, oldTombstone.retired)
	require.Equal(t, ns.Name, oldTombstone.namespace)
}

func TestProductRecoveryOldIncarnationPreservesReplacementPersistentState(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	old := &datastore.Namespace{UID: newID(), Name: "old-incarnation-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, old))
	oldUID := mustProductUUID(t, old.UID)
	activateProductNamespaceFences(t, raw, oldUID)
	product := newProduct(old.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))

	restore := scylla.FailMutationAfterForTest(writer, "delete-authoritative")
	err := writer.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	shard := productNamespaceShardForTest(product.UID)
	var operationID, phase, state, fenceOperation string
	var fenceGeneration int64
	require.NoError(t, raw.Query("SELECT operation_id,phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID, &phase))
	require.Equal(t, "PREPARED", phase)
	require.NoError(t, raw.Query("SELECT namespace_state,fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1", oldUID, shard).
		Scan(&state, &fenceGeneration, &fenceOperation))
	require.Equal(t, "ACTIVE", state)
	require.Equal(t, operationID, fenceOperation)
	var removed gocql.UUID
	var nameFence string
	require.NoError(t, raw.Query("SELECT uid,product_name_fence FROM products_by_identity WHERE namespace=? AND name=?",
		old.Name, product.Name).Scan(&removed, &nameFence))
	require.Contains(t, nameFence, `"state":"RETIRED"`)
	var uidFence string
	require.NoError(t, raw.Query("SELECT uid,product_uid_fence FROM products_by_uid WHERE uid=?", mustProductUUID(t, product.UID)).Scan(&removed, &uidFence))
	require.Contains(t, uidFence, `"state":"RETIRED"`)
	// Model the next fence CAS after the delete's committed projections.
	applied, err := raw.Query("UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='' WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=?",
		oldUID, shard, fenceGeneration, operationID).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, writer.DeleteNamespace(ctx, old.UID))
	require.NoError(t, writer.Close())

	restarted := open()
	replacementNS := &datastore.Namespace{UID: newID(), Name: old.Name}
	require.NoError(t, restarted.CreateNamespace(ctx, replacementNS))
	replacement := newProduct(old.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation, replacement.Body = "1", 1, `{"source":"replacement"}`
	require.NoError(t, restarted.CreateProduct(ctx, replacement))
	replacementUID, namespaceUID := mustProductUUID(t, replacement.UID), mustProductUUID(t, replacementNS.UID)
	before, err := restarted.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)

	type claim struct {
		generation int64
		operation  string
		state      string
		owner      gocql.UUID
	}
	readClaims := func() (claim, claim) {
		t.Helper()
		var name, uid claim
		require.NoError(t, raw.Query("SELECT generation,operation_id,state,owner_uid FROM product_name_claims_by_key WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
			namespaceUID, productNamespaceShardForTest(replacement.Name), replacement.Name).Scan(&name.generation, &name.operation, &name.state, &name.owner))
		require.NoError(t, raw.Query("SELECT generation,operation_id,state,namespace_uid FROM product_uid_claims_by_uid WHERE uid=?", replacementUID).
			Scan(&uid.generation, &uid.operation, &uid.state, &uid.owner))
		return name, uid
	}
	nameClaim, uidClaim := readClaims()
	require.Equal(t, replacementUID, nameClaim.owner)
	require.Equal(t, namespaceUID, uidClaim.owner)
	require.Equal(t, "LIVE", nameClaim.state)
	require.Equal(t, "LIVE", uidClaim.state)
	targetKey := datastore.TranslationTargetKey{NamespaceUID: replacementNS.UID, APIVersion: replacement.APIVersion, Kind: "Product", Name: replacement.Name}
	fences := restarted.(datastore.TranslationTargetWriteFenceStore)
	targetBefore, err := fences.GetTranslationTargetFence(ctx, targetKey)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, targetBefore.Phase)
	require.NotNil(t, targetBefore.Evidence)
	require.Equal(t, replacement.UID, targetBefore.Evidence.UID)
	require.NoError(t, raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operationID).Scan(&phase))
	require.Equal(t, "PREPARED", phase)

	processed, recoveryErr := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed)
	if recoveryErr != nil {
		var attempts int
		require.NoError(t, raw.Query("SELECT attempt FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operationID).Scan(&attempts))
		require.Positive(t, attempts)
	}
	after, err := restarted.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Equal(t, replacementNS.UID, after.NamespaceUID)
	byName, err := restarted.GetProductByName(ctx, old.Name, product.Name)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, byName.UID)
	nameAfter, uidAfter := readClaims()
	require.Equal(t, nameClaim, nameAfter)
	require.Equal(t, uidClaim, uidAfter)
	targetAfter, err := fences.GetTranslationTargetFence(ctx, targetKey)
	require.NoError(t, err)
	require.Equal(t, targetBefore, targetAfter)
	var authorityVersion, authorityMarker string
	require.NoError(t, raw.Query("SELECT resource_version,mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, productNamespaceShardForTest(replacement.UID), replacement.CreationTimestamp, replacementUID).Scan(&authorityVersion, &authorityMarker))
	require.Equal(t, replacement.ResourceVersion, authorityVersion)
	require.Empty(t, authorityMarker)
}
