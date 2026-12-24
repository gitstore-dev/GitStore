// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Collection watch events derive from the primary name-keyed table, so the
// journal needs no projection table, repair path or extra schema.
func TestCollectionCatalogCDCUsesPrimaryTable(t *testing.T) {
	source, ok := catalogCDCSources["Collection"]
	require.True(t, ok)
	require.Equal(t, "collections_by_namespace", source.table)
	require.NotNil(t, source.payload)
	require.False(t, source.clusterScoped)
}
