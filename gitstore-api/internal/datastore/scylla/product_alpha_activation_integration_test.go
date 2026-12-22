// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newCoordinatedAlphaTestStores(t *testing.T) (datastore.Datastore, datastore.Datastore, *gocql.Session) {
	first, raw, open := restartableCoordinatedAlphaTestStores(t)
	return first, open(), raw
}

func restartableCoordinatedAlphaTestStores(t *testing.T) (datastore.Datastore, *gocql.Session, func() datastore.Datastore) {
	t.Helper()
	active := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, active)
	registerKeyspaceCleanup(t, scyllaAddr, active)
	cfg := testScyllaConfigForKeyspace(active)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	cfg.AutoMigrate = false
	open := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop())
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	return open(), newRawSessionForKeyspace(t, active), open
}

func ensureCertifiedProductCoverage(t *testing.T, stores ...datastore.Datastore) {
	t.Helper()
	require.NoError(t, certifyProductCoverage(t.Context(), stores...))
}

func certifyProductCoverage(ctx context.Context, stores ...datastore.Datastore) error {
	for range 16 {
		if err := scylla.EnableProductDirtyForTest(ctx, stores[0], 4); err != nil {
			return err
		}
	}
	recoverer := stores[0].(productMutationIntentRecoverer)
	empty := 0
	for range 8 {
		processed, err := recoverer.RecoverProductMutationIntents(ctx, 64)
		if err != nil {
			return err
		}
		if processed == 0 {
			empty++
		} else {
			empty = 0
		}
		if empty == 2 {
			break
		}
	}
	if err := stores[0].(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64); err != nil {
		return err
	}
	for turn := 0; turn < 128; turn++ {
		store := stores[turn%len(stores)]
		err := scylla.AdvanceProductDirtyRoundForTest(ctx, store)
		if err != nil && !errors.Is(err, datastore.ErrProjectionNotReady) {
			return err
		}
		certified, err := scylla.ProductDirtyRoundCertifiedForTest(ctx, store)
		if err != nil {
			return err
		}
		if certified {
			err := scylla.ProductDirtyCertificateForTest(ctx, store)
			if err == nil {
				return nil
			}
			if !errors.Is(err, datastore.ErrProjectionNotReady) {
				return err
			}
		}
	}
	return errors.New("Product recovery did not certify within 128 turns")
}

func TestProductAlphaActivationDefaultAndSchemaGuards(t *testing.T) {
	active := scyllaKeyspace + "_" + uuid.NewString()[:8]
	retained := scyllaKeyspace + "_" + uuid.NewString()[:8]
	for _, keyspace := range []string{active, retained} {
		provisionKeyspace(scyllaAddr, keyspace)
		registerKeyspaceCleanup(t, scyllaAddr, keyspace)
	}
	old := newRawSessionForKeyspace(t, retained)
	require.NoError(t, old.Query("CREATE TABLE preserved (id text PRIMARY KEY, payload text)").Exec())
	require.NoError(t, old.Query("INSERT INTO preserved (id,payload) VALUES (?,?)", "old", "preserved").Exec())

	cfg := testScyllaConfigForKeyspace(active)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	cfg.AutoMigrate = false
	var workers sync.WaitGroup
	type opened struct {
		store datastore.Datastore
		err   error
	}
	results := make(chan opened, 2)
	for range 2 {
		workers.Go(func() {
			store, err := scylla.New(cfg, zap.NewNop())
			results <- opened{store, err}
		})
	}
	workers.Wait()
	close(results)
	var stores []datastore.Datastore
	for result := range results {
		require.NoError(t, result.err)
		stores = append(stores, result.store)
		t.Cleanup(func() { require.NoError(t, result.store.Close()) })
	}
	require.Len(t, stores, 2)
	unconfigured, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err, "default configuration must automatically join the activated keyspace")
	require.NoError(t, unconfigured.Close())

	namespace := &datastore.Namespace{UID: newID(), Name: "alpha-" + newID()}
	require.NoError(t, stores[0].CreateNamespace(t.Context(), namespace))
	_, err = stores[1].ListProducts(t.Context(), namespace.Name, datastore.PageParams{First: 10})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "the activation marker is not a listing readiness proof")
	restarted, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err, "default restart must tolerate data written before activation was recorded")
	require.NoError(t, restarted.Close())
	raw := newRawSessionForKeyspace(t, active)
	var persistedName string
	require.NoError(t, raw.Query("SELECT name FROM namespaces_by_uid WHERE uid=?", uuid.MustParse(namespace.UID)).Scan(&persistedName))
	require.Equal(t, namespace.Name, persistedName)
	var payload string
	require.NoError(t, old.Query("SELECT payload FROM preserved WHERE id=?", "old").Scan(&payload))
	require.Equal(t, "preserved", payload)
	raw = newRawSessionForKeyspace(t, active)
	var migration, checksum string
	require.NoError(t, raw.Query("SELECT name,checksum FROM gocqlx_migrate LIMIT 1").Scan(&migration, &checksum))
	require.NoError(t, raw.Query("UPDATE gocqlx_migrate SET checksum=? WHERE name=?", "incompatible", migration).Exec())
	_, err = scylla.New(cfg, zap.NewNop())
	require.ErrorContains(t, err, "incompatible schema")
	require.NoError(t, raw.Query("UPDATE gocqlx_migrate SET checksum=? WHERE name=?", checksum, migration).Exec())
	require.NoError(t, raw.Query(
		"UPDATE product_listing_projection_states_by_id SET version=? WHERE id=?",
		"corrupt", "product-alpha-activation-v1",
	).Exec())
	_, err = scylla.New(cfg, zap.NewNop())
	require.ErrorContains(t, err, "invalid Product activation marker")
	require.NoError(t, raw.Query(
		"UPDATE product_listing_projection_states_by_id SET version=? WHERE id=?",
		"coordinated-fresh", "product-alpha-activation-v1",
	).Exec())
	require.NoError(t, raw.Query("ALTER TABLE product_uid_claims_by_uid DROP birth_projection_identity").Exec())
	_, err = scylla.New(cfg, zap.NewNop())
	require.ErrorContains(t, err, "incompatible Product activation schema")
}

