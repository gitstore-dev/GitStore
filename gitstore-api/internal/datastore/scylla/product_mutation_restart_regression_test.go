// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/app"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func restartableProductStores(t *testing.T) (datastore.Datastore, *gocql.Session, func() datastore.Datastore) {
	t.Helper()
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + newID()[:8]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	cfg.AutoMigrate = false
	open := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		ensureCategoryTaxonomyLocatorTestReadiness(t, store)
		return store
	}
	return open(), newRawSessionForKeyspace(t, cfg.Keyspace), open
}

func activateProductRegistryForCreateRace(t *testing.T, raw *gocql.Session) {
	t.Helper()
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key "+
		"(registry_id,entry_kind,entry_key,fence_generation,fence_owner,fence_phase) VALUES (?,?,?,?,?,?)",
		"global", "G", "", int64(1), gocql.UUID{}, "ACTIVE").Exec())
}

func TestProductRegistryListingRepairAcrossRestartAndRaces(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct("shop", "repair")
	product.NamespaceUID = newID()
	product.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, scylla.SeedProductRegistryListingForTest(ctx, writer, product))
	key, _, err := scylla.ProductRegistryTombstoneForTest(product)
	require.NoError(t, err)
	owner, err := gocql.RandomUUID()
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE product_registry_by_key SET fence_owner=?,fence_phase=? WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		owner, "RECOVERING", "global", "G", "").Exec())
	require.NoError(t, raw.Query("DELETE FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?", "global", "L", key).Exec())
	repair, err := scylla.CaptureProductRegistryListingRepairForTest(ctx, writer, key)
	require.NoError(t, err)
	require.NoError(t, repair())
	require.NoError(t, writer.Close())
	restarted := open()
	var version int64
	require.NoError(t, raw.Query("SELECT version FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"global", "L", key).Scan(&version))
	require.EqualValues(t, 1, version)

	stale, err := scylla.CaptureProductRegistryListingRepairForTest(ctx, restarted, key)
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE product_registry_by_key SET version=? WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		int64(2), "global", "A", key).Exec())
	require.ErrorIs(t, stale(), datastore.ErrConflict)

	orphan := key + "-orphan"
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
		"global", "L", orphan, int64(1), []byte("orphan"), false).Exec())
	repair, err = scylla.CaptureProductRegistryListingRepairForTest(ctx, restarted, orphan)
	require.NoError(t, err)
	require.NoError(t, repair())
	err = raw.Query("SELECT version FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"global", "L", orphan).Scan(&version)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	applied, err := raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?) IF NOT EXISTS",
		"global", "A", orphan, int64(1), []byte("new"), false).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)

	raced := key + "-raced"
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
		"global", "L", raced, int64(1), []byte("new"), false).Exec())
	stale, err = scylla.CaptureProductRegistryListingRepairForTest(ctx, restarted, raced)
	require.NoError(t, err)
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
		"global", "A", raced, int64(1), []byte("new"), false).Exec())
	require.ErrorIs(t, stale(), datastore.ErrConflict)
	require.NoError(t, raw.Query("SELECT version FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"global", "L", raced).Scan(&version))

	stale, err = scylla.CaptureProductRegistryListingRepairForTest(ctx, restarted, key)
	require.NoError(t, err)
	nextOwner, err := gocql.RandomUUID()
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE product_registry_by_key SET fence_generation=?,fence_owner=? WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		int64(2), nextOwner, "global", "G", "").Exec())
	require.ErrorIs(t, stale(), datastore.ErrConflict)
}

func TestProductRegistryActiveListingDriftRecoveryCycleAfterRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	activateProductRegistryForCreateRace(t, raw)
	var keys []string
	for _, name := range []string{"missing", "stale", "deleted"} {
		product := newProduct("shop", name)
		product.NamespaceUID = newID()
		product.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, scylla.SeedProductRegistryListingForTest(ctx, writer, product))
		key, payload, err := scylla.ProductRegistryTombstoneForTest(product)
		require.NoError(t, err)
		keys = append(keys, key)
		switch name {
		case "missing":
			require.NoError(t, raw.Query("DELETE FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
				"global", "L", key).Exec())
		case "stale":
			require.NoError(t, raw.Query("UPDATE product_registry_by_key SET version=? WHERE registry_id=? AND entry_kind=? AND entry_key=?",
				int64(99), "global", "L", key).Exec())
		case "deleted":
			require.NoError(t, scylla.DeleteProductRegistryListingForTest(ctx, writer, product.UID))
			require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
				"global", "L", key, int64(1), payload, false).Exec())
		}
	}
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
		"global", "L", "orphan", int64(1), []byte("orphan"), false).Exec())
	require.NoError(t, writer.(interface {
		AdvanceProductRegistryListingDrift(context.Context) error
	}).AdvanceProductRegistryListingDrift(ctx))
	require.NoError(t, writer.Close())
	restarted := open()
	replica := open()
	results := make(chan error, 2)
	for _, worker := range []datastore.Datastore{restarted, replica} {
		go func(worker datastore.Datastore) {
			cycleErr := app.RunProductMutationRecoveryCycleForTest(ctx, worker.(productMutationIntentRecoverer), zap.NewNop())
			driftErr := worker.(interface {
				AdvanceProductRegistryListingDrift(context.Context) error
			}).AdvanceProductRegistryListingDrift(ctx)
			results <- errors.Join(cycleErr, driftErr)
		}(worker)
	}
	racing := newProduct("shop", "racing")
	racing.NamespaceUID = newID()
	racing.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, scylla.SeedProductRegistryListingForTest(ctx, restarted, racing))
	require.NoError(t, scylla.DeleteProductRegistryListingForTest(ctx, replica, racing.UID))
	require.Error(t, <-results)
	require.Error(t, <-results)
	for range 8 {
		require.Error(t, app.RunProductMutationRecoveryCycleForTest(ctx, restarted.(productMutationIntentRecoverer), zap.NewNop()))
		require.NoError(t, restarted.(interface {
			AdvanceProductRegistryListingDrift(context.Context) error
		}).AdvanceProductRegistryListingDrift(ctx))
	}
	racingKey, _, err := scylla.ProductRegistryTombstoneForTest(racing)
	require.NoError(t, err)
	for _, key := range keys[:2] {
		var authorityVersion, listingVersion int64
		var authorityPayload, listingPayload []byte
		require.NoError(t, raw.Query("SELECT version,payload FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
			"global", "A", key).Scan(&authorityVersion, &authorityPayload))
		require.NoError(t, raw.Query("SELECT version,payload FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
			"global", "L", key).Scan(&listingVersion, &listingPayload))
		require.Equal(t, authorityVersion, listingVersion)
		require.Equal(t, authorityPayload, listingPayload)
	}
	for _, key := range []string{keys[2], "orphan", racingKey} {
		var version int64
		err := raw.Query("SELECT version FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
			"global", "L", key).Scan(&version)
		require.ErrorIs(t, err, gocql.ErrNotFound)
	}
}

