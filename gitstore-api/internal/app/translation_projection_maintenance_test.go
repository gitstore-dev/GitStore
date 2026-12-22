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

type translationProjectionMaintenanceStub struct {
	started chan struct{}
	active  atomic.Bool
}

func (s *translationProjectionMaintenanceStub) MaintainTranslationProjections(ctx context.Context) (bool, error) {
	s.active.Store(true)
	close(s.started)
	<-ctx.Done()
	s.active.Store(false)
	return false, ctx.Err()
}

type translationProjectionMaintenanceDatastore struct {
	datastore.Datastore
	maintenance *translationProjectionMaintenanceStub
	unsafeClose atomic.Bool
}

func (s *translationProjectionMaintenanceDatastore) TranslationProjectionMaintenanceStore() datastore.TranslationProjectionMaintenanceStore {
	return s.maintenance
}

func (s *translationProjectionMaintenanceDatastore) Close() error {
	s.unsafeClose.Store(s.maintenance.active.Load())
	return nil
}

func TestTranslationProjectionMaintenanceStopsBeforeDatastore(t *testing.T) {
	worker := &translationProjectionMaintenanceStub{started: make(chan struct{})}
	store := &translationProjectionMaintenanceDatastore{maintenance: worker}
	server := &Server{store: store, log: zap.NewNop()}
	server.Start()
	select {
	case <-worker.started:
	case <-time.After(2 * time.Second):
		t.Fatal("API lifecycle did not start Translation index maintenance")
	}
	server.Close()
	require.False(t, store.unsafeClose.Load())
}
