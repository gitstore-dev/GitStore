// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

func TestProductVariantTranslationAuditCursorRoundTripsShardAndPageState(t *testing.T) {
	want := productVariantTranslationTargetAuditCursor{
		Version: 1, Shard: 17, Paging: []byte("opaque native paging state"),
	}
	state, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	namespace := uuid.NewString()
	cursor, err := datastore.EncodeTranslationTargetSourceAuditCursor(namespace, "scylla", 1, state)
	if err != nil {
		t.Fatal(err)
	}
	layout, decodedState, err := datastore.DecodeTranslationTargetSourceAuditCursor(namespace, "scylla", cursor, 128)
	if err != nil {
		t.Fatal(err)
	}
	if layout != 1 {
		t.Fatalf("layout = %d, want ProductVariant layout 1", layout)
	}
	got, err := decodeProductVariantTranslationTargetAuditCursor(decodedState)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded cursor = %+v, want %+v", got, want)
	}
}

func TestProductVariantTranslationAuditCursorRejectsOutOfRangeShard(t *testing.T) {
	raw, err := json.Marshal(productVariantTranslationTargetAuditCursor{Version: 1, Shard: 64})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decodeProductVariantTranslationTargetAuditCursor(raw); err == nil {
		t.Fatal("expected invalid shard cursor to be rejected")
	}
}
