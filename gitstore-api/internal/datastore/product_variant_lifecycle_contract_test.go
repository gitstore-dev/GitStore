// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func variantMutationFixture() (*datastore.ProductVariant, datastore.ProductVariantMutationIntent) {
	identity := datastore.ProductVariantIdentity{Namespace: "acme", Name: "blue", UID: "variant-uid"}
	variant := &datastore.ProductVariant{
		UID: identity.UID, Namespace: identity.Namespace, Name: identity.Name,
		ResourceVersion: "7", Generation: 3, WriteFence: "previous-fence",
		ProductRefName: "not-created-yet", Spec: json.RawMessage(`{"productRef":{"name":"not-created-yet"}}`),
	}
	intent := datastore.ProductVariantMutationIntent{
		OperationID: "operation-1", Identity: identity, Kind: datastore.ProductVariantMutationUpdate,
		ExpectedResourceVersion: "7", NextResourceVersion: "8",
	}
	return variant, intent
}

func TestProductVariantInitialPreparationIntentDoesNotReserveExistingSource(t *testing.T) {
	variant, intent := variantMutationFixture()
	variant.ResourceVersion = ""
	intent.Kind, intent.ExpectedResourceVersion, intent.NextResourceVersion = datastore.ProductVariantMutationCreate, "", "1"
	intent.CandidateDigest = strings.Repeat("a", 64)
	raw, err := json.Marshal(intent)
	require.NoError(t, err)
	decoded, err := datastore.DecodeProductVariantMutationIntent(raw)
	require.NoError(t, err)
	require.Equal(t, intent, decoded)
	require.ErrorIs(t, datastore.ReserveProductVariantMutation(variant, intent, "new-fence"), datastore.ErrInvalidArgument)
	require.Equal(t, "previous-fence", variant.WriteFence)
	require.Empty(t, variant.MutationIntent)
	for _, invalid := range []string{"expected version", "next version", "digest", "parent", "old claim", "new claim"} {
		t.Run(invalid, func(t *testing.T) {
			changed := intent
			switch invalid {
			case "expected version":
				changed.ExpectedResourceVersion = "1"
			case "next version":
				changed.NextResourceVersion = ""
			case "digest":
				changed.CandidateDigest = ""
			case "parent":
				changed.ParentUID = uuid.NewString()
			case "old claim":
				changed.OldClaimKeys = []string{"sku:old"}
			case "new claim":
				changed.NewClaimKeys = []string{"sku:new"}
			}
			raw, err := json.Marshal(changed)
			require.NoError(t, err)
			_, err = datastore.DecodeProductVariantMutationIntent(raw)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	intent.ParentUID, intent.ParentEpoch = uuid.NewString(), 2
	intent.NewClaimKeys = []string{"combination:" + strings.Repeat("a", 64)}
	raw, err = datastore.EncodeProductVariantMutationIntent(intent)
	require.NoError(t, err)
	decoded, err = datastore.DecodeProductVariantMutationIntent(raw)
	require.NoError(t, err)
	require.Equal(t, intent, decoded)
}

func TestProductVariantMutationReservationRespectsLifecycleState(t *testing.T) {
	for _, terminating := range []bool{false, true} {
		for _, kind := range []datastore.ProductVariantMutationKind{
			datastore.ProductVariantMutationUpdate, datastore.ProductVariantMutationAttach,
			datastore.ProductVariantMutationStatus, datastore.ProductVariantMutationTerminate,
			datastore.ProductVariantMutationRemove,
		} {
			t.Run(fmt.Sprintf("terminating=%t/%s", terminating, kind), func(t *testing.T) {
				source, intent := variantMutationFixture()
				intent.Kind = kind
				if kind == datastore.ProductVariantMutationRemove {
					intent.NextResourceVersion = ""
				}
				if terminating {
					at := time.Now()
					source.DeletionTimestamp = &at
				}
				before := *source
				err := datastore.ReserveProductVariantMutation(source, intent, "new-fence")
				rejected := terminating && (kind == datastore.ProductVariantMutationUpdate || kind == datastore.ProductVariantMutationAttach) ||
					!terminating && kind == datastore.ProductVariantMutationRemove
				if rejected {
					require.ErrorIs(t, err, datastore.ErrConflict)
					require.Equal(t, before, *source, "an illegal state transition cannot reserve source authority")
					return
				}
				require.NoError(t, err)
				require.Equal(t, "new-fence", source.WriteFence)
				require.Equal(t, before.ResourceVersion, source.ResourceVersion)
				require.Equal(t, before.DeletionTimestamp, source.DeletionTimestamp)
			})
		}
	}
}

func mutationStoreFixture(t *testing.T, customize ...func(*datastore.ProductVariant)) (datastore.Datastore, datastore.ProductVariantMutationStore, *datastore.ProductVariant, datastore.ProductVariantMutationIntent) {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	coordinator, ok := store.(datastore.ProductVariantMutationStore)
	require.True(t, ok, "memdb must implement the guarded mutation contract")
	variant, intent := variantMutationFixture()
	variant.UID = uuid.NewString()
	intent.Identity.UID = variant.UID
	variant.WriteFence = ""
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: variant.Namespace}))
	variant.RepositoryID = uuid.NewString()
	require.NoError(t, store.CreateRepository(t.Context(), &datastore.Repository{UID: variant.RepositoryID, Namespace: variant.Namespace, Name: "catalog"}))
	for _, customize := range customize {
		customize(variant)
	}
	require.NoError(t, store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(variant)))
	candidate := *variant
	candidate.ResourceVersion, candidate.Body = "8", "committed"
	intent.CandidateDigest, err = datastore.ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	return store, coordinator, variant, intent
}

