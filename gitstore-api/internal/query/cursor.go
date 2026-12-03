// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package query

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
)

// SealCursor authenticates and hides continuation positions, which may include
// unauthorized candidate IDs. Keys are stable datastore-owned random material;
// no process-local fallback or application authentication key is used.
func SealCursor(key []byte, purpose string, value any) (string, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(g.Seal(nonce, nonce, plain, []byte(purpose))), nil
}
func OpenCursor(key []byte, purpose, encoded string, value any) error {
	if len(encoded) > 4096 {
		return invalid("QUERY_CURSOR_INVALID")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return invalid("QUERY_CURSOR_INVALID")
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		return err
	}
	if len(raw) < g.NonceSize() {
		return invalid("QUERY_CURSOR_INVALID")
	}
	plain, err := g.Open(nil, raw[:g.NonceSize()], raw[g.NonceSize():], []byte(purpose))
	if err != nil || json.Unmarshal(plain, value) != nil {
		return invalid("QUERY_CURSOR_INVALID")
	}
	return nil
}
