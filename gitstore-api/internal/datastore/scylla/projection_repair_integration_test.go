// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func coordinatedRepairConfig(cfg config.ScyllaConfig) config.ScyllaConfig {
	return cfg
}

func newCoordinatedRepairStores(t *testing.T) (config.ScyllaConfig, datastore.Datastore, datastore.Datastore, *gocql.Session) {
	t.Helper()
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + newID()[:8]
	cfg = coordinatedRepairConfig(cfg)
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	open := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, store.Close()) })
		ensureCategoryTaxonomyLocatorTestReadiness(t, store)
		return store
	}
	first, second := open(), open()
	return cfg, first, second, newRawSessionForKeyspace(t, cfg.Keyspace)
}

func TestProjectionRepairRejectsUnactivatedKeyspace(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + newID()[:8]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)
	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	namespace := &datastore.Namespace{
		UID: newID(), Name: "unactivated-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(t.Context(), namespace))
	service, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	t.Cleanup(service.Close)
	_, err = service.Audit(t.Context())
	require.NoError(t, err)
	_, err = service.InspectTranslationAuditTurn(t.Context(), namespace.UID, 1)
	require.NoError(t, err)
	_, err = service.InspectTranslationTargetAuditTurn(t.Context(), namespace.UID, 1)
	require.NoError(t, err)
	_, err = service.Apply(t.Context(), scylla.RepairPlan{})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	_, err = service.RepairTranslationAuditTurn(t.Context(), namespace.UID, 1)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	_, err = service.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 1)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)
	for _, table := range []string{"translation_audit_progress_by_namespace", "translation_target_audits_by_namespace_uid"} {
		var count int
		require.NoError(t, raw.Query("SELECT count(*) FROM "+table).Scan(&count))
		require.Zero(t, count, table)
	}
}

