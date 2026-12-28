// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const variantPricingStatusMutation = `mutation($input: UpdateProductVariantStatusInput!) {
	result: updateProductVariantStatus(input: $input) {
		productVariant {id metadata {name resourceVersion} status {conditions {type status reason message}}}
	}
}`

type statusPricingValidator struct {
	delegate validate.PricingStaticValidator
	calls    int
	before   func()
	err      error
}

type variantStatusResultStore struct {
	datastore.Datastore
	datastore.ProductVariantLifecycleStore
	change func(*datastore.ProductVariant) *datastore.ProductVariant
}

func (s *variantStatusResultStore) UpdateProductVariantStatus(ctx context.Context, namespace, name, uid string, patch datastore.ProductVariantStatusPatch) (*datastore.ProductVariant, error) {
	record, err := s.ProductVariantLifecycleStore.UpdateProductVariantStatus(ctx, namespace, name, uid, patch)
	if err != nil || record == nil || s.change == nil {
		return record, err
	}
	copy := *record
	return s.change(&copy), nil
}

func TestVariantPricingStatusRefusesIncoherentWriteResults(t *testing.T) {
	for _, mode := range []string{"nil", "namespace", "name", "uid", "missing-version", "future-version", "false-noop", "generation", "spec", "body", "revision", "repository", "owners"} {
		t.Run(mode, func(t *testing.T) {
			root, source, input, validator := variantPricingStatusFixture(t, projectedPricingFixture)
			store := &variantStatusResultStore{
				Datastore: root.store, ProductVariantLifecycleStore: root.store.(datastore.ProductVariantLifecycleStore),
				change: func(record *datastore.ProductVariant) *datastore.ProductVariant {
					switch mode {
					case "nil":
						return nil
					case "namespace":
						record.Namespace = "other"
					case "name":
						record.Name = "other"
					case "uid":
						record.UID = uuid.NewString()
					case "missing-version":
						record.ResourceVersion = ""
					case "future-version":
						record.ResourceVersion = "999"
					case "false-noop":
						record.ResourceVersion = source.ResourceVersion
					case "generation":
						record.Generation++
					case "spec":
						record.Spec = json.RawMessage(`{"productRef":{"name":"other"}}`)
					case "body":
						record.Body = "other"
					case "revision":
						record.Revision = "main@sha1:foreign"
					case "repository":
						record.RepositoryID = uuid.NewString()
					case "owners":
						record.OwnerReferences = json.RawMessage(`[{"kind":"Product","name":"foreign","uid":"foreign"}]`)
					}
					return record
				},
			}
			root.store = store
			principal := &auth.Principal{Subject: "controller"}
			_, rejected := managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
			require.Len(t, rejected, 1)
			require.Equal(t, "PRODUCT_VARIANT_STATUS_UNAVAILABLE", rejected[0].Extensions["code"])
			require.Equal(t, true, rejected[0].Extensions["retryable"])
			current, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, "8", current.ResourceVersion)
			require.Equal(t, source.Spec, current.Spec)
			require.Equal(t, source.Body, current.Body)
			require.Equal(t, source.Generation, current.Generation)
			require.Equal(t, source.Revision, current.Revision)
			require.Equal(t, source.RepositoryID, current.RepositoryID)
			require.Equal(t, source.OwnerReferences, current.OwnerReferences)
			require.True(t, variantPricingProofCurrent(current))
			require.Equal(t, 1, validator.calls)
			store.change = nil
			input["resourceVersion"] = current.ResourceVersion
			_, rejected = managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
			require.Empty(t, rejected)
			retried, err := store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, current, retried)
			require.Equal(t, 1, validator.calls, "accepted pricing proof is reused after response recovery")
		})
	}
}

func (v *statusPricingValidator) Validate(ctx context.Context, specs []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
	v.calls++
	if v.before != nil {
		v.before()
	}
	if v.err != nil {
		return validate.PricingValidationResult{}, v.err
	}
	return v.delegate.Validate(ctx, specs)
}

func variantPricingStatusFixture(t *testing.T, pricing string, customize ...func(*datastore.ProductVariant)) (*Resolver, *datastore.ProductVariant, map[string]any, *statusPricingValidator) {
	t.Helper()
	store, root := newGlobalIDTestResolver(t)
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: uuid.NewString(), Name: "shop"}))
	repository := &datastore.Repository{UID: uuid.NewString(), Namespace: "shop", Name: "catalog"}
	require.NoError(t, store.CreateRepository(t.Context(), repository))
	variant := &datastore.ProductVariant{
		UID: uuid.NewString(), Namespace: "shop", Name: "blue", ProductRefName: "not-created-yet",
		RepositoryID: repository.UID, ResourceVersion: "7", Generation: 3,
		Spec:   json.RawMessage(`{"productRef":{"name":"not-created-yet"},"pricing":` + pricing + `}`),
		Status: json.RawMessage(`{"lastAppliedRevision":"main@sha1:accepted","conditions":[{"type":"AdmissionAccepted","status":"True"}],"resolved":{"foreign":{"count":9007199254740993}}}`),
	}
	for _, change := range customize {
		change(variant)
	}
	require.NoError(t, store.CreateProductVariant(t.Context(), testutil.ProductVariantSource(variant)))
	real, err := validate.NewPricingValidator()
	require.NoError(t, err)
	validator := &statusPricingValidator{delegate: real}
	root.pricingValidator = validator
	input := map[string]any{"namespace": variant.Namespace, "name": variant.Name, "id": mustEncodeNodeID(nodeKindProductVariant, variant.UID), "resourceVersion": variant.ResourceVersion}
	return root, variant, input, validator
}

func TestVariantPricingStatusRevalidationAndCurrentProofNoop(t *testing.T) {
	root, source, input, validator := variantPricingStatusFixture(t, projectedPricingFixture)
	principal := &auth.Principal{Subject: "controller"}
	_, rejected := managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
	require.Empty(t, rejected)
	require.Equal(t, 1, validator.calls)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.True(t, variantPricingProofCurrent(current))
	require.Equal(t, source.Spec, current.Spec)
	require.Equal(t, source.Generation, current.Generation)
	require.Equal(t, "8", current.ResourceVersion)
	require.Contains(t, string(current.Status), `"count":9007199254740993`)
	require.Contains(t, string(current.Status), `"lastAppliedRevision":"main@sha1:accepted"`)
	require.Contains(t, string(current.Status), `"compiledExpressions":1`)
	input["resourceVersion"] = current.ResourceVersion
	validator.err = errors.New("a current valid proof must not compile again")
	_, rejected = managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
	require.Empty(t, rejected)
	require.Equal(t, 1, validator.calls)
	repeated, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, current.Status, repeated.Status)
	require.Equal(t, current.ResourceVersion, repeated.ResourceVersion)
}

func TestVariantPricingStatusInvalidStoredMoneyRemainsDiagnosable(t *testing.T) {
	root, source, input, validator := variantPricingStatusFixture(t, strings.Replace(projectedPricingFixture, "9007199254740993.00000001", "not-money", 1))
	data, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantPricingStatusMutation, input)
	require.Empty(t, rejected)
	require.NotNil(t, data["result"]["productVariant"])
	require.Zero(t, validator.calls)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, source.Spec, current.Spec)
	require.Contains(t, string(current.Status), `"reason":"InvalidStaticPricing"`)
	require.Contains(t, string(current.Status), `"status":"False"`)
	require.NotContains(t, string(current.Status), `"pricingEvidence"`)
	require.Contains(t, string(current.Status), `"count":9007199254740993`)
}

func TestVariantPricingStatusStaticRejectionIsANoopOnRetry(t *testing.T) {
	pricing := strings.Replace(projectedPricingFixture, `region.code == \"US\"`, `region.code + \"US\"`, 1)
	root, source, input, validator := variantPricingStatusFixture(t, pricing)
	principal := &auth.Principal{Subject: "controller"}
	_, rejected := managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
	require.Empty(t, rejected)
	require.Equal(t, 1, validator.calls)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Contains(t, string(current.Status), `"reason":"InvalidStaticPricing"`)
	require.NotContains(t, string(current.Status), `"pricingEvidence"`)
	input["resourceVersion"] = current.ResourceVersion
	_, rejected = managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
	require.Empty(t, rejected)
	require.Equal(t, 2, validator.calls, "failed checks are not cached")
	repeated, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.Equal(t, current.ResourceVersion, repeated.ResourceVersion)
	require.Equal(t, current.Status, repeated.Status)
}

