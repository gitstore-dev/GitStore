// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const serviceAccountProjectionProgressID = "service-account-listing-repair/v1"

type serviceAccountProjectionNativeFixture struct {
	keyspace string
	raw      *gocql.Session
}

func newServiceAccountProjectionNativeFixture(t *testing.T) (*serviceAccountProjectionNativeFixture, func() datastore.Datastore) {
	t.Helper()

	cfg := testScyllaConfig(t)
	cfg.Keyspace += "_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	provisionKeyspace(scyllaAddr, cfg.Keyspace)
	t.Cleanup(func() { dropKeyspace(scyllaAddr, cfg.Keyspace) })

	openStore := func() datastore.Datastore {
		store, err := scylla.New(cfg, zap.NewNop(), 0)
		require.NoError(t, err)
		var closeOnce sync.Once
		t.Cleanup(func() {
			closeOnce.Do(func() { require.NoError(t, store.Close()) })
		})
		return store
	}

	return &serviceAccountProjectionNativeFixture{
		keyspace: cfg.Keyspace,
		raw:      newRawSessionForKeyspace(t, cfg.Keyspace),
	}, openStore
}

func (f *serviceAccountProjectionNativeFixture) maintenance(t *testing.T, store datastore.Datastore) datastore.ServiceAccountProjectionMaintenanceStore {
	t.Helper()
	capable, ok := store.(datastore.ServiceAccountProjectionMaintenanceCapable)
	require.True(t, ok, "Scylla datastore must expose ServiceAccount projection maintenance")
	return capable.ServiceAccountProjectionMaintenanceStore()
}

func createNativeServiceAccount(t *testing.T, store datastore.Datastore, name string, created time.Time) *datastore.ServiceAccount {
	t.Helper()
	account := &datastore.ServiceAccount{
		UID:               uuid.NewString(),
		Name:              name,
		Generation:        1,
		ResourceVersion:   "1",
		CreationTimestamp: created.UTC().Truncate(time.Millisecond),
	}
	require.NoError(t, store.CreateServiceAccount(t.Context(), account))
	return account
}

func nativeServiceAccountNamesPage(t *testing.T, raw *gocql.Session, state []byte, pageSize int) ([]string, []byte) {
	t.Helper()
	iter := raw.Query("SELECT name FROM service_accounts_by_cluster_name").
		WithContext(t.Context()).
		PageSize(pageSize).
		PageState(state).
		Prefetch(0).
		Iter()
	names := make([]string, 0, pageSize)
	var name string
	for range pageSize {
		if !iter.Scan(&name) {
			break
		}
		names = append(names, name)
	}
	next := append([]byte(nil), iter.PageState()...)
	require.NoError(t, iter.Close())
	return names, next
}

func removeNativeServiceAccountListing(t *testing.T, raw *gocql.Session, account *datastore.ServiceAccount) {
	t.Helper()
	uid, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	require.NoError(t, raw.Query(
		"DELETE FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		account.CreationTimestamp.UTC().Format("2006-01"), account.CreationTimestamp, uid,
	).WithContext(t.Context()).Exec())
}

func nativeServiceAccountListingName(t *testing.T, raw *gocql.Session, account *datastore.ServiceAccount) (string, error) {
	t.Helper()
	uid, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	var name string
	err = raw.Query(
		"SELECT name FROM service_accounts_by_cluster_bucket WHERE bucket=? AND creation_timestamp=? AND uid=?",
		account.CreationTimestamp.UTC().Format("2006-01"), account.CreationTimestamp, uid,
	).WithContext(t.Context()).Scan(&name)
	return name, err
}

func readServiceAccountProjectionProgress(t *testing.T, raw *gocql.Session) (string, []byte) {
	t.Helper()
	var version string
	var progress []byte
	require.NoError(t, raw.Query(
		"SELECT version,paging_state FROM admission_discovery_states_by_id WHERE id=?",
		serviceAccountProjectionProgressID,
	).WithContext(t.Context()).Scan(&version, &progress))
	return version, progress
}

