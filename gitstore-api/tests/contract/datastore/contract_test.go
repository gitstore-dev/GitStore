// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Backend-agnostic datastore contract suite.
// RunContractSuite verifies that any Datastore implementation satisfies the full
// behavioural contract: all 18 CRUD operations, sentinel error wrapping, filter
// semantics, and slug/SKU lookups.

package datastore_contract_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newID() string { return uuid.New().String() }

func newProduct() *datastore.Product {
	return &datastore.Product{
		UID:               newID(),
		Namespace:         "test-ns",
		Name:              "product-" + newID()[:8],
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "Product",
		CreationTimestamp: time.Now(),
	}
}

func newCategoryTaxonomy() *datastore.CategoryTaxonomy {
	now := time.Now()
	uid := newID()
	name := "cat-" + newID()[:8]
	return &datastore.CategoryTaxonomy{
		UID:               uid,
		Namespace:         "test-ns",
		Name:              name,
		APIVersion:        "catalog.gitstore.dev/v1beta1",
		Kind:              "CategoryTaxonomy",
		Generation:        1,
		ResourceVersion:   "1",
		CreationTimestamp: now,
	}
}

func newCollection() *datastore.Collection {
	return &datastore.Collection{
		UID:        newID(),
		Namespace:  "test-store",
		Name:       "coll-" + newID()[:8],
		APIVersion: "catalog.gitstore.dev/v1beta1",
		Kind:       "Collection",
	}
}

func newServiceAccount() *datastore.ServiceAccount {
	now := time.Now().UTC().Truncate(time.Millisecond)
	return &datastore.ServiceAccount{
		UID:               newID(),
		Name:              "sa-" + newID()[:8],
		ResourceVersion:   "1",
		CreationTimestamp: now,
		CreationActor:     "test-admin",
		UpdateTimestamp:   now,
		UpdateActor:       "test-admin",
		PublicKeys: []datastore.ServiceAccountPublicKey{
			{KeyID: "key-1", Algorithm: "Ed25519", PublicKey: []byte("stub-public-key-bytes"), EnrolledAt: now},
		},
	}
}

func newNamespace(tier datastore.NamespaceTier) *datastore.Namespace {
	now := time.Now()
	id := newID()
	name := "ns-" + newID()[:8]
	return &datastore.Namespace{
		UID:               id,
		Name:              name,
		Tier:              tier,
		CreationTimestamp: now,
		CreationActor:     "test-user",
		UpdateTimestamp:   now,
		UpdateActor:       "test-user",
	}
}

