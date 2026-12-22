// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductTranslationTargetGrantRejectsChangedProof(t *testing.T) {
	namespace, uid, token := uuid.NewString(), uuid.NewString(), uuid.NewString()
	target := datastore.TranslationTargetKey{NamespaceUID: namespace, APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", Name: "parent"}
	created := time.Now().UTC().Truncate(time.Millisecond)
	source, err := json.Marshal(translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
		NamespaceUID: namespace, WriteToken: token, ContentDigest: "before",
	}})
	require.NoError(t, err)
	identity := string(source)
	proof, err := json.Marshal(translationTargetSourceProof{Namespace: "shop", PreviousIdentity: &identity})
	require.NoError(t, err)
	before := &datastore.TranslationTargetFence{
		Target: target, Token: token, Phase: datastore.TranslationTargetStable, CreationTimestamp: created,
		Evidence: &catalog.TranslationTargetEvidence{
			APIVersion: target.APIVersion, Kind: target.Kind, Namespace: "shop", Name: target.Name,
			UID: uid, Generation: 1, ResourceVersion: "1", ContentDigest: "before",
		},
	}

	intent := datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), PreviousUID: uid, NextUID: uid, ExpectedResourceVersion: "1",
		SourceDigest: "after", SourceProof: string(proof), CreationTimestamp: created,
	}
	future, err := datastore.PlanTranslationTargetWrite(before, target, intent, token)
	require.NoError(t, err)
	grant := &productTranslationTargetGrant{Before: before, Intent: intent, Future: future, RevocationToken: uuid.NewString()}
	require.NoError(t, validateProductTranslationTargetGrant(grant, identity))
	for _, mutate := range []func(*productTranslationTargetGrant){
		func(g *productTranslationTargetGrant) { g.RevocationToken = token },
		func(g *productTranslationTargetGrant) { g.Future.Phase = datastore.TranslationTargetStable },
		func(g *productTranslationTargetGrant) { g.Before.Target.NamespaceUID = uuid.NewString() },
		func(g *productTranslationTargetGrant) { g.Intent.NextUID = uuid.NewString() },
	} {
		raw, err := json.Marshal(grant)
		require.NoError(t, err)
		var changed productTranslationTargetGrant
		require.NoError(t, json.Unmarshal(raw, &changed))
		mutate(&changed)
		require.ErrorIs(t, validateProductTranslationTargetGrant(&changed, identity), datastore.ErrRepairRequired)
	}
}

func TestProductTranslationClockOperationRequiresFrozenOwner(t *testing.T) {
	operation, parent := uuid.NewString(), uuid.NewString()
	source, err := json.Marshal(translationTargetSourceRecord{MutationID: operation})
	require.NoError(t, err)
	mutation := translationTargetMutation{NextIdentity: string(source)}
	require.Equal(t, operation, productTranslationClockOperation(mutation))
	mutation.ParentStatusOperation = parent
	require.Equal(t, parent, productTranslationClockOperation(mutation))
	mutation.ParentStatusOperation = "invalid"
	require.Empty(t, productTranslationClockOperation(mutation))
	mutation.ParentStatusOperation = ""
	for _, invalid := range []string{"", "{}", `{"MutationID":"bad"}`, `{"MutationID":"00000000-0000-0000-0000-000000000000"}`} {
		mutation.NextIdentity = invalid
		require.Empty(t, productTranslationClockOperation(mutation))
		require.ErrorIs(t, (&scyllaDatastore{}).recoverProductTranslationClock(t.Context(), mutation), datastore.ErrProjectionNotReady)
	}
}

func TestFrozenProductClockAcceptsUnchangedParentLifecycleSource(t *testing.T) {
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	source, err := json.Marshal(translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{NamespaceUID: key.NamespaceUID},
		MutationID:                      uuid.NewString(),
	})
	require.NoError(t, err)
	parent := productVariantParentMutationIntent{
		Key: key, OperationID: uuid.NewString(), Namespace: "shop", Name: "parent",
		CreationTimestamp: time.Now().UTC(), SourceIdentity: string(source),
	}
	intent := productMutationIntent{
		Operation: "update", OperationID: parent.OperationID, NamespaceUID: mustParseUUID(key.NamespaceUID), ProductUID: mustParseUUID(key.ProductUID),
	}
	grant := &productParentClockGrant{Epoch: uuid.NewString()}
	mutation := parent.mutation()
	require.NoError(t, validateFrozenProductClockMutation(intent, grant, mutation))
	mutation.ParentStatusOperation = uuid.NewString()
	require.ErrorIs(t, validateFrozenProductClockMutation(intent, grant, mutation), datastore.ErrRepairRequired)
	mutation.ParentStatusOperation = ""
	require.ErrorIs(t, validateFrozenProductClockMutation(intent, grant, mutation), datastore.ErrRepairRequired)
	mutation = parent.mutation()
	mutation.NextIdentity = `{"NamespaceUID":"` + key.NamespaceUID + `"}`
	require.ErrorIs(t, validateFrozenProductClockMutation(intent, grant, mutation), datastore.ErrRepairRequired)
	mutation = parent.mutation()
	intent.Operation = "update-status"
	require.ErrorIs(t, validateFrozenProductClockMutation(intent, grant, mutation), datastore.ErrRepairRequired)
}