func TestServiceAccountProjectionMaintenanceNativeResumeAndRecurringDrift(t *testing.T) {
	fixture, openStore := newServiceAccountProjectionNativeFixture(t)
	firstStore := openStore()
	accounts := make([]*datastore.ServiceAccount, 5)
	for i := range accounts {
		accounts[i] = createNativeServiceAccount(
			t, firstStore, fmt.Sprintf("native-resume-%s-%02d", uuid.NewString()[:8], i),
			time.Now().UTC().Add(time.Duration(i)*time.Millisecond),
		)
	}

	const pageSize = 2
	firstNames, firstCursor := nativeServiceAccountNamesPage(t, fixture.raw, nil, pageSize)
	require.Len(t, firstNames, pageSize)
	require.NotEmpty(t, firstCursor, "native Scylla query must produce a continuation for a multi-page fixture")
	secondNames, _ := nativeServiceAccountNamesPage(t, fixture.raw, firstCursor, pageSize)
	require.Len(t, secondNames, pageSize)
	var repairAfterRestart *datastore.ServiceAccount
	for _, account := range accounts {
		if account.Name == secondNames[0] {
			repairAfterRestart = account
			break
		}
	}
	require.NotNil(t, repairAfterRestart, "manual native query must return a seeded authority row")
	removeNativeServiceAccountListing(t, fixture.raw, repairAfterRestart)

	started := time.Now()
	firstResult, err := fixture.maintenance(t, firstStore).MaintainServiceAccountProjections(t.Context(), pageSize)
	turnDuration := time.Since(started)
	require.NoError(t, err)
	require.Equal(t, pageSize, firstResult.Scanned)
	require.True(t, firstResult.ProgressSaved)
	require.False(t, firstResult.Complete)
	_, savedProgress := readServiceAccountProjectionProgress(t, fixture.raw)
	require.NotEmpty(t, savedProgress, "the native continuation must survive independently of the datastore instance")
	if _, err := nativeServiceAccountListingName(t, fixture.raw, repairAfterRestart); err == nil {
		t.Fatal("the target on the next native page was repaired before its page was resumed")
	} else {
		require.ErrorIs(t, err, gocql.ErrNotFound)
	}

	var releaseVersion string
	require.NoError(t, fixture.raw.Query("SELECT release_version FROM system.local").Scan(&releaseVersion))
	rate := float64(firstResult.Scanned) / turnDuration.Seconds()
	t.Logf("native Scylla fixture: release_version=%s keyspace=%s page_size=%d opaque_page_state_bytes=%d persisted_progress_bytes=%d first_turn_scanned=%d first_turn_duration=%s first_turn_names_per_second=%.1f",
		releaseVersion, fixture.keyspace, pageSize, len(firstCursor), len(savedProgress),
		firstResult.Scanned, turnDuration, rate)

	closeFirst := firstStore.(interface{ Close() error }).Close
	require.NoError(t, closeFirst())
	restartedStore := openStore()
	restartedMaintenance := fixture.maintenance(t, restartedStore)
	resumed, err := restartedMaintenance.MaintainServiceAccountProjections(t.Context(), pageSize)
	require.NoError(t, err)
	require.Equal(t, pageSize, resumed.Scanned)
	require.True(t, resumed.ProgressSaved)
	require.Equal(t, 1, resumed.Repaired, "the next manual native page must restore the missing listing after datastore replacement")
	gotName, err := nativeServiceAccountListingName(t, fixture.raw, repairAfterRestart)
	require.NoError(t, err)
	require.Equal(t, repairAfterRestart.Name, gotName)

	result := resumed
	for turn := 0; !result.Complete && turn < 8; turn++ {
		result, err = restartedMaintenance.MaintainServiceAccountProjections(t.Context(), pageSize)
		require.NoError(t, err)
		require.True(t, result.ProgressSaved)
	}
	require.True(t, result.Complete, "native paging must eventually persist the end-of-sweep wrap")

	var drift *datastore.ServiceAccount
	for _, account := range accounts {
		if account.Name == firstNames[0] {
			drift = account
			break
		}
	}
	require.NotNil(t, drift, "the first native page must contain a seeded authority row")
	removeNativeServiceAccountListing(t, fixture.raw, drift)
	recurring, err := restartedMaintenance.MaintainServiceAccountProjections(t.Context(), pageSize)
	require.NoError(t, err)
	require.True(t, recurring.ProgressSaved)
	require.Equal(t, pageSize, recurring.Scanned)
	require.Equal(t, 1, recurring.Repaired, "a completed recurring sweep must rediscover later listing drift")
	gotName, err = nativeServiceAccountListingName(t, fixture.raw, drift)
	require.NoError(t, err)
	require.Equal(t, drift.Name, gotName)
}