func TestProductRegistryAutomaticallyImportsRetainedInterruptedUpdate(t *testing.T) {
	writer, raw, _ := restartableProductStores(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	namespace := &datastore.Namespace{UID: newID(), Name: "registry-auto-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	mutation, err := scylla.SeedRetainedProductRegistryTargetUpdateForTest(ctx, writer, product)
	require.NoError(t, err)
	id := scylla.ProductRegistryMutationOperationForTest(mutation)
	require.NoError(t, raw.Query("UPDATE product_registry_by_key SET fence_phase=? "+
		"WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"CLEANING", "global", "G", "").Exec())

	recovery := writer.(interface {
		AdvanceProductRegistryRecovery(context.Context, int) (bool, error)
	})
	done := false
	for range 100 {
		done, err = recovery.AdvanceProductRegistryRecovery(ctx, 64)
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done, "automatic cutover must drain, import, and release the source barrier")
	var pending string
	err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&pending)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	for _, byName := range []bool{false, true} {
		imported, err := scylla.ReadProductRegistryPointForTest(ctx, writer, product, byName)
		require.NoError(t, err)
		require.Equal(t, "1", imported.ResourceVersion)
		require.Equal(t, product.Body, imported.Body)
	}
	require.ErrorIs(t, func() error { _, err := writer.GetProduct(ctx, product.UID); return err }(), datastore.ErrProjectionNotReady)
}

func TestProductRegistryWorkerResumesAndReleasesBarrierAfterRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	registry := func(store datastore.Datastore) interface {
		AdvanceProductRegistryRecovery(context.Context, int) (bool, error)
	} {
		return store.(interface {
			AdvanceProductRegistryRecovery(context.Context, int) (bool, error)
		})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	firstCtx, stopFirst := context.WithCancel(ctx)
	staged := 0
	restore := scylla.RunEachMutationBeforeForTest(writer, "namespace-lifecycle-gate-stage", func() {
		staged++
		if staged == 17 {
			stopFirst()
		}
	})
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		app.RunProductRegistryRecoveryForTest(firstCtx, registry(writer), zap.NewNop())
	}()
	select {
	case <-firstDone:
	case <-ctx.Done():
		t.Fatal("first registry worker did not reach the interruption")
	}
	restore()
	require.Equal(t, 17, staged)
	var payload []byte
	require.NoError(t, raw.Query("SELECT payload FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"global", "P", "source-barrier").Consistency(gocql.Serial).Scan(&payload))
	var before struct {
		Staged int `json:"staged"`
	}
	require.NoError(t, json.Unmarshal(payload, &before))
	require.GreaterOrEqual(t, before.Staged, 1)
	require.Less(t, before.Staged, 64)
	require.NoError(t, writer.Close())

	restarted := open()
	secondCtx, stopSecond := context.WithCancel(ctx)
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		app.RunProductRegistryRecoveryForTest(secondCtx, registry(restarted), zap.NewNop())
	}()
	defer func() { stopSecond(); <-secondDone }()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		var phase string
		err := raw.Query("SELECT fence_phase FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
			"global", "G", "").WithContext(ctx).Consistency(gocql.Serial).Scan(&phase)
		require.NoError(t, err)
		if phase == "ACTIVE" {
			released, err := scylla.ProductRegistryImportGrantReleasedForTest(ctx, restarted)
			require.NoError(t, err)
			if released {
				break
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("restarted registry worker did not finish and release the barrier")
		case <-ticker.C:
		}
	}
	product := newProduct("unused", "still-closed")
	require.ErrorIs(t, restarted.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
}

func TestProductRegistryListingResumesAfterDeleteAndRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	activateProductRegistryForCreateRace(t, raw)
	namespace, other := newID(), newID()
	var products []*datastore.Product
	var shard int8
	for len(products) < 3 {
		product := newProduct("shop", "product-"+newID())
		current := productNamespaceShardForTest(product.UID)
		if len(products) == 0 {
			shard = current
		} else if current != shard {
			continue
		}
		product.NamespaceUID = namespace
		product.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, len(products), 0, time.UTC)
		require.NoError(t, scylla.SeedProductRegistryListingForTest(ctx, writer, product))
		products = append(products, product)
	}
	foreign := newProduct("other", "foreign")
	for productNamespaceShardForTest(foreign.UID) != shard {
		foreign.UID = newID()
	}
	foreign.NamespaceUID = other
	require.NoError(t, scylla.SeedProductRegistryListingForTest(ctx, writer, foreign))
	first, err := scylla.ReadProductRegistryListingShardForTest(ctx, writer, namespace, shard, nil, 2)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.Equal(t, products[2].UID, first[0].ID)
	require.Equal(t, products[1].UID, first[1].ID)
	replica := open()
	stale, err := scylla.CaptureProductRegistryListingUpdateForTest(ctx, replica, first[1].ID)
	require.NoError(t, err)
	require.NoError(t, scylla.DeleteProductRegistryListingForTest(ctx, writer, first[1].ID))
	require.ErrorIs(t, stale(), datastore.ErrConflict)
	require.NoError(t, writer.Close())
	restarted := open()
	next, err := scylla.ReadProductRegistryListingShardForTest(ctx, restarted, namespace, shard, first[1], 2)
	require.NoError(t, err)
	require.Len(t, next, 1)
	require.Equal(t, products[0].UID, next[0].ID)
	_, err = restarted.ListProducts(ctx, "shop", datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductRegistryLiveListingAcrossRetainedDeletions(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	activateProductRegistryForCreateRace(t, raw)
	namespace := newID()
	newest := newProduct("shop", "newest")
	newest.NamespaceUID = namespace
	newest.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, 2, 0, time.UTC)
	shard := productNamespaceShardForTest(newest.UID)
	oldest := newProduct("shop", "oldest")
	for productNamespaceShardForTest(oldest.UID) != shard {
		oldest.UID = newID()
	}
	oldest.NamespaceUID = namespace
	oldest.CreationTimestamp = newest.CreationTimestamp.Add(-2 * time.Second)
	require.NoError(t, scylla.SeedProductRegistryListingForTest(ctx, writer, newest))
	require.NoError(t, scylla.SeedProductRegistryListingForTest(ctx, writer, oldest))

	for batchNumber := 0; batchNumber < 100; batchNumber++ {
		batch := raw.NewBatch(gocql.UnloggedBatch)
		keys := make([]string, 0, 100)
		for i := 0; i < 100; i++ {
			deleted := newProduct("shop", "retained-"+newID())
			for productNamespaceShardForTest(deleted.UID) != shard {
				deleted.UID = newID()
			}
			deleted.NamespaceUID = namespace
			deleted.CreationTimestamp = newest.CreationTimestamp.Add(-time.Second)
			key, payload, err := scylla.ProductRegistryTombstoneForTest(deleted)
			require.NoError(t, err)
			keys = append(keys, key)
			batch.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
				"global", "A", key, int64(2), payload, true)
			batch.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
				"global", "L", key, int64(1), payload, false)
		}
		require.NoError(t, raw.ExecuteBatch(batch))
		batch = raw.NewBatch(gocql.UnloggedBatch)
		for _, key := range keys {
			batch.Query("DELETE FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
				"global", "L", key)
		}
		require.NoError(t, raw.ExecuteBatch(batch))
	}
	require.NoError(t, writer.Close())
	restarted := open()
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key (registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES (?,?,?,?,?,?)",
		"global", "L", "!orphan", int64(1), []byte("orphan"), false).Exec())
	require.Error(t, app.RunProductMutationRecoveryCycleForTest(ctx, restarted.(productMutationIntentRecoverer), zap.NewNop()))
	drift := restarted.(interface {
		AdvanceProductRegistryListingDrift(context.Context) error
	})
	require.NoError(t, drift.AdvanceProductRegistryListingDrift(ctx))
	var orphanVersion int64
	err := raw.Query("SELECT version FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"global", "L", "!orphan").Scan(&orphanVersion)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	for _, backward := range []bool{false, true} {
		rows, err := scylla.ReadProductRegistryListingShardDirectionForTest(ctx, restarted, namespace, shard, nil, backward, 2)
		require.NoError(t, err)
		require.Len(t, rows, 2)
		want := []string{newest.UID, oldest.UID}
		if backward {
			want[0], want[1] = want[1], want[0]
		}
		require.Equal(t, want[0], rows[0].ID)
		require.Equal(t, want[1], rows[1].ID)
	}
	oldestKey, _, err := scylla.ProductRegistryTombstoneForTest(oldest)
	require.NoError(t, err)
	require.NoError(t, raw.Query("DELETE FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"global", "L", oldestKey).Exec())
	repaired := false
	for range 41 {
		require.NoError(t, drift.AdvanceProductRegistryListingDrift(ctx))
		var version int64
		err := raw.Query("SELECT version FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
			"global", "L", oldestKey).Scan(&version)
		if err == nil {
			repaired = true
			break
		}
		require.ErrorIs(t, err, gocql.ErrNotFound)
	}
	require.True(t, repaired, "missing live entry remained beyond 10,000 retained deletions")
	_, err = restarted.ListProducts(ctx, "shop", datastore.PageParams{First: 1})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductRegistryMutationRecoveryAfterRestart(t *testing.T) {
	for _, operation := range []string{"update", "update-status", "delete"} {
		for _, committed := range []bool{false, true} {
			name := operation + "-abort"
			if committed {
				name = operation + "-commit"
			}
			t.Run(name, func(t *testing.T) {
				writer, raw, open := restartableProductStores(t)
				ctx := t.Context()
				namespace := &datastore.Namespace{UID: newID(), Name: "registry-mutation-" + newID()}
				require.NoError(t, writer.CreateNamespace(ctx, namespace))
				activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
				activateProductRegistryForCreateRace(t, raw)
				product := newProduct(namespace.Name, "product-"+newID())
				product.NamespaceUID = namespace.UID
				product.Labels, product.Annotations = map[string]string{}, map[string]string{}
				require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
				mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, operation)
				require.NoError(t, err)
				id := scylla.ProductRegistryMutationOperationForTest(mutation)
				if committed {
					require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation))
				} else {
					decision, err := scylla.ResolveProductRegistryMutationForTest(ctx, writer, mutation)
					require.NoError(t, err)
					require.False(t, decision)
					require.ErrorIs(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation), datastore.ErrConflict)
				}
				require.NoError(t, writer.Close())
				restarted := open()
				decision, err := scylla.ResolveProductRegistryMutationForTest(ctx, restarted, mutation)
				require.NoError(t, err)
				require.Equal(t, committed, decision)
				if committed {
					restore := scylla.FailMutationAfterForTest(restarted, "replay-product-registry-authority")
					for range 8 {
						_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
						if err != nil {
							break
						}
					}
					restore()
					require.ErrorContains(t, err, "product mutation recovery "+id+": storage")
					var version string
					err = raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard "+
						"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
						mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
						product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&version)
					if operation == "delete" {
						require.ErrorIs(t, err, gocql.ErrNotFound)
					} else {
						require.NoError(t, err)
						require.Equal(t, "2", version)
					}
					require.NoError(t, restarted.Close())
					require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
						time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), productNamespaceShardForTest(product.UID), id).Exec())
					restarted = open()
				}
				completed := false
				for range 12 {
					_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
					require.NoError(t, err)
					var phase string
					err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
						productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
					if err == gocql.ErrNotFound {
						completed = true
						break
					}
					require.NoError(t, err)
				}
				require.True(t, completed, "recovery must retire the durable mutation intent")
				var version string
				err = raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard "+
					"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
					mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
					product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&version)
				switch {
				case committed && operation == "delete":
					require.ErrorIs(t, err, gocql.ErrNotFound)
				case committed:
					require.NoError(t, err)
					require.Equal(t, "2", version)
				default:
					require.NoError(t, err)
					require.Equal(t, "1", version)
					require.ErrorIs(t, scylla.CommitProductRegistryMutationForTest(ctx, restarted, mutation), datastore.ErrConflict)
				}
			})
		}
	}
}

