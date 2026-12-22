// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type namespaceProjectionMaintenanceStub struct {
	calls   atomic.Int64
	active  atomic.Bool
	started chan struct{}
}

func (s *namespaceProjectionMaintenanceStub) MaintainNamespaceBucketProjection(ctx context.Context) (bool, error) {
	s.calls.Add(1)
	s.active.Store(true)
	close(s.started)
	<-ctx.Done()
	s.active.Store(false)
	return false, ctx.Err()
}

type namespaceProjectionMaintenanceDatastore struct {
	datastore.Datastore
	maintenance *namespaceProjectionMaintenanceStub
	closed      atomic.Bool
	unsafeClose atomic.Bool
}

func (s *namespaceProjectionMaintenanceDatastore) NamespaceBucketProjectionMaintenanceStore() datastore.NamespaceBucketProjectionMaintenanceStore {
	return s.maintenance
}

func (s *namespaceProjectionMaintenanceDatastore) Close() error {
	s.unsafeClose.Store(s.maintenance.active.Load())
	s.closed.Store(true)
	return nil
}

func TestNamespaceBucketMaintenanceStopsBeforeDatastore(t *testing.T) {
	worker := &namespaceProjectionMaintenanceStub{started: make(chan struct{})}
	store := &namespaceProjectionMaintenanceDatastore{maintenance: worker}
	server := &Server{store: store, log: zap.NewNop()}
	server.Start()
	t.Cleanup(server.Close)

	select {
	case <-worker.started:
	case <-time.After(2 * time.Second):
		t.Fatal("API lifecycle did not start Namespace bucket maintenance")
	}

	server.Close()
	require.EqualValues(t, 1, worker.calls.Load())
	require.True(t, store.closed.Load())
	require.False(t, store.unsafeClose.Load(), "the worker must exit before its database is closed")
}
