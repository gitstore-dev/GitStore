// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/kratos"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

// stubServiceAccountLookup is a no-op serviceAccountStore test double —
// buildProviderRegistry only needs it to satisfy the constructor signature;
// none of these tests exercise actual lookups.
type stubServiceAccountLookup struct{}

func configureTestSimpleAuthZ(cfg *config.Config) {
	cfg.Api.Auth.RBACLocal.PolicyFile = filepath.Join("..", "..", "..", "config", "policy.yaml")
}

func configureTestSimpleUserDir(cfg *config.Config) {
	cfg.Api.Auth.StaticUsers.UsersFile = filepath.Join("..", "..", "..", "config", "users.yaml")
}

func (stubServiceAccountLookup) GetServiceAccountBySubject(_ context.Context, _ string) (*datastore.ServiceAccount, error) {
	return nil, datastore.ErrNotFound
}

func (stubServiceAccountLookup) TryConsumeServiceAccountAssertion(_ context.Context, _ string, _ time.Time) (bool, error) {
	return true, nil
}

func TestWorkloadConsumerReloadStartsFreshAndCancelsOldProvider(t *testing.T) {
	created := make(chan string, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var record struct {
			Traits struct {
				SourceUID string `json:"source_uid"`
			} `json:"traits"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&record))
		created <- record.Traits.SourceUID
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	store, err := memdb.New()
	require.NoError(t, err)
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	cfg := &config.Config{}
	cfg.Api.Auth.AuthN.Chain = []string{"anonymous"}
	cfg.Api.Auth.AuthZ.Provider = "simple"
	cfg.Api.Auth.UserDir.Provider = "kratos"
	configureTestSimpleAuthZ(cfg)
	configureTestSimpleUserDir(cfg)
	cfg.Api.Auth.Kratos = config.KratosUserDirConfig{
		AdminURI: server.URL, Timeout: time.Second, MaxConcurrent: 2, MaxResponseBytes: 1 << 20,
		CacheEntries: 16, CacheTTL: time.Minute,
		Mappings: []config.SubjectMapping{{Provider: "oidc", Issuer: "https://issuer.example", Mode: "uid"}},
	}
	create := func(name string) string {
		t.Helper()
		uid := uuid.NewString()
		require.NoError(t, store.CreateServiceAccount(t.Context(), &datastore.ServiceAccount{UID: uid, Name: name,
			ResourceVersion: "1", Generation: 1, CreationTimestamp: time.Now().UTC()}))
		return uid
	}
	create("historical")
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore), journal)
	require.NoError(t, err)
	for _, shutdown := range shutdowns {
		t.Cleanup(shutdown.Shutdown)
	}
	var invalidations atomic.Int32
	reloader.setInvalidationHandler(func() { invalidations.Add(1) })
	first := registry.UserDir().(*kratos.Provider)
	receive := func(uid string) {
		t.Helper()
		select {
		case observed := <-created:
			require.Equal(t, uid, observed, "only new live events may be consumed")
		case <-time.After(3 * time.Second):
			t.Fatal("live workload event was not delivered")
		}
	}
	receive(create("first-live"))
	require.Eventually(t, func() bool { return invalidations.Load() == 1 }, time.Second, 10*time.Millisecond)
	cfg.Api.Auth.UserDir.Provider = "simple"
	require.NoError(t, reloader.Reload())
	require.EqualValues(t, 2, invalidations.Load(), "directory replacement invalidates active principals")
	require.Error(t, first.StartServiceAccountConsumer(journal, store), "reload must shut down the previous consumer")
	create("while-disabled")
	cfg.Api.Auth.UserDir.Provider = "kratos"
	require.NoError(t, reloader.Reload())
	require.EqualValues(t, 3, invalidations.Load(), "restoring the directory invalidates active principals")
	second := registry.UserDir().(*kratos.Provider)
	require.NotSame(t, first, second)
	receive(create("after-reload"))
	require.Eventually(t, func() bool { return invalidations.Load() == 4 }, time.Second, 10*time.Millisecond)
	shutdowns[0].Shutdown()
	require.Error(t, second.StartServiceAccountConsumer(journal, store), "server shutdown must stop the replacement consumer")
}

func TestBuildProviderRegistry_DefaultChain_Unchanged(t *testing.T) {
	cfg := &config.Config{}
	cfg.Api.Auth.AuthZ.Provider = "simple"
	cfg.Api.Auth.UserDir.Provider = ""
	configureTestSimpleAuthZ(cfg)
	hash, err := bcrypt.GenerateFromPassword([]byte("irrelevant"), bcrypt.MinCost)
	require.NoError(t, err)
	usersFile := filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(usersFile, []byte("version: v1\nusers:\n  - username: admin\n    password_hash: "+string(hash)+"\n"), 0600))
	cfg.Api.Auth.StaticUsers.UsersFile = usersFile
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-jwt-secret-at-least-32-bytes-long!!"
	store, err := memdb.New()
	require.NoError(t, err)
	revocations := store.(staticusers.RevocationStore)

	registry, _, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), revocations)
	require.NoError(t, err)
	require.NotNil(t, registry)
	// Default chain is ["simple", "anonymous"] — the simple provider owns a
	// background goroutine (session blacklist pruning) and so appears in
	// shutdowns; anonymous does not.
	assert.Len(t, shutdowns, 1)
}

func TestBuildProviderRegistry_ServiceAccountProvidersChainedIn(t *testing.T) {
	cfg := &config.Config{}
	cfg.Api.Auth.AuthN.Chain = []string{"serviceaccount", "anonymous"}
	cfg.Api.Auth.AuthZ.Provider = "simple"
	cfg.Api.Auth.UserDir.Provider = "simple"
	configureTestSimpleAuthZ(cfg)
	configureTestSimpleUserDir(cfg)
	cfg.Api.Auth.ServiceAccount.SigningKey = generateEd25519PEMForServerTest(t)
	cfg.Api.Auth.ServiceAccount.DefaultTTL = 10 * time.Minute
	cfg.Api.Auth.ServiceAccount.MaxTTL = time.Hour

	registry, _, shutdowns, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
	require.NoError(t, err)
	require.NotNil(t, registry)
	require.Equal(t, []string{"serviceaccount-assertion", "serviceaccount-jwt", "anonymous"}, registry.Diagnostics().AuthN)
	// The registry runtime owns the serviceaccount-jwt revocation-pruner
	// shutdown; assertion replay protection is datastore-owned.
	assert.Len(t, shutdowns, 1)
	for _, s := range shutdowns {
		s.Shutdown()
	}
}

func TestBuildProviderRegistry_UnknownProvider_Errors(t *testing.T) {
	cfg := &config.Config{}
	cfg.Api.Auth.AuthN.Chain = []string{"not-a-real-provider"}

	_, _, _, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
	require.Error(t, err)
}

func TestBuildProviderRegistry_RejectsLegacyProviderNames(t *testing.T) {
	tests := []struct {
		name string
		set  func(*config.Config)
	}{
		{name: "static-users authn", set: func(cfg *config.Config) {
			cfg.Api.Auth.AuthN.Chain = []string{"static-users"}
		}},
		{name: "oidc-jwt authn", set: func(cfg *config.Config) {
			cfg.Api.Auth.AuthN.Chain = []string{"oidc-jwt"}
		}},
		{name: "serviceaccount-jwt authn", set: func(cfg *config.Config) {
			cfg.Api.Auth.AuthN.Chain = []string{"serviceaccount-jwt"}
		}},
		{name: "serviceaccount-assertion authn", set: func(cfg *config.Config) {
			cfg.Api.Auth.AuthN.Chain = []string{"serviceaccount-assertion"}
		}},
		{name: "rbac-local authz", set: func(cfg *config.Config) {
			cfg.Api.Auth.AuthZ.Provider = "rbac-local"
		}},
		{name: "allow-all authz", set: func(cfg *config.Config) {
			cfg.Api.Auth.AuthZ.Provider = "allow-all"
		}},
		{name: "disabled userdir", set: func(cfg *config.Config) {
			cfg.Api.Auth.UserDir.Provider = "none"
		}},
		{name: "static-users userdir", set: func(cfg *config.Config) {
			cfg.Api.Auth.UserDir.Provider = "static-users"
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Api.Auth.AuthN.Chain = []string{"anonymous"}
			cfg.Api.Auth.AuthZ.Provider = "simple"
			cfg.Api.Auth.UserDir.Provider = "simple"
			configureTestSimpleAuthZ(cfg)
			configureTestSimpleUserDir(cfg)
			test.set(cfg)

			_, _, _, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
			require.Error(t, err)
		})
	}
}

func TestBuildProviderRegistry_OPAUnavailableDoesNotFallBack(t *testing.T) {
	for name, writesEnabled := range map[string]bool{"writes disabled": false, "writes enabled": true} {
		t.Run(name, func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Api.Auth.AuthN.Chain = []string{"anonymous"}
			cfg.Api.Auth.AuthZ.Provider = "opa"
			cfg.Api.Auth.OPA.WritesEnabled = writesEnabled

			registry, runtime, shutdowns, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
			require.ErrorContains(t, err, "opa authz provider is unavailable")
			require.Nil(t, registry)
			require.Nil(t, runtime)
			require.Empty(t, shutdowns)
		})
	}
}

func TestBuildProviderRegistry_StaticProviderRejectsDynamicWrites(t *testing.T) {
	cfg := &config.Config{}
	cfg.Api.Auth.AuthN.Chain = []string{"anonymous"}
	cfg.Api.Auth.AuthZ.Provider = "simple"
	cfg.Api.Auth.UserDir.Provider = "simple"
	configureTestSimpleAuthZ(cfg)
	configureTestSimpleUserDir(cfg)
	cfg.Api.Auth.OPA.WritesEnabled = true
	registry, runtime, shutdowns, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
	require.ErrorContains(t, err, "api.authorization.opa.writes_enabled requires the opa authz provider")
	require.Nil(t, registry)
	require.Nil(t, runtime)
	require.Empty(t, shutdowns)
}

func TestProviderReloadRequiresRestartForDynamicProviderChanges(t *testing.T) {
	for _, outgoing := range []bool{false, true} {
		t.Run(fmt.Sprint(outgoing), func(t *testing.T) {
			cfg := &config.Config{}
			cfg.Api.Auth.AuthN.Chain = []string{"anonymous"}
			cfg.Api.Auth.AuthZ.Provider = "simple"
			cfg.Api.Auth.UserDir.Provider = "simple"
			configureTestSimpleAuthZ(cfg)
			configureTestSimpleUserDir(cfg)
			registry, reloader, shutdowns, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
			require.NoError(t, err)
			for _, shutdown := range shutdowns {
				t.Cleanup(shutdown.Shutdown)
			}
			if outgoing {
				provider, err := opa.NewProvider(t.Context())
				require.NoError(t, err)
				t.Cleanup(provider.Close)
				registry.Swap(registry.AuthN(), auth.NewDecisionLogger(provider, zap.NewNop()), registry.UserDir())
			} else {
				cfg.Api.Auth.AuthZ.Provider = "opa"
			}
			previous := registry.AuthZ()
			directory := registry.UserDir()
			require.ErrorContains(t, reloader.Reload(), "requires a controlled restart")
			require.Same(t, previous, registry.AuthZ())
			require.Same(t, directory, registry.UserDir())
		})
	}
}

func TestStaticDirectoryDoesNotRequireStaticAuthenticationOrSigningKey(t *testing.T) {
	cfg := &config.Config{}
	cfg.Api.Auth.AuthN.Chain = []string{"anonymous"}
	cfg.Api.Auth.AuthZ.Provider = "simple"
	cfg.Api.Auth.UserDir.Provider = "simple"
	cfg.Api.Auth.RBACLocal.PolicyFile = filepath.Join(t.TempDir(), "policy.yaml")
	require.NoError(t, os.WriteFile(cfg.Api.Auth.RBACLocal.PolicyFile, []byte(
		"apiVersion: rbac.authorization.gitstore.dev/v1beta1\nkind: RbacLocalConfiguration\nclusterRoles:\n  admin:\n    rules: [{resources: ['*'], verbs: ['*']}]\nclusterRoleBindings:\n  - roleRef: {kind: ClusterRole, name: admin}\n    subjects: [{kind: User, name: alice}]\n"), 0600))
	hash, err := bcrypt.GenerateFromPassword([]byte("irrelevant"), bcrypt.MinCost)
	require.NoError(t, err)
	cfg.Api.Auth.StaticUsers.UsersFile = filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(cfg.Api.Auth.StaticUsers.UsersFile,
		[]byte("version: v1\nusers:\n  - username: alice\n    password_hash: "+string(hash)+"\n"), 0600))
	registry, _, shutdowns, err := buildProviderRegistry(cfg, stubServiceAccountLookup{}, zap.NewNop(), nil)
	require.NoError(t, err)
	for _, provider := range shutdowns {
		t.Cleanup(provider.Shutdown)
	}
	profile, err := registry.UserDir().GetBySubject(t.Context(), "alice")
	require.NoError(t, err)
	require.Equal(t, "alice", profile.Username)
	directory := registry.UserDir().(auth.AuthNProvider)
	_, decision, err := directory.Authenticate(t.Context(), auth.AuthRequest{})
	require.ErrorIs(t, err, auth.ErrNotSupported)
	require.Equal(t, auth.OutcomeDeny, decision.Outcome)
	token, _, err := directory.IssueSession(t.Context(), "alice")
	require.ErrorIs(t, err, auth.ErrNotSupported)
	require.Empty(t, token)
}

// generateEd25519PEMForServerTest returns a fresh Ed25519 private key
// PEM-encoded as PKCS#8, satisfying auth.serviceaccount.signing_key's
// required-when-chained-in validation for this package's tests.
func generateEd25519PEMForServerTest(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}
