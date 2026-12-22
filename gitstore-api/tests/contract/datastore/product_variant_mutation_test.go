// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mutationFixture struct {
	store       datastore.Datastore
	coordinator datastore.ProductVariantMutationStore
	namespace   string
	repository  string
}

func newMutationFixture(t *testing.T, ds datastore.Datastore) mutationFixture {
	t.Helper()
	coordinator, ok := ds.(datastore.ProductVariantMutationStore)
	require.True(t, ok, "backend must implement the guarded mutation store")
	namespace := "mut-" + uuid.NewString()[:8]
	require.NoError(t, ds.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: namespace, ResourceVersion: "1"}))
	repository := uuid.NewString()
	require.NoError(t, ds.CreateRepository(t.Context(), &datastore.Repository{UID: repository, Namespace: namespace, Name: "catalog", ResourceVersion: "1"}))
	return mutationFixture{store: ds, coordinator: coordinator, namespace: namespace, repository: repository}
}

func skuSpec(sku string) json.RawMessage {
	if sku == "" {
		return json.RawMessage(`{"productRef":{"name":"not-created-yet"}}`)
	}
	encoded, _ := json.Marshal(map[string]any{"sku": sku, "productRef": map[string]string{"name": "not-created-yet"}})
	return encoded
}

func (f mutationFixture) variant(t *testing.T, name, sku string) *datastore.ProductVariant {
	t.Helper()
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: f.namespace, Name: name, RepositoryID: f.repository,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		ResourceVersion:   "7", Generation: 3, ProductRefName: "not-created-yet", SKU: sku, Spec: skuSpec(sku),
	}
	require.NoError(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(variant)))
	return variant
}

// candidate returns the intended next state and the intent that binds it.
func (f mutationFixture) candidate(t *testing.T, source *datastore.ProductVariant, sku string, declare bool) (datastore.ProductVariant, datastore.ProductVariantMutationIntent) {
	t.Helper()
	candidate := *source
	candidate.SKU, candidate.ResourceVersion, candidate.Spec = sku, "8", skuSpec(sku)
	digest, err := datastore.ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	intent := datastore.ProductVariantMutationIntent{
		OperationID: uuid.NewString(),
		Identity:    datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
		Kind:        datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "7", NextResourceVersion: "8",
		CandidateDigest: digest,
	}
	if declare {
		intent.NewClaimKeys = []string{"sku:" + sku}
	}
	return candidate, intent
}

