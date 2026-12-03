// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantParentStatusPreflight(t *testing.T) {
	native := &scyllaDatastore{}
	_, err := native.prepareProductVariantParentStatus(t.Context(), nil, nil)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = native.prepareProductVariantParentStatus(ctx, &datastore.Product{}, &datastore.Product{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestProductVariantParentStatusOwnerValidation(t *testing.T) {
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	proof, err := json.Marshal(translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
		NamespaceUID: key.NamespaceUID,
	}})
	require.NoError(t, err)
	intent := productVariantParentMutationIntent{
		Key: key, OperationID: uuid.NewString(), Namespace: "shop", Name: "parent", CreationTimestamp: time.Now().UTC(),
		ExpectedVersion: "7", NextVersion: "8", PreviousDigest: strings.Repeat("a", 64), NextDigest: strings.Repeat("b", 64),
		SourceIdentity: string(proof), PreviousPhase: datastore.ProductVariantRelationStable,
	}
	for _, state := range []string{"valid", "retiring metadata", "foreign scope", "foreign owner", "invalid version", "wrong phase", "wrong kind", "retirement", "changed proof", "unknown intent"} {
		t.Run(state, func(t *testing.T) {
			owner := intent.mutation()
			switch state {
			case "foreign scope":
				owner.NamespaceUID = uuid.NewString()
			case "foreign owner":
				owner.ParentStatusOperation = "unbounded-operation"
			case "invalid version":
				changed := intent
				changed.NextVersion = "9"
				head := &datastore.ProductVariantRelationHead{Key: key, Phase: productVariantRelationParentStatus,
					ResourceVersion: "7", OperationID: intent.OperationID}
				head.Intent, err = json.Marshal(changed)
				require.NoError(t, err)
				_, err = decodeProductVariantParentMutation(head)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				return
			case "wrong phase":
				changed := intent
				changed.PreviousPhase = datastore.ProductVariantRelationRemoved
				head := &datastore.ProductVariantRelationHead{Key: key, Phase: productVariantRelationParentStatus,
					ResourceVersion: "7", OperationID: intent.OperationID}
				head.Intent, err = json.Marshal(changed)
				require.NoError(t, err)
				_, err = decodeProductVariantParentMutation(head)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				return
			case "wrong kind":
				owner.Kind = "Collection"
			case "retirement":
				owner.ParentUpdateOperation, owner.ParentStatusOperation = owner.ParentStatusOperation, ""
				owner.NextIdentity = `{"NamespaceUID":"` + key.NamespaceUID + `","MutationID":"other"}`
				owner.Retiring = true
			case "retiring metadata":
				owner.Retiring = true
			case "changed proof":
				owner.NextIdentity = `{"NamespaceUID":"` + key.NamespaceUID + `","MutationID":"other"}`
			case "unknown intent":
				head := &datastore.ProductVariantRelationHead{Key: key, Phase: productVariantRelationParentStatus,
					ResourceVersion: "7", OperationID: intent.OperationID}
				raw, err := json.Marshal(intent)
				require.NoError(t, err)
				head.Intent = json.RawMessage(strings.TrimSuffix(string(raw), "}") + `,"Unknown":true}`)
				_, err = decodeProductVariantParentMutation(head)
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				return
			}
			raw, err := json.Marshal(owner)
			require.NoError(t, err)
			_, err = decodeTranslationTargetMutation(intent.Namespace, string(raw))
			if state == "valid" || state == "retiring metadata" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}

		})
	}
}

func TestProductVariantParentRemovalPreflight(t *testing.T) {
	native := &scyllaDatastore{}
	_, err := native.prepareProductVariantParentRemoval(t.Context(), nil)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	_, err = native.prepareProductVariantParentRemoval(t.Context(), &datastore.Product{})
	require.ErrorIs(t, err, datastore.ErrConflict)
	when := time.Now().UTC()
	_, err = native.prepareProductVariantParentRemoval(t.Context(), &datastore.Product{
		DeletionTimestamp: &when, Finalizers: []string{"test/retained"},
	})
	require.ErrorIs(t, err, datastore.ErrConflict)
	applied, err := native.compareProductVariantParentRemoval(t.Context(), nil, nil)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	require.False(t, applied)
}

