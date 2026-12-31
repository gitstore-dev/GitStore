// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const variantParentStatusMutation = `mutation($input: UpdateProductVariantStatusInput!) {
	result: updateProductVariantStatus(input: $input) {
		productVariant {
			id metadata {name resourceVersion}
			status {conditions {type status reason} resolved {product {name uid}}}
		}
	}
}`

type denyParentStatusRead struct{ auth.AuthZProvider }

func (p denyParentStatusRead) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if action == auth.ActionProductRead {
		return auth.Decision{Outcome: auth.OutcomeDeny}, nil
	}
	return p.AuthZProvider.Authorize(ctx, principal, action, resource)
}

func variantParentStatusFixture(t *testing.T, selections ...string) (*Resolver, *datastore.ProductVariant, *datastore.Product, map[string]any, *statusPricingValidator) {
	t.Helper()
	root, source, input, validator := variantPricingStatusFixture(t, projectedPricingFixture, func(source *datastore.ProductVariant) {
		source.Kind, source.APIVersion = "ProductVariant", "catalog.gitstore.dev/v1beta1"
		source.CreationTimestamp = time.Now().UTC()
		source.Revision = "main@sha1:variant"
		source.OwnerReferences = json.RawMessage(`[{"kind":"Repository","name":"catalog","uid":"` + source.RepositoryID + `","blockOwnerDeletion":true}]`)
		source.Status = json.RawMessage(`{"observedGeneration":1,"lastAppliedRevision":"main@sha1:old","conditions":[{"type":"AdmissionAccepted","status":"True","observedGeneration":3},{"type":"ShippingPrepared","status":"True"}],"resolved":{"foreign":{"count":9007199254740993}},"foreign":{"keep":true}}`)
		if len(selections) != 0 {
			var spec map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(source.Spec, &spec))
			spec["selectedOptions"] = json.RawMessage(selections[0])
			var err error
			source.Spec, err = json.Marshal(spec)
			require.NoError(t, err)
		}
	})
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: source.Namespace, Name: source.ProductRefName,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", RepositoryID: source.RepositoryID,
		ResourceVersion: "12", Generation: 2, Revision: "main@sha1:parent", Spec: json.RawMessage(`{"options":[]}`)}
	if len(selections) != 0 {
		parent.Spec = json.RawMessage(`{"options":[{"key":"color","inline":{"title":"Color","dataType":"Choice","values":[{"key":"blue","title":"Blue"}]}}]}`)
	}
	require.NoError(t, root.store.CreateProduct(t.Context(), parent))
	namespace, err := root.store.GetNamespaceByName(t.Context(), source.Namespace)
	require.NoError(t, err)
	relations := root.store.(datastore.ProductVariantRelationStore)
	head, err := relations.GetProductVariantRelationHead(t.Context(), datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID})
	require.NoError(t, err)
	candidate := *source
	candidate.ResourceVersion = "8"
	digest, err := datastore.ProductVariantMutationDigest(&candidate)
	require.NoError(t, err)
	mutation := datastore.ProductVariantMutationIntent{OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationAttach,
		Identity:                datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
		ExpectedResourceVersion: source.ResourceVersion, NextResourceVersion: candidate.ResourceVersion,
		ParentUID: parent.UID, ParentEpoch: head.Epoch + 1, CandidateDigest: digest}
	options, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	require.NoError(t, err)
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	require.NoError(t, err)
	combination, _, offeredErr := catalog.ResolveProductVariantOptionKeys(options, pairs)
	if offeredErr == nil && combination != nil {
		mutation.NewClaimKeys = []string{"combination:" + combination.Hash}
	}
	pending, err := relations.ReserveProductVariantRelationHead(t.Context(), head.Key, head.Epoch,
		datastore.ProductVariantRelationIntent{Mutation: mutation, ParentResourceVersion: parent.ResourceVersion, BlockingDelta: 1})
	require.NoError(t, err)
	mutations := root.store.(datastore.ProductVariantMutationStore)
	reserved, err := mutations.BeginProductVariantMutation(t.Context(), mutation)
	require.NoError(t, err)
	require.NoError(t, mutations.CommitProductVariantMutation(t.Context(), &candidate, source.ResourceVersion, reserved.WriteFence))
	_, err = relations.FinishProductVariantRelationHead(t.Context(), head.Key, pending.Epoch, pending.OperationID, true)
	require.NoError(t, err)
	source, err = root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	input["resourceVersion"] = source.ResourceVersion
	input["observedGeneration"], input["lastAppliedRevision"] = source.Generation, source.Revision
	input["resolved"] = map[string]any{"product": map[string]any{"name": parent.Name,
		"uid": mustEncodeNodeID(nodeKindProduct, parent.UID), "resourceVersion": parent.ResourceVersion}}
	input["conditions"] = []map[string]any{
		{"type": "ProductResolved", "status": "TRUE", "observedGeneration": source.Generation},
		{"type": "OptionsAccepted", "status": "TRUE", "observedGeneration": source.Generation},
		{"type": "Ready", "status": "TRUE", "observedGeneration": source.Generation},
	}
	for _, condition := range input["conditions"].([]map[string]any) {
		condition["lastTransitionTime"] = "2026-11-25T00:00:00.000Z"
	}
	return root, source, parent, input, validator
}

func TestVariantParentStatusPublishesQualifiedResolutionThroughLiveSchema(t *testing.T) {
	root, source, parent, input, validator := variantParentStatusFixture(t)
	recorder := testutil.NewAllowAllAuthZ()
	root.registry = auth.NewProviderRegistry(nil, recorder, nil)
	data, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
	require.Empty(t, rejected)
	require.Equal(t, 1, validator.calls)
	response, ok := data["result"]["productVariant"].(map[string]any)
	require.True(t, ok)
	require.NotNil(t, response["status"])
	liveStatus := response["status"].(map[string]any)
	liveResolved := liveStatus["resolved"].(map[string]any)
	liveParent := liveResolved["product"].(map[string]any)
	require.Equal(t, mustEncodeNodeID(nodeKindProduct, parent.UID), liveParent["uid"])
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Contains(t, string(current.Status), `"parentEvidence"`)
	require.Contains(t, string(current.Status), `"type":"Ready","status":"True"`)
	require.Equal(t, source.Spec, current.Spec)
	require.Equal(t, source.OwnerReferences, current.OwnerReferences)
	require.Equal(t, source.Generation, current.Generation)
	require.Equal(t, source.RepositoryID, current.RepositoryID)
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(current.Status, &status))
	require.Equal(t, source.Revision, status.LastAppliedRevision)
	require.NotEqual(t, parent.Revision, status.LastAppliedRevision)
	require.Equal(t, source.Generation, status.ObservedGeneration)
	require.Contains(t, string(current.Status), `"count":9007199254740993`)
	require.Contains(t, string(current.Status), `"foreign":{"keep":true}`)
	require.Contains(t, string(current.Status), `"type":"ShippingPrepared"`)
	require.Contains(t, string(current.Status), `"type":"AdmissionAccepted"`)
	require.True(t, variantPricingProofCurrent(current))
	foundParentRead := false
	for _, call := range recorder.Calls {
		if call.Action == auth.ActionProductRead {
			foundParentRead = true
			require.Equal(t, parent.Name, call.Resource.Name)
			require.Equal(t, parent.Namespace, call.Resource.Attrs["namespace"])
		}
	}
	require.True(t, foundParentRead)
	input["resourceVersion"] = current.ResourceVersion
	_, rejected = managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
	require.Empty(t, rejected)
	repeated, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, current.Status, repeated.Status)
	require.Equal(t, current.ResourceVersion, repeated.ResourceVersion)
	require.Equal(t, 1, validator.calls, "unchanged qualified status recompiled current pricing proof")
	omitted := map[string]any{"id": input["id"], "namespace": source.Namespace, "name": source.Name, "resourceVersion": current.ResourceVersion}
	_, rejected = managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, omitted)
	require.Empty(t, rejected)
	repeated, err = root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, current, repeated, "an omitted lifecycle proposal must not clear current qualified state")
	omitted["resolved"] = nil
	_, rejected = managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, omitted)
	require.Empty(t, rejected)
	repeated, err = root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, current, repeated, "a null outer object must leave resolution unchanged")
	input["resolved"] = map[string]any{"product": nil}
	for _, condition := range input["conditions"].([]map[string]any) {
		condition["status"] = "FALSE"
	}
	_, rejected = managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
	require.Empty(t, rejected)
	cleared, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	var clearedStatus catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(cleared.Status, &clearedStatus))
	require.Nil(t, clearedStatus.Resolved.Product)
	require.Nil(t, clearedStatus.ParentEvidence)
	require.Equal(t, current.OwnerReferences, cleared.OwnerReferences, "clearing resolution must not release blocking ownership")
	require.Equal(t, current.Spec, cleared.Spec)
	require.Equal(t, current.Generation, cleared.Generation)
	require.Contains(t, string(cleared.Status), `"count":9007199254740993`)
	require.Equal(t, 1, validator.calls)
}

func TestVariantParentStatusKeyedOptionsAndRelationFence(t *testing.T) {
	for _, mode := range []string{"complete", "incomplete", "incomplete diagnostic", "stale generation", "pending relation", "raw UID", "wrong kind"} {
		t.Run(mode, func(t *testing.T) {
			pairs := `[{"optionKey":"color","valueKey":"blue"}]`
			if mode == "incomplete" || mode == "incomplete diagnostic" {
				pairs = `[]`
			}
			root, source, parent, input, validator := variantParentStatusFixture(t, pairs)
			switch mode {
			case "incomplete diagnostic":
				for _, condition := range input["conditions"].([]map[string]any)[1:] {
					condition["status"] = "FALSE"
				}
			case "stale generation":
				input["conditions"].([]map[string]any)[2]["observedGeneration"] = source.Generation - 1
			case "raw UID":
				input["resolved"].(map[string]any)["product"].(map[string]any)["uid"] = parent.UID
			case "wrong kind":
				input["resolved"].(map[string]any)["product"].(map[string]any)["uid"] = input["id"]
			case "pending relation":
				validator.before = func() {
					namespace, err := root.store.GetNamespaceByName(t.Context(), source.Namespace)
					require.NoError(t, err)
					relations := root.store.(datastore.ProductVariantRelationStore)
					key := datastore.ProductVariantRelationKey{NamespaceUID: namespace.UID, ProductUID: parent.UID}
					head, err := relations.GetProductVariantRelationHead(t.Context(), key)
					require.NoError(t, err)
					digest, err := datastore.ProductVariantMutationDigest(source)
					require.NoError(t, err)
					_, err = relations.ReserveProductVariantRelationHead(t.Context(), key, head.Epoch,
						datastore.ProductVariantRelationIntent{ParentResourceVersion: parent.ResourceVersion, Mutation: datastore.ProductVariantMutationIntent{
							OperationID: uuid.NewString(), Kind: datastore.ProductVariantMutationUpdate,
							Identity:                datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID},
							ExpectedResourceVersion: source.ResourceVersion, NextResourceVersion: "9", CandidateDigest: digest,
							ParentUID: parent.UID, ParentEpoch: head.Epoch + 1,
						}})
					require.NoError(t, err)
				}
			}
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
			current, err := root.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			if mode == "complete" || mode == "incomplete diagnostic" {
				require.Empty(t, rejected)
				var status catalog.ProductVariantStatus
				require.NoError(t, json.Unmarshal(current.Status, &status))
				if mode == "complete" {
					require.NotEmpty(t, status.Resolved.SelectedOptionsHash)
				} else {
					require.Empty(t, status.Resolved.SelectedOptionsHash)
				}
				require.NotEmpty(t, status.ParentEvidence.OptionsDigest)
				require.NotEmpty(t, status.ParentEvidence.RelationFenceToken)
				require.Equal(t, parent.UID, status.ParentEvidence.ParentUID)
				require.Equal(t, parent.ResourceVersion, status.ParentEvidence.ParentResourceVersion)
				require.Equal(t, source.OwnerReferences, current.OwnerReferences)
				return
			}
			require.Len(t, rejected, 1)
			require.Equal(t, source, current, "unqualified positive proposal changed source, pricing or ownership")
		})
	}
}

func TestVariantParentStatusRejectsParentChangeDuringCompilation(t *testing.T) {
	root, source, parent, input, validator := variantParentStatusFixture(t)
	validator.before = func() {
		changed := *parent
		changed.Spec = json.RawMessage(`{"options":[],"title":"Changed parent"}`)
		datastore.AdvanceProductSystemVersion(&changed)
		require.NoError(t, root.store.UpdateProduct(t.Context(), &changed, parent.ResourceVersion))
	}
	_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
	require.NotEmpty(t, rejected)
	require.Equal(t, 1, validator.calls)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current, "stale parent proof published status after compilation")
}

func TestVariantParentStatusDeniedParentReadPreservesSourceBeforeCompilation(t *testing.T) {
	root, source, _, input, validator := variantParentStatusFixture(t)
	root.registry = auth.NewProviderRegistry(nil, denyParentStatusRead{testutil.NewAllowAllAuthZ()}, nil)
	_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
	require.NotEmpty(t, rejected)
	require.Zero(t, validator.calls)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current)
}

func TestVariantParentStatusRejectsSubstitutedParentAndStaleSource(t *testing.T) {
	for _, field := range []string{"uid", "name", "resourceVersion", "sourceVersion"} {
		t.Run(field, func(t *testing.T) {
			root, source, _, input, _ := variantParentStatusFixture(t)
			parent := input["resolved"].(map[string]any)["product"].(map[string]any)
			switch field {
			case "uid":
				parent[field] = mustEncodeNodeID(nodeKindProduct, uuid.NewString())
			case "name":
				parent[field] = "another-product"
			case "resourceVersion":
				parent[field] = "stale-parent-version"
			case "sourceVersion":
				input["resourceVersion"] = "stale-source-version"
			}
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
			require.NotEmpty(t, rejected)
			current, err := root.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, source, current, "substituted observation changed source or ownership")
		})
	}
}

// An unbound variant is bound by its first qualified observation; a parent that
// cannot be qualified (here, one outside the variant's namespace incarnation)
// must leave the source and its ownership untouched.
func TestVariantParentStatusRejectsUnqualifiableParentForUnboundSource(t *testing.T) {
	root, source, input, validator := variantPricingStatusFixture(t, projectedPricingFixture)
	parent := &datastore.Product{UID: uuid.NewString(), Namespace: source.Namespace, Name: source.ProductRefName,
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product", RepositoryID: source.RepositoryID,
		ResourceVersion: "12", Generation: 2, Spec: json.RawMessage(`{"options":[]}`)}
	require.NoError(t, root.store.CreateProduct(t.Context(), parent))
	input["resolved"] = map[string]any{"product": map[string]any{"name": parent.Name,
		"uid": mustEncodeNodeID(nodeKindProduct, parent.UID), "resourceVersion": parent.ResourceVersion}}
	_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantParentStatusMutation, input)
	require.NotEmpty(t, rejected)
	_ = validator
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source, current)
}
