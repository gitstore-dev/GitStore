// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNamespaceListProjectionPagination(t *testing.T) {
	store, raw, _ := newRestartableNamespaceProjectionStore(t)
	now := time.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	times := []time.Time{month.Add(-time.Hour), month.Add(time.Hour), month.Add(2 * time.Hour), month.Add(3 * time.Hour)}
	items := make([]*datastore.Namespace, len(times))
	for i, created := range times {
		items[i] = &datastore.Namespace{
			UID: uuid.NewString(), Name: fmt.Sprintf("namespace-list-%d-%s", i, uuid.NewString()[:8]),
			ResourceVersion: "1", CreationTimestamp: created,
		}
		require.NoError(t, store.CreateNamespace(t.Context(), items[i]))
	}
	insert := func(bucket string, created time.Time, uid string) {
		t.Helper()
		id, err := gocql.ParseUUID(uid)
		require.NoError(t, err)
		require.NoError(t, raw.Query("INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?)", bucket, created, id).Exec())
	}
	currentBucket := month.Format("2006-01")
	previousBucket := month.AddDate(0, -1, 0).Format("2006-01")
	insert(currentBucket, month.Add(5*time.Hour), items[0].UID)
	insert(currentBucket, month.Add(4*time.Hour), uuid.NewString())
	insert(previousBucket, times[1], items[1].UID)
	staged := gocql.TimeUUID()
	stagedTime := month.Add(6 * time.Hour)
	require.NoError(t, raw.Query("INSERT INTO namespaces_by_uid (uid,creation_timestamp,watch_committed) VALUES (?,?,?)", staged, stagedTime, false).Exec())
	insert(currentBucket, stagedTime, staged.String())

	cursor := func(ns *datastore.Namespace) string {
		return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("keyset|%s|%s", ns.CreationTimestamp.Format(time.RFC3339Nano), ns.UID)))
	}
	check := func(page datastore.PageParams, want []*datastore.Namespace, next, previous bool) {
		t.Helper()
		got, err := store.ListNamespaces(t.Context(), page)
		require.NoError(t, err)
		require.Len(t, got.Items, len(want))
		for i := range want {
			require.Equal(t, want[i].UID, got.Items[i].UID)
		}
		require.Equal(t, next, got.HasNext)
		require.Equal(t, previous, got.HasPrevious)
	}
	check(datastore.PageParams{First: 2}, []*datastore.Namespace{items[3], items[2]}, true, false)
	check(datastore.PageParams{First: 2, After: cursor(items[2])}, []*datastore.Namespace{items[1], items[0]}, false, true)
	check(datastore.PageParams{Last: 2}, []*datastore.Namespace{items[1], items[0]}, false, true)
	check(datastore.PageParams{Last: 2, Before: cursor(items[0])}, []*datastore.Namespace{items[2], items[1]}, true, true)

	dangling := gocql.TimeUUID()
	for start := 0; start < 1027; start += 100 {
		batch := raw.NewBatch(gocql.UnloggedBatch)
		for i := start; i < min(start+100, 1027); i++ {
			batch.Query("INSERT INTO namespaces_by_bucket (bucket,creation_timestamp,uid) VALUES (?,?,?)",
				currentBucket, month.Add(8*time.Hour+time.Duration(i)*time.Millisecond), dangling)
		}
		require.NoError(t, raw.ExecuteBatch(batch))
	}
	_, err := store.ListNamespaces(t.Context(), datastore.PageParams{First: 1})
	require.ErrorContains(t, err, "invalid-row scan allowance")
}
