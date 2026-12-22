// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func registryListingDriftScan(model *productRegistryModel) func(context.Context, string, string, int) ([]productRegistryEntry, error) {
	return func(_ context.Context, kind, after string, limit int) ([]productRegistryEntry, error) {
		model.mu.Lock()
		defer model.mu.Unlock()
		var keys []string
		for key := range model.entries {
			if key.Kind == kind && key.Key > after {
				keys = append(keys, key.Key)
			}
		}
		sort.Strings(keys)
		var entries []productRegistryEntry
		for _, key := range keys[:min(limit, len(keys))] {
			entries = append(entries, model.entries[productRegistryKey{kind, key}])
		}
		return entries, nil
	}
}

func TestProductRegistryActiveListingDriftRepairsAndResumes(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	var keys []productRegistryKey
	for _, uid := range []string{
		"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1",
		"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb2",
		"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb3",
	} {
		image := productRegistryAuthorityFixture(t, uid, "name")
		key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
		require.NoError(t, err)
		raw, err := json.Marshal(image)
		require.NoError(t, err)
		model.entries[key] = productRegistryEntry{Key: key, Version: 1, Payload: raw}
		keys = append(keys, key)
	}
	staleKey := productRegistryKey{productRegistryListing, keys[1].Key}
	model.entries[staleKey] = productRegistryEntry{Key: staleKey, Version: 1, Payload: []byte("stale")}
	deleted := model.entries[keys[2]]
	deleted.Tombstone = true
	model.entries[keys[2]] = deleted
	deletedIndex := productRegistryKey{productRegistryListing, keys[2].Key}
	model.entries[deletedIndex] = productRegistryEntry{Key: deletedIndex, Version: 1, Payload: []byte("deleted")}
	orphan := productRegistryKey{productRegistryListing, "orphan"}
	model.entries[orphan] = productRegistryEntry{Key: orphan, Version: 1, Payload: []byte("orphan")}
	scan := registryListingDriftScan(model)
	store := &productRegistryAuthorityModel{registry: model, loseAck: true}
	err := runProductRegistryListingDriftTurn(t.Context(), func(ctx context.Context, kind string) (bool, error) {
		return advanceProductRegistryListingDrift(ctx, fence, kind, store, scan, model.execute)
	})
	require.EqualError(t, err, "lost acknowledgement")
	require.Contains(t, model.entries, productRegistryListingDriftKey(productRegistryListing))
	restarted := &productRegistryAuthorityModel{registry: model}
	for range 12 {
		err := runProductRegistryListingDriftTurn(t.Context(), func(ctx context.Context, kind string) (bool, error) {
			return advanceProductRegistryListingDrift(ctx, fence, kind, restarted, scan, model.execute)
		})
		require.NoError(t, err)
	}
	for _, key := range keys[:2] {
		index := productRegistryKey{productRegistryListing, key.Key}
		require.Equal(t, model.entries[key].Payload, model.entries[index].Payload)
		require.Equal(t, model.entries[key].Version, model.entries[index].Version)
	}
	require.NotContains(t, model.entries, deletedIndex)
	require.NotContains(t, model.entries, orphan)
	require.Equal(t, deleted, model.entries[keys[2]])
}

func TestProductRegistryActiveListingDriftFencesRacingWorkers(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
	require.NoError(t, err)
	raw, err := json.Marshal(image)
	require.NoError(t, err)
	authority := productRegistryEntry{Key: key, Version: 1, Payload: raw}
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{key: authority}}
	scan := registryListingDriftScan(model)
	store := &productRegistryAuthorityModel{registry: model}
	next := authority
	next.Version = 2
	next.Tombstone = true
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, store, scan, model.execute)
	require.NoError(t, err)
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, store, scan,
		func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
			require.NoError(t, applyProductRegistryChanges(ctx, fence, []productRegistryChange{{Expected: 1, Entry: next}}, model.execute))
			return model.execute(ctx, statements)
		})
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.NotContains(t, model.entries, productRegistryKey{productRegistryListing, key.Key})
	require.Contains(t, model.entries, productRegistryListingDriftKey(productRegistryAuthority))

	stale := &productRegistryAuthorityModel{registry: model}
	once := false
	stale.afterRead = func(read productRegistryKey) {
		if read == productRegistryListingDriftKey(productRegistryAuthority) && !once {
			once = true
			_, err := advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, store, scan, model.execute)
			require.NoError(t, err)
		}
	}
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, stale, scan, model.execute)
	require.True(t, errors.Is(err, datastore.ErrConflict))
	require.Contains(t, model.entries, productRegistryListingDriftKey(productRegistryAuthority))
}

