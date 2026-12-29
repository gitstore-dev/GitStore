// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver_test

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

type admissionWatchAuthZ struct{ denied atomic.Bool }

func (*admissionWatchAuthZ) Name() string { return "admission-watch-test" }
func (a *admissionWatchAuthZ) Authorize(_ context.Context, _ *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if (action == "admissionReport.watch" && (resource.Attrs["namespace"] == nil || resource.Attrs["namespace"] == "")) || (a.denied.Load() && action == "repository.read") {
		return auth.Deny(a.Name(), "denied"), nil
	}
	return auth.Allow(a.Name(), "allowed"), nil
}
func admissionWatchRoot(t *testing.T, store datastore.Datastore, provider *admissionWatchAuthZ) *resolver.Resolver {
	t.Helper()
	r, err := resolver.NewResolver(resolver.ResolverDeps{Store: store, Registry: auth.NewProviderRegistry(nil, provider, nil), Logger: zap.NewNop(), ResourceJournal: store.(datastore.ResourceWatchCapable).ResourceWatchJournal(), NamespaceWatch: config.WatchJournalConfig{Read: config.ReadWatchConfig{BatchSize: 256, MaxReplayEvents: 10000}, Subscriber: config.SubscriberWatchConfig{Buffer: 64, Backpressure: time.Second}, Poll: config.PollWatchConfig{Min: 10 * time.Millisecond, Max: 20 * time.Millisecond}, Materializer: config.MaterializerWatchConfig{MaxLag: time.Minute}}})
	require.NoError(t, err)
	return r
}
func nextAdmissionEvent(t *testing.T, stream <-chan *model.AdmissionReportWatchEvent) *model.AdmissionReportWatchEvent {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e, ok := <-stream:
			require.True(t, ok, "watch closed")
			if e.Type != model.WatchEventTypeBookmark {
				return e
			}
		case <-deadline:
			t.Fatal("report event missing")
			return nil
		}
	}
}
func nextGenericAdmission(t *testing.T, stream <-chan *model.WatchEvent) *model.WatchEvent {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case e, ok := <-stream:
			require.True(t, ok, "watch closed")
			if e.Type != model.WatchEventTypeBookmark {
				return e
			}
		case <-deadline:
			t.Fatal("generic report event missing")
			return nil
		}
	}
}

func TestAdmissionReportWatchTypedGenericReplayAndRevocation(t *testing.T) {
	h := newRepositoryAuthzHarness(t)
	prototype := reportForHarness(t, h)
	provider := &admissionWatchAuthZ{}
	a := admissionWatchRoot(t, h.store, provider)
	b := admissionWatchRoot(t, h.store, provider)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	typed, err := a.Subscription().WatchAdmissionReports(ctx, &prototype.Namespace, nil, nil)
	require.NoError(t, err)
	generic, err := b.Subscription().WatchResources(ctx, "AdmissionReport", &prototype.Namespace, nil, nil)
	require.NoError(t, err)
	r := reportForHarness(t, h)
	added := nextAdmissionEvent(t, typed)
	require.Equal(t, model.WatchEventTypeAdded, added.Type)
	opaqueID, err := resolver.EncodeNodeID("AdmissionReport", r.UID)
	require.NoError(t, err)
	require.Equal(t, opaqueID, added.Report.Metadata.UID)
	observed := nextGenericAdmission(t, generic)
	require.Equal(t, added.ResourceVersion, observed.ResourceVersion)
	require.Equal(t, "AdmissionReport", observed.Kind)
	encoded, err := json.Marshal(observed.Object)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "ReportSource")
	require.NotContains(t, string(encoded), "findings")
	status := r.Status
	status.State = "IN_PROGRESS"
	at := time.Now().UTC().Truncate(time.Millisecond)
	status.StartedAt = &at
	running, err := h.store.(datastore.AdmissionReportCapable).AdmissionReportStore().UpdateAdmissionReportStatus(ctx, r.UID, "1", status)
	require.NoError(t, err)
	modified := nextAdmissionEvent(t, typed)
	require.Equal(t, running.ResourceVersion, modified.Report.Metadata.ResourceVersion)
	replay, err := b.Subscription().WatchAdmissionReports(ctx, &r.Namespace, &added.ResourceVersion, nil)
	require.NoError(t, err)
	replayed := nextAdmissionEvent(t, replay)
	require.Equal(t, modified.ResourceVersion, replayed.ResourceVersion)
	// Current repository disclosure applies to historical replay too.
	provider.denied.Store(true)
	denied, err := b.Subscription().WatchAdmissionReports(ctx, &r.Namespace, &added.ResourceVersion, nil)
	require.NoError(t, err)
	select {
	case _, open := <-denied:
		require.False(t, open)
	case <-time.After(3 * time.Second):
		t.Fatal("revoked replay remained open")
	}
	_, err = a.Subscription().WatchAdmissionReports(ctx, nil, nil, nil)
	require.Error(t, err, "omitted namespace requires cluster authority")
	q := `spec.target.commit:"secret"`
	_, err = a.Subscription().WatchAdmissionReports(ctx, &r.Namespace, nil, &q)
	require.Error(t, err)
	_, err = a.Subscription().WatchResources(ctx, "AdmissionReport", &r.Namespace, &model.LabelSelectorInput{}, nil)
	require.Error(t, err)
}

