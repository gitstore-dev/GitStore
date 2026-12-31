// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package auth

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProviderConfigName(t *testing.T) {
	for method, want := range map[string]string{
		"serviceaccount-jwt":       "serviceaccount",
		"serviceaccount-assertion": "serviceaccount",
		"oidc":                     "oidc",
		"simple":                   "simple",
	} {
		require.Equal(t, want, ProviderConfigName(method), method)
	}
}