func TestProductRegistryActiveListingDriftFinishesEmptySweep(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: model}
	scan := registryListingDriftScan(model)
	for _, kind := range []string{productRegistryListing, productRegistryAuthority} {
		done, err := advanceProductRegistryListingDrift(t.Context(), fence, kind, store, scan, model.execute)
		require.NoError(t, err)
		require.True(t, done)
	}
}

func TestProductRegistryListingDriftDoesNotWaitForAuthorityTombstones(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	for i := 0; i < 10000; i++ {
		key := productRegistryKey{productRegistryAuthority, fmt.Sprintf("deleted-%05d", i)}
		model.entries[key] = productRegistryEntry{Key: key, Version: 1, Tombstone: true}
	}
	orphan := productRegistryKey{productRegistryListing, "orphan"}
	model.entries[orphan] = productRegistryEntry{Key: orphan, Version: 1, Payload: []byte("orphan")}
	store := &productRegistryAuthorityModel{registry: model}
	scan := registryListingDriftScan(model)
	err := runProductRegistryListingDriftTurn(t.Context(), func(ctx context.Context, kind string) (bool, error) {
		return advanceProductRegistryListingDrift(ctx, fence, kind, store, scan, model.execute)
	})
	require.NoError(t, err)
	require.NotContains(t, model.entries, orphan)
	require.Contains(t, model.entries, productRegistryListingDriftKey(productRegistryAuthority))
	require.Contains(t, model.entries, productRegistryListingDriftKey(productRegistryListing))
}

func TestProductRegistryListingDriftBatchesTombstonesBeforeMissingLiveRow(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	for i := 0; i < 10000; i++ {
		key := productRegistryKey{productRegistryAuthority, fmt.Sprintf("%05d", i)}
		model.entries[key] = productRegistryEntry{Key: key, Version: 1, Tombstone: true}
	}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
	require.NoError(t, err)
	raw, err := json.Marshal(image)
	require.NoError(t, err)
	model.entries[key] = productRegistryEntry{Key: key, Version: 1, Payload: raw}
	index := productRegistryKey{productRegistryListing, key.Key}
	scan := registryListingDriftScan(model)
	for turn := 0; turn < 42; turn++ {
		// A new store models a restarted worker reading the durable cursor.
		store := &productRegistryAuthorityModel{registry: model}
		_, err := advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, store, scan, model.execute)
		require.NoError(t, err)
		if _, ok := model.entries[index]; ok {
			require.LessOrEqual(t, turn+1, 41)
			return
		}
	}
	t.Fatal("missing listing was not repaired after the bounded tombstone scan")
}

type failSecondRegistryDriftRead struct {
	productRegistryAuthorityStore
	reads int
}

func (s *failSecondRegistryDriftRead) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	if key.Kind == productRegistryAuthority {
		s.reads++
		if s.reads == 2 {
			return productRegistryEntry{}, errors.New("interrupted scan")
		}
	}
	return s.productRegistryAuthorityStore.read(ctx, key)
}

