// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type sequencerStore struct {
	mu        sync.Mutex
	names     []string
	events    []datastore.ResourceWatchEvent
	sequence  uint64
	failAfter int
	appendErr error
}

func (s *sequencerStore) Append(_ context.Context, _ datastore.NamespaceWatchLease, event datastore.NamespaceWatchEvent, _ time.Duration) (datastore.NamespaceWatchEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.appendErr != nil && len(s.events) == s.failAfter {
		return datastore.NamespaceWatchEvent{}, s.appendErr
	}
	s.sequence++
	event.Sequence = s.sequence
	s.names = append(s.names, event.Name)
	s.events = append(s.events, event)
	return event, nil
}

func (*sequencerStore) SaveProgress(context.Context, datastore.NamespaceWatchLease, datastore.NamespaceCDCProgress) error {
	return nil
}

func TestNamespaceCDCSequencerOrdersConcurrentStreams(t *testing.T) {
	store := &sequencerStore{}
	materializer := watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{})
	sequencer := newNamespaceCDCSequencer(materializer, datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	generation := time.Now().UTC()
	require.NoError(t, sequencer.BeginGeneration(ctx, generation, []string{"stream-a", "stream-b"}))
	require.NoError(t, sequencer.Register(ctx, "stream-a"))
	require.NoError(t, sequencer.Register(ctx, "stream-b"))

	base := time.Now().UTC()
	progressed := make(chan string, 2)
	late := sequenceTestRequest("stream-b", "late", gocql.MinTimeUUID(base.Add(time.Millisecond)), progressed)
	early := sequenceTestRequest("stream-a", "early", gocql.MinTimeUUID(base), progressed)
	require.NoError(t, sequencer.Submit(ctx, late))
	time.Sleep(5 * time.Millisecond)
	require.NoError(t, sequencer.Submit(ctx, early))
	require.NoError(t, sequencer.Unregister("stream-a"))
	require.NoError(t, sequencer.Unregister("stream-b"))
	assert.Equal(t, "early", <-progressed)
	assert.Equal(t, "late", <-progressed)

	store.mu.Lock()
	assert.Equal(t, []string{"early", "late"}, store.names)
	store.mu.Unlock()
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestCDCConsumersAdmitCompletedWindowsWithoutInventingChanges(t *testing.T) {
	for _, kind := range []string{"Namespace", "Repository", "Product"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(&sequencerStore{}, watchjournal.MaterializerConfig{}), datastore.ResourceWatchLease{})
			var consumer scyllacdc.QueryCompletedNotificationConsumer
			switch kind {
			case "Namespace":
				consumer = &namespaceCDCConsumer{sequencer: sequencer, streamID: "quiet"}
			case "Repository":
				consumer = &repositoryCDCConsumer{sequencer: sequencer, streamID: "quiet"}
			default:
				consumer = &catalogCDCConsumer{sequencer: sequencer, streamID: "quiet", kind: kind}
			}
			through := gocql.MinTimeUUID(time.Now().UTC())
			done := make(chan error, 1)
			go func() { done <- consumer.QueryCompleted(ctx, through) }()
			select {
			case message := <-sequencer.messages:
				assert.Equal(t, namespaceCDCEnqueue, message.kind)
				assert.Equal(t, "quiet", message.request.streamID)
				assert.Equal(t, through, message.request.cdcTime)
				assert.True(t, message.request.progressOnly)
				assert.Empty(t, message.request.change)
				assert.Empty(t, message.request.changes)
				require.NotNil(t, message.request.markProgress)
				message.result <- nil
			case <-ctx.Done():
				t.Fatal("completed window did not reach the sequencer")
			}
			require.NoError(t, <-done)
		})
	}
}

func TestCDCCompletedWindowUnblocksBusyStreamWithoutRetiringQuietStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.ResourceWatchLease{})
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"busy", "quiet"})
	require.NoError(t, sequencer.Register(ctx, "busy"))
	require.NoError(t, sequencer.Register(ctx, "quiet"))
	base := time.Now().UTC()
	progressed := make(chan string, 3)
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("busy", "event", gocql.MinTimeUUID(base), progressed)))
	select {
	case <-progressed:
		t.Fatal("busy stream published before the quiet stream completed its window")
	case <-time.After(2 * namespaceCDCFlushInterval):
	}
	through := gocql.MinTimeUUID(base.Add(time.Second))
	for _, stream := range []string{"busy", "quiet"} {
		request := sequenceTestRequest(stream, stream+"-window", through, progressed)
		request.progressOnly = true
		require.NoError(t, sequencer.Submit(ctx, request))
	}
	var checkpoints []string
	for range 2 {
		select {
		case name := <-progressed:
			checkpoints = append(checkpoints, name)
		case <-ctx.Done():
			t.Fatal("completed windows did not unblock materialization")
		}
	}
	assert.ElementsMatch(t, []string{"busy-window", "quiet-window"}, checkpoints, "only the latest checkpoint per stream is needed")
	store.mu.Lock()
	assert.Equal(t, []string{"event"}, store.names, "completed windows must not become public events")
	store.mu.Unlock()
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestCDCReadProgressUsesPublishedMinimumAcrossEveryStream(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.ResourceWatchLease{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	through := make(chan time.Time, 2)
	sequencer.persistReadProgress = func(_ context.Context, at time.Time) error {
		store.mu.Lock()
		count := len(store.events)
		store.mu.Unlock()
		if count == 0 {
			return errors.New("source readiness advanced before journal publication")
		}
		through <- at
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	defer func() { cancel(); require.ErrorIs(t, <-done, context.Canceled) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"fast", "slow"})
	require.NoError(t, sequencer.Register(ctx, "fast"))
	require.NoError(t, sequencer.Register(ctx, "slow"))
	now := time.Now().UTC().Truncate(time.Millisecond)
	progressed := make(chan string, 4)
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("fast", "future", gocql.MinTimeUUID(now.Add(time.Second)), progressed)))
	select {
	case <-through:
		t.Fatal("one active stream cannot prove another stream's readiness")
	case <-time.After(60 * time.Millisecond):
	}
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("slow", "present", gocql.MinTimeUUID(now), progressed)))
	select {
	case actual := <-through:
		require.Equal(t, now, actual)
	case <-time.After(time.Second):
		t.Fatal("complete safe source frontier was not persisted")
	}
}

