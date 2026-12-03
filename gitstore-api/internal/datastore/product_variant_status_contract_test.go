// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type variantStatusStore interface {
	UpdateProductVariantStatus(ctx context.Context, namespace, name, exactUID string, patch datastore.ProductVariantStatusPatch) (*datastore.ProductVariant, error)
}

func variantPricingStatusResult(t *testing.T, variant *datastore.ProductVariant) *datastore.ProductVariantPricingResult {
	t.Helper()
	var spec catalog.ProductVariantSpec
	require.NoError(t, json.Unmarshal(variant.Spec, &spec))
	validator, err := validate.NewPricingValidator()
	require.NoError(t, err)
	evidence, err := validator.CheckPricing(t.Context(), variant.UID, spec.Pricing)
	require.NoError(t, err)
	result := &datastore.ProductVariantPricingResult{
		SpecDigest: sha256.Sum256(variant.Spec),
		Condition: catalog.Condition{
			Type: catalog.ConditionPricingAccepted, Status: catalog.ConditionTrue,
			ObservedGeneration: variant.Generation, Reason: "StaticPricingAccepted",
			LastTransitionTime: time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC),
		},
		Evidence: evidence,
	}
	if spec.Pricing != nil && spec.Pricing.PriceSet != nil {
		result.PriceSet = &catalog.ResolvedPriceSetDefinition{
			Name: spec.Pricing.PriceSet.Name, Hash: evidence.PricingDigest,
			CompiledExpressions: int32(evidence.CheckedExpressions), PriceCount: int64(len(spec.Pricing.PriceSet.Prices)),
			Currencies: []string{"USD"}, Strategies: []string{"fixedUnitPrice"},
		}
	}
	return result
}

func TestProductVariantPricingStatusPreservesForeignStateAndSuppressesNoop(t *testing.T) {
	store, _, variant, _ := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.Spec = json.RawMessage(`{"productRef":{"name":"not-created-yet"},"pricing":{"priceSet":{"name":"retail","prices":[{"name":"base","currencyCode":"USD","amount":"1","strategy":{"type":"fixedUnitPrice"}}]}}}`)
		variant.Status = json.RawMessage(`{"observedGeneration":2,"lastAppliedRevision":"main@sha1:accepted","conditions":[{"type":"AdmissionAccepted","status":"True"},{"type":"ShippingPrepared","status":"True"}],"resolved":{"shipping":{"count":9007199254740993},"inventory":{"managed":true}},"foreign":{"keep":true}}`)
		variant.Finalizers = []string{"foreign/finalizer"}
	})
	result := variantPricingStatusResult(t, variant)
	writer := store.(variantStatusStore)
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	patch := datastore.ProductVariantStatusPatch{ResourceVersion: variant.ResourceVersion, Pricing: result}
	updated, err := writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.NoError(t, err)
	require.Equal(t, "8", updated.ResourceVersion)
	require.Equal(t, variant.Spec, updated.Spec)
	require.Equal(t, variant.Generation, updated.Generation)
	require.Equal(t, variant.OwnerReferences, updated.OwnerReferences)
	require.Equal(t, variant.Finalizers, updated.Finalizers)
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(updated.Status, &status))
	require.JSONEq(t, `{"keep":true}`, string(status["foreign"]))
	var resolved map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(status["resolved"], &resolved))
	require.JSONEq(t, `{"count":9007199254740993}`, string(resolved["shipping"]))
	require.JSONEq(t, `{"managed":true}`, string(resolved["inventory"]))
	var typed catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(updated.Status, &typed))
	require.Equal(t, int64(2), typed.ObservedGeneration)
	require.Equal(t, "main@sha1:accepted", typed.LastAppliedRevision)
	require.Equal(t, "AdmissionAccepted", typed.Conditions[0].Type)
	require.Equal(t, "ShippingPrepared", typed.Conditions[1].Type)
	require.Equal(t, result.Evidence, typed.PricingEvidence)
	require.Equal(t, result.PriceSet, typed.Resolved.PriceSet)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, before.HighWater+1, after.HighWater)
	patch.ResourceVersion = updated.ResourceVersion
	result.Condition.LastTransitionTime = result.Condition.LastTransitionTime.Add(time.Minute)
	repeated, err := writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.NoError(t, err)
	require.Equal(t, updated.ResourceVersion, repeated.ResourceVersion)
	require.Equal(t, updated.Status, repeated.Status)
	afterNoop, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, after.HighWater, afterNoop.HighWater)
}

func TestProductVariantPricingStatusRejectsWrongSourceAndIncompleteResult(t *testing.T) {
	for _, field := range []string{"source", "owner", "missing evidence", "wrong condition", "stale generation", "negative evidence", "unbound summary"} {
		t.Run(field, func(t *testing.T) {
			store, _, variant, _ := mutationStoreFixture(t)
			result := variantPricingStatusResult(t, variant)
			switch field {
			case "source":
				result.SpecDigest[0] ^= 1
			case "owner":
				result.Evidence.VariantUID = uuid.NewString()
			case "missing evidence":
				result.Evidence = nil
			case "wrong condition":
				result.Condition.Type = catalog.ConditionReady
			case "stale generation":
				result.Condition.ObservedGeneration--
			case "negative evidence":
				result.Condition.Status = catalog.ConditionFalse
			case "unbound summary":
				result.PriceSet = &catalog.ResolvedPriceSetDefinition{Hash: "unbound"}
			}
			updated, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID,
				datastore.ProductVariantStatusPatch{ResourceVersion: variant.ResourceVersion, Pricing: result})
			require.Error(t, err)
			require.Nil(t, updated)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			require.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			require.Equal(t, variant.Status, current.Status)
		})
	}
}