func TestVariantPricingStatusOperationalFailureAndStaleResultsDoNotPublish(t *testing.T) {
	for _, failure := range []string{"compiler", "backpressure", "cancelled", "deadline", "CAS", "identity", "raw ID", "foreign condition", "denied", "unavailable authorization", "missing capability"} {
		t.Run(failure, func(t *testing.T) {
			root, source, input, validator := variantPricingStatusFixture(t, projectedPricingFixture)
			code := "PRICING_VALIDATION_UNAVAILABLE"
			switch failure {
			case "compiler":
				validator.err = validate.ErrPricingValidatorUnavailable
			case "backpressure":
				validator.err, code = validate.ErrPricingBackpressure, "PRICING_VALIDATION_BACKPRESSURE"
			case "cancelled":
				validator.err, code = errors.Join(validate.ErrPricingValidatorUnavailable, context.Canceled), "CANCELLED"
			case "deadline":
				validator.err, code = errors.Join(validate.ErrPricingValidatorUnavailable, context.DeadlineExceeded), "DEADLINE_EXCEEDED"
			case "CAS":
				code = "CONFLICT"
				validator.before = func() {
					next := *source
					datastore.AdvanceProductVariantSystemVersion(&next)
					next.Body = "concurrent source update"
					require.NoError(t, root.store.UpdateProductVariant(t.Context(), &next, source.ResourceVersion))
				}
			case "identity":
				input["id"], code = mustEncodeNodeID(nodeKindProductVariant, uuid.NewString()), "CONFLICT"
			case "raw ID":
				input["id"], code = source.UID, "BAD_USER_INPUT"
			case "foreign condition":
				input["conditions"], code = []any{map[string]any{"type": "PricingAccepted", "status": "TRUE", "observedGeneration": 3, "lastTransitionTime": "2026-11-25T00:00:00.000Z"}}, "BAD_USER_INPUT"
			case "denied":
				root.registry = auth.NewProviderRegistry(nil, testutil.NewDenyAllAuthZ(t), nil)
				code = "FORBIDDEN"
			case "unavailable authorization":
				root.registry = auth.NewProviderRegistry(nil, nil, nil)
				code = "AUTHORIZATION_UNAVAILABLE"
			case "missing capability":
				root.store = struct{ datastore.Datastore }{root.store}
				code = "PRODUCT_VARIANT_STATUS_UNAVAILABLE"
			}
			_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantPricingStatusMutation, input)
			require.Len(t, rejected, 1)
			require.Equal(t, code, rejected[0].Extensions["code"], rejected[0].Message)
			current, err := root.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.Equal(t, source.Status, current.Status)
			if failure != "CAS" {
				require.Equal(t, source.ResourceVersion, current.ResourceVersion)
			}
			if failure == "identity" || failure == "raw ID" || failure == "foreign condition" || failure == "denied" || failure == "unavailable authorization" || failure == "missing capability" {
				require.Zero(t, validator.calls)
			}
		})
	}
}

