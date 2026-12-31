// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_contract_test

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func RunAdmissionReportContract(t *testing.T, db, peer datastore.Datastore) {
	t.Helper()
	capable, ok := db.(datastore.AdmissionReportCapable)
	require.True(t, ok)
	store := capable.AdmissionReportStore()
	reader := peer.(datastore.AdmissionReportCapable).AdmissionReportStore()
	r, err := datastore.NewAdmissionReport(datastore.AdmissionReportSpec{
		ExecutionID: uuid.NewString(), BatchID: uuid.NewString(), Attempt: 1,
		RepositoryRef: datastore.AdmissionReportRepository{Namespace: "demo", NamespaceUID: uuid.NewString(), Name: "catalog", UID: uuid.NewString()},
		Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
		Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
	}, "admission", uuid.NewString(), time.Now(), 1)
	require.NoError(t, err)
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 20 {
		writer := store
		if i%2 == 1 {
			writer = reader
		}
		wg.Go(func() { require.NoError(t, writer.CreateAdmissionReport(ctx, r)) })
	}
	wg.Wait()
	conflict := *r
	conflict.Spec.Producer.Version = "2"
	require.ErrorIs(t, store.CreateAdmissionReport(ctx, &conflict), datastore.ErrAlreadyExists)
	var wins atomic.Int32
	status := r.Status
	status.State = "IN_PROGRESS"
	now := time.Now().UTC().Truncate(time.Millisecond)
	status.StartedAt = &now
	for i := range 20 {
		writer := store
		if i%2 == 1 {
			writer = reader
		}
		wg.Go(func() {
			_, err := writer.UpdateAdmissionReportStatus(ctx, r.UID, "1", status)
			if err == nil {
				wins.Add(1)
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, wins.Load())
	got, err := reader.GetAdmissionReport(ctx, r.UID)
	require.NoError(t, err)
	*got.Status.StartedAt = time.Time{}
	got, err = reader.GetAdmissionReport(ctx, r.UID)
	require.NoError(t, err)
	require.False(t, got.Status.StartedAt.IsZero())
	require.NoError(t, store.CreateAdmissionReport(ctx, r), "late duplicate must not reset progress")
	got, err = reader.GetAdmissionReport(ctx, r.UID)
	require.NoError(t, err)
	require.Equal(t, "2", got.ResourceVersion)
	status = got.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	status.Counts.Accepted = 1
	status.Counts.Unresolved = 0
	terminal, err := store.UpdateAdmissionReportStatus(ctx, r.UID, "2", status)
	require.NoError(t, err)
	_, err = store.UpdateAdmissionReportStatus(ctx, r.UID, terminal.ResourceVersion, status)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.False(t, datastore.AdmissionReportExpired(terminal, terminal.Status.ExpiresAt.Add(-time.Millisecond)))
	require.True(t, datastore.AdmissionReportExpired(terminal, *terminal.Status.ExpiresAt))
}

func TestAdmissionReportMemdb(t *testing.T) {
	db, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	RunAdmissionReportContract(t, db, db)
}