func TestProductVariantLifecycleStoreAbortRejectsLateCommit(t *testing.T) {
	store, coordinator, original, intent := mutationStoreFixture(t)
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	require.NotEmpty(t, reserved.WriteFence)
	ordinary, err := store.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Empty(t, ordinary.MutationIntent)
	assert.Empty(t, ordinary.WriteFence)
	late := *original
	late.ResourceVersion, late.Body = "8", "late writer"
	assert.ErrorIs(t, store.UpdateProductVariant(t.Context(), &late, "7"), datastore.ErrConflict)
	require.NoError(t, coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
	assert.ErrorIs(t, coordinator.CommitProductVariantMutation(t.Context(), &late, "7", reserved.WriteFence), datastore.ErrConflict)
	current, err := store.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, "7", current.ResourceVersion)
	assert.Empty(t, current.Body)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater, after.HighWater, "reserve/abort must not fabricate public events")
}

func TestProductVariantLifecycleStoreOnlyOneActorReserves(t *testing.T) {
	_, coordinator, _, intent := mutationStoreFixture(t)
	var wait sync.WaitGroup
	results := make(chan error, 2)
	start := make(chan struct{})
	for _, id := range []string{"actor-a", "actor-b"} {
		wait.Go(func() {
			candidate := intent
			candidate.OperationID = id
			<-start
			_, err := coordinator.BeginProductVariantMutation(t.Context(), candidate)
			results <- err
		})
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrConflict)
		}
	}
	assert.Equal(t, 1, successes)
}

func TestProductVariantLifecycleStoreAbsentSKUHasNoSharedClaim(t *testing.T) {
	store, _, original, _ := mutationStoreFixture(t)
	second := *original
	second.UID, second.Name = uuid.NewString(), "second"
	require.NoError(t, store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(&second)))
	_, err := store.GetProductVariantBySKU(t.Context(), original.Namespace, "")
	assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantOrdinaryUpdatePreservesAssignedSKUIdentity(t *testing.T) {
	for _, change := range []string{"rename SKU", "clear SKU", "rename resource", "move namespace", "body edit"} {
		t.Run(change, func(t *testing.T) {
			store, _, original, _ := mutationStoreFixture(t, func(v *datastore.ProductVariant) {
				v.SKU = "  Exact-A  "
				v.Spec = json.RawMessage(`{"sku":"  Exact-A  ","productRef":{"name":"not-created-yet"}}`)
			})
			if change == "move namespace" {
				require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: "other"}))
			}
			journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
			before, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			candidate := *original
			candidate.ResourceVersion = "8"
			switch change {
			case "rename SKU":
				candidate.SKU = "Exact-A"
				candidate.Spec = json.RawMessage(`{"sku":"Exact-A","productRef":{"name":"not-created-yet"}}`)
			case "clear SKU":
				candidate.SKU = ""
				candidate.Spec = json.RawMessage(`{"productRef":{"name":"not-created-yet"}}`)
			case "rename resource":
				candidate.Name = "renamed"
			case "move namespace":
				candidate.Namespace, candidate.RepositoryID = "other", ""
			case "body edit":
				candidate.Body, candidate.Generation = "updated body", original.Generation+1
			}
			err = store.UpdateProductVariant(t.Context(), &candidate, "7")
			if change == "body edit" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
			retained, err := store.GetProductVariant(t.Context(), original.UID)
			require.NoError(t, err)
			if change == "body edit" {
				require.Equal(t, &candidate, retained)
			} else {
				require.Equal(t, original, retained)
			}
			claimed, err := store.GetProductVariantBySKU(t.Context(), original.Namespace, original.SKU)
			require.NoError(t, err)
			require.Equal(t, original.UID, claimed.UID)
			after, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			if change == "body edit" {
				require.Equal(t, before.HighWater+1, after.HighWater)
			} else {
				require.Equal(t, before.HighWater, after.HighWater)
			}
		})
	}
}

