// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/cenkalti/backoff/v5"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/cache"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/checkpoint"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/health"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/types"
	"go.uber.org/zap"
)

const (
	// defaultListRetryInitialInterval / MaxInterval / Multiplier configure
	// the unbounded exponential backoff used while retrying a failed List
	// call (FR-014). A List failure must never give up.
	defaultListRetryInitialInterval = 100 * time.Millisecond
	defaultListRetryMaxInterval     = 5 * time.Second
	defaultListRetryMultiplier      = 2.0

	// defaultFlushRetryInitialInterval configures the backoff used between
	// failed checkpoint Save attempts (FR-005 backpressure).
	defaultFlushRetryInitialInterval = 100 * time.Millisecond
	defaultFlushRetryMultiplier      = 2.0

	// defaultReconnectInitialInterval configures the backoff used between
	// failed/closed Watch reconnect attempts (FR-011). It escalates across
	// consecutive failures and resets once a watch stream opens and stays
	// open until closed by the caller (ctx cancellation) rather than by
	// error.
	defaultReconnectInitialInterval = 100 * time.Millisecond
	defaultReconnectMultiplier      = 2.0
)

const (
	defaultFlushIntervalEvents = 100
	defaultMaxBackoff          = 30 * time.Second
)

// Runner orchestrates the list-then-watch bootstrap and resume loop for a
// single registered kind. Exactly one Runner[T] instance runs per kind, on a
// single dedicated goroutine — this is what satisfies "at most one active
// list-or-watch loop per kind" without any additional locking.
type Runner[T any] struct {
	Kind               string
	ListWatcher        ListWatcher[T]
	Cache              *cache.Cache[T] // mutable — Runner is the sole writer (Set/Delete/MarkSynced)
	Store              checkpoint.Store
	Disk               *checkpoint.DiskStore
	DiskIndexes        func(T) []string
	DiskRelated        func(T) []types.WorkItemKey
	DiskRelatedVersion func(T) string
	// DiskProjectionVersion forces one safe relist when a persisted projection
	// contract changes, then records the version for later checkpoint resumes.
	DiskProjectionVersion string
	// PrepareDiskItem may enrich bounded indexes before a list page or watch
	// event is persisted. Errors preserve the previous projection and cursor.
	PrepareDiskItem func(context.Context, T, *checkpoint.DiskItem) error
	// BeforeDiskChange persists dependencies before publishing relists or
	// advancing accepted/version-deduplicated watch hints. Errors retry.
	BeforeDiskChange func(context.Context, *T, *T) error
	Enqueue          func(types.WorkItemKey) error
	// ReplayEnqueue receives related replay keys restored from the checkpoint.
	// It is used when this runner observes changes whose durable work belongs to
	// another controller kind.
	ReplayEnqueue func(types.WorkItemKey) error
	KeyFunc       func(T) types.WorkItemKey
	RevisionFunc  func(T) string // extracts resourceVersion from an object, for expiry-recovery diffing
	// AcceptUpdate determines whether a Modified event may replace the cached
	// object. Nil accepts every update.
	AcceptUpdate func(oldObj, newObj T) bool
	// ShouldEnqueueUpdate determines whether an accepted Modified event should
	// enqueue reconciliation. Nil enqueues every accepted update.
	ShouldEnqueueUpdate func(oldObj, newObj T) bool
	// RequeueUnchanged accepts durable watch hints that intentionally preserve
	// the public source version. Work and the new cursor commit atomically.
	RequeueUnchanged bool
	// DisableReplay prevents this runner from tracking its own keys. This is
	// useful for observer-only runners whose durable work is represented by
	// RelatedReplayKeys instead.
	DisableReplay bool
	// Durable watches validate resume asynchronously. Do not release recovered
	// work until the resumed stream's replay completion marker is consumed.
	WaitForReplayComplete bool
	// RequeueQuarantinedOnResync lets a runner's manager replay quarantined
	// durable work during its existing periodic wildcard resync.
	RequeueQuarantinedOnResync bool

	// ResyncInterval, when non-zero, periodically re-enqueues every key
	// currently in Cache regardless of whether it changed. This lets a
	// reconciler revalidate its object against external system state that
	// the watch stream itself cannot observe (e.g. a Repository's bare Git
	// storage disappearing without a spec-generation change). Zero disables
	// resync entirely (default).
	ResyncInterval time.Duration

	FlushIntervalEvents int           // events between checkpoint persists; default 100
	MaxBackoff          time.Duration // cap on reconnect backoff; default 30s

	Log *zap.Logger

	// currentRV is the in-memory watch cursor, updated on every event. It is
	// the source of truth for same-process reconnects — never the last
	// value persisted to Store, which may lag by up to
	// FlushIntervalEvents-1 events.
	currentRV string

	eventsSinceFlush  int
	replayMu          sync.Mutex
	checkpointDirty   bool
	checkpointVersion uint64
	replayKeys        map[types.WorkItemKey]struct{}
	relatedReplayKeys map[types.WorkItemKey]struct{}
}

