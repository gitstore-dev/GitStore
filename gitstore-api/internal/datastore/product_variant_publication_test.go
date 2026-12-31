// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func variantPublicationFixture(t *testing.T) (*ProductVariant, *ProductVariant, ProductVariantMutationIntent) {
	t.Helper()
	current := &ProductVariant{
		UID: uuid.NewString(), Namespace: "shop", Name: "blue",
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		CreationTimestamp: time.Now().UTC().Truncate(time.Millisecond), CreationActor: "creator",
		ResourceVersion: "7", Generation: 3, RepositoryID: uuid.NewString(),
		ProductRefName: "not-created-yet", SKU: "assigned",
		Spec:                    json.RawMessage(`{"sku":"assigned","productRef":{"name":"not-created-yet"}}`),
		Body:                    "original",
		Status:                  json.RawMessage(`{"foreign":{"count":9007199254740993}}`),
		OwnerReferences:         json.RawMessage(`[{"kind":"Repository","uid":"` + uuid.NewString() + `","foreign":{"count":9007199254740993}}]`),
		Finalizers:              []string{"foreign/cleanup"},
		Labels:                  map[string]string{"keep": "Case"},
		TranslationTargetSource: TranslationTargetSourceIdentity{NamespaceUID: uuid.NewString(), WriteToken: "original-material"},
	}
	candidate := *current
	candidate.ResourceVersion, candidate.Body, candidate.Generation = "8", "changed", 999
	candidate.Spec = bytes.Clone(current.Spec)
	candidate.Status, candidate.OwnerReferences = json.RawMessage(`{"forged":true}`), json.RawMessage(`[]`)
	candidate.Finalizers = []string{"forged"}
	candidate.WriteFence, candidate.MutationIntent = "forged-token", json.RawMessage(`{"forged":true}`)
	now := time.Now()
	candidate.DeletionTimestamp = &now
	candidate.TranslationTargetSource = TranslationTargetSourceIdentity{NamespaceUID: uuid.NewString(), WriteToken: "forged"}
	digest, err := ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	intent := ProductVariantMutationIntent{
		OperationID: uuid.NewString(), Kind: ProductVariantMutationUpdate,
		Identity:                ProductVariantIdentity{Namespace: current.Namespace, Name: current.Name, UID: current.UID},
		ExpectedResourceVersion: "7", NextResourceVersion: "8", CandidateDigest: digest,
	}
	require.NoError(t, ReserveProductVariantMutation(current, intent, "reserved-token"))
	return current, &candidate, intent
}

func TestProductVariantPublicationPreparationPreservesProtectedEnvelope(t *testing.T) {
	current, candidate, reserved := variantPublicationFixture(t)
	before := *current
	next, intent, err := PrepareProductVariantMutationCommit(current, candidate, "7", "reserved-token")
	require.NoError(t, err)
	require.Equal(t, reserved, intent)
	require.Equal(t, before, *current, "preparation cannot mutate authority")
	require.Equal(t, candidate.Body, next.Body)
	require.Equal(t, "8", next.ResourceVersion)
	require.Equal(t, int64(4), next.Generation)
	require.Equal(t, current.Status, next.Status)
	require.Equal(t, current.OwnerReferences, next.OwnerReferences)
	require.Equal(t, current.Finalizers, next.Finalizers)
	require.Nil(t, next.DeletionTimestamp)
	require.Equal(t, current.TranslationTargetSource, next.TranslationTargetSource)
	require.Equal(t, current.WriteFence, next.WriteFence, "publication preparation does not prematurely close the token")
	require.Equal(t, current.MutationIntent, next.MutationIntent)
	next.Status[0], next.Spec[0], next.OwnerReferences[0], next.Finalizers[0], next.MutationIntent[0] = ' ', ' ', ' ', "changed", ' '
	next.Labels["keep"] = "changed"
	require.Equal(t, byte('{'), current.Status[0])
	require.Equal(t, byte('['), current.OwnerReferences[0])
	require.Equal(t, byte('{'), candidate.Spec[0])
	require.Equal(t, "Case", candidate.Labels["keep"])
	require.Equal(t, "foreign/cleanup", current.Finalizers[0])
	require.Equal(t, byte('{'), current.MutationIntent[0])
}

func TestProductVariantMutationDigestSurvivesStoredTimestampPrecision(t *testing.T) {
	_, candidate, _ := variantPublicationFixture(t)
	candidate.UpdateTimestamp = candidate.CreationTimestamp.Add(time.Second + 123*time.Nanosecond).
		In(time.FixedZone("author", 2*60*60))
	expected, err := ProductVariantMutationDigest(candidate)
	require.NoError(t, err)
	stored := *candidate
	stored.UpdateTimestamp = time.UnixMilli(candidate.UpdateTimestamp.UnixMilli()).UTC()
	actual, err := ProductVariantMutationDigest(&stored)
	require.NoError(t, err)
	require.Equal(t, expected, actual, "publication and recovery must agree after a Scylla timestamp roundtrip")
	stored.UpdateTimestamp = stored.UpdateTimestamp.Add(time.Millisecond)
	changed, err := ProductVariantMutationDigest(&stored)
	require.NoError(t, err)
	require.NotEqual(t, expected, changed, "a different persisted authored timestamp must still fail candidate qualification")
}

