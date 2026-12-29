// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors
package staticusers

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

func testProvider(t *testing.T) *StaticUsersProvider {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "users.yaml")
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, testUsersYAML(
		"  alice:\n    id: "+testActorID("alice")+"\n    kind: Staff\n    passwordHash: \""+string(hash)+"\"\n    fullName: Alice\n    primaryEmail: alice@example.com\n    groups: []\n",
		"  bob:\n    id: "+testActorID("bob")+"\n    kind: Staff\n    passwordHash: \""+string(hash)+"\"\n    fullName: Bob\n    primaryEmail: bob@example.com\n    groups: []\n",
	), 0600))
	p, err := New(config.AuthConfig{StaticUsers: config.StaticUsersConfig{
		UsersFile: path,
		JWT:       config.JWTConfig{Secret: "secret", Issuer: "gitstore", TTL: 1 * time.Hour},
	}}, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(p.Shutdown)
	return p
}

func TestStaticUsersBasicAuthAndUserDir(t *testing.T) {
	p := testProvider(t)
	creds := base64.StdEncoding.EncodeToString([]byte("alice:secret"))
	principal, decision, err := p.Authenticate(context.Background(), auth.AuthRequest{Header: http.Header{"Authorization": {"Basic " + creds}}})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.NotNil(t, principal)
	assert.Equal(t, "alice", principal.Subject)

	assert.Equal(t, "static-users", principal.AuthMethod)
	profile, err := p.GetBySubject(context.Background(), "alice")
	require.NoError(t, err)
	assert.Equal(t, "Alice", profile.DisplayName)
	assert.Equal(t, "alice", profile.Username)
	assert.Equal(t, auth.ActorActive, profile.Lifecycle)
	assert.Equal(t, auth.ProfileStaff, profile.Kind)
	groups, err := p.ListGroups(context.Background(), "alice")
	require.NoError(t, err)
	assert.Equal(t, []string{"system:staff"}, groups)
	_, err = p.GetBySubject(context.Background(), "nobody")
	assert.ErrorIs(t, err, ErrUserNotFound)
	assert.ErrorIs(t, err, auth.ErrProfileNotFound)
}

func TestStaticUsersRejectsReservedIdentities(t *testing.T) {
	for _, subject := range []string{"system:api", "system:serviceaccount:controller", "system:masters", "serviceaccount:ns:controller", "anon"} {
		t.Run(subject, func(t *testing.T) {
			p := testProvider(t)
			require.NoError(t, os.WriteFile(p.path, testUsersYAML(testHumanActorYAML(subject, testPasswordHash(t))), 0600))
			require.ErrorContains(t, p.Reload(), "reserved")
			_, err := p.GetBySubject(context.Background(), "alice")
			require.NoError(t, err, "rejected reload must preserve prior users")
			now := time.Now()
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{Subject: subject, Issuer: p.jwtIssuer, ID: "test-jti", ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour))}).SignedString(p.jwtSecret)
			require.NoError(t, err)
			principal, decision, err := p.Authenticate(context.Background(), auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + token}}})
			require.NoError(t, err)
			require.Equal(t, auth.OutcomeDeny, decision.Outcome)
			require.Nil(t, principal)
		})
	}
}

func TestStaticUsersBearerRoundTrip(t *testing.T) {
	p := testProvider(t)
	token, _, err := p.IssueSession(context.Background(), "bob")
	require.NoError(t, err)
	principal, decision, err := p.Authenticate(context.Background(), auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + token}}})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeAllow, decision.Outcome)
	assert.Equal(t, "bob", principal.Subject)

}

func TestStaticUsersTokenDomainRejectsNewTokenOnLegacyVerifier(t *testing.T) {
	p := testProvider(t)
	token, _, err := p.IssueSession(context.Background(), "alice")
	require.NoError(t, err)

	claims := &jwt.RegisteredClaims{}
	_, err = jwt.ParseWithClaims(token, claims, func(token *jwt.Token) (any, error) {
		return []byte("secret"), nil
	}, jwt.WithIssuer("gitstore"))
	require.Error(t, err)
	assert.Equal(t, "gitstore/static-users", claims.Issuer)

	principal, decision, err := p.Authenticate(context.Background(), auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + token}}})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeAllow, decision.Outcome)
	assert.Equal(t, "alice", principal.Subject)
}

