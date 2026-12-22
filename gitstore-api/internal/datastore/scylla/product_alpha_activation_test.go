// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/stretchr/testify/require"
)

type productAlphaActivationTestStore struct {
	mu        sync.Mutex
	marker    []byte
	nonempty  bool
	schemaErr error
	readErr   error
}

func (s *productAlphaActivationTestStore) validateSchema(context.Context) error { return s.schemaErr }

func (s *productAlphaActivationTestStore) read(context.Context) ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.marker...), s.marker != nil, s.readErr
}

func (s *productAlphaActivationTestStore) insert(_ context.Context, marker []byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.marker != nil {
		return false, nil
	}
	s.marker = append([]byte(nil), marker...)
	return true, nil
}

func TestProductAlphaActivationRequiresValidKeyspace(t *testing.T) {
	require.NoError(t, validateProductAlphaActivation(config.ScyllaConfig{Keyspace: "gitstore"}))
	for _, keyspace := range []string{"", "GitStore", "has-dash", "0invalid", strings.Repeat("a", 49)} {
		t.Run(keyspace, func(t *testing.T) {
			require.Error(t, validateProductAlphaActivation(config.ScyllaConfig{Keyspace: keyspace}))
		})
	}
}

func TestProductAlphaActivationRejectsInvalidSchemaBeforeMarker(t *testing.T) {
	cfg := config.ScyllaConfig{Keyspace: "gitstore_v3"}
	store := &productAlphaActivationTestStore{schemaErr: errors.New("missing birth identity")}
	require.ErrorIs(t, coordinateProductAlphaActivation(t.Context(), store, cfg), store.schemaErr)
	require.Nil(t, store.marker)
}

func TestProductAlphaActivationAutomaticallyMarksPopulatedKeyspace(t *testing.T) {
	ctx := t.Context()
	cfg := config.ScyllaConfig{Keyspace: "gitstore_v3"}
	store := &productAlphaActivationTestStore{nonempty: true}
	require.NoError(t, coordinateProductAlphaActivation(ctx, store, cfg))
	marker, err := decodeProductAlphaMarker(store.marker)
	require.NoError(t, err)
	require.Equal(t, productAlphaCoordinatedMode, marker.Mode)
	require.Equal(t, cfg.Keyspace, marker.Active)
	require.Equal(t, productAlphaProtocol, marker.Protocol)
	require.NoError(t, coordinateProductAlphaActivation(ctx, store, cfg), "restart must preserve the marker and active rows")
	legacyMarker, err := json.Marshal(productAlphaMarker{
		Mode: productAlphaCoordinatedMode, Active: cfg.Keyspace, Retained: "previous_alpha", Protocol: productAlphaProtocol,
	})
	require.NoError(t, err)
	store.marker = legacyMarker
	require.NoError(t, coordinateProductAlphaActivation(ctx, store, cfg), "legacy retained-keyspace metadata does not change activation")
	require.ErrorContains(t, coordinateProductAlphaActivation(ctx, store, config.ScyllaConfig{Keyspace: "another_keyspace"}), "incompatible Product activation")
}

func TestProductAlphaActivationRejectsIncompatibleMarker(t *testing.T) {
	cfg := config.ScyllaConfig{Keyspace: "gitstore_v3"}
	for _, raw := range [][]byte{
		[]byte(`{"mode":"other","active":"gitstore_v3","retained":"","protocol":"category-product-fences-v2"}`),
		[]byte(`{"mode":"coordinated-fresh","active":"other","retained":"","protocol":"category-product-fences-v2"}`),
		[]byte(`{"mode":"coordinated-fresh","active":"gitstore_v3","retained":"","protocol":"category-product-fences-v1"}`),
		[]byte(`{"mode":"coordinated-fresh","active":"gitstore_v3","retained":""}`),
		[]byte(`{"mode":"coordinated-fresh","active":"gitstore_v3","retained":"","protocol":"category-product-fences-v2","extra":true}`),
	} {
		store := &productAlphaActivationTestStore{marker: raw, nonempty: true}
		require.Error(t, preflightProductAlphaActivation(t.Context(), store, cfg))
		require.Error(t, coordinateProductAlphaActivation(t.Context(), store, cfg))
		require.Equal(t, raw, store.marker)
	}
}

