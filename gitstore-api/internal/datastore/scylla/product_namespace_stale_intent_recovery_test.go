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

func TestProductMutationRecoveryFencesRetiredNamespaceIntentAfterRecreation(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	old := &datastore.Namespace{UID: newID(), Name: "stale-product-intent-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, old))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, old.UID))

	product := newProduct(old.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))

	// Complete deletion and release its shard fence, then interrupt the final
	// intent cleanup so another instance can discover the stale intent.
	restore := scylla.FailMutationBeforeForTest(first, "finish-product-intent")
	err := first.DeleteProduct(ctx, product.UID)
	restore()
	require.Error(t, err)

	shard := productNamespaceShardForTest(product.UID)
	var operationID, operation, phase string
	var intentNamespaceUID gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT operation_id,operation,phase,namespace_uid FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''",
		shard,
	).Scan(&operationID, &operation, &phase, &intentNamespaceUID))
	require.NotEmpty(t, operationID)
	require.Equal(t, "delete", operation)
	require.Equal(t, "PREPARED", phase)
	require.Equal(t, mustProductUUID(t, old.UID), intentNamespaceUID)

	require.NoError(t, first.DeleteNamespace(ctx, old.UID))
	recreated := &datastore.Namespace{UID: newID(), Name: old.Name}
	require.NotEqual(t, old.UID, recreated.UID)
	require.NoError(t, second.CreateNamespace(ctx, recreated))

	replacement := newProduct(recreated.Name, product.Name)
	replacement.ResourceVersion = "1"
	replacement.Generation = 1
	replacement.Body = `{"source":"replacement"}`
	require.NoError(t, second.CreateProduct(ctx, replacement))
	before, err := second.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	require.Equal(t, recreated.UID, before.NamespaceUID)
	require.NoError(t, raw.Query(
		"SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, operationID,
	).Scan(&phase), "the old intent must still exist after Namespace recreation")

	// Recovery may retain the stale intent as unproven, but must never apply
	// its old delete or projections to the new Namespace incarnation.
	recoverer, ok := first.(productMutationIntentRecoverer)
	require.True(t, ok)
	processed, recoveryErr := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed, "the stale durable intent must be inspected")
	t.Logf("stale intent recovery result: %v", recoveryErr)
	if recoveryErr != nil {
		var attempts int
		require.NoError(t, raw.Query(
			"SELECT attempt FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, operationID,
		).Scan(&attempts))
		require.Positive(t, attempts, "a rejected stale intent must be recorded for retry")
	}

	after, err := second.GetProduct(ctx, replacement.UID)
	require.NoError(t, err, "stale recovery must not delete or fence the replacement")
	require.Equal(t, before, after, "stale recovery must not modify the replacement")
	byName, err := second.GetProductByName(ctx, recreated.Name, replacement.Name)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, byName.UID)
	require.Equal(t, recreated.UID, byName.NamespaceUID)
	ensureCertifiedProductCoverage(t, second)
	page, err := second.ListProducts(ctx, recreated.Name, datastore.PageParams{
		First: 10, NamespaceUID: recreated.UID,
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, replacement.UID, page.Items[0].UID)
	require.Equal(t, recreated.UID, page.Items[0].NamespaceUID)
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	var owner gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT uid FROM products_by_identity WHERE namespace=? AND name=?",
		recreated.Name, replacement.Name,
	).Scan(&owner))
	require.Equal(t, mustProductUUID(t, replacement.UID), owner)
}

