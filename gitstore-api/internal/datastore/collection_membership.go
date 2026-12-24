// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"errors"
	"time"
)

// ErrStaleEvaluation rejects a membership evaluation that is not newer than the
// one already published, so late or replayed work cannot regress a result.
var ErrStaleEvaluation = errors.New("datastore: stale collection membership evaluation")

// CollectionMembershipFreshness says whether a published evaluation matches the
// Collection's current spec generation.
type CollectionMembershipFreshness string

const (
	CollectionMembershipCurrent CollectionMembershipFreshness = "CURRENT"
	CollectionMembershipStale   CollectionMembershipFreshness = "STALE"
)

// CollectionMembershipInput is one complete evaluation: every Product in the
// Collection's namespace that matched the selector at the Product observation
// boundary. An empty ProductUIDs is a valid, complete zero result.
type CollectionMembershipInput struct {
	// ID is an opaque, caller-chosen evaluation identity; replaying the same
	// ID at the same boundary is idempotent.
	ID            string
	CollectionUID string
	// Generation is the Collection spec generation that was evaluated.
	Generation int64
	// ProductWatermark is the Product observation boundary (a durable-journal
	// sequence). Evaluations order by (Generation, ProductWatermark).
	ProductWatermark uint64
	CompletedAt      time.Time
	ProductUIDs      []string
}

// CollectionMembershipEvaluation identifies a published evaluation. MemberCount
// is derived from the published member set, never supplied separately.
type CollectionMembershipEvaluation struct {
	ID               string
	CollectionUID    string
	Generation       int64
	ProductWatermark uint64
	MemberCount      int64
	CompletedAt      time.Time
}

// CollectionMembership is the latest complete evaluation plus its freshness.
type CollectionMembership struct {
	Evaluation CollectionMembershipEvaluation
	Freshness  CollectionMembershipFreshness
}

// CollectionMembershipStore is the backend-neutral complete-evaluation
// contract. It is an optional capability, not part of Datastore: the physical
// representation of membership in the production backend is chosen by the
// storage evidence gate, and this contract fixes only the semantics every
// backend must preserve.
//
// Semantics:
//   - PublishCollectionMembership publishes the member set and its count as
//     one unit, only if the evaluation is newer than the published one
//     (ErrStaleEvaluation otherwise), the Collection UID exists (ErrNotFound),
//     and the evaluated generation does not exceed the Collection's
//     (ErrInvalidArgument). Replaying the published evaluation is a no-op.
//   - GetCollectionMembership returns ErrNotFound until a first complete
//     evaluation exists; partial results are never visible.
//   - Removing a Collection drops its membership; a removed UID cannot be
//     resurrected by late evaluations, and a reused name starts empty.
type CollectionMembershipStore interface {
	PublishCollectionMembership(ctx context.Context, input CollectionMembershipInput) (CollectionMembershipEvaluation, error)
	GetCollectionMembership(ctx context.Context, collectionUID string) (*CollectionMembership, error)
	// ListCollectionMembershipProductUIDs returns the member set of one
	// published evaluation in ascending UID order. It returns ErrNotFound when
	// that evaluation is no longer the published one.
	ListCollectionMembershipProductUIDs(ctx context.Context, collectionUID, evaluationID string) ([]string, error)
}
