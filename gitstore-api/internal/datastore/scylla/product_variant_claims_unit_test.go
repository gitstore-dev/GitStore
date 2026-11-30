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
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantNativeClaimsShareOperationAdmission(t *testing.T) {
	store := &scyllaDatastore{}
	provider, ok := any(store).(datastore.ProductVariantOperationBudgetProvider)
	require.True(t, ok, "direct native claims and the canonical decorator must share one budget")
	budget := provider.ProductVariantOperationBudget()
	var releases []func()
	var parentContext context.Context
	for range 32 {
		admitted, release, err := budget.Begin(t.Context(), 5*time.Second)
		require.NoError(t, err)
		parentContext = admitted
		releases = append(releases, release)
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	namespace, parent := uuid.NewString(), uuid.NewString()
	owner := productVariantClaimOwner{VariantUID: uuid.NewString(), CreationTimestamp: time.Now(),
		OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
	combination, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	dependency, releaseDependency, err := store.beginProductVariantClaim(parentContext)
	require.NoError(t, err, "a native primitive must reuse an admitted serial operation")
	deadline, ok := dependency.Deadline()
	require.True(t, ok)
	require.LessOrEqual(t, time.Until(deadline), 2*time.Second)
	releaseDependency()
	earlier, cancel := context.WithTimeout(parentContext, 50*time.Millisecond)
	defer cancel()
	dependency, releaseDependency, err = store.beginProductVariantClaim(earlier)
	require.NoError(t, err)
	deadline, ok = dependency.Deadline()
	require.True(t, ok)
	require.LessOrEqual(t, time.Until(deadline), 50*time.Millisecond)
	releaseDependency()
	skuPermission := datastore.ProductVariantSKUClaimEvidence{NamespaceUID: namespace, SKU: "sku",
		VariantUID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp, OperationID: owner.OperationID, WriteFence: owner.WriteFence}
	combinationPermission := datastore.ProductVariantCombinationClaimEvidence{NamespaceUID: namespace, ProductUID: parent,
		Hash: combination.Hash, CanonicalBytes: combination.Bytes, VariantUID: owner.VariantUID,
		CreationTimestamp: owner.CreationTimestamp, OperationID: owner.OperationID, WriteFence: owner.WriteFence}
	for name, invoke := range map[string]func(context.Context) error{
		"reserve name": func(ctx context.Context) error {
			return store.reserveProductVariantClaimSlot(ctx, namespace, "variant", false, owner)
		},
		"reserve sku": func(ctx context.Context) error {
			return store.reserveProductVariantClaimSlot(ctx, namespace, "sku", true, owner)
		},
		"read name": func(ctx context.Context) error {
			_, err := store.readProductVariantClaimOwner(ctx, namespace, "variant", false)
			return err
		},
		"read sku": func(ctx context.Context) error {
			_, err := store.readProductVariantClaimOwner(ctx, namespace, "sku", true)
			return err
		},
		"reserve combination": func(ctx context.Context) error {
			return store.reserveProductVariantCombinationSlot(ctx, namespace, parent, combination, owner)
		},
		"read combination": func(ctx context.Context) error {
			_, err := store.readProductVariantCombinationSlot(ctx, namespace, parent, combination.Hash)
			return err
		},
		"claim inventory": func(ctx context.Context) error {
			_, err := store.readProductVariantClaimPage(ctx, false, 0, nil, 1)
			return err
		},
		"combination inventory": func(ctx context.Context) error {
			_, err := store.readProductVariantCombinationPage(ctx, 0, nil, 1)
			return err
		},
		"owned claim": func(ctx context.Context) error {
			return store.markProductVariantClaimOwned(ctx, namespace, "sku", true, owner)
		},
		"close live claim": func(ctx context.Context) error {
			_, err := store.closeProductVariantLiveClaim(ctx, namespace, "sku", true, &owner)
			return err
		},
		"compare claim release": func(ctx context.Context) error {
			_, err := store.compareProductVariantClaimRelease(ctx, namespace, "sku", true, owner)
			return err
		},
		"compare combination release": func(ctx context.Context) error {
			_, err := store.compareProductVariantCombinationRelease(ctx, namespace, parent, combination.Hash, owner)
			return err
		},
		"close unstarted sku": func(ctx context.Context) error {
			_, err := store.CloseProductVariantUnstartedSKUClaim(ctx, skuPermission)
			return err
		},
		"close unstarted combination": func(ctx context.Context) error {
			_, err := store.CloseProductVariantUnstartedCombinationClaim(ctx, combinationPermission)
			return err
		},
		"replace retained sku": func(ctx context.Context) error {
			return store.replaceProductVariantRetainedSKUClaim(ctx, skuPermission, skuPermission, true)
		},
		"replace retained combination": func(ctx context.Context) error {
			return store.transitionProductVariantRetainedCombinationClaim(ctx, combinationPermission, combinationPermission, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, invoke(t.Context()), datastore.ErrProjectionNotReady, "overload must stop before accessing the native session")
			canceled, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, invoke(canceled), context.Canceled, "cancellation must stop before native storage even when capacity is full")
		})
	}
}

