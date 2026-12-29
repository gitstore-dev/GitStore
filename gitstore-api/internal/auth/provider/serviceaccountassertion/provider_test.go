// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package serviceaccountassertion

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/nodeid"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// generateEd25519Keypair returns an Ed25519 private key plus the DER-encoded
// (PKIX) public key bytes matching datastore.ServiceAccountPublicKey's
// "raw public key bytes (PEM-decoded at load, stored decoded)" contract.
func generateEd25519Keypair(t *testing.T) (ed25519.PrivateKey, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(pub)
	require.NoError(t, err)
	return priv, der
}

func generateECDSAP256Keypair(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	require.NoError(t, err)
	return priv, der
}

type stubLookup struct {
	accounts     map[string]*datastore.ServiceAccount // keyed by "name"
	err          error
	replayErr    error
	replayMu     sync.Mutex
	replayedJTIs map[string]time.Time
}

func (s *stubLookup) GetServiceAccountBySubject(_ context.Context, name string) (*datastore.ServiceAccount, error) {
	if s.err != nil {
		return nil, s.err
	}
	sa, ok := s.accounts[name]
	if !ok {
		return nil, datastore.ErrNotFound
	}
	return sa, nil
}

func (s *stubLookup) TryConsumeServiceAccountAssertion(_ context.Context, jtiDigest string, expiresAt time.Time) (bool, error) {
	if s.replayErr != nil {
		return false, s.replayErr
	}
	s.replayMu.Lock()
	defer s.replayMu.Unlock()
	if s.replayedJTIs == nil {
		s.replayedJTIs = make(map[string]time.Time)
	}
	if previousExpiry, replayed := s.replayedJTIs[jtiDigest]; replayed && previousExpiry.After(time.Now()) {
		return false, nil
	}
	s.replayedJTIs[jtiDigest] = expiresAt
	return true, nil
}

func newTestProvider(t *testing.T, store ServiceAccountStore) *Provider {
	t.Helper()
	p, err := New(config.ServiceAccountConfig{
		AssertionAudience: "gitstore-api/serviceaccount-token",
		ClockSkew:         2 * time.Minute,
	}, store, zap.NewNop())
	require.NoError(t, err)
	return p
}

func bearerRequest(token string) auth.AuthRequest {
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	return auth.AuthRequest{Header: h}
}

// signAssertion signs claims with priv using the EdDSA method, sets the
// typ/kid protected headers, and returns the compact JWT.
func signAssertion(t *testing.T, priv ed25519.PrivateKey, kid string, typ string, claims assertionClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	if typ != "" {
		tok.Header["typ"] = typ
	}
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	require.NoError(t, err)
	return signed
}

// validAssertionClaims returns claims satisfying every check in
// data-model.md §3 for the given subject/uid, valid for the caller to
// mutate specific fields for negative-path tests.
func validAssertionClaims(subject, uid string) assertionClaims {
	now := time.Now()
	return assertionClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    subject,
			Subject:   subject,
			Audience:  jwt.ClaimStrings{"gitstore-api/serviceaccount-token"},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(30 * time.Second)),
			ID:        "jti-" + subject,
		},
		ServiceAccountUID: nodeid.Encode("ServiceAccount", uid),
	}
}

func testServiceAccount(name, uid, kid string, pubDER []byte) *datastore.ServiceAccount {
	return &datastore.ServiceAccount{
		UID:      uid,
		Name:     name,
		Disabled: false,
		PublicKeys: []datastore.ServiceAccountPublicKey{
			{KeyID: kid, Algorithm: "Ed25519", PublicKey: pubDER, EnrolledAt: time.Now()},
		},
	}
}

