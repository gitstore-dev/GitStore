// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// requireProductVariantRetainedCASAdmission proves a captured authority CAS
// rechecks the retained-copy admission control before it publishes.
func requireProductVariantRetainedCASAdmission(t *testing.T, store datastore.Datastore, session *gocql.Session, publish func() (bool, error)) {
	t.Helper()
	root := gocql.UUID(uuid.NewSHA1(uuid.NameSpaceOID, []byte("gitstore/translation/target-maintenance")))
	created := time.Now().UTC().Truncate(time.Millisecond)
	control := map[string]any{
		"Version": 1, "Keyspace": scylla.ProductVariantKeyspaceForTest(store),
		"Generation": uuid.NewString(), "Coverage": uuid.NewString(), "Epoch": uuid.NewString(),
		"Phase": "COPYING", "QuiescedAt": created, "DrainedAt": created, "DrainDigest": strings.Repeat("a", 64),
	}
	for _, table := range []string{"product_variants_by_namespace", "product_variants_by_key"} {
		var id, version gocql.UUID
		require.NoError(t, session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
			control["Keyspace"], table).Scan(&id))
		require.NoError(t, session.Query(`SELECT version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name=?`,
			control["Keyspace"], table).Scan(&version))
		prefix := "Source"
		if table == "product_variants_by_key" {
			prefix = "Target"
		}
		control[prefix+"ID"], control[prefix+"Version"] = id.String(), version.String()
	}
	write := func() {
		raw, err := json.Marshal(control)
		require.NoError(t, err)
		require.NoError(t, session.Query(`UPDATE translation_target_maintenance_cursors_by_namespace SET cursor=?
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, string(raw), root).Exec())
	}
	t.Cleanup(func() {
		require.NoError(t, session.Query(`DELETE FROM translation_target_maintenance_cursors_by_namespace
			WHERE scope='ProductVariantRetainedCopy' AND namespace_uid=?`, root).Exec())
	})
	for _, phase := range []string{"COPYING", "FUTURE"} {
		control["Phase"] = phase
		write()
		applied, err := publish()
		expected := datastore.ErrProjectionNotReady
		if phase == "FUTURE" {
			expected = datastore.ErrRepairRequired
		}
		require.ErrorIs(t, err, expected, "a captured authority CAS must recheck retained admission")
		require.False(t, applied)
	}
	control["Phase"], control["QuiescedAt"], control["DrainedAt"], control["DrainDigest"] =
		"QUIESCING", time.Time{}, time.Time{}, ""
	write()
}