func firstCombinationPublicationFixture(t *testing.T, jointSKU bool) (*ProductVariant, *ProductVariant, ProductVariantParentOptionsEvidence, ProductVariantCombinationClaimEvidence, *ProductVariantSKUClaimEvidence) {
	t.Helper()
	current, candidate, intent := variantPublicationFixture(t)
	if jointSKU {
		current.SKU, candidate.SKU = "", "new"
	}
	current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[]}`, current.SKU, current.ProductRefName))
	candidate.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`, candidate.SKU, current.ProductRefName))
	parent := &Product{UID: uuid.NewString(), Namespace: current.Namespace, Name: current.ProductRefName,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "5",
		TranslationTargetSource: TranslationTargetSourceIdentity{NamespaceUID: current.TranslationTargetSource.NamespaceUID}}
	owner, err := json.Marshal(catalog.OwnerReference{APIVersion: parent.APIVersion, Kind: parent.Kind, Name: parent.Name,
		UID: parent.UID, BlockOwnerDeletion: true})
	require.NoError(t, err)
	var owners []json.RawMessage
	require.NoError(t, json.Unmarshal(current.OwnerReferences, &owners))
	owners = append(owners, owner)
	current.OwnerReferences, err = json.Marshal(owners)
	require.NoError(t, err)
	options := []catalog.ProductOptionKeySet{{OptionKey: "color", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"black"}}}
	_, compatibility, err := catalog.EncodeProductOptionsCompatibility(options)
	require.NoError(t, err)
	canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	intent.ParentUID, intent.ParentEpoch = parent.UID, 2
	intent.NewClaimKeys = []string{"combination:" + canonical.Hash}
	var sku *ProductVariantSKUClaimEvidence
	if jointSKU {
		intent.NewClaimKeys = append(intent.NewClaimKeys, "sku:"+candidate.SKU)
		sku = &ProductVariantSKUClaimEvidence{NamespaceUID: current.TranslationTargetSource.NamespaceUID,
			SKU: candidate.SKU, VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp,
			OperationID: intent.OperationID, WriteFence: current.WriteFence}
	}
	intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
	require.NoError(t, err)
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	evidence := ProductVariantCombinationClaimEvidence{NamespaceUID: current.TranslationTargetSource.NamespaceUID,
		ProductUID: parent.UID, Hash: canonical.Hash, VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp,
		OperationID: intent.OperationID, WriteFence: current.WriteFence, CanonicalBytes: canonical.Bytes}
	return current, candidate, ProductVariantParentOptionsEvidence{Parent: parent, RelationEpoch: 2, Options: options, CompatibilityHash: compatibility}, evidence, sku
}

func TestProductVariantUnqualifiedBoundSelectionChanges(t *testing.T) {
	for _, withSKU := range []bool{false, true} {
		for _, change := range []string{"first", "replacement", "removal", "reordered", "unchanged", "unattached", "retained opaque"} {
			t.Run(fmt.Sprintf("SKU=%t/%s", withSKU, change), func(t *testing.T) {
				current, candidate, _, _, sku := firstCombinationPublicationFixture(t, withSKU)
				sourcePairs := `[]`
				candidatePairs := `[{"optionKey":"color","valueKey":"black"}]`
				switch change {
				case "replacement":
					sourcePairs = `[{"optionKey":"color","valueKey":"white"}]`
				case "removal":
					sourcePairs, candidatePairs = candidatePairs, `[]`
				case "reordered":
					sourcePairs = `[{"optionKey":"color","valueKey":"black"},{"optionKey":"size","valueKey":"small"}]`
					candidatePairs = `[{"valueKey":"small","optionKey":"size"},{"valueKey":"black","optionKey":"color"}]`
				case "unchanged":
					sourcePairs = candidatePairs
				case "unattached":
					current.OwnerReferences = json.RawMessage(`[]`)
				case "retained opaque":
					sourcePairs, candidatePairs = `[{"name":"color","value":"black"}]`, `[{"name":"color","value":"black"}]`
				}
				current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":%s}`,
					current.SKU, current.ProductRefName, sourcePairs))
				candidate.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":%s}`,
					candidate.SKU, candidate.ProductRefName, candidatePairs))
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.NewClaimKeys = nil
				if withSKU {
					intent.NewClaimKeys = []string{"sku:" + candidate.SKU}
				}
				intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
				require.NoError(t, err)
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
				var next *ProductVariant
				if withSKU {
					next, _, err = PrepareProductVariantMutationCommitWithSKUClaim(current, candidate, "7", current.WriteFence, *sku)
				} else {
					next, _, err = PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence)
				}
				switch change {
				case "first", "replacement", "removal":
					require.ErrorIs(t, err, ErrProjectionNotReady, "omitting a combination declaration cannot bypass qualification")
					require.Nil(t, next)
				case "retained opaque":
					if withSKU {
						require.ErrorIs(t, err, ErrRepairRequired)
						require.Nil(t, next)
					} else {
						require.NoError(t, err)
					}
				default:
					require.NoError(t, err)
					require.Equal(t, candidate.Spec, next.Spec)
				}
			})
		}
	}
}

func replacementCombinationPublicationFixture(t *testing.T, jointSKU bool) (*ProductVariant, *ProductVariant, ProductVariantParentOptionsEvidence, ProductVariantCombinationAssignmentEvidence, ProductVariantCombinationClaimEvidence, *ProductVariantSKUClaimEvidence) {
	t.Helper()
	current, candidate, parent, combination, sku := firstCombinationPublicationFixture(t, jointSKU)
	current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":"white"}]}`,
		current.SKU, current.ProductRefName))
	old, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "white"}})
	require.NoError(t, err)
	intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
	require.NoError(t, err)
	intent.OldClaimKeys = []string{"combination:" + old.Hash}
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	previous := ProductVariantCombinationAssignmentEvidence{
		Claim: ProductVariantCombinationClaimEvidence{NamespaceUID: combination.NamespaceUID, ProductUID: combination.ProductUID,
			Hash: old.Hash, CanonicalBytes: old.Bytes, VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp,
			OperationID: "previous-assignment", WriteFence: "previous-token"},
		ResourceVersion: current.ResourceVersion, OperationID: intent.OperationID, WriteFence: current.WriteFence, SourceAssigned: true,
	}
	return current, candidate, parent, previous, combination, sku
}

