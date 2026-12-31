// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	gsutil "github.com/gitstore-dev/gitstore/api/internal/testutil"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gitstore-dev/gitstore/observability/observabilitytest"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

func TestVariantWatchFailsClosedWithoutJournal(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	r, err := NewResolver(ResolverDeps{Store: store, Logger: zap.NewNop()})
	require.NoError(t, err)
	_, err = r.Subscription().WatchProductVariants(t.Context(), nil, nil, nil)
	require.Error(t, err)
	require.Equal(t, watchjournal.CodeUnavailable, err.(*gqlerror.Error).Extensions["code"])
	_, err = r.Subscription().WatchResources(t.Context(), "ProductVariant", nil, nil, nil)
	require.Error(t, err)
	require.Equal(t, watchjournal.CodeUnavailable, err.(*gqlerror.Error).Extensions["code"])
}

// The typed and generic streams are two projections of one durable record, and
// each lifecycle transition publishes exactly once: termination becomes visible
// as a modification carrying the deletion timestamp, and final removal as a
// deletion.
func TestVariantWatchPublishesTerminationAndRemovalOncePerCommit(t *testing.T) {
	root, source, _, _, _ := variantParentStatusFixture(t)
	store := root.store
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	r, err := NewResolver(repositoryWatchResolverDeps(store, journal))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	namespace := source.Namespace
	typed, err := r.Subscription().WatchProductVariants(ctx, &namespace, nil, nil)
	require.NoError(t, err)
	generic, err := r.Subscription().WatchResources(ctx, "ProductVariant", &namespace, nil, nil)
	require.NoError(t, err)

	lifecycle := store.(datastore.ProductVariantLifecycleStore)
	terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), source.UID, source.ResourceVersion,
		datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
	require.NoError(t, err)

	typedEvent := receiveTypedVariantEvent(t, typed)
	genericEvent := receiveGenericVariantEvent(t, generic)
	assert.Equal(t, model.WatchEventTypeModified, typedEvent.Type)
	require.NotNil(t, typedEvent.ProductVariant)
	assert.Equal(t, source.Name, typedEvent.ProductVariant.Metadata.Name)
	assert.NotNil(t, typedEvent.ProductVariant.Metadata.DeletionTimestamp, "termination is visible in the event")
	assert.Equal(t, terminating.ResourceVersion, typedEvent.ProductVariant.Metadata.ResourceVersion)
	assert.Equal(t, typedEvent.ResourceVersion, genericEvent.ResourceVersion)
	assert.Equal(t, "ProductVariant", genericEvent.Kind)

	// Repeating termination changes nothing and must publish nothing.
	_, err = lifecycle.MarkProductVariantTerminating(t.Context(), source.UID, terminating.ResourceVersion,
		datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
	require.NoError(t, err)
	select {
	case event := <-typed:
		t.Fatalf("a repeated termination published %+v", event)
	case <-time.After(150 * time.Millisecond):
	}

	require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), source.UID, terminating.ResourceVersion))
	assert.Equal(t, model.WatchEventTypeDeleted, receiveTypedVariantEvent(t, typed).Type)
	assert.Equal(t, model.WatchEventTypeDeleted, receiveGenericVariantEvent(t, generic).Type)
}

func receiveTypedVariantEvent(t *testing.T, events <-chan *model.ProductVariantWatchEvent) *model.ProductVariantWatchEvent {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for typed ProductVariant event")
		return nil
	}
}

func receiveGenericVariantEvent(t *testing.T, events <-chan *model.WatchEvent) *model.WatchEvent {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for generic ProductVariant event")
		return nil
	}
}

// ── Cross-API resume, bootstrap/list/drain, relist, revocation, bounds ───────

type variantWatchHarness struct {
	store   datastore.Datastore
	journal datastore.ResourceWatchJournal
	lease   datastore.ResourceWatchLease
	repoUID string
}

func newVariantWatchHarness(t *testing.T) *variantWatchHarness {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	h := &variantWatchHarness{store: store, journal: journal, lease: acquireRepositoryWatchLease(t, journal), repoUID: uuid.NewString()}
	appendRepositoryBookmark(t, journal, h.lease)
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: "shop"}))
	require.NoError(t, store.CreateRepository(t.Context(), &datastore.Repository{UID: h.repoUID, Namespace: "shop", Name: "catalog"}))
	return h
}

