// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package watchjournal

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestSubscriberAcknowledgesReplayBeforeLiveDelivery(t *testing.T) {
	epoch := uuid.NewString()
	now := time.Now().UTC()
	journal := &subscriberJournal{
		bounds: datastore.ResourceWatchBounds{Epoch: epoch, Oldest: 1, HighWater: 4, UpdatedAt: now, ProgressAt: now},
		events: []datastore.ResourceWatchEvent{
			{Epoch: epoch, Sequence: 1, Type: datastore.ResourceWatchBookmark},
			{Epoch: epoch, Sequence: 2, Type: datastore.ResourceWatchAdded, Kind: "CategoryTaxonomy"},
			{Epoch: epoch, Sequence: 3, Type: datastore.ResourceWatchProgress},
			{Epoch: epoch, Sequence: 4, Type: datastore.ResourceWatchModified, Kind: "Product"},
		},
	}
	subscriber := NewSubscriber(journal, SubscriberConfig{ReadBatchSize: 1, PollMin: time.Millisecond, PollMax: time.Millisecond})
	stream, err := subscriber.Subscribe(WithReplayBookmark(t.Context()), EncodeCursor(epoch, 0))
	require.NoError(t, err)
	appendSubscriberJournalEvent(journal, datastore.ResourceWatchEvent{
		Epoch: epoch, Sequence: 5, Type: datastore.ResourceWatchAdded, Kind: "File", At: now,
	})
	for _, want := range []datastore.ResourceWatchEvent{
		journal.events[0], journal.events[1], {Epoch: epoch, Sequence: 3, Type: datastore.ResourceWatchBookmark},
		journal.events[3], {Epoch: epoch, Sequence: 4, Type: datastore.ResourceWatchBookmark, ReplayComplete: true},
		{Epoch: epoch, Sequence: 5, Type: datastore.ResourceWatchAdded, Kind: "File", At: now},
	} {
		select {
		case got := <-stream.Events:
			require.Equal(t, want, got)
		case err := <-stream.Errors:
			t.Fatalf("unexpected watch error: %v", err)
		case <-time.After(time.Second):
			t.Fatalf("missing %s at sequence %d", want.Type, want.Sequence)
		}
	}

	atHead, err := subscriber.Subscribe(WithReplayBookmark(t.Context()), EncodeCursor(epoch, 5))
	require.NoError(t, err)
	select {
	case got := <-atHead.Events:
		require.Equal(t, datastore.ResourceWatchEvent{Epoch: epoch, Sequence: 5, Type: datastore.ResourceWatchBookmark, ReplayComplete: true}, got)
	case <-time.After(time.Second):
		t.Fatal("head resume waited for a periodic bookmark")
	}
}

func TestSubscriberDoesNotAcknowledgeDiscontinuousReplay(t *testing.T) {
	epoch := uuid.NewString()
	journal := &subscriberJournal{
		bounds: datastore.ResourceWatchBounds{Epoch: epoch, Oldest: 1, HighWater: 3},
		events: []datastore.ResourceWatchEvent{
			{Epoch: epoch, Sequence: 1, Type: datastore.ResourceWatchBookmark},
			{Epoch: epoch, Sequence: 3, Type: datastore.ResourceWatchAdded},
		},
	}
	stream, err := NewSubscriber(journal, SubscriberConfig{}).Subscribe(WithReplayBookmark(t.Context()), EncodeCursor(epoch, 0))
	require.NoError(t, err)
	select {
	case err := <-stream.Errors:
		assertTerminalReason(t, err, CodeExpired, ReasonJournalDiscontinuity)
	case <-time.After(time.Second):
		t.Fatal("discontinuous replay did not expire")
	}
	require.Equal(t, journal.events[0], <-stream.Events)
	event, ok := <-stream.Events
	require.False(t, ok, "unexpected completion marker on discontinuous replay: %+v", event)
}