func TestAdmissionReportHistoricalExpiryNeverRevivesObject(t *testing.T) {
	h := newRepositoryAuthzHarness(t)
	prototype := reportForHarness(t, h)
	r := admissionWatchRoot(t, h.store, &admissionWatchAuthZ{})
	journal := h.store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	lease, ok, err := journal.AcquireLease(t.Context(), "report-expiry", time.Now(), time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	spec := prototype.Spec
	spec.ExecutionID = uuid.NewString()
	old, err := datastore.NewAdmissionReport(spec, prototype.OwnerName, prototype.OwnerUID, time.Now().Add(-91*24*time.Hour), 0)
	require.NoError(t, err)
	status := old.Status
	status.State = "IN_PROGRESS"
	at := old.CreationTimestamp.Add(time.Second)
	status.StartedAt = &at
	old, err = datastore.AdvanceAdmissionReport(old, "1", status, at)
	require.NoError(t, err)
	status = old.Status
	status.State = "COMPLETED"
	status.Conclusion = "SUCCESS"
	old, err = datastore.AdvanceAdmissionReport(old, "2", status, at.Add(time.Second))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	typed, err := r.Subscription().WatchAdmissionReports(ctx, &old.Namespace, nil, nil)
	require.NoError(t, err)
	generic, err := r.Subscription().WatchResources(ctx, "AdmissionReport", &old.Namespace, nil, nil)
	require.NoError(t, err)
	payload, err := json.Marshal(old)
	require.NoError(t, err)
	_, err = journal.Append(t.Context(), lease, datastore.ResourceWatchEvent{Type: datastore.ResourceWatchModified, Kind: "AdmissionReport", Namespace: old.Namespace, Name: old.Name, Payload: payload, At: time.Now()}, time.Hour)
	require.NoError(t, err)
	event := nextAdmissionEvent(t, typed)
	require.Equal(t, model.WatchEventTypeDeleted, event.Type)
	require.Nil(t, event.Report)
	object := nextGenericAdmission(t, generic)
	require.Equal(t, model.WatchEventTypeDeleted, object.Type)
	require.Nil(t, object.Object)
	cancel()
	select {
	case _, open := <-typed:
		require.False(t, open)
	case <-time.After(time.Second):
		t.Fatal("watch did not cancel")
	}
	_, err = r.Subscription().WatchAdmissionReports(t.Context(), &old.Namespace, func() *string { s := "invalid"; return &s }(), nil)
	require.Error(t, err)
}