func TestProductAlphaActivationPreservesPopulatedKeyspace(t *testing.T) {
	active := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, active)
	registerKeyspaceCleanup(t, scyllaAddr, active)
	cfg := testScyllaConfigForKeyspace(active)
	require.NoError(t, scylla.Migrate(t.Context(), cfg, zap.NewNop()))
	raw := newRawSessionForKeyspace(t, active)
	namespaceUID := uuid.New()
	require.NoError(t, raw.Query("INSERT INTO namespaces_by_uid (uid,name) VALUES (?,?)", namespaceUID, "existing").Exec())
	cfg.AutoMigrate = false
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err, "automatic activation must preserve and retain existing rows")
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	var name string
	require.NoError(t, raw.Query("SELECT name FROM namespaces_by_uid WHERE uid=?", namespaceUID).Scan(&name))
	require.Equal(t, "existing", name)
	var marker []byte
	require.NoError(t, raw.Query(
		"SELECT paging_state FROM product_listing_projection_states_by_id WHERE id=?",
		"product-alpha-activation-v1",
	).Scan(&marker))
	require.NotEmpty(t, marker, "startup should persist automatic protocol activation")
	_, err = store.ListProducts(t.Context(), "existing", datastore.PageParams{First: 10})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "the activation marker is not a listing readiness proof")
}

func TestProductCertifiedListingWithdrawsAndRecoversAcrossReplicas(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "listing-ready-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "first")
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	params := datastore.PageParams{First: 10, NamespaceUID: namespace.UID}
	ensureCertifiedProductCoverage(t, first, second)
	page, err := second.ListProducts(ctx, namespace.Name, params)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)

	pending := newProduct(namespace.Name, "pending")
	pending.ResourceVersion, pending.Generation = "1", 1
	restore := scylla.FailMutationAfterForTest(first, "insert-product-namespace-uid-authority")
	err = first.CreateProduct(ctx, pending)
	restore()
	require.Error(t, err)
	shard := productNamespaceShardForTest(pending.UID)
	var operation string
	require.NoError(t, raw.Query(
		"SELECT mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), shard, pending.CreationTimestamp, mustProductUUID(t, pending.UID),
	).Scan(&operation))
	require.NotEmpty(t, operation)
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().Add(time.Hour), shard, operation,
	).Exec())
	_, err = second.ListProducts(ctx, namespace.Name, params)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 64)
	require.NoError(t, err)
	_, err = second.ListProducts(ctx, namespace.Name, params)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "deferred work cannot be certified by a short recovery scan")
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().Add(-time.Minute), shard, operation,
	).Exec())
	ensureCertifiedProductCoverage(t, first, second)
	page, err = second.ListProducts(ctx, namespace.Name, params)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)

	retiring := &datastore.Namespace{UID: newID(), Name: "retiring-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, retiring))
	restore = scylla.FailMutationBeforeForTest(first, "namespace-retirement-stage")
	err = first.DeleteNamespace(ctx, retiring.UID)
	restore()
	require.Error(t, err)
	_, err = second.ListProducts(ctx, namespace.Name, params)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a live retirement invalidates shared coverage")
	recoverAutomaticNamespaceSweep(t, second)
	ensureCertifiedProductCoverage(t, first, second)
	page, err = second.ListProducts(ctx, namespace.Name, params)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)

	// This simulates a protocol-ignoring writer; deployments must exclude it.
	// Once discovered, the old certificate must not revive after the row clears.
	incompatible := newID()
	require.NoError(t, raw.Query(
		"INSERT INTO product_mutation_intents_by_shard (queue_shard,operation_id,next_attempt_at) VALUES (?,?,?)",
		int8(0), incompatible, time.Now().Add(time.Hour),
	).Exec())
	require.NoError(t, first.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))
	_, err = second.ListProducts(ctx, namespace.Name, params)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query(
		"DELETE FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", int8(0), incompatible,
	).Exec())
	require.NoError(t, second.(productCoverageAdvancer).AdvanceProductMutationCoverage(ctx, 64))
	_, err = second.ListProducts(ctx, namespace.Name, params)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "untracked work requires a fresh baseline")
	ensureCertifiedProductCoverage(t, first, second)
	page, err = second.ListProducts(ctx, namespace.Name, params)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)

	require.NoError(t, raw.Query(
		"DELETE FROM product_uid_claims_by_uid WHERE uid=?", mustProductUUID(t, product.UID),
	).Exec())
	var driftErr error
	for turn := 0; turn < 128 && driftErr == nil; turn++ {
		driftErr = first.(productDriftAdvancer).AdvanceProductMutationDrift(ctx)
	}
	require.ErrorIs(t, driftErr, datastore.ErrRepairRequired)
	require.ErrorIs(t, scylla.ProductDirtyCertificateForTest(ctx, second), datastore.ErrProjectionNotReady,
		"detected unauthorized drift must revoke the certificate for every replica")
	_, err = second.ListProducts(ctx, namespace.Name, params)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}
