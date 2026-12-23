// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const claimRaceWriters = 4

// claimRaceTransient reports contention that a writer retries: another
// operation holds the Namespace or the read version went stale.
func claimRaceTransient(err error) bool {
	return errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrProjectionNotReady)
}

// raceCreates runs one creator per candidate at once. Each retries contention
// with a fresh incarnation until it commits or the claim is held.
func raceCreates(t *testing.T, ds datastore.Datastore, candidates []*datastore.ProductVariant) []error {
	t.Helper()
	results := make([]error, len(candidates))
	var start, done sync.WaitGroup
	start.Add(1)
	for i, candidate := range candidates {
		done.Add(1)
		go func() {
			defer done.Done()
			start.Wait()
			// An owned operation holds the Namespace until it closes; bound
			// the retries by time, not by count. A race settles within seconds; the
			// bound fails a stalled release instead of hiding it.
			for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
				attempt := *candidate
				attempt.UID = uuid.NewString()
				err := ds.CreateProductVariant(t.Context(), &attempt)
				if err == nil {
					*candidate = attempt
				}
				results[i] = err
				if !claimRaceTransient(err) {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
	}
	start.Done()
	done.Wait()
	return results
}

func requireOneRaceWinner(t *testing.T, results []error) int {
	t.Helper()
	winner := -1
	for i, err := range results {
		if err == nil {
			require.Equal(t, -1, winner, "only one writer may take the claim")
			winner = i
			continue
		}
		require.ErrorIs(t, err, datastore.ErrAlreadyExists, "writer %d", i)
	}
	require.NotEqual(t, -1, winner, "one writer takes the claim: %v", results)
	return winner
}

// RunProductVariantClaimRaceContract verifies that concurrent writers
// competing for one name, SKU or option combination produce exactly one owner.
func RunProductVariantClaimRaceContract(t *testing.T, ds datastore.Datastore) {
	t.Run("competing creates take a name once", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 0)
		candidates := make([]*datastore.ProductVariant, claimRaceWriters)
		for i := range candidates {
			candidates[i] = testutil.ProductVariantSource(&datastore.ProductVariant{
				Namespace: f.parent.Namespace, Name: "contested", RepositoryID: f.repositoryID,
				CreationTimestamp: f.created.Add(time.Duration(i+1) * time.Millisecond),
				ProductRefName:    f.parent.Name, TranslationTargetSource: f.parent.TranslationTargetSource,
			})
		}
		winner := requireOneRaceWinner(t, raceCreates(t, ds, candidates))
		got, err := ds.GetProductVariantByName(t.Context(), f.parent.Namespace, "contested")
		require.NoError(t, err)
		assert.Equal(t, candidates[winner].UID, got.UID)
	})

	t.Run("competing creates take a SKU once", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 0)
		candidates := make([]*datastore.ProductVariant, claimRaceWriters)
		for i := range candidates {
			candidates[i] = testutil.ProductVariantSource(&datastore.ProductVariant{
				Namespace: f.parent.Namespace, Name: "sku-writer-" + string(rune('a'+i)), SKU: "contested-sku",
				RepositoryID: f.repositoryID, CreationTimestamp: f.created.Add(time.Duration(i+1) * time.Millisecond),
				ProductRefName: f.parent.Name, TranslationTargetSource: f.parent.TranslationTargetSource,
			})
		}
		winner := requireOneRaceWinner(t, raceCreates(t, ds, candidates))
		got, err := ds.GetProductVariantBySKU(t.Context(), f.parent.Namespace, "contested-sku")
		require.NoError(t, err)
		assert.Equal(t, candidates[winner].UID, got.UID)
		for i, candidate := range candidates {
			if i == winner {
				continue
			}
			_, err := ds.GetProductVariantByName(t.Context(), f.parent.Namespace, candidate.Name)
			require.ErrorIs(t, err, datastore.ErrNotFound, "a losing SKU writer leaves no variant")
		}
	})

	t.Run("competing resolutions accept a combination once", func(t *testing.T) {
		f := newResolutionFixture(t, ds, claimRaceWriters)
		lifecycle, ok := ds.(datastore.ProductVariantLifecycleStore)
		require.True(t, ok)
		results := make([]error, len(f.variants))
		var start, done sync.WaitGroup
		start.Add(1)
		for i, variant := range f.variants {
			done.Add(1)
			go func() {
				defer done.Done()
				start.Wait()
				for range 30 {
					current, err := ds.GetProductVariant(t.Context(), variant.UID)
					if err != nil {
						results[i] = err
						return
					}
					_, err = lifecycle.UpdateProductVariantStatus(t.Context(), current.Namespace, current.Name, current.UID,
						f.patch(current, true))
					results[i] = err
					if !claimRaceTransient(err) {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
		}
		start.Done()
		done.Wait()

		accepted := 0
		for i, err := range results {
			if err == nil {
				accepted++
				continue
			}
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "variant %d: a held combination is never accepted", i)
		}
		require.Equal(t, 1, accepted, "exactly one variant accepts the combination: %v", results)
		holders := 0
		for _, variant := range f.variants {
			current, err := ds.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			var status struct {
				Resolved *struct {
					SelectedOptionsHash string `json:"selectedOptionsHash"`
				} `json:"resolved"`
			}
			require.NoError(t, json.Unmarshal(current.Status, &status))
			if status.Resolved != nil && status.Resolved.SelectedOptionsHash != "" {
				holders++
			}
		}
		require.Equal(t, 1, holders, "exactly one variant records the canonical selection")
	})
}
