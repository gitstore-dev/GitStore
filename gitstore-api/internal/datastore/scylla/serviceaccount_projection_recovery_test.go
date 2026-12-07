// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type fakeServiceAccountRecovery struct {
	authority    *serviceAccountRow
	reservation  *serviceAccountIndexRow
	listing      *serviceAccountListingRow
	reads        int
	writes       int
	casCalls     int
	casErr       error
	beforeCAS    func(*fakeServiceAccountRecovery)
	onRead       func(*fakeServiceAccountRecovery)
	listReads    int
	onListRead   func(*fakeServiceAccountRecovery)
	beforeInsert func(*fakeServiceAccountRecovery)
	insertCalls  int
}

func (s *fakeServiceAccountRecovery) serviceAccountAuthority(context.Context, string) (*serviceAccountRow, error) {
	s.reads++
	if s.onRead != nil {
		s.onRead(s)
	}
	if s.authority == nil {
		return nil, datastore.ErrNotFound
	}
	row := *s.authority
	return &row, nil
}

func (s *fakeServiceAccountRecovery) serviceAccountUIDReservation(context.Context, gocql.UUID) (*serviceAccountIndexRow, error) {
	if s.reservation == nil {
		return nil, datastore.ErrNotFound
	}
	row := *s.reservation
	return &row, nil
}

func (s *fakeServiceAccountRecovery) serviceAccountListingProjection(context.Context, *serviceAccountRow) (*serviceAccountListingRow, error) {
	s.listReads++
	if s.onListRead != nil {
		s.onListRead(s)
	}
	if s.listing == nil {
		return nil, datastore.ErrNotFound
	}
	row := *s.listing
	return &row, nil
}

func (s *fakeServiceAccountRecovery) reserveServiceAccountUID(_ context.Context, row *serviceAccountRow) error {
	s.writes++
	if s.reservation == nil {
		s.reservation = &serviceAccountIndexRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp}
	}
	return nil
}

func (s *fakeServiceAccountRecovery) insertServiceAccountListingProjection(ctx context.Context, row *serviceAccountRow) error {
	_, err := s.insertMissingServiceAccountListingProjection(ctx, row)
	return err
}

func (s *fakeServiceAccountRecovery) insertMissingServiceAccountListingProjection(_ context.Context, row *serviceAccountRow) (bool, error) {
	s.insertCalls++
	if s.beforeInsert != nil {
		s.beforeInsert(s)
	}
	if s.listing != nil {
		if !serviceAccountListingMatches(row, s.listing) {
			return false, datastore.ErrConflict
		}
		return false, nil
	}
	s.writes++
	if s.listing == nil {
		s.listing = &serviceAccountListingRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp, Bucket: namespaceBucket(row.CreationTimestamp)}
	}
	return true, nil
}

func (s *fakeServiceAccountRecovery) completeServiceAccountEnrollmentCAS(_ context.Context, row *serviceAccountRow) error {
	s.casCalls++
	if s.beforeCAS != nil {
		s.beforeCAS(s)
	}
	if s.casErr != nil {
		return s.casErr
	}
	if !sameServiceAccountEnrollmentIdentity(s.authority, row) || s.authority.EnrollmentComplete {
		return datastore.ErrConflict
	}
	s.authority.EnrollmentComplete = true
	return nil
}

func recoveryFixture() *fakeServiceAccountRecovery {
	return &fakeServiceAccountRecovery{authority: &serviceAccountRow{
		UID: gocql.TimeUUID(), Name: "controller", CreationTimestamp: time.Unix(100, 0).UTC(), ResourceVersion: "1",
	}}
}

