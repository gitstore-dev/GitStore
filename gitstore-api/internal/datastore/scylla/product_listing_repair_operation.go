// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productListingOperationsTable = "product_listing_repair_operations_by_job"

type productListingRepairOperation struct {
	ID           string
	NamespaceUID string
	Resource     AuthoritativeResource
	Epoch        int64
	PreviousGate *gocql.UUID
	RetiredGate  gocql.UUID
	Phase        string
}

type productListingOperationStore interface {
	saveProductListingOperation(context.Context, productListingRepairOperation) error
	markProductListingOperation(context.Context, productListingRepairOperation, string, string) error
	reserveProductListingOperation(context.Context, productListingRepairOperation) error
	insertProductListingOperation(context.Context, productListingRepairOperation) (bool, error)
	retireProductListingGate(context.Context, productListingRepairOperation) error
	releaseProductListingOperation(context.Context, productListingRepairOperation) error
	completeProductListingOperation(context.Context, productListingRepairOperation) error
}

// RepairProductListingWithOperation is the insertion integration seam. Validate
// must recheck exact authority, RV and namespace incarnation under the reservation.
// The callback must not mutate storage. No unguarded insertion callback is exposed.
func (s *scyllaProjectionRepairStore) RepairProductListingWithOperation(ctx context.Context,
	resource AuthoritativeResource, namespaceUID string, validate func(context.Context) error,
) (bool, error) {
	if !validProductListingAuthority(resource) || validate == nil {
		return false, datastore.ErrInvalidArgument
	}
	uid, err := gocql.ParseUUID(namespaceUID)
	if err != nil || uid == (gocql.UUID{}) || uid.String() != namespaceUID {
		return false, datastore.ErrInvalidArgument
	}
	store := &scyllaProductListingOperationStore{repair: s}
	fence, err := store.readFence(ctx, uid)
	if err != nil {
		return false, err
	}
	if fence.Pending != 0 || fence.OwnerOperation != nil || fence.Epoch == math.MaxInt64 {
		return false, fmt.Errorf("%w: Product namespace fence is occupied", datastore.ErrRepairRequired)
	}
	gate, err := store.readGate(ctx, resource)
	if err != nil {
		return false, err
	}
	op := productListingRepairOperation{
		ID: uuid.NewString(), NamespaceUID: namespaceUID, Resource: resource,
		Epoch: fence.Epoch + 1, PreviousGate: gate, RetiredGate: mustRepairUUID(uuid.NewString()),
		Phase: "prepared",
	}
	if !validProductListingOperation(op) {
		return false, datastore.ErrRepairRequired
	}
	if err := store.saveProductListingOperation(ctx, op); err != nil {
		// No reservation is attempted until the record has a known durable result.
		return false, err
	}
	return runProductListingOperation(ctx, op, store, validate)
}

func runProductListingOperation(ctx context.Context, op productListingRepairOperation,
	store productListingOperationStore, validate func(context.Context) error,
) (bool, error) {
	if err := store.reserveProductListingOperation(ctx, op); err != nil {
		return false, err
	}
	if err := store.markProductListingOperation(ctx, op, "prepared", "reserved"); err != nil {
		return false, err
	}
	if err := validate(ctx); err != nil {
		return false, errors.Join(err, recoverProductListingOperation(ctx, op, store))
	}
	if err := store.markProductListingOperation(ctx, op, "reserved", "inserting"); err != nil {
		return false, err
	}
	applied, err := store.insertProductListingOperation(ctx, op)
	if err != nil {
		// The durable owner and gate remain recoverable even if ctx expired.
		return false, fmt.Errorf("%w: Product listing operation %s outcome unknown: %v",
			datastore.ErrRepairRequired, op.ID, err)
	}
	return applied, recoverProductListingOperation(ctx, op, store)
}

