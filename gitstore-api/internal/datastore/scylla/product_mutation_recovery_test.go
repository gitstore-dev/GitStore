// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productMutationIntentRecoverer interface {
	RecoverProductMutationIntents(context.Context, int) (int, error)
}

func TestProductRegistryListingProgressSurvivesRetriesAcrossStores(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := gocql.TimeUUID()
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key "+
		"(registry_id,entry_kind,entry_key,fence_generation,fence_owner,fence_phase) VALUES ('global','G','',1,?,'ACTIVE')",
		gocql.UUID{}).Exec())
	at := time.Now().UTC().Truncate(time.Millisecond)
	batch := raw.NewBatch(gocql.UnloggedBatch)
	for i := range 10000 {
		key, payload, err := scylla.ProductRegistryListingEntryForTest(namespace, gocql.TimeUUID(), at.Add(-time.Duration(i)*time.Millisecond))
		require.NoError(t, err)
		batch.Query("INSERT INTO product_registry_by_key "+
			"(registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES ('global','A',?,1,?,true)", key, payload)
		if len(batch.Entries) == 64 {
			require.NoError(t, raw.ExecuteBatch(batch))
			batch = raw.NewBatch(gocql.UnloggedBatch)
		}
	}
	if len(batch.Entries) != 0 {
		require.NoError(t, raw.ExecuteBatch(batch))
	}
	for _, backward := range []bool{false, true} {
		for attempt := range 32 {
			store := first
			if attempt%2 != 0 {
				store = second
			}
			result, queries, lookups, err := scylla.ProductRegistryListingScanForTest(ctx, store, namespace, 0, backward)
			require.LessOrEqual(t, queries, 256)
			require.LessOrEqual(t, lookups, 4096)
			if err == nil {
				require.Greater(t, attempt, 0, "fixture must exceed a single bounded scan")
				require.Empty(t, result.Items)
				require.False(t, result.HasNext)
				require.False(t, result.HasPrevious)
				break
			}
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			require.Nil(t, result)
			require.Less(t, attempt, 31, "bounded scan made no durable progress: %v", err)
		}
	}
	var retained int64
	require.NoError(t, raw.Query("SELECT COUNT(*) FROM product_registry_by_key WHERE registry_id='global' AND entry_kind='A'").Scan(&retained))
	require.EqualValues(t, 10000, retained)
	var versionTTL, payloadTTL, tombstoneTTL int
	require.NoError(t, raw.Query("SELECT TTL(version),TTL(payload),TTL(tombstone) FROM product_registry_by_key "+
		"WHERE registry_id='global' AND entry_kind='P' AND entry_key>'listing-scan/' AND entry_key<'listing-scan/~' LIMIT 1").
		Scan(&versionTTL, &payloadTTL, &tombstoneTTL))
	for _, ttl := range []int{versionTTL, payloadTTL, tombstoneTTL} {
		require.Positive(t, ttl, "checkpoint cache must expire automatically")
		require.LessOrEqual(t, ttl, 3600)
	}
	var authorityTTL *int
	require.NoError(t, raw.Query("SELECT TTL(version) FROM product_registry_by_key "+
		"WHERE registry_id='global' AND entry_kind='A' LIMIT 1").Scan(&authorityTTL))
	require.Nil(t, authorityTTL, "retained Product authority must never inherit checkpoint TTL")
	uid := gocql.TimeUUID()
	key, payload, err := scylla.ProductRegistryListingEntryForTest(namespace, uid, at.Add(-time.Millisecond))
	require.NoError(t, err)
	require.NoError(t, raw.Query("INSERT INTO product_registry_by_key "+
		"(registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES ('global','A',?,1,?,false)", key, payload).Exec())
	for attempt := range 32 {
		result, _, _, err := scylla.ProductRegistryListingScanForTest(ctx, second, namespace, 2, false)
		if err == nil {
			require.Len(t, result.Items, 1)
			require.Equal(t, uid.String(), result.Items[0].UID)
			break
		}
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Less(t, attempt, 31)
	}
}

func TestProductRegistryListingConcurrentCheckpointRenewal(t *testing.T) {
	for _, backward := range []bool{false, true} {
		t.Run(map[bool]string{false: "forward", true: "backward"}[backward], func(t *testing.T) {
			first, second, raw := newIsolatedTestStores(t)
			ctx := t.Context()
			namespace := gocql.TimeUUID()
			require.NoError(t, raw.Query("INSERT INTO product_registry_by_key "+
				"(registry_id,entry_kind,entry_key,fence_generation,fence_owner,fence_phase) VALUES ('global','G','',1,?,'ACTIVE')",
				gocql.UUID{}).Exec())
			key, payload, err := scylla.ProductRegistryListingEntryForTest(namespace, gocql.TimeUUID(),
				time.Now().UTC().Truncate(time.Millisecond))
			require.NoError(t, err)
			require.NoError(t, raw.Query("INSERT INTO product_registry_by_key "+
				"(registry_id,entry_kind,entry_key,version,payload,tombstone) VALUES ('global','A',?,1,?,true)", key, payload).Exec())
			page, _, _, err := scylla.ProductRegistryListingScanForTest(ctx, first, namespace, 0, backward)
			require.NoError(t, err)
			require.Empty(t, page.Items)
			ready, release := make(chan struct{}, 2), make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})
			type result struct {
				page             *datastore.PageResult[datastore.Product]
				queries, lookups int
				err              error
			}
			results := make(chan result, 2)
			for _, store := range []datastore.Datastore{first, second} {
				var once sync.Once
				go func() {
					page, queries, lookups, err := scylla.ProductRegistryListingScanWithCheckpointReadForTest(
						ctx, store, namespace, 0, backward, func() {
							once.Do(func() {
								ready <- struct{}{}
								<-release
							})
						})
					results <- result{page, queries, lookups, err}
				}()
			}
			for range 2 {
				select {
				case <-ready:
				case <-time.After(20 * time.Second):
					t.Fatal("concurrent readers did not capture the same checkpoint version")
				}
			}
			close(release)
			for range 2 {
				got := <-results
				require.NoError(t, got.err, "healthy concurrent listings must not fail on checkpoint renewal")
				require.Equal(t, page, got.page)
				require.LessOrEqual(t, got.queries, 256)
				require.LessOrEqual(t, got.lookups, 4096)
			}
		})
	}
}

func TestProductMutationQueueVoluntaryReleaseFencesCompetingClaims(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 3
	operation, owner, b, c := newID(), newID(), newID(), newID()
	expiry := time.Now().UTC().Truncate(time.Millisecond).Add(time.Hour)
	applied, err := scylla.InsertProductCoverageIntentForTest(ctx, first, shard, operation)
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard "+
		"SET lease_epoch=4,lease_owner=?,lease_expires_at=? WHERE queue_shard=? AND operation_id=?",
		owner, expiry, shard, operation).Exec())
	old, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first, shard, operation)
	require.NoError(t, err)
	applied, err = scylla.ReleaseProductMutationQueueForTest(ctx, first, old)
	require.NoError(t, err)
	require.True(t, applied)

	released, err := scylla.ProductMutationClaimSnapshotForTest(ctx, second, shard, operation)
	require.NoError(t, err)
	applied, err = scylla.ClaimProductMutationQueueForTest(ctx, second, released, b, 5, expiry)
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = scylla.ClaimProductMutationQueueForTest(ctx, first, released, c, 5, expiry)
	require.NoError(t, err)
	require.False(t, applied)
	applied, err = scylla.ReleaseProductMutationQueueForTest(ctx, first, old)
	require.NoError(t, err)
	require.False(t, applied)
	require.ErrorIs(t, scylla.RecordProductMutationFailureForTest(ctx, first, old), datastore.ErrConflict)
	var epoch int64
	var currentOwner string
	var currentExpiry *time.Time
	require.NoError(t, raw.Query("SELECT lease_epoch,lease_owner,lease_expires_at FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=?", shard, operation).Scan(&epoch, &currentOwner, &currentExpiry))
	require.EqualValues(t, 5, epoch)
	require.Equal(t, b, currentOwner)
	require.NotNil(t, currentExpiry)
}

func TestRejectedProductRecoveryReleasesListingForWinningClaim(t *testing.T) {
	for _, owner := range []string{"loser", "winner"} {
		t.Run(owner, func(t *testing.T) {
			first, raw, open := restartableProductStores(t)
			ctx := t.Context()
			ns := &datastore.Namespace{UID: newID(), Name: "listing-reject-" + newID()}
			require.NoError(t, first.CreateNamespace(ctx, ns))
			namespaceUID := mustProductUUID(t, ns.UID)
			activateProductNamespaceFences(t, raw, namespaceUID)
			product := newProduct(ns.Name, "product-"+newID())
			product.NamespaceUID = ns.UID
			product.Generation = 1
			loser, err := scylla.SeedInterruptedProductDeleteForTest(ctx, first, product)
			require.NoError(t, err)
			winner := newID()
			uid, shard := mustProductUUID(t, product.UID), productNamespaceShardForTest(product.UID)
			require.NoError(t, raw.Query("UPDATE product_name_claims_by_key SET operation_id=? WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
				winner, namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Exec())
			require.NoError(t, raw.Query("UPDATE product_uid_claims_by_uid SET operation_id=? WHERE uid=?", winner, uid).Exec())
			require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET mutation_operation_id='' WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
				namespaceUID, shard, product.CreationTimestamp, uid).Exec())
			require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='',product_worker_lease_owner=null WHERE namespace_uid=? AND shard=?",
				namespaceUID, shard).Exec())
			listingOwner := loser
			if owner == "winner" {
				listingOwner = winner
			}
			require.NoError(t, raw.Query("INSERT INTO products_by_namespace_shard "+
				"(namespace,shard,creation_timestamp,uid,product_claim_generation,product_operation_id,product_lease_epoch,product_lease_owner,product_namespace_uid,product_projection_state) "+
				"VALUES (?,?,?,?,2,?,0,'',?,'LIVE')", ns.Name, shard, product.CreationTimestamp, uid, listingOwner, namespaceUID).Exec())

			claim, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first, shard, loser)
			require.NoError(t, err)
			restore := scylla.FailMutationAfterForTest(first, "reject-product-mutation")
			_, _, err = scylla.ClaimProductMutationForTest(ctx, first, claim)
			restore()
			require.Error(t, err)
			restarted := open()
			claim, err = scylla.ProductMutationClaimSnapshotForTest(ctx, restarted, shard, loser)
			require.NoError(t, err)
			_, claimed, err := scylla.ClaimProductMutationForTest(ctx, restarted, claim)
			require.NoError(t, err)
			require.False(t, claimed)
			_, err = scylla.ProductMutationClaimSnapshotForTest(ctx, restarted, shard, loser)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			require.NoError(t, scylla.PrepareProductListingForTest(ctx, restarted, product, winner, 2))
			var operation, state string
			require.NoError(t, raw.Query("SELECT product_operation_id,product_projection_state FROM products_by_namespace_shard "+
				"WHERE namespace=? AND shard=? AND creation_timestamp=? AND uid=?", ns.Name, shard, product.CreationTimestamp, uid).
				Scan(&operation, &state))
			require.Equal(t, winner, strings.SplitN(operation, "|", 2)[0])
			require.Equal(t, "LIVE", state)
		})
	}
}

func TestRejectedProductListingFencesRealCAS(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	for _, scenario := range []string{"older generation", "two losers"} {
		t.Run(scenario, func(t *testing.T) {
			product := newProduct("listing-"+newID(), "product-"+newID())
			product.NamespaceUID = newID()
			old, loserA, loserB, winner := newID(), newID(), newID(), newID()
			var delayed scylla.ProductListingCASForTest
			var err error
			if scenario == "older generation" {
				require.NoError(t, scylla.PrepareProductListingForTest(ctx, first, product, old, 1))
				delayed, err = scylla.CaptureProductListingCASForTest(ctx, first, product, loserA, 2)
				require.NoError(t, err)
				require.NoError(t, scylla.RejectProductListingForTest(ctx, second, product, loserA, 2))
			} else {
				require.NoError(t, scylla.RejectProductListingForTest(ctx, first, product, loserA, 2))
				delayed, err = scylla.CaptureProductListingCASForTest(ctx, first, product, loserB, 2)
				require.NoError(t, err)
				require.NoError(t, scylla.RejectProductListingForTest(ctx, second, product, loserB, 2))
			}
			applied, err := scylla.ApplyProductListingCASForTest(ctx, first, delayed)
			require.NoError(t, err)
			require.False(t, applied)
			require.ErrorIs(t, scylla.PrepareProductListingForTest(ctx, first, product, loserA, 2), datastore.ErrConflict)
			if scenario == "two losers" {
				require.ErrorIs(t, scylla.PrepareProductListingForTest(ctx, first, product, loserB, 2), datastore.ErrConflict)
			}
			require.NoError(t, scylla.PrepareProductListingForTest(ctx, second, product, winner, 2))
			require.ErrorIs(t, scylla.PrepareProductListingForTest(ctx, first, product, loserA, 2), datastore.ErrConflict)
			if scenario == "two losers" {
				require.ErrorIs(t, scylla.PrepareProductListingForTest(ctx, first, product, loserB, 2), datastore.ErrConflict)
			}
		})
	}
}