func TestProductRegistryParentStatusRecoveryAfterRestart(t *testing.T) {
	for _, stage := range []string{"aborted", "registry-committed", "source-published", "changed-source"} {
		t.Run(stage, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "registry-parent-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			activateProductRegistryForCreateRace(t, raw)
			product := newProduct(namespace.Name, "product-"+newID())
			product.NamespaceUID, product.Generation = namespace.UID, 1
			product.Spec = json.RawMessage(`{"title":"Parent"}`)
			require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
			mutation, err := scylla.SeedInterruptedProductParentStatusForTest(ctx, writer, product)
			require.NoError(t, err)
			id := scylla.ProductRegistryMutationOperationForTest(mutation)
			stale := open()
			delayed, err := scylla.SnapshotProductParentStatusWriteForTest(ctx, stale, mutation)
			require.NoError(t, err)
			var originalIdentity string
			require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_namespace_uid_shard "+
				"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
				mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp,
				mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&originalIdentity))
			if stage != "aborted" {
				require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation))
			}
			if stage == "source-published" {
				require.NoError(t, delayed())
			}
			if stage == "changed-source" {
				query := "UPDATE products_by_namespace_uid_shard SET translation_source_identity=? " +
					"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?"
				args := []any{mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
					product.CreationTimestamp, mustProductUUID(t, product.UID)}
				require.NoError(t, raw.Query(query, append([]any{"changed"}, args...)...).Exec())
				require.ErrorIs(t, delayed(), datastore.ErrConflict)
				var version, identity string
				require.NoError(t, raw.Query("SELECT resource_version,translation_source_identity FROM products_by_namespace_uid_shard "+
					"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?", args...).Consistency(gocql.Serial).Scan(&version, &identity))
				require.Equal(t, "1", version)
				require.Equal(t, "changed", identity)
				require.NoError(t, raw.Query(query, append([]any{originalIdentity}, args...)...).Exec())
			}
			require.NoError(t, writer.Close())
			restarted := open()
			finished := false
			for range 16 {
				_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
				require.NoError(t, err)
				var phase string
				err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
					productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
				if errors.Is(err, gocql.ErrNotFound) {
					finished = true
					break
				}
				require.NoError(t, err)
			}
			require.True(t, finished)
			committed, err := scylla.ResolveProductRegistryMutationForTest(ctx, restarted, mutation)
			require.NoError(t, err)
			require.Equal(t, stage != "aborted", committed)
			if !committed {
				require.ErrorIs(t, scylla.CommitProductRegistryMutationForTest(ctx, stale, mutation), datastore.ErrConflict)
			}
			require.ErrorIs(t, delayed(), datastore.ErrProjectionNotReady, "a delayed parent-status writer must not outlive recovery")
			version := "1"
			if committed {
				version = "2"
			}
			for _, byName := range []bool{false, true} {
				result, err := scylla.ReadProductRegistryPointForTest(ctx, restarted, product, byName)
				require.NoError(t, err)
				require.Equal(t, version, result.ResourceVersion)
				require.JSONEq(t, string(product.Spec), string(result.Spec))
				if committed {
					require.JSONEq(t, `{}`, string(result.Status))
				}
			}
			head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, restarted,
				datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID})
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
			require.Equal(t, version, head.ResourceVersion)
			var sourceVersion, identity string
			require.NoError(t, raw.Query("SELECT resource_version,translation_source_identity FROM products_by_namespace_uid_shard "+
				"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
				mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp,
				mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&sourceVersion, &identity))
			require.Equal(t, version, sourceVersion)
			require.Equal(t, originalIdentity, identity)
			require.ErrorIs(t, func() error { _, err := restarted.GetProduct(ctx, product.UID); return err }(), datastore.ErrProjectionNotReady)
		})
	}
}

func TestProductMutationQueueRecoveryClosesFrozenNullParentIntentAfterRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "parent-null-recovery-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	product.Labels, product.Annotations = map[string]string{}, map[string]string{}
	require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
	mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, "delete")
	require.NoError(t, err)
	id := scylla.ProductRegistryMutationOperationForTest(mutation)
	shard := productNamespaceShardForTest(product.UID)

	storedHead := &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: product.ResourceVersion,
	}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, writer, nil, storedHead))
	frozen := *storedHead
	frozen.Intent = json.RawMessage("null")
	var frozenPayload string
	require.NoError(t, raw.Query(
		"SELECT intent_payload FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, id,
	).Consistency(gocql.Serial).Scan(&frozenPayload))
	var payload map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(frozenPayload), &payload))
	relationPayload, err := json.Marshal(&frozen)
	require.NoError(t, err)
	payload["parentRelation"] = relationPayload
	payloadBytes, err := json.Marshal(payload)
	require.NoError(t, err)
	frozenPayload = string(payloadBytes)
	applied, err := raw.Query(
		"UPDATE product_mutation_intents_by_shard SET intent_payload=? "+
			"WHERE queue_shard=? AND operation_id=? IF phase='PREPARED' AND lease_epoch=0",
		string(frozenPayload), shard, id,
	).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied, "the frozen parent preimage must be durably updated before restart")

	var persistedPayload string
	require.NoError(t, raw.Query(
		"SELECT intent_payload FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, id,
	).Consistency(gocql.Serial).Scan(&persistedPayload))
	var persisted struct {
		ParentRelation *struct {
			Intent json.RawMessage `json:"Intent"`
		} `json:"parentRelation"`
	}
	require.NoError(t, json.Unmarshal([]byte(persistedPayload), &persisted))
	require.NotNil(t, persisted.ParentRelation)
	require.Equal(t, "null", string(persisted.ParentRelation.Intent))

	require.NoError(t, writer.Close())
	restarted := open()
	finished := false
	for range 16 {
		_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		var phase string
		err = raw.Query(
			"SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, id,
		).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) {
			finished = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, finished, "the durable mutation intent must be retired by queue recovery")
	head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, restarted, storedHead.Key)
	require.NoError(t, err)
	require.Equal(t, uint64(2), head.Epoch)
	require.Equal(t, datastore.ProductVariantRelationStable, head.Phase)
	require.Equal(t, product.ResourceVersion, head.ResourceVersion)
	require.Empty(t, head.Intent)

	var resourceVersion string
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM products_by_namespace_uid_shard "+
			"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Consistency(gocql.Serial).Scan(&resourceVersion))
	require.Equal(t, product.ResourceVersion, resourceVersion, "aborted queue recovery must preserve the Product row")
}

