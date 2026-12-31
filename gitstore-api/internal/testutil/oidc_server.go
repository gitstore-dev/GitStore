// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package testutil

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/oidcjwt"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
)

type OIDCIssuer struct {
	Server *httptest.Server
	key    *rsa.PrivateKey
}

func NewOIDCIssuer(t testing.TB) *OIDCIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	issuer := &OIDCIssuer{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer.Server.URL, "jwks_uri": issuer.Server.URL + "/keys",
			"authorization_endpoint":                issuer.Server.URL + "/authorize",
			"token_endpoint":                        issuer.Server.URL + "/token",
			"grant_types_supported":                 []string{"authorization_code"},
			"response_types_supported":              []string{"code"},
			"scopes_supported":                      []string{"openid"},
			"token_endpoint_auth_methods_supported": []string{"none"},
			"code_challenge_methods_supported":      []string{"S256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "test-key",
				"n": base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes()),
			}},
		})
	})
	issuer.Server = httptest.NewServer(mux)
	t.Cleanup(issuer.Server.Close)
	return issuer
}

func (i *OIDCIssuer) Provider(t testing.TB, audience string) *oidcjwt.OIDCJWTProvider {
	t.Helper()
	provider, err := oidcjwt.New(context.Background(), config.OIDCConfig{
		IssuerURI: i.Server.URL, Audience: audience,
	}, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func (i *OIDCIssuer) Token(t testing.TB, audience string) string {
	t.Helper()
	return i.TokenForSubject(t, audience, "oidc-user")
}

func (i *OIDCIssuer) TokenForSubject(t testing.TB, audience, subject string) string {
	t.Helper()
	now := time.Now()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss": i.Server.URL, "sub": subject, "aud": audience,
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	token.Header["kid"] = "test-key"
	raw, err := token.SignedString(i.key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
