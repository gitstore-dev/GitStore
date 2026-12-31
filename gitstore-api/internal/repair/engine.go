// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package repair

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxAdapters     = 64
	maxDirections   = 64
	maxPageSize     = 256
	maxFieldBytes   = 4096
	maxPayload      = 64 << 10
	maxPendingBytes = 256 << 10
	maxProofBytes   = 4096
)

// Registry holds a bounded set of uniquely named repair families.
type Registry struct {
	mu       sync.RWMutex
	adapters map[string]registeredAdapter
}

type registeredAdapter struct {
	adapter    Adapter
	directions []string
}

func validName(s string) bool {
	return s != "" && len(s) <= 128 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n")
}

func (r *Registry) Register(a Adapter) error {
	if a == nil || !validName(a.Name()) {
		return errors.New("repair: invalid adapter name")
	}
	dirs := append([]string(nil), a.Directions()...)
	if len(dirs) == 0 || len(dirs) > maxDirections {
		return errors.New("repair: invalid direction count")
	}
	seen := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		if !validName(d) || seen[d] {
			return fmt.Errorf("repair: invalid or duplicate direction %q", d)
		}
		seen[d] = true
	}
	sort.Strings(dirs)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adapters == nil {
		r.adapters = make(map[string]registeredAdapter)
	}
	if _, ok := r.adapters[a.Name()]; ok || len(r.adapters) >= maxAdapters {
		return fmt.Errorf("repair: duplicate adapter or registry full: %q", a.Name())
	}
	r.adapters[a.Name()] = registeredAdapter{adapter: a, directions: dirs}
	return nil
}

// Config bounds each turn, lease, retry delay and the lifetime of evidence.
type Config struct {
	Holder         string
	PageSize       int
	MaxItems       int
	MaxRetries     uint32
	MaxDuration    time.Duration
	LeaseDuration  time.Duration
	RetryBase      time.Duration
	RetryMax       time.Duration
	MaxCoverageAge time.Duration
	Interval       time.Duration
}

// DefaultConfig contains bounded, non-user-configurable scheduler defaults.
func DefaultConfig(holder string) Config {
	return Config{
		Holder:         holder,
		PageSize:       64,
		MaxItems:       128,
		MaxRetries:     8,
		MaxDuration:    10 * time.Second,
		LeaseDuration:  10 * time.Second,
		RetryBase:      time.Second,
		RetryMax:       time.Minute,
		MaxCoverageAge: 5 * time.Minute,
		Interval:       2 * time.Second,
	}
}

// Engine schedules registered families against a caller-provided durable store.
type Engine struct {
	store CheckpointStore
	cfg   Config
	names []string
	items map[string]registeredAdapter

	mu        sync.Mutex
	stateMu   sync.RWMutex
	next      int
	laneNext  map[string]int
	failures  map[string]error
	feedFails map[string]error
	validated map[string]CoverageToken
}

func NewEngine(store CheckpointStore, registry *Registry, cfg Config) (*Engine, error) {
	if store == nil || registry == nil || !validName(cfg.Holder) ||
		cfg.PageSize <= 0 || cfg.PageSize > maxPageSize || cfg.MaxItems <= 0 || cfg.MaxItems > 65536 ||
		cfg.MaxDuration <= 0 || cfg.LeaseDuration <= 0 || cfg.MaxRetries == 0 || cfg.RetryBase <= 0 ||
		cfg.RetryMax < cfg.RetryBase || cfg.MaxCoverageAge <= 0 || cfg.Interval <= 0 {
		return nil, errors.New("repair: invalid engine configuration")
	}
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	if len(registry.adapters) == 0 {
		return nil, errors.New("repair: empty registry")
	}
	e := &Engine{store: store, cfg: cfg, items: make(map[string]registeredAdapter),
		laneNext: make(map[string]int), failures: make(map[string]error),
		feedFails: make(map[string]error), validated: make(map[string]CoverageToken)}
	for name, item := range registry.adapters {
		e.names = append(e.names, name)
		e.items[name] = item
	}
	sort.Strings(e.names)
	return e, nil
}

// Status describes the durable evidence for a family, not merely scan progress.
type Status struct {
	Ready         bool
	Checkpoint    Checkpoint
	Reason        string
	Backlog       int
	RetryCount    uint64
	ConflictCount uint64
	CoverageAge   time.Duration
	ProgressAge   time.Duration
	cause         error
}

