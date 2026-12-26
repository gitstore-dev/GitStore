// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"sort"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type pagerFixture struct {
	store      datastore.CollectionMembershipStore
	collection *datastore.Collection
	now        time.Time
}

// newPagerFixture builds a Collection whose status publishes `evaluation` with
// the given generation bookkeeping, and a membership table holding `members`
// from evaluation 1.
func newPagerFixture(t *testing.T, members int, status string, generation int64) (*pagerFixture, []string) {
	t.Helper()
	ds, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ds.Close() })
	store := ds.(datastore.CollectionMembershipCapable).CollectionMembership()
	collection := &datastore.Collection{
		UID: uuid.NewString(), Namespace: "acme", Name: "summer", Generation: generation, Status: json.RawMessage(status),
	}
	uids := make([]string, members)
	for i := range uids {
		uids[i] = uuid.NewString()
	}
	for start := 0; start < len(uids); start += datastore.CollectionMembershipPageMax {
		end := min(start+datastore.CollectionMembershipPageMax, len(uids))
		_, err := store.ApplyCollectionMembership(t.Context(), datastore.CollectionMembershipBatch{
			CollectionUID: collection.UID, Evaluation: 1, Add: uids[start:end],
		})
		require.NoError(t, err)
	}
	sort.Slice(uids, func(i, j int) bool { return datastore.CollectionMembershipBefore(uids[i], uids[j]) })
	return &pagerFixture{store: store, collection: collection, now: time.Unix(1_800_000_000, 0)}, uids
}

const completeStatus = `{"observedGeneration":2,"membershipAttempt":1,"conditions":[{"type":"MembersResolved","status":"True"}],"resolved":{"memberCount":8,"evaluation":1}}`

func (f *pagerFixture) request(first, last int, after, before string) CollectionMembershipRequest {
	return CollectionMembershipRequest{Collection: f.collection, First: first, Last: last, After: after, Before: before, Scope: "scope-a", Now: f.now}
}

func (f *pagerFixture) page(t *testing.T, req CollectionMembershipRequest) *CollectionMembershipPage {
	t.Helper()
	page, err := PageCollectionMembership(t.Context(), f.store, req)
	require.NoError(t, err)
	return page
}

func uidsOf(page *CollectionMembershipPage) []string {
	out := make([]string, len(page.Items))
	for i, item := range page.Items {
		out[i] = item.ProductUID
	}
	return out
}

func TestPageCollectionMembershipWalksBothDirectionsInStableOrder(t *testing.T) {
	f, want := newPagerFixture(t, 8, completeStatus, 2)

	var forward []string
	req := f.request(3, 0, "", "")
	for range 10 {
		page := f.page(t, req)
		assert.LessOrEqual(t, len(page.Items), 3)
		assert.Equal(t, int64(1), page.Evaluation)
		forward = append(forward, uidsOf(page)...)
		if !page.HasNextPage {
			break
		}
		req = f.request(3, 0, page.Items[len(page.Items)-1].Cursor, "")
	}
	assert.Equal(t, want, forward)

	var backward []string
	req = f.request(0, 3, "", "")
	for range 10 {
		page := f.page(t, req)
		backward = append(uidsOf(page), backward...)
		if !page.HasPreviousPage {
			break
		}
		req = f.request(0, 3, "", page.Items[0].Cursor)
	}
	assert.Equal(t, want, backward, "a backward walk yields the same members in the same order")
}

func TestPageCollectionMembershipReportsPageInfoAndBoundsPages(t *testing.T) {
	f, want := newPagerFixture(t, 300, completeStatus, 2)

	first := f.page(t, f.request(0, 0, "", ""))
	assert.Len(t, first.Items, datastore.DefaultPageSize, "no size means the default page")
	assert.True(t, first.HasNextPage)
	assert.False(t, first.HasPreviousPage, "nothing precedes the first page")

	big := f.page(t, f.request(1000, 0, "", ""))
	assert.Len(t, big.Items, datastore.CollectionMembershipPageMax, "pages never exceed 250 members")
	assert.Equal(t, want[:datastore.CollectionMembershipPageMax], uidsOf(big))

	rest := f.page(t, f.request(datastore.CollectionMembershipPageMax, 0, big.Items[len(big.Items)-1].Cursor, ""))
	assert.Equal(t, want[datastore.CollectionMembershipPageMax:], uidsOf(rest))
	assert.False(t, rest.HasNextPage)
	assert.True(t, rest.HasPreviousPage, "a continuation has something before it")

	last := f.page(t, f.request(0, 5, "", ""))
	assert.Equal(t, want[len(want)-5:], uidsOf(last))
	assert.True(t, last.HasPreviousPage)
	assert.False(t, last.HasNextPage)
}

func TestPageCollectionMembershipRejectsInvalidPagingArguments(t *testing.T) {
	f, _ := newPagerFixture(t, 3, completeStatus, 2)
	cursor := f.page(t, f.request(1, 0, "", "")).Items[0].Cursor
	for name, req := range map[string]CollectionMembershipRequest{
		"first and last":    f.request(2, 2, "", ""),
		"after and before":  f.request(2, 0, cursor, cursor),
		"last with after":   f.request(0, 2, cursor, ""),
		"first with before": f.request(2, 0, "", cursor),
		"negative first":    f.request(-1, 0, "", ""),
		"negative last":     f.request(0, -1, "", ""),
	} {
		_, err := PageCollectionMembership(t.Context(), f.store, req)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument, name)
	}
}

