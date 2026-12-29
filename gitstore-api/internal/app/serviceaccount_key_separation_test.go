// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func separationKey(t *testing.T, ecdsaKey bool) (string, []byte) {
	t.Helper()
	var signer crypto.Signer
	if ecdsaKey {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		signer = key
	} else {
		_, key, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		signer = key
	}
	private, err := x509.MarshalPKCS8PrivateKey(signer)
	require.NoError(t, err)
	public, err := x509.MarshalPKIXPublicKey(signer.Public())
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})),
		pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})
}

func TestIssuerAndConfiguredServiceAccountKeysAreSeparate(t *testing.T) {
	for _, scenario := range []string{"distinct", "active", "verification", "ecdsa-verification"} {
		t.Run(scenario, func(t *testing.T) {
			cfg := &config.Config{}
			configureTestSimpleUserDir(t, cfg)
			configureTestSimpleAuthZ(cfg)
			cfg.Api.Auth.AuthN.Chain = []string{"simple", "serviceaccount"}
			cfg.Api.Auth.AuthZ.Provider = "simple"
			cfg.Api.Auth.UserDir.Provider = "simple"
			cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
			issuer, _ := separationKey(t, false)
			controller, controllerPublic := separationKey(t, scenario == "ecdsa-verification")
			cfg.Api.Auth.ServiceAccount.SigningKey = issuer
			switch scenario {
			case "active":
				cfg.Api.Auth.ServiceAccount.SigningKey = controller + issuer
			case "verification", "ecdsa-verification":
				cfg.Api.Auth.ServiceAccount.SigningKey = issuer + controller
			}
			path := filepath.Join(filepath.Dir(cfg.Api.Auth.StaticUsers.UsersFile), "controller.pem")
			if scenario == "ecdsa-verification" {
				users, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
				require.NoError(t, err)
				users = []byte(strings.Replace(string(users), "algorithm: Ed25519", "algorithm: ECDSA-P256", 1))
				require.NoError(t, os.WriteFile(cfg.Api.Auth.StaticUsers.UsersFile, users, 0600))
			}
			require.NoError(t, os.WriteFile(path, controllerPublic, 0600))
			store, err := memdb.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			_, _, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
			if scenario == "distinct" {
				require.NoError(t, err)
				for _, shutdown := range shutdowns {
					shutdown.Shutdown()
				}
			} else {
				require.ErrorContains(t, err, "must differ from every API token issuer key")
			}
			retained, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, controllerPublic, retained)
		})
	}
}

func TestIssuerKeyConflictRejectsReloadWithoutSwappingProviders(t *testing.T) {
	cfg := &config.Config{}
	configureTestSimpleUserDir(t, cfg)
	configureTestSimpleAuthZ(cfg)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "serviceaccount"}
	cfg.Api.Auth.AuthZ.Provider = "simple"
	cfg.Api.Auth.UserDir.Provider = "simple"
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
	issuer, _ := separationKey(t, false)
	controller, controllerPublic := separationKey(t, false)
	path := filepath.Join(filepath.Dir(cfg.Api.Auth.StaticUsers.UsersFile), "controller.pem")
	require.NoError(t, os.WriteFile(path, controllerPublic, 0600))
	cfg.Api.Auth.ServiceAccount.SigningKey = issuer
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	for _, shutdown := range shutdowns {
		defer shutdown.Shutdown()
	}
	old := registry.UserDir()
	cfg.Api.Auth.ServiceAccount.SigningKey = issuer + controller
	require.ErrorContains(t, reloader.Reload(), "must differ from every API token issuer key")
	require.Same(t, old, registry.UserDir())
	retained, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, controllerPublic, retained)
}
