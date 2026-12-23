// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type resolutionFixture struct {
	store        datastore.Datastore
	parent       *datastore.Product
	variants     []*datastore.ProductVariant
	repositoryID string
	created      time.Time
}

// newResolutionFixture creates a Product with one keyed Choice option and
// count variants that select its only value. Like the ordinary authoring path,
// the variants are stored unbound; the first positive observation binds them.
func newResolutionFixture(t *testing.T, ds datastore.Datastore, count int) resolutionFixture {
	t.Helper()
	namespace := "resolve-" + uuid.NewString()[:8]
	namespaceUID := uuid.NewString()
	require.NoError(t, ds.CreateNamespace(t.Context(), &datastore.Namespace{UID: namespaceUID, Name: namespace, ResourceVersion: "1"}))
	repository := &datastore.Repository{UID: uuid.NewString(), Namespace: namespace, Name: "catalog", ResourceVersion: "1"}
	require.NoError(t, ds.CreateRepository(t.Context(), repository))
	source := datastore.TranslationTargetSourceIdentity{NamespaceUID: namespaceUID}
	created := time.Now().UTC().Truncate(time.Millisecond)
	parent := &datastore.Product{
		UID: uuid.NewString(), Namespace: namespace, Name: "parent", ResourceVersion: "1", RepositoryID: repository.UID,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1, CreationTimestamp: created,
		TranslationTargetSource: source,
		Spec:                    json.RawMessage(`{"title":"Parent","options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`),
	}
	require.NoError(t, ds.CreateProduct(t.Context(), parent))
	parent, err := ds.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	fixture := resolutionFixture{store: ds, parent: parent, repositoryID: repository.UID, created: created}
	for range count {
		fixture.addVariant(t, nil)
	}
	return fixture
}

// addVariant creates one more unbound variant selecting the parent's only
// value. prepare may seed foreign envelope state, which only creation accepts:
// authored updates never write status, owner references or finalizers.
func (f *resolutionFixture) addVariant(t *testing.T, prepare func(*datastore.ProductVariant)) *datastore.ProductVariant {
	t.Helper()
	i := len(f.variants)
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: f.parent.Namespace, Name: "variant-" + string(rune('a'+i)),
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", RepositoryID: f.repositoryID,
		CreationTimestamp: f.created.Add(time.Duration(i+1) * time.Millisecond), ResourceVersion: "1", Generation: 1,
		ProductRefName: f.parent.Name, TranslationTargetSource: f.parent.TranslationTargetSource,
		Spec:   json.RawMessage(`{"productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`),
		Status: json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True","observedGeneration":1}]}`),
	}
	if prepare != nil {
		prepare(variant)
	}
	require.NoError(t, f.store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(variant)))
	stored, err := f.store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	f.variants = append(f.variants, stored)
	return stored
}

func (f resolutionFixture) patch(variant *datastore.ProductVariant, optionsAccepted bool) datastore.ProductVariantStatusPatch {
	status := catalog.ConditionFalse
	if optionsAccepted {
		status = catalog.ConditionTrue
	}
	return datastore.ProductVariantStatusPatch{
		ResourceVersion: variant.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: f.parent.Name, UID: f.parent.UID, ResourceVersion: f.parent.ResourceVersion,
		},
		Conditions: []catalog.Condition{
			{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: variant.Generation},
			{Type: catalog.ConditionOptionsAccepted, Status: status, ObservedGeneration: variant.Generation},
		},
	}
}

func resolvedSelectionHash(t *testing.T, variant *datastore.ProductVariant) string {
	t.Helper()
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(variant.Status, &status))
	require.NotNil(t, status.Resolved)
	return status.Resolved.SelectedOptionsHash
}

