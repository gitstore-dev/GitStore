// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package auth

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGroupContractV1EnrichmentReplacesDirectoryOwnedGroups(t *testing.T) {
	tests := []struct {
		name      string
		provider  string
		principal *Principal
		profile   *UserProfile
		want      []string
	}{
		{
			name:     "staff replaces spoofed directory groups",
			provider: "oidc-jwt",
			principal: &Principal{Subject: "alice", AuthMethod: "oidc-jwt",
				Groups: []string{"system:group:old", "system:customers", "custom", "system:unauthenticated"}},
			profile: &UserProfile{Username: "alice", Kind: ProfileStaff, Active: true, Lifecycle: ActorActive,
				Groups: []string{"system:group:New", "system:customers", "system:unauthenticated"}},
			want: []string{"custom", "system:authenticated", "system:group:New", "system:staff"},
		},
		{
			name:      "customer uses trusted profile",
			provider:  "oidc-jwt",
			principal: &Principal{Subject: "alice", AuthMethod: "oidc-jwt"},
			profile: &UserProfile{Username: "alice", Kind: ProfileCustomer, Active: true, Lifecycle: ActorActive,
				Groups: []string{"system:group:buyers"}},
			want: []string{"system:authenticated", "system:group:buyers", "system:customers"},
		},
		{
			name:     "workload without directory loses marker",
			provider: "serviceaccount-jwt",
			principal: &Principal{Subject: "system:serviceaccount:worker", AuthMethod: "serviceaccount-jwt",
				ServiceAccountUID: "uid"},
			want: []string{"system:authenticated"},
		},
		{
			name:     "workload linked by UID restores marker",
			provider: "serviceaccount-jwt",
			principal: &Principal{Subject: "system:serviceaccount:worker", AuthMethod: "serviceaccount-jwt",
				ServiceAccountUID: "uid"},
			profile: &UserProfile{Username: "worker", Kind: ProfileServiceAccount, ServiceAccountUID: "uid",
				Groups: []string{"system:group:deployers"}},
			want: []string{"system:authenticated", "system:group:deployers", "system:serviceaccounts"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			normalized, ok := normalizeAuthenticatedPrincipal(tt.provider, tt.principal)
			require.True(t, ok)
			var directory UserDirProvider
			if tt.profile != nil {
				directory = leaseContractDirectory{&contractDirectory{profile: tt.profile}}
			}
			effective, err := EnrichPrincipal(t.Context(), directory, normalized)
			require.NoError(t, err)
			require.Equal(t, tt.want, effective.Groups)
		})
	}
}