func TestProductAlphaActivationConcurrentDefaultReplicas(t *testing.T) {
	ctx := t.Context()
	cfg := config.ScyllaConfig{Keyspace: "gitstore_v3"}
	store := &productAlphaActivationTestStore{}
	var workers sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		workers.Go(func() { errs <- coordinateProductAlphaActivation(ctx, store, cfg) })
	}
	workers.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

type productAlphaLostAckStore struct {
	productAlphaActivationTestStore
}

func (s *productAlphaLostAckStore) insert(ctx context.Context, marker []byte) (bool, error) {
	_, err := s.productAlphaActivationTestStore.insert(ctx, marker)
	if err != nil {
		return false, err
	}
	return false, errors.New("lost acknowledgement")
}

func TestProductAlphaActivationRecoversLostMarkerAcknowledgement(t *testing.T) {
	cfg := config.ScyllaConfig{Keyspace: "gitstore_v3"}
	require.NoError(t, coordinateProductAlphaActivation(t.Context(), &productAlphaLostAckStore{}, cfg))
}

func TestProductAlphaActivationPreflightIsReadOnly(t *testing.T) {
	cfg := config.ScyllaConfig{Keyspace: "gitstore_v3"}
	marker, err := json.Marshal(productAlphaMarker{Mode: productAlphaCoordinatedMode, Active: cfg.Keyspace, Protocol: productAlphaProtocol})
	require.NoError(t, err)
	unknown := errors.New("unknown state")
	tests := []struct {
		name  string
		store *productAlphaActivationTestStore
		err   string
	}{
		{name: "unmarked empty keyspace", store: &productAlphaActivationTestStore{}},
		{name: "unmarked populated keyspace", store: &productAlphaActivationTestStore{nonempty: true}},
		{name: "matching marker", store: &productAlphaActivationTestStore{marker: marker, nonempty: true}},
		{name: "incompatible marker", store: &productAlphaActivationTestStore{marker: []byte(`{"mode":"other","active":"gitstore_v3","retained":"","protocol":"category-product-fences-v2"}`)}, err: "incompatible Product activation"},
		{name: "unknown marker", store: &productAlphaActivationTestStore{readErr: unknown}, err: "unknown state"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := append([]byte(nil), tt.store.marker...)
			err := preflightProductAlphaActivation(t.Context(), tt.store, cfg)
			if tt.err == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.err)
			}
			require.Equal(t, before, tt.store.marker, "preflight must not insert or change the marker")
		})
	}
}