func TestProductVariantReplacementCombinationPreparation(t *testing.T) {
	for _, jointSKU := range []bool{false, true} {
		t.Run(fmt.Sprintf("first SKU=%t", jointSKU), func(t *testing.T) {
			current, candidate, parent, previous, combination, sku := replacementCombinationPublicationFixture(t, jointSKU)
			before := *current
			next, intent, err := PrepareProductVariantReplacementCombinationCommit(current, candidate, "7", current.WriteFence, parent, previous, combination, sku)
			require.NoError(t, err)
			require.Equal(t, before, *current)
			require.Equal(t, []string{"combination:" + previous.Claim.Hash}, intent.OldClaimKeys)
			require.Equal(t, candidate.Spec, next.Spec)
			require.Equal(t, candidate.SKU, next.SKU)
			require.Equal(t, current.Generation+1, next.Generation)
			require.Equal(t, current.Status, next.Status)
			require.Equal(t, current.OwnerReferences, next.OwnerReferences)
			require.Equal(t, current.WriteFence, next.WriteFence)
			require.Equal(t, current.MutationIntent, next.MutationIntent)
			_, _, err = PrepareProductVariantFirstCombinationCommit(current, candidate, "7", current.WriteFence, parent, combination, sku)
			require.ErrorIs(t, err, ErrProjectionNotReady)
		})
	}
}

func TestProductVariantReplacementCombinationRejectsUnprovedAssignment(t *testing.T) {
	for _, field := range []string{"missing proof", "unassigned", "version", "operation", "token", "namespace", "Product",
		"Variant", "birth", "hash", "canonical bytes", "old operation", "old token", "old keys", "new claim",
		"missing SKU", "empty prior", "legacy prior", "same selection", "incomplete candidate"} {
		t.Run(field, func(t *testing.T) {
			current, candidate, parent, previous, combination, sku := replacementCombinationPublicationFixture(t, true)
			want := ErrConflict
			switch field {
			case "missing proof":
				previous = ProductVariantCombinationAssignmentEvidence{}
				want = ErrProjectionNotReady
			case "unassigned":
				previous.SourceAssigned = false
				want = ErrProjectionNotReady
			case "version":
				previous.ResourceVersion = "older"
			case "operation":
				previous.OperationID = "other"
			case "token":
				previous.WriteFence = "other"
			case "namespace":
				previous.Claim.NamespaceUID = uuid.NewString()
			case "Product":
				previous.Claim.ProductUID = uuid.NewString()
			case "Variant":
				previous.Claim.VariantUID = uuid.NewString()
			case "birth":
				previous.Claim.CreationTimestamp = previous.Claim.CreationTimestamp.Add(time.Millisecond)
			case "hash":
				previous.Claim.Hash = combination.Hash
			case "canonical bytes":
				previous.Claim.CanonicalBytes = []byte("corrupt")
			case "old operation":
				previous.Claim.OperationID = ""
			case "old token":
				previous.Claim.WriteFence = ""
			case "old keys":
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.OldClaimKeys = nil
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			case "new claim":
				combination.WriteFence = "other"
			case "missing SKU":
				sku = nil
				want = ErrProjectionNotReady
			case "empty prior":
				current.Spec = json.RawMessage(`{"selectedOptions":[]}`)
				want = ErrProjectionNotReady
			case "legacy prior":
				current.Spec = json.RawMessage(`{"selectedOptions":[{"name":"color","value":"white"}]}`)
				want = ErrRepairRequired
			case "same selection":
				current.Spec = candidate.Spec
				previous.Claim.Hash, previous.Claim.CanonicalBytes = combination.Hash, combination.CanonicalBytes
				want = ErrProjectionNotReady
			case "incomplete candidate":
				candidate.Spec = json.RawMessage(`{"selectedOptions":[]}`)
				want = ErrProjectionNotReady
			}
			next, _, err := PrepareProductVariantReplacementCombinationCommit(current, candidate, "7", current.WriteFence, parent, previous, combination, sku)
			require.ErrorIs(t, err, want)
			require.Nil(t, next)
		})
	}
}

