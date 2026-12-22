// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCategoryCreateCrossesNamespaceFenceEpoch(t *testing.T) {
	writer, reader := newTestStores(t)
	raw := newRawSession(t)
	existing := categoryWriterFixture(t, writer)
	category := newCategoryTaxonomy(existing.Namespace, "late-"+newID())
	a := writer.(scylla.CategoryNamespaceMutationFenceStore)
	b := reader.(scylla.CategoryNamespaceMutationFenceStore)
	ctx := t.Context()
	first, second := uuid.NewString(), uuid.NewString()
	require.NoError(t, a.InitializeCategoryNamespaceMutationFence(ctx, category.Namespace))
	held, err := a.AcquireCategoryNamespaceMutationFence(ctx, category.Namespace, 0, first)
	require.NoError(t, err)
	// Discard the first acquire response and retry it from another replica.
	retried, err := b.AcquireCategoryNamespaceMutationFence(ctx, category.Namespace, 0, first)
	require.NoError(t, err)
	require.Equal(t, held, retried)

	paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	restore := scylla.RunMutationBeforeForTest(writer, "write-authoritative", func() {
		close(paused)
		<-resume
	})
	go func() {
		defer close(done)
		result <- writer.CreateCategoryTaxonomy(ctx, category)
	}()
	defer func() { release(); <-done; restore() }()
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("create did not reach authority write")
	}
	id := gocql.UUID(uuid.MustParse(category.UID))
	var name string
	require.ErrorIs(t, raw.Query(`SELECT name FROM category_taxonomies_by_namespace
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, category.Namespace, category.CreationTimestamp, id).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&name), gocql.ErrNotFound)

	// Deliberately violate the caller's settlement obligation to demonstrate
	// that this separate fence cannot prevent an already-started create.
	require.NoError(t, b.CompleteCategoryNamespaceMutationFence(ctx, category.Namespace, held.Epoch, first))
	next, err := b.AcquireCategoryNamespaceMutationFence(ctx, category.Namespace, held.Epoch, second)
	require.NoError(t, err)
	release()
	require.NoError(t, <-result)
	state, err := b.ReadCategoryNamespaceMutationFence(ctx, category.Namespace)
	require.NoError(t, err)
	require.Equal(t, next, state)
	created, err := reader.GetCategoryTaxonomy(ctx, category.UID)
	require.NoError(t, err)
	require.Equal(t, category.Name, created.Name)
	require.ErrorIs(t, a.CompleteCategoryNamespaceMutationFence(ctx, category.Namespace, held.Epoch, first), datastore.ErrConflict)
}

func TestCategoryCreateLostAuthorityAcknowledgementRetainsEvidence(t *testing.T) {
	writer, reader := newTestStores(t)
	raw := newRawSession(t)
	existing := categoryWriterFixture(t, writer)
	category := newCategoryTaxonomy(existing.Namespace, "uncertain-"+newID())
	a := writer.(scylla.CategoryNamespaceMutationFenceStore)
	b := reader.(scylla.CategoryNamespaceMutationFenceStore)
	ctx := t.Context()
	owner, other := uuid.NewString(), uuid.NewString()
	require.NoError(t, a.InitializeCategoryNamespaceMutationFence(ctx, category.Namespace))
	held, err := a.AcquireCategoryNamespaceMutationFence(ctx, category.Namespace, 0, owner)
	require.NoError(t, err)

	// Inject after the authoritative CAS returned successfully: this simulates
	// a lost acknowledgement at the mutation boundary, not a network timeout.
	restore := scylla.FailMutationAfterForTest(writer, "write-authoritative")
	err = writer.CreateCategoryTaxonomy(ctx, category)
	restore()
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	var namespaceUID gocql.UUID
	require.NoError(t, raw.Query(`SELECT uid FROM namespaces_by_name WHERE name=?`, category.Namespace).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespaceUID))
	readCatalogFence := func() (int64, int64) {
		t.Helper()
		var epoch, pending int64
		require.NoError(t, raw.Query(`SELECT epoch, pending FROM namespace_catalog_fences_by_uid WHERE uid=?`, namespaceUID).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&epoch, &pending))
		return epoch, pending
	}
	catalogEpoch, catalogPending := readCatalogFence()
	require.EqualValues(t, 1, catalogPending)

	id := gocql.UUID(uuid.MustParse(category.UID))
	var name string
	require.NoError(t, raw.Query(`SELECT name FROM category_taxonomies_by_namespace
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, category.Namespace, category.CreationTimestamp, id).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&name))
	require.Equal(t, category.Name, name)
	var nameUID gocql.UUID
	require.NoError(t, raw.Query(`SELECT uid FROM category_taxonomies_by_name WHERE namespace=? AND name=?`,
		category.Namespace, category.Name).WithContext(ctx).Consistency(gocql.Serial).Scan(&nameUID))
	require.Equal(t, id, nameUID)
	var namespace string
	require.NoError(t, raw.Query(`SELECT namespace FROM category_taxonomies_by_uid WHERE uid=?`, id).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespace))
	require.Equal(t, category.Namespace, namespace)

	state, err := b.ReadCategoryNamespaceMutationFence(ctx, category.Namespace)
	require.NoError(t, err)
	require.Equal(t, held, state)
	_, err = b.AcquireCategoryNamespaceMutationFence(ctx, category.Namespace, 0, other)
	require.ErrorIs(t, err, datastore.ErrConflict)

	// ErrRepairRequired retains the separate namespace catalog reservation.
	// A competitor therefore times out before it can attempt the name CAS;
	// this does not prove that the name reservation alone rejects it.
	competitor := newCategoryTaxonomy(category.Namespace, category.Name)
	reachedNameReservation := false
	restore = scylla.RunMutationBeforeForTest(reader, "reserve-name", func() { reachedNameReservation = true })
	competitorCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = reader.CreateCategoryTaxonomy(competitorCtx, competitor)
	competitorContextErr := competitorCtx.Err()
	cancel()
	restore()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, competitorContextErr)
	require.False(t, reachedNameReservation)
	epochAfter, pendingAfter := readCatalogFence()
	require.Equal(t, catalogEpoch, epochAfter)
	require.Equal(t, catalogPending, pendingAfter)
	require.NoError(t, raw.Query(`SELECT uid FROM category_taxonomies_by_name WHERE namespace=? AND name=?`,
		category.Namespace, category.Name).WithContext(ctx).Consistency(gocql.Serial).Scan(&nameUID))
	require.Equal(t, id, nameUID)
	competitorID := gocql.UUID(uuid.MustParse(competitor.UID))
	require.ErrorIs(t, raw.Query(`SELECT namespace FROM category_taxonomies_by_uid WHERE uid=?`, competitorID).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespace), gocql.ErrNotFound)
}