func TestProductVariantOrdinaryUpdateRejectsRetainedTermination(t *testing.T) {
	for _, change := range []string{"edit content", "clear termination"} {
		t.Run(change, func(t *testing.T) {
			store, _, original, _ := mutationStoreFixture(t, func(v *datastore.ProductVariant) {
				v.SKU = "retained-sku"
				v.Spec = json.RawMessage(`{"sku":"retained-sku","productRef":{"name":"not-created-yet"}}`)
			})
			when := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
			original, err := store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(t.Context(), original.UID, "7",
				datastore.ProductVariantForegroundDeletionFinalizer, when)
			require.NoError(t, err)
			candidate := *original
			candidate.ResourceVersion = "9"
			if change == "edit content" {
				candidate.Body = "late author"
			} else {
				candidate.DeletionTimestamp, candidate.Finalizers = nil, nil
			}
			require.ErrorIs(t, store.UpdateProductVariant(t.Context(), &candidate, "8"), datastore.ErrConflict)
			retained, err := store.GetProductVariant(t.Context(), original.UID)
			require.NoError(t, err)
			require.Equal(t, original, retained)
			claimed, err := store.GetProductVariantBySKU(t.Context(), original.Namespace, original.SKU)
			require.NoError(t, err)
			require.Equal(t, original.UID, claimed.UID)
			if change == "edit content" {
				updated, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), retained.Namespace, retained.Name, retained.UID,
					datastore.ProductVariantStatusPatch{ResourceVersion: retained.ResourceVersion, Pricing: variantPricingStatusResult(t, retained)})
				require.NoError(t, err)
				require.Equal(t, retained.DeletionTimestamp, updated.DeletionTimestamp)
				require.Equal(t, retained.Finalizers, updated.Finalizers)
				require.Equal(t, retained.Spec, updated.Spec)
				require.Equal(t, retained.SKU, updated.SKU)
			}
		})
	}
}

func TestProductVariantLifecycleStoreCommitRotatesFenceAndPublishesOnce(t *testing.T) {
	store, coordinator, original, intent := mutationStoreFixture(t)
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	replacement := *original
	replacement.ResourceVersion, replacement.Body = "8", "committed"
	require.NoError(t, coordinator.CommitProductVariantMutation(t.Context(), &replacement, "7", reserved.WriteFence))
	assert.ErrorIs(t, coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "8", reserved.WriteFence), datastore.ErrConflict)
	coordination, err := coordinator.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	assert.Empty(t, coordination.MutationIntent)
	assert.NotEqual(t, reserved.WriteFence, coordination.WriteFence)
	assert.Equal(t, "8", coordination.ResourceVersion)
	assert.Equal(t, "committed", coordination.Body)
	assert.Equal(t, original.Generation+1, coordination.Generation)
	assert.ErrorIs(t, coordinator.CommitProductVariantMutation(t.Context(), &replacement, "8", reserved.WriteFence), datastore.ErrConflict)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater+1, after.HighWater)
}