func TestProductRegistryRecoveryCycleContinuesCommittedIntents(t *testing.T) {
	for _, phase := range []string{"ACTIVE", "CLEANING"} {
		for _, operation := range []string{"create", "update"} {
			t.Run(phase+"/"+operation, func(t *testing.T) {
				writer, raw, open := restartableProductStores(t)
				ctx := t.Context()
				namespace := &datastore.Namespace{UID: newID(), Name: "registry-cycle-" + newID()}
				require.NoError(t, writer.CreateNamespace(ctx, namespace))
				activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
				activateProductRegistryForCreateRace(t, raw)
				product := newProduct(namespace.Name, "product-"+newID())
				product.NamespaceUID = namespace.UID
				var id string
				var staleWriter func(datastore.Datastore) error
				if operation == "create" {
					product.Generation = 1
					product.Spec = json.RawMessage(`{"title":"Parent"}`)
					var err error
					id, err = scylla.SeedInterruptedProductCreateForTest(ctx, writer, product)
					require.NoError(t, err)
					create, err := scylla.CaptureProductRegistryCreateForTest(ctx, writer, product, id)
					require.NoError(t, err)
					_, err = scylla.CommitProductRegistryBirthForTest(ctx, writer, create)
					require.NoError(t, err)
					staleWriter = func(store datastore.Datastore) error {
						return scylla.CommitProductRegistryCreateForTest(ctx, store, create)
					}
				} else {
					mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, operation)
					require.NoError(t, err)
					require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation))
					id = scylla.ProductRegistryMutationOperationForTest(mutation)
					staleWriter = func(store datastore.Datastore) error {
						return scylla.CommitProductRegistryMutationForTest(ctx, store, mutation)
					}
				}
				var before []byte
				require.NoError(t, raw.Query("SELECT payload FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
					"global", "P", "mutation/"+id).Consistency(gocql.Serial).Scan(&before))
				if phase == "CLEANING" {
					owner := mustProductUUID(t, newID())
					require.NoError(t, raw.Query("UPDATE product_registry_by_key SET fence_generation=?,fence_owner=?,fence_phase=? "+
						"WHERE registry_id=? AND entry_kind=? AND entry_key=?", int64(2), owner, "RECOVERING", "global", "G", "").Exec())
				}
				require.NoError(t, writer.Close())
				restarted := open()
				if phase == "CLEANING" {
					done, err := scylla.AdvanceProductRegistryCleanupForTest(ctx, restarted)
					require.NoError(t, err)
					require.False(t, done)
				}
				finished := false
				for range 16 {
					var registryPhase string
					require.NoError(t, raw.Query("SELECT fence_phase FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
						"global", "G", "").Consistency(gocql.Serial).Scan(&registryPhase))
					require.Equal(t, phase, registryPhase)
					if phase == "CLEANING" {
						require.ErrorIs(t, staleWriter(restarted), datastore.ErrProjectionNotReady)
					}
					_, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
					require.NoError(t, err)
					var storedPhase string
					err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
						productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&storedPhase)
					if errors.Is(err, gocql.ErrNotFound) {
						finished = true
						break
					}
					require.NoError(t, err)
				}
				require.True(t, finished, "production recovery turns must finish the committed intent")
				var after []byte
				require.NoError(t, raw.Query("SELECT payload FROM product_registry_by_key WHERE registry_id=? AND entry_kind=? AND entry_key=?",
					"global", "P", "mutation/"+id).Consistency(gocql.Serial).Scan(&after))
				require.Equal(t, before, after)
				var version string
				require.NoError(t, raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard "+
					"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
					mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
					product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&version))
				require.Equal(t, map[string]string{"create": "1", "update": "2"}[operation], version)
				require.ErrorIs(t, func() error { _, err := restarted.GetProduct(ctx, product.UID); return err }(), datastore.ErrProjectionNotReady)
			})
		}
	}
}

func TestProductRegistryCleaningResumesAbortedTargetSettlement(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "registry-target-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	mutation, err := scylla.SeedInterruptedProductRegistryTargetUpdateForTest(ctx, writer, product)
	require.NoError(t, err)
	id := scylla.ProductRegistryMutationOperationForTest(mutation)
	committed, err := scylla.ResolveProductRegistryMutationForTest(ctx, writer, mutation)
	require.NoError(t, err)
	require.False(t, committed)
	before, err := scylla.ReadProductRegistryRecoveryIdentityForTest(ctx, writer, product)
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE product_registry_by_key SET fence_generation=?,fence_owner=?,fence_phase=? "+
		"WHERE registry_id=? AND entry_kind=? AND entry_key=?", int64(2), gocql.UUID{}, "CLEANING", "global", "G", "").Exec())
	require.ErrorIs(t, func() error { _, err := writer.GetProduct(ctx, product.UID); return err }(), datastore.ErrProjectionNotReady)
	restoreFailure := scylla.FailMutationAfterForTest(writer, "abort-product-registry-target")
	injected := false
	restoreTracker := scylla.RunMutationAfterForTest(writer, "abort-product-registry-target", func() { injected = true })
	for range 12 {
		_, err = writer.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		if err != nil {
			break
		}
	}
	restoreTracker()
	restoreFailure()
	require.True(t, injected, "recovery must reach the injected interruption")
	require.EqualError(t, err, "product mutation recovery "+id+": storage")
	var canceled string
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&canceled))
	require.NotEqual(t, before, canceled)
	var marker struct {
		Canceled   bool
		MutationID string
	}
	require.NoError(t, json.Unmarshal([]byte(canceled), &marker))
	require.True(t, marker.Canceled)
	require.Equal(t, id, marker.MutationID)
	stillBefore, err := scylla.ReadProductRegistryRecoveryIdentityForTest(ctx, writer, product)
	require.NoError(t, err)
	require.Equal(t, before, stillBefore)
	require.NoError(t, writer.Close())
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), productNamespaceShardForTest(product.UID), id).Exec())
	restarted := open()
	finished := false
	for range 12 {
		_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		var phase string
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) {
			finished = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, finished)
	after, err := scylla.ReadProductRegistryRecoveryIdentityForTest(ctx, restarted, product)
	require.NoError(t, err)
	require.Equal(t, canceled, after)
	require.ErrorIs(t, scylla.CommitProductRegistryMutationForTest(ctx, restarted, mutation), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, func() error { _, err := restarted.GetProduct(ctx, product.UID); return err }(), datastore.ErrProjectionNotReady)
}

