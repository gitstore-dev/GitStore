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

type interleavedServiceAccountCreation struct {
	authority   *serviceAccountRow
	reservation *serviceAccountIndexRow
	oldToken    gocql.UUID
	deleted     bool
	completed   bool
}

func (s *interleavedServiceAccountCreation) insertServiceAccountAuthority(_ context.Context, row *serviceAccountRow) (bool, error) {
	copy := *row
	s.authority = &copy
	return true, nil
}

func (s *interleavedServiceAccountCreation) reserveServiceAccountUID(_ context.Context, row *serviceAccountRow) (bool, error) {
	// Inject the other startup's reservation after authority insertion and
	// immediately before the creator attempts its own reservation.
	token := row.EnrollmentToken
	if s.oldToken != (gocql.UUID{}) {
		token = s.oldToken
	}
	s.reservation = &serviceAccountIndexRow{UID: row.UID, Name: row.Name, CreationTimestamp: row.CreationTimestamp, EnrollmentToken: token}
	return false, nil
}

func (s *interleavedServiceAccountCreation) serviceAccountUIDReservation(context.Context, gocql.UUID) (*serviceAccountIndexRow, error) {
	return s.reservation, nil
}

func (s *interleavedServiceAccountCreation) deleteIncompleteServiceAccountAuthoritative(context.Context, *serviceAccountRow) error {
	s.deleted = true
	s.authority = nil
	return nil
}

func (s *interleavedServiceAccountCreation) insertServiceAccountListingProjection(context.Context, *serviceAccountRow) error {
	return nil
}

func (s *interleavedServiceAccountCreation) completeServiceAccountEnrollment(context.Context, *serviceAccountRow) error {
	s.completed = true
	return nil
}

func TestServiceAccountCreationReservationInterleaving(t *testing.T) {
	for _, test := range []struct {
		name        string
		oldToken    gocql.UUID
		wantRetired bool
	}{
		{name: "concurrent resume wins reservation"},
		{name: "retired reservation with same name and timestamp", oldToken: gocql.TimeUUID(), wantRetired: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &interleavedServiceAccountCreation{oldToken: test.oldToken}
			row := &serviceAccountRow{UID: gocql.TimeUUID(), Name: "controller", CreationTimestamp: time.Now(), EnrollmentToken: gocql.TimeUUID()}
			err := createServiceAccountEnrollment(t.Context(), store, row)
			if test.wantRetired {
				if !errors.Is(err, datastore.ErrAlreadyExists) || !store.deleted || store.completed {
					t.Fatalf("retired claim not fenced: err=%v deleted=%t completed=%t", err, store.deleted, store.completed)
				}
			} else if err != nil || store.deleted || !store.completed || store.authority == nil {
				t.Fatalf("concurrent enrollment not preserved: err=%v deleted=%t completed=%t", err, store.deleted, store.completed)
			}
		})
	}
}

