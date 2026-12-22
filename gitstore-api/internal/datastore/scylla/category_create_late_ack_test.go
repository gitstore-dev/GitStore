// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
)

func TestCategoryCreateLateAuthorityCommitRetainsReservations(t *testing.T) {
	store := &scyllaDatastore{mutations: newMutationExecutor(nil)}
	lostAck := errors.New("authority acknowledgement lost")
	var name, uid, authority, ownerCalled, authorityUndone, launched bool
	commit := make(chan struct{})
	committed := make(chan struct{})
	var release sync.Once
	releaseCommit := func() { release.Do(func() { close(commit) }) }
	defer func() {
		if launched {
			releaseCommit()
			<-committed
		}
	}()

	reservation := func(present *bool) mutationAction {
		return mutationAction{
			Apply:      func(context.Context) error { *present = true; return nil },
			Compensate: func(context.Context) error { *present = false; return nil },
		}
	}
	err := store.executeCategoryCreation(context.Background(),
		reservation(&name), reservation(&uid),
		mutationAction{
			Step: datastore.MutationStep{Action: "write-authoritative"},
			Apply: func(context.Context) error {
				// The outstanding write completes only after this call returns.
				launched = true
				go func() {
					<-commit
					authority = true
					close(committed)
				}()
				return lostAck
			},
			Compensate: func(context.Context) error { authorityUndone = true; return nil },
		},
		mutationAction{Apply: func(context.Context) error { ownerCalled = true; return nil }},
	)
	require.ErrorIs(t, err, lostAck)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.True(t, name)
	require.True(t, uid)
	require.False(t, ownerCalled)
	select {
	case <-committed:
		t.Fatal("authority completed before the interrupted call returned")
	default:
	}
	releaseCommit()
	<-committed
	require.True(t, authority)
	require.True(t, name)
	require.True(t, uid)
	require.False(t, ownerCalled)
	require.False(t, authorityUndone)
}
