// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type serviceAccountProjectionMaintenanceStub struct {
	calls    atomic.Int64
	active   atomic.Bool
	started  chan int
	deadline chan time.Time
	fail     bool
	err      error
	block    bool
	result   datastore.ServiceAccountProjectionMaintenanceResult
}

func (s *serviceAccountProjectionMaintenanceStub) MaintainServiceAccountProjections(ctx context.Context, size int) (datastore.ServiceAccountProjectionMaintenanceResult, error) {
	call := s.calls.Add(1)
	if s.err != nil && call == 1 {
		return s.result, s.err
	}
	if s.fail && call == 1 {
		return datastore.ServiceAccountProjectionMaintenanceResult{}, errors.New("temporary failure")
	}
	if s.block {
		s.active.Store(true)
	}
	if s.started != nil {
		s.started <- size
	}
	if s.deadline != nil {
		deadline, ok := ctx.Deadline()
		if ok {
			s.deadline <- deadline
		}
	}
	if s.block {
		<-ctx.Done()
		s.active.Store(false)
		return s.result, ctx.Err()
	}
	return s.result, nil
}

type serviceAccountProjectionMaintenanceDatastore struct {
	datastore.Datastore
	maintenance *serviceAccountProjectionMaintenanceStub
	closed      atomic.Bool
	unsafeClose atomic.Bool
}

type serviceAccountProjectionMaintenanceRewindStub struct {
	calls atomic.Int64
}

func (s *serviceAccountProjectionMaintenanceRewindStub) MaintainServiceAccountProjections(ctx context.Context, _ int) (datastore.ServiceAccountProjectionMaintenanceResult, error) {
	switch s.calls.Add(1) {
	case 1:
		return datastore.ServiceAccountProjectionMaintenanceResult{ProgressSaved: true}, datastore.ErrServiceAccountProjectionCursorRewound
	case 2:
		return datastore.ServiceAccountProjectionMaintenanceResult{ProgressSaved: true}, fmt.Errorf("private rewind details: %w", datastore.ErrServiceAccountProjectionCursorRewound)
	case 3:
		return datastore.ServiceAccountProjectionMaintenanceResult{ProgressSaved: true}, errors.New("private ordinary error details")
	default:
		<-ctx.Done()
		return datastore.ServiceAccountProjectionMaintenanceResult{}, ctx.Err()
	}
}

func (s *serviceAccountProjectionMaintenanceDatastore) ServiceAccountProjectionMaintenanceStore() datastore.ServiceAccountProjectionMaintenanceStore {
	return s.maintenance
}

func (s *serviceAccountProjectionMaintenanceDatastore) Close() error {
	s.unsafeClose.Store(s.maintenance.active.Load())
	s.closed.Store(true)
	return nil
}

func TestServiceAccountProjectionMaintenanceStopsBeforeDatastore(t *testing.T) {
	worker := &serviceAccountProjectionMaintenanceStub{
		started: make(chan int, 1), deadline: make(chan time.Time, 1), block: true,
	}
	store := &serviceAccountProjectionMaintenanceDatastore{maintenance: worker}
	server := &Server{store: store, log: zap.NewNop()}
	server.Start()
	t.Cleanup(server.Close)

	select {
	case size := <-worker.started:
		require.Equal(t, 8, size)
	case <-time.After(2 * time.Second):
		t.Fatal("API lifecycle did not start ServiceAccount maintenance")
	}
	select {
	case deadline := <-worker.deadline:
		require.WithinDuration(t, time.Now().Add(5*time.Second), deadline, 100*time.Millisecond)
	case <-time.After(time.Second):
		t.Fatal("maintenance did not set a bounded operation deadline")
	}
	server.Close()
	require.EqualValues(t, 1, worker.calls.Load())
	require.True(t, store.closed.Load())
	require.False(t, store.unsafeClose.Load())
}

func TestServiceAccountProjectionMaintenanceRetriesWithoutRestart(t *testing.T) {
	worker := &serviceAccountProjectionMaintenanceStub{started: make(chan int, 1), fail: true, block: true}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runServiceAccountProjectionMaintenance(ctx, worker, zap.NewNop())
	}()
	select {
	case <-worker.started:
		require.EqualValues(t, 2, worker.calls.Load())
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("failed maintenance did not retry")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("maintenance ignored cancellation")
	}
	require.False(t, worker.active.Load())
}