func TestProductNameProjectionRecoveryFencesDelayedWrites(t *testing.T) {
	first, restarted, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	product := newProduct("name-fence-"+newID(), "product-"+newID())
	product.NamespaceUID = newID()
	operation, owner := newID(), newID()
	require.NoError(t, scylla.PrepareProductNameForTest(ctx, first, product, operation, 1, 0, ""))
	delayed, err := scylla.CaptureProductNameCASForTest(ctx, first, product)
	require.NoError(t, err)
	require.NoError(t, scylla.PrepareProductNameForTest(ctx, restarted, product, operation, 1, 1, owner))
	applied, err := scylla.ApplyProductNameCASForTest(ctx, first, delayed)
	require.NoError(t, err)
	require.False(t, applied)
	require.ErrorIs(t, scylla.ChangeProductNameForTest(ctx, first, product, operation, 1, 0, "", true), datastore.ErrConflict)
	require.NoError(t, scylla.ChangeProductNameForTest(ctx, restarted, product, operation, 1, 1, owner, true))
	require.NoError(t, scylla.ChangeProductNameForTest(ctx, restarted, product, operation, 1, 1, owner, true))
	require.NoError(t, scylla.ChangeProductNameForTest(ctx, restarted, product, operation, 1, 1, owner, false))
	require.ErrorIs(t, scylla.ChangeProductNameForTest(ctx, first, product, operation, 1, 0, "", true), datastore.ErrConflict)

	loserA, loserB, winner := newID(), newID(), newID()
	require.NoError(t, scylla.RejectProductNameForTest(ctx, first, product, loserA, 2))
	delayed, err = scylla.CaptureProductNameCASForTest(ctx, first, product)
	require.NoError(t, err)
	require.NoError(t, scylla.RejectProductNameForTest(ctx, restarted, product, loserB, 2))
	applied, err = scylla.ApplyProductNameCASForTest(ctx, first, delayed)
	require.NoError(t, err)
	require.False(t, applied)
	require.ErrorIs(t, scylla.PrepareProductNameForTest(ctx, first, product, loserA, 2, 0, ""), datastore.ErrConflict)
	require.ErrorIs(t, scylla.PrepareProductNameForTest(ctx, first, product, loserB, 2, 0, ""), datastore.ErrConflict)
	require.NoError(t, scylla.PrepareProductNameForTest(ctx, restarted, product, winner, 2, 0, ""))
	require.NoError(t, scylla.ChangeProductNameForTest(ctx, restarted, product, winner, 2, 0, "", true))
}

func TestProductUIDProjectionRecoveryFencesDelayedWrites(t *testing.T) {
	first, restarted, _ := newIsolatedTestStores(t)
	ctx := t.Context()
	product := newProduct("uid-fence-"+newID(), "product-"+newID())
	product.NamespaceUID = newID()
	operation, owner := newID(), newID()
	require.NoError(t, scylla.PrepareProductUIDForTest(ctx, first, product, operation, 1, 0, ""))
	delayed, err := scylla.CaptureProductUIDCASForTest(ctx, first, product)
	require.NoError(t, err)
	require.NoError(t, scylla.PrepareProductUIDForTest(ctx, restarted, product, operation, 1, 1, owner))
	applied, err := scylla.ApplyProductUIDCASForTest(ctx, first, delayed)
	require.NoError(t, err)
	require.False(t, applied)
	require.ErrorIs(t, scylla.ChangeProductUIDForTest(ctx, first, product, operation, 1, 0, "", true), datastore.ErrConflict)
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, product, operation, 1, 1, owner, true))
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, product, operation, 1, 1, owner, true))
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, product, operation, 1, 1, owner, false))

	loserA, loserB, winner := newID(), newID(), newID()
	require.NoError(t, scylla.RejectProductUIDForTest(ctx, first, product, loserA, 2))
	delayed, err = scylla.CaptureProductUIDCASForTest(ctx, first, product)
	require.NoError(t, err)
	require.NoError(t, scylla.RejectProductUIDForTest(ctx, restarted, product, loserB, 2))
	applied, err = scylla.ApplyProductUIDCASForTest(ctx, first, delayed)
	require.NoError(t, err)
	require.False(t, applied)
	require.ErrorIs(t, scylla.PrepareProductUIDForTest(ctx, first, product, loserA, 2, 0, ""), datastore.ErrConflict)
	require.ErrorIs(t, scylla.PrepareProductUIDForTest(ctx, first, product, loserB, 2, 0, ""), datastore.ErrConflict)
	require.NoError(t, scylla.PrepareProductUIDForTest(ctx, restarted, product, winner, 2, 0, ""))
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, product, winner, 2, 0, "", true))
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, product, winner, 2, 0, "", false))
	other := *product
	other.Namespace, other.NamespaceUID = "other-"+newID(), newID()
	next := newID()
	require.NoError(t, scylla.PrepareProductUIDForTest(ctx, restarted, &other, next, 3, 0, ""))
	require.ErrorIs(t, scylla.PrepareProductUIDForTest(ctx, first, product, winner, 2, 0, ""), datastore.ErrConflict)
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, &other, next, 3, 0, "", true))
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, &other, next, 3, 0, "", false))
	last := newID()
	require.NoError(t, scylla.PrepareProductUIDForTest(ctx, first, product, last, 4, 0, ""))

	contested := newProduct("contested-"+newID(), "product-"+newID())
	contested.NamespaceUID = newID()
	loser, replacement := newID(), newID()
	require.NoError(t, scylla.PrepareProductUIDForTest(ctx, first, contested, loser, 1, 0, ""))
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, first, contested, loser, 1, 0, "", true))
	stale, err := scylla.CaptureProductUIDCASForTest(ctx, first, contested)
	require.NoError(t, err)
	require.NoError(t, scylla.RejectProductUIDForTest(ctx, restarted, contested, loser, 1))
	contender := *contested
	contender.Namespace, contender.NamespaceUID = "other-"+newID(), newID()
	require.NoError(t, scylla.PrepareProductUIDForTest(ctx, restarted, &contender, replacement, 1, 0, ""))
	applied, err = scylla.ApplyProductUIDCASForTest(ctx, first, stale)
	require.NoError(t, err)
	require.False(t, applied)
	require.NoError(t, scylla.ChangeProductUIDForTest(ctx, restarted, &contender, replacement, 1, 0, "", true))
}

func TestProductMutationFailureReleasesExpiredQueueClaim(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard int8 = 3
	operation, owner := newID(), newID()
	applied, err := scylla.InsertProductCoverageIntentForTest(ctx, first, shard, operation)
	require.NoError(t, err)
	require.True(t, applied)
	expired := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard "+
		"SET lease_epoch=4,lease_owner=?,lease_expires_at=? WHERE queue_shard=? AND operation_id=?",
		owner, expired, shard, operation).Exec())
	snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first, shard, operation)
	require.NoError(t, err)
	require.NoError(t, scylla.RecordProductMutationFailureForTest(ctx, first, snapshot))
	var epoch int64
	var currentOwner string
	var currentExpiry *time.Time
	var attempt int
	require.NoError(t, raw.Query("SELECT lease_epoch,lease_owner,lease_expires_at,attempt FROM "+
		"product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operation).
		Scan(&epoch, &currentOwner, &currentExpiry, &attempt))
	require.EqualValues(t, 4, epoch)
	require.Equal(t, owner, currentOwner)
	require.Nil(t, currentExpiry)
	require.Equal(t, 1, attempt)
}

func TestProductRecoveryAuthorityFenceIsDurableAndRejectsStaleWorkers(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := mustProductUUID(t, newID())
	operation, a, b, c := newID(), newID(), newID(), newID()
	const shard int8 = 3
	require.NoError(t, raw.Query(
		"INSERT INTO products_by_namespace_uid_shard (namespace_uid,shard,namespace_state,fence_generation,"+
			"lifecycle_operation_id,product_worker_operation_id,product_worker_lease_owner,"+
			"product_name_claim_generation,product_uid_claim_generation) VALUES (?,?,'ACTIVE',10,?,?,?,1,1)",
		namespace, shard, operation, operation, a,
	).Exec())
	commitAsA := func() bool {
		applied, err := raw.Query(
			"UPDATE products_by_namespace_uid_shard SET product_worker_operation_id=? WHERE namespace_uid=? AND shard=? "+
				"IF namespace_state='ACTIVE' AND fence_generation=10 AND lifecycle_operation_id=? AND product_worker_lease_owner=?",
			operation, namespace, shard, operation, a,
		).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		require.NoError(t, err)
		return applied
	}
	// B has claimed the queue but pauses before fencing this partition.
	require.True(t, commitAsA())
	generation, err := scylla.FenceProductRecoveryAuthorityForTest(ctx, second, namespace, shard, operation, b, a, 10, &a)
	require.NoError(t, err)
	require.EqualValues(t, 11, generation)
	require.False(t, commitAsA())
	var owner string
	var ttl *int
	require.NoError(t, raw.Query("SELECT product_worker_lease_owner,TTL(product_worker_lease_owner) "+
		"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1", namespace, shard).
		Scan(&owner, &ttl))
	require.Equal(t, b, owner)
	require.Nil(t, ttl, "the owner fence must not expire")
	require.NoError(t, scylla.VerifyProductRecoveryAuthorityForTest(ctx, second, namespace, shard, operation, b, generation))
	require.NoError(t, raw.Query("SELECT TTL(product_worker_lease_owner) FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? LIMIT 1", namespace, shard).Scan(&ttl))
	require.Nil(t, ttl, "verification must not install a TTL")
	_, err = scylla.FenceProductRecoveryAuthorityForTest(ctx, first, namespace, shard, operation, c, b, 10, &a)
	require.ErrorIs(t, err, datastore.ErrConflict)
	next, err := scylla.FenceProductRecoveryAuthorityForTest(ctx, first, namespace, shard, operation, c, b, generation, &b)
	require.NoError(t, err)
	require.EqualValues(t, 12, next)
	require.ErrorIs(t, scylla.VerifyProductRecoveryAuthorityForTest(ctx, second, namespace, shard, operation, b, generation),
		datastore.ErrConflict)
}

func TestProductCreateRejectsMalformedExistingUIDClaim(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "invalid-claim-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, raw.Query("INSERT INTO product_uid_claims_by_uid (uid) VALUES (?)",
		mustProductUUID(t, product.UID)).Exec())

	require.ErrorIs(t, first.CreateProduct(ctx, product), datastore.ErrRepairRequired)
	var generation *int64
	require.NoError(t, raw.Query("SELECT generation FROM product_uid_claims_by_uid WHERE uid=?",
		mustProductUUID(t, product.UID)).Scan(&generation))
	require.Nil(t, generation, "an incomplete existing claim must not be overwritten")
}

func TestProductMutationRecoveryProgressesAcrossBusyShards(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	future := time.Now().UTC().Add(10 * time.Minute)
	for shard := 0; shard < 2; shard++ {
		for i := 0; i < 2; i++ {
			operation := newID()
			require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard "+
				"(queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
				"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,"+
				"phase,attempt,next_attempt_at,lease_epoch,last_error_class,intent_payload) "+
				"VALUES (?,?,?,0,?,?,'update','1','2',1,1,'PREPARED',0,?,0,'','{}')",
				shard, operation, mustProductUUID(t, newID()), mustProductUUID(t, newID()), time.Now().UTC(), future).Exec())
		}
	}
	for _, store := range []datastore.Datastore{first, second} {
		processed, err := store.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 1)
		require.NoError(t, err)
		require.Equal(t, 1, processed)
	}
	var cursor string
	require.NoError(t, raw.Query("SELECT cursor_operation_id FROM product_mutation_recovery_cursors_by_shard WHERE queue_shard=1").Scan(&cursor))
	require.NotEmpty(t, cursor, "a continuously busy earlier shard must not starve other shards")
}

func TestProductMutationRecoveryExcludesDirtyRecords(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	const shard = 3
	namespaceUID, operationID, owner := newID(), newID(), newID()
	marker := "!namespace/" + namespaceUID + "/" + operationID
	require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard "+
		"(queue_shard,operation_id,namespace_uid,product_shard,authority_fence_generation,operation,phase,lease_epoch,lease_owner) "+
		"VALUES (?,?,?,?,?,'namespace-lifecycle','PREPARED',?,?)",
		shard, marker, mustProductUUID(t, namespaceUID), shard, 1, 1, owner).Exec())
	require.NoError(t, raw.Query("INSERT INTO namespace_retirement_closures_by_operation "+
		"(namespace_uid,operation_id) VALUES (?,?)", mustProductUUID(t, namespaceUID), operationID).Exec())
	pending := newID()
	require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard "+
		"(queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
		"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,"+
		"phase,attempt,next_attempt_at,lease_epoch,last_error_class,intent_payload) "+
		"VALUES (?,?,?,?,?,?,'update','1','2',1,1,'PREPARED',0,?,0,'','{}')",
		shard, pending, mustProductUUID(t, newID()), shard, mustProductUUID(t, newID()),
		time.Now().UTC(), time.Now().UTC().Add(time.Hour)).Exec())
	const dirty = "~drift/record"
	require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard "+
		"(queue_shard,operation_id,intent_payload) VALUES (?,?,?)", shard, dirty, "{}").Exec())

	processed, err := first.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Equal(t, 2, processed, "the blocker and deferred UUID intent must both remain discoverable")
	var found string
	err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, marker).Scan(&found)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, pending).Scan(&found))
	require.Equal(t, pending, found)
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, dirty).Scan(&found))
	require.Equal(t, dirty, found)
}

func TestProductMutationRecoveryBoundsDiscoveryAndDefersRetries(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	recoverer := first.(productMutationIntentRecoverer)
	for _, invalid := range []int{-1, 0, 257} {
		processed, err := recoverer.RecoverProductMutationIntents(ctx, invalid)
		require.Zero(t, processed)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	operations := []string{
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
		"00000000-0000-4000-8000-000000000003",
		"00000000-0000-4000-8000-000000000004",
		"00000000-0000-4000-8000-000000000005",
		"00000000-0000-4000-8000-000000000006",
	}
	future := time.Now().UTC().Add(10 * time.Minute)
	for _, operation := range operations {
		require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard "+
			"(queue_shard,operation_id,namespace_uid,product_shard,product_uid,creation_timestamp,operation,"+
			"expected_resource_version,target_resource_version,name_claim_generation,uid_claim_generation,"+
			"phase,attempt,next_attempt_at,lease_epoch,last_error_class,intent_payload) "+
			"VALUES (0,?,?,0,?,?,'update','1','2',1,1,'PREPARED',0,?,0,'','{}')",
			operation, mustProductUUID(t, newID()), mustProductUUID(t, newID()), time.Now().UTC(), future).Exec())
	}
	processed, err := recoverer.RecoverProductMutationIntents(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, 2, processed)
	var cursor string
	require.NoError(t, raw.Query("SELECT cursor_operation_id FROM product_mutation_recovery_cursors_by_shard WHERE queue_shard=0").Scan(&cursor))
	require.Equal(t, operations[1], cursor)
	processed, err = recoverer.RecoverProductMutationIntents(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, 4, processed, "a shard turn must not exceed its four-row page")
	require.NoError(t, raw.Query("SELECT cursor_operation_id FROM product_mutation_recovery_cursors_by_shard WHERE queue_shard=0").Scan(&cursor))
	require.Equal(t, operations[5], cursor)
	processed, err = recoverer.RecoverProductMutationIntents(ctx, 10)
	require.NoError(t, err)
	require.Zero(t, processed)
	require.NoError(t, raw.Query("SELECT cursor_operation_id FROM product_mutation_recovery_cursors_by_shard WHERE queue_shard=0").Scan(&cursor))
	require.Empty(t, cursor, "a completed scan must wrap for later retries")
	for _, operation := range operations {
		var attempt int
		require.NoError(t, raw.Query("SELECT attempt FROM product_mutation_intents_by_shard WHERE queue_shard=0 AND operation_id=?", operation).Scan(&attempt))
		require.Zero(t, attempt, "future retries must not be executed")
	}
}

