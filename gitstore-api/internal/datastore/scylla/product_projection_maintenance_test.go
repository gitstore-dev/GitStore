// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type productSweepFixture struct {
	progress productListingProgress
	pages    map[string][]AuthoritativeResource
	next     map[string][]byte
	fail     map[string]error
	attempts []string
	advances int
	loseCAS  bool
	cancel   context.CancelFunc
	deferred []AuthoritativeResource
	deferErr error
	blockUID string
}

func TestProductProjectionMaintenanceCapabilityDisabled(t *testing.T) {
	var capable datastore.ProductProjectionMaintenanceCapable = &scyllaDatastore{}
	require.Nil(t, capable.ProductProjectionMaintenanceStore())
}

func (s *productSweepFixture) loadProductListingProgress(context.Context) (productListingProgress, bool, error) {
	return s.progress, true, nil
}
func (s *productSweepFixture) readProductListingPage(_ context.Context, page []byte) ([]AuthoritativeResource, []byte, error) {
	return s.pages[string(page)], s.next[string(page)], nil
}
func (s *productSweepFixture) repairProductListing(ctx context.Context, row AuthoritativeResource) (bool, error) {
	s.attempts = append(s.attempts, row.UID)
	if row.UID == s.blockUID {
		<-ctx.Done()
		return false, ctx.Err()
	}
	if s.cancel != nil {
		s.cancel()
	}
	return false, s.fail[row.UID]
}
func (s *productSweepFixture) deferProductListing(_ context.Context, row AuthoritativeResource) error {
	if s.deferErr != nil {
		return s.deferErr
	}
	s.deferred = append(s.deferred, row)
	return nil
}
func (s *productSweepFixture) recoverProductListings(context.Context) error { return nil }
func (s *productSweepFixture) revisitProductListings(ctx context.Context) error {
	count := min(len(s.deferred), productListingProjectionRetryPageSize)
	rows := append([]AuthoritativeResource(nil), s.deferred[:count]...)
	s.deferred = s.deferred[count:]
	var failures error
	for _, row := range rows {
		_, err := s.repairProductListing(ctx, row)
		if err != nil {
			s.deferred = append(s.deferred, row)
			failures = errors.Join(failures, err)
		}
	}
	return failures
}
func (s *productSweepFixture) advanceProductListingProgress(_ context.Context, _ productListingProgress, next []byte) (bool, error) {
	s.advances++
	if s.loseCAS {
		return false, nil
	}
	s.progress = productListingProgress{version: uuid.NewString(), page: append([]byte(nil), next...)}
	return true, nil
}

func TestProductListingSweepResumesAndRepeats(t *testing.T) {
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages: map[string][]AuthoritativeResource{
			"":  {{UID: "first"}},
			"p": {{UID: "second"}},
		},
		next: map[string][]byte{"": []byte("p")},
	}
	done, err := maintainProductListingPage(t.Context(), s)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, []byte("p"), s.progress.page)
	// A newly constructed worker uses the durable progress, not the first page.
	done, err = maintainProductListingPage(t.Context(), s)
	require.NoError(t, err)
	require.True(t, done)
	require.Empty(t, s.progress.page)
	_, err = maintainProductListingPage(t.Context(), s)
	require.NoError(t, err)
	require.Equal(t, []string{"first", "second", "first"}, s.attempts)
}

func TestProductListingSweepConflictsDoNotStarvePage(t *testing.T) {
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages:    map[string][]AuthoritativeResource{"": {{UID: "conflict"}, {UID: "healthy"}}},
		fail:     map[string]error{"conflict": datastore.ErrConflict},
	}
	done, err := maintainProductListingPage(t.Context(), s)
	require.True(t, done)
	require.ErrorIs(t, err, datastore.ErrConflict)
	require.Equal(t, []string{"conflict", "healthy"}, s.attempts)
	require.Equal(t, 1, s.advances)
}

func TestProductListingSweepMissingAuthorityDoesNotStarvePage(t *testing.T) {
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages: map[string][]AuthoritativeResource{
			"":  {{UID: "missing"}, {UID: "healthy"}},
			"p": {{UID: "later"}},
		},
		next: map[string][]byte{"": []byte("p")},
		fail: map[string]error{"missing": fmt.Errorf("namespace absent: %w", datastore.ErrNotFound)},
	}
	done, err := maintainProductListingPage(t.Context(), s)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, []string{"missing", "healthy"}, s.attempts)
	require.Equal(t, []byte("p"), s.progress.page)
	require.Equal(t, 1, s.advances)

	done, err = maintainProductListingPage(t.Context(), s)
	require.NoError(t, err)
	require.True(t, done)
	require.Empty(t, s.progress.page)
	_, err = maintainProductListingPage(t.Context(), s)
	require.NoError(t, err)
	require.Equal(t, []string{"missing", "healthy", "later", "missing", "healthy"}, s.attempts)
}

