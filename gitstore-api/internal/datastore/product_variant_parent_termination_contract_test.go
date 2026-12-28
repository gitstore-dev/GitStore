// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestProductVariantTerminatingHeadNeedsVerifiedEmptyRemovalProof(t *testing.T) {
	head, _, _ := variantRelationFixture()
	head.Phase = datastore.ProductVariantRelationTerminating
	require.False(t, datastore.ProductVariantRelationBlocksDeletion(head))
	head.BlockingCount = 1
	require.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
	head.BlockingCount = 0
	head.CoveragePhase = ""
	require.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
	head.CoveragePhase = datastore.ProductVariantRelationServing
	head.OperationID = "retained-operation"
	require.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
	head.OperationID = ""
	head.Intent = json.RawMessage(`{}`)
	require.True(t, datastore.ProductVariantRelationBlocksDeletion(head))
}

func TestProductVariantParentTerminationConcurrentWritersPreserveBlockers(t *testing.T) {
	store, _, parent, head := attachedVariantStatusFixture(t, `{}`, `[]`)
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	start := make(chan struct{})
	results := make(chan error, 2)
	var writers sync.WaitGroup
	for range 2 {
		writers.Go(func() {
			<-start
			_, err := store.(datastore.ProductLifecycleStore).MarkProductTerminating(t.Context(), parent.UID,
				parent.ResourceVersion, "", time.Now())
			results <- err
		})
	}
	close(start)
	writers.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrConflict)
		}
	}
	require.Equal(t, 1, successes)
	current, err := store.(datastore.ProductVariantRelationStore).GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	require.Equal(t, head.Epoch+1, current.Epoch)
	require.Equal(t, head.BlockingCount, current.BlockingCount)
	require.Equal(t, datastore.ProductVariantRelationTerminating, current.Phase)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, before.HighWater+1, after.HighWater)
}

func TestProductVariantBlockersAllowVisibleParentTerminationButNotRemoval(t *testing.T) {
	store, source, parent, head := attachedVariantStatusFixture(t, `{}`, `[]`)
	lifecycle := store.(datastore.ProductLifecycleStore)
	relations := store.(datastore.ProductVariantRelationStore)
	ready, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID,
		parentStatusPatch(t, source, parent, true))
	require.NoError(t, err)
	terminating, err := lifecycle.MarkProductTerminating(t.Context(), parent.UID, parent.ResourceVersion,
		"catalog.gitstore.dev/product-finalizer", time.Now())
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	currentHead, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationTerminating, currentHead.Phase)
	require.Equal(t, head.BlockingCount, currentHead.BlockingCount)
	require.Equal(t, head.CoveragePhase, currentHead.CoveragePhase)
	require.Equal(t, terminating.ResourceVersion, currentHead.ResourceVersion)
	require.ErrorIs(t, lifecycle.CompleteProductDeletion(t.Context(), parent.UID, terminating.ResourceVersion), datastore.ErrProjectionNotReady)
	repeated, err := lifecycle.MarkProductTerminating(t.Context(), parent.UID, terminating.ResourceVersion,
		"catalog.gitstore.dev/product-finalizer", time.Now())
	require.NoError(t, err)
	require.Equal(t, terminating, repeated)
	afterRepeat, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	require.Equal(t, currentHead, afterRepeat, "no-op termination advanced a relation epoch")
	unresolved, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID,
		datastore.ProductVariantStatusPatch{
			ResourceVersion: ready.ResourceVersion, Resolved: json.RawMessage(`null`),
			Conditions: []catalog.Condition{
				{Type: catalog.ConditionProductResolved, Status: catalog.ConditionFalse, Reason: "ProductTerminating", ObservedGeneration: source.Generation},
				{Type: catalog.ConditionOptionsAccepted, Status: catalog.ConditionUnknown, ObservedGeneration: source.Generation},
				{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, ObservedGeneration: source.Generation},
			},
		})
	require.NoError(t, err)
	require.Equal(t, source.OwnerReferences, unresolved.OwnerReferences)
	require.Equal(t, source.Spec, unresolved.Spec)
	require.Equal(t, source.Generation, unresolved.Generation)
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(unresolved.Status, &status))
	require.Nil(t, status.Resolved.Product)
	stillBlocked, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	require.Equal(t, currentHead, stillBlocked, "status clearing discarded parent blockers")
	cleanup := *terminating
	cleanup.Finalizers = append([]string(nil), terminating.Finalizers...)
	cleanup.Finalizers = append(cleanup.Finalizers, "test/foreign-cleanup")
	datastore.AdvanceProductSystemVersion(&cleanup)
	require.NoError(t, store.UpdateProduct(t.Context(), &cleanup, terminating.ResourceVersion))
	cleanupHead, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationTerminating, cleanupHead.Phase)
	require.Equal(t, currentHead.BlockingCount, cleanupHead.BlockingCount)
	revived := cleanup
	revived.DeletionTimestamp = nil
	datastore.AdvanceProductSystemVersion(&revived)
	require.ErrorIs(t, store.UpdateProduct(t.Context(), &revived, cleanup.ResourceVersion), datastore.ErrConflict)
	require.ErrorIs(t, lifecycle.CompleteProductDeletion(t.Context(), parent.UID, cleanup.ResourceVersion), datastore.ErrProjectionNotReady)
}

