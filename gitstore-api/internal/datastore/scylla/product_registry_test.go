// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func TestProductRegistryListingRepairFencesAuthorityAndTakeover(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	nextOwner := registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	fence := productRegistryFence{1, owner, productRegistryRecovering}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
	require.NoError(t, err)
	payload, err := json.Marshal(image)
	require.NoError(t, err)
	authority := productRegistryEntry{Key: key, Version: 1, Payload: payload}
	index := productRegistryKey{productRegistryListing, key.Key}

	t.Run("missing and stale", func(t *testing.T) {
		for _, stale := range []bool{false, true} {
			model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{key: authority}}
			if stale {
				model.entries[index] = productRegistryEntry{Key: index, Version: 4, Payload: []byte("stale")}
			}
			require.NoError(t, repairProductRegistryListing(t.Context(), fence, key, authority, model.execute))
			require.Equal(t, authority.Version, model.entries[index].Version)
			require.Equal(t, authority.Payload, model.entries[index].Payload)
			restarted := &productRegistryModel{fence: model.fence, entries: model.entries}
			require.NoError(t, repairProductRegistryListing(t.Context(), fence, key, authority, restarted.execute))
			require.Equal(t, authority, restarted.entries[key])
		}
	})
	t.Run("orphan and deleted", func(t *testing.T) {
		for _, deleted := range []bool{false, true} {
			model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
				index: {Key: index, Version: 1, Payload: payload},
			}}
			before := productRegistryEntry{}
			if deleted {
				before = authority
				before.Tombstone = true
				model.entries[key] = before
			}
			require.NoError(t, repairProductRegistryListing(t.Context(), fence, key, before, model.execute))
			require.NotContains(t, model.entries, index)
			if deleted {
				require.Equal(t, before, model.entries[key])
			} else {
				require.NotContains(t, model.entries, key)
			}
		}
	})
	t.Run("lost acknowledgement", func(t *testing.T) {
		model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
			index: {Key: index, Version: 1, Payload: payload},
		}}
		lost := errors.New("lost acknowledgement")
		err := repairProductRegistryListing(t.Context(), fence, key, productRegistryEntry{},
			func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
				applied, err := model.execute(ctx, statements)
				if err == nil && applied {
					return false, lost
				}
				return applied, err
			})
		require.ErrorIs(t, err, lost)
		restarted := &productRegistryModel{fence: model.fence, entries: model.entries}
		require.NoError(t, repairProductRegistryListing(t.Context(), fence, key, productRegistryEntry{}, restarted.execute))
		require.NotContains(t, restarted.entries, index)
		require.NotContains(t, restarted.entries, key)
	})
	t.Run("concurrent authority creation", func(t *testing.T) {
		model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{
			index: {Key: index, Version: 1, Payload: payload},
		}}
		err := repairProductRegistryListing(t.Context(), fence, key, productRegistryEntry{},
			func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
				require.NoError(t, applyProductRegistryChanges(ctx, fence, []productRegistryChange{{Entry: authority}}, model.execute))
				return model.execute(ctx, statements)
			})
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.Equal(t, authority.Payload, model.entries[index].Payload)
	})
	t.Run("concurrent update and takeover", func(t *testing.T) {
		model := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{key: authority}}
		updated := authority
		updated.Version++
		err := repairProductRegistryListing(t.Context(), fence, key, authority,
			func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
				require.NoError(t, applyProductRegistryChanges(ctx, fence, []productRegistryChange{{Expected: 1, Entry: updated}}, model.execute))
				return model.execute(ctx, statements)
			})
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.Equal(t, updated.Version, model.entries[index].Version)
		next := productRegistryFence{2, nextOwner, productRegistryRecovering}
		require.NoError(t, advanceProductRegistryFence(t.Context(), fence, next, model.execute))
		require.ErrorIs(t, repairProductRegistryListing(t.Context(), fence, key, updated, model.execute), datastore.ErrConflict)
		require.Equal(t, updated.Version, model.entries[index].Version)
	})
}

type productRegistryModel struct {
	mu      sync.Mutex
	fence   productRegistryFence
	entries map[productRegistryKey]productRegistryEntry
}

func (m *productRegistryModel) execute(_ context.Context, statements []productRegistryStatement) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(statements) > 0 && strings.Contains(statements[0].CQL, "SET fence_generation=?,fence_owner=?,fence_phase=?") {
		a := statements[0].Args
		offset := 6
		if strings.Contains(statements[0].CQL, "fence_phase=?,version=?") {
			offset++
		}
		if m.fence != (productRegistryFence{a[offset].(int64), a[offset+1].(gocql.UUID), a[offset+2].(string)}) {
			return false, nil
		}
		nextFence := productRegistryFence{a[0].(int64), a[1].(gocql.UUID), a[2].(string)}
		if len(statements) == 1 {
			m.fence = nextFence
			return true, nil
		}
		statements = append([]productRegistryStatement{productRegistryGuardStatement(m.fence)}, statements[1:]...)
		applied, err := m.executeChanges(statements)
		if applied && err == nil {
			m.fence = nextFence
		}
		return applied, err
	}
	return m.executeChanges(statements)
}

