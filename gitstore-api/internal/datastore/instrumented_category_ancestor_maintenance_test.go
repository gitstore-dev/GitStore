// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"context"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/stretchr/testify/require"
)

type categoryRecoveryBackend struct {
	datastore.Datastore
	maintenance datastore.CategoryAncestorProjectionMaintenanceStore
	namespace   string
	epoch       string
	err         error
}

func (s *categoryRecoveryBackend) CategoryAncestorProjectionMaintenanceStore() datastore.CategoryAncestorProjectionMaintenanceStore {
	return s.maintenance
}

func (s *categoryRecoveryBackend) BeginCategoryAncestorRead(_ context.Context, namespace string) (string, error) {
	s.namespace = namespace
	return s.epoch, s.err
}

func (s *categoryRecoveryBackend) ValidateCategoryAncestorRead(_ context.Context, namespace, epoch string) error {
	s.namespace, s.epoch = namespace, epoch
	return s.err
}

type categoryRecoveryMaintenance struct {
	ctx    context.Context
	size   int
	result datastore.CategoryAncestorProjectionMaintenanceResult
	err    error
}

type categoryRecoveryWithoutReadiness struct {
	datastore.Datastore
	maintenance datastore.CategoryAncestorProjectionMaintenanceStore
}

func (s *categoryRecoveryWithoutReadiness) CategoryAncestorProjectionMaintenanceStore() datastore.CategoryAncestorProjectionMaintenanceStore {
	return s.maintenance
}

func (s *categoryRecoveryMaintenance) MaintainCategoryAncestorIndex(ctx context.Context, size int) (datastore.CategoryAncestorProjectionMaintenanceResult, error) {
	s.ctx, s.size = ctx, size
	return s.result, s.err
}

func TestInstrumentedCategoryRecovery(t *testing.T) {
	ctx := t.Context()
	maintenance := &categoryRecoveryMaintenance{
		result: datastore.CategoryAncestorProjectionMaintenanceResult{Scanned: 3, Repaired: 2, ProgressSaved: true},
		err:    datastore.ErrRepairRequired,
	}
	backend := &categoryRecoveryBackend{maintenance: maintenance, epoch: "epoch-1", err: datastore.ErrProjectionNotReady}
	wrapped, _, registry := newTestInstrumented(t, backend)
	capable := wrapped.(datastore.CategoryAncestorProjectionMaintenanceCapable)
	result, err := capable.CategoryAncestorProjectionMaintenanceStore().MaintainCategoryAncestorIndex(ctx, 8)
	require.Equal(t, maintenance.result, result)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Equal(t, ctx, maintenance.ctx)
	require.Equal(t, 8, maintenance.size)
	readiness := wrapped.(datastore.CategoryAncestorIndexReadiness)
	epoch, err := readiness.BeginCategoryAncestorRead(ctx, "shop")
	require.Equal(t, "epoch-1", epoch)
	require.Equal(t, "shop", backend.namespace)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	err = readiness.ValidateCategoryAncestorRead(ctx, "other", "epoch-2")
	require.Equal(t, "other", backend.namespace)
	require.Equal(t, "epoch-2", backend.epoch)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	for _, operation := range []string{"MaintainCategoryAncestorIndex", "BeginCategoryAncestorRead", "ValidateCategoryAncestorRead"} {
		require.EqualValues(t, 1, histogramObservationCount(t, registry, operation, "test-backend"))
		require.EqualValues(t, 1, counterValue(t, registry, operation, "test-backend"))
	}
	backend.err = nil
	maintenance.err = nil
	_, err = capable.CategoryAncestorProjectionMaintenanceStore().MaintainCategoryAncestorIndex(ctx, 8)
	require.NoError(t, err)
	_, err = readiness.BeginCategoryAncestorRead(ctx, "shop")
	require.NoError(t, err)
	require.NoError(t, readiness.ValidateCategoryAncestorRead(ctx, "shop", "epoch-2"))
	for _, operation := range []string{"MaintainCategoryAncestorIndex", "BeginCategoryAncestorRead", "ValidateCategoryAncestorRead"} {
		require.EqualValues(t, 2, histogramObservationCount(t, registry, operation, "test-backend"))
		require.EqualValues(t, 1, counterValue(t, registry, operation, "test-backend"))
	}
}

func TestInstrumentedCategoryRecoveryUnsupportedBackend(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	for _, backend := range []datastore.Datastore{store, &stubDatastore{}, &categoryRecoveryBackend{}} {
		wrapped, _, _ := newTestInstrumented(t, backend)
		require.Nil(t, wrapped.(datastore.CategoryAncestorProjectionMaintenanceCapable).CategoryAncestorProjectionMaintenanceStore())
		if _, supported := backend.(datastore.CategoryAncestorIndexReadiness); !supported {
			readiness := wrapped.(datastore.CategoryAncestorIndexReadiness)
			epoch, err := readiness.BeginCategoryAncestorRead(t.Context(), "shop")
			require.NoError(t, err)
			require.Empty(t, epoch)
			require.NoError(t, readiness.ValidateCategoryAncestorRead(t.Context(), "shop", epoch))
		}
	}
}

func TestInstrumentedCategoryRecoveryRequiresReadFencing(t *testing.T) {
	backend := &categoryRecoveryWithoutReadiness{maintenance: &categoryRecoveryMaintenance{}}
	wrapped, _, registry := newTestInstrumented(t, backend)
	readiness := wrapped.(datastore.CategoryAncestorIndexReadiness)
	_, err := readiness.BeginCategoryAncestorRead(t.Context(), "shop")
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.ErrorContains(t, err, "lacks read fencing")
	err = readiness.ValidateCategoryAncestorRead(t.Context(), "shop", "epoch")
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	for _, operation := range []string{"BeginCategoryAncestorRead", "ValidateCategoryAncestorRead"} {
		require.EqualValues(t, 1, histogramObservationCount(t, registry, operation, "test-backend"))
		require.EqualValues(t, 1, counterValue(t, registry, operation, "test-backend"))
	}
}