func validProductListingOperation(op productListingRepairOperation) bool {
	for _, value := range []string{op.ID, op.NamespaceUID} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return false
		}
	}
	return validProductListingAuthority(op.Resource) && op.Resource.UID != (gocql.UUID{}).String() && op.Epoch > 0 &&
		op.RetiredGate != (gocql.UUID{}) && op.RetiredGate.String() != op.ID &&
		(op.PreviousGate == nil || (*op.PreviousGate != (gocql.UUID{}) &&
			*op.PreviousGate != op.RetiredGate && op.PreviousGate.String() != op.ID)) &&
		(op.Phase == "prepared" || op.Phase == "reserved" || op.Phase == "inserting" || op.Phase == "settled")
}

// Retire the listing Paxos permission BEFORE releasing the namespace. A serial
// read alone cannot exclude a request that has not reached Paxos yet.
func recoverProductListingOperation(ctx context.Context, op productListingRepairOperation,
	store productListingOperationStore,
) error {
	if !validProductListingOperation(op) {
		return datastore.ErrRepairRequired
	}
	if err := store.retireProductListingGate(ctx, op); err != nil {
		return err
	}
	if err := store.releaseProductListingOperation(ctx, op); err != nil {
		return err
	}
	return store.completeProductListingOperation(ctx, op)
}

type scyllaProductListingOperationStore struct {
	repair *scyllaProjectionRepairStore
}

func (s *scyllaProductListingOperationStore) cas(ctx context.Context, query string, args ...any) (bool, error) {
	return s.repair.session.Session.Query(query, args...).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Idempotent(false).
		RetryPolicy(&gocql.SimpleRetryPolicy{}).MapScanCAS(map[string]any{})
}

// Product UUID owners deliberately do not use the ProductVariant owner decoder.
// Existing generic fence consumers fail closed until this owner is released.
func (s *scyllaProductListingOperationStore) readFence(ctx context.Context, uid gocql.UUID) (namespaceCatalogFence, error) {
	var row struct {
		Epoch          *int64  `db:"epoch"`
		Pending        *int64  `db:"pending"`
		OwnerOperation *string `db:"owner_operation"`
	}
	err := s.repair.session.Query("SELECT epoch,pending,owner_operation FROM "+namespaceCatalogFencesTable+" WHERE uid=?", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(uid).GetRelease(&row)
	if err != nil {
		return namespaceCatalogFence{}, err
	}
	if row.Epoch == nil || row.Pending == nil || *row.Epoch < 0 || *row.Pending < 0 || *row.Pending > 1 {
		return namespaceCatalogFence{}, datastore.ErrRepairRequired
	}
	return namespaceCatalogFence{Epoch: *row.Epoch, Pending: *row.Pending, OwnerOperation: row.OwnerOperation}, nil
}

func (s *scyllaProductListingOperationStore) readGate(ctx context.Context, row AuthoritativeResource) (*gocql.UUID, error) {
	var gate *gocql.UUID
	err := s.repair.session.Session.Query("SELECT repair_owner_operation FROM "+productsByNamespaceShard+
		" WHERE namespace=? AND shard=? LIMIT 1", row.Namespace, productNamespaceShard(row.UID)).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&gate)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	return gate, err
}

func (s *scyllaProductListingOperationStore) saveProductListingOperation(ctx context.Context, op productListingRepairOperation) error {
	ok, err := s.cas(ctx, "INSERT INTO "+productListingOperationsTable+
		" (job,operation,namespace_uid,namespace,creation_timestamp,uid,name,resource_version,fence_epoch,previous_gate,retired_gate,phase)"+
		" VALUES ('repair',?,?,?,?,?,?,?,?,?,?,?) IF NOT EXISTS",
		mustRepairUUID(op.ID), mustRepairUUID(op.NamespaceUID), op.Resource.Namespace,
		op.Resource.CreationTimestamp, mustRepairUUID(op.Resource.UID), op.Resource.Name,
		op.Resource.ResourceVersion, op.Epoch, op.PreviousGate, op.RetiredGate, op.Phase)
	if err == nil && !ok {
		err = datastore.ErrConflict
	}
	return err
}

