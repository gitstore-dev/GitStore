// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package testutil

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RunOwnerReferenceFenceContract is the backend-neutral contract for the
// shared attachment/removal fence; memdb and Scylla both run it. The scope's
// namespace and repository must already exist for backends that require it.
func RunOwnerReferenceFenceContract(t *testing.T, store datastore.Datastore, scope datastore.OwnerReferenceScope) {
	t.Helper()
	fence := store.(datastore.OwnerReferenceFence)
	owners := store.(datastore.OwnerReferenceStore)
	ctx := t.Context()

	refs := func(kind, ownerUID string, block bool) json.RawMessage {
		raw, err := json.Marshal([]catalog.OwnerReference{{
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: kind, Name: "owner",
			UID: ownerUID, BlockOwnerDeletion: block, RepositoryID: scope.RepositoryID,
		}})
		require.NoError(t, err)
		return raw
	}
	attach := func(ownerUID, kind string, block bool) (*datastore.Product, error) {
		p := &datastore.Product{
			UID: uuid.NewString(), Namespace: scope.Namespace, RepositoryID: scope.RepositoryID,
			Name: "dep-" + uuid.NewString()[:8], ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
			OwnerReferences: refs(kind, ownerUID, block),
		}
		return p, store.CreateProduct(ctx, p)
	}

	t.Run("attachment before close is seen by the blocker check", func(t *testing.T) {
		owner := uuid.NewString()
		_, err := attach(owner, datastore.OwnerFenceKind, true)
		require.NoError(t, err)
		blocked, err := fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		assert.True(t, blocked)
	})

	t.Run("closed owner rejects new blocking attachment and records nothing", func(t *testing.T) {
		owner := uuid.NewString()
		blocked, err := fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		assert.False(t, blocked)
		rejected, err := attach(owner, datastore.OwnerFenceKind, true)
		require.ErrorIs(t, err, datastore.ErrOwnerFenceClosed)
		require.ErrorIs(t, err, datastore.ErrConflict)
		_, err = store.GetProduct(ctx, rejected.UID)
		require.ErrorIs(t, err, datastore.ErrNotFound)
		has, err := owners.HasBlockingOwnerDependents(ctx, scope, owner)
		require.NoError(t, err)
		assert.False(t, has, "a rejected attachment must not leave a blocker")
		again, err := fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err, "closing is idempotent")
		assert.False(t, again)
	})

	t.Run("attached dependents keep updating and can detach after close", func(t *testing.T) {
		owner := uuid.NewString()
		dependent, err := attach(owner, datastore.OwnerFenceKind, true)
		require.NoError(t, err)
		blocked, err := fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		require.True(t, blocked)

		current, err := store.GetProduct(ctx, dependent.UID)
		require.NoError(t, err)
		expected := current.ResourceVersion
		datastore.AdvanceProductSystemVersion(current)
		current.UpdateTimestamp = time.Now().UTC()
		require.NoError(t, store.UpdateProduct(ctx, current, expected), "an attached dependent is not a new attachment")
		has, err := owners.HasBlockingOwnerDependents(ctx, scope, owner)
		require.NoError(t, err)
		require.True(t, has)

		expected = current.ResourceVersion
		current.OwnerReferences = nil
		datastore.AdvanceProductSystemVersion(current)
		require.NoError(t, store.UpdateProduct(ctx, current, expected), "detachment is never fenced")
		blocked, err = fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		assert.False(t, blocked)
	})

	// An update that newly attaches is a new attachment. Whether the rejected
	// dependent's own record keeps the reference differs by backend (Scylla
	// writes the authoritative row before converging the owner index), but the
	// index the final blocker check reads never records it.
	t.Run("update that newly attaches to a closed owner is rejected and never indexed", func(t *testing.T) {
		owner := uuid.NewString()
		dependent := &datastore.Product{
			UID: uuid.NewString(), Namespace: scope.Namespace, RepositoryID: scope.RepositoryID,
			Name: "upd-" + uuid.NewString()[:8], ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
		}
		require.NoError(t, store.CreateProduct(ctx, dependent))
		blocked, err := fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		require.False(t, blocked)

		current, err := store.GetProduct(ctx, dependent.UID)
		require.NoError(t, err)
		expected := current.ResourceVersion
		current.OwnerReferences = refs(datastore.OwnerFenceKind, owner, true)
		datastore.AdvanceProductSystemVersion(current)
		require.Error(t, store.UpdateProduct(ctx, current, expected))
		has, err := owners.HasBlockingOwnerDependents(ctx, scope, owner)
		require.NoError(t, err)
		assert.False(t, has, "a rejected attachment must not leave a blocker")
		blocked, err = fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		assert.False(t, blocked)
	})

	t.Run("only blocking references to the fenced owner kind are fenced", func(t *testing.T) {
		owner := uuid.NewString()
		_, err := fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		_, err = attach(owner, datastore.OwnerFenceKind, false)
		require.NoError(t, err, "non-blocking attachment never blocks removal")
		_, err = attach(owner, "Repository", true)
		require.NoError(t, err, "other owner kinds keep their existing checks")
	})

	t.Run("release removes the fence record", func(t *testing.T) {
		owner := uuid.NewString()
		_, err := fence.CloseOwner(ctx, scope, owner)
		require.NoError(t, err)
		require.NoError(t, fence.ReleaseOwnerFence(ctx, scope, owner))
		require.NoError(t, fence.ReleaseOwnerFence(ctx, scope, owner), "release is idempotent")
		_, err = attach(owner, datastore.OwnerFenceKind, true)
		require.NoError(t, err)
	})

	// Attachments race one close: whatever order they land in, a close that
	// reports no blockers must have no committed attachment, and none may
	// commit after it returns.
	t.Run("attachment racing close never dangles", func(t *testing.T) {
		const rounds, writers = 8, 6
		for round := 0; round < rounds; round++ {
			owner := uuid.NewString()
			var committed, afterClose atomic.Int32
			var closed atomic.Bool
			start := make(chan struct{})
			var wg sync.WaitGroup
			var blocked bool
			var closeErr error
			for i := 0; i < writers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					for j := 0; j < 3; j++ {
						sawClosed := closed.Load()
						_, err := attach(owner, datastore.OwnerFenceKind, true)
						switch {
						case err == nil:
							committed.Add(1)
							if sawClosed {
								afterClose.Add(1)
							}
						case !assert.ErrorIs(t, err, datastore.ErrOwnerFenceClosed):
							return
						}
					}
				}()
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				blocked, closeErr = fence.CloseOwner(ctx, scope, owner)
				closed.Store(true)
			}()
			close(start)
			wg.Wait()
			require.NoError(t, closeErr)
			assert.Zero(t, afterClose.Load(), "no attachment may commit after the close returned")
			if !blocked {
				assert.Zero(t, committed.Load(), "a close reporting no blockers must not lose a committed dependent")
			}
			has, err := owners.HasBlockingOwnerDependents(ctx, scope, owner)
			require.NoError(t, err)
			assert.Equal(t, committed.Load() > 0, has)
			assert.Equal(t, has, blocked, "the close verdict must match the committed dependents")
		}
	})
}