func TestProductVariantLifecycleStoreIntentBindsCandidate(t *testing.T) {
	store, coordinator, original, intent := mutationStoreFixture(t)
	reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	candidate := *original
	candidate.ResourceVersion, candidate.Body = "8", "different operation"
	require.ErrorIs(t, coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
	current, err := store.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.Equal(t, "7", current.ResourceVersion)
	assert.Empty(t, current.Body)
	require.NoError(t, coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
}

func TestProductVariantLifecycleStoreRechecksDependenciesAtCommit(t *testing.T) {
	for _, dependency := range []string{"parent", "repository scope"} {
		t.Run(dependency, func(t *testing.T) {
			store, coordinator, original, intent := mutationStoreFixture(t)
			reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
			require.NoError(t, err)
			if dependency == "parent" {
				require.NoError(t, store.CreateProduct(t.Context(), &datastore.Product{
					UID: uuid.NewString(), Namespace: original.Namespace, Name: original.ProductRefName,
					RepositoryID: original.RepositoryID, ResourceVersion: "1",
				}))
			} else {
				repository, err := store.GetRepository(t.Context(), original.RepositoryID)
				require.NoError(t, err)
				expected := repository.ResourceVersion
				repository.Namespace = "moved"
				datastore.AdvanceRepositorySystemVersion(repository)
				require.NoError(t, store.UpdateRepository(t.Context(), repository, expected))
			}
			candidate := *original
			candidate.ResourceVersion, candidate.Body = "8", "committed"
			require.Error(t, coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
			current, err := store.GetProductVariant(t.Context(), original.UID)
			require.NoError(t, err)
			assert.Equal(t, "7", current.ResourceVersion)
			require.NoError(t, coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
		})
	}
}

func TestProductVariantLifecycleStoreAuthoredCommitPreservesForeignState(t *testing.T) {
	store, coordinator, original, intent := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.Status = json.RawMessage(`{"conditions":[{"type":"PricingAccepted","status":"False"}],"resolved":{"priceSet":"malformed-legacy-money"},"foreign":{"count":9007199254740993}}`)
		variant.Finalizers = []string{"foreign/finalizer"}
		variant.OwnerReferences = json.RawMessage(`[{"kind":"Warehouse","uid":"foreign-owner"}]`)
	})
	reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	candidate := *original
	candidate.ResourceVersion, candidate.Body, candidate.Generation = "8", "committed", 999
	candidate.Status, candidate.OwnerReferences, candidate.Finalizers = nil, nil, nil
	require.NoError(t, coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
	current, err := store.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	assert.JSONEq(t, string(original.Status), string(current.Status))
	assert.JSONEq(t, string(original.OwnerReferences), string(current.OwnerReferences))
	assert.Equal(t, original.Finalizers, current.Finalizers)
	assert.Equal(t, original.Generation+1, current.Generation)
}

func TestProductVariantLifecycleStoreProtectsSKUAssignment(t *testing.T) {
	setSKU := func(variant *datastore.ProductVariant, sku string) {
		variant.SKU = sku
		spec, err := json.Marshal(map[string]any{"productRef": map[string]string{"name": variant.ProductRefName}, "sku": sku})
		require.NoError(t, err)
		variant.Spec = spec
	}
	for _, test := range []struct {
		name, before, after string
		wantErr             error
	}{
		{name: "first assignment", after: "SKU-1"},
		{name: "whitespace", after: "\t ", wantErr: datastore.ErrInvalidArgument},
		{name: "clear assigned", before: "fixed", wantErr: datastore.ErrConflict},
		{name: "change assigned", before: "fixed", after: "other", wantErr: datastore.ErrConflict},
		{name: "occupied", after: "occupied", wantErr: datastore.ErrAlreadyExists},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, coordinator, original, intent := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
				setSKU(variant, test.before)
			})
			if errors.Is(test.wantErr, datastore.ErrAlreadyExists) {
				other := *original
				other.UID, other.Name = uuid.NewString(), "other"
				setSKU(&other, test.after)
				require.NoError(t, store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(&other)))
			}
			candidate := *original
			candidate.ResourceVersion, candidate.Body = "8", "committed"
			setSKU(&candidate, test.after)
			var err error
			intent.CandidateDigest, err = datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
			require.NoError(t, err)
			err = coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				current, err := store.GetProductVariant(t.Context(), original.UID)
				require.NoError(t, err)
				assert.Equal(t, test.before, current.SKU)
				assert.Equal(t, "7", current.ResourceVersion)
				require.NoError(t, coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
			} else {
				require.NoError(t, err)
				owner, err := store.GetProductVariantBySKU(t.Context(), original.Namespace, test.after)
				require.NoError(t, err)
				assert.Equal(t, original.UID, owner.UID)
			}
		})
	}
}

func TestProductVariantLifecycleStoreDeclaredFirstSKURaces(t *testing.T) {
	store, coordinator, original, template := mutationStoreFixture(t)
	second := *original
	second.UID, second.Name = uuid.NewString(), "other"
	require.NoError(t, store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(&second)))
	var candidates [2]datastore.ProductVariant
	var reserved [2]*datastore.ProductVariant
	intents := [2]datastore.ProductVariantMutationIntent{template, template}
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	for i, source := range []*datastore.ProductVariant{original, &second} {
		candidates[i] = *source
		candidates[i].SKU, candidates[i].ResourceVersion = "Shared-SKU", "8"
		candidates[i].Spec = json.RawMessage(`{"sku":"Shared-SKU","productRef":{"name":"not-created-yet"}}`)
		intents[i].Identity = datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID}
		intents[i].OperationID = uuid.NewString()
		intents[i].NewClaimKeys = []string{"sku:Shared-SKU"}
		intents[i].CandidateDigest, err = datastore.ProductVariantMutationDigest(&candidates[i])
		require.NoError(t, err)
		reserved[i], err = coordinator.BeginProductVariantMutation(t.Context(), intents[i])
		require.NoError(t, err)
	}
	var failures [2]error
	var workers sync.WaitGroup
	start := make(chan struct{})
	for i := range candidates {
		workers.Go(func() {
			<-start
			failures[i] = coordinator.CommitProductVariantMutation(t.Context(), &candidates[i], "7", reserved[i].WriteFence)
		})
	}
	close(start)
	workers.Wait()
	winner := ""
	for i, failure := range failures {
		actual, err := coordinator.GetProductVariantMutation(t.Context(), intents[i].Identity)
		require.NoError(t, err)
		if failure == nil {
			require.Empty(t, winner)
			winner = actual.UID
			require.Equal(t, "Shared-SKU", actual.SKU)
			require.Equal(t, "8", actual.ResourceVersion)
			require.Empty(t, actual.MutationIntent)
			require.ErrorIs(t, coordinator.CommitProductVariantMutation(t.Context(), &candidates[i], "7", reserved[i].WriteFence), datastore.ErrConflict)
		} else {
			require.ErrorIs(t, failure, datastore.ErrAlreadyExists)
			require.Empty(t, actual.SKU)
			require.Equal(t, "7", actual.ResourceVersion)
			require.NoError(t, coordinator.AbortProductVariantMutation(t.Context(), intents[i].Identity, "7", reserved[i].WriteFence))
		}
	}
	require.NotEmpty(t, winner)
	owner, err := store.GetProductVariantBySKU(t.Context(), original.Namespace, "Shared-SKU")
	require.NoError(t, err)
	require.Equal(t, winner, owner.UID)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, before.HighWater+1, after.HighWater, "only the winning assignment publishes an event")
}