func TestRepositoryCDCUsesSharedSequencerAndJournalEnvelope(t *testing.T) {
	store := &sequencerStore{}
	materializer := watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{})
	sequencer := newNamespaceCDCSequencer(materializer, datastore.ResourceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"repository-stream"})
	require.NoError(t, sequencer.Register(ctx, "repository-stream"))

	progressed := make(chan string, 1)
	request := sequenceTestRequest("repository-stream", "catalog", gocql.MinTimeUUID(time.Now().UTC()), progressed)
	request.change.Kind = "Repository"
	request.change.Namespace = "shop"
	request.change.After = []byte(`{"Labels":{"team":"catalog"},"Name":"catalog","Namespace":"shop"}`)
	require.NoError(t, sequencer.Submit(ctx, request))
	require.NoError(t, sequencer.Unregister("repository-stream"))
	require.Equal(t, "catalog", <-progressed)

	store.mu.Lock()
	require.Len(t, store.events, 1)
	event := store.events[0]
	store.mu.Unlock()
	assert.Equal(t, datastore.ResourceWatchAdded, event.Type)
	assert.Equal(t, "Repository", event.Kind)
	assert.Equal(t, "shop", event.Namespace)
	assert.Equal(t, "catalog", event.Name)
	assert.Equal(t, map[string]string{"team": "catalog"}, event.SelectorLabels)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestNamespaceCDCSequencerFlushesPendingTailBeforeNextGeneration(t *testing.T) {
	store := &sequencerStore{}
	materializer := watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{})
	sequencer := newNamespaceCDCSequencer(materializer, datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"old-stream"})
	require.NoError(t, sequencer.Register(ctx, "old-stream"))
	progressed := make(chan string, 1)
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest(
		"old-stream", "tail", gocql.MinTimeUUID(time.Now().UTC()), progressed,
	)))
	require.NoError(t, sequencer.Unregister("old-stream"))
	require.Equal(t, "tail", <-progressed)
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"new-stream"})
	require.NoError(t, sequencer.Register(ctx, "new-stream"))
	require.NoError(t, sequencer.Unregister("new-stream"))
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestNamespaceCDCSequencerPersistsFrontierBeforeBatchedProgress(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	generation := time.Now().UTC()
	require.NoError(t, sequencer.BeginGeneration(ctx, generation, []string{"stream-a", "stream-b"}))
	require.NoError(t, sequencer.Register(ctx, "stream-a"))
	require.NoError(t, sequencer.Register(ctx, "stream-b"))

	base := time.Now().UTC()
	progressed := make(chan string, 10)
	first := sequenceTestRequest("stream-a", "a-first", gocql.MinTimeUUID(base), progressed)
	latest := sequenceTestRequest("stream-a", "a-latest", gocql.MinTimeUUID(base.Add(time.Millisecond)), progressed)
	peer := sequenceTestRequest("stream-b", "b-peer", gocql.MinTimeUUID(base.Add(time.Millisecond)), progressed)
	persisted := make(chan namespaceCDCPublishedBatch, 1)
	sequencer.persistFrontier = func(_ context.Context, batch namespaceCDCPublishedBatch) error {
		persisted <- batch
		progressed <- "frontier"
		return nil
	}

	require.NoError(t, sequencer.Submit(ctx, first))
	require.NoError(t, sequencer.Submit(ctx, latest))
	require.NoError(t, sequencer.Submit(ctx, peer))
	require.NoError(t, sequencer.Unregister("stream-a"))
	require.NoError(t, sequencer.Unregister("stream-b"))

	assert.Equal(t, "frontier", <-progressed, "global frontier must precede every per-stream checkpoint")
	assert.ElementsMatch(t, []string{"a-latest", "b-peer"}, []string{<-progressed, <-progressed})
	batch := <-persisted
	assert.Equal(t, generation, batch.Generation)
	assert.Equal(t, latest.cdcTime, batch.Progress[cdcProgressKeyEncoded(generation, "namespaces_by_uid", "stream-a")])
	assert.Equal(t, peer.cdcTime, batch.Progress[cdcProgressKeyEncoded(generation, "namespaces_by_uid", "stream-b")])
	select {
	case unexpected := <-progressed:
		t.Fatalf("superseded per-stream checkpoint was written: %s", unexpected)
	case <-time.After(50 * time.Millisecond):
	}
	store.mu.Lock()
	assert.Equal(t, []string{"a-first", "a-latest", "b-peer"}, store.names)
	store.mu.Unlock()
}

func TestRetainUnpublishedCDCRequestsClearsDiscardedBackingSlots(t *testing.T) {
	pending := make([]namespaceCDCSequenceRequest, 3, 4)
	for index := range pending {
		pending[index] = namespaceCDCSequenceRequest{
			streamID:     fmt.Sprintf("stream-%d", index),
			change:       watchjournal.Change{After: json.RawMessage(`{"retained":true}`)},
			markProgress: func(context.Context) error { return nil },
		}
	}
	backing := pending[:cap(pending)]

	pending = retainUnpublishedCDCRequests(pending, 2)

	require.Len(t, pending, 1)
	require.Equal(t, "stream-2", pending[0].streamID)
	for _, discarded := range backing[1:] {
		require.Empty(t, discarded.streamID)
		require.Nil(t, discarded.change.After)
		require.Nil(t, discarded.markProgress)
	}
}

func TestNamespaceCDCSequencerDoesNotCheckpointWhenFrontierPersistenceFails(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	sequencer.persistFrontier = func(context.Context, namespaceCDCPublishedBatch) error {
		return errors.New("frontier failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-a"})
	require.NoError(t, sequencer.Register(ctx, "stream-a"))

	checkpointed := false
	request := sequenceTestRequest("stream-a", "appended", gocql.MinTimeUUID(time.Now().UTC()), make(chan string, 1))
	request.markProgress = func(context.Context) error {
		checkpointed = true
		return nil
	}
	require.NoError(t, sequencer.Submit(ctx, request))
	require.ErrorContains(t, <-done, "frontier failed")
	assert.False(t, checkpointed)
	store.mu.Lock()
	assert.Equal(t, []string{"appended"}, store.names, "journal append remains safely replayable")
	store.mu.Unlock()
}

