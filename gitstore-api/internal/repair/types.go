// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Package repair provides a bounded, durable scheduler for automatic repair
// adapters. Adapters remain responsible for authority-specific conditional
// reads and writes; the scheduler only persists their work and progress.
package repair

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrCheckpointNotFound   = errors.New("repair: checkpoint not found")
	ErrLeaseLost            = errors.New("repair: lease lost")
	ErrCheckpointConflict   = errors.New("repair: checkpoint version conflict")
	ErrCoverageChanged      = errors.New("repair: authority generation changed")
	ErrNotReady             = errors.New("repair: coverage is incomplete")
	ErrFeedLivenessUnproven = errors.New("repair: private feed liveness cannot be proven")
)

// Candidate is an opaque, durable unit of adapter work. Payload must contain
// enough source identity to recheck authority and its current version/fence
// when Reconcile runs; the engine never treats it as mutation authorization.
type Candidate struct {
	Key     string          `json:"key"`
	Payload json.RawMessage `json:"payload"`
}

// Page is one bounded discovery result. NextCursor is not committed until all
// returned candidates have been durably reconciled.
type Page struct {
	Candidates []Candidate
	NextCursor string
	Done       bool
}

// Outcome is the result of an adapter's guarded, idempotent reconciliation.
type Outcome uint8

const (
	OutcomeApplied Outcome = iota + 1
	OutcomeUnchanged
	OutcomeConflict
	// OutcomePending means one bounded idempotent turn made durable progress,
	// but more adapter-owned reconciliation turns are required.
	OutcomePending
)

// Adapter owns authority-specific discovery, conditional application, and
// positive coverage verification.
type Adapter interface {
	Name() string
	Directions() []string
	Discover(context.Context, string, string, int) (Page, error)
	Reconcile(context.Context, Candidate) (Outcome, error)
	VerifyCoverage(context.Context, map[string]LaneProgress) (CoverageEvidence, error)
}

// CoverageEvidence is adapter-provided evidence from a complete authoritative
// verification. Epoch must identify the authority generation or source
// watermark against which the evidence was established.
type CoverageEvidence struct {
	Epoch      string
	Directions []string
	VerifiedAt time.Time
	// Proof is a bounded durable reference to the adapter's verified source,
	// schema/build, and discovery evidence.
	Proof json.RawMessage
}

// LaneProgress persists one discovery direction. Pending is deliberately
// retained across conflicts and transient failures; a lane cannot advance
// past unresolved work.
type LaneProgress struct {
	Cursor             string
	Pending            []Candidate
	PendingNextCursor  string
	PendingPageDone    bool
	ResetAfterPending  bool
	Done               bool
	ConsecutiveRetries uint32
	RetryAfter         time.Time
	RetryExhausted     bool
	ConflictCount      uint64
}

// CoverageState is durable readiness evidence. InvalidReason is non-empty
// whenever the scheduler must fail readiness closed.
type CoverageState struct {
	Epoch         string
	VerifiedAt    time.Time
	InvalidReason string
	Proof         json.RawMessage
}

// SourceProgress is an independent private-feed checkpoint. Pending feed
// changes are durable before the feed cursor advances; source generations
// prevent a restarted stream from silently reusing stale progress.
type SourceProgress struct {
	Generation        string
	Cursor            string
	Pending           []Candidate
	PendingNextCursor string
	InvalidReason     string
	// CaughtUp is true only after the source has crossed its current
	// generation's catch-up boundary with no pending effects.
	CaughtUp bool
}

// Checkpoint is the bounded authoritative progress record for one repair
// family. Implementations must atomically CAS Version and fence every leased
// write. The adapter set and source set are bounded by this family.
type Checkpoint struct {
	Version   int64
	CycleID   string
	Lanes     map[string]LaneProgress
	Sources   map[string]SourceProgress
	Coverage  CoverageState
	UpdatedAt time.Time
}

// Lease identifies one fenced owner of a family's repair checkpoint.
type Lease struct {
	Family    string
	Holder    string
	Fence     uint64
	ExpiresAt time.Time
}

// CheckpointStore is the shared durable coordination contract. Acquire must
// atomically advance a monotonically increasing fence on takeover; Renew,
// Save, and Release must reject a stale fence. CompareAndSwap is for
// independent source-feed progress/invalidation and must conflict with stale
// scheduler snapshots.
type CheckpointStore interface {
	Acquire(context.Context, string, string, time.Time, time.Duration) (Lease, bool, error)
	Renew(context.Context, Lease, time.Time, time.Duration) (Lease, bool, error)
	Load(context.Context, string) (Checkpoint, error)
	Save(context.Context, Lease, int64, Checkpoint) (Checkpoint, error)
	CompareAndSwap(context.Context, string, int64, Checkpoint) (Checkpoint, error)
	Release(context.Context, Lease) error
	// CheckFeedLiveness must fail closed whenever an authoritative feed's
	// continuity and bounded progress cannot be proven for this family. It must
	// use durable, content-timestamped progress; a lease holder, fence or future
	// expiry never proves liveness.
	CheckFeedLiveness(context.Context, string) error
}

// FeedRunner consumes an independent authoritative change source for the
// repair family returned by Name. A runner must persist pending work/effects
// before advancing its own source cursor and call invalidate on any
// continuity or generation gap.
type FeedRunner interface {
	Name() string
	RunRepairCDC(context.Context, func(context.Context, string, string) error) error
}

// Provider exposes the production repair capabilities of a datastore without
// forcing non-repairing or development-only stores to implement them.
type Provider interface {
	RepairCheckpointStore() CheckpointStore
	RepairAdapters() []Adapter
}

// FeedProvider is optional when a datastore has an independent authoritative
// change source for repair.
type FeedProvider interface {
	RepairFeedRunners() []FeedRunner
}

// CoverageToken pins a verified durable repair cycle, not the continually
// advancing source cursors or checkpoint version.
type CoverageToken struct {
	Epoch       string
	CycleID     string
	VerifiedAt  time.Time
	ProofDigest [32]byte
}

// CoverageGuard rechecks durable coverage before and after a public discovery
// read. Local health alone must never authorize an absence result.
type CoverageGuard interface {
	CaptureCoverage(context.Context, string) (CoverageToken, error)
	CheckCoverage(context.Context, string, CoverageToken) error
}

// CoverageGuardProvider receives the app's guard for public discovery reads.
// Internal discovery and repair work must not recursively use this guard.
type CoverageGuardProvider interface {
	SetRepairCoverageGuard(CoverageGuard)
}