func TestProductRetiredNamespaceDeleteIntentRequiresCompletionProof(t *testing.T) {
	for _, scenario := range []string{"delayed-writer", "live-lease", "expired-lease", "racing-lease", "missing-release", "foreign-claim", "missing-sentinel", "foreign-retirement", "foreign-retirement-owner"} {
		t.Run(scenario, func(t *testing.T) {
			writer, recovery, raw := newCoordinatedAlphaTestStores(t)
			ctx := t.Context()
			old := &datastore.Namespace{UID: newID(), Name: "retired-proof-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, old))
			product := newProduct(old.Name, "product-"+newID())
			product.ResourceVersion, product.Generation = "1", 1
			require.NoError(t, writer.CreateProduct(ctx, product))

			reached, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			restore := scylla.RunMutationBeforeForTest(writer, "finish-product-intent", func() {
				close(reached)
				<-release
			})
			var writerErr error
			go func() {
				defer close(finished)
				writerErr = writer.DeleteProduct(ctx, product.UID)
			}()
			t.Cleanup(func() {
				unblock()
				<-finished
				restore()
			})
			select {
			case <-reached:
			case <-finished:
				t.Fatalf("delete finished before its final intent boundary: %v", writerErr)
			case <-time.After(30 * time.Second):
				t.Fatal("delete did not reach its final intent boundary")
			}

			shard, uid := productNamespaceShardForTest(product.UID), mustProductUUID(t, product.UID)
			var operation string
			require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operation))
			require.NoError(t, recovery.DeleteNamespace(ctx, old.UID))
			recreated := &datastore.Namespace{UID: newID(), Name: old.Name}
			require.NoError(t, recovery.CreateNamespace(ctx, recreated))
			replacement := newProduct(recreated.Name, product.Name)
			replacement.ResourceVersion, replacement.Generation, replacement.Body = "1", 1, `{"replacement":true}`
			require.NoError(t, recovery.CreateProduct(ctx, replacement))
			before, err := recovery.GetProduct(ctx, replacement.UID)
			require.NoError(t, err)

			switch scenario {
			case "live-lease", "expired-lease":
				expires := time.Now().UTC().Add(time.Minute)
				if scenario == "expired-lease" {
					expires = time.Now().UTC().Add(-time.Minute)
				}
				require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET lease_epoch=1,lease_owner=?,lease_expires_at=? WHERE queue_shard=? AND operation_id=?",
					newID(), expires, shard, operation).Exec())
			case "missing-release":
				require.NoError(t, raw.Query("UPDATE product_uid_claims_by_uid SET state='CLAIMED' WHERE uid=?", uid).Exec())
			case "foreign-claim":
				require.NoError(t, raw.Query("UPDATE product_uid_claims_by_uid SET operation_id=? WHERE uid=?", newID(), uid).Exec())
			case "missing-sentinel":
				require.NoError(t, raw.Query("DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
					product.Namespace, product.CreationTimestamp, uid).Exec())
			case "foreign-retirement":
				require.NoError(t, raw.Query("UPDATE products_by_key SET product_retirement_operation=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
					newID(), product.Namespace, product.CreationTimestamp, uid).Exec())
			case "foreign-retirement-owner":
				require.NoError(t, raw.Query("UPDATE translation_target_tombstones_by_uid SET product_retirement_epoch=1,product_retirement_owner=? WHERE kind='Product' AND uid=?",
					newID(), uid).Exec())
			}

			recoverer := recovery.(productMutationIntentRecoverer)
			if scenario == "racing-lease" {
				atDelete, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var resumeOnce sync.Once
				resumeRecovery := func() { resumeOnce.Do(func() { close(resume) }) }
				restoreRecovery := scylla.RunMutationBeforeForTest(recovery, "finish-retired-product-delete", func() {
					close(atDelete)
					<-resume
				})
				go func() {
					defer close(done)
					_, _ = recoverer.RecoverProductMutationIntents(ctx, 256)
				}()
				t.Cleanup(func() {
					resumeRecovery()
					<-done
					restoreRecovery()
				})
				select {
				case <-atDelete:
				case <-done:
					t.Fatal("recovery did not reach retired intent deletion")
				case <-time.After(30 * time.Second):
					t.Fatal("recovery did not reach retired intent deletion in time")
				}
				applied, err := raw.Query("UPDATE product_mutation_intents_by_shard SET lease_epoch=1,lease_owner=?,lease_expires_at=? "+
					"WHERE queue_shard=? AND operation_id=? IF phase='PREPARED' AND lease_epoch=0 AND lease_owner=null AND lease_expires_at=null",
					newID(), time.Now().UTC().Add(time.Minute), shard, operation).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
				require.NoError(t, err)
				require.True(t, applied)
				resumeRecovery()
				<-done
			} else {
				for range 4 {
					_, _ = recoverer.RecoverProductMutationIntents(ctx, 256)
				}
			}
			var phase string
			err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operation).Scan(&phase)
			if scenario == "delayed-writer" {
				require.ErrorIs(t, err, gocql.ErrNotFound)
			} else {
				require.NoError(t, err, "unproved or leased intent must remain")
				require.Equal(t, "PREPARED", phase)
			}
			after, err := recovery.GetProduct(ctx, replacement.UID)
			require.NoError(t, err)
			require.Equal(t, before, after)
			unblock()
			select {
			case <-finished:
			case <-time.After(30 * time.Second):
				t.Fatal("delayed writer did not finish")
			}
			if scenario == "delayed-writer" {
				require.NoError(t, writerErr)
				ensureCertifiedProductCoverage(t, recovery)
				page, err := recovery.ListProducts(ctx, recreated.Name, datastore.PageParams{First: 10, NamespaceUID: recreated.UID})
				require.NoError(t, err)
				require.Len(t, page.Items, 1)
				require.Equal(t, replacement.UID, page.Items[0].UID)
			}

		})
	}
}

