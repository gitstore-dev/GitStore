// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCategoryTaxonomyLocatorRecoveryBootstrapsAndRepairs(t *testing.T) {
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, cfg.Keyspace) })

	store, err := scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	raw := newRawSessionForKeyspace(t, cfg.Keyspace)

	namespace := "taxonomy-recovery-" + uuid.NewString()[:8]
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}))
	readiness := store.(datastore.CategoryTaxonomyLocatorReadiness)
	ready, err := readiness.CategoryTaxonomyLocatorsReady(t.Context())
	require.NoError(t, err)
	require.False(t, ready)
	require.ErrorIs(t, store.CreateCategoryTaxonomy(t.Context(), newCategoryTaxonomy(namespace, "blocked")), datastore.ErrProjectionNotReady)

	uid, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	created := time.Now().UTC().Truncate(time.Millisecond)
	name := "bootstrap-" + uuid.NewString()[:8]
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomies_by_namespace (namespace,creation_timestamp,uid,name,api_version,kind,generation,resource_version) VALUES (?,?,?,?,?,?,?,?)",
		namespace, created, uid, name, "catalog.gitstore.dev/v1beta1", "CategoryTaxonomy", int64(1), "1",
	).WithContext(t.Context()).Exec())
	secondUID, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	secondCreated := created.Add(time.Millisecond)
	secondName := "resume-" + uuid.NewString()[:8]
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomies_by_namespace (namespace,creation_timestamp,uid,name,api_version,kind,generation,resource_version) VALUES (?,?,?,?,?,?,?,?)",
		namespace, secondCreated, secondUID, secondName, "catalog.gitstore.dev/v1beta1", "CategoryTaxonomy", int64(1), "1",
	).WithContext(t.Context()).Exec())

	maintenance := store.(datastore.CategoryTaxonomyLocatorMaintenanceCapable).CategoryTaxonomyLocatorMaintenanceStore()
	_, err = maintenance.MaintainCategoryTaxonomyLocators(t.Context(), 1)
	require.NoError(t, err)
	var progress []byte
	var phase string
	var recoveryReady bool
	require.NoError(t, raw.Query(
		"SELECT paging_state,phase,ready FROM category_taxonomy_locator_recovery_by_id WHERE id=?",
		"global",
	).WithContext(t.Context()).Scan(&progress, &phase, &recoveryReady))
	require.NotEmpty(t, progress)
	require.Equal(t, "authority", phase)
	require.False(t, recoveryReady)

	require.NoError(t, store.Close())
	store, err = scylla.New(cfg, zap.NewNop(), 0)
	require.NoError(t, err)
	readiness = store.(datastore.CategoryTaxonomyLocatorReadiness)
	maintenance = store.(datastore.CategoryTaxonomyLocatorMaintenanceCapable).CategoryTaxonomyLocatorMaintenanceStore()
	runCategoryTaxonomyLocatorRecoveryUntilReady(t, readiness, maintenance)

	got, err := store.GetCategoryTaxonomyByName(t.Context(), namespace, name)
	require.NoError(t, err)
	require.Equal(t, uid.String(), got.UID)
	got, err = store.GetCategoryTaxonomy(t.Context(), uid.String())
	require.NoError(t, err)
	require.Equal(t, name, got.Name)
	got, err = store.GetCategoryTaxonomyByName(t.Context(), namespace, secondName)
	require.NoError(t, err)
	require.Equal(t, secondUID.String(), got.UID)

	// Lookups use durable claims, so missing and stale locator rows do not hide
	// the authoritative resource while the recurring sweep repairs them.
	require.NoError(t, raw.Query(
		"DELETE FROM category_taxonomies_by_name WHERE namespace=? AND name=?",
		namespace, name,
	).WithContext(t.Context()).Exec())
	require.NoError(t, raw.Query(
		"UPDATE category_taxonomies_by_uid SET namespace=?,creation_timestamp=? WHERE uid=?",
		"stale-"+namespace, created.Add(time.Second), uid,
	).WithContext(t.Context()).Exec())
	got, err = store.GetCategoryTaxonomyByName(t.Context(), namespace, name)
	require.NoError(t, err)
	require.Equal(t, uid.String(), got.UID)
	got, err = store.GetCategoryTaxonomy(t.Context(), uid.String())
	require.NoError(t, err)
	require.Equal(t, name, got.Name)

	ghostUID, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomies_by_name (namespace,name,uid,creation_timestamp) VALUES (?,?,?,?)",
		namespace, "dangling-"+uuid.NewString()[:8], ghostUID, created,
	).WithContext(t.Context()).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomies_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)",
		ghostUID, namespace, created,
	).WithContext(t.Context()).Exec())

	runCategoryTaxonomyLocatorRecoveryUntilReady(t, readiness, maintenance)

	var repairedUID gocql.UUID
	var repairedCreated time.Time
	require.NoError(t, raw.Query(
		"SELECT uid,creation_timestamp FROM category_taxonomies_by_name WHERE namespace=? AND name=?",
		namespace, name,
	).WithContext(t.Context()).Scan(&repairedUID, &repairedCreated))
	require.Equal(t, uid, repairedUID)
	require.True(t, created.Equal(repairedCreated))
	var repairedNamespace string
	require.NoError(t, raw.Query(
		"SELECT namespace,creation_timestamp FROM category_taxonomies_by_uid WHERE uid=?",
		uid,
	).WithContext(t.Context()).Scan(&repairedNamespace, &repairedCreated))
	require.Equal(t, namespace, repairedNamespace)
	require.True(t, created.Equal(repairedCreated))
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM category_taxonomies_by_uid WHERE uid=?",
		ghostUID,
	).WithContext(t.Context()).Scan(&repairedUID), gocql.ErrNotFound)

	orphanUID, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	orphanCreated := created.Add(3 * time.Millisecond)
	orphanName := "orphan-claim-" + uuid.NewString()[:8]
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomy_name_claims_by_key (namespace,name,uid,creation_timestamp,seen_epoch) VALUES (?,?,?,?,?)",
		namespace, orphanName, orphanUID, orphanCreated, "",
	).WithContext(t.Context()).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomy_uid_claims_by_uid (uid,namespace,creation_timestamp,seen_epoch) VALUES (?,?,?,?)",
		orphanUID, namespace, orphanCreated, "",
	).WithContext(t.Context()).Exec())
	runCategoryTaxonomyLocatorRecoveryUntilReady(t, readiness, maintenance)
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM category_taxonomy_name_claims_by_key WHERE namespace=? AND name=?",
		namespace, orphanName,
	).WithContext(t.Context()).Scan(&repairedUID), gocql.ErrNotFound)
	require.ErrorIs(t, raw.Query(
		"SELECT namespace FROM category_taxonomy_uid_claims_by_uid WHERE uid=?",
		orphanUID,
	).WithContext(t.Context()).Scan(&repairedNamespace), gocql.ErrNotFound)
	orphan := newCategoryTaxonomy(namespace, orphanName)
	orphan.UID = orphanUID.String()
	orphan.CreationTimestamp = orphanCreated
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), orphan))

	retired := newCategoryTaxonomy(namespace, "retired-"+uuid.NewString()[:8])
	require.NoError(t, store.CreateCategoryTaxonomy(t.Context(), retired))
	retiredUID, err := gocql.ParseUUID(retired.UID)
	require.NoError(t, err)
	require.NoError(t, store.DeleteCategoryTaxonomy(t.Context(), retired.UID))
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomies_by_name (namespace,name,uid,creation_timestamp) VALUES (?,?,?,?)",
		namespace, retired.Name, retiredUID, retired.CreationTimestamp,
	).WithContext(t.Context()).Exec())
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomies_by_uid (uid,namespace,creation_timestamp) VALUES (?,?,?)",
		retiredUID, namespace, retired.CreationTimestamp,
	).WithContext(t.Context()).Exec())
	runCategoryTaxonomyLocatorRecoveryUntilReady(t, readiness, maintenance)
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM category_taxonomies_by_uid WHERE uid=?",
		retiredUID,
	).WithContext(t.Context()).Scan(&repairedUID), gocql.ErrNotFound)

	conflictUID, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	conflictCreated := created.Add(2 * time.Millisecond)
	require.NoError(t, raw.Query(
		"INSERT INTO category_taxonomies_by_namespace (namespace,creation_timestamp,uid,name,api_version,kind,generation,resource_version) VALUES (?,?,?,?,?,?,?,?)",
		namespace, conflictCreated, conflictUID, name, "catalog.gitstore.dev/v1beta1", "CategoryTaxonomy", int64(1), "1",
	).WithContext(t.Context()).Exec())
	_, err = maintenance.MaintainCategoryTaxonomyLocators(t.Context(), 64)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	ready, err = readiness.CategoryTaxonomyLocatorsReady(t.Context())
	require.NoError(t, err)
	require.False(t, ready)
	_, err = store.GetCategoryTaxonomyByName(t.Context(), namespace, name)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	require.NoError(t, raw.Query(
		"DELETE FROM category_taxonomies_by_namespace WHERE namespace=? AND creation_timestamp=? AND uid=?",
		namespace, conflictCreated, conflictUID,
	).WithContext(t.Context()).Exec())
	runCategoryTaxonomyLocatorRecoveryUntilReady(t, readiness, maintenance)
}

