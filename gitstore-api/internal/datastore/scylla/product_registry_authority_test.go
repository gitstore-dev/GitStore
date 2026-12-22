// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productRegistryAuthorityModel struct {
	registry     *productRegistryModel
	afterRead    func(productRegistryKey)
	loseAck      bool
	loseReads    bool
	disconnected bool
}

func (m *productRegistryAuthorityModel) fence(context.Context) (productRegistryFence, error) {
	m.registry.mu.Lock()
	defer m.registry.mu.Unlock()
	return m.registry.fence, nil
}

func (m *productRegistryAuthorityModel) read(_ context.Context, key productRegistryKey) (productRegistryEntry, error) {
	if m.disconnected {
		return productRegistryEntry{}, errors.New("connection lost")
	}
	m.registry.mu.Lock()
	entry, found := m.registry.entries[key]
	m.registry.mu.Unlock()
	if m.afterRead != nil {
		m.afterRead(key)
	}
	if !found {
		return productRegistryEntry{}, datastore.ErrNotFound
	}
	return entry, nil
}

func (m *productRegistryAuthorityModel) write(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	err := applyProductRegistryChanges(ctx, fence, changes, m.registry.execute)
	if err == nil && m.loseAck {
		m.loseAck = false
		m.disconnected = m.loseReads
		return errors.New("lost acknowledgement")
	}
	return err
}

func (m *productRegistryAuthorityModel) writeAbortSettlement(ctx context.Context, fence productRegistryFence, changes []productRegistryChange) error {
	return m.write(ctx, fence, changes)
}

func (m *productRegistryAuthorityModel) abortCreate(ctx context.Context, change productRegistryChange) error {
	err := insertProductRegistryCreateAbort(ctx, change, m.registry.execute)
	if err == nil && m.loseAck {
		m.loseAck = false
		m.disconnected = m.loseReads
		return errors.New("lost acknowledgement")
	}
	return err
}

func TestProductRegistryAuthorityConcurrentCreateRetry(t *testing.T) {
	for _, different := range []bool{false, true} {
		t.Run(map[bool]string{false: "same payload", true: "different payload"}[different], func(t *testing.T) {
			registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
			waiting, release := make(chan struct{}), make(chan struct{})
			retry := &productRegistryAuthorityModel{registry: registry}
			operation := "11111111-1111-4111-8111-111111111111"
			key := productRegistryKey{productRegistryProgress, "mutation/" + operation}
			var once sync.Once
			retry.afterRead = func(read productRegistryKey) {
				if read == key {
					once.Do(func() {
						close(waiting)
						<-release
					})
				}
			}
			image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
			result := make(chan error, 1)
			go func() { result <- createProductRegistryAuthority(t.Context(), retry, image, operation) }()
			<-waiting
			winner := image
			if different {
				winner.Body = "different"
			}
			err := createProductRegistryAuthority(t.Context(), &productRegistryAuthorityModel{registry: registry}, winner, operation)
			close(release)
			require.NoError(t, err)
			if different {
				require.ErrorIs(t, <-result, datastore.ErrConflict)
			} else {
				require.NoError(t, <-result)
			}
		})
	}
}

func TestProductRegistryAuthorityRetryAfterRestart(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, "11111111-1111-4111-8111-111111111111"))
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(t.Context(), store, key)
	require.NoError(t, err)
	next := image
	next.ResourceVersion, next.Body = "2", "updated"
	update := "22222222-2222-4222-8222-222222222222"
	disconnected := &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
	require.Error(t, mutateProductRegistryAuthority(t.Context(), disconnected, image.UID, snapshot, &next, "1", update))
	restarted := &productRegistryAuthorityModel{registry: registry}
	fresh, err := readProductRegistrySnapshot(t.Context(), restarted, key)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, fresh, &next, "1", update))
	changed := next
	changed.Body = "different"
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, fresh, &changed, "1", update), datastore.ErrConflict)
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, fresh, &next, "2", update), datastore.ErrConflict)

	deleteID := "33333333-3333-4333-8333-333333333333"
	disconnected = &productRegistryAuthorityModel{registry: registry, loseAck: true, loseReads: true}
	require.Error(t, mutateProductRegistryAuthority(t.Context(), disconnected, image.UID, fresh, nil, "2", deleteID))
	_, err = readProductRegistrySnapshot(t.Context(), restarted, key)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, productRegistrySnapshot{}, nil, "2", deleteID))
	other := registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, other, productRegistrySnapshot{}, nil, "2", deleteID), datastore.ErrConflict)
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, productRegistrySnapshot{}, nil, "1", deleteID), datastore.ErrConflict)
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, productRegistrySnapshot{}, &next, "2", deleteID), datastore.ErrConflict)
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, productRegistrySnapshot{}, nil, "2", "44444444-4444-4444-8444-444444444444"), datastore.ErrConflict)
}

