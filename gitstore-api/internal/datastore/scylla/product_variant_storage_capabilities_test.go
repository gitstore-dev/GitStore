// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProductVariantExpiredDDLLeaseAndGenerationNames(t *testing.T) {
	store := newTestStore(t)
	checkpoints := store.(interface{ RepairCheckpointStore() repair.CheckpointStore }).RepairCheckpointStore()
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	session := newRawSessionForKeyspace(t, keyspace)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	exec := func(statement string, args ...any) error {
		return session.Query(statement, args...).WithContext(ctx).Exec()
	}
	cas := func(statement string, args ...any) bool {
		t.Helper()
		applied, err := session.Query(statement, args...).WithContext(ctx).
			SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		return applied
	}
	require.NoError(t, exec(`CREATE TABLE pv_base (id int PRIMARY KEY, bucket text, active_view text)`))
	require.NoError(t, exec(`INSERT INTO pv_base (id,bucket,active_view) VALUES (0,'bucket','pv_fixed')`))
	create := func(view string) {
		t.Helper()
		require.NoError(t, exec(fmt.Sprintf(`CREATE MATERIALIZED VIEW %s AS SELECT id,bucket FROM pv_base
				WHERE id IS NOT NULL AND bucket IS NOT NULL PRIMARY KEY ((bucket),id)
				WITH synchronous_updates=true`, view)))
		require.NoError(t, session.AwaitSchemaAgreement(ctx))
	}
	viewID := func(view string) (gocql.UUID, error) {
		var id gocql.UUID
		err := session.Query(`SELECT id FROM system_schema.views WHERE keyspace_name=? AND view_name=?`,
			keyspace, view).WithContext(ctx).Scan(&id)
		return id, err
	}
	waitBuilt := func(view string) {
		t.Helper()
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			rows, err := session.Query(`SELECT host_id,status FROM system_distributed.view_build_status
					WHERE keyspace_name=? AND view_name=?`, keyspace, view).
				WithContext(ctx).Consistency(gocql.One).Iter().SliceMap()
			require.NoError(check, err)
			require.NotEmpty(check, rows)
			for _, row := range rows {
				require.Equal(check, "SUCCESS", row["status"])
			}
			var id int
			require.NoError(check, session.Query("SELECT id FROM "+view+" WHERE bucket='bucket'").
				WithContext(ctx).Scan(&id))
			require.Zero(check, id)
		}, 30*time.Second, 100*time.Millisecond)
	}
	pauseAndTakeover := func(family string, staleAction func() error) (chan struct{}, <-chan error) {
		t.Helper()
		resume := make(chan struct{})
		result := make(chan error, 1)
		type acquisition struct {
			lease repair.Lease
			ok    bool
			err   error
			at    time.Time
		}
		paused := make(chan acquisition, 1)
		go func() {
			old, ok, err := checkpoints.Acquire(ctx, family, "paused", time.Now(), time.Second)
			paused <- acquisition{old, ok, err, time.Now()}
			if err != nil || !ok {
				return
			}
			select {
			case <-resume:
				result <- staleAction()
			case <-ctx.Done():
				result <- ctx.Err()
			}
		}()
		acquired := <-paused
		require.NoError(t, acquired.err)
		require.True(t, acquired.ok)
		old := acquired.lease
		require.True(t, acquired.at.Before(old.ExpiresAt), "worker must pause while its lease is still valid")
		time.Sleep(time.Until(old.ExpiresAt) + 25*time.Millisecond)
		next, ok, err := checkpoints.Acquire(ctx, family, "successor", time.Now(), 30*time.Second)
		require.NoError(t, err)
		require.True(t, ok)
		require.Greater(t, next.Fence, old.Fence)
		t.Logf("%s: expired fence=%d, successor fence=%d", family, old.Fence, next.Fence)
		_, ok, err = checkpoints.Renew(ctx, old, time.Now(), 30*time.Second)
		require.ErrorIs(t, err, repair.ErrLeaseLost)
		require.False(t, ok, "the old owner must be fenced at the checkpoint")
		checkpoint, err := checkpoints.Load(ctx, family)
		require.NoError(t, err)
		_, err = checkpoints.Save(ctx, old, checkpoint.Version, checkpoint)
		require.ErrorIs(t, err, repair.ErrLeaseLost)
		return resume, result
	}

	create("pv_fixed")
	first, err := viewID("pv_fixed")
	require.NoError(t, err)
	resume, result := pauseAndTakeover("ddl-fixed-"+uuid.NewString(), func() error {
		return exec("DROP MATERIALIZED VIEW IF EXISTS pv_fixed")
	})
	require.NoError(t, exec(`DROP MATERIALIZED VIEW pv_fixed`))
	require.NoError(t, session.AwaitSchemaAgreement(ctx))
	create("pv_fixed")
	second, err := viewID("pv_fixed")
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	t.Logf("fixed view IDs: old=%s recreated=%s", first, second)
	waitBuilt("pv_fixed")
	close(resume)
	require.NoError(t, <-result)
	require.NoError(t, session.AwaitSchemaAgreement(ctx))
	_, err = viewID("pv_fixed")
	require.ErrorIs(t, err, gocql.ErrNotFound, "stale DDL removes the successor despite checkpoint fencing")
	t.Log("expired owner removed the recreated fixed-name view")

	create("pv_old_generation")
	require.True(t, cas(`UPDATE pv_base SET active_view='pv_old_generation' WHERE id=0 IF active_view='pv_fixed'`))
	resume, result = pauseAndTakeover("ddl-unique-"+uuid.NewString(), func() error {
		return exec("DROP MATERIALIZED VIEW IF EXISTS pv_old_generation")
	})
	create("pv_new_generation")
	waitBuilt("pv_new_generation")
	require.True(t, cas(`UPDATE pv_base SET active_view='pv_new_generation' WHERE id=0 IF active_view='pv_old_generation'`))
	close(resume)
	require.NoError(t, <-result)
	require.NoError(t, session.AwaitSchemaAgreement(ctx))
	_, err = viewID("pv_old_generation")
	require.ErrorIs(t, err, gocql.ErrNotFound)
	_, err = viewID("pv_new_generation")
	require.NoError(t, err, "stale DDL aimed at a unique old name must not delete its successor")
	t.Log("expired owner removed only its captured old generation")
	require.False(t, cas(`UPDATE pv_base SET active_view='pv_stale_generation' WHERE id=0 IF active_view='pv_old_generation'`))
	var active string
	require.NoError(t, session.Query(`SELECT active_view FROM pv_base WHERE id=0`).WithContext(ctx).Scan(&active))
	require.Equal(t, "pv_new_generation", active)
	waitBuilt(active)

	staleApplied := make(chan bool, 1)
	resume, result = pauseAndTakeover("ddl-pointer-"+uuid.NewString(), func() error {
		applied, err := session.Query(`UPDATE pv_base SET active_view='pv_stale_generation'
			WHERE id=0 IF active_view='pv_new_generation'`).WithContext(ctx).
			SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
		staleApplied <- applied
		return err
	})
	close(resume)
	require.NoError(t, <-result)
	require.True(t, <-staleApplied, "pointer-only CAS does not fence an expired owner before the successor changes the pointer")
	t.Log("expired owner changed the pointer after lease takeover while the old pointer was unchanged")
}

