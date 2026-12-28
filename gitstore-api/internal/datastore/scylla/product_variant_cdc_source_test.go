// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProductVariantCatalogCDCUsesKeyAuthority(t *testing.T) {
	source, ok := catalogCDCSources["ProductVariant"]
	require.True(t, ok)
	require.Equal(t, "product_variants_by_key", source.table)
	require.NotNil(t, source.payload)
	require.False(t, source.clusterScoped)
}