func TestProductRegistryListingIsAtomicWithAuthorityAndStaleWriters(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	first := &productRegistryAuthorityModel{registry: registry}
	second := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	operation := "11111111-1111-4111-8111-111111111111"
	require.NoError(t, createProductRegistryAuthority(t.Context(), first, image, operation))
	authorityKey, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
	require.NoError(t, err)
	indexKey := productRegistryKey{productRegistryListing, authorityKey.Key}
	require.Contains(t, registry.entries, indexKey)
	uidKey, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	stale, err := readProductRegistrySnapshot(t.Context(), first, uidKey)
	require.NoError(t, err)
	next := image
	next.ResourceVersion = "2"
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), second, image.UID, stale, &next, "1",
		"22222222-2222-4222-8222-222222222222"))
	require.Equal(t, registry.entries[authorityKey].Version, registry.entries[indexKey].Version)
	require.Equal(t, registry.entries[authorityKey].Payload, registry.entries[indexKey].Payload)
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), first, image.UID, stale, nil, "1",
		"33333333-3333-4333-8333-333333333333"), datastore.ErrConflict)
	require.Contains(t, registry.entries, indexKey)
	current, err := readProductRegistrySnapshot(t.Context(), second, uidKey)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), second, image.UID, current, nil, "2",
		"44444444-4444-4444-8444-444444444444"))
	require.NotContains(t, registry.entries, indexKey)
	require.True(t, registry.entries[authorityKey].Tombstone)
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), first, image.UID, stale, &next, "1",
		"55555555-5555-4555-8555-555555555555"), datastore.ErrConflict)
	require.NotContains(t, registry.entries, indexKey)
}

func TestProductRegistryAuthorityRetryRacesSnapshotFailure(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, "11111111-1111-4111-8111-111111111111"))
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(t.Context(), store, key)
	require.NoError(t, err)
	next := image
	next.ResourceVersion = "2"
	operation := "22222222-2222-4222-8222-222222222222"
	progressKey := productRegistryKey{productRegistryProgress, "mutation/" + operation}
	retry := &productRegistryAuthorityModel{registry: registry}
	waiting, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	retry.afterRead = func(read productRegistryKey) {
		if read == progressKey {
			once.Do(func() {
				close(waiting)
				<-release
			})
		}
	}
	result := make(chan error, 1)
	go func() {
		result <- mutateProductRegistryAuthority(t.Context(), retry, image.UID, productRegistrySnapshot{}, &next, "1", operation)
	}()
	<-waiting
	err = mutateProductRegistryAuthority(t.Context(), store, image.UID, snapshot, &next, "1", operation)
	close(release)
	require.NoError(t, err)
	require.NoError(t, <-result)
}

func productRegistryAuthorityFixture(t *testing.T, uid, name string) productRegistryImportedAuthority {
	t.Helper()
	id := registryTestUUID(t, uid)
	return productRegistryImportedAuthority{productRow: productRow{
		NamespaceUID: registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), Namespace: "shop",
		UID: id, Name: name, Shard: productNamespaceShard(id.String()),
		CreationTimestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ResourceVersion: "1",
	}}
}

