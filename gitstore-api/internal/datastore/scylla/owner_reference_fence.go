// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

// The owner fence is one sentinel row in the owner's blocking-dependent
// partition of owner_reference_dependents: dependent_kind=” sorts before every
// real dependent kind (readers filter on dependent_kind > ”), and its
// resource_version is null while the owner is open and ownerFenceClosedValue
// once closed. Sharing the partition lets a fenced attachment be one
// single-partition conditional batch with the fence check, so attachment and
// CloseOwner are totally ordered by Paxos with no new table or lease.
const (
	ownerFenceDependentUID = "owner-fence"
	ownerFenceClosedValue  = "closed"
)

const ownerFenceGuard = `UPDATE owner_reference_dependents SET resource_version=null
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=true
		AND dependent_kind='' AND dependent_uid='` + ownerFenceDependentUID + `'
		IF resource_version=null`

func (s *scyllaDatastore) ownerFenceClosed(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID string) (bool, error) {
	var row struct {
		ResourceVersion string `db:"resource_version"`
	}
	err := s.session.Query(`SELECT resource_version FROM owner_reference_dependents
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=true
		AND dependent_kind='' AND dependent_uid=?`, nil).WithContext(ctx).
		Bind(scope.Namespace, scope.RepositoryID, ownerUID, ownerFenceDependentUID).GetRelease(&row)
	if err != nil {
		if errors.Is(err, gocql.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("scylla: read owner fence: %w", err)
	}
	return row.ResourceVersion == ownerFenceClosedValue, nil
}

func (s *scyllaDatastore) CloseOwner(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID string) (bool, error) {
	// Not applied means the fence is already closed, which is the goal state.
	if _, err := s.session.Query(`UPDATE owner_reference_dependents SET resource_version=?
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=true
		AND dependent_kind='' AND dependent_uid=?
		IF resource_version=null`, nil).WithContext(ctx).
		Bind(ownerFenceClosedValue, scope.Namespace, scope.RepositoryID, ownerUID, ownerFenceDependentUID).
		ExecCASRelease(); err != nil {
		return false, fmt.Errorf("scylla: close owner fence: %w", err)
	}
	return s.HasBlockingOwnerDependents(ctx, scope, ownerUID)
}

func (s *scyllaDatastore) ReleaseOwnerFence(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID string) error {
	if err := s.session.Query(`DELETE FROM owner_reference_dependents
		WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=true
		AND dependent_kind='' AND dependent_uid=?`, nil).WithContext(ctx).
		Bind(scope.Namespace, scope.RepositoryID, ownerUID, ownerFenceDependentUID).ExecRelease(); err != nil {
		return fmt.Errorf("scylla: release owner fence: %w", err)
	}
	return nil
}
