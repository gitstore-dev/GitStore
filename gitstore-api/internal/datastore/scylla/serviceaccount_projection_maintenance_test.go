// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type serviceAccountProjectionDiscoveryFixture struct {
	state         serviceAccountProjectionDiscoveryState
	names         []string
	visited       []string
	conflicts     map[string]error
	skipped       map[string]bool
	transient     error
	pageErr       error
	saveErr       error
	loadErr       func(int) error
	loseCAS       bool
	oversized     bool
	emptyFirst    bool
	ambiguousSave bool
	afterRow      func()
	afterSave     func([]byte)
	pageCalls     int
	saveCalls     int
	loadCalls     int
	reconcile     func(context.Context, string) (bool, error)
}

func (f *serviceAccountProjectionDiscoveryFixture) loadServiceAccountProjectionDiscovery(_ context.Context, pageSize int) (serviceAccountProjectionDiscoveryState, error) {
	f.loadCalls++
	if f.loadErr != nil {
		if err := f.loadErr(f.loadCalls); err != nil {
			return serviceAccountProjectionDiscoveryState{}, err
		}
	}
	state := f.state
	if state.PageSize != pageSize {
		return serviceAccountProjectionDiscoveryState{}, datastore.ErrRepairRequired
	}
	return state, nil
}

func (f *serviceAccountProjectionDiscoveryFixture) readServiceAccountProjectionAuthorityPage(_ context.Context, page []byte, size int) ([]string, []byte, error) {
	f.pageCalls++
	if f.pageErr != nil {
		return nil, nil, f.pageErr
	}
	offset := 0
	if len(page) > 0 {
		offset, _ = strconv.Atoi(string(page))
	}
	if f.emptyFirst && offset == 0 && f.pageCalls == 1 {
		return nil, []byte("0"), nil
	}
	end := min(offset+size, len(f.names))
	if f.oversized {
		end = len(f.names)
	}
	var next []byte
	if end < len(f.names) {
		next = []byte(strconv.Itoa(end))
	}
	return f.names[offset:end], next, nil
}

func (f *serviceAccountProjectionDiscoveryFixture) reconcileServiceAccountProjectionAuthority(ctx context.Context, name string) (bool, error) {
	f.visited = append(f.visited, name)
	if f.reconcile != nil {
		return f.reconcile(ctx, name)
	}
	if f.afterRow != nil {
		f.afterRow()
	}
	if err := f.conflicts[name]; err != nil {
		return false, err
	}
	if f.transient != nil {
		return false, f.transient
	}
	if f.skipped[name] {
		return false, nil
	}
	return false, nil
}

func (f *serviceAccountProjectionDiscoveryFixture) saveServiceAccountProjectionDiscovery(_ context.Context, state serviceAccountProjectionDiscoveryState, next []byte) (bool, error) {
	f.saveCalls++
	if f.afterSave != nil {
		f.afterSave(next)
	}
	if f.saveErr != nil {
		if f.ambiguousSave {
			f.state = serviceAccountProjectionDiscoveryState{
				Version: uuid.NewString(), Page: append([]byte(nil), next...),
				Keyspace: state.Keyspace, Partitioner: state.Partitioner, PageSize: state.PageSize,
			}
		}
		return false, f.saveErr
	}
	if f.loseCAS || state.Version != f.state.Version {
		return false, nil
	}
	f.state = serviceAccountProjectionDiscoveryState{
		Version: uuid.NewString(), Page: append([]byte(nil), next...),
		Keyspace: state.Keyspace, Partitioner: state.Partitioner, PageSize: state.PageSize,
	}
	return true, nil
}

func newServiceAccountProjectionDiscoveryFixture() *serviceAccountProjectionDiscoveryFixture {
	return &serviceAccountProjectionDiscoveryFixture{
		state: serviceAccountProjectionDiscoveryState{
			Version: uuid.NewString(), Keyspace: "gitstore", Partitioner: "org.apache.cassandra.dht.Murmur3Partitioner", PageSize: 2,
		},
		names: []string{"completed-missing-uid", "incomplete-missing-list", "completed-healthy"},
	}
}