func TestProductVariantParentRemovalPhaseProof(t *testing.T) {
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	valid := productVariantParentMutationIntent{
		Key: key, OperationID: uuid.NewString(), Namespace: "shop", Name: "parent", CreationTimestamp: time.Now().UTC(),
		ExpectedVersion: "7", NextVersion: "7", PreviousDigest: strings.Repeat("a", 64), NextDigest: strings.Repeat("a", 64),
		SourceIdentity: `{"NamespaceUID":"` + key.NamespaceUID + `"}`, PreviousPhase: datastore.ProductVariantRelationTerminating,
		NextPhase: datastore.ProductVariantRelationRemoved,
	}
	for _, change := range []string{"valid", "active", "advanced version", "changed envelope", "blocking count", "uncovered", "metadata phase", "source DTO only"} {
		t.Run(change, func(t *testing.T) {
			intent := valid
			head := &datastore.ProductVariantRelationHead{
				Key: key, Epoch: 3, Phase: productVariantRelationParentRemove, ResourceVersion: "7", OperationID: intent.OperationID,
				CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing,
			}
			switch change {
			case "active":
				intent.PreviousPhase = datastore.ProductVariantRelationStable
			case "advanced version":
				intent.NextVersion = "8"
			case "changed envelope":
				intent.NextDigest = strings.Repeat("b", 64)
			case "blocking count":
				head.BlockingCount = 1
			case "uncovered":
				head.CoverageEpoch = ""
			case "metadata phase":
				head.Phase = productVariantRelationParentLifecycle
			}
			var err error
			head.Intent, err = json.Marshal(intent)
			require.NoError(t, err)
			if change == "source DTO only" {
				native := &scyllaDatastore{}
				require.ErrorIs(t, native.finishProductVariantParentMutation(t.Context(), head, &datastore.Product{}), datastore.ErrRepairRequired)
				return
			}
			_, err = decodeProductVariantParentMutation(head)
			if change == "valid" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
		})
	}
}