func TestProductListingSweepDefersFailureBeforeAdvanceAndRetries(t *testing.T) {
	ioErr := errors.New("unavailable")
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString(), page: []byte("p")},
		pages:    map[string][]AuthoritativeResource{"p": {{UID: "a"}, {UID: "b"}}},
		fail:     map[string]error{"a": datastore.ErrNotFound, "b": ioErr},
	}
	_, err := maintainProductListingPage(t.Context(), s)
	require.ErrorIs(t, err, ioErr)
	require.Equal(t, 1, s.advances)
	require.Empty(t, s.progress.page)
	require.Equal(t, "b", s.deferred[0].UID)
	delete(s.fail, "b")
	s.loseCAS = true
	done, err := maintainProductListingPage(t.Context(), s)
	require.NoError(t, err)
	require.False(t, done)
	require.Empty(t, s.deferred)
	require.Equal(t, []string{"a", "b", "b"}, s.attempts)
}

func TestProductListingSweepBlockedFirstNamespaceAllowsNextRowAndCursor(t *testing.T) {
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages: map[string][]AuthoritativeResource{"": {
			{Namespace: "blocked", UID: "first"}, {Namespace: "valid", UID: "next"},
		}},
		next:     map[string][]byte{"": []byte("next-page")},
		fail:     map[string]error{"first": context.DeadlineExceeded},
		blockUID: "first",
	}
	_, err := maintainProductListingPage(t.Context(), s)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, []string{"first", "next"}, s.attempts)
	require.Equal(t, []byte("next-page"), s.progress.page)
	require.Len(t, s.deferred, 1)
}

func TestProductListingSweepDeferredPersistenceFailurePreventsCursorAdvance(t *testing.T) {
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages:    map[string][]AuthoritativeResource{"": {{UID: "blocked"}}},
		fail:     map[string]error{"blocked": context.DeadlineExceeded},
		deferErr: errors.New("retry persistence unavailable"),
	}
	_, err := maintainProductListingPage(t.Context(), s)
	require.ErrorContains(t, err, "retry persistence unavailable")
	require.Zero(t, s.advances)
}

func TestProductListingSweepDeferredRetriesAreBoundedAndDoNotStarveGlobalScan(t *testing.T) {
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages:    map[string][]AuthoritativeResource{"": {{UID: "healthy-global"}}},
		fail:     map[string]error{},
	}
	for i := range 2 * productListingProjectionRetryPageSize {
		uid := fmt.Sprintf("blocked-%d", i)
		s.deferred = append(s.deferred, AuthoritativeResource{UID: uid})
		s.fail[uid] = datastore.ErrRepairRequired
	}
	_, err := maintainProductListingPage(t.Context(), s)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Equal(t, []string{"blocked-0", "blocked-1", "blocked-2", "blocked-3", "healthy-global"}, s.attempts)
	require.Equal(t, 1, s.advances)
	s.attempts = nil
	_, err = maintainProductListingPage(t.Context(), s)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Equal(t, []string{"blocked-4", "blocked-5", "blocked-6", "blocked-7", "healthy-global"}, s.attempts)
	require.Equal(t, 2, s.advances)
}

func TestProductListingRetryPageDoesNotConsumeNextPageRow(t *testing.T) {
	deferred := []AuthoritativeResource{
		{UID: "one"}, {UID: "two"}, {UID: "three"}, {UID: "four"}, {UID: "five"},
	}
	offset := 0
	next := func() (AuthoritativeResource, bool) {
		if offset == len(deferred) {
			return AuthoritativeResource{}, false
		}
		row := deferred[offset]
		offset++
		return row, true
	}

	firstPage := scanProductListingRetryPage(next, productListingProjectionRetryPageSize)
	require.Equal(t, deferred[:productListingProjectionRetryPageSize], firstPage)
	require.Equal(t, productListingProjectionRetryPageSize, offset)

	secondPage := scanProductListingRetryPage(next, productListingProjectionRetryPageSize)
	require.Equal(t, deferred[productListingProjectionRetryPageSize:], secondPage)
	require.Equal(t, len(deferred), offset)
}

