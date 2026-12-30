// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

// clearEnv unsets every GITSTORE_ env var touched by this file
// and returns a restore function, so a developer's shell or a
// prior test's os.Setenv call never leaks into the next test.
func clearEnv(t *testing.T) func() {
	t.Helper()
	keys := []string{
		// Current schema.
		"GITSTORE_API__ROLES",
		"GITSTORE_API__GRAPHQL_LAYOUT",
		"GITSTORE_API__ADMIN_PORT",
		"GITSTORE_API__STOREFRONT_PORT",
		"GITSTORE_API__GIT_PORT",
		"GITSTORE_API__GRPC_PORT",
		"GITSTORE_API__TRANSLATION__DESCRIPTOR_DIGEST",
		"GITSTORE_API__PROFILING__URI",
		"GITSTORE_API__PROFILING__TOKEN",
		"GITSTORE_API__RATE_LIMIT__PER_SECOND",
		"GITSTORE_API__RATE_LIMIT__BURST",
		"GITSTORE_API__RATE_LIMIT_PER_SECOND",
		"GITSTORE_API__RATE_LIMIT_BURST",
		"GITSTORE_API__GIT_SERVICE__URI",
		"GITSTORE_GIT__GRPC__URI",
		"GITSTORE_GIT__REPO__MAX_FILE_SIZE",
		"GITSTORE_GIT__REPO__MAX_PACK_SIZE_BYTES",
		"GITSTORE_DATASTORE__BACKEND",
		"GITSTORE_DATASTORE__SCYLLA__HOSTS",
		"GITSTORE_API__DATASTORE__SCYLLA__ADDRESS_TRANSLATIONS",
		"GITSTORE_FEATURES__NAMESPACE_REPOSITORY_FENCE",
		"GITSTORE_LOG__LEVEL",
		"GITSTORE_LOG__FORMAT",
		"GITSTORE_GRPC_AUTH__HMAC_SECRET",
		"GITSTORE_PUSH_LIMITS__MAX_PACK_SIZE",
		"GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE",
		"GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE",
		"GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET",
		"GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__TTL",
		"GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__ISSUER",
		"GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE",
		"GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN",
		"GITSTORE_API__AUTHORIZATION__PROVIDER",
		"GITSTORE_API__USERDIR__PROVIDER",
		"GITSTORE_API__AUTH__AUTHN__CHAIN",
		"GITSTORE_API__AUTH__AUTHZ__PROVIDER",
		"GITSTORE_API__AUTH__USERDIR__PROVIDER",
		"GITSTORE_API__AUTHORIZATION__OPA__WRITES_ENABLED",
		"GITSTORE_API__AUTHORIZATION__OPA__INITIAL_ADMIN_SUBJECT",
		"GITSTORE_API__AUTHORIZATION__OPA__MAX_STALENESS",
		"GITSTORE_API__AUTHORIZATION__OPA__VALIDATION_TIMEOUT",
		"GITSTORE_API__AUTHORIZATION__OPA__REBUILD_WORKERS",
		"GITSTORE_API__AUTHORIZATION__OPA__DIRTY_QUEUE_CAPACITY",
		"GITSTORE_API__AUTHORIZATION__OPA__SNAPSHOT_RETRIES",
		"GITSTORE_API__AUTHORIZATION__OPA__SNAPSHOT_MEMORY_SIZE",
		"GITSTORE_API__AUTHORIZATION__OPA__REBUILD_MEMORY_SIZE",
		"GITSTORE_API__AUTHORIZATION__OPA__EVIDENCE_DIRECTORY",
		"GITSTORE_API__NOTIFICATION__PROVIDER",
		"GITSTORE_API__NOTIFICATION__API_KEY",
		"GITSTORE_API__NOTIFICATION__SIMPLE__API_KEY",
		"GITSTORE_API__NOTIFICATION__SIMPLE__SMTP_URI",
		"GITSTORE_API__NOTIFICATION__SIMPLE__SENDER",
		"GITSTORE_API__NOTIFICATION__TIMEOUT",
		"GITSTORE_API__NOTIFICATION__MAX_CONCURRENT",
		"GITSTORE_API__NOTIFICATION__MAX_BODY_SIZE",
		"GITSTORE_API__NOTIFICATION__DEVELOPMENT__SMTP_URI",
		"GITSTORE_API__NOTIFICATION__DEVELOPMENT__SENDER",
		"GITSTORE_API__USERDIR__KRATOS__ADMIN_URI",
		"GITSTORE_API__USERDIR__KRATOS__WEBHOOK_URI",
		"GITSTORE_API__USERDIR__KRATOS__ADMIN_TOKEN",
		"GITSTORE_API__USERDIR__KRATOS__TIMEOUT",
		"GITSTORE_API__USERDIR__KRATOS__MAX_CONCURRENT",
		"GITSTORE_API__USERDIR__KRATOS__MAX_RESPONSE_SIZE",
		"GITSTORE_API__USERDIR__KRATOS__CACHE_ENTRIES",
		"GITSTORE_API__USERDIR__KRATOS__CACHE_TTL",
		"GITSTORE_API__USERDIR__KRATOS__MAPPINGS",
		"GITSTORE_API__USERDIR__KRATOS__CUSTOMER_GROUPS",
		"GITSTORE_API__AUTHORIZATION__SIMPLE__POLICY_FILE",
		"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__ISSUER",
		"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__AUDIENCE",
		"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__ASSERTION_AUDIENCE",
		"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY",
		"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__DEFAULT_TTL",
		"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__MAX_TTL",
		"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__CLOCK_SKEW",
		"GITSTORE_API__AUTHENTICATION__OIDC__ISSUER_URI",
		"GITSTORE_API__AUTHENTICATION__OIDC__CLIENT_ID",
		"GITSTORE_API__AUTHENTICATION__OIDC__AUDIENCE",
		"GITSTORE_API__AUTHENTICATION__OIDC__CLOCK_SKEW",
		"GITSTORE_API__AUTHENTICATION__OIDC__USERNAME_CLAIM",
		"GITSTORE_API__ADMIN__LIMITS__BODY_SIZE",
		"GITSTORE_API__ADMIN__LIMITS__DOCUMENT_SIZE",
		"GITSTORE_API__STOREFRONT__LIMITS__BODY_SIZE",
		"GITSTORE_API__STOREFRONT__LIMITS__DOCUMENT_SIZE",
		"GITSTORE_API__ADMIN__LIMITS__BODY_BYTES",
		"GITSTORE_API__ADMIN__LIMITS__DOCUMENT_BYTES",
		"GITSTORE_API__STOREFRONT__LIMITS__BODY_BYTES",
		"GITSTORE_API__STOREFRONT__LIMITS__DOCUMENT_BYTES",
		"GITSTORE_API__DATASTORE__BACKEND",
		"GITSTORE_API__DATASTORE__PROVIDER",
		"GITSTORE_API__DATASTORE__SCYLLA__HOSTS",
		"GITSTORE_API__DATASTORE__SCYLLA__AUTO_MIGRATE",
		"GITSTORE_API__DATASTORE__SCYLLA__KEYSPACE",
		"GITSTORE_API__DATASTORE__SCYLLA__USERNAME",
		"GITSTORE_API__DATASTORE__SCYLLA__PASSWORD",
		"GITSTORE_API__DATASTORE__SCYLLA__TLS",
		"GITSTORE_API__DATASTORE__SCYLLA__DISABLE_SHARD_AWARE_PORT",
		"GITSTORE_API__WATCH__JOURNAL__RETENTION",
		"GITSTORE_API__WATCH__JOURNAL__BOOKMARK_INTERVAL",
		"GITSTORE_API__WATCH__JOURNAL__CDC__CONFIDENCE_WINDOW",
		"GITSTORE_API__WATCH__JOURNAL__READ__BATCH_SIZE",
		"GITSTORE_API__WATCH__JOURNAL__READ__MAX_REPLAY_EVENTS",
		"GITSTORE_API__WATCH__JOURNAL__SUBSCRIBER__BUFFER",
		"GITSTORE_API__WATCH__JOURNAL__SUBSCRIBER__BACKPRESSURE",
		"GITSTORE_API__WATCH__JOURNAL__POLL__MIN",
		"GITSTORE_API__WATCH__JOURNAL__POLL__MAX",
		"GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__LEASE_TTL",
		"GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__LEASE_RENEW_INTERVAL",
		"GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__MAX_LAG",
	}
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(strings.ToUpper(name), "GITSTORE_API__AUTH__") {
			keys = append(keys, name)
		}
	}
	saved := make(map[string]string, len(keys))
	for _, k := range keys {
		saved[k] = os.Getenv(k)
		os.Unsetenv(k)
	}
	return func() {
		for k, v := range saved {
			if v == "" {
				os.Unsetenv(k)
			} else {
				os.Setenv(k, v)
			}
		}
	}
}

