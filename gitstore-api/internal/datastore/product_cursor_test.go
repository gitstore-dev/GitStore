// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/observability/observabilitytest"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestProductCursorCapacityFixtureMatchesCodec(t *testing.T) {
	codec, err := NewProductCursorCodec(make([]byte, 32))
	require.NoError(t, err)
	scope := ProductCursorScope{SchemaGeneration: ProductCursorSchemaGeneration, NamespaceUID: "00000000-0000-0000-0000-000000000001"}
	created := time.Date(2026, 12, 14, 17, 30, 45, 123456789, time.UTC)
	positions := make([]ProductShardPosition, ProductCursorShardCount)
	for i := range positions {
		positions[i] = ProductShardPosition{Shard: uint8(i), CreationTimestamp: created, UID: "00000000-0000-0000-0000-000000000002"}
	}
	cursor, err := codec.Encode(scope, positions)
	require.NoError(t, err)
	fixture, err := os.ReadFile("../../../tests/capacity/fixtures/product-cursor-64.txt")
	require.NoError(t, err)
	require.Equal(t, cursor, strings.TrimSpace(string(fixture)))
}

func TestProductCursorCodecRoundTripsVersionedShardPositions(t *testing.T) {
	codec, err := NewProductCursorCodec(make([]byte, 32))
	require.NoError(t, err)
	scope := ProductCursorScope{
		SchemaGeneration: 7,
		NamespaceUID:     "00000000-0000-0000-0000-000000000001",
	}
	created := time.Date(2026, 12, 14, 18, 30, 45, 123456789, time.FixedZone("local", 3600))
	positions := []ProductShardPosition{
		{Shard: 2, CreationTimestamp: created, UID: "00000000-0000-0000-0000-000000000002"},
		{Shard: 63, CreationTimestamp: created, UID: "00000000-0000-0000-0000-000000000003"},
	}

	encoded, err := codec.Encode(scope, positions)
	require.NoError(t, err)
	parts := strings.Split(encoded, ".")
	require.Len(t, parts, 2)
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	var wire struct {
		Version          int                     `json:"v"`
		SchemaGeneration uint64                  `json:"g"`
		NamespaceUID     string                  `json:"n"`
		Positions        []productCursorPosition `json:"p"`
	}
	require.NoError(t, json.Unmarshal(payloadBytes, &wire))
	require.Equal(t, productCursorVersion, wire.Version)
	require.Equal(t, scope.SchemaGeneration, wire.SchemaGeneration)
	require.Equal(t, scope.NamespaceUID, wire.NamespaceUID)
	require.Len(t, wire.Positions, 2)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(payloadBytes, &fields))
	require.Len(t, fields, 4)
	require.Contains(t, fields, "v")
	require.Contains(t, fields, "g")
	require.Contains(t, fields, "n")
	require.Contains(t, fields, "p")

	decoded, err := codec.Decode(encoded, scope)
	require.NoError(t, err)
	require.Equal(t, uint8(2), decoded[0].Shard)
	require.Equal(t, uint8(63), decoded[1].Shard)
	require.Equal(t, created.UTC(), decoded[0].CreationTimestamp)
	require.Equal(t, positions[0].UID, decoded[0].UID)
	require.Equal(t, positions[1].UID, decoded[1].UID)
}

func TestProductCursorCodecRejectsWrongScopeAndGeneration(t *testing.T) {
	codec, err := NewProductCursorCodec(make([]byte, 32))
	require.NoError(t, err)
	scope := ProductCursorScope{
		SchemaGeneration: 1,
		NamespaceUID:     "00000000-0000-0000-0000-000000000010",
	}
	encoded, err := codec.Encode(scope, []ProductShardPosition{{
		Shard: 0, CreationTimestamp: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC),
		UID: "00000000-0000-0000-0000-000000000020",
	}})
	require.NoError(t, err)

	for _, expected := range []ProductCursorScope{
		{SchemaGeneration: 2, NamespaceUID: scope.NamespaceUID},
		{SchemaGeneration: scope.SchemaGeneration, NamespaceUID: "00000000-0000-0000-0000-000000000011"},
	} {
		_, err := codec.Decode(encoded, expected)
		require.ErrorIs(t, err, ErrInvalidArgument)
	}
}

