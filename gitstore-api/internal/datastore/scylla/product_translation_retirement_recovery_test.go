// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationRetirementRecoveryIsIdempotent(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "retirement-recovery-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, ns))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
	product := newProduct(ns.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	restore := scylla.FailMutationBeforeForTest(writer, "publish-target-retirement")
	err := writer.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	clock := writer.(datastore.TranslationTargetMutationEpochStore)
	_, err = clock.ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	uid := mustProductUUID(t, product.UID)
	var identity string
	var retired bool
	require.NoError(t, raw.Query("SELECT translation_source_identity,translation_retired FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		ns.Name, product.CreationTimestamp, uid).Scan(&identity, &retired))
	require.True(t, retired)
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid).Scan(&retired))
	require.False(t, retired)
	target := datastore.TranslationTargetKey{
		NamespaceUID: ns.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	}
	fences := writer.(datastore.TranslationTargetWriteFenceStore)
	head, err := fences.GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.NotNil(t, head.Evidence)
	require.Equal(t, product.UID, head.Evidence.UID)
	require.NoError(t, writer.Close())
	restarted := open()
	processed, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	_, err = restarted.(datastore.TranslationTargetMutationEpochStore).ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.NoError(t, err)
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid).Scan(&retired))
	require.True(t, retired)
	requireProductProjectionRetirementSentinel(t, raw, product)
	head, err = restarted.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, head.Phase)
	require.Nil(t, head.Evidence)
	require.Nil(t, head.Intent)
	drainProductTargetMaintenance(t, restarted, ns.UID)
	token := head.Token
	processed, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Zero(t, processed)
	require.NoError(t, restarted.Close())
	head, err = open().(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, token, head.Token)
	require.Equal(t, datastore.TranslationTargetStable, head.Phase)
	require.Nil(t, head.Evidence)
	require.Nil(t, head.Intent)
}

func TestProductTranslationRetirementClockRecoversUncommittedDelete(t *testing.T) {
	writer, _, open := restartableProductStores(t)
	ctx := t.Context()
	ns := newRetirementRaceNamespace(t, writer)
	product := newRetirementRaceProduct(ns.Name)
	require.NoError(t, writer.CreateProduct(ctx, product))
	clock := writer.(datastore.TranslationTargetMutationEpochStore)
	before, err := clock.ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.NoError(t, err)
	restore := scylla.FailMutationBeforeForTest(writer, "commit-target-source")
	err = writer.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	_, err = clock.ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.NoError(t, writer.Close())
	restarted := open()
	processed, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	after, err := restarted.(datastore.TranslationTargetMutationEpochStore).ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	_, err = restarted.GetProduct(ctx, product.UID)
	require.NoError(t, err)
}

func TestProductTranslationRetirementClockFencesDelayedDelete(t *testing.T) {
	writer, _, open := restartableProductStores(t)
	reader := open()
	ctx := t.Context()
	ns := newRetirementRaceNamespace(t, writer)
	product := newRetirementRaceProduct(ns.Name)
	require.NoError(t, writer.CreateProduct(ctx, product))
	reached, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "commit-target-source", func() {
		close(reached)
		<-resume
	})
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- writer.DeleteProduct(ctx, product.UID)
	}()
	defer func() { unblock(); <-finished; restore() }()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("delete did not reach the clock barrier: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("delete did not reach the clock barrier")
	}
	clock := reader.(datastore.TranslationTargetMutationEpochStore)
	_, err := clock.ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	processed, err := reader.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	after, err := clock.ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.NoError(t, err)
	unblock()
	require.Error(t, <-done)
	current, err := reader.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, product.UID, current.UID)
	final, err := clock.ReadTranslationTargetMutationEpoch(ctx, ns.UID)
	require.NoError(t, err)
	require.Equal(t, after, final)
}