func TestLoadApprovedTopLevelProviderPathsFromTOML(t *testing.T) {
	defer clearEnv(t)()
	path := filepath.Join(t.TempDir(), "gitstore.toml")
	content := `[grpc_auth]
hmac_secret = "top-level-provider-path-hmac"
[api.authentication.provider]
chain = ["anonymous"]
[api.authorization]
provider = "simple"
[api.userdir]
provider = "simple"
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, []string{"anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "simple", cfg.Api.Auth.AuthZ.Provider)
	require.Equal(t, "simple", cfg.Api.Auth.UserDir.Provider)
	require.Empty(t, cfg.Api.Auth.StaticUsers.JWT.Secret)
}

func TestLoadApprovedTopLevelProviderPathsFromEnvironment(t *testing.T) {
	defer clearEnv(t)()
	t.Setenv("GITSTORE_GRPC_AUTH__HMAC_SECRET", "top-level-provider-path-hmac")
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "anonymous")
	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "simple")
	t.Setenv("GITSTORE_API__USERDIR__PROVIDER", "simple")

	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, []string{"anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "simple", cfg.Api.Auth.AuthZ.Provider)
	require.Equal(t, "simple", cfg.Api.Auth.UserDir.Provider)
	require.Empty(t, cfg.Api.Auth.StaticUsers.JWT.Secret)
}

func TestLoadRejectsOldAuthSelectorPaths(t *testing.T) {
	t.Run("TOML", func(t *testing.T) {
		defer clearEnv(t)()
		path := filepath.Join(t.TempDir(), "gitstore.toml")
		content := `[api.auth.authn]
chain = ["oidc"]
`
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

		_, err := LoadFrom(path)
		require.ErrorContains(t, err, `configuration key "api.auth.authn.chain" has been removed`)
	})

	t.Run("environment", func(t *testing.T) {
		defer clearEnv(t)()
		setRequiredAuth(t)
		t.Setenv("GITSTORE_API__AUTH__AUTHN__CHAIN", "oidc")

		path := filepath.Join(t.TempDir(), "gitstore.toml")
		require.NoError(t, os.WriteFile(path, nil, 0o600))
		_, err := LoadFrom(path)
		require.ErrorContains(t, err, `environment variable "GITSTORE_API__AUTH__AUTHN__CHAIN" has been removed`)
	})
}

func TestTranslationRolloutConfiguration(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.Empty(t, cfg.Api.Translation.DescriptorDigest)

	path := filepath.Join(t.TempDir(), "translation.toml")
	require.NoError(t, os.WriteFile(path, []byte("[api.translation]\ndescriptor_digest = \"file-descriptor\"\n"), 0o600))
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "file-descriptor", cfg.Api.Translation.DescriptorDigest)

	t.Setenv("GITSTORE_API__TRANSLATION__DESCRIPTOR_DIGEST", "environment-descriptor")
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "environment-descriptor", cfg.Api.Translation.DescriptorDigest)
}

func TestDynamicRBACProviderConfiguration(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "simple", cfg.Api.Auth.AuthZ.Provider)
	require.Equal(t, []string{"simple", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "simple", cfg.Api.Auth.UserDir.Provider)
	require.False(t, cfg.Api.Auth.OPA.WritesEnabled)

	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__WRITES_ENABLED", "true")
	_, err = Load()
	require.ErrorContains(t, err, "api.authorization.opa.writes_enabled requires the opa authz provider")

	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "simple")
	_, err = Load()
	require.ErrorContains(t, err, "api.authorization.opa.writes_enabled requires the opa authz provider")

	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "opa")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, "opa", cfg.Api.Auth.AuthZ.Provider)
	require.Equal(t, []string{"simple", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "simple", cfg.Api.Auth.UserDir.Provider)
	require.True(t, cfg.Api.Auth.OPA.WritesEnabled)
	require.Equal(t, int64(512<<20), cfg.Api.Auth.OPA.SnapshotMemoryBytes)
	require.Equal(t, int64(64<<20), cfg.Api.Auth.OPA.RebuildMemoryBytes)
}

func TestDynamicRBACWritesDefaultsAndPrecedence(t *testing.T) {
	for _, test := range []struct {
		name        string
		files       []string
		environment map[string]string
		provider    string
		enabled     bool
	}{
		{name: "static default", provider: "simple"},
		{name: "OPA environment default", environment: map[string]string{
			"GITSTORE_API__AUTHORIZATION__PROVIDER": "opa",
		}, provider: "opa", enabled: true},
		{name: "OPA file default", files: []string{"[api.authorization]\nprovider = \"opa\"\n"}, provider: "opa", enabled: true},
		{name: "explicit file opt-out", files: []string{"[api.authorization]\nprovider = \"opa\"\n[api.authorization.opa]\nwrites_enabled = false\n"}, provider: "opa"},
		{name: "overlay enables", files: []string{
			"[api.authorization]\nprovider = \"opa\"\n[api.authorization.opa]\nwrites_enabled = false\n",
			"[api.authorization.opa]\nwrites_enabled = true\n",
		}, provider: "opa", enabled: true},
		{name: "overlay opts out", files: []string{
			"[api.authorization]\nprovider = \"opa\"\n[api.authorization.opa]\nwrites_enabled = true\n",
			"[api.authorization.opa]\nwrites_enabled = false\n",
		}, provider: "opa"},
		{name: "overlay selects static provider", files: []string{
			"[api.authorization]\nprovider = \"opa\"\n",
			"[api.authorization]\nprovider = \"simple\"\n",
		}, provider: "simple"},
		{name: "environment overrides file opt-out", files: []string{
			"[api.authorization]\nprovider = \"opa\"\n[api.authorization.opa]\nwrites_enabled = false\n",
		}, environment: map[string]string{"GITSTORE_API__AUTHORIZATION__OPA__WRITES_ENABLED": "true"}, provider: "opa", enabled: true},
		{name: "environment opts out", files: []string{
			"[api.authorization]\nprovider = \"opa\"\n[api.authorization.opa]\nwrites_enabled = true\n",
		}, environment: map[string]string{"GITSTORE_API__AUTHORIZATION__OPA__WRITES_ENABLED": "false"}, provider: "opa"},
		{name: "environment selects static provider", files: []string{
			"[api.authorization]\nprovider = \"opa\"\n",
		}, environment: map[string]string{"GITSTORE_API__AUTHORIZATION__PROVIDER": "simple"}, provider: "simple"},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			for key, value := range test.environment {
				t.Setenv(key, value)
			}
			var paths []string
			for index, content := range test.files {
				path := filepath.Join(t.TempDir(), fmt.Sprintf("config-%d.toml", index))
				require.NoError(t, os.WriteFile(path, []byte(content), 0600))
				paths = append(paths, path)
			}
			var cfg *Config
			var err error
			if len(paths) == 0 {
				cfg, err = Load()
			} else {
				cfg, err = LoadFromFiles(paths)
			}
			require.NoError(t, err)
			require.Equal(t, test.provider, cfg.Api.Auth.AuthZ.Provider)
			require.Equal(t, test.enabled, cfg.Api.Auth.OPA.WritesEnabled)
			require.Empty(t, cfg.Api.Auth.OPA.InitialAdminSubject, "enabling functionality must not choose an administrator")
		})
	}
}

func TestDynamicRBACBoundedOverrides(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__MAX_STALENESS", "3s")
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__VALIDATION_TIMEOUT", "10s")
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__REBUILD_WORKERS", "2")
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__DIRTY_QUEUE_CAPACITY", "128")
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__SNAPSHOT_RETRIES", "2")
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__SNAPSHOT_MEMORY_SIZE", "128MiB")
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__REBUILD_MEMORY_SIZE", "32MiB")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 3*time.Second, cfg.Api.Auth.OPA.MaxStaleness)
	require.Equal(t, 10*time.Second, cfg.Api.Auth.OPA.ValidationTimeout)
	require.Equal(t, 2, cfg.Api.Auth.OPA.RebuildWorkers)
	require.Equal(t, 128, cfg.Api.Auth.OPA.DirtyQueueCapacity)
	require.Equal(t, 2, cfg.Api.Auth.OPA.SnapshotRetries)
	require.Equal(t, int64(128<<20), cfg.Api.Auth.OPA.SnapshotMemoryBytes)
	require.Equal(t, int64(32<<20), cfg.Api.Auth.OPA.RebuildMemoryBytes)
	require.False(t, cfg.Api.Auth.OPA.WritesEnabled)
}

func TestRBACPrivateEvidenceConfigurationIsExplicit(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	cfg, err := Load()
	require.NoError(t, err)
	require.Empty(t, cfg.Api.Auth.OPA.EvidenceDirectory)
	directory := t.TempDir()
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__EVIDENCE_DIRECTORY", directory)
	_, err = Load()
	require.ErrorContains(t, err, "evidence_directory requires the opa")
	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "opa")
	cfg, err = Load()
	require.NoError(t, err)
	require.Equal(t, directory, cfg.Api.Auth.OPA.EvidenceDirectory)
	for _, invalid := range []string{"relative", directory + "/../alias"} {
		t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__EVIDENCE_DIRECTORY", invalid)
		_, err = Load()
		require.ErrorContains(t, err, "clean absolute private directory")
	}
}

func TestOPAConfigurationFileUsesProviderNamespaceAndEntryCount(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[api.authorization.opa]\ndirty_queue_capacity = 7\nmax_staleness = \"2s\"\n"), 0600))
	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, 7, cfg.Api.Auth.OPA.DirtyQueueCapacity)
	require.Equal(t, 2*time.Second, cfg.Api.Auth.OPA.MaxStaleness)
	require.Equal(t, []string{"simple", "anonymous"}, cfg.Api.Auth.AuthN.Chain)
	require.Equal(t, "simple", cfg.Api.Auth.UserDir.Provider)
}

func TestDynamicRBACInitialAdministratorRequiresAnExternalUserAndOPA(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__INITIAL_ADMIN_SUBJECT", "initial-admin-subject")
	_, err := Load()
	require.ErrorContains(t, err, "initial_admin_subject requires the opa")
	t.Setenv("GITSTORE_API__AUTHORIZATION__PROVIDER", "opa")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "initial-admin-subject", cfg.Api.Auth.OPA.InitialAdminSubject)
	for _, invalid := range []string{"system:api", "system:serviceaccount:controller", "anon", "invalid\nsubject"} {
		t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__INITIAL_ADMIN_SUBJECT", invalid)
		_, err := Load()
		require.ErrorContains(t, err, "non-reserved authenticated User subject")
	}
}

func TestDynamicRBACRejectsInvalidLimits(t *testing.T) {
	for _, test := range []struct {
		key, value string
	}{
		{"MAX_STALENESS", "0s"},
		{"MAX_STALENESS", "6s"},
		{"VALIDATION_TIMEOUT", "0s"},
		{"VALIDATION_TIMEOUT", "31s"},
		{"REBUILD_WORKERS", "0"},
		{"REBUILD_WORKERS", "5"},
		{"DIRTY_QUEUE_CAPACITY", "0"},
		{"DIRTY_QUEUE_CAPACITY", "1025"},
		{"DIRTY_QUEUE_CAPACITY", "1MiB"},
		{"SNAPSHOT_RETRIES", "0"},
		{"SNAPSHOT_RETRIES", "4"},
		{"SNAPSHOT_MEMORY_SIZE", "0B"},
		{"SNAPSHOT_MEMORY_SIZE", "513MiB"},
		{"SNAPSHOT_MEMORY_SIZE", "512MB"},
		{"REBUILD_MEMORY_SIZE", "0B"},
		{"REBUILD_MEMORY_SIZE", "65MiB"},
	} {
		t.Run(test.key+"/"+test.value, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__"+test.key, test.value)
			_, err := Load()
			require.ErrorContains(t, err, "api.authorization.opa.")
		})
	}
	t.Run("scratch exceeds aggregate budget", func(t *testing.T) {
		defer clearEnv(t)()
		setRequiredAuth(t)
		t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__SNAPSHOT_MEMORY_SIZE", "32MiB")
		t.Setenv("GITSTORE_API__AUTHORIZATION__OPA__REBUILD_MEMORY_SIZE", "64MiB")
		_, err := Load()
		require.ErrorContains(t, err, "api.authorization.opa.rebuild_memory_size")
	})
}

func TestProfilingConfigurationRequiresLoopbackAndToken(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__PROFILING__URI", "http://127.0.0.1:6060")
	_, err := Load()
	require.ErrorContains(t, err, "api.profiling.token")
	t.Setenv("GITSTORE_API__PROFILING__TOKEN", "profiling-test-token-at-least-32-bytes")
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, "http://127.0.0.1:6060", cfg.Api.Profiling.URI)
	t.Setenv("GITSTORE_API__PROFILING__URI", "http://0.0.0.0:6060")
	_, err = Load()
	require.ErrorContains(t, err, "api.profiling.uri")
	require.NotContains(t, err.Error(), cfg.Api.Profiling.Token)
}

func TestNotificationConfigurationRequiresBoundedProviderAndRedactsKey(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__NOTIFICATION__PROVIDER", "simple")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SMTP_URI", "smtp://mailslurper:1025/")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SENDER", "noreply@example.test")
	_, err := Load()
	require.ErrorContains(t, err, "api.notification.simple.api_key")
	const key = "notification-test-key-at-least-32-characters"
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__API_KEY", key)
	cfg, err := Load()
	require.NoError(t, err)
	require.Equal(t, 2*time.Second, cfg.Api.Notification.Timeout)
	encoder := zapcore.NewMapObjectEncoder()
	require.NoError(t, cfg.MarshalLogObject(encoder))
	require.Equal(t, "<redacted>", encoder.Fields["api.notification.simple.api_key"])
	t.Setenv("GITSTORE_API__NOTIFICATION__MAX_CONCURRENT", "129")
	_, err = Load()
	require.ErrorContains(t, err, "api.notification")
	require.NotContains(t, err.Error(), key)
	t.Setenv("GITSTORE_API__NOTIFICATION__MAX_CONCURRENT", "16")
	t.Setenv("GITSTORE_API__NOTIFICATION__PROVIDER", "production")
	_, err = Load()
	require.ErrorContains(t, err, "api.notification.provider must be none or simple")
	t.Setenv("GITSTORE_API__NOTIFICATION__PROVIDER", "development")
	_, err = Load()
	require.ErrorContains(t, err, "api.notification.provider must be none or simple")
}

// setRequiredAuth sets the required auth env vars including the gRPC HMAC secret.
func setRequiredAuth(t *testing.T) {
	t.Helper()
	os.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE", "config/users.yaml")
	os.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "supersecretkey-minimum-32-chars!!")
	os.Setenv("GITSTORE_GRPC_AUTH__HMAC_SECRET", "ci-test-grpc-hmac-secret")
}

func TestNotificationBodySizeRequiresBoundedIECUnits(t *testing.T) {
	for _, test := range []struct {
		name  string
		raw   string
		bytes int64
	}{
		{"bytes", `"65536B"`, 64 << 10},
		{"binary kilobytes", `"64KiB"`, 64 << 10},
		{"maximum", `"1MiB"`, 1 << 20},
		{"raw integer", `65536`, 0},
		{"bare string", `"65536"`, 0},
		{"decimal units", `"64KB"`, 0},
		{"zero", `"0B"`, 0},
		{"over maximum", `"1048577B"`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(
				"[api.notification]\nmax_body_size = "+test.raw+"\n",
			), 0600))
			cfg, err := LoadFrom(path)
			if test.bytes == 0 {
				require.ErrorContains(t, err, "api.notification.max_body_size")
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.bytes, cfg.Api.Notification.MaxBodyBytes)
		})
	}
	t.Run("environment override", func(t *testing.T) {
		defer clearEnv(t)()
		setRequiredAuth(t)
		t.Setenv("GITSTORE_API__NOTIFICATION__MAX_BODY_SIZE", "128KiB")
		cfg, err := Load()
		require.NoError(t, err)
		require.Equal(t, int64(128<<10), cfg.Api.Notification.MaxBodyBytes)
	})
}

func TestKratosUserDirConfiguration(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__USERDIR__PROVIDER", "kratos")
	t.Setenv("GITSTORE_API__USERDIR__KRATOS__ADMIN_URI", "http://kratos:4434")
	t.Setenv("GITSTORE_API__USERDIR__KRATOS__ADMIN_TOKEN", "private-directory-token")
	t.Setenv("GITSTORE_API__USERDIR__KRATOS__WEBHOOK_URI", "http://127.0.0.1:8085")
	cfg, err := LoadFrom(kratosMappingConfig(t))
	require.NoError(t, err)
	require.Equal(t, "http://kratos:4434", cfg.Api.Auth.Kratos.AdminURI)
	require.Equal(t, "private-directory-token", cfg.Api.Auth.Kratos.AdminToken)
	require.Equal(t, "http://127.0.0.1:8085", cfg.Api.Auth.Kratos.WebhookURI)
	require.Equal(t, 2*time.Second, cfg.Api.Auth.Kratos.Timeout)
	require.Equal(t, 5*time.Minute, cfg.Api.Auth.Kratos.CacheTTL)
	require.Positive(t, cfg.Api.Auth.Kratos.CacheEntries)
	require.Positive(t, cfg.Api.Auth.Kratos.MaxConcurrent)
	require.Equal(t, "kratos", cfg.Api.Auth.UserDir.Provider)
	require.Contains(t, cfg.Api.Auth.AuthN.Chain, "simple")
	t.Setenv("GITSTORE_API__USERDIR__KRATOS__ADMIN_TOKEN", "")
	_, err = LoadFrom(kratosMappingConfig(t))
	require.NoError(t, err, "a private self-hosted endpoint does not require an invented Admin gateway")
}

func kratosMappingConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`
[[api.userdir.kratos.mappings]]
provider = "simple"
issuer = "gitstore/static-users"
mode = "username"
`), 0600))
	return path
}

func TestKratosProviderSettingsLoadFromAuthTable(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(`
[api.userdir]
provider = "kratos"
[api.userdir.kratos]
admin_uri = "http://kratos:4434"
webhook_uri = "http://0.0.0.0:8085"
timeout = "1s"
[[api.userdir.kratos.mappings]]
provider = "simple"
issuer = "gitstore/static-users"
mode = "username"
`), 0600))
	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "kratos", cfg.Api.Auth.UserDir.Provider)
	require.Equal(t, "http://kratos:4434", cfg.Api.Auth.Kratos.AdminURI)
	require.Equal(t, time.Second, cfg.Api.Auth.Kratos.Timeout)
	require.Equal(t, "http://0.0.0.0:8085", cfg.Api.Auth.Kratos.WebhookURI)
	require.Equal(t, "username", cfg.Api.Auth.Kratos.Mappings[0].Mode)
}

func TestKratosUserDirRejectsUnsafeOrUnboundedConfiguration(t *testing.T) {
	for _, test := range []struct {
		name  string
		key   string
		value string
	}{
		{"missing endpoint", "ADMIN_URI", ""},
		{"endpoint credentials", "ADMIN_URI", "http://secret@kratos:4434"},
		{"endpoint query", "ADMIN_URI", "http://kratos:4434?token=secret"},
		{"unsupported scheme", "ADMIN_URI", "file:///tmp/kratos"},
		{"invalid token header", "ADMIN_TOKEN", "secret\r\nInjected: value"},
		{"public webhook listener", "WEBHOOK_URI", "http://8.8.8.8:8085"},
		{"webhook listener credentials", "WEBHOOK_URI", "http://secret@127.0.0.1:8085"},
		{"webhook listener path", "WEBHOOK_URI", "http://127.0.0.1:8085/public"},
		{"webhook listener without port", "WEBHOOK_URI", "http://127.0.0.1"},
		{"long timeout", "TIMEOUT", "3s"},
		{"no timeout", "TIMEOUT", "0s"},
		{"long cache lease", "CACHE_TTL", "6m"},
		{"no cache bound", "CACHE_ENTRIES", "0"},
		{"no concurrency bound", "MAX_CONCURRENT", "0"},
		{"oversized response bound", "MAX_RESPONSE_SIZE", "4194305B"},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			t.Setenv("GITSTORE_API__USERDIR__PROVIDER", "kratos")
			t.Setenv("GITSTORE_API__USERDIR__KRATOS__ADMIN_URI", "http://kratos:4434")
			t.Setenv("GITSTORE_API__USERDIR__KRATOS__ADMIN_TOKEN", "private-directory-token")
			t.Setenv("GITSTORE_API__USERDIR__KRATOS__"+test.key, test.value)
			_, err := LoadFrom(kratosMappingConfig(t))
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private-directory-token")
			require.NotContains(t, err.Error(), "secret@")
		})
	}
}

func TestKratosResponseSizeRequiresBoundedIECUnits(t *testing.T) {
	for _, test := range []struct {
		name  string
		raw   string
		bytes int64
	}{
		{"bytes", `"1048576B"`, 1 << 20},
		{"binary kilobytes", `"512KiB"`, 512 << 10},
		{"maximum", `"4MiB"`, 4 << 20},
		{"raw integer", `1048576`, 0},
		{"bare string", `"1048576"`, 0},
		{"decimal units", `"1MB"`, 0},
		{"zero", `"0B"`, 0},
		{"over maximum", `"4194305B"`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(
				"[api.userdir.kratos]\nmax_response_size = "+test.raw+"\n",
			), 0600))
			cfg, err := LoadFrom(path)
			if test.bytes == 0 {
				require.ErrorContains(t, err, "api.userdir.kratos.max_response_size")
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.bytes, cfg.Api.Auth.Kratos.MaxResponseBytes)
		})
	}
	t.Run("environment override", func(t *testing.T) {
		defer clearEnv(t)()
		setRequiredAuth(t)
		t.Setenv("GITSTORE_API__USERDIR__KRATOS__MAX_RESPONSE_SIZE", "2MiB")
		cfg, err := LoadFrom(kratosMappingConfig(t))
		require.NoError(t, err)
		require.Equal(t, int64(2<<20), cfg.Api.Auth.Kratos.MaxResponseBytes)
	})
}

func TestKratosConfigurationLogsRedactDirectoryToken(t *testing.T) {
	cfg := &Config{}
	cfg.Api.Auth.UserDir.Provider = "kratos"
	cfg.Api.Auth.Kratos.AdminToken = "private-directory-token"
	encoder := zapcore.NewMapObjectEncoder()
	require.NoError(t, cfg.MarshalLogObject(encoder))
	require.NotContains(t, encoder.Fields, "private-directory-token")
	require.Contains(t, encoder.Fields, "api.userdir.kratos.admin_token")
	require.NotEqual(t, "private-directory-token", encoder.Fields["api.userdir.kratos.admin_token"])
}

func TestKratosSubjectMappingsRequireProviderAndIssuerQualification(t *testing.T) {
	valid := SubjectMapping{Provider: "oidc", Issuer: "https://issuer.example", Mode: "uid"}
	for _, test := range []struct {
		name     string
		mappings []SubjectMapping
	}{
		{"missing mappings", nil},
		{"missing provider", []SubjectMapping{{Issuer: valid.Issuer, Mode: "uid"}}},
		{"missing issuer", []SubjectMapping{{Provider: valid.Provider, Mode: "uid"}}},
		{"unsupported mapping", []SubjectMapping{{Provider: valid.Provider, Issuer: valid.Issuer, Mode: "email"}}},
		{"duplicate qualification", []SubjectMapping{valid, valid}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := KratosUserDirConfig{
				AdminURI: "http://kratos:4434", AdminToken: "private-directory-token",
				Timeout: 2 * time.Second, CacheTTL: 5 * time.Minute,
				CacheEntries: 128, MaxConcurrent: 16, MaxResponseBytes: 1 << 20,
				Mappings: test.mappings,
			}
			require.Error(t, cfg.Validate())
		})
	}
}

// T005: layered loading tests

func TestLoad_DefaultsAppliedWhenNoSourceSet(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "simple", cfg.Api.Auth.UserDir.Provider)

	assert.Equal(t, 4000, cfg.Api.AdminPort)
	assert.Equal(t, 9000, cfg.Api.GitPort)
	assert.Equal(t, 6000, cfg.Api.GrpcPort)
	assert.Equal(t, float64(500), cfg.Api.RateLimit.PerSecond)
	assert.Equal(t, 1000, cfg.Api.RateLimit.Burst)
	assert.Equal(t, "dns:///localhost:50051", cfg.Api.GitService.Uri)
	assert.Equal(t, "info", cfg.Log.Level)
	assert.Equal(t, "json", cfg.Log.Format)

	assert.Equal(t, 24*time.Hour, cfg.Api.Auth.StaticUsers.JWT.TTL)
	assert.Equal(t, "gitstore", cfg.Api.Auth.StaticUsers.JWT.Issuer)
	assert.Equal(t, 60*time.Second, cfg.Api.Auth.StaticUsers.JWT.RefreshGrace)

	assert.Equal(t, "gitstore", cfg.Api.Auth.ServiceAccount.Issuer)
	assert.Equal(t, "gitstore-api", cfg.Api.Auth.ServiceAccount.Audience)
	assert.Equal(t, "gitstore-api/serviceaccount-token", cfg.Api.Auth.ServiceAccount.AssertionAudience)
	assert.Equal(t, "", cfg.Api.Auth.ServiceAccount.SigningKey)
	assert.Equal(t, 10*time.Minute, cfg.Api.Auth.ServiceAccount.DefaultTTL)
	assert.Equal(t, time.Hour, cfg.Api.Auth.ServiceAccount.MaxTTL)
	assert.Equal(t, 2*time.Minute, cfg.Api.Auth.ServiceAccount.ClockSkew)

	assert.Equal(t, "simple", cfg.Api.Datastore.Provider)

	// Durable watch journal: always on, bounded by the following defaults.
	assert.Equal(t, 168*time.Hour, cfg.Api.Watch.Journal.Retention)
	assert.Equal(t, 30*time.Second, cfg.Api.Watch.Journal.BookmarkInterval)
	assert.Equal(t, 500*time.Millisecond, cfg.Api.Watch.Journal.CDC.ConfidenceWindow)
	assert.Equal(t, 256, cfg.Api.Watch.Journal.Read.BatchSize)
	assert.Equal(t, 100000, cfg.Api.Watch.Journal.Read.MaxReplayEvents)
	assert.Equal(t, 64, cfg.Api.Watch.Journal.Subscriber.Buffer)
	assert.Equal(t, 30*time.Second, cfg.Api.Watch.Journal.Subscriber.Backpressure)
	assert.Equal(t, 100*time.Millisecond, cfg.Api.Watch.Journal.Poll.Min)
	assert.Equal(t, 2*time.Second, cfg.Api.Watch.Journal.Poll.Max)
	assert.Equal(t, 30*time.Second, cfg.Api.Watch.Journal.Materializer.LeaseTTL)
	assert.Equal(t, 10*time.Second, cfg.Api.Watch.Journal.Materializer.LeaseRenewInterval)
	assert.Equal(t, 60*time.Second, cfg.Api.Watch.Journal.Materializer.MaxLag)

	assert.Equal(t, "512MiB", cfg.PushLimits.MaxPackSize)
	assert.Equal(t, "100MiB", cfg.PushLimits.MaxFileSize)
	assert.Equal(t, int64(512*1024*1024), cfg.PushLimits.MaxPackSizeBytes)
	assert.Equal(t, int64(100*1024*1024), cfg.PushLimits.MaxFileSizeBytes)
}

func TestLoadScyllaAddressTranslations(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	path := filepath.Join(t.TempDir(), "gitstore.toml")
	require.NoError(t, os.WriteFile(path, []byte(`[api.datastore.scylla]
address_translations = ["10.0.0.1=127.0.0.1:19042"]
`), 0600))
	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.1=127.0.0.1:19042"}, cfg.Api.Datastore.Scylla.AddressTranslations)

	t.Setenv("GITSTORE_API__DATASTORE__SCYLLA__ADDRESS_TRANSLATIONS", "10.0.0.1=127.0.0.1:29042,10.0.0.2=[::1]:39042")
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, []string{"10.0.0.1=127.0.0.1:29042", "10.0.0.2=[::1]:39042"}, cfg.Api.Datastore.Scylla.AddressTranslations)
}

func TestLoad_WatchJournalEnvOverrides(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__CDC__CONFIDENCE_WINDOW", "750ms")
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__READ__BATCH_SIZE", "128")
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__SUBSCRIBER__BUFFER", "32")
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__SUBSCRIBER__BACKPRESSURE", "1500ms")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 750*time.Millisecond, cfg.Api.Watch.Journal.CDC.ConfidenceWindow)
	assert.Equal(t, 128, cfg.Api.Watch.Journal.Read.BatchSize)
	assert.Equal(t, 32, cfg.Api.Watch.Journal.Subscriber.Buffer)
	assert.Equal(t, 1500*time.Millisecond, cfg.Api.Watch.Journal.Subscriber.Backpressure)
}

func TestLoad_RejectsJournalRetentionAboveFixedCDCRetention(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__RETENTION", "337h")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "api.watch.journal.retention")
	assert.Contains(t, err.Error(), "limits journal retention")
}

func TestLoad_RejectsMaterializerMaxLagAtFixedCDCRetention(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__MAX_LAG", "337h")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "materializer.max_lag must be less than the fixed CDC retention")
	assert.Contains(t, err.Error(), JournalCDCRetention.String())
}

func TestLoad_RejectsCDCConfidenceWindowAtMaterializerMaxLag(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	// Default materializer.max_lag is 60s; set confidence_window equal to it.
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__CDC__CONFIDENCE_WINDOW", "60s")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cdc.confidence_window must be less than materializer.max_lag")
}

func TestLoad_AcceptsCDCConfidenceWindowBelowMaterializerMaxLag(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__CDC__CONFIDENCE_WINDOW", "59999ms")

	_, err := Load()
	require.NoError(t, err)
}

func TestLoad_RejectsReadBatchSizeAboveFixedBucketSize(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__READ__BATCH_SIZE", "4097")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read.batch_size must not exceed 4096")
}

func TestLoad_RejectsPollMinAbovePollMax(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__POLL__MIN", "3s")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "poll.min must not exceed poll.max")
}

func TestLoad_RejectsPollMaxAtJournalRetention(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	// Default poll.max is 2s; set retention equal to it.
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__RETENTION", "2s")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "poll.max must be less than retention")
}

func TestLoad_AcceptsPollMaxBelowJournalRetention(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__RETENTION", "3s")

	_, err := Load()
	require.NoError(t, err)
}

func TestLoad_RejectsMaterializerLeaseRenewIntervalAtLeaseTTL(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	// Default materializer.lease_ttl is 30s; set renew interval equal to it.
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__MATERIALIZER__LEASE_RENEW_INTERVAL", "30s")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "materializer.lease_renew_interval must be less than materializer.lease_ttl")
}

func TestLoad_RejectsOversizedSubscriberBuffer(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__SUBSCRIBER__BUFFER", "257")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Watch.Journal.Subscriber.Buffer")
	assert.Contains(t, err.Error(), "constraint \"max\" violated")
}

func TestLoad_RejectsOversizedReadMaxReplayEvents(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__WATCH__JOURNAL__READ__MAX_REPLAY_EVENTS", "100001")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Watch.Journal.Read.MaxReplayEvents")
	assert.Contains(t, err.Error(), "constraint \"max\" violated")
}

func TestLoad_EnvVarOverridesDefault(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__ADMIN_PORT", "8888")
	os.Setenv("GITSTORE_API__RATE_LIMIT__PER_SECOND", "5")
	os.Setenv("GITSTORE_API__RATE_LIMIT__BURST", "15")
	os.Setenv("GITSTORE_LOG__LEVEL", "debug")
	os.Setenv("GITSTORE_LOG__FORMAT", "text")
	os.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE", "30s")

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 8888, cfg.Api.AdminPort)
	assert.Equal(t, float64(5), cfg.Api.RateLimit.PerSecond)
	assert.Equal(t, 15, cfg.Api.RateLimit.Burst)
	assert.Equal(t, "debug", cfg.Log.Level)
	assert.Equal(t, "text", cfg.Log.Format)
	assert.Equal(t, 30*time.Second, cfg.Api.Auth.StaticUsers.JWT.RefreshGrace)
}

func TestLoad_ConfigFileValueAppliedWhenNoEnvVar(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	dir := t.TempDir()
	content := `[log]
level = "warn"
format = "text"

[api]
admin_port = 7777

[api.authentication.simple.jwt]
refresh_grace = "45s"
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0600))

	// Load() must discover config.toml from working directory.
	orig, _ := os.Getwd()
	require.NoError(t, os.Chdir(dir))
	defer os.Chdir(orig)

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 7777, cfg.Api.AdminPort)
	assert.Equal(t, "warn", cfg.Log.Level)
	assert.Equal(t, "text", cfg.Log.Format)
	assert.Equal(t, 45*time.Second, cfg.Api.Auth.StaticUsers.JWT.RefreshGrace)
}