func TestServiceAccountProjectionDiscoveryBoundedRestartAndRecurringTraversal(t *testing.T) {
	disk := newServiceAccountProjectionDiscoveryFixture()
	disk.conflicts = map[string]error{
		"incomplete-missing-list": datastore.ErrConflict,
	}
	disk.skipped = map[string]bool{"completed-healthy": true, "completed-missing-uid": true}
	first, err := maintainServiceAccountProjectionDiscovery(t.Context(), disk, 2)
	require.NoError(t, err)
	require.Equal(t, 2, first.Scanned)
	require.Zero(t, first.Repaired)
	require.Equal(t, 1, first.Conflicts)
	require.True(t, first.ProgressSaved)
	require.False(t, first.Complete)
	require.Equal(t, []byte("2"), disk.state.Page)

	restarted := *disk
	restarted.visited = nil
	second, err := maintainServiceAccountProjectionDiscovery(t.Context(), &restarted, 2)
	require.NoError(t, err)
	require.True(t, second.Complete)
	require.Zero(t, second.Repaired)
	require.Zero(t, second.Conflicts)
	require.Equal(t, []string{"completed-healthy"}, restarted.visited)
	require.Empty(t, restarted.state.Page)

	restarted.visited = nil
	third, err := maintainServiceAccountProjectionDiscovery(t.Context(), &restarted, 2)
	require.NoError(t, err)
	require.False(t, third.Complete)
	require.Equal(t, []string{"completed-missing-uid", "incomplete-missing-list"}, restarted.visited,
		"completed authority rows must be revisited even when no derived anchor remains")
	require.True(t, second.ProgressSaved, "an empty final cursor still commits a fresh version")
}

func TestServiceAccountProjectionDiscoveryEmptyPageWithContinuation(t *testing.T) {
	f := newServiceAccountProjectionDiscoveryFixture()
	f.emptyFirst = true

	first, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
	require.NoError(t, err)
	require.Empty(t, f.visited)
	require.False(t, first.Complete)
	require.True(t, first.ProgressSaved)
	require.Equal(t, []byte("0"), f.state.Page)

	second, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
	require.NoError(t, err)
	require.Equal(t, []string{"completed-missing-uid", "incomplete-missing-list"}, f.visited)
	require.True(t, second.ProgressSaved)
	require.False(t, second.Complete)
}

func TestServiceAccountProjectionDiscoveryConflictsDoNotStarveOtherAuthority(t *testing.T) {
	for _, conflict := range []error{datastore.ErrConflict, datastore.ErrAlreadyExists, datastore.ErrRepairRequired, datastore.ErrInvalidArgument} {
		t.Run(conflict.Error(), func(t *testing.T) {
			f := newServiceAccountProjectionDiscoveryFixture()
			f.conflicts = map[string]error{"completed-missing-uid": conflict}
			result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
			require.NoError(t, err)
			require.Equal(t, 1, result.Conflicts)
			require.Zero(t, result.Repaired)
			require.True(t, result.ProgressSaved)
			require.Equal(t, []byte("2"), f.state.Page)
			require.Len(t, f.visited, 2)
		})
	}
}

type serviceAccountSecondReadFailure struct {
	*fakeServiceAccountRecovery
	err error
}

func (s *serviceAccountSecondReadFailure) serviceAccountAuthority(ctx context.Context, name string) (*serviceAccountRow, error) {
	if s.reads == 1 {
		s.reads++
		return nil, s.err
	}
	return s.fakeServiceAccountRecovery.serviceAccountAuthority(ctx, name)
}

