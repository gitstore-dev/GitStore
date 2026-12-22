// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

const namespaceCatalogFencesTable = "namespace_catalog_fences_by_uid"

type namespaceCatalogFence struct {
	Epoch          int64   `db:"epoch"`
	Pending        int64   `db:"pending"`
	OwnerOperation *string `db:"owner_operation"`
}

func (s *scyllaDatastore) loadNamespaceCatalogFence(ctx context.Context, uid gocql.UUID) (namespaceCatalogFence, error) {
	fence, err := s.readNamespaceCatalogFence(ctx, uid)
	if !errors.Is(err, gocql.ErrNotFound) {
		return fence, err
	}
	applied, err := s.session.Query("INSERT INTO "+namespaceCatalogFencesTable+" (uid,epoch,pending) VALUES (?,?,?) IF NOT EXISTS", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(uid, int64(0), int64(0)).ExecCASRelease()
	if err != nil || applied {
		return fence, err
	}
	return s.readNamespaceCatalogFence(ctx, uid)
}

func (s *scyllaDatastore) readNamespaceCatalogFence(ctx context.Context, uid gocql.UUID) (namespaceCatalogFence, error) {
	var row struct {
		Epoch          *int64  `db:"epoch"`
		Pending        *int64  `db:"pending"`
		OwnerOperation *string `db:"owner_operation"`
	}
	err := s.session.Query("SELECT epoch,pending,owner_operation FROM "+namespaceCatalogFencesTable+" WHERE uid=?", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(uid).GetRelease(&row)
	if err != nil {
		return namespaceCatalogFence{}, err
	}
	if row.Epoch == nil || row.Pending == nil || *row.Epoch < 0 || *row.Pending < 0 || *row.Pending > 1 {
		return namespaceCatalogFence{}, fmt.Errorf("%w: namespace catalog fence %s has invalid state", datastore.ErrRepairRequired, uid)
	}
	if row.OwnerOperation != nil {
		if strings.HasPrefix(*row.OwnerOperation, productCatalogOwnerPrefix) {
			if *row.Pending != 1 || !validProductCatalogOwner(*row.OwnerOperation) {
				return namespaceCatalogFence{}, fmt.Errorf("%w: namespace catalog fence %s has invalid Product ownership", datastore.ErrRepairRequired, uid)
			}
			return namespaceCatalogFence{Epoch: *row.Epoch, Pending: *row.Pending, OwnerOperation: row.OwnerOperation}, nil
		}
		if strings.HasPrefix(*row.OwnerOperation, namespaceRetirementPrefix) {
			owner, err := decodeNamespaceRetirementOperation(*row.OwnerOperation)
			if err != nil || !validNamespaceRetirementPending(*row.Pending, owner.Phase) ||
				owner.Epoch != *row.Epoch || owner.NamespaceUID != uid.String() {
				return namespaceCatalogFence{}, fmt.Errorf("%w: namespace catalog fence %s has invalid retirement ownership", datastore.ErrRepairRequired, uid)
			}
			return namespaceCatalogFence{Epoch: *row.Epoch, Pending: *row.Pending, OwnerOperation: row.OwnerOperation}, nil
		}
		owner, err := decodeNamespaceCatalogOwner(*row.OwnerOperation)
		if err != nil || (*row.Pending == 0) != (owner.Phase == datastore.ProductVariantNamespaceClosed) ||
			owner.Epoch != *row.Epoch || owner.Source.NamespaceUID != uid.String() {
			return namespaceCatalogFence{}, fmt.Errorf("%w: namespace catalog fence %s has invalid ownership", datastore.ErrRepairRequired, uid)
		}
	}
	return namespaceCatalogFence{Epoch: *row.Epoch, Pending: *row.Pending, OwnerOperation: row.OwnerOperation}, nil
}

func (s *scyllaDatastore) releaseNamespaceCatalog(ctx context.Context, namespaceUID string, epoch int64) error {
	// A retry could hide an applied release behind a later not-applied result.
	applied, err := s.session.Query(
		"UPDATE "+namespaceCatalogFencesTable+" SET pending=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil,
	).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(int64(0), mustParseUUID(namespaceUID), epoch, int64(1), nil).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: release namespace catalog reservation: %w", err)
	}
	if applied {
		return nil
	}
	current, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(namespaceUID))
	if err != nil {
		return fmt.Errorf("scylla: confirm namespace catalog release: %w", err)
	}
	if current.Epoch > epoch || (current.Epoch == epoch && current.Pending == 0) {
		return nil
	}
	return fmt.Errorf("scylla: namespace catalog release did not match epoch %d: %w", epoch, datastore.ErrConflict)
}
