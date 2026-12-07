// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func TestServiceAccountEnrollmentWithCQLTimestampPrecision(t *testing.T) {
	created := time.Date(2026, time.February, 1, 0, 0, 0, 987654321, time.FixedZone("offset", 3600))
	account := &datastore.ServiceAccount{
		UID: "11111111-1111-1111-1111-111111111111", Name: "controller",
		CreationTimestamp: created, ResourceVersion: "1",
	}
	row, err := toServiceAccountRow(account)
	if err != nil {
		t.Fatal(err)
	}
	if account.CreationTimestamp != created || account.UID != "11111111-1111-1111-1111-111111111111" {
		t.Fatal("conversion changed the incoming identity")
	}
	want := time.UnixMilli(created.UnixMilli()).UTC()
	if row.CreationTimestamp != want {
		t.Fatalf("creation timestamp = %v, want UTC millisecond %v", row.CreationTimestamp, want)
	}

	// Simulate CQL timestamp serialization, which stores milliseconds.
	stored := *row
	stored.CreationTimestamp = time.UnixMilli(row.CreationTimestamp.UnixMilli()).UTC()
	store := &fakeServiceAccountRecovery{authority: &stored}
	if err := store.reserveServiceAccountUID(context.Background(), &stored); err != nil {
		t.Fatal(err)
	}
	if err := store.insertServiceAccountListingProjection(context.Background(), &stored); err != nil {
		t.Fatal(err)
	}
	if err := finishServiceAccountEnrollment(context.Background(), store, row); err != nil {
		t.Fatalf("enrollment after CQL timestamp round trip: %v", err)
	}
	if !store.authority.EnrollmentComplete {
		t.Fatal("enrollment was not completed")
	}
}

func TestServiceAccountListingRejectsWrongBucket(t *testing.T) {
	created := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	uid, err := gocql.ParseUUID("11111111-1111-1111-1111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	authority := &serviceAccountRow{UID: uid, Name: "controller", CreationTimestamp: created}
	listing := &serviceAccountListingRow{UID: uid, Name: authority.Name, CreationTimestamp: created, Bucket: "2026-02"}
	if listing.UID != authority.UID || listing.Name != authority.Name || !listing.CreationTimestamp.Equal(authority.CreationTimestamp) {
		t.Fatal("fixture must otherwise match authority")
	}
	err = validateServiceAccountListingBucket("2026-02", listing)
	if err == nil || !strings.Contains(err.Error(), "2026-02") || !strings.Contains(err.Error(), uid.String()) {
		t.Fatalf("wrong bucket should be reported with evidence, got %v", err)
	}
	if listing.Bucket != "2026-02" {
		t.Fatal("listing evidence was changed")
	}
	listing.Bucket = namespaceBucket(created)
	if err := validateServiceAccountListingBucket(listing.Bucket, listing); err != nil {
		t.Fatalf("correct bucket rejected: %v", err)
	}
	if err := validateServiceAccountListingBucket("2026-02", listing); err == nil {
		t.Fatal("row returned from a different partition must fail closed")
	}
}