func TestVariantPricingStatusRechecksStaleAndMalformedEvidence(t *testing.T) {
	for _, changed := range []string{"profile", "owner", "malformed evidence", "content"} {
		t.Run(changed, func(t *testing.T) {
			root, source, input, validator := variantPricingStatusFixture(t, projectedPricingFixture)
			principal := &auth.Principal{Subject: "controller"}
			_, rejected := managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
			require.Empty(t, rejected)
			current, err := root.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			var status map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(current.Status, &status))
			var evidence catalog.ProductVariantPricingEvidence
			require.NoError(t, json.Unmarshal(status["pricingEvidence"], &evidence))
			switch changed {
			case "profile":
				evidence.ProfileDigest = "previous-profile"
			case "owner":
				evidence.VariantUID = uuid.NewString()
			case "content":
				current.Spec = json.RawMessage(strings.Replace(string(current.Spec), "9007199254740993.00000001", "2.00", 1))
			}
			status["pricingEvidence"], err = json.Marshal(evidence)
			require.NoError(t, err)
			if changed == "malformed evidence" {
				status["pricingEvidence"] = json.RawMessage(`"not-an-evidence-record"`)
			}
			current.Status, err = json.Marshal(status)
			require.NoError(t, err)
			previous := current.ResourceVersion
			datastore.AdvanceProductVariantSystemVersion(current)
			require.NoError(t, root.store.UpdateProductVariant(t.Context(), current, previous))
			require.False(t, variantPricingProofCurrent(current))
			input["resourceVersion"] = current.ResourceVersion
			_, rejected = managedContractRequest(t, root, principal, variantPricingStatusMutation, input)
			require.Empty(t, rejected)
			require.Equal(t, 2, validator.calls)
			checked, err := root.store.GetProductVariant(t.Context(), source.UID)
			require.NoError(t, err)
			require.True(t, variantPricingProofCurrent(checked))
			require.Equal(t, current.Spec, checked.Spec)
		})
	}
}