func TestServiceAccountEnrollmentEvidenceRequiresExactProjections(t *testing.T) {
	uid, err := gocql.ParseUUID("11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}

	created := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	authority := &serviceAccountRow{
		UID: uid, Name: "controller", CreationTimestamp: created, ResourceVersion: "7",
	}
	reservation := &serviceAccountIndexRow{
		UID: uid, Name: authority.Name, CreationTimestamp: created,
	}
	listing := &serviceAccountListingRow{
		UID: uid, Name: authority.Name, CreationTimestamp: created, Bucket: namespaceBucket(created),
	}

	for _, test := range []struct {
		name        string
		reservation *serviceAccountIndexRow
		listing     *serviceAccountListingRow
		mutate      func(*serviceAccountRow)
		want        bool
	}{
		{name: "exact evidence", reservation: reservation, listing: listing, want: true},
		{name: "missing reservation", listing: listing},
		{name: "reservation uid conflict", reservation: &serviceAccountIndexRow{Name: authority.Name, CreationTimestamp: created}, listing: listing},
		{name: "reservation name conflict", reservation: &serviceAccountIndexRow{UID: uid, Name: "other", CreationTimestamp: created}, listing: listing},
		{name: "reservation timestamp conflict", reservation: &serviceAccountIndexRow{UID: uid, Name: authority.Name, CreationTimestamp: created.Add(time.Second)}, listing: listing},
		{name: "missing listing", reservation: reservation},
		{name: "listing name conflict", reservation: reservation, listing: &serviceAccountListingRow{UID: uid, Name: "other", CreationTimestamp: created, Bucket: namespaceBucket(created)}},
		{name: "listing timestamp conflict", reservation: reservation, listing: &serviceAccountListingRow{UID: uid, Name: authority.Name, CreationTimestamp: created.Add(time.Second), Bucket: namespaceBucket(created)}},
		{name: "listing bucket conflict", reservation: reservation, listing: &serviceAccountListingRow{UID: uid, Name: authority.Name, CreationTimestamp: created, Bucket: "wrong-bucket"}},
		{name: "missing authority revision", reservation: reservation, listing: listing, mutate: func(row *serviceAccountRow) { row.ResourceVersion = "" }},
		{name: "retiring authority", reservation: reservation, listing: listing, mutate: func(row *serviceAccountRow) {
			retired := created
			row.DeletionTimestamp = &retired
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := *authority
			if test.mutate != nil {
				test.mutate(&current)
			}
			if got := serviceAccountEnrollmentEvidenceMatches(&current, test.reservation, test.listing); got != test.want {
				t.Fatalf("serviceAccountEnrollmentEvidenceMatches() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestFinishServiceAccountEnrollmentCASReread(t *testing.T) {
	casErr := errors.New("CAS failed or acknowledgement lost")
	for _, test := range []struct {
		name         string
		change       func(*fakeServiceAccountRecovery)
		wantSuccess  bool
		wantConflict bool
		wantNotFound bool
	}{
		{name: "completed at new revision", wantSuccess: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.authority.ResourceVersion = "2"
		}},
		{name: "lost completion acknowledgement", wantSuccess: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
		}},
		{name: "still incomplete", change: func(*fakeServiceAccountRecovery) {}},
		{name: "incomplete at changed revision", wantConflict: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.ResourceVersion = "2"
		}},
		{name: "replacement", wantConflict: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.authority.UID = gocql.TimeUUID()
		}},
		{name: "different generation", wantConflict: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.authority.Generation++
		}},
		{name: "different creation timestamp", wantConflict: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.authority.CreationTimestamp = s.authority.CreationTimestamp.Add(time.Millisecond)
		}},
		{name: "missing reservation", wantNotFound: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.reservation = nil
		}},
		{name: "conflicting reservation", wantConflict: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.reservation.Name = "other"
		}},
		{name: "missing listing", wantNotFound: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.listing = nil
		}},
		{name: "conflicting listing", wantConflict: true, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
			s.listing.Bucket = "other"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := recoveryFixture()
			row := *store.authority
			_ = store.reserveServiceAccountUID(context.Background(), &row)
			_ = store.insertServiceAccountListingProjection(context.Background(), &row)
			store.casErr = casErr
			store.beforeCAS = test.change
			err := finishServiceAccountEnrollment(context.Background(), store, &row)
			if test.wantSuccess {
				if err != nil || row.ResourceVersion != store.authority.ResourceVersion {
					t.Fatalf("completed enrollment not accepted at current revision: %v", err)
				}
			} else if !errors.Is(err, casErr) ||
				errors.Is(err, datastore.ErrConflict) != test.wantConflict ||
				errors.Is(err, datastore.ErrNotFound) != test.wantNotFound {
				t.Fatalf("unexpected unverified completion error: %v", err)
			}
			if store.casCalls != 1 {
				t.Fatalf("expected completion CAS attempt, got %d", store.casCalls)
			}
		})
	}
}

type enrollmentReadFaultStore struct {
	*fakeServiceAccountRecovery
	failAt int
	err    error
}

func (s *enrollmentReadFaultStore) serviceAccountAuthority(ctx context.Context, name string) (*serviceAccountRow, error) {
	if s.reads+1 == s.failAt {
		s.reads++
		return nil, s.err
	}
	return s.fakeServiceAccountRecovery.serviceAccountAuthority(ctx, name)
}

func TestServiceAccountEnrollmentCompletionErrors(t *testing.T) {
	timeout := errors.New("CAS timeout")
	readErr := errors.New("authority read failed")
	for _, test := range []struct {
		name         string
		casErr       error
		failAt       int
		change       func(*fakeServiceAccountRecovery)
		wantCAS      bool
		wantRead     bool
		wantConflict bool
		wantSuccess  bool
		wantCASCalls int
	}{
		{name: "timeout and verification read failure", casErr: timeout, failAt: 3, wantCAS: true, wantRead: true, wantCASCalls: 1},
		{name: "timeout with incomplete authority", casErr: timeout, wantCAS: true, wantCASCalls: 1},
		{name: "timeout with verified completion", casErr: timeout, change: func(s *fakeServiceAccountRecovery) {
			s.authority.EnrollmentComplete = true
		}, wantSuccess: true, wantCASCalls: 1},
		{name: "definite CAS conflict", casErr: datastore.ErrConflict, wantConflict: true, wantCASCalls: 1},
		{name: "conflict and verification failure", casErr: datastore.ErrConflict, failAt: 3, wantConflict: true, wantRead: true, wantCASCalls: 1},
		{name: "successful CAS and verification", wantSuccess: true, wantCASCalls: 1},
		{name: "successful CAS but verification fails", failAt: 3, wantRead: true, wantCASCalls: 1},
		{name: "successful CAS but final verification fails", failAt: 4, wantRead: true, wantCASCalls: 1},
		{name: "successful CAS but conflicting evidence", change: func(s *fakeServiceAccountRecovery) {
			s.reservation.Name = "other"
		}, wantConflict: true, wantCASCalls: 1},
		{name: "changed authority and failed verification", failAt: 3, wantConflict: true, wantRead: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := recoveryFixture()
			row := *fake.authority
			_ = fake.reserveServiceAccountUID(context.Background(), &row)
			_ = fake.insertServiceAccountListingProjection(context.Background(), &row)
			fake.casErr = test.casErr
			fake.beforeCAS = test.change
			if test.name == "changed authority and failed verification" {
				fake.onRead = func(s *fakeServiceAccountRecovery) {
					if s.reads == 2 {
						s.authority.ResourceVersion = "2"
					}
				}
			}
			store := &enrollmentReadFaultStore{fakeServiceAccountRecovery: fake, failAt: test.failAt, err: readErr}
			err := finishServiceAccountEnrollment(context.Background(), store, &row)
			if (err == nil) != test.wantSuccess || errors.Is(err, timeout) != test.wantCAS ||
				errors.Is(err, readErr) != test.wantRead || errors.Is(err, datastore.ErrConflict) != test.wantConflict {
				t.Fatalf("unexpected error: %v", err)
			}
			if fake.casCalls != test.wantCASCalls {
				t.Fatalf("CAS calls = %d, want %d", fake.casCalls, test.wantCASCalls)
			}
		})
	}
}