func TestProductVariantLifecycleStoreDeclaredSKURefusesSubstitution(t *testing.T) {
	store, coordinator, original, intent := mutationStoreFixture(t)
	candidate := *original
	candidate.SKU, candidate.ResourceVersion = "other", "8"
	candidate.Spec = json.RawMessage(`{"sku":"other","productRef":{"name":"not-created-yet"}}`)
	var err error
	intent.CandidateDigest, err = datastore.ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	intent.NewClaimKeys = []string{"sku:reserved"}
	reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	require.ErrorIs(t, coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
	for _, sku := range []string{"reserved", "other"} {
		_, err := store.GetProductVariantBySKU(t.Context(), original.Namespace, sku)
		require.ErrorIs(t, err, datastore.ErrNotFound)
	}
	require.NoError(t, coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
	actual, err := store.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	require.Equal(t, original.Spec, actual.Spec)
	require.Equal(t, "7", actual.ResourceVersion)
}

func TestProductVariantLifecycleDeclaredSKURejectsReassignmentBeforeLookup(t *testing.T) {
	for _, state := range []string{"free", "occupied"} {
		t.Run(state, func(t *testing.T) {
			store, coordinator, original, intent := mutationStoreFixture(t, func(source *datastore.ProductVariant) {
				source.SKU = "assigned"
				source.Spec = json.RawMessage(`{"sku":"assigned","productRef":{"name":"not-created-yet"}}`)
			})
			if state == "occupied" {
				other := *original
				other.UID, other.Name, other.SKU = uuid.NewString(), "other", "other"
				other.Spec = json.RawMessage(`{"sku":"other","productRef":{"name":"not-created-yet"}}`)
				require.NoError(t, store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(&other)))
			}
			candidate := *original
			candidate.SKU, candidate.ResourceVersion = "other", "8"
			candidate.Spec = json.RawMessage(`{"sku":"other","productRef":{"name":"not-created-yet"}}`)
			var err error
			intent.CandidateDigest, err = datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			intent.NewClaimKeys = []string{"sku:other"}
			reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
			require.NoError(t, err)
			require.ErrorIs(t, coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
			actual, err := store.GetProductVariantBySKU(t.Context(), original.Namespace, "assigned")
			require.NoError(t, err)
			require.Equal(t, original.UID, actual.UID)
			require.Equal(t, "7", actual.ResourceVersion)
			require.NoError(t, coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
		})
	}
}

func TestProductVariantLifecycleStoreRefusesUnsupportedClaimShapes(t *testing.T) {
	for _, key := range []string{"sku:", "sku:\t ", "sku:bad\x00key", "combination:" + strings.Repeat("a", 64)} {
		t.Run(key, func(t *testing.T) {
			_, coordinator, original, intent := mutationStoreFixture(t)
			intent.NewClaimKeys = []string{key}
			_, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			actual, err := coordinator.GetProductVariantMutation(t.Context(), intent.Identity)
			require.NoError(t, err)
			require.Equal(t, original.ResourceVersion, actual.ResourceVersion)
			require.Empty(t, actual.MutationIntent)
		})
	}
}

func TestProductVariantLifecycleStoreRejectsSourceIndexMismatch(t *testing.T) {
	for _, spec := range []string{
		`{"productRef":{"name":"not-created-yet"},"sku":"forged"}`,
		`{"productRef":{"name":"other"}}`,
	} {
		t.Run(spec, func(t *testing.T) {
			_, coordinator, original, intent := mutationStoreFixture(t)
			candidate := *original
			candidate.ResourceVersion, candidate.Body, candidate.Spec = "8", "committed", json.RawMessage(spec)
			var err error
			intent.CandidateDigest, err = datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
			require.NoError(t, err)
			assert.ErrorIs(t, coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrInvalidArgument)
		})
	}
}

func TestProductVariantLifecycleTerminationPreservesForeignStateAndIsVisible(t *testing.T) {
	variant, intent := variantMutationFixture()
	variant.Finalizers = []string{"foreign/protect"}
	variant.Status = json.RawMessage(`{"conditions":[{"type":"PricingAccepted","status":"True"},{"type":"Ready","status":"True"}],"foreign":{"count":9007199254740993}}`)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	changed, err := datastore.ApplyProductVariantTermination(variant, intent.Identity, "7", at)
	require.NoError(t, err)
	assert.True(t, changed)
	require.NotNil(t, variant.DeletionTimestamp)
	assert.Equal(t, at, *variant.DeletionTimestamp)
	assert.Equal(t, "8", variant.ResourceVersion)
	assert.Equal(t, int64(3), variant.Generation)
	assert.Equal(t, []string{"foreign/protect", datastore.ProductVariantForegroundDeletionFinalizer}, variant.Finalizers)
	var status struct {
		Conditions []struct{ Type, Status string }
		Foreign    json.RawMessage
	}
	require.NoError(t, json.Unmarshal(variant.Status, &status))
	assert.Contains(t, status.Conditions, struct{ Type, Status string }{"Terminating", "True"})
	assert.Contains(t, status.Conditions, struct{ Type, Status string }{"Ready", "False"})
	assert.Contains(t, status.Conditions, struct{ Type, Status string }{"PricingAccepted", "True"})
	assert.JSONEq(t, `{"count":9007199254740993}`, string(status.Foreign))
	changed, err = datastore.ApplyProductVariantTermination(variant, intent.Identity, "8", at.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, "8", variant.ResourceVersion)
	assert.Equal(t, at, *variant.DeletionTimestamp)
	_, err = datastore.ApplyProductVariantTermination(variant, intent.Identity, "7", at)
	assert.ErrorIs(t, err, datastore.ErrConflict)
}

func TestProductVariantLifecycleMutationRequiresExactSnapshot(t *testing.T) {
	for _, field := range []string{"namespace", "name", "uid", "version", "next version", "empty fence", "reused fence"} {
		t.Run(field, func(t *testing.T) {
			variant, intent := variantMutationFixture()
			fence := "operation-fence"
			switch field {
			case "namespace":
				intent.Identity.Namespace = "other"
			case "name":
				intent.Identity.Name = "other"
			case "uid":
				intent.Identity.UID = "replacement"
			case "version":
				intent.ExpectedResourceVersion = "6"
			case "next version":
				intent.NextResourceVersion = "9"
			case "empty fence":
				fence = ""
			case "reused fence":
				fence = variant.WriteFence
			}
			before, err := json.Marshal(variant)
			require.NoError(t, err)
			err = datastore.ReserveProductVariantMutation(variant, intent, fence)
			require.Error(t, err)
			after, err := json.Marshal(variant)
			require.NoError(t, err)
			assert.JSONEq(t, string(before), string(after))
			assert.Equal(t, "previous-fence", variant.WriteFence)
			assert.Empty(t, variant.MutationIntent)
		})
	}
}

func TestProductVariantLifecycleAbortFencesDelayedWriterWithoutPublicChange(t *testing.T) {
	variant, intent := variantMutationFixture()
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent, "operation-fence"))
	assert.Empty(t, intent.ParentUID, "a missing Product must not require a fabricated head")
	assert.Equal(t, "7", variant.ResourceVersion)
	assert.Equal(t, int64(3), variant.Generation)
	require.NoError(t, datastore.CheckProductVariantMutation(variant, intent.Identity, "7", "operation-fence"))

	require.NoError(t, datastore.CloseProductVariantMutation(variant, intent.Identity, "7", "operation-fence", "closed-fence", false))
	assert.Equal(t, "7", variant.ResourceVersion)
	assert.Equal(t, int64(3), variant.Generation)
	assert.Empty(t, variant.MutationIntent)
	assert.ErrorIs(t, datastore.CheckProductVariantMutation(variant, intent.Identity, "7", "operation-fence"), datastore.ErrConflict)
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent, "new-operation-fence"))
	assert.ErrorIs(t, datastore.CheckProductVariantMutation(variant, intent.Identity, "7", "operation-fence"), datastore.ErrConflict,
		"even a repeated operation ID cannot restore the old write capability")
}

