// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

// The UID is the row key, so the common projection protocol compares the
// stored namespace as the owner identity rather than another stored UID.
type scyllaProductUIDFenceStore struct{ store *scyllaDatastore }

func (s scyllaProductUIDFenceStore) read(ctx context.Context, row *productRow) (productNameSnapshot, error) {
	var result productNameSnapshot
	err := s.store.session.Session.Query(
		"SELECT namespace,creation_timestamp,product_uid_fence FROM products_by_uid WHERE uid=?", row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&result.Namespace, &result.Created, &result.Raw)
	if errors.Is(err, gocql.ErrNotFound) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.Exists = true
	if result.Namespace == "" || result.Created.IsZero() {
		return result, datastore.ErrRepairRequired
	}
	if result.Namespace == row.Namespace {
		result.UID = row.UID
	}
	if result.Raw != nil {
		fence, err := decodeProductNameFence(*result.Raw)
		if err != nil {
			return result, err
		}
		result.Fence = &fence
	}
	return result, nil
}

func (s scyllaProductUIDFenceStore) compareAndSwap(ctx context.Context, row *productRow, before productNameSnapshot, next productNameFence, owner gocql.UUID, created time.Time) (bool, error) {
	raw, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	namespace := row.Namespace
	if before.Exists && owner != row.UID {
		namespace = before.Namespace
	}
	statement := "INSERT INTO products_by_uid (uid,namespace,creation_timestamp,product_uid_fence) VALUES (?,?,?,?) IF NOT EXISTS"
	args := []any{row.UID, namespace, created, string(raw)}
	if before.Exists {
		statement = "UPDATE products_by_uid SET namespace=?,creation_timestamp=?,product_uid_fence=? WHERE uid=? " +
			"IF namespace=? AND creation_timestamp=? AND product_uid_fence=?"
		var oldFence any
		if before.Raw != nil {
			oldFence = *before.Raw
		}
		args = []any{namespace, created, string(raw), row.UID, before.Namespace, before.Created, oldFence}
	}
	return s.store.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
		SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
}

func productUIDFenceIntent(intent productMutationIntent) productMutationIntent {
	intent.NameClaimGeneration = intent.UIDClaimGeneration
	return intent
}

func productUIDProjectionVisible(raw *string, namespaceUID string) (bool, error) {
	if raw == nil {
		return true, nil
	}
	fence, err := decodeProductNameFence(*raw)
	if err != nil {
		return false, err
	}
	return fence.State == "LEGACY" ||
		(fence.State == productListingLive && fence.NamespaceUID == namespaceUID), nil
}

func prepareProductUIDFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return prepareProductProjectionFence(ctx, store, productUIDFenceIntent(intent), row, true)
}

func rejectProductUIDFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return rejectProductProjectionFence(ctx, store, productUIDFenceIntent(intent), row, true)
}

func changeProductUIDFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow, state string) (bool, error) {
	return changeProductNameFence(ctx, store, productUIDFenceIntent(intent), row, state)
}

func verifyProductUIDFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return verifyProductNameFence(ctx, store, productUIDFenceIntent(intent), row)
}

func productUIDIntentRow(ctx context.Context, namespace string, uid gocql.UUID, created time.Time) (productMutationIntent, *productRow, error) {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok {
		return intent, nil, datastore.ErrProjectionNotReady
	}
	payload, err := decodeProductIntentPayload(intent)
	if err != nil {
		return intent, nil, err
	}
	row := payload.Next
	if row == nil {
		row = payload.Previous
	}
	if row == nil || row.Namespace != namespace || row.UID != uid ||
		!scyllaTimestampEqual(row.CreationTimestamp, created) {
		return intent, nil, datastore.ErrConflict
	}
	return intent, row, nil
}
