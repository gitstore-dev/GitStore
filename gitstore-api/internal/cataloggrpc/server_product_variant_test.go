// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/stretchr/testify/require"
)

func TestPreserveVariantClaimHashKeepsOnlyTheControllerOwnedSelection(t *testing.T) {
	status := func(resolved *catalog.ResolvedProductVariantDefinition) []byte {
		raw, err := json.Marshal(catalog.ProductVariantStatus{ObservedGeneration: 2, Resolved: resolved})
		require.NoError(t, err)
		return raw
	}
	hash := func(raw []byte) string {
		var decoded catalog.ProductVariantStatus
		require.NoError(t, json.Unmarshal(raw, &decoded))
		if decoded.Resolved == nil {
			return ""
		}
		return decoded.Resolved.SelectedOptionsHash
	}
	previous := status(&catalog.ResolvedProductVariantDefinition{SelectedOptionsHash: "old-claim"})

	require.Equal(t, "old-claim", hash(preserveVariantClaimHash(previous, status(&catalog.ResolvedProductVariantDefinition{}))),
		"an authored update must not drop the claim identity")
	require.Equal(t, "old-claim", hash(preserveVariantClaimHash(previous, status(nil))),
		"an admission status without a resolved block still carries it")
	require.Equal(t, "new-claim", hash(preserveVariantClaimHash(previous,
		status(&catalog.ResolvedProductVariantDefinition{SelectedOptionsHash: "new-claim"}))))
	admitted := status(&catalog.ResolvedProductVariantDefinition{})
	require.JSONEq(t, string(admitted), string(preserveVariantClaimHash(nil, admitted)), "nothing to preserve on a first admission")
	require.JSONEq(t, string(admitted), string(preserveVariantClaimHash([]byte(`not json`), admitted)))
}
