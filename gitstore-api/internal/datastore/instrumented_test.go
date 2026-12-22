// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/observability/observabilitytest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type variantBudgetStore struct {
	datastore.Datastore
	datastore.ProductVariantMutationStore
	datastore.ProductVariantPageStore
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
	check   func(context.Context)
	budget  datastore.ProductVariantOperationBudget
}

type projectionMaintenanceStore struct {
	datastore.Datastore
	calls int
}

func (s *projectionMaintenanceStore) NamespaceBucketProjectionMaintenanceStore() datastore.NamespaceBucketProjectionMaintenanceStore {
	return s
}

func (s *projectionMaintenanceStore) TranslationProjectionMaintenanceStore() datastore.TranslationProjectionMaintenanceStore {
	return s
}

func (s *projectionMaintenanceStore) MaintainNamespaceBucketProjection(context.Context) (bool, error) {
	s.calls++
	return false, datastore.ErrConflict
}

func (s *projectionMaintenanceStore) MaintainTranslationProjections(context.Context) (bool, error) {
	s.calls++
	return false, datastore.ErrConflict
}

func TestInstrumentedProjectionMaintenanceCapabilities(t *testing.T) {
	meter := observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore")
	unsupported := datastore.NewInstrumentedDatastoreWithMeter(&variantBudgetStore{}, "test", zap.NewNop(), meter)
	require.Nil(t, unsupported.(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore())
	require.Nil(t, unsupported.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore())

	backend := &projectionMaintenanceStore{}
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(backend, "test", zap.NewNop(), meter)
	_, err := wrapped.(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore().MaintainNamespaceBucketProjection(t.Context())
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, err = wrapped.(datastore.TranslationProjectionMaintenanceCapable).TranslationProjectionMaintenanceStore().MaintainTranslationProjections(t.Context())
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Equal(t, 2, backend.calls)
}

func (s *variantBudgetStore) ProductVariantOperationBudget() *datastore.ProductVariantOperationBudget {
	return &s.budget
}

func TestVariantBudgetSharesRawAndDecoratedAdmission(t *testing.T) {
	backend := &variantBudgetStore{entered: make(chan struct{}, 1), release: make(chan struct{})}
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(backend, "test", zap.NewNop(),
		observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	other := datastore.NewInstrumentedDatastoreWithMeter(backend, "test", zap.NewNop(),
		observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	var releases []func()
	for range 32 {
		_, release, err := backend.budget.Begin(t.Context(), time.Second)
		require.NoError(t, err)
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := wrapped.GetProductVariant(ctx, "overloaded")
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = other.GetProductVariant(ctx, "also-overloaded")
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Zero(t, backend.calls.Load(), "decorators must not bypass admitted direct native operations")
}

func TestVariantBudgetNestedAdmissionDoesNotMultiplyCapacity(t *testing.T) {
	var budget datastore.ProductVariantOperationBudget
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	for range 31 {
		_, release, err := budget.Begin(t.Context(), time.Second)
		require.NoError(t, err)
		releases = append(releases, release)
	}
	caller, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	parent, finish, err := budget.Begin(caller, 5*time.Second)
	require.NoError(t, err)
	defer finish()
	child, releaseChild, err := budget.Begin(parent, 2*time.Second)
	require.NoError(t, err, "serial nested native work must reuse its existing admission")
	leaf, releaseLeaf, err := budget.Begin(child, 2*time.Second)
	require.NoError(t, err)
	deadline, ok := leaf.Deadline()
	require.True(t, ok)
	require.LessOrEqual(t, time.Until(deadline), 500*time.Millisecond)
	_, _, err = budget.Begin(parent, 2*time.Second)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "parallel children cannot share the serial child's slot")
	releaseLeaf()
	releaseChild()
	next, releaseNext, err := budget.Begin(parent, 2*time.Second)
	require.NoError(t, err, "finished nested work returns its parent admission")
	releaseChild()
	_, _, err = budget.Begin(parent, 2*time.Second)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "repeated release cannot free another child's admission")
	releaseNext()
	_, _, err = budget.Begin(next, 2*time.Second)
	require.ErrorIs(t, err, context.Canceled, "released contexts cannot retain an admission lease")
}

func TestVariantBudgetParallelChildrenRequireSeparateCapacity(t *testing.T) {
	var budget datastore.ProductVariantOperationBudget
	parent, finish, err := budget.Begin(t.Context(), 5*time.Second)
	require.NoError(t, err)
	defer finish()
	entered := make(chan error, 32)
	results := make(chan error, 32)
	unblock := make(chan struct{})
	for range 32 {
		go func() {
			_, release, err := budget.Begin(parent, time.Second)
			entered <- err
			if err == nil {
				<-unblock
				release()
			}
			results <- err
		}()
	}
	defer func() {
		close(unblock)
		for range 32 {
			require.NoError(t, <-results)
		}
	}()
	for range 32 {
		require.NoError(t, <-entered)
	}
	_, _, err = budget.Begin(parent, time.Second)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a shared parent context cannot admit unbounded parallel native work")
}

func (s *variantBudgetStore) wait(ctx context.Context) error {
	s.calls.Add(1)
	if s.check != nil {
		s.check(ctx)
	}
	s.entered <- struct{}{}
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *variantBudgetStore) GetProductVariant(ctx context.Context, _ string) (*datastore.ProductVariant, error) {
	return nil, s.wait(ctx)
}

func (s *variantBudgetStore) BeginProductVariantMutation(ctx context.Context, intent datastore.ProductVariantMutationIntent) (*datastore.ProductVariant, error) {
	if s.ProductVariantMutationStore != nil {
		return s.ProductVariantMutationStore.BeginProductVariantMutation(ctx, intent)
	}
	return nil, s.wait(ctx)
}

func (s *variantBudgetStore) ListProductVariantsByProductUID(ctx context.Context, _, _ string, _ datastore.PageParams) (*datastore.ProductVariantPage, error) {
	return nil, s.wait(ctx)
}

func (s *variantBudgetStore) ReadProductVariantParentStatus(ctx context.Context, _ datastore.ProductVariantParentReadRequest) (datastore.ProductVariantParentReadResult, error) {
	return datastore.ProductVariantParentReadResult{}, s.wait(ctx)
}

func (s *variantBudgetStore) ReadProductVariantParentPageStatus(ctx context.Context, _ []datastore.ProductVariantParentReadRequest) ([]datastore.ProductVariantParentReadResult, error) {
	return nil, s.wait(ctx)
}

func (s *variantBudgetStore) TranslationTargetMaintenanceStore() datastore.TranslationTargetMaintenanceStore {
	return s
}

func (s *variantBudgetStore) ListTranslationTargetMaintenanceNamespaces(ctx context.Context, _ string, _ int) (datastore.TranslationDependentPage, error) {
	return datastore.TranslationDependentPage{}, s.wait(ctx)
}

func (s *variantBudgetStore) RecoverTranslationTargetMaintenance(ctx context.Context, _, _ string, _ int) (datastore.TranslationDependentPage, error) {
	return datastore.TranslationDependentPage{}, s.wait(ctx)
}

func (s *variantBudgetStore) RecoverTranslationTargetMaintenanceTurn(ctx context.Context) error {
	return s.wait(ctx)
}

func TestInstrumentedProductVariantOperationsShareBoundedCapacity(t *testing.T) {
	backend := &variantBudgetStore{entered: make(chan struct{}, 64), release: make(chan struct{})}
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(backend, "test", zap.NewNop(),
		observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	expiring, expire := context.WithTimeout(t.Context(), 20*time.Millisecond)
	err := wrapped.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(expiring)
	expire()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	<-backend.entered
	before := backend.calls.Load()
	results := make(chan error, 32)
	for index := range 32 {
		go func() {
			var err error
			switch index % 5 {
			case 0:
				_, err = wrapped.GetProductVariant(t.Context(), "uid")
			case 1:
				_, err = wrapped.(datastore.ProductVariantMutationStore).BeginProductVariantMutation(t.Context(), datastore.ProductVariantMutationIntent{})
			case 2:
				_, err = wrapped.(datastore.ProductVariantPageStore).ListProductVariantsByProductUID(t.Context(), "namespace", "uid", datastore.PageParams{First: 1})
			case 3:
				err = wrapped.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(t.Context())
			case 4:
				_, err = wrapped.(datastore.ProductVariantParentPageReadStore).ReadProductVariantParentPageStatus(t.Context(), nil)
			}
			results <- err
		}()
	}
	defer func() {
		close(backend.release)
		for range 32 {
			require.NoError(t, <-results)
		}
		_, err := wrapped.GetProductVariant(t.Context(), "uid")
		require.NoError(t, err, "finished operations must return their capacity")
	}()
	for range 32 {
		select {
		case <-backend.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("ordinary, mutation, page, shared proof and recovery calls must reach storage within the shared capacity")
		}
	}
	bounded, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err = wrapped.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(bounded)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = wrapped.GetProductVariant(bounded, "overload")
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Equal(t, before+32, backend.calls.Load(), "overload must not enter the backend")
}

func TestInstrumentedProductVariantOverloadPreservesAdmittedMutation(t *testing.T) {
	store, _, variant, intent := mutationStoreFixture(t)
	raw := store.(datastore.ProductVariantMutationStore)
	backend := &variantBudgetStore{
		Datastore: store, ProductVariantMutationStore: raw,
		entered: make(chan struct{}, 32), release: make(chan struct{}),
	}
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(backend, "memdb", zap.NewNop(),
		observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	mutations := wrapped.(datastore.ProductVariantMutationStore)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	results := make(chan error, 32)
	for range 32 {
		go func() {
			_, err := wrapped.GetProductVariant(t.Context(), variant.UID)
			results <- err
		}()
	}
	defer func() {
		close(backend.release)
		for range 32 {
			require.NoError(t, <-results)
		}
		require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Identity, variant.ResourceVersion, reserved.WriteFence),
			"admitted work must remain recoverable after capacity returns")
	}()
	for range 32 {
		select {
		case <-backend.entered:
		case <-time.After(2 * time.Second):
			t.Fatal("read calls must fill the shared operation capacity")
		}
	}
	err = mutations.CommitProductVariantMutation(t.Context(), variant, variant.ResourceVersion, reserved.WriteFence)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	retained, err := raw.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	require.Equal(t, reserved.WriteFence, retained.WriteFence)
	require.Equal(t, reserved.MutationIntent, retained.MutationIntent)
	require.Equal(t, variant.ResourceVersion, retained.ResourceVersion)
}

func TestInstrumentedProductVariantOperationDeadlines(t *testing.T) {
	for _, operation := range []string{"read", "parentRead", "parentPage", "recovery"} {
		t.Run(operation, func(t *testing.T) {
			release := make(chan struct{})
			close(release)
			backend := &variantBudgetStore{entered: make(chan struct{}, 4), release: release}
			wrapped := datastore.NewInstrumentedDatastoreWithMeter(backend, "test", zap.NewNop(),
				observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
			invoke := func(ctx context.Context) error {
				switch operation {
				case "parentRead":
					_, err := wrapped.(datastore.ProductVariantParentReadStore).ReadProductVariantParentStatus(ctx, datastore.ProductVariantParentReadRequest{})
					return err
				case "parentPage":
					_, err := wrapped.(datastore.ProductVariantParentPageReadStore).ReadProductVariantParentPageStatus(ctx, nil)
					return err
				case "recovery":
					return wrapped.(datastore.TranslationTargetMaintenanceCapable).TranslationTargetMaintenanceStore().RecoverTranslationTargetMaintenanceTurn(ctx)
				default:
					_, err := wrapped.GetProductVariant(ctx, "uid")
					return err
				}
			}
			for _, earlier := range []bool{false, true} {
				ctx := t.Context()
				cancel := func() {}
				limit := 5 * time.Second
				if operation == "parentRead" || operation == "parentPage" {
					limit = 2 * time.Second
				} else if operation == "recovery" {
					limit = 10 * time.Second
				}
				if earlier {
					ctx, cancel = context.WithTimeout(ctx, 50*time.Millisecond)
					limit = 50 * time.Millisecond
				}
				start := time.Now()
				backend.check = func(ctx context.Context) {
					deadline, ok := ctx.Deadline()
					require.True(t, ok, "storage must receive a bounded operation context")
					require.WithinDuration(t, start.Add(limit), deadline, 20*time.Millisecond)
				}
				err := invoke(ctx)
				cancel()
				require.NoError(t, err)
			}
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			err := invoke(canceled)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, int32(2), backend.calls.Load(), "canceled work must not enter storage")
		})
	}
}

func TestInstrumentedProductVariantCapabilitiesAndMetrics(t *testing.T) {
	store, _, variant, intent := mutationStoreFixture(t)
	registry := prometheus.NewRegistry()
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(store, "memdb", zap.NewNop(),
		observabilitytest.Meter(t, registry, "gitstore/datastore"))
	mutations, ok := wrapped.(datastore.ProductVariantMutationStore)
	require.True(t, ok, "the service decorator must preserve guarded mutation capabilities")
	lifecycle, ok := wrapped.(datastore.ProductVariantLifecycleStore)
	require.True(t, ok)
	pages, ok := wrapped.(datastore.ProductVariantPageStore)
	require.True(t, ok)
	_, ok = wrapped.(datastore.ProductVariantRelationStore)
	require.True(t, ok)
	current, err := mutations.GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	require.Equal(t, variant.ResourceVersion, current.ResourceVersion)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent)
	require.NoError(t, err)
	require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Identity, variant.ResourceVersion, reserved.WriteFence))
	_, err = pages.ListProductVariantMetadata(t.Context(), variant.Namespace, datastore.PageParams{First: 1})
	require.NoError(t, err)
	_, err = pages.ListProductVariantsByParentName(t.Context(), variant.Namespace, variant.ProductRefName, datastore.PageParams{First: 1})
	require.NoError(t, err)
	_, err = lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID,
		datastore.ProductVariantStatusPatch{ResourceVersion: variant.ResourceVersion})
	require.NoError(t, err)
	terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
	require.NoError(t, err)
	require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion))
	proved, err := wrapped.(datastore.ProductVariantRetirementStore).ReadProductVariantRetirement(t.Context(), variant.Namespace, variant.UID)
	require.NoError(t, err)
	require.True(t, proved)
	families, err := registry.Gather()
	require.NoError(t, err)
	counts := map[string]uint64{}
	for _, family := range families {
		if family.GetName() != "gitstore_datastore_operation_duration_seconds" {
			continue
		}
		for _, sample := range family.Metric {
			labels := map[string]string{}
			for _, label := range sample.Label {
				labels[label.GetName()] = label.GetValue()
				require.NotContains(t, label.GetValue(), variant.Namespace)
				require.NotContains(t, label.GetValue(), variant.UID)
			}
			require.Len(t, labels, 2)
			require.Equal(t, "memdb", labels["backend"])
			counts[labels["operation"]] += sample.GetHistogram().GetSampleCount()
		}
	}
	require.Equal(t, map[string]uint64{
		"GetProductVariantMutation": 1, "BeginProductVariantMutation": 1, "AbortProductVariantMutation": 1,
		"ListProductVariantMetadata": 1, "ListProductVariantsByParentName": 1, "UpdateProductVariantStatus": 1,
		"MarkProductVariantTerminating": 1, "CompleteProductVariantDeletion": 1, "ReadProductVariantRetirement": 1,
	}, counts)
}