func TestServiceAccountProjectionMaintenanceReportsRecurringSweep(t *testing.T) {
	worker := &serviceAccountProjectionMaintenanceStub{
		started: make(chan int, 1),
		result: datastore.ServiceAccountProjectionMaintenanceResult{
			Scanned: 3, Repaired: 1, Conflicts: 1, Complete: true, ProgressSaved: true,
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	core, observed := observer.New(zap.InfoLevel)
	go func() {
		defer close(done)
		runServiceAccountProjectionMaintenance(ctx, worker, zap.New(core))
	}()
	select {
	case size := <-worker.started:
		require.Equal(t, 8, size)
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("maintenance did not begin a sweep")
	}
	require.Eventually(t, func() bool {
		return observed.FilterMessage("ServiceAccount projection maintenance sweep complete; repeating discovery from the first page").Len() == 1
	}, time.Second, 10*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("maintenance ignored cancellation after a completed sweep")
	}
	entry := observed.FilterMessage("ServiceAccount projection maintenance sweep complete; repeating discovery from the first page").All()[0]
	require.EqualValues(t, 3, entry.ContextMap()["scanned"])
	require.EqualValues(t, 1, entry.ContextMap()["repaired"])
	require.EqualValues(t, 1, entry.ContextMap()["conflicts"])
}

func TestServiceAccountProjectionMaintenanceReportsRepeatedRewindsSafely(t *testing.T) {
	worker := &serviceAccountProjectionMaintenanceRewindStub{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	core, observed := observer.New(zap.WarnLevel)
	go func() {
		defer close(done)
		runServiceAccountProjectionMaintenance(ctx, worker, zap.New(core))
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	const rewindMessage = "ServiceAccount projection maintenance reset cursor; restarting discovery from the first page"
	const errorMessage = "ServiceAccount projection maintenance failed; retrying"
	require.Eventually(t, func() bool {
		return observed.Len() >= 3
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 2, observed.FilterMessage(rewindMessage).Len())
	require.Equal(t, 1, observed.FilterMessage(errorMessage).Len())
	for _, entry := range observed.All() {
		if entry.Message == rewindMessage {
			require.Empty(t, entry.Context)
		} else {
			require.Equal(t, map[string]interface{}{"error_category": "transient"}, entry.ContextMap())
		}
		require.NotContains(t, entry.Message, "private")
	}
}

func TestServiceAccountProjectionMaintenanceClassifiesErrorsSafely(t *testing.T) {
	const privateDetails = "password=super-secret db=private_keyspace id=private-account"
	cases := []struct {
		name     string
		err      error
		category string
	}{
		{"incompatible state", datastore.ErrServiceAccountProjectionIncompatibleState, "incompatible_state"},
		{"wrapped incompatible state", fmt.Errorf("%s: %w", privateDetails, datastore.ErrServiceAccountProjectionIncompatibleState), "incompatible_state"},
		{"permission denied", datastore.ErrServiceAccountProjectionPermissionDenied, "permission_denied"},
		{"wrapped permission denied", fmt.Errorf("%s: %w", privateDetails, datastore.ErrServiceAccountProjectionPermissionDenied), "permission_denied"},
		{"repair required", fmt.Errorf("%s: %w", privateDetails, datastore.ErrRepairRequired), "transient"},
		{"timeout", fmt.Errorf("%s: %w", privateDetails, context.DeadlineExceeded), "transient"},
		{"unclassified", errors.New(privateDetails), "transient"},
		{"classification text is not a sentinel", errors.New(privateDetails + ": " + datastore.ErrServiceAccountProjectionPermissionDenied.Error() + ": " + datastore.ErrServiceAccountProjectionIncompatibleState.Error()), "transient"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			worker := &serviceAccountProjectionMaintenanceStub{err: tc.err, block: true}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			core, observed := observer.New(zap.WarnLevel)
			go func() {
				defer close(done)
				runServiceAccountProjectionMaintenance(ctx, worker, zap.New(core))
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(time.Second):
					t.Error("maintenance ignored cancellation")
				}
			})
			require.Eventually(t, func() bool {
				return observed.Len() == 1
			}, time.Second, 10*time.Millisecond)
			entry := observed.All()[0]
			require.Equal(t, "ServiceAccount projection maintenance failed; retrying", entry.Message)
			require.Equal(t, map[string]interface{}{"error_category": tc.category}, entry.ContextMap())
			require.Len(t, entry.Context, 1)
			require.Equal(t, zap.String("error_category", tc.category), entry.Context[0])
			require.Contains(t, []string{"incompatible_state", "permission_denied", "transient"}, entry.Context[0].String)
			for _, privateValue := range []string{"password", "super-secret", "private_keyspace", "private-account"} {
				require.NotContains(t, fmt.Sprint(entry), privateValue)
			}
		})
	}
}
