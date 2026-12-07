// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type categoryMaintenanceFunc func(context.Context, int) (datastore.CategoryAncestorProjectionMaintenanceResult, error)

func (f categoryMaintenanceFunc) MaintainCategoryAncestorIndex(ctx context.Context, size int) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	return f(ctx, size)
}

type categoryMaintenanceDatastore struct {
	datastore.Datastore
	maintenance datastore.CategoryAncestorProjectionMaintenanceStore
	closed      chan struct{}
}

func (s *categoryMaintenanceDatastore) CategoryAncestorProjectionMaintenanceStore() datastore.CategoryAncestorProjectionMaintenanceStore {
	return s.maintenance
}

func (s *categoryMaintenanceDatastore) Close() error {
	close(s.closed)
	return nil
}

func TestCategoryMaintenanceLifecycle(t *testing.T) {
	started := make(chan struct{})
	store := &categoryMaintenanceDatastore{closed: make(chan struct{})}
	store.maintenance = categoryMaintenanceFunc(func(ctx context.Context, size int) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
		require.Equal(t, 8, size)
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.WithinDuration(t, time.Now().Add(5*time.Second), deadline, time.Second)
		close(started)
		<-ctx.Done()
		return datastore.CategoryAncestorProjectionMaintenanceResult{}, ctx.Err()
	})
	server := &Server{store: store, log: zap.NewNop()}
	server.Start()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("maintenance did not start")
	}
	server.Close()
	select {
	case <-store.closed:
	default:
		t.Fatal("datastore was not closed after worker exited")
	}
}

func TestCategoryMaintenanceTimeoutDefersDatastoreClose(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	store := &categoryMaintenanceDatastore{closed: make(chan struct{})}
	store.maintenance = categoryMaintenanceFunc(func(ctx context.Context, _ int) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
		close(started)
		<-ctx.Done()
		<-release
		return datastore.CategoryAncestorProjectionMaintenanceResult{}, ctx.Err()
	})
	server := &Server{store: store, log: zap.NewNop()}
	server.Start()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		server.Close()
		t.Fatal("maintenance did not start")
	}
	server.Close()
	select {
	case <-store.closed:
		t.Fatal("datastore closed while maintenance was active")
	default:
	}
	close(release)
	select {
	case <-store.closed:
	case <-time.After(time.Second):
		t.Fatal("datastore was not closed after worker exited")
	}
}

func TestCategoryMaintenanceSkipsMissingCapability(t *testing.T) {
	store := &categoryMaintenanceDatastore{closed: make(chan struct{})}
	server := &Server{store: store, log: zap.NewNop()}
	server.Start()
	require.Nil(t, server.categoryAncestorProjectionMaintenanceDone)
	server.Close()
	select {
	case <-store.closed:
	default:
		t.Fatal("datastore was not closed")
	}
}

func TestCategoryMaintenanceRetriesAndClassifiesErrors(t *testing.T) {
	for _, tc := range []struct {
		name, category string
		err            error
	}{
		{"repair with conflict", "repair_required", errors.Join(datastore.ErrConflict, datastore.ErrRepairRequired)},
		{"invalid page size", "invalid_argument", datastore.ErrInvalidArgument},
		{"transport", "transient", errors.New("private transport detail")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			retried := make(chan struct{})
			store := categoryMaintenanceFunc(func(ctx context.Context, _ int) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
				if calls.Add(1) == 1 {
					return datastore.CategoryAncestorProjectionMaintenanceResult{}, tc.err
				}
				close(retried)
				<-ctx.Done()
				return datastore.CategoryAncestorProjectionMaintenanceResult{}, ctx.Err()
			})
			core, logs := observer.New(zap.DebugLevel)
			done := make(chan struct{})
			go func() { defer close(done); runCategoryAncestorProjectionMaintenance(ctx, store, zap.New(core)) }()
			select {
			case <-retried:
			case <-time.After(3 * time.Second):
				cancel()
				<-done
				t.Fatal("maintenance did not retry")
			}
			cancel()
			<-done
			entries := logs.FilterMessage("Category ancestor projection maintenance failed; retrying").All()
			require.Len(t, entries, 1)
			require.Equal(t, tc.category, entries[0].ContextMap()["error_category"])
			require.NotContains(t, entries[0].ContextMap(), "error")
		})
	}
}

func TestCategoryMaintenanceSweepWaitIsCancellable(t *testing.T) {
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	store := categoryMaintenanceFunc(func(context.Context, int) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
		close(started)
		return datastore.CategoryAncestorProjectionMaintenanceResult{SweepDone: true}, nil
	})
	done := make(chan struct{})
	go func() { defer close(done); runCategoryAncestorProjectionMaintenance(ctx, store, zap.NewNop()) }()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("sweep wait ignored cancellation")
	}
}
