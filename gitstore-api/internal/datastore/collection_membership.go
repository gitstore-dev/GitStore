// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"time"
)

const (
	// CollectionMembershipBuckets is the fixed fan-out of one Collection's
	// membership rows. A Collection of N members has partitions of about
	// N/CollectionMembershipBuckets rows, whatever N is.
	CollectionMembershipBuckets = 256
	// CollectionMembershipPageMax bounds one page read and one batch write.
	CollectionMembershipPageMax = 250
	// CollectionMembershipRollbackScanMax bounds the rows one rollback step
	// examines (whole Products, so a step may overshoot by one Product's few
	// versions). It also bounds the rows a step changes.
	CollectionMembershipRollbackScanMax = CollectionMembershipPageMax
	// CollectionMembershipRetention is how long a removed row stays readable
	// by traversals pinned to an evaluation that still contained it. It is the
	// cursor validity window (at least 15 minutes) plus margin; expiry is a
	// storage TTL, so no sweep or repair exists.
	CollectionMembershipRetention = 30 * time.Minute
	// CollectionMembershipLatest pins a read to the newest table state,
	// published or not. A reconciler diffs against it so an interrupted attempt
	// is converged by the next one.
	CollectionMembershipLatest int64 = math.MaxInt64
)

// CollectionMembershipBucket is the stable bucket of a Product UID. Traversal
// order is (bucket, product UID); every backend must use this function.
func CollectionMembershipBucket(productUID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(productUID))
	return int(h.Sum32() % CollectionMembershipBuckets)
}

// CollectionMembershipBefore reports whether a precedes b in traversal order.
func CollectionMembershipBefore(a, b string) bool {
	if ba, bb := CollectionMembershipBucket(a), CollectionMembershipBucket(b); ba != bb {
		return ba < bb
	}
	return a < b
}

// CollectionMembershipBatch is one bounded set of row changes of evaluation
// attempt Evaluation. Add makes a Product a member from Evaluation on; Remove
// ends its membership at Evaluation. A batch is idempotent: replaying it
// changes nothing, and a change is skipped when the row already reflects a
// newer attempt.
type CollectionMembershipBatch struct {
	CollectionUID string
	// Evaluation is the attempt number (>= 1) allocated for this derivation.
	// It becomes visible to readers only when the controller publishes it.
	Evaluation int64
	// Published is the published evaluation (0 before the first publication).
	// When Evaluation exceeds Published by more than one, earlier attempts were
	// abandoned: before planning, the batch rolls back the rows of each Product
	// it touches that those attempts left (see PlanCollectionMembershipRollback).
	Published int64
	Add       []string
	Remove    []string
}

// CollectionMembershipPage is one pinned page of Product UIDs in traversal
// order. Next is the UID to resume after; empty means the traversal ended.
type CollectionMembershipPage struct {
	ProductUIDs []string
	Next        string
}

// CollectionMembershipStore is the controller-derived membership table. It is
// an optional capability, never authority: its rows can be rebuilt from the
// Product projection at any time.
//
// A member row is valid for evaluations in [since, until). A read pinned to
// evaluation E sees the rows with since <= E and until unset or > E, so an
// attempt that was never published is invisible to readers pinned to
// published numbers, and a later attempt that diffs against
// CollectionMembershipLatest repairs it. Writes to one Collection must be
// serialised by the caller (the evaluation number is a status CAS). Rows are
// keyed by Collection UID only: the store neither checks that the Collection
// exists nor reads a published evaluation; a reader must pin only numbers the
// controller published, and no older than CollectionMembershipRetention.
type CollectionMembershipStore interface {
	// ApplyCollectionMembership applies one batch (at most
	// CollectionMembershipPageMax changes; ErrInvalidArgument otherwise or for
	// overlapping Add and Remove) and returns the number of rows written.
	ApplyCollectionMembership(ctx context.Context, batch CollectionMembershipBatch) (rowsWritten int, err error)
	// ListCollectionMembership returns up to limit (1..CollectionMembershipPageMax)
	// members visible at evaluation after the cursor, in traversal order.
	// Evaluation is a published number, or CollectionMembershipLatest.
	ListCollectionMembership(ctx context.Context, collectionUID string, evaluation int64, after string, limit int) (CollectionMembershipPage, error)
	// ListCollectionMembershipBefore is the backward counterpart: up to limit
	// members visible at evaluation that precede the cursor (the last members
	// when the cursor is empty), returned in traversal order. Next is the
	// page's first member when earlier members exist, to pass as the next
	// cursor, and empty when the traversal has reached the start.
	ListCollectionMembershipBefore(ctx context.Context, collectionUID string, evaluation int64, before string, limit int) (CollectionMembershipPage, error)
	// RollbackCollectionMembership is one bounded step of the abandoned-attempt
	// rollback: it examines up to CollectionMembershipRollbackScanMax rows of
	// Products after the cursor (traversal order) and applies
	// PlanCollectionMembershipRollback to each Product. The step is idempotent
	// and touches only rows with since or until strictly between published
	// and attempt. The caller persists the cursor and calls again until Done.
	RollbackCollectionMembership(ctx context.Context, collectionUID string, published, attempt int64, after string) (CollectionMembershipRollbackStep, error)
	// DeleteCollectionMembership drops every row of a Collection. It is
	// idempotent so a terminating Collection's cleanup can be retried.
	DeleteCollectionMembership(ctx context.Context, collectionUID string) error
}