func TestLoad_StaticUsersJWTSettings(t *testing.T) {
	for _, source := range []string{"file", "environment"} {
		t.Run(source, func(t *testing.T) {
			restore := clearEnv(t)
			defer restore()
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(`
[grpc_auth]
hmac_secret = "fixture-hmac"
[api.authentication.simple]
users_file = "fixture-users.yaml"
[api.authentication.simple.jwt]
secret = "file-static-users-signing-secret"
ttl = "15m"
issuer = "local-users"
refresh_grace = "90s"
[api.authentication.serviceaccount]
issuer = "service-accounts"
default_ttl = "9m"
[api.authentication.oidc]
issuer_uri = "https://issuer.example"
`), 0600))
			want := JWTConfig{
				Secret:       "file-static-users-signing-secret",
				TTL:          15 * time.Minute,
				Issuer:       "local-users",
				RefreshGrace: 90 * time.Second,
			}
			if source == "environment" {
				t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "environment-static-users-signing-secret")
				t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__TTL", "30m")
				t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__ISSUER", "environment-local-users")
				t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE", "2m")
				want = JWTConfig{
					Secret:       "environment-static-users-signing-secret",
					TTL:          30 * time.Minute,
					Issuer:       "environment-local-users",
					RefreshGrace: 2 * time.Minute,
				}
			}

			cfg, err := LoadFrom(path)
			require.NoError(t, err)
			assert.Equal(t, "fixture-users.yaml", cfg.Api.Auth.StaticUsers.UsersFile)
			assert.Equal(t, want, cfg.Api.Auth.StaticUsers.JWT)
			assert.Equal(t, "service-accounts", cfg.Api.Auth.ServiceAccount.Issuer)
			assert.Equal(t, 9*time.Minute, cfg.Api.Auth.ServiceAccount.DefaultTTL)
			assert.Equal(t, "https://issuer.example", cfg.Api.Auth.OIDC.IssuerURI)
		})
	}
}