func TestFinishServiceAccountEnrollmentMissingEvidenceDoesNotComplete(t *testing.T) {
	for _, missing := range []string{"reservation", "listing"} {
		t.Run(missing, func(t *testing.T) {
			store := recoveryFixture()
			row := *store.authority
			if missing != "reservation" {
				_ = store.reserveServiceAccountUID(context.Background(), &row)
			}
			if missing != "listing" {
				_ = store.insertServiceAccountListingProjection(context.Background(), &row)
			}
			err := finishServiceAccountEnrollment(context.Background(), store, &row)
			if !errors.Is(err, datastore.ErrNotFound) || store.casCalls != 0 || store.authority.EnrollmentComplete {
				t.Fatalf("missing evidence was not preserved: err=%v CAS=%d", err, store.casCalls)
			}
		})
	}
}

func TestFinishServiceAccountEnrollmentAlreadyCompletedNewRevision(t *testing.T) {
	store := recoveryFixture()
	row := *store.authority
	_ = store.reserveServiceAccountUID(context.Background(), &row)
	_ = store.insertServiceAccountListingProjection(context.Background(), &row)
	store.authority.EnrollmentComplete = true
	store.authority.ResourceVersion = "2"
	if err := finishServiceAccountEnrollment(context.Background(), store, &row); err != nil {
		t.Fatal(err)
	}
	if row.ResourceVersion != "2" || store.casCalls != 0 {
		t.Fatalf("unexpected completion result: revision=%s CAS calls=%d", row.ResourceVersion, store.casCalls)
	}
}

func TestFinishServiceAccountEnrollmentCompletesDuringVerification(t *testing.T) {
	store := recoveryFixture()
	row := *store.authority
	_ = store.reserveServiceAccountUID(context.Background(), &row)
	_ = store.insertServiceAccountListingProjection(context.Background(), &row)
	store.onRead = func(s *fakeServiceAccountRecovery) {
		if s.reads == 2 {
			s.authority.EnrollmentComplete = true
			s.authority.ResourceVersion = "2"
		}
	}
	if err := finishServiceAccountEnrollment(context.Background(), store, &row); err != nil {
		t.Fatal(err)
	}
	if row.ResourceVersion != "2" || store.casCalls != 0 {
		t.Fatalf("concurrent completion not accepted: revision=%s CAS calls=%d", row.ResourceVersion, store.casCalls)
	}
}

func TestSameServiceAccountEnrollmentIdentityRequiresStableVersionAndIdentity(t *testing.T) {
	uid, err := gocql.ParseUUID("22222222-2222-2222-2222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	row := &serviceAccountRow{
		UID: uid, Name: "controller", CreationTimestamp: time.Unix(100, 0).UTC(), ResourceVersion: "3",
	}

	for _, test := range []struct {
		name   string
		other  func() *serviceAccountRow
		wantOK bool
	}{
		{name: "same identity", other: func() *serviceAccountRow { copy := *row; return &copy }, wantOK: true},
		{name: "different uid", other: func() *serviceAccountRow { copy := *row; copy.UID = gocql.TimeUUID(); return &copy }},
		{name: "different name", other: func() *serviceAccountRow { copy := *row; copy.Name = "other"; return &copy }},
		{name: "different creation timestamp", other: func() *serviceAccountRow {
			copy := *row
			copy.CreationTimestamp = copy.CreationTimestamp.Add(time.Second)
			return &copy
		}},
		{name: "different resource version", other: func() *serviceAccountRow { copy := *row; copy.ResourceVersion = "4"; return &copy }},
		{name: "different deletion timestamp", other: func() *serviceAccountRow {
			copy := *row
			retired := time.Unix(101, 0).UTC()
			copy.DeletionTimestamp = &retired
			return &copy
		}},
		{name: "missing authority", other: func() *serviceAccountRow { return nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := sameServiceAccountEnrollmentIdentity(row, test.other()); got != test.wantOK {
				t.Fatalf("sameServiceAccountEnrollmentIdentity() = %t, want %t", got, test.wantOK)
			}
		})
	}
}
