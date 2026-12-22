// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"
)

const (
	ProductCursorShardCount = 64
	// ProductCursorSchemaGeneration identifies the Product listing cursor contract.
	ProductCursorSchemaGeneration uint64 = 2
	productCursorVersion                 = 1
	maxProductCursorSize                 = 16 << 10
)

var ErrProductCursorKeyUnavailable = errors.New("datastore: Product cursor signing key unavailable")

// ProductCursorKeyProvider supplies stable, datastore-owned Product cursor key material.
type ProductCursorKeyProvider interface {
	ProductCursorKey(context.Context) ([]byte, error)
}

// ProductCursorScope identifies the listing contract to which a cursor belongs.
// An empty NamespaceUID explicitly denotes a global listing.
type ProductCursorScope struct {
	SchemaGeneration uint64
	NamespaceUID     string
}

// ProductShardPosition is the last stable (creation timestamp, UID) key read
// from one Product listing shard.
type ProductShardPosition struct {
	Shard             uint8
	CreationTimestamp time.Time
	UID               string
	Inclusive         bool
}

type productCursorPayload struct {
	Version          int                     `json:"v"`
	SchemaGeneration uint64                  `json:"g"`
	NamespaceUID     string                  `json:"n"`
	Positions        []productCursorPosition `json:"p"`
}

type productCursorPosition struct {
	Shard             uint8     `json:"s"`
	CreationTimestamp time.Time `json:"t"`
	UID               string    `json:"u"`
	Inclusive         bool      `json:"i,omitempty"`
}

// ProductCursorCodec signs bounded Product continuation state. The key must be
// stable datastore-owned secret material; this codec never creates a fallback
// key or derives one from application configuration.
type ProductCursorCodec struct {
	signingKey []byte
}

// NewProductCursorCodec requires at least 256 bits of stable secret key
// material. Callers must obtain it from their datastore key provider.
func NewProductCursorCodec(key []byte) (*ProductCursorCodec, error) {
	if len(key) < sha256.Size {
		return nil, ErrProductCursorKeyUnavailable
	}
	// Derive a purpose-specific HMAC key so cursor signing does not reuse the
	// datastore key directly with other cryptographic operations.
	derivation := hmac.New(sha256.New, key)
	_, _ = derivation.Write([]byte("gitstore/product-listing-cursor/signing-key/v1"))
	return &ProductCursorCodec{signingKey: derivation.Sum(nil)}, nil
}

// Encode serializes and signs the cursor state for its explicit scope.
func (c *ProductCursorCodec) Encode(scope ProductCursorScope, positions []ProductShardPosition) (string, error) {
	if c == nil || len(c.signingKey) != sha256.Size {
		return "", ErrProductCursorKeyUnavailable
	}
	payload, err := canonicalProductCursorPayload(scope, positions)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", ErrInvalidArgument
	}
	if len(raw) > maxProductCursorSize {
		return "", ErrInvalidArgument
	}
	signature := c.sign(raw)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// Decode verifies the signature and rejects cursors from any other namespace,
// or schema generation. The same cursor can be used as either bound.
func (c *ProductCursorCodec) Decode(encoded string, expected ProductCursorScope) ([]ProductShardPosition, error) {
	if c == nil || len(c.signingKey) != sha256.Size {
		return nil, ErrProductCursorKeyUnavailable
	}
	if len(encoded) == 0 || len(encoded) > maxProductCursorSize*2 {
		return nil, ErrInvalidArgument
	}
	parts := bytes.Split([]byte(encoded), []byte{'.'})
	if len(parts) != 2 {
		return nil, ErrInvalidArgument
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(string(parts[0]))
	if err != nil || len(raw) == 0 || len(raw) > maxProductCursorSize {
		return nil, ErrInvalidArgument
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(string(parts[1]))
	if err != nil || len(signature) != sha256.Size || !hmac.Equal(signature, c.sign(raw)) {
		return nil, ErrInvalidArgument
	}

	var payload productCursorPayload
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&payload) != nil {
		return nil, ErrInvalidArgument
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, ErrInvalidArgument
	}
	positions := make([]ProductShardPosition, len(payload.Positions))
	for i, position := range payload.Positions {
		positions[i] = ProductShardPosition(position)
	}
	canonical, err := canonicalProductCursorPayload(ProductCursorScope{
		SchemaGeneration: payload.SchemaGeneration,
		NamespaceUID:     payload.NamespaceUID,
	}, positions)
	if err != nil || payload.Version != productCursorVersion ||
		payload.SchemaGeneration != expected.SchemaGeneration ||
		payload.NamespaceUID != expected.NamespaceUID {
		return nil, ErrInvalidArgument
	}
	canonicalRaw, err := json.Marshal(canonical)
	if err != nil || !bytes.Equal(raw, canonicalRaw) {
		return nil, ErrInvalidArgument
	}
	return positions, nil
}

func (c *ProductCursorCodec) sign(payload []byte) []byte {
	mac := hmac.New(sha256.New, c.signingKey)
	_, _ = mac.Write([]byte("gitstore/product-listing-cursor/v1\x00"))
	_, _ = mac.Write(payload)
	return mac.Sum(nil)
}

func canonicalProductCursorPayload(scope ProductCursorScope, positions []ProductShardPosition) (productCursorPayload, error) {
	namespaceUID := scope.NamespaceUID
	if namespaceUID != "" {
		canonicalUID, err := canonicalProductUID(namespaceUID)
		if err != nil || canonicalUID != namespaceUID {
			return productCursorPayload{}, ErrInvalidArgument
		}
	}
	if scope.SchemaGeneration == 0 ||
		len(positions) == 0 || len(positions) > ProductCursorShardCount {
		return productCursorPayload{}, ErrInvalidArgument
	}
	canonicalPositions := make([]productCursorPosition, len(positions))
	previousShard := -1
	for i, position := range positions {
		uid, err := canonicalProductUID(position.UID)
		if err != nil || int(position.Shard) >= ProductCursorShardCount ||
			int(position.Shard) <= previousShard || position.CreationTimestamp.IsZero() {
			return productCursorPayload{}, ErrInvalidArgument
		}
		previousShard = int(position.Shard)
		canonicalPositions[i] = productCursorPosition{
			Shard:             position.Shard,
			CreationTimestamp: position.CreationTimestamp.UTC(),
			UID:               uid,
			Inclusive:         position.Inclusive,
		}
	}
	return productCursorPayload{
		Version:          productCursorVersion,
		SchemaGeneration: scope.SchemaGeneration,
		NamespaceUID:     namespaceUID,
		Positions:        canonicalPositions,
	}, nil
}

func canonicalProductUID(value string) (string, error) {
	parsed, err := uuid.Parse(value)
	if err != nil {
		return "", ErrInvalidArgument
	}
	return parsed.String(), nil
}