func (m *productRegistryModel) executeChanges(statements []productRegistryStatement) (bool, error) {
	unguardedAbort := len(statements) == 1 && strings.HasPrefix(statements[0].CQL, "INSERT INTO "+productRegistryTable) &&
		len(statements[0].Args) == 6 && statements[0].Args[1] == productRegistryProgress &&
		strings.HasPrefix(statements[0].Args[2].(string), "mutation/") && statements[0].Args[5] == true
	if !unguardedAbort && (len(statements) < 2 || !strings.Contains(statements[0].CQL, "IF fence_generation=? AND fence_owner=? AND fence_phase=?")) {
		return false, errors.New("missing conditional registry guard")
	}
	if !unguardedAbort {
		guard := statements[0].Args
		if m.fence != (productRegistryFence{guard[4].(int64), guard[5].(gocql.UUID), guard[6].(string)}) {
			return false, nil
		}
		statements = statements[1:]
	}
	next := make(map[productRegistryKey]productRegistryEntry, len(m.entries))
	for key, entry := range m.entries {
		next[key] = entry
	}
	for _, statement := range statements {
		a := statement.Args
		var entry productRegistryEntry
		if strings.HasPrefix(statement.CQL, "UPDATE "+productRegistryTable+" SET version=? WHERE ") {
			key := productRegistryKey{a[2].(string), a[3].(string)}
			before, found := next[key]
			if (a[4] == nil && found) || (a[4] != nil && (!found || before.Version != a[4].(int64))) {
				return false, nil
			}
			continue
		}
		if strings.HasPrefix(statement.CQL, "DELETE FROM "+productRegistryTable) {
			if len(a) != 3 || a[0] != productRegistryID || a[1] != productRegistryListing {
				return false, errors.New("invalid registry listing deletion")
			}
			delete(next, productRegistryKey{a[1].(string), a[2].(string)})
			continue
		}
		if strings.HasPrefix(statement.CQL, "INSERT") {
			listing := len(a) == 6 && a[1] == productRegistryListing
			conditional := strings.HasSuffix(statement.CQL, "IF NOT EXISTS")
			if len(a) == 6 && a[1] == productRegistryProgress &&
				strings.HasPrefix(a[2].(string), productRegistryListingCheckpointPrefix) {
				conditional = conditional || strings.HasSuffix(statement.CQL,
					fmt.Sprintf("IF NOT EXISTS USING TTL %d", productRegistryListingCheckpointTTL))
			}
			if (!listing && !conditional) || a[0] != productRegistryID {
				return false, errors.New("unconditional registry insert")
			}
			entry.Key = productRegistryKey{a[1].(string), a[2].(string)}
			entry.Version, entry.Payload, entry.Tombstone = a[3].(int64), a[4].([]byte), a[5].(bool)
			if _, found := next[entry.Key]; found && !listing {
				return false, nil
			}
		} else {
			payloadFenced := strings.HasSuffix(statement.CQL, "IF version=? AND payload=?")
			if (!strings.HasSuffix(statement.CQL, "IF version=?") && !payloadFenced) || a[3] != productRegistryID {
				return false, errors.New("unconditional registry update")
			}
			entry.Key = productRegistryKey{a[4].(string), a[5].(string)}
			entry.Version, entry.Payload, entry.Tombstone = a[0].(int64), a[1].([]byte), a[2].(bool)
			before, found := next[entry.Key]
			if !found || before.Version != a[6].(int64) {
				return false, nil
			}
			if payloadFenced && !bytes.Equal(before.Payload, a[7].([]byte)) {
				return false, nil
			}
		}
		next[entry.Key] = entry
	}
	m.entries = next
	return true, nil
}

func registryTestUUID(t *testing.T, value string) gocql.UUID {
	t.Helper()
	id, err := gocql.ParseUUID(value)
	require.NoError(t, err)
	return id
}