func (s *scyllaProductListingOperationStore) reserveProductListingOperation(ctx context.Context, op productListingRepairOperation) error {
	ok, err := s.cas(ctx, "UPDATE "+namespaceCatalogFencesTable+
		" SET epoch=?,pending=1,owner_operation=? WHERE uid=? IF epoch=? AND pending=0 AND owner_operation=null",
		op.Epoch, op.ID, mustRepairUUID(op.NamespaceUID), op.Epoch-1)
	if err == nil && !ok {
		err = datastore.ErrConflict
	}
	return err
}

func (s *scyllaProductListingOperationStore) markProductListingOperation(ctx context.Context, op productListingRepairOperation, before, after string) error {
	ok, err := s.cas(ctx, "UPDATE "+productListingOperationsTable+
		" SET phase=? WHERE job='repair' AND operation=? IF phase=?", after, mustRepairUUID(op.ID), before)
	if err == nil && !ok {
		return datastore.ErrConflict
	}
	return err
}

func (s *scyllaProductListingOperationStore) insertProductListingOperation(ctx context.Context, op productListingRepairOperation) (bool, error) {
	row := op.Resource
	ok, err := s.cas(ctx, "UPDATE "+productsByNamespaceShard+
		" SET repair_owner_operation=? WHERE namespace=? AND shard=? IF repair_owner_operation=?",
		mustRepairUUID(op.ID), row.Namespace, productNamespaceShard(row.UID), op.PreviousGate)
	if err != nil || !ok {
		return false, errors.Join(err, datastore.ErrConflict)
	}
	// Both conditions are in one table and one namespace/shard Paxos partition.
	return s.cas(ctx, "BEGIN BATCH UPDATE "+productsByNamespaceShard+
		" SET repair_owner_operation=? WHERE namespace=? AND shard=? IF repair_owner_operation=?; INSERT INTO "+
		productsByNamespaceShard+" (namespace,shard,creation_timestamp,uid) VALUES (?,?,?,?) IF NOT EXISTS; APPLY BATCH",
		mustRepairUUID(op.ID), row.Namespace, productNamespaceShard(row.UID), mustRepairUUID(op.ID),
		row.Namespace, productNamespaceShard(row.UID), row.CreationTimestamp, mustRepairUUID(row.UID))
}

