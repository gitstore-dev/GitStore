// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
)

func categoryWriterFixture(t *testing.T, store datastore.Datastore) *datastore.CategoryTaxonomy {
	t.Helper()
	ns := &datastore.Namespace{
		UID: newID(), Name: "category-writer-" + newID(), Tier: datastore.NamespaceTierOrganization,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(t.Context(), ns))
	category := newCategoryTaxonomy(ns.Name, "child-"+newID())
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), category))
	return category
}

func TestCategoryConcurrentStatusWritersKeepWinningIndex(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	category := categoryWriterFixture(t, first)
	type outcome struct {
		parent string
		row    *datastore.CategoryTaxonomy
		err    error
	}
	start := make(chan struct{})
	results := make(chan outcome, 2)
	for i, store := range []datastore.Datastore{first, second} {
		parent := []string{"parent-a", "parent-b"}[i]
		go func() {
			<-start
			row, err := store.UpdateCategoryTaxonomyStatus(t.Context(), category.Namespace, category.Name,
				datastore.CategoryTaxonomyStatusPatch{
					ResourceVersion: category.ResourceVersion,
					Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{parent, category.Name}},
				})
			results <- outcome{parent: parent, row: row, err: err}
		}()
	}
	close(start)
	a, b := <-results, <-results
	var winner, loser outcome
	switch {
	case a.err == nil && errors.Is(b.err, datastore.ErrConflict):
		winner, loser = a, b
	case b.err == nil && errors.Is(a.err, datastore.ErrConflict):
		winner, loser = b, a
	default:
		t.Fatalf("want one successful writer and one conflict, got %v and %v", a.err, b.err)
	}
	authority, err := second.GetCategoryTaxonomy(t.Context(), category.UID)
	require.NoError(t, err)
	require.Equal(t, winner.row.ResourceVersion, authority.ResourceVersion)
	path, err := datastore.CategoryResolvedPath(string(authority.Status))
	require.NoError(t, err)
	require.Equal(t, []string{winner.parent, category.Name}, path)

	var uid gocql.UUID
	var version string
	read := func(parent string) error {
		return raw.Query(`SELECT descendant_uid, resource_version FROM category_ancestor_index
			WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
			category.Namespace, parent, int8(1), category.Name).Scan(&uid, &version)
	}
	require.NoError(t, read(winner.parent))
	require.Equal(t, category.UID, uid.String())
	require.Equal(t, winner.row.ResourceVersion, version)
	require.ErrorIs(t, read(loser.parent), gocql.ErrNotFound)
}

func TestCategoryDelayedProjectionWriterRequiresPostWriteFence(t *testing.T) {
	oldWriter, newWriter, raw := newIsolatedTestStores(t)
	category := categoryWriterFixture(t, oldWriter)
	old, err := oldWriter.UpdateCategoryTaxonomyStatus(t.Context(), category.Namespace, category.Name,
		datastore.CategoryTaxonomyStatusPatch{
			ResourceVersion: category.ResourceVersion,
			Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"old-parent", category.Name}},
		})
	require.NoError(t, err)
	moved, err := newWriter.UpdateCategoryTaxonomyStatus(t.Context(), category.Namespace, category.Name,
		datastore.CategoryTaxonomyStatusPatch{
			ResourceVersion: old.ResourceVersion,
			Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"new-parent", category.Name}},
		})
	require.NoError(t, err)
	row := datastore.CategoryAncestorRow{Ancestor: "old-parent", Depth: 1}

	// Model an old writer resumed after the move removed its index row. These
	// are individual writer steps, not an atomic end-to-end status mutation.
	require.NoError(t, scylla.ExportUpsertCategoryAncestorRow(t.Context(), oldWriter, old, row))
	var version string
	require.NoError(t, raw.Query(`SELECT resource_version FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		category.Namespace, row.Ancestor, int8(row.Depth), category.Name).Scan(&version))
	require.Equal(t, old.ResourceVersion, version, "the stale row is visible before the writer's recheck")
	require.NoError(t, scylla.ExportFenceCategoryAncestorRows(t.Context(), oldWriter, old, []datastore.CategoryAncestorRow{row}))
	require.ErrorIs(t, raw.Query(`SELECT resource_version FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		category.Namespace, row.Ancestor, int8(row.Depth), category.Name).Scan(&version), gocql.ErrNotFound)
	require.NoError(t, raw.Query(`SELECT resource_version FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		category.Namespace, "new-parent", int8(1), category.Name).Scan(&version))
	require.Equal(t, moved.ResourceVersion, version)
}

func TestCategoryMissingIndexIsNotCompletenessEvidence(t *testing.T) {
	writer, reader, raw := newIsolatedTestStores(t)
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
	authority, err := reader.GetCategoryTaxonomy(t.Context(), category.UID)
	require.NoError(t, err)
	require.Equal(t, current.ResourceVersion, authority.ResourceVersion)
	path, err := datastore.CategoryResolvedPath(string(authority.Status))
	require.NoError(t, err)
	require.Equal(t, []string{"parent", category.Name}, path)
	index := reader.(datastore.CategoryAncestorIndex)
	page, err := index.ListCategoryDescendants(t.Context(), datastore.CategoryDescendantQuery{
		Namespace: category.Namespace, Ancestor: "parent", Page: datastore.PageParams{First: 1},
	})
	require.NoError(t, err)
	require.Empty(t, page.Items, "the legacy index alone can return a false empty")
}

func TestCategoryFencedCompletenessIntegrationPending(t *testing.T) {
	for _, scenario := range []struct{ name, criterion string }{
		{"writer crosses scan", "an authority create, move, or delete between scan pages must invalidate or block publication of completeness"},
		{"delayed stale projection", "a paused writer resuming after certification must not publish stale membership, including after delete and same-name recreation"},
		{"uncertain write and replacement", "a lost acknowledgement or crash between authority and projection writes must be durably rediscovered before reads are enabled, including across replica replacement"},
		{"pagination and epoch", "each empty or short page and its page-info must use membership and envelopes from one valid fence epoch, or fail closed when that epoch changes"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Skip("requires Category writer/read completeness integration: " + scenario.criterion)
		})
	}
}
