// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package repair

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

var memoryTestTime = time.Date(2100, time.January, 1, 0, 0, 0, 0, time.UTC)

func memoryTestCheckpoint(t *testing.T, store *MemoryCheckpointStore, family string) Checkpoint {
	t.Helper()
	checkpoint, err := store.Load(context.Background(), family)
	if errors.Is(err, ErrCheckpointNotFound) {
		return Checkpoint{}
	}
	if err != nil {
		t.Fatalf("load checkpoint: %v", err)
	}
	return checkpoint
}

func memoryTestLease(t *testing.T, store *MemoryCheckpointStore, family string) Lease {
	t.Helper()
	lease, acquired, err := store.Acquire(context.Background(), family, "owner", memoryTestTime, time.Hour)
	if err != nil || !acquired {
		t.Fatalf("acquire lease: acquired=%v err=%v", acquired, err)
	}
	return lease
}

func TestMemoryCheckpointStoreConcurrentAcquire(t *testing.T) {
	store := NewMemoryCheckpointStore()
	const contenders = 32
	type result struct {
		lease    Lease
		acquired bool
		err      error
	}
	start := make(chan struct{})
	results := make(chan result, contenders)
	var ready sync.WaitGroup
	ready.Add(contenders)
	for i := 0; i < contenders; i++ {
		go func(i int) {
			ready.Done()
			<-start
			lease, acquired, err := store.Acquire(context.Background(), "family", fmt.Sprintf("owner-%d", i), memoryTestTime, time.Hour)
			results <- result{lease, acquired, err}
		}(i)
	}
	ready.Wait()
	close(start)

	winners := 0
	for range contenders {
		result := <-results
		if result.err != nil {
			t.Fatalf("acquire: %v", result.err)
		}
		if result.acquired {
			winners++
			if result.lease.Family != "family" || result.lease.Holder == "" || result.lease.Fence == 0 {
				t.Errorf("invalid winning lease: %+v", result.lease)
			}
		}
	}
	if winners != 1 {
		t.Fatalf("got %d lease winners, want 1", winners)
	}
}

func TestMemoryCheckpointStoreTakeoverFencesStaleOwner(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCheckpointStore()
	old := memoryTestLease(t, store, "family")
	checkpoint := memoryTestCheckpoint(t, store, old.Family)
	saved, err := store.Save(ctx, old, checkpoint.Version, checkpoint)
	if err != nil {
		t.Fatalf("save initial checkpoint: %v", err)
	}

	_, acquired, err := store.Acquire(ctx, old.Family, "replacement", old.ExpiresAt.Add(-time.Nanosecond), time.Hour)
	if err != nil || acquired {
		t.Fatalf("acquire before expiry: acquired=%v err=%v", acquired, err)
	}
	current, acquired, err := store.Acquire(ctx, old.Family, "replacement", old.ExpiresAt, time.Hour)
	if err != nil || !acquired {
		t.Fatalf("take over expired lease: acquired=%v err=%v", acquired, err)
	}
	if current.Fence <= old.Fence {
		t.Fatalf("takeover fence %d did not advance beyond %d", current.Fence, old.Fence)
	}

	_, renewed, err := store.Renew(ctx, old, old.ExpiresAt, time.Hour)
	if renewed || !errors.Is(err, ErrLeaseLost) {
		t.Errorf("stale renew: renewed=%v err=%v", renewed, err)
	}
	if _, err := store.Save(ctx, old, saved.Version, saved); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("stale save: got %v, want ErrLeaseLost", err)
	}
	if err := store.Release(ctx, old); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("stale release: got %v, want ErrLeaseLost", err)
	}

	if _, err := store.Save(ctx, current, saved.Version, saved); err != nil {
		t.Fatalf("current owner save after stale operations: %v", err)
	}
	if err := store.Release(ctx, current); err != nil {
		t.Fatalf("release current lease: %v", err)
	}
}

