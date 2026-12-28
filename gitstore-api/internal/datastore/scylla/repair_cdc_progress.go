// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

var ErrRepairCDCGap = errors.New("repair CDC coverage gap")

// RepairCDCStateStore persists opaque values without expiry. Load returns nil
// for an absent key. Its adapter must enforce the repair owner's lease and
// fencing on every operation, including ambiguous writes and lease takeover.
type RepairCDCStateStore interface {
	Load(context.Context, string) ([]byte, error)
	Save(context.Context, string, []byte) error
}

type repairCDCCoverageSink interface {
	InvalidateRepairCoverage(context.Context, string, string) error
}

type repairCDCState struct {
	TableID    string    `json:"table_id"`
	Schema     string    `json:"schema"`
	Epoch      uint64    `json:"epoch"`
	Start      time.Time `json:"start"`
	Generation time.Time `json:"generation"`
	Blocked    bool      `json:"blocked"`
}

type repairCDCCursor struct {
	Time gocql.UUID `json:"time"`
}

// RepairCDCProgress tracks a private repair feed, independently of watches.
// The store's fencing is necessary: this mutex only serializes this instance.
type RepairCDCProgress struct {
	mu      sync.Mutex
	family  string
	tableID string
	schema  string
	ttl     time.Duration
	sink    repairCDCCoverageSink
	store   RepairCDCStateStore
	now     func() time.Time
	started bool
}

// NewRepairCDCProgressManager requires the actual verified CDC TTL and source
// identity, not assumed configuration. A 30-second retention margin is reserved.
func NewRepairCDCProgressManager(family, tableID, schemaVersion string, ttl time.Duration, sink repairCDCCoverageSink, store RepairCDCStateStore, now func() time.Time) (*RepairCDCProgress, error) {
	if family == "" || tableID == "" || schemaVersion == "" || ttl <= 30*time.Second || sink == nil || store == nil || now == nil {
		return nil, errors.New("invalid repair CDC progress configuration")
	}
	return &RepairCDCProgress{family: family, tableID: tableID, schema: schemaVersion, ttl: ttl, sink: sink, store: store, now: now}, nil
}

func (p *RepairCDCProgress) key() string { return repairCDCStateKey(p.family) }

// repairCDCStateKey and repairCDCCursorKey name entries in the leased private
// record. Feed liveness checks read the same keys without the reader.
func repairCDCStateKey(family string) string {
	return "repair-cdc/" + hex.EncodeToString([]byte(family))
}

func repairCDCCursorKey(family string, epoch uint64, gen time.Time, table, stream string) string {
	return fmt.Sprintf("%s/%d/%d/%s/%s", repairCDCStateKey(family), epoch, gen.UnixNano(), hex.EncodeToString([]byte(table)), stream)
}

func (p *RepairCDCProgress) load(ctx context.Context, key string, value any) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := p.store.Load(ctx, key)
	if err != nil || len(raw) == 0 {
		return false, err
	}
	if err := json.Unmarshal(raw, value); err != nil {
		return false, fmt.Errorf("decode repair CDC checkpoint: %w", err)
	}
	return true, nil
}

func (p *RepairCDCProgress) save(ctx context.Context, key string, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return p.store.Save(ctx, key, raw)
}

func (p *RepairCDCProgress) gap(ctx context.Context, state *repairCDCState, reason string) error {
	var saveErr error
	if state != nil && !state.Blocked {
		state.Blocked = true
		saveErr = p.save(ctx, p.key(), state)
	}
	invalidateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	invalidateErr := p.sink.InvalidateRepairCoverage(invalidateCtx, p.family, reason)
	return errors.Join(fmt.Errorf("%w: %s", ErrRepairCDCGap, reason), saveErr, invalidateErr)
}

func (p *RepairCDCProgress) discontinue(ctx context.Context, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var state repairCDCState
	found, err := p.load(ctx, p.key(), &state)
	if err != nil {
		return err
	}
	if !found {
		return p.gap(ctx, nil, reason)
	}
	return p.gap(ctx, &state, reason)
}

func (p *RepairCDCProgress) state(ctx context.Context) (*repairCDCState, error) {
	var state repairCDCState
	found, err := p.load(ctx, p.key(), &state)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, p.gap(ctx, nil, "feed has no established checkpoint")
	}
	if state.Epoch == 0 || state.Start.IsZero() {
		return nil, p.gap(ctx, &state, "invalid checkpoint")
	}
	if state.Blocked {
		return nil, p.gap(ctx, &state, "checkpoint requires reconciliation")
	}
	if state.TableID != p.tableID || state.Schema != p.schema {
		return nil, p.gap(ctx, &state, "source identity or schema changed")
	}
	return &state, nil
}

func (p *RepairCDCProgress) checkRetention(ctx context.Context, state *repairCDCState, position time.Time) error {
	if position.IsZero() || position.Before(p.now().Add(-p.ttl+30*time.Second)) {
		return p.gap(ctx, state, "checkpoint outside CDC retention")
	}
	return nil
}

