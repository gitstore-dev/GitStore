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

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductNamespaceRealTranslationWriters(t *testing.T) {
	for _, kind := range []string{"create", "update"} {
		t.Run(kind, func(t *testing.T) {
			writer, raw, open := restartableCoordinatedAlphaTestStores(t)
			retirer := open()
			ctx := t.Context()
			source := newTranslationCreationSource(t, writer)
			namespace, err := writer.GetNamespaceByName(ctx, source.Namespace)
			require.NoError(t, err)
			parent := newProduct(namespace.Name, "laptop")
			parent.ResourceVersion, parent.Generation = "1", 1
			require.NoError(t, writer.CreateProduct(ctx, parent))
			translation := writer.(translationMutationStore)
			action := "insert-translation-source"
			if kind == "update" {
				require.NoError(t, translation.CreateTranslation(ctx, source))
				binding, err := translation.GetTranslationBinding(ctx, source.UID)
				require.NoError(t, err)
				binding.ResourceVersion, binding.Epochs[0].BoundUID = "2", parent.UID
				require.NoError(t, translation.CompareAndSwapTranslationBinding(ctx, binding, "1"))
				source.ResourceVersion, source.Generation = "2", 2
				source.Body, source.RawSource = "Updated accepted translation", []byte("Updated accepted translation")
				action = "update-translation-source"
			}
			paused, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(resume) }) }
			defer release()
			restore := scylla.RunMutationBeforeForTest(writer, action, func() {
				close(paused)
				<-resume
			})
			defer restore()
			done := make(chan error, 1)
			go func() {
				if kind == "create" {
					done <- translation.CreateTranslation(ctx, source)
				} else {
					done <- translation.UpdateTranslation(ctx, source, "1")
				}
			}()
			select {
			case <-paused:
			case err := <-done:
				t.Fatalf("real Translation writer did not reach %s: %v", action, err)
			case <-time.After(30 * time.Second):
				t.Fatal("Translation writer did not pause")
			}
			require.ErrorIs(t, retirer.DeleteNamespace(ctx, namespace.UID), datastore.ErrConflict)
			for shard := int8(0); shard < 64; shard++ {
				var state string
				require.NoError(t, raw.Query(
					"SELECT namespace_state FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
					mustProductUUID(t, namespace.UID), shard,
				).Scan(&state))
				require.Equal(t, "ACTIVE", state, "held Translation publication must exclude shard retirement")
			}
			release()
			require.NoError(t, <-done)
			accepted, err := retirer.(translationMutationStore).GetTranslation(ctx, source.UID)
			require.NoError(t, err)
			require.Equal(t, namespace.UID, accepted.NamespaceID)
			require.Equal(t, source.ResourceVersion, accepted.ResourceVersion)
			require.Equal(t, source.Body, accepted.Body)
			if kind == "update" {
				binding, err := retirer.(translationMutationStore).GetTranslationBinding(ctx, source.UID)
				require.NoError(t, err)
				require.Equal(t, parent.UID, binding.Epochs[0].BoundUID)
				require.Equal(t, namespace.UID, binding.Epochs[0].Target.NamespaceUID)
			}
			require.NoError(t, writer.Close())
			require.NoError(t, retirer.Close())
			restarted := open()
			current, err := restarted.(translationMutationStore).GetTranslation(ctx, source.UID)
			require.NoError(t, err)
			require.Equal(t, accepted, current)
			ensureCertifiedProductCoverage(t, restarted)
			page, err := restarted.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			require.Equal(t, parent.UID, page.Items[0].UID)
		})
	}
}