func TestStaticUsersRejectsLegacyIssuer(t *testing.T) {
	p := testProvider(t)
	now := time.Now()
	legacy, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
		Subject: "alice", Issuer: "gitstore", ID: "legacy-jti",
		IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
	}).SignedString([]byte("secret"))
	require.NoError(t, err)

	principal, decision, err := p.Authenticate(context.Background(), auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + legacy}}})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeChallenge, decision.Outcome)
	assert.Nil(t, principal)
}

func TestStaticUsersAlwaysAppendsTokenDomainWhenConfiguredIssuerAlreadyHasSuffix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.yaml")
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, testUsersYAML(testHumanActorYAML("alice", string(hash))), 0600))
	p, err := New(config.AuthConfig{
		StaticUsers: config.StaticUsersConfig{
			UsersFile: path,
			JWT:       config.JWTConfig{Secret: "secret", Issuer: "gitstore/static-users", TTL: 1 * time.Hour},
		},
	}, zap.NewNop())
	require.NoError(t, err)

	token, _, err := p.IssueSession(context.Background(), "alice")
	require.NoError(t, err)
	claims := &jwt.RegisteredClaims{}
	_, err = jwt.ParseWithClaims(token, claims, func(token *jwt.Token) (any, error) {
		return []byte("secret"), nil
	}, jwt.WithIssuer("gitstore/static-users"))
	require.Error(t, err, "legacy verifier must reject the new provider token")
	assert.Equal(t, "gitstore/static-users/static-users", claims.Issuer)
}

func TestStaticUsersRevocationIsSharedAcrossProviders(t *testing.T) {
	store := newMemoryRevocationStore()
	dir := t.TempDir()
	path := filepath.Join(dir, "users.yaml")
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, testUsersYAML(testHumanActorYAML("alice", string(hash))), 0600))
	cfg := config.AuthConfig{StaticUsers: config.StaticUsersConfig{
		UsersFile: path,
		JWT:       config.JWTConfig{Secret: "secret", Issuer: "gitstore", TTL: 1 * time.Hour},
	}}
	issuer, err := NewWithRevocationStore(cfg, zap.NewNop(), store)
	require.NoError(t, err)
	verifier, err := NewWithRevocationStore(cfg, zap.NewNop(), store)
	require.NoError(t, err)

	token, exp, err := issuer.IssueSession(context.Background(), "alice")
	require.NoError(t, err)
	claims := &jwt.RegisteredClaims{}
	_, _, err = jwt.NewParser().ParseUnverified(token, claims)
	require.NoError(t, err)
	require.NoError(t, issuer.RevokeSession(context.Background(), claims.ID, exp))

	_, decision, err := verifier.Authenticate(context.Background(), auth.AuthRequest{Header: http.Header{"Authorization": {"Bearer " + token}}})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestStaticUsersRefreshRevokesOldTokenThroughNaturalExpiry(t *testing.T) {
	p := testProvider(t)
	oldToken, _, err := p.IssueSession(context.Background(), "alice")
	require.NoError(t, err)
	oldClaims := &jwt.RegisteredClaims{}
	_, _, err = jwt.NewParser().ParseUnverified(oldToken, oldClaims)
	require.NoError(t, err)

	_, _, err = p.RefreshSession(context.Background(), oldToken)
	require.NoError(t, err)
	store := p.revocations.(*memoryRevocationStore)
	store.mu.RLock()
	revokedUntil := store.entries[oldClaims.ID]
	store.mu.RUnlock()
	assert.False(t, revokedUntil.Before(oldClaims.ExpiresAt.Time.Add(2*time.Minute)))
}

func TestStaticUsersConcurrentRefreshIsConsumedOnceAcrossProviders(t *testing.T) {
	store := newMemoryRevocationStore()
	dir := t.TempDir()
	path := filepath.Join(dir, "users.yaml")
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, testUsersYAML(testHumanActorYAML("alice", string(hash))), 0600))
	cfg := config.AuthConfig{StaticUsers: config.StaticUsersConfig{
		UsersFile: path,
		JWT:       config.JWTConfig{Secret: "secret", Issuer: "gitstore", TTL: 1 * time.Hour},
	}}
	first, err := NewWithRevocationStore(cfg, zap.NewNop(), store)
	require.NoError(t, err)
	second, err := NewWithRevocationStore(cfg, zap.NewNop(), store)
	require.NoError(t, err)
	token, _, err := first.IssueSession(context.Background(), "alice")
	require.NoError(t, err)

	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, provider := range []*StaticUsersProvider{first, second} {
		wg.Add(1)
		go func(provider *StaticUsersProvider) {
			defer wg.Done()
			_, _, refreshErr := provider.RefreshSession(context.Background(), token)
			results <- refreshErr
		}(provider)
	}
	wg.Wait()
	close(results)
	var successes, revoked int
	for refreshErr := range results {
		if refreshErr == nil {
			successes++
		} else if assert.ErrorIs(t, refreshErr, auth.ErrTokenRevoked) {
			revoked++
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, 1, revoked)
}

