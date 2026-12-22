// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productNameRejection struct {
	NamespaceUID string `json:"namespaceUID"`
	Generation   int64  `json:"generation"`
}

type productNameFence struct {
	Version           int                             `json:"version"`
	NamespaceUID      string                          `json:"namespaceUID,omitempty"`
	Generation        int64                           `json:"generation,omitempty"`
	Operation         string                          `json:"operation,omitempty"`
	Epoch             int64                           `json:"epoch,omitempty"`
	LeaseOwner        string                          `json:"leaseOwner,omitempty"`
	State             string                          `json:"state"`
	PriorLive         bool                            `json:"priorLive,omitempty"`
	Rejected          map[string]productNameRejection `json:"rejected,omitempty"`
	RetiredNamespaces map[string]bool                 `json:"retiredNamespaces,omitempty"`
}

type productNameSnapshot struct {
	Exists    bool
	UID       gocql.UUID
	Namespace string
	Created   time.Time
	Raw       *string
	Fence     *productNameFence
}

type productNameFenceStore interface {
	read(context.Context, *productRow) (productNameSnapshot, error)
	compareAndSwap(context.Context, *productRow, productNameSnapshot, productNameFence, gocql.UUID, time.Time) (bool, error)
}

type scyllaProductNameFenceStore struct{ store *scyllaDatastore }

func decodeProductNameFence(raw string) (productNameFence, error) {
	var fence productNameFence
	if json.Unmarshal([]byte(raw), &fence) != nil || fence.Version != 1 {
		return fence, datastore.ErrRepairRequired
	}
	if fence.State == "VACANT" || fence.State == "LEGACY" {
		if fence.NamespaceUID != "" || fence.Generation != 0 || fence.Operation != "" || fence.Epoch != 0 || fence.LeaseOwner != "" {
			return fence, datastore.ErrRepairRequired
		}
	} else if (fence.State != productListingReserved && fence.State != productListingLive && fence.State != productListingRetired) ||
		fence.Generation < 1 || fence.Operation == "" || fence.Epoch < 0 ||
		(fence.Epoch == 0) != (fence.LeaseOwner == "") || !validProductNameUUID(fence.NamespaceUID) {
		return fence, datastore.ErrRepairRequired
	}
	if strings.HasPrefix(fence.Operation, productListingRejected) {
		operation := strings.TrimPrefix(fence.Operation, productListingRejected)
		if !validProductNameUUID(operation) ||
			fence.Rejected[operation] != (productNameRejection{fence.NamespaceUID, fence.Generation}) {
			return fence, datastore.ErrRepairRequired
		}
	}
	for operation, rejected := range fence.Rejected {
		if !validProductNameUUID(operation) || !validProductNameUUID(rejected.NamespaceUID) || rejected.Generation < 1 {
			return fence, datastore.ErrRepairRequired
		}
	}
	for namespace, retired := range fence.RetiredNamespaces {
		if !validProductNameUUID(namespace) || !retired || namespace == fence.NamespaceUID {
			return fence, datastore.ErrRepairRequired
		}
	}
	return fence, nil
}

func validProductNameUUID(value string) bool {
	id, err := gocql.ParseUUID(value)
	return err == nil && id != (gocql.UUID{}) && id.String() == value
}