func TestProductRetirementAuthorityPreparationUncontended(t *testing.T) {
	for _, worker := range []bool{false, true} {
		t.Run(map[bool]string{false: "writer", true: "recovery"}[worker], func(t *testing.T) {
			store, raw, _ := restartableProductStores(t)
			ctx := t.Context()
			ns := newRetirementRaceNamespace(t, store)
			product := newRetirementRaceProduct(ns.Name)
			product.NamespaceUID = ns.UID
			activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
			operation, err := scylla.SeedProductRetirementPreparationForTest(ctx, store, product)
			require.NoError(t, err)
			shard := productNamespaceShardForTest(product.UID)
			snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, store, shard, operation)
			require.NoError(t, err)
			query := "SELECT product_retirement_identity,product_retirement_operation,product_retirement_name_generation," +
				"product_retirement_uid_generation,product_retirement_epoch,product_retirement_owner " +
				"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?"
			var identity, gotOperation, owner *string
			var nameGeneration, uidGeneration, epoch *int64
			read := func() error {
				return raw.Query(query, mustProductUUID(t, ns.UID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).
					Scan(&identity, &gotOperation, &nameGeneration, &uidGeneration, &epoch, &owner)
			}
			require.NoError(t, read())
			require.Nil(t, identity)
			if worker {
				_, claimed, err := scylla.ClaimProductMutationForTest(ctx, store, snapshot)
				require.NoError(t, err)
				require.True(t, claimed)
			} else {
				require.NoError(t, scylla.PrepareProductRetirementForTest(ctx, store, snapshot))
			}
			require.NoError(t, read())
			require.NotNil(t, identity)
			require.NotEmpty(t, *identity)
			require.NotNil(t, gotOperation)
			require.Equal(t, operation, *gotOperation)
			require.NotNil(t, nameGeneration)
			require.NotNil(t, uidGeneration)
			require.EqualValues(t, 2, *nameGeneration)
			require.EqualValues(t, 2, *uidGeneration)
			require.NotNil(t, epoch)
			require.NotNil(t, owner)
			if worker {
				require.Positive(t, *epoch)
				require.NotEmpty(t, *owner)
			} else {
				require.Zero(t, *epoch)
				require.Empty(t, *owner)
			}
		})
	}
}

func TestProductRetirementAuthorityTakeoverFencesDelayedPreparation(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	recovery := open()
	ctx := t.Context()
	ns := newRetirementRaceNamespace(t, writer)
	product := newRetirementRaceProduct(ns.Name)
	product.NamespaceUID = ns.UID
	activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
	operation, err := scylla.SeedProductRetirementPreparationForTest(ctx, writer, product)
	require.NoError(t, err)
	shard := productNamespaceShardForTest(product.UID)
	snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, writer, shard, operation)
	require.NoError(t, err)

	reached, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "fence-target-authority", func() {
		close(reached)
		<-resume
	})
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		done <- scylla.PrepareProductRetirementForTest(ctx, writer, snapshot)
	}()
	defer func() { unblock(); <-finished; restore() }()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("delete did not reach retirement preparation: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("delete did not reach retirement preparation")
	}

	// Stop recovery immediately after it advances authority, before it can
	// change the retirement preimage read by the paused writer.
	recoverySnapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, recovery, shard, operation)
	require.NoError(t, err)
	fail := scylla.FailMutationAfterForTest(recovery, "fence-product-recovery-authority")
	_, _, err = scylla.ClaimProductMutationForTest(ctx, recovery, recoverySnapshot)
	fail()
	require.ErrorContains(t, err, "injected failure")
	var before *string
	uid := mustProductUUID(t, product.UID)
	query := "SELECT product_retirement_identity FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?"
	require.NoError(t, raw.Query(query, mustProductUUID(t, ns.UID), shard, product.CreationTimestamp, uid).Scan(&before))
	require.Nil(t, before, "takeover must precede retirement-token publication")

	unblock()
	select {
	case err := <-done:
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.EqualError(t, err, datastore.ErrConflict.Error())
	case <-time.After(30 * time.Second):
		t.Fatal("delayed delete did not return")
	}
	var after *string
	require.NoError(t, raw.Query(query, mustProductUUID(t, ns.UID), shard, product.CreationTimestamp, uid).Scan(&after))
	require.Equal(t, before, after, "a superseded writer must not prepare authority retirement")
}

