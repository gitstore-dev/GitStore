// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func newRestartableNamespaceProjectionStore(t *testing.T) (datastore.Datastore, *gocql.Session, func() datastore.Datastore) {
	t.Helper()
	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	registerKeyspaceCleanup(t, scyllaAddr, cfg.Keyspace)

	open := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	return open(), newRawSessionForKeyspace(t, cfg.Keyspace), open
}

func readNamespaceBucketProjectionProgress(t *testing.T, raw *gocql.Session) (string, []byte) {
	t.Helper()
	var phase string
	var page []byte
	require.NoError(t, raw.Query(
		"SELECT phase,paging_state FROM namespace_bucket_projection_states_by_id WHERE id='sweep'",
	).Scan(&phase, &page))
	return phase, page
}

type namespaceProjectionPageRow struct {
	UID     gocql.UUID
	Created time.Time
	Bucket  string
}

func readNamespaceProjectionPage(t *testing.T, raw *gocql.Session, phase string, cursor []byte) []namespaceProjectionPageRow {
	t.Helper()
	// Match MaintainNamespaceBucketProjection's statements, implicit database
	// ordering, quorum consistency, 100-row page size and disabled prefetch.
	statement := "SELECT uid,creation_timestamp FROM namespaces_by_uid"
	if phase == "index" {
		statement = "SELECT bucket,creation_timestamp,uid FROM namespaces_by_bucket"
	}
	iter := raw.Query(statement).Consistency(gocql.Quorum).PageSize(100).PageState(cursor).Prefetch(0).Iter()
	var rows []namespaceProjectionPageRow
	var row namespaceProjectionPageRow
	for {
		var found bool
		if phase == "index" {
			found = iter.Scan(&row.Bucket, &row.Created, &row.UID)
		} else {
			found = iter.Scan(&row.UID, &row.Created)
			row.Bucket = row.Created.UTC().Format("2006-01")
		}
		if !found {
			break
		}
		rows = append(rows, row)
	}
	require.NoError(t, iter.Close())
	require.NotEmpty(t, rows)
	require.LessOrEqual(t, len(rows), 100)
	return rows
}

func namespaceProjectionRowQuery(raw *gocql.Session, row namespaceProjectionPageRow) *gocql.Query {
	return raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		row.Bucket, row.Created, row.UID,
	)
}

func createNamespaceProjectionFixtures(t *testing.T, store datastore.Datastore, count int) []*datastore.Namespace {
	t.Helper()
	namespaces := make([]*datastore.Namespace, count)
	created := time.Now().UTC().Truncate(time.Millisecond)
	for i := range namespaces {
		ns := &datastore.Namespace{
			UID:               uuid.NewString(),
			Name:              fmt.Sprintf("projection-page-%03d-%s", i, uuid.NewString()[:8]),
			ResourceVersion:   "1",
			CreationTimestamp: created.Add(time.Duration(i) * time.Second),
		}
		require.NoError(t, store.CreateNamespace(t.Context(), ns))
		namespaces[i] = ns
	}
	return namespaces
}

func TestNamespaceBucketProjectionMaintenanceRepairsAcrossReplicas(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	namespaces := createNamespaceProjectionFixtures(t, first, 110)
	created := namespaces[0].CreationTimestamp

	target := namespaces[0]
	targetUID, err := gocql.ParseUUID(target.UID)
	require.NoError(t, err)
	targetBucket := target.CreationTimestamp.UTC().Format("2006-01")
	require.NoError(t, raw.Query(
		"DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		targetBucket, target.CreationTimestamp, targetUID,
	).Exec())
	wrongTimestamp := target.CreationTimestamp.Add(-time.Hour)
	require.NoError(t, raw.Query(
		"INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?)",
		"1900-01", wrongTimestamp, targetUID,
	).Exec())
	danglingUID, err := gocql.ParseUUID(uuid.NewString())
	require.NoError(t, err)
	danglingTimestamp := created.Add(-24 * time.Hour)
	require.NoError(t, raw.Query(
		"INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?)",
		"1900-01", danglingTimestamp, danglingUID,
	).Exec())

	// Advance from two datastore instances; the persisted cursor and CAS are
	// shared, while a concurrent duplicate turn is harmless.
	maintenance1 := first.(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore()
	maintenance2 := second.(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore()
	_, err = maintenance1.MaintainNamespaceBucketProjection(t.Context())
	require.NoError(t, err)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, e := maintenance1.MaintainNamespaceBucketProjection(t.Context())
		errs <- e
	}()
	go func() {
		defer wg.Done()
		_, e := maintenance2.MaintainNamespaceBucketProjection(t.Context())
		errs <- e
	}()
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}

	done := false
	for turn := 0; turn < 30; turn++ {
		store := maintenance1
		if turn%2 != 0 {
			store = maintenance2
		}
		done, err = store.MaintainNamespaceBucketProjection(t.Context())
		require.NoError(t, err)
		if done {
			break
		}
	}
	require.True(t, done, "bounded source and index passes should complete")

	var foundUID gocql.UUID
	err = raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		targetBucket, target.CreationTimestamp, targetUID,
	).Scan(&foundUID)
	require.NoError(t, err, "source pass restores a missing list row")
	require.Equal(t, targetUID, foundUID)
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		"1900-01", wrongTimestamp, targetUID,
	).Scan(&foundUID), gocql.ErrNotFound, "index pass removes a mis-keyed list row")
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		"1900-01", danglingTimestamp, danglingUID,
	).Scan(&foundUID), gocql.ErrNotFound, "index pass removes a dangling list row")
}

