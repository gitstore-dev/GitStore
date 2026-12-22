// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const (
	productRepositoryReserved = "reserved"
	productRepositoryLive     = "live"
	productRepositoryRetired  = "retired"
)

type productRepositoryFence struct {
	Generation    int64  `json:"generation"`
	LeaseEpoch    int64  `json:"leaseEpoch"`
	Operation     string `json:"operation"`
	LeaseOwner    string `json:"leaseOwner,omitempty"`
	NamespaceUID  string `json:"namespaceUID"`
	CreatedMillis int64  `json:"createdMillis"`
	State         string `json:"state"`
}

func validateProductRepositoryFence(fence productRepositoryFence) error {
	validUUID := func(value string) bool {
		id, err := uuid.Parse(value)
		return err == nil && id != uuid.Nil && id.String() == value
	}
	if fence.Generation < 1 || fence.LeaseEpoch < 0 ||
		!validUUID(fence.Operation) || !validUUID(fence.NamespaceUID) ||
		(fence.LeaseEpoch == 0 && fence.LeaseOwner != "") ||
		(fence.LeaseEpoch > 0 && !validUUID(fence.LeaseOwner)) ||
		(fence.State != productRepositoryReserved && fence.State != productRepositoryLive && fence.State != productRepositoryRetired) {
		return datastore.ErrRepairRequired
	}
	return nil
}