func TestProductVariantPricingFailureRemovesOnlyPricingProofAndSummary(t *testing.T) {
	store, _, variant, _ := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.Status = json.RawMessage(`{"conditions":[{"type":"PricingAccepted","status":"True"},{"type":"ShippingPrepared","status":"True"}],"pricingEvidence":{"variantUID":"old"},"resolved":{"priceSet":{"name":"old"},"shipping":{"keep":true}}}`)
	})
	result := &datastore.ProductVariantPricingResult{
		SpecDigest: sha256.Sum256(variant.Spec),
		Condition: catalog.Condition{
			Type: catalog.ConditionPricingAccepted, Status: catalog.ConditionFalse,
			ObservedGeneration: variant.Generation, Reason: "InvalidStaticPricing", Message: "invalid stored amount",
		},
	}
	updated, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID,
		datastore.ProductVariantStatusPatch{ResourceVersion: variant.ResourceVersion, Pricing: result})
	require.NoError(t, err)
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(updated.Status, &status))
	require.NotContains(t, status, "pricingEvidence")
	require.JSONEq(t, `{"shipping":{"keep":true}}`, string(status["resolved"]))
	var conditions []catalog.Condition
	require.NoError(t, json.Unmarshal(status["conditions"], &conditions))
	require.Equal(t, result.Condition, conditions[0])
	require.Equal(t, "ShippingPrepared", conditions[1].Type)
}

func attachedVariantStatusFixture(t *testing.T, options, selections string, customize ...func(*datastore.ProductVariant)) (datastore.Datastore, *datastore.ProductVariant, *datastore.Product, *datastore.ProductVariantRelationHead) {
	t.Helper()
	store, mutations, relations, source, parent, head, intent := attachmentStoreFixtureWithOptions(t, json.RawMessage(options), func(source *datastore.ProductVariant) {
		source.Kind, source.APIVersion = "ProductVariant", "catalog.gitstore.dev/v1beta1"
		source.CreationTimestamp = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		source.Spec = json.RawMessage(`{"productRef":{"name":"not-created-yet"},"selectedOptions":` + selections + `}`)
		source.Status = json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True","observedGeneration":3},{"type":"Ready","status":"False"}],"resolved":{"foreign":{"count":9007199254740993}}}`)
		for _, change := range customize {
			change(source)
		}
	})
	keys, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	require.NoError(t, err)
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	require.NoError(t, err)
	combination, _, offeredErr := catalog.ResolveProductVariantOptionKeys(keys, pairs)
	if offeredErr == nil && combination != nil {
		intent.Mutation.NewClaimKeys = []string{"combination:" + combination.Hash}
	}
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	candidate := *source
	candidate.ResourceVersion = "8"
	require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, source.ResourceVersion, reserved.WriteFence))
	head, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	source, err = store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	return store, source, parent, head
}

func parentStatusPatch(t *testing.T, source *datastore.ProductVariant, parent *datastore.Product, accepted bool) datastore.ProductVariantStatusPatch {
	t.Helper()
	optionStatus := catalog.ConditionFalse
	if accepted {
		optionStatus = catalog.ConditionTrue
	}
	return datastore.ProductVariantStatusPatch{
		ResourceVersion: source.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: parent.Name, UID: parent.UID, ResourceVersion: parent.ResourceVersion,
		},
		Pricing: variantPricingStatusResult(t, source),
		Conditions: []catalog.Condition{
			{Type: catalog.ConditionProductResolved, Status: catalog.ConditionTrue, ObservedGeneration: source.Generation},
			{Type: catalog.ConditionOptionsAccepted, Status: optionStatus, ObservedGeneration: source.Generation},
			{Type: catalog.ConditionReady, Status: optionStatus, ObservedGeneration: source.Generation},
		},
	}
}

func TestProductVariantParentStatusRequiresFreshExistingBindingAndClaims(t *testing.T) {
	options := `{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`
	for _, selection := range []struct {
		name, options, pairs string
		accepted             bool
	}{
		{"no axes", `{}`, `[]`, true},
		{"complete", options, `[{"optionKey":"color","valueKey":"black"}]`, true},
		{"incomplete", options, `[]`, false},
		{"not offered", options, `[{"optionKey":"color","valueKey":"white"}]`, false},
	} {
		t.Run(selection.name, func(t *testing.T) {
			store, source, parent, head := attachedVariantStatusFixture(t, selection.options, selection.pairs)
			patch := parentStatusPatch(t, source, parent, selection.accepted)
			writer := store.(variantStatusStore)
			updated, err := writer.UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID, patch)
			require.NoError(t, err)
			var status catalog.ProductVariantStatus
			require.NoError(t, json.Unmarshal(updated.Status, &status))
			require.Equal(t, parent.UID, status.Resolved.Product.UID)
			require.Equal(t, parent.UID, status.ParentEvidence.ParentUID)
			require.Equal(t, parent.ResourceVersion, status.ParentEvidence.ParentResourceVersion)
			require.NotEmpty(t, status.ParentEvidence.OptionsDigest)
			require.NotEmpty(t, status.ParentEvidence.RelationFenceToken)
			require.Equal(t, source.Spec, updated.Spec)
			require.Equal(t, source.OwnerReferences, updated.OwnerReferences)
			require.Contains(t, string(updated.Status), `"count":9007199254740993`)
			require.Equal(t, source.Finalizers, updated.Finalizers)
			if selection.name == "complete" {
				require.NotEmpty(t, status.Resolved.SelectedOptionsHash)
			} else {
				require.Empty(t, status.Resolved.SelectedOptionsHash)
			}
			patch.ResourceVersion = updated.ResourceVersion
			repeated, err := writer.UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID, patch)
			require.NoError(t, err)
			require.Equal(t, updated.ResourceVersion, repeated.ResourceVersion)
			stable, err := store.(datastore.ProductVariantRelationStore).GetProductVariantRelationHead(t.Context(), head.Key)
			require.NoError(t, err)
			require.Equal(t, head, stable, "status must not attach, alter blockers or advance the relation")
			currentProof, err := store.(datastore.ProductVariantParentReadStore).ReadProductVariantParentStatus(t.Context(),
				variantParentReadRequest(updated, parent))
			require.NoError(t, err)
			require.Equal(t, datastore.ProductVariantParentReadResult{Current: true}, currentProof,
				"current parent proof must preserve negative/incomplete option diagnostics")
		})
	}
}

