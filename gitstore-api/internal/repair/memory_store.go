// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package repair

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// MemoryCheckpointStore is an in-process checkpoint store for development and
// tests. It provides neither durability nor coordination across replicas.
type MemoryCheckpointStore struct {
	mu       sync.Mutex
	families map[string]*memoryCheckpointFamily
}

type memoryCheckpointFamily struct {
	checkpoint Checkpoint
	exists     bool
	lease      Lease
	fence      uint64
}

var _ CheckpointStore = (*MemoryCheckpointStore)(nil)

// NewMemoryCheckpointStore returns an empty in-process checkpoint store.
func NewMemoryCheckpointStore() *MemoryCheckpointStore {
	return &MemoryCheckpointStore{families: make(map[string]*memoryCheckpointFamily)}
}

func (s *MemoryCheckpointStore) CheckFeedLiveness(ctx context.Context, _ string) error {
	return ctx.Err()
}

func (s *MemoryCheckpointStore) Acquire(ctx context.Context, family, holder string, now time.Time, ttl time.Duration) (Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	if family == "" || holder == "" || now.IsZero() || ttl <= 0 {
		return Lease{}, false, fmt.Errorf("repair: acquire requires a family, holder, time, and positive lease duration")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	if s.families == nil {
		s.families = make(map[string]*memoryCheckpointFamily)
	}
	state := s.families[family]
	if state == nil {
		state = &memoryCheckpointFamily{}
		s.families[family] = state
	}
	if state.lease.Holder != "" && now.Before(state.lease.ExpiresAt) {
		return Lease{}, false, nil
	}
	if state.fence == ^uint64(0) {
		return Lease{}, false, fmt.Errorf("repair: lease fence exhausted for family %q", family)
	}
	state.fence++
	state.lease = Lease{Family: family, Holder: holder, Fence: state.fence, ExpiresAt: now.Add(ttl)}
	return state.lease, true, nil
}

func (s *MemoryCheckpointStore) Renew(ctx context.Context, lease Lease, now time.Time, ttl time.Duration) (Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	if now.IsZero() || ttl <= 0 {
		return Lease{}, false, fmt.Errorf("repair: renew requires a time and positive lease duration")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Lease{}, false, err
	}
	state := s.families[lease.Family]
	if !memoryLeaseValid(state, lease, now) {
		return Lease{}, false, ErrLeaseLost
	}
	state.lease.ExpiresAt = now.Add(ttl)
	return state.lease, true, nil
}

func (s *MemoryCheckpointStore) Load(ctx context.Context, family string) (Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	state := s.families[family]
	if state == nil || !state.exists {
		return Checkpoint{}, ErrCheckpointNotFound
	}
	return copyMemoryCheckpoint(state.checkpoint), nil
}

func (s *MemoryCheckpointStore) Save(ctx context.Context, lease Lease, expectedVersion int64, checkpoint Checkpoint) (Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	state := s.families[lease.Family]
	if !memoryLeaseValid(state, lease, time.Now()) {
		return Checkpoint{}, ErrLeaseLost
	}
	return saveMemoryCheckpoint(state, expectedVersion, checkpoint)
}

func (s *MemoryCheckpointStore) CompareAndSwap(ctx context.Context, family string, expectedVersion int64, checkpoint Checkpoint) (Checkpoint, error) {
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	if family == "" {
		return Checkpoint{}, fmt.Errorf("repair: compare and swap requires a family")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Checkpoint{}, err
	}
	if s.families == nil {
		s.families = make(map[string]*memoryCheckpointFamily)
	}
	state := s.families[family]
	if state == nil {
		state = &memoryCheckpointFamily{}
		s.families[family] = state
	}
	return saveMemoryCheckpoint(state, expectedVersion, checkpoint)
}

func (s *MemoryCheckpointStore) Release(ctx context.Context, lease Lease) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	state := s.families[lease.Family]
	if !memoryLeaseValid(state, lease, time.Now()) {
		return ErrLeaseLost
	}
	state.lease = Lease{}
	return nil
}

func memoryLeaseValid(state *memoryCheckpointFamily, lease Lease, now time.Time) bool {
	return state != nil && lease.Family != "" && lease.Holder != "" &&
		state.lease.Family == lease.Family && state.lease.Holder == lease.Holder &&
		state.lease.Fence == lease.Fence && lease.Fence != 0 &&
		now.Before(lease.ExpiresAt) && now.Before(state.lease.ExpiresAt)
}

func saveMemoryCheckpoint(state *memoryCheckpointFamily, expectedVersion int64, checkpoint Checkpoint) (Checkpoint, error) {
	if state.checkpoint.Version != expectedVersion {
		return Checkpoint{}, ErrCheckpointConflict
	}
	if expectedVersion == int64(^uint64(0)>>1) {
		return Checkpoint{}, fmt.Errorf("repair: checkpoint version exhausted")
	}
	checkpoint.Version = expectedVersion + 1
	state.checkpoint = copyMemoryCheckpoint(checkpoint)
	state.exists = true
	return copyMemoryCheckpoint(state.checkpoint), nil
}

func copyMemoryCheckpoint(checkpoint Checkpoint) Checkpoint {
	if checkpoint.Coverage.Proof != nil {
		checkpoint.Coverage.Proof = append(checkpoint.Coverage.Proof[:0:0], checkpoint.Coverage.Proof...)
	}
	if checkpoint.Lanes != nil {
		lanes := make(map[string]LaneProgress, len(checkpoint.Lanes))
		for key, lane := range checkpoint.Lanes {
			lane.Pending = copyMemoryCandidates(lane.Pending)
			lanes[key] = lane
		}
		checkpoint.Lanes = lanes
	}
	if checkpoint.Sources != nil {
		sources := make(map[string]SourceProgress, len(checkpoint.Sources))
		for key, source := range checkpoint.Sources {
			source.Pending = copyMemoryCandidates(source.Pending)
			sources[key] = source
		}
		checkpoint.Sources = sources
	}
	return checkpoint
}

func copyMemoryCandidates(candidates []Candidate) []Candidate {
	if candidates == nil {
		return nil
	}
	result := make([]Candidate, len(candidates))
	for i, candidate := range candidates {
		result[i] = candidate
		if candidate.Payload != nil {
			result[i].Payload = append(candidate.Payload[:0:0], candidate.Payload...)
		}
	}
	return result
}