func TestProductRegistryListingDriftCheckpointsPartialLiveBatch(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	for _, name := range []string{"a", "b", "c"} {
		for _, kind := range []string{productRegistryAuthority, productRegistryListing} {
			key := productRegistryKey{kind, name}
			model.entries[key] = productRegistryEntry{Key: key, Version: 1, Payload: []byte("row")}
		}
	}
	store := &productRegistryAuthorityModel{registry: model}
	scan := registryListingDriftScan(model)
	failing := &failSecondRegistryDriftRead{productRegistryAuthorityStore: store}
	_, err := advanceProductRegistryListingDrift(t.Context(), fence, productRegistryListing, failing, scan, model.execute)
	require.NoError(t, err)
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryListing, failing, scan, model.execute)
	require.NoError(t, err)
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryListing, failing, scan, model.execute)
	require.EqualError(t, err, "interrupted scan")
	progress, err := store.read(t.Context(), productRegistryListingDriftKey(productRegistryListing))
	require.NoError(t, err)
	var state productRegistryListingDriftProgress
	require.NoError(t, json.Unmarshal(progress.Payload, &state))
	require.Equal(t, []string{"b", "c"}, state.Pending)
	previousVersion := progress.Version
	restarted := &productRegistryAuthorityModel{registry: model}
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryListing, restarted, scan, model.execute)
	require.NoError(t, err)
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryListing, restarted, scan, model.execute)
	require.NoError(t, err)
	progress, err = restarted.read(t.Context(), productRegistryListingDriftKey(productRegistryListing))
	require.NoError(t, err)
	require.Equal(t, previousVersion+2, progress.Version)
	state = productRegistryListingDriftProgress{}
	require.NoError(t, json.Unmarshal(progress.Payload, &state))
	require.Empty(t, state.Pending)
	require.Equal(t, "c", state.After)
}

type countedRegistryDriftStore struct {
	productRegistryAuthorityStore
	reads     atomic.Int32
	writes    atomic.Int32
	rowReads  atomic.Int32
	rowsReady chan struct{}
}

func (s *countedRegistryDriftStore) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	s.reads.Add(1)
	if s.rowsReady != nil && (key.Kind == productRegistryAuthority || key.Kind == productRegistryListing) {
		if s.rowReads.Add(1) == 2 {
			close(s.rowsReady)
		}
		select {
		case <-s.rowsReady:
		case <-ctx.Done():
			return productRegistryEntry{}, ctx.Err()
		}
	}
	return s.productRegistryAuthorityStore.read(ctx, key)
}

func (s *countedRegistryDriftStore) write(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	s.writes.Add(1)
	return s.productRegistryAuthorityStore.write(ctx, fence, changes)
}

func TestProductRegistryListingDriftResumesAcrossSlowTurns(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
	require.NoError(t, err)
	raw, err := json.Marshal(image)
	require.NoError(t, err)
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
		key: {Key: key, Version: 1, Payload: raw},
	}}
	store := &countedRegistryDriftStore{productRegistryAuthorityStore: &productRegistryAuthorityModel{registry: model}}
	scan := registryListingDriftScan(model)
	var scans atomic.Int32
	countedScan := func(ctx context.Context, kind, after string, limit int) ([]productRegistryEntry, error) {
		scans.Add(1)
		return scan(ctx, kind, after, limit)
	}
	_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, store, countedScan, model.execute)
	require.NoError(t, err)
	require.EqualValues(t, 1, store.reads.Load())
	require.EqualValues(t, 1, scans.Load())
	require.EqualValues(t, 1, store.writes.Load())
	// Restart after the durable scan; the two row reads run concurrently.
	restarted := &countedRegistryDriftStore{
		productRegistryAuthorityStore: &productRegistryAuthorityModel{registry: model},
		rowsReady:                     make(chan struct{}),
	}
	var repairs atomic.Int32
	turn, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = advanceProductRegistryListingDrift(turn, fence, productRegistryAuthority, restarted, countedScan,
		func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
			repairs.Add(1)
			return model.execute(ctx, statements)
		})
	require.NoError(t, err)
	require.EqualValues(t, 3, restarted.reads.Load())
	require.EqualValues(t, 1, repairs.Load())
	require.Contains(t, model.entries, productRegistryKey{productRegistryListing, key.Key})
	progress := model.entries[productRegistryListingDriftKey(productRegistryAuthority)]
	var state productRegistryListingDriftProgress
	require.NoError(t, json.Unmarshal(progress.Payload, &state))
	require.Empty(t, state.Pending)
	require.Equal(t, key.Key, state.After)
}

