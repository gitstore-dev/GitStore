// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductNamespaceRetirementUnknownHolderFailsClosedAfterRestart(t *testing.T) {
	for _, nonempty := range []bool{false, true} {
		name := "empty-resume"
		if nonempty {
			name = "nonempty-rollback"
		}
		t.Run(name, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			ctx := t.Context()
			namespace := newRetirementRaceNamespace(t, writer)
			namespaceUID := mustProductUUID(t, namespace.UID)
			var product *datastore.Product
			if nonempty {
				product = newRetirementRaceProduct(namespace.Name)
				require.NoError(t, writer.CreateProduct(ctx, product))
			}

			var epoch int64
			require.NoError(t, raw.Query(
				"SELECT epoch FROM namespace_catalog_fences_by_uid WHERE uid=?",
				namespaceUID,
			).Consistency(gocql.Serial).Scan(&epoch))
			applied, err := raw.Query(
				"UPDATE namespace_catalog_fences_by_uid SET epoch=?,pending=1 "+
					"WHERE uid=? IF epoch=? AND pending=0 AND owner_operation=?",
				epoch+1, namespaceUID, epoch, nil,
			).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			require.NoError(t, err)
			require.True(t, applied)

			for shard := int8(0); shard < 64; shard++ {
				state := "TERMINATING"
				if !nonempty && shard < 18 {
					state = "RETIRED"
				}
				if nonempty && shard == productNamespaceShardForTest(product.UID) {
					continue
				}
				var generation int64
				require.NoError(t, raw.Query(
					"SELECT fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
					namespaceUID, shard,
				).Consistency(gocql.Serial).Scan(&generation))
				applied, err = raw.Query(
					"UPDATE products_by_namespace_uid_shard SET namespace_state=?,fence_generation=?,lifecycle_operation_id=? "+
						"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
					state, generation+1, namespace.UID, namespaceUID, shard, generation,
				).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
				require.NoError(t, err)
				require.True(t, applied)
			}
			require.NoError(t, writer.Close())

			restarted := open()
			_, err = restarted.ListProducts(ctx, namespace.Name, datastore.PageParams{
				First: 10, NamespaceUID: namespace.UID,
			})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			maintenance := restarted.(datastore.NamespaceBucketProjectionMaintenanceCapable).
				NamespaceBucketProjectionMaintenanceStore()
			complete := false
			for turn := 0; turn < 8 && !complete; turn++ {
				turnCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				complete, err = maintenance.MaintainNamespaceBucketProjection(turnCtx)
				cancel()
				require.NoError(t, err)
			}
			require.True(t, complete, "automatic maintenance must complete a bounded discovery sweep")
			recovery := restarted.(interface {
				RecoverProductVariantNamespaceFences(context.Context, int, int, string) (*datastore.ProductVariantNamespaceFenceRecoveryPage, error)
			})
			var held error
			for shard := 0; shard < 64; shard++ {
				turnCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				page, err := recovery.RecoverProductVariantNamespaceFences(turnCtx, shard, 1, "")
				cancel()
				require.NoError(t, err)
				for _, item := range page.Items {
					held = errors.Join(held, item.Err)
				}
			}
			require.ErrorIs(t, held, datastore.ErrRepairRequired,
				"the existing owned-catalog worker cannot attribute a crashed nil-owner reservation to Namespace retirement")

			current, err := restarted.GetNamespace(ctx, namespace.UID)
			require.NoError(t, err, "unattributed ownership must not authorize Namespace deletion")
			require.Nil(t, current.DeletionTimestamp)
			_, err = restarted.ListProducts(ctx, namespace.Name, datastore.PageParams{
				First: 10, NamespaceUID: namespace.UID,
			})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			var pending int64
			var owner *string
			require.NoError(t, raw.Query(
				"SELECT pending,owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", namespaceUID,
			).Consistency(gocql.Serial).Scan(&pending, &owner))
			require.Equal(t, int64(1), pending)
			require.Nil(t, owner, "recovery must not invent ownership for a potentially live catalog writer")
		})
	}
}