func TestProductVariantParentStatusRejectsStaleAndUnprovedReadiness(t *testing.T) {
	for _, changed := range []string{"parent UID", "parent name", "parent version", "missing pricing", "negative pricing", "unproved complete", "stale condition", "admission", "terminating source"} {
		t.Run(changed, func(t *testing.T) {
			pairs := `[]`
			if changed == "unproved complete" {
				pairs = `[{"optionKey":"extra","valueKey":"value"}]`
			}
			store, source, parent, _ := attachedVariantStatusFixture(t, `{}`, pairs, func(source *datastore.ProductVariant) {
				if changed == "admission" {
					source.Status = json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"False","observedGeneration":3}]}`)
				}
			})
			if changed == "terminating source" {
				var err error
				source, err = store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(t.Context(), source.UID,
					source.ResourceVersion, datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
				require.NoError(t, err)
			}
			patch := parentStatusPatch(t, source, parent, true)
			switch changed {
			case "parent UID":
				patch.Parent.UID = uuid.NewString()
			case "parent name":
				patch.Parent.Name = "replacement"
			case "parent version":
				patch.Parent.ResourceVersion = "11"
			case "missing pricing":
				patch.Pricing = nil
			case "negative pricing":
				patch.Pricing.Condition.Status = catalog.ConditionFalse
				patch.Pricing.Condition.Reason = "InvalidStaticPricing"
				patch.Pricing.Evidence = nil
			case "stale condition":
				patch.Conditions[2].ObservedGeneration--
			}
			before, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			updated, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID, patch)
			require.Error(t, err)
			require.Nil(t, updated)
			current, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, before.ResourceVersion, current.ResourceVersion)
			require.Equal(t, before.Status, current.Status)
		})
	}
}

func TestProductVariantParentStatusRetainsCurrentEvidenceAcrossSiblingEpochs(t *testing.T) {
	store, source, parent, head := attachedVariantStatusFixture(t, `{}`, `[]`)
	_, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID,
		parentStatusPatch(t, source, parent, true))
	require.NoError(t, err)
	identity := datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID}
	updated, err := store.(datastore.ProductVariantMutationStore).GetProductVariantMutation(t.Context(), identity)
	require.NoError(t, err)
	parentSnapshot := *parent
	parentSnapshot.TranslationTargetSource.NamespaceUID = head.Key.NamespaceUID
	later := *head
	later.Epoch += 2
	unassigned := ""
	patch, err := datastore.QualifyProductVariantParentStatus(updated, parentStatusPatch(t, updated, parent, true),
		datastore.ProductVariantParentStatusEvidence{Parent: &parentSnapshot, Head: &later, AssignmentHash: &unassigned})
	require.NoError(t, err)
	require.True(t, datastore.ProductVariantParentStatusEvidenceMatches(updated, patch),
		"settled sibling work does not change this Variant's parent, selections or claims")
	candidate := *updated
	changed, err := datastore.ApplyProductVariantStatusPatch(&candidate, identity, patch)
	require.NoError(t, err)
	require.False(t, changed, "reconciliation must not chase unrelated head epochs")
	require.Equal(t, *updated, candidate)

	for _, field := range []string{"deletion requested", "birth", "Namespace incarnation", "Product binding", "authored parent name"} {
		t.Run("captured "+field, func(t *testing.T) {
			current := *updated
			switch field {
			case "deletion requested":
				at := updated.CreationTimestamp.Add(time.Second)
				current.DeletionTimestamp = &at
			case "birth":
				current.CreationTimestamp = current.CreationTimestamp.Add(time.Millisecond)
			case "Namespace incarnation":
				current.TranslationTargetSource.NamespaceUID = uuid.NewString()
			case "Product binding":
				current.OwnerReferences = json.RawMessage(`[]`)
			case "authored parent name":
				current.ProductRefName = "different-parent"
			}
			before := current
			require.False(t, datastore.ProductVariantParentStatusEvidenceMatches(&current, patch),
				"a captured qualification cannot survive changed source incarnation, binding or lifecycle state")
			changed, err := datastore.ApplyProductVariantStatusPatch(&current, identity, patch)
			require.ErrorIs(t, err, datastore.ErrConflict)
			require.False(t, changed)
			require.Equal(t, before, current)
		})
	}

	for _, field := range []string{"owner API version", "owner name", "owner blocking"} {
		t.Run(field, func(t *testing.T) {
			current := *updated
			var references []json.RawMessage
			require.NoError(t, json.Unmarshal(current.OwnerReferences, &references))
			for i, raw := range references {
				var reference catalog.OwnerReference
				require.NoError(t, json.Unmarshal(raw, &reference))
				if reference.Kind != "Product" {
					continue
				}
				switch field {
				case "owner API version":
					reference.APIVersion = "unsupported"
				case "owner name":
					reference.Name = "different-parent"
				case "owner blocking":
					reference.BlockOwnerDeletion = false
				}
				references[i], err = json.Marshal(reference)
				require.NoError(t, err)
			}
			current.OwnerReferences, err = json.Marshal(references)
			require.NoError(t, err)
			before := current
			qualified, err := datastore.QualifyProductVariantParentStatus(&current, parentStatusPatch(t, &current, &parentSnapshot, true),
				datastore.ProductVariantParentStatusEvidence{Parent: &parentSnapshot, Head: &later, AssignmentHash: &unassigned})
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.False(t, datastore.ProductVariantParentStatusEvidenceMatches(&current, qualified))
			require.False(t, datastore.ProductVariantParentStatusEvidenceMatches(&current, patch),
				"matching owner UID cannot excuse malformed blocking ownership")
			changed, err := datastore.ApplyProductVariantStatusPatch(&current, identity, patch)
			require.ErrorIs(t, err, datastore.ErrRepairRequired)
			require.False(t, changed)
			require.Equal(t, before, current)
		})
	}

	for _, field := range []string{"source kind", "source API version", "parent kind", "parent API version"} {
		for _, value := range []string{"", "unsupported"} {
			t.Run(field+"/"+value, func(t *testing.T) {
				current, currentParent := *updated, parentSnapshot
				switch field {
				case "source kind":
					current.Kind = value
				case "source API version":
					current.APIVersion = value
				case "parent kind":
					currentParent.Kind = value
				case "parent API version":
					currentParent.APIVersion = value
				}
				before := current
				qualified, err := datastore.QualifyProductVariantParentStatus(&current, parentStatusPatch(t, &current, &currentParent, true),
					datastore.ProductVariantParentStatusEvidence{Parent: &currentParent, Head: &later, AssignmentHash: &unassigned})
				require.ErrorIs(t, err, datastore.ErrRepairRequired)
				require.False(t, datastore.ProductVariantParentStatusEvidenceMatches(&current, qualified))
				require.Equal(t, before, current, "unsupported headers cannot be normalized while qualifying status")
				if field == "source kind" || field == "source API version" {
					require.False(t, datastore.ProductVariantParentStatusEvidenceMatches(&current, patch),
						"header drift must invalidate a previously captured qualification")
					changed, err := datastore.ApplyProductVariantStatusPatch(&current, identity, patch)
					require.ErrorIs(t, err, datastore.ErrConflict)
					require.False(t, changed)
					require.Equal(t, before, current)
				}
			})
		}
	}

	for _, token := range []string{"", "0", "03", "+1", "not-an-epoch", "18446744073709551615", "18446744073709551616"} {
		t.Run("invalid issuance "+token, func(t *testing.T) {
			var status catalog.ProductVariantStatus
			require.NoError(t, json.Unmarshal(updated.Status, &status))
			status.ParentEvidence.RelationFenceToken = token
			stale := *updated
			stale.Status, err = json.Marshal(status)
			require.NoError(t, err)
			qualified, err := datastore.QualifyProductVariantParentStatus(&stale, parentStatusPatch(t, &stale, parent, true),
				datastore.ProductVariantParentStatusEvidence{Parent: &parentSnapshot, Head: &later, AssignmentHash: &unassigned})
			require.NoError(t, err)
			require.False(t, datastore.ProductVariantParentStatusEvidenceMatches(&stale, qualified))
		})
	}
	for _, drift := range []string{"parent version", "parent options", "assignment", "generation"} {
		t.Run(drift, func(t *testing.T) {
			current, currentParent, currentHead, assignment := *updated, parentSnapshot, later, unassigned
			switch drift {
			case "parent version":
				currentParent.ResourceVersion = "999"
				currentHead.ResourceVersion = currentParent.ResourceVersion
			case "parent options":
				currentParent.Spec = json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"black","title":"Black"}]}}]}`)
			case "assignment":
				assignment = "foreign"
			case "generation":
				current.Generation++
			}
			qualified, err := datastore.QualifyProductVariantParentStatus(&current, parentStatusPatch(t, &current, &currentParent, true),
				datastore.ProductVariantParentStatusEvidence{Parent: &currentParent, Head: &currentHead, AssignmentHash: &assignment})
			require.NoError(t, err)
			require.False(t, datastore.ProductVariantParentStatusEvidenceMatches(&current, qualified),
				"an older issuance token cannot authorize changed parent, selection or generation facts")
		})
	}
}