func TestServiceAccountProjectionDiscoveryAuthorityDisappearsBetweenReads(t *testing.T) {
	operational := errors.New("authority read unavailable")
	for _, tc := range []struct {
		name    string
		failure error
		handled bool
	}{
		{name: "deleted", failure: fmt.Errorf("second authority read: %w", datastore.ErrNotFound), handled: true},
		{name: "operational", failure: fmt.Errorf("second authority read: %w", operational)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServiceAccountProjectionDiscoveryFixture()
			f.names = f.names[:2]
			first := &serviceAccountSecondReadFailure{fakeServiceAccountRecovery: recoveryFixture(), err: tc.failure}
			second := recoveryFixture()
			first.authority.Name = f.names[0]
			second.authority.Name = f.names[1]
			first.authority.EnrollmentComplete = true
			second.authority.EnrollmentComplete = true
			second.reservation = &serviceAccountIndexRow{
				UID: second.authority.UID, Name: second.authority.Name,
				CreationTimestamp: second.authority.CreationTimestamp,
			}
			f.reconcile = func(ctx context.Context, name string) (bool, error) {
				var store serviceAccountRecoveryStore = second
				if name == f.names[0] {
					store = first
				}
				row, err := store.serviceAccountAuthority(ctx, name)
				if err != nil {
					return false, err
				}
				return maintainServiceAccountProjection(ctx, store, row)
			}
			version := f.state.Version
			result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
			require.Equal(t, 2, first.reads, "the failure occurs on the repair's authority recheck")
			require.Zero(t, first.insertCalls)
			require.Zero(t, result.Conflicts)
			if tc.handled {
				require.NoError(t, err)
				require.Equal(t, f.names, f.visited)
				require.Equal(t, 2, result.Scanned)
				require.Equal(t, 1, result.Repaired)
				require.Equal(t, 1, second.insertCalls)
				require.True(t, result.ProgressSaved)
				require.True(t, result.Complete)
				require.Equal(t, 1, f.saveCalls)
				require.NotEqual(t, version, f.state.Version)
			} else {
				require.ErrorIs(t, err, operational)
				require.Equal(t, f.names[:1], f.visited)
				require.Zero(t, second.reads)
				require.Zero(t, result.Repaired)
				require.False(t, result.ProgressSaved)
				require.False(t, result.Complete)
				require.Zero(t, f.saveCalls)
				require.Equal(t, version, f.state.Version)
			}
			require.Empty(t, f.state.Page)
		})
	}
}

func TestServiceAccountProjectionDiscoveryFailedTurnDoesNotAcknowledgeCursor(t *testing.T) {
	for _, failure := range []string{"transient", "cancel", "persist", "lost-cas", "ambiguous-no-write"} {
		t.Run(failure, func(t *testing.T) {
			f := newServiceAccountProjectionDiscoveryFixture()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch failure {
			case "transient":
				f.transient = errors.New("transport unavailable")
			case "cancel":
				f.afterRow = cancel
			case "persist":
				f.saveErr = errors.New("progress unavailable")
			case "lost-cas":
				f.loseCAS = true
			case "ambiguous-no-write":
				f.saveErr = errors.New("write outcome unknown")
			}
			version := f.state.Version
			result, err := maintainServiceAccountProjectionDiscovery(ctx, f, 2)
			if failure == "lost-cas" {
				require.NoError(t, err)
				require.Equal(t, 2, f.loadCalls, "the current version is reloaded after a lost CAS")
			} else {
				require.Error(t, err)
			}
			require.False(t, result.ProgressSaved)
			require.False(t, result.Complete)
			require.Equal(t, version, f.state.Version)
			require.Empty(t, f.state.Page)
		})
	}
}

func TestServiceAccountProjectionDiscoveryDoesNotClaimAmbiguousCheckpointWrite(t *testing.T) {
	for _, writer := range []string{"ambiguously-applied", "other-writer"} {
		for _, final := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/final=%t", writer, final), func(t *testing.T) {
				f := newServiceAccountProjectionDiscoveryFixture()
				if final {
					f.state.Page = []byte("2")
				}
				previousVersion := f.state.Version
				f.saveErr = errors.New("write outcome unknown")
				if writer == "ambiguously-applied" {
					f.ambiguousSave = true
				} else {
					f.afterSave = func(next []byte) {
						f.state.Version = uuid.NewString()
						f.state.Page = append([]byte(nil), next...)
					}
				}

				result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
				require.ErrorIs(t, err, f.saveErr)
				require.False(t, result.ProgressSaved)
				require.False(t, result.Complete)
				require.Equal(t, 2, f.loadCalls)
				require.NotEqual(t, previousVersion, f.state.Version)
				if final {
					require.Empty(t, f.state.Page)
				} else {
					require.Equal(t, []byte("2"), f.state.Page)
				}
				require.Equal(t, 1, f.saveCalls, "durable progress must not be overwritten after reload")
			})
		}
	}
}

