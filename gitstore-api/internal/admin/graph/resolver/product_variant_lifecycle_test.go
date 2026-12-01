// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const variantCompletionMutation = `mutation($input: CompleteProductVariantDeletionInput!) {
	result: completeProductVariantDeletion(input: $input) { id }
}`

type denyVariantPurge struct{ auth.AuthZProvider }

func (p denyVariantPurge) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if action == auth.ActionProductVariantPurge {
		return auth.Decision{Outcome: auth.OutcomeDeny}, nil
	}
	return p.AuthZProvider.Authorize(ctx, principal, action, resource)
}

type variantDeletionUnsupportedStore struct{ datastore.Datastore }

func variantCompletionInput(source *datastore.ProductVariant) map[string]any {
	return map[string]any{"id": mustEncodeNodeID(nodeKindProductVariant, source.UID), "namespace": source.Namespace,
		"name": source.Name, "resourceVersion": source.ResourceVersion}
}

func TestVariantCompletionRemovesExactGuardedIncarnationThroughLiveSchema(t *testing.T) {
	root, source, parent, _, _ := variantParentStatusFixture(t)
	source, err := root.store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(t.Context(),
		source.UID, source.ResourceVersion, datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
	require.NoError(t, err)
	recorder := testutil.NewAllowAllAuthZ()
	root.registry = auth.NewProviderRegistry(nil, recorder, nil)
	data, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantCompletionMutation, variantCompletionInput(source))
	require.Empty(t, rejected)
	require.Equal(t, mustEncodeNodeID(nodeKindProductVariant, source.UID), data["result"]["id"])
	_, err = root.store.GetProductVariant(t.Context(), source.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	_, err = root.store.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	namespace, err := root.store.GetNamespaceByName(t.Context(), source.Namespace)
	require.NoError(t, err)
	head, err := root.store.(datastore.ProductVariantRelationStore).GetProductVariantRelationHead(t.Context(),
		datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID})
	require.NoError(t, err)
	require.Zero(t, head.BlockingCount)
	found := false
	for _, call := range recorder.Calls {
		if call.Action == auth.ActionProductVariantPurge {
			found = true
			require.Equal(t, source.Name, call.Resource.Name)
			require.Equal(t, source.Namespace, call.Resource.Attrs["namespace"])
		}
	}
	require.True(t, found, "completion must require purge rather than status-write authority")
}

func TestVariantCompletionRefusalsPreserveSourceAndRelationship(t *testing.T) {
	for _, mode := range []string{"not-terminating", "id", "kind", "namespace", "name", "resourceVersion", "denied", "unsupported"} {
		t.Run(mode, func(t *testing.T) {
			root, source, _, _, _ := variantParentStatusFixture(t)
			if mode != "not-terminating" {
				var err error
				source, err = root.store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(t.Context(),
					source.UID, source.ResourceVersion, "", time.Now())
				require.NoError(t, err)
			}
			store := root.store
			input := variantCompletionInput(source)
			switch mode {
			case "id":
				input["id"] = mustEncodeNodeID(nodeKindProductVariant, uuid.NewString())
			case "kind":
				input["id"] = mustEncodeNodeID(nodeKindProduct, source.UID)
			case "namespace":
				input[mode] = "another-namespace"
			case "name":
				input[mode] = "another-variant"
			case "resourceVersion":
				input[mode] = "stale-version"
			case "denied":
				root.registry = auth.NewProviderRegistry(nil, denyVariantPurge{testutil.NewAllowAllAuthZ()}, nil)
			case "unsupported":
				root.store = variantDeletionUnsupportedStore{store}
			}
			before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantCompletionMutation, input)
			require.NotEmpty(t, rejected)
			current, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, source, current)
			after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			require.Equal(t, before, after, "refused completion published an event")
		})
	}
}

func TestVariantCompletionPreservesForeignFinalizers(t *testing.T) {
	root, source, _, _ := variantPricingStatusFixture(t, projectedPricingFixture, func(source *datastore.ProductVariant) {
		source.CreationTimestamp = time.Now().UTC()
		source.Finalizers = []string{"example.dev/cleanup"}
	})
	source, err := root.store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(t.Context(),
		source.UID, source.ResourceVersion, "", time.Now())
	require.NoError(t, err)
	_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantCompletionMutation, variantCompletionInput(source))
	require.NotEmpty(t, rejected)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current)
}

func TestVariantTerminationIsVisibleRepeatableAndForbidsOrdinaryUpdates(t *testing.T) {
	root, source, _, _, _ := variantParentStatusFixture(t)
	lifecycle := root.store.(datastore.ProductVariantLifecycleStore)
	at := time.Now().UTC().Truncate(time.Millisecond)
	first, err := lifecycle.MarkProductVariantTerminating(t.Context(), source.UID, source.ResourceVersion,
		datastore.ProductVariantForegroundDeletionFinalizer, at)
	require.NoError(t, err)
	require.NotNil(t, first.DeletionTimestamp, "termination is visible with a deletion timestamp")
	require.Contains(t, first.Finalizers, datastore.ProductVariantForegroundDeletionFinalizer)

	// A repeated request resumes the same workflow without a new version or event.
	before, err := root.store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	again, err := lifecycle.MarkProductVariantTerminating(t.Context(), source.UID, first.ResourceVersion,
		datastore.ProductVariantForegroundDeletionFinalizer, at.Add(time.Hour))
	require.NoError(t, err)
	require.Equal(t, first.ResourceVersion, again.ResourceVersion)
	require.Equal(t, first.DeletionTimestamp, again.DeletionTimestamp)
	after, err := root.store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, before, after, "a repeated termination must not publish")

	// A stale version never restarts termination, and ordinary updates are refused.
	_, err = lifecycle.MarkProductVariantTerminating(t.Context(), source.UID, "stale-version",
		datastore.ProductVariantForegroundDeletionFinalizer, at)
	require.ErrorIs(t, err, datastore.ErrConflict)
	candidate := *again
	candidate.Body, candidate.ResourceVersion = "changed while terminating", "99"
	require.ErrorIs(t, root.store.UpdateProductVariant(t.Context(), &candidate, again.ResourceVersion), datastore.ErrConflict)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, again, current, "a refused update must leave the terminating variant unchanged")
}
