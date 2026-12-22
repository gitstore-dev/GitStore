// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

type productImportModel struct {
	fence      productRegistryFence
	progress   productRegistryImportProgress
	revision   int64
	sourceRows [3][]productRegistryImportRecord
	target     map[productRegistryKey]productRegistryImportRecord
	beforeSave func()
}

type productImportClaimRecheckModel struct {
	*productImportModel
	observed productRegistrySourceRow
	current  productRegistrySourceRow
}

func (m *productImportClaimRecheckModel) source(ctx context.Context, phase productRegistryImportPhase, _ []byte) (*productRegistryImportRecord, []byte, error) {
	kind, _, err := productRegistryImportKind(phase)
	if err != nil {
		return nil, nil, err
	}
	record, err := readStableProductRegistrySourceClaim(ctx, kind, m.observed,
		func(context.Context, string, productRegistrySourceRow) (productRegistrySourceRow, error) {
			return m.current, nil
		})
	return record, nil, err
}

func TestProductRegistryImportedAuthorityPreservesRetirementEvidence(t *testing.T) {
	owner := "owner"
	payload, err := json.Marshal(productRegistryImportedAuthority{
		productRow: productRow{Name: "product"}, RetirementOwner: &owner,
	})
	require.NoError(t, err)
	var restored productRegistryImportedAuthority
	require.NoError(t, json.Unmarshal(payload, &restored))
	require.Equal(t, "product", restored.Name)
	require.Equal(t, &owner, restored.RetirementOwner)
}

func TestProductRegistrySourceClaimRejectsChangedSerialPreimage(t *testing.T) {
	namespace, uid := gocql.TimeUUID(), gocql.TimeUUID()
	name, operation, state := "product", gocql.TimeUUID().String(), "LIVE"
	created, generation := time.Now().UTC().Truncate(time.Millisecond), int64(1)
	for _, kind := range []string{productRegistryName, productRegistryUID} {
		t.Run(kind, func(t *testing.T) {
			observed := productRegistrySourceRow{
				namespace: namespace, shard: productNamespaceShard(name), uid: &uid,
				created: &created, name: &name, generation: &generation, operation: &operation, state: &state,
			}
			changed := observed
			released := "RELEASED"
			changed.state = &released
			read := func(_ context.Context, gotKind string, got productRegistrySourceRow) (productRegistrySourceRow, error) {
				require.Equal(t, kind, gotKind)
				require.Equal(t, observed.uid, got.uid)
				return changed, nil
			}
			_, err := readStableProductRegistrySourceClaim(t.Context(), kind, observed, read)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)

			confirmed, err := readStableProductRegistrySourceClaim(t.Context(), kind, changed,
				func(context.Context, string, productRegistrySourceRow) (productRegistrySourceRow, error) {
					return changed, nil
				})
			require.NoError(t, err)
			require.True(t, confirmed.tombstone)
			require.Equal(t, released, confirmed.claim.State)
		})
	}
}

func TestProductRegistrySourceClaimRejectsStaleLeaseAndMissingRow(t *testing.T) {
	namespace, uid := gocql.TimeUUID(), gocql.TimeUUID()
	name, operation, state := "product", gocql.TimeUUID().String(), "RELEASED"
	created, generation := time.Now().UTC().Truncate(time.Millisecond), int64(1)
	observed := productRegistrySourceRow{
		namespace: namespace, uid: &uid, created: &created, name: &name,
		generation: &generation, operation: &operation, state: &state,
	}
	changed := observed
	epoch, owner := int64(2), gocql.TimeUUID().String()
	changed.leaseEpoch, changed.leaseOwner = &epoch, &owner
	_, err := readStableProductRegistrySourceClaim(t.Context(), productRegistryUID, observed,
		func(context.Context, string, productRegistrySourceRow) (productRegistrySourceRow, error) {
			return changed, nil
		})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = readStableProductRegistrySourceClaim(t.Context(), productRegistryUID, observed,
		func(context.Context, string, productRegistrySourceRow) (productRegistrySourceRow, error) {
			return productRegistrySourceRow{}, gocql.ErrNotFound
		})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestProductRegistryImportRetriesClaimChangedAfterScan(t *testing.T) {
	namespace, uid := gocql.TimeUUID(), gocql.TimeUUID()
	name, operation, live, released := "product", gocql.TimeUUID().String(), "LIVE", "RELEASED"
	created, generation := time.Now().UTC().Truncate(time.Millisecond), int64(1)
	observed := productRegistrySourceRow{
		namespace: namespace, shard: productNamespaceShard(name), uid: &uid,
		created: &created, name: &name, generation: &generation, operation: &operation, state: &live,
	}
	current := observed
	current.state = &released
	fence := productRegistryFence{1, gocql.TimeUUID(), productRegistryRecovering}
	model := &productImportClaimRecheckModel{
		productImportModel: &productImportModel{
			fence: fence, revision: 1, progress: productRegistryImportProgress{
				Phase: productRegistryImportNames, ListingRevision: productRegistryListingRevision,
			}, target: map[productRegistryKey]productRegistryImportRecord{},
		},
		observed: observed, current: current,
	}
	_, err := advanceProductRegistryImport(t.Context(), fence, model)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.EqualValues(t, 1, model.revision)
	require.Empty(t, model.target)

	model.observed = current
	done, err := advanceProductRegistryImport(t.Context(), fence, model)
	require.NoError(t, err)
	require.False(t, done)
	require.EqualValues(t, 2, model.revision)
	require.Equal(t, productRegistryImportUIDs, model.progress.Phase)
	key, err := productRegistryNameKey(namespace, name)
	require.NoError(t, err)
	require.True(t, model.target[key].tombstone)
}

func TestProductRegistryTakeoverRequiresUnchangedObservation(t *testing.T) {
	var coordinator productRegistryRecoveryCoordinator
	start := time.Unix(100, 0)
	observation := productRegistryRecoveryObservation{fence: productRegistryFence{
		1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering,
	}}
	require.False(t, coordinator.takeoverDue(observation, start))
	require.False(t, coordinator.takeoverDue(observation, start.Add(productRegistryRecoveryTakeoverDelay-time.Second)))
	observation.barrierRevision++
	require.False(t, coordinator.takeoverDue(observation, start.Add(productRegistryRecoveryTakeoverDelay)))
	require.True(t, coordinator.takeoverDue(observation, start.Add(2*productRegistryRecoveryTakeoverDelay)))
	require.False(t, coordinator.takeoverDue(observation, start))
}

func TestProductRegistryTakeoverBacksOffAfterRepeatedOwners(t *testing.T) {
	var coordinator productRegistryRecoveryCoordinator
	start := time.Unix(100, 0)
	observation := productRegistryRecoveryObservation{fence: productRegistryFence{
		1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering,
	}}
	require.False(t, coordinator.takeoverDue(observation, start))
	require.True(t, coordinator.takeoverDue(observation, start.Add(30*time.Second)))
	observation.fence = productRegistryFence{
		2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering,
	}
	require.False(t, coordinator.takeoverDue(observation, start.Add(30*time.Second)))
	require.False(t, coordinator.takeoverDue(observation, start.Add(75*time.Second)))
	require.True(t, coordinator.takeoverDue(observation, start.Add(90*time.Second)))
	observation.barrierRevision++
	require.False(t, coordinator.takeoverDue(observation, start.Add(90*time.Second)))
	require.True(t, coordinator.takeoverDue(observation, start.Add(120*time.Second)))
}

func TestProductRegistryTakeoverDelayIsBoundedAndRecoversOnHeartbeat(t *testing.T) {
	var coordinator productRegistryRecoveryCoordinator
	now := time.Unix(100, 0)
	observation := productRegistryRecoveryObservation{fence: productRegistryFence{
		1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering,
	}}
	require.False(t, coordinator.takeoverDue(observation, now))
	for range 10 {
		now = now.Add(time.Second)
		observation.fence.Generation++
		require.False(t, coordinator.takeoverDue(observation, now))
		require.LessOrEqual(t, coordinator.delay, productRegistryRecoveryMaxTakeoverDelay)
	}
	require.Equal(t, productRegistryRecoveryMaxTakeoverDelay, coordinator.delay)
	for revision := int64(1); revision <= 2; revision++ {
		now = now.Add(productRegistryRecoveryHeartbeatInterval)
		observation.hasHeartbeat, observation.heartbeat = true, revision
		require.False(t, coordinator.takeoverDue(observation, now))
	}
	require.Equal(t, productRegistryRecoveryTakeoverDelay, coordinator.delay)
	now = now.Add(-time.Hour)
	require.False(t, coordinator.takeoverDue(observation, now))
	require.False(t, coordinator.takeoverDue(observation, now.Add(productRegistryRecoveryTakeoverDelay-time.Second)))
	require.True(t, coordinator.takeoverDue(observation, now.Add(productRegistryRecoveryTakeoverDelay)))
}

func TestProductRegistryTakeoverAccountsForSlowPolling(t *testing.T) {
	coordinator := productRegistryRecoveryCoordinator{delay: productRegistryRecoveryMaxTakeoverDelay}
	now := time.Unix(100, 0)
	observation := productRegistryRecoveryObservation{fence: productRegistryFence{
		1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering,
	}, heartbeat: 1, hasHeartbeat: true}
	require.False(t, coordinator.takeoverDue(observation, now))
	for range 2 {
		now = now.Add(50 * time.Second)
		observation.heartbeat++
		require.False(t, coordinator.takeoverDue(observation, now))
	}
	require.Equal(t, 100*time.Second, coordinator.delay)
	require.False(t, coordinator.takeoverDue(observation, now.Add(99*time.Second)))
	require.True(t, coordinator.takeoverDue(observation, now.Add(100*time.Second)))
}

type registryHeartbeatModel struct {
	mu        sync.Mutex
	fence     productRegistryFence
	heartbeat int64
}

func (m *registryHeartbeatModel) observation() productRegistryRecoveryObservation {
	m.mu.Lock()
	defer m.mu.Unlock()
	return productRegistryRecoveryObservation{
		fence: m.fence, heartbeat: m.heartbeat, hasHeartbeat: m.heartbeat != 0,
	}
}

func (m *registryHeartbeatModel) read(_ context.Context, fence productRegistryFence) (int64, bool, error) {
	observation := m.observation()
	if observation.fence != fence {
		return 0, false, datastore.ErrConflict
	}
	return observation.heartbeat, observation.hasHeartbeat, nil
}

func (m *registryHeartbeatModel) execute(_ context.Context, statements []productRegistryStatement) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(statements) != 1 {
		return false, errors.New("unexpected batch")
	}
	statement := statements[0]
	args := statement.Args
	if strings.Contains(statement.CQL, "SET version=? WHERE") {
		if m.fence != (productRegistryFence{args[4].(int64), args[5].(gocql.UUID), args[6].(string)}) ||
			(args[7] == nil && m.heartbeat != 0) || (args[7] != nil && args[7].(int64) != m.heartbeat) {
			return false, nil
		}
		m.heartbeat = args[0].(int64)
		return true, nil
	}
	if strings.Contains(statement.CQL, "SET fence_generation=?,fence_owner=?,fence_phase=?") {
		if m.fence != (productRegistryFence{args[7].(int64), args[8].(gocql.UUID), args[9].(string)}) ||
			(args[10] == nil && m.heartbeat != 0) || (args[10] != nil && args[10].(int64) != m.heartbeat) {
			return false, nil
		}
		m.fence = productRegistryFence{args[0].(int64), args[1].(gocql.UUID), args[2].(string)}
		m.heartbeat = args[3].(int64)
		return true, nil
	}
	return false, errors.New("unexpected registry statement")
}

