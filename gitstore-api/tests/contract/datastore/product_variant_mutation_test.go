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
	store      datastore.Datastore
	namespace  string
	repository string
}

func newMutationFixture(t *testing.T, ds datastore.Datastore) mutationFixture {
	t.Helper()
	namespace := "mut-" + uuid.NewString()[:8]
	require.NoError(t, ds.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: namespace, ResourceVersion: "1"}))
	repository := uuid.NewString()
	require.NoError(t, ds.CreateRepository(t.Context(), &datastore.Repository{UID: repository, Namespace: namespace, Name: "catalog", ResourceVersion: "1"}))
	return mutationFixture{store: ds, namespace: namespace, repository: repository}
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

// candidate returns the authored next state assigning sku at version 8.
func (f mutationFixture) candidate(source *datastore.ProductVariant, sku string) *datastore.ProductVariant {
	candidate := *source
	candidate.SKU, candidate.ResourceVersion, candidate.Spec = sku, "8", skuSpec(sku)
	candidate.Generation = source.Generation + 1
	return &candidate
}

// RunProductVariantMutationSKUContract verifies first SKU assignment,
// immutability, uniqueness and watch publication through authored updates.
func RunProductVariantMutationSKUContract(t *testing.T, ds datastore.Datastore) {
	t.Run("authoring is supported", func(t *testing.T) {
		require.True(t, datastore.ProductVariantAuthoringSupported(ds))
	})

	t.Run("first assignment", func(t *testing.T) {
		f := newMutationFixture(t, ds)
		source := f.variant(t, "blue", "")
		require.NoError(t, f.store.UpdateProductVariant(t.Context(), f.candidate(source, "SKU-1"), "7"))
		owner, err := f.store.GetProductVariantBySKU(t.Context(), f.namespace, "SKU-1")
		require.NoError(t, err)
		assert.Equal(t, source.UID, owner.UID)
		assert.Equal(t, "8", owner.ResourceVersion)
		assert.Equal(t, source.Generation+1, owner.Generation)
		assert.Empty(t, owner.MutationIntent)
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
			err := f.store.UpdateProductVariant(t.Context(), f.candidate(source, test.after), "7")
			require.ErrorIs(t, err, test.want, test.name)
			current, err := f.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			assert.Equal(t, test.before, current.SKU, test.name)
			assert.Equal(t, "7", current.ResourceVersion, test.name)
			assert.Empty(t, current.MutationIntent, test.name)
		}
	})

	t.Run("only committed writes publish watch events", func(t *testing.T) {
		capable, ok := ds.(datastore.ResourceWatchCapable)
		if !ok {
			t.Skip("backend has no resource watch journal")
		}
		journal := capable.ResourceWatchJournal()
		startCatalogContractCDC(t, ds, journal, "ProductVariant")
		f := newMutationFixture(t, ds)
		source := f.variant(t, "blue", "")
		f.variant(t, "holder", "Held-SKU")
		highWater := func() uint64 {
			bounds, err := journal.Bounds(t.Context())
			require.NoError(t, err)
			return uint64(bounds.HighWater)
		}
		// Let the creation events drain before measuring.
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
		require.ErrorIs(t, f.store.UpdateProductVariant(t.Context(), f.candidate(source, "Held-SKU"), "7"), datastore.ErrAlreadyExists)
		assert.Equal(t, before, settle(), "a refused update publishes nothing")
		require.NoError(t, f.store.UpdateProductVariant(t.Context(), f.candidate(source, "Event-SKU"), "7"))
		assert.Equal(t, before+1, settle(), "a committed update publishes exactly one event")
	})

	t.Run("ordinary update assigns the first SKU once", func(t *testing.T) {
		f := newMutationFixture(t, ds)
		sources := []*datastore.ProductVariant{f.variant(t, "one", ""), f.variant(t, "two", "")}
		var failures [2]error
		var workers sync.WaitGroup
		start := make(chan struct{})
		for i, source := range sources {
			candidate := f.candidate(source, "Plain-SKU")
			workers.Go(func() {
				<-start
				failures[i] = f.store.UpdateProductVariant(t.Context(), candidate, "7")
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
				// A loser either sees the winner's claim or the Namespace
				// fence the winner holds; neither publishes anything.
				require.True(t, errors.Is(failure, datastore.ErrAlreadyExists) || errors.Is(failure, datastore.ErrConflict), failure)
				assert.Empty(t, current.SKU)
				assert.Equal(t, "7", current.ResourceVersion)
				assert.Empty(t, current.MutationIntent)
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
		changed := f.candidate(winner, "Other")
		changed.ResourceVersion = "9"
		require.ErrorIs(t, f.store.UpdateProductVariant(t.Context(), changed, "8"), datastore.ErrConflict)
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