// Run blocks until ctx is cancelled or an unrecoverable error occurs.
// Exactly one Run call MUST be active per Kind at a time (FR-012) — the
// caller is responsible for not starting a second Runner for the same kind.
func (r *Runner[T]) Run(ctx context.Context) error {
	r.applyDefaults()
	if r.Disk != nil {
		return r.runDisk(ctx)
	}
	defer r.finalFlush(ctx)
	if err := r.Cache.BeginRecovery(ctx); err != nil {
		return err
	}

	pendingDedup, err := r.bootstrapOrResume(ctx)
	if err != nil {
		return err
	}

	return r.watchLoop(ctx, pendingDedup)
}

// Lookup preserves storage errors; a recovering dependency is not "not found".
func (r *Runner[T]) Lookup(ctx context.Context, key types.WorkItemKey) (T, bool, error) {
	var value T
	if !r.Cache.HasSynced() || r.Cache.RecoveryState().Recovering {
		return value, false, checkpoint.ErrSnapshotInProgress
	}
	if r.Disk == nil {
		value, found := r.Cache.Get(key)
		return value, found, nil
	}
	item, found, _, err := r.Disk.Read(ctx, key)
	if err != nil || !found {
		return value, found, err
	}
	if err := json.Unmarshal(item.Value, &value); err != nil {
		return value, false, fmt.Errorf("decode %s projection: %w", r.Kind, err)
	}
	if r.KeyFunc(value) != key || r.RevisionFunc(value) != item.Version {
		return value, false, fmt.Errorf("%s stored projection identity mismatch", r.Kind)
	}
	return value, true, nil
}

func (r *Runner[T]) diskItem(value T) (checkpoint.DiskItem, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return checkpoint.DiskItem{}, err
	}
	item := checkpoint.DiskItem{Key: r.KeyFunc(value), Version: r.RevisionFunc(value), Value: data, ObserverOnly: r.DisableReplay}
	if r.DiskIndexes != nil {
		item.Indexes = r.DiskIndexes(value)
	}
	if r.DiskRelated != nil {
		item.Related = r.DiskRelated(value)
	}
	if r.DiskRelatedVersion != nil {
		item.RelatedVersion = r.DiskRelatedVersion(value)
	}
	return item, nil
}

func (r *Runner[T]) prepareDiskItem(ctx context.Context, value T) (checkpoint.DiskItem, error) {
	item, err := r.diskItem(value)
	if err != nil {
		return item, err
	}
	if r.PrepareDiskItem != nil {
		if err := r.PrepareDiskItem(ctx, value, &item); err != nil {
			return checkpoint.DiskItem{}, err
		}
	}
	return item, nil
}

func (r *Runner[T]) diskRetry(ctx context.Context, action func() error) error {
	b := backoff.NewExponentialBackOff()
	b.InitialInterval = defaultListRetryInitialInterval
	b.MaxInterval = r.MaxBackoff
	_, err := backoff.Retry(ctx, func() (struct{}, error) {
		return struct{}{}, action()
	}, backoff.WithMaxElapsedTime(0), backoff.WithBackOff(b),
		backoff.WithNotify(func(err error, delay time.Duration) {
			r.log().Warn("durable controller operation failed; retrying",
				zap.String("kind", r.Kind), zap.Duration("backoff", delay), zap.Error(err))
		}))
	return err
}

func (r *Runner[T]) listToDisk(ctx context.Context, lw PagedListWatcher[T]) error {
	return r.diskRetry(ctx, func() error {
		generation, err := r.Disk.BeginSnapshot(ctx)
		if err != nil {
			return err
		}
		progress := &listProgress{observe: r.Cache.ObserveListProgress}
		listCtx := context.WithValue(ctx, listProgressKey{}, progress)
		cursor, err := lw.ListPages(listCtx, func(items []T) error {
			var page []checkpoint.DiskItem
			size := 0
			flush := func() error {
				if len(page) == 0 {
					return nil
				}
				if err := r.Disk.PutSnapshotPage(ctx, generation, page); err != nil {
					return err
				}
				clear(page)
				page, size = page[:0], 0
				return nil
			}
			for _, value := range items {
				item, err := r.prepareDiskItem(ctx, value)
				if err != nil {
					return err
				}
				encoded, err := json.Marshal(item)
				if err != nil {
					return err
				}
				if len(page) == checkpoint.DiskPageItems || size+len(encoded) > checkpoint.DiskPageBytes/4 {
					if err := flush(); err != nil {
						return err
					}
				}
				page = append(page, item)
				size += len(encoded)
			}
			return flush()
		})
		if err != nil {
			return err
		}
		if r.BeforeDiskChange != nil {
			if err := r.Disk.VisitSnapshotChanges(ctx, generation, r.beforeSnapshotChange); err != nil {
				return err
			}
		}
		if err := r.Disk.FinishSnapshot(ctx, generation, cursor, func(pages int64) {
			r.Cache.ObserveListProgress(progress.pages+pages, progress.rows)
		}); err != nil {
			return err
		}
		r.currentRV = cursor
		r.Cache.MarkSynced()
		return nil
	})
}