// RunProductVariantParentResolutionContract verifies that the controller's
// parent observation resolves an ordinarily stored variant, that one canonical
// combination can be accepted by only one variant, and that final removal
// releases it.
func RunProductVariantParentResolutionContract(t *testing.T, ds datastore.Datastore) {
	t.Run("a held combination is accepted once and released at removal", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 2)
		lifecycle, ok := ds.(datastore.ProductVariantLifecycleStore)
		require.True(t, ok)
		first, second := f.variants[0], f.variants[1]

		resolved, err := lifecycle.UpdateProductVariantStatus(t.Context(), first.Namespace, first.Name, first.UID, f.patch(first, true))
		require.NoError(t, err)
		assert.NotEmpty(t, resolvedSelectionHash(t, resolved), "the winner records the canonical selection")

		repeated, err := lifecycle.UpdateProductVariantStatus(t.Context(), first.Namespace, first.Name, first.UID, f.patch(resolved, true))
		require.NoError(t, err)
		assert.Equal(t, resolved.ResourceVersion, repeated.ResourceVersion, "an unchanged resolution does not advance the version")

		_, err = lifecycle.UpdateProductVariantStatus(t.Context(), second.Namespace, second.Name, second.UID, f.patch(second, true))
		require.ErrorIs(t, err, datastore.ErrProjectionNotReady, "a held combination cannot be reported accepted twice")

		conflicted, err := lifecycle.UpdateProductVariantStatus(t.Context(), second.Namespace, second.Name, second.UID, f.patch(second, false))
		require.NoError(t, err, "the conflict is reported explicitly as not accepted")
		assert.Empty(t, resolvedSelectionHash(t, conflicted))

		terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), first.UID, repeated.ResourceVersion,
			datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
		require.NoError(t, err)
		require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), first.UID, terminating.ResourceVersion))

		accepted, err := lifecycle.UpdateProductVariantStatus(t.Context(), second.Namespace, second.Name, second.UID, f.patch(conflicted, true))
		require.NoError(t, err, "final removal releases the combination")
		assert.NotEmpty(t, resolvedSelectionHash(t, accepted))
	})

	t.Run("a superseded parent version is stale", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 1)
		lifecycle := ds.(datastore.ProductVariantLifecycleStore)
		variant := f.variants[0]
		patch := f.patch(variant, true)
		patch.Parent.ResourceVersion = "999"
		_, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
		require.ErrorIs(t, err, datastore.ErrConflict)
	})
	t.Run("the first observation binds a blocking Product owner", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 1)
		lifecycle := ds.(datastore.ProductVariantLifecycleStore)
		variant := f.variants[0]
		bound, err := datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
		require.NoError(t, err)
		require.Empty(t, bound, "an authored variant starts unbound")

		resolved, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, f.patch(variant, true))
		require.NoError(t, err)
		bound, err = datastore.ProductVariantBoundProductUID(resolved.OwnerReferences)
		require.NoError(t, err)
		require.Equal(t, f.parent.UID, bound, "resolution records the Product as the owner")
		var owners []catalog.OwnerReference
		require.NoError(t, json.Unmarshal(resolved.OwnerReferences, &owners))
		require.Len(t, owners, 1)
		assert.True(t, owners[0].BlockOwnerDeletion, "the binding blocks Product deletion")

		if dependents, ok := ds.(interface {
			HasBlockingOwnerDependents(context.Context, datastore.OwnerReferenceScope, string) (bool, error)
		}); ok {
			blocked, err := dependents.HasBlockingOwnerDependents(t.Context(),
				datastore.OwnerReferenceScope{Namespace: variant.Namespace, RepositoryID: f.parent.RepositoryID}, f.parent.UID)
			require.NoError(t, err)
			assert.True(t, blocked, "the Product has a blocking dependent")
		}

		terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, resolved.ResourceVersion,
			datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
		require.NoError(t, err)
		require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion))
	})
	t.Run("a resolved variant reads as current until the parent changes", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 1)
		lifecycle := ds.(datastore.ProductVariantLifecycleStore)
		reader, ok := ds.(datastore.ProductVariantParentReadStore)
		require.True(t, ok)
		pages, ok := ds.(datastore.ProductVariantParentPageReadStore)
		require.True(t, ok)
		variant := f.variants[0]
		resolved, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, f.patch(variant, true))
		require.NoError(t, err)

		request := func(current *datastore.ProductVariant) datastore.ProductVariantParentReadRequest {
			return datastore.ProductVariantParentReadRequest{
				Identity:        datastore.ProductVariantIdentity{Namespace: current.Namespace, Name: current.Name, UID: current.UID},
				ResourceVersion: current.ResourceVersion, Generation: current.Generation,
				SpecDigest: sha256.Sum256(current.Spec), StatusDigest: sha256.Sum256(current.Status),
				ParentName: f.parent.Name, ParentUID: f.parent.UID,
			}
		}
		stored, err := ds.GetProductVariant(t.Context(), resolved.UID)
		require.NoError(t, err)
		single, err := reader.ReadProductVariantParentStatus(t.Context(), request(stored))
		require.NoError(t, err)
		assert.True(t, single.Current, "a freshly resolved variant verifies against its current parent")
		page, err := pages.ReadProductVariantParentPageStatus(t.Context(), []datastore.ProductVariantParentReadRequest{request(stored)})
		require.NoError(t, err)
		require.Len(t, page, 1)
		assert.True(t, page[0].Current)

		// A request naming a different Product than the immutable binding (a
		// same-name replacement) is refused, never reported as current.
		replaced := request(stored)
		replaced.ParentUID = uuid.NewString()
		if replacedResult, err := reader.ReadProductVariantParentStatus(t.Context(), replaced); err == nil {
			assert.False(t, replacedResult.Current, "a replacement Product cannot inherit the binding")
		}
		replacedPage, err := pages.ReadProductVariantParentPageStatus(t.Context(), []datastore.ProductVariantParentReadRequest{replaced})
		require.NoError(t, err)
		require.Len(t, replacedPage, 1)
		assert.False(t, replacedPage[0].Current)

		// Any parent change invalidates the stored positive resolution until the
		// controller observes the new version.
		changed := *f.parent
		changed.ResourceVersion, changed.Generation = "2", f.parent.Generation+1
		require.NoError(t, ds.UpdateProduct(t.Context(), &changed, f.parent.ResourceVersion))
		if stale, err := reader.ReadProductVariantParentStatus(t.Context(), request(stored)); err == nil {
			assert.False(t, stale.Current, "a changed parent is not current evidence")
		}
		page, err = pages.ReadProductVariantParentPageStatus(t.Context(), []datastore.ProductVariantParentReadRequest{request(stored)})
		require.NoError(t, err)
		assert.False(t, page[0].Current)
	})
	t.Run("an incomplete selection resolves the parent with options not accepted", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 1)
		lifecycle := ds.(datastore.ProductVariantLifecycleStore)
		variant := f.variants[0]
		// A manifest that selects nothing while the parent declares an option.
		variant.Spec = json.RawMessage(`{"productRef":{"name":"parent"}}`)
		require.NoError(t, ds.UpdateProductVariant(t.Context(), withVersion(variant, "2"), variant.ResourceVersion))
		current, err := ds.GetProductVariant(t.Context(), variant.UID)
		require.NoError(t, err)

		resolved, err := lifecycle.UpdateProductVariantStatus(t.Context(), current.Namespace, current.Name, current.UID, f.patch(current, false))
		require.NoError(t, err)
		bound, err := datastore.ProductVariantBoundProductUID(resolved.OwnerReferences)
		require.NoError(t, err)
		assert.Equal(t, f.parent.UID, bound)
		assert.Empty(t, resolvedSelectionHash(t, resolved), "an incomplete selection holds no combination")
	})
	t.Run("completion is refused until the exact terminating incarnation is clean", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 1)
		lifecycle := ds.(datastore.ProductVariantLifecycleStore)
		variant := f.variants[0]

		require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, variant.ResourceVersion), datastore.ErrConflict,
			"a variant that is not terminating cannot be completed")

		terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion,
			datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
		require.NoError(t, err)
		require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, "stale-version"), datastore.ErrConflict,
			"a stale resource version is refused")
		require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), uuid.NewString(), terminating.ResourceVersion), datastore.ErrNotFound,
			"another incarnation's UID is not this variant")
		stored, err := ds.GetProductVariant(t.Context(), variant.UID)
		require.NoError(t, err)
		assert.Equal(t, terminating.ResourceVersion, stored.ResourceVersion, "refusals leave the variant untouched")

		require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion))
		require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion), datastore.ErrNotFound,
			"completion of a removed incarnation is a not-found, never a second removal")
	})

	t.Run("a foreign finalizer blocks completion and is preserved", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 0)
		lifecycle := ds.(datastore.ProductVariantLifecycleStore)
		variant := f.addVariant(t, func(v *datastore.ProductVariant) { v.Finalizers = []string{"example.dev/cleanup"} })
		terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion,
			datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
		require.NoError(t, err)
		assert.Contains(t, terminating.Finalizers, "example.dev/cleanup")
		require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion), datastore.ErrConflict)
		stored, err := ds.GetProductVariant(t.Context(), variant.UID)
		require.NoError(t, err)
		assert.Equal(t, terminating.Finalizers, stored.Finalizers, "another component's finalizer is never removed")
	})

	t.Run("a terminating Product never gains or keeps a current variant", func(t *testing.T) {
		f := newResolutionFixture(t, ds, 2)
		lifecycle := ds.(datastore.ProductVariantLifecycleStore)
		products, ok := ds.(datastore.ProductLifecycleStore)
		require.True(t, ok)
		bound, unbound := f.variants[0], f.variants[1]
		resolved, err := lifecycle.UpdateProductVariantStatus(t.Context(), bound.Namespace, bound.Name, bound.UID, f.patch(bound, true))
		require.NoError(t, err)

		parent, err := ds.GetProduct(t.Context(), f.parent.UID)
		require.NoError(t, err)
		terminatingParent, err := products.MarkProductTerminating(t.Context(), parent.UID, parent.ResourceVersion,
			"gitstore.dev/foreground-deletion", time.Now())
		require.NoError(t, err)

		// The parent cannot be removed while the bound variant blocks it.
		require.ErrorIs(t, products.CompleteProductDeletion(t.Context(), parent.UID, terminatingParent.ResourceVersion), datastore.ErrConflict,
			"a live blocking variant keeps the Product")

		// A variant that was not yet bound cannot attach to the terminating Product.
		observation := f.patch(unbound, true)
		observation.Parent.ResourceVersion = terminatingParent.ResourceVersion
		_, err = lifecycle.UpdateProductVariantStatus(t.Context(), unbound.Namespace, unbound.Name, unbound.UID, observation)
		require.Error(t, err, "a terminating parent is never a new relationship")
		current, err := ds.GetProductVariant(t.Context(), unbound.UID)
		require.NoError(t, err)
		bindingUID, err := datastore.ProductVariantBoundProductUID(current.OwnerReferences)
		require.NoError(t, err)
		assert.Empty(t, bindingUID, "a refused observation creates no owner")

		// The bound variant reads as terminating, never as current.
		reader := ds.(datastore.ProductVariantParentReadStore)
		stored, err := ds.GetProductVariant(t.Context(), resolved.UID)
		require.NoError(t, err)
		result, err := reader.ReadProductVariantParentStatus(t.Context(), datastore.ProductVariantParentReadRequest{
			Identity:        datastore.ProductVariantIdentity{Namespace: stored.Namespace, Name: stored.Name, UID: stored.UID},
			ResourceVersion: stored.ResourceVersion, Generation: stored.Generation,
			SpecDigest: sha256.Sum256(stored.Spec), StatusDigest: sha256.Sum256(stored.Status),
			ParentName: f.parent.Name, ParentUID: f.parent.UID,
		})
		require.NoError(t, err)
		assert.False(t, result.Current, "a terminating parent is not current evidence")
		assert.True(t, result.Terminating)

		// Once the blocking variant is gone the Product can be removed.
		terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), stored.UID, stored.ResourceVersion,
			datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
		require.NoError(t, err)
		require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), stored.UID, terminating.ResourceVersion))
		require.NoError(t, products.CompleteProductDeletion(t.Context(), parent.UID, terminatingParent.ResourceVersion))
	})

}

func withVersion(variant *datastore.ProductVariant, version string) *datastore.ProductVariant {
	next := *variant
	next.ResourceVersion = version
	return &next
}
