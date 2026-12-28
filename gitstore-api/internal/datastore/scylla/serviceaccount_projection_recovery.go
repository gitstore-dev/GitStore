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

type serviceAccountCompletionStore interface {
	serviceAccountAuthority(context.Context, string) (*serviceAccountRow, error)
	serviceAccountUIDReservation(context.Context, gocql.UUID) (*serviceAccountIndexRow, error)
	serviceAccountListingProjection(context.Context, *serviceAccountRow) (*serviceAccountListingRow, error)
	completeServiceAccountEnrollmentCAS(context.Context, *serviceAccountRow) error
}

type serviceAccountRecoveryStore interface {
	serviceAccountCompletionStore
	insertMissingServiceAccountListingProjection(context.Context, *serviceAccountRow) (bool, error)
}

func serviceAccountDeletionAuthority(ctx context.Context, store serviceAccountCompletionStore, uid string) (*serviceAccountRow, error) {
	parsed, err := gocql.ParseUUID(uid)
	if err != nil {
		return nil, datastore.ErrNotFound
	}
	reservation, err := store.serviceAccountUIDReservation(ctx, parsed)
	if err != nil {
		return nil, err
	}
	row, err := store.serviceAccountAuthority(ctx, reservation.Name)
	if err != nil {
		return nil, err
	}
	if !row.EnrollmentComplete || row.UID != parsed || reservation.UID != parsed ||
		row.Name != reservation.Name || !row.CreationTimestamp.Equal(reservation.CreationTimestamp) {
		return nil, datastore.ErrNotFound
	}
	return row, nil
}

func (s *scyllaDatastore) repairServiceAccountEnrollmentProjection(ctx context.Context, expected *serviceAccountRow) (bool, error) {
	return maintainServiceAccountProjection(ctx, s, expected)
}

// maintainServiceAccountProjection is the automatic maintenance lane. Only the
// positive listing restore writes; incomplete enrollment stays a conflict, and
// the store exposes no listing or authority deletion.
func maintainServiceAccountProjection(ctx context.Context, store serviceAccountRecoveryStore, expected *serviceAccountRow) (bool, error) {
	if expected != nil && expected.EnrollmentComplete {
		return restoreCompletedServiceAccountListing(ctx, store, expected)
	}
	return false, recoverServiceAccountEnrollment(ctx, store, expected)
}

// restoreCompletedServiceAccountListing only inserts a missing listing row for
// a completed, live authority incarnation. It never deletes, updates, completes
// enrollment or infers vacancy. The row is a pure function of that identity and
// is inserted IF NOT EXISTS, so a delayed insert can only recreate the row the
// lifecycle itself writes. Readers resolve every listing row through the UID
// reservation and authority, so an insert landing after deletion stays hidden.
func restoreCompletedServiceAccountListing(ctx context.Context, store serviceAccountRecoveryStore, authority *serviceAccountRow) (bool, error) {
	if authority == nil || !authority.EnrollmentComplete || authority.Name == "" ||
		authority.UID == (gocql.UUID{}) || authority.CreationTimestamp.IsZero() || authority.ResourceVersion == "" {
		return false, fmt.Errorf("service account listing restore identity: %w", datastore.ErrInvalidArgument)
	}
	if authority.DeletionTimestamp != nil {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, err := store.serviceAccountAuthority(ctx, authority.Name)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, datastore.ErrNotFound
	}
	if err != nil {
		return false, err
	}
	if current == nil || !current.EnrollmentComplete || current.DeletionTimestamp != nil ||
		current.ResourceVersion == "" {
		return false, datastore.ErrConflict
	}
	if current.Name != authority.Name || current.UID != authority.UID ||
		!current.CreationTimestamp.Equal(authority.CreationTimestamp) {
		return false, datastore.ErrConflict
	}
	authority = current
	reservation, err := store.serviceAccountUIDReservation(ctx, authority.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, fmt.Errorf("service account %q has no UID reservation: %w", authority.Name, datastore.ErrConflict)
	}
	if err != nil {
		return false, err
	}
	if reservation == nil || reservation.UID != authority.UID || reservation.Name != authority.Name ||
		!reservation.CreationTimestamp.Equal(authority.CreationTimestamp) {
		return false, fmt.Errorf("service account %q UID reservation conflicts: %w", authority.Name, datastore.ErrConflict)
	}
	listing, err := store.serviceAccountListingProjection(ctx, authority)
	if err == nil {
		if serviceAccountListingMatches(authority, listing) {
			return false, nil
		}
		return false, fmt.Errorf("service account %q listing conflicts: %w", authority.Name, datastore.ErrConflict)
	}
	if !errors.Is(err, datastore.ErrNotFound) {
		return false, err
	}
	applied, err := store.insertMissingServiceAccountListingProjection(ctx, authority)
	if err != nil {
		return false, err
	}
	return applied, nil
}

// resolveServiceAccountListing is the listing read contract: a listing row is
// visible only while its UID reservation and completed authority match it.
func resolveServiceAccountListing(ctx context.Context, store serviceAccountCompletionStore, listing *serviceAccountListingRow) (*serviceAccountRow, error) {
	reservation, err := store.serviceAccountUIDReservation(ctx, listing.UID)
	if err != nil {
		return nil, err
	}
	row, err := store.serviceAccountAuthority(ctx, reservation.Name)
	if err != nil {
		return nil, err
	}
	if !row.EnrollmentComplete || row.UID != listing.UID || !row.CreationTimestamp.Equal(reservation.CreationTimestamp) ||
		row.Name != listing.Name || !row.CreationTimestamp.Equal(listing.CreationTimestamp) {
		return nil, datastore.ErrNotFound
	}
	return row, nil
}

func recoverServiceAccountEnrollment(ctx context.Context, store serviceAccountRecoveryStore, expected *serviceAccountRow) error {
	if expected == nil || expected.Name == "" || expected.UID == (gocql.UUID{}) || expected.CreationTimestamp.IsZero() {
		return fmt.Errorf("service account recovery identity: %w", datastore.ErrInvalidArgument)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if expected.EnrollmentComplete {
		return nil
	}
	// A version claim does not fence an already dispatched cross-partition
	// projection write. Completion could enable deletion before that write lands.
	return fmt.Errorf("automatic ServiceAccount enrollment recovery requires a durable lifecycle fence: %w", datastore.ErrConflict)
}

func sameServiceAccountRecoveryIdentity(left, right *serviceAccountRow) bool {
	return left != nil && right != nil &&
		left.Name != "" && left.Name == right.Name &&
		left.UID != (gocql.UUID{}) && left.UID == right.UID &&
		!left.CreationTimestamp.IsZero() && left.CreationTimestamp.Equal(right.CreationTimestamp) &&
		left.Generation == right.Generation &&
		left.ResourceVersion != "" && left.ResourceVersion == right.ResourceVersion &&
		sameServiceAccountDeletionTimestamp(left.DeletionTimestamp, right.DeletionTimestamp)
}