// CollectionMembershipRollbackStep is the outcome of one rollback step.
type CollectionMembershipRollbackStep struct {
	// Next is the last Product the step finished, the cursor of the next step.
	Next string
	// Done reports that the traversal reached the end of the table.
	Done bool
	// RowsChanged counts the rows the step deleted or reopened.
	RowsChanged int
}

// CollectionMembershipCapable exposes the optional membership table. Like the
// other capabilities it is an accessor, so wrappers forward it explicitly and
// a backend without the table fails closed instead of pretending.
type CollectionMembershipCapable interface {
	CollectionMembership() CollectionMembershipStore
}

// ValidateCollectionMembershipBatch checks the bounds every backend enforces
// and returns the de-duplicated Add and Remove sets.
func ValidateCollectionMembershipBatch(batch CollectionMembershipBatch) (add, remove []string, err error) {
	if batch.CollectionUID == "" || batch.Evaluation < 1 || batch.Evaluation == CollectionMembershipLatest {
		return nil, nil, fmt.Errorf("%w: collection uid and an evaluation of at least 1 are required", ErrInvalidArgument)
	}
	if batch.Published < 0 {
		return nil, nil, fmt.Errorf("%w: published evaluation must not be negative", ErrInvalidArgument)
	}
	if len(batch.Add)+len(batch.Remove) > CollectionMembershipPageMax {
		return nil, nil, fmt.Errorf("%w: a membership batch holds at most %d changes", ErrInvalidArgument, CollectionMembershipPageMax)
	}
	adding := make(map[string]struct{}, len(batch.Add))
	for _, uid := range batch.Add {
		if uid == "" {
			return nil, nil, fmt.Errorf("%w: empty product uid", ErrInvalidArgument)
		}
		if _, dup := adding[uid]; !dup {
			adding[uid] = struct{}{}
			add = append(add, uid)
		}
	}
	removing := make(map[string]struct{}, len(batch.Remove))
	for _, uid := range batch.Remove {
		if uid == "" {
			return nil, nil, fmt.Errorf("%w: empty product uid", ErrInvalidArgument)
		}
		if _, both := adding[uid]; both {
			return nil, nil, fmt.Errorf("%w: product %s is both added and removed", ErrInvalidArgument, uid)
		}
		if _, dup := removing[uid]; !dup {
			removing[uid] = struct{}{}
			remove = append(remove, uid)
		}
	}
	return add, remove, nil
}

// ValidateCollectionMembershipRead checks a page request.
func ValidateCollectionMembershipRead(collectionUID string, evaluation int64, limit int) error {
	if collectionUID == "" || evaluation < 1 {
		return fmt.Errorf("%w: collection uid and an evaluation of at least 1 are required", ErrInvalidArgument)
	}
	if limit < 1 || limit > CollectionMembershipPageMax {
		return fmt.Errorf("%w: page size must be between 1 and %d", ErrInvalidArgument, CollectionMembershipPageMax)
	}
	return nil
}

// CollectionMembershipVersion is the validity window [Since, Until) of one row
// of a Product in a Collection; Until == 0 is open-ended. A Product has at
// most one open version and the windows never overlap.
type CollectionMembershipVersion struct {
	Since int64
	Until int64
}

// Visible reports whether the version is a member at evaluation.
func (v CollectionMembershipVersion) Visible(evaluation int64) bool {
	return v.Since <= evaluation && (v.Until == 0 || v.Until > evaluation)
}

// PlanCollectionMembershipAdd reports whether attempt evaluation must write a
// new open version for a Product with the given live versions. It does not when
// the Product is already a member, or a newer attempt touched it, so replays
// and late attempts change nothing.
func PlanCollectionMembershipAdd(versions []CollectionMembershipVersion, evaluation int64) bool {
	for _, v := range versions {
		if v.Until == 0 || v.Since >= evaluation || v.Until > evaluation {
			return false
		}
	}
	return true
}

// PlanCollectionMembershipRemove returns the Since of the open version that
// attempt evaluation must close, or false when there is none or it belongs to
// a newer attempt.
func PlanCollectionMembershipRemove(versions []CollectionMembershipVersion, evaluation int64) (since int64, ok bool) {
	for _, v := range versions {
		if v.Until == 0 && v.Since <= evaluation {
			return v.Since, true
		}
	}
	return 0, false
}

// CollectionMembershipRollbackNeeded reports whether attempt leaves room for
// an abandoned earlier attempt: attempts are allocated upward and published
// ones are never skipped back, so with attempt == published+1 nothing lies
// between them and no rollback runs.
func CollectionMembershipRollbackNeeded(published, attempt int64) bool {
	return attempt-published > 1
}

// PlanCollectionMembershipRollback returns the versions of one Product that
// remain after rolling back abandoned attempts, with the Since of every
// version to delete (it was added by an attempt in (published, attempt)) and
// of every version to reopen (it was closed by such an attempt, so its Until
// is cleared). Rows at or below published, and rows at or beyond attempt, are
// never touched. Replaying the plan on its own output yields an empty plan.
func PlanCollectionMembershipRollback(versions []CollectionMembershipVersion, published, attempt int64) (kept []CollectionMembershipVersion, drop, reopen []int64) {
	abandoned := func(evaluation int64) bool { return evaluation > published && evaluation < attempt }
	for _, v := range versions {
		switch {
		case abandoned(v.Since):
			drop = append(drop, v.Since)
		case v.Until != 0 && abandoned(v.Until):
			reopen = append(reopen, v.Since)
			kept = append(kept, CollectionMembershipVersion{Since: v.Since})
		default:
			kept = append(kept, v)
		}
	}
	return kept, drop, reopen
}
