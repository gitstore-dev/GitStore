// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/stretchr/testify/require"
)

func TestCurrentUserUsesOnlyAuthenticatedTrustedIdentity(t *testing.T) {
	tests := []struct {
		name      string
		principal *auth.Principal
		wantError bool
	}{
		{
			name:      "missing",
			wantError: true,
		},
		{
			name:      "anonymous",
			principal: &auth.Principal{Subject: "anon", AuthMethod: "none"},
			wantError: true,
		},
		{
			name:      "invalid",
			principal: &auth.Principal{Subject: "alice\ninvalid", AuthMethod: "static-users"},
			wantError: true,
		},
		{
			name:      "expired",
			principal: &auth.Principal{Subject: "alice", AuthMethod: "static-users", ExpiresAt: time.Now().Add(-time.Second)},
			wantError: true,
		},
		{
			name:      "trusted",
			principal: &auth.Principal{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:group:readers"}},
		},
	}

	root := &Resolver{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.principal != nil {
				ctx = auth.ContextWithPrincipal(ctx, tt.principal)
			}
			current, err := root.Query().Me(ctx)
			if tt.wantError {
				require.Nil(t, current)
				require.ErrorContains(t, err, "authentication required")
				return
			}
			require.NoError(t, err)
			require.Equal(t, "authentication.gitstore.dev/v1beta1", current.APIVersion)
			require.Equal(t, "CurrentUser", current.Kind)
			require.Equal(t, tt.principal.Subject, current.Subject)
			require.Nil(t, current.Metadata)
			require.Nil(t, current.SelfAccessReviews)
		})
	}
}