func TestProductVariantUnstartedMutationStoreClosure(t *testing.T) {
	store, coordinator, _, intent := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
	})
	closer, supported := store.(datastore.ProductVariantSourceClosureStore)
	require.True(t, supported)
	source, err := coordinator.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	closure := datastore.ProductVariantUnstartedMutationClosure{
		Identity: intent.Identity, NamespaceUID: source.TranslationTargetSource.NamespaceUID,
		CreationTimestamp: source.CreationTimestamp, ResourceVersion: source.ResourceVersion,
		BeforeWriteFence: source.WriteFence, RevocationFence: uuid.NewString(),
	}
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	type outcome struct {
		changed bool
		err     error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			changed, err := closer.CloseProductVariantUnstartedMutation(t.Context(), closure)
			results <- outcome{changed: changed, err: err}
		}()
	}
	close(start)
	changes := 0
	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		if result.changed {
			changes++
		}
	}
	require.Equal(t, 1, changes)
	current, err := coordinator.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	expected := *source
	expected.WriteFence = closure.RevocationFence
	require.Equal(t, &expected, current)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, before.HighWater, after.HighWater, "source permission closure cannot publish a watch event")
	changed, err := closer.CloseProductVariantUnstartedMutation(t.Context(), closure)
	require.NoError(t, err)
	require.False(t, changed)
	reserved, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	changed, err = closer.CloseProductVariantUnstartedMutation(t.Context(), closure)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, changed)
	stillReserved, err := coordinator.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	require.Equal(t, reserved, stillReserved)
}