func TestServiceAccountRecoveryDisabledPreservesRows(t *testing.T) {
	for _, complete := range []bool{false, true} {
		for _, evidence := range []string{"missing", "reservation", "complete"} {
			t.Run(map[bool]string{false: "incomplete", true: "completed"}[complete]+"/"+evidence, func(t *testing.T) {
				store := recoveryFixture()
				row := *store.authority
				row.EnrollmentComplete = complete
				store.authority.EnrollmentComplete = complete
				if evidence != "missing" {
					store.reservation = &serviceAccountIndexRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp}
				}
				if evidence == "complete" {
					store.listing = &serviceAccountListingRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp, Bucket: namespaceBucket(row.CreationTimestamp)}
				}
				err := recoverServiceAccountEnrollment(context.Background(), store, &row)
				if complete && err != nil || !complete && !errors.Is(err, datastore.ErrConflict) {
					t.Fatalf("unexpected recovery result: %v", err)
				}
				if store.reads != 0 || store.listReads != 0 || store.writes != 0 || store.insertCalls != 0 || store.casCalls != 0 ||
					store.authority.EnrollmentComplete != complete {
					t.Fatal("disabled recovery read or changed authority or projections")
				}
				if !complete {
					var backend *scyllaDatastore
					repaired, err := backend.repairServiceAccountEnrollmentProjection(context.Background(), &row)
					if repaired || !errors.Is(err, datastore.ErrConflict) {
						t.Fatalf("unexpected maintenance result: repaired=%t err=%v", repaired, err)
					}
				}
			})
		}
	}
}

func TestRecoverCompletedServiceAccountMissingProjection(t *testing.T) {
	store := recoveryFixture()
	store.authority.EnrollmentComplete = true
	row := *store.authority
	store.reservation = &serviceAccountIndexRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp}
	err := recoverServiceAccountEnrollment(context.Background(), store, &row)
	if err != nil || store.writes != 0 || store.casCalls != 0 ||
		store.reads != 0 || store.listing != nil || !store.authority.EnrollmentComplete {
		t.Fatalf("completed enrollment was not preserved without writes: %v", err)
	}
	row.EnrollmentComplete = false
	err = recoverServiceAccountEnrollment(context.Background(), store, &row)
	if !errors.Is(err, datastore.ErrConflict) || store.writes != 0 || store.casCalls != 0 || store.listing != nil {
		t.Fatalf("stale incomplete discovery repaired completed authority: %v", err)
	}
}

func TestRecoverServiceAccountMissingReservationPreservesSameUIDAuthorities(t *testing.T) {
	for _, listingPresent := range []bool{false, true} {
		t.Run(map[bool]string{false: "no listing", true: "listing present"}[listingPresent], func(t *testing.T) {
			store := recoveryFixture()
			completed := *store.authority
			completed.EnrollmentComplete = true
			incomplete := completed
			incomplete.Name = "other"
			incomplete.EnrollmentComplete = false
			if listingPresent {
				store.listing = &serviceAccountListingRow{UID: completed.UID, Name: completed.Name, CreationTimestamp: completed.CreationTimestamp, Bucket: namespaceBucket(completed.CreationTimestamp)}
			}
			for _, row := range []*serviceAccountRow{&completed, &incomplete} {
				store.authority = row
				err := recoverServiceAccountEnrollment(context.Background(), store, row)
				if row.EnrollmentComplete && err != nil || !row.EnrollmentComplete && !errors.Is(err, datastore.ErrConflict) {
					t.Fatalf("unexpected result for %s: %v", row.Name, err)
				}
			}
			if store.writes != 0 || store.casCalls != 0 || store.reservation != nil ||
				!completed.EnrollmentComplete || incomplete.EnrollmentComplete {
				t.Fatal("missing reservation changed authority or projections")
			}
			if listingPresent && (store.listing == nil || store.listing.Name != completed.Name) {
				t.Fatal("existing listing was changed")
			}
		})
	}
}

func TestRecoverServiceAccountPreservesConflicts(t *testing.T) {
	for _, conflict := range []string{"uid", "listing", "absent", "replacement"} {
		t.Run(conflict, func(t *testing.T) {
			store := recoveryFixture()
			row := *store.authority
			switch conflict {
			case "uid":
				store.reservation = &serviceAccountIndexRow{UID: row.UID, Name: "other", CreationTimestamp: row.CreationTimestamp}
			case "listing":
				store.listing = &serviceAccountListingRow{UID: row.UID, Name: "other", CreationTimestamp: row.CreationTimestamp, Bucket: namespaceBucket(row.CreationTimestamp)}
			case "absent":
				store.authority = nil
			case "replacement":
				store.authority.UID = gocql.TimeUUID()
			}
			err := recoverServiceAccountEnrollment(context.Background(), store, &row)
			if !errors.Is(err, datastore.ErrConflict) && !errors.Is(err, datastore.ErrNotFound) {
				t.Fatalf("expected conflict or missing authority, got %v", err)
			}
			if store.writes != 0 || store.casCalls != 0 {
				t.Fatal("conflict caused a write")
			}
			if store.reservation != nil && store.reservation.Name != "other" || store.listing != nil && store.listing.Name != "other" {
				t.Fatal("conflicting projection was changed")
			}
		})
	}
}