func encodeProductRepositoryFence(fence productRepositoryFence) (string, error) {
	if err := validateProductRepositoryFence(fence); err != nil {
		return "", err
	}
	raw, err := json.Marshal(fence)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func decodeProductRepositoryFence(raw string) (productRepositoryFence, error) {
	var fence productRepositoryFence
	if len(raw) == 0 || len(raw) > 512 {
		return fence, datastore.ErrRepairRequired
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&fence) != nil || decoder.Decode(new(any)) != io.EOF {
		return fence, datastore.ErrRepairRequired
	}
	if err := validateProductRepositoryFence(fence); err != nil {
		return fence, err
	}
	return fence, nil
}

func compareProductRepositoryFence(previous *productRepositoryFence, next productRepositoryFence) error {
	if err := validateProductRepositoryFence(next); err != nil {
		return err
	}
	if previous == nil {
		return nil
	}
	if err := validateProductRepositoryFence(*previous); err != nil {
		return err
	}
	if next.Generation < previous.Generation {
		return datastore.ErrConflict
	}
	if next.Generation > previous.Generation {
		return nil
	}
	if next.Operation != previous.Operation || next.NamespaceUID != previous.NamespaceUID ||
		next.CreatedMillis != previous.CreatedMillis || next.LeaseEpoch < previous.LeaseEpoch {
		return datastore.ErrConflict
	}
	if previous.State == productRepositoryRetired && next.State != productRepositoryRetired {
		return datastore.ErrConflict
	}
	if next.LeaseEpoch == previous.LeaseEpoch &&
		(next.LeaseOwner != previous.LeaseOwner ||
			(previous.State == productRepositoryLive && next.State == productRepositoryReserved)) {
		return datastore.ErrConflict
	}
	return nil
}

func productRepositoryTransition(previous *productRepositoryFence, requested productRepositoryFence) (productRepositoryFence, error) {
	if previous != nil && previous.State == productRepositoryRetired && requested.State == productRepositoryReserved &&
		previous.Generation == requested.Generation && previous.Operation == requested.Operation {
		requested.State = productRepositoryRetired
	}
	if err := compareProductRepositoryFence(previous, requested); err != nil {
		return productRepositoryFence{}, err
	}
	return requested, nil
}

func guardLegacyProductRepositoryWrite(row ProjectionRecord, statement string, args []any) (string, []any) {
	if row.Kind != "Product" {
		return statement, args
	}
	guard := "UPDATE " + repositoryResourcesTable +
		" SET product_membership_fence=null WHERE repository_id=? AND shard=? AND kind='' AND uid=? IF product_membership_fence=null"
	values := []any{mustParseUUID(row.RepositoryID), row.Shard, mustParseUUID(row.UID)}
	return "BEGIN BATCH " + guard + "; " + statement + "; APPLY BATCH", append(values, args...)
}

func (s *scyllaDatastore) writeProductRepositoryMembership(
	ctx context.Context,
	intent productMutationIntent,
	row *productRow,
	retired bool,
) error {
	state := productRepositoryLive
	if retired {
		state = productRepositoryRetired
	}
	return s.changeProductRepositoryMembership(ctx, intent, row, state)
}

func (s *scyllaDatastore) reserveProductRepositoryMembership(ctx context.Context, intent productMutationIntent, row *productRow) error {
	return s.changeProductRepositoryMembership(ctx, intent, row, productRepositoryReserved)
}

func sameProductRepository(first, second *productRow) bool {
	return first != nil && second != nil && first.RepositoryID != nil && second.RepositoryID != nil &&
		*first.RepositoryID == *second.RepositoryID
}

func (s *scyllaDatastore) settleProductRepositoryMutation(
	ctx context.Context,
	intent productMutationIntent,
	previous, next *productRow,
	committed bool,
) error {
	if committed {
		if next != nil && next.RepositoryID != nil {
			if err := s.writeProductRepositoryMembership(ctx, intent, next, false); err != nil {
				return err
			}
		}
		if previous != nil && previous.RepositoryID != nil && !sameProductRepository(previous, next) {
			return s.writeProductRepositoryMembership(ctx, intent, previous, true)
		}
		return nil
	}
	if previous != nil && previous.RepositoryID != nil {
		if err := s.writeProductRepositoryMembership(ctx, intent, previous, false); err != nil {
			return err
		}
	}
	if next != nil && next.RepositoryID != nil && !sameProductRepository(previous, next) {
		return s.writeProductRepositoryMembership(ctx, intent, next, true)
	}
	return nil
}

func (s *scyllaDatastore) changeProductRepositoryMembership(
	ctx context.Context,
	intent productMutationIntent,
	row *productRow,
	state string,
) error {
	return changeProductRepositoryMembership(ctx, scyllaProductRepositoryStore{s}, intent, row, state)
}

type productRepositoryStore interface {
	read(context.Context, *productRow, int8) (*string, error)
	compareAndSwap(context.Context, *productRow, int8, *string, string, string) (bool, error)
}

type scyllaProductRepositoryStore struct{ store *scyllaDatastore }

func (s scyllaProductRepositoryStore) read(ctx context.Context, row *productRow, shard int8) (*string, error) {
	var before *string
	err := s.store.session.Session.Query(
		"SELECT product_membership_fence FROM "+repositoryResourcesTable+
			" WHERE repository_id=? AND shard=? AND kind='' AND uid=?",
		*row.RepositoryID, shard, row.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&before)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	return before, err
}

func (s scyllaProductRepositoryStore) compareAndSwap(
	ctx context.Context, row *productRow, shard int8, before *string, next, state string,
) (bool, error) {
	var beforeValue any
	if before != nil {
		beforeValue = *before
	}
	marker := "UPDATE " + repositoryResourcesTable +
		" SET product_membership_fence=? WHERE repository_id=? AND shard=? AND kind='' AND uid=? IF product_membership_fence=?"
	args := []any{next, *row.RepositoryID, shard, row.UID, beforeValue}
	if state == productRepositoryReserved {
		return s.store.translationIndexCAS(ctx, marker, args...)
	}
	statement := "DELETE FROM " + repositoryResourcesTable + " WHERE repository_id=? AND shard=? AND kind='Product' AND uid=?"
	values := []any{*row.RepositoryID, shard, row.UID}
	if state == productRepositoryLive {
		statement = "INSERT INTO " + repositoryResourcesTable +
			" (repository_id,shard,kind,uid,namespace,name,creation_timestamp) VALUES (?,?,'Product',?,?,?,?)"
		values = append(values, row.Namespace, row.Name, row.CreationTimestamp)
	}
	return s.store.translationIndexCAS(ctx, "BEGIN BATCH "+marker+"; "+statement+"; APPLY BATCH", append(args, values...)...)
}

func changeProductRepositoryMembership(
	ctx context.Context, store productRepositoryStore, intent productMutationIntent, row *productRow, state string,
) error {
	if row == nil || row.RepositoryID == nil || *row.RepositoryID == (gocql.UUID{}) ||
		row.NamespaceUID != intent.NamespaceUID || row.UID != intent.ProductUID ||
		!scyllaTimestampEqual(row.CreationTimestamp, intent.CreationTimestamp) || store == nil {
		return datastore.ErrRepairRequired
	}
	fence := productRepositoryFence{
		Generation: intent.UIDClaimGeneration, LeaseEpoch: intent.LeaseEpoch,
		Operation: intent.OperationID, NamespaceUID: intent.NamespaceUID.String(),
		CreatedMillis: intent.CreationTimestamp.UnixMilli(), State: state,
	}
	if intent.LeaseOwner != nil {
		fence.LeaseOwner = *intent.LeaseOwner
	}
	shard := categoryProductShard(row.UID.String())
	for range 4 {
		before, err := store.read(ctx, row, shard)
		if err != nil {
			return err
		}
		var prior *productRepositoryFence
		if before != nil {
			decoded, err := decodeProductRepositoryFence(*before)
			if err != nil {
				return err
			}
			prior = &decoded
		}
		transition, err := productRepositoryTransition(prior, fence)
		if err != nil {
			return err
		}
		next, err := encodeProductRepositoryFence(transition)
		if err != nil {
			return err
		}
		applied, err := store.compareAndSwap(ctx, row, shard, before, next, transition.State)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}