func runOwnerReferenceLifecycleContract(t *testing.T, ds datastore.Datastore) {
	ctx := t.Context()
	owners, ok := ds.(datastore.OwnerReferenceStore)
	require.True(t, ok, "datastore must maintain owner-reference projections")

	namespaceName := "owner-refs-" + newID()[:8]
	namespaceUID := newID()
	now := time.Now().UTC().Truncate(time.Millisecond)
	encoded := func(refs ...catalog.OwnerReference) json.RawMessage {
		raw, err := json.Marshal(refs)
		require.NoError(t, err)
		return raw
	}
	require.NoError(t, ds.CreateNamespace(ctx, &datastore.Namespace{
		UID: namespaceUID, Name: namespaceName, CreationTimestamp: now,
	}))
	namespaceOwner := catalog.OwnerReference{
		APIVersion: "gitstore.dev/v1beta1", Kind: "Namespace",
		Name: namespaceName, UID: namespaceUID, BlockOwnerDeletion: true,
	}
	repositoryUID := newID()
	require.NoError(t, ds.CreateRepositoryInActiveNamespace(ctx, &datastore.Repository{
		UID: repositoryUID, ID: repositoryUID, RepositoryID: repositoryUID,
		Namespace: namespaceName, NamespaceID: namespaceName, Name: "catalog",
		CreationTimestamp: now, OwnerReferences: encoded(namespaceOwner),
	}))
	repository, err := ds.GetRepository(ctx, repositoryUID)
	require.NoError(t, err)
	var repositoryOwners []catalog.OwnerReference
	require.NoError(t, json.Unmarshal(repository.OwnerReferences, &repositoryOwners))
	require.Contains(t, repositoryOwners, namespaceOwner)

	repositoryOwner := catalog.OwnerReference{
		APIVersion: "gitstore.dev/v1beta1", Kind: "Repository",
		Name: "catalog", UID: repositoryUID, BlockOwnerDeletion: true, RepositoryID: repositoryUID,
	}
	parentUID, productUID := newID(), newID()
	parentOwner := catalog.OwnerReference{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy",
		Name: "parent", UID: parentUID, BlockOwnerDeletion: true, RepositoryID: repositoryUID,
	}
	productOwner := catalog.OwnerReference{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		Name: "parent-product", UID: productUID, BlockOwnerDeletion: true, RepositoryID: repositoryUID,
	}
	categoryProductOwner := parentOwner
	categoryProductOwner.BlockOwnerDeletion = false

	product := &datastore.Product{
		UID: newID(), Namespace: namespaceName, RepositoryID: repositoryUID,
		Name: "owned-product", ResourceVersion: "1", CreationTimestamp: now,
		OwnerReferences: encoded(repositoryOwner, categoryProductOwner),
	}
	require.NoError(t, ds.CreateProduct(ctx, product))
	// A Product with bound variants keeps its owner references, so the
	// variant's parent is a separate Product from the one edited below.
	variantParent := &datastore.Product{
		UID: productUID, Namespace: namespaceName, RepositoryID: repositoryUID,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1,
		Spec:                    json.RawMessage(`{"title":"Parent product","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`),
		TranslationTargetSource: datastore.TranslationTargetSourceIdentity{NamespaceUID: namespaceUID},
		Name:                    "parent-product", ResourceVersion: "1", CreationTimestamp: now,
		OwnerReferences: encoded(repositoryOwner),
	}
	require.NoError(t, ds.CreateProduct(ctx, variantParent))
	variant := &datastore.ProductVariant{
		UID: newID(), Namespace: namespaceName, RepositoryID: repositoryUID,
		Name: "variant-" + newID()[:8], SKU: "sku-" + newID()[:8],
		ProductRefName: variantParent.Name, ResourceVersion: "1", CreationTimestamp: now,
		OwnerReferences: encoded(repositoryOwner, productOwner),
		// A bound create carries a resolving selection and takes its claim.
		Spec: json.RawMessage(`{"productRef":{"name":"parent-product"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`),
	}
	require.NoError(t, ds.CreateProductVariant(ctx, testutil.ProductVariantSource(variant)))
	child := &datastore.CategoryTaxonomy{
		UID: newID(), Namespace: namespaceName, RepositoryID: repositoryUID,
		Name: "child-" + newID()[:8], ResourceVersion: "1", CreationTimestamp: now,
		OwnerReferences: encoded(repositoryOwner, parentOwner),
	}
	require.NoError(t, ds.CreateCategoryTaxonomy(ctx, child))
	collection := &datastore.Collection{
		UID: newID(), Namespace: namespaceName, RepositoryID: repositoryUID,
		Name: "collection-" + newID()[:8], ResourceVersion: "1", CreationTimestamp: now,
		OwnerReferences: encoded(repositoryOwner),
	}
	require.NoError(t, ds.CreateCollection(ctx, collection))
	file := &datastore.File{
		UID: newID(), Namespace: namespaceName, RepositoryID: repositoryUID,
		Name: "file-" + newID()[:8], ResourceVersion: "1", CreationTimestamp: now,
		OwnerReferences: encoded(repositoryOwner),
	}
	require.NoError(t, ds.CreateFile(ctx, file))

	scope := datastore.OwnerReferenceScope{Namespace: namespaceName, RepositoryID: repositoryUID}
	for _, ownerUID := range []string{repositoryUID, productUID, parentUID} {
		blocked, err := owners.HasBlockingOwnerDependents(ctx, scope, ownerUID)
		require.NoError(t, err)
		assert.True(t, blocked, "owner %s must have its blocking dependents projected", ownerUID)
	}

	var repositoryDependents []datastore.OwnerDependent
	cursor := ""
	for {
		page, err := owners.ListBlockingOwnerDependents(ctx, scope, repositoryUID, cursor, 2)
		require.NoError(t, err)
		repositoryDependents = append(repositoryDependents, page.Items...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Len(t, repositoryDependents, 6, "Repository ownership must cover every catalog kind and use bounded pages")

	nonBlocking, err := owners.ListNonBlockingProductOwnerDependents(ctx, scope, parentUID, "", 1)
	require.NoError(t, err)
	require.Len(t, nonBlocking.Items, 1)
	assert.Equal(t, product.UID, nonBlocking.Items[0].DependentUID)

	product.OwnerReferences = encoded(categoryProductOwner)
	product.ResourceVersion = "2"
	require.NoError(t, ds.UpdateProduct(ctx, product, "1"))
	repositoryDependents, cursor = nil, ""
	for {
		page, err := owners.ListBlockingOwnerDependents(ctx, scope, repositoryUID, cursor, 2)
		require.NoError(t, err)
		repositoryDependents = append(repositoryDependents, page.Items...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Len(t, repositoryDependents, 5, "removing one owner edge must not remove other dependents' edges")
	nonBlocking, err = owners.ListNonBlockingProductOwnerDependents(ctx, scope, parentUID, "", 1)
	require.NoError(t, err)
	require.Len(t, nonBlocking.Items, 1)
	assert.Equal(t, product.UID, nonBlocking.Items[0].DependentUID, "updating one edge must preserve the unrelated non-blocking owner")
}

// RunContractSuite runs the full contract suite against any Datastore implementation.
// Callers should pass a freshly initialised, empty store.
func RunContractSuite(t *testing.T, ds datastore.Datastore) {
	t.Helper()
	ctx := context.Background()

	t.Run("Translation/SourceCAS", func(t *testing.T) {
		runTranslationSourceContract(t, ds)
	})
	t.Run("Translation/InstrumentedSourceCAS", func(t *testing.T) {
		runTranslationSourceContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/SourceAuditDiscovery", func(t *testing.T) {
		runTranslationSourceAuditContract(t, ds)
	})
	t.Run("Translation/TargetSourceAudit", func(t *testing.T) {
		runTranslationTargetSourceAuditContract(t, ds)
	})
	t.Run("Translation/InstrumentedTargetSourceAudit", func(t *testing.T) {
		runTranslationTargetSourceAuditContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/TargetSourceBackfill", func(t *testing.T) {
		runTranslationTargetSourceBackfillContract(t, ds)
	})
	t.Run("Translation/InstrumentedTargetSourceBackfill", func(t *testing.T) {
		runTranslationTargetSourceBackfillContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/SourceAuditRecovery", func(t *testing.T) {
		runTranslationSourceAuditRecoveryContract(t, ds)
	})
	t.Run("Translation/InstrumentedSourceAuditRecovery", func(t *testing.T) {
		runTranslationSourceAuditRecoveryContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/InstrumentedSourceAuditDiscovery", func(t *testing.T) {
		runTranslationSourceAuditContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/IndexAudit", func(t *testing.T) {
		runTranslationIndexAuditContract(t, ds)
	})
	t.Run("Translation/InstrumentedIndexAudit", func(t *testing.T) {
		runTranslationIndexAuditContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/CellAudit", func(t *testing.T) {
		runTranslationIndexCellAuditContract(t, ds)
	})
	t.Run("Translation/InstrumentedCellAudit", func(t *testing.T) {
		runTranslationIndexCellAuditContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/BoundedPages", func(t *testing.T) {
		runTranslationPagesContract(t, ds)
	})
	t.Run("Translation/JournalAndSourceUpdate", func(t *testing.T) {
		runTranslationJournalContract(t, ds)
	})
	t.Run("Translation/BindingCAS", func(t *testing.T) {
		runTranslationBindingContract(t, ds)
	})
	t.Run("Translation/InstrumentedBindingCAS", func(t *testing.T) {
		runTranslationBindingContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/EpochBudget", func(t *testing.T) {
		runTranslationEpochBudgetContract(t, ds)
	})
	t.Run("Translation/BindingByteBudget", func(t *testing.T) {
		runTranslationBindingByteBudgetContract(t, ds)
	})
	t.Run("Translation/IndexReservations", func(t *testing.T) {
		runTranslationIndexReservationContract(t, ds)
	})
	t.Run("Translation/IndexPublication", func(t *testing.T) {
		runTranslationIndexPublicationContract(t, ds)
	})
	t.Run("Translation/DependentPaging", func(t *testing.T) {
		runTranslationDependentPagingContract(t, ds)
	})
	t.Run("Translation/SourceIndexes", func(t *testing.T) {
		runTranslationSourceIndexesContract(t, ds)
	})
	t.Run("Translation/MaintenanceDiscovery", func(t *testing.T) {
		runTranslationMaintenanceContract(t, ds)
	})
	t.Run("Translation/Ownership", func(t *testing.T) {
		runTranslationOwnershipContract(t, ds)
	})
	t.Run("Translation/InstrumentedIndexes", func(t *testing.T) {
		decorated := datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop())
		runTranslationIndexReservationContract(t, decorated)
		runTranslationIndexPublicationContract(t, decorated)
		runTranslationDependentPagingContract(t, decorated)
		runTranslationSourceIndexesContract(t, decorated)
		runTranslationMaintenanceContract(t, decorated)
	})
	t.Run("Translation/TargetWriteFences", func(t *testing.T) {
		runTranslationTargetFenceContract(t, ds)
	})
	t.Run("Translation/TargetWriteFenceRaces", func(t *testing.T) {
		runTranslationTargetFenceRaceContract(t, ds)
	})
	t.Run("Translation/TargetWriteFenceValidation", func(t *testing.T) {
		runTranslationTargetFenceValidationContract(t, ds)
	})
	t.Run("Translation/InstrumentedTargetWriteFences", func(t *testing.T) {
		runTranslationTargetFenceContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})
	t.Run("Translation/TargetWriteFenceStatusRetry", func(t *testing.T) {
		runTranslationTargetFenceStatusRetryContract(t, ds)
	})
	t.Run("Translation/TargetRetiredUID", func(t *testing.T) {
		runTranslationTargetRetiredUIDContract(t, ds)
	})
	t.Run("Translation/TargetNamespacePageValidation", func(t *testing.T) {
		runTranslationTargetPageValidationContract(t, ds)
	})
	t.Run("Translation/TargetEvidenceProtocol", func(t *testing.T) {
		runTranslationTargetEvidenceProtocolContract(t, ds)
	})
	t.Run("Translation/InstrumentedTargetEvidenceProtocol", func(t *testing.T) {
		runTranslationTargetEvidenceProtocolContract(t, datastore.NewInstrumentedDatastore(ds, "contract", zap.NewNop()))
	})

	t.Run("Namespace/RBACBootstrapReceipt", func(t *testing.T) {
		namespace := newNamespace(datastore.NamespaceTierOrganization)
		namespace.Name = "gitstore-system"
		require.NoError(t, ds.CreateNamespace(ctx, namespace))
		datastore.NormalizeNamespaceContract(namespace)
		start := make(chan struct{})
		results := make(chan error, 2)
		for _, subject := range []string{"first-admin", "other-admin"} {
			copy := *namespace
			require.NoError(t, datastore.SetNamespaceRBACBootstrap(&copy, datastore.NamespaceRBACBootstrap{
				NamespaceUID: namespace.UID, RepositoryID: newID(), GitRef: "refs/heads/main",
				ExpectedCommit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Subject: subject,
			}))
			datastore.AdvanceNamespaceSystemVersion(&copy)
			go func() {
				<-start
				results <- ds.UpdateNamespace(ctx, &copy, namespace.ResourceVersion)
			}()
		}
		close(start)
		winners := 0
		for range 2 {
			if err := <-results; err == nil {
				winners++
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		}
		require.Equal(t, 1, winners)
		current, err := ds.GetNamespace(ctx, namespace.UID)
		require.NoError(t, err)
		receipt, err := datastore.ReadNamespaceRBACBootstrap(current)
		require.NoError(t, err)
		require.NotNil(t, receipt)
		receipt.Commit = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		version := current.ResourceVersion
		require.NoError(t, datastore.SetNamespaceRBACBootstrap(current, *receipt))
		datastore.AdvanceNamespaceSystemVersion(current)
		require.NoError(t, ds.UpdateNamespace(ctx, current, version))
		restarted, err := ds.GetNamespace(ctx, namespace.UID)
		require.NoError(t, err)
		version = restarted.ResourceVersion
		require.NoError(t, datastore.ApplyNamespaceStatusPatch(restarted, datastore.NamespaceStatusPatch{
			ResourceVersion: version, Conditions: []catalog.Condition{},
		}))
		require.NoError(t, ds.UpdateNamespace(ctx, restarted, version))
		restarted, err = ds.GetNamespace(ctx, namespace.UID)
		require.NoError(t, err)
		actual, err := datastore.ReadNamespaceRBACBootstrap(restarted)
		require.NoError(t, err)
		require.Equal(t, receipt, actual, "controller writes must retain the once-only receipt")
		version = restarted.ResourceVersion
		restarted.Status = namespace.Status
		datastore.AdvanceNamespaceSystemVersion(restarted)
		require.NoError(t, ds.UpdateNamespace(ctx, restarted, version), "omitting a receipt cannot erase it")
		restarted, err = ds.GetNamespace(ctx, namespace.UID)
		require.NoError(t, err)
		actual, err = datastore.ReadNamespaceRBACBootstrap(restarted)
		require.NoError(t, err)
		require.Equal(t, receipt, actual)
	})

	t.Run("RBAC", func(t *testing.T) {
		runRBACStoreContract(t, ds)
	})

	t.Run("OwnerReferenceLifecycle", func(t *testing.T) {
		runOwnerReferenceLifecycleContract(t, ds)
	})

	t.Run("Product/OwnerCAS", func(t *testing.T) {
		original := &datastore.Product{UID: newID(), Namespace: "cas-ns", Name: "cas-" + newID()[:8], ResourceVersion: "1", CreationTimestamp: time.Now(), Annotations: map[string]string{"gitstore.dev/owner": "alice"}, Body: "original"}
		require.NoError(t, ds.CreateProduct(ctx, original))
		winner := *original
		winner.ResourceVersion = "2"
		winner.Status = json.RawMessage(`{"phase":"new-owner"}`)
		winner.Annotations = map[string]string{"gitstore.dev/owner": "bob"}
		require.NoError(t, ds.UpdateProduct(ctx, &winner, "1"))
		stale := *original
		stale.ResourceVersion, stale.Body = "2", "stale overwrite"
		require.ErrorIs(t, ds.UpdateProduct(ctx, &stale, "1"), datastore.ErrConflict)
		current, err := ds.GetProduct(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "bob", current.Annotations["gitstore.dev/owner"])
		assert.Equal(t, "original", current.Body)
		assert.JSONEq(t, `{"phase":"new-owner"}`, string(current.Status))
		assert.Equal(t, "2", current.ResourceVersion)
		require.ErrorIs(t, ds.UpdateProduct(ctx, current, "2"), datastore.ErrConflict, "same-version replacement must not bypass CAS")
		current.ResourceVersion = "3"
		require.ErrorIs(t, ds.UpdateProduct(ctx, current, ""), datastore.ErrConflict, "empty expected version is not a wildcard")
		current.ResourceVersion = "4"
		require.ErrorIs(t, ds.UpdateProduct(ctx, current, "2"), datastore.ErrConflict, "skipped versions are rejected")

		results := make(chan error, 8)
		start := make(chan struct{})
		for i := range 8 {
			go func() {
				contender := *current
				contender.ResourceVersion = "3"
				contender.Annotations = map[string]string{"gitstore.dev/owner": fmt.Sprintf("owner-%d", i)}
				<-start
				results <- ds.UpdateProduct(ctx, &contender, "2")
			}()
		}

		close(start)
		winners := 0
		for range 8 {
			err := <-results
			if err == nil {
				winners++
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		}
		require.Equal(t, 1, winners, "one writer may consume a version")
		final, err := ds.GetProduct(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "3", final.ResourceVersion)
		assert.Contains(t, final.Annotations["gitstore.dev/owner"], "owner-")
		assert.Equal(t, "original", final.Body)
	})

	t.Run("CategoryTaxonomy/OwnerCAS", func(t *testing.T) {
		original := &datastore.CategoryTaxonomy{UID: newID(), Namespace: "cas-ns", Name: "cas-" + newID()[:8], ResourceVersion: "1", CreationTimestamp: time.Now(), Annotations: map[string]string{"gitstore.dev/owner": "alice"}, Body: "original"}
		require.NoError(t, ds.CreateCategoryTaxonomy(ctx, original))
		winner := *original
		winner.ResourceVersion = "2"
		winner.Status = json.RawMessage(`{"phase":"new-owner"}`)
		winner.Annotations = map[string]string{"gitstore.dev/owner": "bob"}
		require.NoError(t, ds.UpdateCategoryTaxonomy(ctx, &winner, "1"))
		stale := *original
		stale.ResourceVersion, stale.Body = "2", "stale overwrite"
		require.ErrorIs(t, ds.UpdateCategoryTaxonomy(ctx, &stale, "1"), datastore.ErrConflict)
		current, err := ds.GetCategoryTaxonomy(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "bob", current.Annotations["gitstore.dev/owner"])
		assert.Equal(t, "original", current.Body)
		assert.JSONEq(t, `{"phase":"new-owner"}`, string(current.Status))
		assert.Equal(t, "2", current.ResourceVersion)
		require.ErrorIs(t, ds.UpdateCategoryTaxonomy(ctx, current, "2"), datastore.ErrConflict, "same-version replacement must not bypass CAS")
		current.ResourceVersion = "3"
		require.ErrorIs(t, ds.UpdateCategoryTaxonomy(ctx, current, ""), datastore.ErrConflict, "empty expected version is not a wildcard")
		current.ResourceVersion = "4"
		require.ErrorIs(t, ds.UpdateCategoryTaxonomy(ctx, current, "2"), datastore.ErrConflict, "skipped versions are rejected")

		results := make(chan error, 8)
		start := make(chan struct{})
		for i := range 8 {
			go func() {
				contender := *current
				contender.ResourceVersion = "3"
				contender.Annotations = map[string]string{"gitstore.dev/owner": fmt.Sprintf("owner-%d", i)}
				<-start
				results <- ds.UpdateCategoryTaxonomy(ctx, &contender, "2")
			}()
		}
		close(start)
		winners := 0
		for range 8 {
			err := <-results
			if err == nil {
				winners++
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		}
		require.Equal(t, 1, winners, "one writer may consume a version")
		final, err := ds.GetCategoryTaxonomy(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "3", final.ResourceVersion)
		assert.Contains(t, final.Annotations["gitstore.dev/owner"], "owner-")
		assert.Equal(t, "original", final.Body)
	})

	t.Run("Collection/OwnerCAS", func(t *testing.T) {
		original := &datastore.Collection{UID: newID(), Namespace: "cas-ns", Name: "cas-" + newID()[:8], ResourceVersion: "1", CreationTimestamp: time.Now(), Annotations: map[string]string{"gitstore.dev/owner": "alice"}, Body: "original"}
		require.NoError(t, ds.CreateCollection(ctx, original))
		winner := *original
		winner.ResourceVersion = "2"
		winner.Status = json.RawMessage(`{"phase":"new-owner"}`)
		winner.Annotations = map[string]string{"gitstore.dev/owner": "bob"}
		require.NoError(t, ds.UpdateCollection(ctx, &winner, "1"))
		stale := *original
		stale.ResourceVersion, stale.Body = "2", "stale overwrite"
		require.ErrorIs(t, ds.UpdateCollection(ctx, &stale, "1"), datastore.ErrConflict)
		current, err := ds.GetCollection(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "bob", current.Annotations["gitstore.dev/owner"])
		assert.Equal(t, "original", current.Body)
		assert.JSONEq(t, `{"phase":"new-owner"}`, string(current.Status))
		assert.Equal(t, "2", current.ResourceVersion)
		require.ErrorIs(t, ds.UpdateCollection(ctx, current, "2"), datastore.ErrConflict, "same-version replacement must not bypass CAS")
		current.ResourceVersion = "3"
		require.ErrorIs(t, ds.UpdateCollection(ctx, current, ""), datastore.ErrConflict, "empty expected version is not a wildcard")
		current.ResourceVersion = "4"
		require.ErrorIs(t, ds.UpdateCollection(ctx, current, "2"), datastore.ErrConflict, "skipped versions are rejected")

		results := make(chan error, 8)
		start := make(chan struct{})
		for i := range 8 {
			go func() {
				contender := *current
				contender.ResourceVersion = "3"
				contender.Annotations = map[string]string{"gitstore.dev/owner": fmt.Sprintf("owner-%d", i)}
				<-start
				results <- ds.UpdateCollection(ctx, &contender, "2")
			}()
		}
		close(start)
		winners := 0
		for range 8 {
			err := <-results
			if err == nil {
				winners++
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		}
		require.Equal(t, 1, winners, "one writer may consume a version")
		final, err := ds.GetCollection(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "3", final.ResourceVersion)
		assert.Contains(t, final.Annotations["gitstore.dev/owner"], "owner-")
		assert.Equal(t, "original", final.Body)
	})

	t.Run("Collection/StatusWrite", func(t *testing.T) {
		count := func(n int64) datastore.CollectionStatusPatch {
			return datastore.CollectionStatusPatch{Resolved: &datastore.CollectionResolvedStatus{MemberCount: n}}
		}
		seed := func(t *testing.T, ns, repositoryID string) *datastore.Collection {
			c := &datastore.Collection{UID: newID(), Namespace: ns, Name: "status-" + newID()[:8], RepositoryID: repositoryID, ResourceVersion: "1",
				Generation: 4, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Labels: map[string]string{"tier": "gold"},
				Annotations: map[string]string{"gitstore.dev/owner": "alice"}, Spec: json.RawMessage(`{"title":"Summer"}`), Body: "authored",
				Status: json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True"}]}`)}
			require.NoError(t, ds.CreateCollection(ctx, c))
			return c
		}
		requireAuthoredIntact := func(t *testing.T, want, got *datastore.Collection) {
			t.Helper()
			assert.Equal(t, want.Generation, got.Generation)
			assert.Equal(t, want.Labels, got.Labels)
			assert.Equal(t, want.Annotations, got.Annotations)
			assert.JSONEq(t, string(want.Spec), string(got.Spec))
			assert.Equal(t, want.Body, got.Body)
			assert.Equal(t, want.RepositoryID, got.RepositoryID)
		}

		t.Run("CASAndAuthoredFieldsUntouched", func(t *testing.T) {
			original := seed(t, "status-ns", "")
			patch := count(3)
			patch.ResourceVersion = "1"
			patch.Conditions = []catalog.Condition{{Type: catalog.ConditionMembersResolved, Status: "True", Reason: "Evaluated"}}
			updated, err := ds.UpdateCollectionStatus(ctx, original.Namespace, original.Name, patch)
			require.NoError(t, err)
			assert.Equal(t, "2", updated.ResourceVersion)
			stored, err := ds.GetCollection(ctx, original.UID)
			require.NoError(t, err)
			assert.Equal(t, "2", stored.ResourceVersion)
			requireAuthoredIntact(t, original, stored)
			var status struct {
				Conditions []struct{ Type string } `json:"conditions"`
				Resolved   struct{ MemberCount int64 }
			}
			require.NoError(t, json.Unmarshal(stored.Status, &status))
			require.Len(t, status.Conditions, 2, "the admission-owned condition is preserved")
			assert.EqualValues(t, 3, status.Resolved.MemberCount)

			// The name and UID locators still resolve the same row.
			byName, err := ds.GetCollectionByName(ctx, original.Namespace, original.Name)
			require.NoError(t, err)
			assert.Equal(t, original.UID, byName.UID)

			// A stale precondition conflicts and does not overwrite.
			stale := count(9)
			stale.ResourceVersion = "1"
			_, err = ds.UpdateCollectionStatus(ctx, original.Namespace, original.Name, stale)
			require.ErrorIs(t, err, datastore.ErrConflict)
			stored, err = ds.GetCollection(ctx, original.UID)
			require.NoError(t, err)
			assert.Equal(t, "2", stored.ResourceVersion)
		})

		t.Run("ConcurrentWritersOneWins", func(t *testing.T) {
			original := seed(t, "status-ns", "")
			results := make(chan error, 8)
			start := make(chan struct{})
			for i := range 8 {
				go func() {
					patch := count(int64(i + 1))
					patch.ResourceVersion = "1"
					<-start
					_, err := ds.UpdateCollectionStatus(ctx, original.Namespace, original.Name, patch)
					results <- err
				}()
			}
			close(start)
			winners := 0
			for range 8 {
				if err := <-results; err == nil {
					winners++
				} else {
					require.ErrorIs(t, err, datastore.ErrConflict)
				}
			}
			assert.Equal(t, 1, winners, "one writer may consume a version")
			stored, err := ds.GetCollection(ctx, original.UID)
			require.NoError(t, err)
			assert.Equal(t, "2", stored.ResourceVersion)
		})

		t.Run("UnchangedResultIsNoOp", func(t *testing.T) {
			original := seed(t, "status-ns", "")
			patch := count(5)
			patch.ResourceVersion = "1"
			_, err := ds.UpdateCollectionStatus(ctx, original.Namespace, original.Name, patch)
			require.NoError(t, err)
			patch.ResourceVersion = "2"
			same, err := ds.UpdateCollectionStatus(ctx, original.Namespace, original.Name, patch)
			require.NoError(t, err)
			assert.Equal(t, "2", same.ResourceVersion, "an unchanged status must not advance the version")
			stored, err := ds.GetCollection(ctx, original.UID)
			require.NoError(t, err)
			assert.Equal(t, "2", stored.ResourceVersion)
		})

		t.Run("MissingAndInvalid", func(t *testing.T) {
			original := seed(t, "status-ns", "")
			_, err := ds.UpdateCollectionStatus(ctx, "status-ns", "ghost-"+newID()[:8], datastore.CollectionStatusPatch{ResourceVersion: "1"})
			require.ErrorIs(t, err, datastore.ErrNotFound)
			bad := count(-1)
			bad.ResourceVersion = "1"
			_, err = ds.UpdateCollectionStatus(ctx, original.Namespace, original.Name, bad)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		})

		t.Run("TerminatingNamespaceStillAllowsStatus", func(t *testing.T) {
			ns := newNamespace(datastore.NamespaceTierUser)
			require.NoError(t, ds.CreateNamespace(ctx, ns))
			original := seed(t, ns.Name, "")
			current, err := ds.GetNamespace(ctx, ns.UID)
			require.NoError(t, err)
			expected := current.ResourceVersion
			deletedAt := time.Now().UTC().Truncate(time.Millisecond)
			current.DeletionTimestamp = &deletedAt
			datastore.AdvanceNamespaceSystemVersion(current)
			require.NoError(t, ds.MarkNamespaceDeletion(ctx, current, expected))

			authored := *original
			authored.ResourceVersion = "2"
			require.Error(t, ds.UpdateCollection(ctx, &authored, "1"), "premise: the general write requires an active namespace")

			patch := count(2)
			patch.ResourceVersion = "1"
			updated, err := ds.UpdateCollectionStatus(ctx, ns.Name, original.Name, patch)
			require.NoError(t, err)
			assert.Equal(t, "2", updated.ResourceVersion)
		})
	})

	t.Run("ProductVariant/OwnerCAS", func(t *testing.T) {
		casNamespace := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, casNamespace), "owned variant writes need a live Namespace")
		original := &datastore.ProductVariant{SKU: newID(), ProductRefName: "parent", UID: newID(), Namespace: casNamespace.Name, Name: "cas-" + newID()[:8], ResourceVersion: "1", CreationTimestamp: time.Now(), Annotations: map[string]string{"gitstore.dev/owner": "alice"}, Body: "original"}
		require.NoError(t, ds.CreateProductVariant(ctx, testutil.ProductVariantSource(original)))
		winner := *original
		winner.ResourceVersion = "2"
		// Variant status is published by the status operation, not an authored update.
		winner.Annotations = map[string]string{"gitstore.dev/owner": "bob"}
		require.NoError(t, ds.UpdateProductVariant(ctx, &winner, "1"))
		stale := *original
		stale.ResourceVersion, stale.Body = "2", "stale overwrite"
		require.ErrorIs(t, ds.UpdateProductVariant(ctx, &stale, "1"), datastore.ErrConflict)
		current, err := ds.GetProductVariant(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "bob", current.Annotations["gitstore.dev/owner"])
		assert.Equal(t, "original", current.Body)
		assert.Equal(t, "2", current.ResourceVersion)
		require.ErrorIs(t, ds.UpdateProductVariant(ctx, current, "2"), datastore.ErrConflict, "same-version replacement must not bypass CAS")
		current.ResourceVersion = "3"
		require.ErrorIs(t, ds.UpdateProductVariant(ctx, current, ""), datastore.ErrConflict, "empty expected version is not a wildcard")
		current.ResourceVersion = "4"
		require.ErrorIs(t, ds.UpdateProductVariant(ctx, current, "2"), datastore.ErrConflict, "skipped versions are rejected")

		results := make(chan error, 8)
		start := make(chan struct{})
		for i := range 8 {
			go func() {
				contender := *current
				contender.ResourceVersion = "3"
				contender.Annotations = map[string]string{"gitstore.dev/owner": fmt.Sprintf("owner-%d", i)}
				<-start
				results <- ds.UpdateProductVariant(ctx, &contender, "2")
			}()
		}
		close(start)
		winners := 0
		for range 8 {
			err := <-results
			if err == nil {
				winners++
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		}
		require.Equal(t, 1, winners, "one writer may consume a version")
		final, err := ds.GetProductVariant(ctx, original.UID)
		require.NoError(t, err)
		assert.Equal(t, "3", final.ResourceVersion)
		assert.Contains(t, final.Annotations["gitstore.dev/owner"], "owner-")
		assert.Equal(t, "original", final.Body)
	})

	t.Run("Product/StatusCASPreservesSpecAndSynchronizesOwnerReferences", func(t *testing.T) {
		namespace := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, namespace))
		repositoryID := newID()
		require.NoError(t, ds.CreateRepository(ctx, &datastore.Repository{
			UID: repositoryID, Namespace: namespace.Name, Name: "catalog",
		}))
		product := newProduct()
		product.Namespace, product.RepositoryID = namespace.Name, repositoryID
		product.ResourceVersion, product.Generation = "1", 1
		product.Spec = json.RawMessage(`{"title":"Original Title"}`)
		product.Body, product.GitCommitSHA = "original body", "original-commit"
		product.Finalizers = []string{"gitstore.dev/product-protection"}
		ownerUID := newID()
		ownerReferences, err := json.Marshal([]catalog.OwnerReference{{
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy", Name: "category", UID: ownerUID,
		}})
		require.NoError(t, err)
		require.NoError(t, ds.CreateProduct(ctx, product))

		product.Spec = json.RawMessage(`{"title":"Updated Title"}`)
		product.Body, product.GitCommitSHA = "updated body", "updated-commit"
		product.ResourceVersion, product.Generation = "2", 2
		require.NoError(t, ds.UpdateProduct(ctx, product, "1"))
		patch := datastore.ProductStatusPatch{ResourceVersion: "1", OwnerReferences: ownerReferences}
		_, err = ds.UpdateProductStatus(ctx, product.Namespace, product.Name, patch)
		require.ErrorIs(t, err, datastore.ErrConflict)
		current, err := ds.GetProduct(ctx, product.UID)
		require.NoError(t, err)
		assert.JSONEq(t, `{"title":"Updated Title"}`, string(current.Spec))
		assert.Empty(t, current.OwnerReferences)

		patch.ResourceVersion = current.ResourceVersion
		updated, err := ds.UpdateProductStatus(ctx, product.Namespace, product.Name, patch)
		require.NoError(t, err)
		assert.Equal(t, current.Spec, updated.Spec)
		assert.Equal(t, current.Body, updated.Body)
		assert.Equal(t, current.GitCommitSHA, updated.GitCommitSHA)
		assert.Equal(t, current.Generation, updated.Generation)
		assert.Equal(t, current.UID, updated.UID)
		assert.Equal(t, current.Finalizers, updated.Finalizers)
		assert.Equal(t, "3", updated.ResourceVersion)
		assert.JSONEq(t, string(ownerReferences), string(updated.OwnerReferences))
		owners := ds.(datastore.OwnerReferenceStore)
		scope := datastore.OwnerReferenceScope{Namespace: product.Namespace, RepositoryID: repositoryID}
		page, err := owners.ListNonBlockingProductOwnerDependents(ctx, scope, ownerUID, "", 10)
		require.NoError(t, err)
		require.Len(t, page.Items, 1)
		assert.Equal(t, updated.ResourceVersion, page.Items[0].ResourceVersion)

		preserved, err := ds.UpdateProductStatus(ctx, product.Namespace, product.Name, datastore.ProductStatusPatch{ResourceVersion: updated.ResourceVersion})
		require.NoError(t, err)
		assert.JSONEq(t, string(ownerReferences), string(preserved.OwnerReferences))
		cleared, err := ds.UpdateProductStatus(ctx, product.Namespace, product.Name, datastore.ProductStatusPatch{
			ResourceVersion: preserved.ResourceVersion, OwnerReferences: json.RawMessage(`[]`),
		})
		require.NoError(t, err)
		assert.JSONEq(t, `[]`, string(cleared.OwnerReferences))
		page, err = owners.ListNonBlockingProductOwnerDependents(ctx, scope, ownerUID, "", 10)
		require.NoError(t, err)
		assert.Empty(t, page.Items)

		start := make(chan struct{})
		results := make(chan error, 2)
		for range 2 {
			go func() {
				<-start
				_, err := ds.UpdateProductStatus(ctx, product.Namespace, product.Name, datastore.ProductStatusPatch{
					ResourceVersion: cleared.ResourceVersion,
				})
				results <- err
			}()
		}
		close(start)
		first, second := <-results, <-results
		if first == nil {
			require.ErrorIs(t, second, datastore.ErrConflict)
		} else {
			require.ErrorIs(t, first, datastore.ErrConflict)
			require.NoError(t, second)
		}
	})

	t.Run("CanonicalEnvelope/AllResourcesRoundTrip", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		deletedAt := now.Add(time.Hour)
		ownerReferences := json.RawMessage(`[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Collection","name":"owner","uid":"00000000-0000-0000-0000-000000000001"}]`)
		spec := json.RawMessage(`{"displayName":"canonical"}`)
		status := json.RawMessage(`{"observedGeneration":7,"conditions":[]}`)
		labels := map[string]string{"environment": "test"}
		annotations := map[string]string{"gitstore.dev/note": "round-trip"}
		finalizers := []string{"gitstore.dev/test"}

		namespace := &datastore.Namespace{
			APIVersion:        "catalog.gitstore.dev/v1beta1",
			Kind:              "Namespace",
			UID:               newID(),
			Name:              "envelope-ns-" + newID()[:8],
			Title:             "Envelope Namespace",
			Tier:              datastore.NamespaceTierOrganization,
			Generation:        7,
			ResourceVersion:   "9",
			Revision:          "main@sha1:namespace",
			CreationTimestamp: now,
			CreationActor:     "creator",
			UpdateTimestamp:   now.Add(time.Minute),
			UpdateActor:       "updater",
			Labels:            labels,
			Annotations:       annotations,
			OwnerReferences:   ownerReferences,
			Finalizers:        finalizers,
			DeletionTimestamp: &deletedAt,
			SourcePath:        "namespaces/envelope.md",
			GitCommitSHA:      "namespace-sha",
			GitRef:            "refs/heads/main",
			Spec:              spec,
			Body:              "# Namespace body\n",
			Status:            status,
		}
		require.NoError(t, ds.CreateNamespace(ctx, namespace))
		gotNamespace, err := ds.GetNamespace(ctx, namespace.UID)
		require.NoError(t, err)
		assert.Equal(t, namespace, gotNamespace)

		activeNamespace := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, activeNamespace))
		repository := &datastore.Repository{
			APIVersion:        "catalog.gitstore.dev/v1beta1",
			Kind:              "Repository",
			UID:               newID(),
			Namespace:         activeNamespace.Name,
			Name:              "envelope-repo-" + newID()[:8],
			Generation:        7,
			ResourceVersion:   "9",
			Revision:          "main@sha1:repository",
			CreationTimestamp: now,
			CreationActor:     "creator",
			UpdateTimestamp:   now.Add(time.Minute),
			UpdateActor:       "updater",
			Labels:            labels,
			Annotations:       annotations,
			OwnerReferences:   ownerReferences,
			Finalizers:        finalizers,
			DeletionTimestamp: &deletedAt,
			RepositoryID:      newID(),
			SourcePath:        "repositories/envelope.md",
			GitCommitSHA:      "repository-sha",
			GitRef:            "refs/heads/main",
			Spec:              spec,
			Body:              "# Repository body\n",
			Status:            status,
			DefaultBranch:     "main",
			StorageClass:      "default",
		}
		require.NoError(t, ds.CreateRepository(ctx, repository))
		gotRepository, err := ds.GetRepository(ctx, repository.UID)
		require.NoError(t, err)
		assert.Equal(t, repository, gotRepository)

		catalogRepository := &datastore.Repository{
			UID: newID(), Namespace: activeNamespace.Name, Name: "catalog-" + newID()[:8],
			CreationTimestamp: now,
		}
		require.NoError(t, ds.CreateRepository(ctx, catalogRepository))
		product := newProduct()
		product.Namespace = activeNamespace.Name
		product.Generation, product.ResourceVersion, product.Revision = 7, "9", "main@sha1:product"
		product.CreationActor, product.UpdateTimestamp, product.UpdateActor = "creator", now.Add(time.Minute), "updater"
		product.CreationTimestamp = now
		product.Labels, product.Annotations = labels, annotations
		product.OwnerReferences, product.Finalizers, product.DeletionTimestamp = ownerReferences, finalizers, &deletedAt
		product.RepositoryID, product.SourcePath, product.GitCommitSHA, product.GitRef = catalogRepository.UID, "products/item.md", "product-sha", "refs/heads/main"
		product.Spec, product.Body, product.Status = spec, "# Product body\n", status
		require.NoError(t, ds.CreateProduct(ctx, product))
		gotProduct, err := ds.GetProduct(ctx, product.UID)
		require.NoError(t, err)
		assert.Equal(t, product, gotProduct)

		variant := &datastore.ProductVariant{
			UID: newID(), Namespace: activeNamespace.Name, Name: "variant-" + newID()[:8],
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
			Generation: 7, ResourceVersion: "9", Revision: "main@sha1:variant",
			CreationTimestamp: now, CreationActor: "creator", UpdateTimestamp: now.Add(time.Minute), UpdateActor: "updater",
			Labels: labels, Annotations: annotations, OwnerReferences: ownerReferences,
			Finalizers: finalizers, // termination is reachable only through the lifecycle store
			SKU:        "sku-" + newID()[:8], ProductRefName: product.Name,
			RepositoryID: catalogRepository.UID, SourcePath: "variants/item.md", GitCommitSHA: "variant-sha", GitRef: "refs/heads/main",
			Spec: spec, Body: "# Variant body\n", Status: status,
		}
		require.NoError(t, ds.CreateProductVariant(ctx, testutil.ProductVariantSource(variant)))
		gotVariant, err := ds.GetProductVariant(ctx, variant.UID)
		require.NoError(t, err)
		assert.Equal(t, variant, gotVariant)

		collection := newCollection()
		collection.Namespace, collection.CreationTimestamp = activeNamespace.Name, now
		collection.Generation, collection.ResourceVersion, collection.Revision = 7, "9", "main@sha1:collection"
		collection.CreationActor, collection.UpdateTimestamp, collection.UpdateActor = "creator", now.Add(time.Minute), "updater"
		collection.Labels, collection.Annotations, collection.OwnerReferences = labels, annotations, ownerReferences
		collection.Finalizers, collection.DeletionTimestamp = finalizers, &deletedAt
		collection.RepositoryID, collection.SourcePath, collection.GitCommitSHA, collection.GitRef = catalogRepository.UID, "collections/item.md", "collection-sha", "refs/heads/main"
		collection.Spec, collection.Body, collection.Status = spec, "# Collection body\n", status
		require.NoError(t, ds.CreateCollection(ctx, collection))
		gotCollection, err := ds.GetCollection(ctx, collection.UID)
		require.NoError(t, err)
		assert.Equal(t, collection, gotCollection)

		category := newCategoryTaxonomy()
		category.Namespace, category.CreationTimestamp = activeNamespace.Name, now
		category.Generation, category.ResourceVersion, category.Revision = 7, "9", "main@sha1:category"
		category.CreationActor, category.UpdateTimestamp, category.UpdateActor = "creator", now.Add(time.Minute), "updater"
		category.Labels, category.Annotations, category.OwnerReferences = labels, annotations, ownerReferences
		category.Finalizers, category.DeletionTimestamp = finalizers, &deletedAt
		category.RepositoryID, category.SourcePath, category.GitCommitSHA, category.GitRef = catalogRepository.UID, "categories/item.md", "category-sha", "refs/heads/main"
		category.Spec, category.Body, category.Status = spec, "# Category body\n", status
		require.NoError(t, ds.CreateCategoryTaxonomy(ctx, category))
		gotCategory, err := ds.GetCategoryTaxonomy(ctx, category.UID)
		require.NoError(t, err)
		assert.Equal(t, category, gotCategory)
	})

	t.Run("Product/CreateAndGet", func(t *testing.T) {
		p := newProduct()
		require.NoError(t, ds.CreateProduct(ctx, p))

		got, err := ds.GetProduct(ctx, p.UID)
		require.NoError(t, err)
		assert.Equal(t, p.UID, got.UID)
		assert.Equal(t, p.Name, got.Name)
		assert.Equal(t, p.Namespace, got.Namespace)
	})

	t.Run("Product/GetNotFound", func(t *testing.T) {
		_, err := ds.GetProduct(ctx, newID())
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Product/GetByName", func(t *testing.T) {
		p := newProduct()
		require.NoError(t, ds.CreateProduct(ctx, p))

		got, err := ds.GetProductByName(ctx, p.Namespace, p.Name)
		require.NoError(t, err)
		assert.Equal(t, p.UID, got.UID)
	})

	t.Run("Product/GetByNameNotFound", func(t *testing.T) {
		_, err := ds.GetProductByName(ctx, "test-ns", "does-not-exist-"+newID()[:8])
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Product/DuplicateUIDReturnsAlreadyExists", func(t *testing.T) {
		p := newProduct()
		require.NoError(t, ds.CreateProduct(ctx, p))
		err := ds.CreateProduct(ctx, p)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("Product/DuplicateNameReturnsAlreadyExists", func(t *testing.T) {
		p := newProduct()
		require.NoError(t, ds.CreateProduct(ctx, p))

		p2 := newProduct()
		p2.Name = p.Name // same name, different UID
		err := ds.CreateProduct(ctx, p2)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("Product/Update", func(t *testing.T) {
		p := newProduct()
		require.NoError(t, ds.CreateProduct(ctx, p))

		p.GitRef = "main"
		expected := p.ResourceVersion
		datastore.AdvanceProductSystemVersion(p)
		require.NoError(t, ds.UpdateProduct(ctx, p, expected))

		got, err := ds.GetProduct(ctx, p.UID)
		require.NoError(t, err)
		assert.Equal(t, "main", got.GitRef)
	})

	t.Run("Product/UpdateNotFound", func(t *testing.T) {
		p := newProduct()
		p.UID = newID() // does not exist
		err := ds.UpdateProduct(ctx, p, "1")
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Product/Delete", func(t *testing.T) {
		p := newProduct()
		require.NoError(t, ds.CreateProduct(ctx, p))
		require.NoError(t, ds.DeleteProduct(ctx, p.UID))

		_, err := ds.GetProduct(ctx, p.UID)
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Product/DeleteNotFound", func(t *testing.T) {
		err := ds.DeleteProduct(ctx, newID())
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("ConditionalDelete/RejectsStaleResourceVersion", func(t *testing.T) {
		product := newProduct()
		product.ResourceVersion = "2"
		require.NoError(t, ds.CreateProduct(ctx, product))
		require.ErrorIs(t, ds.DeleteProductWithResourceVersion(ctx, product.UID, "1"), datastore.ErrConflict)
		_, err := ds.GetProduct(ctx, product.UID)
		require.NoError(t, err)
		require.NoError(t, ds.DeleteProductWithResourceVersion(ctx, product.UID, "2"))

		collection := newCollection()
		collection.ResourceVersion = "2"
		require.NoError(t, ds.CreateCollection(ctx, collection))
		require.ErrorIs(t, ds.DeleteCollectionWithResourceVersion(ctx, collection.UID, "1"), datastore.ErrConflict)
		_, err = ds.GetCollection(ctx, collection.UID)
		require.NoError(t, err)
		require.NoError(t, ds.DeleteCollectionWithResourceVersion(ctx, collection.UID, "2"))

		variantNamespace := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, variantNamespace), "owned variant writes need a live Namespace")
		variant := &datastore.ProductVariant{
			UID: newID(), Namespace: variantNamespace.Name, Name: "variant-" + newID()[:8],
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", ResourceVersion: "2",
			SKU: "sku-" + newID()[:8], ProductRefName: "product-" + newID()[:8],
		}
		require.NoError(t, ds.CreateProductVariant(ctx, testutil.ProductVariantSource(variant)))
		require.ErrorIs(t, ds.DeleteProductVariantWithResourceVersion(ctx, variant.UID, "1"), datastore.ErrConflict)
		_, err = ds.GetProductVariant(ctx, variant.UID)
		require.NoError(t, err)
		require.NoError(t, ds.DeleteProductVariantWithResourceVersion(ctx, variant.UID, "2"))

		file := &datastore.File{
			UID: newID(), Namespace: "test-ns", Name: "file-" + newID()[:8],
			APIVersion: "storage.gitstore.dev/v1beta1", Kind: "File", ResourceVersion: "2",
		}
		require.NoError(t, ds.CreateFile(ctx, file))
		require.ErrorIs(t, ds.DeleteFileWithResourceVersion(ctx, file.UID, "1"), datastore.ErrConflict)
		_, err = ds.GetFile(ctx, file.UID)
		require.NoError(t, err)
		require.NoError(t, ds.DeleteFileWithResourceVersion(ctx, file.UID, "2"))
	})

	t.Run("Product/ListAll", func(t *testing.T) {
		before, err := ds.ListProducts(ctx, "test-ns", datastore.PageParams{})
		require.NoError(t, err)

		p1 := newProduct()
		p2 := newProduct()
		require.NoError(t, ds.CreateProduct(ctx, p1))
		require.NoError(t, ds.CreateProduct(ctx, p2))

		after, err := ds.ListProducts(ctx, "test-ns", datastore.PageParams{})
		require.NoError(t, err)
		assert.Equal(t, len(before.Items)+2, len(after.Items))
	})

	t.Run("Product/ListPaginated", func(t *testing.T) {
		require.NoError(t, ds.CreateProduct(ctx, newProduct()))
		require.NoError(t, ds.CreateProduct(ctx, newProduct()))

		result, err := ds.ListProducts(ctx, "test-ns", datastore.PageParams{First: 1})
		require.NoError(t, err)
		assert.Len(t, result.Items, 1)
		assert.True(t, result.HasNext)
	})

	t.Run("Product/SpecRoundTrip", func(t *testing.T) {
		p := newProduct()
		p.Spec = []byte(`{"title":"Widget","tags":["new"]}`)
		require.NoError(t, ds.CreateProduct(ctx, p))

		got, err := ds.GetProduct(ctx, p.UID)
		require.NoError(t, err)
		assert.Equal(t, string(p.Spec), string(got.Spec))
	})

	t.Run("Product/StatusRoundTrip", func(t *testing.T) {
		p := newProduct()
		p.Status = []byte(`{"observedGeneration":2,"conditions":[{"type":"READY","status":"TRUE","lastTransitionTime":"2026-01-01T00:00:00Z"}]}`)
		require.NoError(t, ds.CreateProduct(ctx, p))

		got, err := ds.GetProduct(ctx, p.UID)
		require.NoError(t, err)
		assert.Equal(t, string(p.Status), string(got.Status))
	})

	t.Run("CategoryTaxonomy/CreateAndGet", func(t *testing.T) {
		c := newCategoryTaxonomy()
		require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))

		got, err := ds.GetCategoryTaxonomyByName(ctx, c.Namespace, c.Name)
		require.NoError(t, err)
		assert.Equal(t, c.UID, got.UID)
		assert.Equal(t, c.Name, got.Name)
	})

	t.Run("CategoryTaxonomy/CreateTimestamp", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			timestamp time.Time
		}{
			{"zero", time.Time{}},
			{"explicit", time.Date(2026, 12, 8, 12, 34, 56, 123456789, time.FixedZone("offset", 3600))},
		} {
			t.Run(tc.name, func(t *testing.T) {
				c := newCategoryTaxonomy()
				c.CreationTimestamp = tc.timestamp
				require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))
				byUID, err := ds.GetCategoryTaxonomy(ctx, c.UID)
				require.NoError(t, err)
				byName, err := ds.GetCategoryTaxonomyByName(ctx, c.Namespace, c.Name)
				require.NoError(t, err)
				assert.False(t, byUID.CreationTimestamp.IsZero())
				assert.Equal(t, time.UTC, byUID.CreationTimestamp.Location())
				assert.Zero(t, byUID.CreationTimestamp.Nanosecond()%int(time.Millisecond))
				assert.Equal(t, byUID.CreationTimestamp, byName.CreationTimestamp)
				if !tc.timestamp.IsZero() {
					assert.Equal(t, tc.timestamp.UTC().Truncate(time.Millisecond), byUID.CreationTimestamp)
				}
			})
		}
	})

	t.Run("CategoryTaxonomy/GetByUID", func(t *testing.T) {
		c := newCategoryTaxonomy()
		require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))

		got, err := ds.GetCategoryTaxonomy(ctx, c.UID)
		require.NoError(t, err)
		assert.Equal(t, c.UID, got.UID)
		assert.Equal(t, c.Name, got.Name)
		assert.Equal(t, c.Namespace, got.Namespace)
	})

	t.Run("CategoryTaxonomy/GetByUIDNotFound", func(t *testing.T) {
		_, err := ds.GetCategoryTaxonomy(ctx, newID())
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("CategoryTaxonomy/GetNotFound", func(t *testing.T) {
		_, err := ds.GetCategoryTaxonomyByName(ctx, "test-ns", "does-not-exist-"+newID()[:8])
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("CategoryTaxonomy/DuplicateNameReturnsAlreadyExists", func(t *testing.T) {
		c := newCategoryTaxonomy()
		require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))

		c2 := newCategoryTaxonomy()
		c2.Name = c.Name
		err := ds.CreateCategoryTaxonomy(ctx, c2)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("CategoryTaxonomy/Update", func(t *testing.T) {
		c := newCategoryTaxonomy()
		require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))

		c.AncestorPath = "electronics"
		datastore.AdvanceCategoryTaxonomySystemVersion(c)
		require.NoError(t, ds.UpdateCategoryTaxonomy(ctx, c, "1"))

		got, err := ds.GetCategoryTaxonomyByName(ctx, c.Namespace, c.Name)
		require.NoError(t, err)
		assert.Equal(t, "electronics", got.AncestorPath)
	})

	t.Run("CategoryTaxonomy/UpdateNotFound", func(t *testing.T) {
		c := newCategoryTaxonomy()
		err := ds.UpdateCategoryTaxonomy(ctx, c, "1")
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("CategoryTaxonomy/UpdateIdentity", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			change func(*datastore.CategoryTaxonomy)
			want   error
		}{
			{"name", func(c *datastore.CategoryTaxonomy) { c.Name += "-changed" }, datastore.ErrConflict},
			{"name-without-timestamp", func(c *datastore.CategoryTaxonomy) {
				c.Name += "-changed"
				c.CreationTimestamp = time.Time{}
			}, datastore.ErrConflict},
			{"namespace", func(c *datastore.CategoryTaxonomy) { c.Namespace += "-changed" }, datastore.ErrNotFound},
			{"namespace-without-timestamp", func(c *datastore.CategoryTaxonomy) {
				c.Namespace += "-changed"
				c.CreationTimestamp = time.Time{}
			}, datastore.ErrConflict},
		} {
			t.Run(tc.name, func(t *testing.T) {
				original := newCategoryTaxonomy()
				require.NoError(t, ds.CreateCategoryTaxonomy(ctx, original))
				updated := *original
				tc.change(&updated)
				datastore.AdvanceCategoryTaxonomySystemVersion(&updated)
				require.ErrorIs(t, ds.UpdateCategoryTaxonomy(ctx, &updated, "1"), tc.want)

				got, err := ds.GetCategoryTaxonomy(ctx, original.UID)
				require.NoError(t, err)
				assert.Equal(t, original.Name, got.Name)
				assert.Equal(t, original.Namespace, got.Namespace)
				assert.Equal(t, original.ResourceVersion, got.ResourceVersion)
				got, err = ds.GetCategoryTaxonomyByName(ctx, original.Namespace, original.Name)
				require.NoError(t, err)
				assert.Equal(t, original.UID, got.UID)
				_, err = ds.GetCategoryTaxonomyByName(ctx, updated.Namespace, updated.Name)
				assert.ErrorIs(t, err, datastore.ErrNotFound)
			})
		}
	})

	t.Run("CategoryTaxonomy/UpdateCreationTimestamp", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			change  func(time.Time) time.Time
			wantErr error
		}{
			{"incorrect", func(ts time.Time) time.Time { return ts.Add(time.Second) }, datastore.ErrNotFound},
			{"omitted", func(time.Time) time.Time { return time.Time{} }, nil},
			{"same-millisecond", func(ts time.Time) time.Time { return ts.Add(time.Microsecond) }, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				original := newCategoryTaxonomy()
				original.CreationTimestamp = original.CreationTimestamp.UTC().Truncate(time.Millisecond)
				require.NoError(t, ds.CreateCategoryTaxonomy(ctx, original))
				updated := *original
				updated.CreationTimestamp = tc.change(original.CreationTimestamp)
				datastore.AdvanceCategoryTaxonomySystemVersion(&updated)
				err := ds.UpdateCategoryTaxonomy(ctx, &updated, original.ResourceVersion)
				if tc.wantErr != nil {
					require.ErrorIs(t, err, tc.wantErr)
				} else {
					require.NoError(t, err)
				}
				got, err := ds.GetCategoryTaxonomyByName(ctx, original.Namespace, original.Name)
				require.NoError(t, err)
				assert.True(t, original.CreationTimestamp.Equal(got.CreationTimestamp))
				byUID, err := ds.GetCategoryTaxonomy(ctx, original.UID)
				require.NoError(t, err)
				assert.True(t, original.CreationTimestamp.Equal(byUID.CreationTimestamp))
				if tc.wantErr != nil {
					assert.Equal(t, original.ResourceVersion, got.ResourceVersion)
				}
			})
		}
	})

	t.Run("Collection/CreateAndGet", func(t *testing.T) {
		c := newCollection()
		require.NoError(t, ds.CreateCollection(ctx, c))

		got, err := ds.GetCollection(ctx, c.UID)
		require.NoError(t, err)
		assert.Equal(t, c.UID, got.UID)
		assert.Equal(t, c.Name, got.Name)
	})

	t.Run("Collection/GetNotFound", func(t *testing.T) {
		_, err := ds.GetCollection(ctx, newID())
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Collection/GetByName", func(t *testing.T) {
		c := newCollection()
		require.NoError(t, ds.CreateCollection(ctx, c))

		got, err := ds.GetCollectionByName(ctx, c.Namespace, c.Name)
		require.NoError(t, err)
		assert.Equal(t, c.UID, got.UID)
	})

	t.Run("Collection/GetByNameNotFound", func(t *testing.T) {
		_, err := ds.GetCollectionByName(ctx, "test-store", "name-does-not-exist-"+newID()[:8])
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Collection/DuplicateNameReturnsAlreadyExists", func(t *testing.T) {
		c := newCollection()
		require.NoError(t, ds.CreateCollection(ctx, c))

		c2 := newCollection()
		c2.Name = c.Name
		err := ds.CreateCollection(ctx, c2)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("Collection/Update", func(t *testing.T) {
		c := newCollection()
		require.NoError(t, ds.CreateCollection(ctx, c))

		c.Body = "Updated description"
		expected := c.ResourceVersion
		datastore.AdvanceCollectionSystemVersion(c)
		require.NoError(t, ds.UpdateCollection(ctx, c, expected))

		got, err := ds.GetCollection(ctx, c.UID)
		require.NoError(t, err)
		assert.Equal(t, "Updated description", got.Body)
	})

	t.Run("Collection/UpdateNotFound", func(t *testing.T) {
		c := newCollection()
		c.UID = newID()
		err := ds.UpdateCollection(ctx, c, "1")
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Collection/ListByNamespace", func(t *testing.T) {
		ns := "list-ns-" + newID()[:8]
		for i := 0; i < 3; i++ {
			c := newCollection()
			c.Namespace = ns
			c.Name = fmt.Sprintf("coll-%d-%s", i, newID()[:6])
			require.NoError(t, ds.CreateCollection(ctx, c))
		}
		result, err := ds.ListCollections(ctx, ns, datastore.PageParams{First: 10})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(result.Items), 3)
	})

	// ── ListProductsByLabelSelector ───────────────────────────────────────────

	t.Run("ListProductsByLabelSelector/MatchLabels", func(t *testing.T) {
		ns := "sel-ns-" + newID()[:8]
		p1 := newProduct()
		p1.Namespace = ns
		p1.Name = "sel-p1-" + newID()[:6]
		p1.Labels = map[string]string{"env": "prod", "tier": "web"}
		require.NoError(t, ds.CreateProduct(ctx, p1))

		p2 := newProduct()
		p2.Namespace = ns
		p2.Name = "sel-p2-" + newID()[:6]
		p2.Labels = map[string]string{"env": "staging"}
		require.NoError(t, ds.CreateProduct(ctx, p2))

		sel := catalog.LabelSelector{MatchLabels: map[string]string{"env": "prod"}}
		result, err := ds.ListProductsByLabelSelector(ctx, ns, sel)
		require.NoError(t, err)
		require.Len(t, result, 1)
		assert.Equal(t, p1.UID, result[0].UID)
	})

	t.Run("ListProductsByLabelSelector/NoMatch", func(t *testing.T) {
		ns := "sel-nomatch-" + newID()[:8]
		p := newProduct()
		p.Namespace = ns
		p.Name = "product-" + newID()[:6]
		p.Labels = map[string]string{"env": "dev"}
		require.NoError(t, ds.CreateProduct(ctx, p))

		sel := catalog.LabelSelector{MatchLabels: map[string]string{"env": "prod"}}
		result, err := ds.ListProductsByLabelSelector(ctx, ns, sel)
		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("ListProductsByLabelSelector/EmptySelector", func(t *testing.T) {
		ns := "sel-empty-" + newID()[:8]
		p := newProduct()
		p.Namespace = ns
		p.Name = "product-" + newID()[:6]
		p.Labels = map[string]string{"env": "prod"}
		require.NoError(t, ds.CreateProduct(ctx, p))

		sel := catalog.LabelSelector{}
		result, err := ds.ListProductsByLabelSelector(ctx, ns, sel)
		require.NoError(t, err)
		assert.Empty(t, result)
	})

	t.Run("ListProductsByLabelSelector/MatchExpressions_NotIn", func(t *testing.T) {
		ns := "sel-notin-" + newID()[:8]
		pApple := newProduct()
		pApple.Namespace = ns
		pApple.Name = "apple-" + newID()[:6]
		pApple.Labels = map[string]string{"brand": "apple"}
		require.NoError(t, ds.CreateProduct(ctx, pApple))

		pSamsung := newProduct()
		pSamsung.Namespace = ns
		pSamsung.Name = "samsung-" + newID()[:6]
		pSamsung.Labels = map[string]string{"brand": "samsung"}
		require.NoError(t, ds.CreateProduct(ctx, pSamsung))

		sel := catalog.LabelSelector{
			MatchExpressions: []catalog.LabelSelectorRequirement{
				{Key: "brand", Operator: "NotIn", Values: []string{"apple"}},
			},
		}
		result, err := ds.ListProductsByLabelSelector(ctx, ns, sel)
		require.NoError(t, err)
		require.Len(t, result, 1)
		assert.Equal(t, pSamsung.UID, result[0].UID)
	})

	t.Run("ListProductsByLabelSelector/MatchExpressions_Exists", func(t *testing.T) {
		ns := "sel-exists-" + newID()[:8]
		pFeatured := newProduct()
		pFeatured.Namespace = ns
		pFeatured.Name = "featured-" + newID()[:6]
		pFeatured.Labels = map[string]string{"featured": "true"}
		require.NoError(t, ds.CreateProduct(ctx, pFeatured))

		pPlain := newProduct()
		pPlain.Namespace = ns
		pPlain.Name = "plain-" + newID()[:6]
		pPlain.Labels = map[string]string{"other": "val"}
		require.NoError(t, ds.CreateProduct(ctx, pPlain))

		sel := catalog.LabelSelector{
			MatchExpressions: []catalog.LabelSelectorRequirement{
				{Key: "featured", Operator: "Exists"},
			},
		}
		result, err := ds.ListProductsByLabelSelector(ctx, ns, sel)
		require.NoError(t, err)
		require.Len(t, result, 1)
		assert.Equal(t, pFeatured.UID, result[0].UID)
	})

	t.Run("ListProductsByLabelSelector/MatchExpressions_DoesNotExist", func(t *testing.T) {
		ns := "sel-dne-" + newID()[:8]
		pSale := newProduct()
		pSale.Namespace = ns
		pSale.Name = "sale-" + newID()[:6]
		pSale.Labels = map[string]string{"sale": "true"}
		require.NoError(t, ds.CreateProduct(ctx, pSale))

		pNoSale := newProduct()
		pNoSale.Namespace = ns
		pNoSale.Name = "no-sale-" + newID()[:6]
		pNoSale.Labels = map[string]string{"other": "val"}
		require.NoError(t, ds.CreateProduct(ctx, pNoSale))

		sel := catalog.LabelSelector{
			MatchExpressions: []catalog.LabelSelectorRequirement{
				{Key: "sale", Operator: "DoesNotExist"},
			},
		}
		result, err := ds.ListProductsByLabelSelector(ctx, ns, sel)
		require.NoError(t, err)
		require.Len(t, result, 1)
		assert.Equal(t, pNoSale.UID, result[0].UID)
	})

	t.Run("ListProductsByLabelSelector/MatchExpressions_In", func(t *testing.T) {
		ns := "sel-in-" + newID()[:8]
		pProd := newProduct()
		pProd.Namespace = ns
		pProd.Name = "env-prod-" + newID()[:6]
		pProd.Labels = map[string]string{"env": "prod"}
		require.NoError(t, ds.CreateProduct(ctx, pProd))

		pStaging := newProduct()
		pStaging.Namespace = ns
		pStaging.Name = "env-staging-" + newID()[:6]
		pStaging.Labels = map[string]string{"env": "staging"}
		require.NoError(t, ds.CreateProduct(ctx, pStaging))

		sel := catalog.LabelSelector{
			MatchExpressions: []catalog.LabelSelectorRequirement{
				{Key: "env", Operator: "In", Values: []string{"prod"}},
			},
		}
		result, err := ds.ListProductsByLabelSelector(ctx, ns, sel)
		require.NoError(t, err)
		require.Len(t, result, 1)
		assert.Equal(t, pProd.UID, result[0].UID)
	})

	// ── Namespace ─────────────────────────────────────────────────────────────

	t.Run("Namespace/TestCreateNamespace_success", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		got, err := ds.GetNamespace(ctx, ns.UID)
		require.NoError(t, err)
		assert.Equal(t, ns.UID, got.UID)
		assert.Equal(t, ns.Name, got.Name)
		assert.Equal(t, ns.Tier, got.Tier)
		assert.Equal(t, ns.CreationActor, got.CreationActor)
	})

	t.Run("Namespace/TestCreateNamespace_duplicateIdentifier", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierOrganization)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		ns2 := newNamespace(datastore.NamespaceTierUser)
		ns2.Name = ns.Name // same name
		err := ds.CreateNamespace(ctx, ns2)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("Namespace/TestCreateNamespace_duplicateUID", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierOrganization)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		duplicateUID := newNamespace(datastore.NamespaceTierUser)
		duplicateUID.UID = ns.UID
		err := ds.CreateNamespace(ctx, duplicateUID)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("Namespace/TestCreateNamespace_acrossTiers", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		// same name, different tier — must still conflict
		nsOrg := newNamespace(datastore.NamespaceTierOrganization)
		nsOrg.Name = ns.Name
		err := ds.CreateNamespace(ctx, nsOrg)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("Namespace/TestGetNamespaceByName_notFound", func(t *testing.T) {
		_, err := ds.GetNamespaceByName(ctx, "does-not-exist-"+newID()[:8])
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Namespace/TestListNamespaces_empty", func(t *testing.T) {
		// fresh store or just verify list succeeds
		nss, err := ds.ListNamespaces(ctx, datastore.PageParams{})
		require.NoError(t, err)
		assert.NotNil(t, nss)
	})

	t.Run("Namespace/TestListNamespaces_multiple", func(t *testing.T) {
		before, err := ds.ListNamespaces(ctx, datastore.PageParams{})
		require.NoError(t, err)

		ns1 := newNamespace(datastore.NamespaceTierUser)
		ns2 := newNamespace(datastore.NamespaceTierOrganization)
		require.NoError(t, ds.CreateNamespace(ctx, ns1))
		require.NoError(t, ds.CreateNamespace(ctx, ns2))

		after, err := ds.ListNamespaces(ctx, datastore.PageParams{})
		require.NoError(t, err)
		assert.Equal(t, len(before.Items)+2, len(after.Items))
	})

	t.Run("Namespace/TestGetNamespace_byID_success", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		got, err := ds.GetNamespace(ctx, ns.UID)
		require.NoError(t, err)
		assert.Equal(t, ns.UID, got.UID)
	})

	t.Run("Namespace/TestGetNamespaceByName_success", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		got, err := ds.GetNamespaceByName(ctx, ns.Name)
		require.NoError(t, err)
		assert.Equal(t, ns.UID, got.UID)
		assert.Equal(t, ns.Name, got.Name)
	})

	t.Run("Namespace/TestResourceContractRoundTrip", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierOrganization)
		deletionTimestamp := time.Now().UTC().Truncate(time.Millisecond)
		ns.Generation = 7
		ns.ResourceVersion = "11"
		ns.Status = []byte(`{"observedGeneration":7,"conditions":[{"type":"Ready","status":"True"}]}`)
		ns.DeletionTimestamp = &deletionTimestamp
		ns.Finalizers = []string{datastore.NamespaceForegroundDeletionFinalizer}
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		got, err := ds.GetNamespace(ctx, ns.UID)
		require.NoError(t, err)
		assert.Equal(t, ns.Generation, got.Generation)
		assert.Equal(t, ns.ResourceVersion, got.ResourceVersion)
		assert.JSONEq(t, string(ns.Status), string(got.Status))
		assert.Equal(t, ns.DeletionTimestamp, got.DeletionTimestamp)
		assert.Equal(t, ns.Finalizers, got.Finalizers)
	})

	t.Run("Namespace/TestOptimisticUpdate", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))
		stale := *ns
		expectedVersion := ns.ResourceVersion

		ns.Title = "updated"
		datastore.AdvanceNamespaceSystemVersion(ns)
		require.NoError(t, ds.UpdateNamespace(ctx, ns, expectedVersion))

		stale.Title = "stale"
		datastore.AdvanceNamespaceSystemVersion(&stale)
		assert.ErrorIs(t, ds.UpdateNamespace(ctx, &stale, expectedVersion), datastore.ErrConflict)

		got, err := ds.GetNamespace(ctx, ns.UID)
		require.NoError(t, err)
		assert.Equal(t, "updated", got.Title)
		assert.Equal(t, ns.ResourceVersion, got.ResourceVersion)
	})

	t.Run("Namespace/TestDeleteWithResourceVersion", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))
		assert.ErrorIs(t, ds.DeleteNamespaceWithResourceVersion(ctx, ns.UID, "stale"), datastore.ErrConflict)
		got, err := ds.GetNamespaceByName(ctx, ns.Name)
		require.NoError(t, err)
		assert.Equal(t, ns.UID, got.UID, "a rejected delete must leave lookup projections intact")
		listed, err := ds.ListNamespaces(ctx, datastore.PageParams{First: 100})
		require.NoError(t, err)
		listedAfterConflict := false
		for _, candidate := range listed.Items {
			listedAfterConflict = listedAfterConflict || candidate.UID == ns.UID
		}
		assert.True(t, listedAfterConflict, "a rejected delete must leave the bootstrap list intact")
		assert.ErrorIs(t, ds.DeleteNamespaceWithResourceVersion(ctx, ns.UID, ns.ResourceVersion), datastore.ErrConflict,
			"active namespaces cannot be finalized")
		expectedVersion := ns.ResourceVersion
		deletedAt := time.Now().UTC().Truncate(time.Millisecond)
		ns.DeletionTimestamp = &deletedAt
		datastore.AdvanceNamespaceSystemVersion(ns)
		require.NoError(t, ds.MarkNamespaceDeletion(ctx, ns, expectedVersion))
		require.NoError(t, ds.DeleteNamespaceWithResourceVersion(ctx, ns.UID, ns.ResourceVersion))

		_, err = ds.GetNamespace(ctx, ns.UID)
		assert.ErrorIs(t, err, datastore.ErrNotFound)
		_, err = ds.GetNamespaceByName(ctx, ns.Name)
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Namespace/TestDeleteNamespace_success", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))
		require.NoError(t, ds.DeleteNamespace(ctx, ns.UID))

		_, err := ds.GetNamespace(ctx, ns.UID)
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Namespace/TestDeleteNamespace_notFound", func(t *testing.T) {
		err := ds.DeleteNamespace(ctx, newID())
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("Namespace/TestDeleteNamespace_thenGetReturnsNotFound", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierOrganization)
		require.NoError(t, ds.CreateNamespace(ctx, ns))
		require.NoError(t, ds.DeleteNamespace(ctx, ns.UID))

		_, errID := ds.GetNamespace(ctx, ns.UID)
		assert.ErrorIs(t, errID, datastore.ErrNotFound)

		_, errIdent := ds.GetNamespaceByName(ctx, ns.Name)
		assert.ErrorIs(t, errIdent, datastore.ErrNotFound)
	})

	t.Run("Namespace/TestHasRepositories", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))

		has, err := ds.HasRepositories(ctx, ns.Name)
		require.NoError(t, err)
		assert.False(t, has)

		repo := newRepository(ns.Name)
		require.NoError(t, ds.CreateRepository(ctx, repo))

		has, err = ds.HasRepositories(ctx, ns.Name)
		require.NoError(t, err)
		assert.True(t, has)

		require.NoError(t, ds.DeleteRepository(ctx, repo.UID))

		has, err = ds.HasRepositories(ctx, ns.Name)
		require.NoError(t, err)
		assert.False(t, has)
	})

	t.Run("Namespace/TestRepositoryLifecycleCoordination", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))
		repository := newRepository(ns.Name)

		require.NoError(t, ds.CreateRepositoryInActiveNamespace(ctx, repository))
		current, err := ds.GetNamespace(ctx, ns.UID)
		require.NoError(t, err)
		deletedAt := time.Now().UTC().Truncate(time.Millisecond)
		expectedResourceVersion := current.ResourceVersion
		current.DeletionTimestamp = &deletedAt
		datastore.AdvanceNamespaceSystemVersion(current)
		require.ErrorIs(t, ds.MarkNamespaceDeletion(ctx, current, expectedResourceVersion), datastore.ErrNamespaceNotEmpty)

		require.NoError(t, ds.DeleteRepository(ctx, repository.UID))
		current, err = ds.GetNamespace(ctx, ns.UID)
		require.NoError(t, err)
		expectedResourceVersion = current.ResourceVersion
		current.DeletionTimestamp = &deletedAt
		datastore.AdvanceNamespaceSystemVersion(current)
		require.NoError(t, ds.MarkNamespaceDeletion(ctx, current, expectedResourceVersion))

		late := newRepository(ns.Name)
		require.ErrorIs(t, ds.CreateRepositoryInActiveNamespace(ctx, late), datastore.ErrNamespaceNotActive)
	})

	t.Run("Repository/TestDuplicateUIDAndScopedName", func(t *testing.T) {
		namespace := "repo-uniqueness-" + newID()[:8]
		repository := newRepository(namespace)
		repository.Name = "shared-name"
		require.NoError(t, ds.CreateRepository(ctx, repository))

		duplicateUID := newRepository(namespace)
		duplicateUID.UID = repository.UID
		require.ErrorIs(t, ds.CreateRepository(ctx, duplicateUID), datastore.ErrAlreadyExists)

		duplicateName := newRepository(namespace)
		duplicateName.Name = repository.Name
		require.ErrorIs(t, ds.CreateRepository(ctx, duplicateName), datastore.ErrAlreadyExists)

		otherNamespace := newRepository("other-" + namespace)
		otherNamespace.Name = repository.Name
		require.NoError(t, ds.CreateRepository(ctx, otherNamespace))
	})

	t.Run("Repository/TestGlobalListing", func(t *testing.T) {
		lister, ok := ds.(datastore.GlobalRepositoryLister)
		require.True(t, ok)

		first := newRepository("global-a-" + newID()[:8])
		second := newRepository("global-b-" + newID()[:8])
		first.CreationTimestamp = time.Now().UTC().Add(-time.Second)
		second.CreationTimestamp = time.Now().UTC()
		require.NoError(t, ds.CreateRepository(ctx, first))
		require.NoError(t, ds.CreateRepository(ctx, second))

		result, err := lister.ListRepositories(ctx, datastore.PageParams{First: 1})
		require.NoError(t, err)
		require.Len(t, result.Items, 1)
		assert.True(t, result.HasNext)
	})

	t.Run("Repository/TestMappingRename", func(t *testing.T) {
		repositoryID := newID()
		fromNamespace := "mapping-from-" + newID()[:8]
		from := newNamespace(datastore.NamespaceTierUser)
		from.Name = fromNamespace
		require.NoError(t, ds.CreateNamespace(ctx, from))
		mapping := &datastore.NamespaceMapping{
			Namespace:    fromNamespace,
			Name:         "old-name",
			RepositoryID: repositoryID,
		}
		require.NoError(t, ds.CreateNamespaceMapping(ctx, mapping))
		require.NoError(t, ds.CreateNamespaceMapping(ctx, mapping))

		require.NoError(t, ds.RenameRepository(ctx, fromNamespace, "old-name", "new-name"))
		_, err := ds.LookupRepository(ctx, fromNamespace, "old-name")
		require.ErrorIs(t, err, datastore.ErrNotFound)

		got, err := ds.LookupRepository(ctx, fromNamespace, "new-name")
		require.NoError(t, err)
		assert.Equal(t, repositoryID, got.RepositoryID)
		assert.Equal(t, fromNamespace, got.Namespace)
	})

	// ── HasCatalogResources ───────────────────────────────────────────────────

	t.Run("Repository/TestHasCatalogResources", func(t *testing.T) {
		ns := newNamespace(datastore.NamespaceTierUser)
		require.NoError(t, ds.CreateNamespace(ctx, ns))
		repo := newRepository(ns.Name)
		require.NoError(t, ds.CreateRepository(ctx, repo))

		has, err := ds.HasCatalogResources(ctx, repo.UID)
		require.NoError(t, err)
		assert.False(t, has)

		p := newProduct()
		p.Namespace = ns.Name
		p.RepositoryID = repo.UID
		require.NoError(t, ds.CreateProduct(ctx, p))
		has, err = ds.HasCatalogResources(ctx, repo.UID)
		require.NoError(t, err)
		assert.True(t, has)
		require.NoError(t, ds.DeleteProduct(ctx, p.UID))

		v := &datastore.ProductVariant{
			UID:               newID(),
			Namespace:         ns.Name,
			Name:              "variant-" + newID()[:8],
			APIVersion:        "catalog.gitstore.dev/v1beta1",
			Kind:              "ProductVariant",
			CreationTimestamp: time.Now(),
			SKU:               "sku-" + newID()[:8],
			ProductRefName:    "product-" + newID()[:8],
			RepositoryID:      repo.UID,
		}
		require.NoError(t, ds.CreateProductVariant(ctx, testutil.ProductVariantSource(v)))
		has, err = ds.HasCatalogResources(ctx, repo.UID)
		require.NoError(t, err)
		assert.True(t, has)
		require.NoError(t, ds.DeleteProductVariant(ctx, v.UID))

		c := newCategoryTaxonomy()
		c.Namespace = ns.Name
		c.RepositoryID = repo.UID
		require.NoError(t, ds.CreateCategoryTaxonomy(ctx, c))
		has, err = ds.HasCatalogResources(ctx, repo.UID)
		require.NoError(t, err)
		assert.True(t, has)
		require.NoError(t, ds.DeleteCategoryTaxonomy(ctx, c.UID))

		coll := newCollection()
		coll.Namespace = ns.Name
		coll.RepositoryID = repo.UID
		require.NoError(t, ds.CreateCollection(ctx, coll))
		has, err = ds.HasCatalogResources(ctx, repo.UID)
		require.NoError(t, err)
		assert.True(t, has)
		require.NoError(t, ds.DeleteCollection(ctx, coll.UID))

		file := &datastore.File{
			UID: newID(), Namespace: ns.Name, Name: "file-" + newID()[:8],
			RepositoryID: repo.UID, ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		}
		require.NoError(t, ds.CreateFile(ctx, file))
		has, err = ds.HasCatalogResources(ctx, repo.UID)
		require.NoError(t, err)
		assert.True(t, has, "File must block deletion just like every other repository resource")
		require.NoError(t, ds.DeleteFile(ctx, file.UID))

		has, err = ds.HasCatalogResources(ctx, repo.UID)
		require.NoError(t, err)
		assert.False(t, has)
	})

	// ── ServiceAccount (spec 061) ──────────────────────────────────────────────

	t.Run("ServiceAccount/CreateAndGetByUID", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		got, err := ds.GetServiceAccountByUID(ctx, sa.UID)
		require.NoError(t, err)
		assert.Equal(t, sa.UID, got.UID)
		assert.Equal(t, sa.Name, got.Name)
		require.Len(t, got.PublicKeys, 1)
		assert.Equal(t, sa.PublicKeys[0].KeyID, got.PublicKeys[0].KeyID)
	})

	t.Run("ServiceAccount/GetByUIDNotFound", func(t *testing.T) {
		_, err := ds.GetServiceAccountByUID(ctx, newID())
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("ServiceAccount/GetBySubject", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		got, err := ds.GetServiceAccountBySubject(ctx, sa.Name)
		require.NoError(t, err)
		assert.Equal(t, sa.UID, got.UID)
	})

	t.Run("ServiceAccount/GetBySubjectNotFound", func(t *testing.T) {
		_, err := ds.GetServiceAccountBySubject(ctx, "does-not-exist-"+newID()[:8])
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("ServiceAccount/DuplicateUIDReturnsAlreadyExists", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))
		err := ds.CreateServiceAccount(ctx, sa)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("ServiceAccount/DuplicateSubjectReturnsAlreadyExists", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		sa2 := newServiceAccount()
		sa2.Name = sa.Name // same global name, different UID
		err := ds.CreateServiceAccount(ctx, sa2)
		assert.ErrorIs(t, err, datastore.ErrAlreadyExists)
	})

	t.Run("ServiceAccount/UpdateKeysAddAndRemove", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		add := []datastore.ServiceAccountPublicKey{
			{KeyID: "key-2", Algorithm: "Ed25519", PublicKey: []byte("second-key"), EnrolledAt: time.Now().UTC()},
		}
		updated, err := ds.UpdateServiceAccountKeys(ctx, sa.UID, add, []string{"key-1"}, sa.ResourceVersion)
		require.NoError(t, err)
		require.Len(t, updated.PublicKeys, 1)
		assert.Equal(t, "key-2", updated.PublicKeys[0].KeyID)
		assert.NotEqual(t, sa.ResourceVersion, updated.ResourceVersion)

		got, err := ds.GetServiceAccountByUID(ctx, sa.UID)
		require.NoError(t, err)
		require.Len(t, got.PublicKeys, 1)
		assert.Equal(t, "key-2", got.PublicKeys[0].KeyID)
	})

	t.Run("ServiceAccount/UpdateKeysStaleResourceVersionReturnsConflict", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		_, err := ds.UpdateServiceAccountKeys(ctx, sa.UID, nil, nil, "stale-version")
		assert.ErrorIs(t, err, datastore.ErrConflict)
	})

	t.Run("ServiceAccount/UpdateKeysEmptyResultReturnsInvalidArgument", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		_, err := ds.UpdateServiceAccountKeys(ctx, sa.UID, nil, []string{"key-1"}, sa.ResourceVersion)
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
	})

	t.Run("ServiceAccount/SetDisabled", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		require.NoError(t, ds.SetServiceAccountDisabled(ctx, sa.UID, true))
		got, err := ds.GetServiceAccountByUID(ctx, sa.UID)
		require.NoError(t, err)
		assert.True(t, got.Disabled)
		assert.NotEqual(t, sa.ResourceVersion, got.ResourceVersion)
		assert.Equal(t, sa.UID, got.UID) // UID survives Disabled toggle

		require.NoError(t, ds.SetServiceAccountDisabled(ctx, sa.UID, false))
		got, err = ds.GetServiceAccountByUID(ctx, sa.UID)
		require.NoError(t, err)
		assert.False(t, got.Disabled)
	})

	t.Run("ServiceAccount/SetDisabledNotFound", func(t *testing.T) {
		err := ds.SetServiceAccountDisabled(ctx, newID(), true)
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("ServiceAccount/Delete", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))
		require.NoError(t, ds.DeleteServiceAccount(ctx, sa.UID))

		_, err := ds.GetServiceAccountByUID(ctx, sa.UID)
		assert.ErrorIs(t, err, datastore.ErrNotFound)
		_, err = ds.GetServiceAccountBySubject(ctx, sa.Name)
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("ServiceAccount/DeleteNotFound", func(t *testing.T) {
		err := ds.DeleteServiceAccount(ctx, newID())
		assert.ErrorIs(t, err, datastore.ErrNotFound)
	})

	t.Run("ServiceAccount/DeleteThenNameIsReusable", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))
		require.NoError(t, ds.DeleteServiceAccount(ctx, sa.UID))

		recreated := newServiceAccount()
		recreated.Name = sa.Name
		require.NoError(t, ds.CreateServiceAccount(ctx, recreated))
		assert.NotEqual(t, sa.UID, recreated.UID)
	})

	t.Run("ServiceAccount/ListIncludesCreated", func(t *testing.T) {
		sa := newServiceAccount()
		require.NoError(t, ds.CreateServiceAccount(ctx, sa))

		page, err := ds.ListServiceAccounts(ctx, datastore.PageParams{})
		require.NoError(t, err)
		found := false
		for _, item := range page.Items {
			if item.UID == sa.UID {
				found = true
				break
			}
		}
		assert.True(t, found, "expected created service account %s to be present in ListServiceAccounts", sa.UID)
	})

	t.Run("ServiceAccount/AssertionReplayConsumesAtomically", func(t *testing.T) {
		const consumers = 8
		jtiDigest := "replay-" + newID()
		expiresAt := time.Now().Add(time.Minute)
		results := make(chan bool, consumers)
		errors := make(chan error, consumers)
		var wg sync.WaitGroup
		wg.Add(consumers)
		for range consumers {
			go func() {
				defer wg.Done()
				consumed, err := ds.TryConsumeServiceAccountAssertion(ctx, jtiDigest, expiresAt)
				if err != nil {
					errors <- err
					return
				}
				results <- consumed
			}()
		}
		wg.Wait()
		close(results)
		close(errors)

		for err := range errors {
			require.NoError(t, err)
		}
		consumed := 0
		for result := range results {
			if result {
				consumed++
			}
		}
		assert.Equal(t, 1, consumed)
	})

	t.Run("ServiceAccount/AssertionReplayRejectsExpiredWindow", func(t *testing.T) {
		_, err := ds.TryConsumeServiceAccountAssertion(ctx, "expired-"+newID(), time.Now().Add(-time.Second))
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
	})

	t.Run("CategoryAncestorIndex", func(t *testing.T) {
		runCategoryAncestorIndexContract(t, ds)
	})

	t.Run("Repository/MissingParentRejectsAllCatalogWrites", func(t *testing.T) {
		for _, kind := range []string{"Product", "ProductVariant", "CategoryTaxonomy", "Collection", "File"} {
			t.Run(kind, func(t *testing.T) {
				ns := newNamespace(datastore.NamespaceTierUser)
				require.NoError(t, ds.CreateNamespace(ctx, ns))
				repo := &datastore.Repository{UID: newID(), Namespace: ns.Name, Name: "catalog"}
				require.NoError(t, ds.CreateRepositoryInActiveNamespace(ctx, repo))
				uid, missingRepositoryID := newID(), newID()
				now := time.Now().UTC().Truncate(time.Millisecond)
				var repositoryID *string
				var create, update func() error
				switch kind {
				case "Product":
					r := &datastore.Product{UID: uid, Namespace: ns.Name, Name: "child", ResourceVersion: "1", CreationTimestamp: now}
					repositoryID = &r.RepositoryID
					create = func() error { return ds.CreateProduct(ctx, r) }
					update = func() error { return ds.UpdateProduct(ctx, r, "1") }
				case "ProductVariant":
					r := &datastore.ProductVariant{UID: uid, Namespace: ns.Name, Name: "child", SKU: "child", ProductRefName: "parent", ResourceVersion: "1", CreationTimestamp: now}
					repositoryID = &r.RepositoryID
					create = func() error { return ds.CreateProductVariant(ctx, testutil.ProductVariantSource(r)) }
					update = func() error { return ds.UpdateProductVariant(ctx, r, "1") }
				case "CategoryTaxonomy":
					r := &datastore.CategoryTaxonomy{UID: uid, Namespace: ns.Name, Name: "child", ResourceVersion: "1", CreationTimestamp: now}
					repositoryID = &r.RepositoryID
					create = func() error { return ds.CreateCategoryTaxonomy(ctx, r) }
					update = func() error { return ds.UpdateCategoryTaxonomy(ctx, r, "1") }
				case "Collection":
					r := &datastore.Collection{UID: uid, Namespace: ns.Name, Name: "child", ResourceVersion: "1", CreationTimestamp: now}
					repositoryID = &r.RepositoryID
					create = func() error { return ds.CreateCollection(ctx, r) }
					update = func() error { return ds.UpdateCollection(ctx, r, "1") }
				case "File":
					r := &datastore.File{UID: uid, Namespace: ns.Name, Name: "child", ResourceVersion: "1", CreationTimestamp: now}
					repositoryID = &r.RepositoryID
					create = func() error { return ds.CreateFile(ctx, r) }
					update = func() error { return ds.UpdateFile(ctx, r, r.ResourceVersion) }
				default:
					t.Fatalf("unhandled kind %s", kind)
				}
				*repositoryID = missingRepositoryID
				require.ErrorIs(t, create(), datastore.ErrNotFound)
				*repositoryID = repo.UID
				require.NoError(t, create(), "rejected admission must not leave an authoritative row")
				*repositoryID = missingRepositoryID
				require.ErrorIs(t, update(), datastore.ErrNotFound)
				blocked, err := ds.HasCatalogResources(ctx, repo.UID)
				require.NoError(t, err)
				require.True(t, blocked, "rejected update must retain the original membership")
			})
		}
	})
}