func TestProductVariantRestoredSelectionAssignment(t *testing.T) {
	for _, field := range []string{"restored", "metadata only", "namespace", "Product", "Variant", "birth", "version", "operation",
		"token", "hash", "unknown assignment", "changed selections", "foreign claim", "incomplete parent"} {
		t.Run(field, func(t *testing.T) {
			current, candidate, parent, combination, sku := firstCombinationPublicationFixture(t, field != "metadata only")
			current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`,
				current.SKU, current.ProductRefName))
			proof := ProductVariantCombinationUnassignedSourceEvidence{
				NamespaceUID: combination.NamespaceUID, ProductUID: combination.ProductUID, Hash: combination.Hash,
				VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp, ResourceVersion: current.ResourceVersion,
				OperationID: combination.OperationID, WriteFence: current.WriteFence, SourceUnassigned: true,
			}
			if field == "metadata only" {
				candidate.Spec, candidate.Body = current.Spec, current.Body
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
				require.NoError(t, err)
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			}
			want := ErrConflict
			switch field {
			case "namespace":
				proof.NamespaceUID = uuid.NewString()
			case "Product":
				proof.ProductUID = uuid.NewString()
			case "Variant":
				proof.VariantUID = uuid.NewString()
			case "birth":
				proof.CreationTimestamp = proof.CreationTimestamp.Add(time.Millisecond)
			case "version":
				proof.ResourceVersion = "older"
			case "operation":
				proof.OperationID = "other"
			case "token":
				proof.WriteFence = "other"
			case "hash":
				proof.Hash = "other"
			case "unknown assignment":
				proof.SourceUnassigned = false
				want = ErrProjectionNotReady
			case "changed selections":
				current.Spec = json.RawMessage(`{"selectedOptions":[{"optionKey":"color","valueKey":"white"}]}`)
			case "foreign claim":
				combination.VariantUID = uuid.NewString()
			case "incomplete parent":
				parent.Options = append(parent.Options, catalog.ProductOptionKeySet{OptionKey: "size", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"small"}})
				_, hash, err := catalog.EncodeProductOptionsCompatibility(parent.Options)
				require.NoError(t, err)
				parent.CompatibilityHash = hash
				want = ErrProjectionNotReady
			}
			next, _, err := PrepareProductVariantSelectionAssignmentCommit(current, candidate, "7", current.WriteFence, parent, proof, combination, sku)
			if field != "restored" && field != "metadata only" {
				require.ErrorIs(t, err, want)
				require.Nil(t, next)
				return
			}
			require.NoError(t, err)
			require.Equal(t, candidate.Spec, next.Spec)
			require.Equal(t, current.Status, next.Status)
			require.Equal(t, current.OwnerReferences, next.OwnerReferences)
			require.Equal(t, current.WriteFence, next.WriteFence)
			if field == "metadata only" {
				require.Equal(t, current.Generation, next.Generation)
				require.Equal(t, current.Body, next.Body)
			}
			_, _, err = PrepareProductVariantFirstCombinationCommit(current, candidate, "7", current.WriteFence, parent, combination, sku)
			require.ErrorIs(t, err, ErrProjectionNotReady, "the empty-source path cannot qualify retained nonempty selections")
		})
	}
}

func TestProductVariantUnassignedCombinationPreparation(t *testing.T) {
	for _, mode := range []string{"incomplete", "invalid membership", "first SKU"} {
		t.Run(mode, func(t *testing.T) {
			current, candidate, parent, absent, combination, sku := unassignedCombinationPublicationFixture(t, mode)
			before := *current
			next, _, err := PrepareProductVariantUnassignedCombinationCommit(current, candidate, "7", current.WriteFence, parent, absent, combination, sku)
			require.NoError(t, err)
			require.Equal(t, before, *current)
			require.Equal(t, candidate.Spec, next.Spec)
			require.Equal(t, current.Generation+1, next.Generation)
			require.Equal(t, candidate.SKU, next.SKU)
			require.Equal(t, current.Status, next.Status)
			require.Equal(t, current.OwnerReferences, next.OwnerReferences)
			require.Equal(t, current.WriteFence, next.WriteFence)
			require.Equal(t, current.MutationIntent, next.MutationIntent)
			_, _, err = PrepareProductVariantFirstCombinationCommit(current, candidate, "7", current.WriteFence, parent, combination, sku)
			require.ErrorIs(t, err, ErrProjectionNotReady, "the empty-only preparer cannot infer absence")
			_, _, err = PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence)
			require.ErrorIs(t, err, ErrProjectionNotReady)
		})
	}
}

func TestProductVariantUnassignedCombinationRejectsUnprovedAbsence(t *testing.T) {
	for _, field := range []string{"namespace", "Product", "Variant", "birth", "version", "operation", "token", "hash",
		"complete prior", "empty prior", "legacy prior", "missing SKU", "wrong new claim", "old claims", "assigned source", "missing proof"} {
		t.Run(field, func(t *testing.T) {
			current, candidate, parent, absent, combination, sku := unassignedCombinationPublicationFixture(t, "first SKU")
			want := ErrConflict
			switch field {
			case "namespace":
				absent.NamespaceUID = uuid.NewString()
			case "Product":
				absent.ProductUID = uuid.NewString()
			case "Variant":
				absent.VariantUID = uuid.NewString()
			case "birth":
				absent.CreationTimestamp = absent.CreationTimestamp.Add(time.Millisecond)
			case "version":
				absent.ResourceVersion = "older"
			case "operation":
				absent.OperationID = uuid.NewString()
			case "token":
				absent.WriteFence = uuid.NewString()
			case "hash":
				absent.Hash = combination.Hash
			case "assigned source":
				absent.SourceUnassigned = false
				want = ErrProjectionNotReady
			case "missing proof":
				absent = ProductVariantCombinationAbsenceEvidence{}
				want = ErrProjectionNotReady
			case "complete prior":
				current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":"black"},{"optionKey":"size","valueKey":"small"}]}`,
					current.SKU, current.ProductRefName))
				want = ErrProjectionNotReady
			case "empty prior":
				current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[]}`, current.SKU, current.ProductRefName))
				want = ErrProjectionNotReady
			case "legacy prior":
				current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[{"name":"color","value":"black"}]}`, current.SKU, current.ProductRefName))
				want = ErrRepairRequired
			case "missing SKU":
				sku = nil
				want = ErrProjectionNotReady
			case "wrong new claim":
				combination.WriteFence = "other"
			case "old claims":
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.OldClaimKeys = []string{"combination:" + absent.Hash}
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
				want = ErrProjectionNotReady
			}
			next, _, err := PrepareProductVariantUnassignedCombinationCommit(current, candidate, "7", current.WriteFence, parent, absent, combination, sku)
			require.ErrorIs(t, err, want)
			require.Nil(t, next)
		})
	}
}

func unassignedCombinationPublicationFixture(t *testing.T, mode string) (*ProductVariant, *ProductVariant, ProductVariantParentOptionsEvidence, ProductVariantCombinationAbsenceEvidence, ProductVariantCombinationClaimEvidence, *ProductVariantSKUClaimEvidence) {
	t.Helper()
	current, candidate, parent, combination, sku := firstCombinationPublicationFixture(t, mode == "first SKU")
	previous := []catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}}
	selected := []catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}, {OptionKey: "size", ValueKey: "small"}}
	parent.Options = append(parent.Options, catalog.ProductOptionKeySet{OptionKey: "size", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"small"}})
	previousJSON := `[{"optionKey":"color","valueKey":"black"}]`
	if mode == "invalid membership" {
		previous[0].ValueKey = "white"
		previousJSON = `[{"optionKey":"color","valueKey":"white"}]`
	}
	selectedJSON := `[{"optionKey":"color","valueKey":"black"},{"optionKey":"size","valueKey":"small"}]`
	current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":%s}`,
		current.SKU, current.ProductRefName, previousJSON))
	candidate.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":%s}`,
		candidate.SKU, candidate.ProductRefName, selectedJSON))
	_, compatibility, err := catalog.EncodeProductOptionsCompatibility(parent.Options)
	require.NoError(t, err)
	parent.CompatibilityHash = compatibility
	canonical, err := catalog.EncodeProductVariantOptions(selected)
	require.NoError(t, err)
	combination.Hash, combination.CanonicalBytes = canonical.Hash, canonical.Bytes
	intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
	require.NoError(t, err)
	intent.NewClaimKeys[0] = "combination:" + canonical.Hash
	intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
	require.NoError(t, err)
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	old, err := catalog.EncodeProductVariantOptions(previous)
	require.NoError(t, err)
	absent := ProductVariantCombinationAbsenceEvidence{NamespaceUID: current.TranslationTargetSource.NamespaceUID,
		ProductUID: parent.Parent.UID, Hash: old.Hash, VariantUID: current.UID, ResourceVersion: current.ResourceVersion,
		OperationID: intent.OperationID, WriteFence: current.WriteFence, CreationTimestamp: current.CreationTimestamp, SourceUnassigned: true}
	return current, candidate, parent, absent, combination, sku
}