func TestRetainedProductTargetAbortDrainsBeforeRegistryImport(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "registry-retained-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	mutation, err := scylla.SeedRetainedProductRegistryTargetUpdateForTest(ctx, writer, product)
	require.NoError(t, err)
	id := scylla.ProductRegistryMutationOperationForTest(mutation)
	owner := mustProductUUID(t, newID())
	require.NoError(t, raw.Query("UPDATE product_registry_by_key SET fence_generation=?,fence_owner=?,fence_phase=? "+
		"WHERE registry_id=? AND entry_kind=? AND entry_key=?", int64(2), owner, "RECOVERING", "global", "G", "").Exec())
	restoreFailure := scylla.FailMutationAfterForTest(writer, "abort-product-registry-target")
	injected := false
	restoreTracker := scylla.RunMutationAfterForTest(writer, "abort-product-registry-target", func() { injected = true })
	core, logs := observer.New(zap.WarnLevel)
	log := zap.New(core)
	for range 12 {
		require.Error(t, app.RunProductMutationRecoveryCycleForTest(ctx, writer.(productMutationIntentRecoverer), log))
		if injected {
			break
		}
	}
	restoreTracker()
	restoreFailure()
	require.True(t, injected)
	failures := logs.FilterMessage("Product mutation recovery pass failed").All()
	require.NotEmpty(t, failures)
	require.Equal(t, "product mutation recovery "+id+": storage", failures[len(failures)-1].ContextMap()["error"])
	var canceled string
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&canceled))
	var marker struct {
		Canceled   bool
		MutationID string
	}
	require.NoError(t, json.Unmarshal([]byte(canceled), &marker))
	require.True(t, marker.Canceled)
	require.Equal(t, id, marker.MutationID)
	_, err = scylla.ReadProductRegistryRecoveryIdentityForTest(ctx, writer, product)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, writer.Close())
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), productNamespaceShardForTest(product.UID), id).Exec())
	first, second := open(), open()
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, worker := range []datastore.Datastore{first, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- app.RunProductMutationRecoveryCycleForTest(ctx, worker.(productMutationIntentRecoverer), zap.NewNop())
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	for err := range results {
		require.Error(t, err, "admission must remain closed")
	}
	finished := false
	for range 16 {
		require.Error(t, app.RunProductMutationRecoveryCycleForTest(ctx, first.(productMutationIntentRecoverer), zap.NewNop()),
			"admission must remain closed")
		var phase string
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) {
			finished = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, finished, "retained intent must drain without imported authority")
	require.NoError(t, scylla.RestartProductRegistryImportForTest(ctx, first, owner))
	require.NoError(t, scylla.StageProductRegistrySourceBarrierForTest(ctx, first))
	require.NoError(t, scylla.FinishProductRegistryImportForTest(ctx, first))
	after, err := scylla.ReadProductRegistryRecoveryIdentityForTest(ctx, first, product)
	require.NoError(t, err)
	require.Equal(t, canceled, after)
	require.NoError(t, scylla.PublishProductRegistryImportForTest(ctx, first))
	require.NoError(t, first.Close())
	restarted := open()
	cleaned := false
	for range 100 {
		done, err := restarted.(interface {
			AdvanceProductRegistryRecovery(context.Context, int) (bool, error)
		}).AdvanceProductRegistryRecovery(ctx, 16)
		require.NoError(t, err)
		if done {
			cleaned = true
			break
		}
	}
	require.True(t, cleaned, "published import must release its source barrier after restart")
	released, err := scylla.ProductRegistryImportGrantReleasedForTest(ctx, restarted)
	require.NoError(t, err)
	require.True(t, released)
	after, err = scylla.ReadProductRegistryRecoveryIdentityForTest(ctx, restarted, product)
	require.NoError(t, err)
	require.Equal(t, canceled, after)
	require.ErrorIs(t, scylla.CommitProductRegistryMutationForTest(ctx, second, mutation), datastore.ErrConflict)
	require.ErrorIs(t, func() error { _, err := restarted.GetProduct(ctx, product.UID); return err }(), datastore.ErrProjectionNotReady)
}

func TestProductRegistryMutationDecisionConcurrentAfterRestart(t *testing.T) {
	for _, operation := range []string{"update", "delete"} {
		t.Run(operation, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "registry-mutation-race-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			activateProductRegistryForCreateRace(t, raw)
			product := newProduct(namespace.Name, "product-"+newID())
			product.NamespaceUID = namespace.UID
			mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, operation)
			require.NoError(t, err)
			start := make(chan struct{})
			var wg sync.WaitGroup
			var commitErr, decisionErr error
			var committed bool
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				commitErr = scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation)
			}()
			go func() {
				defer wg.Done()
				<-start
				committed, decisionErr = scylla.ResolveProductRegistryMutationForTest(ctx, writer, mutation)
			}()
			close(start)
			wg.Wait()
			require.NoError(t, decisionErr)
			if committed {
				require.NoError(t, commitErr)
			} else {
				require.ErrorIs(t, commitErr, datastore.ErrConflict)
			}
			require.NoError(t, writer.Close())
			restarted := open()
			after, err := scylla.ResolveProductRegistryMutationForTest(ctx, restarted, mutation)
			require.NoError(t, err)
			require.Equal(t, committed, after)
		})
	}
}

func TestProductRegistryCommittedUpdatePreservesLiveCanonicalFence(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "registry-live-canonical-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID = namespace.UID
	mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, "update")
	require.NoError(t, err)
	require.NoError(t, scylla.InstallLiveProductCanonicalFenceForTest(ctx, writer, mutation))
	require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation))
	var oldFence string
	require.NoError(t, raw.Query("SELECT product_canonical_fence FROM products_by_key "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name,
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&oldFence))
	require.NoError(t, writer.Close())

	restarted := open()
	id := scylla.ProductRegistryMutationOperationForTest(mutation)
	var phase string
	for range 64 {
		_, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) {
			break
		}
		require.NoError(t, err)
	}
	err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
	require.ErrorIs(t, err, gocql.ErrNotFound, "committed update must finish after restart")
	var shardVersion, canonicalVersion, fence string
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&shardVersion))
	require.Equal(t, "2", shardVersion)
	require.NoError(t, raw.Query("SELECT resource_version,product_canonical_fence FROM products_by_key "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name,
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&canonicalVersion, &fence))
	require.Equal(t, "2", canonicalVersion)
	require.Contains(t, fence, `"state":"LIVE"`)
	require.NotEqual(t, oldFence, fence)
	applied, err := raw.Query("UPDATE products_by_key SET status=? WHERE namespace=? AND creation_timestamp=? AND uid=? "+
		"IF product_canonical_fence=?", `{"stale":true}`, namespace.Name, product.CreationTimestamp,
		mustProductUUID(t, product.UID), oldFence).Consistency(gocql.Quorum).
		SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.False(t, applied, "a delayed pre-takeover write must not change the projection")
	for _, byName := range []bool{false, true} {
		projected, err := scylla.ReadProductRegistryPointForTest(ctx, restarted, product, byName)
		require.NoError(t, err)
		require.Equal(t, "2", projected.ResourceVersion)
	}
	require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET namespace_state='TERMINATING' "+
		"WHERE namespace_uid=? AND shard=?", mustProductUUID(t, namespace.UID),
		productNamespaceShardForTest(product.UID)).Exec())
	for _, byName := range []bool{false, true} {
		_, err := scylla.ReadProductRegistryPointForTest(ctx, restarted, product, byName)
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "retiring Namespace must fence Product point reads")
	}
	require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET namespace_state='ACTIVE' "+
		"WHERE namespace_uid=? AND shard=?", mustProductUUID(t, namespace.UID),
		productNamespaceShardForTest(product.UID)).Exec())
	require.ErrorIs(t, func() error { _, err := restarted.GetProduct(ctx, product.UID); return err }(), datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET body=? "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?", "unexpected",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Exec())
	for _, byName := range []bool{false, true} {
		_, err := scylla.ReadProductRegistryPointForTest(ctx, restarted, product, byName)
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "registry and shard disagreement must fail closed")
	}
	committed, err := scylla.ResolveProductRegistryMutationForTest(ctx, restarted, mutation)
	require.NoError(t, err)
	require.True(t, committed)
}