func TestProjectionRepairReportsRetiredProductCleanupBlocked(t *testing.T) {
	cfg, store, _, raw := newCoordinatedRepairStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "retired-audit-" + newID(), Tier: datastore.NamespaceTierOrganization,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	product := newProduct(namespace.Name, "product-"+newID())
	product.Generation, product.ResourceVersion = 1, "1"
	require.NoError(t, store.CreateProduct(ctx, product))
	require.NoError(t, store.DeleteProduct(ctx, product.UID))

	uid := mustTranslationUUID(t, product.UID)
	created := product.CreationTimestamp.Add(time.Second)
	require.NoError(t, raw.Query(
		"INSERT INTO products_by_key (namespace,creation_timestamp,uid,name,api_version,kind,generation,resource_version) VALUES (?,?,?,?,?,?,?,?)",
		namespace.Name, created, uid, "orphan-projection", product.APIVersion, product.Kind, int64(1), "1",
	).Exec())

	service, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	t.Cleanup(service.Close)
	plan, err := service.Audit(ctx)
	require.NoError(t, err)
	require.Len(t, plan.RetiredTargetRows, 1)
	require.Equal(t, product.UID, plan.RetiredTargetRows[0].UID)
	require.Len(t, plan.Findings, 1)
	require.Equal(t, "products_by_key", plan.Findings[0].Table)
	require.False(t, plan.Findings[0].Repairable)

	result, err := service.Apply(ctx, plan)
	require.ErrorIs(t, err, scylla.ErrProjectionRepairBlocked)
	require.Len(t, result.BlockedFindings, 1)
	require.Zero(t, result.AppliedActions)
	var name string
	require.NoError(t, raw.Query("SELECT name FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace.Name, created, uid).Scan(&name))
	require.Equal(t, "orphan-projection", name)
	var retired bool
	require.NoError(t, raw.Query("SELECT retired FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?",
		"Product", uid).Scan(&retired))
	require.True(t, retired)
}

func TestProjectionRepairPreservesCategoryAncestorReaddedAfterAudit(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + newID()[:8]
	cfg = coordinatedRepairConfig(cfg)
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)

	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ensureCategoryTaxonomyLocatorTestReadiness(t, store)
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)

	service, err := scylla.OpenProjectionRepairService(cfg)
	require.NoError(t, err)
	t.Cleanup(service.Close)

	ctx := context.Background()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "repair-" + newID(), Tier: datastore.NamespaceTierOrganization,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	category := newCategoryTaxonomy(namespace.Name, "category-"+newID())
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, category))
	current, err := store.UpdateCategoryTaxonomyStatus(ctx, category.Namespace, category.Name, datastore.CategoryTaxonomyStatusPatch{
		ResourceVersion: category.ResourceVersion,
		Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"current-parent", category.Name}},
	})
	require.NoError(t, err)

	uid, err := gocql.ParseUUID(category.UID)
	require.NoError(t, err)
	const staleAncestor = "previous-parent"
	require.NoError(t, raw.Query(`INSERT INTO category_ancestor_index
		(namespace,ancestor,depth,descendant,descendant_uid,resource_version)
		VALUES (?,?,?,?,?,?)`,
		category.Namespace, staleAncestor, int8(1), category.Name, uid, current.ResourceVersion,
	).Exec())

	plan, err := service.Audit(ctx)
	require.NoError(t, err)
	require.Empty(t, plan.Actions)
	require.Len(t, plan.Findings, 1)
	finding := plan.Findings[0]
	require.Equal(t, scylla.FindingStale, finding.Type)
	require.Equal(t, "category_ancestor_index", finding.Table)
	require.Equal(t, category.UID, finding.UID)
	require.False(t, finding.Repairable)
	require.NotNil(t, finding.Actual)
	require.Equal(t, staleAncestor, finding.Actual.Ancestor)

	require.NoError(t, raw.Query(`UPDATE category_taxonomies_by_namespace SET resource_version=?,status=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		"3", `{"resolved":{"path":["`+staleAncestor+`","`+category.Name+`"]}}`,
		category.Namespace, category.CreationTimestamp, uid,
	).Exec())
	var authorityVersion, authorityStatus string
	require.NoError(t, raw.Query(`SELECT resource_version,status FROM category_taxonomies_by_namespace
		WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		category.Namespace, category.CreationTimestamp, uid,
	).Scan(&authorityVersion, &authorityStatus))
	require.Equal(t, "3", authorityVersion)
	require.JSONEq(t, `{"resolved":{"path":["`+staleAncestor+`","`+category.Name+`"]}}`, authorityStatus)

	_, err = service.Apply(ctx, plan)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	var storedUID gocql.UUID
	var storedVersion string
	require.NoError(t, raw.Query(`SELECT descendant_uid,resource_version FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		category.Namespace, staleAncestor, int8(1), category.Name,
	).Scan(&storedUID, &storedVersion))
	require.Equal(t, uid, storedUID)
	require.Equal(t, current.ResourceVersion, storedVersion)
}

func TestCategoryAncestorRepairInsertFailsClosedOnScylla(t *testing.T) {
	store, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "repair-insert-" + newID(), Tier: datastore.NamespaceTierOrganization,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}

	require.NoError(t, store.CreateNamespace(ctx, namespace))

	for _, tt := range []struct {
		name     string
		move     bool
		samePath bool
		refresh  bool
	}{
		{name: "unchanged"},
		{name: "moved", move: true},
		{name: "advanced with same relation", move: true, samePath: true},
		{name: "newer writer published row", move: true, samePath: true, refresh: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			category := newCategoryTaxonomy(namespace.Name, "category-"+newID())
			require.NoError(t, store.CreateCategoryTaxonomy(ctx, category))
			current, err := store.UpdateCategoryTaxonomyStatus(ctx, category.Namespace, category.Name, datastore.CategoryTaxonomyStatusPatch{
				ResourceVersion: category.ResourceVersion,
				Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"old-parent", category.Name}},
			})
			require.NoError(t, err)
			require.Equal(t, "2", current.ResourceVersion)
			uid, err := gocql.ParseUUID(category.UID)
			require.NoError(t, err)
			require.NoError(t, raw.Query(`DELETE FROM category_ancestor_index
				WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
				category.Namespace, "old-parent", int8(1), category.Name,
			).Exec())
			row := &scylla.ProjectionRecord{
				Table: "category_ancestor_index", UID: category.UID, Namespace: category.Namespace,
				Name: category.Name, Ancestor: "old-parent", Depth: 1, ResourceVersion: current.ResourceVersion,
			}
			action := scylla.RepairAction{
				Type: scylla.RepairInsert, Kind: "CategoryTaxonomy", UID: category.UID, ResourceNamespace: category.Namespace,
				ResourceCreationTimestamp: category.CreationTimestamp,
				ExpectedResourceVersion:   current.ResourceVersion, After: row,
			}
			guardPassed := false
			applied, err := scylla.ExportApplyCategoryAncestorRepairInsert(ctx, store, action, func() error {
				guardPassed = true
				if !tt.move {
					return nil
				}
				parent := "new-parent"
				if tt.samePath {
					parent = "old-parent"
				}
				if err := raw.Query(`UPDATE category_taxonomies_by_namespace SET resource_version=?,status=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					"3", `{"resolved":{"path":["`+parent+`","`+category.Name+`"]}}`,
					category.Namespace, category.CreationTimestamp, uid,
				).Exec(); err != nil {
					return err
				}
				if tt.refresh {
					return raw.Query(`UPDATE category_ancestor_index SET descendant_uid=?,resource_version=?
						WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
						uid, "3", category.Namespace, "old-parent", int8(1), category.Name,
					).Exec()
				}
				return nil
			})
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.False(t, applied)
			require.True(t, guardPassed)
			var authorityVersion, authorityStatus string
			require.NoError(t, raw.Query(`SELECT resource_version,status FROM category_taxonomies_by_namespace
				WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				category.Namespace, category.CreationTimestamp, uid,
			).Scan(&authorityVersion, &authorityStatus))
			wantVersion, wantParent := "2", "old-parent"
			wantStatus := string(current.Status)
			if tt.move {
				wantVersion = "3"
				if !tt.samePath {
					wantParent = "new-parent"
				}
				wantStatus = `{"resolved":{"path":["` + wantParent + `","` + category.Name + `"]}}`
			}
			require.Equal(t, wantVersion, authorityVersion)
			require.JSONEq(t, wantStatus, authorityStatus)
			var storedUID gocql.UUID
			var version string
			err = raw.Query(`SELECT descendant_uid,resource_version FROM category_ancestor_index
				WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
				category.Namespace, "old-parent", int8(1), category.Name,
			).Scan(&storedUID, &version)
			if tt.refresh {
				require.NoError(t, err)
				require.Equal(t, uid, storedUID)
				require.Equal(t, "3", version)
			} else {
				require.ErrorIs(t, err, gocql.ErrNotFound)
			}
		})
	}
}