func TestServiceAccountProjectionDiscoveryResetsOnlyRecognizedInvalidCursor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cursor    []byte
		code      int
		message   string
		wantReset bool
	}{
		{name: "recognized invalid", cursor: []byte("opaque"), code: gocql.ErrCodeInvalid, message: "Invalid paging state: opaque", wantReset: true},
		{name: "recognized protocol", cursor: []byte("opaque"), code: gocql.ErrCodeProtocol, message: "paging state expired: opaque", wantReset: true},
		{name: "empty cursor", code: gocql.ErrCodeInvalid, message: "Invalid paging state"},
		{name: "other invalid message", cursor: []byte("opaque"), code: gocql.ErrCodeInvalid, message: "invalid query: opaque"},
		{name: "other protocol code", cursor: []byte("opaque"), code: 1, message: "invalid paging state: opaque"},
		{name: "generic error text", cursor: []byte("opaque"), message: "paging state rejected: opaque"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServiceAccountProjectionDiscoveryFixture()
			f.state.Page = append([]byte(nil), tc.cursor...)
			f.pageErr = fmt.Errorf("wrapped: %w", projectionPagingError{code: tc.code, message: tc.message})
			if tc.name == "generic error text" {
				f.pageErr = errors.New(tc.message)
			}
			previousVersion := f.state.Version
			result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "opaque")
			if tc.wantReset {
				require.ErrorIs(t, err, datastore.ErrServiceAccountProjectionCursorRewound)
				require.True(t, result.ProgressSaved)
				require.NotEqual(t, previousVersion, f.state.Version)
				require.Empty(t, f.state.Page)
			} else {
				require.NotErrorIs(t, err, datastore.ErrServiceAccountProjectionCursorRewound)
				require.ErrorIs(t, err, f.pageErr)
				require.False(t, result.ProgressSaved)
				require.Equal(t, previousVersion, f.state.Version)
				require.Equal(t, tc.cursor, f.state.Page)
			}
		})
	}
}

func TestServiceAccountProjectionDiscoveryCannotClaimForeignRewindError(t *testing.T) {
	for _, where := range []string{"page", "reset-save"} {
		t.Run(where, func(t *testing.T) {
			f := newServiceAccountProjectionDiscoveryFixture()
			f.state.Page = []byte("opaque")
			if where == "page" {
				f.pageErr = datastore.ErrServiceAccountProjectionCursorRewound
			} else {
				f.pageErr = projectionPagingError{code: gocql.ErrCodeInvalid, message: "invalid paging state"}
				f.saveErr = datastore.ErrServiceAccountProjectionCursorRewound
			}
			result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
			require.Error(t, err)
			require.NotErrorIs(t, err, datastore.ErrServiceAccountProjectionCursorRewound)
			require.False(t, result.ProgressSaved)
		})
	}
}

func TestServiceAccountProjectionDiscoveryRepeatedAppliedResets(t *testing.T) {
	f := newServiceAccountProjectionDiscoveryFixture()
	for range 2 {
		f.state.Page = []byte("opaque")
		f.pageErr = projectionPagingError{code: gocql.ErrCodeInvalid, message: "invalid paging state: opaque"}
		version := f.state.Version
		result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
		require.ErrorIs(t, err, datastore.ErrServiceAccountProjectionCursorRewound)
		require.NotContains(t, err.Error(), "opaque")
		require.True(t, result.ProgressSaved)
		require.False(t, result.Complete)
		require.Empty(t, f.state.Page)
		require.NotEqual(t, version, f.state.Version)
	}
	require.Equal(t, 2, f.saveCalls)
}