func TestServiceAccountDeleteRejectsIncompleteAuthority(t *testing.T) {
	store := recoveryFixture()
	row := *store.authority
	_ = store.reserveServiceAccountUID(context.Background(), &row)
	deletionRow, err := serviceAccountDeletionAuthority(context.Background(), store, row.UID.String())
	if deletionRow != nil || !errors.Is(err, datastore.ErrNotFound) {
		t.Fatalf("UID deletion exposed incomplete authority: row=%v err=%v", deletionRow, err)
	}
	var backend *scyllaDatastore
	if err := backend.deleteServiceAccountAuthoritative(context.Background(), store.authority, row.ResourceVersion); !errors.Is(err, datastore.ErrConflict) {
		t.Fatalf("authority delete did not reject incomplete enrollment: %v", err)
	}
}

func TestServiceAccountRecoveryIdentityIncludesGeneration(t *testing.T) {
	left := &serviceAccountRow{
		UID: gocql.TimeUUID(), Name: "controller", CreationTimestamp: time.Unix(100, 0).UTC(),
		Generation: 3, ResourceVersion: "7",
	}
	right := *left
	if !sameServiceAccountRecoveryIdentity(left, &right) {
		t.Fatal("same resource identity did not match")
	}
	right.Generation++
	if sameServiceAccountRecoveryIdentity(left, &right) {
		t.Fatal("recovery accepted a different resource generation")
	}
}

func completedListingFixture() (*fakeServiceAccountRecovery, serviceAccountRow) {
	store := recoveryFixture()
	store.authority.EnrollmentComplete = true
	row := *store.authority
	store.reservation = &serviceAccountIndexRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp}
	return store, row
}

func TestRestoreCompletedServiceAccountListingInsertsOnlyMissingRow(t *testing.T) {
	store, row := completedListingFixture()
	repaired, err := restoreCompletedServiceAccountListing(t.Context(), store, &row)
	if err != nil || !repaired || store.writes != 1 || store.casCalls != 0 || !serviceAccountListingMatches(&row, store.listing) {
		t.Fatalf("missing listing not restored: repaired=%t err=%v listing=%+v", repaired, err, store.listing)
	}
	// A retry or restart after an applied insert observes the row and writes nothing.
	repaired, err = restoreCompletedServiceAccountListing(t.Context(), store, &row)
	if err != nil || repaired || store.writes != 1 || store.insertCalls != 1 {
		t.Fatalf("restore was not idempotent: repaired=%t err=%v", repaired, err)
	}
	visible, err := resolveServiceAccountListing(t.Context(), store, store.listing)
	if err != nil || visible.UID != row.UID {
		t.Fatalf("restored listing is not visible for live authority: %v", err)
	}
}

func TestRestoreCompletedServiceAccountListingReportsConcurrentInsertAsNotApplied(t *testing.T) {
	store, row := completedListingFixture()
	store.beforeInsert = func(s *fakeServiceAccountRecovery) {
		s.listing = &serviceAccountListingRow{
			UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp,
			Bucket: namespaceBucket(row.CreationTimestamp),
		}
	}
	repaired, err := restoreCompletedServiceAccountListing(t.Context(), store, &row)
	if err != nil || repaired || store.writes != 0 || store.insertCalls != 1 {
		t.Fatalf("concurrent insert reported as applied: repaired=%t err=%v writes=%d", repaired, err, store.writes)
	}
}

func TestRestoreCompletedServiceAccountListingUsesCurrentExactTuple(t *testing.T) {
	store, stale := completedListingFixture()
	store.authority.ResourceVersion = "2"
	store.authority.Generation++
	repaired, err := restoreCompletedServiceAccountListing(t.Context(), store, &stale)
	if err != nil || !repaired || !serviceAccountListingMatches(store.authority, store.listing) {
		t.Fatalf("exact name/UID/timestamp tuple was rejected after revision change: repaired=%t err=%v", repaired, err)
	}
}

