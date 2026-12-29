// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package manager

import (
	"context"
	"time"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
)

// WorkItemKey is the identity of a reconciliation work item.
// It is the only thing the queue and reconcilers exchange — no event payload.
type WorkItemKey = types.WorkItemKey

// ReconcileResult is the sealed return type of Reconciler.Reconcile.
type ReconcileResult = types.ReconcileResult

// Reconciler is implemented by controller authors.
// It receives only a WorkItemKey; it MUST read current resource state from the
// informer cache at dispatch time (level-triggered).
type Reconciler = types.Reconciler

// syncChecker is satisfied by any cache that reports whether its initial list
// has completed. Used to gate dispatch until the cache is warm.
type syncChecker interface {
	HasSynced() bool
	SyncedCh() <-chan struct{}
}

type recoveryChecker interface {
	WaitForRecovery(context.Context) error
	AcquireDispatch(context.Context) (func(), error)
	RecoveryState() cache.RecoveryState
}

// ReconcilerRegistration configures a controller for one resource kind.
type ReconcilerRegistration struct {
	Kind       string
	Reconciler Reconciler

	// Cache gates dispatch until HasSynced() returns true (FR-013).
	Cache          syncChecker
	Disk           *checkpoint.DiskStore
	RelatedEnqueue func(context.Context, WorkItemKey) error
	ResyncInterval time.Duration
	// RequeueQuarantinedOnResync opts a kind into bounded poison-page replay
	// whenever its existing periodic wildcard resync runs.
	RequeueQuarantinedOnResync bool

	// OnSuccess is called after a work item reconciles successfully. A
	// list-watch runner can use it to remove completed work from its durable
	// replay set before the next checkpoint is written.
	OnSuccess func(WorkItemKey)

	MaxAttempts     int
	InitialInterval time.Duration
	MaxInterval     time.Duration
	Multiplier      float64
	StallThreshold  time.Duration
	WorkerCount     int
}