func TestProductRegistryAuthorityCreateUpdateDeleteAndRestart(t *testing.T) {
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	registry := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	create := "11111111-1111-4111-8111-111111111111"
	update := "22222222-2222-4222-8222-222222222222"
	deleteID := "33333333-3333-4333-8333-333333333333"
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, create))
	uidKey, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	nameKey, err := productRegistryNameKey(image.NamespaceUID, image.Name)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(t.Context(), store, uidKey)
	require.NoError(t, err)
	byName, err := readProductRegistrySnapshot(t.Context(), store, nameKey)
	require.NoError(t, err)
	require.Equal(t, snapshot.image.UID, byName.image.UID)
	next := snapshot.image
	next.ResourceVersion, next.Body = "2", "updated"
	store.loseAck = true
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), store, image.UID, snapshot, &next, "1", update))
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), store, image.UID, snapshot, &next, "1", update))
	changed := next
	changed.Body = "different"
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), store, image.UID, snapshot, &changed, "1", update), datastore.ErrConflict)

	// A restarted worker sees the committed update and its durable sink work.
	restarted := &productRegistryAuthorityModel{registry: registry}
	snapshot, err = readProductRegistrySnapshot(t.Context(), restarted, uidKey)
	require.NoError(t, err)
	require.Equal(t, "updated", snapshot.image.Body)
	var event productRegistryMutationRecord
	require.NoError(t, json.Unmarshal(registry.entries[productRegistryKey{productRegistryProgress, "mutation/" + update}].Payload, &event))
	require.Equal(t, "1", event.Before.ResourceVersion)
	require.Equal(t, "2", event.After.ResourceVersion)
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), restarted, image.UID, snapshot, nil, "2", deleteID))
	_, err = readProductRegistrySnapshot(t.Context(), restarted, uidKey)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	_, err = readProductRegistrySnapshot(t.Context(), restarted, nameKey)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.True(t, registry.entries[uidKey].Tombstone)
	require.True(t, registry.entries[nameKey].Tombstone)
}

func TestProductRegistryAuthorityCreateRetryAfterLostAcknowledgement(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry, loseAck: true}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	operation := "11111111-1111-4111-8111-111111111111"
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, operation))
	restarted := &productRegistryAuthorityModel{registry: registry}
	require.NoError(t, createProductRegistryAuthority(t.Context(), restarted, image, operation))
	image.Body = "different"
	require.ErrorIs(t, createProductRegistryAuthority(t.Context(), restarted, image, operation), datastore.ErrConflict)
}

func TestProductRegistryCreateCommitsBeforeProjectionAndRetries(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	operation := "11111111-1111-4111-8111-111111111111"
	image.MutationOperationID = operation
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	attempts := 0
	project := func() (bool, error) {
		attempts++
		current, err := readProductRegistrySnapshot(t.Context(), store, key)
		require.NoError(t, err)
		require.Equal(t, image.UID, current.image.UID)
		if attempts == 1 {
			return false, errors.New("projection unavailable")
		}
		return true, nil
	}
	applied, err := commitProductRegistryCreate(t.Context(), store, &image.productRow, operation, project)
	require.Error(t, err)
	require.False(t, applied)
	require.Contains(t, registry.entries, productRegistryKey{productRegistryProgress, "mutation/" + operation})
	applied, err = commitProductRegistryCreate(t.Context(), store, &image.productRow, operation, project)
	require.NoError(t, err)
	require.True(t, applied)
	require.Equal(t, 2, attempts)

	competitor := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	competitor.MutationOperationID = "22222222-2222-4222-8222-222222222222"
	_, err = commitProductRegistryCreate(t.Context(), store, &competitor.productRow, competitor.MutationOperationID, project)
	require.ErrorIs(t, err, datastore.ErrAlreadyExists)
	require.Equal(t, 2, attempts)
}

func TestProductRegistryAuthorityUniquenessAndRetirement(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	one := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	two := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	operations := []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for i, image := range []productRegistryImportedAuthority{one, two} {
		wg.Add(1)
		go func(i int, image productRegistryImportedAuthority) {
			defer wg.Done()
			results <- createProductRegistryAuthority(t.Context(), store, image, operations[i])
		}(i, image)
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		} else {
			require.Error(t, err)
		}
	}
	require.Equal(t, 1, success)
	nameKey, err := productRegistryNameKey(one.NamespaceUID, one.Name)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(t.Context(), store, nameKey)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(t.Context(), store, snapshot.image.UID, snapshot, nil, "1", "33333333-3333-4333-8333-333333333333"))
	replacement := two
	if snapshot.image.UID == replacement.UID {
		replacement = one
	}
	require.ErrorIs(t, createProductRegistryAuthority(t.Context(), store, replacement, "44444444-4444-4444-8444-444444444444"), datastore.ErrProjectionNotReady)
}