func TestProductVariantFirstCombinationPreparation(t *testing.T) {
	for _, mode := range []string{"assigned SKU", "absent SKU", "first SKU"} {
		t.Run(mode, func(t *testing.T) {
			current, candidate, parent, combination, sku := firstCombinationPublicationFixture(t, mode == "first SKU")
			if mode == "absent SKU" {
				current.SKU, candidate.SKU = "", ""
				current.Spec = json.RawMessage(fmt.Sprintf(`{"productRef":{"name":%q},"selectedOptions":[]}`, current.ProductRefName))
				candidate.Spec = json.RawMessage(fmt.Sprintf(`{"sku":null,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`, candidate.ProductRefName))
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
				require.NoError(t, err)
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			}
			before := *current
			next, intent, err := PrepareProductVariantFirstCombinationCommit(current, candidate, "7", current.WriteFence, parent, combination, sku)
			require.NoError(t, err)
			require.Equal(t, before, *current)
			require.Equal(t, candidate.Spec, next.Spec)
			require.Equal(t, candidate.SKU, next.SKU)
			require.Equal(t, current.Generation+1, next.Generation)
			require.Equal(t, current.Status, next.Status)
			require.Equal(t, current.OwnerReferences, next.OwnerReferences)
			require.Equal(t, current.Finalizers, next.Finalizers)
			require.Nil(t, next.DeletionTimestamp)
			require.Equal(t, current.TranslationTargetSource, next.TranslationTargetSource)
			require.Equal(t, current.WriteFence, next.WriteFence)
			require.Equal(t, current.MutationIntent, next.MutationIntent, "preparation does not settle either claim")
			require.Contains(t, intent.NewClaimKeys, "combination:"+combination.Hash)
			_, _, err = PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence)
			require.ErrorIs(t, err, ErrProjectionNotReady)
			if sku != nil {
				_, _, err = PrepareProductVariantMutationCommitWithSKUClaim(current, candidate, "7", current.WriteFence, *sku)
				require.ErrorIs(t, err, ErrProjectionNotReady, "SKU-only evidence cannot bypass combination qualification")
			}
		})
	}
}

func TestProductVariantFirstCombinationPreparationRejectsUnprovedEvidence(t *testing.T) {
	for _, field := range []string{"namespace", "Product UID", "Variant UID", "birth", "operation", "token", "hash", "bytes",
		"parent UID", "parent incarnation", "parent name", "parent version", "parent deletion", "epoch", "compatibility",
		"declared key", "old claims", "already selected", "unbound", "nonblocking", "missing SKU", "SKU owner", "partial",
		"empty selections", "legacy candidate", "invalid snapshot type", "nil parent"} {
		t.Run(field, func(t *testing.T) {
			current, candidate, parent, combination, sku := firstCombinationPublicationFixture(t, true)
			want := ErrConflict
			switch field {
			case "namespace":
				combination.NamespaceUID = uuid.NewString()
			case "Product UID":
				combination.ProductUID = uuid.NewString()
			case "Variant UID":
				combination.VariantUID = uuid.NewString()
			case "birth":
				combination.CreationTimestamp = combination.CreationTimestamp.Add(time.Millisecond)
			case "operation":
				combination.OperationID = uuid.NewString()
			case "token":
				combination.WriteFence = uuid.NewString()
			case "hash":
				combination.Hash = "bad"
			case "bytes":
				combination.CanonicalBytes = bytes.Clone(combination.CanonicalBytes)
				combination.CanonicalBytes[0]++
			case "parent UID":
				parent.Parent.UID = uuid.NewString()
			case "parent incarnation":
				parent.Parent.TranslationTargetSource.NamespaceUID = uuid.NewString()
			case "parent name":
				parent.Parent.Name = "wrong"
			case "parent version":
				parent.Parent.ResourceVersion = ""
			case "parent deletion":
				now := time.Now()
				parent.Parent.DeletionTimestamp = &now
			case "epoch":
				parent.RelationEpoch++
			case "compatibility":
				parent.CompatibilityHash = "wrong"
			case "declared key", "old claims":
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				if field == "declared key" {
					intent.NewClaimKeys[0] = "combination:other"
				} else {
					intent.OldClaimKeys = []string{"combination:old"}
					want = ErrProjectionNotReady
				}
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			case "already selected":
				current.Spec = bytes.Clone(candidate.Spec)
				want = ErrProjectionNotReady
			case "unbound":
				current.OwnerReferences = nil
				want = ErrProjectionNotReady
			case "nonblocking":
				var owners []catalog.OwnerReference
				require.NoError(t, json.Unmarshal(current.OwnerReferences, &owners))
				for i := range owners {
					owners[i].BlockOwnerDeletion = false
				}
				var err error
				current.OwnerReferences, err = json.Marshal(owners)
				require.NoError(t, err)
				want = ErrProjectionNotReady
			case "missing SKU":
				sku = nil
				want = ErrProjectionNotReady
			case "SKU owner":
				sku.WriteFence = "wrong"
			case "partial":
				parent.Options = append(parent.Options, catalog.ProductOptionKeySet{OptionKey: "size", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"m"}})
				_, hash, err := catalog.EncodeProductOptionsCompatibility(parent.Options)
				require.NoError(t, err)
				parent.CompatibilityHash = hash
				want = ErrProjectionNotReady
			case "empty selections", "legacy candidate":
				selected := `[]`
				if field == "legacy candidate" {
					selected = `[{"name":"color","value":"black"}]`
					want = ErrInvalidArgument
				} else {
					want = ErrProjectionNotReady
				}
				candidate.Spec = json.RawMessage(fmt.Sprintf(`{"sku":"new","productRef":{"name":%q},"selectedOptions":%s}`, current.ProductRefName, selected))
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
				require.NoError(t, err)
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			case "invalid snapshot type":
				parent.Options[0].DataType = "Number"
				want = ErrRepairRequired
			case "nil parent":
				parent.Parent = nil
				want = ErrInvalidArgument
			}
			next, _, err := PrepareProductVariantFirstCombinationCommit(current, candidate, "7", current.WriteFence, parent, combination, sku)
			require.ErrorIs(t, err, want)
			require.Nil(t, next)
		})
	}
}