func TestServiceAccountProjectionMaintenanceNativePreservesAdmissionRowsAndConflicts(t *testing.T) {
	fixture, openStore := newServiceAccountProjectionNativeFixture(t)
	store := openStore()
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	accounts := []*datastore.ServiceAccount{
		createNativeServiceAccount(t, store, "native-repair-"+uuid.NewString()[:8], now),
		createNativeServiceAccount(t, store, "native-incomplete-"+uuid.NewString()[:8], now.Add(time.Millisecond)),
		createNativeServiceAccount(t, store, "native-reservation-"+uuid.NewString()[:8], now.Add(2*time.Millisecond)),
		createNativeServiceAccount(t, store, "native-conflict-"+uuid.NewString()[:8], now.Add(3*time.Millisecond)),
	}

	removeNativeServiceAccountListing(t, fixture.raw, accounts[0])
	removeNativeServiceAccountListing(t, fixture.raw, accounts[1])
	require.NoError(t, fixture.raw.Query(
		"UPDATE service_accounts_by_cluster_name SET enrollment_complete=false WHERE name=?",
		accounts[1].Name,
	).WithContext(ctx).Exec())
	removeNativeServiceAccountListing(t, fixture.raw, accounts[2])
	reservationUID, err := gocql.ParseUUID(accounts[2].UID)
	require.NoError(t, err)
	require.NoError(t, fixture.raw.Query(
		"DELETE FROM service_accounts_by_cluster_uid WHERE uid=?",
		reservationUID,
	).WithContext(ctx).Exec())
	require.NoError(t, fixture.raw.Query(
		"UPDATE service_accounts_by_cluster_bucket SET name=? WHERE bucket=? AND creation_timestamp=? AND uid=?",
		"foreign-"+uuid.NewString()[:8],
		accounts[3].CreationTimestamp.UTC().Format("2006-01"),
		accounts[3].CreationTimestamp,
		mustNativeServiceAccountUUID(t, accounts[3]),
	).WithContext(ctx).Exec())

	admissionKey := []byte{0x00, 0x11, 0x22, 0xff}
	admissionPage := []byte{0x7f, 0x00, 0xa5}
	admissionVersion := uuid.NewString()
	require.NoError(t, fixture.raw.Query(
		"INSERT INTO admission_discovery_states_by_id (id,cursor_key) VALUES ('cursor-key',?)",
		admissionKey,
	).WithContext(ctx).Exec())
	require.NoError(t, fixture.raw.Query(
		"INSERT INTO admission_discovery_states_by_id (id,version,paging_state,phase,ready) VALUES ('sweep',?,?,?,?)",
		admissionVersion, admissionPage, "source", false,
	).WithContext(ctx).Exec())
	beforeAdmissionKey := readAdmissionCursorKey(t, fixture.raw)
	beforeAdmissionSweep := readAdmissionSweep(t, fixture.raw)

	result, err := fixture.maintenance(t, store).MaintainServiceAccountProjections(ctx, 16)
	require.NoError(t, err)
	require.Equal(t, len(accounts), result.Scanned)
	require.True(t, result.Complete)
	require.Equal(t, 1, result.Repaired)
	require.GreaterOrEqual(t, result.Conflicts, 3)

	listingName, err := nativeServiceAccountListingName(t, fixture.raw, accounts[0])
	require.NoError(t, err)
	require.Equal(t, accounts[0].Name, listingName, "an eligible missing listing must be restored")
	for _, index := range []int{1, 2} {
		_, err := nativeServiceAccountListingName(t, fixture.raw, accounts[index])
		require.ErrorIs(t, err, gocql.ErrNotFound, "incomplete authority or a missing reservation must not be repaired")
	}
	listingName, err = nativeServiceAccountListingName(t, fixture.raw, accounts[3])
	require.NoError(t, err)
	require.NotEqual(t, accounts[3].Name, listingName, "a conflicting listing value must remain untouched")

	require.Equal(t, beforeAdmissionKey, readAdmissionCursorKey(t, fixture.raw))
	require.Equal(t, beforeAdmissionSweep, readAdmissionSweep(t, fixture.raw))
}