func TestProductAlphaRequiredSchemaFailsClosed(t *testing.T) {
	const targets = "category_product_targets_by_product"
	const fences = "category_product_fences_by_category"
	const material = "category_product_material_by_product"
	columns := map[string]productAlphaSchemaColumn{
		targets + ".namespace_uid":       {"partition_key", "uuid", 0, "none"},
		targets + ".product_uid":         {"partition_key", "uuid", 1, "none"},
		targets + ".category_uid":        {"clustering", "text", 0, "asc"},
		targets + ".lifetime":            {"clustering", "text", 1, "asc"},
		targets + ".claim_generation":    {"regular", "bigint", -1, "none"},
		targets + ".operation_revision":  {"regular", "bigint", -1, "none"},
		fences + ".operation_revision":   {"regular", "bigint", -1, "none"},
		material + ".operation_revision": {"regular", "bigint", -1, "none"},
		targets + ".creation_timestamp":  {"regular", "timestamp", -1, "none"},
		targets + ".shard":               {"regular", "tinyint", -1, "none"},
		targets + ".categories":          {"regular", "set<text>", -1, "none"},
		fences + ".namespace":            {"partition_key", "text", 0, "none"},
		fences + ".category_uid":         {"partition_key", "text", 1, "none"},
		fences + ".shard":                {"partition_key", "tinyint", 2, "none"},
		fences + ".row_kind":             {"clustering", "text", 0, "asc"},
		fences + ".creation_timestamp":   {"clustering", "timestamp", 1, "asc"},
		fences + ".product_uid":          {"clustering", "uuid", 2, "asc"},
		fences + ".scope_token":          {"clustering", "text", 3, "asc"},
		fences + ".namespace_uid":        {"regular", "uuid", -1, "none"},
		material + ".namespace_uid":      {"partition_key", "uuid", 0, "none"},
		material + ".product_uid":        {"partition_key", "uuid", 1, "none"},
		material + ".scope_token":        {"clustering", "text", 0, "asc"},
		material + ".category_uid":       {"clustering", "text", 1, "asc"},
		material + ".creation_timestamp": {"regular", "timestamp", -1, "none"},
		material + ".shard":              {"regular", "tinyint", -1, "none"},
	}
	for _, tt := range []struct {
		name, badColumn string
		ttlTable        string
		change          func(productAlphaSchemaColumn) productAlphaSchemaColumn
		missing         bool
		ttl             int
		extraKey        bool
	}{
		{name: "valid"},
		{name: "missing target column", badColumn: targets + ".recovery_epoch", missing: true},
		{name: "missing head operation", badColumn: targets + ".operation_revision", missing: true},
		{name: "missing material operation", badColumn: material + ".operation_revision", missing: true},
		{name: "wrong guard operation type", badColumn: fences + ".operation_revision", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.columnType = "text"; return c }},
		{name: "missing categories", badColumn: targets + ".categories", missing: true},
		{name: "missing row kind", badColumn: fences + ".row_kind", missing: true},
		{name: "mutable row kind", badColumn: fences + ".row_kind", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.kind = "regular"; return c }},
		{name: "wrong row kind order", badColumn: fences + ".row_kind", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.position = 1; return c }},
		{name: "legacy mutable scope", badColumn: fences + ".scope_token", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.kind = "regular"; return c }},
		{name: "missing reverse state", badColumn: material + ".state", missing: true},
		{name: "wrong reverse scope order", badColumn: material + ".scope_token", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.position = 1; return c }},
		{name: "wrong type", badColumn: fences + ".namespace_uid", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.columnType = "text"; return c }},
		{name: "wrong key order", badColumn: targets + ".product_uid", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.position = 0; return c }},
		{name: "descending fence", badColumn: fences + ".creation_timestamp", change: func(c productAlphaSchemaColumn) productAlphaSchemaColumn { c.order = "desc"; return c }},
		{name: "expiring fence", ttlTable: fences, ttl: 60},
		{name: "expiring reverse guard", ttlTable: material, ttl: 60},
		{name: "extra clustering key", extraKey: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateProductAlphaRequiredSchema(func(table, name string) (productAlphaSchemaColumn, error) {
				key := table + "." + name
				if key == tt.badColumn && tt.missing {
					return productAlphaSchemaColumn{}, errors.New("missing")
				}
				c, ok := columns[key]
				if !ok {
					c = productAlphaSchemaColumn{"regular", "text", -1, "none"}
				}
				if key == tt.badColumn && tt.change != nil {
					c = tt.change(c)
				}
				return c, nil
			}, func(table string) (int, error) {
				if table == tt.ttlTable {
					return tt.ttl, nil
				}
				return 0, nil
			}, func(table string) (int, int, error) {
				partition := 2
				if table == fences {
					partition = 3
				}
				clustering := 2
				if table == fences {
					clustering = 4
				}
				if tt.extraKey {
					clustering++
				}
				return partition, clustering, nil
			})
			if tt.name == "valid" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "Product activation schema")
			}
		})
	}
}