func (r *Runner[T]) beforeSnapshotChange(ctx context.Context, previous, current *checkpoint.DiskItem) error {
	decode := func(item *checkpoint.DiskItem) (*T, error) {
		if item == nil {
			return nil, nil
		}
		var value T
		if err := json.Unmarshal(item.Value, &value); err != nil {
			return nil, fmt.Errorf("decode %s snapshot projection: %w", r.Kind, err)
		}
		if r.KeyFunc(value) != item.Key || r.RevisionFunc(value) != item.Version {
			return nil, fmt.Errorf("%s snapshot projection identity mismatch", r.Kind)
		}
		return &value, nil
	}
	prior, err := decode(previous)
	if err != nil {
		return err
	}
	next, err := decode(current)
	if err != nil {
		return err
	}
	return r.BeforeDiskChange(ctx, prior, next)
}

func (r *Runner[T]) applyDiskEvent(ctx context.Context, event WatchEvent[T]) error {
	if event.Type.cursorOnly() {
		return r.Disk.AdvanceCursor(ctx, event.ResourceVersion)
	}
	if event.Type != Added && event.Type != Modified && event.Type != Deleted {
		return fmt.Errorf("unknown %s watch event type %d", r.Kind, event.Type)
	}
	if event.Type == Deleted {
		if r.BeforeDiskChange != nil {
			previous := event.Object
			prior, exists, _, err := r.Disk.Read(ctx, r.KeyFunc(event.Object))
			if err != nil {
				return err
			}
			if exists {
				if err := json.Unmarshal(prior.Value, &previous); err != nil {
					return fmt.Errorf("decode prior %s projection: %w", r.Kind, err)
				}
			}
			if err := r.BeforeDiskChange(ctx, &previous, nil); err != nil {
				return err
			}
		}
		return r.Disk.Apply(ctx, checkpoint.DiskItem{Key: r.KeyFunc(event.Object), ObserverOnly: r.DisableReplay}, true, !r.DisableReplay, event.ResourceVersion)
	}
	item, err := r.prepareDiskItem(ctx, event.Object)
	if err != nil {
		return err
	}
	prior, exists, _, err := r.Disk.Read(ctx, item.Key)
	if err != nil {
		return err
	}
	enqueue := true
	var previous *T
	if exists {
		var old T
		if err := json.Unmarshal(prior.Value, &old); err != nil {
			return fmt.Errorf("decode prior %s projection: %w", r.Kind, err)
		}
		if prior.Version == item.Version {
			if r.BeforeDiskChange != nil {
				if err := r.BeforeDiskChange(ctx, &old, &event.Object); err != nil {
					return err
				}
			}
			if r.RequeueUnchanged {
				return r.Disk.Apply(ctx, item, false, !r.DisableReplay, event.ResourceVersion)
			}
			return r.Disk.AdvanceCursor(ctx, event.ResourceVersion)
		}
		if r.AcceptUpdate != nil && !r.AcceptUpdate(old, event.Object) {
			return r.Disk.AdvanceCursor(ctx, event.ResourceVersion)
		}
		if r.ShouldEnqueueUpdate != nil {
			enqueue = r.ShouldEnqueueUpdate(old, event.Object)
		}
		previous = &old
	}
	if r.BeforeDiskChange != nil {
		if err := r.BeforeDiskChange(ctx, previous, &event.Object); err != nil {
			return err
		}
	}
	return r.Disk.Apply(ctx, item, false, enqueue, event.ResourceVersion)
}

func (r *Runner[T]) collectDiskGarbage(ctx context.Context) error {
	progress := r.Cache.RecoveryState()
	return r.diskRetry(ctx, func() error {
		return r.Disk.CollectGarbage(ctx, func(pages int64) {
			r.Cache.ObserveListProgress(progress.Pages+pages, progress.Rows)
		})
	})
}