func TestNamespaceCDCSequencerCoalescesIdleCheckpointsWithoutDelayingChanges(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-a"})
	require.NoError(t, sequencer.Register(ctx, "stream-a"))
	checkpoints := make(chan namespaceCDCPublishedBatch, 64)
	sequencer.persistFrontier = func(_ context.Context, batch namespaceCDCPublishedBatch) error {
		checkpoints <- batch
		return nil
	}
	base := time.Now().UTC()
	progressed := make(chan string, 64)
	submitEmpty := func(index int) {
		request := sequenceTestRequest("stream-a", "empty", gocql.MinTimeUUID(base.Add(time.Duration(index)*time.Millisecond)), progressed)
		request.progressOnly = true
		require.NoError(t, sequencer.Submit(ctx, request))
	}
	submitEmpty(0)
	select {
	case <-checkpoints:
	case <-time.After(time.Second):
		t.Fatal("initial idle checkpoint did not persist")
	}
	for index := 1; index <= 20; index++ {
		submitEmpty(index)
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-checkpoints:
		t.Fatal("idle query completions persisted again inside the batching interval")
	default:
	}
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("stream-a", "changed",
		gocql.MinTimeUUID(base.Add(21*time.Millisecond)), progressed)))
	select {
	case <-checkpoints:
	case <-time.After(250 * time.Millisecond):
		t.Fatal("a resource change was delayed behind idle checkpoint batching")
	}
	require.Eventually(t, func() bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		return len(store.names) == 1 && store.names[0] == "changed"
	}, time.Second, time.Millisecond)
	submitEmpty(22)
	select {
	case batch := <-checkpoints:
		require.Equal(t, gocql.MinTimeUUID(base.Add(22*time.Millisecond)),
			batch.Progress[cdcProgressKeyEncoded(batch.Generation, "namespaces_by_uid", "stream-a")])
	case <-time.After(time.Second):
		t.Fatal("the latest quiet query completion did not eventually persist")
	}
}

func TestNamespaceCDCSequencerFailsClosedWhenStreamMovesBackward(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-a"})
	require.NoError(t, sequencer.Register(ctx, "stream-a"))

	base := time.Now().UTC()
	progressed := make(chan string, 1)
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("stream-a", "later", gocql.MinTimeUUID(base.Add(time.Second)), progressed)))
	err := sequencer.Submit(ctx, sequenceTestRequest("stream-a", "older", gocql.MinTimeUUID(base), progressed))
	require.ErrorContains(t, err, "moved backward")
	require.ErrorContains(t, <-done, "moved backward")
}

func TestNamespaceCDCSequencerRejectsNewStreamBehindPublishedFrontier(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()

	base := time.Now().UTC()
	progressed := make(chan string, 2)
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-a"})
	require.NoError(t, sequencer.Register(ctx, "stream-a"))
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("stream-a", "published", gocql.MinTimeUUID(base.Add(time.Second)), progressed)))
	require.NoError(t, sequencer.Unregister("stream-a"))
	assert.Equal(t, "published", <-progressed)

	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-b"})
	require.NoError(t, sequencer.Register(ctx, "stream-b"))
	err := sequencer.Submit(ctx, sequenceTestRequest("stream-b", "older", gocql.MinTimeUUID(base), progressed))
	require.ErrorContains(t, err, "behind published frontier")
	require.ErrorIs(t, err, datastore.ErrNamespaceWatchDiscontinuity)
	require.ErrorContains(t, <-done, "behind published frontier")
}

func TestResourceCDCSequencerDoesNotOrderNewGenerationAgainstOldEmptyWindow(t *testing.T) {
	for _, kind := range []string{"Namespace", "Repository", "Product", "CategoryTaxonomy", "File"} {
		t.Run(kind, func(t *testing.T) {
			store := &sequencerStore{}
			sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- sequencer.Run(ctx) }()

			base := time.Now().UTC()
			require.NoError(t, sequencer.BeginGeneration(ctx, base, []string{"old-stream"}))
			require.NoError(t, sequencer.Register(ctx, "old-stream"))
			progressed := make(chan string, 3)
			original := sequenceTestRequest("old-stream", "original", gocql.MinTimeUUID(base), progressed)
			original.change.Kind = kind
			require.NoError(t, sequencer.Submit(ctx, original))
			select {
			case <-progressed:
			case <-ctx.Done():
				t.Fatal("original event did not publish")
			}

			// scylla-cdc-go can finish the retiring generation with a query
			// window past the next generation's start, even when it is empty.
			empty := sequenceTestRequest("old-stream", "empty", gocql.MinTimeUUID(base.Add(time.Second)), progressed)
			empty.progressOnly = true
			require.NoError(t, sequencer.Submit(ctx, empty))
			require.NoError(t, sequencer.Unregister("old-stream"))
			require.Equal(t, "empty", <-progressed)

			require.NoError(t, sequencer.BeginGeneration(ctx, base.Add(500*time.Millisecond), []string{"new-stream"}))
			require.NoError(t, sequencer.Register(ctx, "new-stream"))
			next := sequenceTestRequest("new-stream", "next", gocql.MinTimeUUID(base.Add(750*time.Millisecond)), progressed)
			next.change.Kind = kind
			require.NoError(t, sequencer.Submit(ctx, next))
			require.NoError(t, sequencer.Unregister("new-stream"))
			require.Equal(t, "next", <-progressed)

			store.mu.Lock()
			assert.Equal(t, []string{"original", "next"}, store.names)
			store.mu.Unlock()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		})
	}
}

