// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

// ProvisionLocalServiceAccounts verifies the entire configuration before any
// enrollment. The local provider is development-only; the new provider is not
// published until all enrollments succeed.
func (s *scyllaDatastore) ProvisionLocalServiceAccounts(ctx context.Context, accounts []*datastore.ServiceAccount) error {
	names := make(map[string]struct{}, len(accounts))
	uids := make(map[string]struct{}, len(accounts))
	for _, account := range accounts {
		if account == nil || account.Name == "" || account.CreationActor != datastore.LocalServiceAccountActor {
			return fmt.Errorf("%w: invalid configured ServiceAccount", datastore.ErrInvalidArgument)
		}
		if _, ok := names[account.Name]; ok {
			return fmt.Errorf("%w: duplicate configured ServiceAccount name", datastore.ErrInvalidArgument)
		}
		if _, ok := uids[account.UID]; ok {
			return fmt.Errorf("%w: duplicate configured ServiceAccount UID", datastore.ErrInvalidArgument)
		}
		names[account.Name] = struct{}{}
		uids[account.UID] = struct{}{}
		if account.CreationTimestamp.IsZero() {
			account.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond)
		}
		if _, err := s.localServiceAccountAuthority(ctx, account); err != nil {
			return fmt.Errorf("configured ServiceAccount %q: %w", account.Name, err)
		}
	}
	for _, account := range accounts {
		row, err := s.localServiceAccountAuthority(ctx, account)
		if err != nil {
			return fmt.Errorf("configured ServiceAccount %q: %w", account.Name, err)
		}
		if row == nil {
			if err := s.CreateServiceAccount(ctx, account); err != nil {
				// An interrupted enrollment, or an identical concurrent
				// enrollment, can be resumed from its authoritative row.
				row, checkErr := s.localServiceAccountAuthority(ctx, account)
				if checkErr != nil || row == nil {
					return fmt.Errorf("create configured ServiceAccount %q: %w", account.Name, errors.Join(err, checkErr))
				}
				if resumeErr := s.resumeLocalServiceAccount(ctx, row); resumeErr != nil {
					return fmt.Errorf("resume configured ServiceAccount %q: %w", account.Name, errors.Join(err, resumeErr))
				}
			}
		} else if err := s.resumeLocalServiceAccount(ctx, row); err != nil {
			return fmt.Errorf("resume configured ServiceAccount %q: %w", account.Name, err)
		}
		verified, err := s.localServiceAccountAuthority(ctx, account)
		if err != nil || verified == nil || !verified.EnrollmentComplete {
			return fmt.Errorf("verify configured ServiceAccount %q: %w", account.Name, errors.Join(datastore.ErrConflict, err))
		}
	}
	return nil
}

// A missing authority plus an existing UID reservation is retirement
// evidence, not permission to recreate an identity.
func (s *scyllaDatastore) localServiceAccountAuthority(ctx context.Context, account *datastore.ServiceAccount) (*serviceAccountRow, error) {
	uid, err := gocql.ParseUUID(account.UID)
	if err != nil || uid.String() != account.UID {
		return nil, fmt.Errorf("%w: invalid configured UID", datastore.ErrInvalidArgument)
	}
	row, rowErr := s.serviceAccountAuthority(ctx, account.Name)
	if rowErr != nil && !errors.Is(rowErr, datastore.ErrNotFound) {
		return nil, rowErr
	}
	reservation, reservationErr := s.serviceAccountUIDReservation(ctx, uid)
	if reservationErr != nil && !errors.Is(reservationErr, datastore.ErrNotFound) {
		return nil, reservationErr
	}
	if row == nil {
		if reservation != nil {
			return nil, fmt.Errorf("%w: UID was previously reserved or retired", datastore.ErrConflict)
		}
		candidate, err := toServiceAccountRow(account)
		if err != nil {
			return nil, err
		}
		listing, err := s.serviceAccountListingProjection(ctx, candidate)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return nil, err
		}
		if listing != nil {
			return nil, fmt.Errorf("%w: UID has existing listing evidence", datastore.ErrConflict)
		}
		return nil, nil
	}
	existing, err := fromServiceAccountRow(row)
	if err != nil {
		return nil, err
	}
	if err := datastore.ValidateLocalServiceAccount(existing, account); err != nil {
		return nil, err
	}
	if reservation == nil {
		if row.EnrollmentComplete {
			return nil, fmt.Errorf("%w: completed identity has no UID reservation", datastore.ErrConflict)
		}
	} else if !sameServiceAccountReservation(row, reservation) {
		return nil, fmt.Errorf("%w: UID reservation belongs to another identity", datastore.ErrConflict)
	}
	if !row.EnrollmentComplete && row.EnrollmentToken == (gocql.UUID{}) {
		return nil, fmt.Errorf("%w: incomplete identity lacks enrollment fencing", datastore.ErrConflict)
	}
	listing, err := s.serviceAccountListingProjection(ctx, row)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	if listing != nil && !serviceAccountListingMatches(row, listing) {
		return nil, fmt.Errorf("%w: listing belongs to another identity", datastore.ErrConflict)
	}
	return row, nil
}

func (s *scyllaDatastore) resumeLocalServiceAccount(ctx context.Context, row *serviceAccountRow) error {
	if row.EnrollmentComplete {
		if _, err := restoreCompletedServiceAccountListing(ctx, s, row); err != nil {
			return err
		}
		verified, err := verifiedCompletedServiceAccountEnrollment(ctx, s, row)
		if err != nil {
			return err
		}
		if verified == nil {
			return datastore.ErrConflict
		}
		return nil
	}
	// UID reservations are never released, so a delayed write from this
	// incarnation cannot reserve the UID for a later incarnation.
	if row.EnrollmentToken == (gocql.UUID{}) {
		return datastore.ErrConflict
	}
	applied, err := s.reserveServiceAccountUID(ctx, row)
	if err != nil {
		return err
	}
	if !applied {
		reservation, err := s.serviceAccountUIDReservation(ctx, row.UID)
		if err != nil {
			return err
		}
		if !sameServiceAccountReservation(row, reservation) {
			return datastore.ErrConflict
		}
	}
	if err := s.insertServiceAccountListingProjection(ctx, row); err != nil {
		return err
	}
	return s.completeServiceAccountEnrollment(ctx, row)
}