func TestLoad_EnvVarOverridesConfigFile(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	dir := t.TempDir()
	content := "[api]\nadmin_port = 7777\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0600))

	orig, _ := os.Getwd()
	require.NoError(t, os.Chdir(dir))
	defer os.Chdir(orig)

	os.Setenv("GITSTORE_API__ADMIN_PORT", "9999")

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, 9999, cfg.Api.AdminPort)
}

func TestLoadFrom_ExplicitSharedFileAndEnvPrecedence(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	path := filepath.Join(t.TempDir(), "shared.toml")
	content := `[api]
admin_port = 7111
[api.authentication.simple]
users_file = "users.yaml"
[api.authentication.simple.jwt]
secret = "explicit-file-secret-at-least-32-characters"
[grpc_auth]
hmac_secret = "explicit-hmac"
[controller]
admin_port = 5001
[grpc]
admin_port = 50051
[hooks.git_receive_pack]
pre_receive = { enabled = true }
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	t.Setenv("GITSTORE_API__ADMIN_PORT", "7222")

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	assert.Equal(t, 7222, cfg.Api.AdminPort)
}

func TestLoadFrom_MissingExplicitFileFails(t *testing.T) {
	_, err := LoadFrom(filepath.Join(t.TempDir(), "missing.toml"))
	require.Error(t, err)
}

func TestScyllaAutoMigrationCanBeDisabled(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(""), 0600))
	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.True(t, cfg.Api.Datastore.Scylla.AutoMigrate)
	require.NoError(t, os.WriteFile(path, []byte("[api.datastore.scylla]\nauto_migrate = false\n"), 0600))
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.False(t, cfg.Api.Datastore.Scylla.AutoMigrate)
	t.Setenv("GITSTORE_API__DATASTORE__SCYLLA__AUTO_MIGRATE", "true")
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.True(t, cfg.Api.Datastore.Scylla.AutoMigrate)
}

func TestLoadFromFiles_OverlayMergesOnTopOfBase(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	dir := t.TempDir()

	basePath := filepath.Join(dir, "base.toml")
	base := `
[api]
admin_port = 4000
[api.git_service]
uri = "dns:///localhost:50051"
[api.authentication.simple.jwt]
secret = "base-secret-at-least-32-characters-x"
[grpc_auth]
hmac_secret = "base-hmac-secret"
[api.datastore]
provider = "simple"
`
	require.NoError(t, os.WriteFile(basePath, []byte(base), 0600))

	overlayPath := filepath.Join(dir, "overlay.toml")
	overlay := `
[api.datastore]
provider = "scylla"
[api.datastore.scylla]
hosts = ["scylla:9042"]
keyspace = "gitstore"
`
	require.NoError(t, os.WriteFile(overlayPath, []byte(overlay), 0600))

	cfg, err := LoadFromFiles([]string{basePath, overlayPath})
	require.NoError(t, err)
	// Overlay-only key wins.
	assert.Equal(t, "scylla", cfg.Api.Datastore.Provider)
	assert.Equal(t, []string{"scylla:9042"}, cfg.Api.Datastore.Scylla.Hosts)
	// Base-only key is preserved, not wiped by the overlay.
	assert.Equal(t, 4000, cfg.Api.AdminPort)
	assert.Equal(t, "dns:///localhost:50051", cfg.Api.GitService.Uri)
}

func TestLoadFromFiles_MissingOverlayFails(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.toml")
	require.NoError(t, os.WriteFile(basePath, []byte("[api]\nadmin_port = 4000\n"), 0600))

	_, err := LoadFromFiles([]string{basePath, filepath.Join(dir, "missing-overlay.toml")})
	require.Error(t, err)
}

func TestLoadFromFiles_EmptyFails(t *testing.T) {
	_, err := LoadFromFiles(nil)
	require.Error(t, err)
}

// T007: startup log redaction test

func TestLoad_StartupLogRedactsSensitiveFields(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// Sensitive fields must not appear in the log representation.
	// We test via the MarshalLogObject-based redact helper indirectly:
	// JWT secrets must be redacted; users are loaded from a separate file.
	assert.Equal(t, "<redacted>", redact(cfg.Api.Auth.StaticUsers.JWT.Secret))
	assert.NotEmpty(t, cfg.Api.Auth.StaticUsers.UsersFile)
}

// T027: .env loading tests (US3)

func TestLoad_EnvFileLoadsWithoutShellVars(t *testing.T) {
	restore := clearEnv(t)
	defer restore()

	dir := t.TempDir()
	envContent := `GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE=users-from-env.yaml
GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET=supersecretkey-minimum-32-chars!!
GITSTORE_GRPC_AUTH__HMAC_SECRET=ci-test-grpc-hmac-secret
GITSTORE_LOG__LEVEL=warn
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0600))

	orig, _ := os.Getwd()
	require.NoError(t, os.Chdir(dir))
	defer os.Chdir(orig)

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "users-from-env.yaml", cfg.Api.Auth.StaticUsers.UsersFile)
	assert.Equal(t, "warn", cfg.Log.Level)
}

