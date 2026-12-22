// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

type categoryAuthorityConflict struct{ error }

func checkCategoryAuthorityConflict(current, requested *datastore.CategoryTaxonomy) error {
	if current.UID == requested.UID && current.Name == requested.Name {
		return nil
	}
	err := fmt.Errorf("%w: category taxonomy uid %s already has a different authoritative row",
		datastore.ErrAlreadyExists, requested.UID)
	if current.UID != requested.UID {
		return err
	}
	return categoryAuthorityConflict{err}
}

func (e categoryAuthorityConflict) Unwrap() error { return e.error }

// A rejected duplicate create must not publish the caller's owner references
// over the existing authority's projection.
func categoryCreateOwnerReferencesIfNew(existed *bool, apply func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if *existed {
			return nil
		}
		return apply(ctx)
	}
}

// executeCategoryCreation retains authority and lookup reservations once an
// authority write may have committed. Neither rollback nor projection cleanup
// can settle delayed cross-partition writes. Retention is not recovery.
func (s *scyllaDatastore) executeCategoryCreation(
	ctx context.Context,
	name, uid, authority mutationAction,
	projections ...mutationAction,
) error {
	authorityMayExist := false
	conflictingAuthority := false
	// Delayed projection writes can outlive an authority rollback, and delayed
	// compensating deletions can undo a subsequent roll-forward.
	authority.Compensate = nil
	for index := range projections {
		projections[index].Compensate = nil
	}
	for index, action := range []*mutationAction{&name, &uid} {
		compensate := action.Compensate
		isUID := index == 1
		action.Compensate = func(ctx context.Context) error {
			// A UID reservation for the same key also serves the conflicting authority.
			if authorityMayExist || (isUID && conflictingAuthority) || compensate == nil {
				return nil
			}
			return compensate(ctx)
		}
	}
	applyAuthority := authority.Apply
	authority.Apply = func(ctx context.Context) error {
		authorityMayExist = true
		err := applyAuthority(ctx)
		var conflict categoryAuthorityConflict
		if errors.As(err, &conflict) {
			authorityMayExist = false
			conflictingAuthority = true
		}
		return err
	}
	actions := append([]mutationAction{name, uid, authority}, projections...)
	err := s.mutations.execute(ctx, actions...)
	if err != nil && authorityMayExist {
		return datastore.NewRepairRequiredError(authority.Step, err,
			errors.New("category authority may exist; authority and lookup reservations retained pending settlement"))
	}
	return err
}