func requireProductProjectionRetirementSentinel(t *testing.T, raw *gocql.Session, product *datastore.Product) {
	t.Helper()
	var retired bool
	var source, body, spec *string
	err := raw.Query("SELECT translation_retired,translation_source_identity,body,spec FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&retired, &source, &body, &spec)
	require.NoError(t, err)
	require.True(t, retired)
	require.Nil(t, source)
	require.Nil(t, body)
	require.Nil(t, spec)
	var retiredUID bool
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?",
		mustProductUUID(t, product.UID)).Scan(&retiredUID))
	require.True(t, retiredUID)
}

func TestProductMutationRecoveryRollsForwardSplitUpdateAcrossInstances(t *testing.T) {
	first, second, raw := newCoordinatedAlphaTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "mutation-recovery-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))
	ensureCertifiedProductCoverage(t, first, second)

	journal := first.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	lease, acquired, err := journal.AcquireLease(ctx, "product-mutation-recovery", time.Now().UTC(), 30*time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, journal.ReleaseLease(context.Background(), lease)) })
	materializer := watchjournal.NewMaterializer(journal, watchjournal.MaterializerConfig{EventTTL: 7 * 24 * time.Hour})
	runCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		errCh <- first.(catalogCDCTestRunner).RunCatalogCDC(
			runCtx, "Product", materializer, lease, 14*24*time.Hour, 500*time.Millisecond,
			func() {
				select {
				case <-ready:
				default:
					close(ready)
				}
			},
		)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(5 * time.Second):
			t.Error("Product CDC reader did not stop")
		}
	})
	select {
	case <-ready:
	case runErr := <-errCh:
		require.NoError(t, runErr)
	case <-time.After(15 * time.Second):
		t.Fatal("Product CDC reader did not become ready")
	}

	bounds, err := journal.Bounds(ctx)
	require.NoError(t, err)
	cursor := datastore.ResourceWatchCursor{Epoch: bounds.Epoch, Sequence: bounds.HighWater}
	updated := *product
	updated.ResourceVersion = "2"
	updated.Generation = 2
	updated.Body = `{"source":"durable-product-mutation"}`
	restore := scylla.FailMutationBeforeForTest(first, "project-product-legacy")
	err = first.UpdateProduct(ctx, &updated, product.ResourceVersion)
	restore()
	require.Error(t, err, "the injected stop must occur after authority commit and before legacy projection")

	var legacyVersion string
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&legacyVersion))
	require.Equal(t, "1", legacyVersion)
	_, err = first.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"point reads must not expose the stale UID-sharded authority while an update intent is pending")
	_, err = first.ListProducts(ctx, namespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: namespace.UID,
	})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"listings must not expose stale Product state while an update intent is pending")

	recoverer, ok := second.(productMutationIntentRecoverer)
	require.True(t, ok, "Scylla must expose bounded durable Product intent recovery")
	pending, err := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, pending)
	got, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "2", got.ResourceVersion)
	require.Equal(t, updated.Body, got.Body)
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&legacyVersion))
	require.Equal(t, "2", legacyVersion)
	ensureCertifiedProductCoverage(t, first, second)
	page, err := first.ListProducts(ctx, namespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: namespace.UID,
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, "2", page.Items[0].ResourceVersion)
	require.Equal(t, updated.Body, page.Items[0].Body)

	eventDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(eventDeadline) {
		events, readErr := journal.ReadAfter(ctx, cursor, 256)
		require.NoError(t, readErr)
		for _, event := range events {
			cursor.Sequence = event.Sequence
			if event.Kind != "Product" || event.Name != product.Name || event.Type != datastore.ResourceWatchModified {
				continue
			}
			var observed datastore.Product
			require.NoError(t, json.Unmarshal(event.Payload, &observed))
			require.Equal(t, "2", observed.ResourceVersion)
			require.Equal(t, updated.Body, observed.Body)
			return
		}
		select {
		case runErr := <-errCh:
			require.NoError(t, runErr)
		case <-time.After(100 * time.Millisecond):
		}
	}
	t.Fatal("the recovered authoritative Product update was not published through CDC")
}

func TestProductMutationRecoveryRollsForwardSplitStatusUpdateAcrossInstances(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "status-recovery-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion = "1"
	product.Generation = 1
	require.NoError(t, first.CreateProduct(ctx, product))

	restore := scylla.FailMutationBeforeForTest(first, "project-product-legacy")
	observedGeneration := int64(1)
	_, err := first.UpdateProductStatus(ctx, namespace.Name, product.Name, datastore.ProductStatusPatch{
		ResourceVersion:    product.ResourceVersion,
		ObservedGeneration: &observedGeneration,
	})
	restore()
	require.Error(t, err, "the injected stop must occur after authority status commit and before legacy projection")
	var legacyVersion string
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&legacyVersion))
	require.Equal(t, "1", legacyVersion)
	_, err = first.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady,
		"point reads must not expose stale status while a mutation intent is pending")

	recoverer, ok := second.(productMutationIntentRecoverer)
	require.True(t, ok, "Scylla must expose bounded durable Product intent recovery")
	pending, err := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, pending)

	got, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "2", got.ResourceVersion)
	require.NoError(t, raw.Query(
		"SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&legacyVersion))
	require.Equal(t, "2", legacyVersion)
	var status struct {
		ObservedGeneration int64 `json:"observedGeneration"`
	}
	require.NoError(t, json.Unmarshal(got.Status, &status))
	require.Equal(t, observedGeneration, status.ObservedGeneration)
}

func TestProductMutationRecoveryReconstructsMissingLegacyProjection(t *testing.T) {
	for _, scenario := range []struct {
		name, operation, race string
	}{
		{name: "update", operation: "update"},
		{name: "status", operation: "status"},
		{name: "newer-winner", operation: "update", race: "newer"},
		{name: "retired-winner", operation: "update", race: "retired"},
		{name: "retired-uid", operation: "update", race: "retired-uid"},
		{name: "foreign-uid", operation: "update", race: "foreign-uid"},
		{name: "incomplete-uid", operation: "update", race: "incomplete-uid"},
		{name: "live-uid", operation: "update", race: "live-uid"},
		{name: "ambiguous-ack-restart", operation: "update", race: "ack"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			first, raw, open := restartableProductStores(t)
			second := open()
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "missing-product-projection-" + newID()}
			require.NoError(t, first.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			product := newProduct(namespace.Name, "product-"+newID())
			product.ResourceVersion, product.Generation = "1", 1
			require.NoError(t, first.CreateProduct(ctx, product))

			restore := scylla.FailMutationBeforeForTest(first, "project-product-legacy")
			if scenario.operation == "update" {
				updated := *product
				updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"accepted":"update"}`
				require.Error(t, first.UpdateProduct(ctx, &updated, "1"))
			} else {
				observedGeneration := int64(1)
				_, err := first.UpdateProductStatus(ctx, namespace.Name, product.Name, datastore.ProductStatusPatch{
					ResourceVersion: "1", ObservedGeneration: &observedGeneration,
				})
				require.Error(t, err)
			}
			restore()
			uid := mustProductUUID(t, product.UID)
			var version string
			require.NoError(t, raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard WHERE namespace_uid=? "+
				"AND shard=? AND creation_timestamp=? AND uid=?", mustProductUUID(t, namespace.UID),
				productNamespaceShardForTest(product.UID), product.CreationTimestamp, uid).Scan(&version))
			require.Equal(t, "2", version)
			require.NoError(t, raw.Query("DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
				namespace.Name, product.CreationTimestamp, uid).Exec())
			if scenario.race == "retired-uid" {
				require.NoError(t, raw.Query("INSERT INTO translation_target_tombstones_by_uid "+
					"(kind,uid,retired,namespace,creation_timestamp) VALUES ('Product',?,true,?,?)",
					uid, namespace.Name, product.CreationTimestamp).Exec())
			}
			if scenario.race == "foreign-uid" || scenario.race == "incomplete-uid" || scenario.race == "live-uid" {
				tombstoneNamespace := namespace.Name
				if scenario.race == "foreign-uid" {
					tombstoneNamespace = "foreign-" + newID()
				}
				if scenario.race == "incomplete-uid" {
					require.NoError(t, raw.Query("INSERT INTO translation_target_tombstones_by_uid "+
						"(kind,uid,namespace,creation_timestamp) VALUES ('Product',?,?,?)",
						uid, tombstoneNamespace, product.CreationTimestamp).Exec())
				} else {
					require.NoError(t, raw.Query("INSERT INTO translation_target_tombstones_by_uid "+
						"(kind,uid,retired,namespace,creation_timestamp) VALUES ('Product',?,false,?,?)",
						uid, tombstoneNamespace, product.CreationTimestamp).Exec())
				}
			}
			if scenario.race == "newer" || scenario.race == "retired" {
				restoreRace := scylla.RunMutationBeforeForTest(second, "reconstruct-product-legacy", func() {
					require.NoError(t, raw.Query("INSERT INTO products_by_key "+
						"(namespace,creation_timestamp,uid,resource_version,body,translation_retired) VALUES (?,?,?,?,?,?)",
						namespace.Name, product.CreationTimestamp, uid, "3", "competing", scenario.race == "retired").Exec())
				})
				defer restoreRace()
			}
			restoreAck := func() {}
			if scenario.race == "ack" {
				restoreAck = scylla.FailMutationAfterForTest(second, "reconstruct-product-legacy")
			}
			_, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			restoreAck()
			if scenario.race == "retired-uid" || scenario.race == "foreign-uid" || scenario.race == "incomplete-uid" {
				require.Error(t, err)
				err = raw.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
					namespace.Name, product.CreationTimestamp, uid).Scan(&version)
				require.ErrorIs(t, err, gocql.ErrNotFound)
				return
			}
			if scenario.race == "newer" || scenario.race == "retired" {
				require.Error(t, err)
				var body string
				var retired bool
				require.NoError(t, raw.Query("SELECT resource_version,body,translation_retired FROM products_by_key "+
					"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name, product.CreationTimestamp, uid).
					Scan(&version, &body, &retired))
				require.Equal(t, "3", version)
				require.Equal(t, "competing", body)
				require.Equal(t, scenario.race == "retired", retired)
				return
			}
			if scenario.race == "ack" {
				require.Error(t, err)
				require.NoError(t, raw.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
					namespace.Name, product.CreationTimestamp, uid).Scan(&version))
				require.Equal(t, "2", version)
				require.NoError(t, second.Close())
				var nextAttempt time.Time
				require.NoError(t, raw.Query("SELECT next_attempt_at FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''",
					productNamespaceShardForTest(product.UID)).Scan(&nextAttempt))
				if delay := time.Until(nextAttempt); delay > 0 {
					time.Sleep(delay + 50*time.Millisecond)
				}
				second = open()
				for range 6 {
					_, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
					if err != nil {
						break
					}
				}
			}
			require.NoError(t, err)
			got, err := second.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, "2", got.ResourceVersion)
			if scenario.operation == "update" {
				require.Equal(t, `{"accepted":"update"}`, got.Body)
			}
			require.NoError(t, raw.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
				namespace.Name, product.CreationTimestamp, uid).Scan(&version))
			require.Equal(t, "2", version)
		})
	}
}

func TestProductMutationRecoveryFencesDelayedInitialAuthorityAcquisition(t *testing.T) {
	for _, operation := range []string{"create", "update", "status", "delete"} {
		t.Run(operation, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			recovery := open()
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "late-product-grant-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			product := newProduct(namespace.Name, "product-"+newID())
			product.ResourceVersion, product.Generation = "1", 1
			if operation != "create" {
				require.NoError(t, writer.CreateProduct(ctx, product))
			}
			started, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(resume) }) }
			restore := scylla.RunMutationBeforeForTest(writer, "reserve-product-authority", func() {
				close(started)
				<-resume
			})
			t.Cleanup(restore)
			t.Cleanup(release)
			done := make(chan error, 1)
			go func() {
				switch operation {
				case "create":
					done <- writer.CreateProduct(ctx, product)
				case "update":
					updated := *product
					updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"late":true}`
					done <- writer.UpdateProduct(ctx, &updated, "1")
				case "status":
					observed := int64(1)
					_, err := writer.UpdateProductStatus(ctx, namespace.Name, product.Name, datastore.ProductStatusPatch{
						ResourceVersion: "1", ObservedGeneration: &observed,
					})
					done <- err
				case "delete":
					done <- writer.DeleteProduct(ctx, product.UID)
				}
			}()
			select {
			case <-started:
			case <-time.After(30 * time.Second):
				t.Fatal("writer did not reach initial authority reservation")
			}
			processed, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.Positive(t, processed)
			release()
			select {
			case err := <-done:
				require.Error(t, err, "recovered writer must not acquire a fresh authority generation")
			case <-time.After(30 * time.Second):
				t.Fatal("delayed writer did not return")
			}
			current, err := recovery.GetProduct(ctx, product.UID)
			if operation == "create" {
				require.ErrorIs(t, err, datastore.ErrNotFound)
			} else {
				require.NoError(t, err)
				require.Equal(t, "1", current.ResourceVersion)
				require.Equal(t, product.Body, current.Body)
			}
		})
	}
}