// A continuation keeps reading the evaluation its traversal started on even
// after a newer one is published, while a new traversal moves to the newest.
func TestPageCollectionMembershipPinsContinuationsToTheirEvaluation(t *testing.T) {
	f, members := newPagerFixture(t, 6, completeStatus, 2)
	first := f.page(t, f.request(2, 0, "", ""))
	require.Equal(t, int64(1), first.Evaluation)

	// Evaluation 2 removes the next two members and is published.
	_, err := f.store.ApplyCollectionMembership(t.Context(), datastore.CollectionMembershipBatch{
		CollectionUID: f.collection.UID, Evaluation: 2, Published: 1, Remove: members[2:4],
	})
	require.NoError(t, err)
	f.collection.Status = json.RawMessage(`{"observedGeneration":2,"membershipAttempt":2,"conditions":[{"type":"MembersResolved","status":"True"}],"resolved":{"memberCount":4,"evaluation":2}}`)

	next := f.page(t, f.request(2, 0, first.Items[1].Cursor, ""))
	assert.Equal(t, members[2:4], uidsOf(next), "the pinned continuation still sees the removed members")
	assert.Equal(t, int64(1), next.Evaluation)
	assert.Equal(t, int64(2), next.PublishedEvaluation, "the newer evaluation is reported, not switched to")

	fresh := f.page(t, f.request(10, 0, "", ""))
	assert.Equal(t, int64(2), fresh.Evaluation, "a new traversal starts on the newest published evaluation")
	assert.Len(t, fresh.Items, 4)
	require.NotNil(t, fresh.MemberCount)
	assert.EqualValues(t, 4, *fresh.MemberCount)
	assert.Nil(t, next.MemberCount, "the published count describes only the published evaluation")
}

func TestPageCollectionMembershipDistinguishesPendingStaleAndFailedStates(t *testing.T) {
	for name, tc := range map[string]struct {
		status     string
		generation int64
		state      CollectionMembershipState
		items      int
		evaluated  int64
	}{
		"nothing published": {`{"membershipAttempt":1}`, 2, CollectionMembershipPending, 0, 0},
		"complete":          {completeStatus, 2, CollectionMembershipComplete, 5, 2},
		"selector changed":  {completeStatus, 3, CollectionMembershipStale, 5, 2},
		"evaluation failed": {`{"observedGeneration":2,"membershipAttempt":2,"conditions":[{"type":"MembersResolved","status":"False"}],"resolved":{"memberCount":5,"evaluation":1}}`, 2, CollectionMembershipFailed, 5, 2},
		"failed first time": {`{"membershipAttempt":1,"conditions":[{"type":"MembersResolved","status":"False"}]}`, 2, CollectionMembershipFailed, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newPagerFixture(t, 5, tc.status, tc.generation)
			page := f.page(t, f.request(10, 0, "", ""))
			assert.Equal(t, tc.state, page.State)
			assert.Len(t, page.Items, tc.items, "pending and first-failure traversals serve no partial members")
			assert.Equal(t, tc.evaluated, page.EvaluatedGeneration)
		})
	}
}

func TestPageCollectionMembershipFailsClosedOnBadCursors(t *testing.T) {
	f, _ := newPagerFixture(t, 6, completeStatus, 2)
	cursor := f.page(t, f.request(2, 0, "", "")).Items[1].Cursor

	garbage := f.request(2, 0, "garbage", "")
	_, err := PageCollectionMembership(t.Context(), f.store, garbage)
	require.ErrorIs(t, err, ErrCollectionCursorInvalid)

	expired := f.request(2, 0, cursor, "")
	expired.Now = f.now.Add(CollectionTraversalMaxAge + time.Second)
	_, err = PageCollectionMembership(t.Context(), f.store, expired)
	require.ErrorIs(t, err, ErrCollectionCursorExpired)

	narrowed := f.request(2, 0, cursor, "")
	narrowed.Scope = "scope-b"
	_, err = PageCollectionMembership(t.Context(), f.store, narrowed)
	require.ErrorIs(t, err, ErrCollectionCursorInvalidated)

	recreated := f.request(2, 0, cursor, "")
	recreated.Collection = &datastore.Collection{UID: uuid.NewString(), Namespace: "acme", Name: "summer", Generation: 2, Status: f.collection.Status}
	_, err = PageCollectionMembership(t.Context(), f.store, recreated)
	require.ErrorIs(t, err, ErrCollectionCursorInvalidated)
}

// Readers see which evaluation the count and a new traversal refer to, and
// nothing before the first evaluation is published.
func TestCollectionStatusExposesThePublishedEvaluation(t *testing.T) {
	published := DatastoreCollectionToGraphQL(&datastore.Collection{
		UID: uuid.NewString(), Namespace: "acme", Name: "summer", Status: json.RawMessage(completeStatus),
	})
	require.NotNil(t, published.Status.Resolved.Evaluation)
	assert.EqualValues(t, 1, *published.Status.Resolved.Evaluation)
	assert.EqualValues(t, 8, published.Status.Resolved.MemberCount)

	pending := DatastoreCollectionToGraphQL(&datastore.Collection{
		UID: uuid.NewString(), Namespace: "acme", Name: "summer", Status: json.RawMessage(`{"resolved":{"memberCount":0}}`),
	})
	assert.Nil(t, pending.Status.Resolved.Evaluation)
}