func TestRestoreCompletedServiceAccountListingRevalidatesAuthority(t *testing.T) {
	for _, change := range []string{"missing", "incomplete", "deleting", "replacement", "timestamp", "revision"} {
		t.Run(change, func(t *testing.T) {
			store, row := completedListingFixture()
			store.onRead = func(s *fakeServiceAccountRecovery) {
				if s.reads != 1 {
					return
				}
				switch change {
				case "missing":
					s.authority = nil
				case "incomplete":
					s.authority.EnrollmentComplete = false
				case "deleting":
					deleted := row.CreationTimestamp.Add(time.Second)
					s.authority.DeletionTimestamp = &deleted
				case "replacement":
					s.authority.UID = gocql.TimeUUID()
				case "timestamp":
					s.authority.CreationTimestamp = s.authority.CreationTimestamp.Add(time.Second)
				case "revision":
					s.authority.ResourceVersion = ""
				}
			}
			repaired, err := restoreCompletedServiceAccountListing(t.Context(), store, &row)
			if repaired || store.insertCalls != 0 {
				t.Fatalf("stale authority was used for restore: repaired=%t err=%v", repaired, err)
			}
			if change == "missing" {
				if !errors.Is(err, datastore.ErrNotFound) {
					t.Fatalf("missing authority result = %v, want not found", err)
				}
			} else if !errors.Is(err, datastore.ErrConflict) {
				t.Fatalf("changed authority result = %v, want conflict", err)
			}
		})
	}
}

func TestRestoreCompletedServiceAccountListingPreservesConflicts(t *testing.T) {
	for _, conflict := range []string{"reservation missing", "reservation other", "reservation timestamp", "reservation uid", "listing other", "deleting"} {
		t.Run(conflict, func(t *testing.T) {
			store, row := completedListingFixture()
			switch conflict {
			case "reservation missing":
				store.reservation = nil
			case "reservation other":
				store.reservation.Name = "other"
			case "reservation timestamp":
				store.reservation.CreationTimestamp = row.CreationTimestamp.Add(time.Second)
			case "reservation uid":
				store.reservation.UID = gocql.TimeUUID()
			case "listing other":
				store.listing = &serviceAccountListingRow{UID: row.UID, Name: "other", CreationTimestamp: row.CreationTimestamp, Bucket: namespaceBucket(row.CreationTimestamp)}
			case "deleting":
				deleted := time.Unix(200, 0).UTC()
				row.DeletionTimestamp = &deleted
			}
			repaired, err := restoreCompletedServiceAccountListing(t.Context(), store, &row)
			if repaired || store.writes != 0 || store.insertCalls != 0 || store.casCalls != 0 {
				t.Fatalf("conflict caused a write: repaired=%t err=%v", repaired, err)
			}
			if conflict != "deleting" && !errors.Is(err, datastore.ErrConflict) {
				t.Fatalf("expected conflict, got %v", err)
			}
			if conflict == "listing other" && store.listing.Name != "other" {
				t.Fatal("conflicting listing was changed")
			}
		})
	}
}

func TestRestoreCompletedServiceAccountListingDelayedInsertAfterDeletionStaysHidden(t *testing.T) {
	for _, race := range []string{"deleted", "deleted before reservation release", "recreated"} {
		t.Run(race, func(t *testing.T) {
			store, row := completedListingFixture()
			replacement := row
			replacement.UID = gocql.TimeUUID()
			store.beforeInsert = func(s *fakeServiceAccountRecovery) {
				// Deletion completes between the authority read and the insert.
				switch race {
				case "deleted":
					s.authority, s.reservation = nil, nil
				case "deleted before reservation release":
					s.authority = nil
				case "recreated":
					s.authority = &replacement
					s.reservation = &serviceAccountIndexRow{UID: replacement.UID, Name: replacement.Name, CreationTimestamp: replacement.CreationTimestamp}
				}
			}
			if _, err := restoreCompletedServiceAccountListing(t.Context(), store, &row); err != nil {
				t.Fatalf("restore: %v", err)
			}
			if store.listing == nil || store.listing.UID != row.UID {
				t.Fatal("expected the delayed insert to land")
			}
			if visible, err := resolveServiceAccountListing(t.Context(), store, store.listing); !errors.Is(err, datastore.ErrNotFound) {
				t.Fatalf("delayed listing for deleted account became visible: %+v err=%v", visible, err)
			}
			if race == "recreated" && store.authority.UID != replacement.UID {
				t.Fatal("restore changed replacement authority")
			}
		})
	}
}