func TestProductListingOperationRetryPageDoesNotConsumeNextPageRow(t *testing.T) {
	operations := []string{"one", "two", "three", "four", "five"}
	offset := 0
	next := func() (string, bool) {
		if offset == len(operations) {
			return "", false
		}
		operation := operations[offset]
		offset++
		return operation, true
	}

	firstPage := scanProductListingRetryPage(next, productListingProjectionRetryPageSize)
	require.Equal(t, operations[:productListingProjectionRetryPageSize], firstPage)
	require.Equal(t, productListingProjectionRetryPageSize, offset)

	secondPage := scanProductListingRetryPage(next, productListingProjectionRetryPageSize)
	require.Equal(t, operations[productListingProjectionRetryPageSize:], secondPage)
	require.Equal(t, len(operations), offset)
}

// fakeManualServerPage models a gocql Iter created with Query.PageState: it
// holds exactly one server page, and PageState resumes after that whole page.
type fakeManualServerPage struct {
	rows  []AuthoritativeResource
	state []byte
	pos   int
}

func (p *fakeManualServerPage) scan() (AuthoritativeResource, bool) {
	if p.pos == len(p.rows) {
		return AuthoritativeResource{}, false
	}
	p.pos++
	return p.rows[p.pos-1], true
}

func (p *fakeManualServerPage) read(pageSize int) ([]AuthoritativeResource, []byte, error) {
	return readProductListingServerPage(p.scan, func() int { return len(p.rows) },
		func() []byte { return p.state }, func() error { return nil }, pageSize)
}

func TestProductListingServerPageResumesShortAndFullPagesWithoutSkipping(t *testing.T) {
	rows := make([]AuthoritativeResource, productListingProjectionPageSize+3)
	for i := range rows {
		rows[i].UID = fmt.Sprintf("product-%02d", i)
	}
	// Servers may return short non-final pages; the cursor follows each page.
	pages := []*fakeManualServerPage{
		{rows: rows[:2], state: []byte("after-short")},
		{rows: rows[2 : 2+productListingProjectionPageSize], state: []byte("after-full")},
		{rows: rows[2+productListingProjectionPageSize:]},
	}
	var got []AuthoritativeResource
	for i, page := range pages {
		pageRows, next, err := page.read(productListingProjectionPageSize)
		require.NoError(t, err)
		require.Equal(t, page.state, next, "page %d", i)
		got = append(got, pageRows...)
	}
	require.Equal(t, rows, got)
}

func TestProductListingServerPageAcceptsShortPageWithContinuation(t *testing.T) {
	page := &fakeManualServerPage{
		rows:  []AuthoritativeResource{{UID: "one"}, {UID: "two"}},
		state: []byte("continuation"),
	}
	rows, next, err := page.read(productListingProjectionPageSize)
	require.NoError(t, err)
	require.Equal(t, page.rows, rows)
	require.Equal(t, []byte("continuation"), next)
}

func TestProductListingServerPageRejectsUnconsumedServerRows(t *testing.T) {
	page := &fakeManualServerPage{
		rows:  make([]AuthoritativeResource, productListingProjectionRetryPageSize+1),
		state: []byte("after-oversized"),
	}
	rows, next, err := page.read(productListingProjectionRetryPageSize)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Nil(t, rows)
	require.Nil(t, next)
	require.Equal(t, productListingProjectionRetryPageSize, page.pos)
}

