// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNamespaceCombinationPermissionCodec(t *testing.T) {
	owner := datastore.ProductVariantNamespaceOperation{
		Epoch: 1, OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
		Phase: datastore.ProductVariantNamespacePreparing, ReservationWriteFence: uuid.NewString(),
		Source: datastore.ProductVariantUnstartedMutationClosure{
			Identity:     datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()},
			NamespaceUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			ResourceVersion: "7", BeforeWriteFence: "before", RevocationFence: uuid.NewString(),
		},
	}
	owner.RelationPermission = &datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: owner.Source.NamespaceUID, ProductUID: uuid.NewString()},
		Epoch: 2, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	owner.CombinationClaimPermission = &datastore.ProductVariantCombinationClaimEvidence{
		NamespaceUID: owner.Source.NamespaceUID, ProductUID: owner.RelationPermission.Key.ProductUID,
		Hash: combination.Hash, CanonicalBytes: combination.Bytes, VariantUID: owner.Source.Identity.UID,
		CreationTimestamp: owner.Source.CreationTimestamp, OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence,
	}
	intent := datastore.ProductVariantMutationIntent{
		OperationID: owner.OperationID, Kind: owner.Kind, Identity: owner.Source.Identity,
		ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: strings.Repeat("a", 64),
		ParentUID: owner.RelationPermission.Key.ProductUID, ParentEpoch: 3, NewClaimKeys: []string{"combination:" + combination.Hash},
	}
	for _, withMutation := range []bool{false, true} {
		if withMutation {
			owner.MutationPermission = &intent
		}
		raw, err := encodeNamespaceCatalogOwner(owner)
		require.NoError(t, err)
		decoded, err := decodeNamespaceCatalogOwner(raw)
		require.NoError(t, err)
		require.Equal(t, owner, decoded)
		for _, invalid := range []string{"old format", "missing permission", "missing head", "scope", "birth", "canonical", "nonce", "unknown nested"} {
			var record map[string]any
			require.NoError(t, json.Unmarshal([]byte(raw), &record))
			operation := record["operation"].(map[string]any)
			permission := operation["combinationClaimPermission"].(map[string]any)
			switch invalid {
			case "old format":
				record["version"] = float64(10)
			case "missing permission":
				delete(operation, "combinationClaimPermission")
			case "missing head":
				delete(operation, "relationPermission")
			case "scope":
				permission["ProductUID"] = uuid.NewString()
			case "birth":
				permission["CreationTimestamp"] = owner.Source.CreationTimestamp.Add(time.Millisecond).Format(time.RFC3339Nano)
			case "canonical":
				permission["CanonicalBytes"] = []byte("invalid")
			case "nonce":
				permission["WriteFence"] = uuid.NewString()
			case "unknown nested":
				permission["unknown"] = true
			}
			changed, err := json.Marshal(record)
			require.NoError(t, err)
			_, err = decodeNamespaceCatalogOwner(string(changed))
			require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
		}
	}
	for _, keys := range [][]string{nil, {"sku:new"}, {"combination:" + strings.Repeat("b", 64)}} {
		wrong := intent
		wrong.NewClaimKeys = keys
		_, err := encodeNamespaceCatalogMutation(owner, wrong)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	before := *owner.CombinationClaimPermission
	before.VariantUID, before.OperationID, before.WriteFence = uuid.NewString(), uuid.NewString(), uuid.NewString()
	owner.CombinationClaimBefore = &before
	raw, err := encodeNamespaceCatalogOwner(owner)
	require.NoError(t, err)
	decoded, err := decodeNamespaceCatalogOwner(raw)
	require.NoError(t, err)
	require.Equal(t, owner, decoded)
	for _, invalid := range []string{"missing permission", "scope", "canonical", "same permission", "unknown before"} {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &record))
		operation := record["operation"].(map[string]any)
		previous := operation["combinationClaimBefore"].(map[string]any)
		switch invalid {
		case "missing permission":
			delete(operation, "combinationClaimPermission")
		case "scope":
			previous["ProductUID"] = uuid.NewString()
		case "canonical":
			previous["CanonicalBytes"] = []byte("invalid")
		case "same permission":
			operation["combinationClaimBefore"] = operation["combinationClaimPermission"]
		case "unknown before":
			previous["unknown"] = true
		}
		changed, err := json.Marshal(record)
		require.NoError(t, err)
		_, err = decodeNamespaceCatalogOwner(string(changed))
		require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
	}
}

func TestProductVariantCombinationFencedInventoryPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	valid := productVariantClaimOwner{VariantUID: uuid.NewString(), CreationTimestamp: time.Now(), OperationID: "operation", WriteFence: "token"}
	for _, invalid := range []string{"namespace", "product", "hash", "uid", "birth", "operation", "token", "aggregate"} {
		t.Run(invalid, func(t *testing.T) {
			key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
			hash, owner := strings.Repeat("a", 64), valid
			switch invalid {
			case "namespace":
				key.NamespaceUID = uuid.Nil.String()
			case "product":
				key.ProductUID = "bad"
			case "hash":
				hash = strings.Repeat("A", 64)
			case "uid":
				owner.VariantUID = uuid.Nil.String()
			case "birth":
				owner.CreationTimestamp = time.Time{}
			case "operation":
				owner.OperationID = ""
			case "token":
				owner.WriteFence = ""
			case "aggregate":
				owner.OperationID = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			}
			released, err := store.reconcileFencedProductVariantCombination(t.Context(), key, hash, owner)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.False(t, released)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	released, err := store.reconcileFencedProductVariantCombination(ctx,
		datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
		strings.Repeat("a", 64), valid)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, released)
}

func TestProductVariantCombinationRetirementPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	identity := datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()}
	original := productVariantClaimOwner{VariantUID: identity.UID, CreationTimestamp: time.Now(), OperationID: "operation", WriteFence: "token"}
	for _, invalid := range []string{"namespace", "product", "hash", "version", "owner", "birth", "operation", "token", "aggregate"} {
		t.Run(invalid, func(t *testing.T) {
			namespace, product, hash, version, owner := uuid.NewString(), uuid.NewString(), strings.Repeat("a", 64), "7", original
			switch invalid {
			case "namespace":
				namespace = uuid.Nil.String()
			case "product":
				product = "bad"
			case "hash":
				hash = strings.Repeat("A", 64)
			case "version":
				version = ""
			case "owner":
				owner.VariantUID = uuid.NewString()
			case "birth":
				owner.CreationTimestamp = time.Time{}
			case "operation":
				owner.OperationID = ""
			case "token":
				owner.WriteFence = ""
			case "aggregate":
				owner.OperationID = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			}
			released, err := store.releaseRetiredProductVariantCombination(t.Context(), identity, version, namespace, product, hash, owner)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.False(t, released)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	released, err := store.releaseRetiredProductVariantCombination(ctx, identity, "7", uuid.NewString(), uuid.NewString(), strings.Repeat("a", 64), original)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, released)
}

func TestProductVariantCombinationPreflightBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	owner := productVariantClaimOwner{VariantUID: uuid.NewString(), CreationTimestamp: time.Now(), OperationID: "operation", WriteFence: "token"}
	for _, invalid := range []string{"namespace", "product", "uid", "birth", "operation", "token", "oversized", "canonical", "nil"} {
		t.Run(invalid, func(t *testing.T) {
			namespace, product, held := uuid.NewString(), uuid.NewString(), owner
			candidate := *combination
			value := &candidate
			switch invalid {
			case "namespace":
				namespace = uuid.Nil.String()
			case "product":
				product = "invalid"
			case "uid":
				held.VariantUID = uuid.Nil.String()
			case "birth":
				held.CreationTimestamp = time.Time{}
			case "operation":
				held.OperationID = ""
			case "token":
				held.WriteFence = ""
			case "oversized":
				held.WriteFence = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			case "canonical":
				candidate.Hash = strings.Repeat("0", 64)
			case "nil":
				value = nil
			}
			require.ErrorIs(t, store.reserveProductVariantCombination(t.Context(), namespace, product, value, held), datastore.ErrInvalidArgument)
		})
	}
	empty, err := catalog.EncodeProductVariantOptions(nil)
	require.NoError(t, err)
	require.ErrorIs(t, store.reserveProductVariantCombination(t.Context(), uuid.NewString(), uuid.NewString(), empty, owner),
		datastore.ErrProjectionNotReady)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.reserveProductVariantCombination(ctx, uuid.NewString(), uuid.NewString(), combination, owner), context.Canceled)
	_, err = store.readProductVariantCombinationPage(ctx, 0, nil, 1)
	require.ErrorIs(t, err, context.Canceled)
	for _, invalid := range []struct{ shard, limit int }{{-1, 1}, {64, 1}, {0, 0}, {0, 251}} {
		_, err := store.readProductVariantCombinationPage(t.Context(), invalid.shard, nil, invalid.limit)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	cursor := &productVariantCombinationCursor{Shard: 1, NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString(), Hash: combination.Hash}
	_, err = store.readProductVariantCombinationPage(t.Context(), 0, cursor, 1)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	cursor.Shard, cursor.Hash = 0, "invalid"
	_, err = store.readProductVariantCombinationPage(t.Context(), 0, cursor, 1)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}
