// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const (
	productListingReserved = "RESERVED"
	productListingLive     = "LIVE"
	productListingRetired  = "RETIRED"
	productListingRejected = "rejected:"
)

type productListingFence struct {
	Generation   int64
	Operation    string
	Epoch        int64
	Owner        string
	NamespaceUID gocql.UUID
	State        string
	Rejected     string
}

type productListingFenceStore interface {
	read(context.Context, *productRow) (*productListingFence, bool, error)
	compareAndSwap(context.Context, *productRow, *productListingFence, bool, productListingFence) (bool, error)
}

type scyllaProductListingFenceStore struct{ store *scyllaDatastore }

func (s scyllaProductListingFenceStore) read(ctx context.Context, row *productRow) (*productListingFence, bool, error) {
	var generation, epoch *int64
	var operation, owner, state *string
	var namespaceUID *gocql.UUID
	err := s.store.session.Session.Query(
		"SELECT product_claim_generation,product_operation_id,product_lease_epoch,product_lease_owner,"+
			"product_namespace_uid,product_projection_state FROM "+productsByNamespaceShard+
			" WHERE namespace=? AND shard=? AND creation_timestamp=? AND uid=?",
		row.Namespace, productNamespaceShard(row.UID.String()), row.CreationTimestamp, row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&generation, &operation, &epoch, &owner, &namespaceUID, &state)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if generation == nil && operation == nil && epoch == nil && owner == nil && namespaceUID == nil && state == nil {
		return nil, true, nil
	}
	if generation == nil || operation == nil || epoch == nil || owner == nil || namespaceUID == nil || state == nil {
		return nil, false, datastore.ErrRepairRequired
	}
	parts := strings.SplitN(*operation, "|", 2)
	fence := &productListingFence{
		Generation: *generation, Operation: parts[0], Epoch: *epoch, Owner: *owner,
		NamespaceUID: *namespaceUID, State: *state,
	}
	if len(parts) == 2 {
		fence.Rejected = parts[1]
		if fence.Rejected == "" {
			return nil, false, datastore.ErrRepairRequired
		}
	}
	if err := validateProductListingFence(*fence); err != nil {
		return nil, false, err
	}
	return fence, true, nil
}

func (s scyllaProductListingFenceStore) compareAndSwap(ctx context.Context, row *productRow, previous *productListingFence, exists bool, next productListingFence) (bool, error) {
	values := []any{next.Generation, productListingStoredOperation(next), next.Epoch, next.Owner, next.NamespaceUID, next.State,
		row.Namespace, productNamespaceShard(row.UID.String()), row.CreationTimestamp, row.UID}
	statement := "INSERT INTO " + productsByNamespaceShard +
		" (product_claim_generation,product_operation_id,product_lease_epoch,product_lease_owner,product_namespace_uid,product_projection_state," +
		"namespace,shard,creation_timestamp,uid) VALUES (?,?,?,?,?,?,?,?,?,?) IF NOT EXISTS"
	if exists {
		statement = "UPDATE " + productsByNamespaceShard +
			" SET product_claim_generation=?,product_operation_id=?,product_lease_epoch=?,product_lease_owner=?,product_namespace_uid=?,product_projection_state=?" +
			" WHERE namespace=? AND shard=? AND creation_timestamp=? AND uid=?" +
			" IF product_claim_generation=? AND product_operation_id=? AND product_lease_epoch=? AND product_lease_owner=?" +
			" AND product_namespace_uid=? AND product_projection_state=?"
		if previous == nil {
			values = append(values, nil, nil, nil, nil, nil, nil)
		} else {
			values = append(values, previous.Generation, productListingStoredOperation(*previous), previous.Epoch, previous.Owner, previous.NamespaceUID, previous.State)
		}
	}
	return s.store.session.Query(statement, nil).WithContext(ctx).Consistency(gocql.Quorum).
		SerialConsistency(gocql.Serial).Bind(values...).ExecCASRelease()
}

