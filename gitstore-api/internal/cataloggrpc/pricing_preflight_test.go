// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func pricingPreflightManifest(expression string) []byte {
	return []byte(fmt.Sprintf(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: priced
  namespace: gitstore
spec:
  title: Priced variant
  sku: priced
  productRef:
    name: absent-parent
  pricing:
    priceSet:
      name: retail
      prices:
        - name: base
          amount: "9007199254740993.00000001"
          currencyCode: USD
          strategy:
            type: fixedUnitPrice
          eligibility:
            operator: All
            constraints:
              - expression: %q
---
`, expression))
}

func TestPricingPreflightGitAndAdminShareTypedValidation(t *testing.T) {
	server := newCatalogServer(t, nil, nil)
	for _, expression := range []string{`region.code == "US"`, "true", "customer.vip", "region.code", "true =="} {
		t.Run(expression, func(t *testing.T) {
			content := pricingPreflightManifest(expression)
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID,
				Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variants/priced.md", Content: content}}}},
			})
			require.NoError(t, err)
			diagnostics, err := server.ValidateManifest(t.Context(), admission.ManifestValidationRequest{
				RepositoryID: testRepoID, Path: "variants/priced.md", NewContent: content,
			})
			require.NoError(t, err)
			if expression == "true" || strings.HasPrefix(expression, "region.code ==") {
				require.True(t, response.Accepted, "%v", response.Errors)
				require.Empty(t, diagnostics)
			} else {
				require.False(t, response.Accepted)
				require.Len(t, response.Errors, 1)
				require.Equal(t, "variants/priced.md", response.Errors[0].FilePath)
				require.Contains(t, response.Errors[0].Field, "spec.pricing.priceSet.prices[0].eligibility.constraints[0].expression")
				require.Len(t, diagnostics, 1)
				require.Equal(t, response.Errors[0].Field, diagnostics[0].Field)
			}
		})
	}
}

func TestPricingPreflightRejectsLossyBindingBeforeCompile(t *testing.T) {
	calls := 0
	server := newCatalogServer(t, nil, nil, func(deps *cataloggrpc.ServerDeps) {
		deps.PricingValidator = pricingPreflightFunc(func(context.Context, []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
			calls++
			return validate.PricingValidationResult{}, nil
		})
	})
	for _, test := range []struct{ name, before, after, field string }{
		{"numeric amount", `amount: "9007199254740993.00000001"`, "amount: 9007199254740993.00000001", "spec.pricing.priceSet.prices[0].amount"},
		{"boolean expression", `expression: "true"`, "expression: true", "spec.pricing.priceSet.prices[0].eligibility.constraints[0].expression"},
		{"fractional quantity", `amount: "9007199254740993.00000001"`, "quantity: {min: 1.5}\n          amount: \"9007199254740993.00000001\"", "spec.pricing.priceSet.prices[0].quantity.min"},
		{"misspelled set field", "priceSet:", "PriceSet:", "spec.pricing.PriceSet"},
		{"misspelled constraints field", "constraints:", "Constraints:", "spec.pricing.priceSet.prices[0].eligibility.Constraints"},
	} {
		t.Run(test.name, func(t *testing.T) {
			content := []byte(strings.Replace(string(pricingPreflightManifest("true")), test.before, test.after, 1))
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID,
				Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variants/priced.md", Content: content}}}},
			})
			require.NoError(t, err)
			require.False(t, response.Accepted)
			require.Len(t, response.Errors, 1)
			require.Equal(t, test.field, response.Errors[0].Field)
			diagnostics, err := server.ValidateManifest(t.Context(), admission.ManifestValidationRequest{
				RepositoryID: testRepoID, Path: "variants/priced.md", NewContent: content,
			})
			require.NoError(t, err)
			require.Len(t, diagnostics, 1)
			require.Equal(t, test.field, diagnostics[0].Field)
			require.Zero(t, calls, "invalid source fields must be rejected before compiler work")
		})
	}
}

type pricingPreflightFunc func(context.Context, []catalog.ProductVariantSpec) (validate.PricingValidationResult, error)

func (f pricingPreflightFunc) Validate(ctx context.Context, specs []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
	return f(ctx, specs)
}

func TestPricingPreflightOperationalFailuresAreNotAuthorRejections(t *testing.T) {
	for _, test := range []struct {
		err  error
		code codes.Code
	}{
		{validate.ErrPricingValidatorUnavailable, codes.Unavailable},
		{validate.ErrPricingBackpressure, codes.ResourceExhausted},
		{context.DeadlineExceeded, codes.DeadlineExceeded},
		{context.Canceled, codes.Canceled},
	} {
		t.Run(test.err.Error(), func(t *testing.T) {
			server := newCatalogServer(t, nil, nil, func(deps *cataloggrpc.ServerDeps) {
				deps.PricingValidator = pricingPreflightFunc(func(context.Context, []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
					return validate.PricingValidationResult{}, test.err
				})
			})
			content := pricingPreflightManifest("true")
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variant.md", Content: content}}}},
			})
			require.Equal(t, test.code, status.Code(err))
			require.Nil(t, response)
			diagnostics, err := server.ValidateManifest(t.Context(), admission.ManifestValidationRequest{RepositoryID: testRepoID, Path: "variant.md", NewContent: content})
			require.Equal(t, test.code, status.Code(err))
			require.Empty(t, diagnostics)
		})
	}
}

func TestPricingPreflightBoundsChangedVariantsNotRetainedTreeSize(t *testing.T) {
	store := &variantParentLookupOnce{Datastore: newTestDatastore(t), firstErr: datastore.ErrNotFound}
	server := newCatalogServer(t, store, nil)
	var blobs []*catalogv1.ResourceBlob
	for i := range 65 {
		blobs = append(blobs, &catalogv1.ResourceBlob{Path: fmt.Sprintf("variant-%d.md", i), Content: makeProductVariant(fmt.Sprintf("variant-%d", i), fmt.Sprintf("sku-%d", i))})
	}
	for _, count := range []int{64, 65} {
		before := store.calls.Load()
		response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
			RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: blobs[:count]}},
		})
		require.NoError(t, err)
		require.Equal(t, count == 64, response.Accepted)
		require.LessOrEqual(t, store.calls.Load()-before, uint32(64), "the candidate limit must bound parent I/O, not only compiler work")
	}
	blobs = append(blobs, &catalogv1.ResourceBlob{Path: "legacy.md", Content: pricingPreflightManifest("customer.vip")})
	response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{OldBlobs: blobs, ProposedBlobs: blobs}},
	})
	require.NoError(t, err)
	require.True(t, response.Accepted, "unchanged retained content is revalidated by recovery, not counted as authored changes: %v", response.Errors)
}

func TestPricingPreflightNoWorkDoesNotNeedCompilerAndDenialDoesNotCompile(t *testing.T) {
	var unavailable *validate.PricingValidator
	server := newCatalogServer(t, nil, nil, func(deps *cataloggrpc.ServerDeps) { deps.PricingValidator = unavailable })
	response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variant.md", Content: makeProductVariant("unpriced", "sku-unpriced")}}}},
	})
	require.NoError(t, err)
	require.True(t, response.Accepted)
	calls := 0
	denied := newCatalogServer(t, nil, nil, func(deps *cataloggrpc.ServerDeps) {
		deps.Registry = auth.NewProviderRegistry(nil, testutil.NewDenyAllAuthZ(t), nil)
		deps.PricingValidator = pricingPreflightFunc(func(context.Context, []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
			calls++
			return validate.PricingValidationResult{}, nil
		})
	})
	response, err = denied.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variant.md", Content: pricingPreflightManifest("true")}}}},
	})
	require.True(t, err != nil || !response.GetAccepted())
	require.Zero(t, calls)
}

func TestPricingPreflightEnforcesAggregatePricesAndAttributesTheMember(t *testing.T) {
	server := newCatalogServer(t, nil, nil)
	var pricing strings.Builder
	pricing.WriteString("  pricing:\n    priceSet:\n      name: retail\n      prices:\n")
	for i := range 64 {
		fmt.Fprintf(&pricing, "        - name: base-%d\n          currencyCode: USD\n          amount: \"1\"\n          strategy:\n            type: fixedUnitPrice\n", i)
	}

	var blobs []*catalogv1.ResourceBlob
	for i := range 17 {
		name := fmt.Sprintf("variant-%d", i)
		content := strings.Replace(string(makeProductVariant(name, "sku-"+name)), "\n---\n", "\n"+pricing.String()+"---\n", 1)
		blobs = append(blobs, &catalogv1.ResourceBlob{Path: name + ".md", Content: []byte(content)})
	}
	for _, count := range []int{16, 17} {
		response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
			RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: blobs[:count]}},
		})
		require.NoError(t, err)
		if count == 16 {
			require.True(t, response.Accepted, "%v", response.Errors)
		} else {
			require.False(t, response.Accepted)
			require.Len(t, response.Errors, 1)
			require.Equal(t, "variant-16.md", response.Errors[0].FilePath)
			require.Equal(t, "spec.pricing.priceSet.prices", response.Errors[0].Field)
		}
	}
}

func TestPricingCommittedAdmissionCompilerFailureRetainsRetryWork(t *testing.T) {
	store := newTestDatastore(t)
	current := strings.Repeat("a", 40)
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		current: {"variants/priced.md": pricingPreflightManifest("true")},
	})
	bounded, err := validate.NewPricingValidator()
	require.NoError(t, err)
	unavailable := true
	server := newCatalogServer(t, store, git, func(deps *cataloggrpc.ServerDeps) {
		deps.PricingValidator = pricingPreflightFunc(func(ctx context.Context, specs []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
			if unavailable {
				return validate.PricingValidationResult{}, validate.ErrPricingValidatorUnavailable
			}
			return bounded.Validate(ctx, specs)
		})
	})
	request := &catalogv1.AdmitResourcesRequest{RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"variants/priced.md"}}
	_, err = server.AdmitResources(t.Context(), request)
	require.Error(t, err)
	_, err = store.GetProductVariantByName(t.Context(), "gitstore", "priced")
	require.ErrorIs(t, err, datastore.ErrNotFound, "operational failure must not persist a misleading successful condition")
	unavailable = false
	_, err = server.AdmitResources(t.Context(), request)
	require.NoError(t, err)
	stored, err := store.GetProductVariantByName(t.Context(), "gitstore", "priced")
	require.NoError(t, err)
	var status catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(stored.Status, &status))
	found := false
	for _, condition := range status.Conditions {
		if condition.Type == catalog.ConditionPricingAccepted {
			found = true
			require.Equal(t, catalog.ConditionTrue, condition.Status)
		}
	}
	require.True(t, found)
	require.NotNil(t, status.PricingEvidence)
	require.Equal(t, int32(1), status.Resolved.PriceSet.CompiledExpressions)
	require.Equal(t, status.PricingEvidence.PricingDigest, status.Resolved.PriceSet.Hash)
	var spec catalog.ProductVariantSpec
	require.NoError(t, json.Unmarshal(stored.Spec, &spec))
	require.True(t, validate.PricingEvidenceMatches(status.PricingEvidence, stored.UID, spec.Pricing))
}

type pricingPublicationStore struct {
	datastore.Datastore
	createErr error
	updateErr error
}

func (s *pricingPublicationStore) CreateProductVariant(ctx context.Context, variant *datastore.ProductVariant) error {
	if s.createErr != nil {
		return s.createErr
	}
	return s.Datastore.CreateProductVariant(ctx, variant)
}

func (s *pricingPublicationStore) UpdateProductVariant(ctx context.Context, variant *datastore.ProductVariant, expected string) error {
	if s.updateErr != nil {
		return s.updateErr
	}
	return s.Datastore.UpdateProductVariant(ctx, variant, expected)
}

func TestPricingCommittedPublicationFailureReplayAndSourceChange(t *testing.T) {
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	current := first
	files := map[string]map[string][]byte{
		first:  {"variants/priced.md": pricingPreflightManifest("true")},
		second: {"variants/priced.md": pricingPreflightManifest("false")},
	}
	store := &pricingPublicationStore{Datastore: newTestDatastore(t), createErr: errors.New("write unavailable")}
	bounded, err := validate.NewPricingValidator()
	require.NoError(t, err)
	calls := 0
	server := newCatalogServer(t, store, newTreeGitReader(&current, files), func(deps *cataloggrpc.ServerDeps) {
		deps.PricingValidator = pricingPreflightFunc(func(ctx context.Context, specs []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
			calls++
			return bounded.Validate(ctx, specs)
		})
	})
	request := &catalogv1.AdmitResourcesRequest{RepositoryId: testRepoID, NewCommitSha: first, ChangedPaths: []string{"variants/priced.md"}}
	_, err = server.AdmitResources(t.Context(), request)
	require.Error(t, err, "a completed check is not an acknowledged datastore write")
	_, err = store.GetProductVariantByName(t.Context(), "gitstore", "priced")
	require.ErrorIs(t, err, datastore.ErrNotFound)
	store.createErr = nil
	_, err = server.AdmitResources(t.Context(), request)
	require.NoError(t, err)
	before, err := store.GetProductVariantByName(t.Context(), "gitstore", "priced")
	require.NoError(t, err)
	var oldStatus catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(before.Status, &oldStatus))
	require.NotNil(t, oldStatus.PricingEvidence)

	current = second
	request.OldCommitSha, request.NewCommitSha = first, second
	store.updateErr = datastore.ErrConflict
	_, err = server.AdmitResources(t.Context(), request)
	require.Error(t, err)
	unchanged, err := store.GetProductVariantByName(t.Context(), "gitstore", "priced")
	require.NoError(t, err)
	require.Equal(t, before.Status, unchanged.Status)
	require.Equal(t, before.Spec, unchanged.Spec)
	store.updateErr = nil
	_, err = server.AdmitResources(t.Context(), request)
	require.NoError(t, err)
	after, err := store.GetProductVariantByName(t.Context(), "gitstore", "priced")
	require.NoError(t, err)
	require.Equal(t, before.UID, after.UID)
	require.Equal(t, before.Generation+1, after.Generation)
	var spec catalog.ProductVariantSpec
	var currentStatus catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(after.Spec, &spec))
	require.NoError(t, json.Unmarshal(after.Status, &currentStatus))
	require.True(t, validate.PricingEvidenceMatches(currentStatus.PricingEvidence, after.UID, spec.Pricing))
	require.False(t, validate.PricingEvidenceMatches(oldStatus.PricingEvidence, after.UID, spec.Pricing))
	require.Equal(t, int32(1), currentStatus.Resolved.PriceSet.CompiledExpressions)

	_, err = server.AdmitResources(t.Context(), request)
	require.NoError(t, err)
	replayed, err := store.GetProductVariantByName(t.Context(), "gitstore", "priced")
	require.NoError(t, err)
	require.Equal(t, after.ResourceVersion, replayed.ResourceVersion)
	require.Equal(t, after.Status, replayed.Status)
	require.Equal(t, 5, calls, "one bounded check per attempt, no publication recompile or cross-request result cache")
}

func TestPricingCommittedNoWorkPublishesZeroCountWithoutCompiler(t *testing.T) {
	store := newTestDatastore(t)
	current := strings.Repeat("a", 40)
	var unavailable *validate.PricingValidator
	server := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{
		current: {"variants/unpriced.md": makeProductVariant("unpriced", "sku-unpriced")},
	}), func(deps *cataloggrpc.ServerDeps) { deps.PricingValidator = unavailable })
	_, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"variants/unpriced.md"},
	})
	require.NoError(t, err)
	stored, err := store.GetProductVariantByName(t.Context(), "gitstore", "unpriced")
	require.NoError(t, err)
	var currentStatus catalog.ProductVariantStatus
	require.NoError(t, json.Unmarshal(stored.Status, &currentStatus))
	require.True(t, validate.PricingEvidenceMatches(currentStatus.PricingEvidence, stored.UID, nil))
	require.Zero(t, currentStatus.PricingEvidence.CheckedExpressions)
	require.Nil(t, currentStatus.Resolved.PriceSet)
}

func TestPricingCommittedCandidateChecksOnceBeforeAnyPublication(t *testing.T) {
	store := newTestDatastore(t)
	current := strings.Repeat("a", 40)
	files := map[string][]byte{}
	var paths []string
	for i, expression := range []string{"true", "false"} {
		name := fmt.Sprintf("priced-%d", i)
		path := "variants/" + name + ".md"
		files[path] = []byte(strings.ReplaceAll(string(pricingPreflightManifest(expression)), "priced", name))
		paths = append(paths, path)
	}
	files["variants/unpriced.md"] = makeProductVariant("unpriced", "sku-unpriced")
	paths = append(paths, "variants/unpriced.md")
	bounded, err := validate.NewPricingValidator()
	require.NoError(t, err)
	calls := 0
	unavailable := true
	server := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{current: files}), func(deps *cataloggrpc.ServerDeps) {
		deps.PricingValidator = pricingPreflightFunc(func(ctx context.Context, specs []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
			calls++
			require.Len(t, specs, 3, "the committed candidate must share one validation budget")
			if unavailable {
				return validate.PricingValidationResult{}, validate.ErrPricingValidatorUnavailable
			}
			return bounded.Validate(ctx, specs)
		})
	})
	request := &catalogv1.AdmitResourcesRequest{RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: paths}
	_, err = server.AdmitResources(t.Context(), request)
	require.Error(t, err)
	for _, name := range []string{"priced-0", "priced-1", "unpriced"} {
		_, err := store.GetProductVariantByName(t.Context(), "gitstore", name)
		require.ErrorIs(t, err, datastore.ErrNotFound)
	}
	unavailable = false
	_, err = server.AdmitResources(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, 2, calls, "one candidate check per attempt, not one per member plus a publication recheck")
	for _, name := range []string{"priced-0", "priced-1", "unpriced"} {
		stored, err := store.GetProductVariantByName(t.Context(), "gitstore", name)
		require.NoError(t, err)
		var spec catalog.ProductVariantSpec
		var currentStatus catalog.ProductVariantStatus
		require.NoError(t, json.Unmarshal(stored.Spec, &spec))
		require.NoError(t, json.Unmarshal(stored.Status, &currentStatus))
		require.True(t, validate.PricingEvidenceMatches(currentStatus.PricingEvidence, stored.UID, spec.Pricing))
	}
}

func TestPricingCommittedCandidateAuthorErrorsDifferFromOperationalFailure(t *testing.T) {
	for _, test := range []struct {
		expression string
		cause      error
		code       codes.Code
	}{
		{"customer.vip", nil, codes.FailedPrecondition},
		{"true", validate.ErrPricingValidatorUnavailable, codes.Unavailable},
		{"true", validate.ErrPricingBackpressure, codes.ResourceExhausted},
		{"true", context.DeadlineExceeded, codes.DeadlineExceeded},
	} {
		t.Run(test.expression+"/"+test.code.String(), func(t *testing.T) {
			store := newTestDatastore(t)
			current := strings.Repeat("a", 40)
			bounded, err := validate.NewPricingValidator()
			require.NoError(t, err)
			server := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{
				current: {"variants/priced.md": pricingPreflightManifest(test.expression)},
			}), func(deps *cataloggrpc.ServerDeps) {
				deps.PricingValidator = pricingPreflightFunc(func(ctx context.Context, specs []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
					if test.cause != nil {
						return validate.PricingValidationResult{}, test.cause
					}
					return bounded.Validate(ctx, specs)
				})
			})
			_, err = server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"variants/priced.md"},
			})
			require.Equal(t, test.code, status.Code(err))
			if test.cause == nil {
				require.Contains(t, err.Error(), "variants/priced.md")
				require.Contains(t, err.Error(), "spec.pricing.priceSet.prices[0].eligibility.constraints[0].expression")
			}
			_, err = store.GetProductVariantByName(t.Context(), "gitstore", "priced")
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestPricingCommittedCandidateBoundsAndAuthorization(t *testing.T) {
	for _, count := range []int{64, 65} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			store := newTestDatastore(t)
			current := strings.Repeat("a", 40)
			files := map[string][]byte{}
			var paths []string
			for i := range count {
				name := fmt.Sprintf("variant-%d", i)
				path := name + ".md"
				files[path] = makeProductVariant(name, "sku-"+name)
				paths = append(paths, path)
			}
			var unavailable *validate.PricingValidator
			server := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{current: files}),
				func(deps *cataloggrpc.ServerDeps) { deps.PricingValidator = unavailable })
			_, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: paths,
			})
			if count == 64 {
				require.NoError(t, err)
				_, err = store.GetProductVariantByName(t.Context(), "gitstore", "variant-63")
				require.NoError(t, err)
			} else {
				require.Equal(t, codes.FailedPrecondition, status.Code(err))
				_, err = store.GetProductVariantByName(t.Context(), "gitstore", "variant-0")
				require.ErrorIs(t, err, datastore.ErrNotFound)
			}
		})
	}
	t.Run("forbidden", func(t *testing.T) {
		store := newTestDatastore(t)
		current := strings.Repeat("a", 40)
		calls := 0
		server := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{
			current: {"variants/priced.md": pricingPreflightManifest("true")},
		}), func(deps *cataloggrpc.ServerDeps) {
			deps.Registry = auth.NewProviderRegistry(nil, testutil.NewDenyAllAuthZ(t), nil)
			deps.PricingValidator = pricingPreflightFunc(func(context.Context, []catalog.ProductVariantSpec) (validate.PricingValidationResult, error) {
				calls++
				return validate.PricingValidationResult{}, nil
			})
		})
		_, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
			RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"variants/priced.md"},
		})
		require.Error(t, err)
		require.Zero(t, calls)
		_, err = store.GetProductVariantByName(t.Context(), "gitstore", "priced")
		require.ErrorIs(t, err, datastore.ErrNotFound)
	})
}

func TestPricingGitAndAdminCommittedEvidenceEquivalent(t *testing.T) {
	var records []catalog.ProductVariantPricingEvidence
	for _, fromGit := range []bool{true, false} {
		store := newTestDatastore(t)
		current := strings.Repeat("a", 40)
		content := pricingPreflightManifest("true")
		server := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{
			current: {"variants/priced.md": content},
		}))
		if fromGit {
			_, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"variants/priced.md"},
			})
			require.NoError(t, err)
		} else {
			_, err := server.AdmitCommittedManifest(t.Context(), admission.CommittedManifestRequest{
				RepositoryID: testRepoID, Namespace: "gitstore", ActorSubject: "test-admission-actor",
				CommitSHA: current, RefName: "refs/heads/main", Path: "variants/priced.md", Content: content,
				Operation: admission.OperationCreate,
			})
			require.NoError(t, err)
		}
		stored, err := store.GetProductVariantByName(t.Context(), "gitstore", "priced")
		require.NoError(t, err)
		var currentStatus catalog.ProductVariantStatus
		var spec catalog.ProductVariantSpec
		require.NoError(t, json.Unmarshal(stored.Status, &currentStatus))
		require.NoError(t, json.Unmarshal(stored.Spec, &spec))
		require.True(t, validate.PricingEvidenceMatches(currentStatus.PricingEvidence, stored.UID, spec.Pricing))
		record := *currentStatus.PricingEvidence
		record.VariantUID = ""
		records = append(records, record)
	}
	require.Equal(t, records[0], records[1], "the common committed authoring paths must attest identical pricing")
}