func TestRestoreServiceAccountListingAcceptsExactTupleReuse(t *testing.T) {
	store, discovered := completedListingFixture()
	current := discovered
	current.ResourceVersion = "2"
	current.Generation++
	store.beforeInsert = func(s *fakeServiceAccountRecovery) {
		s.authority, s.reservation = nil, nil
		s.authority = &current
		s.reservation = &serviceAccountIndexRow{
			UID: current.UID, Name: current.Name, CreationTimestamp: current.CreationTimestamp,
		}
	}

	repaired, err := restoreCompletedServiceAccountListing(t.Context(), store, &discovered)
	if err != nil || !repaired || !serviceAccountListingMatches(&current, store.listing) {
		t.Fatalf("delayed insert did not produce the current authority's required listing: repaired=%t err=%v", repaired, err)
	}
	visible, err := resolveServiceAccountListing(t.Context(), store, store.listing)
	if err != nil || visible == nil || visible.ResourceVersion != current.ResourceVersion ||
		visible.Generation != current.Generation || !serviceAccountListingMatches(visible, store.listing) {
		t.Fatalf("exact tuple reuse did not resolve to current authority: visible=%+v err=%v", visible, err)
	}
}

func TestResolveServiceAccountListingHidesIncompleteAndMismatchedRows(t *testing.T) {
	for _, mismatch := range []string{"incomplete", "name", "timestamp"} {
		t.Run(mismatch, func(t *testing.T) {
			store, row := completedListingFixture()
			listing := &serviceAccountListingRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp, Bucket: namespaceBucket(row.CreationTimestamp)}
			switch mismatch {
			case "incomplete":
				store.authority.EnrollmentComplete = false
			case "name":
				listing.Name = "other"
			case "timestamp":
				listing.CreationTimestamp = listing.CreationTimestamp.Add(time.Millisecond)
			}
			if visible, err := resolveServiceAccountListing(t.Context(), store, listing); !errors.Is(err, datastore.ErrNotFound) {
				t.Fatalf("unvalidated listing became visible: %+v err=%v", visible, err)
			}
		})
	}
}

func TestServiceAccountMaintenanceOnlyRestoresMissingCompletedListing(t *testing.T) {
	incomplete := recoveryFixture()
	row := *incomplete.authority
	incomplete.reservation = &serviceAccountIndexRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp}
	repaired, err := maintainServiceAccountProjection(t.Context(), incomplete, &row)
	if repaired || !errors.Is(err, datastore.ErrConflict) || incomplete.insertCalls != 0 || incomplete.casCalls != 0 ||
		incomplete.authority.EnrollmentComplete || incomplete.listing != nil {
		t.Fatalf("maintenance completed or projected an incomplete enrollment: repaired=%t err=%v", repaired, err)
	}

	stale, completed := completedListingFixture()
	stale.listing = &serviceAccountListingRow{UID: completed.UID, Name: "stale", CreationTimestamp: completed.CreationTimestamp, Bucket: namespaceBucket(completed.CreationTimestamp)}
	repaired, err = maintainServiceAccountProjection(t.Context(), stale, &completed)
	if repaired || !errors.Is(err, datastore.ErrConflict) || stale.insertCalls != 0 || stale.listing.Name != "stale" {
		t.Fatalf("maintenance replaced a stale listing: repaired=%t err=%v", repaired, err)
	}

	missing, completed := completedListingFixture()
	repaired, err = maintainServiceAccountProjection(t.Context(), missing, &completed)
	if !repaired || err != nil || missing.casCalls != 0 || !serviceAccountListingMatches(&completed, missing.listing) {
		t.Fatalf("maintenance did not restore missing completed listing: repaired=%t err=%v", repaired, err)
	}
}