func TestNamespaceCDCIdleCheckpointRestoresReadProgressWithoutInventingPublishedEvents(t *testing.T) {
	for _, publishFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("previous-event=%t", publishFirst), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			db, err := memdb.New()
			require.NoError(t, err)
			journal := db.(datastore.NamespaceWatchCapable).NamespaceWatchJournal()
			lease, acquired, err := journal.AcquireLease(ctx, "replica-a", time.Now().UTC(), time.Minute)
			require.NoError(t, err)
			require.True(t, acquired)
			observed := make(chan time.Time, 2)
			manager := &namespaceCDCProgressManager{
				journal: journal, lease: lease,
				observeProgress: func(at time.Time) { observed <- at },
			}
			store := &sequencerStore{}
			sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), lease)
			sequencer.progressTable = "test_keyspace.namespaces_by_uid"
			sequencer.persistFrontier = manager.SavePublishedFrontier
			runCtx, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() { done <- sequencer.Run(runCtx) }()

			base := time.Now().UTC()
			stream := scyllacdc.StreamID("old-stream")
			streamID := encodeCDCStreamID(stream)
			require.NoError(t, sequencer.BeginGeneration(ctx, base, []string{streamID}))
			require.NoError(t, sequencer.Register(ctx, streamID))
			progressed := make(chan string, 2)
			var wantFrontier gocql.UUID
			if publishFirst {
				wantFrontier = gocql.MinTimeUUID(base)
				require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest(streamID, "original", wantFrontier, progressed)))
			}
			readThrough := gocql.MinTimeUUID(base.Add(time.Second))
			empty := sequenceTestRequest(streamID, "empty", readThrough, progressed)
			empty.progressOnly = true
			require.NoError(t, sequencer.Submit(ctx, empty))
			require.NoError(t, sequencer.Unregister(streamID))
			for acknowledged := false; !acknowledged; {
				select {
				case name := <-progressed:
					acknowledged = name == "empty"
				case <-ctx.Done():
					t.Fatal("idle checkpoint did not complete")
				}
			}
			stop()
			require.ErrorIs(t, <-done, context.Canceled)
			var latestObserved time.Time
			for len(observed) > 0 {
				latestObserved = <-observed
			}
			require.Equal(t, readThrough.Time().UTC(), latestObserved, "idle queries must keep readiness fresh")

			// No per-stream checkpoint was saved: recover from the batch
			// manifest, as after a crash between its write and MarkProgress.
			restarted := &namespaceCDCProgressManager{journal: journal, lease: lease}
			frontier, found, err := restarted.PublishedFrontier(ctx)
			require.NoError(t, err)
			require.Equal(t, publishFirst, found)
			require.Equal(t, wantFrontier, frontier)
			recovered, err := restarted.GetProgress(ctx, base, sequencer.progressTable, stream)
			require.NoError(t, err)
			require.Equal(t, readThrough, recovered.LastProcessedRecordTime)

			nextSequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), lease)
			nextSequencer.publishedThrough, nextSequencer.hasPublished = frontier, found
			go func() { done <- nextSequencer.Run(ctx) }()
			require.NoError(t, nextSequencer.BeginGeneration(ctx, base.Add(500*time.Millisecond), []string{"new-stream"}))
			require.NoError(t, nextSequencer.Register(ctx, "new-stream"))
			nextProgress := make(chan string, 1)
			require.NoError(t, nextSequencer.Submit(ctx, sequenceTestRequest("new-stream", "next", gocql.MinTimeUUID(base.Add(750*time.Millisecond)), nextProgress)))
			require.NoError(t, nextSequencer.Unregister("new-stream"))
			select {
			case <-nextProgress:
			case <-ctx.Done():
				t.Fatal("new-generation event did not publish")
			}
			store.mu.Lock()
			wantNames := []string{"next"}
			if publishFirst {
				wantNames = []string{"original", "next"}
			}
			assert.Equal(t, wantNames, store.names)
			store.mu.Unlock()
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
		})
	}
}

func TestNamespaceCDCProgressManagerRecoversUnqualifiedV1ManifestKeys(t *testing.T) {
	ctx := context.Background()
	db, err := memdb.New()
	require.NoError(t, err)
	journal := db.(datastore.NamespaceWatchCapable).NamespaceWatchJournal()
	generation := time.Now().UTC()
	lease, acquired, err := journal.AcquireLease(ctx, "replacement", generation, time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	stream := scyllacdc.StreamID("legacy-stream")
	position := gocql.MinTimeUUID(generation.Add(time.Millisecond))
	encoded, err := json.Marshal(struct {
		Version    int               `json:"version"`
		Frontier   string            `json:"frontier"`
		Generation int64             `json:"generation"`
		Progress   map[string]string `json:"progress"`
	}{
		Version: 1, Frontier: position.String(), Generation: generation.UnixNano(),
		Progress: map[string]string{cdcProgressKey(generation, "namespaces_by_uid", stream): position.String()},
	})
	require.NoError(t, err)
	require.NoError(t, journal.SaveProgress(ctx, lease, datastore.NamespaceCDCProgress{
		StreamID: namespaceCDCPublishedFrontierProgress, Position: encoded, UpdatedAt: generation,
	}))

	manager := &namespaceCDCProgressManager{journal: journal, lease: lease}
	frontier, found, err := manager.PublishedFrontier(ctx)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, position, frontier)
	progress, err := manager.GetProgress(ctx, generation, "gitstore.namespaces_by_uid", stream)
	require.NoError(t, err)
	require.Equal(t, position, progress.LastProcessedRecordTime)
	saved, err := journal.LoadProgress(ctx, cdcProgressKey(generation, "gitstore.namespaces_by_uid", stream))
	require.NoError(t, err)
	require.Equal(t, position.Bytes(), saved.Position, "recovered progress must use the reader's qualified key")
}

