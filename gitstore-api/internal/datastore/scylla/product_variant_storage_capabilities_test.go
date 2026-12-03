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

	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