func TestProductRegistryHeartbeatProtectsSlowOwnerAndAllowsRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
		second := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
		model := &registryHeartbeatModel{fence: first}
		var competitor productRegistryRecoveryCoordinator
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ownerDone := make(chan error, 1)
		go func() {
			_, err := runProductRegistryRecoveryWithHeartbeat(ctx, first, model.read, model.execute, func(context.Context) (bool, error) {
				time.Sleep(160 * time.Second)
				return true, nil
			})
			ownerDone <- err
		}()
		acquired := make(chan error, 1)
		go func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				observation := model.observation()
				if competitor.takeoverDue(observation, time.Now()) {
					acquired <- takeOverProductRegistryFence(ctx, first, second, observation, model.execute)
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		require.NoError(t, <-ownerDone)
		synctest.Wait()
		select {
		case err := <-acquired:
			t.Fatalf("competitor displaced a live owner: %v", err)
		default:
		}
		time.Sleep(40 * time.Second)
		synctest.Wait()
		require.NoError(t, <-acquired)
		_, err := runProductRegistryRecoveryWithHeartbeat(ctx, first, model.read, model.execute, func(context.Context) (bool, error) {
			t.Fatal("stale owner ran after takeover")
			return false, nil
		})
		require.ErrorIs(t, err, datastore.ErrConflict)
	})
}

func TestProductRegistryTakeoverRejectsHeartbeatAfterObservation(t *testing.T) {
	first := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	second := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
	model := &registryHeartbeatModel{fence: first, heartbeat: 1}
	observation := model.observation()
	model.heartbeat++
	require.ErrorIs(t, takeOverProductRegistryFence(t.Context(), first, second, observation, model.execute), datastore.ErrConflict)
	require.Equal(t, first, model.observation().fence)
}

func TestProductRegistryAcquisitionPublishesFirstHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		old := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
		owner := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
		contender := productRegistryFence{3, registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc"), productRegistryRecovering}
		model := &registryHeartbeatModel{fence: old, heartbeat: 7}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		acquired := make(chan struct{})
		result := make(chan error, 1)
		go func() {
			observation := model.observation()
			err := takeOverProductRegistryFence(ctx, old, owner, observation, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
				applied, err := model.execute(ctx, statements)
				if err != nil || !applied {
					return applied, err
				}
				close(acquired)
				return true, slowRegistryRequest(ctx)
			})
			if err != nil {
				result <- err
				return
			}
			initial := productRegistryRecoveryObservation{fence: owner, heartbeat: 8, hasHeartbeat: true}
			coordinator := &productRegistryRecoveryCoordinator{owner: owner.Owner}
			_, err = coordinator.runOwnedWithHeartbeat(ctx, owner, initial,
				func(context.Context, productRegistryFence) (int64, bool, error) {
					return 0, false, errors.New("unexpected heartbeat read")
				}, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
					if err := slowRegistryRequest(ctx); err != nil {
						return false, err
					}
					return model.execute(ctx, statements)
				}, func(ctx context.Context) (bool, error) {
					select {
					case <-time.After(35 * time.Second):
						return true, nil
					case <-ctx.Done():
						return false, ctx.Err()
					}
				})
			result <- err
		}()
		<-acquired
		takeover := make(chan error, 1)
		go func() {
			var observer productRegistryRecoveryCoordinator
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				observation := model.observation()
				if observer.takeoverDue(observation, time.Now()) {
					takeover <- takeOverProductRegistryFence(ctx, owner, contender, observation, model.execute)
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		require.NoError(t, <-result)
		select {
		case err := <-takeover:
			t.Fatalf("healthy acquisition was displaced: %v", err)
		default:
		}
		require.Equal(t, owner, model.observation().fence)
		cancel()
		synctest.Wait()
	})
}

func TestProductRegistryHeartbeatRestartDuringSlowStep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
		second := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
		model := &registryHeartbeatModel{fence: first}
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := runProductRegistryRecoveryWithHeartbeat(ctx, first, model.read, model.execute, func(ctx context.Context) (bool, error) {
				select {
				case <-time.After(160 * time.Second):
					return true, nil
				case <-ctx.Done():
					return false, ctx.Err()
				}
			})
			result <- err
		}()
		time.Sleep(20 * time.Second)
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		var competitor productRegistryRecoveryCoordinator
		observation := model.observation()
		require.False(t, competitor.takeoverDue(observation, time.Now()))
		time.Sleep(productRegistryRecoveryTakeoverDelay)
		require.True(t, competitor.takeoverDue(model.observation(), time.Now()))
		require.NoError(t, takeOverProductRegistryFence(t.Context(), first, second, observation, model.execute))
		done, err := runProductRegistryRecoveryWithHeartbeat(t.Context(), second, model.read, model.execute, func(context.Context) (bool, error) {
			return true, nil
		})
		require.NoError(t, err)
		require.True(t, done)
		_, err = runProductRegistryRecoveryWithHeartbeat(t.Context(), first, model.read, model.execute, func(context.Context) (bool, error) {
			t.Fatal("displaced worker resumed")
			return false, nil
		})
		require.ErrorIs(t, err, datastore.ErrConflict)
	})
}

func TestProductRegistryHeartbeatRejectsStaleRevision(t *testing.T) {
	first := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	model := &registryHeartbeatModel{fence: first, heartbeat: 1}
	_, err := runProductRegistryRecoveryWithHeartbeat(t.Context(), first,
		func(ctx context.Context, fence productRegistryFence) (int64, bool, error) {
			revision, exists, err := model.read(ctx, fence)
			model.mu.Lock()
			model.heartbeat++
			model.mu.Unlock()
			return revision, exists, err
		}, model.execute, func(context.Context) (bool, error) {
			t.Fatal("stale heartbeat started recovery")
			return false, nil
		})
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.EqualValues(t, 2, model.observation().heartbeat)
}

func TestFailingRegistryOwnerYieldsToHealthyContender(t *testing.T) {
	first := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	second := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
	model := &registryHeartbeatModel{fence: first}
	unhealthy := &productRegistryRecoveryCoordinator{owner: first.Owner}
	failure := errors.New("owner cannot read retained data")
	_, err := unhealthy.runOwned(t.Context(), first, model.read, model.execute, func(context.Context) (bool, error) {
		return false, failure
	})
	require.ErrorIs(t, err, failure)
	require.Equal(t, gocql.UUID{}, unhealthy.owner)
	require.Equal(t, first.Owner, unhealthy.failedOwner)
	require.Equal(t, productRegistryRecoveryMaxTakeoverDelay, unhealthy.delay)
	var healthy productRegistryRecoveryCoordinator
	now := time.Unix(100, 0)
	observation := model.observation()
	require.False(t, unhealthy.takeoverDue(observation, now))
	require.False(t, healthy.takeoverDue(observation, now))
	for range 5 {
		now = now.Add(productRegistryRecoveryHeartbeatInterval)
		require.False(t, unhealthy.takeoverDue(model.observation(), now))
		require.Equal(t, observation.heartbeat, model.observation().heartbeat)
	}
	now = now.Add(productRegistryRecoveryHeartbeatInterval)
	require.False(t, unhealthy.takeoverDue(observation, now))
	require.True(t, healthy.takeoverDue(observation, now))
	require.NoError(t, takeOverProductRegistryFence(t.Context(), first, second, observation, model.execute))
	healthy.owner = second.Owner
	done, err := healthy.runOwned(t.Context(), second, model.read, model.execute, func(context.Context) (bool, error) {
		return true, nil
	})
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, second.Owner, healthy.owner)
	_, err = runProductRegistryRecoveryWithHeartbeat(t.Context(), first, model.read, model.execute, func(context.Context) (bool, error) {
		t.Fatal("abandoned owner resumed")
		return false, nil
	})
	require.ErrorIs(t, err, datastore.ErrConflict)
}

func TestProductRegistryRecoveryRetriesDrainAndListingRepair(t *testing.T) {
	fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	heartbeat := &registryHeartbeatModel{fence: fence}
	coordinator := &productRegistryRecoveryCoordinator{owner: fence.Owner}
	barrier := &productSourceBarrierModel{fence: fence, pending: true}
	for range productNamespaceShardCount + 3 {
		if barrier.state.Staged == productNamespaceShardCount {
			break
		}
		_, err := advanceProductRegistrySourceBarrier(t.Context(), fence, barrier)
		require.NoError(t, err)
	}
	require.Equal(t, productNamespaceShardCount, barrier.state.Staged)
	for range 4 {
		_, err := coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
			return advanceProductRegistrySourceBarrier(ctx, fence, barrier)
		})
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		require.Equal(t, fence.Owner, coordinator.owner)
	}
	barrier.pending = false
	_, err := coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
		return advanceProductRegistrySourceBarrier(ctx, fence, barrier)
	})
	require.NoError(t, err)
	require.Equal(t, 1, barrier.state.Drained)

	importer := newProductImportModel(fence)
	for importer.progress.Phase != productRegistryVerifyAuthority {
		_, err := advanceProductRegistryImport(t.Context(), fence, importer)
		require.NoError(t, err)
	}
	key := productRegistryKey{productRegistryListing, "a"}
	delete(importer.target, key)
	_, err = coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
		return advanceProductRegistryImport(ctx, fence, importer)
	})
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Equal(t, fence.Owner, coordinator.owner)
	require.Contains(t, importer.target, key)
	_, err = coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
		return advanceProductRegistryImport(ctx, fence, importer)
	})
	require.NoError(t, err)
	require.Equal(t, fence.Owner, coordinator.owner)

	restarted := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
	require.NoError(t, takeOverProductRegistryFence(t.Context(), fence, restarted, heartbeat.observation(), heartbeat.execute))
	importer.fence = restarted
	_, err = coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(context.Context) (bool, error) {
		t.Fatal("stale owner must not run after restart")
		return false, nil
	})
	require.ErrorIs(t, err, datastore.ErrConflict)
	successor := &productRegistryRecoveryCoordinator{owner: restarted.Owner}
	completed := false
	for range 100 {
		done, err := successor.runOwned(t.Context(), restarted, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
			return advanceProductRegistryImport(ctx, restarted, importer)
		})
		require.NoError(t, err)
		if done {
			completed = true
			break
		}
	}
	require.True(t, completed)
	require.True(t, importer.target[productRegistryKey{productRegistryName, "n"}].tombstone)
	require.Contains(t, importer.target, productRegistryKey{productRegistryUID, "u"})
}