func TestProductRetirementAuthorityTakeoverFencesDelayedWorker(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	first, second := open(), open()
	ctx := t.Context()
	ns := newRetirementRaceNamespace(t, writer)
	product := newRetirementRaceProduct(ns.Name)
	product.NamespaceUID = ns.UID
	activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
	operation, err := scylla.SeedProductRetirementPreparationForTest(ctx, writer, product)
	require.NoError(t, err)
	shard := productNamespaceShardForTest(product.UID)
	snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first, shard, operation)
	require.NoError(t, err)

	reached, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(first, "fence-target-authority", func() {
		close(reached)
		<-resume
	})
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _, err := scylla.ClaimProductMutationForTest(ctx, first, snapshot)
		done <- err
	}()
	defer func() { unblock(); <-finished; restore() }()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("first recovery did not reach retirement preparation: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("first recovery did not reach retirement preparation")
	}

	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().UTC().Add(-time.Minute), shard, operation).Exec())
	nextSnapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, second, shard, operation)
	require.NoError(t, err)
	fail := scylla.FailMutationAfterForTest(second, "fence-product-recovery-authority")
	_, _, err = scylla.ClaimProductMutationForTest(ctx, second, nextSnapshot)
	fail()
	require.ErrorContains(t, err, "injected failure")
	query := "SELECT product_retirement_identity FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?"
	var before *string
	require.NoError(t, raw.Query(query, mustProductUUID(t, ns.UID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&before))
	require.Nil(t, before, "takeover must precede retirement-token publication")
	unblock()
	select {
	case err := <-done:
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.EqualError(t, err, datastore.ErrConflict.Error())
	case <-time.After(30 * time.Second):
		t.Fatal("delayed recovery did not return")
	}
	var after *string
	require.NoError(t, raw.Query(query, mustProductUUID(t, ns.UID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&after))
	require.Equal(t, before, after, "a superseded recovery worker must not prepare authority retirement")
}

func drainProductTargetMaintenance(t *testing.T, store datastore.Datastore, namespace string) {
	t.Helper()
	maintenance := store.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().(interface {
		RecoverTranslationTargetMaintenance(context.Context, string, string, int) (datastore.TranslationDependentPage, error)
	})
	for pass := range 2 {
		cursor := ""
		for turn := 0; turn < 80; turn++ {
			page, err := maintenance.RecoverTranslationTargetMaintenance(t.Context(), namespace, cursor, 1)
			require.NoError(t, err)
			require.LessOrEqual(t, page.Probes, datastore.MaxTranslationIndexProbes)
			require.LessOrEqual(t, len(page.Items), 1)
			if pass == 1 {
				require.Empty(t, page.Items, "completed retirement must not retain discoverable pending cells")
			}
			if page.Next == "" {
				break
			}
			require.NotEqual(t, cursor, page.Next)
			cursor = page.Next
			require.Less(t, turn, 79, "bounded target maintenance did not finish")
		}
	}
}

func TestProductTranslationRetirementMaintenanceAfterRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	for _, step := range []string{"", "compact-target-retirement", "unresolved-source"} {
		t.Run("delete-"+step, func(t *testing.T) {
			ctx := t.Context()
			ns := &datastore.Namespace{UID: newID(), Name: "retirement-maintenance-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, ns))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
			product := newProduct(ns.Name, "product-"+newID())
			product.ResourceVersion, product.Generation = "1", 1
			require.NoError(t, writer.CreateProduct(ctx, product))
			restore := func() {}
			if step != "" {
				hook := step
				if step == "unresolved-source" {
					hook = "compact-target-retirement"
				}
				restore = scylla.FailMutationBeforeForTest(writer, hook)
			}
			err := writer.DeleteProduct(ctx, product.UID)
			restore()
			if step == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.NoError(t, writer.Close())
			writer = open()
			if step == "unresolved-source" {
				var pendingID gocql.UUID
				require.NoError(t, raw.Query("SELECT uid FROM translation_target_maintenance_by_segment WHERE index_kind=? AND namespace_uid=? ALLOW FILTERING",
					string(datastore.TranslationTargetPendingIndex), mustProductUUID(t, ns.UID)).Scan(&pendingID))
				indexes := writer.(datastore.TranslationIndexCapable).TranslationIndexStore()
				placement, err := indexes.GetTranslationIndexReservation(ctx, pendingID.String())
				require.NoError(t, err)
				uid := mustProductUUID(t, product.UID)
				var identity string
				require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
					ns.Name, product.CreationTimestamp, uid).Scan(&identity))
				var source map[string]any
				require.NoError(t, json.Unmarshal([]byte(identity), &source))
				source["NamespaceUID"] = newID()
				changed, err := json.Marshal(source)
				require.NoError(t, err)
				require.NoError(t, raw.Query("UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
					string(changed), ns.Name, product.CreationTimestamp, uid).Exec())
				maintenance := writer.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().(interface {
					RecoverTranslationTargetMaintenance(context.Context, string, string, int) (datastore.TranslationDependentPage, error)
				})
				cursor, rejected := "", false
				for range 80 {
					page, err := maintenance.RecoverTranslationTargetMaintenance(ctx, ns.UID, cursor, 1)
					if err != nil {
						rejected = true
						break
					}
					if page.Next == "" {
						break
					}
					cursor = page.Next
				}
				require.True(t, rejected, "unresolved Product source must not be discarded")
				require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
					ns.Name, product.CreationTimestamp, uid).Scan(&identity))
				require.Equal(t, string(changed), identity)
				var retired bool
				require.NoError(t, raw.Query("SELECT retired FROM translation_target_maintenance_by_segment WHERE index_kind=? AND namespace_uid=? AND shard=? AND segment=? AND uid=?",
					string(placement.Index.Kind), mustProductUUID(t, ns.UID), int8(placement.Index.Shard),
					int64(placement.Index.Segment), pendingID).Scan(&retired))
				require.False(t, retired, "unresolved target must remain discoverable")
				return
			}
			drainProductTargetMaintenance(t, writer, ns.UID)
			var retired bool
			require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
				"Product", mustProductUUID(t, product.UID)).Scan(&retired))
			require.True(t, retired)
			requireProductProjectionRetirementSentinel(t, raw, product)
			target := datastore.TranslationTargetKey{NamespaceUID: ns.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name}
			head, err := writer.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
			require.NoError(t, err)
			require.Equal(t, datastore.TranslationTargetStable, head.Phase)
			require.Nil(t, head.Intent)
			require.Nil(t, head.Evidence)
			maintenance := writer.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
			for range 80 {
				require.NoError(t, maintenance.RecoverTranslationTargetMaintenanceTurn(ctx))
			}
			var cursor string
			require.NoError(t, raw.Query("SELECT cursor FROM translation_target_maintenance_cursors_by_namespace WHERE scope=? AND namespace_uid=?",
				"Pending", mustProductUUID(t, ns.UID)).Scan(&cursor))
			after, err := writer.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
			require.NoError(t, err)
			require.Equal(t, head, after, "recurring maintenance must preserve the settled head")
		})
	}
}

