// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/nodeid"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestConfiguredServiceAccountDeletionAndReplacement(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	exerciseConfiguredServiceAccountDeletionAndReplacement(t, store, nil)
}

func exerciseConfiguredServiceAccountDeletionAndReplacement(t *testing.T, store datastore.Datastore, reopen func() datastore.Datastore) {
	t.Helper()
	cfg := &config.Config{}
	configureTestSimpleUserDir(t, cfg)
	configureTestSimpleAuthZ(cfg)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "serviceaccount"}
	cfg.Api.Auth.AuthZ.Provider, cfg.Api.Auth.UserDir.Provider = "simple", "simple"
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
	cfg.Api.Auth.ServiceAccount.SigningKey = generateEd25519PEMForServerTest(t)
	cfg.Api.Auth.ServiceAccount.DefaultTTL, cfg.Api.Auth.ServiceAccount.MaxTTL = 10*time.Minute, time.Hour
	registry, runtime, _, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	t.Cleanup(runtime.Shutdown)
	require.NoError(t, provisionLocalServiceAccounts(t.Context(), store, runtime.localServiceAccounts))
	const name = "gitstore-controller-manager"
	const oldUID = "f56ad288-e5c8-4e51-9ba9-661dd6003bba"
	token, _, err := registry.AuthN().IssueSession(t.Context(), "admin")
	require.NoError(t, err)
	handler, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Endpoint: config.DefaultEndpoint("admin"), Store: store, Logger: zap.NewNop(),
		Registry: registry, IDs: apiruntime.NewSequenceIDGenerator(), ServiceAccountDeletionGuard: runtime.guardServiceAccountDeletion,
	})
	require.NoError(t, err)
	deleteAccount := func(name string) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{"query": `mutation {deleteServiceAccount(input:{metadata:{name:"` + name + `"}}){serviceAccount{id}}}`})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body)))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		return response.Body.String()
	}
	require.Contains(t, deleteAccount(name), "declared in active local configuration")
	original, err := store.GetServiceAccountBySubject(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, oldUID, original.UID)
	dynamic := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "dynamic", ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateServiceAccount(t.Context(), dynamic))
	require.NotContains(t, deleteAccount(dynamic.Name), `"errors"`, "dynamic accounts remain deletable")

	path := cfg.Api.Auth.StaticUsers.UsersFile
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	removed := strings.Split(string(content), "  gitstore-controller-manager:")[0]
	require.NoError(t, os.WriteFile(path, []byte(removed), 0o600))
	// Editing the file alone must not alter the active deletion guard.
	require.Contains(t, deleteAccount(name), "declared in active local configuration")
	require.NoError(t, runtime.Reload())
	require.NotContains(t, deleteAccount(name), `"errors"`)
	_, err = store.GetServiceAccountBySubject(t.Context(), name)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, os.WriteFile(path, content, 0o600))
	require.ErrorContains(t, runtime.Reload(), "requires a controlled restart")
	runtime.Shutdown()
	if reopen != nil {
		store = reopen()
	}

	_, retired, _, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	require.ErrorIs(t, provisionLocalServiceAccounts(t.Context(), store, retired.localServiceAccounts), datastore.ErrConflict)
	retired.Shutdown()
	newUID := uuid.NewString()
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(content), oldUID, newUID, 1)), 0o600))
	pub, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(pub)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "controller.pem"), pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600))
	replacementRegistry, replacement, _, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	defer replacement.Shutdown()
	require.NoError(t, provisionLocalServiceAccounts(t.Context(), store, replacement.localServiceAccounts))
	got, err := store.GetServiceAccountBySubject(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, newUID, got.UID)
	require.NotEqual(t, original.PublicKeys[0].PublicKey, got.PublicKeys[0].PublicKey)
	replacementHandler, err := NewGraphQLHandler(GraphQLHandlerDeps{
		Endpoint: config.DefaultEndpoint("admin"), Store: store, Logger: zap.NewNop(),
		Registry: replacementRegistry, IDs: apiruntime.NewSequenceIDGenerator(), ServiceAccountDeletionGuard: replacement.guardServiceAccountDeletion,
	})
	require.NoError(t, err)
	query := `{"query":"{actor(by:{serviceAccountName:\"gitstore-controller-manager\"}){... on ServiceAccount{id}}}"}`
	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(query))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	replacementHandler.ServeHTTP(response, request)
	require.NotContains(t, response.Body.String(), `"errors"`)
	require.Contains(t, response.Body.String(), nodeid.Encode("ServiceAccount", newUID))
	subject := datastore.ServiceAccountSubject(name)
	assertion := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
		"iss": subject, "sub": subject, "aud": "gitstore-api/serviceaccount-token",
		"iat": time.Now().Unix(), "exp": time.Now().Add(30 * time.Second).Unix(),
		"jti": uuid.NewString(), "sa_uid": nodeid.Encode("ServiceAccount", newUID),
	})
	assertion.Header["typ"], assertion.Header["kid"] = "gitstore-sa-assertion+jwt", "controller-key"
	signed, err := assertion.SignedString(privateKey)
	require.NoError(t, err)
	principal, decision, err := replacementRegistry.AuthN().Authenticate(t.Context(), auth.AuthRequest{
		Header: http.Header{"Authorization": {"Bearer " + signed}},
	})
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, newUID, principal.ServiceAccountUID)
}