func TestProductRegistryRecoveryMixedRetryAndFailureYields(t *testing.T) {
	fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	heartbeat := &registryHeartbeatModel{fence: fence}
	coordinator := &productRegistryRecoveryCoordinator{owner: fence.Owner}
	failure := errors.New("storage failed")
	_, err := coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(context.Context) (bool, error) {
		return false, errors.Join(datastore.ErrConflict, failure)
	})
	require.ErrorIs(t, err, failure)
	require.Equal(t, gocql.UUID{}, coordinator.owner)
}

func TestProductRegistryRecoverySanitizedIntentRetries(t *testing.T) {
	fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	heartbeat := &registryHeartbeatModel{fence: fence}
	coordinator := &productRegistryRecoveryCoordinator{owner: fence.Owner}
	for _, cause := range []error{datastore.ErrConflict, datastore.ErrProjectionNotReady} {
		err := sanitizeProductMutationRecoveryError(productMutationIntent{OperationID: "operation"},
			fmt.Errorf("secret detail: %w", cause))
		_, got := coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
			return drainProductRegistrySourceShard(ctx,
				func(context.Context) (bool, error) { return false, nil },
				func(context.Context) error { return errors.Join(err) })
		})
		require.ErrorIs(t, got, cause)
		require.NotContains(t, got.Error(), "secret detail")
		require.Equal(t, fence.Owner, coordinator.owner)
	}
	err := sanitizeProductMutationRecoveryError(productMutationIntent{OperationID: "operation"},
		errors.Join(datastore.ErrConflict, errors.New("secret storage failure")))
	_, got := coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
		return drainProductRegistrySourceShard(ctx,
			func(context.Context) (bool, error) { return false, nil },
			func(context.Context) error { return err })
	})
	require.Error(t, got)
	require.NotContains(t, got.Error(), "secret")
	require.ErrorContains(t, got, "storage")
	require.Equal(t, gocql.UUID{}, coordinator.owner)
}

func TestProductRegistryRecoverySanitizedStorageFailureYields(t *testing.T) {
	first := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	second := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
	model := &registryHeartbeatModel{fence: first}
	coordinator := &productRegistryRecoveryCoordinator{owner: first.Owner}
	store, intent := newProductPublicationTestStore(t)
	store.failBeforeClear = true
	failure := clearProductMutationPending(productIntentContext(t.Context(), intent), store, store.row, intent.OperationID)
	require.ErrorIs(t, failure, datastore.ErrProjectionNotReady)
	require.NotContains(t, failure.Error(), "interrupted before authority visibility")
	sanitized := sanitizeProductMutationRecoveryError(intent, failure)
	_, err := coordinator.runOwned(t.Context(), first, model.read, model.execute, func(ctx context.Context) (bool, error) {
		return drainProductRegistrySourceShard(ctx,
			func(context.Context) (bool, error) { return false, nil },
			func(context.Context) error { return errors.Join(sanitized) })
	})
	require.ErrorContains(t, err, "storage")
	require.NotContains(t, err.Error(), "interrupted before authority visibility")
	require.NotErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Equal(t, gocql.UUID{}, coordinator.owner)
	var healthy productRegistryRecoveryCoordinator
	observation := model.observation()
	now := time.Unix(100, 0)
	require.False(t, healthy.takeoverDue(observation, now))
	require.True(t, healthy.takeoverDue(observation, now.Add(productRegistryRecoveryTakeoverDelay)))
	require.NoError(t, takeOverProductRegistryFence(t.Context(), first, second, observation, model.execute))

	wait := productRecoveryUnavailable("Product Namespace shard fence unavailable", datastore.ErrProjectionNotReady)
	sanitized = sanitizeProductMutationRecoveryError(productMutationIntent{OperationID: "operation"}, wait)
	require.ErrorIs(t, sanitized, datastore.ErrProjectionNotReady)
	require.True(t, productRegistryRecoveryRetryOnly(sanitized))

	conflict := productRecoveryUnavailable("publish Product claims", fmt.Errorf("private claim data: %w", datastore.ErrConflict))
	require.NotErrorIs(t, conflict, datastore.ErrConflict)
	require.NotContains(t, conflict.Error(), "private")
	require.True(t, productRegistryRecoveryRetryOnly(fmt.Errorf("retry: %w", conflict)))
	mixed := productRecoveryUnavailable("publish Product claims", errors.Join(datastore.ErrConflict, errors.New("private storage failure")))
	require.NotErrorIs(t, mixed, datastore.ErrConflict)
	require.False(t, productRegistryRecoveryRetryOnly(fmt.Errorf("retry: %w", mixed)))
	require.NotContains(t, sanitizeProductMutationRecoveryError(intent, mixed).Error(), "private")
}

type slowProductSourceBarrierModel struct{ *productSourceBarrierModel }

func TestProductRegistryRecoverySessionContinuesSuccessfulBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
		heartbeat := &registryHeartbeatModel{fence: fence}
		coordinator := &productRegistryRecoveryCoordinator{owner: fence.Owner}
		start := time.Now()
		steps := 0
		done, err := coordinator.runOwned(t.Context(), fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
			return runProductRegistryRecoverySession(ctx, 16, func(context.Context) (bool, error) {
				steps++
				return steps == 81, nil
			})
		})
		require.NoError(t, err)
		require.True(t, done)
		require.Equal(t, 81, steps)
		require.Equal(t, start, time.Now(), "successful batches must not wait for retry backoff")
		require.Equal(t, fence, heartbeat.observation().fence)
	})
}

func TestProductRegistryRecoverySessionCancelsBetweenSuccessfulSteps(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	steps := 0
	_, err := runProductRegistryRecoverySession(ctx, 16, func(context.Context) (bool, error) {
		steps++
		if steps == 17 {
			cancel()
		}
		return false, nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 17, steps)
}

func slowRegistryRequest(ctx context.Context) error {
	select {
	case <-time.After(11 * time.Second):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m slowProductSourceBarrierModel) load(ctx context.Context) (productRegistrySourceBarrier, int64, error) {
	if err := slowRegistryRequest(ctx); err != nil {
		return productRegistrySourceBarrier{}, 0, err
	}
	return m.productSourceBarrierModel.load(ctx)
}

func (m slowProductSourceBarrierModel) drain(ctx context.Context, grant productNamespaceLifecycleGrant, shard int8) (bool, error) {
	if err := slowRegistryRequest(ctx); err != nil {
		return false, err
	}
	return m.productSourceBarrierModel.drain(ctx, grant, shard)
}

func (m slowProductSourceBarrierModel) save(ctx context.Context, fence productRegistryFence, state productRegistrySourceBarrier, revision int64) error {
	if err := slowRegistryRequest(ctx); err != nil {
		return err
	}
	return m.productSourceBarrierModel.save(ctx, fence, state, revision)
}

func TestProductRegistryRecoveryHeartbeatSpansRetryAndSlowReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		first := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
		second := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
		heartbeat := &registryHeartbeatModel{fence: first}
		owner := &productRegistryRecoveryCoordinator{owner: first.Owner}
		barrier := &productSourceBarrierModel{fence: first, pending: true}
		for range productNamespaceShardCount + 3 {
			if barrier.state.Staged == productNamespaceShardCount {
				break
			}
			_, err := advanceProductRegistrySourceBarrier(t.Context(), first, barrier)
			require.NoError(t, err)
		}
		require.Equal(t, productNamespaceShardCount, barrier.state.Staged)
		barrier.recover = func() error {
			barrier.pending = false
			return sanitizeProductMutationRecoveryError(productMutationIntent{OperationID: "operation"}, datastore.ErrConflict)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			attempts := 0
			read := func(ctx context.Context, fence productRegistryFence) (int64, bool, error) {
				if err := slowRegistryRequest(ctx); err != nil {
					return 0, false, err
				}
				return heartbeat.read(ctx, fence)
			}
			execute := func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
				if err := slowRegistryRequest(ctx); err != nil {
					return false, err
				}
				return heartbeat.execute(ctx, statements)
			}
			_, err := owner.runOwned(ctx, first, read, execute, func(ctx context.Context) (bool, error) {
				return runProductRegistryRecoverySession(ctx, 1, func(ctx context.Context) (bool, error) {
					attempts++
					if attempts == 1 {
						return advanceProductRegistrySourceBarrier(ctx, first, barrier)
					}
					_, err := advanceProductRegistrySourceBarrier(ctx, first, slowProductSourceBarrierModel{barrier})
					return err == nil && barrier.state.Drained == 1, err
				})
			})
			result <- err
		}()
		acquired := make(chan error, 1)
		go func() {
			var contender productRegistryRecoveryCoordinator
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				observation := heartbeat.observation()
				if contender.takeoverDue(observation, time.Now()) {
					acquired <- takeOverProductRegistryFence(ctx, first, second, observation, heartbeat.execute)
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
		require.NoError(t, <-result)
		require.Equal(t, 1, barrier.state.Drained)
		select {
		case err := <-acquired:
			t.Fatalf("healthy recovery was displaced: %v", err)
		default:
		}
		cancel()
		synctest.Wait()
		last := heartbeat.observation()
		time.Sleep(10 * time.Second)
		require.Equal(t, last, heartbeat.observation())
	})
}

func TestProductRegistryRecoveryCancellationStopsRetryHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
		heartbeat := &registryHeartbeatModel{fence: fence}
		coordinator := &productRegistryRecoveryCoordinator{owner: fence.Owner}
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := coordinator.runOwned(ctx, fence, heartbeat.read, heartbeat.execute, func(ctx context.Context) (bool, error) {
				return runProductRegistryRecoverySession(ctx, 1, func(context.Context) (bool, error) {
					return false, datastore.ErrProjectionNotReady
				})
			})
			result <- err
		}()
		time.Sleep(12 * time.Second)
		cancel()
		require.ErrorIs(t, <-result, context.Canceled)
		last := heartbeat.observation()
		time.Sleep(10 * time.Second)
		require.Equal(t, last, heartbeat.observation())
	})
}

