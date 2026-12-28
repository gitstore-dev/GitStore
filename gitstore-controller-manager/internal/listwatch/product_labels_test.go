// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package listwatch

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Collection selector evaluation consumes Product labels from the typed
// Product list/watch stream, so both the query and the decoded Product must
// carry them alongside the identity, version and deletion facts.
func TestProductObservationCarriesLabelsAndLifecycleFacts(t *testing.T) {
	require.Contains(t, productFields, "labels")

	var node productNodeJSON
	require.NoError(t, json.Unmarshal([]byte(`{
		"metadata": {"uid": "u1", "name": "p", "namespace": "ns", "resourceVersion": "3", "generation": 2,
			"finalizers": ["gitstore.dev/foreground-deletion"], "deletionTimestamp": "2026-01-02T03:04:05Z",
			"labels": {"team": "catalog", "tier": "core"}}
	}`), &node))
	p := node.toProduct()
	require.Equal(t, map[string]string{"team": "catalog", "tier": "core"}, p.Labels)
	require.Equal(t, "u1", p.UID)
	require.Equal(t, "3", p.ResourceVersion)
	require.EqualValues(t, 2, p.Generation)
	require.NotNil(t, p.DeletionTimestamp)
	require.Equal(t, []string{"gitstore.dev/foreground-deletion"}, p.Finalizers)

	var unlabeled productNodeJSON
	require.NoError(t, json.Unmarshal([]byte(`{"metadata": {"name": "p", "namespace": "ns", "labels": null}}`), &unlabeled))
	require.Empty(t, unlabeled.toProduct().Labels)
}