func (r *Runner[T]) runDisk(ctx context.Context) error {
	lw, ok := r.ListWatcher.(PagedListWatcher[T])
	if !ok {
		return fmt.Errorf("%s disk runner requires streaming listing", r.Kind)
	}
	if err := r.Cache.BeginRecovery(ctx); err != nil {
		return err
	}
	active, cursor, err := r.Disk.Active(ctx)
	if err != nil {
		return err
	}
	needsSnapshot := active == 0
	if r.DiskProjectionVersion != "" {
		version, err := r.Disk.ReadHint(ctx, "list-projection-version")
		if err != nil {
			return err
		}
		needsSnapshot = needsSnapshot || string(version) != r.DiskProjectionVersion
	}
	if needsSnapshot {
		if err := r.listToDisk(ctx, lw); err != nil {
			return err
		}
		if r.DiskProjectionVersion != "" {
			if err := r.Disk.WriteHint(ctx, "list-projection-version", []byte(r.DiskProjectionVersion)); err != nil {
				return err
			}
		}
	} else {
		if err := r.Disk.DiscardStaging(ctx); err != nil {
			return err
		}
		r.currentRV = cursor
		r.Cache.MarkSynced()
	}
	reconnect := backoff.NewExponentialBackOff()
	if err := r.collectDiskGarbage(ctx); err != nil {
		return err
	}
	reconnect.InitialInterval = defaultReconnectInitialInterval
	reconnect.MaxInterval = r.MaxBackoff
	reconnect.Reset()
	for ctx.Err() == nil {
		watcher, err := lw.Watch(ctx, r.currentRV)
		if err == nil {
			if !r.WaitForReplayComplete {
				r.Cache.EndRecovery()
			}
			opened := time.Now()
			err = r.consumeDiskWatch(ctx, watcher, reconnect.Reset)
			if time.Since(opened) >= time.Second {
				reconnect.Reset()
			}
			watcher.Stop()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrWatchExpired) {
			if err := r.Cache.BeginRecovery(ctx); err != nil {
				return err
			}
			if err := r.listToDisk(ctx, lw); err != nil {
				return err
			}
			if err := r.collectDiskGarbage(ctx); err != nil {
				return err
			}
			reconnect.Reset()
			continue
		}
		delay := reconnect.NextBackOff()
		r.log().Warn("durable watch disconnected; reconnecting", zap.String("kind", r.Kind),
			zap.Duration("backoff", delay), zap.Error(err))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func (r *Runner[T]) consumeDiskWatch(ctx context.Context, watcher Watcher[T], onProgress func()) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-watcher.Events():
			if !ok {
				return watcher.Err()
			}
			if err := r.diskRetry(ctx, func() error {
				if err := r.applyDiskEvent(ctx, event); err != nil {
					return errors.Join(err, r.Cache.BeginRecovery(ctx))
				}
				return nil
			}); err != nil {
				return err
			}
			r.currentRV = event.ResourceVersion
			onProgress()
			if !r.WaitForReplayComplete || event.Type == ReplayComplete {
				r.Cache.EndRecovery()
			}
		}
	}
}

func (r *Runner[T]) applyDefaults() {
	if r.FlushIntervalEvents <= 0 {
		r.FlushIntervalEvents = defaultFlushIntervalEvents
	}
	if r.MaxBackoff <= 0 {
		r.MaxBackoff = defaultMaxBackoff
	}
}

// bootstrapOrResume decides between the resume path (valid checkpoint) and
// the bootstrap path (missing/corrupt/unreadable checkpoint — FR-007,
// FR-008), returning the transition-dedup set for keys already known as of
// the bootstrap list (empty on resume, since no list occurs).
func (r *Runner[T]) bootstrapOrResume(ctx context.Context) (map[types.WorkItemKey]string, error) {
	if rec, err := r.Store.Load(ctx, r.Kind); err == nil {
		if err := r.restoreCheckpoint(rec); err == nil {
			return map[types.WorkItemKey]string{}, nil
		}
	}

	listResp, err := r.retryList(ctx)
	if err != nil {
		return nil, err
	}

	pendingDedup := r.applyListSnapshot(listResp)
	if err := r.flushWithBackoff(ctx); err != nil {
		return nil, err
	}
	r.Cache.MarkSynced()
	for key := range pendingDedup {
		r.enqueue(key)
	}
	return pendingDedup, nil
}