func (e *Engine) Status(ctx context.Context, family string) (Status, error) {
	return e.status(ctx, family)
}

func (e *Engine) status(ctx context.Context, family string) (Status, error) {
	a, ok := e.items[family]
	if !ok {
		return Status{}, fmt.Errorf("repair: unknown family %q", family)
	}
	if err := ctx.Err(); err != nil {
		return Status{Reason: err.Error()}, err
	}
	cp, err := e.store.Load(ctx, family)
	if errors.Is(err, ErrCheckpointNotFound) {
		return Status{Reason: "no checkpoint"}, nil
	}
	if err != nil {
		return Status{Reason: err.Error()}, err
	}
	s := Status{Checkpoint: cloneCheckpoint(cp)}
	for _, lane := range cp.Lanes {
		s.Backlog += len(lane.Pending)
		s.RetryCount += uint64(lane.ConsecutiveRetries)
		s.ConflictCount += lane.ConflictCount
	}
	for _, source := range cp.Sources {
		s.Backlog += len(source.Pending)
	}
	if !cp.Coverage.VerifiedAt.IsZero() {
		s.CoverageAge = time.Since(cp.Coverage.VerifiedAt)
	}
	if !cp.UpdatedAt.IsZero() {
		s.ProgressAge = time.Since(cp.UpdatedAt)
	}
	feedErr := e.store.CheckFeedLiveness(ctx, family)
	e.stateMu.RLock()
	feedFailure, failure, validated := e.feedFails[family], e.failures[family], e.validated[family]
	e.stateMu.RUnlock()
	switch {
	case feedFailure != nil:
		s.Reason = feedFailure.Error()
	case failure != nil:
		s.Reason = failure.Error()
	case feedErr != nil:
		s.Reason = feedErr.Error()
		s.cause = feedErr
	case cp.Coverage.InvalidReason != "":
		s.Reason = cp.Coverage.InvalidReason
	case !validCoverageState(cp.Coverage):
		s.Reason = "missing coverage evidence"
	case validated != checkpointCoverageToken(cp):
		s.Reason = "coverage has not been revalidated on this replica"
	case cp.Coverage.VerifiedAt.After(time.Now()) || time.Since(cp.Coverage.VerifiedAt) > e.cfg.MaxCoverageAge:
		s.Reason = "stale coverage evidence"
	case !complete(cp, a.directions):
		s.Reason = "incomplete repair progress"
	default:
		s.Ready = true
	}
	return s, nil
}

func (e *Engine) Ready(ctx context.Context) bool {
	return e.CheckReady(ctx) == nil
}

// CaptureCoverage reloads the authoritative checkpoint and validates fresh
// proof and every required lane/source. Replica-local validation is an
// additional fail-closed condition, never a substitute for durable evidence.
func (e *Engine) CaptureCoverage(ctx context.Context, family string) (CoverageToken, error) {
	status, err := e.Status(ctx, family)
	if err != nil {
		return CoverageToken{}, err
	}
	if !status.Ready || status.Checkpoint.CycleID == "" {
		if status.cause != nil {
			return CoverageToken{}, fmt.Errorf("%w: %s: %w", ErrNotReady, family, status.cause)
		}
		return CoverageToken{}, fmt.Errorf("%w: %s: %s", ErrNotReady, family, status.Reason)
	}
	return checkpointCoverageToken(status.Checkpoint), nil
}

func checkpointCoverageToken(cp Checkpoint) CoverageToken {
	return CoverageToken{
		Epoch: cp.Coverage.Epoch, CycleID: cp.CycleID, VerifiedAt: cp.Coverage.VerifiedAt,
		ProofDigest: sha256.Sum256(cp.Coverage.Proof),
	}
}

func (e *Engine) CheckCoverage(ctx context.Context, family string, token CoverageToken) error {
	current, err := e.CaptureCoverage(ctx, family)
	if err != nil {
		return err
	}
	if current != token {
		return ErrCoverageChanged
	}
	return nil
}

func (e *Engine) CheckReady(ctx context.Context) error {
	for _, name := range e.names {
		s, err := e.status(ctx, name)
		if err != nil {
			return err
		}
		if !s.Ready {
			if s.cause != nil {
				return fmt.Errorf("%w: %s: %w", ErrNotReady, name, s.cause)
			}
			return fmt.Errorf("%w: %s: %s", ErrNotReady, name, s.Reason)
		}
	}
	return nil
}