func validateProductListingFence(fence productListingFence) error {
	if fence.Generation < 1 || fence.Operation == "" || strings.Contains(fence.Operation, "|") || fence.Epoch < 0 ||
		(fence.Epoch == 0) != (fence.Owner == "") || fence.NamespaceUID == (gocql.UUID{}) ||
		(fence.State != productListingReserved && fence.State != productListingLive && fence.State != productListingRetired) {
		return datastore.ErrRepairRequired
	}
	if strings.HasPrefix(fence.Operation, productListingRejected) {
		id := strings.TrimPrefix(fence.Operation, productListingRejected)
		parsed, err := gocql.ParseUUID(id)
		if err != nil || parsed == (gocql.UUID{}) || parsed.String() != id {
			return datastore.ErrRepairRequired
		}
	}
	if _, err := productListingRejections(fence); err != nil {
		return err
	}
	return nil
}

func productListingStoredOperation(fence productListingFence) string {
	if fence.Rejected == "" {
		return fence.Operation
	}
	return fence.Operation + "|" + fence.Rejected
}

// Keep rejection evidence in the same LWT predicate as ownership. A later
// generation can discard older evidence because its fence rejects older CASes.
func productListingRejections(fence productListingFence) (map[string]int64, error) {
	rejected := make(map[string]int64)
	if fence.Rejected != "" {
		if err := json.Unmarshal([]byte(fence.Rejected), &rejected); err != nil || len(rejected) == 0 {
			return nil, datastore.ErrRepairRequired
		}
		for operation, generation := range rejected {
			id, err := gocql.ParseUUID(operation)
			if err != nil || id == (gocql.UUID{}) || id.String() != operation || generation < 1 {
				return nil, datastore.ErrRepairRequired
			}
		}
		// The exact serialized value is part of every conditional write.
		raw, err := json.Marshal(rejected)
		if err != nil || string(raw) != fence.Rejected {
			return nil, datastore.ErrRepairRequired
		}
	}
	if strings.HasPrefix(fence.Operation, productListingRejected) {
		operation := strings.TrimPrefix(fence.Operation, productListingRejected)
		if generation, found := rejected[operation]; found && generation != fence.Generation {
			return nil, datastore.ErrRepairRequired
		}
		rejected[operation] = fence.Generation
	}
	return rejected, nil
}

func encodeProductListingRejections(rejected map[string]int64) (string, error) {
	if len(rejected) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(rejected)
	return string(raw), err
}

func productListingFenceForIntent(intent productMutationIntent, row *productRow) (productListingFence, error) {
	if row == nil || row.Namespace == "" || row.UID == (gocql.UUID{}) || row.CreationTimestamp.IsZero() ||
		strings.HasPrefix(intent.OperationID, productListingRejected) ||
		intent.ProductUID != row.UID || intent.NamespaceUID != row.NamespaceUID ||
		!scyllaTimestampEqual(intent.CreationTimestamp, row.CreationTimestamp) {
		return productListingFence{}, datastore.ErrRepairRequired
	}
	fence := productListingFence{
		Generation: intent.UIDClaimGeneration, Operation: intent.OperationID, Epoch: intent.LeaseEpoch,
		Owner: productIntentLeaseOwner(intent), NamespaceUID: intent.NamespaceUID, State: productListingReserved,
	}
	return fence, validateProductListingFence(fence)
}

