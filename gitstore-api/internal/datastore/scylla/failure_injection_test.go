// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type testFailureInjector struct {
	mu       sync.Mutex
	failures map[failureKey]error
}

type failureKey struct {
	step  string
	point failurePoint
}

func newTestFailureInjector() *testFailureInjector {
	return &testFailureInjector{failures: make(map[failureKey]error)}
}

func (i *testFailureInjector) fail(step string, point failurePoint) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.failures[failureKey{step: step, point: point}] = errors.New("injected failure")
}

func (i *testFailureInjector) Inject(step string, point failurePoint) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	key := failureKey{step: step, point: point}
	err := i.failures[key]
	delete(i.failures, key)
	return err
}

func FailMutationBeforeForTest(store datastore.Datastore, action string) func() {
	native := store.(*scyllaDatastore)
	previous := native.mutations.injector
	injector := newTestFailureInjector()
	injector.fail(action, failureBefore)
	native.mutations.injector = injector
	return func() { native.mutations.injector = previous }
}

func FailMutationAfterForTest(store datastore.Datastore, action string) func() {
	native := store.(*scyllaDatastore)
	previous := native.mutations.injector
	injector := newTestFailureInjector()
	injector.fail(action, failureAfter)
	native.mutations.injector = injector
	return func() { native.mutations.injector = previous }
}

type beforeMutationTestInjector struct {
	previous failureInjector
	action   string
	run      func()
	once     sync.Once
	after    bool
}

func (i *beforeMutationTestInjector) Inject(action string, point failurePoint) error {
	if action == i.action && (point == failureBefore && !i.after || point == failureAfter && i.after) {
		i.once.Do(i.run)
	}
	return i.previous.Inject(action, point)
}

func RunMutationAfterForTest(store datastore.Datastore, action string, run func()) func() {
	native := store.(*scyllaDatastore)
	previous := native.mutations.injector
	native.mutations.injector = &beforeMutationTestInjector{previous: previous, action: action, run: run, after: true}
	return func() { native.mutations.injector = previous }
}

func RunMutationBeforeForTest(store datastore.Datastore, action string, run func()) func() {
	native := store.(*scyllaDatastore)
	previous := native.mutations.injector
	native.mutations.injector = &beforeMutationTestInjector{previous: previous, action: action, run: run}
	return func() { native.mutations.injector = previous }
}

func AdvanceProductVariantProjectionGenerationForTest(ctx context.Context, store datastore.Datastore) (bool, error) {
	native := store.(*scyllaDatastore)
	if _, err := native.readProductVariantNamespaceDomainGeneration(ctx); err == nil {
		return true, nil
	} else if !errors.Is(err, datastore.ErrProjectionNotReady) {
		return false, err
	}
	if err := native.recoverProductVariantProjectionMaintenanceTurn(ctx); err != nil {
		return false, err
	}
	return false, nil
}

func PrepareProductVariantNamespaceSourceClockForTest(ctx context.Context, store datastore.Datastore, owner datastore.ProductVariantNamespaceOperation) (func() error, error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceSourceClock(ctx, owner)
}

func ProductVariantNamespaceSourceClockOwnerForTest(ctx context.Context, store datastore.Datastore, owner datastore.ProductVariantNamespaceOperation) (string, error) {
	row, _, _, err := store.(*scyllaDatastore).readProductVariantNamespaceSettlementSource(ctx, owner)
	if err != nil {
		return "", err
	}
	return encodeProductVariantNamespaceSourceClock(owner, row)
}

func PrepareProductVariantNamespaceTargetForTest(ctx context.Context, store datastore.Datastore, owner datastore.ProductVariantNamespaceOperation) (func() (*datastore.TranslationTargetFence, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceTarget(ctx, owner)
}

func PrepareProductVariantNamespaceRelationForTest(ctx context.Context, store datastore.Datastore, owner datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantRelationIntent) (func() (*datastore.ProductVariantRelationHead, error), error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceRelationReservation(ctx, owner, intent)
}

func PrepareProductVariantNamespaceCombinationForTest(ctx context.Context, store datastore.Datastore, owner datastore.ProductVariantNamespaceOperation) (func() error, error) {
	return store.(*scyllaDatastore).prepareProductVariantNamespaceCombinationClaim(ctx, owner)
}

func TestMutationExecutorCompensatesInReverseOrder(t *testing.T) {
	injector := newTestFailureInjector()
	injector.fail("second", failureAfter)
	executor := newMutationExecutor(injector)
	var calls []string

	err := executor.execute(context.Background(),
		mutationAction{
			Step:       datastore.MutationStep{Action: "first"},
			Apply:      func(context.Context) error { calls = append(calls, "apply-first"); return nil },
			Compensate: func(context.Context) error { calls = append(calls, "undo-first"); return nil },
		},
		mutationAction{
			Step:       datastore.MutationStep{Action: "second"},
			Apply:      func(context.Context) error { calls = append(calls, "apply-second"); return nil },
			Compensate: func(context.Context) error { calls = append(calls, "undo-second"); return nil },
		},
	)

	require.Error(t, err)
	assert.Equal(t, []string{"apply-first", "apply-second", "undo-second", "undo-first"}, calls)
}

func TestMutationExecutorReturnsRepairRequiredOnCompensationFailure(t *testing.T) {
	injector := newTestFailureInjector()
	injector.fail("second", failureBefore)
	executor := newMutationExecutor(injector)

	err := executor.execute(context.Background(),
		mutationAction{
			Step:       datastore.MutationStep{Operation: "create", ResourceKind: "Product", Projection: "products_by_name", Action: "first"},
			Apply:      func(context.Context) error { return nil },
			Compensate: func(context.Context) error { return errors.New("undo failed") },
		},
		mutationAction{
			Step:  datastore.MutationStep{Operation: "create", ResourceKind: "Product", Projection: "products_by_uid", Action: "second"},
			Apply: func(context.Context) error { return nil },
		},
	)

	assert.ErrorIs(t, err, datastore.ErrRepairRequired)
	var repair *datastore.RepairRequiredError
	require.ErrorAs(t, err, &repair)
	assert.Equal(t, "first", repair.Step.Action)
}

// RepairFeedMaxLagForTest exposes the private feed frontier bound to native tests.
const RepairFeedMaxLagForTest = repairFeedMaxLag