func recoverAutomaticNamespaceSweep(t *testing.T, store datastore.Datastore) {
	t.Helper()
	recovery := store.(interface {
		RecoverProductVariantNamespaceFences(context.Context, int, int, string) (*datastore.ProductVariantNamespaceFenceRecoveryPage, error)
	})
	for pass := 0; pass < 4; pass++ {
		held := false
		for shard := 0; shard < 64; shard++ {
			cursor := ""
			for turn := 0; turn < 8; turn++ {
				turnCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				page, err := recovery.RecoverProductVariantNamespaceFences(turnCtx, shard, 1, cursor)
				cancel()
				require.NoError(t, err)
				for _, item := range page.Items {
					if item.Err != nil {
						require.True(t, errors.Is(item.Err, datastore.ErrConflict) || errors.Is(item.Err, datastore.ErrProjectionNotReady),
							"automatic recovery must retain only retryable held work, got %v", item.Err)
						held = true
					}
				}
				cursor = page.NextCursor
				if cursor == "" {
					break
				}
			}
			require.Empty(t, cursor, "bounded recovery must exhaust the isolated fixture's discovery pages")
		}
		if !held {
			return
		}
	}
	t.Fatal("automatic retirement did not settle within four bounded discovery sweeps")
}

func TestProductNamespaceRetirementAutomaticallyRecoversAfterRestart(t *testing.T) {
	for _, action := range []string{"namespace-retirement-stage", "namespace-retirement-retire", "namespace-retirement-before-delete"} {
		t.Run(action, func(t *testing.T) {
			writer, raw, open := restartableProductStores(t)
			namespace := newRetirementRaceNamespace(t, writer)
			restore := scylla.FailMutationBeforeForTest(writer, action)
			err := writer.DeleteNamespace(t.Context(), namespace.UID)
			restore()
			require.Error(t, err)
			var pending int64
			var owner string
			require.NoError(t, raw.Query(
				"SELECT pending,owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?",
				mustProductUUID(t, namespace.UID),
			).Consistency(gocql.Serial).Scan(&pending, &owner))
			require.Equal(t, int64(1), pending)
			require.Contains(t, owner, "namespace-retirement-v1:")
			require.NoError(t, writer.Close())
			restarted := open()
			_, err = restarted.ListProducts(t.Context(), namespace.Name, datastore.PageParams{
				First: 10, NamespaceUID: namespace.UID,
			})
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			recoverAutomaticNamespaceSweep(t, restarted)
			_, err = restarted.GetNamespace(t.Context(), namespace.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
			replacement := &datastore.Namespace{UID: newID(), Name: namespace.Name}
			require.NoError(t, restarted.CreateNamespace(t.Context(), replacement))
			recoverAutomaticNamespaceSweep(t, restarted)
			current, err := restarted.GetNamespace(t.Context(), replacement.UID)
			require.NoError(t, err)
			require.Equal(t, replacement.UID, current.UID)
		})
	}
}

func TestProductNamespaceAutomaticRecoveryFencesLiveRetirementAndPreservesAcceptedCreate(t *testing.T) {
	retirer, raw, open := restartableProductStores(t)
	writer := open()
	namespace := newRetirementRaceNamespace(t, retirer)
	product := newRetirementRaceProduct(namespace.Name)
	for productNamespaceShardForTest(product.UID) == 0 {
		product = newRetirementRaceProduct(namespace.Name)
	}
	pausedProduct, resumeProduct := make(chan struct{}), make(chan struct{})
	var productOnce sync.Once
	releaseProduct := func() { productOnce.Do(func() { close(resumeProduct) }) }
	defer releaseProduct()
	productDone := make(chan error, 1)
	restoreProduct := scylla.RunMutationBeforeForTest(writer, "insert-product-namespace-uid-authority", func() {
		close(pausedProduct)
		<-resumeProduct
	})
	defer restoreProduct()
	go func() { productDone <- writer.CreateProduct(t.Context(), product) }()
	select {
	case <-pausedProduct:
	case <-time.After(30 * time.Second):
		t.Fatal("Product writer did not pause")
	}
	pausedRetirement, resumeRetirement := make(chan struct{}), make(chan struct{})
	var retirementOnce sync.Once
	releaseRetirement := func() { retirementOnce.Do(func() { close(resumeRetirement) }) }
	defer releaseRetirement()
	retirementDone := make(chan error, 1)
	restoreRetirement := scylla.RunMutationBeforeForTest(retirer, "namespace-retirement-stage", func() {
		close(pausedRetirement)
		<-resumeRetirement
	})
	defer restoreRetirement()
	go func() { retirementDone <- retirer.DeleteNamespace(t.Context(), namespace.UID) }()
	select {
	case <-pausedRetirement:
	case <-time.After(30 * time.Second):
		releaseProduct()
		t.Fatal("Namespace retirement did not pause")
	}
	releaseProduct()
	require.NoError(t, <-productDone)
	recovery := open()
	recoverAutomaticNamespaceSweep(t, recovery)
	releaseRetirement()
	require.ErrorIs(t, <-retirementDone, datastore.ErrConflict)
	page, err := recovery.ListProducts(t.Context(), namespace.Name, datastore.PageParams{
		First: 10, NamespaceUID: namespace.UID,
	})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.Equal(t, product.UID, page.Items[0].UID)
	applied, err := raw.Query("DELETE FROM namespaces_by_uid WHERE uid=? IF resource_version=?",
		mustProductUUID(t, namespace.UID), namespace.ResourceVersion,
	).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.False(t, applied, "the old deleter's already-issued resource-version CAS must be fenced")
}

func TestProductNamespaceConcurrentAutomaticRecoveryDoesNotRestoreRetiredBarriers(t *testing.T) {
	writer, raw, open := restartableProductStores(t)
	namespace := newRetirementRaceNamespace(t, writer)
	restore := scylla.FailMutationBeforeForTest(writer, "namespace-retirement-stage")
	require.Error(t, writer.DeleteNamespace(t.Context(), namespace.UID))
	restore()
	require.NoError(t, writer.Close())
	first, second := open(), open()
	paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	restore = scylla.RunMutationBeforeForTest(first, "namespace-retirement-stage", func() {
		close(paused)
		<-resume
	})
	defer restore()
	go func() {
		defer close(done)
		recoverAutomaticNamespaceSweep(t, first)
	}()
	select {
	case <-paused:
	case <-done:
		t.Fatal("first recovery did not reach its staged barrier")
	case <-time.After(30 * time.Second):
		t.Fatal("first recovery did not pause")
	}

	recoverAutomaticNamespaceSweep(t, second)
	replacement := &datastore.Namespace{UID: newID(), Name: namespace.Name}
	require.NoError(t, second.CreateNamespace(t.Context(), replacement))
	release()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("revoked recovery did not finish bounded discovery")
	}
	current, err := second.GetNamespace(t.Context(), replacement.UID)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.UID)
	for shard := int8(0); shard < 64; shard++ {
		var state string
		require.NoError(t, raw.Query(
			"SELECT namespace_state FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
			mustProductUUID(t, namespace.UID), shard,
		).Consistency(gocql.Serial).Scan(&state))
		require.Equal(t, "RETIRED", state, "a duplicate recovery must not reopen a peer's retired shard")
	}
}