type nearTimeoutRegistryDriftStore struct{ productRegistryAuthorityStore }

func nearDriverTimeout(ctx context.Context) error {
	request, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	select {
	case <-time.After(44 * time.Second):
		return nil
	case <-request.Done():
		return request.Err()
	}
}

func (s nearTimeoutRegistryDriftStore) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	if err := nearDriverTimeout(ctx); err != nil {
		return productRegistryEntry{}, err
	}
	return s.productRegistryAuthorityStore.read(ctx, key)
}

func (s nearTimeoutRegistryDriftStore) write(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	if err := nearDriverTimeout(ctx); err != nil {
		return err
	}
	return s.productRegistryAuthorityStore.write(ctx, fence, changes)
}

func TestProductRegistryListingDriftNearDriverTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
		image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
		key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
		require.NoError(t, err)
		raw, err := json.Marshal(image)
		require.NoError(t, err)
		model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
			key: {Key: key, Version: 1, Payload: raw},
		}}
		store := nearTimeoutRegistryDriftStore{&productRegistryAuthorityModel{registry: model}}
		scan := registryListingDriftScan(model)
		start := time.Now()
		err = runProductRegistryListingDriftTurn(t.Context(), func(ctx context.Context, kind string) (bool, error) {
			return advanceProductRegistryListingDrift(ctx, fence, kind, store,
				func(ctx context.Context, kind, after string, limit int) ([]productRegistryEntry, error) {
					if err := nearDriverTimeout(ctx); err != nil {
						return nil, err
					}
					return scan(ctx, kind, after, limit)
				},
				func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
					if err := nearDriverTimeout(ctx); err != nil {
						return false, err
					}
					return model.execute(ctx, statements)
				})
		})
		require.NoError(t, err)
		require.Greater(t, time.Since(start), 8*time.Second)
		require.Contains(t, model.entries, productRegistryKey{productRegistryListing, key.Key})
	})
}

type interruptedRegistryDriftStore struct {
	productRegistryAuthorityStore
	fail func(string) error
}

func (s interruptedRegistryDriftStore) read(ctx context.Context, key productRegistryKey) (productRegistryEntry, error) {
	stage := "progress"
	if key.Kind == productRegistryAuthority {
		stage = "authority"
	} else if key.Kind == productRegistryListing {
		stage = "listing"
	}
	if err := s.fail(stage); err != nil {
		return productRegistryEntry{}, err
	}
	return s.productRegistryAuthorityStore.read(ctx, key)
}

func (s interruptedRegistryDriftStore) write(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	if err := s.fail("save"); err != nil {
		return err
	}
	return s.productRegistryAuthorityStore.write(ctx, fence, changes)
}