func TestProductMutationRecoveryFencesDelayedInitialClaimAcquisition(t *testing.T) {
	for _, operation := range []string{"create", "update"} {
		for _, action := range []string{"acquire-product-name-claim", "acquire-product-uid-claim"} {
			t.Run(operation+"/"+action, func(t *testing.T) {
				writer, raw, open := restartableProductStores(t)
				recovery := open()
				ctx := t.Context()
				namespace := &datastore.Namespace{UID: newID(), Name: "late-product-claim-" + newID()}
				require.NoError(t, writer.CreateNamespace(ctx, namespace))
				activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
				activateProductRegistryForCreateRace(t, raw)
				product := newProduct(namespace.Name, "product-"+newID())
				product.NamespaceUID, product.ResourceVersion, product.Generation = namespace.UID, "1", 1
				require.ErrorIs(t, writer.CreateProduct(ctx, product), datastore.ErrProjectionNotReady)
				id, err := scylla.SeedProductClaimAcquisitionForTest(ctx, writer, product, operation)
				require.NoError(t, err)
				shard := productNamespaceShardForTest(product.UID)
				started, resume := make(chan struct{}), make(chan struct{})
				var once sync.Once
				release := func() { once.Do(func() { close(resume) }) }
				restore := scylla.RunMutationBeforeForTest(writer, action, func() {
					close(started)
					<-resume
				})
				t.Cleanup(restore)
				t.Cleanup(release)
				done := make(chan error, 1)
				go func() {
					done <- scylla.AcquireProductIntentClaimsForTest(ctx, writer, shard, id)
				}()
				select {
				case <-started:
				case <-time.After(30 * time.Second):
					t.Fatal("writer did not reach initial claim reservation")
				}
				processed, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
				require.NoError(t, err)
				require.Positive(t, processed)
				var pending string
				err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, id).
					Consistency(gocql.Serial).Scan(&pending)
				require.ErrorIs(t, err, gocql.ErrNotFound, "recovery must retire the intent before the delayed CAS resumes")
				release()
				select {
				case err := <-done:
					require.ErrorIs(t, err, datastore.ErrConflict, "recovered writer must not acquire its stale claim")
				case <-time.After(30 * time.Second):
					t.Fatal("delayed writer did not return")
				}
				wantState := "LIVE"
				if operation == "create" {
					wantState = "RELEASED"
				}
				var nameState, uidState, nameOperation, uidOperation string
				var nameGeneration, uidGeneration int64
				require.NoError(t, raw.Query("SELECT state,operation_id,generation FROM product_name_claims_by_key WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
					mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.Name), product.Name).
					Consistency(gocql.Serial).Scan(&nameState, &nameOperation, &nameGeneration))
				require.NoError(t, raw.Query("SELECT state,operation_id,generation FROM product_uid_claims_by_uid WHERE uid=?", mustProductUUID(t, product.UID)).
					Consistency(gocql.Serial).Scan(&uidState, &uidOperation, &uidGeneration))
				require.Equal(t, wantState, nameState)
				require.Equal(t, wantState, uidState)
				require.Equal(t, id, nameOperation)
				require.Equal(t, id, uidOperation)
				require.Equal(t, nameGeneration, uidGeneration)
				require.Positive(t, nameGeneration)
			})
		}
	}
}

func TestProductRecoveryQueueLeasePreventsConcurrentIntentCleanup(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	recovery := open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "claim-cleanup-race-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	writerStarted, writerResume := make(chan struct{}), make(chan struct{})
	recoveryStarted, recoveryResume := make(chan struct{}), make(chan struct{})
	var writerOnce, recoveryOnce sync.Once
	releaseWriter := func() { writerOnce.Do(func() { close(writerResume) }) }
	releaseRecovery := func() { recoveryOnce.Do(func() { close(recoveryResume) }) }
	restoreWriter := scylla.RunMutationBeforeForTest(writer, "acquire-product-name-claim", func() {
		close(writerStarted)
		<-writerResume
	})
	expireErr := make(chan error, 1)
	restoreExpiry := scylla.RunMutationAfterForTest(recovery, "reject-product-mutation", func() {
		expireErr <- raw.Query("UPDATE products_by_namespace_uid_shard SET product_worker_lease_owner=null "+
			"WHERE namespace_uid=? AND shard=?", mustProductUUID(t, namespace.UID),
			productNamespaceShardForTest(product.UID)).Exec()
	})
	restoreRecovery := scylla.RunMutationBeforeForTest(recovery, "claim-product-recovery-queue", func() {
		close(recoveryStarted)
		<-recoveryResume
	})
	t.Cleanup(restoreWriter)
	t.Cleanup(restoreExpiry)
	t.Cleanup(restoreRecovery)
	t.Cleanup(releaseWriter)
	t.Cleanup(releaseRecovery)
	writerDone := make(chan error, 1)
	go func() { writerDone <- writer.CreateProduct(ctx, product) }()
	select {
	case <-writerStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach claim acquisition")
	}
	recoveryDone := make(chan error, 1)
	go func() {
		_, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		recoveryDone <- err
	}()
	select {
	case <-recoveryStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not lease the intent")
	}
	winnerUID, winnerOperation := newID(), newID()
	require.NoError(t, raw.Query("INSERT INTO product_name_claims_by_key "+
		"(namespace_uid,claim_shard,normalized_name,owner_uid,creation_timestamp,generation,operation_id,state) "+
		"VALUES (?,?,?,?,?,1,?,'CLAIMED')", mustProductUUID(t, namespace.UID),
		productNamespaceShardForTest(product.Name), product.Name, mustProductUUID(t, winnerUID),
		product.CreationTimestamp, winnerOperation).Exec())
	releaseWriter()
	select {
	case err := <-writerDone:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not finish")
	}
	var operationID string
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id > ''", productNamespaceShardForTest(product.UID)).Scan(&operationID))
	require.NotEmpty(t, operationID)
	releaseRecovery()
	select {
	case err := <-recoveryDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not finish")
	}
	require.NoError(t, <-expireErr)
	err := raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=?", productNamespaceShardForTest(product.UID), operationID).Scan(&operationID)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	var shardOwner string
	require.NoError(t, raw.Query("SELECT lifecycle_operation_id FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? LIMIT 1", mustProductUUID(t, namespace.UID),
		productNamespaceShardForTest(product.UID)).Scan(&shardOwner))
	require.Empty(t, shardOwner, "an expired worker lease must not strand the shard")
	var actualOwner gocql.UUID
	var actualOperation, state string
	require.NoError(t, raw.Query("SELECT owner_uid,operation_id,state FROM product_name_claims_by_key "+
		"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.Name), product.Name).
		Scan(&actualOwner, &actualOperation, &state))
	require.Equal(t, mustProductUUID(t, winnerUID), actualOwner)
	require.Equal(t, winnerOperation, actualOperation)
	require.Equal(t, "CLAIMED", state)
	require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?",
		mustProductUUID(t, product.UID)).Scan(&state))
	require.Equal(t, "RELEASED", state)
}

func TestProductRecoveryTakeoverFencesDelayedAuthorityGrant(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	first, second := open(), open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "late-recovery-grant-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	writerStarted, writerResume := make(chan struct{}), make(chan struct{})
	recoveryStarted, recoveryResume := make(chan struct{}), make(chan struct{})
	var writerOnce, recoveryOnce sync.Once
	releaseWriter := func() { writerOnce.Do(func() { close(writerResume) }) }
	releaseRecovery := func() { recoveryOnce.Do(func() { close(recoveryResume) }) }
	restoreWriter := scylla.RunMutationBeforeForTest(writer, "acquire-product-name-claim", func() {
		close(writerStarted)
		<-writerResume
	})
	restoreRecovery := scylla.RunMutationBeforeForTest(first, "claim-product-recovery-queue", func() {
		close(recoveryStarted)
		<-recoveryResume
	})
	t.Cleanup(restoreWriter)
	t.Cleanup(restoreRecovery)
	t.Cleanup(releaseWriter)
	t.Cleanup(releaseRecovery)
	writerDone := make(chan error, 1)
	go func() { writerDone <- writer.CreateProduct(ctx, product) }()
	select {
	case <-writerStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach initial claim acquisition")
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := first.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		firstDone <- err
	}()
	select {
	case <-recoveryStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("first recovery did not acquire its queue lease")
	}
	shard := productNamespaceShardForTest(product.UID)
	var operationID, owner string
	var epoch int64
	require.NoError(t, raw.Query("SELECT operation_id,lease_epoch,lease_owner FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID, &epoch, &owner))
	applied, err := raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=? "+
		"WHERE queue_shard=? AND operation_id=? IF lease_epoch=? AND lease_owner=?",
		time.Now().UTC().Add(-time.Second), shard, operationID, epoch, owner).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)
	var processed int
	for attempt := 0; attempt < 2 && processed == 0; attempt++ {
		processed, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
	}
	require.Positive(t, processed)
	var fencedGeneration int64
	require.NoError(t, raw.Query("SELECT fence_generation FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? LIMIT 1", mustProductUUID(t, namespace.UID), shard).Scan(&fencedGeneration))
	releaseRecovery()
	select {
	case err := <-firstDone:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("delayed recovery did not return")
	}
	var generationAfter int64
	require.NoError(t, raw.Query("SELECT fence_generation FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? LIMIT 1", mustProductUUID(t, namespace.UID), shard).Scan(&generationAfter))
	require.Equal(t, fencedGeneration, generationAfter, "stale recovery must not acquire the authority fence")
	releaseWriter()
	select {
	case err := <-writerDone:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("delayed writer did not return")
	}
	replacement := newProduct(namespace.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation = "1", 1
	require.NoError(t, second.CreateProduct(ctx, replacement))
}

func TestProductRecoveryResumesRejectedUIDClaimAfterInterruption(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	first, second := open(), open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "rejected-product-uid-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restoreWriter := scylla.RunMutationBeforeForTest(writer, "acquire-product-uid-claim", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restoreWriter)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() { done <- writer.CreateProduct(ctx, product) }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach UID claim acquisition")
	}
	winnerOperation, winnerName := newID(), "winner-"+newID()
	require.NoError(t, raw.Query("INSERT INTO product_uid_claims_by_uid "+
		"(uid,namespace_uid,name,creation_timestamp,generation,operation_id,state) "+
		"VALUES (?,?,?,?,1,?,'CLAIMED')", mustProductUUID(t, product.UID),
		mustProductUUID(t, namespace.UID), winnerName, product.CreationTimestamp, winnerOperation).Exec())
	beforeRecovery := time.Now().UTC()
	restoreFailure := scylla.FailMutationAfterForTest(first, "reject-product-mutation")
	_, err := first.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	restoreFailure()
	require.Error(t, err)
	var operationID, phase string
	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, raw.Query("SELECT operation_id,phase FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID, &phase))
	require.Equal(t, "REJECTED", phase)
	var attempt int
	var nextAttempt time.Time
	require.NoError(t, raw.Query("SELECT attempt,next_attempt_at FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=?", shard, operationID).Scan(&attempt, &nextAttempt))
	require.Equal(t, 1, attempt)
	require.True(t, nextAttempt.After(beforeRecovery), "interrupted recovery must back off")
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? "+
		"WHERE queue_shard=? AND operation_id=?", time.Now().UTC().Add(-time.Second), shard, operationID).Exec())
	var processed int
	for attempt := 0; attempt < 2 && processed == 0; attempt++ {
		processed, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
	}
	require.Positive(t, processed)
	release()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("delayed writer did not return")
	}
	err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=?", shard, operationID).Scan(&phase)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	var actualName, actualOperation, state string
	require.NoError(t, raw.Query("SELECT name,operation_id,state FROM product_uid_claims_by_uid WHERE uid=?",
		mustProductUUID(t, product.UID)).Scan(&actualName, &actualOperation, &state))
	require.Equal(t, winnerName, actualName)
	require.Equal(t, winnerOperation, actualOperation)
	require.Equal(t, "CLAIMED", state)
	replacement := newProduct(namespace.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation = "1", 1
	require.NoError(t, second.CreateProduct(ctx, replacement))
}

func TestProductRecoveryCleansRejectedClaimWhileAuthorityHeldByAnotherOperation(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	first, second := open(), open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "rejected-busy-authority-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	namespaceUID := mustProductUUID(t, namespace.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "acquire-product-uid-claim", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() { done <- writer.CreateProduct(ctx, product) }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach UID claim acquisition")
	}
	winnerOperation, winnerName := newID(), "winner-"+newID()
	require.NoError(t, raw.Query("INSERT INTO product_uid_claims_by_uid "+
		"(uid,namespace_uid,name,creation_timestamp,generation,operation_id,state) "+
		"VALUES (?,?,?,?,1,?,'CLAIMED')", mustProductUUID(t, product.UID),
		namespaceUID, winnerName, product.CreationTimestamp, winnerOperation).Exec())
	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id=? "+
		"WHERE namespace_uid=? AND shard=?", winnerOperation, namespaceUID, shard).Exec())
	restoreFailure := scylla.FailMutationAfterForTest(first, "reject-product-mutation")
	_, err := first.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	restoreFailure()
	require.Error(t, err)
	var operationID, phase string
	require.NoError(t, raw.Query("SELECT operation_id,phase FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID, &phase))
	require.Equal(t, "REJECTED", phase)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? "+
		"WHERE queue_shard=? AND operation_id=?", time.Now().UTC().Add(-time.Second), shard, operationID).Exec())
	var processed int
	for attempt := 0; attempt < 2 && processed == 0; attempt++ {
		processed, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
	}
	require.Positive(t, processed)
	err = raw.Query("SELECT phase FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=?", shard, operationID).Scan(&phase)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	var holder string
	require.NoError(t, raw.Query("SELECT lifecycle_operation_id FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? LIMIT 1", namespaceUID, shard).Scan(&holder))
	require.Equal(t, winnerOperation, holder)
	release()
	require.Error(t, <-done)
	require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET lifecycle_operation_id='' "+
		"WHERE namespace_uid=? AND shard=?", namespaceUID, shard).Exec())
	replacement := newProduct(namespace.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation = "1", 1
	require.NoError(t, second.CreateProduct(ctx, replacement))
}

func TestProductRecoveryDoesNotRejectIntentOverAcceptedAuthority(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	recovery := open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "conflicting-product-authority-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	namespaceUID := mustProductUUID(t, namespace.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "acquire-product-name-claim", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		next := *product
		next.ResourceVersion, next.Generation = "2", 2
		done <- writer.UpdateProduct(ctx, &next, "1")
	}()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach initial claim acquisition")
	}
	winnerOperation := newID()
	require.NoError(t, raw.Query("UPDATE product_name_claims_by_key SET generation=2,operation_id=?,state='LIVE' "+
		"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		winnerOperation, namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Exec())
	require.NoError(t, raw.Query("UPDATE product_uid_claims_by_uid SET generation=2,operation_id=?,state='LIVE' WHERE uid=?",
		winnerOperation, mustProductUUID(t, product.UID)).Exec())
	require.NoError(t, raw.Query("UPDATE products_by_namespace_uid_shard SET resource_version='2',body=? "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		`{"winner":true}`, namespaceUID, productNamespaceShardForTest(product.UID),
		product.CreationTimestamp, mustProductUUID(t, product.UID)).Exec())
	_, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Error(t, err, "an accepted or ambiguous authority must remain a conflict")
	var operationID, phase string
	require.NoError(t, raw.Query("SELECT operation_id,phase FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id > ''", productNamespaceShardForTest(product.UID)).Scan(&operationID, &phase))
	require.Equal(t, "PREPARED", phase)
	release()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("delayed writer did not return")
	}
	var version, body string
	require.NoError(t, raw.Query("SELECT resource_version,body FROM products_by_namespace_uid_shard "+
		"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		namespaceUID, productNamespaceShardForTest(product.UID), product.CreationTimestamp,
		mustProductUUID(t, product.UID)).Scan(&version, &body))
	require.Equal(t, "2", version)
	require.Equal(t, `{"winner":true}`, body)
}