func (r *Runner[T]) restoreCheckpoint(rec checkpoint.Record) error {
	var items []T
	if err := json.Unmarshal(rec.Snapshot, &items); err != nil {
		return fmt.Errorf("restore checkpoint snapshot: %w", err)
	}
	for _, key := range rec.ReplayKeys {
		if key.Kind != r.Kind {
			return fmt.Errorf("restore checkpoint: replay key kind %q does not match %q", key.Kind, r.Kind)
		}
	}

	replayKeys := make(map[types.WorkItemKey]struct{}, len(rec.ReplayKeys))
	relatedReplayKeys := make(map[types.WorkItemKey]struct{}, len(rec.RelatedReplayKeys))
	r.replayMu.Lock()
	r.replayKeys = replayKeys
	r.relatedReplayKeys = relatedReplayKeys
	r.replayMu.Unlock()
	for _, item := range items {
		r.Cache.Set(r.KeyFunc(item), item)
	}
	for _, key := range rec.ReplayKeys {
		replayKeys[key] = struct{}{}
	}
	for _, key := range rec.RelatedReplayKeys {
		relatedReplayKeys[key] = struct{}{}
	}
	r.currentRV = rec.ResourceVersion
	r.Cache.MarkSynced()
	for _, key := range rec.ReplayKeys {
		r.enqueue(key)
	}
	for _, key := range rec.RelatedReplayKeys {
		r.enqueueRelated(key)
	}
	return nil
}

// applyListSnapshot populates the cache from a ListResponse and returns the
// transition-dedup set: per key, the object revision observed at list time.
// It is consulted exactly once per key — on the first watch event for that
// key — to suppress a duplicate enqueue when the event describes the same
// state already captured by the list snapshot (SC-008). ResourceVersion is
// opaque and compared only for equality, never ordered (per spec
// Assumptions).
func (r *Runner[T]) applyListSnapshot(listResp ListResponse[T]) map[types.WorkItemKey]string {
	pendingDedup := make(map[types.WorkItemKey]string, len(listResp.Items))
	replayKeys := make(map[types.WorkItemKey]struct{}, len(listResp.Items))
	for _, item := range listResp.Items {
		key := r.KeyFunc(item)
		r.Cache.Set(key, item)
		pendingDedup[key] = r.RevisionFunc(item)
		if !r.DisableReplay {
			replayKeys[key] = struct{}{}
		}
	}
	r.replayMu.Lock()
	r.replayKeys = replayKeys
	r.checkpointDirty = true
	r.checkpointVersion++
	r.replayMu.Unlock()
	r.currentRV = listResp.ResourceVersion
	return pendingDedup
}

// retryList retries ListWatcher.List with unbounded exponential backoff
// until it succeeds or ctx is cancelled (FR-014). The watch stream, cache
// sync, and enqueue MUST NOT start until List succeeds.
func (r *Runner[T]) retryList(ctx context.Context) (ListResponse[T], error) {
	b := backoff.NewExponentialBackOff()
	b.InitialInterval = defaultListRetryInitialInterval
	b.MaxInterval = defaultListRetryMaxInterval
	b.Multiplier = defaultListRetryMultiplier

	return backoff.Retry(ctx, func() (ListResponse[T], error) {
		listCtx := ctx
		if r.Cache != nil {
			listCtx = context.WithValue(ctx, listProgressKey{}, &listProgress{observe: r.Cache.ObserveListProgress})
		}
		return r.ListWatcher.List(listCtx)
	},
		backoff.WithMaxElapsedTime(0),
		backoff.WithBackOff(b),
		backoff.WithNotify(func(err error, d time.Duration) {
			r.log().Warn("list failed; retrying",
				zap.String("kind", r.Kind),
				zap.Duration("backoff", d),
				zap.Error(err),
			)
		}),
	)
}