func TestProductVariantNamespaceInitialSourceCodec(t *testing.T) {
	owner := datastore.ProductVariantNamespaceOperation{
		Epoch: 1, OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationCreate,
		Phase: datastore.ProductVariantNamespacePreparing, ReservationWriteFence: uuid.NewString(),
		Source: datastore.ProductVariantUnstartedMutationClosure{
			Identity:     datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()},
			NamespaceUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond),
			ResourceVersion: "1", RevocationFence: uuid.NewString(),
		},
	}
	raw, err := encodeNamespaceCatalogOwner(owner)
	require.NoError(t, err)
	actual, err := decodeNamespaceCatalogOwner(raw)
	require.NoError(t, err)
	require.Equal(t, owner, actual)
	for _, invalid := range []string{"downgrade", "wrong kind", "before fence", "noninitial version", "coordinating", "mutation"} {
		t.Run(invalid, func(t *testing.T) {
			var record namespaceCatalogOwnerRecord
			require.NoError(t, json.Unmarshal([]byte(raw), &record))
			switch invalid {
			case "downgrade":
				record.Version = 1
			case "wrong kind":
				record.Operation.Kind = datastore.ProductVariantMutationUpdate
			case "before fence":
				record.Operation.Source.BeforeWriteFence = uuid.NewString()
			case "noninitial version":
				record.Operation.Source.ResourceVersion = "2"
			case "coordinating":
				record.Operation.Phase = datastore.ProductVariantNamespaceCoordinating
			case "mutation":
				record.Operation.MutationPermission = &datastore.ProductVariantMutationIntent{}
			}
			changed, err := json.Marshal(record)
			require.NoError(t, err)
			_, err = decodeNamespaceCatalogOwner(string(changed))
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	owner.MutationPermission = &datastore.ProductVariantMutationIntent{OperationID: owner.OperationID, Identity: owner.Source.Identity,
		Kind: owner.Kind, NextResourceVersion: "1", CandidateDigest: strings.Repeat("a", 64)}
	frozen, err := encodeNamespaceCatalogOwner(owner)
	require.NoError(t, err)
	actual, err = decodeNamespaceCatalogOwner(frozen)
	require.NoError(t, err)
	require.Equal(t, owner, actual)
	for _, invalid := range []string{"downgrade", "missing permission", "coordinating", "identity", "digest", "parent", "claim", "clock"} {
		t.Run("frozen/"+invalid, func(t *testing.T) {
			var record namespaceCatalogOwnerRecord
			require.NoError(t, json.Unmarshal([]byte(frozen), &record))
			switch invalid {
			case "downgrade":
				record.Version = 15
			case "missing permission":
				record.Operation.MutationPermission = nil
			case "coordinating":
				record.Operation.Phase = datastore.ProductVariantNamespaceCoordinating
			case "identity":
				record.Operation.MutationPermission.Identity.UID = uuid.NewString()
			case "digest":
				record.Operation.MutationPermission.CandidateDigest = ""
			case "parent":
				record.Operation.MutationPermission.ParentUID, record.Operation.MutationPermission.ParentEpoch = uuid.NewString(), 1
			case "claim":
				record.Operation.MutationPermission.NewClaimKeys = []string{"sku:undeclared"}
			case "clock":
				record.Operation.SourceClockPermission = &datastore.ProductVariantSourceClockPermission{
					Namespace: owner.Source.Identity.Namespace, Epoch: uuid.NewString(),
					CoverageEpoch: uuid.NewString(), RevocationEpoch: uuid.NewString(),
				}
			}
			changed, err := json.Marshal(record)
			require.NoError(t, err)
			_, err = decodeNamespaceCatalogOwner(string(changed))
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	owner.SourceClockPermission = &datastore.ProductVariantSourceClockPermission{
		Namespace: owner.Source.Identity.Namespace, Epoch: uuid.NewString(),
		CoverageEpoch: uuid.NewString(), RevocationEpoch: uuid.NewString(),
	}
	withClock, err := encodeNamespaceCatalogOwner(owner)
	require.NoError(t, err)
	actual, err = decodeNamespaceCatalogOwner(withClock)
	require.NoError(t, err)
	require.Equal(t, owner, actual)
	for _, invalid := range []string{"downgrade", "missing clock", "missing mutation", "namespace", "revocation", "coordinating"} {
		t.Run("clock/"+invalid, func(t *testing.T) {
			var record namespaceCatalogOwnerRecord
			require.NoError(t, json.Unmarshal([]byte(withClock), &record))
			switch invalid {
			case "downgrade":
				record.Version = 16
			case "missing clock":
				record.Operation.SourceClockPermission = nil
			case "missing mutation":
				record.Operation.MutationPermission = nil
			case "namespace":
				record.Operation.SourceClockPermission.Namespace = "other"
			case "revocation":
				record.Operation.SourceClockPermission.RevocationEpoch = record.Operation.ReservationWriteFence
			case "coordinating":
				record.Operation.Phase = datastore.ProductVariantNamespaceCoordinating
			}
			changed, err := json.Marshal(record)
			require.NoError(t, err)
			_, err = decodeNamespaceCatalogOwner(string(changed))
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	owner.TargetPermission = &datastore.ProductVariantTranslationTargetPermission{
		Target: datastore.TranslationTargetKey{NamespaceUID: owner.Source.NamespaceUID, APIVersion: "catalog.gitstore.dev/v1beta1",
			Kind: "ProductVariant", Name: owner.Source.Identity.Name},
		RevocationToken: uuid.NewString(),
	}
	withTarget, err := encodeNamespaceCatalogOwner(owner)
	require.NoError(t, err)
	actual, err = decodeNamespaceCatalogOwner(withTarget)
	require.NoError(t, err)
	require.Equal(t, owner, actual)
	for _, invalid := range []string{"downgrade", "missing target", "missing clock", "namespace", "version", "name", "material", "coordinating"} {
		t.Run("target/"+invalid, func(t *testing.T) {
			var record namespaceCatalogOwnerRecord
			require.NoError(t, json.Unmarshal([]byte(withTarget), &record))
			switch invalid {
			case "downgrade":
				record.Version = 17
			case "missing target":
				record.Operation.TargetPermission = nil
			case "missing clock":
				record.Operation.SourceClockPermission = nil
			case "namespace":
				record.Operation.TargetPermission.Target.NamespaceUID = uuid.NewString()
			case "version":
				record.Operation.TargetPermission.Target.APIVersion = "catalog.gitstore.dev/v2"
			case "name":
				record.Operation.TargetPermission.Target.Name = "other"
			case "material":
				target := record.Operation.TargetPermission.Target
				record.Operation.TargetPermission.Before = &datastore.TranslationTargetFence{Target: target, Token: uuid.NewString(),
					Phase: datastore.TranslationTargetStable, CreationTimestamp: owner.Source.CreationTimestamp,
					Evidence: &catalog.TranslationTargetEvidence{APIVersion: target.APIVersion, Kind: target.Kind, Name: target.Name,
						Namespace: owner.Source.Identity.Namespace, UID: owner.Source.Identity.UID, Generation: 1,
						ResourceVersion: "1", ContentDigest: strings.Repeat("a", 64)}}
			case "coordinating":
				record.Operation.Phase = datastore.ProductVariantNamespaceCoordinating
			}
			changed, err := json.Marshal(record)
			require.NoError(t, err)
			_, err = decodeNamespaceCatalogOwner(string(changed))
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	proof, err := json.Marshal(translationTargetSourceProof{Namespace: owner.Source.Identity.Namespace})
	require.NoError(t, err)
	owner.TargetWritePermission, err = planNamespaceCatalogTargetWrite(owner, datastore.TranslationTargetWriteIntent{
		ID: owner.OperationID, NextUID: owner.Source.Identity.UID, SourceDigest: strings.Repeat("b", 64),
		CreationTimestamp: owner.Source.CreationTimestamp, SourceProof: string(proof),
	})
	require.NoError(t, err)
	owner.SourceGeneration = 1
	withWrite, err := encodeNamespaceCatalogOwner(owner)
	require.NoError(t, err)
	actual, err = decodeNamespaceCatalogOwner(withWrite)
	require.NoError(t, err)
	require.Equal(t, owner, actual)
	for _, phase := range []datastore.ProductVariantNamespacePhase{datastore.ProductVariantNamespaceCoordinating, datastore.ProductVariantNamespaceRecovering} {
		current := owner
		current.Phase = phase
		raw, err := encodeNamespaceCatalogOwner(current)
		require.NoError(t, err)
		actual, err := decodeNamespaceCatalogOwner(raw)
		require.NoError(t, err)
		require.Equal(t, current, actual)
	}
	for _, invalid := range []string{"downgrade", "missing write", "missing target", "generation", "previous", "version", "backfill", "invalidate", "proof", "incomplete coordinating"} {
		t.Run("write/"+invalid, func(t *testing.T) {
			var record namespaceCatalogOwnerRecord
			require.NoError(t, json.Unmarshal([]byte(withWrite), &record))
			switch invalid {
			case "downgrade":
				record.Version = 18
			case "missing write":
				record.Operation.TargetWritePermission = nil
			case "missing target":
				record.Operation.TargetPermission = nil
			case "generation":
				record.Operation.SourceGeneration = 2
			case "previous":
				record.Operation.TargetWritePermission.Intent.PreviousUID = owner.Source.Identity.UID
			case "version":
				record.Operation.TargetWritePermission.Intent.ExpectedResourceVersion = "1"
			case "backfill":
				record.Operation.TargetWritePermission.Intent.Backfilling = true
			case "invalidate":
				record.Operation.TargetWritePermission.Intent.Invalidating = true
			case "proof":
				previous := `{"NamespaceUID":"` + owner.Source.NamespaceUID + `"}`
				changed, err := json.Marshal(translationTargetSourceProof{Namespace: owner.Source.Identity.Namespace, PreviousIdentity: &previous})
				require.NoError(t, err)
				record.Operation.TargetWritePermission.Intent.SourceProof = string(changed)
			case "incomplete coordinating":
				record.Operation.Phase = datastore.ProductVariantNamespaceCoordinating
				record.Operation.TargetWritePermission = nil
				record.Operation.SourceGeneration = 0
			}
			changed, err := json.Marshal(record)
			require.NoError(t, err)
			_, err = decodeNamespaceCatalogOwner(string(changed))
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
		})
	}
	for _, verified := range []int{0, 1} {
		current := owner
		current.Phase = datastore.ProductVariantNamespaceCoordinating
		current.OwnerPublication = &datastore.ProductVariantOwnerProjectionProgress{
			Digest: strings.Repeat("c", 64), Next: 2, Verified: verified,
		}
		progress, err := encodeNamespaceCatalogOwner(current)
		require.NoError(t, err)
		actual, err := decodeNamespaceCatalogOwner(progress)
		require.NoError(t, err)
		require.Equal(t, current, actual)
		phase := "publication"
		if verified > 0 {
			phase = "verification"
		}
		for _, invalid := range []string{"downgrade", "receipt format", "missing progress", "missing write", "generation", "preparing", "empty page", "verification overflow"} {
			t.Run("owner progress/"+phase+"/"+invalid, func(t *testing.T) {
				var record namespaceCatalogOwnerRecord
				require.NoError(t, json.Unmarshal([]byte(progress), &record))
				switch invalid {
				case "downgrade":
					record.Version = 19
				case "receipt format":
					record.Version = 21 - verified
				case "missing progress":
					record.Operation.OwnerPublication = nil
				case "missing write":
					record.Operation.TargetWritePermission = nil
				case "generation":
					record.Operation.SourceGeneration = 0
				case "preparing":
					record.Operation.Phase = datastore.ProductVariantNamespacePreparing
				case "empty page":
					record.Operation.OwnerPublication.Next = 0
				case "verification overflow":
					record.Operation.OwnerPublication.Verified = record.Operation.OwnerPublication.Next + 1
				}
				changed, err := json.Marshal(record)
				require.NoError(t, err)
				_, err = decodeNamespaceCatalogOwner(string(changed))
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
			})
		}
	}
}

func TestProductVariantNamespaceRetainedSKUClaimCodec(t *testing.T) {
	for _, invalid := range []string{"missing permission", "namespace", "value", "UID", "operation", "token", "birth", "identical image", "bounds",
		"old format", "missing before", "unknown nested"} {
		t.Run(invalid, func(t *testing.T) {
			owner := datastore.ProductVariantNamespaceOperation{
				Epoch: 1, OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
				Phase: datastore.ProductVariantNamespacePreparing, ReservationWriteFence: uuid.NewString(),
				Source: datastore.ProductVariantUnstartedMutationClosure{
					Identity:     datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()},
					NamespaceUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), ResourceVersion: "7",
					BeforeWriteFence: "before", RevocationFence: uuid.NewString(),
				},
			}
			owner.SKUClaimPermission = &datastore.ProductVariantSKUClaimEvidence{
				NamespaceUID: owner.Source.NamespaceUID, SKU: "exact", VariantUID: owner.Source.Identity.UID,
				CreationTimestamp: owner.Source.CreationTimestamp, OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence,
			}
			owner.SKUClaimBefore = &datastore.ProductVariantSKUClaimEvidence{
				NamespaceUID: owner.Source.NamespaceUID, SKU: "exact", VariantUID: uuid.NewString(),
				CreationTimestamp: owner.Source.CreationTimestamp, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			raw, err := encodeNamespaceCatalogOwner(owner)
			require.NoError(t, err)
			decoded, err := decodeNamespaceCatalogOwner(raw)
			require.NoError(t, err)
			require.Equal(t, owner, decoded)
			if invalid == "old format" || invalid == "missing before" || invalid == "unknown nested" {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(raw), &record))
				operation := record["operation"].(map[string]any)
				switch invalid {
				case "old format":
					record["version"] = float64(3)
				case "missing before":
					delete(operation, "skuClaimBefore")
				case "unknown nested":
					operation["skuClaimBefore"].(map[string]any)["unknown"] = true
				}
				changed, err := json.Marshal(record)
				require.NoError(t, err)
				_, err = decodeNamespaceCatalogOwner(string(changed))
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				return
			}
			switch invalid {
			case "missing permission":
				owner.SKUClaimPermission = nil
			case "namespace":
				owner.SKUClaimBefore.NamespaceUID = uuid.NewString()
			case "value":
				owner.SKUClaimBefore.SKU = "other"
			case "UID":
				owner.SKUClaimBefore.VariantUID = uuid.Nil.String()
			case "operation":
				owner.SKUClaimBefore.OperationID = "pv-claim-closed/v1/" + uuid.NewString()
			case "token":
				owner.SKUClaimBefore.WriteFence = ""
			case "birth":
				owner.SKUClaimBefore.CreationTimestamp = time.Time{}
			case "identical image":
				*owner.SKUClaimBefore = *owner.SKUClaimPermission
			case "bounds":
				owner.SKUClaimBefore.WriteFence = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			}
			_, err = encodeNamespaceCatalogOwner(owner)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		})
	}
}

func TestProductVariantNamespaceMutationPermissionCodec(t *testing.T) {
	for _, shape := range []string{"source", "head", "sku", "head and sku", "retained sku"} {
		t.Run(shape, func(t *testing.T) {
			owner := datastore.ProductVariantNamespaceOperation{
				Epoch: 1, OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
				Phase: datastore.ProductVariantNamespacePreparing, ReservationWriteFence: uuid.NewString(),
				Source: datastore.ProductVariantUnstartedMutationClosure{
					Identity:     datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()},
					NamespaceUID: uuid.NewString(), CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), ResourceVersion: "7",
					BeforeWriteFence: "before", RevocationFence: uuid.NewString(),
				},
			}
			intent := datastore.ProductVariantMutationIntent{
				OperationID: owner.OperationID, Kind: owner.Kind, Identity: owner.Source.Identity,
				ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: strings.Repeat("a", 64), Revision: "revision",
			}
			if strings.Contains(shape, "head") {
				owner.RelationPermission = &datastore.ProductVariantRelationHead{
					Key:   datastore.ProductVariantRelationKey{NamespaceUID: owner.Source.NamespaceUID, ProductUID: uuid.NewString()},
					Epoch: 2, Phase: datastore.ProductVariantRelationStable, ResourceVersion: "7",
				}
				intent.ParentUID, intent.ParentEpoch = owner.RelationPermission.Key.ProductUID, owner.RelationPermission.Epoch+1
			}
			if strings.Contains(shape, "sku") {
				owner.SKUClaimPermission = &datastore.ProductVariantSKUClaimEvidence{
					NamespaceUID: owner.Source.NamespaceUID, SKU: "exact", VariantUID: owner.Source.Identity.UID,
					CreationTimestamp: owner.Source.CreationTimestamp, OperationID: owner.OperationID, WriteFence: owner.ReservationWriteFence,
				}
				intent.NewClaimKeys = []string{"sku:exact"}
			}
			if shape == "retained sku" {
				owner.SKUClaimBefore = &datastore.ProductVariantSKUClaimEvidence{
					NamespaceUID: owner.Source.NamespaceUID, SKU: "exact", VariantUID: uuid.NewString(),
					CreationTimestamp: owner.Source.CreationTimestamp, OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
				}
			}
			legacy, err := encodeNamespaceCatalogOwner(owner)
			require.NoError(t, err)
			decoded, err := decodeNamespaceCatalogOwner(legacy)
			require.NoError(t, err)
			require.Equal(t, owner, decoded)
			owner.MutationPermission = &intent
			raw, err := encodeNamespaceCatalogOwner(owner)
			require.NoError(t, err)
			decoded, err = decodeNamespaceCatalogOwner(raw)
			require.NoError(t, err)
			require.Equal(t, owner, decoded)
			require.NoError(t, matchNamespaceCatalogMutation(decoded, intent))
			for _, field := range []string{"digest", "revision", "next version"} {
				changed := intent
				switch field {
				case "digest":
					changed.CandidateDigest = strings.Repeat("b", 64)
				case "revision":
					changed.Revision = "other"
				case "next version":
					changed.NextResourceVersion = "08"
				}
				require.ErrorIs(t, matchNamespaceCatalogMutation(decoded, changed), datastore.ErrConflict, field)
			}
			for _, invalid := range []string{"old format", "missing mutation", "unknown nested", "identity", "claim keys"} {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(raw), &record))
				operation := record["operation"].(map[string]any)
				mutation := operation["mutationPermission"].(map[string]any)
				switch invalid {
				case "old format":
					record["version"] = float64(4)
				case "missing mutation":
					delete(operation, "mutationPermission")
				case "unknown nested":
					mutation["unknown"] = true
				case "identity":
					mutation["identity"].(map[string]any)["uid"] = uuid.NewString()
				case "claim keys":
					mutation["newClaimKeys"] = []string{"sku:other"}
				}
				changed, err := json.Marshal(record)
				require.NoError(t, err)
				_, err = decodeNamespaceCatalogOwner(string(changed))
				require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
			}
			for _, invalid := range []string{"phase", "identity", "version", "bounds", "unfrozen head", "unfrozen claim"} {
				changedOwner, changedIntent := owner, intent
				expected := datastore.ErrInvalidArgument
				switch invalid {
				case "phase":
					changedOwner.Phase = datastore.ProductVariantNamespaceCoordinating
				case "identity":
					changedIntent.Identity.UID = uuid.NewString()
				case "version":
					changedIntent.ExpectedResourceVersion = "6"
				case "bounds":
					changedIntent.Revision = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
				case "unfrozen head":
					changedOwner.RelationPermission, changedOwner.MutationPermission = nil, nil
					changedIntent.ParentUID, changedIntent.ParentEpoch = uuid.NewString(), 1
					expected = datastore.ErrProjectionNotReady
				case "unfrozen claim":
					changedOwner.SKUClaimPermission, changedOwner.SKUClaimBefore, changedOwner.MutationPermission = nil, nil, nil
					changedIntent.NewClaimKeys = []string{"sku:exact"}
					expected = datastore.ErrProjectionNotReady
				}
				frozen, err := (&scyllaDatastore{}).FreezeProductVariantNamespaceMutation(t.Context(), changedOwner, changedIntent)
				require.ErrorIs(t, err, expected, invalid)
				require.Nil(t, frozen)
			}
			owner.SourceClockPermission = &datastore.ProductVariantSourceClockPermission{
				Namespace: owner.Source.Identity.Namespace, Epoch: uuid.NewString(), CoverageEpoch: uuid.Nil.String(), RevocationEpoch: uuid.NewString(),
			}
			raw, err = encodeNamespaceCatalogOwner(owner)
			require.NoError(t, err)
			decoded, err = decodeNamespaceCatalogOwner(raw)
			require.NoError(t, err)
			require.Equal(t, owner, decoded, "clock-bearing owners preserve all earlier optional permissions")
			for _, invalid := range []string{"old format", "missing clock", "missing mutation", "unknown nested", "namespace", "coverage", "reservation epoch", "revocation epoch"} {
				var record map[string]any
				require.NoError(t, json.Unmarshal([]byte(raw), &record))
				operation := record["operation"].(map[string]any)
				clock := operation["sourceClockPermission"].(map[string]any)
				switch invalid {
				case "old format":
					record["version"] = float64(5)
				case "missing clock":
					delete(operation, "sourceClockPermission")
				case "missing mutation":
					delete(operation, "mutationPermission")
				case "unknown nested":
					clock["unknown"] = true
				case "namespace":
					clock["namespace"] = "other"
				case "coverage":
					clock["coverageEpoch"] = "unknown"
				case "reservation epoch":
					clock["epoch"] = owner.ReservationWriteFence
				case "revocation epoch":
					clock["revocationEpoch"] = owner.ReservationWriteFence
				}
				changed, err := json.Marshal(record)
				require.NoError(t, err)
				_, err = decodeNamespaceCatalogOwner(string(changed))
				require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
			}
			for _, invalid := range []string{"phase", "missing mutation", "namespace", "epoch"} {
				changed := owner
				clock := *owner.SourceClockPermission
				changed.SourceClockPermission = &clock
				switch invalid {
				case "phase":
					changed.Phase = datastore.ProductVariantNamespaceCoordinating
				case "missing mutation":
					changed.MutationPermission = nil
				case "namespace":
					clock.Namespace = "other"
				case "epoch":
					clock.Epoch = "unknown"
				}
				frozen, err := (&scyllaDatastore{}).FreezeProductVariantNamespaceSourceClock(t.Context(), changed)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument, invalid)
				require.Nil(t, frozen)
			}
			for _, slot := range []string{"absent", "stable"} {
				t.Run(slot, func(t *testing.T) {
					targetOwner := owner
					target := datastore.TranslationTargetKey{NamespaceUID: owner.Source.NamespaceUID, APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Name: owner.Source.Identity.Name}
					permission := datastore.ProductVariantTranslationTargetPermission{Target: target, RevocationToken: uuid.NewString()}
					if slot == "stable" {
						permission.Before = &datastore.TranslationTargetFence{
							Target: target, Token: uuid.NewString(), Phase: datastore.TranslationTargetStable, CreationTimestamp: owner.Source.CreationTimestamp,
							Evidence: &catalog.TranslationTargetEvidence{
								APIVersion: target.APIVersion, Kind: target.Kind, Name: target.Name, UID: owner.Source.Identity.UID,
								Namespace: owner.Source.Identity.Namespace, Revision: "revision", Generation: 1, ResourceVersion: "7", ContentDigest: strings.Repeat("b", 64),
							},
						}
					}
					targetOwner.TargetPermission = &permission
					targetRaw, err := encodeNamespaceCatalogOwner(targetOwner)
					require.NoError(t, err)
					actual, err := decodeNamespaceCatalogOwner(targetRaw)
					require.NoError(t, err)
					require.Equal(t, targetOwner, actual)
					for _, invalid := range []string{"old format", "missing target", "missing clock", "missing mutation", "unknown permission", "unknown target", "namespace uid", "name", "kind", "revocation", "unknown before", "unknown evidence", "uid", "namespace", "birth", "before token", "combined bounds"} {
						if slot == "absent" && (invalid == "unknown before" || invalid == "unknown evidence" || invalid == "uid" || invalid == "namespace" || invalid == "birth" || invalid == "before token" || invalid == "combined bounds") {
							continue
						}
						var record map[string]any
						require.NoError(t, json.Unmarshal([]byte(targetRaw), &record))
						operation := record["operation"].(map[string]any)
						saved := operation["targetPermission"].(map[string]any)
						key := saved["Target"].(map[string]any)
						switch invalid {
						case "old format":
							record["version"] = float64(6)
						case "missing target":
							delete(operation, "targetPermission")
						case "missing clock":
							delete(operation, "sourceClockPermission")
						case "missing mutation":
							delete(operation, "mutationPermission")
						case "unknown permission":
							saved["unknown"] = true
						case "unknown target":
							key["unknown"] = true
						case "namespace uid":
							key["NamespaceUID"] = uuid.NewString()
						case "name":
							key["Name"] = "other"
						case "kind":
							key["Kind"] = "Product"
						case "revocation":
							saved["RevocationToken"] = owner.ReservationWriteFence
						default:
							before := saved["Before"].(map[string]any)
							evidence := before["Evidence"].(map[string]any)
							switch invalid {
							case "unknown before":
								before["unknown"] = true
							case "unknown evidence":
								evidence["unknown"] = true
							case "uid":
								evidence["uid"] = uuid.NewString()
							case "namespace":
								evidence["namespace"] = "other"
							case "birth":
								before["CreationTimestamp"] = owner.Source.CreationTimestamp.Add(time.Second)
							case "before token":
								before["Token"] = owner.ReservationWriteFence
							case "combined bounds":
								evidence["revision"] = strings.Repeat("\n", 16<<10)
								operation["mutationPermission"].(map[string]any)["revision"] = strings.Repeat("\n", 16<<10)
							}
						}
						changed, err := json.Marshal(record)
						require.NoError(t, err)
						_, err = decodeNamespaceCatalogOwner(string(changed))
						require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
					}
					previous, err := json.Marshal(translationTargetSourceRecord{
						TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{NamespaceUID: owner.Source.NamespaceUID},
					})
					require.NoError(t, err)
					previousRaw := string(previous)
					proof, err := json.Marshal(translationTargetSourceProof{Namespace: owner.Source.Identity.Namespace, PreviousIdentity: &previousRaw})
					require.NoError(t, err)
					write := datastore.TranslationTargetWriteIntent{
						ID: owner.OperationID, PreviousUID: owner.Source.Identity.UID, NextUID: owner.Source.Identity.UID,
						ExpectedResourceVersion: owner.Source.ResourceVersion, SourceDigest: "next", SourceProof: string(proof),
						CreationTimestamp: owner.Source.CreationTimestamp, Backfilling: slot == "absent",
					}
					expected := ""
					if permission.Before != nil {
						expected = permission.Before.Token
					}
					targetOwner.TargetWritePermission, err = datastore.PlanTranslationTargetWrite(permission.Before, target, write, expected)
					require.NoError(t, err)
					writeRaw, err := encodeNamespaceCatalogOwner(targetOwner)
					require.NoError(t, err)
					actual, err = decodeNamespaceCatalogOwner(writeRaw)
					require.NoError(t, err)
					require.Equal(t, targetOwner, actual, "intended target token and complete source proof must roundtrip")
					frozenGeneration := targetOwner
					frozenGeneration.SourceGeneration = 3
					generationRaw, err := encodeNamespaceCatalogOwner(frozenGeneration)
					require.NoError(t, err)
					actual, err = decodeNamespaceCatalogOwner(generationRaw)
					require.NoError(t, err)
					require.Equal(t, frozenGeneration, actual)
					for _, invalid := range []string{"old format", "future format", "missing generation", "zero generation", "negative generation", "missing write"} {
						var record map[string]any
						require.NoError(t, json.Unmarshal([]byte(generationRaw), &record))
						operation := record["operation"].(map[string]any)
						switch invalid {
						case "old format":
							record["version"] = 8
						case "future format":
							record["version"] = 11
						case "missing generation":
							delete(operation, "sourceGeneration")
						case "zero generation":
							operation["sourceGeneration"] = 0
						case "negative generation":
							operation["sourceGeneration"] = -1
						case "missing write":
							delete(operation, "targetWritePermission")
						}
						changed, err := json.Marshal(record)
						require.NoError(t, err)
						_, err = decodeNamespaceCatalogOwner(string(changed))
						require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
					}
					if shape == "head" {
						publication := frozenGeneration
						publication.Kind = datastore.ProductVariantMutationAttach
						mutation := *publication.MutationPermission
						mutation.Kind = publication.Kind
						publication.MutationPermission = &mutation
						publication.OwnerPublication = &datastore.ProductVariantOwnerProjectionProgress{
							Digest: strings.Repeat("a", 64), Next: datastore.MaxOwnerDependentPageSize,
						}
						for _, phase := range []datastore.ProductVariantNamespacePhase{datastore.ProductVariantNamespaceCoordinating, datastore.ProductVariantNamespaceClosed} {
							publication.Phase = phase
							raw, err := encodeNamespaceCatalogOwner(publication)
							require.NoError(t, err)
							actual, err := decodeNamespaceCatalogOwner(raw)
							require.NoError(t, err)
							require.Equal(t, publication, actual)
							for _, invalid := range []string{"old format", "future format", "missing progress", "unknown progress", "digest", "zero", "overlarge", "preparing", "missing generation", "missing head"} {
								var record map[string]any
								require.NoError(t, json.Unmarshal([]byte(raw), &record))
								operation := record["operation"].(map[string]any)
								progress := operation["ownerPublication"].(map[string]any)
								switch invalid {
								case "old format":
									record["version"] = 10
								case "future format":
									record["version"] = 14
								case "missing progress":
									delete(operation, "ownerPublication")
								case "unknown progress":
									progress["unknown"] = true
								case "digest":
									progress["digest"] = strings.Repeat("A", 64)
								case "zero":
									progress["next"] = 0
								case "overlarge":
									progress["next"] = translation.MaxDocumentBytes + 1
								case "preparing":
									operation["phase"] = datastore.ProductVariantNamespacePreparing
								case "missing generation":
									delete(operation, "sourceGeneration")
								case "missing head":
									delete(operation, "relationPermission")
								}
								changed, err := json.Marshal(record)
								require.NoError(t, err)
								_, err = decodeNamespaceCatalogOwner(string(changed))
								require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
							}
							for _, verified := range []int{1, publication.OwnerPublication.Next} {
								checking := publication
								progress := *publication.OwnerPublication
								progress.Verified = verified
								checking.OwnerPublication = &progress
								raw, err := encodeNamespaceCatalogOwner(checking)
								require.NoError(t, err)
								actual, err := decodeNamespaceCatalogOwner(raw)
								require.NoError(t, err)
								require.Equal(t, checking, actual)
								for _, invalid := range []string{"old format", "future format", "missing verification", "negative", "beyond publication"} {
									var record map[string]any
									require.NoError(t, json.Unmarshal([]byte(raw), &record))
									progress := record["operation"].(map[string]any)["ownerPublication"].(map[string]any)
									switch invalid {
									case "old format":
										record["version"] = 12
									case "future format":
										record["version"] = 14
									case "missing verification":
										delete(progress, "verified")
									case "negative":
										progress["verified"] = -1
									case "beyond publication":
										progress["verified"] = checking.OwnerPublication.Next + 1
									}
									changed, err := json.Marshal(record)
									require.NoError(t, err)
									_, err = decodeNamespaceCatalogOwner(string(changed))
									require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
								}
							}
						}
					}
					if shape == "source" {
						retirement := targetOwner
						retirement.Kind, retirement.Phase = datastore.ProductVariantMutationRemove, datastore.ProductVariantNamespaceCoordinating
						mutation := *retirement.MutationPermission
						mutation.Kind, mutation.NextResourceVersion = retirement.Kind, ""
						retirement.MutationPermission = &mutation
						retirement.TargetWritePermission = nil
						retirementWrite := write
						retirementWrite.Deleting, retirementWrite.Backfilling, retirementWrite.NextUID = true, false, ""
						retirement.TargetWritePermission, err = planNamespaceCatalogTargetWrite(retirement, retirementWrite)
						require.NoError(t, err)
						retirement.RetiredOwnerCleanup = &datastore.ProductVariantRetiredOwnerCleanup{
							Digest: strings.Repeat("a", 64), Next: datastore.MaxOwnerDependentPageSize,
						}
						for _, phase := range []datastore.ProductVariantNamespacePhase{datastore.ProductVariantNamespaceCoordinating, datastore.ProductVariantNamespaceClosed} {
							retirement.Phase = phase
							raw, err := encodeNamespaceCatalogOwner(retirement)
							require.NoError(t, err)
							actual, err := decodeNamespaceCatalogOwner(raw)
							require.NoError(t, err)
							require.Equal(t, retirement, actual)
							for _, invalid := range []string{"old format", "future format", "missing progress", "unknown progress", "digest", "uppercase digest", "zero", "negative", "overlarge", "attachment verification", "preparing", "recovering", "missing write", "kind"} {
								var record map[string]any
								require.NoError(t, json.Unmarshal([]byte(raw), &record))
								operation := record["operation"].(map[string]any)
								progress := operation["retiredOwnerCleanup"].(map[string]any)
								switch invalid {
								case "old format":
									record["version"] = 8
								case "future format":
									record["version"] = 10
								case "missing progress":
									delete(operation, "retiredOwnerCleanup")
								case "unknown progress":
									progress["unknown"] = true
								case "digest":
									progress["digest"] = "missing"
								case "uppercase digest":
									progress["digest"] = strings.Repeat("A", 64)
								case "zero":
									progress["next"] = 0
								case "negative":
									progress["next"] = -1
								case "overlarge":
									progress["next"] = translation.MaxDocumentBytes + 1
								case "attachment verification":
									progress["verified"] = 1
								case "preparing":
									operation["phase"] = datastore.ProductVariantNamespacePreparing
								case "recovering":
									operation["phase"] = datastore.ProductVariantNamespaceRecovering
								case "missing write":
									delete(operation, "targetWritePermission")
								case "kind":
									operation["kind"] = datastore.ProductVariantMutationUpdate
								}
								changed, err := json.Marshal(record)
								require.NoError(t, err)
								_, err = decodeNamespaceCatalogOwner(string(changed))
								require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
							}
						}
						retirement.SourceGeneration = 3
						raw, err := encodeNamespaceCatalogOwner(retirement)
						require.NoError(t, err)
						actual, err := decodeNamespaceCatalogOwner(raw)
						require.NoError(t, err)
						require.Equal(t, retirement, actual, "Generation proof must retain durable retirement cleanup progress")
					}
					for _, invalid := range []string{"old format", "missing write", "missing target", "unknown write", "unknown intent", "scope", "id", "uid", "version", "birth", "phase", "reservation token", "revocation token", "before token", "zero token", "proof", "proof namespace", "proof unknown", "previous scope", "previous unknown", "bounds"} {
						if slot == "absent" && (invalid == "before token" || invalid == "bounds") {
							continue
						}
						var record map[string]any
						require.NoError(t, json.Unmarshal([]byte(writeRaw), &record))
						operation := record["operation"].(map[string]any)
						saved := operation["targetWritePermission"].(map[string]any)
						intent := saved["Intent"].(map[string]any)
						switch invalid {
						case "old format":
							record["version"] = float64(7)
						case "missing write":
							delete(operation, "targetWritePermission")
						case "missing target":
							delete(operation, "targetPermission")
						case "unknown write":
							saved["unknown"] = true
						case "unknown intent":
							intent["unknown"] = true
						case "scope":
							saved["Target"].(map[string]any)["NamespaceUID"] = uuid.NewString()
						case "id":
							intent["ID"] = uuid.NewString()
						case "uid":
							intent["NextUID"] = uuid.NewString()
						case "version":
							intent["ExpectedResourceVersion"] = "8"
						case "birth":
							intent["CreationTimestamp"] = owner.Source.CreationTimestamp.Add(time.Second)
						case "phase":
							saved["Phase"] = datastore.TranslationTargetStable
						case "reservation token":
							saved["Token"] = owner.ReservationWriteFence
						case "revocation token":
							saved["Token"] = permission.RevocationToken
						case "before token":
							saved["Token"] = permission.Before.Token
						case "zero token":
							saved["Token"] = uuid.Nil.String()
						case "proof":
							intent["SourceProof"] = "unknown"
						case "bounds":
							revision := strings.Repeat("\n", 16<<10)
							saved["Evidence"].(map[string]any)["revision"] = revision
							operation["targetPermission"].(map[string]any)["Before"].(map[string]any)["Evidence"].(map[string]any)["revision"] = revision
						default:
							var changedProof map[string]any
							require.NoError(t, json.Unmarshal(proof, &changedProof))
							switch invalid {
							case "proof namespace":
								changedProof["Namespace"] = "other"
							case "proof unknown":
								changedProof["unknown"] = true
							default:
								var changedPrevious map[string]any
								require.NoError(t, json.Unmarshal(previous, &changedPrevious))
								if invalid == "previous scope" {
									changedPrevious["NamespaceUID"] = uuid.NewString()
								} else {
									changedPrevious["unknown"] = true
								}
								encoded, err := json.Marshal(changedPrevious)
								require.NoError(t, err)
								changedProof["PreviousIdentity"] = string(encoded)
							}
							encoded, err := json.Marshal(changedProof)
							require.NoError(t, err)
							intent["SourceProof"] = string(encoded)
						}
						changed, err := json.Marshal(record)
						require.NoError(t, err)
						_, err = decodeNamespaceCatalogOwner(string(changed))
						require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
					}
					for _, invalid := range []string{"phase", "missing target", "missing write", "missing clock", "token", "scope"} {
						changed := targetOwner
						changed.Phase = datastore.ProductVariantNamespaceCoordinating
						changed.TargetWritePermission = datastore.CloneTranslationTargetFence(targetOwner.TargetWritePermission)
						switch invalid {
						case "phase":
							changed.Phase = datastore.ProductVariantNamespacePreparing
						case "missing target":
							changed.TargetPermission = nil
						case "missing write":
							changed.TargetWritePermission = nil
						case "missing clock":
							changed.SourceClockPermission = nil
						case "token":
							changed.TargetWritePermission.Token = changed.ReservationWriteFence
						case "scope":
							changed.TargetWritePermission.Target.NamespaceUID = uuid.NewString()
						}
						_, err := (&scyllaDatastore{}).ReserveProductVariantNamespaceTarget(t.Context(), changed)
						require.ErrorIs(t, err, datastore.ErrInvalidArgument, invalid)
						require.ErrorIs(t, (&scyllaDatastore{}).CloseProductVariantNamespaceTarget(t.Context(), changed), datastore.ErrInvalidArgument, invalid)
						require.ErrorIs(t, (&scyllaDatastore{}).CloseProductVariantNamespaceTargetPending(t.Context(), changed), datastore.ErrInvalidArgument, invalid)
						require.ErrorIs(t, (&scyllaDatastore{}).CloseProductVariantNamespaceTargetDiscovery(t.Context(), changed), datastore.ErrInvalidArgument, invalid)
					}
					for _, invalid := range []string{"phase", "missing target", "missing clock", "id", "uid", "version", "birth", "intent bounds"} {
						changed, changedWrite := targetOwner, write
						changed.TargetWritePermission = nil
						switch invalid {
						case "phase":
							changed.Phase = datastore.ProductVariantNamespaceCoordinating
						case "missing target":
							changed.TargetPermission = nil
						case "missing clock":
							changed.SourceClockPermission = nil
						case "id":
							changedWrite.ID = uuid.NewString()
						case "uid":
							changedWrite.NextUID = uuid.NewString()
						case "version":
							changedWrite.ExpectedResourceVersion = "8"
						case "birth":
							changedWrite.CreationTimestamp = changedWrite.CreationTimestamp.Add(time.Second)
						case "intent bounds":
							changedWrite.SourcePath = strings.Repeat("x", datastore.MaxTranslationTargetIntentBytes)
						}
						_, err := (&scyllaDatastore{}).FreezeProductVariantNamespaceTargetWrite(t.Context(), changed, changedWrite)
						require.ErrorIs(t, err, datastore.ErrInvalidArgument, invalid)
					}
				})
			}
			for _, invalid := range []string{"phase", "missing clock", "missing mutation"} {
				changed := owner
				switch invalid {
				case "phase":
					changed.Phase = datastore.ProductVariantNamespaceCoordinating
				case "missing clock":
					changed.SourceClockPermission = nil
				case "missing mutation":
					changed.MutationPermission = nil
				}
				frozen, err := (&scyllaDatastore{}).FreezeProductVariantNamespaceTarget(t.Context(), changed)
				require.ErrorIs(t, err, datastore.ErrInvalidArgument, invalid)
				require.Nil(t, frozen)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := (&scyllaDatastore{}).FreezeProductVariantNamespaceMutation(ctx, datastore.ProductVariantNamespaceOperation{}, datastore.ProductVariantMutationIntent{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = (&scyllaDatastore{}).FreezeProductVariantNamespaceSourceClock(ctx, datastore.ProductVariantNamespaceOperation{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = (&scyllaDatastore{}).FreezeProductVariantNamespaceTarget(ctx, datastore.ProductVariantNamespaceOperation{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = (&scyllaDatastore{}).FreezeProductVariantNamespaceTargetWrite(ctx, datastore.ProductVariantNamespaceOperation{}, datastore.TranslationTargetWriteIntent{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = (&scyllaDatastore{}).ReserveProductVariantNamespaceTarget(ctx, datastore.ProductVariantNamespaceOperation{})
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, (&scyllaDatastore{}).CloseProductVariantNamespaceTarget(ctx, datastore.ProductVariantNamespaceOperation{}), context.Canceled)
	require.ErrorIs(t, (&scyllaDatastore{}).CloseProductVariantNamespaceTargetPending(ctx, datastore.ProductVariantNamespaceOperation{}), context.Canceled)
	require.ErrorIs(t, (&scyllaDatastore{}).CloseProductVariantNamespaceTargetDiscovery(ctx, datastore.ProductVariantNamespaceOperation{}), context.Canceled)
}

func TestProductVariantSourceClockClosureRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, invalid := range []string{"namespace", "UTF8", "NUL", "bounds", "epoch", "coverage", "revocation", "zero revocation", "same epoch"} {
		t.Run(invalid, func(t *testing.T) {
			permission := datastore.ProductVariantSourceClockPermission{
				Namespace: "shop", Epoch: uuid.NewString(), CoverageEpoch: uuid.Nil.String(), RevocationEpoch: uuid.NewString(),
			}
			switch invalid {
			case "namespace":
				permission.Namespace = ""
			case "UTF8":
				permission.Namespace = string([]byte{0xff})
			case "NUL":
				permission.Namespace = "shop\x00"
			case "bounds":
				permission.Namespace = strings.Repeat("x", 254)
			case "epoch":
				permission.Epoch = "unknown"
			case "coverage":
				permission.CoverageEpoch = "unknown"
			case "revocation":
				permission.RevocationEpoch = "550E8400-E29B-41D4-A716-446655440000"
			case "zero revocation":
				permission.RevocationEpoch = uuid.Nil.String()
			case "same epoch":
				permission.RevocationEpoch = permission.Epoch
			}
			require.ErrorIs(t, store.CloseProductVariantUnstartedSourceClock(t.Context(), permission), datastore.ErrInvalidArgument)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.CloseProductVariantUnstartedSourceClock(ctx, datastore.ProductVariantSourceClockPermission{}), context.Canceled)
	require.ErrorIs(t, store.ReserveProductVariantNamespaceSourceClock(ctx, datastore.ProductVariantNamespaceOperation{}), context.Canceled)
	require.ErrorIs(t, store.ReserveProductVariantNamespaceSourceClock(t.Context(), datastore.ProductVariantNamespaceOperation{}), datastore.ErrInvalidArgument)
	require.ErrorIs(t, store.CloseProductVariantNamespaceSourceClock(ctx, datastore.ProductVariantNamespaceOperation{}), context.Canceled)
	require.ErrorIs(t, store.CloseProductVariantNamespaceSourceClock(t.Context(), datastore.ProductVariantNamespaceOperation{}), datastore.ErrInvalidArgument)
	_, err := store.CloseProductVariantNamespaceRelation(ctx, datastore.ProductVariantNamespaceOperation{})
	require.ErrorIs(t, err, context.Canceled)
	_, err = store.CloseProductVariantNamespaceRelation(t.Context(), datastore.ProductVariantNamespaceOperation{})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestProductVariantTranslationTargetClosureRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	target := datastore.TranslationTargetKey{NamespaceUID: uuid.NewString(), APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Name: "variant"}
	permission := datastore.ProductVariantTranslationTargetPermission{
		Target: target, RevocationToken: uuid.NewString(),
		Before: &datastore.TranslationTargetFence{Target: target, Token: uuid.NewString(), Phase: datastore.TranslationTargetStable},
	}
	for _, state := range []string{"target", "kind", "revocation", "zero revocation", "same token", "before scope", "before token", "started", "birth precision", "bounds"} {
		t.Run(state, func(t *testing.T) {
			invalid := permission
			invalid.Before = datastore.CloneTranslationTargetFence(permission.Before)
			switch state {
			case "target":
				invalid.Target.Name = ""
			case "kind":
				invalid.Target.Kind = "Product"
				invalid.Before.Target = invalid.Target
			case "revocation":
				invalid.RevocationToken = "unknown"
			case "zero revocation":
				invalid.RevocationToken = uuid.Nil.String()
			case "same token":
				invalid.RevocationToken = invalid.Before.Token
			case "before scope":
				invalid.Before.Target.Name = "foreign"
			case "before token":
				invalid.Before.Token = "unknown"
			case "started":
				invalid.Before.Phase = datastore.TranslationTargetUpdating
			case "birth precision":
				invalid.Before.CreationTimestamp = time.Now().UTC().Truncate(time.Millisecond).Add(time.Nanosecond)
			case "bounds":
				invalid.Before.Evidence = &catalog.TranslationTargetEvidence{APIVersion: target.APIVersion, Kind: target.Kind,
					Namespace: strings.Repeat("\n", datastore.MaxTranslationTargetIntentBytes), Name: target.Name,
					UID: uuid.NewString(), Generation: 1, ResourceVersion: "7", ContentDigest: "before",
					Revision: strings.Repeat("\n", datastore.MaxTranslationTargetIntentBytes)}
			}
			require.ErrorIs(t, store.CloseProductVariantUnstartedTranslationTarget(t.Context(), invalid), datastore.ErrInvalidArgument)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.CloseProductVariantUnstartedTranslationTarget(ctx, permission), context.Canceled)
}

func TestProductVariantNamespaceStatusClosureRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	operation := datastore.ProductVariantNamespaceOperation{
		Phase: datastore.ProductVariantNamespaceCoordinating, Kind: datastore.ProductVariantMutationStatus,
	}
	require.ErrorIs(t, store.CloseProductVariantNamespaceStatusSource(t.Context(), operation), datastore.ErrInvalidArgument)
	require.ErrorIs(t, store.CompleteProductVariantNamespaceStatusTarget(t.Context(), operation), datastore.ErrInvalidArgument)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.CloseProductVariantNamespaceStatusSource(ctx, operation), context.Canceled)
	require.ErrorIs(t, store.CompleteProductVariantNamespaceStatusTarget(ctx, operation), context.Canceled)
}

func TestProductVariantNamespaceClockOwnerCodec(t *testing.T) {
	namespaceUID, uid, operation, token := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	previous := `{"NamespaceUID":"` + namespaceUID + `","WriteToken":"source"}`
	mutation := translationTargetMutation{
		NamespaceUID: namespaceUID, Namespace: "shop", Kind: "ProductVariant", Name: "variant", APIVersion: "catalog.gitstore.dev/v1beta1",
		UID: uid, CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), PreviousIdentity: &previous, NextIdentity: previous,
		CancellationToken: token, VariantAuthority: true, VariantNamespaceOperation: operation,
	}
	raw, err := json.Marshal(mutation)
	require.NoError(t, err)
	decoded, err := decodeTranslationTargetMutation("shop", string(raw))
	require.NoError(t, err)
	require.Equal(t, mutation, decoded)
	for _, invalid := range []string{"operation", "zero operation", "token", "unproved", "creation", "retirement", "kind", "unknown field"} {
		changed := mutation
		switch invalid {
		case "operation":
			changed.VariantNamespaceOperation = "unknown"
		case "zero operation":
			changed.VariantNamespaceOperation = uuid.Nil.String()
		case "token":
			changed.CancellationToken = "unknown"
		case "unproved":
			changed.VariantAuthority = false
		case "creation":
			changed.Creating = true
		case "retirement":
			changed.Retiring = true
		case "kind":
			changed.Kind = "Product"
		}
		raw, err := json.Marshal(changed)
		require.NoError(t, err)
		if invalid == "unknown field" {
			raw = append(raw[:len(raw)-1], []byte(`,"unknown":true}`)...)
		}
		_, err = decodeTranslationTargetMutation("shop", string(raw))
		require.ErrorIs(t, err, datastore.ErrRepairRequired, invalid)
	}
	mutation.VariantNamespaceOperation = ""
	raw, err = json.Marshal(mutation)
	require.NoError(t, err)
	_, err = decodeTranslationTargetMutation("shop", string(raw))
	require.NoError(t, err, "unowned source clocks retain their existing codec")
	store := &scyllaDatastore{}
	mutation.VariantNamespaceOperation = operation
	require.ErrorIs(t, store.cancelTranslationTargetMutation(t.Context(), mutation), datastore.ErrProjectionNotReady)
	raw, err = json.Marshal(mutation)
	require.NoError(t, err)
	require.ErrorIs(t, store.releaseTranslationTargetMutation(t.Context(), mutation.Namespace, translationTargetMutationClock{Owner: string(raw)}),
		datastore.ErrProjectionNotReady)
	mutation.Creating, mutation.PreviousIdentity, mutation.VariantInitialOperation = true, nil, operation
	for _, invalid := range []string{"valid", "missing operation", "different operation", "previous source"} {
		t.Run("creation/"+invalid, func(t *testing.T) {
			changed := mutation
			switch invalid {
			case "missing operation":
				changed.VariantInitialOperation = ""
			case "different operation":
				changed.VariantInitialOperation = uuid.NewString()
			case "previous source":
				changed.PreviousIdentity = &previous
			}
			raw, err := json.Marshal(changed)
			require.NoError(t, err)
			_, err = decodeTranslationTargetMutation("shop", string(raw))
			if invalid != "valid" {
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				return
			}
			require.NoError(t, err)
			require.ErrorIs(t, store.cancelTranslationTargetMutation(t.Context(), changed), datastore.ErrProjectionNotReady)
			require.ErrorIs(t, store.releaseTranslationTargetMutation(t.Context(), changed.Namespace, translationTargetMutationClock{Owner: string(raw)}),
				datastore.ErrProjectionNotReady, "generic clock recovery cannot release Namespace-owned creation")
		})
	}
}

func TestProductVariantClaimRejectsUnboundedWorkBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, invalid := range []string{"value", "operation", "token", "aggregate", "NUL", "UTF8"} {
		t.Run(invalid, func(t *testing.T) {
			value := "sku"
			owner := productVariantClaimOwner{
				VariantUID: uuid.NewString(), CreationTimestamp: time.Now().UTC(),
				OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			oversized := strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)
			switch invalid {
			case "value":
				value = oversized
			case "operation":
				owner.OperationID = oversized
			case "token":
				owner.WriteFence = oversized
			case "aggregate":
				value = oversized[:datastore.MaxProductVariantIntentBytes/2]
				owner.OperationID = value
			case "NUL":
				value = "sku\x00"
			case "UTF8":
				value = string([]byte{0xff})
			}
			require.ErrorIs(t, store.reserveProductVariantClaim(t.Context(), uuid.NewString(), value, true, owner), datastore.ErrInvalidArgument)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, store.reserveProductVariantClaim(ctx, "", "", true, productVariantClaimOwner{}), context.Canceled)
}

func TestProductVariantSKUClaimClosureRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, invalid := range []string{"namespace", "UID", "birth", "operation", "token", "value", "aggregate", "encoded bounds"} {
		t.Run(invalid, func(t *testing.T) {
			permission := datastore.ProductVariantSKUClaimEvidence{
				NamespaceUID: uuid.NewString(), SKU: "exact", VariantUID: uuid.NewString(),
				CreationTimestamp: time.Now().UTC(), OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}
			switch invalid {
			case "namespace":
				permission.NamespaceUID = "shop"
			case "UID":
				permission.VariantUID = uuid.Nil.String()
			case "birth":
				permission.CreationTimestamp = time.Time{}
			case "operation":
				permission.OperationID = "pv-claim-closed/v1/" + uuid.NewString()
			case "token":
				permission.WriteFence = ""
			case "value":
				permission.SKU = "sku\x00"
			case "aggregate":
				permission.SKU = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			case "encoded bounds":
				permission.SKU = strings.Repeat("x", datastore.MaxProductVariantIntentBytes-len(permission.OperationID)-len(permission.WriteFence))
			}
			applied, err := store.CloseProductVariantUnstartedSKUClaim(t.Context(), permission)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.False(t, applied)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	applied, err := store.CloseProductVariantUnstartedSKUClaim(ctx, datastore.ProductVariantSKUClaimEvidence{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, applied)
	owner := productVariantClaimOwner{VariantUID: uuid.NewString(), CreationTimestamp: time.Now(), WriteFence: uuid.NewString()}
	for _, marker := range []string{"pv-claim-closed/v1/" + uuid.NewString(), "pv-claim-closed/v9/" + uuid.NewString(),
		"pv-claim-owned/v1/" + uuid.NewString(), "pv-claim-owned/v9/" + uuid.NewString()} {
		owner.OperationID = marker
		require.ErrorIs(t, store.reserveProductVariantClaim(t.Context(), uuid.NewString(), "exact", true, owner), datastore.ErrInvalidArgument,
			"callers cannot author a retained marker through ordinary reservation")
	}
	owner.OperationID, owner.Owned = uuid.NewString(), true
	require.ErrorIs(t, store.reserveProductVariantClaim(t.Context(), uuid.NewString(), "exact", true, owner), datastore.ErrInvalidArgument)
	for _, invalid := range []string{"operation", "encoded bounds", "closure encoded bounds"} {
		t.Run("owned "+invalid, func(t *testing.T) {
			changed := owner
			value := "exact"
			if invalid == "operation" {
				changed.OperationID = "not-a-uuid"
			} else {
				value = strings.Repeat("x", datastore.MaxProductVariantIntentBytes-len(changed.OperationID)-len(changed.WriteFence))
				if invalid == "closure encoded bounds" {
					value = value[:len(value)-len(productVariantOwnedClaimPrefix)]
				}
			}
			require.ErrorIs(t, store.reserveProductVariantClaimSlot(t.Context(), uuid.NewString(), value, true, changed), datastore.ErrInvalidArgument)
		})
	}
}

func TestProductVariantNamespaceSKUClaimFreezeRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, invalid := range []string{"phase", "kind", "empty", "UTF8", "NUL", "bounds"} {
		t.Run(invalid, func(t *testing.T) {
			operation := datastore.ProductVariantNamespaceOperation{
				Epoch: 1, OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
				Phase: datastore.ProductVariantNamespacePreparing, ReservationWriteFence: uuid.NewString(),
				Source: datastore.ProductVariantUnstartedMutationClosure{
					Identity:     datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()},
					NamespaceUID: uuid.NewString(), CreationTimestamp: time.Now().UTC(), ResourceVersion: "7",
					BeforeWriteFence: "before", RevocationFence: uuid.NewString(),
				},
			}
			sku := "exact"
			switch invalid {
			case "phase":
				operation.Phase = datastore.ProductVariantNamespaceCoordinating
			case "kind":
				operation.Kind = datastore.ProductVariantMutationStatus
			case "empty":
				sku = " \t "
			case "UTF8":
				sku = string([]byte{0xff})
			case "NUL":
				sku = "sku\x00"
			case "bounds":
				sku = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			}
			frozen, err := store.FreezeProductVariantNamespaceSKUClaim(t.Context(), operation, sku)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.Nil(t, frozen)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	frozen, err := store.FreezeProductVariantNamespaceSKUClaim(ctx, datastore.ProductVariantNamespaceOperation{}, "")
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, frozen)
	require.ErrorIs(t, store.ReserveProductVariantNamespaceSKUClaim(ctx, datastore.ProductVariantNamespaceOperation{}), context.Canceled)
	require.ErrorIs(t, store.ReserveProductVariantNamespaceSKUClaim(t.Context(), datastore.ProductVariantNamespaceOperation{
		Phase: datastore.ProductVariantNamespaceCoordinating,
	}), datastore.ErrInvalidArgument)
	for _, closeOwned := range []func(context.Context, datastore.ProductVariantNamespaceOperation) error{
		store.AbortProductVariantNamespaceSource, store.CloseProductVariantNamespaceSKUClaim,
	} {
		require.ErrorIs(t, closeOwned(ctx, datastore.ProductVariantNamespaceOperation{}), context.Canceled)
		require.ErrorIs(t, closeOwned(t.Context(), datastore.ProductVariantNamespaceOperation{
			Phase: datastore.ProductVariantNamespaceCoordinating,
		}), datastore.ErrInvalidArgument)
	}
}

func TestProductVariantClaimPageRejectsInvalidWorkBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	for _, pair := range [][2]int{{-1, 1}, {64, 1}, {0, 0}, {0, 251}} {
		page, err := store.readProductVariantClaimPage(t.Context(), false, pair[0], nil, pair[1])
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		require.Nil(t, page)
	}
	for _, cursor := range []*productVariantClaimCursor{
		{SKU: true, Shard: 0, NamespaceUID: uuid.NewString(), Value: "value"},
		{Shard: 1, NamespaceUID: uuid.NewString(), Value: "value"},
		{Shard: 0, NamespaceUID: "shop", Value: "value"},
		{Shard: 0, NamespaceUID: uuid.NewString(), Value: strings.Repeat("x", datastore.MaxProductVariantIntentBytes+1)},
	} {
		page, err := store.readProductVariantClaimPage(t.Context(), false, 0, cursor, 1)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		require.Nil(t, page)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	page, err := store.readProductVariantClaimPage(ctx, false, 0, nil, 1)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, page)
}

func TestProductVariantRetiredClaimReleaseRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	released, err := store.releaseRetiredProductVariantClaim(ctx, datastore.ProductVariantIdentity{}, "", true, productVariantClaimOwner{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, released)
	released, err = store.releaseAbortedProductVariantSKUClaim(ctx, datastore.ProductVariantIdentity{}, "", "", productVariantClaimOwner{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, released)
	identity := datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()}
	for _, invalid := range []string{"version", "owner UID", "timestamp", "operation", "token", "aggregate"} {
		t.Run(invalid, func(t *testing.T) {
			owner := productVariantClaimOwner{
				VariantUID: identity.UID, CreationTimestamp: time.Now(),
				OperationID: uuid.NewString(), WriteFence: uuid.NewString(),
			}

			version := "7"
			switch invalid {
			case "version":
				version = ""
			case "owner UID":
				owner.VariantUID = uuid.NewString()
			case "timestamp":
				owner.CreationTimestamp = time.Time{}
			case "operation":
				owner.OperationID = ""
			case "token":
				owner.WriteFence = ""
			case "aggregate":
				owner.OperationID = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			}
			released, err := store.releaseRetiredProductVariantClaim(t.Context(), identity, version, true, owner)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.False(t, released)
			released, err = store.releaseAbortedProductVariantSKUClaim(t.Context(), identity, version, "sku", owner)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.False(t, released)
		})
	}
	owner := productVariantClaimOwner{VariantUID: identity.UID, CreationTimestamp: time.Now(), OperationID: "operation", WriteFence: "fence"}
	for _, value := range []string{"", " \t ", "sku\x00", string([]byte{0xff}), strings.Repeat("x", datastore.MaxProductVariantIntentBytes)} {
		released, err := store.releaseAbortedProductVariantSKUClaim(t.Context(), identity, "7", value, owner)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
		require.False(t, released)
	}
}

func TestProductVariantCancelledInitialClaimRefusesBeforeStorage(t *testing.T) {
	store := &scyllaDatastore{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	released, err := store.releaseCancelledProductVariantInitialClaim(ctx, datastore.ProductVariantIdentity{}, "", "", false, productVariantClaimOwner{})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, released)
	for _, invalid := range []string{"namespace", "namespace UID", "name", "UID", "birth", "operation", "token", "value", "name claim", "aggregate"} {
		t.Run(invalid, func(t *testing.T) {
			identity := datastore.ProductVariantIdentity{Namespace: "shop", Name: "variant", UID: uuid.NewString()}
			namespaceUID, value := uuid.NewString(), "variant"
			owner := productVariantClaimOwner{VariantUID: identity.UID, CreationTimestamp: time.Now(),
				OperationID: uuid.NewString(), WriteFence: uuid.NewString()}
			switch invalid {
			case "namespace":
				identity.Namespace = ""
			case "namespace UID":
				namespaceUID = "not-a-uid"
			case "name":
				identity.Name = ""
			case "UID":
				identity.UID, owner.VariantUID = "not-a-uid", "not-a-uid"
			case "birth":
				owner.CreationTimestamp = time.Time{}
			case "operation":
				owner.OperationID = ""
			case "token":
				owner.WriteFence = ""
			case "value":
				value = "sku\x00"
			case "name claim":
				value = "other-name"
			case "aggregate":
				owner.OperationID = strings.Repeat("x", datastore.MaxProductVariantIntentBytes)
			}
			released, err := store.releaseCancelledProductVariantInitialClaim(t.Context(), identity, namespaceUID, value, false, owner)
			require.ErrorIs(t, err, datastore.ErrInvalidArgument)
			require.False(t, released)
		})
	}
}