func TestLoad_ShellVarOverridesEnvFile(t *testing.T) {
	restore := clearEnv(t)
	defer restore()

	dir := t.TempDir()
	envContent := "GITSTORE_LOG__LEVEL=warn\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte(envContent), 0600))

	orig, _ := os.Getwd()
	require.NoError(t, os.Chdir(dir))
	defer os.Chdir(orig)

	// Shell var takes priority over .env
	setRequiredAuth(t)
	os.Setenv("GITSTORE_LOG__LEVEL", "debug")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "debug", cfg.Log.Level)
}

func TestLoad_AbsentEnvFileIsNoOp(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	dir := t.TempDir()
	orig, _ := os.Getwd()
	require.NoError(t, os.Chdir(dir))
	defer os.Chdir(orig)
	// No .env file — Load must still succeed with defaults

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, 4000, cfg.Api.AdminPort)
}

// T019: validation tests (US2)

func TestLoad_MissingRequiredKeyReturnsError(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	// Do NOT set required auth fields

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GrpcAuth.HmacSecret")
}

func TestLoad_EmptyStringForRequiredKeyIsError(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	os.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE", "")
	os.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "")

	_, err := Load()
	require.Error(t, err)
}

func TestLoad_InvalidPortReturnsError(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__ADMIN_PORT", "99999")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "admin_port")
}