// watchLoop opens a watch stream at r.currentRV and processes events until
// ctx is cancelled. On a watch close, it either reconnects (transient,
// escalating backoff) or re-lists (expired cursor) and continues, per
// FR-009/FR-011. reconnectBackoff persists across the loop's iterations so
// consecutive transient failures escalate; it resets whenever a watch
// stream opens successfully.
func (r *Runner[T]) watchLoop(ctx context.Context, pendingDedup map[types.WorkItemKey]string) error {
	reconnectBackoff := backoff.NewExponentialBackOff()
	reconnectBackoff.InitialInterval = defaultReconnectInitialInterval
	reconnectBackoff.MaxInterval = r.MaxBackoff
	reconnectBackoff.Multiplier = defaultReconnectMultiplier
	reconnectBackoff.Reset()

	// resyncC persists across reconnects (unlike per-connection watcher
	// state) so a resync tick is never lost to a watch reconnect/relist.
	var resyncC <-chan time.Time
	if r.ResyncInterval > 0 {
		ticker := time.NewTicker(r.ResyncInterval)
		defer ticker.Stop()
		resyncC = ticker.C
	}

	for {
		watcher, err := r.ListWatcher.Watch(ctx, r.currentRV)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrWatchExpired) {
				newDedup, recoverErr := r.recoverFromExpiry(ctx)
				if recoverErr != nil {
					return recoverErr
				}
				pendingDedup = newDedup
				reconnectBackoff.Reset()
				continue
			}
			if !r.sleepBackoff(ctx, reconnectBackoff, err) {
				return ctx.Err()
			}
			continue
		}
		reconnectBackoff.Reset()

		if !r.WaitForReplayComplete {
			r.Cache.EndRecovery()
		}
		closeErr, processErr := r.drainWatcher(ctx, watcher, pendingDedup, resyncC)
		watcher.Stop()
		if processErr != nil {
			return processErr
		}

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if errors.Is(closeErr, ErrWatchExpired) {
			newDedup, err := r.recoverFromExpiry(ctx)
			if err != nil {
				return err
			}
			pendingDedup = newDedup
			reconnectBackoff.Reset()
			continue
		}

		// Transient close (including a nil Err(), e.g. a clean Stop()) —
		// reconnect at the in-memory currentRV, never Store.Load (FR-011).
		if !r.sleepBackoff(ctx, reconnectBackoff, closeErr) {
			return ctx.Err()
		}
	}
}