func TestProductVariantRetirementProofRequiresGuardedCompletion(t *testing.T) {
	for _, mode := range []string{"guarded", "legacy", "live"} {
		t.Run(mode, func(t *testing.T) {
			store, _, source, _ := mutationStoreFixture(t)
			reader, ok := store.(datastore.ProductVariantRetirementStore)
			require.True(t, ok, "guarded completion requires an authoritative retirement reader")
			switch mode {
			case "guarded":
				lifecycle := store.(datastore.ProductVariantLifecycleStore)
				terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), source.UID, source.ResourceVersion, "", time.Now())
				require.NoError(t, err)
				require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), source.UID, terminating.ResourceVersion))
			case "legacy":
				require.NoError(t, store.DeleteProductVariant(t.Context(), source.UID))
			}
			proved, err := reader.ReadProductVariantRetirement(t.Context(), source.Namespace, source.UID)
			require.NoError(t, err)
			require.Equal(t, mode == "guarded", proved)
			proved, err = reader.ReadProductVariantRetirement(t.Context(), "other", source.UID)
			require.NoError(t, err)
			require.False(t, proved, "retirement proof must remain namespace-scoped")
			if mode == "guarded" {
				require.ErrorIs(t, store.CreateProductVariant(t.Context(), source), datastore.ErrAlreadyExists,
					"positive retirement proof requires permanent UID non-reuse")
			}
		})
	}
}

func TestProductVariantRetirementAllowsTerminatingRepository(t *testing.T) {
	for _, binding := range []string{"unbound", "bound"} {
		for _, phase := range []string{"before-variant-termination", "after-variant-termination"} {
			t.Run(binding+"/"+phase, func(t *testing.T) {
				var store datastore.Datastore
				var source *datastore.ProductVariant
				var parent *datastore.Product
				var head *datastore.ProductVariantRelationHead
				if binding == "bound" {
					store, source, parent, head = attachedVariantStatusFixture(t, `{}`, `[]`, func(source *datastore.ProductVariant) {
						source.Finalizers = nil
					})
				} else {
					store, _, source, _ = mutationStoreFixture(t)
				}

				lifecycle := store.(datastore.ProductVariantLifecycleStore)
				if phase == "after-variant-termination" {
					var err error
					source, err = lifecycle.MarkProductVariantTerminating(t.Context(), source.UID,
						source.ResourceVersion, "", time.Now())
					require.NoError(t, err)
				}
				repository, err := store.GetRepository(t.Context(), source.RepositoryID)
				require.NoError(t, err)
				when := time.Now().UTC()
				repository.DeletionTimestamp = &when
				repository.Finalizers = append(repository.Finalizers, datastore.RepositoryForegroundDeletionFinalizer)
				datastore.AdvanceRepositorySystemVersion(repository)
				require.NoError(t, store.DeleteRepository(t.Context(), repository.UID))
				require.NoError(t, store.CreateRepository(t.Context(), repository))
				require.ErrorIs(t, store.(datastore.RepositoryDeletionStore).CompleteRepositoryDeletion(t.Context(),
					repository.UID, repository.ResourceVersion), datastore.ErrConflict, "retained children must block repository removal")
				candidate := *source
				datastore.AdvanceProductVariantSystemVersion(&candidate)
				require.ErrorIs(t, store.UpdateProductVariant(t.Context(), &candidate, source.ResourceVersion),
					datastore.ErrConflict, "cleanup permission must not revive ordinary writes")
				if phase == "before-variant-termination" {
					source, err = lifecycle.MarkProductVariantTerminating(t.Context(), source.UID,
						source.ResourceVersion, "", time.Now())
					require.NoError(t, err, "a terminating repository must not block visible child termination")
				}
				journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
				before, err := journal.Bounds(t.Context())
				require.NoError(t, err)
				start := make(chan struct{})
				results := make(chan error, 2)
				var writers sync.WaitGroup
				for range 2 {
					writers.Go(func() {
						<-start
						results <- lifecycle.CompleteProductVariantDeletion(t.Context(), source.UID, source.ResourceVersion)
					})
				}
				close(start)
				writers.Wait()
				close(results)
				successes := 0
				for err := range results {
					if err == nil {
						successes++
					} else {
						require.ErrorIs(t, err, datastore.ErrNotFound)
					}
				}
				require.Equal(t, 1, successes, "a terminating repository must permit exactly one guarded child removal")
				after, err := journal.Bounds(t.Context())
				require.NoError(t, err)
				require.Equal(t, before.HighWater+1, after.HighWater)
				_, err = store.GetProductVariant(t.Context(), source.UID)
				require.ErrorIs(t, err, datastore.ErrNotFound)
				if parent != nil {
					retained, err := store.GetProduct(t.Context(), parent.UID)
					require.NoError(t, err)
					require.Equal(t, parent, retained)
					current, err := store.(datastore.ProductVariantRelationStore).GetProductVariantRelationHead(t.Context(), head.Key)
					require.NoError(t, err)
					require.Zero(t, current.BlockingCount)
				}
			})
		}
	}
}
