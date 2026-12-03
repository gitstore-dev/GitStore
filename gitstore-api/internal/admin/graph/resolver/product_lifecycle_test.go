// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/observability/observabilitytest"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// productLifecycleFixture is deliberately resource-complete. Subsequent
// lifecycle tests use it to distinguish Git-owned provenance from system-owned
// deletion metadata without relying on production fixtures.
func productLifecycleFixture(namespace, name string) *datastore.Product {
	now := time.Now().UTC()
	return &datastore.Product{
		UID:               uuid.NewString(),
		Namespace:         namespace,
		Name:              name,
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "Product",
		Generation:        1,
		ResourceVersion:   "1",
		CreationTimestamp: now,
		UpdateTimestamp:   now,
		RepositoryID:      uuid.NewString(),
		SourcePath:        "products/" + name + ".yaml",
		GitRef:            "refs/heads/main",
		GitCommitSHA:      "0123456789abcdef",
	}
}

// productLifecycleAdmitter models the shared committed-admission boundary: a
// delete is not a direct GraphQL datastore mutation, but a Git admission that
// atomically leaves the Product terminating for the controller finalizer.
type productLifecycleAdmitter struct {
	store datastore.Datastore
	calls []admission.CommittedManifestRequest
}

func (a *productLifecycleAdmitter) AdmitCommittedManifest(ctx context.Context, request admission.CommittedManifestRequest) (*admission.CommittedManifestResult, error) {
	a.calls = append(a.calls, request)
	if request.Operation == admission.OperationDelete {
		product, err := a.store.GetProductByName(ctx, request.Namespace, request.Name)
		if err != nil {
			return nil, err
		}
		if _, err := a.store.(datastore.ProductLifecycleStore).MarkProductTerminating(ctx, product.UID, product.ResourceVersion, "gitstore.dev/foreground-deletion", time.Now().UTC()); err != nil {
			return nil, err
		}
	}
	return &admission.CommittedManifestResult{Kind: "Product", Name: request.Name, CommitSHA: request.CommitSHA}, nil
}

func TestDeleteProductReturnsTerminatingEnvelopeAndIsIdempotent(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	product := productLifecycleFixture("acme", "widget")
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: product.Namespace}))
	require.NoError(t, store.CreateRepository(t.Context(), &datastore.Repository{UID: product.RepositoryID, Namespace: product.Namespace, Name: "catalog"}))
	require.NoError(t, store.CreateProduct(context.Background(), product))
	writer := &repositoryLifecycleWriter{}
	admitter := &productLifecycleAdmitter{store: store}
	service, err := NewService(ServiceDeps{Store: store, GitWriter: writer, Logger: zap.NewNop(), CommittedManifestAdmitter: admitter})
	require.NoError(t, err)
	mutation := &mutationResolver{Resolver: &Resolver{service: service, logger: zap.NewNop()}}
	id := mustEncodeNodeID(nodeKindProduct, product.UID)

	first, err := mutation.DeleteProduct(context.Background(), model.DeleteProductInput{ID: id})
	require.NoError(t, err)
	assert.Equal(t, model.ResourceDeletionOutcomeTerminationStarted, first.Outcome)
	require.NotNil(t, first.Product.Metadata.DeletionTimestamp)
	require.Len(t, admitter.calls, 1)
	assert.Equal(t, admission.OperationDelete, admitter.calls[0].Operation)
	assert.Equal(t, product.RepositoryID, admitter.calls[0].RepositoryID)

	second, err := mutation.DeleteProduct(context.Background(), model.DeleteProductInput{ID: id})
	require.NoError(t, err)
	assert.Equal(t, model.ResourceDeletionOutcomeAlreadyTerminating, second.Outcome)
	assert.Len(t, admitter.calls, 1, "an already-terminating Product must not cascade a second Git delete")
}

func TestProductDeletionMetricsRecordIdempotentLifecycleOutcome(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	product := productLifecycleFixture("acme", "already-terminating")
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: product.Namespace}))
	require.NoError(t, store.CreateRepository(t.Context(), &datastore.Repository{UID: product.RepositoryID, Namespace: product.Namespace, Name: "catalog"}))
	now := time.Now().UTC()
	product.DeletionTimestamp = &now
	require.NoError(t, store.CreateProduct(context.Background(), product))
	service, err := NewService(ServiceDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)

	before := observabilitytest.Value(t, sdkTestMetrics, "gitstore_product_deletion_outcomes_total", map[string]string{"outcome": "ALREADY_TERMINATING"})
	got, started, err := service.DeleteProductManifest(context.Background(), product.UID, "controller:product")
	require.NoError(t, err)
	assert.False(t, started)
	assert.Equal(t, product.UID, got.UID)
	assert.Equal(t, before+1, observabilitytest.Value(t, sdkTestMetrics, "gitstore_product_deletion_outcomes_total", map[string]string{"outcome": "ALREADY_TERMINATING"}))
}

