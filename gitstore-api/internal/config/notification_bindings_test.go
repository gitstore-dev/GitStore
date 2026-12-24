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

func notificationConfigFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "notification.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestNotificationSimpleBindings(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	path := notificationConfigFile(t, `
[api.notification]
provider = "simple"
[api.notification.simple]
api_key = "notification-test-key-at-least-32-characters"
smtp_uri = "smtp://file-mail:1025"
sender = "file@example.test"
[api.notification.development]
smtp_uri = "smtp://old-mail:1025"
sender = "old@example.test"
`)

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "simple", cfg.Api.Notification.Provider)
	require.Equal(t, "smtp://file-mail:1025", cfg.Api.Notification.Development.SMTPURI)
	require.Equal(t, "file@example.test", cfg.Api.Notification.Development.Sender)
	require.Equal(t, "notification-test-key-at-least-32-characters", cfg.Api.Notification.APIKey)

	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__API_KEY", "environment-notification-key-at-least-32")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SMTP_URI", "smtp://env-mail:1025")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SENDER", "env@example.test")
	t.Setenv("GITSTORE_API__NOTIFICATION__API_KEY", "legacy-notification-key-at-least-32")
	t.Setenv("GITSTORE_API__NOTIFICATION__DEVELOPMENT__SMTP_URI", "smtp://old-env:1025")
	t.Setenv("GITSTORE_API__NOTIFICATION__DEVELOPMENT__SENDER", "old-env@example.test")
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "smtp://env-mail:1025", cfg.Api.Notification.Development.SMTPURI)
	require.Equal(t, "env@example.test", cfg.Api.Notification.Development.Sender)
	require.Equal(t, "environment-notification-key-at-least-32", cfg.Api.Notification.APIKey)
}

func TestNotificationDefaultsAndValidation(t *testing.T) {
	defer clearEnv(t)()
	setRequiredAuth(t)
	path := notificationConfigFile(t, `
[api.notification.development]
smtp_uri = "smtp://old-mail:1025"
sender = "old@example.test"
`)
	t.Setenv("GITSTORE_API__NOTIFICATION__DEVELOPMENT__SMTP_URI", "smtp://old-env:1025")
	t.Setenv("GITSTORE_API__NOTIFICATION__DEVELOPMENT__SENDER", "old-env@example.test")

	cfg, err := LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "none", cfg.Api.Notification.Provider)
	require.Equal(t, "", cfg.Api.Notification.Development.SMTPURI)
	require.Equal(t, "noreply@gitstore.local", cfg.Api.Notification.Development.Sender)
	require.Equal(t, 2*time.Second, cfg.Api.Notification.Timeout)
	require.Equal(t, 16, cfg.Api.Notification.MaxConcurrent)
	require.Equal(t, int64(64<<10), cfg.Api.Notification.MaxBodyBytes)

	t.Setenv("GITSTORE_API__NOTIFICATION__PROVIDER", "simple")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__API_KEY", "notification-test-key-at-least-32-characters")
	_, err = LoadFrom(path)
	require.ErrorContains(t, err, "api.notification.simple.smtp_uri")

	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SMTP_URI", "smtp://env-mail:1025")
	cfg, err = LoadFrom(path)
	require.NoError(t, err)
	require.Equal(t, "smtp://env-mail:1025", cfg.Api.Notification.Development.SMTPURI)
	require.Equal(t, "noreply@gitstore.local", cfg.Api.Notification.Development.Sender)

	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SENDER", "not-an-address")
	_, err = LoadFrom(path)
	require.ErrorContains(t, err, "api.notification.simple.sender")

	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SENDER", "env@example.test")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SMTP_URI", "smtp://env-mail:1025")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SENDER", "env@example.test")
	t.Setenv("GITSTORE_API__NOTIFICATION__SIMPLE__SMTP_URI", "smtp://env-mail:1025?skip_ssl_verify=true")
	_, err = LoadFrom(path)
	require.ErrorContains(t, err, "api.notification.simple.smtp_uri")

	t.Setenv("GITSTORE_API__NOTIFICATION__PROVIDER", "none")
	_, err = LoadFrom(path)
	require.NoError(t, err)
}