func TestProductVariantParentStatusConcurrentWritersUseOneVersionAndEvent(t *testing.T) {
	store, source, parent, _ := attachedVariantStatusFixture(t, `{}`, `[]`)
	patch := parentStatusPatch(t, source, parent, true)
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	results := make(chan error, 2)
	var writers sync.WaitGroup
	start := make(chan struct{})
	for range 2 {
		writers.Go(func() {
			<-start
			_, err := store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), source.Namespace, source.Name, source.UID, patch)
			results <- err
		})
	}
	close(start)
	writers.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrConflict)
		}
	}
	require.Equal(t, 1, successes)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	require.Equal(t, before.HighWater+1, after.HighWater)
}

func TestProductVariantUnresolvedStatusPersistence(t *testing.T) {
	store, _, variant, intent := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.Status = json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True"},{"type":"ShippingPrepared","status":"True"}],"resolved":{"shipping":{"count":9007199254740993}}}`)
		variant.Finalizers = []string{"foreign/finalizer"}
	})
	writer, ok := store.(variantStatusStore)
	require.True(t, ok, "memdb must provide the guarded status adapter")
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	before, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	patch := datastore.ProductVariantStatusPatch{
		ResourceVersion: variant.ResourceVersion,
		Conditions: []catalog.Condition{
			{Type: catalog.ConditionProductResolved, Status: catalog.ConditionFalse, Reason: "ProductNotFound"},
			{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, Reason: "ProductNotFound"},
		},
		Resolved: json.RawMessage(`null`),
	}
	updated, err := writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.NoError(t, err)
	assert.Equal(t, "8", updated.ResourceVersion)
	assert.Equal(t, variant.Generation, updated.Generation)
	assert.Equal(t, variant.Spec, updated.Spec)
	assert.Equal(t, variant.OwnerReferences, updated.OwnerReferences)
	assert.Equal(t, variant.Finalizers, updated.Finalizers)
	assert.Empty(t, updated.WriteFence)
	assert.Empty(t, updated.MutationIntent)
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(updated.Status, &status))
	assert.JSONEq(t, `{"shipping":{"count":9007199254740993}}`, string(status["resolved"]))
	var conditions []catalog.Condition
	require.NoError(t, json.Unmarshal(status["conditions"], &conditions))
	require.Len(t, conditions, 4)
	assert.Equal(t, catalog.ConditionAdmissionAccepted, conditions[0].Type)
	assert.Equal(t, "ShippingPrepared", conditions[1].Type)
	after, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater+1, after.HighWater)

	patch.ResourceVersion = updated.ResourceVersion
	repeated, err := writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.NoError(t, err)
	assert.Equal(t, updated.ResourceVersion, repeated.ResourceVersion)
	afterNoop, err := journal.Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, after.HighWater, afterNoop.HighWater)
	private, err := store.(datastore.ProductVariantMutationStore).GetProductVariantMutation(t.Context(), intent.Identity)
	require.NoError(t, err)
	assert.Empty(t, private.MutationIntent)
}