func TestProductListingSweepFiltersOnlyValidFenceMarkersAfterConsumingPage(t *testing.T) {
	uid := gocql.TimeUUID()
	fence := `{"version":1,"state":"VACANT","rejected":{"00000000-0000-4000-8000-000000000002":{"namespaceUID":"00000000-0000-4000-8000-000000000001","generation":1}}}`
	name, version := "healthy", "1"
	marker := productListingSweepRow{
		uid: uid, resource: AuthoritativeResource{Namespace: "ns", UID: uid.String(), CreationTimestamp: time.Now()},
		fence: &fence,
	}
	healthy := marker
	healthy.name, healthy.version = &name, &version
	rows := []productListingSweepRow{marker, healthy, marker}
	offset := 0
	page, next, err := readProductListingServerPage(func() (productListingSweepRow, bool) {
		if offset == len(rows) {
			return productListingSweepRow{}, false
		}
		row := rows[offset]
		offset++
		return row, true
	}, func() int { return len(rows) }, func() []byte { return []byte("next") }, func() error { return nil }, len(rows))
	require.NoError(t, err)
	require.Equal(t, len(rows), offset)
	require.Equal(t, []byte("next"), next)
	filtered := filterProductListingSweepPage(page)
	require.Len(t, filtered, 1)
	require.Equal(t, name, filtered[0].Name)
	require.Equal(t, version, filtered[0].ResourceVersion)

	store := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages:    map[string][]AuthoritativeResource{"": filtered},
		next:     map[string][]byte{"": next},
	}
	done, err := maintainProductListingPage(t.Context(), store)
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, []byte("next"), store.progress.page)
	require.Equal(t, []string{uid.String()}, store.attempts)

	store = &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages:    map[string][]AuthoritativeResource{"": filterProductListingSweepPage([]productListingSweepRow{marker, marker})},
		next:     map[string][]byte{"": []byte("after-markers")},
	}
	done, err = maintainProductListingPage(t.Context(), store)
	require.NoError(t, err)
	require.False(t, done)
	require.Empty(t, store.attempts)
	require.Equal(t, []byte("after-markers"), store.progress.page)
}

func TestProductListingSweepDoesNotHideMalformedOrPartialRows(t *testing.T) {
	uid := gocql.TimeUUID()
	fence := `{"version":1,"state":"VACANT","rejected":{"00000000-0000-4000-8000-000000000002":{"namespaceUID":"00000000-0000-4000-8000-000000000001","generation":1}}}`
	marker := productListingSweepRow{
		uid: uid, resource: AuthoritativeResource{Namespace: "ns", UID: uid.String(), CreationTimestamp: time.Now()},
		fence: &fence,
	}
	require.True(t, marker.markerOnly())
	for name, modify := range map[string]func(*productListingSweepRow){
		"invalid fence": func(row *productListingSweepRow) { invalid := "{}"; row.fence = &invalid },
		"empty vacant fence": func(row *productListingSweepRow) {
			invalid := `{"version":1,"state":"VACANT"}`
			row.fence = &invalid
		},
		"invalid owner": func(row *productListingSweepRow) {
			invalid := `{"version":1,"state":"RETIRED","namespaceUID":"00000000-0000-4000-8000-000000000001","generation":1,"operation":"invalid"}`
			row.fence = &invalid
		},
		"live fence": func(row *productListingSweepRow) {
			live := `{"version":1,"state":"LIVE","namespaceUID":"00000000-0000-4000-8000-000000000001","generation":1,"operation":"00000000-0000-4000-8000-000000000002"}`
			row.fence = &live
		},
		"other payload": func(row *productListingSweepRow) { row.otherPresent = true },
		"empty name":    func(row *productListingSweepRow) { empty := ""; row.name = &empty },
		"status":        func(row *productListingSweepRow) { status := "{}"; row.status = &status },
		"retirement":    func(row *productListingSweepRow) { retired := true; row.translationRetired = &retired },
		"invalid key":   func(row *productListingSweepRow) { row.uid = gocql.UUID{} },
	} {
		t.Run(name, func(t *testing.T) {
			row := marker
			modify(&row)
			require.False(t, row.markerOnly())
			require.Len(t, filterProductListingSweepPage([]productListingSweepRow{row}), 1)
		})
	}
	var present productListingColumnPresence
	require.NoError(t, present.UnmarshalCQL(nil, nil))
	require.False(t, bool(present))
	require.NoError(t, present.UnmarshalCQL(nil, []byte{}))
	require.True(t, bool(present))
}

func TestProductListingSweepRejectsInvalidProgressAndOversizedPages(t *testing.T) {
	s := &productSweepFixture{progress: productListingProgress{version: "bad"}}
	_, err := maintainProductListingPage(t.Context(), s)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	s.progress.version = uuid.NewString()
	s.pages = map[string][]AuthoritativeResource{"": make([]AuthoritativeResource, productListingProjectionPageSize+1)}
	_, err = maintainProductListingPage(t.Context(), s)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.Zero(t, s.advances)
}

func TestProductListingSweepCancellationLeavesPageForRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &productSweepFixture{
		progress: productListingProgress{version: uuid.NewString()},
		pages:    map[string][]AuthoritativeResource{"": {{UID: "first"}, {UID: "second"}}},
		fail:     map[string]error{"first": datastore.ErrNotFound},
		cancel:   cancel,
	}
	_, err := maintainProductListingPage(ctx, s)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []string{"first"}, s.attempts)
	require.Zero(t, s.advances)
}