func TestConfiguredServiceAccountLookupRejectsRemovedOrMismatchedIdentity(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	configured := []staticusers.LocalServiceAccount{{
		ID: "00000000-0000-4000-8000-000000000001", Name: "local",
		PublicKeys: []staticusers.LocalServiceAccountPublicKey{{KID: "one", Algorithm: "Ed25519", PublicKey: []byte("public")}},
	}}
	require.NoError(t, provisionLocalServiceAccounts(t.Context(), store, configured))
	lookup := &configuredServiceAccountLookup{serviceAccountStore: store}
	lookup.setAccounts(configured)
	_, err = lookup.GetServiceAccountBySubject(t.Context(), "local")
	require.NoError(t, err)
	lookup.setAccounts(nil)
	_, err = lookup.GetServiceAccountBySubject(t.Context(), "local")
	require.ErrorIs(t, err, datastore.ErrNotFound)
	configured[0].PublicKeys[0].PublicKey = []byte("different")
	lookup.setAccounts(configured)
	_, err = lookup.GetServiceAccountBySubject(t.Context(), "local")
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, store.CreateServiceAccount(t.Context(), &datastore.ServiceAccount{UID: "00000000-0000-4000-8000-000000000002", Name: "dynamic"}))
	_, err = lookup.GetServiceAccountBySubject(t.Context(), "dynamic")
	require.NoError(t, err)
}

func TestProvisionedLocalServiceAccountAuthenticatesAssertion(t *testing.T) {
	cfg := &config.Config{}
	configureTestSimpleUserDir(t, cfg)
	configureTestSimpleAuthZ(cfg)
	cfg.Api.Auth.AuthN.Chain = []string{"simple", "serviceaccount"}
	cfg.Api.Auth.AuthZ.Provider, cfg.Api.Auth.UserDir.Provider = "simple", "simple"
	cfg.Api.Auth.StaticUsers.JWT.Secret = "test-secret"
	cfg.Api.Auth.ServiceAccount.SigningKey = generateEd25519PEMForServerTest(t)
	cfg.Api.Auth.ServiceAccount.DefaultTTL, cfg.Api.Auth.ServiceAccount.MaxTTL = 10*time.Minute, time.Hour
	content, err := os.ReadFile(cfg.Api.Auth.StaticUsers.UsersFile)
	require.NoError(t, err)
	content = []byte(strings.Replace(string(content), "    kind: ServiceAccount\n    groups: []", "    kind: ServiceAccount\n    groups: [automation]", 1))
	require.NoError(t, os.WriteFile(cfg.Api.Auth.StaticUsers.UsersFile, content, 0o600))
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(pub)
	require.NoError(t, err)
	keyPath := filepath.Join(filepath.Dir(cfg.Api.Auth.StaticUsers.UsersFile), "controller.pem")
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600))
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	registry, reloader, shutdowns, err := buildProviderRegistry(cfg, store, zap.NewNop(), store.(staticusers.RevocationStore))
	require.NoError(t, err)
	for _, shutdown := range shutdowns {
		t.Cleanup(shutdown.Shutdown)
	}
	require.NoError(t, provisionLocalServiceAccounts(t.Context(), store, reloader.localServiceAccounts))
	const uid = "f56ad288-e5c8-4e51-9ba9-661dd6003bba"
	subject := datastore.ServiceAccountSubject("gitstore-controller-manager")
	sign := func(id, opaqueUID string) string {
		token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, jwt.MapClaims{
			"iss": subject, "sub": subject, "aud": "gitstore-api/serviceaccount-token",
			"iat": time.Now().Unix(), "exp": time.Now().Add(30 * time.Second).Unix(), "jti": id,
			"sa_uid": opaqueUID,
		})
		token.Header["typ"], token.Header["kid"] = "gitstore-sa-assertion+jwt", "controller-key"
		signed, err := token.SignedString(priv)
		require.NoError(t, err)
		return signed
	}
	authenticate := func(token string) (*auth.Principal, auth.Decision, error) {
		return registry.AuthN().Authenticate(t.Context(), auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + token}}})
	}
	principal, decision, err := authenticate(sign("one", nodeid.Encode("ServiceAccount", uid)))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.Equal(t, uid, principal.ServiceAccountUID)
	enriched, err := auth.EnrichPrincipal(t.Context(), registry.UserDir(), principal)
	require.NoError(t, err)
	require.Contains(t, enriched.Groups, "system:group:automation")
	_, decision, err = authenticate(sign("two", nodeid.Encode("ServiceAccount", "00000000-0000-4000-8000-000000000003")))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeDeny, decision.Outcome)
	require.NoError(t, store.SetServiceAccountDisabled(t.Context(), uid, true))
	_, decision, err = authenticate(sign("three", nodeid.Encode("ServiceAccount", uid)))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeDeny, decision.Outcome)
}