func TestProductCommittedDeleteRecoversMissingProjectionAfterRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "registry-delete-missing-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID = namespace.UID
	mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, "delete")
	require.NoError(t, err)
	require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation))
	for _, byName := range []bool{false, true} {
		_, err := scylla.ReadProductRegistryPointForTest(ctx, writer, product, byName)
		require.ErrorIs(t, err, datastore.ErrNotFound, "committed deletion must be visible before shard cleanup")
	}
	var oldFence string
	require.NoError(t, raw.Query("SELECT product_canonical_fence FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&oldFence))
	require.NoError(t, raw.Query("DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Exec())
	require.NoError(t, writer.Close())

	restarted := open()
	restore := scylla.FailMutationBeforeForTest(restarted, "compact-target-retirement")
	id := scylla.ProductRegistryMutationOperationForTest(mutation)
	var recoveryErr error
	for range 64 {
		_, recoveryErr = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		if recoveryErr != nil {
			break
		}
	}
	restore()
	require.Error(t, recoveryErr, "recovery must reach the injected post-retirement interruption")
	var retired bool
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?",
		mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&retired))
	require.True(t, retired)
	require.NoError(t, restarted.Close())
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), productNamespaceShardForTest(product.UID), id).Exec())
	restarted = open()
	done := false
	for range 64 {
		_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		var phase string
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), id).Consistency(gocql.Serial).Scan(&phase)
		if errors.Is(err, gocql.ErrNotFound) {
			done = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, done, "committed delete must complete after restart")
	applied, err := raw.Query("UPDATE products_by_key SET body=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF product_canonical_fence=?",
		"stale", product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID), oldFence).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.False(t, applied, "a delayed pre-takeover writer must not resurrect the Product")
}

func TestProductCommittedBirthGrantRecoveryAfterRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "registry-birth-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
	operation, err := scylla.SeedInterruptedProductCreateForTest(ctx, writer, product)
	require.NoError(t, err)
	create, err := scylla.CaptureProductRegistryCreateForTest(ctx, writer, product, operation)
	require.NoError(t, err)
	activateProductRegistryForCreateRace(t, raw)
	token, err := scylla.CommitProductRegistryBirthForTest(ctx, writer, create)
	require.NoError(t, err)
	require.NotEmpty(t, token)
	var eventBytes []byte
	require.NoError(t, raw.Query("SELECT payload FROM product_registry_by_key "+
		"WHERE registry_id=? AND entry_kind=? AND entry_key=?",
		"global", "P", "mutation/"+operation).Consistency(gocql.Serial).Scan(&eventBytes))
	var event struct {
		After struct{ TranslationSourceIdentity string } `json:"after"`
	}
	require.NoError(t, json.Unmarshal(eventBytes, &event))
	var identity struct{ WriteToken string }
	require.NoError(t, json.Unmarshal([]byte(event.After.TranslationSourceIdentity), &identity))
	require.Equal(t, token, identity.WriteToken)
	require.NoError(t, writer.Close())

	restarted := open()
	committed, err := scylla.ResolveProductRegistryCreateForTest(ctx, restarted, product, operation)
	require.NoError(t, err)
	require.True(t, committed)
	require.ErrorIs(t, scylla.RollbackProductCreateForTest(ctx, restarted, product, operation), datastore.ErrProjectionNotReady)
	completed := false
	for range 8 {
		_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		var phase string
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), operation).Consistency(gocql.Serial).Scan(&phase)
		if err == gocql.ErrNotFound {
			completed = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, completed, "committed create must complete its durable recovery")
	var source string
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&source))
	require.NoError(t, json.Unmarshal([]byte(source), &identity))
	require.Equal(t, token, identity.WriteToken)
	target, err := restarted.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: product.Kind, Name: product.Name,
	})
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, target.Phase)
	require.Equal(t, token, target.Token)
	require.NotNil(t, target.Evidence)
}

func TestProductCanonicalProjectionFencesInterruptedRecovery(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "canonical-restart-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	operation, err := scylla.SeedInterruptedProductCreateForTest(ctx, writer, product)
	require.NoError(t, err)
	delayed, err := scylla.CaptureProductRegistryCreateForTest(ctx, writer, product, operation)
	require.NoError(t, err)
	delayedCAS, err := scylla.CaptureProductCanonicalCASForTest(ctx, writer, product)
	require.NoError(t, err)
	activateProductRegistryForCreateRace(t, raw)
	_, err = scylla.CommitProductRegistryBirthForTest(ctx, writer, delayed)
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	crashed := open()
	restore := scylla.FailMutationAfterForTest(crashed, "project-product-canonical-fenced")
	for range 4 {
		_, err = crashed.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		if err != nil {
			break
		}
	}
	restore()
	require.ErrorContains(t, err, "product mutation recovery "+operation+": storage")
	var fence, body string
	require.NoError(t, raw.Query("SELECT product_canonical_fence,body FROM products_by_key "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name,
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&fence, &body))
	require.Contains(t, fence, `"state":"LIVE"`)
	require.Contains(t, fence, operation)
	require.Equal(t, product.Body, body)
	require.ErrorIs(t, scylla.ProjectProductCanonicalForTest(ctx, crashed, delayed), datastore.ErrConflict)
	applied, err := scylla.ApplyProductCanonicalCASForTest(ctx, crashed, delayedCAS)
	require.NoError(t, err)
	require.False(t, applied)
	require.NoError(t, crashed.Close())

	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), productNamespaceShardForTest(product.UID), operation).Exec())
	restarted := open()
	completed := false
	for range 8 {
		_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		var phase string
		err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), operation).Consistency(gocql.Serial).Scan(&phase)
		if err == gocql.ErrNotFound {
			completed = true
			break
		}
		require.NoError(t, err)
	}
	require.True(t, completed, "committed create must complete its durable projection recovery")
	require.ErrorIs(t, scylla.ProjectProductCanonicalForTest(ctx, restarted, delayed), datastore.ErrConflict)
}

func TestProductCanonicalFenceRejectsCompetingStaleOwners(t *testing.T) {
	writer, raw, _ := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "canonical-owners-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	operation, err := scylla.SeedInterruptedProductCreateForTest(ctx, writer, product)
	require.NoError(t, err)
	losers := []string{newID(), newID()}
	for _, loser := range losers {
		require.NoError(t, scylla.RejectProductCanonicalForTest(ctx, writer, product, loser, 1))
		require.ErrorIs(t, scylla.PrepareProductCanonicalForTest(ctx, writer, product, loser, 1, 0, ""), datastore.ErrConflict)
	}
	owner := newID()
	require.NoError(t, scylla.PrepareProductCanonicalForTest(ctx, writer, product, operation, 1, 1, owner))
	require.ErrorIs(t, scylla.PrepareProductCanonicalForTest(ctx, writer, product, operation, 1, 0, ""), datastore.ErrConflict)
	var fence string
	require.NoError(t, raw.Query("SELECT product_canonical_fence FROM products_by_key "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name,
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&fence))
	require.Contains(t, fence, owner)
	for _, loser := range losers {
		require.Contains(t, fence, loser)
	}
}

