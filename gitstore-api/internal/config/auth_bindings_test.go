// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthProviderBindingsAndPrecedence(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)

	path := filepath.Join(t.TempDir(), "auth.toml")
	require.NoError(t, os.WriteFile(path, []byte(`
[api.authentication.provider]
chain = ["oidc", "anonymous"]
[api.authentication.oidc]
issuer_uri = "https://issuer.example"
audience = "resource"
clock_skew = "3m"
[api.authorization]
provider = "opa"
[api.userdir]
provider = "kratos"
[api.userdir.kratos]
admin_uri = "http://kratos:4434"
webhook_uri = "http://127.0.0.1:8085"
[[api.userdir.kratos.mappings]]
provider = "oidc"
issuer = "https://issuer.example"
mode = "username"
[api.authorization.opa]
max_staleness = "3s"
[api.authentication.serviceaccount]
issuer = "file-service-account"
`), 0o600))

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, []string{"oidc", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "opa", cfg.Api.Auth.AuthZ.Provider)
	require.Equal(t, "kratos", cfg.Api.Auth.UserDir.Provider)
	require.True(t, cfg.Api.Auth.OPA.WritesEnabled)
	require.Equal(t, "https://issuer.example", cfg.Api.Auth.OIDC.IssuerURI)
	require.Equal(t, "resource", cfg.Api.Auth.OIDC.Audience)
	require.Equal(t, 3*time.Minute, cfg.Api.Auth.OIDC.ClockSkew)
	require.Equal(t, "file-service-account", cfg.Api.Auth.ServiceAccount.Issuer)
	require.Equal(t, "http://kratos:4434", cfg.Api.Auth.Kratos.AdminURI)
	require.Equal(t, 3*time.Second, cfg.Api.Auth.OPA.MaxStaleness)

	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "simple,anonymous")
	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "simple")
	t.Setenv("GITSTORE_API__USERDIR__PROVIDER", "simple")
	t.Setenv("GITSTORE_API__AUTHENTICATION__OIDC__ISSUER_URI", "https://env-issuer.example")
	t.Setenv("GITSTORE_API__AUTHENTICATION__OIDC__AUDIENCE", "env-resource")
	t.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__ISSUER", "env-service-account")
	t.Setenv("GITSTORE_API__AUTHORIZATION__SIMPLE__POLICY_FILE", "env-policy.yaml")
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, []string{"simple", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "simple", cfg.Api.Auth.AuthZ.Provider)
	require.Equal(t, "simple", cfg.Api.Auth.UserDir.Provider)
	require.False(t, cfg.Api.Auth.OPA.WritesEnabled)
	require.Equal(t, "https://env-issuer.example", cfg.Api.Auth.OIDC.IssuerURI)
	require.Equal(t, "env-resource", cfg.Api.Auth.OIDC.Audience)
	require.Equal(t, "env-service-account", cfg.Api.Auth.ServiceAccount.Issuer)
	require.Equal(t, "env-policy.yaml", cfg.Api.Auth.RBACLocal.PolicyFile)
}

func TestAuthProviderEnvironmentOverridesDefaults(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "oidc,anonymous")
	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "opa")
	t.Setenv("GITSTORE_API__USERDIR__PROVIDER", "kratos")
	t.Setenv("GITSTORE_API__AUTHENTICATION__OIDC__ISSUER_URI", "https://issuer.example")
	t.Setenv("GITSTORE_API__AUTHENTICATION__OIDC__AUDIENCE", "resource")
	t.Setenv("GITSTORE_API__USERDIR__KRATOS__ADMIN_URI", "http://kratos:4434")
	t.Setenv("GITSTORE_API__USERDIR__KRATOS__WEBHOOK_URI", "http://127.0.0.1:8085")

	cfg, err := LoadFrom(kratosMappingConfig(t))
	require.NoError(t, err)
	require.Equal(t, []string{"oidc", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "opa", cfg.Api.Auth.AuthZ.Provider)
	require.Equal(t, "kratos", cfg.Api.Auth.UserDir.Provider)
	require.True(t, cfg.Api.Auth.OPA.WritesEnabled)
	require.Equal(t, "https://issuer.example", cfg.Api.Auth.OIDC.IssuerURI)
	require.Equal(t, "resource", cfg.Api.Auth.OIDC.Audience)
	require.Equal(t, "http://kratos:4434", cfg.Api.Auth.Kratos.AdminURI)
}