func TestProductVariantParentUpdatePreflight(t *testing.T) {
	native := &scyllaDatastore{}
	_, err := native.prepareProductVariantParentUpdate(t.Context(), nil, nil)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = native.prepareProductVariantParentUpdate(ctx, &datastore.Product{}, &datastore.Product{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestProductVariantParentUpdateGrantScope(t *testing.T) {
	namespace := uuid.NewString()
	previous := `{"NamespaceUID":"` + namespace + `","MutationID":"previous"}`
	next := `{"NamespaceUID":"` + namespace + `","ContentDigest":"next","MutationID":"next"}`
	valid := translationTargetMutation{NamespaceUID: namespace, Namespace: "shop", Kind: "Product", Name: "parent",
		UID: uuid.NewString(), CreationTimestamp: time.Now().UTC(), PreviousIdentity: &previous, NextIdentity: next,
		ParentUpdateOperation: uuid.NewString()}
	for _, change := range []string{"valid", "status and update", "same identity", "creating", "retiring", "wrong kind", "invalid operation", "wrong incarnation"} {
		t.Run(change, func(t *testing.T) {
			mutation := valid
			switch change {
			case "status and update":
				mutation.ParentStatusOperation = mutation.ParentUpdateOperation
			case "same identity":
				mutation.NextIdentity = previous
			case "creating":
				mutation.Creating = true
			case "retiring":
				mutation.Retiring = true
			case "wrong kind":
				mutation.Kind = "Collection"
			case "invalid operation":
				mutation.ParentUpdateOperation = "invalid"
			case "wrong incarnation":
				mutation.NamespaceUID = uuid.NewString()
			}
			raw, err := json.Marshal(mutation)
			require.NoError(t, err)
			_, err = decodeTranslationTargetMutation("shop", string(raw))
			if change == "valid" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
		})
	}
}

func TestProductVariantParentUpdateRetainedDigestPreflight(t *testing.T) {
	namespace := uuid.NewString()
	candidate := &datastore.Product{UID: uuid.NewString(), Namespace: "shop", Name: "parent",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "8", Generation: 4,
		CreationTimestamp: time.Now().UTC(), Spec: json.RawMessage(`{"title":"Parent"}`)}
	digest, err := productVariantParentStatusDigest(candidate)
	require.NoError(t, err)
	intent := productVariantParentMutationIntent{
		Key:         datastore.ProductVariantRelationKey{NamespaceUID: namespace, ProductUID: candidate.UID},
		OperationID: uuid.NewString(), Namespace: candidate.Namespace, Name: candidate.Name,
		CreationTimestamp: candidate.CreationTimestamp, ExpectedVersion: "7", NextVersion: "8",
		PreviousDigest: strings.Repeat("a", 64), NextDigest: digest, PreviousPhase: datastore.ProductVariantRelationStable,
		SourceIdentity:     `{"NamespaceUID":"` + namespace + `"}`,
		NextSourceIdentity: `{"NamespaceUID":"` + namespace + `","ContentDigest":"not-the-candidate","MutationID":"` + uuid.NewString() + `"}`,
	}
	head := &datastore.ProductVariantRelationHead{Key: intent.Key, Epoch: 2, Phase: productVariantRelationParentUpdate,
		ResourceVersion: "7", OperationID: intent.OperationID}
	head.Intent, err = json.Marshal(intent)
	require.NoError(t, err)
	native := &scyllaDatastore{}
	applied, err := native.compareProductVariantParentUpdate(t.Context(), head, candidate)
	require.ErrorIs(t, err, datastore.ErrRepairRequired, "corrupt retained content evidence must refuse before acquiring a Translation clock")
	require.False(t, applied)
}

func TestProductVariantParentTerminationPreflight(t *testing.T) {
	native := &scyllaDatastore{}
	_, err := native.prepareProductVariantParentTermination(t.Context(), nil, nil)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = native.prepareProductVariantParentTermination(ctx, &datastore.Product{}, &datastore.Product{})
	require.ErrorIs(t, err, context.Canceled)
}

func TestProductVariantParentLifecyclePhaseProof(t *testing.T) {
	source := &datastore.Product{UID: uuid.NewString(), Namespace: "shop", Name: "parent",
		ResourceVersion: "8", CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond)}
	digest, err := productVariantParentStatusDigest(source)
	require.NoError(t, err)
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: source.UID}
	valid := productVariantParentMutationIntent{
		Key: key, OperationID: uuid.NewString(), Namespace: source.Namespace, Name: source.Name,
		CreationTimestamp: source.CreationTimestamp, ExpectedVersion: "7", NextVersion: "8",
		PreviousDigest: strings.Repeat("a", 64), NextDigest: digest, PreviousPhase: datastore.ProductVariantRelationStable,
		NextPhase: datastore.ProductVariantRelationTerminating, SourceIdentity: `{"NamespaceUID":"` + key.NamespaceUID + `"}`,
	}
	for _, state := range []string{"valid", "removal", "revival", "missing phase", "status phase", "false completion", "wrong writer"} {
		t.Run(state, func(t *testing.T) {
			intent := valid
			head := &datastore.ProductVariantRelationHead{Key: key, Epoch: 2, Phase: productVariantRelationParentLifecycle,
				ResourceVersion: "7", OperationID: valid.OperationID}
			switch state {
			case "removal":
				intent.NextPhase = datastore.ProductVariantRelationRemoved
			case "revival":
				intent.NextPhase = datastore.ProductVariantRelationStable
			case "missing phase":
				intent.NextPhase = ""
			case "status phase":
				head.Phase = productVariantRelationParentStatus
			case "wrong writer":
				head.Phase, intent.NextPhase = productVariantRelationParentStatus, ""
			}
			head.Intent, err = json.Marshal(intent)
			require.NoError(t, err)
			if state == "false completion" {
				native := &scyllaDatastore{}
				err := native.finishProductVariantParentMutation(t.Context(), head, source)
				require.ErrorIs(t, err, datastore.ErrRepairRequired, "an active source cannot certify a terminating head")
				return
			}
			if state == "wrong writer" {
				native := &scyllaDatastore{}
				applied, err := native.compareProductVariantParentTermination(t.Context(), head, source)
				require.ErrorIs(t, err, datastore.ErrRepairRequired, "a status-only grant cannot authorize lifecycle publication")
				require.False(t, applied)
				return
			}
			_, err := decodeProductVariantParentMutation(head)
			if state == "valid" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
		})
	}
}
