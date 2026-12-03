// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func statusConditions(t *testing.T, variant *datastore.ProductVariant) map[string]catalog.Condition {
	t.Helper()
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(variant.Status, &status))
	conditions := map[string]catalog.Condition{}
	for _, condition := range status.Conditions {
		conditions[condition.Type] = condition
	}
	return conditions
}

// RunProductVariantStatusContract verifies the guarded status adapter every
// backend must provide: exact identity and version compare-and-swap, foreign
// state preservation, no-op suppression and omitted-versus-null semantics.
func RunProductVariantStatusContract(t *testing.T, ds datastore.Datastore) {
	lifecycle, ok := ds.(datastore.ProductVariantLifecycleStore)
	require.True(t, ok)

	seed := func(t *testing.T) (*datastore.ProductVariant, resolutionFixture) {
		f := newResolutionFixture(t, ds, 1)
		variant := f.variants[0]
		held := *variant
		held.ResourceVersion, held.Finalizers = "2", []string{"example.dev/cleanup"}
		held.Status = json.RawMessage(`{"conditions":[{"type":"Foreign","status":"True","observedGeneration":1}],"resolved":{"shipping":{"keep":true}}}`)
		require.NoError(t, ds.UpdateProductVariant(t.Context(), &held, variant.ResourceVersion))
		current, err := ds.GetProductVariant(t.Context(), variant.UID)
		require.NoError(t, err)
		return current, f
	}
	patch := func(variant *datastore.ProductVariant) datastore.ProductVariantStatusPatch {
		return datastore.ProductVariantStatusPatch{
			ResourceVersion: variant.ResourceVersion,
			Conditions: []catalog.Condition{
				{Type: catalog.ConditionProductResolved, Status: catalog.ConditionFalse, Reason: "ProductNotFound", ObservedGeneration: variant.Generation},
			},
		}
	}

	t.Run("a patch merges lifecycle conditions and preserves foreign state", func(t *testing.T) {
		variant, _ := seed(t)
		updated, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch(variant))
		require.NoError(t, err)
		conditions := statusConditions(t, updated)
		assert.Equal(t, catalog.ConditionFalse, conditions[catalog.ConditionProductResolved].Status)
		assert.Contains(t, conditions, "Foreign", "another component's condition is preserved")
		assert.Contains(t, updated.Finalizers, "example.dev/cleanup")
		assert.Contains(t, string(updated.Status), `"shipping"`, "foreign resolved leaves are preserved")
		assert.NotEqual(t, variant.ResourceVersion, updated.ResourceVersion, "a changed status advances the version once")
		assert.Equal(t, variant.Spec, updated.Spec, "status never edits authored content")
		assert.Equal(t, variant.Generation, updated.Generation, "a status write is not a content generation")
	})

	t.Run("an unchanged patch is a no-op", func(t *testing.T) {
		variant, _ := seed(t)
		first, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch(variant))
		require.NoError(t, err)
		again, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch(first))
		require.NoError(t, err)
		assert.Equal(t, first.ResourceVersion, again.ResourceVersion, "repeating the same observation advances nothing")
		assert.Equal(t, first.Status, again.Status)
	})

	t.Run("a stale version or foreign identity is refused", func(t *testing.T) {
		variant, _ := seed(t)
		stale := patch(variant)
		stale.ResourceVersion = "stale-version"
		_, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, stale)
		require.ErrorIs(t, err, datastore.ErrConflict)
		_, err = lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, "another-name", variant.UID, patch(variant))
		require.Error(t, err, "a UID is bound to its own namespace and name")
		current, err := ds.GetProductVariant(t.Context(), variant.UID)
		require.NoError(t, err)
		assert.Equal(t, variant.ResourceVersion, current.ResourceVersion, "refusals leave the variant untouched")
	})

	t.Run("a terminating variant still accepts controller status", func(t *testing.T) {
		variant, _ := seed(t)
		terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion,
			datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
		require.NoError(t, err)
		updated, err := lifecycle.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch(terminating))
		require.NoError(t, err)
		assert.NotNil(t, updated.DeletionTimestamp, "status never clears termination")
		assert.Contains(t, updated.Finalizers, datastore.ProductVariantForegroundDeletionFinalizer)
	})
}