func (s scyllaProductNameFenceStore) read(ctx context.Context, row *productRow) (productNameSnapshot, error) {
	var result productNameSnapshot
	err := s.store.session.Session.Query(
		"SELECT uid,creation_timestamp,product_name_fence FROM products_by_identity WHERE namespace=? AND name=?",
		row.Namespace, row.Name,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&result.UID, &result.Created, &result.Raw)
	if errors.Is(err, gocql.ErrNotFound) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	result.Exists = true
	if result.UID == (gocql.UUID{}) || result.Created.IsZero() {
		return result, datastore.ErrRepairRequired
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

func (s scyllaProductNameFenceStore) compareAndSwap(ctx context.Context, row *productRow, before productNameSnapshot, next productNameFence, uid gocql.UUID, created time.Time) (bool, error) {
	raw, err := json.Marshal(next)
	if err != nil {
		return false, err
	}
	statement := "INSERT INTO products_by_identity (namespace,name,uid,creation_timestamp,product_name_fence) VALUES (?,?,?,?,?) IF NOT EXISTS"
	args := []any{row.Namespace, row.Name, uid, created, string(raw)}
	if before.Exists {
		statement = "UPDATE products_by_identity SET uid=?,creation_timestamp=?,product_name_fence=? WHERE namespace=? AND name=? " +
			"IF uid=? AND creation_timestamp=? AND product_name_fence=?"
		var oldFence any
		if before.Raw != nil {
			oldFence = *before.Raw
		}
		args = []any{uid, created, string(raw), row.Namespace, row.Name, before.UID, before.Created, oldFence}
	}
	return s.store.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
		SerialConsistency(gocql.Serial).Bind(args...).ExecCASRelease()
}

func validateProductNameIntent(intent productMutationIntent, row *productRow) error {
	if row == nil || row.Namespace == "" || row.Name == "" || row.UID == (gocql.UUID{}) ||
		row.NamespaceUID == (gocql.UUID{}) || row.CreationTimestamp.IsZero() ||
		intent.ProductUID != row.UID || intent.NamespaceUID != row.NamespaceUID ||
		!scyllaTimestampEqual(intent.CreationTimestamp, row.CreationTimestamp) ||
		!validProductNameUUID(intent.OperationID) || intent.NameClaimGeneration < 1 ||
		intent.LeaseEpoch < 0 || (intent.LeaseEpoch == 0) != (productIntentLeaseOwner(intent) == "") {
		return datastore.ErrRepairRequired
	}
	return nil
}

func productNameCurrent(snapshot productNameSnapshot) productNameFence {
	if snapshot.Fence != nil {
		return *snapshot.Fence
	}
	state := "VACANT"
	if snapshot.Exists {
		state = "LEGACY"
	}
	return productNameFence{Version: 1, State: state}
}

func prepareProductNameFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return prepareProductProjectionFence(ctx, store, intent, row, false)
}

func prepareProductProjectionFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow, globalGeneration bool) error {
	if err := validateProductNameIntent(intent, row); err != nil {
		return err
	}
	namespace := row.NamespaceUID.String()
	for range 8 {
		before, err := store.read(ctx, row)
		if err != nil {
			return err
		}
		next := productNameCurrent(before)
		if globalGeneration && next.Generation > intent.NameClaimGeneration {
			return datastore.ErrConflict
		}
		if !globalGeneration && next.RetiredNamespaces[namespace] {
			return datastore.ErrConflict
		}
		if _, rejected := next.Rejected[intent.OperationID]; rejected {
			return datastore.ErrConflict
		}
		sameIdentity := before.Exists && before.UID == row.UID && scyllaTimestampEqual(before.Created, row.CreationTimestamp)
		state := productListingReserved
		priorLive := false
		switch next.State {
		case "LEGACY":
			if !sameIdentity {
				return datastore.ErrAlreadyExists
			}
			state = productListingLive
			priorLive = true
		case "VACANT":
		default:
			rejectedOwner := strings.HasPrefix(next.Operation, productListingRejected)
			if next.NamespaceUID != namespace {
				if next.State != productListingRetired && !(next.State == productListingReserved && rejectedOwner) {
					return datastore.ErrConflict
				}
				if globalGeneration {
					if next.Generation == intent.NameClaimGeneration && !(rejectedOwner && next.State == productListingReserved) {
						return datastore.ErrConflict
					}
				} else {
					if next.RetiredNamespaces == nil {
						next.RetiredNamespaces = make(map[string]bool)
					}
					next.RetiredNamespaces[next.NamespaceUID] = true
				}
			} else {
				if next.Generation > intent.NameClaimGeneration ||
					(next.Generation == intent.NameClaimGeneration && !rejectedOwner &&
						(next.Operation != intent.OperationID || next.Epoch > intent.LeaseEpoch ||
							(next.Epoch == intent.LeaseEpoch && next.LeaseOwner != productIntentLeaseOwner(intent)))) {
					return datastore.ErrConflict
				}
				if next.State == productListingRetired && next.Generation == intent.NameClaimGeneration &&
					next.Operation != intent.OperationID {
					return datastore.ErrConflict
				}
				if next.State == productListingLive {
					if !sameIdentity {
						return datastore.ErrAlreadyExists
					}
					state = productListingLive
					priorLive = next.Operation != intent.OperationID || next.PriorLive
				} else if next.State == productListingReserved && !rejectedOwner && !sameIdentity {
					return datastore.ErrConflict
				} else if next.State == productListingRetired && next.Generation == intent.NameClaimGeneration {
					state = productListingRetired
				}
			}
		}
		for operation, rejection := range next.Rejected {
			if (globalGeneration && rejection.Generation < intent.NameClaimGeneration) || next.RetiredNamespaces[rejection.NamespaceUID] ||
				(rejection.NamespaceUID == namespace && rejection.Generation < intent.NameClaimGeneration) {
				delete(next.Rejected, operation)
			}
		}
		next.NamespaceUID, next.Generation, next.Operation = namespace, intent.NameClaimGeneration, intent.OperationID
		next.Epoch, next.LeaseOwner, next.State, next.PriorLive = intent.LeaseEpoch, productIntentLeaseOwner(intent), state, priorLive
		applied, err := store.compareAndSwap(ctx, row, before, next, row.UID, row.CreationTimestamp)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func rejectProductNameFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	return rejectProductProjectionFence(ctx, store, intent, row, false)
}

func rejectProductProjectionFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow, globalGeneration bool) error {
	if err := validateProductNameIntent(intent, row); err != nil {
		return err
	}
	namespace := row.NamespaceUID.String()
	for range 8 {
		before, err := store.read(ctx, row)
		if err != nil {
			return err
		}
		next := productNameCurrent(before)
		if (globalGeneration && next.Generation > intent.NameClaimGeneration) || (!globalGeneration && next.RetiredNamespaces[namespace]) ||
			(next.NamespaceUID == namespace && next.Generation > intent.NameClaimGeneration) {
			return nil
		}
		if next.Rejected == nil {
			next.Rejected = make(map[string]productNameRejection)
		}
		rejection := productNameRejection{namespace, intent.NameClaimGeneration}
		if existing, ok := next.Rejected[intent.OperationID]; ok {
			if existing != rejection {
				return datastore.ErrRepairRequired
			}
			return nil
		}
		if next.NamespaceUID == namespace && next.Generation == intent.NameClaimGeneration && next.Operation == intent.OperationID {
			if next.Epoch > intent.LeaseEpoch || (next.Epoch == intent.LeaseEpoch && next.LeaseOwner != productIntentLeaseOwner(intent)) {
				return datastore.ErrConflict
			}
			next.Operation = productListingRejected + intent.OperationID
			next.Epoch, next.LeaseOwner = intent.LeaseEpoch, productIntentLeaseOwner(intent)
			if intent.Operation == "create" && next.State == productListingLive && !next.PriorLive {
				next.State = productListingReserved
			}
		}
		next.Rejected[intent.OperationID] = rejection
		uid, created := before.UID, before.Created
		if !before.Exists {
			uid, created = row.UID, row.CreationTimestamp
		}
		applied, err := store.compareAndSwap(ctx, row, before, next, uid, created)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func changeProductNameFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow, state string) (bool, error) {
	if err := validateProductNameIntent(intent, row); err != nil {
		return false, err
	}

	if state != productListingLive && state != productListingRetired {
		return false, datastore.ErrInvalidArgument
	}
	for range 8 {
		before, err := store.read(ctx, row)
		if err != nil {
			return false, err
		}
		if before.Fence == nil || before.UID != row.UID || !scyllaTimestampEqual(before.Created, row.CreationTimestamp) {
			return false, datastore.ErrConflict
		}

		next := *before.Fence
		if next.NamespaceUID != row.NamespaceUID.String() || next.Generation != intent.NameClaimGeneration ||
			next.Operation != intent.OperationID || next.Epoch != intent.LeaseEpoch || next.LeaseOwner != productIntentLeaseOwner(intent) ||
			next.Rejected[intent.OperationID].Generation != 0 || (next.State == productListingRetired && state == productListingLive) {
			return false, datastore.ErrConflict
		}

		if next.State == state {
			return false, nil
		}
		next.State = state
		applied, err := store.compareAndSwap(ctx, row, before, next, before.UID, before.Created)
		if err != nil {
			return false, err
		}
		if applied {
			return true, nil
		}
	}
	return false, datastore.ErrConflict
}

func verifyProductNameFence(ctx context.Context, store productNameFenceStore, intent productMutationIntent, row *productRow) error {
	if err := validateProductNameIntent(intent, row); err != nil {
		return err
	}
	before, err := store.read(ctx, row)
	if err != nil {
		return err
	}
	if before.Fence == nil || before.UID != row.UID || !scyllaTimestampEqual(before.Created, row.CreationTimestamp) {
		return datastore.ErrConflict
	}
	fence := *before.Fence
	if fence.NamespaceUID != row.NamespaceUID.String() || fence.Generation != intent.NameClaimGeneration ||
		fence.Operation != intent.OperationID || fence.Epoch != intent.LeaseEpoch ||
		fence.LeaseOwner != productIntentLeaseOwner(intent) || fence.Rejected[intent.OperationID].Generation != 0 {
		return datastore.ErrConflict
	}
	applied, err := store.compareAndSwap(ctx, row, before, fence, before.UID, before.Created)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func productNameIntentRow(ctx context.Context, namespace, name string, uid gocql.UUID, created time.Time) (productMutationIntent, *productRow, error) {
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
	if row == nil || row.Namespace != namespace || row.Name != name || row.UID != uid ||
		(!created.IsZero() && !scyllaTimestampEqual(row.CreationTimestamp, created)) {
		return intent, nil, datastore.ErrConflict
	}
	return intent, row, nil
}