func TestCategoryAncestorWriterPreservesDifferentOwner(t *testing.T) {
	store, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "category-conflict-" + newID(), Tier: datastore.NamespaceTierOrganization,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	category := newCategoryTaxonomy(namespace.Name, "category-"+newID())
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, category))
	otherUID := gocql.TimeUUID()
	require.NoError(t, raw.Query(`INSERT INTO category_ancestor_index
		(namespace,ancestor,depth,descendant,descendant_uid,resource_version) VALUES (?,?,?,?,?,?)`,
		category.Namespace, "parent", int8(1), category.Name, otherUID, "1",
	).Exec())

	_, err := store.UpdateCategoryTaxonomyStatus(ctx, category.Namespace, category.Name, datastore.CategoryTaxonomyStatusPatch{
		ResourceVersion: category.ResourceVersion,
		Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"parent", category.Name}},
	})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	var gotUID gocql.UUID
	var version string
	require.NoError(t, raw.Query(`SELECT descendant_uid,resource_version FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		category.Namespace, "parent", int8(1), category.Name,
	).Scan(&gotUID, &version))
	require.Equal(t, otherUID, gotUID)
	require.Equal(t, "1", version)
}

func TestCategoryAncestorWriterFenceAfterFinalRemoval(t *testing.T) {
	store, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "category-fence-" + newID(), Tier: datastore.NamespaceTierOrganization,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}

	require.NoError(t, store.CreateNamespace(ctx, namespace))

	for _, tt := range []struct {
		name        string
		remove      bool
		missingUID  bool
		rowVersion  string
		wantPresent bool
	}{
		{name: "retired", remove: true, rowVersion: "2"},
		{name: "retired newer row", remove: true, rowVersion: "3", wantPresent: true},
		{name: "live without UID projection", missingUID: true, rowVersion: "2", wantPresent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			category := newCategoryTaxonomy(namespace.Name, "category-"+newID())
			require.NoError(t, store.CreateCategoryTaxonomy(ctx, category))
			current, err := store.UpdateCategoryTaxonomyStatus(ctx, category.Namespace, category.Name, datastore.CategoryTaxonomyStatusPatch{
				ResourceVersion: category.ResourceVersion,
				Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"parent", category.Name}},
			})
			require.NoError(t, err)
			require.Equal(t, "2", current.ResourceVersion)
			uid, err := gocql.ParseUUID(category.UID)
			require.NoError(t, err)
			if tt.remove {
				require.NoError(t, store.DeleteCategoryTaxonomy(ctx, category.UID))
			} else if tt.missingUID {
				require.NoError(t, raw.Query("DELETE FROM category_taxonomies_by_uid WHERE uid=?", uid).Exec())
			}
			require.NoError(t, raw.Query(`INSERT INTO category_ancestor_index
				(namespace,ancestor,depth,descendant,descendant_uid,resource_version) VALUES (?,?,?,?,?,?)`,
				category.Namespace, "parent", int8(1), category.Name, uid, tt.rowVersion,
			).Exec())

			require.NoError(t, scylla.ExportFenceCategoryAncestorRows(ctx, store, current, []datastore.CategoryAncestorRow{{Ancestor: "parent", Depth: 1}}))
			var version string
			err = raw.Query(`SELECT resource_version FROM category_ancestor_index
				WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
				category.Namespace, "parent", int8(1), category.Name,
			).Scan(&version)
			if tt.wantPresent {
				require.NoError(t, err)
				require.Equal(t, tt.rowVersion, version)
			} else {
				require.ErrorIs(t, err, gocql.ErrNotFound)
			}
		})
	}
}