func TestProductDeleteReleasedClaimsRecoveryFencesDelayedWriter(t *testing.T) {
	writer, recovery, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	old := &datastore.Namespace{UID: newID(), Name: "released-claims-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, old))
	product := newProduct(old.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))

	reached, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	restore := scylla.RunMutationAfterForTest(writer, "release-product-delete-claims", func() {
		close(reached)
		<-release
	})
	var writerErr error
	go func() {
		defer close(finished)
		writerErr = writer.DeleteProduct(ctx, product.UID)
	}()
	t.Cleanup(func() {
		unblock()
		<-finished
		restore()
	})
	select {
	case <-reached:
	case <-finished:
		t.Fatalf("delete finished before claim-release boundary: %v", writerErr)
	case <-time.After(30 * time.Second):
		t.Fatal("delete did not reach claim-release boundary")
	}

	shard := productNamespaceShardForTest(product.UID)
	var operation, state string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operation))
	require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?", mustProductUUID(t, product.UID)).Scan(&state))
	require.Equal(t, "RELEASED", state)
	snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, recovery, shard, operation)
	require.NoError(t, err)
	claim, ok, err := scylla.ClaimProductMutationForTest(ctx, recovery, snapshot)
	require.NoError(t, err)
	require.True(t, ok)
	unblock()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("delayed writer did not finish")
	}
	require.ErrorIs(t, writerErr, datastore.ErrConflict)
	require.NoError(t, scylla.RecoverProductMutationClaimForTest(ctx, recovery, claim))
	require.NoError(t, recovery.DeleteNamespace(ctx, old.UID))
	recreated := &datastore.Namespace{UID: newID(), Name: old.Name}
	require.NoError(t, recovery.CreateNamespace(ctx, recreated))
	replacement := newProduct(recreated.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation = "1", 1
	require.NoError(t, recovery.CreateProduct(ctx, replacement))
	ensureCertifiedProductCoverage(t, recovery)
	page, err := recovery.ListProducts(ctx, recreated.Name, datastore.PageParams{First: 10, NamespaceUID: recreated.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, replacement.UID, page.Items[0].UID)
}

func TestProductDeleteReleasedClaimsAllowConcurrentReplacement(t *testing.T) {
	writer, recovery, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	ns := &datastore.Namespace{UID: newID(), Name: "replacement-claim-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, ns))
	product := newProduct(ns.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	reached, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	restore := scylla.RunMutationAfterForTest(writer, "release-product-delete-claims", func() {
		close(reached)
		<-release
	})
	var writerErr error
	go func() { defer close(done); writerErr = writer.DeleteProduct(ctx, product.UID) }()
	t.Cleanup(func() { unblock(); <-done; restore() })
	select {
	case <-reached:
	case <-done:
		t.Fatalf("delete ended before claim release: %v", writerErr)
	case <-time.After(30 * time.Second):
		t.Fatal("delete did not reach claim release")
	}
	shard := productNamespaceShardForTest(product.UID)
	var operation string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operation))
	replacement := newProduct(ns.Name, product.Name)
	for productNamespaceShardForTest(replacement.UID) == shard {
		replacement.UID = newID()
	}
	replacement.ResourceVersion, replacement.Generation = "1", 1
	require.NoError(t, recovery.CreateProduct(ctx, replacement))
	unblock()
	<-done
	for range 4 {
		_, _ = recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 256)
	}
	var phase string
	err := raw.Query("SELECT phase FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operation).Scan(&phase)
	require.ErrorIs(t, err, gocql.ErrNotFound, "completed delete must not block recovery after replacement")
	got, err := recovery.GetProduct(ctx, replacement.UID)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, got.UID)
}