func TestServiceAccountProjectionMaintenanceNativeDuplicateWorkersUseCAS(t *testing.T) {
	fixture, openStore := newServiceAccountProjectionNativeFixture(t)
	firstStore := openStore()
	secondStore := openStore()
	for i := range 24 {
		createNativeServiceAccount(t, firstStore, fmt.Sprintf("native-cas-%s-%02d", uuid.NewString()[:8], i),
			time.Now().UTC().Add(time.Duration(i)*time.Millisecond))
	}

	workersToRun := []datastore.ServiceAccountProjectionMaintenanceStore{
		fixture.maintenance(t, firstStore),
		fixture.maintenance(t, secondStore),
	}
	start := make(chan struct{})
	type outcome struct {
		result datastore.ServiceAccountProjectionMaintenanceResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	var workers sync.WaitGroup
	for _, worker := range workersToRun {
		workers.Add(1)
		go func(worker datastore.ServiceAccountProjectionMaintenanceStore) {
			defer workers.Done()
			<-start
			result, err := worker.MaintainServiceAccountProjections(context.Background(), 24)
			outcomes <- outcome{result: result, err: err}
		}(worker)
	}
	close(start)
	workers.Wait()
	close(outcomes)

	var saved int
	for outcome := range outcomes {
		require.NoError(t, outcome.err)
		if outcome.result.ProgressSaved {
			saved++
		}
	}
	require.GreaterOrEqual(t, saved, 1, "at least one concurrent native worker must commit progress")
	oldVersion, progress := readServiceAccountProjectionProgress(t, fixture.raw)
	require.NotEmpty(t, progress)

	otherRaw := newRawSessionForKeyspace(t, fixture.keyspace)
	candidates := []string{uuid.NewString(), uuid.NewString()}
	applied := make(chan bool, len(candidates))
	casErrors := make(chan error, len(candidates))
	sessions := []*gocql.Session{fixture.raw, otherRaw}
	for i, candidate := range candidates {
		go func(candidate string, session *gocql.Session) {
			ok, err := session.Query(
				"UPDATE admission_discovery_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?",
				candidate, progress, serviceAccountProjectionProgressID, oldVersion,
			).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
			applied <- ok
			casErrors <- err
		}(candidate, sessions[i])
	}
	var winners int
	for range candidates {
		require.NoError(t, <-casErrors)
		if <-applied {
			winners++
		}
	}
	require.Equal(t, 1, winners, "two workers presenting the same native CAS version must have exactly one winner")
}

func TestServiceAccountProjectionNativeInvalidPagingStateError(t *testing.T) {
	fixture, openStore := newServiceAccountProjectionNativeFixture(t)
	store := openStore()
	accounts := make(map[string]*datastore.ServiceAccount)
	for i := range 3 {
		account := createNativeServiceAccount(t, store, fmt.Sprintf("native-invalid-page-%s-%02d", uuid.NewString()[:8], i),
			time.Now().UTC().Add(time.Duration(i)*time.Millisecond))
		accounts[account.Name] = account
	}
	const pageSize = 1
	firstNames, firstCursor := nativeServiceAccountNamesPage(t, fixture.raw, nil, pageSize)
	require.Len(t, firstNames, pageSize)
	require.NotEmpty(t, firstCursor)
	maintenance := fixture.maintenance(t, store)
	initial, err := maintenance.MaintainServiceAccountProjections(t.Context(), pageSize)
	require.NoError(t, err)
	require.True(t, initial.ProgressSaved)
	require.False(t, initial.Complete)
	initialVersion, progress := readServiceAccountProjectionProgress(t, fixture.raw)
	var envelope map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(progress, &envelope))
	var savedCursor []byte
	require.NoError(t, json.Unmarshal(envelope["cursor"], &savedCursor))
	require.NotEmpty(t, savedCursor, "the valid native envelope must initially contain a continuation")

	malformedCursor := []byte("not-a-native-paging-state")
	envelope["cursor"], err = json.Marshal(malformedCursor)
	require.NoError(t, err)
	poisonedProgress, err := json.Marshal(envelope)
	require.NoError(t, err)
	poisonedVersion := uuid.NewString()
	applied, err := fixture.raw.Query(
		"UPDATE admission_discovery_states_by_id SET version=?,paging_state=? WHERE id=? IF version=?",
		poisonedVersion, poisonedProgress, serviceAccountProjectionProgressID, initialVersion,
	).WithContext(t.Context()).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(map[string]any{})
	require.NoError(t, err)
	require.True(t, applied)
	persistedVersion, persistedProgress := readServiceAccountProjectionProgress(t, fixture.raw)
	require.Equal(t, poisonedVersion, persistedVersion)
	require.Equal(t, poisonedProgress, persistedProgress)

	iter := fixture.raw.Query("SELECT name FROM service_accounts_by_cluster_name").
		WithContext(t.Context()).
		PageSize(pageSize).
		PageState(malformedCursor).
		Prefetch(0).
		Iter()
	var name string
	for iter.Scan(&name) {
	}
	err = iter.Close()
	require.Error(t, err, "Scylla must reject a nonempty malformed continuation")

	var nativeError interface {
		GetCode() int
		GetMessage() string
	}
	require.True(t, errors.As(err, &nativeError), "tested server must expose a classified native paging-state error: %T", err)
	code, message := nativeError.GetCode(), nativeError.GetMessage()
	recognized := (code == gocql.ErrCodeProtocol || code == gocql.ErrCodeInvalid) &&
		strings.Contains(strings.ToLower(message), "paging state")
	t.Logf("native invalid paging error: type=%T code=%d message=%q recognized_by_cursor_reset_predicate=%t",
		err, code, message, recognized)
	require.True(t, recognized, "tested server response must match the cursor-reset predicate")

	repairAfterRewind := accounts[firstNames[0]]
	require.NotNil(t, repairAfterRewind)
	removeNativeServiceAccountListing(t, fixture.raw, repairAfterRewind)
	rewound, err := maintenance.MaintainServiceAccountProjections(t.Context(), pageSize)
	require.True(t, errors.Is(err, datastore.ErrServiceAccountProjectionCursorRewound), "actual maintenance must report its applied rewind: %v", err)
	require.True(t, rewound.ProgressSaved)
	require.Zero(t, rewound.Scanned)
	require.Zero(t, rewound.Repaired)
	require.False(t, rewound.Complete, "resetting invalid progress is not a completed sweep")
	rewoundVersion, rewoundProgress := readServiceAccountProjectionProgress(t, fixture.raw)
	require.NotEqual(t, poisonedVersion, rewoundVersion, "the applied reset must replace the CAS version")
	require.NotEqual(t, initialVersion, rewoundVersion, "reset must not reuse an earlier CAS version")
	_, err = uuid.Parse(rewoundVersion)
	require.NoError(t, err)
	var rewoundEnvelope map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rewoundProgress, &rewoundEnvelope))
	require.NoError(t, json.Unmarshal(rewoundEnvelope["cursor"], &savedCursor))
	require.Empty(t, savedCursor, "the actual rewind must persist an empty native cursor")
	envelope["cursor"], err = json.Marshal([]byte{})
	require.NoError(t, err)
	require.Equal(t, envelope, rewoundEnvelope, "rewind must preserve the valid progress metadata")
	_, err = nativeServiceAccountListingName(t, fixture.raw, repairAfterRewind)
	require.ErrorIs(t, err, gocql.ErrNotFound, "the rewind turn must not process the first page")

	resumed, err := maintenance.MaintainServiceAccountProjections(t.Context(), pageSize)
	require.NoError(t, err)
	require.True(t, resumed.ProgressSaved)
	require.Equal(t, pageSize, resumed.Scanned)
	require.Equal(t, 1, resumed.Repaired, "the next turn must restart from the first authority page")
	require.False(t, resumed.Complete)
	resumedVersion, resumedProgress := readServiceAccountProjectionProgress(t, fixture.raw)
	require.NotEqual(t, rewoundVersion, resumedVersion)
	require.NoError(t, json.Unmarshal(resumedProgress, &rewoundEnvelope))
	require.NoError(t, json.Unmarshal(rewoundEnvelope["cursor"], &savedCursor))
	require.NotEmpty(t, savedCursor, "the resumed turn must save a new native continuation")
	gotName, err := nativeServiceAccountListingName(t, fixture.raw, repairAfterRewind)
	require.NoError(t, err)
	require.Equal(t, repairAfterRewind.Name, gotName)
}

func mustNativeServiceAccountUUID(t *testing.T, account *datastore.ServiceAccount) gocql.UUID {
	t.Helper()
	uid, err := gocql.ParseUUID(account.UID)
	require.NoError(t, err)
	return uid
}

type nativeAdmissionSweepState struct {
	version string
	page    []byte
	phase   string
	ready   bool
}

func readAdmissionCursorKey(t *testing.T, raw *gocql.Session) []byte {
	t.Helper()
	var key []byte
	require.NoError(t, raw.Query(
		"SELECT cursor_key FROM admission_discovery_states_by_id WHERE id='cursor-key'",
	).WithContext(t.Context()).Scan(&key))
	return key
}

func readAdmissionSweep(t *testing.T, raw *gocql.Session) nativeAdmissionSweepState {
	t.Helper()
	var state nativeAdmissionSweepState
	require.NoError(t, raw.Query(
		"SELECT version,paging_state,phase,ready FROM admission_discovery_states_by_id WHERE id='sweep'",
	).WithContext(t.Context()).Scan(&state.version, &state.page, &state.phase, &state.ready))
	return state
}