func recoverNamespaceRetirementItem(ctx context.Context, store datastore.Datastore, uid string) error {
	recovery := store.(interface {
		RecoverProductVariantNamespaceFences(context.Context, int, int, string) (*datastore.ProductVariantNamespaceFenceRecoveryPage, error)
	})
	for shard := 0; shard < 64; shard++ {
		cursor := ""
		for turn := 0; turn < 8; turn++ {
			page, err := recovery.RecoverProductVariantNamespaceFences(ctx, shard, 1, cursor)
			if err != nil {
				return err
			}
			for _, item := range page.Items {
				if item.Fence.NamespaceUID == uid {
					return item.Err
				}
			}
			cursor = page.NextCursor
			if cursor == "" {
				break
			}
		}
	}
	return datastore.ErrNotFound
}

func seedLegacyZeroNamespaceBirth(t *testing.T, raw *gocql.Session, namespaceUID string) {
	t.Helper()
	uid := mustProductUUID(t, namespaceUID)
	var existing time.Time
	require.NoError(t, raw.Query(
		"SELECT creation_timestamp FROM namespaces_by_uid WHERE uid=?", uid,
	).Consistency(gocql.Serial).Scan(&existing))
	require.False(t, existing.IsZero(), "CreateNamespace should have assigned a birth timestamp")

	legacyBirth := time.Time{}
	oldBucket := existing.UTC().Format("2006-01")
	require.NoError(t, raw.Query(
		"DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		oldBucket, existing, uid,
	).Exec())
	require.NoError(t, raw.Query(
		"UPDATE namespaces_by_uid SET creation_timestamp=? WHERE uid=?",
		legacyBirth, uid,
	).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?)",
		legacyBirth.UTC().Format("2006-01"), legacyBirth, uid,
	).Exec())

	var stored time.Time
	require.NoError(t, raw.Query(
		"SELECT creation_timestamp FROM namespaces_by_uid WHERE uid=?", uid,
	).Consistency(gocql.Serial).Scan(&stored))
	require.True(t, stored.IsZero(), "the legacy-zero test seed must be persisted")
	var indexed gocql.UUID
	require.NoError(t, raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		legacyBirth.UTC().Format("2006-01"), legacyBirth, uid,
	).Consistency(gocql.Serial).Scan(&indexed))
	require.Equal(t, uid, indexed, "the zero-birth listing row must be persisted")
}

