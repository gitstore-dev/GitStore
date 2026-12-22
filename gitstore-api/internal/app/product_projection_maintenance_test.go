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

type productMaintenanceStub struct {
	started chan struct{}
	active  atomic.Bool
}

func (s *productMaintenanceStub) MaintainProductListingProjection(ctx context.Context) (bool, error) {
	s.active.Store(true)
	close(s.started)
	<-ctx.Done()
	s.active.Store(false)
	return false, ctx.Err()
}

type productMaintenanceDatastore struct {
	datastore.Datastore
	worker *productMaintenanceStub
	closed atomic.Bool
	unsafe atomic.Bool
}

func (s *productMaintenanceDatastore) ProductProjectionMaintenanceStore() datastore.ProductProjectionMaintenanceStore {
	return s.worker
}

func (s *productMaintenanceDatastore) Close() error {
	s.unsafe.Store(s.worker.active.Load())
	s.closed.Store(true)
	return nil
}

func TestProductProjectionMaintenanceStopsBeforeDatastore(t *testing.T) {
	worker := &productMaintenanceStub{started: make(chan struct{})}
	store := &productMaintenanceDatastore{worker: worker}
	server := &Server{store: store, log: zap.NewNop()}
	server.Start()
	t.Cleanup(server.Close)
	select {
	case <-worker.started:
	case <-time.After(2 * time.Second):
		t.Fatal("Product projection maintenance did not start")
	}
	server.Close()
	require.True(t, store.closed.Load())
	require.False(t, store.unsafe.Load())
}