func firstSKUClaimPublicationFixture(t *testing.T) (*ProductVariant, *ProductVariant, ProductVariantSKUClaimEvidence) {
	t.Helper()
	current, candidate, intent := variantPublicationFixture(t)
	current.SKU, current.Spec = "", json.RawMessage(`{"productRef":{"name":"not-created-yet"}}`)
	candidate.SKU, candidate.Spec = "new", json.RawMessage(`{"sku":"new","productRef":{"name":"not-created-yet"}}`)
	intent.NewClaimKeys = []string{"sku:new"}
	var err error
	intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
	require.NoError(t, err)
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	return current, candidate, ProductVariantSKUClaimEvidence{
		NamespaceUID: current.TranslationTargetSource.NamespaceUID, SKU: candidate.SKU, VariantUID: current.UID,
		CreationTimestamp: current.CreationTimestamp, OperationID: intent.OperationID, WriteFence: current.WriteFence,
	}
}

func TestProductVariantFirstSKUClaimPreparation(t *testing.T) {
	current, candidate, claim := firstSKUClaimPublicationFixture(t)
	before := *current
	next, _, err := PrepareProductVariantMutationCommitWithSKUClaim(current, candidate, "7", current.WriteFence, claim)
	require.NoError(t, err)
	require.Equal(t, before, *current)
	require.Equal(t, "new", next.SKU)
	require.Equal(t, "8", next.ResourceVersion)
	require.Equal(t, int64(4), next.Generation)
	require.Equal(t, current.Status, next.Status)
	require.Equal(t, current.OwnerReferences, next.OwnerReferences)
	require.Equal(t, current.Finalizers, next.Finalizers)
	require.Equal(t, current.WriteFence, next.WriteFence)
	require.Equal(t, current.MutationIntent, next.MutationIntent)
	_, _, err = PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence)
	require.ErrorIs(t, err, ErrProjectionNotReady, "ordinary preparation cannot bypass explicit claim evidence")
	intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
	require.NoError(t, err)
	intent.NewClaimKeys = nil
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	before = *current
	next, _, err = PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence)
	require.ErrorIs(t, err, ErrProjectionNotReady, "omitting the claim declaration cannot authorize first assignment")
	require.Nil(t, next)
	require.Equal(t, before, *current)
	next, _, err = PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence, claim)
	require.NoError(t, err, "an atomic adapter can supply qualified transactional claim evidence")
	require.Equal(t, "new", next.SKU)
	require.Equal(t, current.UID, next.UID)
	require.Equal(t, current.OwnerReferences, next.OwnerReferences)
	require.Equal(t, before, *current)
}

func TestProductVariantFirstSKUClaimPreparationRejectsUnprovedOwnership(t *testing.T) {
	for _, field := range []string{"namespace", "UID", "birth", "SKU", "operation", "fence", "declared key", "assigned source"} {
		t.Run(field, func(t *testing.T) {
			current, candidate, claim := firstSKUClaimPublicationFixture(t)
			switch field {
			case "namespace":
				claim.NamespaceUID = uuid.NewString()
			case "UID":
				claim.VariantUID = uuid.NewString()
			case "birth":
				claim.CreationTimestamp = claim.CreationTimestamp.Add(time.Millisecond)
			case "SKU":
				claim.SKU = "other"
			case "operation":
				claim.OperationID = uuid.NewString()
			case "fence":
				claim.WriteFence = uuid.NewString()
			case "declared key":
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.NewClaimKeys = []string{"sku:other"}
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			case "assigned source":
				current.SKU = candidate.SKU
				current.Spec = bytes.Clone(candidate.Spec)
			}
			next, _, err := PrepareProductVariantMutationCommitWithSKUClaim(current, candidate, "7", current.WriteFence, claim)
			require.ErrorIs(t, err, ErrConflict)
			require.Nil(t, next)
			if field != "declared key" {
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.NewClaimKeys = nil
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
				next, _, err = PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence, claim)
				require.ErrorIs(t, err, ErrConflict, "transactional evidence must match the same source and operation")
				require.Nil(t, next)
			}
		})
	}
}

func TestProductVariantUnassignedPublicationDoesNotRequireSKUClaim(t *testing.T) {
	current, candidate, _ := firstSKUClaimPublicationFixture(t)
	candidate.SKU, candidate.Spec = "", bytes.Clone(current.Spec)
	intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
	require.NoError(t, err)
	intent.NewClaimKeys = nil
	intent.CandidateDigest, err = ProductVariantMutationDigest(candidate)
	require.NoError(t, err)
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	before := *current
	next, _, err := PrepareProductVariantMutationCommit(current, candidate, "7", current.WriteFence)
	require.NoError(t, err)
	require.Equal(t, "", next.SKU)
	require.Equal(t, candidate.Body, next.Body)
	require.Equal(t, before, *current)
}

func variantAttachmentPublicationFixture(t *testing.T) (*ProductVariant, *ProductVariant, *Product) {
	t.Helper()
	current, candidate, intent := variantPublicationFixture(t)
	candidate.Body = current.Body
	parent := &Product{
		UID: uuid.NewString(), Namespace: current.Namespace, Name: current.ProductRefName,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", ResourceVersion: "5",
		RepositoryID: uuid.NewString(), TranslationTargetSource: current.TranslationTargetSource,
	}
	intent.Kind, intent.ParentUID, intent.ParentEpoch = ProductVariantMutationAttach, parent.UID, 2
	digest, err := ProductVariantMutationDigest(current)
	require.NoError(t, err)
	intent.CandidateDigest = digest
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	return current, candidate, parent
}