// FeedFailed fails readiness immediately when an asynchronous feed exits
// before it can durably invalidate its family.
func (e *Engine) FeedFailed(family string, err error) error {
	if _, ok := e.items[family]; !ok {
		return fmt.Errorf("repair: unknown family %q", family)
	}
	if err == nil {
		return errors.New("repair: feed failure requires an error")
	}
	reason := err.Error()
	if len(reason) > maxFieldBytes {
		reason = reason[:maxFieldBytes]
	}
	e.stateMu.Lock()
	e.feedFails[family] = errors.New(reason)
	e.stateMu.Unlock()
	return nil
}

// FeedFailurePersisted clears a process-local feed failure after the same
// family has been durably invalidated.
func (e *Engine) FeedFailurePersisted(family string) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	delete(e.feedFails, family)
}

func (e *Engine) setFailure(family string, err error) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	if err == nil {
		delete(e.failures, family)
	} else {
		e.failures[family] = err
	}
}

func (e *Engine) coverageValidation(family string) (CoverageToken, bool) {
	e.stateMu.RLock()
	defer e.stateMu.RUnlock()
	token, ok := e.validated[family]
	return token, ok
}

func (e *Engine) setCoverageValidation(family string, token CoverageToken) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	e.validated[family] = token
}

func (e *Engine) clearCoverageValidation(family string) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	delete(e.validated, family)
}

// Families returns a stable, bounded list suitable for telemetry labels.
func (e *Engine) Families() []string {
	return append([]string(nil), e.names...)
}

