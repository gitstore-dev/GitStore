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

func TestProductVariantOrdinaryDiscoveryTracksIdentityAndParent(t *testing.T) {
	namespace, parent, uid := uuid.NewString(), uuid.NewString(), uuid.NewString()
	row := &productVariantRow{
		Namespace: "shop", UID: mustParseUUID(uid), ProductRefName: "shirt",
		TranslationSourceIdentity: `{"NamespaceUID":"` + namespace + `"}`,
		OwnerReferences:           `[{"kind":"Product","uid":"` + parent + `"}]`,
	}
	require.NoError(t, setProductVariantDiscovery(row))
	require.Equal(t, mustParseUUID(namespace), row.NamespaceUID)
	require.Equal(t, variantDiscoveryBucket(datastore.ProductVariantCursorScope{
		Kind: "metadata", Namespace: "shop", NamespaceUID: namespace,
	}, row.UID), *row.NamespaceBucket)
	require.Equal(t, variantDiscoveryBucket(datastore.ProductVariantCursorScope{
		Kind: "metadata",
	}, row.UID), *row.GlobalBucket)
	require.Equal(t, variantDiscoveryBucket(datastore.ProductVariantCursorScope{
		Kind: "parent-name", Namespace: "shop", NamespaceUID: namespace, Parent: "shirt",
	}, row.UID), *row.ParentNameBucket)
	require.Equal(t, variantDiscoveryBucket(datastore.ProductVariantCursorScope{
		Kind: "product-uid", Namespace: "shop", NamespaceUID: namespace, Parent: parent,
	}, row.UID), *row.ParentUIDBucket)

	row.OwnerReferences, row.ProductRefName = "", ""
	require.NoError(t, setProductVariantDiscovery(row))
	require.Nil(t, row.ParentNameBucket)
	require.Nil(t, row.ParentUIDBucket)
	row.TranslationSourceIdentity = `{"NamespaceUID":"invalid"}`
	require.ErrorIs(t, setProductVariantDiscovery(row), datastore.ErrRepairRequired)
	row.TranslationSourceIdentity = `{}`
	require.ErrorIs(t, setProductVariantDiscovery(row), datastore.ErrRepairRequired)
}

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

func TestProductVariantEmptySKULookupPreflight(t *testing.T) {
	native := &scyllaDatastore{}
	variant, err := native.GetProductVariantBySKU(t.Context(), "shop", "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	require.Nil(t, variant)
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

func TestProductVariantBirthReceiptMutationValidation(t *testing.T) {
	namespaceUID := uuid.NewString()
	proof, err := json.Marshal(translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{NamespaceUID: namespaceUID},
	})
	require.NoError(t, err)
	for _, scenario := range []struct {
		name   string
		change func(*translationTargetMutation)
		valid  bool
	}{
		{name: "create", valid: true},
		{name: "wrong kind", change: func(m *translationTargetMutation) { m.Kind = "Product" }},
		{name: "update", change: func(m *translationTargetMutation) { m.Creating = false }},
		{name: "retire", change: func(m *translationTargetMutation) { m.Retiring = true }},
		{name: "owned authority", change: func(m *translationTargetMutation) { m.VariantAuthority = true }},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			mutation := translationTargetMutation{
				NamespaceUID: namespaceUID, Namespace: "shop", Kind: "ProductVariant", Name: "variant",
				UID: uuid.NewString(), CreationTimestamp: time.Now().UTC(), NextIdentity: string(proof),
				Creating: true, VariantBirthReceipt: true,
			}
			if scenario.change != nil {
				scenario.change(&mutation)
			}
			raw, err := json.Marshal(mutation)
			require.NoError(t, err)
			got, err := decodeTranslationTargetMutation(mutation.Namespace, string(raw))
			if scenario.valid {
				require.NoError(t, err)
				require.True(t, got.VariantBirthReceipt)
			} else {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			}
		})
	}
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
	row := productVariantSourceRow{productVariantRow: *toProductVariantRow(variant)}
	row.NamespaceUID = gocql.UUID(namespaceUID)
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