func TestProductCursorCodecGlobalScopeIsolation(t *testing.T) {
	codec, err := NewProductCursorCodec(make([]byte, 32))
	require.NoError(t, err)
	global := ProductCursorScope{SchemaGeneration: 1}
	namespaced := global
	namespaced.NamespaceUID = "00000000-0000-0000-0000-000000000010"
	positions := []ProductShardPosition{{
		Shard: 0, CreationTimestamp: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC),
		UID: "00000000-0000-0000-0000-000000000020",
	}}
	token, err := codec.Encode(global, positions)
	require.NoError(t, err)
	decoded, err := codec.Decode(token, global)
	require.NoError(t, err)
	require.Equal(t, positions, decoded)
	_, err = codec.Decode(token, namespaced)
	require.ErrorIs(t, err, ErrInvalidArgument)
	token, err = codec.Encode(namespaced, positions)
	require.NoError(t, err)
	_, err = codec.Decode(token, global)
	require.ErrorIs(t, err, ErrInvalidArgument)
}

func TestProductCursorCodecRejectsTamperingAndMalformedTokens(t *testing.T) {
	codec, err := NewProductCursorCodec(make([]byte, 32))
	require.NoError(t, err)
	scope := ProductCursorScope{
		SchemaGeneration: 1,
		NamespaceUID:     "00000000-0000-0000-0000-000000000010",
	}
	encoded, err := codec.Encode(scope, []ProductShardPosition{{
		Shard: 7, CreationTimestamp: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC),
		UID: "00000000-0000-0000-0000-000000000020",
	}})
	require.NoError(t, err)

	wrongKey, err := NewProductCursorCodec([]byte(strings.Repeat("x", 32)))
	require.NoError(t, err)
	_, err = wrongKey.Decode(encoded, scope)
	require.ErrorIs(t, err, ErrInvalidArgument)

	tampered := []byte(encoded)
	tampered[len(tampered)-1] ^= 1
	_, err = codec.Decode(string(tampered), scope)
	require.ErrorIs(t, err, ErrInvalidArgument)

	parts := strings.Split(encoded, ".")
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	withDirection := []byte(strings.Replace(string(raw), `"p":`, `"d":"forward","p":`, 1))
	directionToken := base64.RawURLEncoding.EncodeToString(withDirection) + "." + base64.RawURLEncoding.EncodeToString(codec.sign(withDirection))
	_, err = codec.Decode(directionToken, scope)
	require.ErrorIs(t, err, ErrInvalidArgument)

	for _, malformed := range []string{
		"",
		"not-a-cursor",
		".",
		strings.Repeat("a", maxProductCursorSize*2+1),
		base64.RawURLEncoding.EncodeToString([]byte(`{"v":99}`)) + "." + strings.Repeat("A", 43),
	} {
		_, err := codec.Decode(malformed, scope)
		require.ErrorIs(t, err, ErrInvalidArgument, malformed)
	}
}