func TestNamespaceCDCConsumerFactoryReturnsNonNilConsumerAfterSequencerFailure(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()

	base := time.Now().UTC()
	progressed := make(chan string, 1)
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-a"})
	require.NoError(t, sequencer.Register(ctx, "stream-a"))
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("stream-a", "published", gocql.MinTimeUUID(base.Add(time.Second)), progressed)))
	require.NoError(t, sequencer.Unregister("stream-a"))
	require.Equal(t, "published", <-progressed)
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-b"})
	require.NoError(t, sequencer.Register(ctx, "stream-b"))
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("stream-b", "later", gocql.MinTimeUUID(base.Add(2*time.Second)), make(chan string, 1))))
	require.Error(t, sequencer.Submit(ctx, sequenceTestRequest("stream-b", "older", gocql.MinTimeUUID(base), make(chan string, 1))))
	require.Error(t, <-done)

	factory := &namespaceCDCConsumerFactory{sequencer: sequencer}
	consumer, err := factory.CreateChangeConsumer(ctx, scyllacdc.CreateChangeConsumerInput{ProgressReporter: &scyllacdc.ProgressReporter{}})
	require.NoError(t, err)
	require.NotNil(t, consumer)
	require.Error(t, consumer.Consume(ctx, scyllacdc.Change{}))
	completed, ok := consumer.(scyllacdc.QueryCompletedNotificationConsumer)
	require.True(t, ok)
	require.Error(t, completed.QueryCompleted(ctx, gocql.MinTimeUUID(base)))
}

func TestCatalogCDCConsumerFactorySignalsReadyAfterStreamPoll(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = sequencer.Run(ctx) }()

	stream := scyllacdc.StreamID("product-stream")
	beginSequenceTestGeneration(t, sequencer, ctx, []string{encodeCDCStreamID(stream)})
	ready := make(chan struct{}, 1)
	factory := &catalogCDCConsumerFactory{
		kind:      "Product",
		sequencer: sequencer,
		onReady: func() {
			ready <- struct{}{}
		},
	}

	consumer, err := factory.CreateChangeConsumer(ctx, scyllacdc.CreateChangeConsumerInput{
		StreamID:         stream,
		ProgressReporter: &scyllacdc.ProgressReporter{},
	})
	require.NoError(t, err)
	require.NotNil(t, consumer)
	select {
	case <-ready:
		t.Fatal("Product CDC must not report readiness before a stream poll")
	default:
	}
	factory.markReady()
	factory.markReady()
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("Product CDC readiness was not signalled after a stream poll")
	}
	select {
	case <-ready:
		t.Fatal("Product CDC readiness was signalled more than once")
	default:
	}
}

func TestNamespaceCDCSequencerRejectsStreamBehindRestoredFrontier(t *testing.T) {
	base := time.Now().UTC()
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	sequencer.publishedThrough = gocql.MinTimeUUID(base.Add(time.Second))
	sequencer.hasPublished = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"new-stream"})
	require.NoError(t, sequencer.Register(ctx, "new-stream"))
	err := sequencer.Submit(ctx, sequenceTestRequest("new-stream", "older", gocql.MinTimeUUID(base), make(chan string, 1)))
	require.ErrorContains(t, err, "behind published frontier")
	require.ErrorContains(t, <-done, "behind published frontier")
}

func TestNamespaceCDCSequencerWaitsForEveryDiscoveredStream(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-a", "stream-b"})
	require.NoError(t, sequencer.Register(ctx, "stream-a"))

	progressed := make(chan string, 1)
	require.NoError(t, sequencer.Submit(ctx, sequenceTestRequest("stream-a", "held", gocql.MinTimeUUID(time.Now().UTC()), progressed)))
	select {
	case <-progressed:
		t.Fatal("record published before all discovered streams registered")
	case <-time.After(400 * time.Millisecond):
	}

	require.NoError(t, sequencer.Register(ctx, "stream-b"))
	require.NoError(t, sequencer.Unregister("stream-a"))
	require.NoError(t, sequencer.Unregister("stream-b"))
	require.Equal(t, "held", <-progressed)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestNamespaceCDCSequencerAcceptsEmptyWindowBehindPublishedFrontier(t *testing.T) {
	base := time.Now().UTC()
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	sequencer.publishedThrough = gocql.MinTimeUUID(base.Add(time.Second))
	sequencer.hasPublished = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"new-stream"})
	require.NoError(t, sequencer.Register(ctx, "new-stream"))
	progressed := make(chan string, 1)
	request := sequenceTestRequest("new-stream", "empty", gocql.MinTimeUUID(base), progressed)
	request.progressOnly = true

	require.NoError(t, sequencer.Submit(ctx, request))
	require.Equal(t, "empty", <-progressed)
	later := sequenceTestRequest("new-stream", "later-empty", gocql.MinTimeUUID(base.Add(2*time.Second)), progressed)
	later.progressOnly = true
	require.NoError(t, sequencer.Submit(ctx, later))
	require.Equal(t, "later-empty", <-progressed, "sequencer must remain live after accepting the older empty window")
}

func TestNamespaceCDCSequencerSkipsUncommittedAdditionBeforeProgress(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.NamespaceWatchLease{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"stream-a"})
	require.NoError(t, sequencer.Register(ctx, "stream-a"))

	progressed := make(chan string, 1)
	request := sequenceTestRequest("stream-a", "rolled-back", gocql.MinTimeUUID(time.Now().UTC()), progressed)
	request.shouldPublish = func(context.Context) (bool, error) { return false, nil }
	require.NoError(t, sequencer.Submit(ctx, request))
	require.NoError(t, sequencer.Unregister("stream-a"))
	assert.Equal(t, "rolled-back", <-progressed)
	store.mu.Lock()
	assert.Empty(t, store.names)
	store.mu.Unlock()
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestNamespaceWatchBucketUsesConfiguredSize(t *testing.T) {
	assert.Equal(t, int64(0), namespaceWatchBucket(2, 2))
	assert.Equal(t, int64(1), namespaceWatchBucket(3, 2))
	assert.Equal(t, int64(2), namespaceWatchBucket(6, 2))
}

func TestNamespaceCDCGenerationConsistencyMatchesReader(t *testing.T) {
	assert.Equal(t, gocql.One, namespaceCDCConsistencyForPeerCount(0))
	assert.Equal(t, gocql.Quorum, namespaceCDCConsistencyForPeerCount(1))
}

