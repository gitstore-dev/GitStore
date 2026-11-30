// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeParentDependenciesShareAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	for range 32 {
		_, release, err := store.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(release)
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	before := datastore.ProductVariantRelationHead{
		Key: key, Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	next := before
	next.Epoch++
	for name, invoke := range map[string]func(context.Context) error{
		"relation read": func(ctx context.Context) error {
			_, _, err := store.readProductVariantRelationHead(ctx, key)
			return err
		},
		"initial relation insert": func(ctx context.Context) error {
			return store.compareProductVariantRelationHead(ctx, nil, &before)
		},
		"relation compare": func(ctx context.Context) error {
			return store.compareProductVariantRelationHead(ctx, &before, &next)
		},
		"parent metadata": func(ctx context.Context) error {
			_, err := store.readProductVariantRelationParent(ctx, "shop", "parent", key, "7", false)
			return err
		},
		"parent options": func(ctx context.Context) error {
			_, err := store.readProductVariantRelationParentOptions(ctx, "shop", "parent", key, "7")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() { err = invoke(t.Context()) }, "saturated admission must stop before parent authority")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.NotPanics(t, func() { err = invoke(ctx) })
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestProductVariantNativeParentProofsShareAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	for range 32 {
		_, release, err := store.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(release)
	}
	request := datastore.ProductVariantParentReadRequest{
		Identity:        datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()},
		ResourceVersion: "7", Generation: 1, ParentName: "parent", ParentUID: uuid.NewString(),
	}
	patch := datastore.ProductVariantStatusPatch{ResourceVersion: "7",
		Parent: &datastore.ProductVariantParentObservation{Name: request.ParentName, UID: request.ParentUID, ResourceVersion: "5"}}
	for name, invoke := range map[string]func(context.Context) error{
		"Namespace correspondence": func(ctx context.Context) error {
			_, err := store.readVariantPageNamespaceUID(ctx, request.Identity.Namespace)
			return err
		},
		"single proof": func(ctx context.Context) error {
			_, err := store.ReadProductVariantParentStatus(ctx, request)
			return err
		},
		"page proof": func(ctx context.Context) error {
			_, err := store.ReadProductVariantParentPageStatus(ctx, []datastore.ProductVariantParentReadRequest{request})
			return err
		},
		"no-op proof": func(ctx context.Context) error {
			_, err := store.productVariantParentStatusNoop(ctx, request.Identity, patch)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() { err = invoke(t.Context()) }, "saturated proof admission must stop before authority")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.NotPanics(t, func() { err = invoke(ctx) })
			require.ErrorIs(t, err, context.Canceled)
		})
	}
	t.Run("empty page requires no admission", func(t *testing.T) {
		results, err := store.ReadProductVariantParentPageStatus(t.Context(), nil)
		require.NoError(t, err)
		require.Empty(t, results)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = store.ReadProductVariantParentPageStatus(ctx, nil)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestProductVariantNativeParentMutationAdaptersShareAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	previous := datastore.Product{
		Namespace: "shop", Name: "parent", UID: key.ProductUID, Kind: "Product",
		APIVersion: "catalog.gitstore.dev/v1beta1", ResourceVersion: "7",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Spec: json.RawMessage(`{"options":[]}`),
		TranslationTargetSource: datastore.TranslationTargetSourceIdentity{NamespaceUID: key.NamespaceUID},
	}
	candidate := previous
	candidate.ResourceVersion = "8"
	beforeDigest, err := productVariantParentStatusDigest(&previous)
	require.NoError(t, err)
	nextDigest, err := productVariantParentStatusDigest(&candidate)
	require.NoError(t, err)
	intent := productVariantParentMutationIntent{
		Key: key, OperationID: uuid.NewString(), Namespace: previous.Namespace, Name: previous.Name,
		CreationTimestamp: previous.CreationTimestamp, ExpectedVersion: "7", NextVersion: "8",
		PreviousDigest: beforeDigest, NextDigest: nextDigest, PreviousPhase: datastore.ProductVariantRelationStable,
		SourceIdentity: `{"NamespaceUID":"` + key.NamespaceUID + `"}`,
	}
	head := datastore.ProductVariantRelationHead{
		Key: key, Epoch: 2, Phase: productVariantRelationParentStatus, ResourceVersion: "7", OperationID: intent.OperationID,
	}
	head.Intent, err = json.Marshal(intent)
	require.NoError(t, err)
	_, err = decodeProductVariantParentMutation(&head)
	require.NoError(t, err)
	removal := head
	removal.Phase, removal.CoveragePhase, removal.CoverageEpoch = productVariantRelationParentRemove, datastore.ProductVariantRelationServing, uuid.NewString()
	retired := intent
	retired.NextVersion, retired.NextDigest = retired.ExpectedVersion, retired.PreviousDigest
	retired.PreviousPhase, retired.NextPhase = datastore.ProductVariantRelationTerminating, datastore.ProductVariantRelationRemoved
	removal.Intent, err = json.Marshal(retired)
	require.NoError(t, err)
	_, err = decodeProductVariantParentMutation(&removal)
	require.NoError(t, err)
	for range 32 {
		_, release, err := store.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(release)
	}
	for name, invoke := range map[string]func(context.Context) error{
		"parent head discovery": func(ctx context.Context) error {
			_, err := store.productVariantParentHead(ctx, previous.Namespace, previous.UID, "")
			return err
		},
		"preparation": func(ctx context.Context) error {
			_, err := store.prepareProductVariantParentMutation(ctx, &previous, &candidate, productVariantRelationParentStatus)
			return err
		},
		"comparison": func(ctx context.Context) error {
			_, err := store.compareProductVariantParentMutation(ctx, &head, &candidate, productVariantRelationParentStatus)
			return err
		},
		"recovery": func(ctx context.Context) error {
			_, err := store.recoverProductVariantParentMutation(ctx, &head)
			return err
		},
		"status publication": func(ctx context.Context) error {
			_, err := store.publishProductVariantParentStatus(ctx, intent, &candidate)
			return err
		},
		"authored publication": func(ctx context.Context) error {
			_, err := store.publishProductVariantParentUpdate(ctx, intent, &candidate)
			return err
		},
		"termination publication": func(ctx context.Context) error {
			_, err := store.publishProductVariantParentTermination(ctx, intent, &candidate)
			return err
		},
		"removal publication": func(ctx context.Context) error {
			_, err := store.publishProductVariantParentRemoval(ctx, retired)
			return err
		},
		"preimage": func(ctx context.Context) error {
			_, err := store.qualifyProductVariantParentPreimage(ctx, intent)
			return err
		},
		"removal source": func(ctx context.Context) error {
			_, err := store.readProductVariantParentRemovalSource(ctx, retired)
			return err
		},
		"mutation completion": func(ctx context.Context) error {
			return store.finishProductVariantParentMutation(ctx, &head, &candidate)
		},
		"removal completion": func(ctx context.Context) error {
			_, err := store.finishProductVariantParentRemoval(ctx, &removal)
			return err
		},
		"clock closure": func(ctx context.Context) error { return store.closeProductVariantParentMutationClock(ctx, intent) },
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() { err = invoke(t.Context()) }, "saturated parent admission must stop before authority")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.NotPanics(t, func() { err = invoke(ctx) })
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestProductVariantParentRetirementPreservesClosedScope(t *testing.T) {
	removed := datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
		Epoch: 4, Phase: datastore.ProductVariantRelationRemoved, ResourceVersion: "7",
		CoverageEpoch: uuid.NewString(), CoveragePhase: datastore.ProductVariantRelationServing,
	}
	intent := productVariantParentMutationIntent{
		Key: removed.Key, OperationID: uuid.NewString(), Namespace: "shop", Name: "parent",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), ExpectedVersion: "7", NextVersion: "7",
		PreviousDigest: strings.Repeat("a", 64), NextDigest: strings.Repeat("a", 64),
		SourceIdentity: `{"NamespaceUID":"` + removed.Key.NamespaceUID + `"}`,
		PreviousPhase:  datastore.ProductVariantRelationTerminating, NextPhase: datastore.ProductVariantRelationRemoved,
	}
	for _, test := range []struct {
		name   string
		change func(*productVariantParentRetirement, *datastore.ProductVariantRelationHead)
	}{
		{"unknown version", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) { r.Version++ }},
		{"foreign epoch", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) { r.Epoch++ }},
		{"foreign Product", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) {
			r.Removal.Key.ProductUID = uuid.NewString()
		}},
		{"foreign incarnation", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) {
			r.Removal.SourceIdentity = `{"NamespaceUID":"` + uuid.NewString() + `"}`
		}},
		{"missing location", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) {
			r.Removal.CreationTimestamp = time.Time{}
		}},
		{"invalid location", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) {
			r.Removal.Namespace = "bad\x00name"
		}},
		{"missing digest", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) {
			r.Removal.PreviousDigest = ""
		}},
		{"changed source", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) {
			r.Removal.NextDigest = strings.Repeat("b", 64)
		}},
		{"wrong source version", func(r *productVariantParentRetirement, _ *datastore.ProductVariantRelationHead) {
			r.Removal.ExpectedVersion = "8"
		}},
		{"live phase", func(_ *productVariantParentRetirement, h *datastore.ProductVariantRelationHead) {
			h.Phase = datastore.ProductVariantRelationStable
		}},
		{"active operation", func(_ *productVariantParentRetirement, h *datastore.ProductVariantRelationHead) {
			h.OperationID = uuid.NewString()
		}},
		{"positive blockers", func(_ *productVariantParentRetirement, h *datastore.ProductVariantRelationHead) { h.BlockingCount = 1 }},
		{"unproved coverage", func(_ *productVariantParentRetirement, h *datastore.ProductVariantRelationHead) { h.CoverageEpoch = "" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			head, record := removed, productVariantParentRetirement{Version: 1, Epoch: removed.Epoch, Removal: intent}
			var err error
			head.Intent, err = json.Marshal(record)
			require.NoError(t, err)
			actual, err := decodeProductVariantParentRetirement(&head)
			require.NoError(t, err)
			require.Equal(t, record, *actual)
			require.Empty(t, pendingProductVariantRelationBucket(&head))
			test.change(&record, &head)
			head.Intent, err = json.Marshal(record)
			require.NoError(t, err)
			_, err = decodeProductVariantParentRetirement(&head)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	t.Run("closed authority must match the pending removal", func(t *testing.T) {
		pending := removed
		pending.Epoch--
		pending.Phase, pending.OperationID = productVariantRelationParentRemove, intent.OperationID
		var err error
		pending.Intent, err = json.Marshal(intent)
		require.NoError(t, err)
		record := productVariantParentRetirement{Version: 1, Epoch: removed.Epoch, Removal: intent}
		record.Removal.Namespace = "foreign"
		removed.Intent, err = json.Marshal(record)
		require.NoError(t, err)
		store := &scyllaDatastore{}
		require.ErrorIs(t, store.compareProductVariantRelationHead(t.Context(), &pending, &removed), datastore.ErrInvalidArgument)
	})
}

func TestProductVariantBoundProvisionalClaimShapes(t *testing.T) {
	hash := strings.Repeat("a", 64)
	valid := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
		ParentUID: uuid.NewString(), NewClaimKeys: []string{"combination:" + hash}}
	for _, kind := range []datastore.ProductVariantMutationKind{datastore.ProductVariantMutationUpdate, datastore.ProductVariantMutationAttach} {
		mutation := valid
		mutation.Kind = kind
		sku, actualHash, err := boundProductVariantProvisionalClaims(mutation, "fence")
		require.NoError(t, err)
		require.Equal(t, hash, actualHash)
		require.Empty(t, sku)
	}
	for _, joint := range []bool{false, true} {
		mutation := valid
		mutation.OldClaimKeys = []string{"combination:" + strings.Repeat("b", 64)}
		if joint {
			mutation.NewClaimKeys = append([]string{"combination:" + hash}, "sku:Exact SKU")
		}
		sku, actualHash, err := boundProductVariantProvisionalClaims(mutation, "fence")
		require.NoError(t, err)
		require.Equal(t, hash, actualHash)
		if joint {
			require.Equal(t, "Exact SKU", sku)
		} else {
			require.Empty(t, sku)
		}
	}
	for _, invalid := range []string{"old claims", "extra old claims", "bad old hash", "attach with old claim", "attach with SKU", "unbound", "missing fence", "bad hash", "wrong order", "extra claim", "empty SKU", "duplicate combination"} {
		t.Run(invalid, func(t *testing.T) {
			mutation, fence := valid, "fence"
			switch invalid {
			case "old claims":
				mutation.OldClaimKeys = []string{"combination:" + hash}
			case "extra old claims":
				mutation.OldClaimKeys = []string{"combination:" + strings.Repeat("b", 64), "combination:" + strings.Repeat("c", 64)}
			case "bad old hash":
				mutation.OldClaimKeys = []string{"sku:old"}
			case "attach with old claim":
				mutation.Kind = datastore.ProductVariantMutationAttach
				mutation.OldClaimKeys = []string{"combination:" + strings.Repeat("b", 64)}
			case "attach with SKU":
				mutation.Kind = datastore.ProductVariantMutationAttach
				mutation.NewClaimKeys = []string{"combination:" + hash, "sku:new"}
			case "unbound":
				mutation.ParentUID = ""
			case "missing fence":
				fence = ""
			case "bad hash":
				mutation.NewClaimKeys = []string{"combination:" + strings.ToUpper(hash)}
			case "wrong order":
				mutation.NewClaimKeys = []string{"sku:new", "combination:" + hash}
			case "extra claim":
				mutation.NewClaimKeys = []string{"combination:" + hash, "sku:new", "sku:other"}
			case "empty SKU":
				mutation.NewClaimKeys = []string{"combination:" + hash, "sku:"}
			case "duplicate combination":
				mutation.NewClaimKeys = []string{"combination:" + hash, "combination:" + hash}
			}
			_, _, err := boundProductVariantProvisionalClaims(mutation, fence)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
		})
	}
}

func TestProductVariantRelationParentOptionsPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	for _, invalid := range []string{"namespace UID", "product UID", "namespace", "name", "version", "oversized version"} {
		t.Run(invalid, func(t *testing.T) {
			key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
			namespace, name, version := "shop", "parent", "7"
			switch invalid {
			case "namespace UID":
				key.NamespaceUID = uuid.Nil.String()
			case "product UID":
				key.ProductUID = "bad"
			case "namespace":
				namespace = ""
			case "name":
				name = ""
			case "version":
				version = ""
			case "oversized version":
				version = strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)
			}
			snapshot, err := store.readProductVariantRelationParentOptions(t.Context(), namespace, name, key, version)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.Nil(t, snapshot)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	snapshot, err := store.readProductVariantRelationParentOptions(ctx, "shop", "parent",
		datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}, "7")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, snapshot)
}

func TestProductVariantRelationHeadRejectsUnprovedInputBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	valid := datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "1",
	}
	for _, invalid := range []string{"namespace name", "nil UID", "zero epoch", "overflow epoch", "negative count", "unknown phase", "missing version", "unproved coverage", "unbounded version", "unowned intent"} {
		t.Run(invalid, func(t *testing.T) {
			head := valid
			switch invalid {
			case "namespace name":
				head.Key.NamespaceUID = "shop"
			case "nil UID":
				head.Key.ProductUID = uuid.Nil.String()
			case "zero epoch":
				head.Epoch = 0
			case "overflow epoch":
				head.Epoch = uint64(math.MaxInt64) + 1
			case "negative count":
				head.BlockingCount = -1
			case "unknown phase":
				head.Phase = "unknown"
			case "missing version":
				head.ResourceVersion = ""
			case "unproved coverage":
				head.CoveragePhase = datastore.ProductVariantRelationServing
			case "unbounded version":
				head.ResourceVersion = strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)
			case "unowned intent":
				head.Intent = []byte(`{}`)
			}
			require.ErrorIs(t, store.compareProductVariantRelationHead(t.Context(), nil, &head), datastore.ErrInvalidArgument)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.compareProductVariantRelationHead(ctx, nil, &valid), context.Canceled)
	head, _, err := store.readProductVariantRelationHead(t.Context(), datastore.ProductVariantRelationKey{NamespaceUID: "shop"})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Nil(t, head)
}

func TestProductVariantRelationCompletionRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	require.ErrorIs(t, store.bindProductVariantRelationSource(ctx, key, 1, "operation"), context.Canceled)
	require.ErrorIs(t, store.finishProductVariantRelationSource(ctx, key, 1, "operation", true), context.Canceled)
	_, err := store.recoverProductVariantRelation(ctx, key, 1, "operation")
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = store.prepareUnboundProductVariantRelation(ctx, key, 1, "operation")
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, store.bindProductVariantRelationSource(t.Context(), datastore.ProductVariantRelationKey{}, 1, "operation"),
		datastore.ErrInvalidArgument)
	require.ErrorIs(t, store.finishProductVariantRelationSource(t.Context(), datastore.ProductVariantRelationKey{}, 1, "operation", false),
		datastore.ErrInvalidArgument)
	_, err = store.readProductVariantSourceForIdentity(ctx, datastore.ProductVariantIdentity{})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, store.publishProductVariantUIDRetirement(ctx, datastore.ProductVariantIdentity{}, "7"), context.Canceled)
	_, err = store.compareProductVariantSourceFirstSKU(ctx, nil, nil, "", "")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.compareProductVariantSourceFirstSKU(t.Context(), nil, nil, "", "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.ErrorIs(t, store.publishProductVariantUIDRetirement(t.Context(), datastore.ProductVariantIdentity{}, ""), datastore.ErrInvalidArgument)
	require.ErrorIs(t, store.publishProductVariantUIDRetirement(t.Context(), datastore.ProductVariantIdentity{}, "7"), datastore.ErrInvalidArgument)
	for _, identity := range []datastore.ProductVariantIdentity{
		{},
		{Namespace: "shop", Name: "blue", UID: uuid.Nil.String()},
		{Namespace: "shop", UID: uuid.NewString()},
		{Namespace: strings.Repeat("x", 254), Name: "blue", UID: uuid.NewString()},
		{Namespace: "shop\x00", Name: "blue", UID: uuid.NewString()},
		{Namespace: "shop", Name: "blue\x00", UID: uuid.NewString()},
		{Namespace: "shop", Name: string([]byte{0xff}), UID: uuid.NewString()},
	} {
		_, err := store.readProductVariantSourceForIdentity(t.Context(), identity)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}

}

func TestProductVariantRelationParentRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	_, err := store.readProductVariantRelationParent(ctx, "shop", "parent", key, "7", false)
	require.ErrorIs(t, err, context.Canceled)
	for _, input := range []struct {
		namespace, name, version string
		key                      datastore.ProductVariantRelationKey
	}{
		{namespace: "shop", name: "parent", version: "7"},
		{namespace: "", name: "parent", version: "7", key: key},
		{namespace: "shop", name: strings.Repeat("x", 254), version: "7", key: key},
		{namespace: "shop", name: "parent\x00", version: "7", key: key},
		{namespace: "shop", name: "parent", key: key},
		{namespace: "shop", name: "parent", version: strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1), key: key},
	} {
		_, err := store.readProductVariantRelationParent(t.Context(), input.namespace, input.name, input.key, input.version, false)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}

func TestProductVariantAttachmentPreparationRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	candidate := &datastore.ProductVariant{Namespace: "shop", Name: "blue", UID: uuid.NewString()}
	_, err := store.prepareProductVariantSourceAttachment(ctx, candidate, "7", "token")
	require.ErrorIs(t, err, context.Canceled)
	applied, err := store.compareProductVariantSourceAttachment(ctx, nil, nil, nil, "", "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceAttachment(t.Context(), nil, nil, nil, "", "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceRetirement(ctx, nil, datastore.ProductVariantIdentity{}, "", "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceRetirement(t.Context(), nil, datastore.ProductVariantIdentity{}, "", "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceRetirementWithTranslation(ctx, nil, datastore.ProductVariantIdentity{}, "", "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceRetirementWithTranslation(t.Context(), nil, datastore.ProductVariantIdentity{}, "", "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	for _, input := range []struct {
		candidate      *datastore.ProductVariant
		version, fence string
	}{
		{version: "7", fence: "token"},
		{candidate: candidate, fence: "token"},
		{candidate: candidate, version: "7"},
		{candidate: candidate, version: strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1), fence: "token"},
		{candidate: candidate, version: "7", fence: strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)},
		{candidate: &datastore.ProductVariant{}, version: "7", fence: "token"},
	} {
		_, err := store.prepareProductVariantSourceAttachment(t.Context(), input.candidate, input.version, input.fence)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}

func TestProductVariantBoundSettlementRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	_, err := store.settleBoundProductVariantRelation(ctx, key, 1, "operation")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.settleBoundProductVariantRelation(t.Context(), datastore.ProductVariantRelationKey{}, 1, "operation")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantPendingRelationDiscoveryRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := store.readPendingProductVariantRelationShard(ctx, 0, nil, 1)
	require.ErrorIs(t, err, context.Canceled)
	for _, input := range []struct {
		shard int
		limit int
		after *datastore.ProductVariantRelationKey
	}{
		{shard: -1, limit: 1},
		{shard: 64, limit: 1},
		{shard: 0, limit: 0},
		{shard: 0, limit: 251},
		{shard: 0, limit: 1, after: &datastore.ProductVariantRelationKey{}},
	} {
		_, _, err := store.readPendingProductVariantRelationShard(t.Context(), input.shard, input.after, input.limit)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: uuid.NewString(), ProductUID: uuid.NewString()}
	wrongShard := (pendingProductVariantRelationShard(key) + 1) % 64
	_, _, err = store.readPendingProductVariantRelationShard(t.Context(), wrongShard, &key, 1)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}