func TestProductVariantUnstartedMutationClosure(t *testing.T) {
	for _, beforeFence := range []string{"", "previous-fence"} {
		t.Run("before="+beforeFence, func(t *testing.T) {
			variant, intent := variantMutationFixture()
			variant.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
			variant.TranslationTargetSource.NamespaceUID = uuid.NewString()
			variant.WriteFence = beforeFence
			closure := datastore.ProductVariantUnstartedMutationClosure{
				Identity: intent.Identity, NamespaceUID: variant.TranslationTargetSource.NamespaceUID,
				CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
				BeforeWriteFence: beforeFence, RevocationFence: "revoked-fence",
			}
			before, err := json.Marshal(variant)
			require.NoError(t, err)
			expected := *variant
			expected.WriteFence = closure.RevocationFence
			changed, err := datastore.CloseProductVariantUnstartedMutation(variant, closure)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, &expected, variant, "only the private source permission may change")
			after, err := json.Marshal(variant)
			require.NoError(t, err)
			require.JSONEq(t, string(before), string(after), "closure cannot publish a visible resource mutation")
			changed, err = datastore.CloseProductVariantUnstartedMutation(variant, closure)
			require.NoError(t, err)
			require.False(t, changed, "retrying the same durable revocation is a no-op")
			require.Equal(t, &expected, variant)
		})
	}
}

func TestProductVariantUnstartedMutationClosureRefusesDriftAndStartedWork(t *testing.T) {
	for _, state := range []string{"namespace", "name", "UID", "Namespace UID", "birth", "version", "foreign fence",
		"empty revocation", "reused revocation", "oversized revocation", "missing scope", "started", "unknown intent"} {
		t.Run(state, func(t *testing.T) {
			variant, intent := variantMutationFixture()
			variant.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
			variant.TranslationTargetSource.NamespaceUID = uuid.NewString()
			closure := datastore.ProductVariantUnstartedMutationClosure{
				Identity: intent.Identity, NamespaceUID: variant.TranslationTargetSource.NamespaceUID,
				CreationTimestamp: variant.CreationTimestamp, ResourceVersion: variant.ResourceVersion,
				BeforeWriteFence: variant.WriteFence, RevocationFence: "revoked-fence",
			}
			switch state {
			case "namespace":
				closure.Identity.Namespace = "replacement"
			case "name":
				closure.Identity.Name = "replacement"
			case "UID":
				closure.Identity.UID = "replacement"
			case "Namespace UID":
				closure.NamespaceUID = uuid.NewString()
			case "birth":
				closure.CreationTimestamp = closure.CreationTimestamp.Add(time.Millisecond)
			case "version":
				closure.ResourceVersion = "6"
			case "foreign fence":
				variant.WriteFence = "foreign-fence"
			case "empty revocation":
				closure.RevocationFence = ""
			case "reused revocation":
				closure.RevocationFence = closure.BeforeWriteFence
			case "oversized revocation":
				closure.RevocationFence = strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)
			case "missing scope":
				closure.NamespaceUID = ""
			case "started":
				require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent, "started-fence"))
				closure.BeforeWriteFence = variant.WriteFence
			case "unknown intent":
				variant.MutationIntent = json.RawMessage(`{"unknown":"preserve"}`)
			}
			before := *variant
			changed, err := datastore.CloseProductVariantUnstartedMutation(variant, closure)
			require.Error(t, err)
			require.False(t, changed)
			require.Equal(t, &before, variant, "a refusal must preserve all authority and permission fields")
		})
	}
}