func TestStaticUsersRemovedUserCannotRefresh(t *testing.T) {
	p := testProvider(t)
	token, _, err := p.IssueSession(context.Background(), "alice")
	require.NoError(t, err)
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(p.path, testUsersYAML(testHumanActorYAML("bob", string(hash))), 0600))
	require.NoError(t, p.Reload())

	_, _, err = p.RefreshSession(context.Background(), token)
	require.ErrorIs(t, err, auth.ErrInvalidToken)
}

func TestLoadUsersValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.yaml")
	require.NoError(t, os.WriteFile(path, testUsersYAML(
		"  alice:\n    id: "+testActorID("alice")+"\n    kind: Staff\n    passwordHash: "+testPasswordHash(t)+"\n    fullName: Alice\n    primaryEmail: alice@example.test\n",
		"  alice:\n    id: "+testActorID("alice-duplicate")+"\n    kind: Staff\n    passwordHash: "+testPasswordHash(t)+"\n    fullName: Alice\n    primaryEmail: alice@example.test\n",
	), 0600))
	_, err := loadUsers(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), path)
	assert.Contains(t, err.Error(), "duplicate")
}

func TestStaticUsersExposeConfiguredActorIDsProfilesAndGroups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.yaml")
	hash := testPasswordHash(t)
	require.NoError(t, os.WriteFile(path, testUsersYAML(
		"  alice:\n    id: "+testActorID("alice")+"\n    kind: Staff\n    passwordHash: \""+hash+"\"\n    fullName: Alice Example\n    primaryEmail: alice@example.test\n    groups: [engineering, reviewers]\n",
		"  customer:\n    id: "+testActorID("customer")+"\n    kind: Customer\n    passwordHash: \""+hash+"\"\n    fullName: Customer Example\n    primaryEmail: customer@example.test\n    groups: [partners]\n",
	), 0o600))
	provider, err := NewDirectory(config.StaticUsersConfig{UsersFile: path}, zap.NewNop())
	require.NoError(t, err)

	for _, test := range []struct {
		username string
		id       string
		kind     auth.ProfileKind
		groups   []string
	}{
		{"alice", testActorID("alice"), auth.ProfileStaff, []string{"system:group:engineering", "system:group:reviewers", "system:staff"}},
		{"customer", testActorID("customer"), auth.ProfileCustomer, []string{"system:group:partners", "system:customers"}},
	} {
		for _, lookup := range []string{test.username, test.id} {
			profile, err := provider.GetBySubject(context.Background(), lookup)
			require.NoError(t, err)
			assert.Equal(t, test.username, profile.Subject)
			assert.Equal(t, test.id, profile.Metadata.UID)
			assert.Equal(t, test.username, profile.Username)
			assert.Equal(t, test.kind, profile.Kind)
			require.NotNil(t, profile.Metadata)
			assert.Equal(t, test.id, profile.Metadata.UID)
			groups, err := provider.ListGroups(context.Background(), lookup)
			require.NoError(t, err)
			assert.Equal(t, test.groups, groups)
		}
	}
	found, err := provider.SearchUsers(context.Background(), "alice", 1)
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, "alice", found[0].Subject)
	assert.Equal(t, testActorID("alice"), found[0].Metadata.UID)
	assert.Equal(t, "alice", found[0].Username)
}