// RunProductVariantMutationSKUContract verifies first SKU assignment, immutability
// and uniqueness through the guarded Begin/Commit/Abort store.
func RunProductVariantMutationSKUContract(t *testing.T, ds datastore.Datastore) {
	t.Run("authoring is supported", func(t *testing.T) {
		require.True(t, datastore.ProductVariantAuthoringSupported(ds))
	})

	t.Run("first assignment", func(t *testing.T) {
		for _, declare := range []bool{false, true} {
			f := newMutationFixture(t, ds)
			source := f.variant(t, "blue", "")
			candidate, intent := f.candidate(t, source, "SKU-1", declare)
			reserved, err := f.coordinator.BeginProductVariantMutation(t.Context(), intent)
			require.NoError(t, err)
			require.NoError(t, f.coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
			owner, err := f.store.GetProductVariantBySKU(t.Context(), f.namespace, "SKU-1")
			require.NoError(t, err)
			assert.Equal(t, source.UID, owner.UID)
			assert.Equal(t, "8", owner.ResourceVersion)
			assert.Equal(t, source.Generation+1, owner.Generation)
		}
	})

	t.Run("assignment is validated and immutable", func(t *testing.T) {
		for _, test := range []struct {
			name, before, after string
			want                error
		}{
			{"whitespace", "", "\t ", datastore.ErrInvalidArgument},
			{"clear assigned", "fixed", "", datastore.ErrConflict},
			{"change assigned", "fixed", "other", datastore.ErrConflict},
			{"occupied", "", "occupied", datastore.ErrAlreadyExists},
		} {
			f := newMutationFixture(t, ds)
			source := f.variant(t, "blue", test.before)
			if test.want == datastore.ErrAlreadyExists {
				f.variant(t, "holder", test.after)
			}
			candidate, intent := f.candidate(t, source, test.after, false)
			reserved, err := f.coordinator.BeginProductVariantMutation(t.Context(), intent)
			if test.want == datastore.ErrInvalidArgument {
				// Either the intent or the commit may refuse an invalid value.
				if err != nil {
					require.ErrorIs(t, err, test.want, test.name)
					continue
				}
			} else {
				require.NoError(t, err, test.name)
			}
			err = f.coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence)
			require.ErrorIs(t, err, test.want, test.name)
			current, err := f.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			assert.Equal(t, test.before, current.SKU, test.name)
			assert.Equal(t, "7", current.ResourceVersion, test.name)
			require.NoError(t, f.coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence), test.name)
		}
	})

	t.Run("declared claim refuses substitution", func(t *testing.T) {
		f := newMutationFixture(t, ds)
		source := f.variant(t, "blue", "")
		candidate, intent := f.candidate(t, source, "other", false)
		intent.NewClaimKeys = []string{"sku:reserved"}
		reserved, err := f.coordinator.BeginProductVariantMutation(t.Context(), intent)
		require.NoError(t, err)
		require.ErrorIs(t, f.coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence), datastore.ErrConflict)
		for _, sku := range []string{"reserved", "other"} {
			_, err := f.store.GetProductVariantBySKU(t.Context(), f.namespace, sku)
			require.ErrorIs(t, err, datastore.ErrNotFound, sku)
		}
		require.NoError(t, f.coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
	})

	t.Run("declared first assignment races", func(t *testing.T) {
		f := newMutationFixture(t, ds)
		sources := []*datastore.ProductVariant{f.variant(t, "one", ""), f.variant(t, "two", "")}
		var candidates [2]datastore.ProductVariant
		var intents [2]datastore.ProductVariantMutationIntent
		var reserved [2]*datastore.ProductVariant
		for i, source := range sources {
			var err error
			candidates[i], intents[i] = f.candidate(t, source, "Shared-SKU", true)
			reserved[i], err = f.coordinator.BeginProductVariantMutation(t.Context(), intents[i])
			require.NoError(t, err)
		}
		var failures [2]error
		var workers sync.WaitGroup
		start := make(chan struct{})
		for i := range candidates {
			workers.Go(func() {
				<-start
				failures[i] = f.coordinator.CommitProductVariantMutation(t.Context(), &candidates[i], "7", reserved[i].WriteFence)
			})
		}
		close(start)
		workers.Wait()
		winner := ""
		for i, failure := range failures {
			actual, err := f.coordinator.GetProductVariantMutation(t.Context(), intents[i].Identity)
			require.NoError(t, err)
			if failure == nil {
				require.Empty(t, winner, "exactly one assignment wins")
				winner = actual.UID
				assert.Equal(t, "Shared-SKU", actual.SKU)
				assert.Empty(t, actual.MutationIntent)
				require.ErrorIs(t, f.coordinator.CommitProductVariantMutation(t.Context(), &candidates[i], "7", reserved[i].WriteFence), datastore.ErrConflict)
			} else {
				require.ErrorIs(t, failure, datastore.ErrAlreadyExists)
				assert.Empty(t, actual.SKU)
				assert.Equal(t, "7", actual.ResourceVersion)
				require.NoError(t, f.coordinator.AbortProductVariantMutation(t.Context(), intents[i].Identity, "7", reserved[i].WriteFence))
			}
		}
		require.NotEmpty(t, winner)
		owner, err := f.store.GetProductVariantBySKU(t.Context(), f.namespace, "Shared-SKU")
		require.NoError(t, err)
		assert.Equal(t, winner, owner.UID)
	})

	t.Run("unsupported claim shapes are refused before reserving", func(t *testing.T) {
		for _, key := range []string{"sku:", "sku:\t ", "sku:bad\x00key"} {
			f := newMutationFixture(t, ds)
			source := f.variant(t, "blue", "")
			_, intent := f.candidate(t, source, "x", false)
			intent.NewClaimKeys = []string{key}
			_, err := f.coordinator.BeginProductVariantMutation(t.Context(), intent)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, key)
			actual, err := f.coordinator.GetProductVariantMutation(t.Context(), intent.Identity)
			require.NoError(t, err)
			assert.Empty(t, actual.MutationIntent, key)
		}
	})
	t.Run("fence-only writes publish no watch event", func(t *testing.T) {
		capable, ok := ds.(datastore.ResourceWatchCapable)
		if !ok {
			t.Skip("backend has no resource watch journal")
		}
		journal := capable.ResourceWatchJournal()
		startCatalogContractCDC(t, ds, journal, "ProductVariant")
		f := newMutationFixture(t, ds)
		source := f.variant(t, "blue", "")
		highWater := func() uint64 {
			bounds, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			return uint64(bounds.HighWater)
		}
		// Let the creation event drain before measuring.
		settle := func() uint64 {
			last := highWater()
			for stable := 0; stable < 3; {
				time.Sleep(time.Second)
				if now := highWater(); now == last {
					stable++
				} else {
					last, stable = now, 0
				}
			}
			return last
		}
		before := settle()
		candidate, intent := f.candidate(t, source, "Event-SKU", true)
		reserved, err := f.coordinator.BeginProductVariantMutation(t.Context(), intent)
		require.NoError(t, err)
		require.NoError(t, f.coordinator.AbortProductVariantMutation(t.Context(), intent.Identity, "7", reserved.WriteFence))
		assert.Equal(t, before, settle(), "begin and abort change only the private fence")

		reserved, err = f.coordinator.BeginProductVariantMutation(t.Context(), intent)
		require.NoError(t, err)
		require.NoError(t, f.coordinator.CommitProductVariantMutation(t.Context(), &candidate, "7", reserved.WriteFence))
		assert.Equal(t, before+1, settle(), "only the committed assignment publishes an event")
	})
	t.Run("ordinary update assigns the first SKU once", func(t *testing.T) {
		f := newMutationFixture(t, ds)
		sources := []*datastore.ProductVariant{f.variant(t, "one", ""), f.variant(t, "two", "")}
		var failures [2]error
		var workers sync.WaitGroup
		start := make(chan struct{})
		for i, source := range sources {
			candidate := *source
			candidate.SKU, candidate.ResourceVersion, candidate.Spec = "Plain-SKU", "8", skuSpec("Plain-SKU")
			workers.Go(func() {
				<-start
				failures[i] = f.store.UpdateProductVariant(t.Context(), &candidate, "7")
			})
		}
		close(start)
		workers.Wait()
		wins := 0
		for i, failure := range failures {
			current, err := f.store.GetProductVariant(t.Context(), sources[i].UID)
			require.NoError(t, err)
			if failure == nil {
				wins++
				assert.Equal(t, "Plain-SKU", current.SKU)
			} else {
				require.ErrorIs(t, failure, datastore.ErrAlreadyExists)
				assert.Empty(t, current.SKU)
				assert.Equal(t, "7", current.ResourceVersion)
			}
		}
		require.Equal(t, 1, wins, "exactly one ordinary update wins the SKU")
		owner, err := f.store.GetProductVariantBySKU(t.Context(), f.namespace, "Plain-SKU")
		require.NoError(t, err)
		assert.Contains(t, []string{sources[0].UID, sources[1].UID}, owner.UID)

		// Immutable afterwards.
		winner := sources[0]
		if owner.UID == sources[1].UID {
			winner = sources[1]
		}
		changed := *winner
		changed.SKU, changed.ResourceVersion, changed.Spec = "Other", "9", skuSpec("Other")
		current, err := f.store.GetProductVariant(t.Context(), winner.UID)
		require.NoError(t, err)
		changed.ResourceVersion = "9"
		require.ErrorIs(t, f.store.UpdateProductVariant(t.Context(), &changed, current.ResourceVersion), datastore.ErrConflict)
	})
}