func TestProductRecoveryRejectsConflictingParentIntentBeforeReservation(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	recovery := open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "conflicting-parent-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	namespaceUID := mustProductUUID(t, namespace.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	require.NoError(t, writer.CreateProduct(ctx, product))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, writer, nil, head))
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "acquire-product-name-claim", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		_, err := scylla.UpdateProductParentStatusWithIntentForTest(ctx, writer, namespace.Name, product.Name,
			datastore.ProductStatusPatch{ResourceVersion: "1"})
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("parent writer did not reach initial claim acquisition")
	}
	winnerOperation := newID()
	require.NoError(t, raw.Query("UPDATE product_name_claims_by_key SET generation=2,operation_id=?,state='LIVE' "+
		"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		winnerOperation, namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Exec())
	processed, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	release()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("parent writer did not return")
	}
	settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, recovery, key)
	require.NoError(t, err)
	require.Equal(t, uint64(1), settled.Epoch)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
	require.Equal(t, "1", settled.ResourceVersion)
	var operationID string
	err = raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id > ''", productNamespaceShardForTest(product.UID)).Scan(&operationID)
	require.ErrorIs(t, err, gocql.ErrNotFound)
}

func TestProductRecoveryRejectsConflictingParentTargetGrant(t *testing.T) {
	writer, recovery, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "conflicting-parent-target-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	namespaceUID := mustProductUUID(t, namespace.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	product.Spec = json.RawMessage(`{"title":"Parent"}`)
	require.NoError(t, writer.CreateProduct(ctx, product))
	product, err := writer.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: product.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, writer, nil, head))
	target := datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	}
	fences := recovery.(datastore.TranslationTargetWriteFenceStore)
	before, err := fences.GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, before.Phase)
	next := *product
	next.ResourceVersion, next.Generation = "2", 2
	next.Spec = json.RawMessage(`{"title":"Updated"}`)
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "acquire-product-name-claim", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() { done <- scylla.UpdateProductParentWithIntentForTest(ctx, writer, &next, "1") }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("parent writer did not reach claim acquisition: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("parent writer did not reach claim acquisition")
	}
	winnerOperation := newID()
	require.NoError(t, raw.Query("UPDATE product_name_claims_by_key SET generation=2,operation_id=?,state='LIVE' "+
		"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		winnerOperation, namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Exec())
	processed, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	release()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("parent writer did not return")
	}
	after, err := fences.GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, before, after, "a losing intent must not alter the accepted Translation target")
	var actualOperation, claimState string
	require.NoError(t, raw.Query("SELECT operation_id,state FROM product_name_claims_by_key "+
		"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		namespaceUID, productNamespaceShardForTest(product.Name), product.Name).Scan(&actualOperation, &claimState))
	require.Equal(t, winnerOperation, actualOperation)
	require.Equal(t, "LIVE", claimState)
	settled, err := scylla.ReadProductVariantRelationHeadForTest(ctx, recovery, key)
	require.NoError(t, err)
	require.Equal(t, uint64(1), settled.Epoch)
	require.Equal(t, datastore.ProductVariantRelationStable, settled.Phase)
	require.NoError(t, scylla.UpdateProductParentWithIntentForTest(ctx, recovery, &next, "1"))
	current, err := recovery.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "2", current.ResourceVersion)
}

func TestProductMutationRejectsChangedClaimLeaseBeforeAcquisition(t *testing.T) {
	writer, raw, _ := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "changed-claim-lease-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, product))
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "acquire-product-name-claim", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		updated := *product
		updated.ResourceVersion, updated.Generation = "2", 2
		done <- writer.UpdateProduct(ctx, &updated, "1")
	}()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("writer did not reach initial claim reservation")
	}
	owner := newID()
	require.NoError(t, raw.Query("UPDATE product_name_claims_by_key SET lease_epoch=7,lease_owner=? "+
		"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		owner, mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.Name), product.Name).Exec())
	release()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("delayed writer did not return")
	}
	var generation, epoch int64
	var currentOwner string
	require.NoError(t, raw.Query("SELECT generation,lease_epoch,lease_owner FROM product_name_claims_by_key "+
		"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.Name), product.Name).
		Scan(&generation, &epoch, &currentOwner))
	require.EqualValues(t, 1, generation)
	require.EqualValues(t, 7, epoch)
	require.Equal(t, owner, currentOwner)
}

func TestProductMutationRecoveryAfterClaimAcknowledgmentLoss(t *testing.T) {
	for _, action := range []string{"acquire-product-name-claim", "acquire-product-uid-claim"} {
		t.Run(action, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			recovery := open()
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "lost-claim-ack-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			product := newProduct(namespace.Name, "product-"+newID())
			product.ResourceVersion, product.Generation = "1", 1
			restore := scylla.FailMutationAfterForTest(writer, action)
			err := writer.CreateProduct(ctx, product)
			restore()
			require.Error(t, err)
			processed, err := recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)
			require.Positive(t, processed)
			_, err = recovery.GetProduct(ctx, product.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			replacement := newProduct(namespace.Name, product.Name)
			replacement.ResourceVersion, replacement.Generation = "1", 1
			require.NoError(t, recovery.CreateProduct(ctx, replacement))
		})
	}
}

func TestProductMutationRecoveryAfterQueueLeaseAcknowledgmentLoss(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	recovery, takeover := open(), open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "lost-queue-ack-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	restoreWriter := scylla.FailMutationAfterForTest(writer, "acquire-product-name-claim")
	err := writer.CreateProduct(ctx, product)
	restoreWriter()
	require.Error(t, err)

	restoreRecovery := scylla.FailMutationAfterForTest(recovery, "claim-product-recovery-queue")
	_, err = recovery.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	restoreRecovery()
	require.Error(t, err)
	var operationID, owner string
	var epoch int64
	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, raw.Query("SELECT operation_id,lease_epoch,lease_owner FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID, &epoch, &owner))
	require.NotEmpty(t, operationID)
	require.NotEmpty(t, owner)
	require.Positive(t, epoch)
	applied, err := raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=? "+
		"WHERE queue_shard=? AND operation_id=? IF lease_epoch=? AND lease_owner=?",
		time.Now().UTC().Add(-time.Second), shard, operationID, epoch, owner).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)

	var processed int
	for attempt := 0; attempt < 2 && processed == 0; attempt++ {
		processed, err = takeover.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
	}
	require.Positive(t, processed)
	_, err = takeover.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	replacement := newProduct(namespace.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation = "1", 1
	require.NoError(t, takeover.CreateProduct(ctx, replacement))
}

func TestProductRecoveryResumesAfterEachSinkFenceWithCompetingTakeovers(t *testing.T) {
	for _, action := range []string{
		"fence-product-recovery-authority",
		"fence-product-recovery-claims",
		"fence-product-recovery-dependents",
		"fence-product-recovery-retirement",
	} {
		t.Run(action, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			crashed, first, second := open(), open(), open()
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "sink-restart-" + newID()}
			require.NoError(t, writer.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
			repository := &datastore.Repository{
				UID: newID(), Namespace: namespace.Name, Name: "repository", CreationTimestamp: time.Now().UTC(),
			}
			require.NoError(t, writer.CreateRepositoryInActiveNamespace(ctx, repository))
			ownerUID := newID()
			product := newProduct(namespace.Name, "product-"+newID())
			product.NamespaceUID = namespace.UID
			product.RepositoryID = repository.UID
			product.OwnerReferences = json.RawMessage(`[{"uid":"` + ownerUID + `","blockOwnerDeletion":true}]`)
			product.Generation = 1
			operation, err := scylla.SeedInterruptedProductDeleteForTest(ctx, writer, product)
			require.NoError(t, err)

			shard := productNamespaceShardForTest(product.UID)
			initial, err := scylla.ProductMutationClaimSnapshotForTest(ctx, crashed, shard, operation)
			require.NoError(t, err)
			restore := scylla.FailMutationAfterForTest(crashed, action)
			_, ok, err := scylla.ClaimProductMutationForTest(ctx, crashed, initial)
			restore()
			require.ErrorContains(t, err, "injected failure")
			require.False(t, ok)

			expire := func() int64 {
				t.Helper()
				var epoch int64
				var owner string
				require.NoError(t, raw.Query("SELECT lease_epoch,lease_owner FROM product_mutation_intents_by_shard "+
					"WHERE queue_shard=? AND operation_id=?", shard, operation).Scan(&epoch, &owner))
				applied, err := raw.Query("UPDATE product_mutation_intents_by_shard SET lease_expires_at=? "+
					"WHERE queue_shard=? AND operation_id=? IF lease_epoch=? AND lease_owner=?",
					time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC), shard, operation, epoch, owner).
					Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
				require.NoError(t, err)
				require.True(t, applied)
				return epoch
			}
			crashedEpoch := expire()
			snapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, first, shard, operation)
			require.NoError(t, err)
			type result struct {
				store datastore.Datastore
				claim scylla.ProductMutationClaimForTest
				ok    bool
				err   error
			}
			results := make(chan result, 2)
			start := make(chan struct{})
			for _, store := range []datastore.Datastore{first, second} {
				go func(store datastore.Datastore) {
					<-start
					claim, ok, err := scylla.ClaimProductMutationForTest(ctx, store, snapshot)
					results <- result{store: store, claim: claim, ok: ok, err: err}
				}(store)
			}
			close(start)
			left, right := <-results, <-results
			require.NoError(t, left.err)
			require.NoError(t, right.err)
			require.NotEqual(t, left.ok, right.ok)
			winner := left
			if right.ok {
				winner = right
			}
			successor := first
			if winner.store == first {
				successor = second
			}
			var winnerEpoch int64
			require.NoError(t, raw.Query("SELECT lease_epoch FROM product_mutation_intents_by_shard "+
				"WHERE queue_shard=? AND operation_id=?", shard, operation).Scan(&winnerEpoch))
			require.Greater(t, winnerEpoch, crashedEpoch)

			expire()
			expiredWinner, err := scylla.ProductMutationClaimSnapshotForTest(ctx, winner.store, shard, operation)
			require.NoError(t, err)
			require.NoError(t, scylla.RenewProductMutationClaimForTest(ctx, winner.store, expiredWinner),
				"an unchanged queue owner can renew even if a clock reports expiry")
			winnerSnapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, winner.store, shard, operation)
			require.NoError(t, err)
			expire()
			takeoverSnapshot, err := scylla.ProductMutationClaimSnapshotForTest(ctx, successor, shard, operation)
			require.NoError(t, err)
			takeover, ok, err := scylla.ClaimProductMutationForTest(ctx, successor, takeoverSnapshot)
			require.NoError(t, err)
			require.True(t, ok)
			type sinkState struct {
				sourceVersion, sourceIdentity, sourceOwner, sourceToken, sourceOperation string
				sourceRetired                                                            *bool
				sourceEpoch, sourceNameGeneration, sourceUIDGeneration                   int64
				dependentName, dependentVersion, dependentOwner, dependentOperation      string
				dependentEpoch, dependentGeneration                                      int64
				dependentNamespace                                                       gocql.UUID
				dependentRetired                                                         bool
				tombstoneRetired                                                         bool
				tombstoneEpoch, tombstoneNameGeneration, tombstoneUIDGeneration          int64
				tombstoneOwner, tombstoneToken, tombstoneOperation                       string
			}
			readSinks := func() sinkState {
				t.Helper()
				var state sinkState
				require.NoError(t, raw.Query("SELECT resource_version,translation_source_identity,translation_retired,"+
					"product_retirement_epoch,product_retirement_owner,product_retirement_identity,product_retirement_operation,"+
					"product_retirement_name_generation,product_retirement_uid_generation FROM products_by_key "+
					"WHERE namespace=? AND creation_timestamp=? AND uid=?",
					namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID)).
					Scan(&state.sourceVersion, &state.sourceIdentity, &state.sourceRetired, &state.sourceEpoch, &state.sourceOwner,
						&state.sourceToken, &state.sourceOperation, &state.sourceNameGeneration, &state.sourceUIDGeneration))
				require.NoError(t, raw.Query("SELECT name,resource_version FROM owner_reference_dependents "+
					"WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='Product' AND dependent_uid=?",
					namespace.Name, repository.UID, ownerUID, product.UID).Scan(&state.dependentName, &state.dependentVersion))
				require.NoError(t, raw.Query("SELECT product_lease_epoch,product_lease_owner,product_claim_generation,"+
					"product_operation_id,product_namespace_uid,product_projection_retired FROM owner_reference_dependents "+
					"WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=true AND dependent_kind='' AND dependent_uid=?",
					namespace.Name, repository.UID, ownerUID, "Product:"+product.UID).Scan(&state.dependentEpoch, &state.dependentOwner,
					&state.dependentGeneration, &state.dependentOperation, &state.dependentNamespace, &state.dependentRetired))
				require.NoError(t, raw.Query("SELECT retired,product_retirement_epoch,product_retirement_owner,"+
					"product_retirement_identity,product_retirement_operation,product_retirement_name_generation,product_retirement_uid_generation "+
					"FROM translation_target_tombstones_by_uid WHERE kind='Product' AND uid=?",
					mustProductUUID(t, product.UID)).Scan(&state.tombstoneRetired, &state.tombstoneEpoch, &state.tombstoneOwner,
					&state.tombstoneToken, &state.tombstoneOperation, &state.tombstoneNameGeneration, &state.tombstoneUIDGeneration))
				return state
			}
			beforeStale := readSinks()
			require.Equal(t, product.ResourceVersion, beforeStale.sourceVersion)
			require.NotEmpty(t, beforeStale.sourceIdentity)
			require.Nil(t, beforeStale.sourceRetired)
			require.Equal(t, product.Name, beforeStale.dependentName)
			require.Equal(t, product.ResourceVersion, beforeStale.dependentVersion)
			require.False(t, beforeStale.tombstoneRetired)
			require.False(t, beforeStale.dependentRetired)
			require.EqualValues(t, 2, beforeStale.sourceNameGeneration)
			require.EqualValues(t, 2, beforeStale.sourceUIDGeneration)
			require.EqualValues(t, 2, beforeStale.dependentGeneration)
			require.Equal(t, operation, beforeStale.sourceOperation)
			require.Equal(t, operation, beforeStale.dependentOperation)
			require.Equal(t, mustProductUUID(t, namespace.UID), beforeStale.dependentNamespace)
			require.NotEmpty(t, beforeStale.sourceToken)
			require.Equal(t, beforeStale.sourceToken, beforeStale.tombstoneToken)
			require.Equal(t, operation, beforeStale.tombstoneOperation)
			require.Equal(t, beforeStale.sourceNameGeneration, beforeStale.tombstoneNameGeneration)
			require.Equal(t, beforeStale.sourceUIDGeneration, beforeStale.tombstoneUIDGeneration)
			require.Greater(t, beforeStale.sourceEpoch, winnerEpoch)
			require.Greater(t, beforeStale.dependentEpoch, winnerEpoch)
			require.Greater(t, beforeStale.tombstoneEpoch, winnerEpoch)
			require.NotEmpty(t, beforeStale.sourceOwner)
			require.Equal(t, beforeStale.sourceOwner, beforeStale.dependentOwner)
			require.Equal(t, beforeStale.sourceOwner, beforeStale.tombstoneOwner)
			require.ErrorIs(t, scylla.DelayedProductSourceRetirementForTest(ctx, winner.store, winnerSnapshot), datastore.ErrConflict)
			require.ErrorIs(t, scylla.DelayedProductUIDRetirementForTest(ctx, winner.store, winnerSnapshot), datastore.ErrConflict)
			require.ErrorIs(t, scylla.DelayedProductDependentDeleteForTest(ctx, winner.store, winnerSnapshot), datastore.ErrConflict)
			require.Equal(t, beforeStale, readSinks(), "delayed sink requests must not change successor state")
			require.ErrorIs(t, scylla.RenewProductMutationClaimForTest(ctx, winner.store, winnerSnapshot), datastore.ErrConflict)
			require.ErrorIs(t, scylla.RecoverProductMutationClaimForTest(ctx, winner.store, winnerSnapshot), datastore.ErrConflict)
			require.NoError(t, scylla.RecoverProductMutationClaimForTest(ctx, successor, takeover))
			var version, marker string
			require.NoError(t, raw.Query("SELECT resource_version,mutation_operation_id FROM products_by_namespace_uid_shard "+
				"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
				mustProductUUID(t, namespace.UID), shard, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&version, &marker))
			require.Equal(t, product.ResourceVersion, version)
			require.Empty(t, marker)
			var nameState, uidState string
			require.NoError(t, raw.Query("SELECT state FROM product_name_claims_by_key "+
				"WHERE namespace_uid=? AND claim_shard=? AND normalized_name=?",
				mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.Name), product.Name).Scan(&nameState))
			require.NoError(t, raw.Query("SELECT state FROM product_uid_claims_by_uid WHERE uid=?",
				mustProductUUID(t, product.UID)).Scan(&uidState))
			require.Equal(t, "LIVE", nameState)
			require.Equal(t, "LIVE", uidState)
			_, err = scylla.ProductMutationClaimSnapshotForTest(ctx, successor, shard, operation)
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestProductRecoveryDrainsOnlyClosedNamespaceBlockers(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespaceUID, operationID, owner := newID(), newID(), newID()
	key := "!namespace/" + namespaceUID + "/" + operationID
	const shard = 3
	insert := func() {
		require.NoError(t, raw.Query("INSERT INTO product_mutation_intents_by_shard "+
			"(queue_shard,operation_id,namespace_uid,product_shard,authority_fence_generation,operation,phase,lease_epoch,lease_owner) "+
			"VALUES (?,?,?,?,?,'namespace-lifecycle','PREPARED',?,?)",
			shard, key, mustProductUUID(t, namespaceUID), shard, 1, 1, owner).Exec())
	}
	exists := func() bool {
		var found string
		err := raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard "+
			"WHERE queue_shard=? AND operation_id=?", shard, key).Consistency(gocql.Quorum).Scan(&found)
		if errors.Is(err, gocql.ErrNotFound) {
			return false
		}
		require.NoError(t, err)
		return found == key
	}
	insert()
	_, err := first.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Error(t, err)
	require.True(t, exists(), "missing closure evidence must never remove a blocker")
	require.NoError(t, raw.Query("INSERT INTO namespace_retirement_closures_by_operation "+
		"(namespace_uid,operation_id) VALUES (?,?)", mustProductUUID(t, namespaceUID), operationID).Exec())
	for attempt := 0; attempt < 2; attempt++ {
		_, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
	}
	require.False(t, exists())
	insert()
	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(first, "reap-namespace-coverage-blocker", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		for attempt := 0; attempt < 2; attempt++ {
			_, err := first.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not reach blocker cleanup")
	}
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET lease_owner=?,lease_epoch=? "+
		"WHERE queue_shard=? AND operation_id=?", newID(), 2, shard, key).Exec())
	release()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("blocker cleanup did not return")
	}
	require.True(t, exists(), "a stale cleanup must not remove a changed blocker")
	restore()
	for attempt := 0; attempt < 2; attempt++ {
		_, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		require.NoError(t, err)
	}
	require.False(t, exists(), "a delayed initial insertion must be cleaned on a later pass")
}