func TestLoad_InvalidLogFormatReturnsError(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_LOG__FORMAT", "xml")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid log format")
	assert.Contains(t, err.Error(), "json, text")
}

func TestLoad_MultipleValidationErrorsReportedTogether(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	t.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "anonymous")
	// No auth set at all — JWT.Secret is provider-conditional and is not
	// required when the simple provider is not selected explicitly,
	// but the struct-level required grpc_auth.hmac_secret fails first.

	_, err := Load()
	require.Error(t, err)
	// The always-required fields should appear in the single error string.
	assert.Contains(t, err.Error(), "GrpcAuth.HmacSecret")
	assert.NotContains(t, err.Error(), "JWT.Secret")
}

func TestValidateAuthChainConfig_StaticUsersRequiresJWTSecret(t *testing.T) {
	err := validateAuthChainConfig(&Config{Api: ApiConfig{Auth: AuthConfig{AuthN: AuthNConfig{Chain: []string{"simple"}}}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "api.authentication.simple.jwt.secret")
}

func TestValidateAuthChainConfig_OtherProvidersDoNotRequireStaticUsersJWTSecret(t *testing.T) {
	for _, provider := range []string{"anonymous", "serviceaccount", "oidc"} {
		t.Run(provider, func(t *testing.T) {
			cfg := &Config{Api: ApiConfig{Auth: AuthConfig{
				AuthN:   AuthNConfig{Chain: []string{provider}},
				UserDir: UserDirConfig{Provider: "simple"},
			}}}
			require.NoError(t, validateAuthChainConfig(cfg))
		})
	}
}

// T028: missing HMAC secret causes startup failure
func TestLoad_MissingGrpcHmacSecretReturnsError(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	os.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__USERS_FILE", "config/users.yaml")
	os.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET", "supersecretkey-minimum-32-chars!!")
	// GITSTORE_GRPC_AUTH__HMAC_SECRET intentionally absent

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GrpcAuth")
}

// T021: unknown keys in config file produce a log warning and do not abort startup

func TestLoad_UnknownKeyInConfigFileDoesNotAbortStartup(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	dir := t.TempDir()
	content := "unknown_key = \"oops\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(content), 0600))

	orig, _ := os.Getwd()
	require.NoError(t, os.Chdir(dir))
	defer os.Chdir(orig)

	cfg, err := Load()
	require.NoError(t, err)
	require.NotNil(t, cfg)
}

func TestLoad_ScyllaShardAwarePortCanBeDisabled(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	path := filepath.Join(t.TempDir(), "config.toml")
	content := "[api.datastore.scylla]\ndisable_shard_aware_port = true\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	assert.True(t, cfg.Api.Datastore.Scylla.DisableShardAwarePort)
}

func TestLoadRejectsInvalidScyllaEndpoints(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	for _, tc := range []struct {
		key, value, want string
	}{
		{"HOSTS", "db:65536", "invalid contact point"},
		{"HOSTS", "[::1]:", "invalid contact point"},
		{"ADDRESS_TRANSLATIONS", "10.0.0.1=127.0.0.1:0", "invalid address translation"},
		{"ADDRESS_TRANSLATIONS", "10.0.0.1=127.0.0.1:9042,::ffff:10.0.0.1=127.0.0.1:9043", "duplicate address translation"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("GITSTORE_API__DATASTORE__SCYLLA__"+tc.key, tc.value)
			_, err := Load()
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// T009: datastore provider config validation tests

func TestLoad_DatastoreProviderDefaultsToSimple(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "simple", cfg.Api.Datastore.Provider)
}

func TestLoad_DatastoreProviderSimpleIsValid(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__DATASTORE__PROVIDER", "simple")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "simple", cfg.Api.Datastore.Provider)
}

func TestLoad_DatastoreLegacyBackendKeyIsNotAnAlias(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__DATASTORE__BACKEND", "scylla")

	_, err := Load()
	require.ErrorContains(t, err, `environment variable "GITSTORE_API__DATASTORE__BACKEND" has been removed`)
	require.ErrorContains(t, err, "GITSTORE_API__DATASTORE__PROVIDER")
}

func TestLoadFrom_RejectsRemovedAPIConfigPaths(t *testing.T) {
	for _, test := range []struct {
		name        string
		toml        string
		removedPath string
	}{
		{
			name:        "datastore backend",
			toml:        "[api.datastore]\nbackend = \"scylla\"\n",
			removedPath: "api.datastore.backend",
		},
		{
			name:        "feature flag",
			toml:        "[features]\nnamespace_repository_fence = false\n",
			removedPath: "features.namespace_repository_fence",
		},
		{
			name:        "flat rate limit",
			toml:        "[api]\nrate_limit_per_second = 10\n",
			removedPath: "api.rate_limit_per_second",
		},
		{
			name:        "flat rate limit burst",
			toml:        "[api]\nrate_limit_burst = 20\n",
			removedPath: "api.rate_limit_burst",
		},
		{
			name:        "git service address",
			toml:        "[git.grpc]\nuri = \"dns:///legacy:50051\"\n",
			removedPath: "git.grpc.uri",
		},
		{
			name:        "git push file limit",
			toml:        "[git.repo]\nmax_file_size = 1000000\n",
			removedPath: "git.repo.max_file_size",
		},
		{
			name:        "git push pack limit",
			toml:        "[git.repo]\nmax_pack_size_bytes = 1000000\n",
			removedPath: "git.repo.max_pack_size_bytes",
		},
		{
			name:        "old datastore namespace",
			toml:        "[datastore]\nbackend = \"scylla\"\n",
			removedPath: "datastore.backend",
		},
		{
			name:        "old datastore Scylla namespace",
			toml:        "[datastore.scylla]\nhosts = [\"localhost:9042\"]\n",
			removedPath: "datastore.scylla.hosts",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			path := filepath.Join(t.TempDir(), "legacy.toml")
			require.NoError(t, os.WriteFile(path, []byte(test.toml), 0o600))

			_, err := LoadFrom(path)
			require.ErrorContains(t, err, `configuration key "`+test.removedPath+`" has been removed`)
		})
	}
}

func TestLoad_RejectsRemovedAPIEnvironmentVariables(t *testing.T) {
	for _, test := range []struct {
		name        string
		env         string
		value       string
		replacement string
	}{
		{
			name:        "flat rate limit",
			env:         "GITSTORE_API__RATE_LIMIT_PER_SECOND",
			value:       "10",
			replacement: "GITSTORE_API__RATE_LIMIT__PER_SECOND",
		},
		{
			name:        "flat rate limit burst",
			env:         "GITSTORE_API__RATE_LIMIT_BURST",
			value:       "20",
			replacement: "GITSTORE_API__RATE_LIMIT__BURST",
		},
		{
			name:        "git service address",
			env:         "GITSTORE_GIT__GRPC__URI",
			value:       "dns:///legacy:50051",
			replacement: "GITSTORE_API__GIT_SERVICE__URI",
		},
		{
			name:        "git push file limit",
			env:         "GITSTORE_GIT__REPO__MAX_FILE_SIZE",
			value:       "1000000",
			replacement: "GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE",
		},
		{
			name:        "git push pack limit",
			env:         "GITSTORE_GIT__REPO__MAX_PACK_SIZE_BYTES",
			value:       "1000000",
			replacement: "GITSTORE_PUSH_LIMITS__MAX_PACK_SIZE",
		},
		{
			name:        "old datastore namespace",
			env:         "GITSTORE_DATASTORE__BACKEND",
			value:       "scylla",
			replacement: "GITSTORE_API__DATASTORE__PROVIDER",
		},
		{
			name:        "old datastore Scylla namespace",
			env:         "GITSTORE_DATASTORE__SCYLLA__HOSTS",
			value:       "localhost:9042",
			replacement: "GITSTORE_API__DATASTORE__SCYLLA__",
		},
		{
			name:  "removed feature flag",
			env:   "GITSTORE_FEATURES__NAMESPACE_REPOSITORY_FENCE",
			value: "false",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			defer clearEnv(t)()
			setRequiredAuth(t)
			t.Setenv(test.env, test.value)

			_, err := Load()
			require.ErrorContains(t, err, `environment variable "`+test.env+`" has been removed`)
			if test.replacement != "" {
				require.ErrorContains(t, err, test.replacement)
			}
		})
	}
}

func TestLoad_DatastoreProviderMemdbIsInvalid(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__DATASTORE__PROVIDER", "memdb")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "memdb")
	assert.Contains(t, err.Error(), "simple")
	assert.Contains(t, err.Error(), "scylla")
}

func TestLoad_DatastoreProviderScyllaIsValid(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__DATASTORE__PROVIDER", "scylla")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "scylla", cfg.Api.Datastore.Provider)
}

func TestLoad_DatastoreProviderUnknownValueReturnsError(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__DATASTORE__PROVIDER", "badvalue")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "badvalue")
	assert.Contains(t, err.Error(), "simple")
	assert.Contains(t, err.Error(), "scylla")
	assert.Contains(t, err.Error(), "provider")
}

func TestLoad_DatastoreScyllaPasswordLoadedAndRedactable(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__DATASTORE__SCYLLA__PASSWORD", "s3cr3t")

	cfg, err := Load()
	require.NoError(t, err)
	// The raw value must be populated from env
	assert.Equal(t, "s3cr3t", cfg.Api.Datastore.Scylla.Password)
	// And redact() must mask it in logs
	assert.Equal(t, "<redacted>", redact(cfg.Api.Datastore.Scylla.Password))
}

// T007: ServiceAccountConfig defaults and validation

func TestLoad_ServiceAccountDefaultsApplied(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "gitstore", cfg.Api.Auth.ServiceAccount.Issuer)
	assert.Equal(t, "gitstore-api", cfg.Api.Auth.ServiceAccount.Audience)
	assert.Equal(t, "gitstore-api/serviceaccount-token", cfg.Api.Auth.ServiceAccount.AssertionAudience)
	assert.Equal(t, "", cfg.Api.Auth.ServiceAccount.SigningKey)
	assert.Equal(t, 10*time.Minute, cfg.Api.Auth.ServiceAccount.DefaultTTL)
	assert.Equal(t, time.Hour, cfg.Api.Auth.ServiceAccount.MaxTTL)
	assert.Equal(t, 2*time.Minute, cfg.Api.Auth.ServiceAccount.ClockSkew)
}

func TestLoad_ServiceAccountSigningKeyNotRequiredWhenProviderNotChained(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	// Default chain is ["simple", "anonymous"] — no service-account provider.

	_, err := Load()
	require.NoError(t, err)
}

func TestLoad_ServiceAccountSigningKeyRequiredWhenProviderChained(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	path := filepath.Join(t.TempDir(), "gitstore.toml")
	content := `[api.authentication.simple]
users_file = "users.yaml"
[api.authentication.simple.jwt]
secret = "explicit-file-secret-at-least-32-characters"
[grpc_auth]
hmac_secret = "explicit-hmac"
[api.authentication.provider]
chain = ["simple", "serviceaccount", "anonymous"]
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	_, err := LoadFrom(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "api.authentication.serviceaccount.signing_key is required")
	assert.Contains(t, err.Error(), "serviceaccount")
}

func TestLoad_ServiceAccountSigningKeySatisfiesRequirementWhenChained(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	path := filepath.Join(t.TempDir(), "gitstore.toml")
	content := `[api.authentication.simple]
users_file = "users.yaml"
[api.authentication.simple.jwt]
secret = "explicit-file-secret-at-least-32-characters"
[grpc_auth]
hmac_secret = "explicit-hmac"
[api.authentication.provider]
chain = ["simple", "serviceaccount", "anonymous"]
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))
	os.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY", "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----")

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	assert.NotEmpty(t, cfg.Api.Auth.ServiceAccount.SigningKey)
}