func TestProductVariantLifecycleCommittedWriteCannotBeAborted(t *testing.T) {
	variant, intent := variantMutationFixture()
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent, "operation-fence"))
	variant.ResourceVersion = "8"
	assert.ErrorIs(t, datastore.CloseProductVariantMutation(variant, intent.Identity, "8", "operation-fence", "closed-fence", false), datastore.ErrRepairRequired)
	assert.NotEmpty(t, variant.MutationIntent)
	assert.Equal(t, "operation-fence", variant.WriteFence)
	require.NoError(t, datastore.CloseProductVariantMutation(variant, intent.Identity, "8", "operation-fence", "closed-fence", true))
	assert.Equal(t, "8", variant.ResourceVersion)
	assert.Empty(t, variant.MutationIntent)
}

func TestProductVariantLifecycleCannotOverwritePendingOrInvalidIntent(t *testing.T) {
	variant, intent := variantMutationFixture()
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent, "operation-fence"))
	saved := append(json.RawMessage(nil), variant.MutationIntent...)
	intent.OperationID = "competitor"
	require.ErrorIs(t, datastore.ReserveProductVariantMutation(variant, intent, "competitor-fence"), datastore.ErrConflict)
	assert.Equal(t, saved, variant.MutationIntent)
	variant.MutationIntent = json.RawMessage(`{"not":"an intent"}`)
	assert.ErrorIs(t, datastore.CheckProductVariantMutation(variant, intent.Identity, "7", "operation-fence"), datastore.ErrRepairRequired)
}

func TestProductVariantLifecycleIntentBoundAndPrivateCoordination(t *testing.T) {
	variant, intent := variantMutationFixture()
	intent.Revision = strings.Repeat("x", 64<<10)
	require.ErrorIs(t, datastore.ReserveProductVariantMutation(variant, intent, "operation-fence"), datastore.ErrInvalidArgument)
	assert.Equal(t, "previous-fence", variant.WriteFence)
	assert.Empty(t, variant.MutationIntent)
	intent.Revision = ""
	require.NoError(t, datastore.ReserveProductVariantMutation(variant, intent, "operation-fence"))
	raw, err := json.Marshal(variant)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "operation-fence")
	assert.NotContains(t, string(raw), "operation-1")
}

func TestProductVariantCreateRejectsInvalidSource(t *testing.T) {
	for name, customize := range map[string]func(*datastore.ProductVariant){
		"malformed version":  func(v *datastore.ProductVariant) { v.ResourceVersion = "invalid" },
		"zero generation":    func(v *datastore.ProductVariant) { v.Generation = 0 },
		"blank sku":          func(v *datastore.ProductVariant) { v.SKU = " " },
		"missing productRef": func(v *datastore.ProductVariant) { v.ProductRefName, v.Spec = "", json.RawMessage(`{}`) },
		"mismatched productRef": func(v *datastore.ProductVariant) {
			v.Spec = json.RawMessage(`{"productRef":{"name":"other"}}`)
		},
		"mismatched sku": func(v *datastore.ProductVariant) {
			v.SKU, v.Spec = "a", json.RawMessage(`{"sku":"b","productRef":{"name":"parent"}}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := memdb.New()
			require.NoError(t, err)
			variant := testutil.ProductVariantSource(&datastore.ProductVariant{
				UID: uuid.NewString(), Namespace: "invalid-source", Name: "variant",
			})
			customize(variant)
			require.ErrorIs(t, store.CreateProductVariant(t.Context(), variant), datastore.ErrInvalidArgument)
			_, err = store.GetProductVariant(t.Context(), variant.UID)
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

// #500: SKU is optional. An omitted or null SKU is unassigned and never
// conflicts with another unassigned variant.
func TestProductVariantCreateAcceptsUnassignedSKU(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: "unassigned-sku"}))
	for name, spec := range map[string]string{
		"omitted": `{"productRef":{"name":"parent"}}`,
		"null":    `{"sku":null,"productRef":{"name":"parent"}}`,
		"empty":   `{"sku":"","productRef":{"name":"parent"}}`,
	} {
		variant := testutil.ProductVariantSource(&datastore.ProductVariant{
			UID: uuid.NewString(), Namespace: "unassigned-sku", Name: name, Spec: json.RawMessage(spec),
		})
		require.NoError(t, store.CreateProductVariant(t.Context(), variant), name)
	}
}