func TestCategoryTaxonomyIdentityClaimsSerializeConcurrentCreates(t *testing.T) {
	first, second, _ := newIsolatedTestStores(t)
	namespace := "taxonomy-claims-race-" + uuid.NewString()[:8]
	require.NoError(t, first.CreateNamespace(t.Context(), &datastore.Namespace{
		UID: uuid.NewString(), Name: namespace, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}))
	name := "race-" + uuid.NewString()[:8]
	categories := []*datastore.CategoryTaxonomy{
		newCategoryTaxonomy(namespace, name),
		newCategoryTaxonomy(namespace, name),
	}
	stores := []datastore.Datastore{first, second}
	start := make(chan struct{})
	results := make(chan error, len(stores))
	for i := range stores {
		go func(i int) {
			<-start
			results <- stores[i].CreateCategoryTaxonomy(t.Context(), categories[i])
		}(i)
	}
	close(start)
	errs := []error{<-results, <-results}
	successes, duplicates := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, datastore.ErrAlreadyExists):
			duplicates++
		default:
			t.Fatalf("unexpected concurrent create error: %v", err)
		}
	}
	require.Equal(t, 1, successes)
	require.Equal(t, 1, duplicates)
}

func runCategoryTaxonomyLocatorRecoveryUntilReady(
	t *testing.T,
	readiness datastore.CategoryTaxonomyLocatorReadiness,
	maintenance datastore.CategoryTaxonomyLocatorMaintenanceStore,
) {
	t.Helper()
	for range 1000 {
		result, err := maintenance.MaintainCategoryTaxonomyLocators(t.Context(), 1)
		require.NoError(t, err)
		if result.SweepDone {
			ready, err := readiness.CategoryTaxonomyLocatorsReady(t.Context())
			require.NoError(t, err)
			require.True(t, ready)
			return
		}
	}
	t.Fatal("CategoryTaxonomy locator recovery did not reach ready state")
}
