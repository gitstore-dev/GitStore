// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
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
	failure  error
	once     sync.Once
	after    bool
}

func (i *beforeMutationTestInjector) Inject(action string, point failurePoint) error {
	if action == i.action && (point == failureBefore && !i.after || point == failureAfter && i.after) {
		i.once.Do(i.run)
		previousErr := i.previous.Inject(action, point)
		if previousErr == nil {
			return i.failure
		}
		if i.failure == nil {
			return previousErr
		}
		return errors.Join(i.failure, previousErr)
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

func RunMutationBeforeWithErrorForTest(
	store datastore.Datastore, action string, run func(), failure error,
) func() {
	native := store.(*scyllaDatastore)
	previous := native.mutations.injector
	native.mutations.injector = &beforeMutationTestInjector{
		previous: previous, action: action, run: run, failure: failure,
	}
	return func() { native.mutations.injector = previous }
}

type eachMutationBeforeTestInjector struct {
	previous failureInjector
	action   string
	run      func()
}

func (i *eachMutationBeforeTestInjector) Inject(action string, point failurePoint) error {
	if action == i.action && point == failureBefore {
		i.run()
	}
	return i.previous.Inject(action, point)
}

func RunEachMutationBeforeForTest(store datastore.Datastore, action string, run func()) func() {
	native := store.(*scyllaDatastore)
	previous := native.mutations.injector
	native.mutations.injector = &eachMutationBeforeTestInjector{previous: previous, action: action, run: run}
	return func() { native.mutations.injector = previous }
}

const (
	ProductPendingIntentFaultPointForTest = productPendingIntentFaultPoint
	ProductPendingIntentCountForTest      = productPendingIntentCount
)

func GenerateProductPendingIntentReceiptForTest(
	ctx context.Context,
	count, batchSize, concurrency int,
	namespaceUID, keyspace string,
	containerReceipt json.RawMessage,
	produce func(context.Context, int, int) (ProductMutationIntentSnapshotForTest, error),
) ([]byte, error) {
	var container productPendingContainerReceipt
	if err := json.Unmarshal(containerReceipt, &container); err != nil {
		return nil, err
	}
	receipt, err := generateProductPendingIntentReceipt(ctx, count, batchSize, concurrency, namespaceUID, keyspace, container,
		func(ctx context.Context, worker, index int) (productPendingIntent, error) {
			snapshot, err := produce(ctx, worker, index)
			if err != nil {
				return productPendingIntent{}, err
			}
			return productPendingIntent{UID: snapshot.ProductUID, OperationID: snapshot.OperationID}, nil
		})
	if err != nil {
		return nil, err
	}
	return json.Marshal(receipt)
}

type ProductMutationIntentSnapshotForTest struct {
	OperationID  string
	NamespaceUID string
	ProductUID   string
	Operation    string
	Phase        string
}

func FindProductMutationIntentForUIDForTest(
	ctx context.Context, store datastore.Datastore, namespaceUID, productUID string,
) (ProductMutationIntentSnapshotForTest, error) {
	native, ok := store.(*scyllaDatastore)
	if !ok {
		return ProductMutationIntentSnapshotForTest{}, datastore.ErrInvalidArgument
	}
	namespace, err := gocql.ParseUUID(namespaceUID)
	if err != nil || namespace == (gocql.UUID{}) {
		return ProductMutationIntentSnapshotForTest{}, datastore.ErrInvalidArgument
	}
	uid, err := gocql.ParseUUID(productUID)
	if err != nil || uid == (gocql.UUID{}) {
		return ProductMutationIntentSnapshotForTest{}, datastore.ErrInvalidArgument
	}
	shard := productNamespaceShard(uid.String())
	after := ""
	for page := 0; page < 64; page++ {
		rows, err := native.readProductMutationIntentPage(ctx, shard, after, 256)
		if err != nil {
			return ProductMutationIntentSnapshotForTest{}, err
		}
		for _, row := range rows {
			if row.NamespaceUID != namespace || row.ProductUID != uid {
				continue
			}
			payload, err := decodeProductIntentPayload(row)
			if err != nil || payload.Next == nil || payload.Next.UID != uid || payload.Next.NamespaceUID != namespace {
				return ProductMutationIntentSnapshotForTest{}, datastore.ErrRepairRequired
			}
			return ProductMutationIntentSnapshotForTest{
				OperationID: row.OperationID, NamespaceUID: row.NamespaceUID.String(), ProductUID: row.ProductUID.String(),
				Operation: row.Operation, Phase: row.Phase,
			}, nil
		}
		if len(rows) < 256 {
			break
		}
		after = rows[len(rows)-1].OperationID
	}
	return ProductMutationIntentSnapshotForTest{}, datastore.ErrNotFound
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