func TestVariantPricingStatusNoExpressionsNeedsNoCompiler(t *testing.T) {
	root, source, input, _ := variantPricingStatusFixture(t, "null")
	root.pricingValidator = nil
	_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantPricingStatusMutation, input)
	require.Empty(t, rejected)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	require.True(t, variantPricingProofCurrent(current))
	require.Contains(t, string(current.Status), `"checkedExpressions":0`)
	require.NotContains(t, string(current.Status), `"priceSet"`)
}

func TestVariantStatusExplicitNullProductClearsOnlyLifecycleResolution(t *testing.T) {
	root, source, input, _ := variantPricingStatusFixture(t, projectedPricingFixture)
	source.Status = json.RawMessage(`{"conditions":[{"type":"AdmissionAccepted","status":"True"},{"type":"ProductResolved","status":"True"},{"type":"OptionsAccepted","status":"True"},{"type":"Ready","status":"True"}],"parentEvidence":{"parentUID":"old"},"resolved":{"product":{"name":"old","uid":"old"},"selectedOptionsHash":"old","foreign":{"count":9007199254740993}}}`)
	expected := source.ResourceVersion
	datastore.AdvanceProductVariantSystemVersion(source)
	require.NoError(t, root.store.UpdateProductVariant(t.Context(), source, expected))
	input["resourceVersion"] = source.ResourceVersion
	input["resolved"] = map[string]any{"product": nil}
	var conditions []any
	for _, kind := range []string{"ProductResolved", "OptionsAccepted", "Ready"} {
		conditions = append(conditions, map[string]any{
			"type": kind, "status": "FALSE", "observedGeneration": 3, "lastTransitionTime": "2026-11-25T00:00:00.000Z",
		})
	}
	input["conditions"] = conditions
	_, rejected := managedContractRequest(t, root, &auth.Principal{Subject: "controller"}, variantPricingStatusMutation, input)
	require.Empty(t, rejected)
	current, err := root.store.GetProductVariant(t.Context(), source.UID)
	require.NoError(t, err)
	var status map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(current.Status, &status))
	require.NotContains(t, status, "parentEvidence")
	var resolved map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(status["resolved"], &resolved))
	require.NotContains(t, resolved, "product")
	require.NotContains(t, resolved, "selectedOptionsHash")
	require.JSONEq(t, `{"count":9007199254740993}`, string(resolved["foreign"]))
	require.Contains(t, string(status["conditions"]), `"type":"AdmissionAccepted"`)
	require.Equal(t, source.Spec, current.Spec)
}

func TestVariantOwnersAfterStatusWriteAllowsOnlyTheQualifiedParentBinding(t *testing.T) {
	parent := &datastore.ProductVariantParentObservation{Name: "tee", UID: "product-uid"}
	other := `{"apiVersion":"v1","kind":"Other","name":"x","uid":"other-uid"}`
	product := `{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"tee","uid":"product-uid","blockOwnerDeletion":true}`
	for _, tc := range []struct {
		name          string
		before, after string
		parent        *datastore.ProductVariantParentObservation
		want          bool
	}{
		{"unchanged", `[` + other + `]`, `[` + other + `]`, nil, true},
		{"first binding", ``, `[` + product + `]`, parent, true},
		{"first binding keeps other owners", `[` + other + `]`, `[` + other + `,` + product + `]`, parent, true},
		{"addition without a parent observation", ``, `[` + product + `]`, nil, false},
		{"different product uid", ``, `[` + strings.Replace(product, "product-uid", "replaced-uid", 1) + `]`, parent, false},
		{"non-blocking owner", ``, `[` + strings.Replace(product, `"blockOwnerDeletion":true`, `"blockOwnerDeletion":false`, 1) + `]`, parent, false},
		{"wrong kind", ``, `[` + other + `]`, parent, false},
		{"rewrites an existing owner", `[` + other + `]`, `[` + strings.Replace(other, "other-uid", "changed", 1) + `,` + product + `]`, parent, false},
		{"two additions", ``, `[` + product + `,` + other + `]`, parent, false},
		{"removal", `[` + other + `]`, ``, parent, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, variantOwnersAfterStatusWrite(json.RawMessage(tc.before), json.RawMessage(tc.after), tc.parent))
		})
	}
}