func TestLoadLocalServiceAccountsReturnsParsedPublicKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "users.yaml")
	publicPath := filepath.Join(dir, "controller.pem")
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(publicPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600))
	content := "apiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n" +
		"  controller:\n    id: " + testActorID("controller") + "\n    kind: ServiceAccount\n    groups: [automation]\n" +
		"    publicKeys:\n      - kid: controller-key\n        algorithm: Ed25519\n        publicKeyFile: controller.pem\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	provider, err := NewDirectory(config.StaticUsersConfig{UsersFile: path}, zap.NewNop())
	require.NoError(t, err)
	profile, err := provider.GetBySubject(context.Background(), testActorID("controller"))
	require.NoError(t, err)
	assert.Equal(t, auth.ProfileServiceAccount, profile.Kind)
	assert.Equal(t, testActorID("controller"), profile.ServiceAccountUID)
	assert.Equal(t, []string{"system:group:automation", "system:serviceaccounts"}, profile.Groups)
	assert.Empty(t, provider.Usernames(), "ServiceAccounts cannot use static human login credentials")
	account, err := LoadLocalServiceAccounts(path)
	require.NoError(t, err)
	require.Len(t, account, 1)
	assert.Equal(t, "controller", account[0].Name)
	assert.Equal(t, testActorID("controller"), account[0].ID)
	require.Len(t, account[0].PublicKeys, 1)
	assert.Equal(t, "controller-key", account[0].PublicKeys[0].KID)
	assert.Equal(t, "Ed25519", account[0].PublicKeys[0].Algorithm)
	assert.Equal(t, der, account[0].PublicKeys[0].PublicKey)

	// A provider snapshot must not reread files or expose its stored key bytes.
	require.NoError(t, os.Remove(publicPath))
	snapshot := provider.LocalServiceAccounts()
	require.Len(t, snapshot, 1)
	require.Equal(t, der, snapshot[0].PublicKeys[0].PublicKey)
	snapshot[0].PublicKeys[0].PublicKey[0] ^= 0xff
	assert.Equal(t, der, provider.LocalServiceAccounts()[0].PublicKeys[0].PublicKey)
	require.Error(t, provider.Reload())
	assert.Equal(t, der, provider.LocalServiceAccounts()[0].PublicKeys[0].PublicKey)
}

func TestSearchUsersPrioritizesExactHumanUsername(t *testing.T) {
	provider := &StaticUsersProvider{users: map[string]UserEntry{
		"a-alice": {Kind: "ServiceAccount", ID: testActorID("service")},
		"alice-1": {Kind: "Staff", ID: testActorID("other")},
		"alice":   {Kind: "Customer", ID: testActorID("alice")},
	}}
	profiles, err := provider.SearchUsers(t.Context(), "alice", 1)
	require.NoError(t, err)
	require.Len(t, profiles, 1)
	require.Equal(t, "alice", profiles[0].Username)
	require.Equal(t, auth.ProfileCustomer, profiles[0].Kind)
	profiles, err = provider.SearchUsers(t.Context(), "alice", 0)
	require.NoError(t, err)
	require.Len(t, profiles, 3, "unlimited search still includes ServiceAccounts and substrings")
	require.Equal(t, "alice", profiles[0].Username)
}

func TestParseUsersRejectsInvalidVersionFieldsAndKinds(t *testing.T) {
	hash := testPasswordHash(t)
	valid := "apiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n" +
		"  alice:\n    id: " + testActorID("alice") + "\n    kind: Staff\n    passwordHash: " + hash +
		"\n    fullName: Alice\n    primaryEmail: alice@example.test\n"
	for name, input := range map[string]string{
		"legacy":              strings.Replace(valid, "apiVersion: authentication.gitstore.dev/v1beta1", "version: v1", 1),
		"unknown field":       strings.Replace(valid, "    fullName: Alice", "    fullName: Alice\n    admin: true", 1),
		"unsupported kind":    strings.Replace(valid, "kind: Staff", "kind: Operator", 1),
		"invalid group":       strings.Replace(valid, "    primaryEmail: alice@example.test", "    primaryEmail: alice@example.test\n    groups: [system:masters]", 1),
		"missing human field": strings.Replace(valid, "    primaryEmail: alice@example.test\n", "", 1),
		"invalid bcrypt":      strings.Replace(valid, hash, "not-a-bcrypt-hash", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseUsers("users.yaml", []byte(input))
			require.Error(t, err)
		})
	}
}

func TestParseUsersRejectsActorIDCollisions(t *testing.T) {
	id := testActorID("same-id")
	input := testUsersYAML(
		"  alice:\n    id: "+id+"\n    kind: Staff\n    passwordHash: \""+testPasswordHash(t)+"\"\n    fullName: Alice\n    primaryEmail: alice@example.test\n",
		"  bob:\n    id: "+id+"\n    kind: Customer\n    passwordHash: \""+testPasswordHash(t)+"\"\n    fullName: Bob\n    primaryEmail: bob@example.test\n",
	)
	_, err := parseUsers("users.yaml", input)
	require.ErrorContains(t, err, "shared")
}
