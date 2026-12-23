// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type productVariantProjectionUID struct {
	Source                      productVariantProjectionCandidate
	State                       string
	ResourceVersion, WriteFence string
}

type productVariantProjectionUIDSnapshot struct {
	Namespace                string
	CreationTimestamp        time.Time
	NamespaceUID             *gocql.UUID
	Name, OperationID, Fence *string
	Retired                  *bool
}

func validateProductVariantAllocationHeader(snapshot *productVariantProjectionUIDSnapshot) error {
	native := snapshot.NamespaceUID != nil || snapshot.Name != nil || snapshot.OperationID != nil || snapshot.Fence != nil
	if !native {
		return nil
	}
	if snapshot.NamespaceUID == nil || *snapshot.NamespaceUID == (gocql.UUID{}) ||
		snapshot.Name == nil || *snapshot.Name == "" || len(*snapshot.Name) > 253 ||
		!utf8.ValidString(*snapshot.Name) || strings.ContainsRune(*snapshot.Name, 0) ||
		snapshot.OperationID == nil || snapshot.Fence == nil {
		return datastore.ErrRepairRequired
	}
	for _, raw := range []string{*snapshot.OperationID, *snapshot.Fence} {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil || id.String() != raw {
			return datastore.ErrRepairRequired
		}
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantProjectionUIDAuthority(ctx context.Context, family int, key productVariantClaimProjectionKey) (*productVariantProjectionUIDSnapshot, error) {
	snapshot := &productVariantProjectionUIDSnapshot{}
	var uid gocql.UUID
	var kind string
	statement := `SELECT * FROM product_variants_by_uid WHERE uid=?`
	values := []any{mustParseUUID(key.UID)}
	fields := map[string]any{"uid": &uid, "namespace": &snapshot.Namespace, "creation_timestamp": &snapshot.CreationTimestamp,
		"namespace_uid": &snapshot.NamespaceUID, "initial_name": &snapshot.Name,
		"initial_operation_id": &snapshot.OperationID, "initial_write_fence": &snapshot.Fence}
	if productVariantClaimProjectionFamilies[family].receipt() {
		statement = `SELECT * FROM translation_target_tombstones_by_uid WHERE kind=? AND uid=?`
		values = []any{key.Kind, mustParseUUID(key.UID)}
		fields = map[string]any{"kind": &kind, "uid": &uid, "namespace": &snapshot.Namespace,
			"creation_timestamp": &snapshot.CreationTimestamp, "retired": &snapshot.Retired}
	}
	iter := s.session.Session.Query(statement, values...).WithContext(ctx).Consistency(gocql.Serial).Iter()
	columns := iter.Columns()
	destinations := make([]any, len(columns))
	valid := len(columns) == len(fields)
	for i, column := range columns {
		destination, ok := fields[column.Name]
		if !ok {
			valid = false
			break
		}
		destinations[i] = destination
	}
	if !valid {
		if err := iter.Close(); err != nil {
			return nil, err
		}
		return nil, datastore.ErrRepairRequired
	}
	if !iter.Scan(destinations...) {
		if err := iter.Close(); err != nil {
			return nil, err
		}
		return nil, datastore.ErrNotFound
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	if uid.String() != key.UID || productVariantClaimProjectionFamilies[family].receipt() && kind != key.Kind {
		return nil, datastore.ErrRepairRequired
	}
	if err := validateProductVariantAllocationHeader(snapshot); err != nil {
		return nil, err
	}
	return snapshot, nil
}

func (s *scyllaDatastore) checkProductVariantProjectionUIDAuthority(ctx context.Context, generation *productVariantProjectionControl,
	family int, key productVariantClaimProjectionKey) (*productVariantProjectionUID, string, string, error) {
	layout := productVariantClaimProjectionFamilies[family]
	if layout.receipt() && key.Kind != "ProductVariant" {
		return nil, "", "ENTRY_OUT_OF_SCOPE", nil
	}
	snapshot, err := s.readProductVariantProjectionUIDAuthority(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, "", "ENTRY_GONE", nil
	}
	if errors.Is(err, datastore.ErrRepairRequired) {
		return nil, "", "OWNER_INVALID", nil
	}
	if err != nil {
		return nil, "", "READ_FAILED", err
	}
	if strings.TrimSpace(snapshot.Namespace) == "" || len(snapshot.Namespace) > 253 ||
		!utf8.ValidString(snapshot.Namespace) || strings.ContainsRune(snapshot.Namespace, 0) ||
		snapshot.CreationTimestamp.IsZero() || !snapshot.CreationTimestamp.Equal(snapshot.CreationTimestamp.UTC().Truncate(time.Millisecond)) ||
		layout.receipt() && snapshot.Retired == nil {
		return nil, "", "OWNER_INVALID", nil
	}
	native := snapshot.NamespaceUID != nil || snapshot.Name != nil || snapshot.OperationID != nil || snapshot.Fence != nil
	candidate := productVariantProjectionCandidate{Namespace: snapshot.Namespace, CreationTimestamp: snapshot.CreationTimestamp, UID: key.UID}
	row, state, err := s.qualifyProductVariantProjectionSource(ctx, generation, candidate, false)
	if err != nil {
		return nil, "", "READ_FAILED", err
	}
	if state == "SOURCE_MISSING" {
		return nil, "", state, nil
	}
	if state != "MATCH" && state != "RETIRED_MATCH" && state != "CANCELED_MATCH" {
		return nil, "", "SOURCE_UNVERIFIED", nil
	}
	if native && (row.NamespaceUID != *snapshot.NamespaceUID || row.Name != *snapshot.Name) ||
		layout.receipt() && (*snapshot.Retired != (state == "RETIRED_MATCH") || state == "CANCELED_MATCH") {
		return nil, "", "SOURCE_MISMATCH", nil
	}
	if err := s.mutations.injector.Inject("verify-variant-uid-projection-owner", failureBefore); err != nil {
		return nil, "", "READ_FAILED", err
	}
	current, err := s.readProductVariantProjectionUIDAuthority(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
		err == nil && !reflect.DeepEqual(snapshot, current) {
		return nil, "", "OWNER_CHANGED", nil
	}
	if err != nil {
		return nil, "", "READ_FAILED", err
	}
	// Reprove the source boundary, including the counterpart allocation/receipt.
	latest, latestState, err := s.qualifyProductVariantProjectionSource(ctx, generation, candidate, false)
	if err != nil {
		return nil, "", "READ_FAILED", err
	}
	if state != latestState || !reflect.DeepEqual(row, latest) {
		return nil, "", "SOURCE_UNVERIFIED", nil
	}
	current, err = s.readProductVariantProjectionUIDAuthority(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
		err == nil && !reflect.DeepEqual(snapshot, current) {
		return nil, "", "OWNER_CHANGED", nil
	}
	if err != nil {
		return nil, "", "READ_FAILED", err
	}
	digest, err := productVariantProjectionOwnerDigest(snapshot)
	if err != nil {
		return nil, "", "READ_FAILED", err
	}
	return &productVariantProjectionUID{
		Source: candidate, State: state, ResourceVersion: row.ResourceVersion, WriteFence: productVariantProjectionFence(row.WriteFence),
	}, digest, "UID_MATCH", nil
}
