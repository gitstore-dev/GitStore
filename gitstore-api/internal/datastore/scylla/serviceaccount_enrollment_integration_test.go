// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestServiceAccountEnrollmentTokenMigrationPreservesLiveIdentity(t *testing.T) {
	ctx := t.Context()
	keyspace := "gitstore_scylla_test_sa_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	provisionKeyspace(scyllaAddr, keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, keyspace) })
	raw := newRawSessionForKeyspace(t, keyspace)
	require.NoError(t, scylla.RunMigrationsWithFS(ctx, raw, keyspace, uuid.NewString(), zap.NewNop(), migrationSetThrough(t, "013_collection_membership.cql")))
	uid := gocql.TimeUUID()
	created := time.Now().UTC().Truncate(time.Millisecond)
	name := "existing-controller"
	require.NoError(t, raw.Query(`INSERT INTO service_accounts_by_cluster_name
		(name,uid,creation_timestamp,enrollment_complete,generation,resource_version,public_keys)
		VALUES (?,?,?,?,?,?,?)`, name, uid, created, true, int64(1), "1", "[]").Exec())
	require.NoError(t, raw.Query("INSERT INTO service_accounts_by_cluster_uid (uid,name,creation_timestamp) VALUES (?,?,?)", uid, name, created).Exec())
	require.NoError(t, scylla.RunMigrations(ctx, raw, keyspace, uuid.NewString(), zap.NewNop()))
	cfg := testScyllaConfigForKeyspace(keyspace)
	cfg.AutoMigrate = false
	store, err := scylla.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	account, err := store.GetServiceAccountByUID(ctx, uid.String())
	require.NoError(t, err)
	require.Equal(t, name, account.Name)
}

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

func TestCreateServiceAccountRejectsMatchingExistingUIDReservation(t *testing.T) {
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

	require.ErrorIs(t, store.CreateServiceAccount(ctx, account), datastore.ErrAlreadyExists)
	_, err = store.GetServiceAccountByUID(ctx, account.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestDeletedServiceAccountUIDCannotBeReused(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "retired-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateServiceAccount(ctx, account))
	require.NoError(t, store.DeleteServiceAccount(ctx, account.UID))
	require.ErrorIs(t, store.CreateServiceAccount(ctx, account), datastore.ErrAlreadyExists)
	replacement := *account
	replacement.Name += "-other"
	peer := newTestStore(t)
	require.ErrorIs(t, peer.CreateServiceAccount(ctx, &replacement), datastore.ErrAlreadyExists, "retirement survives datastore reconnection")
	_, err := store.GetServiceAccountByUID(ctx, account.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	replacement.UID = uuid.NewString()
	replacement.Name = account.Name
	require.NoError(t, store.CreateServiceAccount(ctx, &replacement))
}

func TestLocalServiceAccountProvisionAndResume(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	manager := store.(datastore.LocalServiceAccountManager)
	raw := newRawSessionForKeyspace(t, scyllaKeyspace)
	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "local-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1",
		CreationActor:     datastore.LocalServiceAccountActor,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		PublicKeys:        []datastore.ServiceAccountPublicKey{{KeyID: "one", Algorithm: "Ed25519", PublicKey: []byte("public")}},
	}
	conflict := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "conflict-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
	}
	require.NoError(t, store.CreateServiceAccount(ctx, conflict))
	second := *account
	second.UID, second.Name = conflict.UID, conflict.Name
	require.ErrorIs(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account, &second}), datastore.ErrConflict)
	_, err := store.GetServiceAccountByUID(ctx, account.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.NoError(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account}))
	require.NoError(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account}))
	changed := *account
	changed.PublicKeys = []datastore.ServiceAccountPublicKey{{KeyID: "one", Algorithm: "Ed25519", PublicKey: []byte("different")}}
	require.ErrorIs(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{&changed}), datastore.ErrConflict)
	_, err = store.UpdateServiceAccountKeys(ctx, account.UID, nil, nil, account.ResourceVersion)
	require.ErrorIs(t, err, datastore.ErrConflict)

	uid, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	applied, err := raw.Query(
		"UPDATE service_accounts_by_cluster_name SET enrollment_complete=false WHERE name=? IF uid=? AND resource_version=?",
		account.Name, uid, account.ResourceVersion,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, raw.Query(
		"DELETE FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		account.CreationTimestamp.UTC().Format("2006-01"), account.CreationTimestamp, uid,
	).Exec())
	require.NoError(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account}), "interrupted enrollment resumes")
	_, err = store.GetServiceAccountByUID(ctx, account.UID)
	require.NoError(t, err)
	applied, err = raw.Query(
		"UPDATE service_accounts_by_cluster_name SET enrollment_complete=false WHERE name=? IF uid=? AND resource_version=?",
		account.Name, uid, account.ResourceVersion,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	applied, err = raw.Query(
		"DELETE FROM service_accounts_by_cluster_uid WHERE uid=? IF name=? AND creation_timestamp=?",
		uid, account.Name, account.CreationTimestamp,
	).MapScanCAS(map[string]interface{}{})
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account}), "enrollment resumes before reservation")
	require.NoError(t, store.SetServiceAccountDisabled(ctx, account.UID, true))
	require.ErrorIs(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account}), datastore.ErrConflict)
	require.ErrorIs(t, store.SetServiceAccountDisabled(ctx, account.UID, false), datastore.ErrConflict)
	require.NoError(t, store.DeleteServiceAccount(ctx, account.UID))
	require.ErrorIs(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account}), datastore.ErrConflict)
}

func TestLocalServiceAccountPreflightRejectsListingConflict(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	manager := store.(datastore.LocalServiceAccountManager)
	raw := newRawSessionForKeyspace(t, scyllaKeyspace)
	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "local-" + uuid.NewString(),
		Generation: 1, ResourceVersion: "1", CreationActor: datastore.LocalServiceAccountActor,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		PublicKeys:        []datastore.ServiceAccountPublicKey{{KeyID: "one", Algorithm: "Ed25519", PublicKey: []byte("public")}},
	}
	require.NoError(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{account}))
	uid, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	require.NoError(t, raw.Query(
		"UPDATE service_accounts_by_cluster_bucket SET name=? WHERE bucket=? AND creation_timestamp=? AND uid=?",
		"other", account.CreationTimestamp.UTC().Format("2006-01"), account.CreationTimestamp, uid,
	).Exec())
	next := *account
	next.UID, next.Name = uuid.NewString(), "next-"+uuid.NewString()
	require.ErrorIs(t, manager.ProvisionLocalServiceAccounts(ctx, []*datastore.ServiceAccount{&next, account}), datastore.ErrConflict)
	_, err = store.GetServiceAccountByUID(ctx, next.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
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