func TestServiceAccountAssertion_RoundTrip_Allow(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("gitstore-controller-manager")
	sa := testServiceAccount("gitstore-controller-manager", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"gitstore-controller-manager": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-1"))

	principal, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	require.NotNil(t, principal)
	assert.Equal(t, subject, principal.Subject)
	assert.Equal(t, providerName, principal.AuthMethod)
	assert.Equal(t, sa.UID, principal.ServiceAccountUID)
}

func TestServiceAccountAssertionRejectsNonOpaqueOrWrongKindUID(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("manager")
	sa := testServiceAccount("manager", "f56ad288-e5c8-4e51-9ba9-661dd6003bba", "key-1", pubDER)
	p := newTestProvider(t, &stubLookup{accounts: map[string]*datastore.ServiceAccount{"manager": sa}})
	for _, uid := range []string{sa.UID, nodeid.Encode("Product", sa.UID), nodeid.Encode("ServiceAccount", "other")} {
		claims := validAssertionClaims(subject, sa.UID)
		claims.ServiceAccountUID = uid
		token := signAssertion(t, priv, "key-1", assertionTyp, claims)
		principal, decision, err := p.Authenticate(t.Context(), bearerRequest(token))
		require.NoError(t, err)
		require.Nil(t, principal)
		require.Equal(t, auth.OutcomeDeny, decision.Outcome)
	}
}

func TestServiceAccountAssertion_NoBearerToken_Challenge(t *testing.T) {
	p := newTestProvider(t, &stubLookup{})
	_, decision, err := p.Authenticate(context.Background(), bearerRequest(""))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeChallenge, decision.Outcome)
}

func TestServiceAccountAssertionRejectsLegacySubject(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	sa := testServiceAccount("manager", "uid", "key", pubDER)
	p := newTestProvider(t, &stubLookup{accounts: map[string]*datastore.ServiceAccount{"manager": sa}})
	for _, subject := range []string{"serviceaccount:controllers:manager", "serviceaccount:manager", "system:serviceaccount:ns:manager", "system:api"} {
		token := signAssertion(t, priv, "key", assertionTyp, validAssertionClaims(subject, "uid"))
		principal, decision, err := p.Authenticate(t.Context(), bearerRequest(token))
		require.NoError(t, err)
		require.Nil(t, principal)
		require.Equal(t, auth.OutcomeDeny, decision.Outcome)
	}
}

func TestServiceAccountAssertion_WrongTyp_Challenge(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "key-1", "some-other-typ", validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeChallenge, decision.Outcome)
}

func TestServiceAccountAssertion_MissingTyp_Challenge(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "key-1", "", validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeChallenge, decision.Outcome)
}

func TestServiceAccountAssertion_AccountNotFound_Deny(t *testing.T) {
	priv, _ := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("ghost")
	p := newTestProvider(t, &stubLookup{})

	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_DisabledAccount_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	sa.Disabled = true
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_DeletedAccount_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	now := time.Now()
	sa.DeletionTimestamp = &now
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_UIDMismatch_UntrustedClaim_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-current", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	// The untrusted peek's sa_uid doesn't match the current record — must
	// be denied before signature verification even runs.
	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-stale"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_UnknownKID_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "no-such-key", assertionTyp, validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_BadSignature_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	otherPriv, _ := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	// Signed with a DIFFERENT private key than the enrolled public key.
	token := signAssertion(t, otherPriv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-1"))
	_ = priv

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_WrongAudience_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	claims.Audience = jwt.ClaimStrings{"some-other-audience"}
	token := signAssertion(t, priv, "key-1", assertionTyp, claims)

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_IssuerNotSubject_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	claims.Issuer = "not-the-subject"
	token := signAssertion(t, priv, "key-1", assertionTyp, claims)

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_SubjectNotIssuer_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	claims.Issuer = subject
	claims.Subject = "system:serviceaccount:someone-else"
	token := signAssertion(t, priv, "key-1", assertionTyp, claims)

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_Expired_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	claims.IssuedAt = jwt.NewNumericDate(time.Now().Add(-time.Hour))
	claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Hour + 30*time.Second))
	token := signAssertion(t, priv, "key-1", assertionTyp, claims)

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_LifetimeExceeds60s_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	claims.IssuedAt = jwt.NewNumericDate(time.Now())
	// exp-iat = 5 minutes, well beyond the 60s bound, but still "not
	// expired" from the library's own leeway-based exp check — this
	// exercises this provider's manual lifetime check specifically.
	claims.ExpiresAt = jwt.NewNumericDate(time.Now().Add(5 * time.Minute))
	token := signAssertion(t, priv, "key-1", assertionTyp, claims)

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_IssuedAtBeyondClockSkew_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	claims.IssuedAt = jwt.NewNumericDate(time.Now().Add(3 * time.Minute))
	claims.ExpiresAt = jwt.NewNumericDate(claims.IssuedAt.Time.Add(30 * time.Second))
	token := signAssertion(t, priv, "key-1", assertionTyp, claims)

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_MissingJTI_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	claims.ID = ""
	token := signAssertion(t, priv, "key-1", assertionTyp, claims)

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_ReplayedJTI_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := testServiceAccount("x", "uid-1", "key-1", pubDER)
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)

	// Second use of the exact same assertion (same jti) must be denied —
	// this is the authoritative single-use replay control.
	_, decision, err = p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_ReplayAcrossProvidersSharingDatastore_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("gitstore-controller-manager")
	const serviceAccountUID = "00000000-0000-0000-0000-000000000002"
	sa := testServiceAccount("gitstore-controller-manager", serviceAccountUID, "key-1", pubDER)
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.CreateServiceAccount(context.Background(), sa))

	first := newTestProvider(t, store)
	second := newTestProvider(t, store)
	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, serviceAccountUID))

	type result struct {
		decision auth.Decision
		err      error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for _, provider := range []*Provider{first, second} {
		go func(p *Provider) {
			<-start
			_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
			results <- result{decision: decision, err: err}
		}(provider)
	}
	close(start)

	allows := 0
	for range 2 {
		result := <-results
		require.NoError(t, result.err)
		if result.decision.Outcome == auth.OutcomeAllow {
			allows++
			continue
		}
		assert.Equal(t, auth.OutcomeDeny, result.decision.Outcome)
	}
	assert.Equal(t, 1, allows, "exactly one provider may consume a shared assertion")
}

