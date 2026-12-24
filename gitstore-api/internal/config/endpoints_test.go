// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNamedEndpointPorts(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	cfg, err := Load()
	require.NoError(t, err)
	admin := reflect.ValueOf(cfg.Api).FieldByName("AdminPort")
	public := reflect.ValueOf(cfg.Api).FieldByName("StorefrontPort")
	require.True(t, admin.IsValid(), "missing named Admin port")
	require.True(t, public.IsValid(), "missing named Storefront port")
	require.EqualValues(t, 4000, admin.Int())
	require.EqualValues(t, 4001, public.Int())
}

func TestEndpointByteSizesResolveIntoRuntimeLimits(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	path := filepath.Join(t.TempDir(), "limits.toml")
	require.NoError(t, os.WriteFile(path, []byte(`
[api.admin.limits]
body_size = "2MiB"
document_size = "96KiB"
[api.storefront.limits]
body_size = 32768
document_size = "3GiB"
`), 0o600))

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "2MiB", cfg.Api.Admin.Limits.BodySize)
	require.Equal(t, "96KiB", cfg.Api.Admin.Limits.DocumentSize)
	require.Equal(t, "32768", cfg.Api.Storefront.Limits.BodySize)
	require.Equal(t, "3GiB", cfg.Api.Storefront.Limits.DocumentSize)
	require.EqualValues(t, 2<<20, cfg.Api.Admin.Limits.BodyBytes)
	require.EqualValues(t, 96<<10, cfg.Api.Admin.Limits.DocumentBytes)
	require.EqualValues(t, 32768, cfg.Api.Storefront.Limits.BodyBytes)
	require.EqualValues(t, 3<<30, cfg.Api.Storefront.Limits.DocumentBytes)

	defaults := DefaultEndpoint("admin")
	require.Equal(t, "1MiB", defaults.Limits.BodySize)
	require.Equal(t, "64KiB", defaults.Limits.DocumentSize)
	require.EqualValues(t, 1<<20, defaults.Limits.BodyBytes)
	require.EqualValues(t, 64<<10, defaults.Limits.DocumentBytes)

	t.Setenv("GITSTORE_API__ADMIN__LIMITS__BODY_SIZE", "3MiB")
	t.Setenv("GITSTORE_API__ADMIN__LIMITS__DOCUMENT_SIZE", "128KiB")
	t.Setenv("GITSTORE_API__STOREFRONT__LIMITS__BODY_SIZE", "64KiB")
	t.Setenv("GITSTORE_API__STOREFRONT__LIMITS__DOCUMENT_SIZE", "32KiB")
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.EqualValues(t, 3<<20, cfg.Api.Admin.Limits.BodyBytes)
	require.EqualValues(t, 128<<10, cfg.Api.Admin.Limits.DocumentBytes)
	require.EqualValues(t, 64<<10, cfg.Api.Storefront.Limits.BodyBytes)
	require.EqualValues(t, 32<<10, cfg.Api.Storefront.Limits.DocumentBytes)
}

func TestEndpointByteSizesKeepBareIntegerCompatibilityAndCanonicalErrors(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__ADMIN__LIMITS__BODY_SIZE", "65536")
	t.Setenv("GITSTORE_API__ADMIN__LIMITS__DOCUMENT_SIZE", "16384")
	cfg, err := Load()
	require.NoError(t, err)
	require.EqualValues(t, 65536, cfg.Api.Admin.Limits.BodyBytes)
	require.EqualValues(t, 16384, cfg.Api.Admin.Limits.DocumentBytes)

	t.Setenv("GITSTORE_API__ADMIN__LIMITS__BODY_SIZE", "64KB")
	_, err = Load()
	require.ErrorContains(t, err, "api.admin.limits.body_size")
}

func TestRemovedEndpointLimitKeysAreRejected(t *testing.T) {
	t.Run("config file", func(t *testing.T) {
		defer clearEnv(t)()
		setRequiredAuth(t)
		path := filepath.Join(t.TempDir(), "legacy.toml")
		require.NoError(t, os.WriteFile(path, []byte(`
[api.admin.limits]
body_bytes = "2MiB"
`), 0o600))

		_, err := LoadFrom(path)
		require.ErrorContains(t, err, `configuration key "api.admin.limits.body_bytes" has been removed`)
		require.ErrorContains(t, err, `api.admin.limits.body_size`)
	})

	t.Run("environment", func(t *testing.T) {
		defer clearEnv(t)()
		setRequiredAuth(t)
		t.Setenv("GITSTORE_API__STOREFRONT__LIMITS__DOCUMENT_BYTES", "16384")

		_, err := Load()
		require.ErrorContains(t, err, `environment variable "GITSTORE_API__STOREFRONT__LIMITS__DOCUMENT_BYTES" has been removed`)
		require.ErrorContains(t, err, "GITSTORE_API__STOREFRONT__LIMITS__DOCUMENT_SIZE")
	})
}

func TestEndpointPortCollisionsFailClosed(t *testing.T) {
	for _, port := range []string{"0", "4000", "9000", "6000"} {
		t.Run(port, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			t.Setenv("GITSTORE_API__ROLES", "admin,storefront,smart-http,catalog")
			t.Setenv("GITSTORE_API__STOREFRONT_PORT", port)
			_, err := Load()
			require.Error(t, err, "must reject zero or occupied named port")
		})
	}
}

func TestEndpointPoliciesDecodeEnvironmentAndRejectUnboundedSettings(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__ADMIN_PORT", "4400")
	t.Setenv("GITSTORE_API__STOREFRONT_PORT", "4401")
	t.Setenv("GITSTORE_API__ADMIN__CORS__ALLOWED_ORIGINS", "http://localhost:4401")
	t.Setenv("GITSTORE_API__STOREFRONT__LIMITS__IN_FLIGHT", "7")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 4400, cfg.Api.AdminPort)
	require.Equal(t, 4401, cfg.Api.StorefrontPort)
	require.Equal(t, []string{"http://localhost:4401"}, cfg.Api.Admin.CORS.AllowedOrigins)
	require.Equal(t, 7, cfg.Api.Storefront.Limits.InFlight)
	t.Setenv("GITSTORE_API__ADMIN__LIMITS__DEPTH", "0")
	_, err = Load()
	require.Error(t, err)
}