func TestInternalTierProgressDeliversOnlyAnOpaqueBookmark(t *testing.T) {
	epoch := uuid.NewString()
	journal := &subscriberJournal{
		bounds: datastore.ResourceWatchBounds{Epoch: epoch, Oldest: 1, HighWater: 2},
		events: []datastore.ResourceWatchEvent{
			{Epoch: epoch, Sequence: 1, Type: datastore.ResourceWatchProgress, Kind: "RBACTier", Payload: []byte(`{"tierID":"private","revision":17}`)},
			{Epoch: epoch, Sequence: 2, Type: datastore.ResourceWatchAdded, Kind: "Role", Namespace: "shop", Name: "reader"},
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := NewSubscriber(journal, SubscriberConfig{}).Subscribe(ctx, EncodeCursor(epoch, 0))
	require.NoError(t, err)
	select {
	case event := <-stream.Events:
		require.Equal(t, datastore.ResourceWatchBookmark, event.Type)
		require.EqualValues(t, 1, event.Sequence)
		require.Empty(t, event.Kind)
		require.Empty(t, event.Namespace)
		require.Empty(t, event.Name)
		require.Empty(t, event.Payload)
	case <-time.After(time.Second):
		t.Fatal("progress cursor was not delivered")
	}
	select {
	case event := <-stream.Events:
		require.EqualValues(t, 2, event.Sequence)
		require.Equal(t, "Role", event.Kind)
	case <-time.After(time.Second):
		t.Fatal("resource following progress was not delivered")
	}
}

type subscriberJournal struct {
	mu     sync.Mutex
	bounds datastore.NamespaceWatchBounds
	events []datastore.NamespaceWatchEvent
	limits []int
	read   func(datastore.NamespaceWatchCursor, int) ([]datastore.NamespaceWatchEvent, error)
}

func (j *subscriberJournal) Bounds(context.Context) (datastore.NamespaceWatchBounds, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.bounds, nil
}

func (j *subscriberJournal) ReadAfter(_ context.Context, cursor datastore.NamespaceWatchCursor, limit int) ([]datastore.NamespaceWatchEvent, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.limits = append(j.limits, limit)
	if j.read != nil {
		return j.read(cursor, limit)
	}
	out := make([]datastore.NamespaceWatchEvent, 0, limit)
	for _, event := range j.events {
		if event.Sequence > cursor.Sequence {
			out = append(out, event)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

func (*subscriberJournal) Append(context.Context, datastore.NamespaceWatchLease, datastore.NamespaceWatchEvent, time.Duration) (datastore.NamespaceWatchEvent, error) {
	panic("unused")
}
func (*subscriberJournal) AcquireLease(context.Context, string, time.Time, time.Duration) (datastore.NamespaceWatchLease, bool, error) {
	panic("unused")
}
func (*subscriberJournal) RenewLease(context.Context, datastore.NamespaceWatchLease, time.Time, time.Duration) (datastore.NamespaceWatchLease, bool, error) {
	panic("unused")
}
func (*subscriberJournal) ReleaseLease(context.Context, datastore.NamespaceWatchLease) error {
	panic("unused")
}
func (*subscriberJournal) LoadProgress(context.Context, string) (datastore.NamespaceCDCProgress, error) {
	panic("unused")
}
func (*subscriberJournal) SaveProgress(context.Context, datastore.NamespaceWatchLease, datastore.NamespaceCDCProgress) error {
	panic("unused")
}

func TestSubscriberResumesStrictlyAfterCursorInBoundedPages(t *testing.T) {
	t.Parallel()
	epoch := uuid.NewString()
	now := time.Now().UTC()
	events := make([]datastore.NamespaceWatchEvent, 600)
	for i := range events {
		events[i] = datastore.NamespaceWatchEvent{Epoch: epoch, Sequence: uint64(i + 1), Type: datastore.NamespaceWatchModified, At: now}
	}
	journal := &subscriberJournal{
		bounds: datastore.NamespaceWatchBounds{Epoch: epoch, Oldest: 1, HighWater: 600, UpdatedAt: now, ProgressAt: now},
		events: events,
	}
	subscriber := NewSubscriber(journal, SubscriberConfig{
		ReadBatchSize: 256, MaxReplayEvents: 100000, BufferSize: 700,
		PollMin: time.Millisecond, PollMax: time.Millisecond,
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := subscriber.Subscribe(ctx, EncodeCursor(epoch, 10))
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	for want := uint64(11); want <= 600; want++ {
		select {
		case event := <-stream.Events:
			if event.Sequence != want {
				t.Fatalf("sequence = %d, want %d", event.Sequence, want)
			}
		case err := <-stream.Errors:
			t.Fatalf("unexpected terminal error: %v", err)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for sequence %d", want)
		}
	}
	cancel()
	journal.mu.Lock()
	defer journal.mu.Unlock()
	if len(journal.limits) < 3 {
		t.Fatalf("ReadAfter calls = %d, want at least 3", len(journal.limits))
	}
	for _, limit := range journal.limits {
		if limit != 256 {
			t.Fatalf("ReadAfter limit = %d, want 256", limit)
		}
	}
}

func TestSubscriberRejectsReplayBeyondConfiguredCap(t *testing.T) {
	t.Parallel()
	epoch := uuid.NewString()
	journal := &subscriberJournal{bounds: datastore.NamespaceWatchBounds{
		Epoch: epoch, Oldest: 1, HighWater: 100001, UpdatedAt: time.Now().UTC(), ProgressAt: time.Now().UTC(),
	}}
	subscriber := NewSubscriber(journal, SubscriberConfig{MaxReplayEvents: 100000})
	_, err := subscriber.Subscribe(context.Background(), EncodeCursor(epoch, 0))
	assertTerminalReason(t, err, CodeExpired, ReasonReplayLimit)
}

func TestSubscriberDoesNotTreatFreshBookmarkAsCDCProgress(t *testing.T) {
	epoch := uuid.NewString()
	now := time.Now().UTC()
	journal := &subscriberJournal{bounds: datastore.NamespaceWatchBounds{
		Epoch: epoch, UpdatedAt: now, ProgressAt: now.Add(-2 * time.Minute),
	}}
	_, err := NewSubscriber(journal, SubscriberConfig{MaxMaterializerLag: time.Minute}).Subscribe(context.Background(), "")
	assertTerminalReason(t, err, CodeUnavailable, ReasonMaterializerNotReady)
}

func TestSubscriberTerminatesWhenMaterializerStallsAfterAdmission(t *testing.T) {
	epoch := uuid.NewString()
	journal := &subscriberJournal{bounds: datastore.NamespaceWatchBounds{Epoch: epoch, ProgressAt: time.Now().UTC()}}
	stream, err := NewSubscriber(journal, SubscriberConfig{
		PollMin: time.Millisecond, PollMax: time.Millisecond, MaxMaterializerLag: time.Minute,
	}).Subscribe(context.Background(), "")
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	journal.mu.Lock()
	journal.bounds.ProgressAt = time.Now().UTC().Add(-2 * time.Minute)
	journal.mu.Unlock()
	select {
	case terminal := <-stream.Errors:
		assertTerminalReason(t, terminal, CodeUnavailable, ReasonMaterializerNotReady)
	case <-time.After(time.Second):
		t.Fatal("subscriber did not terminate after CDC progress became stale")
	}
}

func TestSubscriberBackpressuresRetainedReplayInsteadOfExpiring(t *testing.T) {
	t.Parallel()
	epoch := uuid.NewString()
	now := time.Now().UTC()
	events := make([]datastore.NamespaceWatchEvent, 128)
	for i := range events {
		events[i] = datastore.NamespaceWatchEvent{Epoch: epoch, Sequence: uint64(i + 1), At: now}
	}
	journal := &subscriberJournal{
		bounds: datastore.NamespaceWatchBounds{Epoch: epoch, Oldest: 1, HighWater: 128, UpdatedAt: now, ProgressAt: now},
		events: events,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := NewSubscriber(journal, SubscriberConfig{
		BufferSize: 1, ReadBatchSize: 128, MaxReplayEvents: 100000,
		BackpressureTimeout: time.Second,
	}).Subscribe(ctx, EncodeCursor(epoch, 0))
	if err != nil {
		t.Fatalf("Subscribe() error = %v", err)
	}
	for want := uint64(1); want <= 128; want++ {
		select {
		case event := <-stream.Events:
			if event.Sequence != want {
				t.Fatalf("sequence = %d, want %d", event.Sequence, want)
			}
		case terminal := <-stream.Errors:
			t.Fatalf("unexpected terminal error: %v", terminal)
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for sequence %d", want)
		}
	}
}