func TestProductVariantStorageCapabilities(t *testing.T) {
	session := newRawSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	base := "pv_cap_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	exec := func(statement string, args ...any) {
		t.Helper()
		require.NoError(t, session.Query(statement, args...).WithContext(ctx).Exec())
	}
	cas := func(statement string, args ...any) bool {
		t.Helper()
		applied, err := session.Query(statement, args...).WithContext(ctx).
			SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
		require.NoError(t, err)
		return applied
	}
	exec(fmt.Sprintf(`CREATE TABLE %s (
		namespace text, created_at timestamp, uid uuid,
		namespace_bucket text, parent_name_bucket text, parent_uid_bucket text, pending_bucket text,
		resource_version text, write_fence text,
		PRIMARY KEY ((namespace, created_at, uid)))`, base))
	t.Cleanup(func() {
		require.NoError(t, session.Query("DROP TABLE "+base).Exec())
	})

	created := time.Now().UTC().Truncate(time.Millisecond)
	uid := gocql.UUID(uuid.New())
	key := []any{"namespace", created, uid}
	insert := fmt.Sprintf(`INSERT INTO %s
		(namespace,created_at,uid,namespace_bucket,parent_name_bucket,parent_uid_bucket,pending_bucket,resource_version,write_fence)
		VALUES (?,?,?,?,?,?,?,?,?) IF NOT EXISTS`, base)
	require.True(t, cas(insert, "namespace", created, uid, "ns/0", "parent-name/0", "parent-uid/0", "pending/0", "v1", "operation-1"))

	buckets := []struct {
		column string
		value  string
	}{
		{"namespace_bucket", "ns/0"},
		{"parent_name_bucket", "parent-name/0"},
		{"parent_uid_bucket", "parent-uid/0"},
		{"pending_bucket", "pending/0"},
	}
	for _, bucket := range buckets {
		view := base + "_" + bucket.column
		exec(fmt.Sprintf(`CREATE MATERIALIZED VIEW %s AS
			SELECT namespace,created_at,uid,%s FROM %s
			WHERE namespace IS NOT NULL AND created_at IS NOT NULL AND uid IS NOT NULL AND %s IS NOT NULL
			PRIMARY KEY ((%s),created_at,uid,namespace)
			WITH CLUSTERING ORDER BY (created_at DESC,uid DESC,namespace DESC)
			AND synchronous_updates=true`, view, bucket.column, base, bucket.column, bucket.column))
		t.Cleanup(func() {
			require.NoError(t, session.Query("DROP MATERIALIZED VIEW "+view).Exec())
		})
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			var got gocql.UUID
			err := session.Query(fmt.Sprintf("SELECT uid FROM %s WHERE %s=? LIMIT 1", view, bucket.column), bucket.value).
				WithContext(ctx).Scan(&got)
			require.NoError(check, err)
			require.Equal(check, uid, got)
		}, 30*time.Second, 100*time.Millisecond)
		require.EventuallyWithT(t, func(check *assert.CollectT) {
			rows, err := session.Query(
				"SELECT host_id,status FROM system_distributed.view_build_status WHERE keyspace_name=? AND view_name=?",
				scyllaKeyspace, view).WithContext(ctx).Consistency(gocql.One).Iter().SliceMap()
			require.NoError(check, err)
			require.NotEmpty(check, rows, "serving a rebuilt view requires positive build-completion evidence")
			for _, row := range rows {
				require.Equal(check, "SUCCESS", row["status"])
			}
		}, 10*time.Second, 100*time.Millisecond)
	}

	where := " WHERE namespace=? AND created_at=? AND uid=?"
	require.True(t, cas("UPDATE "+base+" SET resource_version='v2',parent_uid_bucket='replacement/0'"+where+
		" IF resource_version='v1' AND write_fence='operation-1'", key...))
	var got gocql.UUID
	parentView := base + "_parent_uid_bucket"
	require.NoError(t, session.Query("SELECT uid FROM "+parentView+" WHERE parent_uid_bucket=?", "replacement/0").
		WithContext(ctx).Scan(&got))
	require.Equal(t, uid, got)
	require.ErrorIs(t, session.Query("SELECT uid FROM "+parentView+" WHERE parent_uid_bucket=?", "parent-uid/0").
		WithContext(ctx).Scan(&got), gocql.ErrNotFound)

	require.True(t, cas("UPDATE "+base+" SET write_fence='operation-2'"+where+
		" IF resource_version='v2' AND write_fence='operation-1'", key...))
	require.False(t, cas("UPDATE "+base+" SET resource_version='late'"+where+
		" IF resource_version='v2' AND write_fence='operation-1'", key...))
	require.True(t, cas("DELETE FROM "+base+where+
		" IF resource_version='v2' AND write_fence='operation-2'", key...))
	for _, bucket := range buckets {
		value := bucket.value
		if bucket.column == "parent_uid_bucket" {
			value = "replacement/0"
		}
		require.ErrorIs(t, session.Query(fmt.Sprintf("SELECT uid FROM %s_%s WHERE %s=?", base, bucket.column, bucket.column), value).
			WithContext(ctx).Scan(&got), gocql.ErrNotFound)
	}

	for i := range 7 {
		exec(fmt.Sprintf("INSERT INTO %s (namespace,created_at,uid,namespace_bucket) VALUES (?,?,?,?)", base),
			"namespace", created.Add(time.Duration(i/3)*time.Millisecond), gocql.UUID(uuid.New()), "ns/0")
	}
	view := base + "_namespace_bucket"
	type pageRow struct {
		created   time.Time
		uid       gocql.UUID
		namespace string
	}
	var cursor *pageRow
	seen := make(map[gocql.UUID]bool)
	for {
		query := "SELECT created_at,uid,namespace FROM " + view + " WHERE namespace_bucket=?"
		args := []any{"ns/0"}
		if cursor != nil {
			query += " AND (created_at,uid,namespace) < (?,?,?)"
			args = append(args, cursor.created, cursor.uid, cursor.namespace)
		}
		iter := session.Query(query+" LIMIT 3", args...).WithContext(ctx).Iter()
		count := 0
		var row pageRow
		for iter.Scan(&row.created, &row.uid, &row.namespace) {
			require.False(t, seen[row.uid], "keyset pagination repeated a row")
			seen[row.uid] = true
			last := row
			cursor = &last
			count++
		}
		require.NoError(t, iter.Close())
		require.LessOrEqual(t, count, 3)
		if count < 3 {
			break
		}
	}
	require.Len(t, seen, 7)
}