func TestMemoryCheckpointStoreSourceCASRace(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCheckpointStore()
	lease := memoryTestLease(t, store, "family")
	initial := memoryTestCheckpoint(t, store, lease.Family)
	initial.Sources = map[string]SourceProgress{"feed": {Cursor: "initial"}}
	initial, err := store.Save(ctx, lease, initial.Version, initial)
	if err != nil {
		t.Fatalf("save initial checkpoint: %v", err)
	}

	start := make(chan struct{})
	results := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, cursor := range []string{"first", "second"} {
		go func(cursor string) {
			next := initial
			next.Sources = map[string]SourceProgress{"feed": {Cursor: cursor}}
			ready.Done()
			<-start
			_, err := store.CompareAndSwap(ctx, lease.Family, initial.Version, next)
			results <- err
		}(cursor)
	}
	ready.Wait()
	close(start)
	successes, conflicts := 0, 0
	for range 2 {
		switch err := <-results; {
		case err == nil:
			successes++
		case errors.Is(err, ErrCheckpointConflict):
			conflicts++
		default:
			t.Errorf("CAS error: %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("CAS race: %d successes, %d conflicts", successes, conflicts)
	}
	if _, err := store.Save(ctx, lease, initial.Version, initial); !errors.Is(err, ErrCheckpointConflict) {
		t.Errorf("scheduler save from pre-CAS snapshot: got %v, want ErrCheckpointConflict", err)
	}
	got := memoryTestCheckpoint(t, store, lease.Family)
	if got.Version <= initial.Version || (got.Sources["feed"].Cursor != "first" && got.Sources["feed"].Cursor != "second") {
		t.Fatalf("unexpected winning checkpoint: %+v", got)
	}
}

func memoryTestNestedCheckpoint() Checkpoint {
	return Checkpoint{
		Coverage: CoverageState{Epoch: "generation", Proof: json.RawMessage(`{"proof":["original"]}`)},
		Lanes: map[string]LaneProgress{
			"lane": {Cursor: "lane-cursor", Pending: []Candidate{{Key: "lane-key", Payload: json.RawMessage(`{"lane":["original"]}`)}}},
		},
		Sources: map[string]SourceProgress{
			"source": {Cursor: "source-cursor", Pending: []Candidate{{Key: "source-key", Payload: json.RawMessage(`{"source":["original"]}`)}}},
		},
	}
}

func memoryTestMutateNested(checkpoint *Checkpoint) {
	checkpoint.Coverage.Proof[0] = '!'
	lane := checkpoint.Lanes["lane"]
	lane.Pending[0].Key = "mutated"
	lane.Pending[0].Payload[0] = '!'
	checkpoint.Lanes["lane"] = lane
	checkpoint.Lanes["extra"] = LaneProgress{}
	source := checkpoint.Sources["source"]
	source.Pending[0].Key = "mutated"
	source.Pending[0].Payload[0] = '!'
	checkpoint.Sources["source"] = source
	checkpoint.Sources["extra"] = SourceProgress{}
}

func memoryTestAssertNested(t *testing.T, got Checkpoint) {
	t.Helper()
	want := memoryTestNestedCheckpoint()
	if !reflect.DeepEqual(got.Lanes, want.Lanes) || !reflect.DeepEqual(got.Sources, want.Sources) ||
		!reflect.DeepEqual(got.Coverage, want.Coverage) {
		t.Fatalf("checkpoint nested values were aliased: coverage=%+v lanes=%+v sources=%+v",
			got.Coverage, got.Lanes, got.Sources)
	}
}

func TestMemoryCheckpointStoreDefensiveCopies(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCheckpointStore()
	lease := memoryTestLease(t, store, "family")
	initial := memoryTestCheckpoint(t, store, lease.Family)
	input := memoryTestNestedCheckpoint()
	saved, err := store.Save(ctx, lease, initial.Version, input)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	memoryTestMutateNested(&input)
	memoryTestMutateNested(&saved)
	loaded := memoryTestCheckpoint(t, store, lease.Family)
	memoryTestAssertNested(t, loaded)

	memoryTestMutateNested(&loaded)
	loaded = memoryTestCheckpoint(t, store, lease.Family)
	memoryTestAssertNested(t, loaded)

	casInput := memoryTestNestedCheckpoint()
	casResult, err := store.CompareAndSwap(ctx, lease.Family, loaded.Version, casInput)
	if err != nil {
		t.Fatalf("CAS: %v", err)
	}
	memoryTestMutateNested(&casInput)
	memoryTestMutateNested(&casResult)
	memoryTestAssertNested(t, memoryTestCheckpoint(t, store, lease.Family))
}