func TestProductNamespaceRejectsDelayedTranslationAfterRecreation(t *testing.T) {
	writer, _, open := restartableProductStores(t)
	ctx := t.Context()
	source := newTranslationCreationSource(t, writer)
	namespace, err := writer.GetNamespaceByName(ctx, source.Namespace)
	require.NoError(t, err)
	parent := newProduct(namespace.Name, "laptop")
	parent.ResourceVersion, parent.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, parent))
	translation := writer.(translationMutationStore)
	require.NoError(t, translation.CreateTranslation(ctx, source))
	staleReplica := open().(translationMutationStore)
	delayed := *source
	delayed.ResourceVersion, delayed.Generation = "2", 2
	delayed.Body = "must not commit to the retired incarnation"
	require.NoError(t, writer.DeleteProduct(ctx, parent.UID))
	require.NoError(t, writer.DeleteNamespace(ctx, namespace.UID))
	require.NoError(t, writer.Close())
	restarted := open()
	replacement := &datastore.Namespace{UID: newID(), Name: namespace.Name}
	require.NoError(t, restarted.CreateNamespace(ctx, replacement))
	require.NotEqual(t, namespace.UID, replacement.UID)
	after := restarted.(translationMutationStore)
	require.ErrorIs(t, staleReplica.UpdateTranslation(ctx, &delayed, "1"), datastore.ErrConflict)
	_, err = staleReplica.UpdateTranslationStatus(ctx, source.UID, "1", json.RawMessage(
		`{"observedGeneration":1,"lastAppliedRevision":"main@sha1:accepted","conditions":[]}`,
	))
	require.ErrorIs(t, err, datastore.ErrConflict)
	binding, err := staleReplica.GetTranslationBinding(ctx, source.UID)
	require.NoError(t, err)
	binding.ResourceVersion, binding.Epochs[0].BoundUID = "2", parent.UID
	require.ErrorIs(t, staleReplica.CompareAndSwapTranslationBinding(ctx, binding, "1"), datastore.ErrConflict)
	_, err = after.GetTranslationByName(ctx, replacement.Name, source.Name)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	current, err := after.GetTranslation(ctx, source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current, "rejected old-UID writers must not mutate retained Translation authority")
}

func TestProductNamespaceRetirementBlocksRealTranslationWriters(t *testing.T) {
	writer, raw, open := restartableCoordinatedAlphaTestStores(t)
	retirer := open()
	ctx := t.Context()
	source := newTranslationCreationSource(t, writer)
	namespace, err := writer.GetNamespaceByName(ctx, source.Namespace)
	require.NoError(t, err)
	parent := newProduct(namespace.Name, "laptop")
	for productNamespaceShardForTest(parent.UID) <= 1 {
		parent = newProduct(namespace.Name, "laptop")
	}
	parent.ResourceVersion, parent.Generation = "1", 1
	require.NoError(t, writer.CreateProduct(ctx, parent))
	translation := writer.(translationMutationStore)
	require.NoError(t, translation.CreateTranslation(ctx, source))
	uid := mustProductUUID(t, namespace.UID)
	var generation int64
	require.NoError(t, raw.Query(
		"SELECT fence_generation FROM products_by_namespace_uid_shard WHERE namespace_uid=? AND shard=?",
		uid, int8(0),
	).Consistency(gocql.Serial).Scan(&generation))
	applied, err := raw.Query(
		"UPDATE products_by_namespace_uid_shard SET namespace_state='TERMINATING',fence_generation=?,lifecycle_operation_id=? "+
			"WHERE namespace_uid=? AND shard=? IF namespace_state='ACTIVE' AND fence_generation=? AND lifecycle_operation_id=''",
		generation+1, namespace.UID, uid, int8(0), generation,
	).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)
	paused, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	defer release()
	var pauseOnce sync.Once
	restore := scylla.RunMutationBeforeForTest(retirer, "namespace-retirement-stage", func() {
		pauseOnce.Do(func() {
			close(paused)
			<-resume
		})
	})
	defer restore()
	done := make(chan error, 1)
	go func() { done <- retirer.DeleteNamespace(ctx, namespace.UID) }()
	select {
	case <-paused:
	case err := <-done:
		t.Fatalf("retirement did not establish its owned barrier: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("retirement did not pause")
	}
	delayed := *source
	delayed.ResourceVersion, delayed.Generation, delayed.Body = "2", 2, "must not publish through a retirement barrier"
	updateCtx, cancelUpdate := context.WithTimeout(ctx, 250*time.Millisecond)
	require.ErrorIs(t, translation.UpdateTranslation(updateCtx, &delayed, "1"), context.DeadlineExceeded)
	cancelUpdate()
	birth := *source
	birth.UID, birth.Name = newID(), "must-not-publish"
	createCtx, cancelCreate := context.WithTimeout(ctx, 250*time.Millisecond)
	require.ErrorIs(t, translation.CreateTranslation(createCtx, &birth), context.DeadlineExceeded)
	cancelCreate()
	current, err := translation.GetTranslation(ctx, source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current)
	release()
	require.ErrorIs(t, <-done, datastore.ErrNamespaceNotEmpty)
	require.NoError(t, writer.Close())
	require.NoError(t, retirer.Close())
	restarted := open()
	recoverAutomaticNamespaceSweep(t, restarted)
	current, err = restarted.(translationMutationStore).GetTranslation(ctx, source.UID)
	require.NoError(t, err)
	require.Equal(t, namespace.UID, current.NamespaceID)
	require.Equal(t, source, current)
	ensureCertifiedProductCoverage(t, restarted)
	page, err := restarted.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
}