func TestNamespaceCDCProgressManagerObservesOnlyPublishedFrontier(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	journal := store.(datastore.NamespaceWatchCapable).NamespaceWatchJournal()
	lease, acquired, err := journal.AcquireLease(context.Background(), "replica-a", time.Now().UTC(), time.Minute)
	require.NoError(t, err)
	require.True(t, acquired)
	observed := make(chan time.Time, 1)
	manager := &namespaceCDCProgressManager{
		journal: journal,
		lease:   lease,
		observeProgress: func(at time.Time) {
			observed <- at
		},
	}
	progressTime := gocql.MinTimeUUID(time.Now().UTC().Add(-2 * time.Hour))
	previousTime := gocql.MinTimeUUID(progressTime.Time().UTC().Add(-time.Hour))
	wantProgressAt := progressTime.Time().UTC()
	generation := time.Now().UTC()

	err = manager.SaveProgress(context.Background(), generation, "namespaces_by_uid", scyllacdc.StreamID("stream-a"), scyllacdc.Progress{LastProcessedRecordTime: previousTime})
	require.NoError(t, err)
	assert.Empty(t, observed, "individual stream progress must not advertise global readiness")
	require.NoError(t, manager.SavePublishedFrontier(context.Background(), namespaceCDCPublishedBatch{
		Frontier: progressTime, Generation: generation,
		Progress: map[string]gocql.UUID{cdcProgressKey(generation, "namespaces_by_uid", scyllacdc.StreamID("stream-a")): progressTime},
	}))
	select {
	case at := <-observed:
		assert.Equal(t, wantProgressAt, at)
	case <-time.After(time.Second):
		t.Fatal("CDC progress observation was not reported")
	}
	restarted := &namespaceCDCProgressManager{journal: journal, lease: lease}
	frontier, found, err := restarted.PublishedFrontier(context.Background())
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, progressTime, frontier)
	recovered, err := restarted.GetProgress(context.Background(), generation, "namespaces_by_uid", scyllacdc.StreamID("stream-a"))
	require.NoError(t, err)
	assert.Equal(t, progressTime, recovered.LastProcessedRecordTime)
	unrelated, err := restarted.GetProgress(context.Background(), generation.Add(time.Hour), "namespaces_by_uid", scyllacdc.StreamID("stream-a"))
	require.NoError(t, err)
	assert.Equal(t, gocql.UUID{}, unrelated.LastProcessedRecordTime, "a published batch must not advance a different CDC generation")
	stored, err := journal.LoadProgress(context.Background(), cdcProgressKey(generation, "namespaces_by_uid", scyllacdc.StreamID("stream-a")))
	require.NoError(t, err)
	assert.Equal(t, wantProgressAt, stored.UpdatedAt)
}

func TestAssignCDCValueAllocatesNullableTimestamp(t *testing.T) {
	deletionAt := time.Now().UTC().Truncate(time.Millisecond)
	var decoded *time.Time

	assignCDCValue(&deletionAt, &decoded)

	require.NotNil(t, decoded)
	assert.Equal(t, deletionAt, *decoded)
}

func TestAssignCDCValueFlattensNullableCollectionElements(t *testing.T) {
	first, second := "first", "second"
	var decoded []string

	assignCDCValue([]*string{&first, &second}, &decoded)

	assert.Equal(t, []string{"first", "second"}, decoded)
}

func TestAssignCDCValueFlattensCDCListPostimage(t *testing.T) {
	first, second := gocql.TimeUUID(), gocql.TimeUUID()
	var decoded []string

	assignCDCValue(map[gocql.UUID]string{first: "first", second: "second"}, &decoded)

	assert.ElementsMatch(t, []string{"first", "second"}, decoded)
}

func TestNamespaceCDCDeletionSuppressesUncommittedCreateRollback(t *testing.T) {
	ready, err := (*scyllaDatastore)(nil).namespaceCDCDeletionReady(context.Background(), &datastore.Namespace{}, false)
	require.NoError(t, err)
	assert.False(t, ready)
}

func TestNamespaceCDCMissingLegacyAdditionFailsClosed(t *testing.T) {
	ready, err := namespaceCDCMissingAdditionReady(true)
	require.ErrorContains(t, err, "legacy Namespace addition commit state is ambiguous")
	assert.False(t, ready)

	ready, err = namespaceCDCMissingAdditionReady(false)
	require.NoError(t, err)
	assert.False(t, ready)
}

func TestNamespaceCDCCommitMarkerTransitions(t *testing.T) {
	namespace := &datastore.Namespace{Name: "catalog"}

	assert.Equal(t, namespaceCDCSuppress, namespaceCDCDispositionFor(nil, false, namespace, false),
		"the staged authoritative insert advances progress without publishing")
	assert.Equal(t, namespaceCDCPromotedAddition, namespaceCDCDispositionFor(namespace, false, namespace, true),
		"the projection commit marker is the public ADDED transition")
	assert.Equal(t, namespaceCDCRegular, namespaceCDCDispositionFor(nil, false, namespace, true),
		"legacy direct additions retain the projection-readiness gate")
	assert.Equal(t, namespaceCDCRegular, namespaceCDCDispositionFor(namespace, true, namespace, true),
		"ordinary committed updates remain MODIFIED transitions")
	assert.Equal(t, namespaceCDCRegular, namespaceCDCDispositionFor(namespace, false, nil, false),
		"rollback deletes remain governed by the deletion readiness gate")
}

func TestNamespaceCreateRollbackDetachesFromCanceledRequest(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()

	called := false
	err := runNamespaceCreateRollback(requestCtx, context.Canceled, func(rollbackCtx context.Context) error {
		called = true
		require.NoError(t, rollbackCtx.Err())
		return nil
	})

	require.True(t, called)
	require.ErrorIs(t, err, context.Canceled)
}

func TestNamespaceCreateRollbackSurfacesRepairRequired(t *testing.T) {
	err := runNamespaceCreateRollback(context.Background(), context.Canceled, func(context.Context) error {
		return errors.New("cleanup could not be confirmed")
	})

	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, err, context.Canceled)
	var repair *datastore.RepairRequiredError
	require.ErrorAs(t, err, &repair)
	assert.Equal(t, "rollback_create", repair.Step.Action)
	assert.ErrorContains(t, repair.Compensation, "cleanup could not be confirmed")
}

