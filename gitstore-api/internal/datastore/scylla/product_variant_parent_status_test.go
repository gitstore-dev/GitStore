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
	_, err = native.prepareProductVariantParentStatus(t.Context(), &datastore.Product{}, &datastore.Product{})
	require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
	_, err = native.prepareProductVariantParentStatus(t.Context(),
		&datastore.Product{UID: "same", NamespaceUID: "old"},
		&datastore.Product{UID: "same", NamespaceUID: "replacement"})
	require.ErrorIs(t, err, datastore.ErrConflict)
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
				removal := intent
				removal.NextPhase = datastore.ProductVariantRelationRemoved
				owner = removal.mutation()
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

func TestProductVariantParentUpdateGrantScope(t *testing.T) {
	namespace, operation, token := uuid.NewString(), uuid.NewString(), uuid.NewString()
	previous := `{"NamespaceUID":"` + namespace + `","MutationID":"previous"}`
	next := `{"NamespaceUID":"` + namespace + `","ContentDigest":"next","MutationID":"` + operation + `","WriteToken":"` + token + `"}`
	valid := translationTargetMutation{NamespaceUID: namespace, Namespace: "shop", Kind: "Product", Name: "parent",
		UID: uuid.NewString(), CreationTimestamp: time.Now().UTC(), PreviousIdentity: &previous, NextIdentity: next,
		ParentUpdateOperation: operation, CancellationToken: token}
	for _, change := range []string{"valid", "status and update", "same identity", "creating", "retiring", "wrong kind", "invalid operation", "wrong incarnation", "wrong source operation", "wrong source token"} {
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
			case "wrong source operation":
				mutation.NextIdentity = `{"NamespaceUID":"` + namespace + `","MutationID":"` + uuid.NewString() + `","WriteToken":"` + token + `"}`
			case "wrong source token":
				mutation.CancellationToken = uuid.NewString()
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