// sleepBackoff waits for the next backoff interval, logging err. Returns
// false if ctx was cancelled during the wait.
func (r *Runner[T]) sleepBackoff(ctx context.Context, b *backoff.ExponentialBackOff, err error) bool {
	d := b.NextBackOff()
	r.log().Warn("watch closed; reconnecting",
		zap.String("kind", r.Kind),
		zap.Duration("backoff", d),
		zap.Error(err),
	)
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// drainWatcher processes events from watcher until its channel closes or
// ctx is cancelled, returning watcher.Err() in the former case. A resync
// tick (resyncC, nil when disabled) re-enqueues every cached key without
// otherwise interrupting event processing.
func (r *Runner[T]) drainWatcher(ctx context.Context, watcher Watcher[T], pendingDedup map[types.WorkItemKey]string, resyncC <-chan time.Time) (error, error) {
	for {
		select {
		case <-ctx.Done():
			return nil, nil
		case <-resyncC:
			r.resync()
		case ev, ok := <-watcher.Events():
			if !ok {
				return watcher.Err(), nil
			}
			if err := r.handleEvent(ctx, ev, pendingDedup); err != nil {
				return nil, err
			}
			if ev.Type == ReplayComplete {
				r.Cache.EndRecovery()
			}
		}
	}
}

// resync re-enqueues every key currently in Cache so its reconciler gets a
// chance to revalidate against external system state the watch stream
// itself cannot observe. It deliberately does not touch the cache or replay
// tracking: a resync tick lost to a crash is corrected by the next tick, not
// by checkpoint replay.
func (r *Runner[T]) resync() {
	for _, item := range r.Cache.List() {
		r.enqueue(r.KeyFunc(item))
	}
}

// recoverFromExpiry discards the stale cursor, re-lists with retry, writes a
// fresh checkpoint, and enqueues only resources whose revision differs from
// what's cached (or which are newly seen) — not every listed resource
// (FR-009, US3 AC2). It returns a dedup map mirroring the bootstrap
// transition dedup, so an immediate duplicate watch event for a
// just-enqueued key is not double-enqueued.
func (r *Runner[T]) recoverFromExpiry(ctx context.Context) (map[types.WorkItemKey]string, error) {
	r.log().Warn("watch cursor expired; re-listing", zap.String("kind", r.Kind))
	if err := r.Cache.BeginRecovery(ctx); err != nil {
		return nil, err
	}

	listResp, err := r.retryList(ctx)
	if err != nil {
		return nil, err
	}

	pendingDedup := make(map[types.WorkItemKey]string, len(listResp.Items))
	items := make(map[types.WorkItemKey]T, len(listResp.Items))
	for _, item := range listResp.Items {
		key := r.KeyFunc(item)
		newRev := r.RevisionFunc(item)
		items[key] = item
		cached, ok := r.Cache.Get(key)
		pendingDedup[key] = newRev
		if !ok || r.RevisionFunc(cached) != newRev {
			r.rememberForReplay(key)
			r.enqueue(key)
		}
	}
	for _, cached := range r.Cache.List() {
		key := r.KeyFunc(cached)
		if _, ok := items[key]; ok {
			continue
		}
		r.rememberForReplay(key)
		r.enqueue(key)
	}
	r.Cache.Replace(items)
	r.currentRV = listResp.ResourceVersion
	r.markCheckpointDirty()
	if err := r.flushWithBackoff(ctx); err != nil {
		return nil, err
	}

	return pendingDedup, nil
}

// handleEvent applies a single WatchEvent to the cache and, unless
// suppressed by the list-to-watch transition dedup or the event is
// cursor-only, enqueues a work item. It also advances the flush counter and
// applies backpressure at the configured flush interval (FR-005, SC-004).
func (r *Runner[T]) handleEvent(ctx context.Context, ev WatchEvent[T], pendingDedup map[types.WorkItemKey]string) error {
	r.currentRV = ev.ResourceVersion
	r.eventsSinceFlush++
	r.markCheckpointDirty()

	if !ev.Type.cursorOnly() {
		key := r.KeyFunc(ev.Object)
		accepted := true
		shouldEnqueue := true
		if ev.Type == Modified {
			if oldObj, exists := r.Cache.Get(key); exists {
				if r.AcceptUpdate != nil && !r.AcceptUpdate(oldObj, ev.Object) {
					accepted = false
					shouldEnqueue = false
				} else if r.ShouldEnqueueUpdate != nil {
					shouldEnqueue = r.ShouldEnqueueUpdate(oldObj, ev.Object)
				}
			}
		}

		suppressed := !shouldEnqueue
		if accepted {
			if rev, ok := pendingDedup[key]; ok {
				delete(pendingDedup, key)
				if ev.Type != Deleted && rev == r.RevisionFunc(ev.Object) {
					// Exact same state already captured by the bootstrap list
					// and enqueued from it — update the cache but do not
					// double-enqueue.
					suppressed = true
				}
			}

			switch ev.Type {
			case Added, Modified:
				r.Cache.Set(key, ev.Object)
			case Deleted:
				r.Cache.Delete(key)
			default:
				// Cursor-only events are handled above.
			}
		}

		if !suppressed {
			r.rememberForReplay(key)
			r.enqueue(key)
		}
	}

	if r.eventsSinceFlush >= r.FlushIntervalEvents {
		return r.flushWithBackoff(ctx)
	}
	return nil
}

// finalFlush attempts one best-effort Save on shutdown — it does not retry
// indefinitely since the process is exiting.
func (r *Runner[T]) finalFlush(ctx context.Context) {
	if !r.isCheckpointDirty() {
		return
	}
	rec, version, err := r.checkpointRecord()
	if err != nil {
		r.log().Warn("final checkpoint snapshot failed", zap.String("kind", r.Kind), zap.Error(err))
		return
	}
	if err := r.Store.Save(context.WithoutCancel(ctx), rec); err != nil {
		health.CheckpointWriteFailuresTotal.Add(context.Background(), 1, metric.WithAttributes(attribute.String("kind", r.Kind)))
		r.log().Warn("final checkpoint flush on shutdown failed", zap.String("kind", r.Kind), zap.Error(err))
		return
	}
	health.CheckpointLastWriteTimestamp.Record(context.Background(), float64(time.Now().Unix()), metric.WithAttributes(attribute.String("kind", r.Kind)))
	r.eventsSinceFlush = 0
	r.clearCheckpointDirty(version)
}

// flushWithBackoff persists the current checkpoint, retrying with backoff on
// failure. The caller MUST NOT consume further watch events while this is
// in progress — that is what bounds the replay window to FlushIntervalEvents
// even under a sustained write outage (FR-005, SC-004).
func (r *Runner[T]) flushWithBackoff(ctx context.Context) error {
	b := backoff.NewExponentialBackOff()
	b.InitialInterval = defaultFlushRetryInitialInterval
	b.MaxInterval = r.MaxBackoff
	b.Multiplier = defaultFlushRetryMultiplier
	b.Reset()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rec, version, err := r.checkpointRecord()
		if err != nil {
			return err
		}
		err = r.Store.Save(ctx, rec)
		if err == nil {
			health.CheckpointLastWriteTimestamp.Record(context.Background(), float64(time.Now().Unix()), metric.WithAttributes(attribute.String("kind", r.Kind)))
			r.eventsSinceFlush = 0
			r.clearCheckpointDirty(version)
			return nil
		}

		health.CheckpointWriteFailuresTotal.Add(context.Background(), 1, metric.WithAttributes(attribute.String("kind", r.Kind)))
		d := b.NextBackOff()
		r.log().Warn("checkpoint write failed; pausing watch consumption",
			zap.String("kind", r.Kind),
			zap.Duration("backoff", d),
			zap.Error(err),
		)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
	}
}