func TestServiceAccountProjectionDiscoveryDoesNotClaimUnconfirmedReset(t *testing.T) {
	for _, mode := range []string{"lost-cas", "ambiguous-write", "ambiguous-no-write"} {
		t.Run(mode, func(t *testing.T) {
			f := newServiceAccountProjectionDiscoveryFixture()
			f.state.Page = []byte("opaque")
			f.pageErr = projectionPagingError{code: gocql.ErrCodeInvalid, message: "invalid paging state"}
			previousVersion := f.state.Version
			if mode == "lost-cas" {
				f.loseCAS = true
			} else {
				f.saveErr = errors.New("reset outcome unknown: opaque")
				f.ambiguousSave = mode == "ambiguous-write"
			}

			result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
			if mode == "lost-cas" {
				require.NoError(t, err)
				require.Equal(t, []byte("opaque"), f.state.Page)
				require.Equal(t, previousVersion, f.state.Version)
			} else {
				require.ErrorIs(t, err, f.saveErr)
				require.NotContains(t, err.Error(), "opaque")
				if f.ambiguousSave {
					require.Empty(t, f.state.Page, "the ambiguous write can have committed, but is not claimed")
				} else {
					require.Equal(t, []byte("opaque"), f.state.Page)
				}
			}
			require.NotErrorIs(t, err, datastore.ErrServiceAccountProjectionCursorRewound)
			require.False(t, result.ProgressSaved)
			require.False(t, result.Complete)
		})
	}
}

type projectionPagingError struct {
	code    int
	message string
}

func (e projectionPagingError) Error() string      { return e.message }
func (e projectionPagingError) GetCode() int       { return e.code }
func (e projectionPagingError) GetMessage() string { return e.message }

func TestServiceAccountProjectionDiscoveryRejectsUnboundedOrCorruptWork(t *testing.T) {
	for _, failure := range []string{"zero-page", "large-page", "bad-version", "large-cursor", "oversized-response"} {
		t.Run(failure, func(t *testing.T) {
			f := newServiceAccountProjectionDiscoveryFixture()
			size := 2
			switch failure {
			case "zero-page":
				size = 0
			case "large-page":
				size = 257
			case "bad-version":
				f.state.Version = "not-a-version"
			case "large-cursor":
				f.state.Page = make([]byte, serviceAccountProjectionMaxCursor+1)
			case "oversized-response":
				f.oversized = true
			}
			_, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, size)
			require.Error(t, err)
			require.Empty(t, f.visited)
			require.Zero(t, f.saveCalls)
		})
	}
}