func TestProductVariantStatusPersistenceRejectsUnprovedPositiveState(t *testing.T) {
	for _, field := range []string{"Ready", "ProductResolved", "OptionsAccepted", "product", "selectedOptionsHash", "parentEvidence"} {
		t.Run(field, func(t *testing.T) {
			store, _, variant, _ := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
				if field == "parentEvidence" {
					variant.Status = json.RawMessage(`{"parentEvidence":{"parentUID":"stale"}}`)
				}
			})
			writer, ok := store.(variantStatusStore)
			require.True(t, ok)
			patch := datastore.ProductVariantStatusPatch{ResourceVersion: variant.ResourceVersion}
			switch field {
			case "Ready", "ProductResolved", "OptionsAccepted":
				patch.Conditions = []catalog.Condition{{Type: field, Status: catalog.ConditionTrue}}
			case "product":
				patch.Resolved = json.RawMessage(`{"product":{"name":"parent","uid":"unproved"}}`)
			case "selectedOptionsHash":
				patch.Resolved = json.RawMessage(`{"selectedOptionsHash":"unproved"}`)
			}
			before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			updated, err := writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
			require.ErrorIs(t, err, datastore.ErrProjectionNotReady)
			assert.Nil(t, updated)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Equal(t, variant.Status, current.Status)
			assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestProductVariantStatusPersistenceRejectsStaleIdentityAndPendingMutation(t *testing.T) {
	for _, field := range []string{"namespace", "name", "uid", "version", "malformed version", "pending", "cancelled", "source indexes", "foreign condition"} {
		t.Run(field, func(t *testing.T) {
			store, coordinator, variant, intent := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
				if field == "source indexes" {
					variant.Spec = json.RawMessage(`{"productRef":{"name":"other"}}`)
				}
				if field == "malformed version" {
					variant.ResourceVersion = "invalid"
				}
			})
			writer, ok := store.(variantStatusStore)
			require.True(t, ok)
			ctx := t.Context()
			namespace, name, uid := variant.Namespace, variant.Name, variant.UID
			patch := datastore.ProductVariantStatusPatch{
				ResourceVersion: variant.ResourceVersion,
				Conditions:      []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse}},
			}
			switch field {
			case "namespace":
				namespace = "other"
			case "name":
				name = "other"
			case "uid":
				uid = uuid.NewString()
			case "version":
				patch.ResourceVersion = "6"
			case "pending":
				_, err := coordinator.BeginProductVariantMutation(ctx, intent)
				require.NoError(t, err)
			case "cancelled":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			case "foreign condition":
				patch.Conditions = []catalog.Condition{{Type: catalog.ConditionAdmissionAccepted, Status: catalog.ConditionTrue}}
			}
			updated, err := writer.UpdateProductVariantStatus(ctx, namespace, name, uid, patch)
			require.Error(t, err)
			assert.Nil(t, updated)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			assert.Equal(t, variant.Status, current.Status)
		})
	}
}

func TestProductVariantStatusPersistenceSerializesConcurrentWriters(t *testing.T) {
	store, _, variant, _ := mutationStoreFixture(t)
	writer := store.(variantStatusStore)
	before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	results := make(chan error, 2)
	start := make(chan struct{})
	var wait sync.WaitGroup
	for _, reason := range []string{"actor-a", "actor-b"} {
		wait.Go(func() {
			<-start
			_, err := writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, datastore.ProductVariantStatusPatch{
				ResourceVersion: variant.ResourceVersion,
				Conditions:      []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, Reason: reason}},
			})
			results <- err
		})
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrConflict)
		}
	}
	require.Equal(t, 1, successes)
	after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater+1, after.HighWater)
}

func TestProductVariantStatusPersistenceFencesHeadBeforeVariantReservation(t *testing.T) {
	store, mutations, relations, variant, _, head, intent := relationStoreFixture(t)
	writer := store.(variantStatusStore)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	patch := datastore.ProductVariantStatusPatch{
		ResourceVersion: variant.ResourceVersion,
		Conditions:      []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse}},
	}
	before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	_, err = writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.ErrorIs(t, err, datastore.ErrConflict)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Mutation.Identity, variant.ResourceVersion, reserved.WriteFence))
	_, err = writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.ErrorIs(t, err, datastore.ErrConflict, "closing the Variant token alone cannot release its Product head")
	_, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
	require.NoError(t, err)
	afterRejected, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater, afterRejected.HighWater)
	updated, err := writer.UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, patch)
	require.NoError(t, err, "parent appearance does not require fabricated positive status or a blocking owner")
	assert.Equal(t, "8", updated.ResourceVersion)
	assert.Equal(t, variant.OwnerReferences, updated.OwnerReferences)
}

func TestProductVariantStatusPersistenceRechecksRepositoryScope(t *testing.T) {
	store, _, variant, _ := mutationStoreFixture(t)
	repository, err := store.GetRepository(t.Context(), variant.RepositoryID)
	require.NoError(t, err)
	expected := repository.ResourceVersion
	repository.Namespace = "moved"
	datastore.AdvanceRepositorySystemVersion(repository)
	require.NoError(t, store.UpdateRepository(t.Context(), repository, expected))
	_, err = store.(variantStatusStore).UpdateProductVariantStatus(t.Context(), variant.Namespace, variant.Name, variant.UID, datastore.ProductVariantStatusPatch{
		ResourceVersion: variant.ResourceVersion,
		Conditions:      []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse}},
	})
	require.Error(t, err)
	current, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
	assert.Equal(t, variant.Status, current.Status)
}