func TestProductCursorCodecBoundsAndValidatesShardPositions(t *testing.T) {
	codec, err := NewProductCursorCodec(make([]byte, 32))
	require.NoError(t, err)
	scope := ProductCursorScope{
		SchemaGeneration: 1,
		NamespaceUID:     "00000000-0000-0000-0000-000000000010",
	}
	position := func(shard uint8, uid string) ProductShardPosition {
		return ProductShardPosition{
			Shard: shard, CreationTimestamp: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC), UID: uid,
		}
	}
	validUID := "00000000-0000-0000-0000-000000000020"
	allShards := make([]ProductShardPosition, ProductCursorShardCount)
	for i := range allShards {
		allShards[i] = position(uint8(i), validUID)
	}
	token, err := codec.Encode(scope, allShards)
	require.NoError(t, err)
	decoded, err := codec.Decode(token, scope)
	require.NoError(t, err)
	require.Equal(t, allShards, decoded)

	invalidStates := [][]ProductShardPosition{
		nil,
		{position(0, validUID), position(0, "00000000-0000-0000-0000-000000000021")},
		{position(1, validUID), position(0, "00000000-0000-0000-0000-000000000021")},
		{position(0, "not-a-uuid")},
		{{Shard: 0, UID: validUID}},
	}
	tooMany := make([]ProductShardPosition, ProductCursorShardCount+1)
	for i := range tooMany {
		tooMany[i] = position(uint8(i%ProductCursorShardCount), validUID)
	}
	invalidStates = append(invalidStates, tooMany)
	for _, positions := range invalidStates {
		_, err := codec.Encode(scope, positions)
		require.ErrorIs(t, err, ErrInvalidArgument)
	}
	for _, invalidScope := range []ProductCursorScope{
		{NamespaceUID: scope.NamespaceUID},
		{SchemaGeneration: 1, NamespaceUID: " "},
		{SchemaGeneration: 1, NamespaceUID: "00000000000000000000000000000010"},
		{SchemaGeneration: 1, NamespaceUID: "not-a-uuid"},
	} {
		_, err := codec.Encode(invalidScope, []ProductShardPosition{position(0, validUID)})
		require.ErrorIs(t, err, ErrInvalidArgument)
	}
}

func TestProductCursorCodecRequiresStableSecretKey(t *testing.T) {
	_, err := NewProductCursorCodec(make([]byte, 31))
	require.True(t, errors.Is(err, ErrProductCursorKeyUnavailable))
}

type productCursorTestProvider struct {
	Datastore
	key func(context.Context) ([]byte, error)
}

func (p productCursorTestProvider) ProductCursorKey(ctx context.Context) ([]byte, error) {
	return p.key(ctx)
}

func TestInstrumentedProductCursorKey(t *testing.T) {
	registry := prometheus.NewRegistry()
	meter := observabilitytest.Meter(t, registry, "gitstore/datastore")
	type contextKey struct{}
	ctx := context.WithValue(context.Background(), contextKey{}, "request")
	expected := make([]byte, 32)
	expected[0] = 42
	providerErr := errors.New("provider unavailable")
	provider := productCursorTestProvider{key: func(got context.Context) ([]byte, error) {
		require.Same(t, ctx, got)
		return expected, nil
	}}
	wrapped := NewInstrumentedDatastoreWithMeter(provider, "test", zap.NewNop(), meter).(ProductCursorKeyProvider)
	key, err := wrapped.ProductCursorKey(ctx)
	require.NoError(t, err)
	require.Equal(t, expected, key)

	provider.key = func(got context.Context) ([]byte, error) {
		require.Same(t, ctx, got)
		return nil, providerErr
	}
	wrapped = NewInstrumentedDatastoreWithMeter(provider, "test", zap.NewNop(), meter).(ProductCursorKeyProvider)
	key, err = wrapped.ProductCursorKey(ctx)
	require.Nil(t, key)
	require.ErrorIs(t, err, providerErr)

	wrapped = NewInstrumentedDatastoreWithMeter(struct{ Datastore }{}, "test", zap.NewNop(), meter).(ProductCursorKeyProvider)
	key, err = wrapped.ProductCursorKey(ctx)
	require.Nil(t, key)
	require.ErrorIs(t, err, ErrProductCursorKeyUnavailable)
	require.Equal(t, 2.0, observabilitytest.Value(t, registry, "gitstore_datastore_operation_errors_total",
		map[string]string{"backend": "test", "operation": "ProductCursorKey"}))
}