func (h *variantWatchHarness) replica(t *testing.T, mutate ...func(*ResolverDeps)) *Resolver {
	t.Helper()
	deps := repositoryWatchResolverDeps(h.store, h.journal)
	for _, m := range mutate {
		m(&deps)
	}
	r, err := NewResolver(deps)
	require.NoError(t, err)
	return r
}

func (h *variantWatchHarness) create(t *testing.T, name string) *datastore.ProductVariant {
	t.Helper()
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: "shop", Name: name, Kind: "ProductVariant",
		APIVersion: "catalog.gitstore.dev/v1beta1", RepositoryID: h.repoUID, ResourceVersion: "1", Generation: 1,
		ProductRefName: "parent", CreationTimestamp: time.Now().UTC(),
		Spec: json.RawMessage(`{"productRef":{"name":"parent"}}`),
	}
	require.NoError(t, h.store.CreateProductVariant(t.Context(), gsutil.ProductVariantSource(variant)))
	return variant
}

// next returns the next non-bookmark typed event.
func nextVariantData(t *testing.T, events <-chan *model.ProductVariantWatchEvent) *model.ProductVariantWatchEvent {
	t.Helper()
	for {
		event := receiveTypedVariantEvent(t, events)
		if event.Type != model.WatchEventTypeBookmark {
			return event
		}
	}
}

func expectNoVariantEvent(t *testing.T, events <-chan *model.ProductVariantWatchEvent) {
	t.Helper()
	select {
	case event, ok := <-events:
		if ok && event.Type != model.WatchEventTypeBookmark {
			t.Fatalf("unexpected ProductVariant event %+v", event)
		}
	case <-time.After(150 * time.Millisecond):
	}
}

// A cursor handed out by one API replica resumes on another replica and on
// the other watch surface: the journal, not the process, defines continuity,
// and events committed while disconnected are replayed exactly once.
func TestVariantWatchCursorResumesAcrossReplicasAndSurfaces(t *testing.T) {
	h := newVariantWatchHarness(t)
	replicaA, replicaB := h.replica(t), h.replica(t)
	namespace := "shop"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bootstrap := watchjournal.BootstrapCursor
	live, err := replicaA.Subscription().WatchProductVariants(ctx, &namespace, nil, &bootstrap)
	require.NoError(t, err)

	h.create(t, "first")
	first := nextVariantData(t, live)
	require.Equal(t, "first", first.Name)
	cancel() // replica A's client disconnects holding first.ResourceVersion

	h.create(t, "second")
	h.create(t, "third")

	resumeCtx, resumeCancel := context.WithCancel(t.Context())
	defer resumeCancel()
	cursor := first.ResourceVersion
	typed, err := replicaB.Subscription().WatchProductVariants(resumeCtx, &namespace, nil, &cursor)
	require.NoError(t, err)
	generic, err := replicaB.Subscription().WatchResources(resumeCtx, "ProductVariant", &namespace, nil, &cursor)
	require.NoError(t, err)
	var typedVersions []string
	for _, want := range []string{"second", "third"} {
		event := nextVariantData(t, typed)
		assert.Equal(t, want, event.Name)
		assert.Equal(t, model.WatchEventTypeAdded, event.Type)
		typedVersions = append(typedVersions, event.ResourceVersion)
		genericEvent := receiveGenericVariantEvent(t, generic)
		for genericEvent.Type == model.WatchEventTypeBookmark {
			genericEvent = receiveGenericVariantEvent(t, generic)
		}
		assert.Equal(t, event.ResourceVersion, genericEvent.ResourceVersion, "typed and generic cursors are interchangeable")
		assert.Equal(t, "ProductVariant", genericEvent.Kind)
	}
	assert.NotEqual(t, typedVersions[0], typedVersions[1])
	expectNoVariantEvent(t, typed)
	assert.NotContains(t, typedVersions, first.ResourceVersion, "the acknowledged event is not replayed")
}