func variantCombinationAttachmentFixture(t *testing.T) (*ProductVariant, *ProductVariant, ProductVariantParentOptionsEvidence, ProductVariantCombinationClaimEvidence) {
	t.Helper()
	current, candidate, parent := variantAttachmentPublicationFixture(t)
	current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":%q,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`,
		current.SKU, current.ProductRefName))
	candidate.Spec = bytes.Clone(current.Spec)
	intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
	require.NoError(t, err)
	canonical, err := catalog.EncodeProductVariantOptions([]catalog.ProductOptionKeyPair{{OptionKey: "color", ValueKey: "black"}})
	require.NoError(t, err)
	intent.NewClaimKeys = []string{"combination:" + canonical.Hash}
	intent.CandidateDigest, err = ProductVariantMutationDigest(current)
	require.NoError(t, err)
	current.MutationIntent, err = json.Marshal(intent)
	require.NoError(t, err)
	options := []catalog.ProductOptionKeySet{{OptionKey: "color", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"black"}}}
	_, compatibility, err := catalog.EncodeProductOptionsCompatibility(options)
	require.NoError(t, err)
	claim := ProductVariantCombinationClaimEvidence{NamespaceUID: current.TranslationTargetSource.NamespaceUID,
		ProductUID: parent.UID, Hash: canonical.Hash, VariantUID: current.UID, CreationTimestamp: current.CreationTimestamp,
		OperationID: intent.OperationID, WriteFence: current.WriteFence, CanonicalBytes: canonical.Bytes}
	return current, candidate, ProductVariantParentOptionsEvidence{Parent: parent, RelationEpoch: intent.ParentEpoch,
		Options: options, CompatibilityHash: compatibility}, claim
}

func TestProductVariantCombinationAttachmentPreparation(t *testing.T) {
	for _, mode := range []string{"assigned SKU", "absent SKU", "formatted Spec"} {
		t.Run(mode, func(t *testing.T) {
			current, candidate, parent, claim := variantCombinationAttachmentFixture(t)
			if mode == "absent SKU" {
				current.SKU, candidate.SKU = "", ""
				current.Spec = json.RawMessage(fmt.Sprintf(`{"sku":null,"productRef":{"name":%q},"selectedOptions":[{"optionKey":"color","valueKey":"black"}]}`, current.ProductRefName))
				candidate.Spec = bytes.Clone(current.Spec)
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.CandidateDigest, err = ProductVariantMutationDigest(current)
				require.NoError(t, err)
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			}
			if mode == "formatted Spec" {
				var formatted bytes.Buffer
				require.NoError(t, json.Indent(&formatted, current.Spec, "", "  "))
				candidate.Spec = json.RawMessage(formatted.Bytes())
			}
			before := *current
			next, err := PrepareProductVariantAttachmentWithCombination(current, candidate, parent, claim, "7", current.WriteFence)
			require.NoError(t, err)
			require.Equal(t, before, *current)
			require.Equal(t, current.Spec, next.Spec)
			require.Equal(t, current.Body, next.Body)
			require.Equal(t, current.Generation, next.Generation)
			require.Equal(t, current.Status, next.Status)
			require.Equal(t, current.Finalizers, next.Finalizers)
			require.Equal(t, current.MutationIntent, next.MutationIntent)
			require.Equal(t, current.WriteFence, next.WriteFence)
			require.Equal(t, "8", next.ResourceVersion)
			bound, err := ProductVariantBoundProductUID(next.OwnerReferences)
			require.NoError(t, err)
			require.Equal(t, parent.Parent.UID, bound)
			require.Contains(t, string(next.OwnerReferences), "9007199254740993")
			_, err = PrepareProductVariantAttachment(current, candidate, parent.Parent, "7", current.WriteFence)
			require.ErrorIs(t, err, ErrProjectionNotReady)
			_, _, err = PrepareProductVariantFirstCombinationCommit(current, candidate, "7", current.WriteFence, parent, claim, nil)
			require.ErrorIs(t, err, ErrProjectionNotReady, "first-combination UPDATE preparation is not attachment")
		})
	}
}

func TestProductVariantCombinationAttachmentRejectsUnprovedEvidence(t *testing.T) {
	for _, invalid := range []string{"parent UID", "namespace", "incarnation", "epoch", "compatibility", "claim UID",
		"claim birth", "claim operation", "claim token", "claim bytes", "declared keys", "bound source", "ready source",
		"changed authored data", "incomplete selections", "legacy selections"} {
		t.Run(invalid, func(t *testing.T) {
			current, candidate, parent, claim := variantCombinationAttachmentFixture(t)
			expected := ErrConflict
			switch invalid {
			case "parent UID":
				parent.Parent.UID = uuid.NewString()
			case "namespace":
				parent.Parent.Namespace = "other"
			case "incarnation":
				parent.Parent.TranslationTargetSource.NamespaceUID = uuid.NewString()
			case "epoch":
				parent.RelationEpoch++
			case "compatibility":
				parent.CompatibilityHash = "wrong"
			case "claim UID":
				claim.VariantUID = uuid.NewString()
			case "claim birth":
				claim.CreationTimestamp = claim.CreationTimestamp.Add(time.Millisecond)
			case "claim operation":
				claim.OperationID = uuid.NewString()
			case "claim token":
				claim.WriteFence = "different"
			case "claim bytes":
				claim.CanonicalBytes = []byte("wrong")
			case "declared keys":
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.NewClaimKeys = nil
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			case "bound source":
				current.OwnerReferences = json.RawMessage(fmt.Sprintf(`[{"kind":"Product","uid":%q}]`, parent.Parent.UID))
			case "ready source":
				current.Status = json.RawMessage(`{"conditions":[{"type":"Ready","status":"True"}]}`)
				expected = ErrProjectionNotReady
			case "changed authored data":
				candidate.Body = "changed"
			case "incomplete selections":
				parent.Options = append(parent.Options, catalog.ProductOptionKeySet{OptionKey: "size", DataType: catalog.ProductOptionDataTypeChoice, ValueKeys: []string{"small"}})
				var err error
				_, parent.CompatibilityHash, err = catalog.EncodeProductOptionsCompatibility(parent.Options)
				require.NoError(t, err)
				expected = ErrProjectionNotReady
			case "legacy selections":
				current.Spec = json.RawMessage(`{"sku":"assigned","productRef":{"name":"not-created-yet"},"selectedOptions":[{"name":"color","value":"black"}]}`)
				candidate.Spec = bytes.Clone(current.Spec)
				intent, err := DecodeProductVariantMutationIntent(current.MutationIntent)
				require.NoError(t, err)
				intent.CandidateDigest, err = ProductVariantMutationDigest(current)
				require.NoError(t, err)
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
				expected = ErrRepairRequired
			}
			next, err := PrepareProductVariantAttachmentWithCombination(current, candidate, parent, claim, "7", current.WriteFence)
			require.ErrorIs(t, err, expected)
			require.Nil(t, next)
		})
	}
}

