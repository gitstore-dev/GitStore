// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// This exercises the direct listing protocol, not static guards or a view.
// The two sessions model independent clients, not a deployed API topology.
func TestCategoryProductGuardLiveConditionalBatchCapability(t *testing.T) {
	if os.Getenv("GITSTORE_SCYLLA_CATEGORY_FENCE_CAPABILITY") != "1" {
		t.Skip("requires an explicitly owned isolated Scylla instance")
	}
	first, second := newRawSession(t), newRawSession(t)
	table := "category_live_cap_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	require.NoError(t, first.Query("CREATE TABLE "+table+" ("+
		"namespace text, category_uid text, shard tinyint, row_kind text, created_at timestamp, uid uuid, "+
		"scope_token text, state text, revision text, version text, "+
		"PRIMARY KEY ((namespace,category_uid,shard),row_kind,created_at,uid,scope_token))").WithContext(ctx).Exec())
	require.NoError(t, first.AwaitSchemaAgreement(ctx))
	var local map[string]any
	rows, err := first.Query("SELECT * FROM system.local").WithContext(ctx).Iter().SliceMap()
	require.NoError(t, err)
	require.Len(t, rows, 1)
	local = rows[0]
	t.Logf("target=%s unique-keyspace=%s scylla_version=%v release_version=%v QUORUM/SERIAL",
		scyllaAddr, scyllaKeyspace, local["scylla_version"], local["release_version"])

	created := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	id := gocql.UUID(uuid.New())
	keys := func(token string) []any { return []any{"owned", "category", int8(3), created, id, token} }
	key := " WHERE namespace=? AND category_uid=? AND shard=? AND row_kind='GUARD' AND created_at=? AND uid=? AND scope_token=?"
	liveKey := strings.Replace(key, "'GUARD'", "'LIVE'", 1)
	createGuard := func(token string) {
		t.Helper()
		args := append(keys(token), "ACTIVE", "r1", "v1")
		require.NoError(t, first.Query("INSERT INTO "+table+
			" (namespace,category_uid,shard,created_at,uid,scope_token,state,revision,version,row_kind) "+
			"VALUES (?,?,?,?,?,?,?,?,?,'GUARD')", args...).WithContext(ctx).Exec())
	}
	cas := func(session *gocql.Session, token, revision, version string, retire bool) (bool, error) {
		batch := session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.Cons = gocql.Quorum
		batch.SerialConsistency(gocql.Serial)
		state := "ACTIVE"
		if retire {
			state = "RETIRED"
		}
		args := append([]any{state}, keys(token)...)
		args = append(args, revision, version)
		batch.Query("UPDATE "+table+" SET state=?"+key+
			" IF state='ACTIVE' AND revision=? AND version=?", args...)
		if retire {
			batch.Query("DELETE FROM "+table+liveKey, keys(token)...)
		} else {
			args := append(keys(token), version)
			batch.Query("INSERT INTO "+table+
				" (namespace,category_uid,shard,created_at,uid,scope_token,version,row_kind) VALUES (?,?,?,?,?,?,?,'LIVE')", args...)
		}
		applied, iter, err := session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		return applied, err
	}
	assertRows := func(token, state, version string, live bool) {
		t.Helper()
		var gotState, gotVersion string
		require.NoError(t, first.Query("SELECT state,version FROM "+table+key, keys(token)...).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&gotState, &gotVersion))
		require.Equal(t, state, gotState)
		require.Equal(t, version, gotVersion)
		err := first.Query("SELECT version FROM "+table+liveKey, keys(token)...).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&gotVersion)
		if live {
			require.NoError(t, err)
			require.Equal(t, version, gotVersion)
		} else {
			require.ErrorIs(t, err, gocql.ErrNotFound)
		}
	}

	t.Run("exact revision and version guard the unconditional LIVE write", func(t *testing.T) {
		createGuard("stale")
		for _, stale := range [][2]string{{"old", "v1"}, {"r1", "old"}} {
			applied, err := cas(second, "stale", stale[0], stale[1], false)
			require.NoError(t, err)
			require.False(t, applied)
			assertRows("stale", "ACTIVE", "v1", false)
		}
		applied, err := cas(first, "stale", "r1", "v1", false)
		require.NoError(t, err)
		require.True(t, applied)
		assertRows("stale", "ACTIVE", "v1", true)
	})
	t.Run("lost acknowledgment retry retirement recreation and delayed old publisher", func(t *testing.T) {
		createGuard("old")
		for range 2 {
			applied, err := cas(first, "old", "r1", "v1", false)
			require.NoError(t, err)
			require.True(t, applied, "discarding the first success models an ambiguous acknowledgment")
		}
		applied, err := cas(second, "old", "r1", "v1", true)
		require.NoError(t, err)
		require.True(t, applied)
		assertRows("old", "RETIRED", "v1", false)
		createGuard("new")
		applied, err = cas(second, "new", "r1", "v1", false)
		require.NoError(t, err)
		require.True(t, applied)
		applied, err = cas(first, "old", "r1", "v1", false)
		require.NoError(t, err)
		require.False(t, applied)
		assertRows("old", "RETIRED", "v1", false)
		assertRows("new", "ACTIVE", "v1", true)
	})
	t.Run("simultaneous current publisher and retirement across sessions", func(t *testing.T) {
		for turn := range 16 {
			token := fmt.Sprintf("race-%d", turn)
			createGuard(token)
			start := make(chan struct{})
			var wg sync.WaitGroup
			var applied [2]bool
			var failures [2]error
			for i, session := range []*gocql.Session{first, second} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					applied[i], failures[i] = cas(session, token, "r1", "v1", i == 1)
				}()
			}
			close(start)
			wg.Wait()
			require.NoError(t, failures[0])
			require.NoError(t, failures[1])
			require.True(t, applied[1], "retirement must succeed regardless of publication ordering")
			assertRows(token, "RETIRED", "v1", false)
		}
	})
	t.Run("more than 4096 permanent guards do not enter LIVE shard scans", func(t *testing.T) {
		for shard := range 64 {
			batch := first.Batch(gocql.LoggedBatch).WithContext(ctx)
			batch.Cons = gocql.Quorum
			for i := range 65 {
				batch.Query("INSERT INTO "+table+
					" (namespace,category_uid,shard,row_kind,created_at,uid,scope_token,state,version) "+
					"VALUES ('bounded','category',?,'GUARD',?,?,?,'RETIRED','v1')",
					int8(shard), created, id, fmt.Sprintf("retired-%04d", i))
			}
			batch.Query("INSERT INTO "+table+
				" (namespace,category_uid,shard,row_kind,created_at,uid,scope_token,state,version) "+
				"VALUES ('bounded','category',?,'LIVE',?,?,'successor','ACTIVE','v2')",
				int8(shard), created, id)
			require.NoError(t, first.ExecuteBatch(batch))
		}
		for _, order := range []string{"ASC", "DESC"} {
			for shard := range 64 {
				iter := first.Query("SELECT scope_token,version FROM "+table+
					" WHERE namespace='bounded' AND category_uid='category' AND shard=? AND row_kind='LIVE' "+
					"ORDER BY created_at "+order+",uid "+order+",scope_token "+order+" LIMIT 2", int8(shard)).
					WithContext(ctx).Consistency(gocql.Quorum).PageSize(2).Iter()
				var token, version string
				count := 0
				for iter.Scan(&token, &version) {
					count++
					require.Equal(t, "successor", token)
					require.Equal(t, "v2", version)
				}
				require.NoError(t, iter.Close())
				require.Equal(t, 1, count, "LIVE query must return its successor without traversing guard continuations")
			}
		}
	})
}

