// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package main

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/controller-manager/internal/categorytaxonomy"
	"github.com/gitstore-dev/gitstore/controller-manager/internal/status"
	"github.com/stretchr/testify/require"
)

func TestCategoryRelatedVersionTracksPathOnly(t *testing.T) {
	category := categorytaxonomy.CategoryTaxonomy{
		UID: "category-uid",
		Status: status.ResourceStatus{
			Resolved: json.RawMessage(`{"path":["root","child"],"productCount":1}`),
		},
	}
	samePath := category
	samePath.Status.Resolved = json.RawMessage(`{"path":["root","child"],"productCount":2}`)
	movedPath := category
	movedPath.Status.Resolved = json.RawMessage(`{"path":["new-root","child"],"productCount":1}`)

	require.Equal(t, categoryRelatedVersion(category), categoryRelatedVersion(samePath))
	require.NotEqual(t, categoryRelatedVersion(category), categoryRelatedVersion(movedPath))
}