func lockContext(ctx context.Context, mu *sync.Mutex) bool {
	for {
		if mu.TryLock() {
			return true
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func complete(cp Checkpoint, dirs []string) bool {
	if !finished(cp, dirs) {
		return false
	}
	for _, d := range dirs {
		l := cp.Lanes[d]
		if l.ConsecutiveRetries != 0 || !l.RetryAfter.IsZero() || l.RetryExhausted {
			return false
		}
	}
	return true
}

func validCoverageState(coverage CoverageState) bool {
	return coverage.Epoch != "" && !coverage.VerifiedAt.IsZero() &&
		len(coverage.Proof) > 0 && len(coverage.Proof) <= maxProofBytes && json.Valid(coverage.Proof)
}

func finished(cp Checkpoint, dirs []string) bool {
	if len(cp.Lanes) != len(dirs) {
		return false
	}
	for _, d := range dirs {
		l, ok := cp.Lanes[d]
		if !ok || !l.Done || len(l.Pending) != 0 || l.PendingNextCursor != "" || l.PendingPageDone {
			return false
		}
	}
	for _, source := range cp.Sources {
		if source.InvalidReason != "" || len(source.Pending) != 0 ||
			source.PendingNextCursor != "" || source.Generation == "" || !source.CaughtUp {
			return false
		}
	}
	return true
}

func cloneCheckpoint(cp Checkpoint) Checkpoint {
	cp.Coverage.Proof = append(json.RawMessage(nil), cp.Coverage.Proof...)
	lanes := make(map[string]LaneProgress, len(cp.Lanes))
	for name, lane := range cp.Lanes {
		lane.Pending = cloneCandidates(lane.Pending)
		lanes[name] = lane
	}
	cp.Lanes = lanes
	sources := make(map[string]SourceProgress, len(cp.Sources))
	for name, source := range cp.Sources {
		source.Pending = cloneCandidates(source.Pending)
		sources[name] = source
	}
	cp.Sources = sources
	return cp
}

func cloneCandidates(in []Candidate) []Candidate {
	out := make([]Candidate, len(in))
	for i, c := range in {
		out[i] = Candidate{Key: c.Key, Payload: append(json.RawMessage(nil), c.Payload...)}
	}
	return out
}

// Invalidate uses an independent CAS so a stale scheduler cannot restore
// evidence or overwrite feed changes. Pending pages remain durable.
func (e *Engine) Invalidate(ctx context.Context, family, reason string) error {
	if !lockContext(ctx, &e.mu) {
		return ctx.Err()
	}
	defer e.mu.Unlock()
	if _, ok := e.items[family]; !ok || strings.TrimSpace(reason) == "" || len(reason) > maxFieldBytes {
		return errors.New("repair: invalid invalidation")
	}
	e.clearCoverageValidation(family)
	for attempt := 0; attempt < 4; attempt++ {
		cp, err := e.store.Load(ctx, family)
		if errors.Is(err, ErrCheckpointNotFound) {
			cp = Checkpoint{}
		} else if err != nil {
			e.setFailure(family, err)
			return err
		}
		cp = cloneCheckpoint(cp)
		cp.Coverage = CoverageState{InvalidReason: reason}
		for name, lane := range cp.Lanes {
			resetLane(&lane)
			cp.Lanes[name] = lane
		}
		for name, source := range cp.Sources {
			source.CaughtUp = false
			cp.Sources[name] = source
		}
		cp.CycleID = fmt.Sprintf("%s-%d", reason, time.Now().UnixNano())
		cp.UpdatedAt = time.Now()
		if _, err = e.store.CompareAndSwap(ctx, family, cp.Version, cp); err == nil {
			e.setFailure(family, nil)
			e.clearCoverageValidation(family)
			return nil
		} else if !errors.Is(err, ErrCheckpointConflict) {
			e.setFailure(family, err)
			return err
		}
	}
	e.setFailure(family, ErrCheckpointConflict)
	return ErrCheckpointConflict
}

// RunOnce performs at most MaxItems discovery, reconciliation or verification
// operations. Each operation gets its own fenced lease and durable checkpoint.
func (e *Engine) RunOnce(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, e.cfg.MaxDuration)
	defer cancel()
	if !lockContext(ctx, &e.mu) {
		return ctx.Err()
	}
	defer e.mu.Unlock()
	var errs []error
	idle := 0
	for operations := 0; operations < e.cfg.MaxItems && idle < len(e.names); {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		name := e.names[e.next]
		e.next = (e.next + 1) % len(e.names)
		used, err := e.step(ctx, name)
		if err == nil && ctx.Err() != nil {
			err = ctx.Err()
		}
		if err != nil {
			e.setFailure(name, err)
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		} else {
			e.setFailure(name, nil)
		}
		if used {
			operations++
			idle = 0
		} else {
			idle++
		}
	}
	return errors.Join(errs...)
}

// Run executes bounded turns until the context is cancelled.
func (e *Engine) Run(ctx context.Context, reportError func(error)) error {
	ticker := time.NewTicker(e.cfg.Interval)
	defer ticker.Stop()
	for {
		if err := e.RunOnce(ctx); err != nil && ctx.Err() == nil && reportError != nil {
			reportError(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (e *Engine) step(ctx context.Context, name string) (used bool, result error) {
	now := time.Now()
	item := e.items[name]
	if token, validated := e.coverageValidation(name); validated {
		current, err := e.store.Load(ctx, name)
		if err != nil && !errors.Is(err, ErrCheckpointNotFound) {
			return false, err
		}
		if err == nil && token == checkpointCoverageToken(current) &&
			complete(current, item.directions) && current.Coverage.InvalidReason == "" &&
			validCoverageState(current.Coverage) && !current.Coverage.VerifiedAt.After(now) &&
			now.Sub(current.Coverage.VerifiedAt) <= e.cfg.MaxCoverageAge {
			return false, nil
		}
		e.clearCoverageValidation(name)
	}
	lease, ok, err := e.store.Acquire(ctx, name, e.cfg.Holder, now, e.cfg.LeaseDuration)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	defer func() {
		if err := e.store.Release(ctx, lease); err != nil {
			result = errors.Join(result, err)
		}
	}()
	cp, err := e.store.Load(ctx, name)
	if errors.Is(err, ErrCheckpointNotFound) {
		cp = Checkpoint{}
	} else if err != nil {
		return false, err
	}
	cp = cloneCheckpoint(cp)
	cycleWasMissing := cp.CycleID == ""
	if cp.CycleID == "" {
		cp.CycleID = fmt.Sprintf("%d-%d", now.UnixNano(), lease.Fence)
	}
	for _, d := range item.directions {
		if _, ok := cp.Lanes[d]; !ok {
			cp.Lanes[d] = LaneProgress{}
		}
	}
	if len(cp.Lanes) != len(item.directions) {
		return false, errors.New("repair: checkpoint has unknown directions")
	}
	save := func() error {
		cp.UpdatedAt = time.Now()
		next, err := e.store.Save(ctx, lease, cp.Version, cp)
		if err == nil {
			cp = cloneCheckpoint(next)
		}
		return err
	}
	if finished(cp, item.directions) {
		for _, dir := range item.directions {
			if cp.Lanes[dir].RetryExhausted {
				return false, nil
			}
			if cp.Lanes[dir].RetryAfter.After(now) {
				return false, nil
			}
		}
		if cp.Coverage.InvalidReason == "" &&
			(cp.Coverage.Epoch != "" && (!validCoverageState(cp.Coverage) ||
				now.Sub(cp.Coverage.VerifiedAt) > e.cfg.MaxCoverageAge)) {
			for dir, lane := range cp.Lanes {
				resetLane(&lane)
				cp.Lanes[dir] = lane
			}
			cp.Coverage = CoverageState{InvalidReason: "coverage expired; full verification required"}
			cp.CycleID = fmt.Sprintf("%d-%d", now.UnixNano(), cp.Version+1)
			return true, save()
		}
		validated, _ := e.coverageValidation(name)
		if complete(cp, item.directions) && validated == checkpointCoverageToken(cp) && cp.Coverage.InvalidReason == "" &&
			validCoverageState(cp.Coverage) && !cp.Coverage.VerifiedAt.After(now) &&
			now.Sub(cp.Coverage.VerifiedAt) <= e.cfg.MaxCoverageAge {
			return false, nil
		}
		used = true
		renewed, opCtx, cancel, err := e.adapterContext(ctx, lease)
		if err != nil {
			return true, err
		}
		lease = renewed
		evidence, err := item.adapter.VerifyCoverage(opCtx, cloneCheckpoint(cp).Lanes)
		cancel()
		if err == nil {
			err = validateEvidence(evidence, item.directions, time.Now(), e.cfg.MaxCoverageAge)
		}
		if err == nil && cp.Coverage.Epoch != "" && evidence.Epoch != cp.Coverage.Epoch {
			err = ErrCoverageChanged
		}
		if errors.Is(err, ErrCoverageChanged) {
			for dir, lane := range cp.Lanes {
				resetLane(&lane)
				cp.Lanes[dir] = lane
			}
			cp.Coverage = CoverageState{InvalidReason: "authority generation changed; full verification required"}
			cp.CycleID = fmt.Sprintf("%d-%d", time.Now().UnixNano(), cp.Version+1)
			e.clearCoverageValidation(name)
			if saveErr := save(); saveErr != nil {
				return true, saveErr
			}
			return true, nil
		}
		if err != nil {
			reason := err.Error()
			if len(reason) > maxFieldBytes {
				reason = reason[:maxFieldBytes]
			}
			cp.Coverage = CoverageState{InvalidReason: reason}
			e.clearCoverageValidation(name)
			lane := cp.Lanes[item.directions[0]]
			e.retry(&lane, time.Now())
			cp.Lanes[item.directions[0]] = lane
			return true, errors.Join(err, save())
		}
		if !cycleWasMissing && cp.Coverage.InvalidReason == "" &&
			validCoverageState(cp.Coverage) && complete(cp, item.directions) &&
			cp.Coverage.Epoch == evidence.Epoch && !cp.Coverage.VerifiedAt.After(time.Now()) &&
			time.Since(cp.Coverage.VerifiedAt) <= e.cfg.MaxCoverageAge {
			// Live verification on another replica does not extend the
			// shared proof's lifetime or replace its token. Recheck durable
			// state so concurrent invalidation cannot become local readiness.
			current, err := e.store.Load(ctx, name)
			if err != nil {
				e.clearCoverageValidation(name)
				return true, err
			}
			if checkpointCoverageToken(current) != checkpointCoverageToken(cp) ||
				current.Coverage.InvalidReason != "" || !complete(current, item.directions) ||
				time.Since(current.Coverage.VerifiedAt) > e.cfg.MaxCoverageAge {
				e.clearCoverageValidation(name)
				return true, ErrCheckpointConflict
			}
			if err := ctx.Err(); err != nil {
				e.clearCoverageValidation(name)
				return true, err
			}
			e.setCoverageValidation(name, checkpointCoverageToken(current))
			return true, nil
		}
		for _, dir := range item.directions {
			lane := cp.Lanes[dir]
			lane.ConsecutiveRetries, lane.RetryAfter = 0, time.Time{}
			cp.Lanes[dir] = lane
		}
		cp.Coverage = CoverageState{Epoch: evidence.Epoch, VerifiedAt: evidence.VerifiedAt,
			Proof: append(json.RawMessage(nil), evidence.Proof...)}
		if err := save(); err != nil {
			e.clearCoverageValidation(name)
			return true, err
		}
		e.setCoverageValidation(name, checkpointCoverageToken(cp))
		return true, nil
	}
	first := e.laneNext[name]
	for i := 0; i < len(item.directions); i++ {
		index := (first + i) % len(item.directions)
		dir := item.directions[index]
		lane := cp.Lanes[dir]
		if lane.Done || lane.RetryExhausted || lane.RetryAfter.After(now) {
			continue
		}
		e.laneNext[name] = (index + 1) % len(item.directions)
		cp.Coverage = CoverageState{InvalidReason: "repair in progress"}
		if lane.ResetAfterPending && len(lane.Pending) == 0 {
			lane.Cursor = ""
			lane.PendingNextCursor = ""
			lane.PendingPageDone = false
			lane.ResetAfterPending = false
			lane.Done = false
			cp.Lanes[dir] = lane
			return true, save()
		}
		if len(lane.Pending) == 0 && (lane.PendingNextCursor != "" || lane.PendingPageDone) {
			lane.Cursor, lane.Done = lane.PendingNextCursor, lane.PendingPageDone
			lane.PendingNextCursor, lane.PendingPageDone = "", false
			lane.ConsecutiveRetries, lane.RetryAfter = 0, time.Time{}
			cp.Lanes[dir] = lane
			return true, save()
		}
		if len(lane.Pending) == 0 {
			if hasPendingLane(cp.Lanes) || hasPendingSource(cp.Sources) {
				continue
			}
			used = true
			renewed, opCtx, cancel, err := e.adapterContext(ctx, lease)
			if err != nil {
				return true, err
			}
			lease = renewed
			page, err := item.adapter.Discover(opCtx, dir, lane.Cursor, e.cfg.PageSize)
			cancel()
			if err == nil {
				err = validatePage(page, lane.Cursor, e.cfg.PageSize)
			}
			if err != nil {
				e.retry(&lane, time.Now())
				cp.Lanes[dir] = lane
				return true, errors.Join(err, save())
			}
			lane.Pending = cloneCandidates(page.Candidates)
			lane.PendingNextCursor, lane.PendingPageDone = page.NextCursor, page.Done
			lane.ConsecutiveRetries, lane.RetryAfter = 0, time.Time{}
			if len(page.Candidates) == 0 {
				// An empty page has no effects to acknowledge. Commit its
				// continuation atomically rather than writing a pending page.
				lane.Cursor, lane.Done = page.NextCursor, page.Done
				lane.PendingNextCursor, lane.PendingPageDone = "", false
			}
			cp.Lanes[dir] = lane
			return true, save()
		}
		used = true
		renewed, opCtx, cancel, err := e.adapterContext(ctx, lease)
		if err != nil {
			return true, err
		}
		lease = renewed
		outcome, err := item.adapter.Reconcile(opCtx, lane.Pending[0])
		cancel()
		if err == nil && outcome != OutcomeApplied && outcome != OutcomeUnchanged &&
			outcome != OutcomeConflict && outcome != OutcomePending {
			err = errors.New("repair: invalid reconciliation outcome")
		}
		if err != nil || outcome == OutcomeConflict {
			if outcome == OutcomeConflict && err == nil {
				lane.ConflictCount++
				err = errors.New("repair: reconciliation conflict")
			}
			e.retry(&lane, time.Now())
			cp.Lanes[dir] = lane
			return true, errors.Join(err, save())
		}
		if outcome == OutcomePending {
			lane.ConsecutiveRetries, lane.RetryAfter = 0, time.Time{}
			cp.Lanes[dir] = lane
			return true, save()
		}
		lane.Pending = lane.Pending[1:]
		lane.ConsecutiveRetries, lane.RetryAfter = 0, time.Time{}
		cp.Lanes[dir] = lane
		return true, save()
	}
	return false, nil
}

func resetLane(lane *LaneProgress) {
	lane.Done = false
	lane.ConsecutiveRetries = 0
	lane.RetryAfter = time.Time{}
	lane.RetryExhausted = false
	if len(lane.Pending) > 0 {
		lane.ResetAfterPending = true
		lane.PendingNextCursor = ""
		lane.PendingPageDone = false
		return
	}
	lane.Cursor = ""
	lane.PendingNextCursor = ""
	lane.PendingPageDone = false
	lane.ResetAfterPending = false
}

func (e *Engine) adapterContext(ctx context.Context, lease Lease) (Lease, context.Context, context.CancelFunc, error) {
	if time.Until(lease.ExpiresAt) >= e.cfg.LeaseDuration/2 {
		opCtx, cancel := context.WithDeadline(ctx, lease.ExpiresAt)
		if err := opCtx.Err(); err != nil {
			cancel()
			return Lease{}, nil, nil, err
		}
		return lease, opCtx, cancel, nil
	}
	renewed, ok, err := e.store.Renew(ctx, lease, time.Now(), e.cfg.LeaseDuration)
	if err != nil {
		return Lease{}, nil, nil, err
	}
	if !ok {
		return Lease{}, nil, nil, ErrLeaseLost
	}
	opCtx, cancel := context.WithDeadline(ctx, renewed.ExpiresAt)
	if err := opCtx.Err(); err != nil {
		cancel()
		return Lease{}, nil, nil, err
	}
	return renewed, opCtx, cancel, nil
}

func (e *Engine) retry(lane *LaneProgress, now time.Time) {
	if lane.ConsecutiveRetries >= e.cfg.MaxRetries {
		lane.RetryExhausted = true
		lane.RetryAfter = time.Time{}
		return
	}
	lane.ConsecutiveRetries++
	delay := e.cfg.RetryBase
	for i := uint32(1); i < lane.ConsecutiveRetries && delay < e.cfg.RetryMax; i++ {
		if delay > e.cfg.RetryMax/2 {
			delay = e.cfg.RetryMax
			break
		}
		delay *= 2
	}
	lane.RetryAfter = now.Add(delay)
}

func validatePage(page Page, cursor string, limit int) error {
	if len(page.Candidates) > limit || len(page.NextCursor) > maxFieldBytes ||
		(!page.Done && (page.NextCursor == "" || page.NextCursor == cursor)) {
		return errors.New("repair: invalid discovery page")
	}
	seen := make(map[string]bool, len(page.Candidates))
	pendingBytes := 0
	for _, c := range page.Candidates {
		if c.Key == "" || len(c.Key) > maxFieldBytes || seen[c.Key] ||
			len(c.Payload) == 0 || len(c.Payload) > maxPayload || !json.Valid(c.Payload) {
			return errors.New("repair: invalid candidate")
		}
		seen[c.Key] = true
		pendingBytes += len(c.Key) + len(c.Payload)
		if pendingBytes > maxPendingBytes {
			return errors.New("repair: discovery page exceeds durable pending-work limit")
		}
	}
	return nil
}

func hasPendingLane(lanes map[string]LaneProgress) bool {
	for _, lane := range lanes {
		if len(lane.Pending) > 0 {
			return true
		}
	}
	return false
}

func hasPendingSource(sources map[string]SourceProgress) bool {
	for _, source := range sources {
		if len(source.Pending) > 0 || source.PendingNextCursor != "" ||
			source.InvalidReason != "" || source.Generation == "" || !source.CaughtUp {
			return true
		}
	}
	return false
}

func validateEvidence(ev CoverageEvidence, dirs []string, now time.Time, maxAge time.Duration) error {
	if strings.TrimSpace(ev.Epoch) == "" || len(ev.Epoch) > maxFieldBytes ||
		ev.VerifiedAt.IsZero() || ev.VerifiedAt.After(now) || now.Sub(ev.VerifiedAt) > maxAge ||
		len(ev.Directions) != len(dirs) || len(ev.Proof) == 0 ||
		len(ev.Proof) > maxProofBytes || !json.Valid(ev.Proof) {
		return errors.New("repair: invalid coverage evidence")
	}
	got := append([]string(nil), ev.Directions...)
	sort.Strings(got)
	for i := range dirs {
		if got[i] != dirs[i] {
			return errors.New("repair: incomplete coverage evidence")
		}
	}
	return nil
}