func TestProductRegistryRestartImportAfterCleanup(t *testing.T) {
	cleaning := productRegistryFence{4, gocql.UUID{}, productRegistryCleaning}
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty progress", true: "interrupted progress"}[interrupted], func(t *testing.T) {
			retained := productRegistryKey{productRegistryUID, "retained"}
			model := &productRegistryModel{fence: cleaning, entries: map[productRegistryKey]productRegistryEntry{
				retained: {Key: retained, Version: 7, Payload: []byte("accepted")},
			}}
			if interrupted {
				grant := productNamespaceLifecycleGrant{Generation: registryTestUUIDValue, Epoch: 1,
					NamespaceUID: registryTestUUIDValue, OperationID: owner.String()}
				oldBarrier := productRegistrySourceBarrier{Namespace: registryTestUUIDValue, Operation: owner.String(),
					Grant: &grant, Acquired: true, Cleanup: true, Closed: productRegistryCleanupVerified}
				oldProgress := productRegistryImportProgress{Phase: productRegistryVerifyNames}
				for _, item := range []struct {
					key   productRegistryKey
					value any
				}{{productRegistrySourceBarrierKey, oldBarrier}, {productRegistryImportKey, oldProgress}} {
					raw, err := json.Marshal(item.value)
					require.NoError(t, err)
					model.entries[item.key] = productRegistryEntry{Key: item.key, Version: 3, Payload: raw}
				}
			}
			store := &productRegistryAuthorityModel{registry: model}
			require.NoError(t, restartProductRegistryImport(t.Context(), cleaning, owner, store, model.execute))
			require.Equal(t, productRegistryFence{5, owner, productRegistryRecovering}, model.fence)
			require.Equal(t, []byte("accepted"), model.entries[retained].Payload)
			var barrier productRegistrySourceBarrier
			require.NoError(t, json.Unmarshal(model.entries[productRegistrySourceBarrierKey].Payload, &barrier))
			require.NoError(t, validateProductRegistrySourceBarrier(barrier))
			require.False(t, barrier.Cleanup)
			require.Nil(t, barrier.Grant)
			require.Zero(t, barrier.Closed)
			var progress productRegistryImportProgress
			require.NoError(t, json.Unmarshal(model.entries[productRegistryImportKey].Payload, &progress))
			require.Equal(t, productRegistryImportAuthority, progress.Phase)
			stale := productRegistryChange{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryUID, "stale"}, Version: 1}}
			require.ErrorIs(t, applyProductRegistryChanges(t.Context(), cleaning, []productRegistryChange{stale}, model.execute), datastore.ErrConflict)
		})
	}
}

func TestProductRegistryRestartImportLostAcknowledgement(t *testing.T) {
	cleaning := productRegistryFence{4, gocql.UUID{}, productRegistryCleaning}
	owner := registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa")
	model := &productRegistryModel{fence: cleaning, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: model}
	lost := errors.New("lost acknowledgement")
	err := restartProductRegistryImport(t.Context(), cleaning, owner, store,
		func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
			applied, err := model.execute(ctx, statements)
			if err == nil && applied {
				return false, lost
			}
			return applied, err
		})
	require.ErrorIs(t, err, lost)
	restarted := &productRegistryAuthorityModel{registry: model}
	fence, err := restarted.fence(t.Context())
	require.NoError(t, err)
	require.Equal(t, productRegistryFence{5, owner, productRegistryRecovering}, fence)
	require.Contains(t, model.entries, productRegistrySourceBarrierKey)
	require.Contains(t, model.entries, productRegistryImportKey)
	stale := productRegistryChange{Entry: productRegistryEntry{Key: productRegistryKey{productRegistryUID, "stale"}, Version: 1}}
	require.ErrorIs(t, applyProductRegistryChanges(t.Context(), cleaning, []productRegistryChange{stale}, model.execute), datastore.ErrConflict)
}

func (m *productImportModel) load(context.Context) (productRegistryImportProgress, int64, error) {
	if m.revision == 0 {
		return productRegistryImportProgress{}, 0, datastore.ErrNotFound
	}
	p := m.progress
	p.Cursor = append([]byte(nil), p.Cursor...)
	return p, m.revision, nil
}

func (m *productImportModel) source(_ context.Context, phase productRegistryImportPhase, cursor []byte) (*productRegistryImportRecord, []byte, error) {
	_, index, err := productRegistryImportKind(phase)
	if err != nil {
		return nil, nil, err
	}
	pos := 0
	if len(cursor) > 0 {
		pos = int(cursor[0])
	}
	if pos >= len(m.sourceRows[index]) {
		return nil, nil, nil
	}
	row := m.sourceRows[index][pos]
	if pos+1 < len(m.sourceRows[index]) {
		return &row, []byte{byte(pos + 1)}, nil
	}
	return &row, nil, nil
}

func (m *productImportModel) checkRecord(_ context.Context, fence productRegistryFence, row productRegistryImportRecord) error {
	got, ok := m.target[row.key]
	if !ok || !productRegistryImportedEntryMatches(productRegistryEntry{
		Key: got.key, Version: 1, Payload: got.payload, Tombstone: got.tombstone,
	}, row) {
		return datastore.ErrRepairRequired
	}
	if row.key.Kind == productRegistryAuthority && !row.tombstone {
		key := productRegistryKey{productRegistryListing, row.key.Key}
		listing, ok := m.target[key]
		if !ok || listing.tombstone || string(listing.payload) != string(got.payload) {
			if m.fence != fence {
				return datastore.ErrConflict
			}
			got.key = key
			m.target[key] = got
			return datastore.ErrConflict
		}
	}
	return nil
}

func (m *productImportModel) checkFence(_ context.Context, fence productRegistryFence) error {
	if m.fence != fence {
		return datastore.ErrConflict
	}
	return nil
}

func (m *productImportModel) count(_ context.Context, fence productRegistryFence, kind, after string) (string, bool, bool, error) {
	var keys []string
	for key := range m.target {
		if key.Kind == kind && key.Key > after {
			keys = append(keys, key.Key)
		}
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return "", false, false, nil
	}
	row := m.target[productRegistryKey{kind, keys[0]}]
	if kind == productRegistryListing {
		authority, ok := m.target[productRegistryKey{productRegistryAuthority, keys[0]}]
		if !ok || authority.tombstone || row.tombstone || string(authority.payload) != string(row.payload) {
			if m.fence != fence {
				return "", false, false, datastore.ErrConflict
			}
			if !ok || authority.tombstone {
				delete(m.target, row.key)
			} else {
				authority.key = row.key
				m.target[row.key] = authority
			}
			return "", false, false, datastore.ErrConflict
		}
	}
	return keys[0], true, kind != productRegistryAuthority || !row.tombstone, nil
}

func (m *productImportModel) save(_ context.Context, fence productRegistryFence, p productRegistryImportProgress, revision int64, row *productRegistryImportRecord) error {
	if m.beforeSave != nil {
		fn := m.beforeSave
		m.beforeSave = nil
		fn()
	}
	if m.fence != fence || m.revision != revision {
		return datastore.ErrConflict
	}
	if row != nil {
		if existing, exists := m.target[row.key]; exists {
			if !productRegistryImportedEntryMatches(productRegistryEntry{
				Key: existing.key, Version: 1, Payload: existing.payload, Tombstone: existing.tombstone,
			}, *row) {
				return datastore.ErrRepairRequired
			}
		} else {
			m.target[row.key] = *row
		}
		if row.key.Kind == productRegistryAuthority {
			key := productRegistryKey{productRegistryListing, row.key.Key}
			if row.tombstone {
				delete(m.target, key)
			} else {
				indexed := *row
				indexed.key = key
				m.target[key] = indexed
			}
		}
	}
	m.progress, m.revision = p, revision+1
	return nil
}

func newProductImportModel(fence productRegistryFence) *productImportModel {
	return &productImportModel{
		fence:  fence,
		target: make(map[productRegistryKey]productRegistryImportRecord),
		sourceRows: [3][]productRegistryImportRecord{
			{{key: productRegistryKey{productRegistryAuthority, "a"}, payload: []byte("authority")}},
			{{key: productRegistryKey{productRegistryName, "n"}, payload: []byte("released"), tombstone: true}},
			{{key: productRegistryKey{productRegistryUID, "u"}, payload: []byte("uid")}},
		},
	}
}

func finishProductImport(t *testing.T, m *productImportModel, fence productRegistryFence) {
	t.Helper()
	for range 100 {
		done, err := advanceProductRegistryImport(t.Context(), fence, m)
		if errors.Is(err, datastore.ErrConflict) {
			continue
		}
		require.NoError(t, err)
		if done {
			return
		}
	}
	t.Fatal("import did not complete")
}