// ── CategoryAncestorIndex helpers ────────────────────────────────────────────

// seedCategory creates a category and, when path is given, records it as
// status.resolved.path (root-to-self, last element = name).
func seedCategory(t *testing.T, ds datastore.Datastore, ns, name string, path ...string) *datastore.CategoryTaxonomy {
	t.Helper()
	c := newCategoryTaxonomyInNS(ns)
	c.Name = name
	require.NoError(t, ds.CreateCategoryTaxonomy(context.Background(), c))
	if len(path) == 0 {
		return c
	}
	return setResolvedPath(t, ds, ns, name, path...)
}

func setResolvedPath(t *testing.T, ds datastore.Datastore, ns, name string, path ...string) *datastore.CategoryTaxonomy {
	t.Helper()
	ctx := context.Background()
	current, err := ds.GetCategoryTaxonomyByName(ctx, ns, name)
	require.NoError(t, err)
	updated, err := ds.UpdateCategoryTaxonomyStatus(ctx, ns, name, datastore.CategoryTaxonomyStatusPatch{
		ResourceVersion: current.ResourceVersion,
		Resolved:        &catalog.ResolvedCategoryTaxonomy{Depth: int8(len(path) - 1), Path: path},
	})
	require.NoError(t, err)
	return updated
}

func categoryIndex(t *testing.T, ds datastore.Datastore) datastore.CategoryAncestorIndex {
	t.Helper()
	index, ok := ds.(datastore.CategoryAncestorIndex)
	require.True(t, ok, "backend must implement datastore.CategoryAncestorIndex")
	return index
}