func TestProductVariantViewRebuildDDLAndConcurrentWrites(t *testing.T) {
	keyspace := scyllaKeyspace + "_" + uuid.NewString()[:8]
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	session := newRawSessionForKeyspace(t, keyspace)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	var version string
	require.NoError(t, session.Query(`SELECT release_version FROM system.local`).WithContext(ctx).Scan(&version))
	t.Logf("CQL compatibility release: %s", version)
	exec := func(statement string, args ...any) error {
		return session.Query(statement, args...).WithContext(ctx).Exec()
	}
	require.NoError(t, exec(`CREATE TABLE pv_base (id int PRIMARY KEY, bucket text)`))
	create := `CREATE MATERIALIZED VIEW IF NOT EXISTS pv_view AS SELECT id,bucket FROM pv_base
		WHERE id IS NOT NULL AND bucket IS NOT NULL PRIMARY KEY ((bucket),id)
		WITH synchronous_updates=true`
	require.NoError(t, exec(create))
	require.NoError(t, session.AwaitSchemaAgreement(ctx))
	viewID := func() gocql.UUID {
		t.Helper()
		var id gocql.UUID
		require.NoError(t, session.Query(`SELECT id FROM system_schema.views WHERE keyspace_name=? AND view_name='pv_view'`,
			keyspace).WithContext(ctx).Scan(&id))
		return id
	}
	first := viewID()
	require.NoError(t, exec(`INSERT INTO pv_base (id,bucket) VALUES (0,'bucket')`))
	err := exec(`DELETE FROM pv_view WHERE bucket='bucket' AND id=0`)
	require.Error(t, err)
	t.Logf("direct view deletion rejected: %v", err)
	err = exec(`DROP MATERIALIZED VIEW pv_view IF id=?`, first)
	require.Error(t, err)
	t.Logf("conditional view drop rejected: %v", err)
	require.NoError(t, exec(create))
	require.Equal(t, first, viewID(), "IF NOT EXISTS must not be mistaken for a rebuild")

	// A paused coordinator can issue this same unconditional DDL after another
	// owner has acquired its lease and recreated the view.
	lateDrop := func() error { return exec(`DROP MATERIALIZED VIEW IF EXISTS pv_view`) }
	require.NoError(t, exec(`DROP MATERIALIZED VIEW pv_view`))
	require.NoError(t, session.AwaitSchemaAgreement(ctx))
	writes := make(chan error, 1)
	go func() {
		for i := 1; i <= 20; i++ {
			if err := exec(`INSERT INTO pv_base (id,bucket) VALUES (?,'bucket')`, i); err != nil {
				writes <- err
				return
			}
		}
		writes <- nil
	}()
	createErr := exec(create)
	writeErr := <-writes
	require.NoError(t, createErr)
	require.NoError(t, writeErr)
	require.NoError(t, session.AwaitSchemaAgreement(ctx))
	second := viewID()
	require.NotEqual(t, first, second)
	require.EventuallyWithT(t, func(check *assert.CollectT) {
		rows, err := session.Query(`SELECT host_id,status FROM system_distributed.view_build_status
			WHERE keyspace_name=? AND view_name='pv_view'`, keyspace).WithContext(ctx).Consistency(gocql.One).Iter().SliceMap()
		require.NoError(check, err)
		require.NotEmpty(check, rows)
		for _, row := range rows {
			require.Equal(check, "SUCCESS", row["status"])
		}
		var count int64
		require.NoError(check, session.Query(`SELECT count(*) FROM pv_view WHERE bucket='bucket'`).WithContext(ctx).Scan(&count))
		require.EqualValues(check, 21, count)
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, lateDrop())
	require.NoError(t, session.AwaitSchemaAgreement(ctx))
	var missing gocql.UUID
	require.ErrorIs(t, session.Query(`SELECT id FROM system_schema.views WHERE keyspace_name=? AND view_name='pv_view'`,
		keyspace).WithContext(ctx).Scan(&missing), gocql.ErrNotFound)
	var count int64
	require.NoError(t, session.Query(`SELECT count(*) FROM pv_base`).WithContext(ctx).Scan(&count))
	require.EqualValues(t, 21, count, "view recreation must preserve authoritative rows")
}