func TestProductVariantAttachmentPreparationPreservesForeignOwnership(t *testing.T) {
	current, candidate, parent := variantAttachmentPublicationFixture(t)
	before := *current
	next, err := PrepareProductVariantAttachment(current, candidate, parent, "7", "reserved-token")
	require.NoError(t, err)
	require.Equal(t, before, *current)
	require.Equal(t, current.Generation, next.Generation, "attachment does not change authored generation")
	require.Equal(t, current.Status, next.Status, "attachment is not positive readiness")
	require.Equal(t, current.Finalizers, next.Finalizers)
	require.Equal(t, current.TranslationTargetSource, next.TranslationTargetSource)
	require.Equal(t, current.MutationIntent, next.MutationIntent)
	var owners []json.RawMessage
	require.NoError(t, json.Unmarshal(next.OwnerReferences, &owners))
	require.Len(t, owners, 2)
	var originalOwners []json.RawMessage
	require.NoError(t, json.Unmarshal(current.OwnerReferences, &originalOwners))
	require.JSONEq(t, string(originalOwners[0]), string(owners[0]))
	require.Contains(t, string(owners[0]), "9007199254740993")
	var productOwner struct {
		UID, Name, Kind, APIVersion, RepositoryID string
		BlockOwnerDeletion                        bool
	}
	require.NoError(t, json.Unmarshal(owners[1], &productOwner))
	require.Equal(t, parent.UID, productOwner.UID)
	require.Equal(t, parent.Name, productOwner.Name)
	require.Equal(t, parent.RepositoryID, productOwner.RepositoryID)
	require.True(t, productOwner.BlockOwnerDeletion)
	require.Equal(t, "8", next.ResourceVersion)
}

func TestProductVariantAttachmentPreparationRefusesUnprovedParent(t *testing.T) {
	for _, state := range []string{"missing parent", "replacement UID", "wrong name", "wrong namespace", "wrong incarnation",
		"terminating parent", "bound child", "ready child", "changed authored data", "malformed owners", "malformed status", "wrong kind"} {
		t.Run(state, func(t *testing.T) {
			current, candidate, parent := variantAttachmentPublicationFixture(t)
			expected := ErrConflict
			switch state {
			case "missing parent":
				parent = nil
				expected = ErrInvalidArgument
			case "replacement UID":
				parent.UID = uuid.NewString()
			case "wrong name":
				parent.Name = "another"
			case "wrong namespace":
				parent.Namespace = "elsewhere"
			case "wrong incarnation":
				parent.TranslationTargetSource.NamespaceUID = uuid.NewString()
			case "terminating parent":
				now := time.Now()
				parent.DeletionTimestamp = &now
			case "bound child":
				current.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"` + uuid.NewString() + `"}]`)
			case "ready child":
				current.Status = json.RawMessage(`{"conditions":[{"type":"Ready","status":"True"}]}`)
				expected = ErrProjectionNotReady
			case "changed authored data":
				candidate.Body = "changed"
			case "malformed owners":
				current.OwnerReferences = json.RawMessage(`{`)
				expected = ErrRepairRequired
			case "malformed status":
				current.Status = json.RawMessage(`{`)
				expected = ErrRepairRequired
			case "wrong kind":
				parent.Kind = "Category"
				expected = ErrProjectionNotReady
			}
			next, err := PrepareProductVariantAttachment(current, candidate, parent, "7", "reserved-token")
			require.ErrorIs(t, err, expected)
			require.Nil(t, next)
		})
	}
}

func TestProductVariantPublicationPreparationRejectsSourceSubstitution(t *testing.T) {
	for _, field := range []string{"digest", "creation time", "creation actor", "assigned sku", "product", "repository", "retiring source", "wrong version", "wrong fence"} {
		t.Run(field, func(t *testing.T) {
			current, candidate, intent := variantPublicationFixture(t)
			fence := "reserved-token"
			expected := ErrConflict
			switch field {
			case "digest":
				candidate.Body = "not reserved"
			case "creation time":
				candidate.CreationTimestamp = candidate.CreationTimestamp.Add(time.Second)
			case "creation actor":
				candidate.CreationActor = "forged"
			case "assigned sku":
				candidate.SKU = "replacement"
			case "product":
				candidate.ProductRefName = "replacement"
			case "repository":
				candidate.RepositoryID = uuid.NewString()
				expected = ErrProjectionNotReady
			case "retiring source":
				now := time.Now()
				current.DeletionTimestamp = &now
			case "wrong version":
				candidate.ResourceVersion = "9"
			case "wrong fence":
				fence = "other-token"
			}
			if field != "digest" {
				digest, err := ProductVariantMutationDigest(candidate)
				require.NoError(t, err)
				intent.CandidateDigest = digest
				current.MutationIntent, err = json.Marshal(intent)
				require.NoError(t, err)
			}
			next, _, err := PrepareProductVariantMutationCommit(current, candidate, "7", fence)
			require.ErrorIs(t, err, expected)
			require.Nil(t, next)
		})
	}
}
