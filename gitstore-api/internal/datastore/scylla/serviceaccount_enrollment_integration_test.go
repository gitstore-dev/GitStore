// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestServiceAccountSubjectLookupDoesNotResumeIncompleteEnrollment(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	raw := newRawSessionForKeyspace(t, scyllaKeyspace)

	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "resume-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateServiceAccount(ctx, account))
	accountUID, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)

	applied, err := raw.Query(
		"UPDATE service_accounts_by_cluster_name SET enrollment_complete=false WHERE name=? IF uid=? AND resource_version=?",
		account.Name, accountUID, account.ResourceVersion,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = raw.Query(
		"DELETE FROM service_accounts_by_cluster_uid WHERE uid=? IF name=? AND creation_timestamp=?",
		accountUID, account.Name, account.CreationTimestamp,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, raw.Query(
		"DELETE FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		account.CreationTimestamp.UTC().Format("2006-01"), account.CreationTimestamp, accountUID,
	).Exec())

	_, err = store.GetServiceAccountBySubject(ctx, account.Name)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	var complete bool
	require.NoError(t, raw.Query(
		"SELECT enrollment_complete FROM service_accounts_by_cluster_name WHERE name=?",
		account.Name,
	).Scan(&complete))
	require.False(t, complete)
	var listingName string
	require.ErrorIs(t, raw.Query(
		"SELECT name FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		account.CreationTimestamp.UTC().Format("2006-01"), account.CreationTimestamp, accountUID,
	).Scan(&listingName), gocql.ErrNotFound)
	var reservationName string
	require.ErrorIs(t, raw.Query(
		"SELECT name FROM service_accounts_by_cluster_uid WHERE uid=?",
		accountUID,
	).Scan(&reservationName), gocql.ErrNotFound)
}

func TestServiceAccountSubjectLookupDoesNotAuthenticateWithConflictingUIDReservation(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	raw := newRawSessionForKeyspace(t, scyllaKeyspace)

	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "conflict-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateServiceAccount(ctx, account))
	accountUID, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	applied, err := raw.Query(
		"UPDATE service_accounts_by_cluster_name SET enrollment_complete=false WHERE name=? IF uid=? AND resource_version=?",
		account.Name, accountUID, account.ResourceVersion,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = raw.Query(
		"DELETE FROM service_accounts_by_cluster_uid WHERE uid=? IF name=? AND creation_timestamp=?",
		accountUID, account.Name, account.CreationTimestamp,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, raw.Query(
		"DELETE FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		account.CreationTimestamp.UTC().Format("2006-01"), account.CreationTimestamp, accountUID,
	).Exec())
	applied, err = raw.Query(
		"INSERT INTO service_accounts_by_cluster_uid (uid,name,creation_timestamp) VALUES (?,?,?) IF NOT EXISTS",
		accountUID, "another-owner", account.CreationTimestamp,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)

	_, err = store.GetServiceAccountBySubject(ctx, account.Name)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	var complete bool
	require.NoError(t, raw.Query(
		"SELECT enrollment_complete FROM service_accounts_by_cluster_name WHERE name=?",
		account.Name,
	).Scan(&complete))
	require.False(t, complete, "a conflicting reservation must not make enrollment ready")
	var reservedName string
	require.NoError(t, raw.Query(
		"SELECT name FROM service_accounts_by_cluster_uid WHERE uid=?",
		accountUID,
	).Scan(&reservedName))
	require.Equal(t, "another-owner", reservedName)
}

func TestCreateServiceAccountAcceptsMatchingExistingUIDReservation(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	raw := newRawSessionForKeyspace(t, scyllaKeyspace)
	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "reserved-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	accountUID, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	applied, err := raw.Query(
		"INSERT INTO service_accounts_by_cluster_uid (uid,name,creation_timestamp) VALUES (?,?,?) IF NOT EXISTS",
		accountUID, account.Name, account.CreationTimestamp,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)

	require.NoError(t, store.CreateServiceAccount(ctx, account))
	got, err := store.GetServiceAccountByUID(ctx, account.UID)
	require.NoError(t, err)
	require.Equal(t, account.Name, got.Name)
}

func TestCreateServiceAccountDoesNotOverwriteConflictingListing(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	raw := newRawSessionForKeyspace(t, scyllaKeyspace)
	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "listing-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	accountUID, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	bucket := account.CreationTimestamp.UTC().Format("2006-01")
	applied, err := raw.Query(
		"INSERT INTO service_accounts_by_cluster_bucket (bucket,creation_timestamp,uid,name) VALUES (?,?,?,?) IF NOT EXISTS",
		bucket, account.CreationTimestamp, accountUID, "other-owner",
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)

	require.ErrorIs(t, store.CreateServiceAccount(ctx, account), datastore.ErrConflict)
	var listingName string
	require.NoError(t, raw.Query(
		"SELECT name FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		bucket, account.CreationTimestamp, accountUID,
	).Scan(&listingName))
	require.Equal(t, "other-owner", listingName)
	var complete bool
	require.NoError(t, raw.Query(
		"SELECT enrollment_complete FROM service_accounts_by_cluster_name WHERE name=?",
		account.Name,
	).Scan(&complete))
	require.False(t, complete)
	_, err = store.GetServiceAccountBySubject(ctx, account.Name)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestDeleteServiceAccountPreservesConflictingListing(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	raw := newRawSessionForKeyspace(t, scyllaKeyspace)
	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "delete-conflict-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateServiceAccount(ctx, account))
	accountUID, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	bucket := account.CreationTimestamp.UTC().Format("2006-01")
	require.NoError(t, raw.Query(
		"UPDATE service_accounts_by_cluster_bucket SET name=? WHERE bucket=? AND creation_timestamp=? AND uid=?",
		"another-owner", bucket, account.CreationTimestamp, accountUID,
	).Exec())

	require.NoError(t, store.DeleteServiceAccount(ctx, account.UID))
	var listingName string
	require.NoError(t, raw.Query(
		"SELECT name FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		bucket, account.CreationTimestamp, accountUID,
	).Scan(&listingName))
	require.Equal(t, "another-owner", listingName)
	_, err = store.GetServiceAccountByUID(ctx, account.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}