func prepareProductListingFence(ctx context.Context, store productListingFenceStore, intent productMutationIntent, row *productRow) error {
	wanted, err := productListingFenceForIntent(intent, row)
	if err != nil {
		return err
	}
	for range 8 {
		current, exists, err := store.read(ctx, row)
		if err != nil {
			return err
		}
		next := wanted
		if current == nil {
			if exists {
				next.State = productListingLive
			}
		} else {
			rejected := strings.HasPrefix(current.Operation, productListingRejected)
			rejections, err := productListingRejections(*current)
			if err != nil {
				return err
			}
			if generation, found := rejections[wanted.Operation]; found && generation == wanted.Generation {
				return datastore.ErrConflict
			}
			if current.NamespaceUID != wanted.NamespaceUID || current.Generation > wanted.Generation ||
				(rejected && current.Operation == productListingRejected+wanted.Operation) ||
				(!rejected && current.Generation == wanted.Generation && (current.Operation != wanted.Operation ||
					current.Epoch > wanted.Epoch || (current.Epoch == wanted.Epoch && current.Owner != wanted.Owner))) ||
				(current.State == productListingRetired && current.Generation != wanted.Generation) {
				return datastore.ErrConflict
			}
			next.State = current.State
			for operation, generation := range rejections {
				if generation < wanted.Generation {
					delete(rejections, operation)
				}
			}
			next.Rejected, err = encodeProductListingRejections(rejections)
			if err != nil {
				return err
			}
			if *current == next {
				return nil
			}
		}
		applied, err := store.compareAndSwap(ctx, row, current, exists, next)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

// Rejection evidence shares the operation cell used by every sink CAS.
func releaseRejectedProductListingFence(ctx context.Context, store productListingFenceStore, intent productMutationIntent, row *productRow) error {
	wanted, err := productListingFenceForIntent(intent, row)
	if err != nil {
		return err
	}
	marker := productListingRejected + wanted.Operation
	wanted.Operation = marker
	if err := validateProductListingFence(wanted); err != nil {
		return err
	}
	for range 8 {
		current, exists, err := store.read(ctx, row)
		if err != nil {
			return err
		}
		next := wanted
		rejections := make(map[string]int64)
		if current == nil {
			if exists {
				next.State = productListingLive
			}
		} else {
			if current.NamespaceUID != wanted.NamespaceUID || current.Generation > wanted.Generation {
				return nil
			}
			rejections, err = productListingRejections(*current)
			if err != nil {
				return err
			}
			if generation, found := rejections[intent.OperationID]; found && generation != wanted.Generation {
				return datastore.ErrRepairRequired
			}
			if current.Generation == wanted.Generation && current.Operation == intent.OperationID &&
				(current.Epoch > intent.LeaseEpoch ||
					(current.Epoch == intent.LeaseEpoch && current.Owner != productIntentLeaseOwner(intent))) {
				return datastore.ErrConflict
			}
			next = *current
			if current.Generation == wanted.Generation && current.Operation == intent.OperationID {
				next.Operation = marker
				next.Epoch, next.Owner = wanted.Epoch, wanted.Owner
			}
		}
		rejections[intent.OperationID] = wanted.Generation
		next.Rejected, err = encodeProductListingRejections(rejections)
		if err != nil {
			return err
		}
		if current != nil && *current == next {
			return nil
		}
		applied, err := store.compareAndSwap(ctx, row, current, exists, next)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}

func changeProductListingFence(ctx context.Context, store productListingFenceStore, intent productMutationIntent, row *productRow, state string) (bool, error) {
	wanted, err := productListingFenceForIntent(intent, row)
	if err != nil {
		return false, err
	}
	if state != productListingLive && state != productListingRetired {
		return false, datastore.ErrInvalidArgument
	}
	for range 8 {
		current, exists, err := store.read(ctx, row)
		if err != nil {
			return false, err
		}
		if current == nil || !exists || strings.HasPrefix(current.Operation, productListingRejected) {
			return false, datastore.ErrConflict
		}
		wanted.State = current.State
		wanted.Rejected = current.Rejected
		if *current != wanted || (current.State == productListingRetired && state != productListingRetired) {
			return false, datastore.ErrConflict
		}
		if current.State == state {
			return false, nil
		}
		next := *current
		next.State = state
		applied, err := store.compareAndSwap(ctx, row, current, true, next)
		if err != nil {
			return false, err
		}
		if applied {
			return true, nil
		}
	}
	return false, datastore.ErrConflict
}

func verifyProductListingFence(ctx context.Context, store productListingFenceStore, intent productMutationIntent, row *productRow) error {
	wanted, err := productListingFenceForIntent(intent, row)
	if err != nil {
		return err
	}
	current, exists, err := store.read(ctx, row)
	if err != nil {
		return err
	}
	if current == nil || !exists {
		return datastore.ErrConflict
	}
	wanted.State = current.State
	wanted.Rejected = current.Rejected
	if *current != wanted {
		return datastore.ErrConflict
	}
	applied, err := store.compareAndSwap(ctx, row, current, true, *current)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) prepareProductListingFence(ctx context.Context, intent productMutationIntent, row *productRow) error {
	return prepareProductListingFence(ctx, scyllaProductListingFenceStore{s}, intent, row)
}

func (s *scyllaDatastore) changeProductListing(ctx context.Context, row *productRow, state string) (bool, error) {
	intent, ok := ctx.Value(productMutationFenceKey{}).(productMutationIntent)
	if !ok {
		return false, datastore.ErrProjectionNotReady
	}
	return changeProductListingFence(ctx, scyllaProductListingFenceStore{s}, intent, row, state)
}