func TestProductRegistryCreateDecisionRace(t *testing.T) {
	for _, order := range []string{"abort-first", "commit-first", "concurrent"} {
		t.Run(order, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "registry-race-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			product := newProduct(namespace.Name, "product-"+newID())
			product.NamespaceUID, product.Generation = namespace.UID, 1
			product.Spec = json.RawMessage(`{"title":"Parent"}`)
			require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
			operation, err := scylla.SeedInterruptedProductCreateForTest(ctx, writer, product)
			require.NoError(t, err)
			create, err := scylla.CaptureProductRegistryCreateForTest(ctx, writer, product, operation)
			require.NoError(t, err)
			var intentPayload string
			require.NoError(t, raw.Query("SELECT intent_payload FROM product_mutation_intents_by_shard "+
				"WHERE queue_shard=? AND operation_id=?", productNamespaceShardForTest(product.UID), operation).
				Consistency(gocql.Serial).Scan(&intentPayload))
			var frozen struct {
				Next       struct{ TranslationSourceIdentity string } `json:"next"`
				BirthGrant *struct {
					Future *struct{ Token string } `json:"future"`
				} `json:"birthGrant"`
			}
			require.NoError(t, json.Unmarshal([]byte(intentPayload), &frozen))
			require.NotNil(t, frozen.BirthGrant)
			require.NotNil(t, frozen.BirthGrant.Future)
			require.NotEmpty(t, frozen.BirthGrant.Future.Token)
			var frozenSource struct{ WriteToken string }
			require.NoError(t, json.Unmarshal([]byte(frozen.Next.TranslationSourceIdentity), &frozenSource))
			require.Empty(t, frozenSource.WriteToken)
			activateProductRegistryForCreateRace(t, raw)
			var committed bool
			var resolveErr, commitErr error
			switch order {
			case "abort-first":
				committed, resolveErr = scylla.ResolveProductRegistryCreateForTest(ctx, writer, product, operation)
				commitErr = scylla.CommitProductRegistryCreateForTest(ctx, writer, create)
			case "commit-first":
				commitErr = scylla.CommitProductRegistryCreateForTest(ctx, writer, create)
				committed, resolveErr = scylla.ResolveProductRegistryCreateForTest(ctx, writer, product, operation)
			default:
				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					<-start
					commitErr = scylla.CommitProductRegistryCreateForTest(ctx, writer, create)
				}()
				go func() {
					defer wg.Done()
					<-start
					committed, resolveErr = scylla.ResolveProductRegistryCreateForTest(ctx, writer, product, operation)
				}()
				close(start)
				wg.Wait()
			}
			require.NoError(t, resolveErr)
			if committed {
				require.NoError(t, commitErr)
				require.ErrorIs(t, scylla.RollbackProductCreateForTest(ctx, writer, product, operation), datastore.ErrProjectionNotReady)
				var claimState string
				require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?",
					mustProductUUID(t, product.UID)).Consistency(gocql.Serial).Scan(&claimState))
				require.Equal(t, "CLAIMED", claimState)
			} else {
				require.ErrorIs(t, commitErr, datastore.ErrConflict)
			}
			if order == "abort-first" {
				require.False(t, committed)
			}
			if order == "commit-first" {
				require.True(t, committed)
			}
			var tombstone bool
			var eventBytes []byte
			require.NoError(t, raw.Query("SELECT tombstone,payload FROM product_registry_by_key "+
				"WHERE registry_id=? AND entry_kind=? AND entry_key=?",
				"global", "P", "mutation/"+operation).Consistency(gocql.Serial).Scan(&tombstone, &eventBytes))
			require.Equal(t, !committed, tombstone)
			var uidVersion int64
			uidErr := raw.Query("SELECT version FROM product_registry_by_key "+
				"WHERE registry_id=? AND entry_kind=? AND entry_key=?", "global", "U", product.UID).
				Consistency(gocql.Serial).Scan(&uidVersion)
			if committed {
				require.NoError(t, uidErr)
				require.Positive(t, uidVersion)
				var event struct {
					After struct{ TranslationSourceIdentity string } `json:"after"`
				}
				require.NoError(t, json.Unmarshal(eventBytes, &event))
				var source struct{ WriteToken string }
				require.NoError(t, json.Unmarshal([]byte(event.After.TranslationSourceIdentity), &source))
				require.Equal(t, frozen.BirthGrant.Future.Token, source.WriteToken)
			} else {
				require.ErrorIs(t, uidErr, gocql.ErrNotFound)
			}
			require.NoError(t, writer.Close())
			restarted := open()
			again, err := scylla.ResolveProductRegistryCreateForTest(ctx, restarted, product, operation)
			require.NoError(t, err)
			require.Equal(t, committed, again)
			err = scylla.CommitProductRegistryCreateForTest(ctx, restarted, create)
			if committed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		})
	}
}

func TestProductCreateRollbackRetiresUIDFenceAcrossRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "rollback-uid-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID, product.Generation = namespace.UID, 1
	operation, err := scylla.SeedInterruptedProductCreateForTest(ctx, writer, product)
	require.NoError(t, err)
	create, err := scylla.CaptureProductRegistryCreateForTest(ctx, writer, product, operation)
	require.NoError(t, err)
	delayed, err := scylla.CaptureProductUIDCASForTest(ctx, writer, product)
	require.NoError(t, err)
	delayedCanonical, err := scylla.CaptureProductCanonicalCASForTest(ctx, writer, product)
	require.NoError(t, err)
	uid := mustProductUUID(t, product.UID)
	var claimOperation, initialFence string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&claimOperation))
	require.Equal(t, operation, claimOperation)
	require.NoError(t, raw.Query("SELECT product_uid_fence FROM products_by_uid WHERE uid=?", uid).Scan(&initialFence))
	require.Contains(t, initialFence, `"state":"LIVE"`)
	require.NoError(t, writer.Close())

	crashed := open()
	restoreRecovery := scylla.FailMutationAfterForTest(crashed, "rollback-product-uid-fence")
	for range 4 {
		_, err = crashed.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		if err != nil {
			break
		}
	}
	restoreRecovery()
	require.ErrorContains(t, err, "product mutation recovery "+operation+": storage")
	var aborted bool
	require.NoError(t, raw.Query("SELECT tombstone FROM product_registry_by_key "+
		"WHERE registry_id=? AND entry_kind=? AND entry_key=?", "global", "P", "mutation/"+operation).
		Consistency(gocql.Serial).Scan(&aborted))
	require.True(t, aborted)
	activateProductRegistryForCreateRace(t, raw)
	require.ErrorIs(t, scylla.CommitProductRegistryCreateForTest(ctx, crashed, create), datastore.ErrConflict)
	require.ErrorIs(t, scylla.ProjectProductCanonicalForTest(ctx, crashed, create), datastore.ErrConflict)
	canonicalApplied, err := scylla.ApplyProductCanonicalCASForTest(ctx, crashed, delayedCanonical)
	require.NoError(t, err)
	require.False(t, canonicalApplied)
	var fence, claimState string
	require.NoError(t, raw.Query("SELECT product_canonical_fence FROM products_by_key "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name,
		product.CreationTimestamp, uid).Consistency(gocql.Serial).Scan(&fence))
	require.Contains(t, fence, `"state":"RETIRED"`)
	require.Contains(t, fence, operation)
	require.NoError(t, raw.Query("SELECT product_uid_fence FROM products_by_uid WHERE uid=?", uid).Scan(&fence))
	require.Contains(t, fence, `"state":"RETIRED"`)
	require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).Scan(&claimState))
	require.Equal(t, "CLAIMED", claimState)
	require.NoError(t, crashed.Close())

	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), shard, operation).Exec())
	restarted := open()
	completed := false
	for range 4 {
		_, err = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
		var phase string
		intentErr := raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, operation).Consistency(gocql.Serial).Scan(&phase)
		require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", uid).
			Consistency(gocql.Serial).Scan(&claimState))
		if intentErr == gocql.ErrNotFound && claimState == "RELEASED" {
			completed = true
			break
		}
		require.NoError(t, intentErr)
	}
	require.True(t, completed, "rollback must release the UID claim and retire the durable intent; state=%q", claimState)
	require.ErrorIs(t, scylla.CommitProductRegistryCreateForTest(ctx, restarted, create), datastore.ErrConflict)
	require.ErrorIs(t, scylla.ProjectProductCanonicalForTest(ctx, restarted, create), datastore.ErrConflict)

	replacement := *product
	replacement.CreationTimestamp = product.CreationTimestamp.Add(time.Second)
	successor, err := scylla.SeedInterruptedProductCreateForTest(ctx, restarted, &replacement)
	require.NoError(t, err)
	require.NotEqual(t, operation, successor)
	applied, err := scylla.ApplyProductUIDCASForTest(ctx, restarted, delayed)
	require.NoError(t, err)
	require.False(t, applied)
	var storedNamespace string
	var storedCreation time.Time
	require.NoError(t, raw.Query("SELECT namespace,creation_timestamp,product_uid_fence FROM products_by_uid WHERE uid=?", uid).
		Scan(&storedNamespace, &storedCreation, &fence))
	require.Equal(t, replacement.Namespace, storedNamespace)
	require.Equal(t, replacement.CreationTimestamp, storedCreation)
	require.Contains(t, fence, successor)
	require.Contains(t, fence, `"state":"LIVE"`)
	require.NoError(t, raw.Query("SELECT operation_id,state FROM product_uid_claims_by_uid WHERE uid=?", uid).
		Scan(&claimOperation, &claimState))
	require.Equal(t, successor, claimOperation)
	require.Equal(t, "CLAIMED", claimState)
}