func ensureCategoryAncestorCoverage(t *testing.T, ds datastore.Datastore, namespace string) {
	t.Helper()
	capable, ok := ds.(datastore.CategoryAncestorProjectionMaintenanceCapable)
	if !ok || capable.CategoryAncestorProjectionMaintenanceStore() == nil {
		return
	}
	readiness, ok := ds.(datastore.CategoryAncestorIndexReadiness)
	require.True(t, ok)
	maintenance := capable.CategoryAncestorProjectionMaintenanceStore()
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	for range 4096 {
		_, err := readiness.BeginCategoryAncestorRead(ctx, namespace)
		if err == nil {
			return
		}
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		_, err = maintenance.MaintainCategoryAncestorIndex(ctx, 64)
		require.NoError(t, err)
	}
	t.Fatal("category ancestor coverage did not become ready")
}

// descendants lists the full subtree as "name@depth" in index order.
func descendants(t *testing.T, ds datastore.Datastore, ns, ancestor string, includeSelf bool, maxDepth int) []string {
	t.Helper()
	ensureCategoryAncestorCoverage(t, ds, ns)
	result, err := categoryIndex(t, ds).ListCategoryDescendants(context.Background(), datastore.CategoryDescendantQuery{
		Namespace: ns, Ancestor: ancestor, IncludeSelf: includeSelf, MaxDepth: maxDepth,
		Page: datastore.PageParams{First: 100},
	})
	require.NoError(t, err)
	out := make([]string, 0, len(result.Items))
	for _, item := range result.Items {
		out = append(out, fmt.Sprintf("%s@%d", item.Name, item.Depth))
	}
	return out
}

