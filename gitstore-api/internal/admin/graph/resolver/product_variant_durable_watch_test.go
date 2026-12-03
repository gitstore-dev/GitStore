// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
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