func TestProductNamespaceNativeStatusRejectionDoesNotPrepareRecoverableMutation(t *testing.T) {
	writer, _, open := restartableProductStores(t)
	reader := open()
	ctx := t.Context()
	namespace := newRetirementRaceNamespace(t, writer)
	parent := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, writer.CreateProduct(ctx, parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	initial := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1,
		Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, writer, nil, initial))
	covered := *initial
	covered.Epoch, covered.BlockingCount = 2, 1
	covered.CoverageEpoch, covered.CoveragePhase = uuid.NewString(), datastore.ProductVariantRelationServing
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, writer, initial, &covered))
	storedHead, err := scylla.ReadProductVariantRelationHeadForTest(ctx, writer, key)
	require.NoError(t, err)
	patch := datastore.ProductStatusPatch{ResourceVersion: "1", Resolved: &catalog.ResolvedProductDefinition{
		VariantSummary: &catalog.VariantSummaryDefinition{Total: 1, Unavailable: 1},
	}}
	_, err = writer.UpdateProductStatus(ctx, namespace.Name, parent.Name, patch)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	page, err := reader.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	require.NoError(t, writer.Close())
	require.NoError(t, reader.Close())
	restarted := open()
	recovered, err := restarted.(productMutationIntentRecoverer).RecoverProductMutationIntents(ctx, 32)
	require.NoError(t, err)
	head, err := scylla.ReadProductVariantRelationHeadForTest(ctx, restarted, key)
	require.NoError(t, err)
	actual, readErr := restarted.GetProduct(ctx, parent.UID)
	t.Logf("rejected native status: recovered=%d, native head=%s/%s, Product read error=%v", recovered, head.Phase, head.ResourceVersion, readErr)
	require.NoError(t, readErr)
	require.Equal(t, "1", actual.ResourceVersion)
	require.Equal(t, parent.Status, actual.Status)
	require.Equal(t, 0, recovered)
	require.Equal(t, storedHead, head)
	page, err = restarted.ListProducts(ctx, namespace.Name, datastore.PageParams{First: 10, NamespaceUID: namespace.UID})
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
}

func TestProductParentStatusUsesAuthorityNamespaceUID(t *testing.T) {
	writer, _, _ := restartableProductStores(t)
	ctx := t.Context()
	namespace := newRetirementRaceNamespace(t, writer)
	foreign := newRetirementRaceNamespace(t, writer)
	parent := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, writer.CreateProduct(ctx, parent))
	key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
	head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 1,
		Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1"}
	require.NoError(t, scylla.CompareProductVariantRelationHeadForTest(ctx, writer, nil, head))
	current, err := writer.GetProduct(ctx, parent.UID)
	require.NoError(t, err)
	current.TranslationTargetSource.NamespaceUID = foreign.UID

	require.ErrorIs(t, scylla.PrepareProductVariantParentStatusForTest(ctx, writer, current, current), datastore.ErrProjectionNotReady)
}

func TestProductDeleteAdvancesTranslationSourceEpoch(t *testing.T) {
	writer, _, open := restartableProductStores(t)
	reader := open()
	ctx := t.Context()
	namespace := newRetirementRaceNamespace(t, writer)
	product := newRetirementRaceProduct(namespace.Name)
	require.NoError(t, writer.CreateProduct(ctx, product))
	clock := reader.(datastore.TranslationTargetMutationEpochStore)
	before, err := clock.ReadTranslationTargetMutationEpoch(ctx, namespace.UID)
	require.NoError(t, err)
	require.NoError(t, writer.DeleteProduct(ctx, product.UID))
	after, err := clock.ReadTranslationTargetMutationEpoch(ctx, namespace.UID)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
}