func TestProductMutationRecoveryConvergesOlderCreateWinningReconstruction(t *testing.T) {
	first, raw, open := restartableProductStores(t)
	second := open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "old-create-wins-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	namespaceUID := mustProductUUID(t, namespace.UID)
	activateProductNamespaceFences(t, raw, namespaceUID)
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	createStarted, createResume := make(chan struct{}), make(chan struct{})
	var createOnce sync.Once
	releaseCreate := func() { createOnce.Do(func() { close(createResume) }) }
	restoreCreate := scylla.RunMutationBeforeForTest(first, "project-product-legacy", func() {
		close(createStarted)
		<-createResume
	})
	t.Cleanup(restoreCreate)
	t.Cleanup(releaseCreate)
	createDone := make(chan error, 1)
	go func() { createDone <- first.CreateProduct(ctx, product) }()
	select {
	case <-createStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("create did not reach its legacy insert")
	}
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"accepted":"second"}`
	require.NoError(t, second.UpdateProduct(ctx, &updated, "1"))
	third := updated
	third.ResourceVersion, third.Generation, third.Body = "3", 3, `{"accepted":"third"}`
	restoreFailure := scylla.FailMutationBeforeForTest(second, "project-product-legacy")
	err = second.UpdateProduct(ctx, &third, "2")
	restoreFailure()
	require.Error(t, err)
	uid, shard := mustProductUUID(t, product.UID), productNamespaceShardForTest(product.UID)
	var version string
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard WHERE namespace_uid=? "+
		"AND shard=? AND creation_timestamp=? AND uid=?", namespaceUID, shard, product.CreationTimestamp, uid).Scan(&version))
	require.Equal(t, "3", version)
	require.NoError(t, raw.Query("DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, uid).Exec())
	require.NoError(t, second.Close())
	var shardOwner *string
	var shardOperation, workerOperation string
	require.NoError(t, raw.Query("SELECT lifecycle_operation_id,product_worker_operation_id,product_worker_lease_owner "+
		"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1", namespaceUID, shard).
		Scan(&shardOperation, &workerOperation, &shardOwner))
	if shardOwner != nil {
		require.NotEqual(t, shardOperation, workerOperation)
		applied, err := raw.Query("UPDATE products_by_namespace_uid_shard SET product_worker_lease_owner=null WHERE namespace_uid=? AND shard=? "+
			"IF lifecycle_operation_id=? AND product_worker_operation_id=? AND product_worker_lease_owner=?",
			namespaceUID, shard, shardOperation, workerOperation, *shardOwner).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		require.NoError(t, err)
		require.True(t, applied)
	}
	restarted := open()
	insertStarted, insertResume := make(chan struct{}), make(chan struct{})
	var insertOnce sync.Once
	releaseInsert := func() { insertOnce.Do(func() { close(insertResume) }) }
	restoreInsert := scylla.RunMutationBeforeForTest(restarted, "reconstruct-product-legacy", func() {
		close(insertStarted)
		<-insertResume
	})
	t.Cleanup(restoreInsert)
	t.Cleanup(releaseInsert)
	recoveryDone := make(chan error, 1)
	go func() {
		_, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
		recoveryDone <- err
	}()
	select {
	case <-insertStarted:
	case err := <-recoveryDone:
		t.Fatalf("recovery did not reach absent-source reconstruction: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not reach absent-source reconstruction")
	}
	releaseCreate()
	select {
	case <-createDone:
	case <-time.After(30 * time.Second):
		t.Fatal("delayed create did not finish")
	}
	var source, birthSource, birthVersion string
	require.NoError(t, raw.Query("SELECT resource_version,translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, uid).Scan(&version, &source))
	require.Equal(t, "1", version)
	require.NoError(t, raw.Query("SELECT birth_projection_identity,birth_projection_version FROM product_uid_claims_by_uid WHERE uid=?", uid).
		Scan(&birthSource, &birthVersion))
	require.Equal(t, source, birthSource)
	require.Equal(t, version, birthVersion)
	releaseInsert()
	select {
	case err := <-recoveryDone:
		require.NoError(t, err, "recovery must converge the older same-incarnation create")
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not finish")
	}
	got, err := restarted.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "3", got.ResourceVersion)
	require.Equal(t, third.Body, got.Body)
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, uid).Scan(&version))
	require.Equal(t, "3", version)
}

func TestProductMutationRecoveryDiscardsUncommittedUpdate(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "uncommitted-update-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	before, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)

	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"source":"uncommitted"}`
	restore := scylla.FailMutationBeforeForTest(first, "update-product-namespace-authority")
	err = first.UpdateProduct(ctx, &updated, product.ResourceVersion)
	restore()
	require.Error(t, err)
	var authorityVersion, legacyVersion string
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&authorityVersion))
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&legacyVersion))
	require.Equal(t, "1", authorityVersion)
	require.Equal(t, "1", legacyVersion)
	_, err = first.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)

	var operationID, owner string
	require.NoError(t, raw.Query("SELECT mutation_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&operationID))
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&owner))
	var clock struct{ NextIdentity string }
	var source struct{ MutationID string }
	require.NoError(t, json.Unmarshal([]byte(owner), &clock))
	require.NoError(t, json.Unmarshal([]byte(clock.NextIdentity), &source))
	require.Equal(t, operationID, source.MutationID, "translation reservation must identify the Product mutation")

	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	after, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, before, after)
	var translationOwner string
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&translationOwner))
	require.Empty(t, translationOwner, "recovery must release the interrupted Product's translation clock")
	var authoritySource, legacySource string
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&authoritySource))
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&legacySource))
	require.Equal(t, authoritySource, legacySource, "recovery must not leave the legacy source at a stale fence")
	require.NoError(t, second.UpdateProduct(ctx, &updated, product.ResourceVersion),
		"a recovered pre-commit interruption must permit a subsequent update")
	afterRetry, err := first.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, updated.ResourceVersion, afterRetry.ResourceVersion)
	require.Equal(t, updated.Body, afterRetry.Body)
}