func TestProductNamespaceRecoveryAbortsConcurrentNamespaceUpdate(t *testing.T) {
	for _, scenario := range []struct {
		name        string
		duplicate   bool
		abortUpdate bool
	}{
		{name: "single-actor"},
		{name: "duplicate-actor", duplicate: true},
		{name: "abort-version-update", abortUpdate: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			writer, raw, open := restartableCoordinatedAlphaTestStores(t)
			ctx := t.Context()
			var namespace *datastore.Namespace
			if scenario.duplicate {
				namespace = &datastore.Namespace{UID: newID(), Name: "namespace-version-update-" + newID()}
				require.NoError(t, writer.CreateNamespace(ctx, namespace))
				seedLegacyZeroNamespaceBirth(t, raw, namespace.UID)
				activateProductNamespaceFences(t, raw, mustProductUUID(t, namespace.UID))
				current, err := writer.GetNamespace(ctx, namespace.UID)
				require.NoError(t, err)
				require.True(t, current.CreationTimestamp.IsZero(), "preserve the existing datastore's accepted identity")
			} else {
				namespace = newRetirementRaceNamespace(t, writer)
			}
			uid := mustProductUUID(t, namespace.UID)
			restore := scylla.FailMutationBeforeForTest(writer, "namespace-retirement-stage")
			require.Error(t, writer.DeleteNamespace(ctx, namespace.UID))
			restore()
			var stagedGeneration, activeGeneration int64
			var stagedToken string
			require.NoError(t, raw.Query(
				"SELECT fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
				uid, int8(0),
			).Consistency(gocql.Serial).Scan(&stagedGeneration, &stagedToken))
			require.NoError(t, raw.Query(
				"SELECT fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
				uid, int8(1),
			).Consistency(gocql.Serial).Scan(&activeGeneration))
			require.NoError(t, writer.Close())
			recovery, updater := open(), open()
			restoreAbortFailure := func() {}
			if scenario.abortUpdate {
				restoreAbortFailure = scylla.FailMutationBeforeForTest(recovery, "namespace-retirement-abort-fenced")
			}
			defer restoreAbortFailure()
			paused, resume := make(chan struct{}), make(chan struct{})
			var releaseOnce, pauseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(resume) }) }
			defer release()
			restore = scylla.RunMutationBeforeForTest(recovery, "namespace-retirement-version-fence", func() {
				pauseOnce.Do(func() {
					close(paused)
					<-resume
				})
			})
			defer restore()
			done := make(chan error, 1)
			go func() { done <- recoverNamespaceRetirementItem(ctx, recovery, namespace.UID) }()
			select {
			case <-paused:
			case err := <-done:
				t.Fatalf("recovery did not pause: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("recovery did not durably select its fence")
			}
			var owner string
			require.NoError(t, raw.Query(
				"SELECT owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", uid,
			).Consistency(gocql.Serial).Scan(&owner))
			var operation struct {
				Recovered       bool   `json:"recovered"`
				Phase           string `json:"phase"`
				RecoveryVersion string `json:"recovery_version"`
				AbortVersion    string `json:"abort_version"`
			}
			require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(owner, "namespace-retirement-v1:")), &operation))
			require.True(t, operation.Recovered)
			require.Equal(t, "FENCING", operation.Phase)

			current, err := updater.GetNamespace(ctx, namespace.UID)
			require.NoError(t, err)
			expected := current.ResourceVersion
			version, ok := new(big.Int).SetString(expected, 10)
			require.True(t, ok)
			current.ResourceVersion = version.Add(version, big.NewInt(1)).String()
			current.Title = "accepted concurrent update"
			require.NoError(t, updater.UpdateNamespace(ctx, current, expected))
			if scenario.duplicate {
				require.ErrorIs(t, recoverNamespaceRetirementItem(ctx, updater, namespace.UID), datastore.ErrConflict)
			} else {
				release()
				require.ErrorIs(t, <-done, datastore.ErrConflict)
			}
			if scenario.abortUpdate {
				restore()
				restoreAbortFailure()
				current, err = updater.GetNamespace(ctx, namespace.UID)
				require.NoError(t, err)
				require.Equal(t, operation.AbortVersion, current.ResourceVersion)
				expected = current.ResourceVersion
				version, ok = new(big.Int).SetString(expected, 10)
				require.True(t, ok)
				current.ResourceVersion = version.Add(version, big.NewInt(1)).String()
				require.NoError(t, updater.UpdateNamespace(ctx, current, expected))
			}
			recoverAutomaticNamespaceSweep(t, updater)
			current, err = updater.GetNamespace(ctx, namespace.UID)
			require.NoError(t, err)
			require.Equal(t, "accepted concurrent update", current.Title)
			ensureCertifiedProductCoverage(t, updater)
			page, err := updater.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
			require.NoError(t, err, "an accepted Namespace update must automatically restore Product availability")
			require.Empty(t, page.Items)
			product := newRetirementRaceProduct(namespace.Name)
			require.NoError(t, updater.CreateProduct(ctx, product))
			if scenario.duplicate {
				release()
				require.ErrorIs(t, <-done, datastore.ErrConflict)
			}
			for _, staleVersion := range []string{namespace.ResourceVersion, operation.RecoveryVersion} {
				applied, err := raw.Query("DELETE FROM namespaces_by_uid WHERE uid=? IF resource_version=?",
					uid, staleVersion,
				).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
				require.NoError(t, err)
				require.False(t, applied, "every revoked actor's delayed Namespace delete must be fenced")
			}
			applied, err := raw.Query("UPDATE namespaces_by_uid SET resource_version=? WHERE uid=? IF resource_version=?",
				operation.RecoveryVersion, uid, namespace.ResourceVersion,
			).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			require.NoError(t, err)
			require.False(t, applied, "a delayed recovery version CAS must not reenable a stale delete")
			applied, err = raw.Query(
				"UPDATE products_by_namespace_uid_shard SET namespace_state='RETIRED' WHERE namespace_uid=? AND shard=? "+
					"IF namespace_state='TERMINATING' AND fence_generation=? AND lifecycle_operation_id=?",
				uid, int8(0), stagedGeneration, stagedToken,
			).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			require.NoError(t, err)
			require.False(t, applied, "a delayed retirement CAS must not close restored barriers")
			applied, err = raw.Query(
				"UPDATE products_by_namespace_uid_shard SET namespace_state='TERMINATING',fence_generation=?,lifecycle_operation_id=? "+
					"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
				activeGeneration+1, stagedToken, uid, int8(1), activeGeneration,
			).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			require.NoError(t, err)
			require.False(t, applied, "even untouched ACTIVE shards must reject a revoked actor's delayed staging CAS")
			ensureCertifiedProductCoverage(t, updater)
			page, err = updater.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, product.UID, page.Items[0].UID)
		})
	}
}