func TestProductTranslationRetirementRecoveryRejectsMismatchedNamespace(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "retirement-identity-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, ns))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
	product := newProduct(ns.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	restore := scylla.FailMutationBeforeForTest(writer, "publish-target-retirement")
	err := writer.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	uid := mustProductUUID(t, product.UID)
	var identity string
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		ns.Name, product.CreationTimestamp, uid).Scan(&identity))
	var source map[string]any
	require.NoError(t, json.Unmarshal([]byte(identity), &source))
	source["NamespaceUID"] = newID()
	changed, err := json.Marshal(source)
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		string(changed), ns.Name, product.CreationTimestamp, uid).Exec())
	require.NoError(t, writer.Close())
	restarted := open()
	processed, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed)
	require.Error(t, err)
	var retired bool
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid).Scan(&retired))
	require.False(t, retired)
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		ns.Name, product.CreationTimestamp, uid).Scan(&identity))
	require.Equal(t, string(changed), identity)
	head, err := restarted.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: ns.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	})
	require.NoError(t, err)
	require.NotNil(t, head.Evidence)
	require.Equal(t, product.UID, head.Evidence.UID)
}

func TestProductTranslationRetirementRecoveryAfterCompaction(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "retirement-compaction-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, ns))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
	product := newProduct(ns.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	restore := scylla.FailMutationAfterForTest(writer, "retire-product-canonical")
	err := writer.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	uid := mustProductUUID(t, product.UID)
	var retired bool
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid).Scan(&retired))
	require.True(t, retired)
	requireProductProjectionRetirementSentinel(t, raw, product)
	require.NoError(t, writer.Close())
	restarted := open()
	processed, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	head, err := restarted.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: ns.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	})
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, head.Phase)
	require.Nil(t, head.Evidence)
}