func TestNamespaceDeleteCleanupDetachesFromCanceledRequest(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()

	called := false
	err := runNamespaceDeleteCleanup(requestCtx, func(cleanupCtx context.Context) error {
		called = true
		require.NoError(t, cleanupCtx.Err())
		return nil
	})

	require.True(t, called)
	require.NoError(t, err)
}

func TestNamespaceCreateCommitResolutionConfirmsAmbiguousSuccess(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()
	committedValue := true

	committed, err := runNamespaceCreateCommitResolution(requestCtx, context.DeadlineExceeded, func(resolveCtx context.Context) (*bool, error) {
		require.NoError(t, resolveCtx.Err())
		return &committedValue, nil
	})

	require.NoError(t, err)
	require.True(t, committed)
}

func TestNamespaceCreateInsertResolutionConfirmsStagedRow(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()
	staged := false

	authoritative, err := runNamespaceCreateInsertResolution(requestCtx, "shop", context.DeadlineExceeded, func(resolveCtx context.Context) (*namespaceCreateInsertState, error) {
		require.NoError(t, resolveCtx.Err())
		return &namespaceCreateInsertState{Name: "shop", WatchCommitted: &staged}, nil
	})

	require.NoError(t, err)
	require.True(t, authoritative)
}

func TestNamespaceNameReservationResolutionConfirmsAmbiguousSuccess(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()
	wantUID := gocql.MustRandomUUID()

	reserved, err := runNamespaceNameReservationResolution(requestCtx, "shop", wantUID, context.DeadlineExceeded, func(resolveCtx context.Context) (*gocql.UUID, error) {
		require.NoError(t, resolveCtx.Err())
		return &wantUID, nil
	})

	require.NoError(t, err)
	assert.True(t, reserved)
}

func TestNamespaceNameReservationResolutionRejectsAnotherUID(t *testing.T) {
	wantUID := gocql.MustRandomUUID()
	otherUID := gocql.MustRandomUUID()

	reserved, err := runNamespaceNameReservationResolution(context.Background(), "shop", wantUID, context.DeadlineExceeded, func(context.Context) (*gocql.UUID, error) {
		return &otherUID, nil
	})

	assert.False(t, reserved)
	require.ErrorIs(t, err, datastore.ErrAlreadyExists)
}

func TestNamespaceNameReservationResolutionRequiresRepairWhenUnreadable(t *testing.T) {
	reserved, err := runNamespaceNameReservationResolution(context.Background(), "shop", gocql.MustRandomUUID(), context.DeadlineExceeded, func(context.Context) (*gocql.UUID, error) {
		return nil, errors.New("serial read failed")
	})

	assert.False(t, reserved)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var repair *datastore.RepairRequiredError
	require.ErrorAs(t, err, &repair)
	assert.Equal(t, "confirm_name_reservation", repair.Step.Action)
}

func TestNamespaceCreateInsertResolutionDoesNotClaimAnotherRow(t *testing.T) {
	staged := false
	committed := true
	tests := []*namespaceCreateInsertState{
		nil,
		{Name: "other", WatchCommitted: &staged},
		{Name: "shop", WatchCommitted: &committed},
		{Name: "shop", WatchCommitted: nil},
	}
	for _, state := range tests {
		authoritative, err := runNamespaceCreateInsertResolution(context.Background(), "shop", context.DeadlineExceeded, func(context.Context) (*namespaceCreateInsertState, error) {
			return state, nil
		})
		require.NoError(t, err)
		assert.False(t, authoritative)
	}
}

func TestNamespaceCreateInsertResolutionRequiresRepairWhenUnreadable(t *testing.T) {
	authoritative, err := runNamespaceCreateInsertResolution(context.Background(), "shop", context.DeadlineExceeded, func(context.Context) (*namespaceCreateInsertState, error) {
		return nil, errors.New("serial read failed")
	})

	require.False(t, authoritative)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var repair *datastore.RepairRequiredError
	require.ErrorAs(t, err, &repair)
	assert.Equal(t, "confirm_authoritative_insert", repair.Step.Action)
}

func TestNamespaceCreateCommitResolutionRequiresRepairWhenAmbiguous(t *testing.T) {
	committed, err := runNamespaceCreateCommitResolution(context.Background(), context.DeadlineExceeded, func(context.Context) (*bool, error) {
		return nil, errors.New("marker read failed")
	})

	require.False(t, committed)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var repair *datastore.RepairRequiredError
	require.ErrorAs(t, err, &repair)
	assert.Equal(t, "confirm_watch_commit", repair.Step.Action)
}

func TestNamespaceDeleteCommitResolutionConfirmsAmbiguousSuccess(t *testing.T) {
	requestCtx, cancelRequest := context.WithCancel(context.Background())
	cancelRequest()

	committed, err := runNamespaceDeleteCommitResolution(requestCtx, context.DeadlineExceeded, func(resolveCtx context.Context) (bool, error) {
		require.NoError(t, resolveCtx.Err())
		return false, nil
	})

	require.NoError(t, err)
	require.True(t, committed)
}

func TestNamespaceDeleteCommitResolutionRequiresRepairWhenAmbiguous(t *testing.T) {
	committed, err := runNamespaceDeleteCommitResolution(context.Background(), context.DeadlineExceeded, func(context.Context) (bool, error) {
		return false, errors.New("authoritative read failed")
	})

	require.False(t, committed)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var repair *datastore.RepairRequiredError
	require.ErrorAs(t, err, &repair)
	assert.Equal(t, "confirm_authoritative_delete", repair.Step.Action)
}

func sequenceTestRequest(streamID, name string, at gocql.UUID, progressed chan<- string) namespaceCDCSequenceRequest {
	return namespaceCDCSequenceRequest{
		streamID: streamID,
		cdcTime:  at,
		change: watchjournal.Change{
			StreamID: streamID, Position: at.Bytes(), DeduplicationKey: streamID + ":" + at.String(),
			Name: name, After: []byte(`{"kind":"Namespace"}`), At: at.Time().UTC(),
		},
		markProgress: func(context.Context) error {
			progressed <- name
			return nil
		},
	}
}