func TestNamespaceBucketProjectionMaintenanceResumesPersistedCursorAfterReconstruction(t *testing.T) {
	first, raw, reopen := newRestartableNamespaceProjectionStore(t)
	createNamespaceProjectionFixtures(t, first, 110)
	processed := readNamespaceProjectionPage(t, raw, "source", nil)[0]

	maintenance := first.(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore()
	_, err := maintenance.MaintainNamespaceBucketProjection(t.Context())
	require.NoError(t, err, "initialize persisted progress")
	_, err = maintenance.MaintainNamespaceBucketProjection(t.Context())
	require.NoError(t, err, "advance the source cursor")

	phase, cursorBeforeRestart := readNamespaceBucketProjectionProgress(t, raw)
	require.Equal(t, "source", phase)
	require.NotEmpty(t, cursorBeforeRestart, "a partial source scan must persist its paging state")

	pending := readNamespaceProjectionPage(t, raw, "source", cursorBeforeRestart)[0]
	require.NotEqual(t, processed.UID, pending.UID)
	for _, row := range []namespaceProjectionPageRow{processed, pending} {
		require.NoError(t, raw.Query(
			"DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
			row.Bucket, row.Created, row.UID,
		).Exec())
		var found gocql.UUID
		require.ErrorIs(t, namespaceProjectionRowQuery(raw, row).Scan(&found), gocql.ErrNotFound)
	}
	require.NoError(t, first.Close())

	reconstructed := reopen().(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore()
	_, err = reconstructed.MaintainNamespaceBucketProjection(t.Context())
	require.NoError(t, err, "resume from the persisted source cursor")
	var foundUID gocql.UUID
	require.ErrorIs(t, namespaceProjectionRowQuery(raw, processed).Scan(&foundUID), gocql.ErrNotFound,
		"one resumed turn must not revisit a row before the saved source cursor")
	require.NoError(t, namespaceProjectionRowQuery(raw, pending).Scan(&foundUID),
		"one resumed turn must repair a row on the saved cursor's next page")
	require.Equal(t, pending.UID, foundUID)

	completedSweeps := 0
	for turn := 0; turn < 30 && completedSweeps < 2; turn++ {
		done, maintainErr := reconstructed.MaintainNamespaceBucketProjection(t.Context())
		require.NoError(t, maintainErr)
		if done {
			completedSweeps++
		}
	}
	require.Equal(t, 2, completedSweeps, "repeated bounded sweeps must converge after reconstructing the datastore")

	for _, row := range []namespaceProjectionPageRow{processed, pending} {
		require.NoError(t, namespaceProjectionRowQuery(raw, row).Scan(&foundUID))
		require.Equal(t, row.UID, foundUID)
	}
}

func TestNamespaceBucketProjectionMaintenanceConvergesDuringPagedSweeps(t *testing.T) {
	store, _, raw := newIsolatedTestStores(t)
	createNamespaceProjectionFixtures(t, store, 110)
	maintenance := store.(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore()

	_, err := maintenance.MaintainNamespaceBucketProjection(t.Context())
	require.NoError(t, err, "initialize persisted progress")
	_, err = maintenance.MaintainNamespaceBucketProjection(t.Context())
	require.NoError(t, err, "advance the source cursor to a page boundary")
	phase, sourceCursor := readNamespaceBucketProjectionProgress(t, raw)
	require.Equal(t, "source", phase)
	require.NotEmpty(t, sourceCursor)

	created := &datastore.Namespace{
		UID:               uuid.NewString(),
		Name:              "projection-created-at-boundary-" + uuid.NewString()[:8],
		ResourceVersion:   "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateNamespace(t.Context(), created))
	createdUID, err := gocql.ParseUUID(created.UID)
	require.NoError(t, err)
	createdBucket := created.CreationTimestamp.UTC().Format("2006-01")
	require.NoError(t, raw.Query(
		"DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		createdBucket, created.CreationTimestamp, createdUID,
	).Exec())

	// Creation is interleaved with a partial source scan; its token placement is
	// deliberately unspecified. The deletion below targets an observed index page.
	var processedIndex namespaceProjectionPageRow
	for turn := 0; turn < 30; turn++ {
		phase, sourceCursor = readNamespaceBucketProjectionProgress(t, raw)
		if phase == "index" {
			require.Empty(t, sourceCursor)
			for _, row := range readNamespaceProjectionPage(t, raw, "index", nil) {
				if row.UID != createdUID {
					processedIndex = row
					break
				}
			}
		}
		_, err = maintenance.MaintainNamespaceBucketProjection(t.Context())
		require.NoError(t, err)
		phase, sourceCursor = readNamespaceBucketProjectionProgress(t, raw)
		if phase == "index" && len(sourceCursor) > 0 {
			break
		}
	}
	require.Equal(t, "index", phase)
	require.NotEmpty(t, sourceCursor, "persist an index cursor before mutating the Namespace set")
	require.NotEqual(t, gocql.UUID{}, processedIndex.UID)

	deletedUID := processedIndex.UID
	deletedBucket := processedIndex.Bucket
	require.NoError(t, store.DeleteNamespace(t.Context(), deletedUID.String()))
	// Model an interrupted projection cleanup after the index cursor has moved.
	require.NoError(t, raw.Query(
		"INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?)",
		deletedBucket, processedIndex.Created, deletedUID,
	).Exec())
	var foundUID gocql.UUID
	require.NoError(t, namespaceProjectionRowQuery(raw, processedIndex).Scan(&foundUID))
	require.Equal(t, deletedUID, foundUID)
	require.ErrorIs(t, raw.Query("SELECT uid FROM namespaces_by_uid WHERE uid=?", deletedUID).Scan(&foundUID), gocql.ErrNotFound,
		"fixture precondition: DeleteNamespace removed authority before dangling-row repair")

	completedSweeps := 0
	for turn := 0; turn < 40 && completedSweeps < 2; turn++ {
		done, maintainErr := maintenance.MaintainNamespaceBucketProjection(t.Context())
		require.NoError(t, maintainErr)
		if done {
			completedSweeps++
			if completedSweeps == 1 {
				require.NoError(t, namespaceProjectionRowQuery(raw, processedIndex).Scan(&foundUID),
					"the remainder of this index pass must not revisit the observed processed row")
				require.Equal(t, deletedUID, foundUID)
			}
		}
	}
	require.Equal(t, 2, completedSweeps, "the next sweep must revisit drift behind the index cursor")

	require.NoError(t, raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		createdBucket, created.CreationTimestamp, createdUID,
	).Scan(&foundUID), "the created Namespace has its exact index row after repeated sweeps")
	require.Equal(t, createdUID, foundUID)
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		deletedBucket, processedIndex.Created, deletedUID,
	).Scan(&foundUID), gocql.ErrNotFound, "an index row for a deleted Namespace must not be retained")
}

func TestNamespaceBucketProjectionMaintenanceSkipsUncommittedNamespaces(t *testing.T) {
	first, _, raw := newIsolatedTestStores(t)
	ns := &datastore.Namespace{
		UID:               uuid.NewString(),
		Name:              "projection-uncommitted-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8],
		ResourceVersion:   "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, first.CreateNamespace(t.Context(), ns))
	uid, err := gocql.ParseUUID(ns.UID)
	require.NoError(t, err)
	require.NoError(t, raw.Query("UPDATE namespaces_by_uid SET watch_committed=false WHERE uid=?", uid).Exec())
	var committed bool
	require.NoError(t, raw.Query("SELECT watch_committed FROM namespaces_by_uid WHERE uid=?", uid).Scan(&committed))
	require.False(t, committed)
	require.NoError(t, raw.Query(
		"DELETE FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		ns.CreationTimestamp.UTC().Format("2006-01"), ns.CreationTimestamp, uid,
	).Exec())

	maintenance := first.(datastore.NamespaceBucketProjectionMaintenanceCapable).NamespaceBucketProjectionMaintenanceStore()
	for turn := 0; turn < 10; turn++ {
		_, err = maintenance.MaintainNamespaceBucketProjection(t.Context())
		require.NoError(t, err)
	}
	var found gocql.UUID
	require.ErrorIs(t, raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		ns.CreationTimestamp.UTC().Format("2006-01"), ns.CreationTimestamp, uid,
	).Scan(&found), gocql.ErrNotFound)
	require.NoError(t, raw.Query("UPDATE namespaces_by_uid SET watch_committed=true WHERE uid=?", uid).Exec())
	require.NoError(t, raw.Query("SELECT watch_committed FROM namespaces_by_uid WHERE uid=?", uid).Scan(&committed))
	require.True(t, committed)
	for turn := 0; turn < 10; turn++ {
		_, err = maintenance.MaintainNamespaceBucketProjection(t.Context())
		require.NoError(t, err)
	}
	require.NoError(t, raw.Query(
		"SELECT uid FROM namespaces_by_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		ns.CreationTimestamp.UTC().Format("2006-01"), ns.CreationTimestamp, uid,
	).Scan(&found), "the same Namespace must be repaired once its birth is committed")
	require.Equal(t, uid, found)
}
