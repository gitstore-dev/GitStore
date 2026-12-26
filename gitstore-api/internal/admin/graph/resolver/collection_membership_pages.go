// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

// CollectionMembershipState says how far the published membership can be
// trusted. Only COMPLETE is the current answer; every other state is
// reported, never hidden.
type CollectionMembershipState string

const (
	// CollectionMembershipPending: no evaluation has been published yet. No
	// members are served, so a partial result is never shown as complete.
	CollectionMembershipPending CollectionMembershipState = "PENDING"
	// CollectionMembershipComplete: the published evaluation covers the
	// Collection's current generation.
	CollectionMembershipComplete CollectionMembershipState = "COMPLETE"
	// CollectionMembershipStale: the selector changed since the published
	// evaluation, which is served explicitly as stale with its generation.
	CollectionMembershipStale CollectionMembershipState = "STALE"
	// CollectionMembershipFailed: the controller reported MembersResolved
	// false. The last published evaluation, if any, is served.
	CollectionMembershipFailed CollectionMembershipState = "FAILED"
)

// CollectionMembershipRequest is one page request. First and Last use 0 for
// "not set"; After and Before are item cursors from an earlier page.
type CollectionMembershipRequest struct {
	Collection    *datastore.Collection
	First, Last   int
	After, Before string
	// Scope is the caller's authorized scope for the Collection. A cursor is
	// bound to it, so a change of authorization ends the traversal.
	Scope string
	Now   time.Time
}

// CollectionMembershipItem is one member and the cursor naming its position.
type CollectionMembershipItem struct {
	ProductUID string
	Cursor     string
}

// CollectionMembershipPage is one page of a pinned membership traversal.
type CollectionMembershipPage struct {
	Items                        []CollectionMembershipItem
	HasNextPage, HasPreviousPage bool
	State                        CollectionMembershipState
	// Evaluation is the evaluation this page was read at: the one the
	// traversal started on, which a continuation keeps.
	Evaluation int64
	// PublishedEvaluation is the newest published evaluation. It differs from
	// Evaluation when a newer one was published mid-traversal.
	PublishedEvaluation int64
	// EvaluatedGeneration is the spec generation the published evaluation covers.
	EvaluatedGeneration int64
	// MemberCount is the count published with the newest evaluation, set only
	// when this page was read at that evaluation.
	MemberCount *int64
}

// PageCollectionMembership reads one bounded page of a Collection's published
// membership. A traversal without a cursor starts on the newest published
// evaluation; a cursor pins every later page to the evaluation it started on
// and fails closed (never restarts or switches) when it is invalid, expired
// or no longer matches the Collection incarnation or authorized scope.
// Authorization of the members themselves is the caller's, before this call.
func PageCollectionMembership(ctx context.Context, store datastore.CollectionMembershipStore, req CollectionMembershipRequest) (*CollectionMembershipPage, error) {
	if req.First < 0 || req.Last < 0 || (req.First > 0 && req.Last > 0) || (req.After != "" && req.Before != "") ||
		(req.Last > 0 && req.After != "") || (req.First > 0 && req.Before != "") || (req.Before != "" && req.Last == 0) {
		return nil, fmt.Errorf("%w: invalid paging arguments", datastore.ErrInvalidArgument)
	}
	c := req.Collection
	view := datastore.CollectionMembershipStatus(c)
	page := &CollectionMembershipPage{
		State: membershipState(view, c.Generation), PublishedEvaluation: view.Evaluation, EvaluatedGeneration: view.ObservedGeneration,
		Items: []CollectionMembershipItem{},
	}

	evaluation, started, position := view.Evaluation, req.Now, ""
	if token := req.After + req.Before; token != "" {
		cursor, err := DecodeCollectionCursor(token, CollectionCursorBinding{Namespace: c.Namespace, CollectionUID: c.UID, Scope: req.Scope}, req.Now)
		if err != nil {
			return nil, err
		}
		evaluation, started, position = cursor.Evaluation, cursor.Started, cursor.Position
	}
	if evaluation < 1 {
		return page, nil
	}
	page.Evaluation = evaluation
	if evaluation == view.Evaluation {
		count := view.MemberCount
		page.MemberCount = &count
	}

	var read datastore.CollectionMembershipPage
	var err error
	if req.Last > 0 || req.Before != "" {
		read, err = store.ListCollectionMembershipBefore(ctx, c.UID, evaluation, position, pageLimit(req.Last))
		page.HasNextPage = req.Before != ""
		page.HasPreviousPage = read.Next != ""
	} else {
		read, err = store.ListCollectionMembership(ctx, c.UID, evaluation, position, pageLimit(req.First))
		page.HasNextPage = read.Next != ""
		page.HasPreviousPage = req.After != ""
	}
	if err != nil {
		return nil, err
	}
	for _, uid := range read.ProductUIDs {
		page.Items = append(page.Items, CollectionMembershipItem{
			ProductUID: uid,
			Cursor: EncodeCollectionCursor(CollectionCursor{
				Namespace: c.Namespace, CollectionUID: c.UID, Scope: req.Scope, Evaluation: evaluation, Position: uid, Started: started,
			}),
		})
	}
	return page, nil
}

func pageLimit(n int) int {
	if n == 0 {
		n = datastore.DefaultPageSize
	}
	return min(n, datastore.CollectionMembershipPageMax)
}

func membershipState(view datastore.CollectionMembershipView, generation int64) CollectionMembershipState {
	switch {
	case view.MembersResolved == "False":
		return CollectionMembershipFailed
	case view.Evaluation < 1:
		return CollectionMembershipPending
	case view.ObservedGeneration < generation:
		return CollectionMembershipStale
	default:
		return CollectionMembershipComplete
	}
}