// startCatalogContractCDC runs the owned catalog CDC reader for one kind so the
// journal advances; inline backends need no reader for unadvertised kinds.
func startCatalogContractCDC(t *testing.T, backend datastore.Datastore, journal datastore.ResourceWatchJournal, kind string) {
	t.Helper()
	runner, ok := backend.(interface {
		CatalogCDCKinds() []string
		RunCatalogCDC(context.Context, string, *watchjournal.Materializer, datastore.ResourceWatchLease, time.Duration, time.Duration, func()) error
	})
	if !ok || !slices.Contains(runner.CatalogCDCKinds(), kind) {
		return
	}
	lease, acquired, err := journal.AcquireLease(t.Context(), kind+"-contract-"+newID(), time.Now().UTC(), 5*time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(func() { require.NoError(t, journal.ReleaseLease(context.Background(), lease)) })
	ctx, cancel := context.WithCancel(t.Context())
	done, ready := make(chan struct{}), make(chan struct{})
	var runErr error
	go func() {
		runErr = runner.RunCatalogCDC(ctx, kind, watchjournal.NewMaterializer(journal, watchjournal.MaterializerConfig{EventTTL: time.Hour}),
			lease, 14*24*time.Hour, 500*time.Millisecond, func() { close(ready) })
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
			require.True(t, runErr == nil || errors.Is(runErr, context.Canceled), "native %s CDC: %v", kind, runErr)
		case <-time.After(5 * time.Second):
			t.Errorf("owned %s contract reader did not stop", kind)
		}
	})
	select {
	case <-ready:
	case <-done:
		t.Fatalf("native %s CDC failed: %v", kind, runErr)
	case <-time.After(20 * time.Second):
		t.Fatalf("native %s CDC did not become ready", kind)
	}
}