func TestProductNamespaceAbortDrainsLiveHolderBeforeClosing(t *testing.T) {
	for _, lateAck := range []bool{false, true} {
		name := "stage-after-recovery"
		if lateAck {
			name = "stage-committed-before-restart-late-ack"
		}
		t.Run(name, func(t *testing.T) {
			retirer, raw, open := restartableProductStores(t)
			creator := open()
			ctx := t.Context()
			namespace := newRetirementRaceNamespace(t, retirer)
			uid := mustProductUUID(t, namespace.UID)
			product := newRetirementRaceProduct(namespace.Name)
			for productNamespaceShardForTest(product.UID) == 0 {
				product = newRetirementRaceProduct(namespace.Name)
			}
			shard := productNamespaceShardForTest(product.UID)
			paused, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(resume) }) }
			defer release()
			restore := scylla.RunMutationAfterForTest(creator, "insert-product-namespace-uid-authority", func() {
				close(paused)
				<-resume
			})
			defer restore()
			created := make(chan error, 1)
			go func() { created <- creator.CreateProduct(ctx, product) }()
			select {
			case <-paused:
			case err := <-created:
				t.Fatalf("Product create did not retain its live holder: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("Product authority did not commit")
			}
			var generation int64
			var holder string
			require.NoError(t, raw.Query(
				"SELECT fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
				uid, shard,
			).Consistency(gocql.Serial).Scan(&generation, &holder))
			require.NotEmpty(t, holder)
			var operation struct {
				Token string `json:"token"`
			}
			restoreRetirement := scylla.RunMutationBeforeForTest(retirer, "namespace-retirement-abort-fenced", func() {
				var owner string
				require.NoError(t, raw.Query(
					"SELECT owner_operation FROM namespace_catalog_fences_by_uid WHERE uid=?", uid,
				).Consistency(gocql.Serial).Scan(&owner))
				require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(owner, "namespace-retirement-v1:")), &operation))
			})
			defer restoreRetirement()
			require.ErrorIs(t, retirer.DeleteNamespace(ctx, namespace.UID), datastore.ErrNamespaceNotEmpty)
			require.NotEmpty(t, operation.Token)
			var pending int64
			require.NoError(t, raw.Query(
				"SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?", uid,
			).Consistency(gocql.Serial).Scan(&pending))
			t.Logf("Namespace abort pending=%d while accepted Product holds generation=%d token=%s", pending, generation, holder)
			release()
			require.NoError(t, <-created, "abort must preserve the live Product's accepted authority and release path")

			stage := func() (bool, error) {
				return raw.Query(
					"UPDATE products_by_namespace_uid_shard SET namespace_state='TERMINATING',fence_generation=?,lifecycle_operation_id=? "+
						"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
					generation+1, operation.Token, uid, shard, generation,
				).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			}
			ack, releaseAck := make(chan struct{}), make(chan struct{})
			var ackOnce sync.Once
			unblockAck := func() { ackOnce.Do(func() { close(releaseAck) }) }
			defer unblockAck()
			if lateAck {
				require.Equal(t, int64(1), pending, "a live holder must retain durable abort ownership")
				committed := make(chan bool, 1)
				stageError := make(chan error, 1)
				go func() {
					applied, err := stage()
					stageError <- err
					committed <- applied
					<-releaseAck
					close(ack)
				}()
				require.NoError(t, <-stageError)
				require.True(t, <-committed, "the old same-generation staging request can commit after holder release")
			}
			require.NoError(t, creator.Close())
			require.NoError(t, retirer.Close())
			restarted := open()
			recoverAutomaticNamespaceSweep(t, restarted)
			if lateAck {
				unblockAck()
				<-ack
			} else {
				applied, err := stage()
				require.NoError(t, err)
				require.False(t, applied, "abort must refence a drained holder before closing, not skip its generation")
			}
			page, err := restarted.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, product.UID, page.Items[0].UID)
			require.NoError(t, raw.Query(
				"SELECT pending FROM namespace_catalog_fences_by_uid WHERE uid=?", uid,
			).Consistency(gocql.Serial).Scan(&pending))
			require.Zero(t, pending)
			state, currentHolder := "", ""
			var currentGeneration int64
			require.NoError(t, raw.Query(
				"SELECT namespace_state,fence_generation,lifecycle_operation_id FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
				uid, shard,
			).Consistency(gocql.Serial).Scan(&state, &currentGeneration, &currentHolder))
			require.Equal(t, "ACTIVE", state)
			require.Empty(t, currentHolder)
			require.Greater(t, currentGeneration, generation)
		})
	}
}
