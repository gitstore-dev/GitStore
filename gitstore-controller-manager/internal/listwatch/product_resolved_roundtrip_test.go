// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// The Product reconciler skips a status write only when its patch equals the
// cached payload byte for byte, so the cache must keep the resolved category
// path the reconciler writes.
func TestProductNodeKeepsResolvedCategoryPath(t *testing.T) {
	var node productNodeJSON
	require.NoError(t, json.Unmarshal([]byte(`{
		"metadata": {"name": "p", "namespace": "ns", "resourceVersion": "3"},
		"status": {"resolved": {"category": {"name": "laptops", "uid": "u1", "path": ["hardware", "laptops"]}}}
	}`), &node))
	require.JSONEq(t, `{"category":{"name":"laptops","uid":"u1","path":["hardware","laptops"]}}`,
		string(node.toProduct().Status.Resolved))
	require.Contains(t, productFields, "name uid path")
}
