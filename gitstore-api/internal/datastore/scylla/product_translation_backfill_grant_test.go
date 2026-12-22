// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationBackfillGrantFreezesSourceAndHead(t *testing.T) {
	namespace, err := gocql.RandomUUID()
	require.NoError(t, err)
	uid, err := gocql.RandomUUID()
	require.NoError(t, err)
	old, err := json.Marshal(translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{NamespaceUID: namespace.String()},
	})
	require.NoError(t, err)
	previous := &productRow{
		NamespaceUID: namespace, Namespace: "shop", UID: uid, Shard: productNamespaceShard(uid.String()), Name: "product",
		NamespaceState: "ACTIVE", FenceGeneration: 1,
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		APIVersion:        "catalog.gitstore.dev/v1beta1", Kind: "Product", Generation: 1,
		ResourceVersion: "1", Spec: `{"name":"product"}`, Body: "body",
		TranslationSourceIdentity: string(old),
	}

	operation := uuid.NewString()
	next, grant, err := planProductTranslationBackfill(t.Context(), previous, operation, nil)
	require.NoError(t, err)
	require.Equal(t, previous.ResourceVersion, next.ResourceVersion)
	require.NoError(t, validateProductTranslationBackfillGrant(t.Context(), previous, next, operation, grant))
	foreignHead := &datastore.TranslationTargetFence{
		Target: grant.Future.Target, Token: uuid.NewString(), Phase: datastore.TranslationTargetStable,
	}
	require.True(t, productBackfillHeadSuperseded(foreignHead, grant))
	foreignHead.Token = grant.Future.Token
	require.False(t, productBackfillHeadSuperseded(foreignHead, grant))
	foreignHead.Token = grant.RevocationToken
	require.False(t, productBackfillHeadSuperseded(foreignHead, grant))
	foreignHead.Token = uuid.NewString()
	foreignHead.Target.Name = "other"
	require.False(t, productBackfillHeadSuperseded(foreignHead, grant))
	mutation := productTranslationBackfillMutation(previous, next, grant)
	covered, err := (*scyllaDatastore)(nil).translationTargetMutationPreservesCoverage(t.Context(), mutation)
	require.NoError(t, err)
	require.False(t, covered, "backfill must invalidate coverage even if its owner is malformed")
	intent := productMutationIntent{Operation: "translation-backfill", OperationID: operation, NamespaceUID: namespace, ProductUID: uid}
	require.NoError(t, validateFrozenProductClockMutation(intent, &productParentClockGrant{Epoch: uuid.NewString()}, mutation))
	committed, err := classifyProductTranslationBackfill(previous, previous, next, operation)
	require.NoError(t, err)
	require.False(t, committed)
	committed, err = classifyProductTranslationBackfill(next, previous, next, operation)
	require.NoError(t, err)
	require.True(t, committed)
	cleared := *next
	cleared.MutationOperationID = ""
	committed, err = classifyProductTranslationBackfill(&cleared, previous, next, operation)
	require.NoError(t, err)
	require.True(t, committed)
	foreign := *next
	foreign.MutationOperationID = uuid.NewString()
	_, err = classifyProductTranslationBackfill(&foreign, previous, next, operation)
	require.ErrorIs(t, err, datastore.ErrConflict)
	legacy := *previous
	legacy.TranslationSourceIdentity = ""
	legacyNext, legacyGrant, err := planProductTranslationBackfill(t.Context(), &legacy, operation, nil)
	require.NoError(t, err)
	require.NoError(t, validateProductTranslationBackfillGrant(t.Context(), &legacy, legacyNext, operation, legacyGrant))
	legacyMutation := productTranslationBackfillMutation(&legacy, legacyNext, legacyGrant)
	require.Nil(t, legacyMutation.PreviousIdentity)
	require.NoError(t, validateFrozenProductClockMutation(intent, &productParentClockGrant{Epoch: uuid.NewString()}, legacyMutation))
	intent.Operation = "update"
	require.ErrorIs(t, validateFrozenProductClockMutation(intent, &productParentClockGrant{Epoch: uuid.NewString()}, legacyMutation), datastore.ErrRepairRequired)
	foreign = *next
	foreign.Body = "different"
	_, err = classifyProductTranslationBackfill(&foreign, previous, next, operation)
	require.ErrorIs(t, err, datastore.ErrConflict)

	for _, mutate := range []func(*productTranslationTargetGrant){
		func(g *productTranslationTargetGrant) { g.Intent.ExpectedResourceVersion = "2" },
		func(g *productTranslationTargetGrant) { g.Intent.SourceProof = "{}" },
		func(g *productTranslationTargetGrant) { g.Future.Token = uuid.NewString() },
		func(g *productTranslationTargetGrant) { g.RevocationToken = g.Future.Token },
	} {
		raw, err := json.Marshal(grant)
		require.NoError(t, err)
		var changed productTranslationTargetGrant
		require.NoError(t, json.Unmarshal(raw, &changed))
		mutate(&changed)
		require.ErrorIs(t, validateProductTranslationBackfillGrant(t.Context(), previous, next, operation, &changed), datastore.ErrRepairRequired)
	}
	changed := *previous
	changed.Body = "different"
	require.ErrorIs(t, validateProductTranslationBackfillGrant(t.Context(), &changed, next, operation, grant), datastore.ErrRepairRequired)
	changed = *previous
	changed.NamespaceUID, err = gocql.RandomUUID()
	require.NoError(t, err)
	require.ErrorIs(t, validateProductTranslationBackfillGrant(t.Context(), &changed, next, operation, grant), datastore.ErrRepairRequired)
	changedNext := *next
	changedNext.ResourceVersion = "2"
	require.ErrorIs(t, validateProductTranslationBackfillGrant(t.Context(), previous, &changedNext, operation, grant), datastore.ErrRepairRequired)
	live, err := json.Marshal(translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{NamespaceUID: namespace.String(), WriteToken: uuid.NewString()},
	})
	require.NoError(t, err)
	changed = *previous
	changed.TranslationSourceIdentity = string(live)
	_, _, err = planProductTranslationBackfill(t.Context(), &changed, operation, nil)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)

	before := &datastore.TranslationTargetFence{
		Target: grant.Future.Target, Token: uuid.NewString(), Phase: datastore.TranslationTargetStable,
	}
	next, grant, err = planProductTranslationBackfill(t.Context(), previous, operation, before)
	require.NoError(t, err)
	require.NoError(t, validateProductTranslationBackfillGrant(t.Context(), previous, next, operation, grant))
	foreignHead = datastore.CloneTranslationTargetFence(before)
	require.False(t, productBackfillHeadSuperseded(foreignHead, grant))
	foreignHead.Token = uuid.NewString()
	require.True(t, productBackfillHeadSuperseded(foreignHead, grant))
	grant.Future.Token = before.Token
	require.ErrorIs(t, validateProductTranslationBackfillGrant(t.Context(), previous, next, operation, grant), datastore.ErrRepairRequired)
}

func TestUnownedProductTranslationClockRemainsFailClosed(t *testing.T) {
	mutation := translationTargetMutation{Kind: "Product", Retiring: true, NextIdentity: `{"NamespaceUID":"old-namespace"}`}
	err := (*scyllaDatastore)(nil).recoverProductTranslationClock(t.Context(), mutation)
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	covered, err := (*scyllaDatastore)(nil).translationTargetMutationPreservesCoverage(t.Context(), mutation)
	require.NoError(t, err)
	require.False(t, covered, "an unowned retirement cannot preserve audit coverage")
}