func TestLoad_ServiceAccountSigningKeyRedactedInStartupLog(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	os.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY", "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "<redacted>", redact(cfg.Api.Auth.ServiceAccount.SigningKey))
}

// T007a: FR-015c — signing key must not be sourced from a shared config file.

// withTempSharedServiceConfigMountPath overrides sharedServiceConfigMountPath
// to a path under t.TempDir() for the duration of the test, so these tests
// never touch the real /config directory on the host.
func withTempSharedServiceConfigMountPath(t *testing.T) string {
	t.Helper()
	original := sharedServiceConfigMountPath
	path := filepath.Join(t.TempDir(), "gitstore.toml")
	sharedServiceConfigMountPath = path
	t.Cleanup(func() { sharedServiceConfigMountPath = original })
	return path
}

func TestLoadFrom_RefusesServiceAccountSigningKeyFromSharedMountPath(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	path := withTempSharedServiceConfigMountPath(t)

	content := `[api.authentication.simple]
users_file = "users.yaml"
[api.authentication.simple.jwt]
secret = "explicit-file-secret-at-least-32-characters"
[grpc_auth]
hmac_secret = "explicit-hmac"
[api.authentication.provider]
chain = ["simple", "serviceaccount", "anonymous"]
[api.authentication.serviceaccount]
signing_key = "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----"
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	_, err := LoadFrom(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be set in")
	assert.Contains(t, err.Error(), path)
	assert.Contains(t, err.Error(), "per-service")
}

func TestLoadFrom_AllowsServiceAccountSigningKeyFromEnvVarEvenAtSharedMountPath(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	path := withTempSharedServiceConfigMountPath(t)

	content := `[api.authentication.simple]
users_file = "users.yaml"
[api.authentication.simple.jwt]
secret = "explicit-file-secret-at-least-32-characters"
[grpc_auth]
hmac_secret = "explicit-hmac"
[api.authentication.provider]
chain = ["simple", "serviceaccount", "anonymous"]
`
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	os.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY", "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----")

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	assert.NotEmpty(t, cfg.Api.Auth.ServiceAccount.SigningKey)
}

func TestLoadFromFiles_RefusesServiceAccountSigningKeyFromSharedMountPathEvenWhenOverlayClearsIt(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	sharedPath := withTempSharedServiceConfigMountPath(t)

	sharedContent := `[api.authentication.simple]
users_file = "users.yaml"
[api.authentication.simple.jwt]
secret = "explicit-file-secret-at-least-32-characters"
[grpc_auth]
hmac_secret = "explicit-hmac"
[api.authentication.provider]
chain = ["simple", "serviceaccount", "anonymous"]
[api.authentication.serviceaccount]
signing_key = "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----"
`
	require.NoError(t, os.WriteFile(sharedPath, []byte(sharedContent), 0600))

	// An overlay that merges on top and explicitly blanks the key — e.g. an
	// operator trying to signal "the real key comes from the env" — must not
	// be able to hide the fact that the shared file on disk still carries
	// key material: git-service and controller-manager mount and read that
	// same file directly, independent of this process's merge order.
	overlayPath := filepath.Join(t.TempDir(), "overlay.toml")
	require.NoError(t, os.WriteFile(overlayPath, []byte("[api.authentication.serviceaccount]\nsigning_key = \"\"\n"), 0600))

	os.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY", "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----")

	_, err := LoadFromFiles([]string{sharedPath, overlayPath})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be set in")
	assert.Contains(t, err.Error(), sharedPath)
}

func TestValidateServiceAccountSigningKeySource_IgnoresNonSharedPath(t *testing.T) {
	cfg := &Config{Api: ApiConfig{Auth: AuthConfig{AuthN: AuthNConfig{Chain: []string{"serviceaccount"}}}}}
	err := validateServiceAccountSigningKeySource(cfg, []string{"/some/other/path.toml"}, "signing-key-material")
	assert.NoError(t, err)
}

func TestValidateServiceAccountSigningKeySource_IgnoresWhenProviderNotChained(t *testing.T) {
	cfg := &Config{Api: ApiConfig{Auth: AuthConfig{AuthN: AuthNConfig{Chain: []string{"simple", "anonymous"}}}}}
	err := validateServiceAccountSigningKeySource(cfg, []string{sharedServiceConfigMountPath}, "signing-key-material")
	assert.NoError(t, err)
}

func TestValidateServiceAccountSigningKeySource_RejectsSharedPathWithKeyMaterial(t *testing.T) {
	cfg := &Config{Api: ApiConfig{Auth: AuthConfig{AuthN: AuthNConfig{Chain: []string{"serviceaccount"}}}}}
	err := validateServiceAccountSigningKeySource(cfg, []string{sharedServiceConfigMountPath}, "signing-key-material")
	require.Error(t, err)
	assert.Contains(t, err.Error(), sharedServiceConfigMountPath)
}

func TestValidateServiceAccountSigningKeySource_RejectsSharedPathAmongOverlays(t *testing.T) {
	cfg := &Config{Api: ApiConfig{Auth: AuthConfig{AuthN: AuthNConfig{Chain: []string{"serviceaccount"}}}}}
	err := validateServiceAccountSigningKeySource(cfg, []string{"/some/other/path.toml", sharedServiceConfigMountPath}, "signing-key-material")
	require.Error(t, err)
	assert.Contains(t, err.Error(), sharedServiceConfigMountPath)
}

func TestValidateOIDCAuthChainConfig_NotChained(t *testing.T) {
	cfg := &AuthConfig{AuthN: AuthNConfig{Chain: []string{"simple", "anonymous"}}}
	assert.NoError(t, validateOIDCAuthChainConfig(cfg))
}

func TestValidateOIDCAuthChainConfig_RequiresIssuerURI(t *testing.T) {
	cfg := &AuthConfig{
		AuthN: AuthNConfig{Chain: []string{"oidc"}},
		OIDC:  OIDCConfig{Audience: "gitstore"},
	}
	err := validateOIDCAuthChainConfig(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "api.authentication.oidc.issuer_uri")
}

func TestValidateOIDCAuthChainConfig_RequiresAudienceOrClientID(t *testing.T) {
	cfg := &AuthConfig{
		AuthN: AuthNConfig{Chain: []string{"oidc", "anonymous"}},
		OIDC:  OIDCConfig{IssuerURI: "http://localhost:4444/"},
	}
	err := validateOIDCAuthChainConfig(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "api.authentication.oidc.audience")
	assert.Contains(t, err.Error(), "api.authentication.oidc.client_id")
}

func TestValidateOIDCAuthChainConfig_AudienceOnlySuffices(t *testing.T) {
	// Pure resource-server mode: no client_id configured at all.
	cfg := &AuthConfig{
		AuthN: AuthNConfig{Chain: []string{"oidc"}},
		OIDC:  OIDCConfig{IssuerURI: "http://localhost:4444/", Audience: "gitstore-api"},
	}
	assert.NoError(t, validateOIDCAuthChainConfig(cfg))
}

func TestValidateOIDCAuthChainConfig_ClientIDOnlySuffices(t *testing.T) {
	cfg := &AuthConfig{
		AuthN: AuthNConfig{Chain: []string{"oidc"}},
		OIDC:  OIDCConfig{IssuerURI: "http://localhost:4444/", ClientID: "gitstore"},
	}
	assert.NoError(t, validateOIDCAuthChainConfig(cfg))
}

func TestValidateOIDCAuthChainConfig_Satisfied(t *testing.T) {
	cfg := &AuthConfig{
		AuthN: AuthNConfig{Chain: []string{"oidc"}},
		OIDC:  OIDCConfig{IssuerURI: "http://localhost:4444/", ClientID: "gitstore", ClockSkew: 2 * time.Minute},
	}
	assert.NoError(t, validateOIDCAuthChainConfig(cfg))
}

// Strict duration grammar (ms|s|m|h single magnitude only).

func TestLoad_StrictDurationGrammarAcceptsSingleMagnitude(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE", "500ms")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, 500*time.Millisecond, cfg.Api.Auth.StaticUsers.JWT.RefreshGrace)
}

func TestLoad_StrictDurationGrammarRejectsCompoundDuration(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE", "1h30m")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid duration")
}

func TestLoad_StrictDurationGrammarRejectsDayUnit(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE", "1d")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid duration")
}

func TestLoad_StrictDurationGrammarRejectsSubMillisecondUnit(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__REFRESH_GRACE", "500us")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid duration")
}

// push_limits: shared static push-size ceiling (IEC size strings only).

func TestParseIECBytes(t *testing.T) {
	cases := []struct {
		raw     string
		want    int64
		wantErr bool
	}{
		{raw: "512KiB", want: 512 * 1024},
		{raw: "50MiB", want: 50 * 1024 * 1024},
		{raw: "1GiB", want: 1024 * 1024 * 1024},
		{raw: "10B", want: 10},
		{raw: "50MB", wantErr: true},
		{raw: "1000", wantErr: true},
		{raw: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			got, err := ParseIECBytes(tc.raw)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestLoad_PushLimitsDefaultsResolveBytes(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "512MiB", cfg.PushLimits.MaxPackSize)
	assert.Equal(t, int64(512*1024*1024), cfg.PushLimits.MaxPackSizeBytes)
	assert.Equal(t, "100MiB", cfg.PushLimits.MaxFileSize)
	assert.Equal(t, int64(100*1024*1024), cfg.PushLimits.MaxFileSizeBytes)
}

func TestLoad_PushLimitsCustomSizeResolvesBytes(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_PUSH_LIMITS__MAX_PACK_SIZE", "1GiB")
	t.Setenv("GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE", "512KiB")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, int64(1024*1024*1024), cfg.PushLimits.MaxPackSizeBytes)
	assert.Equal(t, int64(512*1024), cfg.PushLimits.MaxFileSizeBytes)
}

func TestLoad_PushLimitsRejectsDecimalUnits(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_PUSH_LIMITS__MAX_PACK_SIZE", "50MB")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid size")
}

func TestLoad_PushLimitsRejectsBareNumber(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE", "1000")

	_, err := Load()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a valid size")
}

// grpc_auth: shared inter-service HMAC secret.

func TestLoad_GrpcAuthHmacSecretLoadedAndRedactable(t *testing.T) {
	restore := clearEnv(t)
	defer restore()
	setRequiredAuth(t)
	t.Setenv("GITSTORE_GRPC_AUTH__HMAC_SECRET", "my-hmac-secret")

	cfg, err := Load()
	require.NoError(t, err)
	assert.Equal(t, "my-hmac-secret", cfg.GrpcAuth.HmacSecret)
	assert.Equal(t, "<redacted>", redact(cfg.GrpcAuth.HmacSecret))
}

func TestLoad_RejectsNonPositiveServiceAccountTokenTTLs(t *testing.T) {
	for _, key := range []string{"DEFAULT_TTL", "MAX_TTL"} {
		t.Run(key, func(t *testing.T) {
			restore := clearEnv(t)
			defer restore()
			setRequiredAuth(t)
			os.Setenv("GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN", "simple,serviceaccount,anonymous")
			os.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY", "-----BEGIN PRIVATE KEY-----\nfake\n-----END PRIVATE KEY-----")
			os.Setenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__"+key, "0s")
			defer os.Unsetenv("GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__" + key)

			_, err := Load()
			require.ErrorContains(t, err, "must be positive")
		})
	}
}