func TestProductVariantNeverAttachedTerminationRetainsClaimsUntilRemoval(t *testing.T) {
	store, _, variant, _ := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.SKU = "retained-sku"
		variant.Spec = json.RawMessage(`{"sku":"retained-sku","productRef":{"name":"not-created-yet"}}`)
		variant.Status = json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True"}],"foreign":{"count":9007199254740993}}`)
	})
	lifecycle, ok := store.(datastore.ProductVariantLifecycleStore)
	require.True(t, ok, "memdb must provide guarded lifecycle persistence")
	before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, datastore.ProductVariantForegroundDeletionFinalizer, at)
	require.NoError(t, err)
	assert.Equal(t, "8", terminating.ResourceVersion)
	assert.Equal(t, variant.Generation, terminating.Generation)
	assert.Equal(t, variant.Spec, terminating.Spec)
	assert.Equal(t, variant.OwnerReferences, terminating.OwnerReferences)
	assert.Equal(t, variant.SKU, terminating.SKU)
	require.NotNil(t, terminating.DeletionTimestamp)
	assert.Equal(t, at, *terminating.DeletionTimestamp)
	assert.Contains(t, terminating.Finalizers, datastore.ProductVariantForegroundDeletionFinalizer)
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(terminating.Status, &status))
	assert.Nil(t, status.ParentEvidence)
	assert.Nil(t, status.Resolved)
	assert.Contains(t, status.Conditions, catalog.Condition{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, Reason: "Terminating", LastTransitionTime: at})
	assert.Contains(t, status.Conditions, catalog.Condition{Type: catalog.ConditionTerminating, Status: catalog.ConditionTrue, Reason: "DeletionRequested", LastTransitionTime: at})
	claimed, err := store.GetProductVariantBySKU(t.Context(), variant.Namespace, variant.SKU)
	require.NoError(t, err)
	assert.Equal(t, variant.UID, claimed.UID)
	repeated, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, terminating.ResourceVersion, "", at.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, terminating.ResourceVersion, repeated.ResourceVersion)
	afterTermination, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater+1, afterTermination.HighWater)
	late := *terminating
	late.ResourceVersion, late.Body = "9", "late author"
	require.ErrorIs(t, store.UpdateProductVariant(t.Context(), &late, terminating.ResourceVersion), datastore.ErrConflict)
	require.ErrorIs(t, store.DeleteProductVariantWithResourceVersion(t.Context(), variant.UID, terminating.ResourceVersion), datastore.ErrConflict)
	require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, variant.ResourceVersion), datastore.ErrConflict)
	require.NoError(t, store.CreateProduct(t.Context(), &datastore.Product{
		UID: uuid.NewString(), Namespace: variant.Namespace, Name: variant.ProductRefName, RepositoryID: variant.RepositoryID, ResourceVersion: "1",
	}))
	require.NoError(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion), "a later Product does not strand never-attached deletion")
	_, err = store.GetProductVariantBySKU(t.Context(), variant.Namespace, variant.SKU)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	_, err = store.GetProductVariant(t.Context(), variant.UID)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	require.Error(t, store.CreateProductVariant(t.Context(), variant), "retired UIDs cannot be resurrected")
	replacement := *variant
	replacement.UID = uuid.NewString()
	require.NoError(t, store.CreateProductVariant(t.Context(), &replacement))
	require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion), datastore.ErrNotFound)
	current, err := store.GetProductVariant(t.Context(), replacement.UID)
	require.NoError(t, err)
	assert.Equal(t, replacement.UID, current.UID)
	assert.Equal(t, replacement.SKU, current.SKU)
}

func TestProductVariantNeverAttachedCompletionPreservesForeignFinalizersAndDependents(t *testing.T) {
	for _, blocker := range []string{"foreign finalizer", "blocking dependent", "nonblocking dependent", "cross-repository dependent", "not terminating"} {
		t.Run(blocker, func(t *testing.T) {
			store, _, variant, _ := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
				if blocker == "foreign finalizer" {
					variant.Finalizers = []string{"foreign/cleanup"}
				}
			})
			lifecycle, ok := store.(datastore.ProductVariantLifecycleStore)
			require.True(t, ok)
			if blocker != "not terminating" {
				terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
				require.NoError(t, err)
				variant = terminating
			}
			if blocker != "foreign finalizer" && blocker != "not terminating" {
				ownerRepositoryID := ""
				if blocker == "cross-repository dependent" {
					ownerRepositoryID = uuid.NewString()
				}
				owners, err := json.Marshal([]catalog.OwnerReference{{
					APIVersion: variant.APIVersion, Kind: "ProductVariant", Name: variant.Name, UID: variant.UID,
					BlockOwnerDeletion: blocker != "nonblocking dependent", RepositoryID: ownerRepositoryID,
				}})
				require.NoError(t, err)
				require.NoError(t, store.CreateFile(t.Context(), &datastore.File{
					UID: uuid.NewString(), Namespace: variant.Namespace, Name: "dependent", RepositoryID: variant.RepositoryID,
					ResourceVersion: "1", OwnerReferences: owners,
				}))
			}
			before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			require.Error(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, variant.ResourceVersion))
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			assert.Equal(t, variant.Finalizers, current.Finalizers)
			after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestProductVariantNeverAttachedTerminationRejectsBoundAndPendingState(t *testing.T) {
	for _, blocker := range []string{"bound", "parent evidence", "pending", "wrong finalizer", "stale version", "zero timestamp"} {
		t.Run(blocker, func(t *testing.T) {
			store, coordinator, variant, intent := mutationStoreFixture(t, func(variant *datastore.ProductVariant) {
				switch blocker {
				case "bound":
					variant.OwnerReferences = json.RawMessage(`[{"kind":"Product","uid":"` + uuid.NewString() + `","blockOwnerDeletion":true}]`)
				case "parent evidence":
					variant.Status = json.RawMessage(`{"parentEvidence":{"parentUID":"unproved"}}`)
				}
			})
			lifecycle, ok := store.(datastore.ProductVariantLifecycleStore)
			require.True(t, ok)
			expected, finalizer, at := variant.ResourceVersion, "", time.Now()
			switch blocker {
			case "pending":
				_, err := coordinator.BeginProductVariantMutation(t.Context(), intent)
				require.NoError(t, err)
			case "wrong finalizer":
				finalizer = "foreign/not-owned"
			case "stale version":
				expected = "6"
			case "zero timestamp":
				at = time.Time{}
			}
			updated, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, expected, finalizer, at)
			require.Error(t, err)
			assert.Nil(t, updated)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Nil(t, current.DeletionTimestamp)
			assert.Equal(t, variant.ResourceVersion, current.ResourceVersion)
			assert.Equal(t, variant.Finalizers, current.Finalizers)
		})
	}
}

func TestProductVariantNeverAttachedTerminationCannotBypassPendingProductHead(t *testing.T) {
	store, mutations, relations, variant, _, head, intent := relationStoreFixture(t)
	lifecycle := store.(datastore.ProductVariantLifecycleStore)
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	_, err = lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
	require.ErrorIs(t, err, datastore.ErrConflict)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	require.NoError(t, mutations.AbortProductVariantMutation(t.Context(), intent.Mutation.Identity, variant.ResourceVersion, reserved.WriteFence))
	_, err = lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
	require.ErrorIs(t, err, datastore.ErrConflict)
	_, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, false)
	require.NoError(t, err)
	_, err = lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
	require.NoError(t, err)
}

func TestProductVariantNeverAttachedCompletionPublishesOnceAcrossActors(t *testing.T) {
	store, _, variant, _ := mutationStoreFixture(t)
	lifecycle := store.(datastore.ProductVariantLifecycleStore)
	terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
	require.NoError(t, err)
	before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Go(func() {
			<-start
			results <- lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion)
		})
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrNotFound)
		}
	}
	require.Equal(t, 1, successes)
	after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater+1, after.HighWater)
}