func (r *Runner[T]) checkpointRecord() (checkpoint.Record, uint64, error) {
	snapshot, err := json.Marshal(r.Cache.List())
	if err != nil {
		return checkpoint.Record{}, 0, fmt.Errorf("marshal checkpoint snapshot: %w", err)
	}
	r.replayMu.Lock()
	defer r.replayMu.Unlock()
	version := r.checkpointVersion
	replayKeys := make([]types.WorkItemKey, 0, len(r.replayKeys))
	for key := range r.replayKeys {
		replayKeys = append(replayKeys, key)
	}
	return checkpoint.Record{
		Kind:              r.Kind,
		ResourceVersion:   r.currentRV,
		Snapshot:          snapshot,
		ReplayKeys:        replayKeys,
		RelatedReplayKeys: r.relatedReplayKeyListLocked(),
		WrittenAt:         time.Now(),
	}, version, nil
}

func (r *Runner[T]) rememberForReplay(key types.WorkItemKey) {
	if r.DisableReplay {
		return
	}
	r.replayMu.Lock()
	defer r.replayMu.Unlock()
	if r.replayKeys == nil {
		r.replayKeys = make(map[types.WorkItemKey]struct{})
	}
	r.replayKeys[key] = struct{}{}
	r.checkpointDirty = true
	r.checkpointVersion++
}

// RememberRelatedReplay records work owned by another controller kind. The
// caller should invoke this before enqueueing the related key so a checkpoint
// written for the observed event contains the dependent work as well.
func (r *Runner[T]) RememberRelatedReplay(key types.WorkItemKey) {
	r.replayMu.Lock()
	defer r.replayMu.Unlock()
	if r.relatedReplayKeys == nil {
		r.relatedReplayKeys = make(map[types.WorkItemKey]struct{})
	}
	if _, exists := r.relatedReplayKeys[key]; exists {
		return
	}
	r.relatedReplayKeys[key] = struct{}{}
	r.checkpointDirty = true
	r.checkpointVersion++
}

// MarkRelatedCompleted removes related work after its owning controller kind
// has reconciled successfully.
func (r *Runner[T]) MarkRelatedCompleted(key types.WorkItemKey) {
	r.replayMu.Lock()
	defer r.replayMu.Unlock()
	if _, exists := r.relatedReplayKeys[key]; !exists {
		return
	}
	delete(r.relatedReplayKeys, key)
	r.checkpointDirty = true
	r.checkpointVersion++
}

func (r *Runner[T]) relatedReplayKeyListLocked() []types.WorkItemKey {
	keys := make([]types.WorkItemKey, 0, len(r.relatedReplayKeys))
	for key := range r.relatedReplayKeys {
		keys = append(keys, key)
	}
	return keys
}

// MarkCompleted removes a successfully reconciled key from the durable replay
// set. It is safe to use as manager.ReconcilerRegistration.OnSuccess.
func (r *Runner[T]) MarkCompleted(key types.WorkItemKey) {
	r.replayMu.Lock()
	defer r.replayMu.Unlock()
	if _, ok := r.replayKeys[key]; !ok {
		return
	}
	delete(r.replayKeys, key)
	r.checkpointDirty = true
	r.checkpointVersion++
}

func (r *Runner[T]) markCheckpointDirty() {
	r.replayMu.Lock()
	r.checkpointDirty = true
	r.checkpointVersion++
	r.replayMu.Unlock()
}

func (r *Runner[T]) isCheckpointDirty() bool {
	r.replayMu.Lock()
	defer r.replayMu.Unlock()
	return r.checkpointDirty
}

func (r *Runner[T]) clearCheckpointDirty(version uint64) {
	r.replayMu.Lock()
	if r.checkpointVersion == version {
		r.checkpointDirty = false
	}
	r.replayMu.Unlock()
}

// enqueue calls Enqueue, logging (not panicking) on failure.
func (r *Runner[T]) enqueue(key types.WorkItemKey) {
	if err := r.Enqueue(key); err != nil {
		r.log().Warn("enqueue failed",
			zap.String("kind", key.Kind),
			zap.String("namespace", key.Namespace),
			zap.String("name", key.Name),
			zap.Error(err),
		)
	}
}

func (r *Runner[T]) enqueueRelated(key types.WorkItemKey) {
	if r.ReplayEnqueue == nil {
		return
	}
	if err := r.ReplayEnqueue(key); err != nil {
		r.log().Warn("related replay enqueue failed",
			zap.String("kind", key.Kind),
			zap.String("namespace", key.Namespace),
			zap.String("name", key.Name),
			zap.Error(err),
		)
	}
}

func (r *Runner[T]) log() *zap.Logger {
	if r.Log != nil {
		return r.Log
	}
	return zap.NewNop()
}
