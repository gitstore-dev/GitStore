// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productCatalogOwnerPrefix = "product-membership/v1/"

func validProductCatalogOwner(owner string) bool {
	if !strings.HasPrefix(owner, productCatalogOwnerPrefix) {
		return false
	}
	value := strings.TrimPrefix(owner, productCatalogOwnerPrefix)
	id, err := uuid.Parse(value)
	return err == nil && id != uuid.Nil && id.String() == value
}

func (s *scyllaDatastore) productCatalogEpoch(ctx context.Context, namespaceUID gocql.UUID) (*int64, error) {
	fence, err := s.loadNamespaceCatalogFence(ctx, namespaceUID)
	if err != nil {
		return nil, err
	}
	if fence.Pending != 0 {
		return nil, datastore.ErrConflict
	}
	if fence.Epoch < 0 || fence.Epoch == math.MaxInt64 {
		return nil, datastore.ErrRepairRequired
	}
	epoch := fence.Epoch
	return &epoch, nil
}

func (s *scyllaDatastore) withProductCatalogReservation(
	ctx context.Context,
	intent productMutationIntent,
	epoch int64,
	operation func() error,
) error {
	if epoch < 0 || epoch == math.MaxInt64 {
		return datastore.ErrRepairRequired
	}
	owner := productCatalogOwnerPrefix + intent.OperationID
	if !validProductCatalogOwner(owner) || intent.NamespaceUID == (gocql.UUID{}) {
		return datastore.ErrRepairRequired
	}
	fence, err := s.loadNamespaceCatalogFence(ctx, intent.NamespaceUID)
	if err != nil {
		return err
	}
	if fence.Epoch != epoch || fence.Pending != 0 {
		return datastore.ErrConflict
	}
	var oldOwner any
	if fence.OwnerOperation != nil {
		oldOwner = *fence.OwnerOperation
	}
	if err := s.mutations.injector.Inject("reserve-product-catalog", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET epoch=?,pending=1,owner_operation=? WHERE uid=? IF epoch=? AND pending=0 AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(epoch+1, owner, intent.NamespaceUID, epoch, oldOwner).ExecCASRelease()
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("reserve-product-catalog", failureAfter); err != nil {
		return err
	}
	if err := operation(); err != nil {
		return err
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
	defer cancel()
	applied, err = s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET pending=0,owner_operation=null WHERE uid=? IF epoch=? AND pending=1 AND owner_operation=?", nil).
		WithContext(releaseCtx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(intent.NamespaceUID, epoch+1, owner).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("release Product catalog reservation: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) revokeProductCatalogReservation(
	ctx context.Context,
	intent productMutationIntent,
	expected int64,
	ensureLease func() error,
) error {
	if expected < 0 || expected == math.MaxInt64 {
		return datastore.ErrRepairRequired
	}
	owner := productCatalogOwnerPrefix + intent.OperationID
	if !validProductCatalogOwner(owner) {
		return datastore.ErrRepairRequired
	}
	for range 4 {
		if err := ensureLease(); err != nil {
			return err
		}
		fence, err := s.loadNamespaceCatalogFence(ctx, intent.NamespaceUID)
		if err != nil {
			return err
		}
		if fence.Epoch < expected {
			return datastore.ErrRepairRequired
		}
		if fence.Epoch > expected {
			if fence.OwnerOperation == nil || *fence.OwnerOperation != owner {
				return nil
			}
			if fence.Epoch != expected+1 || fence.Pending != 1 {
				return datastore.ErrRepairRequired
			}
			applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
				" SET pending=0,owner_operation=null WHERE uid=? IF epoch=? AND pending=1 AND owner_operation=?", nil).
				WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
				Bind(intent.NamespaceUID, fence.Epoch, owner).ExecCASRelease()
			if err != nil {
				return err
			}
			if applied {
				return nil
			}
			continue
		}
		if fence.Pending != 0 {
			return datastore.ErrRepairRequired
		}
		var oldOwner any
		if fence.OwnerOperation != nil {
			oldOwner = *fence.OwnerOperation
		}
		applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
			" SET epoch=?,owner_operation=null WHERE uid=? IF epoch=? AND pending=0 AND owner_operation=?", nil).
			WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
			Bind(expected+1, intent.NamespaceUID, expected, oldOwner).ExecCASRelease()
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return errors.Join(datastore.ErrProjectionNotReady, errors.New("product catalog reservation changed during recovery"))
}