func TestDeprecatedAuthProviderPathsAreRejected(t *testing.T) {
	for _, test := range []struct {
		name string
		toml string
		path string
	}{
		{
			name: "OIDC resource server client ID",
			toml: "[api.authentication.oidc]\nclient_id = \"legacy-client\"\n",
			path: "api.authentication.oidc.client_id",
		},
		{
			name: "authentication selector",
			toml: "[api.auth.authn]\nchain = [\"oidc\"]\n",
			path: "api.auth.authn.chain",
		},
		{
			name: "nested static-users provider setting",
			toml: "[api.auth.static_users.jwt]\nsecret = \"legacy-secret\"\n",
			path: "api.auth.static_users.jwt.secret",
		},
		{
			name: "nested OPA provider setting",
			toml: "[api.auth.opa]\nmax_staleness = \"1s\"\n",
			path: "api.auth.opa.max_staleness",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			path := filepath.Join(t.TempDir(), "legacy.toml")
			require.NoError(t, os.WriteFile(path, []byte(test.toml), 0o600))

			_, err := LoadFrom(path)
			require.ErrorContains(t, err, `configuration key "`+test.path+`" has been removed`)
		})
	}
}

func TestDeprecatedAuthProviderEnvironmentVariablesAreRejected(t *testing.T) {
	for _, test := range []struct {
		name  string
		env   string
		value string
	}{
		{name: "authentication selector", env: "GITSTORE_API__AUTH__AUTHN__CHAIN"},
		{name: "OIDC resource server client ID", env: "GITSTORE_API__AUTHENTICATION__OIDC__CLIENT_ID", value: "legacy-client"},
		{name: "nested static-users provider setting", env: "GITSTORE_API__AUTH__STATIC_USERS__JWT__SECRET", value: "legacy-secret"},
		{name: "nested OPA provider setting", env: "GITSTORE_API__AUTH__OPA__MAX_STALENESS", value: "1s"},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			t.Setenv(test.env, test.value)
			path := filepath.Join(t.TempDir(), "current.toml")
			require.NoError(t, os.WriteFile(path, nil, 0o600))

			_, err := LoadFrom(path)
			require.ErrorContains(t, err, `environment variable "`+test.env+`" has been removed`)
			if test.value != "" {
				require.NotContains(t, err.Error(), test.value)
			}
		})
	}
}

func TestShippedConfigExampleLoadsCanonicalProviderSettings(t *testing.T) {
	defer clearEnv(t)()
	t.Setenv("GITSTORE_GRPC_AUTH__HMAC_SECRET", "ci-test-grpc-hmac-secret")

	sample, err := os.ReadFile(filepath.Join("..", "..", "config.toml.example"))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, sample, 0o600))
	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, []string{"simple", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Empty(t, cfg.Api.Auth.ServiceAccount.SigningKey)
	require.Equal(t, "/etc/gitstore/users.yaml", cfg.Api.Auth.StaticUsers.UsersFile)
	require.Equal(t, "replace-with-strong-random-secret-at-least-32-chars", cfg.Api.Auth.StaticUsers.JWT.Secret)
	require.Equal(t, "gitstore", cfg.Api.Auth.ServiceAccount.Issuer)
	require.Equal(t, "/etc/gitstore/policy.yaml", cfg.Api.Auth.RBACLocal.PolicyFile)
	require.Equal(t, "none", cfg.Api.Notification.Provider)
	require.Equal(t, "noreply@gitstore.local", cfg.Api.Notification.Development.Sender)
}