func TestProductRegistryVanishedKeyFencedAfterRecoveryAndRestart(t *testing.T) {
	ctx := t.Context()
	a := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	b := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	old := productRegistryFence{1, a, productRegistryRecovering}
	next := productRegistryFence{2, b, productRegistryRecovering}
	m := &productRegistryModel{fence: old, entries: map[productRegistryKey]productRegistryEntry{}}
	key := productRegistryKey{productRegistryName, "vanished"}
	delayed := []productRegistryChange{{Entry: productRegistryEntry{Key: key, Version: 1, Payload: []byte("old authority")}}}

	require.NoError(t, advanceProductRegistryFence(ctx, old, next, m.execute))
	active := productRegistryFence{2, gocql.UUID{}, productRegistryActive}
	require.ErrorIs(t, advanceProductRegistryFence(ctx, next, active, m.execute), datastore.ErrInvalidArgument)
	require.Equal(t, next, m.fence)
	// Publication uses its separate atomic source-barrier and import proofs.
	m.fence = active
	// A paused scan can resume after the key vanished and was never visited by
	// the successor, including after loading durable state in another process.
	restarted := &productRegistryModel{fence: m.fence, entries: m.entries}
	require.ErrorIs(t, applyProductRegistryChanges(ctx, old, delayed, restarted.execute), datastore.ErrConflict)
	require.Empty(t, restarted.entries)

	require.NoError(t, applyProductRegistryChanges(ctx, active, delayed, restarted.execute))
	tombstone := productRegistryChange{Expected: 1, Entry: productRegistryEntry{Key: key, Version: 2, Tombstone: true}}
	require.NoError(t, applyProductRegistryChanges(ctx, active, []productRegistryChange{tombstone}, restarted.execute))
	require.ErrorIs(t, applyProductRegistryChanges(ctx, active, delayed, restarted.execute), datastore.ErrConflict)
	require.True(t, restarted.entries[key].Tombstone)
	require.EqualValues(t, 2, restarted.entries[key].Version)
}

func TestProductRegistryCompetingTakeoversFenceOldOwner(t *testing.T) {
	a := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	b := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	c := registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	start := productRegistryFence{4, a, productRegistryRecovering}
	m := &productRegistryModel{fence: start, entries: map[productRegistryKey]productRegistryEntry{}}
	results := make(chan error, 2)
	for _, owner := range []gocql.UUID{b, c} {
		go func(owner gocql.UUID) {
			results <- advanceProductRegistryFence(t.Context(), start, productRegistryFence{5, owner, productRegistryRecovering}, m.execute)
		}(owner)
	}
	left, right := <-results, <-results
	require.True(t, (left == nil && errors.Is(right, datastore.ErrConflict)) ||
		(right == nil && errors.Is(left, datastore.ErrConflict)))
	require.EqualValues(t, 5, m.fence.Generation)
	entry := productRegistryChange{Entry: productRegistryEntry{
		Key: productRegistryKey{productRegistryUID, "uid"}, Version: 1, Payload: []byte("claim"),
	}}
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), start, []productRegistryChange{entry}, m.execute), datastore.ErrConflict)
	require.NoError(t, applyProductRegistryChanges(t.Context(), m.fence, []productRegistryChange{entry}, m.execute))
}

func TestProductRegistryAuthorityAndClaimsCommitAtomically(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	fence := productRegistryFence{1, owner, productRegistryRecovering}
	m := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	changes := []productRegistryChange{
		{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryAuthority, "product"}, Version: 1, Payload: []byte("authority")}},
		{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryName, "name"}, Version: 1, Payload: []byte("name claim")}},
		{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryUID, "uid"}, Version: 1, Payload: []byte("uid claim")}},
	}
	require.NoError(t, applyProductRegistryChanges(t.Context(), fence, changes, m.execute))
	require.Len(t, m.entries, 4)
	changes[0].Expected, changes[0].Entry.Version = 1, 2
	changes[0].Entry.Payload = []byte("updated")
	changes[1].Expected, changes[1].Entry.Version = 1, 2
	changes[2].Expected, changes[2].Entry.Version = 2, 3
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), fence, changes, m.execute), datastore.ErrConflict)
	require.Equal(t, []byte("authority"), m.entries[changes[0].Entry.Key].Payload)
	require.EqualValues(t, 1, m.entries[changes[1].Entry.Key].Version)
}

func TestProductRegistryProgressResumesAndEntryVersionsCannotABA(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	nextOwner := registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb")
	fence := productRegistryFence{1, owner, productRegistryRecovering}
	m := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	authority := productRegistryChange{Entry: productRegistryEntry{
		Key: productRegistryKey{productRegistryAuthority, "product"}, Version: 1, Payload: []byte("row"),
	}}
	progress := productRegistryChange{Entry: productRegistryEntry{
		Key: productRegistryKey{productRegistryProgress, "import"}, Version: 1, Payload: []byte("cursor-1"),
	}}
	require.NoError(t, applyProductRegistryChanges(t.Context(), fence, []productRegistryChange{authority, progress}, m.execute))
	successor := productRegistryFence{2, nextOwner, productRegistryRecovering}
	require.NoError(t, advanceProductRegistryFence(t.Context(), fence, successor, m.execute))
	require.Equal(t, []byte("cursor-1"), m.entries[progress.Entry.Key].Payload)
	progress.Expected, progress.Entry.Version = 1, 2
	progress.Entry.Payload = []byte("cursor-2")
	require.NoError(t, applyProductRegistryChanges(t.Context(), successor, []productRegistryChange{progress}, m.execute))
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), fence, []productRegistryChange{progress}, m.execute), datastore.ErrConflict)

	// A version cannot be reused after a later update, even by a caller that
	// retained the immediately preceding version.
	progress.Expected, progress.Entry.Version = 2, 1
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), successor, []productRegistryChange{progress}, m.execute), datastore.ErrInvalidArgument)
	progress.Expected, progress.Entry.Version = math.MaxInt64, 1
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), successor, []productRegistryChange{progress}, m.execute), datastore.ErrInvalidArgument)
	require.Equal(t, []byte("cursor-2"), m.entries[progress.Entry.Key].Payload)
}