func TestProductDeleteTargetRetirementAfterActualRestart(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "delete-restart-" + newID()}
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
	var retired bool
	require.NoError(t, raw.Query("SELECT translation_retired FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		ns.Name, product.CreationTimestamp, uid).Scan(&retired))
	require.True(t, retired)
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?", "Product", uid).Scan(&retired))
	require.False(t, retired)
	require.NoError(t, writer.Close())

	restarted := open()
	processed, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?", "Product", uid).Scan(&retired))
	require.True(t, retired)
	target, err := restarted.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, datastore.TranslationTargetKey{
		NamespaceUID: ns.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	})
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, target.Phase)
	require.Nil(t, target.Evidence)
	_, err = restarted.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	requireProductProjectionRetirementSentinel(t, raw, product)
}

func TestProductStaleNamespaceIntentAfterActualRestart(t *testing.T) {
	writer, raw, open := restartableCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	old := &datastore.Namespace{UID: newID(), Name: "namespace-restart-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, old))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, old.UID))
	product := newProduct(old.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	restore := scylla.FailMutationBeforeForTest(writer, "finish-product-intent")
	err := writer.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)
	shard := productNamespaceShardForTest(product.UID)
	var operationID, operation, phase string
	var intentNamespaceUID gocql.UUID
	require.NoError(t, raw.Query("SELECT operation_id,operation,phase,namespace_uid FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).
		Scan(&operationID, &operation, &phase, &intentNamespaceUID))
	require.NotEmpty(t, operationID)
	require.Equal(t, "delete", operation)
	require.Equal(t, "PREPARED", phase)
	require.Equal(t, mustProductUUID(t, old.UID), intentNamespaceUID)
	var state, fenceOperation string
	var generation int64
	require.NoError(t, raw.Query("SELECT namespace_state,fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
		intentNamespaceUID, shard).Scan(&state, &generation, &fenceOperation))
	require.Equal(t, "ACTIVE", state)
	require.Empty(t, fenceOperation)
	// All delete projections and the shard release completed before the
	// injected interruption of intent cleanup.
	var owner gocql.UUID
	var nameFence string
	require.NoError(t, raw.Query("SELECT uid,product_name_fence FROM products_by_identity WHERE namespace=? AND name=?",
		old.Name, product.Name).Scan(&owner, &nameFence))
	require.Contains(t, nameFence, `"state":"RETIRED"`)
	var uidFence string
	require.NoError(t, raw.Query("SELECT uid,product_uid_fence FROM products_by_uid WHERE uid=?", mustProductUUID(t, product.UID)).Scan(&owner, &uidFence))
	require.Contains(t, uidFence, `"state":"RETIRED"`)
	require.NoError(t, raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operationID).Scan(&phase))
	require.Equal(t, "PREPARED", phase)
	require.NoError(t, writer.DeleteNamespace(ctx, old.UID))
	require.NoError(t, writer.Close())

	restarted := open()
	replacementNS := &datastore.Namespace{UID: newID(), Name: old.Name}
	require.NoError(t, restarted.CreateNamespace(ctx, replacementNS))
	replacement := newProduct(old.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation, replacement.Body = "1", 1, `{"source":"replacement"}`
	require.NoError(t, restarted.CreateProduct(ctx, replacement))
	before, err := restarted.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	require.NoError(t, raw.Query("SELECT phase,namespace_uid FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operationID).
		Scan(&phase, &intentNamespaceUID))
	require.Equal(t, "PREPARED", phase)
	require.Equal(t, mustProductUUID(t, old.UID), intentNamespaceUID)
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
	ensureCertifiedProductCoverage(t, restarted)
	page, err := restarted.ListProducts(ctx, old.Name, datastore.PageParams{First: 10, NamespaceUID: replacementNS.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, replacement.UID, page.Items[0].UID)
	require.NoError(t, raw.Query("SELECT uid FROM products_by_identity WHERE namespace=? AND name=?", old.Name, product.Name).Scan(&owner))
	require.Equal(t, mustProductUUID(t, replacement.UID), owner)
}

func TestProductMutationDuplicateClaimsRejectStaleGeneration(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "claim-restart-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, ns))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, ns.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(ns.Name, "product-"+newID())
	product.NamespaceUID, product.ResourceVersion, product.Generation = ns.UID, "1", 1
	require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
	mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, "update")
	require.NoError(t, err)
	require.NoError(t, scylla.CommitProductRegistryMutationForTest(ctx, writer, mutation))
	updated := *product
	updated.ResourceVersion, updated.Body = "2", "updated"
	operationID := scylla.ProductRegistryMutationOperationForTest(mutation)
	restore := scylla.FailMutationAfterForTest(writer, "replay-product-registry-authority")
	for range 16 {
		_, err = writer.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		if err != nil {
			break
		}
	}
	restore()
	require.ErrorContains(t, err, "product mutation recovery "+operationID+": storage")
	shard := productNamespaceShardForTest(product.UID)
	var version, marker string
	require.NoError(t, raw.Query("SELECT resource_version,mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, ns.UID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&version, &marker))
	require.Equal(t, updated.ResourceVersion, version)
	require.Equal(t, operationID, marker)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=?,next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().UTC().Add(-time.Minute), time.Now().UTC().Add(-time.Minute), shard, operationID).Exec())
	require.NoError(t, writer.Close())
	first, second := open(), open()
	snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first, shard, operationID)
	require.NoError(t, err)
	type result struct {
		claim scylla.ProductMutationClaimForTest
		ok    bool
		err   error
	}
	results := make([]result, 2)
	var wg sync.WaitGroup
	for i, store := range []datastore.Datastore{first, second} {
		wg.Add(1)
		go func(i int, store datastore.Datastore) {
			defer wg.Done()
			results[i].claim, results[i].ok, results[i].err = scylla.ClaimProductMutationForTest(ctx, store, snapshot)
		}(i, store)
	}
	wg.Wait()
	require.NoError(t, results[0].err)
	require.NoError(t, results[1].err)
	require.NotEqual(t, results[0].ok, results[1].ok, "one and only one worker may acquire the same claim")
	oldClaim := results[0].claim
	if results[1].ok {
		oldClaim = results[1].claim
	}
	var oldEpoch int64
	var oldOwner string
	require.NoError(t, raw.Query("SELECT lease_epoch,lease_owner FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operationID).
		Scan(&oldEpoch, &oldOwner))
	require.Positive(t, oldEpoch)
	require.NotEmpty(t, oldOwner)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().UTC().Add(-time.Minute), shard, operationID).Exec())
	snapshot, err = scylla.ProductMutationClaimSnapshotForTest(ctx, second, shard, operationID)
	require.NoError(t, err)
	newClaim, ok, err := scylla.ClaimProductMutationForTest(ctx, second, snapshot)
	require.NoError(t, err)
	require.True(t, ok)
	var newEpoch int64
	var newOwner string
	require.NoError(t, raw.Query("SELECT lease_epoch,lease_owner FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operationID).
		Scan(&newEpoch, &newOwner))
	require.Equal(t, oldEpoch+1, newEpoch)
	require.NotEqual(t, oldOwner, newOwner)
	require.ErrorIs(t, scylla.RenewProductMutationClaimForTest(ctx, first, oldClaim), datastore.ErrConflict)
	require.ErrorIs(t, scylla.FinishProductMutationClaimForTest(ctx, first, oldClaim), datastore.ErrConflict)
	require.ErrorIs(t, scylla.RecoverProductMutationClaimForTest(ctx, first, oldClaim), datastore.ErrConflict)
	require.NoError(t, scylla.RecoverProductMutationClaimForTest(context.Background(), second, newClaim))
	got, err := scylla.ReadProductRegistryPointForTest(ctx, second, product, false)
	require.NoError(t, err)
	require.Equal(t, updated.ResourceVersion, got.ResourceVersion)
	require.Equal(t, updated.Body, got.Body)
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}