func TestProductRegistryImportRestartAndStaleTakeover(t *testing.T) {
	old := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	next := productRegistryFence{2, registryTestUUID(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"), productRegistryRecovering}
	m := newProductImportModel(old)
	_, err := advanceProductRegistryImport(t.Context(), old, m)
	require.NoError(t, err)
	m.beforeSave = func() { m.fence = next }
	_, err = advanceProductRegistryImport(t.Context(), old, m)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Empty(t, m.target)
	require.Equal(t, int64(1), m.revision)
	finishProductImport(t, m, next)
	require.True(t, m.target[productRegistryKey{productRegistryName, "n"}].tombstone)
	_, err = advanceProductRegistryImport(t.Context(), old, m)
	require.ErrorIs(t, err, datastore.ErrConflict)
}

func TestProductRegistryImportRebuildsMissingListingProof(t *testing.T) {
	fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	model := newProductImportModel(fence)
	model.progress = productRegistryImportProgress{Phase: productRegistryCountListing, Source: [3]int64{1, 1, 1}, Target: [3]int64{1, 1, 1}}
	model.revision = 7
	done, err := advanceProductRegistryImport(t.Context(), fence, model)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, productRegistryImportAuthority, model.progress.Phase)
	require.Equal(t, productRegistryListingRevision, model.progress.ListingRevision)
	finishProductImport(t, model, fence)
	require.Equal(t, int64(1), model.progress.ListingCount)
}

func TestProductRegistryImportRepairsListingAndResumes(t *testing.T) {
	fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	for _, missing := range []bool{false, true} {
		m := newProductImportModel(fence)
		for m.progress.Phase != productRegistryVerifyAuthority {
			_, err := advanceProductRegistryImport(t.Context(), fence, m)
			require.NoError(t, err)
		}
		key := productRegistryKey{productRegistryListing, "a"}
		if missing {
			delete(m.target, key)
		} else {
			m.target[key] = productRegistryImportRecord{key: key, payload: []byte("stale")}
		}
		before := m.revision
		_, err := advanceProductRegistryImport(t.Context(), fence, m)
		require.ErrorIs(t, err, datastore.ErrConflict)
		require.Equal(t, before, m.revision)
		restarted := *m
		finishProductImport(t, &restarted, fence)
		require.Equal(t, []byte("authority"), restarted.target[key].payload)
	}
}

func TestProductRegistryImportRejectsDuplicateAndInconsistentSource(t *testing.T) {
	fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	t.Run("duplicate", func(t *testing.T) {
		m := newProductImportModel(fence)
		m.sourceRows[0] = append(m.sourceRows[0], m.sourceRows[0][0])
		var err error
		for i := 0; i < 100 && err == nil; i++ {
			_, err = advanceProductRegistryImport(t.Context(), fence, m)
		}
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	})
	t.Run("changed during verification", func(t *testing.T) {
		m := newProductImportModel(fence)
		for m.progress.Phase != productRegistryVerifyAuthority {
			_, err := advanceProductRegistryImport(t.Context(), fence, m)
			require.NoError(t, err)
		}

		m.sourceRows[0][0].payload = []byte("changed")
		_, err := advanceProductRegistryImport(t.Context(), fence, m)
		require.True(t, errors.Is(err, datastore.ErrRepairRequired))
	})
	t.Run("extra target", func(t *testing.T) {
		m := newProductImportModel(fence)
		for m.progress.Phase != productRegistryCountAuthority {
			_, err := advanceProductRegistryImport(t.Context(), fence, m)
			require.NoError(t, err)
		}
		m.target[productRegistryKey{productRegistryAuthority, "extra"}] = productRegistryImportRecord{}
		var err error
		for i := 0; i < 5 && err == nil; i++ {
			_, err = advanceProductRegistryImport(t.Context(), fence, m)
		}
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	})
	t.Run("extra listing", func(t *testing.T) {
		m := newProductImportModel(fence)
		for m.progress.Phase != productRegistryCountListing {
			_, err := advanceProductRegistryImport(t.Context(), fence, m)
			require.NoError(t, err)
		}
		key := productRegistryKey{productRegistryListing, "extra"}
		m.target[key] = productRegistryImportRecord{key: key, payload: []byte("orphan")}
		finishProductImport(t, m, fence)
		_, exists := m.target[key]
		require.False(t, exists)
	})
}

func TestProductRegistryImportRetainsMatchingExistingEntries(t *testing.T) {
	fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	t.Run("resume matching entries", func(t *testing.T) {
		m := newProductImportModel(fence)
		for _, rows := range m.sourceRows {
			for _, row := range rows {
				m.target[row.key] = row
			}
		}
		old := productRegistryKey{productRegistryAuthority, "old-deleted"}
		m.target[old] = productRegistryImportRecord{key: old, payload: []byte("deletion proof"), tombstone: true}
		finishProductImport(t, m, fence)
		require.Len(t, m.target, 5)
		require.Equal(t, []byte("deletion proof"), m.target[old].payload)
	})
	t.Run("preserve conflicting entry", func(t *testing.T) {
		m := newProductImportModel(fence)
		existing := m.sourceRows[0][0]
		existing.payload = []byte("different accepted value")
		m.target[existing.key] = existing
		_, err := advanceProductRegistryImport(t.Context(), fence, m)
		require.NoError(t, err)
		_, err = advanceProductRegistryImport(t.Context(), fence, m)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
		require.Equal(t, []byte("different accepted value"), m.target[existing.key].payload)
	})
}

func TestProductRegistryImportedEntryMatches(t *testing.T) {
	record := productRegistryImportRecord{key: productRegistryKey{productRegistryUID, "uid"}, payload: []byte("value")}
	entry := productRegistryEntry{Key: record.key, Version: 7, Payload: []byte("value")}
	require.True(t, productRegistryImportedEntryMatches(entry, record))
	entry.Tombstone = true
	require.False(t, productRegistryImportedEntryMatches(entry, record))
	entry.Tombstone = false
	entry.Payload = []byte("other")
	require.False(t, productRegistryImportedEntryMatches(entry, record))
}

func TestProductRegistryImportComparesRetainedRegistrySemantics(t *testing.T) {
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	key, err := productRegistryAuthorityKey(image.NamespaceUID, image.UID, image.CreationTimestamp)
	require.NoError(t, err)
	source, err := json.Marshal(image)
	require.NoError(t, err)
	current := image
	current.MutationOperationID = "prior-operation"
	current.FenceGeneration = 4
	retained, err := json.Marshal(current)
	require.NoError(t, err)
	entry := productRegistryEntry{Key: key, Version: 5, Payload: retained}
	record := productRegistryImportRecord{key: key, payload: source}
	require.True(t, productRegistryImportedEntryMatches(entry, record))
	current.Body = "different accepted body"
	entry.Payload, err = json.Marshal(current)
	require.NoError(t, err)
	require.False(t, productRegistryImportedEntryMatches(entry, record))

	uidKey, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	claim := productRegistryImportedClaim{
		NamespaceUID: image.NamespaceUID, UID: image.UID, Name: image.Name,
		CreationTimestamp: image.CreationTimestamp, Generation: 1, Operation: "create", State: "LIVE",
	}
	source, err = json.Marshal(claim)
	require.NoError(t, err)
	claim.Generation, claim.Operation = 5, "update"
	retained, err = json.Marshal(claim)
	require.NoError(t, err)
	entry = productRegistryEntry{Key: uidKey, Version: 5, Payload: retained}
	record = productRegistryImportRecord{key: uidKey, payload: source}
	require.True(t, productRegistryImportedEntryMatches(entry, record))
	leaseEpoch, leaseOwner := int64(8), "recovery-owner"
	claim.LeaseEpoch, claim.LeaseOwner = &leaseEpoch, &leaseOwner
	entry.Payload, err = json.Marshal(claim)
	require.NoError(t, err)
	require.True(t, productRegistryImportedEntryMatches(entry, record))
	claim.Name = "other"
	entry.Payload, err = json.Marshal(claim)
	require.NoError(t, err)
	require.False(t, productRegistryImportedEntryMatches(entry, record))
}

func TestProductRegistryImportMatchesRegistryCreatedUIDBirthProof(t *testing.T) {
	registry := &productRegistryModel{fence: productRegistryFence{1, gocql.UUID{}, productRegistryActive}, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	image := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	operation := "11111111-1111-4111-8111-111111111111"
	require.NoError(t, createProductRegistryAuthority(t.Context(), store, image, operation))
	key, err := productRegistryUIDKey(image.UID)
	require.NoError(t, err)
	entry, err := store.read(t.Context(), key)
	require.NoError(t, err)
	claim, err := productRegistryDecodeClaim(entry)
	require.NoError(t, err)
	identity, version := "physical-birth-identity", "1"
	claim.BirthIdentity, claim.BirthVersion = &identity, &version
	source, err := json.Marshal(claim)
	require.NoError(t, err)
	record := productRegistryImportRecord{key: key, payload: source, claim: &claim}
	require.True(t, productRegistryImportedEntryMatches(entry, record))
	merged, err := productRegistryImportMergedPayload(entry, record)
	require.NoError(t, err)
	var retained productRegistryImportedClaim
	require.NoError(t, json.Unmarshal(merged, &retained))
	require.Equal(t, &identity, retained.BirthIdentity)
	require.Equal(t, &version, retained.BirthVersion)
	require.Equal(t, operation, retained.Operation)
	require.Equal(t, int64(1), retained.Generation)

	// Once retained in the registry, conflicting birth evidence is not ignored.
	entry.Payload = merged
	other := "different"
	claim.BirthIdentity = &other
	record.payload, err = json.Marshal(claim)
	require.NoError(t, err)
	require.False(t, productRegistryImportedEntryMatches(entry, record))
	_, err = productRegistryImportMergedPayload(entry, record)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	claim.UID = registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
	record.payload, err = json.Marshal(claim)
	require.NoError(t, err)
	require.False(t, productRegistryImportedEntryMatches(entry, record))
}

func TestProductRegistryImportPreservesSettledDeleteAcrossAbortedReplacement(t *testing.T) {
	active := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
	registry := &productRegistryModel{fence: active, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	ctx := t.Context()
	old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
	aborted := productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name")
	replacement := productRegistryAuthorityFixture(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd", "name")
	create := "11111111-1111-4111-8111-111111111111"
	deletion := "22222222-2222-4222-8222-222222222222"
	abortedCreate := "33333333-3333-4333-8333-333333333333"
	require.NoError(t, createProductRegistryAuthority(ctx, store, old, create))
	uidKey, err := productRegistryUIDKey(old.UID)
	require.NoError(t, err)
	before, err := readProductRegistrySnapshot(ctx, store, uidKey)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(ctx, store, old.UID, before, nil, old.ResourceVersion, deletion))
	intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: old.UID,
		NamespaceUID: old.NamespaceUID, CreationTimestamp: old.CreationTimestamp}
	require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &old.productRow))
	nameKey, err := productRegistryNameKey(old.NamespaceUID, old.Name)
	require.NoError(t, err)
	nameReceipt, uidReceipt := registry.entries[nameKey], registry.entries[uidKey]

	state, generation := "RELEASED", int64(7)
	source := productRegistrySourceRow{namespace: aborted.NamespaceUID, uid: &aborted.UID, created: &aborted.CreationTimestamp,
		name: &aborted.Name, shard: productNamespaceShard(aborted.Name), generation: &generation, operation: &abortedCreate, state: &state}
	record, err := productRegistryImportClaimRecord(productRegistryName, source)
	require.NoError(t, err)
	recovering := productRegistryFence{2, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	registry.fence = recovering
	progress := productRegistryImportProgress{Phase: productRegistryImportUIDs, ListingRevision: productRegistryListingRevision}
	_, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "missing abort is not proof of safe reconciliation")
	abort, err := productRegistryCreateAbortChange(abortedCreate, &aborted.productRow)
	require.NoError(t, err)
	require.NoError(t, store.abortCreate(ctx, abort))

	unsettled, err := productRegistryDecodeClaim(nameReceipt)
	require.NoError(t, err)
	unsettled.DeleteSettled = false
	unsettledPayload, err := json.Marshal(unsettled)
	require.NoError(t, err)
	unsettledName := nameReceipt
	unsettledName.Payload = unsettledPayload
	registry.entries[nameKey] = unsettledName
	_, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
	require.NoError(t, err, "the matching settled UID receipt proves the deletion")
	registry.entries[nameKey] = nameReceipt
	delete(registry.entries, uidKey)
	_, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "the old UID receipt must survive")
	registry.entries[uidKey] = uidReceipt
	changes, err := prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
	require.NoError(t, err)
	newerUID := uidReceipt
	newerUID.Version++
	require.NoError(t, applyProductRegistryChanges(ctx, recovering, []productRegistryChange{
		{Expected: uidReceipt.Version, Entry: newerUID},
	}, registry.execute))
	require.ErrorIs(t, applyProductRegistryChanges(ctx, recovering, changes, registry.execute), datastore.ErrConflict)
	require.Equal(t, nameReceipt, registry.entries[nameKey])
	require.NotContains(t, registry.entries, productRegistryImportKey)
	changes, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
	require.NoError(t, err)
	lost := errors.New("lost acknowledgement")
	err = applyProductRegistryChanges(ctx, recovering, changes, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
		applied, err := registry.execute(ctx, statements)
		if err == nil && applied {
			return false, lost
		}
		return applied, err
	})
	require.ErrorIs(t, err, lost)
	checkpoint, err := store.read(ctx, productRegistryImportKey)
	require.NoError(t, err)
	require.Equal(t, int64(1), checkpoint.Version)
	var resumed productRegistryImportProgress
	require.NoError(t, json.Unmarshal(checkpoint.Payload, &resumed))
	require.Equal(t, progress, resumed)
	require.Equal(t, nameReceipt.Payload, registry.entries[nameKey].Payload)
	require.Equal(t, uidReceipt.Payload, registry.entries[uidKey].Payload)

	// Verification after restart rechecks both receipts before advancing.
	name := registry.entries[nameKey]
	proof, err := reconcileProductRegistryImportedClaim(ctx, store, name, *record)
	require.NoError(t, err)
	updated := name
	updated.Version++
	verifyChanges := []productRegistryChange{{Expected: name.Version, Entry: updated}}
	require.NoError(t, applyProductRegistryChanges(ctx, recovering, append(verifyChanges, proof...), registry.execute))
	require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &old.productRow))

	// A stale import batch cannot overwrite a create after the registry fence changes.
	stale, err := prepareProductRegistryImportChanges(ctx, store, progress, checkpoint.Version, record)
	require.NoError(t, err)
	registry.fence = productRegistryFence{3, gocql.UUID{}, productRegistryActive}
	require.NoError(t, createProductRegistryAuthority(ctx, store, replacement, "44444444-4444-4444-8444-444444444444"))
	require.ErrorIs(t, applyProductRegistryChanges(ctx, recovering, stale, registry.execute), datastore.ErrConflict)
	current, err := readProductRegistrySnapshot(ctx, store, nameKey)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.image.UID)
	require.Equal(t, uidReceipt.Payload, registry.entries[uidKey].Payload)
}