func TestProductMutationRecoveryReleasesCommittedCreateClock(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "create-clock-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	restore := scylla.FailMutationBeforeForTest(first, "release-target-source")
	err := first.CreateProduct(ctx, product)
	restore()
	require.Error(t, err)

	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	var legacyVersion string
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&legacyVersion))
	require.Equal(t, "1", legacyVersion)
	var owner string
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&owner))
	require.Empty(t, owner)
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"version":2}`
	require.NoError(t, second.UpdateProduct(ctx, &updated, "1"))
}

func TestProductMutationRecoveryReleasesUncommittedCreateClock(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "uncommitted-create-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	restore := scylla.FailMutationBeforeForTest(first, "commit-target-source")
	err := first.CreateProduct(ctx, product)
	restore()
	require.Error(t, err)

	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	var owner string
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&owner))
	require.Empty(t, owner)
	require.NoError(t, second.CreateProduct(ctx, product))
}

func TestProductMutationRecoveryFencesDelayedCreateAfterDeletion(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "delayed-create-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	started, resume := make(chan struct{}), make(chan struct{})
	product.Body = `{"private":"discard on retirement"}`
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(first, "project-product-legacy", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- first.CreateProduct(ctx, product)
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("delayed create did not stop during cleanup")
		}
	})
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("create did not reach the legacy projection")
	}
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	require.NoError(t, second.DeleteProduct(ctx, product.UID))
	replacement := newProduct(namespace.Name, product.Name)
	replacement.ResourceVersion, replacement.Generation = "1", 1
	require.NoError(t, second.CreateProduct(ctx, replacement))
	release()
	select {
	case <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("delayed create did not return")
	}
	requireProductProjectionRetirementSentinel(t, raw, product)
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	current, err := second.GetProductByName(ctx, namespace.Name, product.Name)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.UID)
	_, err = scylla.ReadGenericProjectionSnapshotForTest(ctx, second)
	require.NoError(t, err, "projection audit must recognize a proven sentinel")
	require.NoError(t, raw.Query("UPDATE products_by_key SET body=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		`{"stale":"payload"}`, product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Exec())
	_, err = scylla.ReadGenericProjectionSnapshotForTest(ctx, second)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "audit must reject an incomplete retirement scrub")
	require.NoError(t, raw.Query("UPDATE products_by_key SET body=null,product_retirement_operation=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		newID(), product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Exec())
	_, err = scylla.ReadGenericProjectionSnapshotForTest(ctx, second)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "audit must reject a forged retirement operation")
}

func TestProductMutationRecoveryAdoptsDelayedCreateAfterLegacyCompaction(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "")
}

func TestProductMutationRecoveryAdoptsSameVersionDelayedCreate(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "same-version")
}

func TestProductMutationRecoveryAdoptsDelayedCreateAfterFenceRestart(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "fence-stale-target-source")
}

func TestProductMutationRecoveryAdoptsDelayedCreateBeforeFenceRestart(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "before-fence")
}

func TestProductMutationRecoveryAdoptsDelayedCreateAfterAmbiguousAck(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "compact-target-retirement")
}

func TestProductMutationRecoveryRejectsNewerDelayedProjection(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "newer")
}

func TestProductMutationRecoveryRejectsForeignRetirementOwner(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "foreign-owner")
}

func TestProductMutationRecoveryRejectsForeignRetirementGeneration(t *testing.T) {
	testProductMutationRecoveryAdoptsDelayedCreate(t, "foreign-generation")
}

func testProductMutationRecoveryAdoptsDelayedCreate(t *testing.T, stop string) {
	t.Helper()
	first, raw, open := restartableProductStores(t)
	second := open()
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "adopt-delayed-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	createStarted, createResume := make(chan struct{}), make(chan struct{})
	var createOnce sync.Once
	releaseCreate := func() { createOnce.Do(func() { close(createResume) }) }
	restoreCreate := scylla.RunMutationBeforeForTest(first, "project-product-legacy", func() {
		close(createStarted)
		<-createResume
	})
	t.Cleanup(restoreCreate)
	createDone := make(chan error, 1)
	go func() { createDone <- first.CreateProduct(ctx, product) }()
	t.Cleanup(releaseCreate)
	select {
	case <-createStarted:
	case <-time.After(30 * time.Second):
		t.Fatal("create did not reach its legacy insert")
	}
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	updated := *product
	if stop != "same-version" {
		updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"accepted":"newer"}`
		require.NoError(t, second.UpdateProduct(ctx, &updated, "1"))
	}
	var authorityVersion string
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp,
		mustProductUUID(t, product.UID)).Scan(&authorityVersion))
	require.Equal(t, updated.ResourceVersion, authorityVersion)
	var latestSource string
	require.NoError(t, raw.Query("SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&latestSource))
	restoreFailure := scylla.FailMutationBeforeForTest(second, "compact-target-retirement")
	err = second.DeleteProduct(ctx, product.UID)
	restoreFailure()
	require.Error(t, err)
	// Model a pre-sentinel physical compaction after the durable retirement.
	require.NoError(t, raw.Query("DELETE FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Exec())
	require.NoError(t, second.Close())
	restarted := open()
	var shardOwner *string
	var shardOperation, workerOperation string
	require.NoError(t, raw.Query("SELECT lifecycle_operation_id,product_worker_operation_id,product_worker_lease_owner "+
		"FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? LIMIT 1",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID)).Scan(&shardOperation, &workerOperation, &shardOwner))
	if shardOwner != nil {
		// The completed create's TTL lease may outlive its shard generation.
		// Advance that lease's expiry without changing the deletion fence.
		require.NotEqual(t, shardOperation, workerOperation)
		applied, err := raw.Query("UPDATE products_by_namespace_uid_shard SET product_worker_lease_owner=null WHERE namespace_uid=? AND shard=? "+
			"IF lifecycle_operation_id=? AND product_worker_operation_id=? AND product_worker_lease_owner=?",
			mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), shardOperation, workerOperation, *shardOwner).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		require.NoError(t, err)
		require.True(t, applied)
	}
	compactStarted, compactResume := make(chan struct{}), make(chan struct{})
	var compactOnce sync.Once
	releaseCompact := func() { compactOnce.Do(func() { close(compactResume) }) }
	restoreAfter := func() {}
	if stop == "before-fence" {
		restoreAfter = scylla.FailMutationBeforeForTest(restarted, "compact-target-retirement")
	} else if stop == "fence-stale-target-source" || stop == "compact-target-retirement" {
		restoreAfter = scylla.FailMutationAfterForTest(restarted, stop)
	}
	t.Cleanup(restoreAfter)
	restoreCompact := scylla.RunMutationBeforeForTest(restarted, "compact-target-retirement", func() {
		close(compactStarted)
		<-compactResume
	})
	t.Cleanup(restoreCompact)
	t.Cleanup(releaseCompact)
	recoveryDone := make(chan error, 1)
	go func() {
		for range 6 {
			_, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			if err != nil {
				recoveryDone <- err
				return
			}
		}
		recoveryDone <- nil
	}()
	select {
	case <-compactStarted:
	case err := <-recoveryDone:
		t.Fatalf("recovery stopped before compact: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not reach its absent-source compact")
	}
	releaseCreate()
	select {
	case <-createDone:
	case <-time.After(30 * time.Second):
		t.Fatal("delayed create did not finish")
	}
	uid := mustProductUUID(t, product.UID)
	var sourceVersion, sourceIdentity string
	var sourceRetired *bool
	var sourceRetirementOperation *string
	require.NoError(t, raw.Query("SELECT resource_version,translation_source_identity,translation_retired,product_retirement_operation "+
		"FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, uid).Scan(&sourceVersion, &sourceIdentity, &sourceRetired, &sourceRetirementOperation))
	require.Equal(t, "1", sourceVersion)
	if stop == "same-version" {
		require.Equal(t, latestSource, sourceIdentity)
	} else {
		require.NotEqual(t, latestSource, sourceIdentity)
	}
	require.Nil(t, sourceRetired)
	require.Nil(t, sourceRetirementOperation)
	var operation, operationID, expected, target, payload, leaseOwner string
	var nameGeneration, uidGeneration, leaseEpoch int64
	require.NoError(t, raw.Query("SELECT operation,operation_id,expected_resource_version,target_resource_version,intent_payload,"+
		"name_claim_generation,uid_claim_generation,lease_epoch,lease_owner FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''",
		productNamespaceShardForTest(product.UID)).Scan(&operation, &operationID, &expected, &target, &payload,
		&nameGeneration, &uidGeneration, &leaseEpoch, &leaseOwner))
	require.Equal(t, "delete", operation)
	require.Equal(t, updated.ResourceVersion, expected)
	require.Empty(t, target)
	var intent struct {
		Previous struct {
			ResourceVersion           string
			TranslationSourceIdentity string
		}
	}
	require.NoError(t, json.Unmarshal([]byte(payload), &intent))
	require.Equal(t, updated.ResourceVersion, intent.Previous.ResourceVersion)
	require.NotEmpty(t, latestSource)
	require.Equal(t, latestSource, intent.Previous.TranslationSourceIdentity)
	var retired bool
	var retirementIdentity, retirementOperation, retirementOwner string
	var retirementNameGeneration, retirementUIDGeneration, retirementEpoch int64
	require.NoError(t, raw.Query("SELECT retired,product_retirement_identity,product_retirement_operation,product_retirement_name_generation,"+
		"product_retirement_uid_generation,product_retirement_epoch,product_retirement_owner FROM translation_target_tombstones_by_uid "+
		"WHERE kind='Product' AND uid=?", uid).Scan(&retired, &retirementIdentity, &retirementOperation, &retirementNameGeneration,
		&retirementUIDGeneration, &retirementEpoch, &retirementOwner))
	require.True(t, retired)
	require.Equal(t, operationID, retirementOperation)
	require.Positive(t, nameGeneration)
	require.Positive(t, uidGeneration)
	require.Positive(t, leaseEpoch)
	require.NotEmpty(t, leaseOwner)
	require.Equal(t, nameGeneration, retirementNameGeneration)
	require.Equal(t, uidGeneration, retirementUIDGeneration)
	require.Equal(t, leaseEpoch, retirementEpoch)
	require.Equal(t, leaseOwner, retirementOwner)
	err = raw.Query("SELECT resource_version FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=?",
		mustProductUUID(t, namespace.UID), productNamespaceShardForTest(product.UID), product.CreationTimestamp, uid).Scan(&authorityVersion)
	require.ErrorIs(t, err, gocql.ErrNotFound)
	var foreignOperation string
	if stop == "newer" {
		applied, err := raw.Query("UPDATE products_by_key SET resource_version='3',body='newer' WHERE namespace=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND translation_source_identity=?", product.Namespace, product.CreationTimestamp, uid, sourceVersion, sourceIdentity).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		require.NoError(t, err)
		require.True(t, applied)
	} else if stop == "foreign-owner" {
		foreignOperation = newID()
		applied, err := raw.Query("UPDATE products_by_key SET product_retirement_identity='foreign',product_retirement_operation=?,"+
			"product_retirement_name_generation=1,product_retirement_uid_generation=1,product_retirement_epoch=1,product_retirement_owner=? "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_source_identity=?",
			foreignOperation, newID(), product.Namespace, product.CreationTimestamp, uid, sourceVersion, sourceIdentity).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		require.NoError(t, err)
		require.True(t, applied)
	} else if stop == "foreign-generation" {
		applied, err := raw.Query("UPDATE products_by_key SET product_retirement_identity=?,product_retirement_operation=?,"+
			"product_retirement_name_generation=?,product_retirement_uid_generation=?,product_retirement_epoch=?,product_retirement_owner=? "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_source_identity=?",
			retirementIdentity, operationID, nameGeneration+1, uidGeneration, leaseEpoch, leaseOwner,
			product.Namespace, product.CreationTimestamp, uid, sourceVersion, sourceIdentity).
			Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		require.NoError(t, err)
		require.True(t, applied)
	}
	releaseCompact()
	select {
	case err = <-recoveryDone:
		if stop == "" || stop == "same-version" {
			require.NoError(t, err, "authorized deletion must adopt the old same-UID projection")
		} else {
			require.Error(t, err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("recovery did not finish")
	}
	if stop == "newer" {
		var version, body string
		require.NoError(t, raw.Query("SELECT resource_version,body FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
			product.Namespace, product.CreationTimestamp, uid).Scan(&version, &body))
		require.Equal(t, "3", version)
		require.Equal(t, "newer", body)
		return
	}
	if stop == "foreign-owner" {
		var version, owner string
		require.NoError(t, raw.Query("SELECT resource_version,product_retirement_operation FROM products_by_key "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=?", product.Namespace, product.CreationTimestamp, uid).Scan(&version, &owner))
		require.Equal(t, "1", version)
		require.Equal(t, foreignOperation, owner)
		return
	}
	if stop == "foreign-generation" {
		var version string
		var generation int64
		require.NoError(t, raw.Query("SELECT resource_version,product_retirement_name_generation FROM products_by_key "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=?", product.Namespace, product.CreationTimestamp, uid).Scan(&version, &generation))
		require.Equal(t, "1", version)
		require.Equal(t, nameGeneration+1, generation)
		return
	}
	if stop == "before-fence" || stop == "fence-stale-target-source" || stop == "compact-target-retirement" {
		if stop == "compact-target-retirement" {
			requireProductProjectionRetirementSentinel(t, raw, product)
		} else {
			var version string
			var owner *string
			require.NoError(t, raw.Query("SELECT resource_version,product_retirement_operation FROM products_by_key "+
				"WHERE namespace=? AND creation_timestamp=? AND uid=?", product.Namespace, product.CreationTimestamp, uid).Scan(&version, &owner))
			require.Equal(t, "1", version)
			if stop == "before-fence" {
				require.Nil(t, owner)
			} else {
				require.NotNil(t, owner)
				require.Equal(t, operationID, *owner)
			}
		}
		restoreCompact()
		restoreAfter()
		require.NoError(t, restarted.Close())
		var nextAttempt time.Time
		require.NoError(t, raw.Query("SELECT next_attempt_at FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			productNamespaceShardForTest(product.UID), operationID).Scan(&nextAttempt))
		if delay := time.Until(nextAttempt); delay > 0 {
			time.Sleep(delay + 50*time.Millisecond)
		}
		restarted = open()
		var recoveryErr error
		for range 6 {
			_, recoveryErr = restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
			if recoveryErr != nil {
				break
			}
		}
		require.NoError(t, recoveryErr)
	}
	requireProductProjectionRetirementSentinel(t, raw, product)
	_, err = restarted.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestProductMutationRecoveryFencesDelayedLegacyProjection(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "delayed-projection-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))

	started, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(first, "project-product-legacy", func() {
		close(started)
		<-resume
	})
	t.Cleanup(restore)
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"version":2}`
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		result <- first.UpdateProduct(ctx, &updated, "1")
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("delayed update did not stop during cleanup")
		}
	})
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("update did not reach the legacy projection")
	}

	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	third := updated
	third.ResourceVersion, third.Generation, third.Body = "3", 3, `{"version":3}`
	require.NoError(t, second.UpdateProduct(ctx, &third, "2"))
	release()
	select {
	case <-result:
	case <-time.After(30 * time.Second):
		t.Fatal("delayed update did not return")
	}

	var version, body string
	require.NoError(t, raw.Query(
		"SELECT resource_version,body FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Scan(&version, &body))
	require.Equal(t, "3", version)
	require.Equal(t, third.Body, body)
	got, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "3", got.ResourceVersion)
	require.Equal(t, third.Body, got.Body)
}

func TestProductMutationRecoveryFailsClosedOnFutureDatedLegacyProjection(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "future-projection-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))

	var serverNow time.Time
	require.NoError(t, raw.Query("SELECT toTimestamp(now()) FROM system.local").Scan(&serverNow))
	var writeTime int64
	require.NoError(t, raw.Query("SELECT writetime(resource_version) FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&writeTime))
	require.WithinDuration(t, serverNow, time.UnixMicro(writeTime), 10*time.Second,
		"fresh Product projection must use the database's conditional-write timestamp")
	require.NoError(t, raw.Query(
		"UPDATE products_by_key USING TIMESTAMP ? SET resource_version=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		serverNow.Add(265*time.Second).UnixMicro(), "1", product.Namespace,
		product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Exec())
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"version":2}`
	restore := scylla.FailMutationBeforeForTest(first, "project-product-legacy")
	err := first.UpdateProduct(ctx, &updated, "1")
	restore()
	require.Error(t, err)
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed)
	require.ErrorContains(t, err, "identity_unproven")
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	var legacyVersion string
	require.NoError(t, raw.Query("SELECT resource_version FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		product.Namespace, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&legacyVersion))
	require.Equal(t, "1", legacyVersion)
}

func TestProductMutationRecoveryPreservesAnotherTranslationClockOwner(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "foreign-owner-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"version":2}`
	restore := scylla.FailMutationBeforeForTest(first, "update-product-namespace-authority")
	err := first.UpdateProduct(ctx, &updated, "1")
	restore()
	require.Error(t, err)

	var owner string
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&owner))
	var mutation map[string]any
	require.NoError(t, json.Unmarshal([]byte(owner), &mutation))
	var source map[string]any
	require.NoError(t, json.Unmarshal([]byte(mutation["NextIdentity"].(string)), &source))
	source["MutationID"] = newID()
	next, err := json.Marshal(source)
	require.NoError(t, err)
	mutation["NextIdentity"] = string(next)
	foreignOwner, err := json.Marshal(mutation)
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE translation_target_mutations_by_namespace SET translation_owner=? WHERE namespace=?",
		string(foreignOwner), namespace.Name).Exec())
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed)
	require.Error(t, err)
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&owner))
	require.JSONEq(t, string(foreignOwner), owner)
	_, err = second.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductMutationRecoveryAllowsUnrelatedTranslationClockOwner(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "unrelated-owner-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"version":2}`
	restore := scylla.FailMutationBeforeForTest(first, "update-product-namespace-authority")
	err := first.UpdateProduct(ctx, &updated, "1")
	restore()
	require.Error(t, err)

	var owner string
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&owner))
	var mutation, source map[string]any
	require.NoError(t, json.Unmarshal([]byte(owner), &mutation))
	require.NoError(t, json.Unmarshal([]byte(mutation["NextIdentity"].(string)), &source))
	token := newID()
	source["MutationID"], source["WriteToken"] = newID(), token
	next, err := json.Marshal(source)
	require.NoError(t, err)
	mutation["NextIdentity"], mutation["CancellationToken"] = string(next), token
	mutation["UID"], mutation["Name"] = newID(), "other-"+newID()
	foreignOwner, err := json.Marshal(mutation)
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE translation_target_mutations_by_namespace SET translation_owner=? WHERE namespace=?",
		string(foreignOwner), namespace.Name).Exec())
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	require.NoError(t, raw.Query("SELECT translation_owner FROM translation_target_mutations_by_namespace WHERE namespace=?",
		namespace.Name).Scan(&owner))
	require.JSONEq(t, string(foreignOwner), owner)
	got, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, "1", got.ResourceVersion)
}

func TestProductMutationRecoveryFinishesStableTargetPendingAfterRestart(t *testing.T) {
	first, raw, open := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "stable-target-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"version":2}`
	restore := scylla.FailMutationBeforeForTest(first, "retire-target-intent")
	err := first.UpdateProduct(ctx, &updated, "1")
	restore()
	require.Error(t, err)
	target := datastore.TranslationTargetKey{
		NamespaceUID: namespace.UID, APIVersion: product.APIVersion, Kind: "Product", Name: product.Name,
	}
	fence, err := first.(datastore.TranslationTargetWriteFenceStore).GetTranslationTargetFence(ctx, target)
	require.NoError(t, err)
	require.Equal(t, datastore.TranslationTargetStable, fence.Phase)
	require.NoError(t, first.Close())

	second := open()
	processed, err := second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Positive(t, processed)
	got, err := second.GetProduct(ctx, product.UID)
	require.NoError(t, err)
	require.Equal(t, updated.ResourceVersion, got.ResourceVersion)
	maintenance := second.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore()
	sweep := func() int {
		t.Helper()
		cursor, processed := "", 0
		for turns := 0; turns < 32; turns++ {
			page, err := maintenance.RecoverTranslationTargetMaintenance(ctx, namespace.UID, cursor, 32)
			require.NoError(t, err)
			processed += len(page.Items)
			if page.Next == "" {
				return processed
			}
			require.NotEqual(t, cursor, page.Next)
			cursor = page.Next
		}
		t.Fatal("target maintenance sweep did not terminate")
		return 0
	}
	require.Positive(t, sweep())
	require.Zero(t, sweep())
}

func TestProductMutationRecoverySuppressesPreclaimConflictAfterPairRetirement(t *testing.T) {
	writer, raw, _ := restartableProductStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "preclaim-retirement-" + newID()}
	require.NoError(t, writer.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	activateProductRegistryForCreateRace(t, raw)
	product := newProduct(namespace.Name, "product-"+newID())
	product.NamespaceUID = namespace.UID
	mutation, err := scylla.SeedInterruptedProductRegistryMutationForTest(ctx, writer, product, "update")
	require.NoError(t, err)
	operationID := scylla.ProductRegistryMutationOperationForTest(mutation)
	shard := productNamespaceShardForTest(product.UID)
	markerKey := "~namespace-mutation/" + mustProductUUID(t, namespace.UID).String() + "/" + operationID

	restore := scylla.RunMutationBeforeWithErrorForTest(writer, "claim-product-mutation-precheck", func() {
		batch := raw.NewBatch(gocql.LoggedBatch)
		batch.Query("DELETE FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, operationID)
		batch.Query("DELETE FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?", shard, markerKey)
		require.NoError(t, raw.ExecuteBatch(batch))
	}, datastore.ErrConflict)
	defer restore()
	processed, recoveryErr := writer.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Positive(t, processed)
	require.NoError(t, recoveryErr, "a stale preclaim conflict is harmless only after both rows are durably absent")

	for _, key := range []string{operationID, markerKey} {
		var found string
		err := raw.Query(
			"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
			shard, key,
		).Consistency(gocql.Serial).Scan(&found)
		require.ErrorIs(t, err, gocql.ErrNotFound)
	}
}

func TestProductMutationRecoveryRejectsConflictingLegacyProjection(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "legacy-conflict-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"source":"private-accepted-payload"}`
	restore := scylla.FailMutationBeforeForTest(first, "project-product-legacy")
	err := first.UpdateProduct(ctx, &updated, "1")
	restore()
	require.Error(t, err)
	require.NoError(t, raw.Query("UPDATE products_by_key SET resource_version=?,body=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		"2", "private-conflicting-payload", namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID)).Exec())
	var operationID string
	shard := productNamespaceShardForTest(product.UID)
	require.NoError(t, raw.Query("SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard).Scan(&operationID))
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET attempt=15 WHERE queue_shard=? AND operation_id=?",
		shard, operationID).Exec())
	recoverer := second.(productMutationIntentRecoverer)
	beforeRecovery := time.Now().UTC()
	processed, err := recoverer.RecoverProductMutationIntents(ctx, 32)
	afterRecovery := time.Now().UTC()
	require.Positive(t, processed)
	require.ErrorContains(t, err, "conflict")
	require.NotContains(t, err.Error(), "private-accepted-payload")
	require.NotContains(t, err.Error(), "private-conflicting-payload")
	var attempt int
	var nextAttempt time.Time
	var errorClass string
	require.NoError(t, raw.Query("SELECT attempt,next_attempt_at,last_error_class FROM product_mutation_intents_by_shard "+
		"WHERE queue_shard=? AND operation_id=?", shard, operationID).Scan(&attempt, &nextAttempt, &errorClass))
	require.Equal(t, 16, attempt)
	require.Equal(t, "conflict", errorClass)
	require.True(t, nextAttempt.After(beforeRecovery.Add(255*time.Second)))
	require.True(t, nextAttempt.Before(afterRecovery.Add(257*time.Second)))
	var version, body string
	require.NoError(t, raw.Query("SELECT resource_version,body FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID)).Scan(&version, &body))
	require.Equal(t, "2", version)
	require.Equal(t, "private-conflicting-payload", body)
	require.NoError(t, raw.Query("UPDATE product_mutation_intents_by_shard SET next_attempt_at=? WHERE queue_shard=? AND operation_id=?",
		time.Now().UTC().Add(-time.Minute), shard, operationID).Exec())
	var retryErr error
	for range 3 {
		_, retryErr = recoverer.RecoverProductMutationIntents(ctx, 32)
		if retryErr != nil {
			break
		}
	}
	require.ErrorContains(t, retryErr, "conflict")
	require.NoError(t, raw.Query("SELECT attempt FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, operationID).Scan(&attempt))
	require.Equal(t, 16, attempt, "retry state must remain capped")
	_, err = first.GetProduct(ctx, product.UID)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductMutationRecoveryRejectsNegativeRetryAttempt(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "negative-retry-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))

	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"source":"committed"}`
	restore := scylla.FailMutationBeforeForTest(first, "project-product-legacy")
	err := first.UpdateProduct(ctx, &updated, product.ResourceVersion)
	restore()
	require.Error(t, err)
	require.NoError(t, raw.Query(
		"UPDATE products_by_key SET resource_version=?,body=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
		"2", "conflict", namespace.Name, product.CreationTimestamp, mustProductUUID(t, product.UID),
	).Exec())
	shard := productNamespaceShardForTest(product.UID)
	var operationID string
	require.NoError(t, raw.Query(
		"SELECT operation_id FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id > ''", shard,
	).Scan(&operationID))
	require.NoError(t, raw.Query(
		"UPDATE product_mutation_intents_by_shard SET attempt=-1 WHERE queue_shard=? AND operation_id=?",
		shard, operationID,
	).Exec())

	recoverer := second.(productMutationIntentRecoverer)
	var processed int
	require.NotPanics(t, func() {
		processed, err = recoverer.RecoverProductMutationIntents(ctx, 32)
	}, "corrupt retry state must not panic the recovery worker")
	require.Positive(t, processed)
	require.ErrorContains(t, err, "identity_unproven")
	var attempt int
	require.NoError(t, raw.Query(
		"SELECT attempt FROM product_mutation_intents_by_shard WHERE queue_shard=? AND operation_id=?",
		shard, operationID,
	).Scan(&attempt))
	require.Equal(t, -1, attempt, "invalid retry state must remain visible for repair, not be rewritten")
}

func TestProductMutationRecoveryRejectsConflictingClaimOwner(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "claim-conflict-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

	owner := newProduct(namespace.Name, "claimed-"+newID())
	owner.ResourceVersion = "1"
	require.NoError(t, first.CreateProduct(ctx, owner))
	recoverer, ok := second.(productMutationIntentRecoverer)
	require.True(t, ok, "Scylla must expose bounded durable Product intent recovery")
	pending, err := recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Zero(t, pending)

	other := newProduct(namespace.Name, owner.Name)
	other.ResourceVersion = "1"
	require.ErrorIs(t, first.CreateProduct(ctx, other), datastore.ErrAlreadyExists)
	pending, err = recoverer.RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	require.Zero(t, pending)
	byName, err := second.GetProductByName(ctx, namespace.Name, owner.Name)
	require.NoError(t, err)
	require.Equal(t, owner.UID, byName.UID)
	_, err = second.GetProduct(ctx, other.UID)
	require.True(t, errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrProjectionNotReady))
}

func TestProductMutationRecoveryRejectsForeignLegacyIdentity(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{UID: newID(), Name: "foreign-product-source-" + newID()}
	require.NoError(t, first.CreateNamespace(ctx, namespace))
	activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
	product := newProduct(namespace.Name, "product-"+newID())
	product.ResourceVersion, product.Generation = "1", 1
	require.NoError(t, first.CreateProduct(ctx, product))
	updated := *product
	updated.ResourceVersion, updated.Generation, updated.Body = "2", 2, `{"accepted":"update"}`
	restore := scylla.FailMutationBeforeForTest(first, "project-product-legacy")
	err := first.UpdateProduct(ctx, &updated, "1")
	restore()
	require.Error(t, err)
	uid := mustProductUUID(t, product.UID)
	require.NoError(t, raw.Query("UPDATE products_by_key SET name='foreign',body='preserve' "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name, product.CreationTimestamp, uid).Exec())
	_, err = second.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.Error(t, err)
	var name, version, body string
	require.NoError(t, raw.Query("SELECT name,resource_version,body FROM products_by_key "+
		"WHERE namespace=? AND creation_timestamp=? AND uid=?", namespace.Name, product.CreationTimestamp, uid).
		Scan(&name, &version, &body))
	require.Equal(t, "foreign", name)
	require.Equal(t, "1", version)
	require.Equal(t, "preserve", body)
}

func TestProductMutationsFailClosedBeforeAuthorityCommit(t *testing.T) {
	tests := []struct {
		name   string
		action string
	}{
		{name: "create", action: "write-authoritative"},
		{name: "update", action: "update-authoritative"},
		{name: "status", action: "update-authoritative"},
		{name: "delete", action: "delete-authoritative"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, _, raw := newCoordinatedAlphaTestStores(t)
			ctx := t.Context()
			namespace := &datastore.Namespace{UID: newID(), Name: "mutation-failure-" + newID()}
			require.NoError(t, store.CreateNamespace(ctx, namespace))
			activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))

			product := newProduct(namespace.Name, "product-"+newID())
			product.ResourceVersion = "1"
			product.Generation = 1
			var before *datastore.Product
			if tt.name != "create" {
				require.NoError(t, store.CreateProduct(ctx, product))
				var err error
				before, err = store.GetProduct(ctx, product.UID)
				require.NoError(t, err)
			}

			restore := scylla.FailMutationBeforeForTest(store, tt.action)
			t.Cleanup(restore)
			var err error
			switch tt.name {
			case "create":
				err = store.CreateProduct(ctx, product)
			case "update":
				updated := *product
				updated.ResourceVersion = "2"
				updated.Generation = 2
				updated.Body = `{"source":"must-not-commit"}`
				err = store.UpdateProduct(ctx, &updated, product.ResourceVersion)
			case "status":
				observedGeneration := int64(2)
				_, err = store.UpdateProductStatus(ctx, namespace.Name, product.Name, datastore.ProductStatusPatch{
					ResourceVersion:    product.ResourceVersion,
					ObservedGeneration: &observedGeneration,
				})
			case "delete":
				err = store.DeleteProduct(ctx, product.UID)
			}
			require.Error(t, err, "the injected authority failure must be returned")
			recoverer, ok := store.(productMutationIntentRecoverer)
			require.True(t, ok)
			_, err = recoverer.RecoverProductMutationIntents(ctx, 32)
			require.NoError(t, err)

			ensureCertifiedProductCoverage(t, store)
			page, err := store.ListProducts(ctx, namespace.Name, datastore.PageParams{
				First: 10, NamespaceUID: namespace.UID,
			})
			require.NoError(t, err)
			if tt.name == "create" {
				require.Empty(t, page.Items, "failed creates must not remain visible")
				_, err = store.GetProductByName(ctx, namespace.Name, product.Name)
				require.ErrorIs(t, err, datastore.ErrNotFound, "failed creates must release their name reservation")
				return
			}

			require.Len(t, page.Items, 1)
			observed, err := store.GetProduct(ctx, product.UID)
			require.NoError(t, err)
			require.Equal(t, before.ResourceVersion, observed.ResourceVersion)
			require.Equal(t, before.Generation, observed.Generation)
			require.Equal(t, before.Body, observed.Body)
			require.Equal(t, before.Status, observed.Status)
		})
	}
}