func TestProductRegistryNameReuseWaitsForDeleteSettlement(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	replacement := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	create := "11111111-1111-4111-8111-111111111111"
	deletion := "22222222-2222-4222-8222-222222222222"
	reuse := "33333333-3333-4333-8333-333333333333"
	ctx := t.Context()
	require.NoError(t, createProductRegistryAuthority(ctx, store, image, create))
	uidKey, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	before, err := readProductRegistrySnapshot(ctx, store, uidKey)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(ctx, store, image.UID, before, nil, "1", deletion))

	intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: image.UID,
		NamespaceUID: image.NamespaceUID, CreationTimestamp: image.CreationTimestamp}
	require.ErrorIs(t, createProductRegistryAuthority(ctx, store, replacement, reuse), datastore.ErrProjectionNotReady)
	interrupted := &productRegistryAuthorityModel{registry: registry, loseAck: true}
	require.Error(t, settleProductRegistryDelete(ctx, interrupted, intent, &image.productRow))

	restarted := &productRegistryAuthorityModel{registry: registry}
	require.NoError(t, settleProductRegistryDelete(ctx, restarted, intent, &image.productRow))
	require.NoError(t, createProductRegistryAuthority(ctx, restarted, replacement, reuse))
	nameKey, err := productRegistryNameKey(image.NamespaceUID, image.Name)
	require.NoError(t, err)
	current, err := readProductRegistrySnapshot(ctx, restarted, nameKey)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.image.UID)
	require.Equal(t, before.nameClaim.Generation+2, current.nameClaim.Generation)

	require.NoError(t, settleProductRegistryDelete(ctx, restarted, intent, &image.productRow))
	require.NoError(t, mutateProductRegistryAuthority(ctx, restarted, image.UID, before, nil, "1", deletion))
	current, err = readProductRegistrySnapshot(ctx, restarted, nameKey)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.image.UID, "a delayed delete retry must not remove the replacement")
	require.ErrorIs(t, createProductRegistryAuthority(ctx, restarted, image, "44444444-4444-4444-8444-444444444444"), datastore.ErrAlreadyExists)
}

func TestProductRegistryReuseImportedAbortedCreate(t *testing.T) {
	for _, withUID := range []bool{false, true} {
		t.Run(map[bool]string{false: "partial claim", true: "both claims"}[withUID], func(t *testing.T) {
			registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
			store := &productRegistryAuthorityModel{registry: registry}
			old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
			replacement := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
			operation := "11111111-1111-4111-8111-111111111111"
			reuse := "22222222-2222-4222-8222-222222222222"
			ctx := t.Context()
			nameKey, err := productRegistryNameKey(old.NamespaceUID, old.Name)
			require.NoError(t, err)
			uidKey, err := productRegistryUIDKey(old.UID)
			require.NoError(t, err)
			state, generation := "RELEASED", int64(1)
			source := productRegistrySourceRow{namespace: old.NamespaceUID, uid: &old.UID, created: &old.CreationTimestamp,
				name: &old.Name, shard: productNamespaceShard(old.Name), generation: &generation, operation: &operation, state: &state}
			nameRecord, err := productRegistryImportClaimRecord(productRegistryName, source)
			require.NoError(t, err)
			registry.entries[nameKey] = productRegistryEntry{Key: nameRecord.key, Version: 1, Payload: nameRecord.payload, Tombstone: nameRecord.tombstone}
			var uidRecord *productRegistryImportRecord
			if withUID {
				uidRecord, err = productRegistryImportClaimRecord(productRegistryUID, source)
				require.NoError(t, err)
				registry.entries[uidKey] = productRegistryEntry{Key: uidRecord.key, Version: 1, Payload: uidRecord.payload, Tombstone: uidRecord.tombstone}
			}
			require.ErrorIs(t, createProductRegistryAuthority(ctx, store, replacement, reuse), datastore.ErrProjectionNotReady)
			abort, err := productRegistryCreateAbortChange(operation, &old.productRow)
			require.NoError(t, err)
			require.NoError(t, store.abortCreate(ctx, abort))
			require.ErrorIs(t, createProductRegistryAuthority(ctx, store, old, operation), datastore.ErrConflict)
			require.NoError(t, createProductRegistryAuthority(ctx, store, replacement, reuse))
			current, err := readProductRegistrySnapshot(ctx, store, nameKey)
			require.NoError(t, err)
			require.Equal(t, replacement.UID, current.image.UID)
			if withUID {
				require.Equal(t, uidRecord.payload, registry.entries[uidKey].Payload)
				require.ErrorIs(t, createProductRegistryAuthority(ctx, store, old, "33333333-3333-4333-8333-333333333333"), datastore.ErrAlreadyExists)
			}
		})
	}
}