func TestProductRegistryImportReconcilesRepeatedAbortsAndDeletes(t *testing.T) {
	ctx := t.Context()
	recovering := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
	registry := &productRegistryModel{fence: recovering, entries: map[productRegistryKey]productRegistryEntry{}}
	store := &productRegistryAuthorityModel{registry: registry}
	images := []productRegistryImportedAuthority{
		productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name"),
		productRegistryAuthorityFixture(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc", "name"),
		productRegistryAuthorityFixture(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd", "name"),
		productRegistryAuthorityFixture(t, "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", "name"),
		productRegistryAuthorityFixture(t, "ffffffff-ffff-4fff-8fff-ffffffffffff", "name"),
		productRegistryAuthorityFixture(t, "99999999-9999-4999-8999-999999999999", "name"),
		productRegistryAuthorityFixture(t, "88888888-8888-4888-8888-888888888888", "name"),
	}
	ops := []string{
		"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444",
		"55555555-5555-4555-8555-555555555555", "66666666-6666-4666-8666-666666666666",
		"77777777-7777-4777-8777-777777777777", "88888888-8888-4888-8888-888888888888",
	}
	recordFor := func(image *productRegistryImportedAuthority, operation string) *productRegistryImportRecord {
		state, generation := "RELEASED", int64(1)
		record, err := productRegistryImportClaimRecord(productRegistryName, productRegistrySourceRow{
			namespace: image.NamespaceUID, uid: &image.UID, created: &image.CreationTimestamp,
			name: &image.Name, shard: productNamespaceShard(image.Name), generation: &generation, operation: &operation, state: &state,
		})
		require.NoError(t, err)
		return record
	}
	abort := func(image *productRegistryImportedAuthority, operation string) {
		change, err := productRegistryCreateAbortChange(operation, &image.productRow)
		require.NoError(t, err)
		require.NoError(t, store.abortCreate(ctx, change))
	}
	progress := productRegistryImportProgress{Phase: productRegistryImportUIDs, ListingRevision: productRegistryListingRevision}
	first := recordFor(&images[0], ops[0])
	abort(&images[0], ops[0])
	changes, err := prepareProductRegistryImportChanges(ctx, store, progress, 0, first)
	require.NoError(t, err)
	require.NoError(t, applyProductRegistryChanges(ctx, recovering, changes, registry.execute))
	nameKey := first.key
	firstReceipt := registry.entries[nameKey]

	second := recordFor(&images[1], ops[1])
	_, err = prepareProductRegistryImportChanges(ctx, store, progress, 1, second)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	abort(&images[1], ops[1])
	oldAbortKey := productRegistryKey{productRegistryProgress, "mutation/" + ops[0]}
	oldAbort := registry.entries[oldAbortKey]
	delete(registry.entries, oldAbortKey)
	_, err = prepareProductRegistryImportChanges(ctx, store, progress, 1, second)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	registry.entries[oldAbortKey] = oldAbort
	changes, err = prepareProductRegistryImportChanges(ctx, store, progress, 1, second)
	require.NoError(t, err)
	lost := errors.New("lost acknowledgement")
	err = applyProductRegistryChanges(ctx, recovering, changes, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
		applied, err := registry.execute(ctx, statements)
		if err == nil && applied {
			return false, lost
		}
		return applied, err
	})
	require.ErrorIs(t, err, lost)
	checkpoint, err := store.read(ctx, productRegistryImportKey)
	require.NoError(t, err)
	require.Equal(t, int64(2), checkpoint.Version)
	require.Equal(t, firstReceipt.Payload, registry.entries[nameKey].Payload)
	name := registry.entries[nameKey]
	proof, err := reconcileProductRegistryImportedClaim(ctx, store, name, *second)
	require.NoError(t, err)
	require.Empty(t, proof)
	name.Version++
	require.NoError(t, applyProductRegistryChanges(ctx, recovering, []productRegistryChange{
		{Expected: name.Version - 1, Entry: name},
	}, registry.execute))

	third := recordFor(&images[2], ops[2])
	abort(&images[2], ops[2])
	changes, err = prepareProductRegistryImportChanges(ctx, store, progress, checkpoint.Version, third)
	require.NoError(t, err)
	require.NoError(t, applyProductRegistryChanges(ctx, recovering, changes, registry.execute))
	require.Equal(t, firstReceipt.Payload, registry.entries[nameKey].Payload)
	registry.fence = productRegistryFence{2, gocql.UUID{}, productRegistryActive}
	require.NoError(t, createProductRegistryAuthority(ctx, store, images[3], ops[3]))
	uidKey, err := productRegistryUIDKey(images[3].UID)
	require.NoError(t, err)
	snapshot, err := readProductRegistrySnapshot(ctx, store, uidKey)
	require.NoError(t, err)
	require.NoError(t, mutateProductRegistryAuthority(ctx, store, images[3].UID, snapshot, nil, images[3].ResourceVersion, ops[4]))
	intent := productMutationIntent{Operation: "delete", OperationID: ops[4], ProductUID: images[3].UID,
		NamespaceUID: images[3].NamespaceUID, CreationTimestamp: images[3].CreationTimestamp}
	require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &images[3].productRow))
	deletedName, deletedUID := registry.entries[nameKey], registry.entries[uidKey]

	recovering = productRegistryFence{3, recovering.Owner, productRegistryRecovering}
	registry.fence = recovering
	for i := 4; i <= 5; i++ {
		abort(&images[i], ops[i+1])
		record := recordFor(&images[i], ops[i+1])
		checkpoint, err = store.read(ctx, productRegistryImportKey)
		require.NoError(t, err)
		changes, err = prepareProductRegistryImportChanges(ctx, store, progress, checkpoint.Version, record)
		require.NoError(t, err)
		require.NoError(t, applyProductRegistryChanges(ctx, recovering, changes, registry.execute))
		require.Equal(t, deletedName.Payload, registry.entries[nameKey].Payload)
		require.Equal(t, deletedUID.Payload, registry.entries[uidKey].Payload)
	}
	checkpoint, err = store.read(ctx, productRegistryImportKey)
	require.NoError(t, err)
	stale, err := prepareProductRegistryImportChanges(ctx, store, progress, checkpoint.Version, recordFor(&images[5], ops[6]))
	require.NoError(t, err)
	registry.fence = productRegistryFence{4, gocql.UUID{}, productRegistryActive}
	require.NoError(t, createProductRegistryAuthority(ctx, store, images[6], ops[7]))
	require.ErrorIs(t, applyProductRegistryChanges(ctx, recovering, stale, registry.execute), datastore.ErrConflict)
	current, err := readProductRegistrySnapshot(ctx, store, nameKey)
	require.NoError(t, err)
	require.Equal(t, images[6].UID, current.image.UID)
	require.Equal(t, deletedUID.Payload, registry.entries[uidKey].Payload)
}

func TestProductRegistryImportReconcilesReacquiredAbortedUID(t *testing.T) {
	for _, priorDelete := range []bool{false, true} {
		for _, differentName := range []bool{false, true} {
			t.Run(fmt.Sprintf("deleted=%t/different-name=%t", priorDelete, differentName), func(t *testing.T) {
				ctx := t.Context()
				active := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
				registry := &productRegistryModel{fence: active, entries: map[productRegistryKey]productRegistryEntry{}}
				store := &productRegistryAuthorityModel{registry: registry}
				old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
				attempt := old
				if differentName {
					attempt.Name = "other"
					attempt.CreationTimestamp = attempt.CreationTimestamp.Add(time.Second)
				}

				oldOperation := "11111111-1111-4111-8111-111111111111"
				attemptOperation := "22222222-2222-4222-8222-222222222222"
				oldBirth, oldVersion := "previous-birth", "1"
				uidKey, err := productRegistryUIDKey(old.UID)
				require.NoError(t, err)
				if priorDelete {
					require.NoError(t, createProductRegistryAuthority(ctx, store, old, oldOperation))
					snapshot, err := readProductRegistrySnapshot(ctx, store, uidKey)
					require.NoError(t, err)
					deletion := "33333333-3333-4333-8333-333333333333"
					require.NoError(t, mutateProductRegistryAuthority(ctx, store, old.UID, snapshot, nil, old.ResourceVersion, deletion))
					intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: old.UID,
						NamespaceUID: old.NamespaceUID, CreationTimestamp: old.CreationTimestamp}
					require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &old.productRow))
					oldOperation = deletion
				} else {
					abort, err := productRegistryCreateAbortChange(oldOperation, &old.productRow)
					require.NoError(t, err)
					require.NoError(t, store.abortCreate(ctx, abort))
					claim := productRegistryClaimFor(old.productRow, oldOperation)
					claim.State, claim.BirthIdentity, claim.BirthVersion = "RELEASED", &oldBirth, &oldVersion
					payload, err := json.Marshal(claim)
					require.NoError(t, err)
					registry.entries[uidKey] = productRegistryEntry{Key: uidKey, Version: 1, Payload: payload, Tombstone: true}
				}
				original := registry.entries[uidKey]
				uidBefore := productClaim{Found: true, Generation: 1, OperationID: oldOperation, State: "RELEASED",
					NamespaceUID: old.NamespaceUID, Name: old.Name, CreationTimestamp: old.CreationTimestamp}
				nameBefore := productClaim{}
				if !differentName {
					nameBefore = productClaim{Found: true, Generation: 1, OperationID: oldOperation, State: "RELEASED",
						NamespaceUID: old.NamespaceUID, OwnerUID: old.UID, CreationTimestamp: old.CreationTimestamp}
				}
				nameGeneration, err := nextProductClaimGeneration(nameBefore, &attempt.productRow, true, true)
				require.NoError(t, err)
				uidGeneration, err := nextProductClaimGeneration(uidBefore, &attempt.productRow, true, false)
				require.NoError(t, err)
				attempt.MutationOperationID = attemptOperation
				attempt.ResourceVersion = "2"
				source := translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
					NamespaceUID: attempt.NamespaceUID.String(),
				}, MutationID: attemptOperation}
				rawSource, err := json.Marshal(source)
				require.NoError(t, err)
				attempt.TranslationSourceIdentity = string(rawSource)
				payload, err := json.Marshal(productMutationPayload{Next: &attempt.productRow})
				require.NoError(t, err)
				intent := productMutationIntent{Operation: "create", OperationID: attemptOperation, NamespaceUID: attempt.NamespaceUID,
					ProductUID: attempt.UID, CreationTimestamp: attempt.CreationTimestamp, Payload: string(payload),
					NameClaimGeneration: nameGeneration, UIDClaimGeneration: uidGeneration}

				nameStatement, _ := productNameClaimAcquisition(intent, &attempt.productRow, nameBefore)
				require.Contains(t, nameStatement, "product_name_claims_by_key")
				uidStatement, uidArgs, err := productUIDClaimAcquisition(ctx, intent, &attempt.productRow, uidBefore)
				require.NoError(t, err)
				require.Contains(t, uidStatement, "birth_projection_identity=?,birth_projection_version=?")
				newBirth, newVersion := uidArgs[5].(string), uidArgs[6].(string)
				require.NotEqual(t, oldBirth, newBirth)
				require.ErrorIs(t, createProductRegistryAuthority(ctx, store, attempt, attemptOperation), datastore.ErrAlreadyExists)
				committed, err := resolveProductRegistryCreate(ctx, store, intent, &attempt.productRow)
				require.NoError(t, err)
				require.Nil(t, committed)
				released := 0
				err = applyProductIntentClaimTransitions(ctx, intent, &attempt.productRow, "RELEASED", [2]string{"CLAIMED", "CLAIMED"},
					func(_ context.Context, statement string, _ []any) (bool, error) {
						claim := productRegistryClaimFor(attempt.productRow, attemptOperation)
						aborted, err := productRegistryCreateWasAborted(ctx, store, claim)
						require.NoError(t, err)
						require.True(t, aborted, "abort identity must precede both claim releases")
						if released == 0 {
							require.Contains(t, statement, "product_name_claims_by_key")
						} else {
							require.Contains(t, statement, "product_uid_claims_by_uid")
						}
						released++
						return true, nil
					})
				require.NoError(t, err)
				require.Equal(t, 2, released)

				state := "RELEASED"
				record, err := productRegistryImportClaimRecord(productRegistryUID, productRegistrySourceRow{
					namespace: attempt.NamespaceUID, uid: &attempt.UID, name: &attempt.Name, created: &attempt.CreationTimestamp,
					generation: &uidGeneration, operation: &attemptOperation, state: &state, birthIdentity: &newBirth, birthVersion: &newVersion,
				})
				require.NoError(t, err)
				recovering := productRegistryFence{2, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
				registry.fence = recovering
				progress := productRegistryImportProgress{Phase: productRegistryVerifyAuthority, ListingRevision: productRegistryListingRevision}
				markerKey := productRegistryKey{productRegistryProgress, "mutation/" + attemptOperation}
				marker := registry.entries[markerKey]
				delete(registry.entries, markerKey)
				_, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				foreign := old
				foreign.UID = registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd")
				wrong, err := productRegistryCreateAbortChange(attemptOperation, &foreign.productRow)
				require.NoError(t, err)
				registry.entries[markerKey] = wrong.Entry
				_, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				registry.entries[markerKey] = marker
				if !priorDelete {
					oldKey := productRegistryKey{productRegistryProgress, "mutation/" + oldOperation}
					oldMarker := registry.entries[oldKey]
					delete(registry.entries, oldKey)
					_, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
					registry.entries[oldKey] = oldMarker
				}
				changes, err := prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.NoError(t, err)
				lost := errors.New("lost acknowledgement")
				err = applyProductRegistryChanges(ctx, recovering, changes, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
					applied, err := registry.execute(ctx, statements)
					if err == nil && applied {
						return false, lost
					}
					return applied, err
				})
				require.ErrorIs(t, err, lost)
				checkpoint, err := store.read(ctx, productRegistryImportKey)
				require.NoError(t, err)
				require.Equal(t, int64(1), checkpoint.Version)
				require.Equal(t, original.Payload, registry.entries[uidKey].Payload)
				_, err = reconcileProductRegistryImportedClaim(ctx, store, registry.entries[uidKey], *record)
				require.NoError(t, err)
				registry.fence = productRegistryFence{3, gocql.UUID{}, productRegistryActive}
				require.ErrorIs(t, createProductRegistryAuthority(ctx, store, attempt, "44444444-4444-4444-8444-444444444444"), datastore.ErrAlreadyExists)
			})
		}
	}
}

