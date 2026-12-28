// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package diagnostic_test

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/admission/diagnostic"
	"github.com/stretchr/testify/require"
)

func TestSourceRegionSharedFixtures(t *testing.T) {
	raw, err := os.ReadFile("../../../../tests/fixtures/admission-regions-golden.json")
	require.NoError(t, err)
	var fixture struct {
		Cases []struct {
			Name             string             `json:"name"`
			File             string             `json:"file"`
			Region           *diagnostic.Region `json:"region"`
			ExpectedRegion   map[string]any     `json:"expectedRegion"`
			ExpectedLocation string             `json:"expectedLocation"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &fixture))
	require.NotEmpty(t, fixture.Cases)
	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			d := diagnostic.Diagnostic{File: tc.File, Region: tc.Region}
			projection, err := json.Marshal(d.RegionFields())
			require.NoError(t, err)
			expected, err := json.Marshal(tc.ExpectedRegion)
			require.NoError(t, err)
			require.JSONEq(t, string(expected), string(projection))
			require.Equal(t, tc.ExpectedLocation, d.Location())
		})
	}
}

func TestRegionCopiesAndLegacyBytes(t *testing.T) {
	d := diagnostic.Diagnostic{Reason: "NOTICE", Message: "safe", Level: diagnostic.LevelNotice, File: "products/a.md", Field: "spec.title"}
	encoded, err := json.Marshal(d)
	require.NoError(t, err)
	require.Equal(t, `{"Reason":"NOTICE","Message":"safe","Level":"NOTICE","File":"products/a.md","Field":"spec.title"}`, string(encoded), "old persisted finding bytes and digests must stay unchanged")
	d.Region = &diagnostic.Region{StartLine: 3, StartColumn: 2, EndColumn: 5}
	copied := diagnostic.CloneAll([]diagnostic.Diagnostic{d})
	d.Region.StartLine = 99
	require.EqualValues(t, 3, copied[0].Region.StartLine)
	copied[0].Region.StartColumn = 7
	require.EqualValues(t, 2, d.Region.StartColumn)
}