func TestRejectedProductCreateRecordsAbortBeforeClaimCleanup(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	operation := "11111111-1111-4111-8111-111111111111"
	image.MutationOperationID = operation
	payload, err := json.Marshal(productMutationPayload{Next: &image.productRow})
	require.NoError(t, err)
	intent := productMutationIntent{Operation: "create", OperationID: operation,
		NamespaceUID: image.NamespaceUID, ProductUID: image.UID, CreationTimestamp: image.CreationTimestamp, Payload: string(payload)}
	ctx := t.Context()
	cleaned := false
	store.disconnected = true
	err = cleanupRejectedProductCreateClaims(ctx, store, intent, &image.productRow, func() error {
		cleaned = true
		return nil
	})
	require.Error(t, err)
	require.False(t, cleaned)
	store.disconnected = false
	err = cleanupRejectedProductCreateClaims(ctx, store, intent, &image.productRow, func() error {
		aborted, err := productRegistryCreateWasAborted(ctx, store, productRegistryClaimFor(image.productRow, operation))
		require.NoError(t, err)
		require.True(t, aborted)
		cleaned = true
		return nil
	})
	require.NoError(t, err)
	require.True(t, cleaned)
	require.ErrorIs(t, createProductRegistryAuthority(ctx, store, image, operation), datastore.ErrConflict)
}

func TestProductRegistryReuseRejectsNonAbortDecision(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	replacement := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	ctx := t.Context()
	require.NoError(t, createProductRegistryAuthority(ctx, store, old, "11111111-1111-4111-8111-111111111111"))
	key, err := productRegistryUIDKey(old.UID)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(ctx, store, key)
	require.NoError(t, err)
	deletion := "22222222-2222-4222-8222-222222222222"
	require.NoError(t, mutateProductRegistryAuthority(ctx, store, old.UID, snapshot, nil, "1", deletion))
	require.ErrorIs(t, createProductRegistryAuthority(ctx, store, replacement, "33333333-3333-4333-8333-333333333333"), datastore.ErrProjectionNotReady)
}

func TestProductRegistryAbortedImportFencesCompetingReuse(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	writer := &productRegistryAuthorityModel{registry: registry}
	old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	first := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	second := productRegistryAuthorityFixture(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd", "name")
	operation := "11111111-1111-4111-8111-111111111111"
	state, generation := "RELEASED", int64(1)
	source := productRegistrySourceRow{namespace: old.NamespaceUID, uid: &old.UID, created: &old.CreationTimestamp,
		name: &old.Name, shard: productNamespaceShard(old.Name), generation: &generation, operation: &operation, state: &state}
	record, err := productRegistryImportClaimRecord(productRegistryName, source)
	require.NoError(t, err)
	registry.entries[record.key] = productRegistryEntry{Key: record.key, Version: 1, Payload: record.payload, Tombstone: true}
	abort, err := productRegistryCreateAbortChange(operation, &old.productRow)
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, writer.abortCreate(ctx, abort))
	delayed := &productRegistryAuthorityModel{registry: registry}
	delayed.afterRead = func(key productRegistryKey) {
		if key == abort.Entry.Key {
			delayed.afterRead = nil
			require.NoError(t, createProductRegistryAuthority(ctx, writer, second, "33333333-3333-4333-8333-333333333333"))
		}
	}
	require.ErrorIs(t, createProductRegistryAuthority(ctx, delayed, first, "22222222-2222-4222-8222-222222222222"), datastore.ErrConflict)
	current, err := readProductRegistrySnapshot(ctx, writer, record.key)
	require.NoError(t, err)
	require.Equal(t, second.UID, current.image.UID)
}

func TestProductRegistryReuseRacesDeleteSettlement(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	writer := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	replacement := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	ctx := t.Context()
	require.NoError(t, createProductRegistryAuthority(ctx, writer, image, "11111111-1111-4111-8111-111111111111"))
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(ctx, writer, key)
	require.NoError(t, err)
	deletion := "22222222-2222-4222-8222-222222222222"
	require.NoError(t, mutateProductRegistryAuthority(ctx, writer, image.UID, snapshot, nil, "1", deletion))
	intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: image.UID,
		NamespaceUID: image.NamespaceUID, CreationTimestamp: image.CreationTimestamp}
	nameKey, err := productRegistryNameKey(image.NamespaceUID, image.Name)
	require.NoError(t, err)
	stale := &productRegistryAuthorityModel{registry: registry}
	stale.afterRead = func(key productRegistryKey) {
		if key == nameKey {
			stale.afterRead = nil
			require.NoError(t, settleProductRegistryDelete(ctx, writer, intent, &image.productRow))
		}
	}
	reuse := "33333333-3333-4333-8333-333333333333"
	require.ErrorIs(t, createProductRegistryAuthority(ctx, stale, replacement, reuse), datastore.ErrProjectionNotReady)
	require.NoError(t, createProductRegistryAuthority(ctx, stale, replacement, reuse))
}