func TestProductRegistryImportReconcilesDrainedLeasedClaims(t *testing.T) {
	for _, kind := range []string{productRegistryName, productRegistryUID} {
		for _, deleted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/deleted=%t", kind, deleted), func(t *testing.T) {
				ctx := t.Context()
				active := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
				registry := &productRegistryModel{fence: active, entries: map[productRegistryKey]productRegistryEntry{}}
				store := &productRegistryAuthorityModel{registry: registry}
				old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
				attempt := old
				if kind == productRegistryName {
					attempt.UID = registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
				}
				oldOp := "11111111-1111-4111-8111-111111111111"
				attemptOp := "22222222-2222-4222-8222-222222222222"
				oldEpoch, oldOwner := int64(4), "previous-recovery"
				nameKey, err := productRegistryNameKey(old.NamespaceUID, old.Name)
				require.NoError(t, err)
				uidKey, err := productRegistryUIDKey(old.UID)
				require.NoError(t, err)
				if deleted {
					require.NoError(t, createProductRegistryAuthority(ctx, store, old, oldOp))
					snapshot, err := readProductRegistrySnapshot(ctx, store, uidKey)
					require.NoError(t, err)
					oldOp = "33333333-3333-4333-8333-333333333333"
					require.NoError(t, mutateProductRegistryAuthority(ctx, store, old.UID, snapshot, nil, old.ResourceVersion, oldOp))
					intent := productMutationIntent{Operation: "delete", OperationID: oldOp, ProductUID: old.UID,
						NamespaceUID: old.NamespaceUID, CreationTimestamp: old.CreationTimestamp}
					require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &old.productRow))
					for _, key := range []productRegistryKey{nameKey, uidKey} {
						entry := registry.entries[key]
						claim, err := productRegistryDecodeClaim(entry)
						require.NoError(t, err)
						claim.LeaseEpoch, claim.LeaseOwner = &oldEpoch, &oldOwner
						change, err := productRegistryNextChange(entry, claim, true)
						require.NoError(t, err)
						require.NoError(t, applyProductRegistryChanges(ctx, active, []productRegistryChange{change}, registry.execute))
					}
				} else {
					abort, err := productRegistryCreateAbortChange(oldOp, &old.productRow)
					require.NoError(t, err)
					require.NoError(t, store.abortCreate(ctx, abort))
					claim := productRegistryClaimFor(old.productRow, oldOp)
					claim.State, claim.LeaseEpoch, claim.LeaseOwner = "RELEASED", &oldEpoch, &oldOwner
					payload, err := json.Marshal(claim)
					require.NoError(t, err)
					for _, key := range []productRegistryKey{nameKey, uidKey} {
						registry.entries[key] = productRegistryEntry{Key: key, Version: 1, Payload: payload, Tombstone: true}
					}
				}
				abort, err := productRegistryCreateAbortChange(attemptOp, &attempt.productRow)
				require.NoError(t, err)
				require.NoError(t, store.abortCreate(ctx, abort))

				staleOwner, owner := "stale-worker", "current-worker"
				staleEpoch, epoch := int64(1), int64(2)
				intent := productMutationIntent{Operation: "create", OperationID: attemptOp, NameClaimGeneration: 5,
					UIDClaimGeneration: 6, LeaseEpoch: staleEpoch, LeaseOwner: &staleOwner}
				name := productClaimFenceTestStore{t: t, keyLen: 3, claim: productClaim{
					Generation: 5, OperationID: attemptOp, State: "CLAIMED", LeaseEpoch: &staleEpoch, LeaseOwner: &staleOwner}}
				uid := productClaimFenceTestStore{t: t, keyLen: 1, claim: productClaim{
					Generation: 6, OperationID: attemptOp, State: "CLAIMED", LeaseEpoch: &staleEpoch, LeaseOwner: &staleOwner}}
				var staleWrites []struct {
					statement string
					args      []any
				}
				require.NoError(t, applyProductIntentClaimTransitions(ctx, intent, &attempt.productRow, "RELEASED",
					[2]string{"CLAIMED", "CLAIMED"}, func(_ context.Context, statement string, args []any) (bool, error) {
						staleWrites = append(staleWrites, struct {
							statement string
							args      []any
						}{statement, args})
						return true, nil
					}))
				successor := intent
				successor.LeaseEpoch, successor.LeaseOwner = epoch, &owner
				require.NoError(t, applyProductClaimRecoveryFence(successor, name.claim, 5, "name_claim", "name_key",
					[]any{"namespace", int8(0), "name"}, true, name.execute))
				require.NoError(t, applyProductClaimRecoveryFence(successor, uid.claim, 6, "uid_claim", "uid_key",
					[]any{"uid"}, true, uid.execute))
				physical := &productPublicationTestStore{t: t, row: &attempt.productRow, name: name.claim, uid: uid.claim, marker: attemptOp}
				for _, write := range staleWrites {
					applied, err := physical.claimCAS(ctx, write.statement, write.args)
					require.NoError(t, err)
					require.False(t, applied)
				}
				require.NoError(t, physical.transitionProductIntentClaims(ctx, successor, &attempt.productRow, "RELEASED"))
				err = applyProductIntentClaimTransitions(ctx, intent, &attempt.productRow, "RELEASED",
					[2]string{"RELEASED", "RELEASED"}, physical.claimCAS)
				require.ErrorIs(t, err, datastore.ErrConflict)
				require.Equal(t, &owner, physical.name.LeaseOwner)
				require.Equal(t, &owner, physical.uid.LeaseOwner)

				claim := physical.uid
				if kind == productRegistryName {
					claim = physical.name
				}
				record, err := productRegistryImportClaimRecord(kind, productRegistrySourceRow{
					namespace: attempt.NamespaceUID, uid: &attempt.UID, name: &attempt.Name,
					created: &attempt.CreationTimestamp, shard: productNamespaceShard(attempt.Name),
					generation: &claim.Generation, operation: &claim.OperationID, state: &claim.State,
					leaseEpoch: claim.LeaseEpoch, leaseOwner: claim.LeaseOwner,
				})
				require.NoError(t, err)
				fence := productRegistryFence{2, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
				registry.fence = fence
				progress := productRegistryImportProgress{Phase: productRegistryImportUIDs, ListingRevision: productRegistryListingRevision}
				before := registry.entries[record.key]
				receipt := registry.entries[uidKey]
				changes, err := prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.NoError(t, err)
				next := productRegistryFence{3, registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd"), productRegistryRecovering}
				require.NoError(t, takeOverProductRegistryFence(ctx, fence, next, productRegistryRecoveryObservation{fence: fence}, registry.execute))
				require.ErrorIs(t, applyProductRegistryChanges(ctx, fence, changes, registry.execute), datastore.ErrConflict)
				require.Equal(t, before, registry.entries[record.key])
				changes, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.NoError(t, err)
				require.NoError(t, applyProductRegistryChanges(ctx, next, changes, registry.execute))
				require.Equal(t, before.Payload, registry.entries[record.key].Payload)
				require.Equal(t, receipt.Payload, registry.entries[uidKey].Payload)
				_, err = reconcileProductRegistryImportedClaim(ctx, store, registry.entries[record.key], *record)
				require.NoError(t, err)
				malformed := *record
				badClaim := *record.claim
				badClaim.LeaseOwner = nil
				malformed.payload, err = json.Marshal(badClaim)
				require.NoError(t, err)
				_, err = reconcileProductRegistryImportedClaim(ctx, store, registry.entries[record.key], malformed)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			})
		}
	}
}