func boundVariantRetirementFixture(t *testing.T, customize ...func(*datastore.ProductVariant)) (datastore.Datastore, datastore.ProductVariantLifecycleStore, datastore.ProductVariantRelationStore, *datastore.ProductVariant, *datastore.Product, *datastore.ProductVariantRelationHead) {
	t.Helper()
	store, mutations, relations, variant, parent, head, intent := attachmentStoreFixture(t, func(variant *datastore.ProductVariant) {
		variant.Finalizers = nil
		variant.SKU = "bound-sku"
		var spec map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(variant.Spec, &spec))
		spec["sku"] = json.RawMessage(`"bound-sku"`)
		var err error
		variant.Spec, err = json.Marshal(spec)
		require.NoError(t, err)
		for _, customize := range customize {
			customize(variant)
		}
	})
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch, intent)
	require.NoError(t, err)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), intent.Mutation)
	require.NoError(t, err)
	candidate := *variant
	candidate.ResourceVersion = intent.Mutation.NextResourceVersion
	require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, variant.ResourceVersion, reserved.WriteFence))
	stable, err := relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	bound, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	return store, store.(datastore.ProductVariantLifecycleStore), relations, bound, parent, stable
}

func TestProductVariantBoundRetirementReleasesRelationshipOnlyAtFinalRemoval(t *testing.T) {
	store, lifecycle, relations, variant, parent, head := boundVariantRetirementFixture(t)
	terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	assert.Equal(t, variant.OwnerReferences, terminating.OwnerReferences)
	assert.Equal(t, variant.SKU, terminating.SKU)
	assert.Equal(t, variant.Generation, terminating.Generation)
	require.Contains(t, terminating.Finalizers, datastore.ProductVariantForegroundDeletionFinalizer)
	retained, err := store.GetProductVariantBySKU(t.Context(), variant.Namespace, variant.SKU)
	require.NoError(t, err)
	assert.Equal(t, variant.UID, retained.UID)
	afterTermination, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	assert.Equal(t, int64(1), afterTermination.BlockingCount)
	assert.Equal(t, head.Epoch+1, afterTermination.Epoch)
	assert.Equal(t, parent.ResourceVersion, afterTermination.ResourceVersion)
	before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	repeated, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, terminating.ResourceVersion, "", time.Now())
	require.NoError(t, err)
	assert.Equal(t, terminating.ResourceVersion, repeated.ResourceVersion)
	unchanged, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	assert.Equal(t, afterTermination, unchanged)
	start := make(chan struct{})
	results := make(chan error, 2)
	var wait sync.WaitGroup
	for range 2 {
		wait.Go(func() {
			<-start
			results <- lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, terminating.ResourceVersion)
		})
	}
	close(start)
	wait.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else {
			require.ErrorIs(t, err, datastore.ErrNotFound)
		}
	}
	require.Equal(t, 1, successes)
	afterRemoval, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
	require.NoError(t, err)
	assert.Zero(t, afterRemoval.BlockingCount)
	assert.Equal(t, afterTermination.Epoch+1, afterRemoval.Epoch)
	assert.Equal(t, parent.ResourceVersion, afterRemoval.ResourceVersion)
	assert.Equal(t, head.CoveragePhase, afterRemoval.CoveragePhase, "removal must not invent coverage certification")
	_, err = store.GetProductVariantBySKU(t.Context(), variant.Namespace, variant.SKU)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	blocked, err := store.(datastore.OwnerReferenceStore).HasBlockingOwnerDependents(t.Context(),
		datastore.OwnerReferenceScope{Namespace: parent.Namespace, RepositoryID: parent.RepositoryID}, parent.UID)
	require.NoError(t, err)
	assert.False(t, blocked)
	after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.HighWater+1, after.HighWater, "repeated termination is a no-op and final removal publishes once")
}

func TestProductVariantBoundRetirementRetainsBlockedRelationship(t *testing.T) {
	for _, blocker := range []string{"foreign finalizer", "nonblocking dependent", "stale version"} {
		t.Run(blocker, func(t *testing.T) {
			store, lifecycle, relations, variant, _, head := boundVariantRetirementFixture(t, func(variant *datastore.ProductVariant) {
				if blocker == "foreign finalizer" {
					variant.Finalizers = []string{"foreign/cleanup"}
				}
			})
			terminating, err := lifecycle.MarkProductVariantTerminating(t.Context(), variant.UID, variant.ResourceVersion, "", time.Now())
			require.NoError(t, err)
			if blocker == "nonblocking dependent" {
				require.NoError(t, store.CreateFile(t.Context(), &datastore.File{
					UID: uuid.NewString(), Namespace: variant.Namespace, Name: "dependent", RepositoryID: variant.RepositoryID,
					ResourceVersion: "1", OwnerReferences: json.RawMessage(`[{"kind":"ProductVariant","uid":"` + variant.UID + `","blockOwnerDeletion":false}]`),
				}))
			}
			expected := terminating.ResourceVersion
			if blocker == "stale version" {
				expected = variant.ResourceVersion
			}
			pending, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
			require.NoError(t, err)
			before, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			require.ErrorIs(t, lifecycle.CompleteProductVariantDeletion(t.Context(), variant.UID, expected), datastore.ErrConflict)
			retained, err := relations.GetProductVariantRelationHead(t.Context(), head.Key)
			require.NoError(t, err)
			assert.Equal(t, pending, retained)
			current, err := store.GetProductVariant(t.Context(), variant.UID)
			require.NoError(t, err)
			assert.Equal(t, terminating.OwnerReferences, current.OwnerReferences)
			assert.Equal(t, terminating.SKU, current.SKU)
			after, err := store.(datastore.ResourceWatchCapable).ResourceWatchJournal().Bounds(t.Context())
			require.NoError(t, err)
			assert.Equal(t, before.HighWater, after.HighWater)
		})
	}
}