func runCategoryAncestorIndexContract(t *testing.T, ds datastore.Datastore) {
	ctx := context.Background()
	newIndexNamespace := func(t *testing.T) string {
		t.Helper()
		namespace := newNamespace(datastore.NamespaceTierOrganization)
		require.NoError(t, ds.CreateNamespace(ctx, namespace))
		return namespace.Name
	}

	// electronics
	// |- computers
	// |  `- laptops
	// `- computers-refurb
	//    `- phones
	newTree := func(t *testing.T) string {
		ns := newIndexNamespace(t)
		seedCategory(t, ds, ns, "electronics", "electronics")
		seedCategory(t, ds, ns, "computers", "electronics", "computers")
		seedCategory(t, ds, ns, "computers-refurb", "electronics", "computers-refurb")
		seedCategory(t, ds, ns, "laptops", "electronics", "computers", "laptops")
		seedCategory(t, ds, ns, "phones", "electronics", "computers-refurb", "phones")
		return ns
	}

	t.Run("MatchesWholePathSegmentsOnly", func(t *testing.T) {
		ns := newTree(t)
		assert.Equal(t, []string{"laptops@1"}, descendants(t, ds, ns, "computers", false, 0))
		assert.Equal(t, []string{"phones@1"}, descendants(t, ds, ns, "computers-refurb", false, 0))
	})

	t.Run("IncludeSelfAndOrdering", func(t *testing.T) {
		ns := newTree(t)
		assert.Equal(t, []string{"computers@0", "laptops@1"}, descendants(t, ds, ns, "computers", true, 0))
		assert.Equal(t,
			[]string{"computers@1", "computers-refurb@1", "laptops@2", "phones@2"},
			descendants(t, ds, ns, "electronics", false, 0))
		assert.Equal(t, "electronics@0", descendants(t, ds, ns, "electronics", true, 0)[0])
		assert.Empty(t, descendants(t, ds, ns, "unknown", true, 0))
	})

	t.Run("MaxDepth", func(t *testing.T) {
		ns := newTree(t)
		assert.Equal(t, []string{"computers@1", "computers-refurb@1"}, descendants(t, ds, ns, "electronics", false, 1))
		assert.Equal(t,
			[]string{"electronics@0", "computers@1", "computers-refurb@1"},
			descendants(t, ds, ns, "electronics", true, 1))
	})

	t.Run("ReparentRemovesStaleRows", func(t *testing.T) {
		ns := newTree(t)
		setResolvedPath(t, ds, ns, "laptops", "electronics", "computers-refurb", "laptops")
		assert.Empty(t, descendants(t, ds, ns, "computers", false, 0))
		assert.Equal(t, []string{"laptops@1", "phones@1"}, descendants(t, ds, ns, "computers-refurb", false, 0))
		assert.Equal(t,
			[]string{"computers@1", "computers-refurb@1", "laptops@2", "phones@2"},
			descendants(t, ds, ns, "electronics", false, 0))

		// Promoting to a root drops every old ancestor row.
		setResolvedPath(t, ds, ns, "laptops", "laptops")
		assert.NotContains(t, descendants(t, ds, ns, "electronics", false, 0), "laptops@2")
		assert.Equal(t, []string{"laptops@0"}, descendants(t, ds, ns, "laptops", true, 0))
	})

	t.Run("FinalRemovalDeletesRows", func(t *testing.T) {
		ns := newTree(t)
		laptops, err := ds.GetCategoryTaxonomyByName(ctx, ns, "laptops")
		require.NoError(t, err)
		lifecycle, ok := ds.(datastore.CategoryTaxonomyDeletionStore)
		require.True(t, ok)
		marked, err := lifecycle.MarkCategoryTaxonomyDeletion(ctx, ns, "laptops", laptops.ResourceVersion, time.Now())
		require.NoError(t, err)
		// Foreground deletion keeps the rows until final removal.
		assert.Contains(t, descendants(t, ds, ns, "computers", false, 0), "laptops@1")
		_, err = lifecycle.CompleteCategoryTaxonomyDeletion(ctx, ns, "laptops", marked.ResourceVersion, marked.UID)
		require.NoError(t, err)
		assert.Empty(t, descendants(t, ds, ns, "computers", false, 0))
		assert.NotContains(t, descendants(t, ds, ns, "electronics", false, 0), "laptops@2")

		// DeleteCategoryTaxonomy removes rows as well.
		phones, err := ds.GetCategoryTaxonomyByName(ctx, ns, "phones")
		require.NoError(t, err)
		require.NoError(t, ds.DeleteCategoryTaxonomy(ctx, phones.UID))
		assert.Empty(t, descendants(t, ds, ns, "computers-refurb", false, 0))
		assert.Equal(t, []string{"computers@1", "computers-refurb@1"}, descendants(t, ds, ns, "electronics", false, 0))
	})

	t.Run("NullResolvedOwnsNoRows", func(t *testing.T) {
		ns := newIndexNamespace(t)
		seedCategory(t, ds, ns, "draft")
		assert.Empty(t, descendants(t, ds, ns, "draft", true, 0))

		// A status write without Resolved leaves existing rows untouched.
		seedCategory(t, ds, ns, "root", "root")
		current, err := ds.GetCategoryTaxonomyByName(ctx, ns, "root")
		require.NoError(t, err)
		_, err = ds.UpdateCategoryTaxonomyStatus(ctx, ns, "root", datastore.CategoryTaxonomyStatusPatch{
			ResourceVersion: current.ResourceVersion,
			Conditions:      []catalog.Condition{},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"root@0"}, descendants(t, ds, ns, "root", true, 0))
	})

	t.Run("RepeatedStatusWritesAreIdempotent", func(t *testing.T) {
		ns := newTree(t)
		want := descendants(t, ds, ns, "electronics", true, 0)
		for range 3 {
			setResolvedPath(t, ds, ns, "laptops", "electronics", "computers", "laptops")
		}
		assert.Equal(t, want, descendants(t, ds, ns, "electronics", true, 0))
		assert.Equal(t, []string{"laptops@1"}, descendants(t, ds, ns, "computers", false, 0))
	})

	t.Run("ConcurrentWritesKeepHigherResourceVersion", func(t *testing.T) {
		ns := newTree(t)
		base, err := ds.GetCategoryTaxonomyByName(ctx, ns, "laptops")
		require.NoError(t, err)

		parents := []string{"computers", "computers-refurb", "electronics"}
		var wg sync.WaitGroup
		results := make([]error, len(parents))
		for i, parent := range parents {
			wg.Add(1)
			go func() {
				defer wg.Done()
				path := []string{"electronics", parent, "laptops"}
				if parent == "electronics" {
					path = []string{"electronics", "laptops"}
				}
				_, results[i] = ds.UpdateCategoryTaxonomyStatus(ctx, ns, "laptops", datastore.CategoryTaxonomyStatusPatch{
					ResourceVersion: base.ResourceVersion,
					Resolved:        &catalog.ResolvedCategoryTaxonomy{Depth: int8(len(path) - 1), Path: path},
				})
			}()
		}
		wg.Wait()
		winners := 0
		for _, err := range results {
			if err == nil {
				winners++
			} else {
				assert.ErrorIs(t, err, datastore.ErrConflict)
			}
		}
		require.Equal(t, 1, winners, "exactly one writer may win the resource-version CAS")

		// Rows follow the stored (winning) path, with no leftovers from losers.
		stored, err := ds.GetCategoryTaxonomyByName(ctx, ns, "laptops")
		require.NoError(t, err)
		path, err := datastore.CategoryResolvedPath(string(stored.Status))
		require.NoError(t, err)
		require.NotEmpty(t, path)
		holders := 0
		for _, parent := range parents {
			for _, entry := range descendants(t, ds, ns, parent, false, 0) {
				if len(entry) >= 7 && entry[:7] == "laptops" {
					holders++
					if parent != "electronics" {
						assert.Equal(t, path[len(path)-2], parent)
					}
				}
			}
		}
		// electronics always holds laptops (depth 1 or 2); exactly one parent
		// among computers/computers-refurb holds it when it is not a direct child.
		if len(path) == 3 {
			assert.Equal(t, 2, holders)
		} else {
			assert.Equal(t, 1, holders)
		}
	})

	t.Run("ValidatesQuery", func(t *testing.T) {
		ns := newIndexNamespace(t)
		ensureCategoryAncestorCoverage(t, ds, ns)
		index := categoryIndex(t, ds)
		_, err := index.ListCategoryDescendants(ctx, datastore.CategoryDescendantQuery{Namespace: ns})
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
		_, err = index.ListCategoryDescendants(ctx, datastore.CategoryDescendantQuery{
			Namespace: ns, Ancestor: "a", MaxDepth: datastore.MaxCategoryHierarchyDepth + 1,
		})
		assert.ErrorIs(t, err, datastore.ErrInvalidArgument)
	})
}