func TestServiceAccountProjectionDiscoveryEnvelopeBoundsAndValidation(t *testing.T) {
	envelope := serviceAccountProjectionDiscoveryEnvelope{
		Format: 1, Keyspace: "gitstore", Query: serviceAccountProjectionQuery,
		Partitioner: "org.apache.cassandra.dht.Murmur3Partitioner", PageSize: 8,
		Cursor: bytes.Repeat([]byte{0xa5}, serviceAccountProjectionMaxCursor),
	}
	raw, err := encodeServiceAccountProjectionDiscoveryEnvelope(envelope)
	require.NoError(t, err)
	require.Equal(t, len(raw), serviceAccountProjectionEnvelopeLimit(envelope))
	decoded, err := decodeServiceAccountProjectionDiscoveryEnvelope(raw, envelope.Keyspace, envelope.Partitioner, envelope.PageSize)
	require.NoError(t, err)
	require.Equal(t, envelope, decoded)

	envelope.Cursor = append(envelope.Cursor, 0)
	_, err = encodeServiceAccountProjectionDiscoveryEnvelope(envelope)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	valid := `{"format":1,"keyspace":"gitstore","query":"service-account-names-v1","partitioner":"org.apache.cassandra.dht.Murmur3Partitioner","page_size":8,"cursor":""}`
	for _, malformed := range []string{
		`{"format":1,"format":1,"keyspace":"gitstore","query":"service-account-names-v1","partitioner":"org.apache.cassandra.dht.Murmur3Partitioner","page_size":8,"cursor":""}`,
		`{"format":1,"keyspace":"gitstore","query":"service-account-names-v1","partitioner":"org.apache.cassandra.dht.Murmur3Partitioner","page_size":8,"cursor":"","extra":true}`,
		valid + ` true`,
		`{"format":1,"keyspace":"gitstore","query":"service-account-names-v1","partitioner":"org.apache.cassandra.dht.Murmur3Partitioner","page_size":8,"cursor":null}`,
		`{"format":2,"keyspace":"gitstore","query":"service-account-names-v1","partitioner":"org.apache.cassandra.dht.Murmur3Partitioner","page_size":8,"cursor":""}`,
	} {
		_, err := decodeServiceAccountProjectionDiscoveryEnvelope([]byte(malformed), "gitstore", "org.apache.cassandra.dht.Murmur3Partitioner", 8)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
	for _, mismatch := range []struct {
		keyspace, partitioner string
		pageSize              int
	}{
		{keyspace: "other", partitioner: envelope.Partitioner, pageSize: 8},
		{keyspace: envelope.Keyspace, partitioner: "other", pageSize: 8},
		{keyspace: envelope.Keyspace, partitioner: envelope.Partitioner, pageSize: 16},
	} {
		_, err := decodeServiceAccountProjectionDiscoveryEnvelope([]byte(valid), mismatch.keyspace, mismatch.partitioner, mismatch.pageSize)
		require.ErrorIs(t, err, datastore.ErrRepairRequired)
	}
}

func TestServiceAccountProjectionDiscoveryEmptyCursorRoundTrip(t *testing.T) {
	f := newServiceAccountProjectionDiscoveryFixture()
	for _, phase := range []string{"initial", "finished", "reset"} {
		t.Run(phase, func(t *testing.T) {
			var cursor []byte
			switch phase {
			case "initial":
				cursor = f.state.Page
			case "finished":
				_, next, err := f.readServiceAccountProjectionAuthorityPage(t.Context(), []byte("2"), 2)
				require.NoError(t, err)
				cursor = next
			case "reset":
				f.state.Page = []byte("opaque")
				f.pageErr = projectionPagingError{code: gocql.ErrCodeInvalid, message: "invalid paging state"}
				result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
				require.ErrorIs(t, err, datastore.ErrServiceAccountProjectionCursorRewound)
				require.True(t, result.ProgressSaved)
				cursor = f.state.Page
			}
			require.Nil(t, cursor)
			envelope := serviceAccountProjectionDiscoveryEnvelope{
				Format: 1, Keyspace: f.state.Keyspace, Query: serviceAccountProjectionQuery,
				Partitioner: f.state.Partitioner, PageSize: f.state.PageSize, Cursor: cursor,
			}
			raw, err := encodeServiceAccountProjectionDiscoveryEnvelope(envelope)
			require.NoError(t, err)
			require.Contains(t, string(raw), `"cursor":""`)
			decoded, err := decodeServiceAccountProjectionDiscoveryEnvelope(raw, envelope.Keyspace, envelope.Partitioner, envelope.PageSize)
			require.NoError(t, err)
			require.NotNil(t, decoded.Cursor)
			require.Empty(t, decoded.Cursor)
			require.Nil(t, envelope.Cursor, "encoding must not mutate the caller's envelope")
		})
	}
}

func TestServiceAccountProjectionDiscoveryRequiresCanonicalFreshVersion(t *testing.T) {
	for _, version := range []string{
		"", "not-a-version", uuid.Nil.String(),
	} {
		require.False(t, validServiceAccountProjectionVersion(version))
	}
	id := uuid.NewString()
	require.True(t, validServiceAccountProjectionVersion(id))
}

func TestServiceAccountProjectionDiscoveryClassifiesFailuresAcrossQueryPaths(t *testing.T) {
	const secret = "private-paging-state"
	for _, failure := range []struct {
		name string
		err  error
		want error
	}{
		{"permission", fmt.Errorf("wrapped %s: %w", secret, projectionPagingError{code: gocql.ErrCodeUnauthorized, message: secret}), datastore.ErrServiceAccountProjectionPermissionDenied},
		{"missing table", fmt.Errorf("wrapped %s: %w", secret, projectionPagingError{code: gocql.ErrCodeInvalid, message: "unconfigured table " + secret}), datastore.ErrServiceAccountProjectionIncompatibleState},
		{"missing column", projectionPagingError{code: gocql.ErrCodeInvalid, message: "Undefined column name " + secret}, datastore.ErrServiceAccountProjectionIncompatibleState},
		{"decode", fmt.Errorf("%s: %w", secret, gocql.UnmarshalError{}), datastore.ErrServiceAccountProjectionIncompatibleState},
		{"timeout", fmt.Errorf("%s: %w", secret, context.DeadlineExceeded), nil},
		{"unclassified invalid", projectionPagingError{code: gocql.ErrCodeInvalid, message: "invalid query: " + secret}, nil},
		{"text only", errors.New("unconfigured table " + secret), nil},
	} {
		for _, path := range []string{"load", "page", "row", "save", "reload", "reset-save", "reset-reload"} {
			t.Run(failure.name+"/"+path, func(t *testing.T) {
				f := newServiceAccountProjectionDiscoveryFixture()
				switch path {
				case "load":
					f.loadErr = func(int) error { return failure.err }
				case "page":
					f.pageErr = failure.err
				case "row":
					f.transient = failure.err
				case "save":
					f.saveErr = failure.err
				case "reload":
					f.saveErr = projectionPagingError{code: gocql.ErrCodeInvalid, message: "unclassified write"}
					f.loadErr = func(call int) error {
						if call == 2 {
							return failure.err
						}
						return nil
					}
				case "reset-save", "reset-reload":
					f.state.Page = []byte("opaque")
					f.pageErr = projectionPagingError{code: gocql.ErrCodeInvalid, message: "invalid paging state"}
					if path == "reset-save" {
						f.saveErr = failure.err
					} else {
						f.saveErr = projectionPagingError{code: gocql.ErrCodeInvalid, message: "unclassified write"}
						f.loadErr = func(call int) error {
							if call == 2 {
								return failure.err
							}
							return nil
						}
					}
				}
				version := f.state.Version
				result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
				require.Error(t, err)
				require.NotContains(t, err.Error(), secret)
				require.NotErrorIs(t, err, datastore.ErrServiceAccountProjectionCursorRewound)
				for _, category := range []error{datastore.ErrServiceAccountProjectionPermissionDenied, datastore.ErrServiceAccountProjectionIncompatibleState} {
					require.Equal(t, category == failure.want, errors.Is(err, category))
				}
				require.False(t, result.ProgressSaved)
				require.False(t, result.Complete)
				require.Equal(t, version, f.state.Version)
			})
		}
	}
}

func TestServiceAccountProjectionDiscoveryIncompatibleStateAndOperationalRepairRequired(t *testing.T) {
	f := newServiceAccountProjectionDiscoveryFixture()
	f.state.Version = "malformed"
	result, err := maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
	require.ErrorIs(t, err, datastore.ErrServiceAccountProjectionIncompatibleState)
	require.False(t, result.ProgressSaved)
	require.Zero(t, f.saveCalls)

	f = newServiceAccountProjectionDiscoveryFixture()
	f.loadErr = func(int) error { return datastore.ErrRepairRequired }
	_, err = maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.NotErrorIs(t, err, datastore.ErrServiceAccountProjectionIncompatibleState)

	_, err = decodeServiceAccountProjectionDiscoveryEnvelope([]byte(`{"format":2}`), "gitstore", "partitioner", 2)
	require.ErrorIs(t, err, datastore.ErrServiceAccountProjectionIncompatibleState)

	f = newServiceAccountProjectionDiscoveryFixture()
	f.transient = errors.Join(datastore.ErrRepairRequired, projectionPagingError{code: gocql.ErrCodeUnauthorized, message: "private"})
	result, err = maintainServiceAccountProjectionDiscovery(t.Context(), f, 2)
	require.ErrorIs(t, err, datastore.ErrServiceAccountProjectionPermissionDenied)
	require.NotContains(t, err.Error(), "private")
	require.False(t, result.ProgressSaved)
	require.Zero(t, f.saveCalls)
}