// Seed establishes a new read boundary after coverage has been durably
// invalidated and bounded authoritative reconciliation has been scheduled.
// It must only be invoked by that recovery workflow, never as proof of
// coverage. Reconciliation and feed catch-up are both required for readiness.
// A caller must choose a boundary no later than its reconciliation begins.
func (p *RepairCDCProgress) Seed(ctx context.Context, start time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if start.IsZero() || start.After(p.now()) || start.Before(p.now().Add(-p.ttl+30*time.Second)) {
		return errors.New("invalid repair CDC seed boundary")
	}
	var old repairCDCState
	found, err := p.load(ctx, p.key(), &old)
	if err != nil {
		return err
	}
	if found && !old.Blocked {
		return errors.New("cannot reseed an unblocked repair CDC checkpoint")
	}
	if old.Epoch == ^uint64(0) {
		return errors.New("repair CDC epoch exhausted")
	}
	// Invalidation is repeated even for first use or after an ambiguous error.
	invalidateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.sink.InvalidateRepairCoverage(invalidateCtx, p.family, "repair feed seed requires reconciliation"); err != nil {
		return err
	}
	if err := p.save(ctx, p.key(), repairCDCState{TableID: p.tableID, Schema: p.schema, Epoch: old.Epoch + 1, Start: start}); err != nil {
		return err
	}
	p.started = false
	return nil
}

func (p *RepairCDCProgress) GetCurrentGeneration(ctx context.Context) (time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := p.state(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if state.Generation.IsZero() {
		err = p.checkRetention(ctx, state, state.Start)
	}
	return state.Generation, err
}

func (p *RepairCDCProgress) StartGeneration(ctx context.Context, gen time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := p.state(ctx)
	if err != nil {
		return err
	}
	if gen.IsZero() {
		return errors.New("invalid repair CDC generation")
	}
	if !p.started && ((!state.Generation.IsZero() && !gen.Equal(state.Generation)) || (state.Generation.IsZero() && gen.After(state.Start))) {
		return p.gap(ctx, state, "saved CDC generation is unavailable")
	}
	if !state.Generation.IsZero() && gen.Before(state.Generation) {
		return errors.New("backwards repair CDC generation")
	}
	if state.Generation.Equal(gen) {
		p.started = true
		return nil
	}
	state.Generation = gen
	if err := p.save(ctx, p.key(), state); err != nil {
		return err
	}
	p.started = true
	return nil
}

func (p *RepairCDCProgress) GetApplicationReadStartTime(ctx context.Context) (time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := p.state(ctx)
	if err != nil {
		return time.Time{}, err
	}
	// Stream checkpoints, not the age of this boundary, decide retention once
	// a generation has been established.
	if state.Generation.IsZero() {
		err = p.checkRetention(ctx, state, state.Start)
	}
	return state.Start, err
}

func (p *RepairCDCProgress) SaveApplicationReadStartTime(ctx context.Context, start time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := p.state(ctx)
	if err != nil {
		return err
	}
	if !state.Start.Equal(start) {
		return errors.New("repair CDC start boundary already established")
	}
	return nil
}

func (p *RepairCDCProgress) cursorKey(state *repairCDCState, gen time.Time, table string, stream scyllacdc.StreamID) string {
	return repairCDCCursorKey(p.family, state.Epoch, gen, table, stream.String())
}

func (p *RepairCDCProgress) GetProgress(ctx context.Context, gen time.Time, table string, stream scyllacdc.StreamID) (scyllacdc.Progress, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := p.state(ctx)
	if err != nil {
		return scyllacdc.Progress{}, err
	}
	if gen.IsZero() || !gen.Equal(state.Generation) || table == "" || len(stream) == 0 {
		return scyllacdc.Progress{}, errors.New("invalid repair CDC stream identity")
	}
	var cursor repairCDCCursor
	found, err := p.load(ctx, p.cursorKey(state, gen, table, stream), &cursor)
	if err != nil {
		return scyllacdc.Progress{}, err
	}
	position := state.Start
	if gen.After(position) {
		position = gen
	}
	if found {
		if cursor.Time.Version() != 1 {
			return scyllacdc.Progress{}, p.gap(ctx, state, "invalid stream checkpoint")
		}
		position = cursor.Time.Time()
	}
	if err := p.checkRetention(ctx, state, position); err != nil {
		return scyllacdc.Progress{}, err
	}
	return scyllacdc.Progress{LastProcessedRecordTime: cursor.Time}, nil
}

func (p *RepairCDCProgress) SaveProgress(ctx context.Context, gen time.Time, table string, stream scyllacdc.StreamID, progress scyllacdc.Progress) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := p.state(ctx)
	if err != nil {
		return err
	}
	if gen.IsZero() || !gen.Equal(state.Generation) || table == "" || len(stream) == 0 || progress.LastProcessedRecordTime.Version() != 1 {
		return errors.New("invalid repair CDC stream progress")
	}
	newTime := progress.LastProcessedRecordTime.Time()
	if newTime.After(p.now().Add(repairCDCClockSkew)) {
		return errors.New("future repair CDC stream progress")
	}
	if err := p.checkRetention(ctx, state, newTime); err != nil {
		return err
	}
	key := p.cursorKey(state, gen, table, stream)
	var previous repairCDCCursor
	found, err := p.load(ctx, key, &previous)
	if err != nil {
		return err
	}
	position := state.Start
	if gen.After(position) {
		position = gen
	}
	if found {
		if previous.Time.Version() != 1 {
			return p.gap(ctx, state, "invalid stream checkpoint")
		}
		oldTime := previous.Time.Time()
		if scyllacdc.CompareTimeUUID(previous.Time, progress.LastProcessedRecordTime) > 0 {
			return errors.New("backwards repair CDC stream progress")
		}
		position = oldTime
	}
	if err := p.checkRetention(ctx, state, position); err != nil {
		return err
	}
	return p.save(ctx, key, repairCDCCursor{Time: progress.LastProcessedRecordTime})
}

func (p *RepairCDCProgress) CheckRetention(ctx context.Context, position time.Time) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	state, err := p.state(ctx)
	if err != nil {
		return err
	}
	return p.checkRetention(ctx, state, position)
}

var _ scyllacdc.ProgressManagerWithStartTime = (*RepairCDCProgress)(nil)