func TestCategoryAncestorWriterReplacesRetiredOwner(t *testing.T) {
	store, _, raw := newIsolatedTestStores(t)
	ctx := t.Context()
	namespace := &datastore.Namespace{
		UID: newID(), Name: "category-recreate-" + newID(), Tier: datastore.NamespaceTierOrganization,
		ResourceVersion: "1", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(ctx, namespace))
	original := newCategoryTaxonomy(namespace.Name, "category-"+newID())
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, original))
	old, err := store.UpdateCategoryTaxonomyStatus(ctx, original.Namespace, original.Name, datastore.CategoryTaxonomyStatusPatch{
		ResourceVersion: original.ResourceVersion,
		Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"parent", original.Name}},
	})
	require.NoError(t, err)
	require.NoError(t, store.DeleteCategoryTaxonomy(ctx, original.UID))
	oldUID, err := gocql.ParseUUID(original.UID)
	require.NoError(t, err)
	require.NoError(t, raw.Query(`INSERT INTO category_ancestor_index
		(namespace,ancestor,depth,descendant,descendant_uid,resource_version) VALUES (?,?,?,?,?,?)`,
		original.Namespace, "parent", int8(1), original.Name, oldUID, old.ResourceVersion,
	).Exec())
	replacement := newCategoryTaxonomy(namespace.Name, original.Name)
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, replacement))
	_, err = store.UpdateCategoryTaxonomyStatus(ctx, replacement.Namespace, replacement.Name, datastore.CategoryTaxonomyStatusPatch{
		ResourceVersion: replacement.ResourceVersion,
		Resolved:        &catalog.ResolvedCategoryTaxonomy{Path: []string{"parent", replacement.Name}},
	})
	require.NoError(t, err)

	var uid gocql.UUID
	var version string
	require.NoError(t, raw.Query(`SELECT descendant_uid,resource_version FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		replacement.Namespace, "parent", int8(1), replacement.Name,
	).Scan(&uid, &version))
	require.Equal(t, replacement.UID, uid.String())
	require.Equal(t, "2", version)

	err = scylla.ExportUpsertCategoryAncestorRow(ctx, store, old, datastore.CategoryAncestorRow{Ancestor: "parent", Depth: 1})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.NoError(t, raw.Query(`SELECT descendant_uid,resource_version FROM category_ancestor_index
		WHERE namespace=? AND ancestor=? AND depth=? AND descendant=?`,
		replacement.Namespace, "parent", int8(1), replacement.Name,
	).Scan(&uid, &version))
	require.Equal(t, replacement.UID, uid.String())
	require.Equal(t, "2", version)
}
