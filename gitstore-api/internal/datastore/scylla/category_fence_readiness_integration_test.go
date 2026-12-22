// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCategoryFenceAloneDoesNotEnableSnapshotOrAncestorRepair(t *testing.T) {
	writer, reader := newTestStores(t)
	raw := newRawSession(t)
	category := categoryWriterFixture(t, writer)
	current, err := writer.UpdateCategoryTaxonomyStatus(t.Context(), category.Namespace, category.Name,
		datastore.CategoryTaxonomyStatusPatch{
			ResourceVersion: category.ResourceVersion,
			Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"parent", category.Name}},
		})
	require.NoError(t, err)
	require.NoError(t, raw.Query(`DELETE FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		category.Namespace, "parent", int8(1), category.Name).Exec())

	fence := writer.(scylla.CategoryNamespaceMutationFenceStore)
	owner := uuid.NewString()
	check := func(stage string) {
		t.Helper()
		index := reader.(datastore.CategoryAncestorIndex)
		page, err := index.ListCategoryDescendants(t.Context(), datastore.CategoryDescendantQuery{
			Namespace: category.Namespace, Ancestor: "parent", Page: datastore.PageParams{First: 1},
		})
		require.NoError(t, err)
		require.Empty(t, page.Items, "%s: the missing membership must not be mistaken for a complete snapshot", stage)

		row := scylla.ProjectionRecord{
			Table: "category_ancestor_index", UID: category.UID, Namespace: category.Namespace,
			Name: category.Name, Ancestor: "parent", Depth: 1, ResourceVersion: current.ResourceVersion,
		}
		for _, action := range []scylla.RepairAction{
			{Type: scylla.RepairInsert, Kind: "CategoryTaxonomy", UID: category.UID,
				ExpectedResourceVersion: current.ResourceVersion, After: &row},
			{Type: scylla.RepairDelete, Kind: "CategoryTaxonomy", UID: category.UID,
				ExpectedResourceVersion: current.ResourceVersion, Before: &row},
		} {
			require.ErrorIs(t, scylla.ValidateRepairPlan(scylla.RepairPlan{Actions: []scylla.RepairAction{action}}),
				datastore.ErrRepairRequired, "%s: %s", stage, action.Type)
		}
	}

	check("missing")
	require.NoError(t, fence.InitializeCategoryNamespaceMutationFence(t.Context(), category.Namespace))
	check("initial idle")
	_, err = fence.AcquireCategoryNamespaceMutationFence(t.Context(), category.Namespace, 0, owner)
	require.NoError(t, err)
	check("busy")
	// No Category write was issued by this owner.
	require.NoError(t, fence.CompleteCategoryNamespaceMutationFence(t.Context(), category.Namespace, 1, owner))
	check("advanced idle")
	require.NoError(t, raw.Query(`UPDATE category_mutation_fences_by_namespace SET owner=null WHERE namespace=?`,
		category.Namespace).Consistency(gocql.Quorum).Exec())
	_, err = fence.ReadCategoryNamespaceMutationFence(t.Context(), category.Namespace)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	check("malformed")
}

func TestCategoryWritersDoNotYetParticipateInNamespaceFence(t *testing.T) {
	first, second := newTestStores(t)
	category := categoryWriterFixture(t, first)
	fence := first.(scylla.CategoryNamespaceMutationFenceStore)
	require.NoError(t, fence.InitializeCategoryNamespaceMutationFence(t.Context(), category.Namespace))
	owner := uuid.NewString()
	held, err := fence.AcquireCategoryNamespaceMutationFence(t.Context(), category.Namespace, 0, owner)
	require.NoError(t, err)
	checkHeld := func() {
		t.Helper()
		state, err := second.(scylla.CategoryNamespaceMutationFenceStore).ReadCategoryNamespaceMutationFence(t.Context(), category.Namespace)
		require.NoError(t, err)
		require.Equal(t, held, state)
	}

	created := newCategoryTaxonomy(category.Namespace, "another-"+newID())
	require.NoError(t, second.CreateCategoryTaxonomy(t.Context(), created))
	checkHeld()
	expected := created.ResourceVersion
	datastore.AdvanceCategoryTaxonomySystemVersion(created)
	require.NoError(t, second.UpdateCategoryTaxonomy(t.Context(), created, expected))
	checkHeld()
	updated, err := second.UpdateCategoryTaxonomyStatus(t.Context(), created.Namespace, created.Name,
		datastore.CategoryTaxonomyStatusPatch{ResourceVersion: created.ResourceVersion,
			Resolved: &catalog.ResolvedCategoryTaxonomy{Path: []string{"parent", created.Name}}})
	require.NoError(t, err)
	checkHeld()
	deletion := second.(datastore.CategoryTaxonomyDeletionStore)
	terminating, err := deletion.MarkCategoryTaxonomyDeletion(t.Context(), created.Namespace, created.Name,
		updated.ResourceVersion, time.Now().UTC())
	require.NoError(t, err)
	checkHeld()
	_, err = deletion.CompleteCategoryTaxonomyDeletion(t.Context(), created.Namespace, created.Name,
		terminating.ResourceVersion, terminating.UID)
	require.NoError(t, err)
	checkHeld()
	// The deliberately interrupted owner remains held; the test keyspace owns it.
}