func TestServiceAccountAssertion_ECDSAP256_RoundTrip_Allow(t *testing.T) {
	priv, pubDER := generateECDSAP256Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := &datastore.ServiceAccount{
		UID:  "uid-1",
		Name: "x",
		PublicKeys: []datastore.ServiceAccountPublicKey{
			{KeyID: "key-1", Algorithm: "ECDSA-P256", PublicKey: pubDER, EnrolledAt: time.Now()},
		},
	}
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	claims := validAssertionClaims(subject, "uid-1")
	tok := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	tok.Header["typ"] = assertionTyp
	tok.Header["kid"] = "key-1"
	token, err := tok.SignedString(priv)
	require.NoError(t, err)

	principal, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
	assert.Equal(t, subject, principal.Subject)
}

func TestServiceAccountAssertion_AlgorithmMismatchWithEnrollment_Deny(t *testing.T) {
	priv, pubDER := generateEd25519Keypair(t)
	subject := datastore.ServiceAccountSubject("x")
	sa := &datastore.ServiceAccount{
		UID:  "uid-1",
		Name: "x",
		PublicKeys: []datastore.ServiceAccountPublicKey{
			// Mislabeled: the key bytes are Ed25519 but Algorithm claims ECDSA-P256.
			{KeyID: "key-1", Algorithm: "ECDSA-P256", PublicKey: pubDER, EnrolledAt: time.Now()},
		},
	}
	lookup := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"x": sa}}
	p := newTestProvider(t, lookup)

	token := signAssertion(t, priv, "key-1", assertionTyp, validAssertionClaims(subject, "uid-1"))

	_, decision, err := p.Authenticate(context.Background(), bearerRequest(token))
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)
}

func TestServiceAccountAssertion_RevokeSession_NotSupported(t *testing.T) {
	p := newTestProvider(t, &stubLookup{})
	err := p.RevokeSession(context.Background(), "jti", time.Now())
	assert.ErrorIs(t, err, auth.ErrNotSupported)
}

func TestServiceAccountAssertion_RefreshSession_NotSupported(t *testing.T) {
	p := newTestProvider(t, &stubLookup{})
	_, _, err := p.RefreshSession(context.Background(), "irrelevant")
	assert.ErrorIs(t, err, auth.ErrNotSupported)
}

func TestServiceAccountAssertion_IssueSession_NotSupported(t *testing.T) {
	p := newTestProvider(t, &stubLookup{})
	_, _, err := p.IssueSession(context.Background(), "irrelevant")
	assert.ErrorIs(t, err, auth.ErrNotSupported)
}

func TestServiceAccountAssertion_Capabilities(t *testing.T) {
	p := newTestProvider(t, &stubLookup{})
	caps := p.Capabilities()
	assert.NotZero(t, caps&auth.CapAuthenticate)
	assert.Zero(t, caps&auth.CapIssueSession)
	assert.Zero(t, caps&auth.CapIntrospect)
}