func TestProductVariantStatusPatchPreservesForeignStateAndSuppressesNoop(t *testing.T) {
	variant, intent := variantMutationFixture()
	variant.Status = json.RawMessage(`{
		"observedGeneration":3,"lastAppliedRevision":"main@one",
		"conditions":[{"type":"AdmissionAccepted","status":"True"},{"type":"Ready","status":"False"},{"type":"ShippingPrepared","status":"True"}],
		"resolved":{"product":{"name":"old","uid":"old-uid"},"priceSet":{"name":"retained"},"shipping":{"count":9007199254740993}},
		"foreign":{"count":9007199254740993}}`)
	variant.Finalizers = []string{"foreign/finalizer"}
	variant.OwnerReferences = json.RawMessage(`[{"uid":"owner"}]`)
	patch := datastore.ProductVariantStatusPatch{
		ResourceVersion: "7",
		Conditions:      []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse}},
		Resolved:        json.RawMessage(`null`),
	}
	changed, err := datastore.ApplyProductVariantStatusPatch(variant, intent.Identity, patch)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "8", variant.ResourceVersion)
	assert.Equal(t, int64(3), variant.Generation)
	assert.Equal(t, []string{"foreign/finalizer"}, variant.Finalizers)
	assert.JSONEq(t, `[{"uid":"owner"}]`, string(variant.OwnerReferences))
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(variant.Status, &status))
	assert.JSONEq(t, `{"count":9007199254740993}`, string(status["foreign"]))
	assert.JSONEq(t, `{"priceSet":{"name":"retained"},"shipping":{"count":9007199254740993}}`, string(status["resolved"]))
	var conditions []catalog.Condition
	require.NoError(t, json.Unmarshal(status["conditions"], &conditions))
	require.Len(t, conditions, 3)
	assert.Equal(t, "AdmissionAccepted", conditions[0].Type)
	assert.Equal(t, "ShippingPrepared", conditions[2].Type)

	patch.ResourceVersion = "8"
	changed, err = datastore.ApplyProductVariantStatusPatch(variant, intent.Identity, patch)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, "8", variant.ResourceVersion)
}

func TestProductVariantStatusPatchRejectsForeignFieldsAndIdentityMismatch(t *testing.T) {
	for _, field := range []string{"namespace", "name", "uid", "version", "admission", "pricing", "foreign", "priceSet", "duplicate", "status", "malformed", "scalar", "stored null"} {
		t.Run(field, func(t *testing.T) {
			variant, intent := variantMutationFixture()
			variant.Status = json.RawMessage(`{"foreign":{"preserve":true}}`)
			identity := intent.Identity
			patch := datastore.ProductVariantStatusPatch{ResourceVersion: "7"}
			switch field {
			case "namespace":
				identity.Namespace = "other"
			case "name":
				identity.Name = "other"
			case "uid":
				identity.UID = "replacement"
			case "version":
				patch.ResourceVersion = "6"
			case "admission":
				patch.Conditions = []catalog.Condition{{Type: catalog.ConditionAdmissionAccepted, Status: catalog.ConditionTrue}}
			case "pricing":
				patch.Conditions = []catalog.Condition{{Type: catalog.ConditionPricingAccepted, Status: catalog.ConditionTrue}}
			case "foreign":
				patch.Conditions = []catalog.Condition{{Type: "ShippingPrepared", Status: catalog.ConditionTrue}}
			case "priceSet":
				patch.Resolved = json.RawMessage(`{"priceSet":null}`)
			case "duplicate":
				patch.Conditions = []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse}, {Type: catalog.ConditionReady, Status: catalog.ConditionTrue}}
			case "status":
				patch.Conditions = []catalog.Condition{{Type: catalog.ConditionReady, Status: "invalid"}}
			case "malformed":
				patch.Resolved = json.RawMessage(`{`)
			case "scalar":
				patch.Resolved = json.RawMessage(`true`)
			case "stored null":
				variant.Status = json.RawMessage(`null`)
			}
			before := append(json.RawMessage(nil), variant.Status...)
			_, err := datastore.ApplyProductVariantStatusPatch(variant, identity, patch)
			require.Error(t, err)
			assert.Equal(t, before, variant.Status)
			assert.Equal(t, "7", variant.ResourceVersion)
		})
	}
}

func TestProductVariantStatusPatchOmissionAndConditionTransitionTime(t *testing.T) {
	variant, intent := variantMutationFixture()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	variant.Status = json.RawMessage(`{"conditions":[{"type":"Ready","status":"False","lastTransitionTime":"2026-01-01T00:00:00Z"}],"resolved":{"product":{"name":"parent","uid":"parent-uid"}}}`)
	patch := datastore.ProductVariantStatusPatch{
		ResourceVersion: "7",
		Conditions:      []catalog.Condition{{Type: catalog.ConditionReady, Status: catalog.ConditionFalse, LastTransitionTime: at.Add(time.Hour)}},
	}
	changed, err := datastore.ApplyProductVariantStatusPatch(variant, intent.Identity, patch)
	require.NoError(t, err)
	assert.False(t, changed, "a new timestamp alone is not a condition transition")
	assert.Equal(t, "7", variant.ResourceVersion)
	patch.Conditions = []catalog.Condition{}
	changed, err = datastore.ApplyProductVariantStatusPatch(variant, intent.Identity, patch)
	require.NoError(t, err)
	assert.True(t, changed)
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(variant.Status, &status))
	assert.JSONEq(t, `[]`, string(status["conditions"]))
	assert.JSONEq(t, `{"product":{"name":"parent","uid":"parent-uid"}}`, string(status["resolved"]))
}

func TestProductVariantStatusPatchEmptyOwnedStateIsNoop(t *testing.T) {
	for _, stored := range []string{`{}`, `{"conditions":null,"resolved":null}`, `{"conditions":[],"resolved":{}}`} {
		t.Run(stored, func(t *testing.T) {
			variant, intent := variantMutationFixture()
			variant.Status = json.RawMessage(stored)
			zero, empty := int64(0), ""
			changed, err := datastore.ApplyProductVariantStatusPatch(variant, intent.Identity, datastore.ProductVariantStatusPatch{
				ResourceVersion: "7", ObservedGeneration: &zero, LastAppliedRevision: &empty,
				Conditions: []catalog.Condition{}, Resolved: json.RawMessage(`null`),
			})
			require.NoError(t, err)
			assert.False(t, changed)
			assert.Equal(t, "7", variant.ResourceVersion)
			assert.Equal(t, stored, string(variant.Status))
		})
	}
}