func TestProductRegistryCompetingReuseFencesDelayedCreate(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	writer := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	first := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	second := productRegistryAuthorityFixture(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd", "name")
	ctx := t.Context()
	require.NoError(t, createProductRegistryAuthority(ctx, writer, image, "11111111-1111-4111-8111-111111111111"))
	oldUIDKey, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	before, err := readProductRegistrySnapshot(ctx, writer, oldUIDKey)
	require.NoError(t, err)
	deletion := "22222222-2222-4222-8222-222222222222"
	require.NoError(t, mutateProductRegistryAuthority(ctx, writer, image.UID, before, nil, "1", deletion))
	intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: image.UID,
		NamespaceUID: image.NamespaceUID, CreationTimestamp: image.CreationTimestamp}
	require.NoError(t, settleProductRegistryDelete(ctx, writer, intent, &image.productRow))

	delayed := &productRegistryAuthorityModel{registry: registry}
	delayed.afterRead = func(key productRegistryKey) {
		if key == oldUIDKey {
			delayed.afterRead = nil
			require.NoError(t, createProductRegistryAuthority(ctx, writer, second, "44444444-4444-4444-8444-444444444444"))
		}
	}
	err = createProductRegistryAuthority(ctx, delayed, first, "33333333-3333-4333-8333-333333333333")
	require.ErrorIs(t, err, datastore.ErrConflict)
	nameKey, err := productRegistryNameKey(image.NamespaceUID, image.Name)
	require.NoError(t, err)
	current, err := readProductRegistrySnapshot(ctx, writer, nameKey)
	require.NoError(t, err)
	require.Equal(t, second.UID, current.image.UID)
}

func TestProductRegistrySettlementRetriesAfterFenceTakeover(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	ctx := t.Context()
	require.NoError(t, createProductRegistryAuthority(ctx, store, image, "11111111-1111-4111-8111-111111111111"))
	uidKey, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	before, err := readProductRegistrySnapshot(ctx, store, uidKey)
	require.NoError(t, err)
	deletion := "22222222-2222-4222-8222-222222222222"
	require.NoError(t, mutateProductRegistryAuthority(ctx, store, image.UID, before, nil, "1", deletion))
	intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: image.UID,
		NamespaceUID: image.NamespaceUID, CreationTimestamp: image.CreationTimestamp}
	nameKey, err := productRegistryNameKey(image.NamespaceUID, image.Name)
	require.NoError(t, err)
	store.afterRead = func(key productRegistryKey) {
		if key == nameKey {
			store.afterRead = nil
			registry.mu.Lock()
			registry.fence.Generation++
			registry.mu.Unlock()
		}
	}
	require.ErrorIs(t, settleProductRegistryDelete(ctx, store, intent, &image.productRow), datastore.ErrConflict)
	require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &image.productRow))
}

func TestProductRegistryAuthorityRejectsStaleFenceAndMixedRead(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, "11111111-1111-4111-8111-111111111111"))
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(t.Context(), store, key)
	require.NoError(t, err)
	next := snapshot.image
	next.ResourceVersion = "2"
	triggered := false
	store.afterRead = func(read productRegistryKey) {
		if read == key && !triggered {
			triggered = true
			require.NoError(t, mutateProductRegistryAuthority(t.Context(), store, image.UID, snapshot, &next, "1", "22222222-2222-4222-8222-222222222222"))
		}
	}
	_, err = readProductRegistrySnapshot(t.Context(), store, key)
	require.ErrorIs(t, err, datastore.ErrConflict)
	store.afterRead = nil
	current, err := readProductRegistrySnapshot(t.Context(), store, key)
	require.NoError(t, err)
	owner := registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd")
	require.NoError(t, advanceProductRegistryFence(t.Context(), registry.fence, productRegistryFence{2, owner, productRegistryRecovering}, registry.execute))
	require.ErrorIs(t, mutateProductRegistryAuthority(t.Context(), store, image.UID, current, nil, "2", "33333333-3333-4333-8333-333333333333"), datastore.ErrConflict)
}