func TestInstrumentedUnsupportedProductVariantCapabilitiesFailClosed(t *testing.T) {
	registry := prometheus.NewRegistry()
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(&stubDatastore{}, "test", zap.NewNop(),
		observabilitytest.Meter(t, registry, "gitstore/datastore"))
	lifecycle, ok := wrapped.(datastore.ProductVariantLifecycleStore)
	require.True(t, ok)
	_, err := lifecycle.UpdateProductVariantStatus(t.Context(), "private", "name", "uid", datastore.ProductVariantStatusPatch{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	parentRead, ok := wrapped.(datastore.ProductVariantParentReadStore)
	require.True(t, ok)
	result, err := parentRead.ReadProductVariantParentStatus(t.Context(), datastore.ProductVariantParentReadRequest{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.Equal(t, datastore.ProductVariantParentReadResult{}, result)
	proved, err := wrapped.(datastore.ProductVariantRetirementStore).ReadProductVariantRetirement(t.Context(), "private", "uid")
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.False(t, proved)
	mutations := wrapped.(datastore.ProductVariantMutationStore)
	_, err = mutations.GetProductVariantMutation(t.Context(), datastore.ProductVariantIdentity{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	relations := wrapped.(datastore.ProductVariantRelationStore)
	_, err = relations.GetProductVariantRelationHead(t.Context(), datastore.ProductVariantRelationKey{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	pages := wrapped.(datastore.ProductVariantPageStore)
	_, err = pages.ListProductVariantMetadata(t.Context(), "private", datastore.PageParams{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
}

func TestInstrumentedProductVariantAttachmentForwardsExactCoordination(t *testing.T) {
	store, _, _, variant, parent, head, intent := attachmentStoreFixture(t)
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(store, "memdb", zap.NewNop(),
		observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	relations := wrapped.(datastore.ProductVariantRelationStore)
	mutations := wrapped.(datastore.ProductVariantMutationStore)
	pages := wrapped.(datastore.ProductVariantPageStore)
	currentHead, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	require.Equal(t, head, currentHead)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	_, err = relations.BindProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID)
	require.NoError(t, err)
	candidate := *variant
	candidate.ResourceVersion = intent.Mutation.NextResourceVersion
	require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, variant.ResourceVersion, reserved.WriteFence))
	stable, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	require.Equal(t, int64(1), stable.BlockingCount)
	bound, err := pages.ListProductVariantsByProductUID(t.Context(), variant.Namespace, parent.UID, datastore.PageParams{First: 1})
	require.NoError(t, err)
	require.Len(t, bound.Items, 1)
	require.Equal(t, variant.UID, bound.Items[0].UID)
	wrong := intent.Mutation.Identity
	wrong.Name = "wrong"
	_, err = mutations.GetProductVariantMutation(t.Context(), wrong)
	require.ErrorIs(t, err, datastore.ErrConflict, "the decorator cannot replace exact identities with cached lookups")
}

func TestInstrumentedTranslationRepairUsesSharedSDK(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	namespace := &datastore.Namespace{UID: "00000000-0000-0000-0000-000000000296", Name: "private-repair-scope",
		ResourceVersion: "1", Generation: 1, CreationTimestamp: time.Now().UTC()}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	registry := prometheus.NewRegistry()
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(store, "memdb", zap.NewNop(),
		observabilitytest.Meter(t, registry, "gitstore/datastore"))
	indexes := wrapped.(datastore.TranslationSourceAuditStore)
	page, err := indexes.ListTranslationSourceAudit(t.Context(), namespace.UID, "", 1)
	require.NoError(t, err)
	require.Empty(t, page.Items)
	targets := wrapped.(datastore.TranslationTargetAuditStore)
	progress, err := targets.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 1)
	require.NoError(t, err)
	require.NotEmpty(t, progress.ResourceVersion)
	_, err = targets.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = indexes.ListTranslationSourceAudit(ctx, namespace.UID, "", 1)
	require.ErrorIs(t, err, context.Canceled)

	families, err := registry.Gather()
	require.NoError(t, err)
	counts := map[string]uint64{}
	for _, family := range families {
		for _, sample := range family.Metric {
			labels := map[string]string{}
			for _, label := range sample.Label {
				labels[label.GetName()] = label.GetValue()
				require.NotContains(t, label.GetValue(), namespace.Name)
				require.NotContains(t, label.GetValue(), namespace.UID)
			}
			require.Len(t, labels, 2)
			require.Equal(t, "memdb", labels["backend"])
			if family.GetName() == "gitstore_datastore_operation_duration_seconds" {
				counts[labels["operation"]] += sample.GetHistogram().GetSampleCount()
			}
		}
	}
	require.Equal(t, map[string]uint64{
		"ListTranslationSourceAudit":       2,
		"RepairTranslationTargetAuditTurn": 1, "GetTranslationTargetAuditProgress": 1,
	}, counts)
	require.Equal(t, 1.0, observabilitytest.Value(t, registry, "gitstore_datastore_operation_errors_total",
		map[string]string{"backend": "memdb", "operation": "ListTranslationSourceAudit"}))
}

func TestInstrumentedDatastoreForwardsRepositoryCompletion(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(store, "memdb", zap.NewNop(), observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	completion, ok := any(wrapped).(datastore.RepositoryDeletionStore)
	require.True(t, ok)
	require.ErrorIs(t, completion.CompleteRepositoryDeletion(context.Background(), "00000000-0000-0000-0000-000000000299", "1"), datastore.ErrNotFound)
}

type originFactsDatastore struct {
	datastore.Datastore
	read datastore.RBACOriginFactsReader
}

func (s *originFactsDatastore) RBACOriginFactsReader() datastore.RBACOriginFactsReader {
	return s.read
}

func TestInstrumentedDatastoreForwardsOptionalLiveOriginReads(t *testing.T) {
	ctx := t.Context()
	lookups := []datastore.RBACOriginLookup{{NamespaceUID: "namespace", Namespace: "shop", RepositoryID: "repository"}}
	expected := []datastore.RBACOriginFacts{{Namespace: &datastore.Namespace{UID: "namespace"}}}
	store := &originFactsDatastore{}
	wrap := func(next datastore.Datastore) datastore.RBACOriginFactsCapable {
		return datastore.NewInstrumentedDatastoreWithMeter(next, "test", zap.NewNop(),
			observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore")).(datastore.RBACOriginFactsCapable)
	}
	require.Nil(t, wrap(&stubDatastore{}).RBACOriginFactsReader())
	require.Nil(t, wrap(store).RBACOriginFactsReader())
	calls := 0
	store.read = func(actual context.Context, keys []datastore.RBACOriginLookup) ([]datastore.RBACOriginFacts, error) {
		calls++
		require.Equal(t, ctx, actual)
		require.Equal(t, lookups, keys)
		return expected, datastore.ErrRBACUnavailable
	}
	read := wrap(store).RBACOriginFactsReader()
	require.NotNil(t, read)
	result, err := read(ctx, lookups)
	require.ErrorIs(t, err, datastore.ErrRBACUnavailable)
	require.Equal(t, expected, result)
	require.Equal(t, 1, calls, "the decorator must not retry or replace the live reader")
}

func TestInstrumentedDatastoreForwardsCategoryCompletionIdentity(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	ctx := t.Context()
	now := time.Now().UTC()
	category := &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000298", Namespace: "acme", Name: "category",
		ResourceVersion: "7", CreationTimestamp: now, DeletionTimestamp: &now,
		Finalizers: []string{datastore.CategoryTaxonomyForegroundDeletionFinalizer},
	}
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, category))
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(store, "memdb", zap.NewNop(), observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	completion := wrapped.(datastore.CategoryTaxonomyDeletionStore)
	_, err = completion.CompleteCategoryTaxonomyDeletion(ctx, category.Namespace, category.Name, category.ResourceVersion,
		"00000000-0000-0000-0000-000000000297")
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, err = completion.CompleteCategoryTaxonomyDeletion(ctx, category.Namespace, category.Name, "stale", category.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	deleted, err := completion.CompleteCategoryTaxonomyDeletion(ctx, category.Namespace, category.Name, category.ResourceVersion, category.UID)
	require.NoError(t, err)
	require.Equal(t, category.UID, deleted.UID)
}

// stubDatastore is a minimal Datastore stub for decorator tests.
type stubDatastore struct {
	getProductErr          error
	getProductVal          *datastore.Product
	getProductFinding      *datastore.ProjectionFinding
	consumeAssertionResult bool
}

func (s *stubDatastore) CreateFile(_ context.Context, _ *datastore.File) error {
	return s.getProductErr
}
func (s *stubDatastore) GetFile(_ context.Context, _ string) (*datastore.File, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) GetFileByName(_ context.Context, _, _ string) (*datastore.File, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListFiles(_ context.Context, _ string, _ datastore.PageParams) (*datastore.PageResult[datastore.File], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateFile(_ context.Context, _ *datastore.File, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteFile(_ context.Context, _ string) error { return s.getProductErr }
func (s *stubDatastore) DeleteFileWithResourceVersion(_ context.Context, _, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) UpdateFileStatus(_ context.Context, _, _ string, _ datastore.FileStatusPatch) (*datastore.File, error) {
	return nil, s.getProductErr
}

func (s *stubDatastore) CreateProduct(_ context.Context, _ *datastore.Product) error {
	return s.getProductErr
}
func (s *stubDatastore) GetProduct(ctx context.Context, _ string) (*datastore.Product, error) {
	if s.getProductFinding != nil {
		datastore.ReportProjectionFinding(ctx, *s.getProductFinding)
	}
	return s.getProductVal, s.getProductErr
}
func (s *stubDatastore) GetProductByName(_ context.Context, _, _ string) (*datastore.Product, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListProducts(_ context.Context, _ string, _ datastore.PageParams) (*datastore.PageResult[datastore.Product], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateProduct(_ context.Context, _ *datastore.Product, expectedResourceVersion string) error {
	return s.getProductErr
}
func (s *stubDatastore) UpdateProductStatus(_ context.Context, _, _ string, _ datastore.ProductStatusPatch) (*datastore.Product, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) DeleteProduct(_ context.Context, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteProductWithResourceVersion(_ context.Context, _, _ string) error {
	return s.getProductErr
}

func TestInstrumentedDatastorePreservesProductLifecycleCapability(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	product := &datastore.Product{
		UID: "00000000-0000-0000-0000-000000000551", Namespace: "acme", Name: "widget",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "1", Generation: 1,
	}
	require.NoError(t, store.CreateProduct(context.Background(), product))
	wrapped := datastore.NewInstrumentedDatastoreWithMeter(store, "memdb", zap.NewNop(), observabilitytest.Meter(t, prometheus.NewRegistry(), "gitstore/datastore"))
	lifecycle, ok := wrapped.(datastore.ProductLifecycleStore)
	require.True(t, ok, "instrumentation must not erase Product deletion capability")

	terminating, err := lifecycle.MarkProductTerminating(context.Background(), product.UID, "1", "gitstore.dev/foreground-deletion", time.Now())
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	require.NoError(t, lifecycle.CompleteProductDeletion(context.Background(), product.UID, terminating.ResourceVersion))
}
func (s *stubDatastore) CreateCategoryTaxonomy(_ context.Context, _ *datastore.CategoryTaxonomy) error {
	return s.getProductErr
}
func (s *stubDatastore) GetCategoryTaxonomy(_ context.Context, _ string) (*datastore.CategoryTaxonomy, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) GetCategoryTaxonomyByName(_ context.Context, _, _ string) (*datastore.CategoryTaxonomy, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListCategoryTaxonomies(_ context.Context, _ string, _ datastore.PageParams) (*datastore.PageResult[datastore.CategoryTaxonomy], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateCategoryTaxonomy(_ context.Context, _ *datastore.CategoryTaxonomy, expectedResourceVersion string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteCategoryTaxonomy(_ context.Context, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) UpdateCategoryTaxonomyStatus(_ context.Context, _, _ string, _ datastore.CategoryTaxonomyStatusPatch) (*datastore.CategoryTaxonomy, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) CreateProductVariant(_ context.Context, _ *datastore.ProductVariant) error {
	return s.getProductErr
}
func (s *stubDatastore) GetProductVariant(_ context.Context, _ string) (*datastore.ProductVariant, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) GetProductVariantByName(_ context.Context, _, _ string) (*datastore.ProductVariant, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) GetProductVariantBySKU(_ context.Context, _, _ string) (*datastore.ProductVariant, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListProductVariants(_ context.Context, _ string, _ datastore.PageParams) (*datastore.PageResult[datastore.ProductVariant], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListProductVariantsByProductRef(_ context.Context, _, _ string) ([]*datastore.ProductVariant, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateProductVariant(_ context.Context, _ *datastore.ProductVariant, expectedResourceVersion string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteProductVariant(_ context.Context, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteProductVariantWithResourceVersion(_ context.Context, _, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) CreateCollection(_ context.Context, _ *datastore.Collection) error {
	return s.getProductErr
}
func (s *stubDatastore) GetCollection(_ context.Context, _ string) (*datastore.Collection, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) GetCollectionByName(_ context.Context, _, _ string) (*datastore.Collection, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListCollections(_ context.Context, _ string, _ datastore.PageParams) (*datastore.PageResult[datastore.Collection], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateCollection(_ context.Context, _ *datastore.Collection, expectedResourceVersion string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteCollection(_ context.Context, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteCollectionWithResourceVersion(_ context.Context, _, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) ListProductsByLabelSelector(_ context.Context, _ string, _ catalog.LabelSelector) ([]*datastore.Product, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) CreateNamespace(_ context.Context, _ *datastore.Namespace) error {
	return s.getProductErr
}
func (s *stubDatastore) GetNamespace(_ context.Context, _ string) (*datastore.Namespace, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) GetNamespaceByName(_ context.Context, _ string) (*datastore.Namespace, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListNamespaces(_ context.Context, _ datastore.PageParams) (*datastore.PageResult[datastore.Namespace], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateNamespace(_ context.Context, _ *datastore.Namespace, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) MarkNamespaceDeletion(_ context.Context, _ *datastore.Namespace, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteNamespace(_ context.Context, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteNamespaceWithResourceVersion(_ context.Context, _, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) HasRepositories(_ context.Context, _ string) (bool, error) {
	return false, s.getProductErr
}
func (s *stubDatastore) CreateRepository(_ context.Context, _ *datastore.Repository) error {
	return s.getProductErr
}
func (s *stubDatastore) CreateRepositoryInActiveNamespace(_ context.Context, _ *datastore.Repository) error {
	return s.getProductErr
}
func (s *stubDatastore) GetRepository(_ context.Context, _ string) (*datastore.Repository, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListRepositoriesByNamespace(_ context.Context, _ string, _ datastore.PageParams) (*datastore.PageResult[datastore.Repository], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateRepository(_ context.Context, _ *datastore.Repository, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteRepository(_ context.Context, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) HasCatalogResources(_ context.Context, _ string) (bool, error) {
	return false, s.getProductErr
}
func (s *stubDatastore) CreateNamespaceMapping(_ context.Context, _ *datastore.NamespaceMapping) error {
	return s.getProductErr
}
func (s *stubDatastore) LookupRepository(_ context.Context, _, _ string) (*datastore.NamespaceMapping, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) LookupNamespaceByRepoID(_ context.Context, _ string) (*datastore.NamespaceMapping, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) RenameRepository(_ context.Context, _, _, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteNamespaceMapping(_ context.Context, _, _ string) error {
	return s.getProductErr
}

func (s *stubDatastore) CreateServiceAccount(_ context.Context, _ *datastore.ServiceAccount) error {
	return s.getProductErr
}
func (s *stubDatastore) GetServiceAccountByUID(_ context.Context, _ string) (*datastore.ServiceAccount, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) GetServiceAccountBySubject(_ context.Context, _ string) (*datastore.ServiceAccount, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) ListServiceAccounts(_ context.Context, _ datastore.PageParams) (*datastore.PageResult[datastore.ServiceAccount], error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) UpdateServiceAccountKeys(_ context.Context, _ string, _ []datastore.ServiceAccountPublicKey, _ []string, _ string) (*datastore.ServiceAccount, error) {
	return nil, s.getProductErr
}
func (s *stubDatastore) SetServiceAccountDisabled(_ context.Context, _ string, _ bool) error {
	return s.getProductErr
}
func (s *stubDatastore) DeleteServiceAccount(_ context.Context, _ string) error {
	return s.getProductErr
}
func (s *stubDatastore) TryConsumeServiceAccountAssertion(_ context.Context, _ string, _ time.Time) (bool, error) {
	return s.consumeAssertionResult, s.getProductErr
}

func (s *stubDatastore) Close() error { return nil }

// newTestInstrumented creates an InstrumentedDatastore with an observer logger
// and a fresh Prometheus registry so tests don't collide with global metrics.
func newTestInstrumented(t *testing.T, stub datastore.Datastore) (datastore.Datastore, *observer.ObservedLogs, *prometheus.Registry) {
	t.Helper()
	core, logs := observer.New(zap.DebugLevel)
	log := zap.New(core)
	reg := prometheus.NewRegistry()
	return datastore.NewInstrumentedDatastoreWithMeter(stub, "test-backend", log, observabilitytest.Meter(t, reg, "gitstore/datastore")), logs, reg
}

func counterValue(t *testing.T, reg *prometheus.Registry, op, backend string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == "gitstore_datastore_operation_errors_total" {
			for _, m := range mf.GetMetric() {
				var opLabel, beLabel string
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "operation" {
						opLabel = lp.GetValue()
					}
					if lp.GetName() == "backend" {
						beLabel = lp.GetValue()
					}
				}
				if opLabel == op && beLabel == backend {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func histogramObservationCount(t *testing.T, reg *prometheus.Registry, op, backend string) uint64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == "gitstore_datastore_operation_duration_seconds" {
			for _, m := range mf.GetMetric() {
				var opLabel, beLabel string
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "operation" {
						opLabel = lp.GetValue()
					}
					if lp.GetName() == "backend" {
						beLabel = lp.GetValue()
					}
				}
				if opLabel == op && beLabel == backend {
					return m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return 0
}

func labeledCounterValue(t *testing.T, reg *prometheus.Registry, metric string, labels map[string]string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != metric {
			continue
		}
		for _, m := range mf.GetMetric() {
			matches := true
			for key, want := range labels {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == key && lp.GetValue() == want {
						found = true
						break
					}
				}
				if !found {
					matches = false
					break
				}
			}
			if matches {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func TestInstrumentedDatastore_HistogramObservedOnSuccess(t *testing.T) {
	stub := &stubDatastore{getProductVal: &datastore.Product{UID: "p1"}}
	inst, _, reg := newTestInstrumented(t, stub)

	_, err := inst.GetProduct(context.Background(), "p1")
	require.NoError(t, err)

	assert.Equal(t, uint64(1), histogramObservationCount(t, reg, "GetProduct", "test-backend"))
}

func TestInstrumentedDatastore_ConsumesServiceAccountAssertion(t *testing.T) {
	stub := &stubDatastore{consumeAssertionResult: true}
	inst, _, reg := newTestInstrumented(t, stub)

	consumed, err := inst.TryConsumeServiceAccountAssertion(context.Background(), "digest", time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.True(t, consumed)
	assert.Equal(t, uint64(1), histogramObservationCount(t, reg, "TryConsumeServiceAccountAssertion", "test-backend"))
}

func TestInstrumentedDatastore_HistogramObservedOnError(t *testing.T) {
	stub := &stubDatastore{getProductErr: datastore.ErrNotFound}
	inst, _, reg := newTestInstrumented(t, stub)

	_, err := inst.GetProduct(context.Background(), "missing")
	require.Error(t, err)

	assert.Equal(t, uint64(1), histogramObservationCount(t, reg, "GetProduct", "test-backend"))
}

func TestInstrumentedDatastore_ErrorCounterIncrementedOnError(t *testing.T) {
	stub := &stubDatastore{getProductErr: errors.New("boom")}
	inst, _, reg := newTestInstrumented(t, stub)

	inst.GetProduct(context.Background(), "missing") //nolint:errcheck

	assert.Equal(t, float64(1), counterValue(t, reg, "GetProduct", "test-backend"))
}

func TestInstrumentedDatastore_ErrNotFoundDoesNotIncrementErrorCounter(t *testing.T) {
	stub := &stubDatastore{getProductErr: datastore.ErrNotFound}
	inst, _, reg := newTestInstrumented(t, stub)

	inst.GetProduct(context.Background(), "missing") //nolint:errcheck

	assert.Equal(t, float64(0), counterValue(t, reg, "GetProduct", "test-backend"))
}

func TestInstrumentedDatastore_ErrorCounterNotIncrementedOnSuccess(t *testing.T) {
	stub := &stubDatastore{getProductVal: &datastore.Product{UID: "p1"}}
	inst, _, reg := newTestInstrumented(t, stub)

	inst.GetProduct(context.Background(), "p1") //nolint:errcheck

	assert.Equal(t, float64(0), counterValue(t, reg, "GetProduct", "test-backend"))
}

func TestInstrumentedDatastore_ZapErrorLogOnFailure(t *testing.T) {
	stub := &stubDatastore{getProductErr: errors.New("boom")}
	inst, logs, _ := newTestInstrumented(t, stub)

	inst.GetProduct(context.Background(), "x") //nolint:errcheck

	require.Equal(t, 1, logs.Len())
	entry := logs.All()[0]
	assert.Equal(t, "datastore operation failed", entry.Message)

	fields := make(map[string]interface{})
	for _, f := range entry.Context {
		fields[f.Key] = f.String
	}
	assert.Equal(t, "GetProduct", fields["operation"])
	assert.Equal(t, "test-backend", fields["backend"])
}

func TestInstrumentedDatastore_NoLogOnErrNotFound(t *testing.T) {
	stub := &stubDatastore{getProductErr: datastore.ErrNotFound}
	inst, logs, _ := newTestInstrumented(t, stub)

	inst.GetProduct(context.Background(), "missing") //nolint:errcheck

	assert.Equal(t, 0, logs.Len())
}

func TestInstrumentedDatastore_NoLogOnSuccess(t *testing.T) {
	stub := &stubDatastore{getProductVal: &datastore.Product{UID: "p1"}}
	inst, logs, _ := newTestInstrumented(t, stub)

	inst.GetProduct(context.Background(), "p1") //nolint:errcheck

	assert.Equal(t, 0, logs.Len())
}

func TestInstrumentedDatastore_RepairRequiredMetricsUseBoundedLabels(t *testing.T) {
	stub := &stubDatastore{getProductErr: datastore.NewRepairRequiredError(
		datastore.MutationStep{
			Operation:    "create",
			ResourceKind: "Product",
			Projection:   "products_by_name",
			Action:       "reserve",
		},
		errors.New("primary"),
		errors.New("compensation"),
	)}
	inst, logs, reg := newTestInstrumented(t, stub)

	inst.GetProduct(context.Background(), "sensitive-resource-id") //nolint:errcheck

	assert.Equal(t, float64(1), labeledCounterValue(t, reg,
		"gitstore_datastore_projection_write_failures_total",
		map[string]string{"operation": "create", "backend": "test-backend", "projection": "products_by_name"}))
	assert.Equal(t, float64(1), labeledCounterValue(t, reg,
		"gitstore_datastore_compensation_failures_total",
		map[string]string{"operation": "create", "backend": "test-backend", "projection": "products_by_name"}))
	require.Equal(t, 1, logs.Len())
	assert.NotContains(t, logs.All()[0].ContextMap(), "resource_uid")
}

func TestInstrumentedDatastore_ProjectionFindingIsObserved(t *testing.T) {
	finding := datastore.ProjectionFinding{
		Operation:    "lookup",
		ResourceKind: "Product",
		ResourceUID:  "sensitive-resource-id",
		Projection:   "products_by_name",
		LookupKey:    "tenant/widget",
		Type:         datastore.FindingDangling,
	}
	stub := &stubDatastore{
		getProductVal:     &datastore.Product{UID: "p1"},
		getProductFinding: &finding,
	}
	inst, logs, reg := newTestInstrumented(t, stub)
	var callerObserved datastore.ProjectionFinding
	ctx := datastore.WithProjectionFindingObserver(context.Background(), func(observed datastore.ProjectionFinding) {
		callerObserved = observed
	})

	_, err := inst.GetProduct(ctx, "p1")
	require.NoError(t, err)

	assert.Equal(t, finding, callerObserved)
	assert.Equal(t, float64(1), labeledCounterValue(t, reg,
		"gitstore_datastore_projection_findings_total",
		map[string]string{
			"operation":     "lookup",
			"backend":       "test-backend",
			"resource_kind": "Product",
			"projection":    "products_by_name",
			"finding_type":  "dangling",
		}))
	require.Equal(t, 1, logs.Len())
	assert.Equal(t, "datastore projection inconsistency", logs.All()[0].Message)
}
