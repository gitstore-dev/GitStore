// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const namespaceCatalogFencesTable = "namespace_catalog_fences_by_uid"

const namespaceCatalogOrdinaryOwnerPrefix = "catalog:"

func isNamespaceCatalogOrdinaryOwner(owner string) bool {
	raw, ok := strings.CutPrefix(owner, namespaceCatalogOrdinaryOwnerPrefix)
	if !ok {
		return false
	}
	id, err := uuid.Parse(raw)
	return err == nil && id != uuid.Nil && id.String() == raw
}

type namespaceCatalogFence struct {
	Epoch          int64   `db:"epoch"`
	Pending        int64   `db:"pending"`
	OwnerOperation *string `db:"owner_operation"`
	// Variants counts live ProductVariants. Only an owned operation's release
	// changes it, while that operation exclusively holds the fence.
	Variants int64 `db:"variants"`
}

func (s *scyllaDatastore) loadNamespaceCatalogFence(ctx context.Context, uid gocql.UUID) (namespaceCatalogFence, error) {
	fence, err := s.readNamespaceCatalogFence(ctx, uid)
	if !errors.Is(err, gocql.ErrNotFound) {
		return fence, err
	}
	applied, err := s.session.Query("INSERT INTO "+namespaceCatalogFencesTable+" (uid,epoch,pending,variants) VALUES (?,?,?,?) IF NOT EXISTS", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(uid, int64(0), int64(0), int64(0)).ExecCASRelease()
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
		Variants       *int64  `db:"variants"`
	}
	err := s.session.Query("SELECT epoch,pending,owner_operation,variants FROM "+namespaceCatalogFencesTable+" WHERE uid=?", nil).
		WithContext(ctx).Consistency(gocql.Serial).Bind(uid).GetRelease(&row)
	if err != nil {
		return namespaceCatalogFence{}, err
	}
	if row.Epoch == nil || row.Pending == nil || row.Variants == nil || *row.Epoch < 0 || *row.Pending < 0 || *row.Pending > 1 || *row.Variants < 0 {
		return namespaceCatalogFence{}, fmt.Errorf("%w: namespace catalog fence %s has invalid state", datastore.ErrRepairRequired, uid)
	}
	if row.OwnerOperation != nil {
		if isNamespaceCatalogOrdinaryOwner(*row.OwnerOperation) {
			if *row.Pending != 1 {
				return namespaceCatalogFence{}, fmt.Errorf("%w: namespace catalog fence %s has invalid ownership", datastore.ErrRepairRequired, uid)
			}
		} else {
			owner, err := decodeNamespaceCatalogOwner(*row.OwnerOperation)
			if err != nil || (*row.Pending == 0) != (owner.Phase == datastore.ProductVariantNamespaceClosed) ||
				owner.Epoch != *row.Epoch || owner.Source.NamespaceUID != uid.String() {
				return namespaceCatalogFence{}, fmt.Errorf("%w: namespace catalog fence %s has invalid ownership", datastore.ErrRepairRequired, uid)
			}
		}
	}
	return namespaceCatalogFence{Epoch: *row.Epoch, Pending: *row.Pending, OwnerOperation: row.OwnerOperation, Variants: *row.Variants}, nil
}

// checkNamespaceVariantChildren blocks deletion of a namespace with live
// ProductVariants. The caller holds the catalog fence, so no ProductVariant
// operation can change the count until the delete releases it.
func (s *scyllaDatastore) checkNamespaceVariantChildren(ctx context.Context, namespaceUID string) error {
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(namespaceUID))
	if err != nil {
		return err
	}
	if fence.Variants > 0 {
		return datastore.ErrNamespaceNotEmpty
	}
	return nil
}

func (s *scyllaDatastore) releaseNamespaceCatalog(ctx context.Context, namespaceUID string, epoch int64) error {
	return s.releaseOwnedNamespaceCatalog(ctx, namespaceUID, epoch, nil)
}

func (s *scyllaDatastore) releaseOwnedNamespaceCatalog(ctx context.Context, namespaceUID string, epoch int64, owner *string) error {
	uid := mustParseUUID(namespaceUID)
	return settleNamespaceCatalogRelease(ctx, epoch, owner, func() (bool, error) {
		return s.session.Query(
			"UPDATE "+namespaceCatalogFencesTable+" SET pending=?,owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil,
		).WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
			Bind(int64(0), nil, uid, epoch, int64(1), owner).ExecCASRelease()
	}, func() (namespaceCatalogFence, error) {
		return s.readNamespaceCatalogFence(ctx, uid)
	})
}

func settleNamespaceCatalogRelease(ctx context.Context, epoch int64, owner *string, release func() (bool, error),
	read func() (namespaceCatalogFence, error),
) error {
	var releaseErr error
	for {
		applied, err := release()
		if err == nil && applied {
			return nil
		}
		if err != nil {
			releaseErr = fmt.Errorf("scylla: release namespace catalog reservation: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(releaseErr, err)
		}
		current, err := read()
		if err != nil {
			return errors.Join(releaseErr, fmt.Errorf("scylla: confirm namespace catalog release: %w", err))
		}
		if current.Epoch > epoch || (current.Epoch == epoch && current.Pending == 0) {
			return nil
		}
		if current.Epoch != epoch || current.Pending != 1 || !sameNamespaceCatalogOwner(current.OwnerOperation, owner) {
			return errors.Join(releaseErr, fmt.Errorf("scylla: namespace catalog release did not match epoch %d: %w", epoch, datastore.ErrConflict))
		}

		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(releaseErr, ctx.Err())
		case <-timer.C:
		}
	}
}

func sameNamespaceCatalogOwner(left, right *string) bool {
	return left == nil && right == nil || left != nil && right != nil && *left == *right
}