func beginSequenceTestGeneration(t *testing.T, sequencer *namespaceCDCSequencer, ctx context.Context, streams []string) {
	t.Helper()
	require.NoError(t, sequencer.BeginGeneration(ctx, time.Now().UTC(), streams))
}

func TestCatalogCDCRejectsMalformedOrUnboundedFramesBeforeProgress(t *testing.T) {
	consumer := &catalogCDCConsumer{kind: "File"}
	for _, change := range []scyllacdc.Change{
		{PreImage: []*scyllacdc.ChangeRow{nil}},
		{PostImage: []*scyllacdc.ChangeRow{{}}},
		{PostImage: make([]*scyllacdc.ChangeRow, catalogCDCMaxRowsPerChange+1)},
	} {
		require.ErrorIs(t, consumer.Consume(t.Context(), change), datastore.ErrNamespaceWatchDiscontinuity)
	}
}

func TestCatalogCDCRetirementPublishesDeletionWithoutCompactionReplay(t *testing.T) {
	retired, invalid := true, false
	live := &productRow{UID: gocql.TimeUUID(), Namespace: "content", Name: "target", Kind: "File", ResourceVersion: "1"}
	next := *live
	next.ResourceVersion = "2"
	deleted := *live
	deleted.TranslationRetired = &retired
	corrupt := *live
	corrupt.TranslationRetired = &invalid
	ownedNext := corrupt
	ownedNext.ResourceVersion = "2"
	for _, test := range []struct {
		name          string
		before, after *productRow
		want          datastore.ResourceWatchEventType
		discontinuity bool
		ownedLive     bool
	}{
		{name: "create", after: live, want: datastore.ResourceWatchAdded},
		{name: "update", before: live, after: &next, want: datastore.ResourceWatchModified},
		{name: "retire", before: live, after: &deleted, want: datastore.ResourceWatchDeleted},
		{name: "compact", before: &deleted},
		{name: "already-retired", before: &deleted, after: &deleted},
		{name: "unpublished-retired", after: &deleted},
		{name: "reversed", before: &deleted, after: live, discontinuity: true},
		{name: "corrupt-before", before: &corrupt, discontinuity: true},
		{name: "corrupt-after", before: live, after: &corrupt, discontinuity: true},
		{name: "owned-live", before: &corrupt, after: &ownedNext, want: datastore.ResourceWatchModified, ownedLive: true},
		{name: "owned-retire", before: &corrupt, after: &deleted, want: datastore.ResourceWatchDeleted, ownedLive: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			beforeLive, afterLive, err := catalogCDCLiveImages(test.before, test.after, test.ownedLive)
			if test.discontinuity {
				require.ErrorIs(t, err, datastore.ErrNamespaceWatchDiscontinuity)
				return
			}
			require.NoError(t, err)
			change := watchjournal.Change{Kind: live.Kind, Namespace: live.Namespace, Name: live.Name}
			if beforeLive {
				change.Before, err = json.Marshal(fromProductRow(test.before))
				require.NoError(t, err)
			}
			if afterLive {
				change.After, err = json.Marshal(fromProductRow(test.after))
				require.NoError(t, err)
			}
			event, published := watchjournal.ClassifyResource(change, nil)
			require.Equal(t, test.want != "", published)
			if published {
				require.Equal(t, test.want, event.Type)
			}
		})
	}
}

func TestCatalogCDCSequencerPublishesWholeFrameBeforeCheckpoint(t *testing.T) {
	store := &sequencerStore{}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.ResourceWatchLease{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"file-stream"})
	require.NoError(t, sequencer.Register(ctx, "file-stream"))
	checkpointed := make(chan struct{}, 1)
	request := namespaceCDCSequenceRequest{
		streamID: "file-stream", cdcTime: gocql.TimeUUID(),
		markProgress: func(context.Context) error {
			store.mu.Lock()
			defer store.mu.Unlock()
			assert.Len(t, store.events, 4, "no source checkpoint may hide unpublished rows at the same CDC position")
			checkpointed <- struct{}{}
			return nil
		},
	}
	for i := range 4 {
		request.changes = append(request.changes, watchjournal.Change{
			Kind: "File", Namespace: "shop", Name: fmt.Sprintf("file-%d", i),
			DeduplicationKey: fmt.Sprintf("frame:file-%d", i),
			After:            json.RawMessage(fmt.Sprintf(`{"UID":"uid-%d","Name":"file-%d","Labels":{"team":"catalog"}}`, i, i)),
			At:               request.cdcTime.Time().UTC(),
		})
	}
	require.NoError(t, sequencer.Submit(ctx, request))
	require.NoError(t, sequencer.Unregister("file-stream"))
	<-checkpointed
	store.mu.Lock()
	require.Equal(t, []string{"file-0", "file-1", "file-2", "file-3"}, store.names)
	store.mu.Unlock()
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func TestCatalogCDCSequencerDoesNotCheckpointPartialFrame(t *testing.T) {
	sentinel := errors.New("journal append failed after one frame row")
	store := &sequencerStore{failAfter: 1, appendErr: sentinel}
	sequencer := newNamespaceCDCSequencer(watchjournal.NewMaterializer(store, watchjournal.MaterializerConfig{}), datastore.ResourceWatchLease{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sequencer.Run(ctx) }()
	beginSequenceTestGeneration(t, sequencer, ctx, []string{"file-stream"})
	require.NoError(t, sequencer.Register(ctx, "file-stream"))
	checkpointed := false
	request := sequenceTestRequest("file-stream", "frame", gocql.TimeUUID(), make(chan string, 1))
	request.markProgress = func(context.Context) error { checkpointed = true; return nil }
	for i := range 4 {
		change := request.change
		change.Kind, change.Name, change.DeduplicationKey = "File", fmt.Sprintf("file-%d", i), fmt.Sprintf("frame:%d", i)
		request.changes = append(request.changes, change)
	}
	require.NoError(t, sequencer.Submit(ctx, request))
	require.ErrorIs(t, <-done, sentinel)
	require.False(t, checkpointed, "every unpublished frame row must remain replayable")
	store.mu.Lock()
	defer store.mu.Unlock()
	require.Equal(t, []string{"file-0"}, store.names)
}