func TestProductRegistryDrainRestoresUIDFromSettledName(t *testing.T) {
	ctx := t.Context()
	active := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	registry := &productRegistryModel{fence: active, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	replacement := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	create := "11111111-1111-4111-8111-111111111111"
	deletion := "22222222-2222-4222-8222-222222222222"
	reuse := "33333333-3333-4333-8333-333333333333"
	require.NoError(t, createProductRegistryAuthority(ctx, store, image, create))
	uidKey, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	nameKey, err := productRegistryNameKey(image.NamespaceUID, image.Name)
	require.NoError(t, err)
	before, err := readProductRegistrySnapshot(ctx, store, uidKey)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(ctx, store, image.UID, before, nil, image.ResourceVersion, deletion))
	intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: image.UID,
		NamespaceUID: image.NamespaceUID, CreationTimestamp: image.CreationTimestamp}
	require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &image.productRow))
	name := registry.entries[nameKey]
	uid := registry.entries[uidKey]
	uidClaim, err := productRegistryDecodeClaim(uid)
	require.NoError(t, err)
	uidClaim.DeleteSettled = false
	change, err := productRegistryNextChange(uid, uidClaim, true)
	require.NoError(t, err)
	require.NoError(t, applyProductRegistryChanges(ctx, active, []productRegistryChange{change}, registry.execute))
	unsettled := registry.entries[uidKey]
	require.ErrorIs(t, createProductRegistryAuthority(ctx, store, replacement, reuse), datastore.ErrRepairRequired)

	wrong := name
	wrongClaim, err := productRegistryDecodeClaim(wrong)
	require.NoError(t, err)
	wrongClaim.Operation = reuse
	wrong.Payload, err = json.Marshal(wrongClaim)
	require.NoError(t, err)
	registry.entries[nameKey] = wrong
	require.ErrorIs(t, settleProductRegistryDelete(ctx, store, intent, &image.productRow), datastore.ErrConflict)
	require.Equal(t, unsettled, registry.entries[uidKey])
	registry.entries[nameKey] = name

	pending := true
	empty := func(context.Context) (bool, error) { return !pending, nil }
	recoverIntent := func(ctx context.Context) error {
		if err := settleProductRegistryDelete(ctx, store, intent, &image.productRow); err != nil {
			return err
		}
		pending = false
		return nil
	}
	store.afterRead = func(key productRegistryKey) {
		if key == nameKey {
			store.afterRead = nil
			updated := registry.entries[nameKey]
			updated.Version++
			require.NoError(t, applyProductRegistryChanges(ctx, registry.fence, []productRegistryChange{
				{Expected: updated.Version - 1, Entry: updated},
			}, registry.execute))
		}
	}
	done, err := drainProductRegistrySourceShard(ctx, empty, recoverIntent)
	require.False(t, done)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.True(t, pending)
	require.Equal(t, unsettled, registry.entries[uidKey])

	store.afterRead = func(key productRegistryKey) {
		if key == nameKey {
			store.afterRead = nil
			registry.fence = productRegistryFence{2, registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd"), productRegistryRecovering}
		}
	}
	done, err = drainProductRegistrySourceShard(ctx, empty, recoverIntent)
	require.False(t, done)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.True(t, pending)
	require.Equal(t, unsettled, registry.entries[uidKey])

	store.loseAck = true
	done, err = drainProductRegistrySourceShard(ctx, empty, recoverIntent)
	require.False(t, done)
	require.ErrorContains(t, err, "lost acknowledgement")
	require.True(t, pending)
	restored, err := productRegistryDecodeClaim(registry.entries[uidKey])
	require.NoError(t, err)
	require.True(t, restored.DeleteSettled)
	require.Equal(t, deletion, restored.Operation)
	done, err = drainProductRegistrySourceShard(ctx, empty, recoverIntent)
	require.NoError(t, err)
	require.True(t, done)
	registry.fence = productRegistryFence{3, gocql.UUID{}, productRegistryActive}
	require.NoError(t, createProductRegistryAuthority(ctx, store, replacement, reuse))
	require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &image.productRow))
	current, err := readProductRegistrySnapshot(ctx, store, nameKey)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.image.UID)
}