func (s *scyllaProductListingOperationStore) retireProductListingGate(ctx context.Context, op productListingRepairOperation) error {
	// Verify the bound durable identity before touching any permission.
	current, err := s.readOperation(ctx, op.ID)
	if err != nil || !sameProductListingOperation(current, op) {
		return errors.Join(err, datastore.ErrRepairRequired)
	}
	fence, err := s.readFence(ctx, mustRepairUUID(op.NamespaceUID))
	if err != nil {
		return err
	}
	if fence.Pending == 1 && (fence.OwnerOperation == nil || *fence.OwnerOperation != op.ID) {
		return fmt.Errorf("%w: Product operation is not the namespace owner", datastore.ErrRepairRequired)
	}
	if fence.Epoch < op.Epoch-1 || (fence.Epoch == op.Epoch && fence.Pending == 1 &&
		(fence.OwnerOperation == nil || *fence.OwnerOperation != op.ID)) {
		return datastore.ErrRepairRequired
	}
	for _, previous := range []*gocql.UUID{uuidPointer(op.ID), op.PreviousGate} {
		ok, err := s.cas(ctx, "UPDATE "+productsByNamespaceShard+
			" SET repair_owner_operation=? WHERE namespace=? AND shard=? IF repair_owner_operation=?",
			op.RetiredGate, op.Resource.Namespace, productNamespaceShard(op.Resource.UID), previous)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	gate, err := s.readGate(ctx, op.Resource)
	if err != nil {
		return err
	}
	if gate == nil || gate.String() == op.ID || (op.PreviousGate != nil && *gate == *op.PreviousGate) {
		return datastore.ErrRepairRequired
	}
	// Every gate successor is fresh and never reused. Neither delayed claim nor
	// delayed insert can match a successor, including another completed repair.
	return nil
}

func uuidPointer(value string) *gocql.UUID {
	id := mustRepairUUID(value)
	return &id
}

func sameProductListingOperation(a, b productListingRepairOperation) bool {
	return validProductListingOperation(a) && a.ID == b.ID && a.NamespaceUID == b.NamespaceUID &&
		a.Epoch == b.Epoch && a.RetiredGate == b.RetiredGate &&
		((a.PreviousGate == nil && b.PreviousGate == nil) ||
			(a.PreviousGate != nil && b.PreviousGate != nil && *a.PreviousGate == *b.PreviousGate)) &&
		a.Resource.Namespace == b.Resource.Namespace && a.Resource.UID == b.Resource.UID &&
		a.Resource.Name == b.Resource.Name && a.Resource.ResourceVersion == b.Resource.ResourceVersion &&
		a.Resource.CreationTimestamp.Equal(b.Resource.CreationTimestamp)
}

func (s *scyllaProductListingOperationStore) releaseProductListingOperation(ctx context.Context, op productListingRepairOperation) error {
	ok, err := s.cas(ctx, "UPDATE "+namespaceCatalogFencesTable+
		" SET pending=0,owner_operation=null WHERE uid=? IF epoch=? AND pending=1 AND owner_operation=?",
		mustRepairUUID(op.NamespaceUID), op.Epoch, op.ID)
	if err != nil || ok {
		return err
	}
	fence, err := s.readFence(ctx, mustRepairUUID(op.NamespaceUID))
	if err != nil {
		return err
	}
	if fence.Epoch > op.Epoch {
		// A successor already superseded this reservation. Never release it.
		return nil
	}
	if fence.Epoch >= op.Epoch && fence.Pending == 0 && fence.OwnerOperation == nil {
		return nil
	}
	if fence.Epoch == op.Epoch-1 && fence.Pending == 0 && fence.OwnerOperation == nil {
		// Revoke a not-yet-arrived namespace reservation using its old epoch.
		ok, err = s.cas(ctx, "UPDATE "+namespaceCatalogFencesTable+
			" SET epoch=? WHERE uid=? IF epoch=? AND pending=0 AND owner_operation=null",
			op.Epoch, mustRepairUUID(op.NamespaceUID), op.Epoch-1)
		if err != nil || ok {
			return err
		}
	}
	return datastore.ErrRepairRequired
}

func (s *scyllaProductListingOperationStore) completeProductListingOperation(ctx context.Context, op productListingRepairOperation) error {
	sweep := &scyllaProductListingSweep{store: &scyllaDatastore{session: s.repair.session}}
	if err := sweep.deferProductListing(ctx, op.Resource); err != nil {
		return err
	}
	_, err := s.cas(ctx, "UPDATE "+productListingOperationsTable+
		" SET phase='settled' WHERE job='repair' AND operation=? IF phase IN ('prepared','reserved','inserting')", mustRepairUUID(op.ID))
	if err != nil {
		return err
	}
	_, err = s.cas(ctx, "DELETE FROM "+productListingOperationsTable+
		" WHERE job='repair' AND operation=? IF phase='settled'", mustRepairUUID(op.ID))
	return err
}

func (s *scyllaProductListingOperationStore) readOperation(ctx context.Context, id string) (productListingRepairOperation, error) {
	var op productListingRepairOperation
	var operation, namespaceUID, uid gocql.UUID
	err := s.repair.session.Session.Query("SELECT operation,namespace_uid,namespace,creation_timestamp,uid,name,resource_version,"+
		"fence_epoch,previous_gate,retired_gate,phase FROM "+productListingOperationsTable+" WHERE job='repair' AND operation=?",
		mustRepairUUID(id)).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&operation, &namespaceUID, &op.Resource.Namespace, &op.Resource.CreationTimestamp,
			&uid, &op.Resource.Name, &op.Resource.ResourceVersion, &op.Epoch, &op.PreviousGate, &op.RetiredGate, &op.Phase)
	op.ID, op.NamespaceUID, op.Resource.UID, op.Resource.Kind = operation.String(), namespaceUID.String(), uid.String(), "Product"
	return op, err
}