func TestProductRegistryRejectsDuplicateBatchKeys(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	fence := productRegistryFence{1, owner, productRegistryRecovering}
	m := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	change := productRegistryChange{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryName, "name"}, Version: 1}}
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), fence, []productRegistryChange{change, change}, m.execute), datastore.ErrInvalidArgument)
	require.Empty(t, m.entries)
}

func TestProductRegistryRejectsDuplicateNameWithoutPartialAuthority(t *testing.T) {
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	fence := productRegistryFence{1, owner, productRegistryRecovering}
	m := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
	name := productRegistryChange{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryName, "name"}, Version: 1, Payload: []byte("first")}}
	require.NoError(t, applyProductRegistryChanges(t.Context(), fence, []productRegistryChange{name}, m.execute))
	second := []productRegistryChange{
		{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryAuthority, "second"}, Version: 1}},
		{Entry: productRegistryEntry{Key: name.Entry.Key, Version: 1, Payload: []byte("second")}},
		{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryUID, "second"}, Version: 1}},
	}
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), fence, second, m.execute), datastore.ErrConflict)
	require.Len(t, m.entries, 1)
	require.Equal(t, []byte("first"), m.entries[name.Entry.Key].Payload)
}

func TestProductRegistryWriterStillRequiresAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	fence := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	require.ErrorIs(t, store.writeProductRegistry(t.Context(), fence, nil), datastore.ErrProjectionNotReady)
	require.ErrorIs(t, store.recoverProductRegistry(t.Context(), fence, nil), datastore.ErrConflict)
}

func TestProductRegistryAuthorityKeysRetainShardOrdering(t *testing.T) {
	namespace := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	seen := map[int8]gocql.UUID{}
	var first, second gocql.UUID
	for n := 0; n <= productNamespaceShardCount; n++ {
		var candidate gocql.UUID
		candidate[15] = byte(n + 1)
		shard := productNamespaceShard(candidate.String())
		if previous, found := seen[shard]; found {
			first, second = previous, candidate
			break
		}

		seen[shard] = candidate
	}
	require.NotEqual(t, gocql.UUID{}, first)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	older, err := productRegistryAuthorityKey(namespace, first, created)
	require.NoError(t, err)
	newer, err := productRegistryAuthorityKey(namespace, second, created.Add(time.Millisecond))
	require.NoError(t, err)
	require.Less(t, newer.Key, older.Key)
	firstKey, err := productRegistryAuthorityKey(namespace, first, created)
	require.NoError(t, err)
	secondKey, err := productRegistryAuthorityKey(namespace, second, created)
	require.NoError(t, err)
	if first.String() < second.String() {
		require.Less(t, secondKey.Key, firstKey.Key)
	} else {
		require.Less(t, firstKey.Key, secondKey.Key)
	}
}

func TestProductRegistryUUIDOrderingMatchesScylla(t *testing.T) {
	values := []gocql.UUID{
		registryTestUUID(t, "ffffffff-ffff-1fff-8fff-ffffffffffff"),
		registryTestUUID(t, "00000000-0000-1000-8000-000000000001"),
		registryTestUUID(t, "00000000-0000-1001-8000-000000000001"),
		registryTestUUID(t, "00000000-0000-4000-8000-000000000001"),
		registryTestUUID(t, "ffffffff-ffff-4fff-8fff-ffffffffffff"),
	}
	for _, a := range values {
		for _, b := range values {
			switch comparison := compareVariantPageUUID(a, b); {
			case comparison < 0:
				require.Greater(t, productRegistryDescendingUUID(a), productRegistryDescendingUUID(b))
			case comparison > 0:
				require.Less(t, productRegistryDescendingUUID(a), productRegistryDescendingUUID(b))
			default:
				require.Equal(t, productRegistryDescendingUUID(a), productRegistryDescendingUUID(b))
			}
		}
	}
}
