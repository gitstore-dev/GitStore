// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package kratos

import (
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestGroupContractV1KratosNames(t *testing.T) {
	groups, err := ordinaryGroups([]string{"readers", "Readers", "readers", "system:staff", "System:staff"})
	require.NoError(t, err)
	require.Equal(t, []string{"system:group:readers", "system:group:Readers", "system:group:System:staff"}, groups)
	for _, input := range [][]string{{""}, {" leading"}, {"trailing "}, {"bad\nname"}, {strings.Repeat("x", 257)}, make([]string, 129)} {
		_, err := ordinaryGroups(input)
		require.ErrorIs(t, err, auth.ErrDirectoryUnavailable)
	}
}

func TestGroupContractV1CustomerUsesConfiguredGroups(t *testing.T) {
	provider := &Provider{config: config.KratosUserDirConfig{CustomerGroups: []string{"buyers"}}}
	record := identity{ID: "uid", SchemaID: string(auth.ProfileCustomer), State: "active"}
	record.Traits.Username = "alice"
	record.MetadataAdmin.Groups = []string{"staff-only", "system:staff"}
	profile, err := provider.profile(record)
	require.NoError(t, err)
	require.Equal(t, []string{"system:group:buyers", "system:customers"}, profile.Groups)
}
