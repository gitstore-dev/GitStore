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
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeNamespaceRootsShareAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	owner := variantNamespaceOwnerFixture(t)
	_, err := encodeNamespaceCatalogOwner(owner)
	require.NoError(t, err)
	for range 32 {
		_, release, err := store.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(release)
	}
	for name, invoke := range map[string]func(context.Context) error{
		"reservation": func(ctx context.Context) error {
			_, err := store.ReserveProductVariantNamespaceOperation(ctx, datastore.ProductVariantNamespaceRequest{
				OperationID: owner.OperationID, Kind: owner.Kind, Identity: owner.Source.Identity,
				CreationTimestamp: owner.Source.CreationTimestamp, ResourceVersion: owner.Source.ResourceVersion,
			})
			return err
		},
		"handoff": func(ctx context.Context) error {
			_, err := store.AdvanceProductVariantNamespaceOperation(ctx, owner)
			return err
		},
		"recovery": func(ctx context.Context) error {
			return store.RecoverProductVariantNamespaceOperation(ctx, owner.Source.NamespaceUID, owner.Epoch, owner.OperationID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() { err = invoke(t.Context()) }, "saturated admission must stop before Namespace authority")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.NotPanics(t, func() { err = invoke(ctx) })
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestProductVariantNativeNamespaceFacadesShareAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	owner := variantNamespaceOwnerFixture(t)
	mutation := datastore.ProductVariantMutationIntent{
		OperationID: owner.OperationID, Identity: owner.Source.Identity, Kind: owner.Kind,
		ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: strings.Repeat("a", 64),
	}
	_, err := encodeNamespaceCatalogMutation(owner, mutation)
	require.NoError(t, err)
	frozen := owner
	frozen.MutationPermission = &mutation
	clock := frozen
	clock.SourceClockPermission = &datastore.ProductVariantSourceClockPermission{
		Namespace: owner.Source.Identity.Namespace, Epoch: uuid.NewString(),
		CoverageEpoch: uuid.NewString(), RevocationEpoch: uuid.NewString(),
	}
	target := clock
	target.TargetPermission = &datastore.ProductVariantTranslationTargetPermission{
		Target: datastore.TranslationTargetKey{NamespaceUID: owner.Source.NamespaceUID,
			APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Name: owner.Source.Identity.Name},
		RevocationToken: uuid.NewString(),
	}
	_, err = encodeNamespaceCatalogOwner(target)
	require.NoError(t, err)
	targetIntent := datastore.TranslationTargetWriteIntent{
		ID: owner.OperationID, PreviousUID: owner.Source.Identity.UID, NextUID: owner.Source.Identity.UID,
		ExpectedResourceVersion: "7", CreationTimestamp: owner.Source.CreationTimestamp,
		SourceDigest: strings.Repeat("a", 64), SourceProof: "{}", Backfilling: true,
	}
	require.NoError(t, validateNamespaceCatalogTargetIntent(target, targetIntent))
	head := datastore.ProductVariantRelationHead{
		Key:   datastore.ProductVariantRelationKey{NamespaceUID: owner.Source.NamespaceUID, ProductUID: uuid.NewString()},
		Epoch: 1, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
	}
	coordinating := clock
	coordinating.Phase = datastore.ProductVariantNamespaceCoordinating
	coordinating.RelationPermission = &head
	for range 32 {
		_, release, err := store.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(release)
	}
	for name, invoke := range map[string]func(context.Context) error{
		"freeze mutation": func(ctx context.Context) error {
			_, err := store.FreezeProductVariantNamespaceMutation(ctx, owner, mutation)
			return err
		},
		"freeze clock": func(ctx context.Context) error {
			_, err := store.FreezeProductVariantNamespaceSourceClock(ctx, frozen)
			return err
		},
		"freeze target": func(ctx context.Context) error {
			_, err := store.FreezeProductVariantNamespaceTarget(ctx, clock)
			return err
		},
		"freeze target write": func(ctx context.Context) error {
			_, err := store.FreezeProductVariantNamespaceTargetWrite(ctx, target, targetIntent)
			return err
		},
		"reserve target": func(ctx context.Context) error {
			_, err := store.ReserveProductVariantNamespaceTarget(ctx, target)
			return err
		},
		"complete committed target": func(ctx context.Context) error {
			return store.completeProductVariantNamespaceCommittedTarget(ctx, coordinating)
		},
		"close target": func(ctx context.Context) error { return store.CloseProductVariantNamespaceTarget(ctx, coordinating) },
		"close target pending": func(ctx context.Context) error {
			return store.CloseProductVariantNamespaceTargetPending(ctx, coordinating)
		},
		"close target discovery": func(ctx context.Context) error {
			return store.CloseProductVariantNamespaceTargetDiscovery(ctx, coordinating)
		},
		"reserve clock": func(ctx context.Context) error { return store.ReserveProductVariantNamespaceSourceClock(ctx, clock) },
		"close clock": func(ctx context.Context) error {
			return store.CloseProductVariantNamespaceSourceClock(ctx, coordinating)
		},
		"unstarted clock": func(ctx context.Context) error {
			return store.CloseProductVariantUnstartedSourceClock(ctx, *clock.SourceClockPermission)
		},
		"unstarted target": func(ctx context.Context) error {
			return store.CloseProductVariantUnstartedTranslationTarget(ctx, *target.TargetPermission)
		},
		"reserve source": func(ctx context.Context) error {
			_, err := store.ReserveProductVariantNamespaceSource(ctx, frozen, mutation)
			return err
		},
		"freeze relation": func(ctx context.Context) error {
			_, err := store.FreezeProductVariantNamespaceRelation(ctx, owner, &head)
			return err
		},
		"reserve relation": func(ctx context.Context) error {
			_, err := store.ReserveProductVariantNamespaceRelation(ctx, frozen, datastore.ProductVariantRelationIntent{})
			return err
		},
		"close relation": func(ctx context.Context) error {
			_, err := store.CloseProductVariantNamespaceRelation(ctx, coordinating)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() { err = invoke(t.Context()) }, "saturated facade admission must stop before authority")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.NotPanics(t, func() { err = invoke(ctx) })
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func variantNamespaceOwnerFixture(t *testing.T) datastore.ProductVariantNamespaceOperation {
	t.Helper()
	return datastore.ProductVariantNamespaceOperation{
		Epoch: 1, OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
		Phase: datastore.ProductVariantNamespacePreparing, ReservationWriteFence: uuid.NewString(),
		Source: datastore.ProductVariantUnstartedMutationClosure{
			Identity:     datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()},
			NamespaceUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			ResourceVersion: "7", RevocationFence: uuid.NewString(),
		},
	}
}

func TestProductVariantNativeSourceDependenciesShareAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	var releases []func()
	for range 32 {
		_, release, err := store.ProductVariantOperationBudget().Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	identity := datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()}
	created := time.Now()
	for name, invoke := range map[string]func(context.Context) error{
		"source authority": func(ctx context.Context) error {
			_, err := store.readProductVariantSourceAuthority(ctx, identity.Namespace, created, identity.UID)
			return err
		},
		"identity locator": func(ctx context.Context) error {
			_, err := store.readProductVariantIdentityLocator(ctx, identity)
			return err
		},
		"retirement evidence": func(ctx context.Context) error {
			_, err := store.readProductVariantRetirementEvidence(ctx, identity)
			return err
		},
		"UID retirement": func(ctx context.Context) error { return store.publishProductVariantUIDRetirement(ctx, identity, "7") },
		"UID receipt": func(ctx context.Context) error {
			_, err := store.readProductVariantUIDReceipt(ctx, nil, false)
			return err
		},
		"initial identity reserve":       func(ctx context.Context) error { return store.reserveProductVariantInitialIdentity(ctx, nil) },
		"initial identity qualification": func(ctx context.Context) error { return store.qualifyProductVariantInitialIdentity(ctx, nil) },
		"initial source insert": func(ctx context.Context) error {
			_, err := store.compareProductVariantInitialSource(ctx, nil)
			return err
		},
		"initial seal insert": func(ctx context.Context) error {
			_, err := store.insertProductVariantInitialSeal(ctx, "", "", "", productVariantClaimOwner{}, "")
			return err
		},
		"initial cancellation": func(ctx context.Context) error {
			return store.cancelProductVariantInitialTranslationMutation(ctx, translationTargetMutation{})
		},
		"authored source": func(ctx context.Context) error {
			_, err := store.compareProductVariantAuthoredSource(ctx, nil, nil, false, nil)
			return err
		},
		"attachment": func(ctx context.Context) error {
			_, err := store.compareProductVariantPreparedAttachment(ctx, nil, nil, "", "")
			return err
		},
		"protected metadata": func(ctx context.Context) error {
			_, _, _, err := store.readProductVariantSourceProtected(ctx, nil)
			return err
		},
		"discovery": func(ctx context.Context) error {
			return store.compareProductVariantSourceDiscovery(ctx, nil, productVariantSourceDiscovery{}, "", nil)
		},
		"status": func(ctx context.Context) error {
			_, err := store.compareProductVariantSourceStatus(ctx, nil, identity, datastore.ProductVariantStatusPatch{}, "")
			return err
		},
		"termination": func(ctx context.Context) error {
			_, err := store.compareProductVariantSourceTermination(ctx, nil, identity, "", "", created)
			return err
		},
		"retirement": func(ctx context.Context) error {
			_, err := store.compareProductVariantSourceRetirement(ctx, nil, identity, "", "")
			return err
		},
		"source token": func(ctx context.Context) error {
			_, err := store.compareProductVariantSourceToken(ctx, nil, nil, nil)
			return err
		},
		"source closure": func(ctx context.Context) error {
			_, err := store.compareProductVariantSourceClosure(ctx, nil, nil, false)
			return err
		},
		"closure facts": func(ctx context.Context) error {
			_, _, _, err := store.readProductVariantSourceClosureFacts(ctx, nil)
			return err
		},
		"claim source locator": func(ctx context.Context) error {
			_, err := store.readProductVariantClaimInventorySourceRow(ctx, gocql.UUID{}, productVariantClaimOwner{})
			return err
		},
		"unstarted closure": func(ctx context.Context) error {
			_, err := store.CloseProductVariantUnstartedMutation(ctx, datastore.ProductVariantUnstartedMutationClosure{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() { err = invoke(t.Context()) }, "full-capacity preflight must not access native authority")
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			require.NotPanics(t, func() { err = invoke(canceled) })
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestProductVariantEmptySKULookupPreflight(t *testing.T) {
	native := &scyllaDatastore{}
	variant, err := native.GetProductVariantBySKU(t.Context(), "shop", "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Nil(t, variant)
}

func TestProductVariantInitialSourcePreflight(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	frame, err := store.prepareProductVariantInitialSource(ctx, nil, productVariantClaimOwner{})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, frame)
	frame, err = store.prepareProductVariantInitialSource(t.Context(), nil, productVariantClaimOwner{})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Nil(t, frame)
	publish, err := store.prepareProductVariantNamespaceInitialSource(ctx, datastore.ProductVariantNamespaceOperation{}, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, publish)
	for _, candidate := range []*datastore.ProductVariant{nil, {}} {
		publish, err := store.prepareProductVariantNamespaceInitialSource(t.Context(), datastore.ProductVariantNamespaceOperation{}, candidate)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument, "incomplete owned creation must refuse before storage access")
		require.Nil(t, publish)
	}
	applied, err := store.compareProductVariantInitialSource(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantInitialSource(t.Context(), nil)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.compareProductVariantInitialSourceWithTranslation(ctx, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantInitialSourceWithTranslation(t.Context(), nil)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	for _, invalid := range []productVariantClaimOwner{
		{OperationID: strings.Repeat("x", 257), WriteFence: "fence"},
		{OperationID: "operation", WriteFence: strings.Repeat("x", 257)},
	} {
		applied, err := store.compareProductVariantInitialSourceWithTranslation(t.Context(), &productVariantInitialSource{Owner: invalid})
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		require.False(t, applied)
	}
	applied, err = store.sealProductVariantInitialSource(ctx, "", "", "", productVariantClaimOwner{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.sealProductVariantInitialSource(t.Context(), "", "", "", productVariantClaimOwner{})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	owner := productVariantClaimOwner{VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
	candidate := &datastore.ProductVariant{UID: owner.VariantUID, Namespace: "shop", Name: strings.Repeat("a", 254),
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Generation: 1, ResourceVersion: "1",
		CreationTimestamp: owner.CreationTimestamp, ProductRefName: "future", Spec: json.RawMessage(`{"productRef":{"name":"future"}}`),
		TranslationTargetSource: datastore.TranslationTargetSourceIdentity{NamespaceUID: uuid.NewString(), WriteToken: owner.WriteFence, ContentDigest: "initial-proof"}}
	frame, err = store.prepareProductVariantInitialSource(t.Context(), candidate, owner)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument, "initial names must remain addressable by the UID identity reader")
	require.Nil(t, frame)
}

func TestProductVariantInitialTranslationGrantScope(t *testing.T) {
	namespaceUID := uuid.NewString()
	for _, invalid := range []string{"valid", "ordinary authority", "not creating", "missing operation", "missing token", "retiring", "other kind", "previous source"} {
		t.Run(invalid, func(t *testing.T) {
			mutation := translationTargetMutation{Namespace: "shop", NamespaceUID: namespaceUID, Kind: "ProductVariant",
				Name: "variant", UID: uuid.NewString(), APIVersion: "catalog.gitstore.dev/v1beta1", CreationTimestamp: time.Now().UTC(),
				NextIdentity: `{"NamespaceUID":"` + namespaceUID + `","WriteToken":"token","ContentDigest":"digest"}`,
				Creating:     true, VariantAuthority: true, VariantInitialOperation: uuid.NewString(), CancellationToken: uuid.NewString()}
			switch invalid {
			case "ordinary authority":
				mutation.VariantAuthority = false
			case "not creating":
				mutation.Creating = false
			case "missing operation":
				mutation.VariantInitialOperation = ""
			case "missing token":
				mutation.CancellationToken = ""
			case "retiring":
				mutation.Retiring = true
			case "other kind":
				mutation.Kind = "Product"
			case "previous source":
				mutation.PreviousIdentity = &mutation.NextIdentity
			}
			raw, err := json.Marshal(mutation)
			require.NoError(t, err)
			_, err = decodeTranslationTargetMutation(mutation.Namespace, string(raw))
			if invalid == "valid" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
		})
	}
}

func TestProductVariantSourceCombinationAssignmentAuthority(t *testing.T) {
	canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	for _, state := range []string{"unknown", "unassigned", "assigned", "invalid hash", "wrong hash", "unbound assigned", "empty assigned", "legacy assigned"} {
		t.Run(state, func(t *testing.T) {
			row := variantSourceRowFixture(t)
			row.Spec = `{"sku":"exact-SKU","productRef":{"name":"parent"},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`
			row.OwnerReferences = `[{"kind":"Product","uid":"` + uuid.NewString() + `","blockOwnerDeletion":true}]`
			row.CombinationHash = &canonical.Hash
			switch state {
			case "unknown":
				row.CombinationHash = nil
			case "unassigned":
				row.CombinationHash = optionalRelationText("")
			case "invalid hash":
				row.CombinationHash = optionalRelationText("bad")
			case "wrong hash":
				row.CombinationHash = optionalRelationText(strings.Repeat("a", 64))
			case "unbound assigned":
				row.OwnerReferences = `[]`
			case "empty assigned":
				row.Spec = `{"sku":"exact-SKU","productRef":{"name":"parent"},"selectedOptions":[]}`
			case "legacy assigned":
				row.Spec = `{"sku":"exact-SKU","productRef":{"name":"parent"},"selectedOptions":[{"name":"color","value":"black"}]}`
			}
			_, err := row.source()
			switch state {
			case "unknown", "unassigned", "assigned":
				require.NoError(t, err)
			default:
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
		})
	}
}

func TestProductVariantSourceTerminationPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	applied, err := store.compareProductVariantSourceTermination(ctx, nil, datastore.ProductVariantIdentity{}, "", "", time.Time{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceTermination(t.Context(), nil, datastore.ProductVariantIdentity{}, "7", "token", time.Now())
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceTerminationWithTranslation(ctx, nil, datastore.ProductVariantIdentity{}, "", "", time.Time{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceTerminationWithTranslation(t.Context(), nil, datastore.ProductVariantIdentity{}, "7", "token", time.Now())
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.settleUnattachedProductVariantTermination(ctx, datastore.ProductVariantIdentity{}, "operation")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.settleUnattachedProductVariantTermination(t.Context(), datastore.ProductVariantIdentity{}, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
}

func TestProductVariantSourceStatusPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	applied, err := store.compareProductVariantSourceStatus(ctx, nil, datastore.ProductVariantIdentity{}, datastore.ProductVariantStatusPatch{}, "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceStatus(t.Context(), nil, datastore.ProductVariantIdentity{}, datastore.ProductVariantStatusPatch{}, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.settleUnattachedProductVariantStatus(ctx, datastore.ProductVariantIdentity{}, "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.settleUnattachedProductVariantStatus(t.Context(), datastore.ProductVariantIdentity{}, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceStatusWithTranslation(ctx, nil, datastore.ProductVariantIdentity{}, datastore.ProductVariantStatusPatch{}, "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceStatusWithTranslation(t.Context(), nil, datastore.ProductVariantIdentity{}, datastore.ProductVariantStatusPatch{}, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
}

func TestProductVariantSourceAuthoredTranslationPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	for _, state := range []string{"wrong fence", "wrong digest", "unsupported first SKU", "first SKU wrong fence", "first SKU wrong identity", "first SKU wrong version"} {
		t.Run(state, func(t *testing.T) {
			row := variantSourceRowFixture(t)
			firstSKU := state == "unsupported first SKU" || strings.HasPrefix(state, "first SKU ")
			if firstSKU {
				row.SKU, row.Spec = "", `{"productRef":{"name":"parent"}}`
			}
			source, err := row.source()
			require.NoError(t, err)
			candidate := *source
			candidate.ResourceVersion, candidate.Body = "8", "updated body"
			if firstSKU {
				candidate.SKU = "first-sku"
				candidate.Spec = json.RawMessage(`{"sku":"first-sku","productRef":{"name":"parent"}}`)
			}
			digest, err := datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			identity := datastore.ProductVariantIdentity{Namespace: row.Namespace, Name: row.Name, UID: row.UID.String()}
			mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Identity: identity,
				Kind: datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: row.ResourceVersion,
				NextResourceVersion: "8", CandidateDigest: digest}
			if firstSKU && state != "unsupported first SKU" {
				mutation.NewClaimKeys = []string{"sku:first-sku"}
			}
			raw, err := json.Marshal(mutation)
			require.NoError(t, err)
			row.MutationIntent = optionalRelationText(string(raw))
			row.WriteFence = optionalRelationText("authored-fence")
			row.PendingBucket = optionalRelationText(variantPendingBucket(row.NamespaceUID, row.UID))
			fence := *row.WriteFence
			expectedVersion := "7"
			if state == "wrong fence" || state == "first SKU wrong fence" {
				fence = "another-fence"
			} else if state == "wrong digest" {
				candidate.Body = "substituted after checking"
			} else if state == "first SKU wrong identity" {
				candidate.UID = uuid.NewString()
			} else if state == "first SKU wrong version" {
				expectedVersion = "6"
			}
			applied, err := store.compareProductVariantSourcePublicationWithTranslation(t.Context(), &row, &candidate, expectedVersion, fence)
			require.False(t, applied)
			if state == "unsupported first SKU" {
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			} else {
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		})
	}
}

func TestProductVariantSourceAuthoredSettlementPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	committed, err := store.settleUnattachedProductVariantUpdate(ctx, datastore.ProductVariantIdentity{}, "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, committed)
	committed, err = store.settleUnattachedProductVariantUpdate(t.Context(), datastore.ProductVariantIdentity{}, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, committed)
}

func TestProductVariantCurrentParentReadPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := store.ReadProductVariantParentStatus(ctx, datastore.ProductVariantParentReadRequest{})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, datastore.ProductVariantParentReadResult{}, result)
	result, err = store.ReadProductVariantParentStatus(t.Context(), datastore.ProductVariantParentReadRequest{})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Equal(t, datastore.ProductVariantParentReadResult{}, result)
	result, err = store.ReadProductVariantParentStatus(t.Context(), datastore.ProductVariantParentReadRequest{
		Identity:        datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: "not-a-uuid"},
		ResourceVersion: "7", ParentName: "parent", ParentUID: uuid.NewString(),
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Equal(t, datastore.ProductVariantParentReadResult{}, result)
}

func TestProductVariantSourceStatusTranslationPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	for _, state := range []string{"wrong identity", "positive", "no-op", "wrong digest"} {
		t.Run(state, func(t *testing.T) {
			row := variantSourceRowFixture(t)
			identity := datastore.ProductVariantIdentity{Namespace: row.Namespace, Name: row.Name, UID: row.UID.String()}
			mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Identity: identity,
				Kind: datastore.ProductVariantMutationStatus, ExpectedResourceVersion: row.ResourceVersion,
				NextResourceVersion: "8", CandidateDigest: strings.Repeat("a", 64)}
			raw, err := json.Marshal(mutation)
			require.NoError(t, err)
			row.MutationIntent = optionalRelationText(string(raw))
			row.WriteFence = optionalRelationText("status-fence")
			row.PendingBucket = optionalRelationText(variantPendingBucket(row.NamespaceUID, row.UID))
			patch := datastore.ProductVariantStatusPatch{ResourceVersion: row.ResourceVersion}
			switch state {
			case "wrong identity":
				identity.UID = uuid.NewString()
			case "positive":
				patch.Conditions = []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionTrue}}
			case "wrong digest":
				patch.Conditions = []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse}}
			}
			applied, err := store.compareProductVariantSourceStatusWithTranslation(t.Context(), &row, identity, patch, *row.WriteFence)
			require.False(t, applied)
			switch state {
			case "no-op":
				require.NoError(t, err)
			case "positive":
				require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			default:
				require.ErrorIs(t, err, datastore.ErrConflict)
			}
		})
	}
}

func TestProductVariantSourceParentStatusPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	patch := datastore.ProductVariantStatusPatch{ResourceVersion: "7",
		Parent: &datastore.ProductVariantParentObservation{Name: "parent", UID: uuid.NewString(), ResourceVersion: "5"}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	applied, err := store.compareProductVariantSourceStatusWithTranslation(ctx, nil, datastore.ProductVariantIdentity{}, patch, "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceStatusWithTranslation(t.Context(), nil, datastore.ProductVariantIdentity{}, patch, "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	for _, invalid := range []string{"identity", "version", "fence", "headless"} {
		t.Run(invalid, func(t *testing.T) {
			row := variantSourceRowFixture(t)
			identity := datastore.ProductVariantIdentity{Namespace: row.Namespace, Name: row.Name, UID: row.UID.String()}
			mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Identity: identity,
				Kind: datastore.ProductVariantMutationStatus, ExpectedResourceVersion: row.ResourceVersion,
				NextResourceVersion: "8", CandidateDigest: strings.Repeat("a", 64)}
			raw, err := json.Marshal(mutation)
			require.NoError(t, err)
			row.MutationIntent, row.WriteFence = optionalRelationText(string(raw)), optionalRelationText("status-fence")
			row.PendingBucket = optionalRelationText(variantPendingBucket(row.NamespaceUID, row.UID))
			currentPatch := patch
			expected := datastore.ErrConflict
			switch invalid {
			case "identity":
				identity.UID = uuid.NewString()
			case "version":
				currentPatch.ResourceVersion = "6"
			case "fence":
				row.WriteFence = optionalRelationText("other-fence")
			case "headless":
				expected = datastore.ErrProjectionNotReady
			}
			applied, err := store.compareProductVariantSourceStatusWithTranslation(t.Context(), &row, identity, currentPatch, "status-fence")
			require.False(t, applied)
			require.ErrorIs(t, err, expected)
		})
	}
}

func TestProductVariantParentStatusNoopPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	unchanged, err := store.productVariantParentStatusNoop(ctx, datastore.ProductVariantIdentity{}, datastore.ProductVariantStatusPatch{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, unchanged)
	unchanged, err = store.productVariantParentStatusNoop(t.Context(), datastore.ProductVariantIdentity{},
		datastore.ProductVariantStatusPatch{ResourceVersion: "7"})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument, "parent qualification cannot be omitted")
	require.False(t, unchanged)
}

func TestProductVariantSourceTranslationMutationAuthority(t *testing.T) {
	namespaceUID := uuid.NewString()
	proof, err := json.Marshal(translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{NamespaceUID: namespaceUID},
	})
	require.NoError(t, err)
	previous := string(proof)
	for _, state := range []string{"native", "legacy", "wrong kind", "creating", "retiring", "unscoped", "missing name"} {
		t.Run(state, func(t *testing.T) {
			mutation := translationTargetMutation{NamespaceUID: namespaceUID, Namespace: "shop", Kind: "ProductVariant",
				Name: "variant", UID: uuid.NewString(), CreationTimestamp: time.Now().UTC(), PreviousIdentity: &previous,
				NextIdentity: previous, VariantAuthority: true}
			switch state {
			case "legacy":
				mutation.VariantAuthority = false
			case "wrong kind":
				mutation.Kind = "Product"
			case "creating":
				mutation.Creating = true
				mutation.Name = "variant"
				mutation.PreviousIdentity = nil
			case "retiring":
				mutation.Retiring = true
			case "unscoped":
				mutation.NamespaceUID = ""
				mutation.NextIdentity = "{}"
				unscoped := "{}"
				mutation.PreviousIdentity = &unscoped
			case "missing name":
				mutation.Name = ""
			}
			raw, err := json.Marshal(mutation)
			require.NoError(t, err)
			decoded, err := decodeTranslationTargetMutation(mutation.Namespace, string(raw))
			if state == "native" || state == "legacy" {
				require.NoError(t, err)
				require.Equal(t, mutation.VariantAuthority, decoded.VariantAuthority)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
		})
	}
}

func TestProductVariantSourceFirstCombinationPreflight(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	applied, err := store.compareProductVariantSourceFirstCombination(ctx, nil, nil, "", "")
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceFirstCombination(t.Context(), nil, &datastore.ProductVariant{}, "7", "token")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
	applied, err = store.compareProductVariantSourceFirstCombination(t.Context(), &productVariantSourceRow{}, nil, "7", "token")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.False(t, applied)
}

func variantSourceRowFixture(t *testing.T) productVariantSourceRow {
	t.Helper()
	namespaceUID := uuid.New()
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: "shop", Name: "blue", RepositoryID: uuid.NewString(),
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), Generation: 3, ResourceVersion: "7",
		Revision: "main@accepted", SourcePath: "variants/blue.md", GitCommitSHA: "accepted",
		GitRef: "refs/heads/main", CreationActor: "creator", UpdateActor: "updater",
		UpdateTimestamp: time.Now().UTC().Truncate(time.Millisecond),
		Labels:          map[string]string{"keep": "Case"}, Annotations: map[string]string{"source": "unchanged"},
		SKU: "exact-SKU", ProductRefName: "parent",
		Spec: json.RawMessage(`{"sku":"exact-SKU","productRef":{"name":"parent"}}`),
		Body: "retained authored body", Status: json.RawMessage(`{"foreign":{"count":9007199254740993}}`),
		OwnerReferences: json.RawMessage(`[{"kind":"Repository","uid":"` + uuid.NewString() + `","unknown":{"count":9007199254740993}}]`),
		Finalizers:      []string{"foreign/cleanup"},
	}
	row := productVariantSourceRow{productVariantRow: *toProductVariantRow(variant), NamespaceUID: gocql.UUID(namespaceUID)}
	row.TranslationSourceIdentity = `{"NamespaceUID":"` + namespaceUID.String() + `","WriteToken":"translation-token","MaterialVersion":"material","Canceled":true,"MutationID":"retained-marker"}`
	row.WriteFence = optionalRelationText("variant-token")
	return row
}

func TestProductVariantSourceRowPreservesPrivateAndAuthoredEnvelope(t *testing.T) {
	row := variantSourceRowFixture(t)
	expected := fromProductVariantRow(&row.productVariantRow)
	source, err := row.source()
	require.NoError(t, err)
	require.Equal(t, row.NamespaceUID.String(), source.TranslationTargetSource.NamespaceUID)
	require.Equal(t, "translation-token", source.TranslationTargetSource.WriteToken)
	require.Equal(t, "variant-token", source.WriteFence)
	source.WriteFence = ""
	source.TranslationTargetSource = datastore.TranslationTargetSourceIdentity{}
	require.Equal(t, expected, source)
}

func TestProductVariantSourceRowRefusesUnprovedOrRetiredAuthority(t *testing.T) {
	for _, invalid := range []string{"missing incarnation", "replacement incarnation", "missing source", "bad source", "index mismatch", "malformed intent", "intent without token", "missing pending discovery", "pending discovery without intent", "retired"} {
		t.Run(invalid, func(t *testing.T) {
			row := variantSourceRowFixture(t)
			expectedError := datastore.ErrRepairRequired
			switch invalid {
			case "missing incarnation":
				row.NamespaceUID = gocql.UUID{}
			case "replacement incarnation":
				row.NamespaceUID = gocql.UUID(uuid.New())
			case "missing source":
				row.TranslationSourceIdentity = ""
			case "bad source":
				row.TranslationSourceIdentity = "{"
			case "index mismatch":
				row.SKU = "different"
			case "malformed intent":
				row.MutationIntent = optionalRelationText("{")
			case "pending discovery without intent":
				row.PendingBucket = optionalRelationText(variantPendingBucket(row.NamespaceUID, row.UID))
			case "intent without token", "missing pending discovery":
				intent := datastore.ProductVariantMutationIntent{
					OperationID: uuid.NewString(),
					Identity:    datastore.ProductVariantIdentity{Namespace: row.Namespace, Name: row.Name, UID: row.UID.String()},
					Kind:        datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: row.ResourceVersion, NextResourceVersion: "8",
				}

				raw, err := json.Marshal(intent)
				require.NoError(t, err)
				row.MutationIntent = optionalRelationText(string(raw))
				if invalid == "intent without token" {
					row.WriteFence = nil
				}
			case "retired":
				value := true
				row.TranslationRetired = &value
				expectedError = datastore.ErrNotFound
			}
			source, err := row.source()
			require.ErrorIs(t, err, expectedError)
			require.Nil(t, source)
		})
	}
}

func TestProductVariantSourceReadRejectsInputBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, input := range []struct {
		namespace string
		created   time.Time
		uid       string
	}{
		{"", time.Now(), uuid.NewString()},
		{"shop", time.Time{}, uuid.NewString()},
		{"shop", time.Now(), ""},
		{"shop", time.Now(), uuid.Nil.String()},
		{string([]byte{0xff}), time.Now(), uuid.NewString()},
	} {
		_, err := store.readProductVariantSource(t.Context(), input.namespace, input.created, input.uid)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.readProductVariantSource(ctx, "shop", time.Now(), uuid.NewString())
	require.ErrorIs(t, err, context.Canceled)
	err = store.closeProductVariantSource(ctx, "shop", time.Now(), uuid.NewString(),
		datastore.ProductVariantIdentity{}, "7", "token", false)
	require.ErrorIs(t, err, context.Canceled)
}

func TestProductVariantSourceHeadlessSKUPreflightBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.settleUnattachedProductVariantSKU(ctx, datastore.ProductVariantIdentity{}, "operation")
	require.ErrorIs(t, err, context.Canceled)
	for _, operation := range []string{"", strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)} {
		_, err := store.settleUnattachedProductVariantSKU(t.Context(), datastore.ProductVariantIdentity{}, operation)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	validOwner := productVariantClaimOwner{
		VariantUID: uuid.NewString(), CreationTimestamp: time.Now(), OperationID: "operation", WriteFence: "token",
	}
	_, err = store.reconcileFencedProductVariantSKUClaim(ctx, uuid.NewString(), "first", validOwner)
	require.ErrorIs(t, err, context.Canceled)
	for _, invalid := range []string{"namespace", "value", "uid", "birth", "operation", "token", "oversized"} {
		t.Run(invalid, func(t *testing.T) {
			scope, value, owner := uuid.NewString(), "first", validOwner
			switch invalid {
			case "namespace":
				scope = uuid.Nil.String()
			case "value":
				value = "\x00"
			case "uid":
				owner.VariantUID = "invalid"
			case "birth":
				owner.CreationTimestamp = time.Time{}
			case "operation":
				owner.OperationID = ""
			case "token":
				owner.WriteFence = ""
			case "oversized":
				owner.WriteFence = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			}
			_, err := store.reconcileFencedProductVariantSKUClaim(t.Context(), scope, value, owner)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		})
	}
}

func TestProductVariantSourceReservationBoundsIntentBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	id := uuid.NewString()
	intent := datastore.ProductVariantMutationIntent{
		OperationID: strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1),
		Identity:    datastore.ProductVariantIdentity{Namespace: "shop", Name: "blue", UID: id},
		Kind:        datastore.ProductVariantMutationUpdate, ExpectedResourceVersion: "7", NextResourceVersion: "8",
	}
	_, err := store.reserveProductVariantSource(t.Context(), "shop", time.Now(), id, intent)
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantSourceClaimLookupRejectsInputBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, input := range []struct {
		namespace, uid, value string
	}{
		{"", uuid.NewString(), "blue"},
		{"shop", uuid.Nil.String(), "blue"},
		{"shop", "not-a-uuid", "blue"},
		{"shop", uuid.NewString(), ""},
		{"shop", uuid.NewString(), " \t"},
		{"shop", uuid.NewString(), strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)},
	} {
		_, err := store.readProductVariantSourceByClaim(t.Context(), input.namespace, input.uid, input.value, false)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.readProductVariantSourceByClaim(ctx, "shop", uuid.NewString(), "blue", true)
	require.ErrorIs(t, err, context.Canceled)
}

func TestProductVariantSourcePublicationRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := store.compareProductVariantSourcePublication(ctx, nil, nil, "7", "token")
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.compareProductVariantSourcePublication(t.Context(), nil, nil, "7", "token")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	for _, kind := range []datastore.ProductVariantMutationKind{datastore.ProductVariantMutationUpdate, datastore.ProductVariantMutationAttach} {
		t.Run(string(kind), func(t *testing.T) {
			row := variantSourceRowFixture(t)
			current, err := row.source()
			require.NoError(t, err)
			candidate := *current
			candidate.ResourceVersion, candidate.Body = "8", "new body"
			digest, err := datastore.ProductVariantMutationDigest(&candidate)
			require.NoError(t, err)
			intent := datastore.ProductVariantMutationIntent{
				OperationID: uuid.NewString(), Identity: datastore.ProductVariantIdentity{Namespace: row.Namespace, Name: row.Name, UID: row.UID.String()},
				Kind: kind, ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: digest,
			}
			require.NoError(t, datastore.ReserveProductVariantMutation(current, intent, "new-token"))
			row.WriteFence, row.MutationIntent = optionalRelationText(current.WriteFence), optionalRelationText(string(current.MutationIntent))
			row.PendingBucket = optionalRelationText(variantPendingBucket(row.NamespaceUID, row.UID))
			expected := datastore.ErrProjectionNotReady
			if kind == datastore.ProductVariantMutationUpdate {
				candidate.Body = "not reserved"
				expected = datastore.ErrConflict
			}
			_, err = store.compareProductVariantSourcePublication(t.Context(), &row, &candidate, "7", current.WriteFence)
			require.ErrorIs(t, err, expected)
		})
	}
}
