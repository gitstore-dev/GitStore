// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package serviceaccountassertion

import (
	"crypto/x509"
	"encoding/pem"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountjwt"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestAssertionRejectsIssuerKeyDuringRotation(t *testing.T) {
	active, _ := generateEd25519Keypair(t)
	old, oldDER := generateEd25519Keypair(t)
	distinct, distinctDER := generateEd25519Keypair(t)
	encode := func(key any) string {
		der, err := x509.MarshalPKCS8PrivateKey(key)
		require.NoError(t, err)
		return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	}
	sa := testServiceAccount("manager", "uid-1", "key-1", oldDER)
	store := &stubLookup{accounts: map[string]*datastore.ServiceAccount{"manager": sa}}
	issuer, err := serviceaccountjwt.New(config.ServiceAccountConfig{SigningKey: encode(active) + encode(old)}, store, zap.NewNop())
	require.NoError(t, err)
	defer issuer.Shutdown()
	assertion := newTestProvider(t, store)
	assertion.SetIssuerKeyChecker(issuer)
	subject := datastore.ServiceAccountSubject(sa.Name)
	token := signAssertion(t, old, "key-1", assertionTyp, validAssertionClaims(subject, sa.UID))
	_, decision, err := assertion.Authenticate(t.Context(), bearerRequest(token))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeDeny, decision.Outcome)
	require.Contains(t, decision.Reason, "must differ")

	sa.PublicKeys[0].PublicKey = distinctDER
	token = signAssertion(t, distinct, "key-1", assertionTyp, validAssertionClaims(subject, sa.UID))
	_, decision, err = assertion.Authenticate(t.Context(), bearerRequest(token))
	require.NoError(t, err)
	require.Equal(t, auth.OutcomeAllow, decision.Outcome)
}