func TestProductRegistryListingDriftRestartsAtEveryStage(t *testing.T) {
	for _, stage := range []string{"scan-progress", "scan", "save", "inspect-progress", "authority", "listing", "repair", "repair-ack"} {
		t.Run(stage, func(t *testing.T) {
			fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
			image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
			key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
			require.NoError(t, err)
			raw, err := json.Marshal(image)
			require.NoError(t, err)
			model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
				key: {Key: key, Version: 1, Payload: raw},
			}}
			base := &productRegistryAuthorityModel{registry: model}
			scan := registryListingDriftScan(model)
			if stage != "scan-progress" && stage != "scan" && stage != "save" {
				_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, base, scan, model.execute)
				require.NoError(t, err)
			}
			failure := errors.New("injected restart")
			target := stage
			if stage == "scan-progress" || stage == "inspect-progress" {
				target = "progress"
			}
			var fired atomic.Bool
			fail := func(current string) error {
				if current == target && fired.CompareAndSwap(false, true) {
					return failure
				}
				return nil
			}
			store := interruptedRegistryDriftStore{productRegistryAuthorityStore: base, fail: fail}
			_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, store,
				func(ctx context.Context, kind, after string, limit int) ([]productRegistryEntry, error) {
					if err := fail("scan"); err != nil {
						return nil, err
					}
					return scan(ctx, kind, after, limit)
				},
				func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
					if err := fail("repair"); err != nil {
						return false, err
					}
					applied, err := model.execute(ctx, statements)
					if err == nil {
						err = fail("repair-ack")
					}
					return applied, err
				})
			require.ErrorIs(t, err, failure)
			require.True(t, fired.Load())
			restarted := &productRegistryAuthorityModel{registry: model}
			index := productRegistryKey{productRegistryListing, key.Key}
			for range 3 {
				if _, exists := model.entries[index]; exists {
					break
				}
				_, err = advanceProductRegistryListingDrift(t.Context(), fence, productRegistryAuthority, restarted, scan, model.execute)
				require.NoError(t, err)
			}
			require.Equal(t, raw, model.entries[index].Payload)
		})
	}
}

func TestProductRegistryListingDriftBatchesLiveAuthority(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	for i := 0; i < 640; i++ {
		for _, kind := range []string{productRegistryAuthority, productRegistryListing} {
			key := productRegistryKey{kind, fmt.Sprintf("%05d", i)}
			model.entries[key] = productRegistryEntry{Key: key, Version: 1, Payload: []byte("row")}
		}
	}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
	require.NoError(t, err)
	raw, err := json.Marshal(image)
	require.NoError(t, err)
	model.entries[key] = productRegistryEntry{Key: key, Version: 1, Payload: raw}
	index := productRegistryKey{productRegistryListing, key.Key}
	store := &productRegistryAuthorityModel{registry: model}
	scan := registryListingDriftScan(model)
	for turn := 0; turn < 6; turn++ {
		steps := 0
		err := runProductRegistryListingDriftTurn(t.Context(), func(ctx context.Context, kind string) (bool, error) {
			if kind == productRegistryListing {
				return true, nil
			}
			steps++
			return advanceProductRegistryListingDrift(ctx, fence, kind, store, scan, model.execute)
		})
		require.NoError(t, err)
		require.LessOrEqual(t, steps, productRegistryListingDriftSteps)
		if turn == 0 {
			require.Equal(t, productRegistryListingDriftSteps, steps)
			var progress productRegistryListingDriftProgress
			require.NoError(t, json.Unmarshal(model.entries[productRegistryListingDriftKey(productRegistryAuthority)].Payload, &progress))
			require.Equal(t, "00127", progress.After)
			require.Empty(t, progress.Pending)
		}
		if _, ok := model.entries[index]; ok {
			return
		}
	}
	t.Fatal("missing entry was not reached through the live authority batches")
}

func TestProductRegistryListingDriftTurnPreservesFailuresAndSchedulesBothKinds(t *testing.T) {
	failure := errors.New("storage failed")
	for _, kind := range []string{productRegistryAuthority, productRegistryListing} {
		t.Run(kind, func(t *testing.T) {
			seen := map[string]bool{}
			err := runProductRegistryListingDriftTurn(t.Context(), func(_ context.Context, current string) (bool, error) {
				seen[current] = true
				if current == kind {
					return false, failure
				}
				return true, nil
			})
			require.ErrorIs(t, err, failure)
			require.True(t, seen[productRegistryAuthority])
			require.True(t, seen[productRegistryListing])
		})
	}
	err := runProductRegistryListingDriftTurn(t.Context(), func(context.Context, string) (bool, error) {
		return false, errors.Join(datastore.ErrConflict, failure)
	})
	require.ErrorIs(t, err, failure)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = runProductRegistryListingDriftTurn(ctx, func(context.Context, string) (bool, error) {
		t.Fatal("canceled turn started another operation")
		return false, nil
	})
	require.ErrorIs(t, err, context.Canceled)
}