func TestProductRegistryImportUnboundAbortsAfterTakeover(t *testing.T) {
	for _, kind := range []string{productRegistryName, productRegistryUID} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			fence := productRegistryFence{1, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
			registry := &productRegistryModel{fence: fence, entries: map[productRegistryKey]productRegistryEntry{}}
			store := &productRegistryAuthorityModel{registry: registry}
			old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
			attempt := old
			attempt.CreationTimestamp = attempt.CreationTimestamp.Add(time.Second)
			oldOp := "11111111-1111-4111-8111-111111111111"
			attemptOp := "22222222-2222-4222-8222-222222222222"
			makeRecord := func(image *productRegistryImportedAuthority, operation string, generation int64) *productRegistryImportRecord {
				state, owner, epoch := "RELEASED", "recovery-worker", int64(3)
				record, err := productRegistryImportClaimRecord(kind, productRegistrySourceRow{
					namespace: image.NamespaceUID, uid: &image.UID, created: &image.CreationTimestamp,
					name: &image.Name, shard: productNamespaceShard(image.Name), generation: &generation,
					operation: &operation, state: &state, leaseEpoch: &epoch, leaseOwner: &owner,
				})
				require.NoError(t, err)
				return record
			}
			insertAbort := func(operation string) productRegistryChange {
				change, err := productRegistryMutationChange(operation, "abort-create", nil, nil)
				require.NoError(t, err)
				change.Entry.Tombstone = true
				require.NoError(t, store.abortCreate(ctx, change))
				return change
			}
			oldAbort := insertAbort(oldOp)
			sourceAbort := insertAbort(attemptOp)
			progress := productRegistryImportProgress{Phase: productRegistryImportUIDs, ListingRevision: productRegistryListingRevision}
			first := makeRecord(&old, oldOp, 1)
			changes, err := prepareProductRegistryImportChanges(ctx, store, progress, 0, first)
			require.NoError(t, err)
			require.NoError(t, applyProductRegistryChanges(ctx, fence, changes, registry.execute))
			retained := registry.entries[first.key]
			nextRecord := makeRecord(&attempt, attemptOp, 2)

			delete(registry.entries, oldAbort.Entry.Key)
			_, err = prepareProductRegistryImportChanges(ctx, store, progress, 1, nextRecord)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			registry.entries[oldAbort.Entry.Key] = oldAbort.Entry
			bad := sourceAbort.Entry
			bad.Payload = append(append([]byte(nil), bad.Payload...), ' ')
			registry.entries[bad.Key] = bad
			_, err = prepareProductRegistryImportChanges(ctx, store, progress, 1, nextRecord)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			registry.entries[bad.Key] = sourceAbort.Entry
			changes, err = prepareProductRegistryImportChanges(ctx, store, progress, 1, nextRecord)
			require.NoError(t, err)
			next := productRegistryFence{2, registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc"), productRegistryRecovering}
			require.NoError(t, takeOverProductRegistryFence(ctx, fence, next, productRegistryRecoveryObservation{fence: fence}, registry.execute))
			require.ErrorIs(t, applyProductRegistryChanges(ctx, fence, changes, registry.execute), datastore.ErrConflict)
			require.Equal(t, retained, registry.entries[first.key])
			changes, err = prepareProductRegistryImportChanges(ctx, store, progress, 1, nextRecord)
			require.NoError(t, err)
			lost := errors.New("lost acknowledgement")
			err = applyProductRegistryChanges(ctx, next, changes, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
				applied, err := registry.execute(ctx, statements)
				if err == nil && applied {
					return false, lost
				}
				return applied, err
			})
			require.ErrorIs(t, err, lost)
			checkpoint, err := store.read(ctx, productRegistryImportKey)
			require.NoError(t, err)
			require.Equal(t, int64(2), checkpoint.Version)
			require.Equal(t, retained.Payload, registry.entries[first.key].Payload)
			_, err = reconcileProductRegistryImportedClaim(ctx, store, registry.entries[first.key], *nextRecord)
			require.NoError(t, err)
			registry.fence = productRegistryFence{3, gocql.UUID{}, productRegistryActive}
			require.ErrorIs(t, createProductRegistryAuthority(ctx, store, old, oldOp), datastore.ErrConflict)
			require.ErrorIs(t, createProductRegistryAuthority(ctx, store, attempt, attemptOp), datastore.ErrConflict)
			if kind == productRegistryName {
				replacement := productRegistryAuthorityFixture(t, "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", "name")
				require.NoError(t, createProductRegistryAuthority(ctx, store, replacement, "44444444-4444-4444-8444-444444444444"))
				require.ErrorIs(t, applyProductRegistryChanges(ctx, next, changes, registry.execute), datastore.ErrConflict)
				current, err := readProductRegistrySnapshot(ctx, store, first.key)
				require.NoError(t, err)
				require.Equal(t, replacement.UID, current.image.UID)
			} else {
				require.ErrorIs(t, createProductRegistryAuthority(ctx, store, attempt, "44444444-4444-4444-8444-444444444444"), datastore.ErrAlreadyExists)
			}
		})
	}
}

func TestProductRegistryImportRestoresDeleteSettlementFromPeer(t *testing.T) {
	for _, kind := range []string{productRegistryName, productRegistryUID} {
		for _, replacement := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replacement=%t", kind, replacement), func(t *testing.T) {
				ctx := t.Context()
				active := productRegistryFence{1, gocql.UUID{}, productRegistryActive}
				registry := &productRegistryModel{fence: active, entries: map[productRegistryKey]productRegistryEntry{}}
				store := &productRegistryAuthorityModel{registry: registry}
				old := productRegistryAuthorityFixture(t, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "name")
				create := "11111111-1111-4111-8111-111111111111"
				deletion := "22222222-2222-4222-8222-222222222222"
				require.NoError(t, createProductRegistryAuthority(ctx, store, old, create))
				uidKey, err := productRegistryUIDKey(old.UID)
				require.NoError(t, err)
				nameKey, err := productRegistryNameKey(old.NamespaceUID, old.Name)
				require.NoError(t, err)
				before, err := readProductRegistrySnapshot(ctx, store, uidKey)
				require.NoError(t, err)
				require.NoError(t, mutateProductRegistryAuthority(ctx, store, old.UID, before, nil, old.ResourceVersion, deletion))
				intent := productMutationIntent{Operation: "delete", OperationID: deletion, ProductUID: old.UID,
					NamespaceUID: old.NamespaceUID, CreationTimestamp: old.CreationTimestamp}
				require.NoError(t, settleProductRegistryDelete(ctx, store, intent, &old.productRow))
				key, peerKey := nameKey, uidKey
				if kind == productRegistryUID {
					key, peerKey = uidKey, nameKey
				}
				entry := registry.entries[key]
				claim, err := productRegistryDecodeClaim(entry)
				require.NoError(t, err)
				claim.DeleteSettled = false
				lostReceipt, err := productRegistryNextChange(entry, claim, true)
				require.NoError(t, err)
				require.NoError(t, applyProductRegistryChanges(ctx, active, []productRegistryChange{lostReceipt}, registry.execute))
				retained := registry.entries[key]
				peer := registry.entries[peerKey]
				source := old
				operation := deletion
				if replacement {
					operation = "33333333-3333-4333-8333-333333333333"
					source.CreationTimestamp = source.CreationTimestamp.Add(time.Second)
					if kind == productRegistryName {
						source.UID = registryTestUUID(t, "cccccccc-cccc-4ccc-8ccc-cccccccccccc")
					}
					abort, err := productRegistryCreateAbortChange(operation, &source.productRow)
					require.NoError(t, err)
					require.NoError(t, store.abortCreate(ctx, abort))
				}
				state, generation := "RELEASED", int64(3)
				record, err := productRegistryImportClaimRecord(kind, productRegistrySourceRow{
					namespace: source.NamespaceUID, uid: &source.UID, name: &source.Name,
					created: &source.CreationTimestamp, shard: productNamespaceShard(source.Name),
					generation: &generation, operation: &operation, state: &state,
				})
				require.NoError(t, err)
				fence := productRegistryFence{2, registryTestUUID(t, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"), productRegistryRecovering}
				registry.fence = fence
				progress := productRegistryImportProgress{Phase: productRegistryImportUIDs, ListingRevision: productRegistryListingRevision}
				delete(registry.entries, peerKey)
				withoutPeer, err := prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				if replacement {
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
				} else {
					require.NoError(t, err)
					unproved := withoutPeer[len(withoutPeer)-1].Entry
					unprovedClaim, err := productRegistryDecodeClaim(unproved)
					require.NoError(t, err)
					require.False(t, unprovedClaim.DeleteSettled)
				}
				registry.entries[peerKey] = productRegistryEntry{Key: peerKey, Version: peer.Version, Payload: peer.Payload}
				_, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				registry.entries[peerKey] = peer
				changes, err := prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.NoError(t, err)
				peerNext := peer
				peerNext.Version++
				require.NoError(t, applyProductRegistryChanges(ctx, fence, []productRegistryChange{{Expected: peer.Version, Entry: peerNext}}, registry.execute))
				require.ErrorIs(t, applyProductRegistryChanges(ctx, fence, changes, registry.execute), datastore.ErrConflict)
				require.Equal(t, retained, registry.entries[key])
				changes, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.NoError(t, err)
				next := productRegistryFence{3, registryTestUUID(t, "dddddddd-dddd-4ddd-8ddd-dddddddddddd"), productRegistryRecovering}
				require.NoError(t, takeOverProductRegistryFence(ctx, fence, next, productRegistryRecoveryObservation{fence: fence}, registry.execute))
				require.ErrorIs(t, applyProductRegistryChanges(ctx, fence, changes, registry.execute), datastore.ErrConflict)
				changes, err = prepareProductRegistryImportChanges(ctx, store, progress, 0, record)
				require.NoError(t, err)
				lost := errors.New("lost acknowledgement")
				err = applyProductRegistryChanges(ctx, next, changes, func(ctx context.Context, statements []productRegistryStatement) (bool, error) {
					applied, err := registry.execute(ctx, statements)
					if err == nil && applied {
						return false, lost
					}
					return applied, err
				})
				require.ErrorIs(t, err, lost)
				restored, err := productRegistryDecodeClaim(registry.entries[key])
				require.NoError(t, err)
				require.True(t, restored.DeleteSettled)
				require.Equal(t, deletion, restored.Operation)
				require.Equal(t, old.UID, restored.UID)
				require.Equal(t, peer.Payload, registry.entries[peerKey].Payload)
				registry.fence = productRegistryFence{4, gocql.UUID{}, productRegistryActive}
				newProduct := productRegistryAuthorityFixture(t, "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee", "name")
				require.NoError(t, createProductRegistryAuthority(ctx, store, newProduct, "44444444-4444-4444-8444-444444444444"))
				require.ErrorIs(t, applyProductRegistryChanges(ctx, next, changes, registry.execute), datastore.ErrConflict)
			})
		}
	}
}