// This probes database primitives, not Category readiness or recovery.
func TestCategoryFenceConditionalBatchCapability(t *testing.T) {
	if os.Getenv("GITSTORE_SCYLLA_CATEGORY_FENCE_CAPABILITY") != "1" {
		t.Skip("set GITSTORE_SCYLLA_CATEGORY_FENCE_CAPABILITY=1 on an explicitly owned Scylla deployment")
	}
	session := newRawSession(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	local, err := session.Query("SELECT * FROM system.local").WithContext(ctx).
		Consistency(gocql.One).Iter().SliceMap()
	require.NoError(t, err)
	require.Len(t, local, 1)
	build, _ := local[0]["scylla_version"].(string)
	buildSource := "system.local.scylla_version"
	if strings.TrimSpace(build) == "" {
		build = "unknown"
		buildSource = "system.local.scylla_version unavailable"
	}
	var replication map[string]string
	require.NoError(t, session.Query("SELECT replication FROM system_schema.keyspaces WHERE keyspace_name=?", scyllaKeyspace).
		WithContext(ctx).Consistency(gocql.One).Scan(&replication))
	t.Logf("target=%s keyspace=%s build=%q source=%s system.local.release_version=%v (not necessarily the Scylla build) replication=%v write=QUORUM serial=SERIAL",
		scyllaAddr, scyllaKeyspace, build, buildSource, local[0]["release_version"], replication)
	t.Log("results apply only to this tested server and configuration; they do not establish compatibility with other builds")

	base := "category_fence_cap_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	other := base + "_other"
	for _, table := range []string{base, other} {
		require.NoError(t, session.Query(fmt.Sprintf(`CREATE TABLE %s (
			namespace text, created_at timestamp, uid uuid,
			fence text static, version text,
			PRIMARY KEY ((namespace), created_at, uid))`, table)).WithContext(ctx).Exec())
	}
	// TestMain owns and drops this unique keyspace; do not touch any other keyspace.
	require.NoError(t, session.AwaitSchemaAgreement(ctx))

	exec := func(statement string, args ...any) {
		t.Helper()
		require.NoError(t, session.Query(statement, args...).WithContext(ctx).Consistency(gocql.Quorum).Exec())
	}
	readFence := func(table, namespace string) string {
		t.Helper()
		var fence string
		require.NoError(t, session.Query("SELECT fence FROM "+table+" WHERE namespace=?", namespace).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&fence))
		return fence
	}
	batchCAS := func(statements func(*gocql.Batch)) (bool, error) {
		t.Helper()
		batch := session.Batch(gocql.LoggedBatch).WithContext(ctx)
		batch.Cons = gocql.Quorum
		batch.SerialConsistency(gocql.Serial)
		statements(batch)
		applied, iter, err := session.MapExecuteBatchCAS(batch, map[string]any{})
		if iter != nil {
			err = errors.Join(err, iter.Close())
		}
		return applied, err
	}
	rejectedAcrossTables := func(err error) bool {
		var serverError interface {
			GetCode() int
			GetMessage() string
		}
		if !errors.As(err, &serverError) || serverError.GetCode() != gocql.ErrCodeInvalid {
			return false
		}
		message := strings.ToLower(serverError.GetMessage())
		return strings.Contains(message, "table") && (strings.Contains(message, "batch") || strings.Contains(message, "conditional"))
	}

	t.Run("cross-table condition is not assumed atomic", func(t *testing.T) {
		exec("UPDATE "+base+" SET fence=? WHERE namespace=?", "one", "cross")
		exec("UPDATE "+other+" SET fence=? WHERE namespace=?", "one", "cross")
		applied, err := batchCAS(func(b *gocql.Batch) {
			b.Query("UPDATE "+base+" SET fence=? WHERE namespace=? IF fence=?", "changed", "cross", "one")
			b.Query("UPDATE "+other+" SET fence=? WHERE namespace=? IF fence=?", "changed", "cross", "wrong")
		})
		if err != nil {
			require.True(t, rejectedAcrossTables(err), "unexpected error: %v", err)
			t.Logf("cross-table conditional batch rejected; separate preflight checks cannot fence writes: %v", err)
		} else {
			require.False(t, applied, "a failed condition must reject the entire batch")
			t.Log("cross-table conditional batch accepted; a failed condition rejected the entire batch")
		}
		require.Equal(t, "one", readFence(base, "cross"))
		require.Equal(t, "one", readFence(other, "cross"))
	})

	t.Run("static guard and two clustered rows", func(t *testing.T) {
		const namespace = "two-rows"
		created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		firstID, secondID := gocql.UUID(uuid.New()), gocql.UUID(uuid.New())
		exec("UPDATE "+base+" SET fence=? WHERE namespace=?", "owner-1", namespace)
		for _, id := range []gocql.UUID{firstID, secondID} {
			exec("INSERT INTO "+base+" (namespace,created_at,uid,version) VALUES (?,?,?,?)", namespace, created, id, "v1")
		}
		readVersion := func(id gocql.UUID) string {
			t.Helper()
			var version string
			require.NoError(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
				WithContext(ctx).Consistency(gocql.Serial).Scan(&version))
			return version
		}
		update := func(secondExpected string) (bool, error) {
			return batchCAS(func(b *gocql.Batch) {
				b.Query("UPDATE "+base+" SET fence=? WHERE namespace=? IF fence=?", "owner-2", namespace, "owner-1")
				b.Query("UPDATE "+base+" SET version=? WHERE namespace=? AND created_at=? AND uid=? IF version=?", "v2", namespace, created, firstID, "v1")
				b.Query("UPDATE "+base+" SET version=? WHERE namespace=? AND created_at=? AND uid=? IF version=?", "v2", namespace, created, secondID, secondExpected)
			})
		}

		applied, err := update("wrong")
		require.NoError(t, err)
		require.False(t, applied, "one failed row condition must reject the entire batch")
		require.Equal(t, "owner-1", readFence(base, namespace))
		require.Equal(t, "v1", readVersion(firstID))
		require.Equal(t, "v1", readVersion(secondID))
		t.Log("failed row condition left the guard and both clustered rows unchanged")

		applied, err = update("v1")
		require.NoError(t, err)
		require.True(t, applied, "matching conditions must apply the entire batch")
		require.Equal(t, "owner-2", readFence(base, namespace))
		require.Equal(t, "v2", readVersion(firstID))
		require.Equal(t, "v2", readVersion(secondID))
		t.Log("matching conditions updated the guard and both clustered rows")
	})

	t.Run("static guard and clustered authority", func(t *testing.T) {
		const namespace = "same"
		exec("UPDATE "+base+" SET fence=? WHERE namespace=?", "owner-1", namespace)
		// SliceMap decodes a null UUID as its zero value; nullable destinations
		// preserve null without mistaking a real zero-UUID clustered row for absence.
		iter := session.Query("SELECT created_at,uid,version FROM "+base+" WHERE namespace=?", namespace).
			WithContext(ctx).Consistency(gocql.Serial).Iter()
		var rowCreated *time.Time
		var rowID *gocql.UUID
		var rowVersion *string
		rowCount := 0
		for iter.Scan(&rowCreated, &rowID, &rowVersion) {
			rowCount++
			require.Nil(t, rowID, "a static-only partition must not be interpreted as a Category")
			require.Nil(t, rowCreated)
			require.Nil(t, rowVersion)
		}
		require.NoError(t, iter.Close())
		require.Equal(t, 1, rowCount, "the static-only partition must be visible")
		require.Equal(t, "owner-1", readFence(base, namespace))

		created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
		// A present zero UUID must remain distinguishable from a CQL null.
		id := gocql.UUID{}
		guard := func(b *gocql.Batch, next, expected string) {
			b.Query("UPDATE "+base+" SET fence=? WHERE namespace=? IF fence=?", next, namespace, expected)
		}
		applied, err := batchCAS(func(b *gocql.Batch) {
			guard(b, "owner-1", "owner-1")
			b.Query("INSERT INTO "+base+" (namespace,created_at,uid,version) VALUES (?,?,?,?) IF NOT EXISTS", namespace, created, id, "v1")
		})
		if err != nil {
			var serverError interface {
				GetCode() int
				GetMessage() string
			}
			require.True(t, errors.As(err, &serverError) && serverError.GetCode() == gocql.ErrCodeInvalid, "unexpected error: %v", err)
			message := strings.ToLower(serverError.GetMessage())
			require.True(t, strings.Contains(message, "static") ||
				(strings.Contains(message, "batch") && (strings.Contains(message, "partition") || strings.Contains(message, "row"))),
				"unexpected invalid request: %v", err)
			require.Equal(t, "owner-1", readFence(base, namespace))
			var version string
			require.ErrorIs(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
				WithContext(ctx).Consistency(gocql.Serial).Scan(&version), gocql.ErrNotFound)
			t.Fatalf("same-partition static/clustered conditional batch rejected; this protocol is unavailable: %v", err)
		}
		require.True(t, applied)
		require.Equal(t, "owner-1", readFence(base, namespace))
		require.NoError(t, session.Query("SELECT created_at,uid,version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&rowCreated, &rowID, &rowVersion))
		require.NotNil(t, rowCreated, "a real clustered row must not be decoded as static-only")
		require.NotNil(t, rowID)
		require.NotNil(t, rowVersion)
		require.True(t, created.Equal(*rowCreated))
		require.Equal(t, id, *rowID)
		require.Equal(t, "v1", *rowVersion)

		// Verify a successful update before changing ownership. This does not
		// simulate a lost acknowledgement or other ambiguous network outcome.
		applied, err = batchCAS(func(b *gocql.Batch) {
			guard(b, "owner-1", "owner-1")
			b.Query("UPDATE "+base+" SET version=? WHERE namespace=? AND created_at=? AND uid=? IF version=?", "v2", namespace, created, id, "v1")
		})
		require.NoError(t, err)
		require.True(t, applied, "matching conditions must apply the update")
		require.Equal(t, "owner-1", readFence(base, namespace))
		var version string
		require.NoError(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&version))
		require.Equal(t, "v2", version)

		applied, err = session.Query("UPDATE "+base+" SET fence=? WHERE namespace=? IF fence=?", "owner-2", namespace, "owner-1").
			WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
		require.NoError(t, err)
		require.True(t, applied)
		require.Equal(t, "owner-2", readFence(base, namespace))
		require.NoError(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&version))
		require.Equal(t, "v2", version)
		lateID := gocql.UUID(uuid.New())
		for _, source := range []struct {
			name string
			add  func(*gocql.Batch)
		}{
			{"insert", func(b *gocql.Batch) {
				b.Query("INSERT INTO "+base+" (namespace,created_at,uid,version) VALUES (?,?,?,?) IF NOT EXISTS", namespace, created, lateID, "late")
			}},
			{"update", func(b *gocql.Batch) {
				b.Query("UPDATE "+base+" SET version=? WHERE namespace=? AND created_at=? AND uid=? IF version=?", "late", namespace, created, id, "v2")
			}},
			{"retire", func(b *gocql.Batch) {
				b.Query("DELETE FROM "+base+" WHERE namespace=? AND created_at=? AND uid=? IF version=?", namespace, created, id, "v2")
			}},
		} {
			t.Run(source.name, func(t *testing.T) {
				applied, err := batchCAS(func(b *gocql.Batch) {
					guard(b, "owner-1", "owner-1")
					source.add(b)
				})
				require.NoError(t, err)
				require.False(t, applied, "stale owner must not change authority")
				require.Equal(t, "owner-2", readFence(base, namespace))
				require.NoError(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
					WithContext(ctx).Consistency(gocql.Serial).Scan(&version))
				require.Equal(t, "v2", version)
				require.ErrorIs(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, lateID).
					WithContext(ctx).Consistency(gocql.Serial).Scan(&version), gocql.ErrNotFound)
			})
		}
		require.NoError(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&version))
		require.Equal(t, "v2", version)
		require.ErrorIs(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, lateID).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&version), gocql.ErrNotFound)

		applied, err = batchCAS(func(b *gocql.Batch) {
			guard(b, "incorrectly-advanced", "owner-2")
			b.Query("UPDATE "+base+" SET version=? WHERE namespace=? AND created_at=? AND uid=? IF version=?", "late", namespace, created, id, "wrong")
		})
		require.NoError(t, err)
		require.False(t, applied, "source precondition must also abort the guard update")
		require.Equal(t, "owner-2", readFence(base, namespace))
		require.NoError(t, session.Query("SELECT version FROM "+base+" WHERE namespace=? AND created_at=? AND uid=?", namespace, created, id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&version))
		require.Equal(t, "v2", version)
		t.Log("same-partition static/clustered batch accepted; stale owner insert/update/retire and failed source precondition were fenced")
	})
}