// Bootstrap yields a bookmark and no history; the client lists current state
// through bounded pages, then resumes from the bookmark cursor, so objects
// created between the bookmark and the end of the drain are neither lost nor
// duplicated beyond the documented at-least-once overlap with the list.
func TestVariantWatchBootstrapListDrainThenResume(t *testing.T) {
	h := newVariantWatchHarness(t)
	for i := range 5 {
		h.create(t, fmt.Sprintf("existing-%d", i))
	}
	replica := h.replica(t)
	namespace := "shop"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	bootstrap := watchjournal.BootstrapCursor
	typed, err := replica.Subscription().WatchProductVariants(ctx, &namespace, nil, &bootstrap)
	require.NoError(t, err)
	bookmark := receiveTypedVariantEvent(t, typed)
	require.Equal(t, model.WatchEventTypeBookmark, bookmark.Type)
	assert.Nil(t, bookmark.ProductVariant)
	expectNoVariantEvent(t, typed) // bootstrap never replays pre-existing history

	// Writes racing the list land after the bookmark.
	racing := h.create(t, "racing")

	pages := h.store.(datastore.ProductVariantPageStore)
	listed := map[string]bool{}
	cursor, pageCount := "", 0
	for {
		page, err := pages.ListProductVariantMetadata(t.Context(), namespace, datastore.PageParams{First: 2, After: cursor})
		require.NoError(t, err)
		require.LessOrEqual(t, len(page.Items), 2, "a page never exceeds the requested bound")
		for _, item := range page.Items {
			require.False(t, listed[item.UID], "drain must not repeat an item")
			listed[item.UID] = true
		}
		pageCount++
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
		require.Less(t, pageCount, 10, "drain must terminate")
	}
	assert.Len(t, listed, 6)
	assert.True(t, listed[racing.UID])
	assert.GreaterOrEqual(t, pageCount, 3)

	// The live stream also carries the racing write, then a different replica
	// resumes from the bookmark and sees it too (list overlap is idempotent).
	assert.Equal(t, "racing", nextVariantData(t, typed).Name)
	other := h.replica(t)
	resume := bookmark.ResourceVersion
	resumed, err := other.Subscription().WatchProductVariants(ctx, &namespace, nil, &resume)
	require.NoError(t, err)
	assert.Equal(t, "racing", nextVariantData(t, resumed).Name)
	expectNoVariantEvent(t, resumed)
}

// Continuity that cannot be proven fails with WATCH_EXPIRED on both surfaces
// and increments the expiry metric; the documented recovery is a fresh
// bootstrap, which succeeds.
func TestVariantWatchExplicitRelistRecovery(t *testing.T) {
	h := newVariantWatchHarness(t)
	registry := prometheus.NewRegistry()
	metrics, err := watchjournal.NewMetrics(observabilitytest.Meter(t, registry, "gitstore/watchjournal"))
	require.NoError(t, err)
	replica := h.replica(t, func(d *ResolverDeps) { d.NamespaceMetrics = metrics })
	h.create(t, "present")
	bounds, err := h.journal.Bounds(t.Context())
	require.NoError(t, err)
	ahead := watchjournal.EncodeCursor(bounds.Epoch, bounds.HighWater+1000)
	foreignEpoch := watchjournal.EncodeCursor(uuid.NewString(), 1)
	namespace := "shop"
	cases := map[string]struct {
		cursor string
		reason string
	}{
		"garbage":      {"not-a-cursor", "INVALID_CURSOR"},
		"ahead":        {ahead, "INVALID_CURSOR"},
		"foreignEpoch": {foreignEpoch, "EPOCH_MISMATCH"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			cursor := tc.cursor
			_, err := replica.Subscription().WatchProductVariants(t.Context(), &namespace, nil, &cursor)
			require.Error(t, err)
			assert.Equal(t, watchjournal.CodeExpired, err.(*gqlerror.Error).Extensions["code"])
			assert.Equal(t, tc.reason, err.(*gqlerror.Error).Extensions["reason"])
			assert.False(t, strings.Contains(err.Error(), tc.cursor), "the error must not echo the cursor")
			_, err = replica.Subscription().WatchResources(t.Context(), "ProductVariant", &namespace, nil, &cursor)
			require.Error(t, err)
			assert.Equal(t, watchjournal.CodeExpired, err.(*gqlerror.Error).Extensions["code"])
		})
	}
	require.NoError(t, testutil.GatherAndCompare(registry, strings.NewReader(`
# HELP gitstore_resource_watch_expired_total Resource watches terminated because continuity was not provable.
# TYPE gitstore_resource_watch_expired_total counter
gitstore_resource_watch_expired_total{reason="EPOCH_MISMATCH"} 2
gitstore_resource_watch_expired_total{reason="INVALID_CURSOR"} 4
`), "gitstore_resource_watch_expired_total"))

	// Recovery: bootstrap, no error.
	bootstrap := watchjournal.BootstrapCursor
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events, err := replica.Subscription().WatchProductVariants(ctx, &namespace, nil, &bootstrap)
	require.NoError(t, err)
	assert.Equal(t, model.WatchEventTypeBookmark, receiveTypedVariantEvent(t, events).Type)
}