func TestDeleteProductStartsTerminationWithGuardedVariantBlocker(t *testing.T) {
	root, source, parent, _, _ := variantParentStatusFixture(t)
	writer := &repositoryLifecycleWriter{}
	admitter := &productLifecycleAdmitter{store: root.store}
	service, err := NewService(ServiceDeps{Store: root.store, GitWriter: writer, Logger: zap.NewNop(), CommittedManifestAdmitter: admitter})
	require.NoError(t, err)

	terminating, started, err := service.DeleteProductManifest(t.Context(), parent.UID, "controller:product")
	require.NoError(t, err)
	require.True(t, started)
	require.NotNil(t, terminating.DeletionTimestamp)
	require.Len(t, admitter.calls, 1)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current, "visible parent termination must retain child ownership")
	namespace, err := root.store.GetNamespaceByName(t.Context(), source.Namespace)
	require.NoError(t, err)
	head, err := root.store.(datastore.ProductVariantRelationStore).GetProductVariantRelationHead(t.Context(),
		datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID})
	require.NoError(t, err)
	require.Equal(t, datastore.ProductVariantRelationTerminating, head.Phase)
	require.EqualValues(t, 1, head.BlockingCount)
	_, err = service.CompleteProductDeletion(t.Context(), parent.Namespace, parent.Name, terminating.ResourceVersion, parent.UID)
	require.Error(t, err, "linked Variant must still block physical removal")
	retained, err := root.store.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, terminating, retained)

	_, started, err = service.DeleteProductManifest(t.Context(), parent.UID, "controller:product")
	require.NoError(t, err)
	require.False(t, started)
	require.Len(t, admitter.calls, 1, "repeated termination must not delete the manifest again")
}

func TestCompleteProductDeletionRejectsStaleIncarnation(t *testing.T) {
	ctx := context.Background()
	store, err := memdb.New()
	require.NoError(t, err)
	service, err := NewService(ServiceDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)
	mutation := &mutationResolver{Resolver: &Resolver{service: service}}
	old := productLifecycleFixture("acme", "widget")
	require.NoError(t, store.CreateNamespace(ctx, &datastore.Namespace{UID: uuid.NewString(), Name: old.Namespace}))
	require.NoError(t, store.CreateRepository(ctx, &datastore.Repository{UID: old.RepositoryID, Namespace: old.Namespace, Name: "catalog"}))
	now := time.Now().UTC()
	old.DeletionTimestamp = &now
	old.Finalizers = []string{"gitstore.dev/foreground-deletion"}
	require.NoError(t, store.CreateProduct(ctx, old))
	_, err = service.CompleteProductDeletion(ctx, old.Namespace, old.Name, old.ResourceVersion, old.UID)
	require.NoError(t, err)

	replacement := *old
	replacement.UID = uuid.NewString()
	require.NoError(t, store.CreateProduct(ctx, &replacement))
	_, err = mutation.CompleteProductDeletion(ctx, model.CompleteProductDeletionInput{
		ID: mustEncodeNodeID(nodeKindProduct, old.UID), Namespace: old.Namespace, Name: old.Name, ResourceVersion: old.ResourceVersion,
	})
	require.Error(t, err)
	current, err := store.GetProductByName(ctx, replacement.Namespace, replacement.Name)
	require.NoError(t, err)
	require.Equal(t, replacement.UID, current.UID)
	require.Equal(t, replacement.Finalizers, current.Finalizers)
	require.Equal(t, replacement.ResourceVersion, current.ResourceVersion)
	_, err = service.CompleteProductDeletion(ctx, replacement.Namespace, replacement.Name, replacement.ResourceVersion, old.UID)
	require.ErrorIs(t, err, datastore.ErrConflict)
	payload, err := mutation.CompleteProductDeletion(ctx, model.CompleteProductDeletionInput{
		ID: mustEncodeNodeID(nodeKindProduct, replacement.UID), Namespace: replacement.Namespace, Name: replacement.Name, ResourceVersion: replacement.ResourceVersion,
	})
	require.NoError(t, err)
	require.Equal(t, mustEncodeNodeID(nodeKindProduct, replacement.UID), *payload.ID)
}
