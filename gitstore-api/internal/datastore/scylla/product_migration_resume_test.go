// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProductMigrationResumeMatchesExistingStaticUUID(t *testing.T) {
	match := migrationAddColumn.FindStringSubmatch("ALTER TABLE products_by_namespace_shard ADD repair_owner_operation uuid static")
	require.NotNil(t, match)
	require.Equal(t, "products_by_namespace_shard", match[1])
	require.Equal(t, "repair_owner_operation", match[2])

	for _, tc := range []struct {
		name, columnType, kind string
		compatible             bool
	}{
		{"exact static UUID", "uuid", "static", true},
		{"regular UUID", "uuid", "regular", false},
		{"static timeuuid", "timeuuid", "static", false},
		{"static text", "text", "static", false},
		{"partition key UUID", "uuid", "partition_key", false},
		{"clustering UUID", "uuid", "clustering", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.compatible, migrationAddColumnMatchesSchema(match, tc.columnType, tc.kind))
		})
	}
}

func TestMigrationResumeAddColumnMatcherPreservesRegularShape(t *testing.T) {
	match := migrationAddColumn.FindStringSubmatch("aLtEr TABLE products_by_key ADD namespace_uid UUID")
	require.NotNil(t, match)
	require.True(t, migrationAddColumnMatchesSchema(match, "uuid", "regular"))
	require.False(t, migrationAddColumnMatchesSchema(match, "uuid", "static"))
	require.False(t, migrationAddColumnMatchesSchema(match, "text", "regular"))

	staticMatch := migrationAddColumn.FindStringSubmatch("ALTER TABLE products_by_namespace_shard ADD repair_owner_operation UUID sTaTiC")
	require.NotNil(t, staticMatch)
	require.True(t, migrationAddColumnMatchesSchema(staticMatch, "uuid", "static"))

	for _, statement := range []string{
		"ALTER TABLE products_by_namespace_shard ADD repair_owner_operation uuid static extra",
		"ALTER TABLE products_by_namespace_shard ADD repair_owner_operation uuid, another uuid",
		"ALTER TABLE other_keyspace.products_by_namespace_shard ADD repair_owner_operation uuid static",
		"ALTER TABLE products_by_namespace_shard DROP repair_owner_operation",
	} {
		require.Nil(t, migrationAddColumn.FindStringSubmatch(statement), statement)
	}
}