// A resume further behind than the configured replay bound is refused instead
// of streaming an unbounded backlog; resume inside the bound drains in order
// across multiple read batches.
func TestVariantWatchReplayIsBounded(t *testing.T) {
	h := newVariantWatchHarness(t)
	namespace := "shop"
	small := func(d *ResolverDeps) {
		d.NamespaceWatch.Read.BatchSize = 2
		d.NamespaceWatch.Read.MaxReplayEvents = 4
	}
	replica := h.replica(t, small)
	bounds, err := h.journal.Bounds(t.Context())
	require.NoError(t, err)
	start := watchjournal.EncodeCursor(bounds.Epoch, bounds.HighWater)
	for i := range 4 {
		h.create(t, fmt.Sprintf("v%d", i))
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	typed, err := replica.Subscription().WatchProductVariants(ctx, &namespace, nil, &start)
	require.NoError(t, err)
	for i := range 4 {
		assert.Equal(t, fmt.Sprintf("v%d", i), nextVariantData(t, typed).Name)
	}
	expectNoVariantEvent(t, typed)

	h.create(t, "v4")
	_, err = replica.Subscription().WatchProductVariants(t.Context(), &namespace, nil, &start)
	require.Error(t, err)
	assert.Equal(t, watchjournal.CodeExpired, err.(*gqlerror.Error).Extensions["code"])
	assert.Equal(t, "REPLAY_LIMIT", err.(*gqlerror.Error).Extensions["reason"])
	_, err = replica.Subscription().WatchResources(t.Context(), "ProductVariant", &namespace, nil, &start)
	require.Error(t, err)
	assert.Equal(t, "REPLAY_LIMIT", err.(*gqlerror.Error).Extensions["reason"])

	// List pages are clamped regardless of the requested size.
	bounded, err := datastore.PageParams{First: datastore.MaxProductPageSize * 10}.BoundedProductVariantPage()
	require.NoError(t, err)
	assert.Equal(t, datastore.MaxProductPageSize, bounded.First)
	_, err = datastore.PageParams{First: 1, Last: 1}.BoundedProductVariantPage()
	require.Error(t, err)
}

type variantWatchProvider struct {
	revoked atomic.Bool
	actions chan string
}

func (*variantWatchProvider) Name() string { return "opa" }
func (p *variantWatchProvider) Authorize(_ context.Context, _ *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	select {
	case p.actions <- action + "@" + fmt.Sprint(resource.Attrs["namespace"]):
	default:
	}
	if p.revoked.Load() {
		return auth.Deny("opa", "revoked"), nil
	}
	return auth.Allow("opa", "allowed"), nil
}

// Authorization is rechecked per delivered event under the canonical
// productVariant.watch action, so a reconnect with a valid cursor after
// revocation replays nothing, on both surfaces.
func TestVariantWatchRevokedReconnectDeliversNothing(t *testing.T) {
	h := newVariantWatchHarness(t)
	provider := &variantWatchProvider{actions: make(chan string, 16)}
	replica := h.replica(t, func(d *ResolverDeps) {
		d.Registry = auth.NewProviderRegistry(nil, provider, nil)
	})
	namespace := "shop"
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
	ctx, cancel := context.WithCancel(auth.ContextWithPrincipal(t.Context(), principal))
	defer cancel()
	bootstrap := watchjournal.BootstrapCursor
	live, err := replica.Subscription().WatchProductVariants(ctx, &namespace, nil, &bootstrap)
	require.NoError(t, err)
	h.create(t, "visible")
	first := nextVariantData(t, live)
	assert.Equal(t, "visible", first.Name)
	select {
	case action := <-provider.actions:
		assert.Equal(t, "productVariant.watch@shop", action)
	case <-time.After(time.Second):
		t.Fatal("watch delivery was not authorized")
	}

	provider.revoked.Store(true)
	h.create(t, "hidden")
	cursor := first.ResourceVersion
	typed, err := replica.Subscription().WatchProductVariants(ctx, &namespace, nil, &cursor)
	require.NoError(t, err)
	generic, err := replica.Subscription().WatchResources(ctx, "ProductVariant", &namespace, nil, &cursor)
	require.NoError(t, err)
	select {
	case event, ok := <-typed:
		require.False(t, ok, "revoked reconnect leaked %+v", event)
	case <-time.After(3 * time.Second):
		t.Fatal("typed watch stayed open after revocation")
	}
	select {
	case event, ok := <-generic:
		require.False(t, ok, "revoked reconnect leaked %+v", event)
	case <-time.After(3 * time.Second):
		t.Fatal("generic watch stayed open after revocation")
	}
}
