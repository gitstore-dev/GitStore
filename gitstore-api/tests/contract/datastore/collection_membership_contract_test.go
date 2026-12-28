// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"sort"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RunCollectionMembershipContract exercises the controller-derived membership
// table: pinned versioned reads, interrupted-attempt convergence, idempotent
// replay and bounded batches and pages.
func RunCollectionMembershipContract(t *testing.T, ds datastore.Datastore) {
	store, ok := ds.(datastore.CollectionMembershipStore)
	require.True(t, ok, "backend implements the membership table")
	ctx := t.Context()

	newCollection := func(t *testing.T) string {
		t.Helper()
		uid := uuid.NewString()
		t.Cleanup(func() { _ = store.DeleteCollectionMembership(ctx, uid) })
		return uid
	}
	applyAfter := func(t *testing.T, collection string, published, evaluation int64, add, remove []string) int {
		t.Helper()
		written, err := store.ApplyCollectionMembership(ctx, datastore.CollectionMembershipBatch{
			CollectionUID: collection, Evaluation: evaluation, Published: published, Add: add, Remove: remove,
		})
		require.NoError(t, err)
		return written
	}
	// rollBackAll runs rollback steps until Done and returns the rows changed
	// and the number of steps, asserting every step stays within the bounds.
	rollBackAll := func(t *testing.T, collection string, published, attempt int64) (changed, steps int) {
		t.Helper()
		after := ""
		for range 10000 {
			step, err := store.RollbackCollectionMembership(ctx, collection, published, attempt, after)
			require.NoError(t, err)
			steps++
			changed += step.RowsChanged
			require.LessOrEqual(t, step.RowsChanged, datastore.CollectionMembershipRollbackScanMax+10, "a step changes a bounded number of rows")
			if step.Done {
				return changed, steps
			}
			require.NotEqual(t, after, step.Next, "an unfinished step advances the cursor")
			after = step.Next
		}
		t.Fatal("rollback did not terminate")
		return 0, 0
	}
	products := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = uuid.NewString()
		}
		return out
	}
	// apply writes a batch of attempt evaluation as if the previous attempt
	// were published, so no rollback runs.
	apply := func(t *testing.T, collection string, evaluation int64, add, remove []string) int {
		t.Helper()
		return applyAfter(t, collection, evaluation-1, evaluation, add, remove)
	}
	// traverse reads every page pinned to evaluation, asserting page bounds.
	traverse := func(t *testing.T, collection string, evaluation int64, limit int) []string {
		t.Helper()
		var all []string
		after := ""
		for range 1000 {
			page, err := store.ListCollectionMembership(ctx, collection, evaluation, after, limit)
			require.NoError(t, err)
			require.LessOrEqual(t, len(page.ProductUIDs), limit)
			all = append(all, page.ProductUIDs...)
			if page.Next == "" {
				return all
			}
			require.NotEmpty(t, page.ProductUIDs)
			after = page.Next
		}
		t.Fatal("traversal did not terminate")
		return nil
	}
	inTraversalOrder := func(uids []string) []string {
		sorted := append([]string(nil), uids...)
		sort.Slice(sorted, func(i, j int) bool { return datastore.CollectionMembershipBefore(sorted[i], sorted[j]) })
		return sorted
	}

	t.Run("pinned reads see only rows valid at the evaluation", func(t *testing.T) {
		collection := newCollection(t)
		p := products(3)
		assert.Equal(t, 2, apply(t, collection, 1, p[:2], nil))
		assert.Equal(t, 2, apply(t, collection, 2, p[2:], p[:1]), "one add and one removal write one row each")

		assert.ElementsMatch(t, p[:2], traverse(t, collection, 1, 10))
		assert.ElementsMatch(t, p[1:], traverse(t, collection, 2, 10))
		assert.ElementsMatch(t, p[1:], traverse(t, collection, datastore.CollectionMembershipLatest, 10))
		assert.ElementsMatch(t, p[1:], traverse(t, collection, 5, 10), "a later pin sees the newest state")
	})

	t.Run("traversal is ordered by bucket then uid and pages are bounded", func(t *testing.T) {
		collection := newCollection(t)
		p := products(600)
		for start := 0; start < len(p); start += datastore.CollectionMembershipPageMax {
			end := min(start+datastore.CollectionMembershipPageMax, len(p))
			apply(t, collection, 1, p[start:end], nil)
		}
		want := inTraversalOrder(p)
		assert.Equal(t, want, traverse(t, collection, 1, datastore.CollectionMembershipPageMax))
		assert.Equal(t, want, traverse(t, collection, 1, 7), "a small page size yields the same order")
	})

	t.Run("an older pinned reader still sees a Product removed and re-added later", func(t *testing.T) {
		collection := newCollection(t)
		p := products(1)
		apply(t, collection, 1, p, nil)
		apply(t, collection, 2, nil, p)
		apply(t, collection, 3, p, nil)

		assert.Equal(t, p, traverse(t, collection, 1, 5))
		assert.Empty(t, traverse(t, collection, 2, 5))
		assert.Equal(t, p, traverse(t, collection, 3, 5))
	})

	t.Run("an unpublished attempt is invisible to published pins and converges on the next", func(t *testing.T) {
		collection := newCollection(t)
		p := products(4)
		apply(t, collection, 1, p[:3], nil) // published
		// Attempt 2 writes part of its changes and is interrupted: it added
		// p[3] and removed p[0], and never published.
		apply(t, collection, 2, p[3:], p[:1])
		assert.ElementsMatch(t, p[:3], traverse(t, collection, 1, 10), "readers pinned to the published number see no part of attempt 2")

		// Attempt 3 re-derives: the expected set is p[0], p[1], p[2], and it
		// diffs against the latest table state, not the published one.
		latest := traverse(t, collection, datastore.CollectionMembershipLatest, 10)
		assert.ElementsMatch(t, []string{p[1], p[2], p[3]}, latest)
		apply(t, collection, 3, []string{p[0]}, []string{p[3]})

		assert.ElementsMatch(t, p[:3], traverse(t, collection, 3, 10))
		assert.ElementsMatch(t, p[:3], traverse(t, collection, datastore.CollectionMembershipLatest, 10))
		assert.ElementsMatch(t, p[:3], traverse(t, collection, 1, 10), "the published number still reads as before")
	})

	t.Run("replay and late attempts are idempotent", func(t *testing.T) {
		collection := newCollection(t)
		p := products(2)
		assert.Equal(t, 2, apply(t, collection, 1, p, nil))
		assert.Zero(t, apply(t, collection, 1, p, nil), "replaying an attempt writes nothing")
		assert.Equal(t, 1, apply(t, collection, 2, nil, p[:1]))
		assert.Zero(t, apply(t, collection, 2, nil, p[:1]), "replaying a removal writes nothing")
		assert.Zero(t, apply(t, collection, 2, nil, products(1)), "removing a non-member writes nothing")

		// A late attempt 1 must not undo attempt 3's re-add or removal.
		apply(t, collection, 3, p[:1], nil)
		assert.Zero(t, apply(t, collection, 1, nil, p[:1]), "a removal of an older attempt skips a newer row")
		assert.ElementsMatch(t, p, traverse(t, collection, datastore.CollectionMembershipLatest, 10))
	})

	t.Run("rollback removes abandoned adds, reopens abandoned removals and keeps published rows", func(t *testing.T) {
		collection := newCollection(t)
		p := products(7)
		apply(t, collection, 1, p[:4], nil)    // published at 1
		apply(t, collection, 2, nil, p[3:4])   // published at 2: p[3] leaves
		apply(t, collection, 3, p[4:6], p[:1]) // abandoned: adds p[4], p[5], removes p[0]
		apply(t, collection, 4, p[6:], p[1:2]) // abandoned too: adds p[6], removes p[1]
		published := []string{p[0], p[1], p[2]}
		assert.ElementsMatch(t, published, traverse(t, collection, 2, 10), "abandoned attempts are invisible to the published pin")

		changed, _ := rollBackAll(t, collection, 2, 5)
		assert.Equal(t, 5, changed, "three adds deleted and two removals reopened")
		assert.ElementsMatch(t, published, traverse(t, collection, datastore.CollectionMembershipLatest, 10))
		assert.ElementsMatch(t, published, traverse(t, collection, 5, 10), "the next attempt starts from the published state")
		assert.ElementsMatch(t, p[:4], traverse(t, collection, 1, 10), "rows at or below the published evaluation keep their history")
		assert.ElementsMatch(t, published, traverse(t, collection, 2, 10))

		again, _ := rollBackAll(t, collection, 2, 5)
		assert.Zero(t, again, "replaying the rollback changes nothing")
		assert.Zero(t, apply(t, collection, 5, nil, nil))
	})

	t.Run("rollback never touches rows at the new attempt or beyond", func(t *testing.T) {
		collection := newCollection(t)
		p := products(4)
		apply(t, collection, 1, p[:2], nil)  // published
		apply(t, collection, 2, p[2:3], nil) // abandoned
		// Attempt 4 adds p[3] and removes p[0] before and during its rollback.
		assert.Equal(t, 2, applyAfter(t, collection, 1, 4, p[3:], p[:1]))
		changed, _ := rollBackAll(t, collection, 1, 4)
		assert.Equal(t, 1, changed, "only the abandoned add of attempt 2 is rolled back")
		assert.ElementsMatch(t, []string{p[1], p[3]}, traverse(t, collection, 4, 10), "attempt 4's own rows survive")
		assert.ElementsMatch(t, p[:2], traverse(t, collection, 1, 10))
		// A row of a later attempt is outside (published, attempt) too.
		apply(t, collection, 6, p[2:3], nil)
		changed, _ = rollBackAll(t, collection, 1, 4)
		assert.Zero(t, changed)
		assert.ElementsMatch(t, []string{p[1], p[2], p[3]}, traverse(t, collection, 6, 10))
	})

	t.Run("a batch rolls back the Products it touches before planning", func(t *testing.T) {
		collection := newCollection(t)
		p := products(3)
		apply(t, collection, 1, p, nil)     // published
		apply(t, collection, 2, nil, p[:1]) // abandoned removal of p[0]
		apply(t, collection, 2, products(1), nil)
		// Attempt 3 wants p[0] to stay and p[1] removed: the abandoned
		// removal is reopened (one row), the removal is written (one row),
		// and the add of p[0] finds an open member and writes nothing more.
		assert.Equal(t, 2, applyAfter(t, collection, 1, 3, p[:1], p[1:2]))
		rollBackAll(t, collection, 1, 3)
		assert.ElementsMatch(t, []string{p[0], p[2]}, traverse(t, collection, 3, 10))
		assert.ElementsMatch(t, p, traverse(t, collection, 1, 10))
	})

	t.Run("rollback is bounded per step and continues from its cursor", func(t *testing.T) {
		collection := newCollection(t)
		kept := products(3)
		apply(t, collection, 1, kept, nil)
		abandoned := products(3 * datastore.CollectionMembershipPageMax)
		for start := 0; start < len(abandoned); start += datastore.CollectionMembershipPageMax {
			apply(t, collection, 2, abandoned[start:start+datastore.CollectionMembershipPageMax], nil)
		}
		changed, steps := rollBackAll(t, collection, 1, 3)
		assert.Equal(t, len(abandoned), changed)
		assert.Greater(t, steps, 2, "the scan is spread over several bounded steps")
		assert.ElementsMatch(t, kept, traverse(t, collection, datastore.CollectionMembershipLatest, 50))
	})

	t.Run("rollback rejects an attempt that does not follow the published evaluation", func(t *testing.T) {
		collection := newCollection(t)
		_, err := store.RollbackCollectionMembership(ctx, collection, 3, 3, "")
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		_, err = store.RollbackCollectionMembership(ctx, "", 0, 3, "")
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		step, err := store.RollbackCollectionMembership(ctx, collection, 0, 3, "")
		require.NoError(t, err)
		assert.True(t, step.Done, "an empty Collection has nothing to roll back")
	})

	t.Run("collections are isolated and cleanup is idempotent", func(t *testing.T) {
		first, second := newCollection(t), newCollection(t)
		p := products(2)
		apply(t, first, 1, p, nil)
		apply(t, second, 1, p[:1], nil)
		require.NoError(t, store.DeleteCollectionMembership(ctx, first))
		require.NoError(t, store.DeleteCollectionMembership(ctx, first))
		assert.Empty(t, traverse(t, first, datastore.CollectionMembershipLatest, 10))
		assert.Equal(t, p[:1], traverse(t, second, datastore.CollectionMembershipLatest, 10))
	})

	// traverseBack reads every page backwards from the end, prepending each
	// page, so the result is in traversal order like a forward walk.
	traverseBack := func(t *testing.T, collection string, evaluation int64, limit int) []string {
		t.Helper()
		var all []string
		before := ""
		for range 1000 {
			page, err := store.ListCollectionMembershipBefore(ctx, collection, evaluation, before, limit)
			require.NoError(t, err)
			require.LessOrEqual(t, len(page.ProductUIDs), limit)
			all = append(append([]string{}, page.ProductUIDs...), all...)
			if page.Next == "" {
				return all
			}
			require.NotEmpty(t, page.ProductUIDs)
			require.Equal(t, page.ProductUIDs[0], page.Next, "the backward cursor is the page's first member")
			before = page.Next
		}
		require.Fail(t, "backward traversal did not terminate")
		return nil
	}

	t.Run("backward pages walk the same members in the same order and honour the pin", func(t *testing.T) {
		collection := newCollection(t)
		p := products(600)
		for start := 0; start < len(p); start += datastore.CollectionMembershipPageMax {
			end := min(start+datastore.CollectionMembershipPageMax, len(p))
			apply(t, collection, 1, p[start:end], nil)
		}
		want := inTraversalOrder(p)
		assert.Equal(t, want, traverseBack(t, collection, 1, datastore.CollectionMembershipPageMax))
		assert.Equal(t, want, traverseBack(t, collection, 1, 7), "a small page size yields the same order")

		apply(t, collection, 2, nil, p[:100])
		assert.Equal(t, want, traverseBack(t, collection, 1, 50), "a reader pinned before the removal still sees all members")
		assert.Len(t, traverseBack(t, collection, 2, 50), 500)

		// A backward page from the middle ends exactly before the cursor.
		page, err := store.ListCollectionMembershipBefore(ctx, collection, 1, want[300], 10)
		require.NoError(t, err)
		assert.Equal(t, want[290:300], page.ProductUIDs)
		assert.Equal(t, want[290], page.Next)
		first, err := store.ListCollectionMembershipBefore(ctx, collection, 1, want[3], 10)
		require.NoError(t, err)
		assert.Equal(t, want[:3], first.ProductUIDs)
		assert.Empty(t, first.Next, "nothing precedes the first member")
		empty := newCollection(t)
		none, err := store.ListCollectionMembershipBefore(ctx, empty, 1, "", 10)
		require.NoError(t, err)
		assert.Empty(t, none.ProductUIDs)
		assert.Empty(t, none.Next)
	})

	t.Run("invalid and unbounded requests are rejected", func(t *testing.T) {
		collection := newCollection(t)
		p := products(2)
		for name, batch := range map[string]datastore.CollectionMembershipBatch{
			"no collection":      {Evaluation: 1, Add: p},
			"evaluation zero":    {CollectionUID: collection, Evaluation: 0, Add: p},
			"latest sentinel":    {CollectionUID: collection, Evaluation: datastore.CollectionMembershipLatest, Add: p},
			"empty product uid":  {CollectionUID: collection, Evaluation: 1, Add: []string{""}},
			"add and remove":     {CollectionUID: collection, Evaluation: 1, Add: p[:1], Remove: p[:1]},
			"oversized batch":    {CollectionUID: collection, Evaluation: 1, Add: products(datastore.CollectionMembershipPageMax + 1)},
			"split oversized":    {CollectionUID: collection, Evaluation: 1, Add: products(200), Remove: products(51)},
			"empty remove entry": {CollectionUID: collection, Evaluation: 1, Remove: []string{""}},
		} {
			_, err := store.ApplyCollectionMembership(ctx, batch)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument, name)
		}
		assert.Empty(t, traverse(t, collection, datastore.CollectionMembershipLatest, 10), "a rejected batch writes nothing")

		for name, read := range map[string]struct {
			collection string
			evaluation int64
			limit      int
		}{
			"no collection":   {"", 1, 10},
			"evaluation zero": {collection, 0, 10},
			"zero limit":      {collection, 1, 0},
			"unbounded limit": {collection, 1, datastore.CollectionMembershipPageMax + 1},
		} {
			_, err := store.ListCollectionMembership(ctx, read.collection, read.evaluation, "", read.limit)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument, name)
			_, err = store.ListCollectionMembershipBefore(ctx, read.collection, read.evaluation, "", read.limit)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument, name+" (backward)")
		}
	})
}
