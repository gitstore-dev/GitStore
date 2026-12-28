// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc_test

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
)

type denyVariantPolicy struct{}

type variantSKUPreflightStore struct {
	datastore.Datastore
	owner  *datastore.ProductVariant
	err    error
	cancel context.CancelFunc
	calls  atomic.Uint32
}

type variantIdentityLookupStore struct {
	datastore.Datastore
	value *datastore.ProductVariant
	err   error
}

func (s variantIdentityLookupStore) GetProductVariantByName(context.Context, string, string) (*datastore.ProductVariant, error) {
	return s.value, s.err
}

func TestVariantIdentityLookupCannotInventAbsence(t *testing.T) {
	for _, mode := range []string{"unavailable", "nil success", "missing UID", "wrong namespace", "wrong name", "contradictory absence"} {
		for _, committed := range []bool{false, true} {
			t.Run(mode+"/committed="+strconv.FormatBool(committed), func(t *testing.T) {
				store := newTestDatastore(t)
				wrapped := variantIdentityLookupStore{Datastore: store, value: &datastore.ProductVariant{
					UID: "00000000-0000-0000-0000-000000000509", Namespace: "gitstore", Name: "red",
				}}
				switch mode {
				case "unavailable":
					wrapped.value, wrapped.err = nil, errors.New("private identity lookup failure")
				case "nil success":
					wrapped.value = nil
				case "missing UID":
					wrapped.value.UID = ""
				case "wrong namespace":
					wrapped.value.Namespace = "private-namespace"
				case "wrong name":
					wrapped.value.Name = "private-name"
				case "contradictory absence":
					wrapped.err = datastore.ErrNotFound
				}
				current := strings.Repeat("a", 40)
				content := makeProductVariant("red", "")
				server := newCatalogServer(t, wrapped, newTreeGitReader(&current, map[string]map[string][]byte{
					current: {"product.md": makeProduct("widget"), "variants/red.md": content},
				}))
				var err error
				if committed {
					response, failure := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
						RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"product.md", "variants/red.md"},
					})
					err = failure
					require.Nil(t, response)
				} else {
					response, failure := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
						RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
							{Path: "variants/red.md", Content: content},
						}}},
					})
					err = failure
					require.Nil(t, response)
				}
				require.Equal(t, codes.Unavailable, grpcstatus.Code(err))
				require.NotContains(t, err.Error(), "private")
				_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
				require.ErrorIs(t, err, datastore.ErrNotFound)
				_, err = store.GetProductVariantByName(t.Context(), "gitstore", "red")
				require.ErrorIs(t, err, datastore.ErrNotFound)
			})
		}
	}
}

func (s *variantSKUPreflightStore) GetProductVariantBySKU(context.Context, string, string) (*datastore.ProductVariant, error) {
	s.calls.Add(1)
	if s.cancel != nil {
		s.cancel()
	}
	return s.owner, s.err
}

func TestVariantStoredSKUClaimsBlockBeforeProjection(t *testing.T) {
	for _, mode := range []string{"omitted owner", "removed owner", "terminating owner"} {
		for _, route := range []string{"Git preflight", "Admin manifest", "committed"} {
			t.Run(mode+"/"+route, func(t *testing.T) {
				store := newTestDatastore(t)
				first, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
				current := first
				ownerManifest := makeProductVariant("private-owner", "HELD")
				proposed := makeProductVariant("blue", "HELD")
				nextTree := map[string][]byte{"product.md": makeProduct("widget"), "variants/blue.md": proposed}
				if mode != "removed owner" {
					nextTree["retained/owner.md"] = ownerManifest
				}
				git := newTreeGitReader(&current, map[string]map[string][]byte{
					first: {"retained/owner.md": ownerManifest}, next: nextTree,
				})
				server := newCatalogServer(t, store, git)
				admitDelta(t, server, strings.Repeat("0", 40), first)
				owner, err := store.GetProductVariantBySKU(t.Context(), "gitstore", "HELD")
				require.NoError(t, err)
				if mode == "terminating owner" {
					lifecycle := store.(datastore.ProductVariantLifecycleStore)
					owner, err = lifecycle.MarkProductVariantTerminating(t.Context(), owner.UID, owner.ResourceVersion, datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
					require.NoError(t, err)
				}
				current = next
				switch route {
				case "Git preflight":
					tree := &catalogv1.ResourceValidationTree{ProposedBlobs: []*catalogv1.ResourceBlob{
						{Path: "product.md", Content: makeProduct("widget")}, {Path: "variants/blue.md", Content: proposed},
					}}
					if mode == "removed owner" {
						tree.OldBlobs = []*catalogv1.ResourceBlob{{Path: "retained/owner.md", Content: ownerManifest}}
					}
					response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{tree}})
					require.NoError(t, err)
					require.False(t, response.Accepted)
					require.Len(t, response.Errors, 1)
					require.Equal(t, "spec.sku", response.Errors[0].Field)
					require.Equal(t, "variants/blue.md", response.Errors[0].FilePath)
					require.NotContains(t, response.Errors[0].Message, owner.Name)
				case "Admin manifest":
					findings, err := server.ValidateManifest(t.Context(), admission.ManifestValidationRequest{
						RepositoryID: testRepoID, Path: "variants/blue.md", NewContent: proposed,
					})
					require.NoError(t, err)
					require.Len(t, findings, 1)
					require.Equal(t, "spec.sku", findings[0].Field)
					require.NotContains(t, findings[0].Message, owner.Name)
				case "committed":
					response, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
						RepositoryId: testRepoID, OldCommitSha: first, NewCommitSha: next, RefName: "refs/heads/main",
					})
					require.Nil(t, response)
					require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
					require.ErrorContains(t, err, "spec.sku")
					require.NotContains(t, err.Error(), owner.Name)
				}
				_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
				require.ErrorIs(t, err, datastore.ErrNotFound)
				_, err = store.GetProductVariantByName(t.Context(), "gitstore", "blue")
				require.ErrorIs(t, err, datastore.ErrNotFound)
				retained, err := store.GetProductVariantBySKU(t.Context(), "gitstore", "HELD")
				require.NoError(t, err)
				require.Equal(t, owner, retained)
			})
		}
	}
}

func TestVariantStoredSKUPreflightLookupFailures(t *testing.T) {
	for _, mode := range []string{"unavailable", "nil result", "wrong namespace", "wrong SKU", "missing UID", "missing name", "orphaned self claim", "contradictory absence", "canceled", "deadline"} {
		for _, committed := range []bool{false, true} {
			t.Run(mode+"/committed="+strconv.FormatBool(committed), func(t *testing.T) {
				store := newTestDatastore(t)
				wrapped := &variantSKUPreflightStore{Datastore: store, owner: &datastore.ProductVariant{
					UID: "00000000-0000-0000-0000-000000000509", Namespace: "gitstore", Name: "private-owner", SKU: "HELD",
				}}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				expected := codes.Unavailable
				switch mode {
				case "unavailable":
					wrapped.owner, wrapped.err = nil, errors.New("private storage failure")
				case "nil result":
					wrapped.owner = nil
				case "wrong namespace":
					wrapped.owner.Namespace = "other"
				case "wrong SKU":
					wrapped.owner.SKU = "OTHER"
				case "missing UID":
					wrapped.owner.UID = ""
				case "missing name":
					wrapped.owner.Name = ""
				case "orphaned self claim":
					wrapped.owner.Name = "blue"
				case "contradictory absence":
					wrapped.err = datastore.ErrNotFound
				case "canceled":
					wrapped.cancel, expected = cancel, codes.Canceled
				case "deadline":
					wrapped.owner, wrapped.err = nil, grpcstatus.Error(codes.DeadlineExceeded, "private deadline")
					expected = codes.DeadlineExceeded
				}
				current := strings.Repeat("a", 40)
				content := makeProductVariant("blue", "HELD")
				server := newCatalogServer(t, wrapped, newTreeGitReader(&current, map[string]map[string][]byte{
					current: {"product.md": makeProduct("widget"), "variants/blue.md": content},
				}))
				var err error
				if committed {
					response, failure := server.AdmitResources(ctx, &catalogv1.AdmitResourcesRequest{
						RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"product.md", "variants/blue.md"},
					})
					err = failure
					require.Nil(t, response)
				} else {
					response, failure := server.ValidateResources(ctx, &catalogv1.ValidateResourcesRequest{
						RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
							{Path: "variants/blue.md", Content: content},
						}}},
					})
					err = failure
					require.Nil(t, response)
				}
				require.Equal(t, expected, grpcstatus.Code(err))
				require.NotContains(t, err.Error(), "private")
				require.EqualValues(t, 1, wrapped.calls.Load())
				_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
				require.ErrorIs(t, err, datastore.ErrNotFound)
				_, err = store.GetProductVariantByName(t.Context(), "gitstore", "blue")
				require.ErrorIs(t, err, datastore.ErrNotFound)
			})
		}
	}
}

func productWithOfferedChoice(choice string) []byte {
	return []byte(strings.ReplaceAll(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata: {name: widget, namespace: gitstore}
spec:
  title: Widget
  options:
  - key: color
    inline:
      title: Color
      dataType: Choice
      values: [{key: CHOICE, title: Offered}]
---
`, "CHOICE", choice))
}

func TestVariantPreflightUsesProposedProductOptions(t *testing.T) {
	variant := []byte(strings.Replace(string(makeProductVariant("red", "")), "  title: red",
		"  selectedOptions: [{optionKey: color, valueKey: blue}]\n  title: red", 1))
	for _, test := range []struct {
		name, stored, offered string
		reverse, accepted     bool
	}{
		{name: "parent first", offered: "red"},
		{name: "variant first", offered: "red", reverse: true},
		{name: "proposed removal overrides stored membership", stored: "blue", offered: "red"},
		{name: "proposed addition overrides stored incompatibility", stored: "red", offered: "blue", accepted: true},
		{name: "valid co-creation in reverse order", offered: "blue", reverse: true, accepted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newTestDatastore(t)
			var old []*catalogv1.ResourceBlob
			if test.stored != "" {
				old = []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: productWithOfferedChoice(test.stored)}}
				current := strings.Repeat("a", 40)
				git := newTreeGitReader(&current, map[string]map[string][]byte{current: {old[0].Path: old[0].Content}})
				admitDelta(t, newCatalogServer(t, store, git), strings.Repeat("0", 40), current)
			}
			server := newCatalogServer(t, store, nil)
			blobs := []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: productWithOfferedChoice(test.offered)}, {Path: "variants/red.md", Content: variant}}
			if test.reverse {
				blobs[0], blobs[1] = blobs[1], blobs[0]
			}
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID,
				Trees:        []*catalogv1.ResourceValidationTree{{OldBlobs: old, ProposedBlobs: blobs}},
			})
			require.NoError(t, err)
			require.Equal(t, test.accepted, response.Accepted, "%v", response.Errors)
			if test.accepted {
				require.Empty(t, response.Errors)
			} else {
				require.Len(t, response.Errors, 1)
				require.Equal(t, "variants/red.md", response.Errors[0].FilePath)
				require.Equal(t, "spec.selectedOptions", response.Errors[0].Field)
			}
			_, err = store.GetProductVariantByName(t.Context(), "gitstore", "red")
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestVariantMembershipPreflightGitAndAdmin(t *testing.T) {
	store := newTestDatastore(t)
	current := strings.Repeat("a", 40)
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		current: {"products/widget.md": productWithOfferedChoice("red"), "variants/red.md": makeProductVariant("red", "SKU-1")},
	})
	server := newCatalogServer(t, store, git)
	admitDelta(t, server, strings.Repeat("0", 40), current)
	original, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.NoError(t, err)
	for _, test := range []struct {
		name, selection, parent string
		accepted                bool
	}{
		{"unoffered choice", "color, valueKey: blue", "widget", false},
		{"unknown option", "size, valueKey: small", "widget", false},
		{"offered choice", "color, valueKey: red", "widget", true},
		{"genuinely absent parent", "color, valueKey: blue", "absent", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := makeProductVariantWithProductRef("red", "SKU-1", test.parent)
			content := []byte(strings.Replace(string(before), "  title: red",
				"  selectedOptions: [{optionKey: "+test.selection+"}]\n  title: red", 1))
			old := []*catalogv1.ResourceBlob{{Path: "variants/red.md", Content: before}}
			if test.parent == "absent" {
				content = []byte(strings.ReplaceAll(string(content), "name: red", "name: draft"))
				content = []byte(strings.ReplaceAll(string(content), "SKU-1", "SKU-DRAFT"))
				old, before = nil, nil
			}
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{
					OldBlobs:      old,
					ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variants/red.md", Content: content}},
				}},
			})
			require.NoError(t, err)
			require.Equal(t, test.accepted, response.Accepted, "%v", response.Errors)
			findings, err := server.ValidateManifest(t.Context(), admission.ManifestValidationRequest{
				RepositoryID: testRepoID, Path: "variants/red.md", OldContent: before, NewContent: content,
			})
			require.NoError(t, err)
			if test.accepted {
				require.Empty(t, findings)
			} else {
				require.Len(t, response.Errors, 1)
				require.Len(t, findings, 1)
				require.Equal(t, "spec.selectedOptions", findings[0].Field)
				require.Equal(t, response.Errors[0].Message, findings[0].Message)
			}
			retained, err := store.GetProductVariant(t.Context(), original.UID)
			require.NoError(t, err)
			require.Equal(t, original, retained)
			claimed, err := store.GetProductVariantBySKU(t.Context(), "gitstore", "SKU-1")
			require.NoError(t, err)
			require.Equal(t, original.UID, claimed.UID)
		})
	}
}

func TestVariantPreflightParentLookupDoesNotInventAbsence(t *testing.T) {
	for _, mode := range []string{"unavailable", "nil result", "unreadable", "wrong identity", "canceled", "read denied"} {
		t.Run(mode, func(t *testing.T) {
			store := &variantParentLookupOnce{Datastore: newTestDatastore(t)}
			expected := codes.Unavailable
			switch mode {
			case "unavailable":
				store.firstErr = errors.New("private parent lookup failure")
			case "canceled":
				store.firstErr = context.Canceled
				expected = codes.Canceled
			case "unreadable":
				store.firstProduct = &datastore.Product{Name: "widget", Namespace: "gitstore", Spec: []byte("unreadable")}
			case "wrong identity":
				store.firstProduct = &datastore.Product{Name: "other", Namespace: "gitstore", Spec: []byte("{}")}
			case "read denied":
				expected = codes.PermissionDenied
			}
			server := newCatalogServer(t, store, nil, func(deps *cataloggrpc.ServerDeps) {
				if mode == "read denied" {
					deps.Registry = auth.NewProviderRegistry(nil, testutil.NewRecordingAuthZ(variantParentReadDenied{testutil.NewAllowAllAuthZ()}), nil)
				}
			})
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{
					ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variants/red.md", Content: makeProductVariant("red", "")}},
				}},
			})
			require.Equal(t, expected, grpcstatus.Code(err))
			require.Nil(t, response)
			if mode == "read denied" {
				require.Zero(t, store.calls.Load(), "parent source must not be loaded before read authority")
			} else {
				require.EqualValues(t, 1, store.calls.Load())
			}
		})
	}
}

func TestVariantCommittedMembershipFailurePreservesAdmittedSourceAndClaim(t *testing.T) {
	store := newTestDatastore(t)
	first, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	current := first
	before := makeProductVariant("red", "SKU-1")
	after := []byte(strings.Replace(string(before), "  title: red",
		"  selectedOptions: [{optionKey: color, valueKey: blue}]\n  title: red", 1))
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		first: {"products/widget.md": productWithOfferedChoice("red"), "variants/red.md": before},
		next:  {"products/widget.md": productWithOfferedChoice("red"), "variants/red.md": after},
	})
	server := newCatalogServer(t, store, git)
	admitDelta(t, server, strings.Repeat("0", 40), first)
	original, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.NoError(t, err)
	current = next
	response, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, OldCommitSha: first, NewCommitSha: next, RefName: "refs/heads/main",
	})
	require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
	require.Nil(t, response)
	require.ErrorContains(t, err, "selectedOptions")
	retained, err := store.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	require.Equal(t, original, retained)
	claimed, err := store.GetProductVariantBySKU(t.Context(), "gitstore", "SKU-1")
	require.NoError(t, err)
	require.Equal(t, original.UID, claimed.UID)
}

func TestVariantCommittedMembershipUsesProposedParentBeforeAnyProjection(t *testing.T) {
	for _, path := range []string{"a-variant.md", "z-variant.md"} {
		t.Run(path, func(t *testing.T) {
			store := newTestDatastore(t)
			current := strings.Repeat("a", 40)
			variant := []byte(strings.Replace(string(makeProductVariant("red", "SKU-1")), "  title: red",
				"  selectedOptions: [{optionKey: color, valueKey: blue}]\n  title: red", 1))
			git := newTreeGitReader(&current, map[string]map[string][]byte{
				current: {"product.md": productWithOfferedChoice("red"), path: variant},
			})
			server := newCatalogServer(t, store, git)
			response, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, OldCommitSha: strings.Repeat("0", 40), NewCommitSha: current, RefName: "refs/heads/main",
			})
			require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
			require.Nil(t, response)
			_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
			require.ErrorIs(t, err, datastore.ErrNotFound)
			_, err = store.GetProductVariantByName(t.Context(), "gitstore", "red")
			require.ErrorIs(t, err, datastore.ErrNotFound)
			_, err = store.GetProductVariantBySKU(t.Context(), "gitstore", "SKU-1")
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestVariantCandidateDeletedParentIsNotDeferredAbsence(t *testing.T) {
	store := newTestDatastore(t)
	first, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	current := first
	product := productWithOfferedChoice("red")
	variant := makeProductVariant("red", "SKU-1")
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		first: {"product.md": product}, next: {"variant.md": variant},
	})
	server := newCatalogServer(t, store, git)
	admitDelta(t, server, strings.Repeat("0", 40), first)
	original, err := store.GetProductByName(t.Context(), "gitstore", "widget")
	require.NoError(t, err)
	response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{
			OldBlobs:      []*catalogv1.ResourceBlob{{Path: "product.md", Content: product}},
			ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variant.md", Content: variant}},
		}},
	})
	require.NoError(t, err)
	require.False(t, response.Accepted)
	require.Len(t, response.Errors, 1)
	require.Equal(t, "ProductTerminating", response.Errors[0].Constraint)
	current = next
	admitted, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, OldCommitSha: first, NewCommitSha: next, RefName: "refs/heads/main",
	})
	require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
	require.Nil(t, admitted)
	retained, err := store.GetProduct(t.Context(), original.UID)
	require.NoError(t, err)
	require.Equal(t, original, retained)
	_, err = store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

type variantParentReadDenied struct{ auth.AuthZProvider }

func (p variantParentReadDenied) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if action == auth.ActionProductRead {
		return auth.Decision{Outcome: auth.OutcomeDeny}, nil
	}
	return p.AuthZProvider.Authorize(ctx, principal, action, resource)
}

func (denyVariantPolicy) Name() string { return "deny-variant-fixture" }
func (denyVariantPolicy) Validate(_ context.Context, request admission.AdmissionRequest) admission.AdmissionDecision {
	if request.Kind == "ProductVariant" {
		return admission.DecisionDeny("Variant rejected by fixture policy", "spec.title")
	}
	return admission.DecisionAllow()
}

type failedVariantIdentity struct{}

func (failedVariantIdentity) NewID() string { return "" }
func (failedVariantIdentity) NewV7ID() (string, error) {
	return "", errors.New("identity allocation unavailable")
}

type variantParentLookupOnce struct {
	datastore.Datastore
	firstErr     error
	firstProduct *datastore.Product
	calls        atomic.Uint32
}

func (s *variantParentLookupOnce) GetProductByName(ctx context.Context, namespace, name string) (*datastore.Product, error) {
	if s.calls.Add(1) == 1 {
		return s.firstProduct, s.firstErr
	}
	return s.Datastore.GetProductByName(ctx, namespace, name)
}

func TestVariantParentOwnerLookupFailureCannotBecomeAbsence(t *testing.T) {
	for _, mode := range []string{"unavailable", "nil result"} {
		t.Run(mode, func(t *testing.T) {
			store := newTestDatastore(t)
			first, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
			current := first
			git := newTreeGitReader(&current, map[string]map[string][]byte{
				first: {"products/widget.md": makeProduct("widget")},
				next:  {"products/widget.md": makeProduct("widget"), "variants/red.md": makeProductVariant("red", "SKU-1")},
			})
			admitDelta(t, newCatalogServer(t, store, git), strings.Repeat("0", 40), first)
			wrapped := &variantParentLookupOnce{Datastore: store}
			if mode == "unavailable" {
				wrapped.firstErr = errors.New("parent lookup unavailable")
			}
			server := newCatalogServer(t, wrapped, git)
			current = next
			request := &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, OldCommitSha: first, NewCommitSha: next, RefName: "refs/heads/main",
			}
			response, err := server.AdmitResources(t.Context(), request)
			require.Error(t, err)
			require.Nil(t, response)
			_, err = store.GetProductVariantByName(t.Context(), "gitstore", "red")
			require.ErrorIs(t, err, datastore.ErrNotFound)
			_, err = server.AdmitResources(t.Context(), request)
			require.NoError(t, err)
			variant, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
			require.NoError(t, err)
			parent, err := store.GetProductByName(t.Context(), "gitstore", "widget")
			require.NoError(t, err)
			owner, err := datastore.ProductVariantBoundProductUID(variant.OwnerReferences)
			require.NoError(t, err)
			require.Equal(t, parent.UID, owner)
			require.Equal(t, next, variant.GitCommitSHA)
		})
	}
}

func TestVariantAdmissionPolicyAndIdentityFailureCannotAcknowledge(t *testing.T) {
	for _, mode := range []string{"policy", "identity", "create"} {
		t.Run(mode, func(t *testing.T) {
			store := newTestDatastore(t)
			commit := strings.Repeat("a", 40)
			current := commit
			git := newTreeGitReader(&current, map[string]map[string][]byte{
				commit: {"variants/red.md": makeProductVariant("red", "SKU-1")},
			})
			backend := datastore.Datastore(store)
			if mode == "create" {
				backend = &pricingPublicationStore{Datastore: store, createErr: errors.New("publication unavailable")}
			}
			server := newCatalogServer(t, backend, git, func(deps *cataloggrpc.ServerDeps) {
				if mode == "policy" {
					deps.ExtraValidatingPolicies = []admission.ValidatingAdmissionPolicy{denyVariantPolicy{}}
				}
				if mode == "identity" {
					deps.IDGenerator = failedVariantIdentity{}
				}
			})
			response, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, OldCommitSha: strings.Repeat("0", 40),
				NewCommitSha: commit, RefName: "refs/heads/main",
			})
			require.Error(t, err)
			require.Nil(t, response)
			if mode == "policy" {
				require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
				require.ErrorContains(t, err, "Variant rejected by fixture policy")
			}
			_, err = store.GetProductVariantByName(t.Context(), "gitstore", "red")
			require.ErrorIs(t, err, datastore.ErrNotFound)
			healthy := newCatalogServer(t, store, git)
			admitDelta(t, healthy, strings.Repeat("0", 40), commit)
			replayed, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
			require.NoError(t, err)
			require.Equal(t, commit, replayed.GitCommitSHA)
		})
	}
}

func TestVariantAdmissionAssignedSKUChangeRejected(t *testing.T) {
	for _, field := range []string{`sku: "SKU-2"`, `sku: ""`, `sku: null`, "", "terminating"} {
		t.Run(field, func(t *testing.T) {
			store := newTestDatastore(t)
			first, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
			current := first
			before := makeProductVariant("red", "SKU-1")
			after := []byte(strings.Replace(string(before), `sku: SKU-1`, field, 1))
			if field == "terminating" {
				after = []byte(strings.Replace(string(before), "title: red", "title: changed", 1))
			}
			require.NotEqual(t, string(before), string(after))
			git := newTreeGitReader(&current, map[string]map[string][]byte{
				first: {"variants/red.md": before}, next: {"product.md": makeProduct("widget"), "variants/red.md": after},
			})
			server := newCatalogServer(t, store, git)
			admitDelta(t, server, strings.Repeat("0", 40), first)
			original, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
			require.NoError(t, err)
			if field == "terminating" {
				original, err = store.(datastore.ProductVariantLifecycleStore).MarkProductVariantTerminating(
					t.Context(), original.UID, original.ResourceVersion, datastore.ProductVariantForegroundDeletionFinalizer, time.Now())
				require.NoError(t, err)
			}
			current = next
			response, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, OldCommitSha: first, NewCommitSha: next, RefName: "refs/heads/main",
			})
			require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
			require.Nil(t, response)
			if field == "terminating" {
				require.ErrorContains(t, err, "ProductVariant is terminating")
			} else {
				require.ErrorContains(t, err, "assigned SKU cannot be changed")
			}
			_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
			require.ErrorIs(t, err, datastore.ErrNotFound, "known invalid updates cannot project an unrelated Product")
			retained, err := store.GetProductVariant(t.Context(), original.UID)
			require.NoError(t, err)
			require.Equal(t, original, retained)
			claimed, err := store.GetProductVariantBySKU(t.Context(), "gitstore", "SKU-1")
			require.NoError(t, err)
			require.Equal(t, original.UID, claimed.UID)
		})
	}
}

func TestVariantSKUPreflightFirstAssignment(t *testing.T) {
	for _, oldField := range []string{"", "sku: null", `sku: ""`, "sku: SKU-1"} {
		t.Run(oldField, func(t *testing.T) {
			store := newTestDatastore(t)
			server := newCatalogServer(t, store, nil)
			before := []byte(strings.Replace(string(makeProductVariant("red", "SKU-1")), "sku: SKU-1", oldField, 1))
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID,
				Trees: []*catalogv1.ResourceValidationTree{{
					OldBlobs:      []*catalogv1.ResourceBlob{{Path: "variants/red.md", Content: before}},
					ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "variants/moved.md", Content: makeProductVariant("red", "SKU-2")}},
				}},
			})
			require.NoError(t, err)
			if oldField == "sku: SKU-1" {
				require.False(t, response.Accepted)
				require.Len(t, response.Errors, 1)
				require.Equal(t, "spec.sku", response.Errors[0].Field)
				require.Equal(t, "variants/moved.md", response.Errors[0].FilePath)
			} else {
				require.True(t, response.Accepted, "%v", response.Errors)
			}

			_, err = store.GetProductVariantBySKU(t.Context(), "gitstore", "SKU-2")
			require.ErrorIs(t, err, datastore.ErrNotFound, "preflight must not reserve or publish")
		})
	}
}

func TestVariantPreflightJointParentAndChildDeletionRetainsBlockers(t *testing.T) {
	store := newTestDatastore(t)
	current := strings.Repeat("a", 40)
	product, variant := makeProduct("widget"), makeProductVariant("red", "SKU-1")
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		current: {"product.md": product, "variant.md": variant},
	})
	server := newCatalogServer(t, store, git)
	admitDelta(t, server, strings.Repeat("0", 40), current)
	parent, err := store.GetProductByName(t.Context(), "gitstore", "widget")
	require.NoError(t, err)
	child, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.NoError(t, err)
	response, err := server.ValidateResourceDeletions(t.Context(), &catalogv1.ValidateResourceDeletionsRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{OldBlobs: []*catalogv1.ResourceBlob{
			{Path: "product.md", Content: product}, {Path: "variant.md", Content: variant},
		}}},
	})
	require.NoError(t, err)
	require.False(t, response.Accepted)
	require.Equal(t, "ProductVariants present", response.Reason)
	retainedParent, err := store.GetProduct(t.Context(), parent.UID)
	require.NoError(t, err)
	require.Equal(t, parent, retainedParent)
	retainedChild, err := store.GetProductVariantBySKU(t.Context(), "gitstore", "SKU-1")
	require.NoError(t, err)
	require.Equal(t, child, retainedChild)
}

func TestVariantPreflightClaimsPreserveTreeAndChangeBounds(t *testing.T) {
	blob := func(name, sku string) *catalogv1.ResourceBlob {
		return &catalogv1.ResourceBlob{Path: "variants/" + name + ".md", Content: makeProductVariant(name, sku)}
	}
	for _, mode := range []string{"separate trees", "untouched conflict", "many unchanged siblings", "unassigned with unchanged", "64 changed", "65 changed"} {
		t.Run(mode, func(t *testing.T) {
			store := newTestDatastore(t)
			wrapped := &variantSKUPreflightStore{Datastore: store, err: datastore.ErrNotFound}
			server := newCatalogServer(t, wrapped, nil)
			tree := &catalogv1.ResourceValidationTree{}
			trees := []*catalogv1.ResourceValidationTree{tree}
			expectedField := ""
			expectedSKUQueries := 0
			switch mode {
			case "separate trees":
				tree.ProposedBlobs = []*catalogv1.ResourceBlob{blob("one", "SKU")}
				trees = append(trees, &catalogv1.ResourceValidationTree{ProposedBlobs: []*catalogv1.ResourceBlob{blob("two", "SKU")}})
				expectedSKUQueries = 2
			case "untouched conflict":
				tree.OldBlobs = []*catalogv1.ResourceBlob{blob("one", "SKU"), blob("two", "SKU")}
				tree.ProposedBlobs = append([]*catalogv1.ResourceBlob{blob("other", "OTHER")}, tree.OldBlobs...)
				expectedSKUQueries = 1
			case "many unchanged siblings":
				for i := range 100 {
					name := "sibling-" + strconv.Itoa(i)
					tree.OldBlobs = append(tree.OldBlobs, blob(name, name))
				}
				tree.ProposedBlobs = append([]*catalogv1.ResourceBlob{blob("other", "sibling-99")}, tree.OldBlobs...)
				expectedField = "spec.sku"
			case "unassigned with unchanged":
				tree.OldBlobs = []*catalogv1.ResourceBlob{blob("one", "SKU")}
				tree.ProposedBlobs = append([]*catalogv1.ResourceBlob{blob("draft", "")}, tree.OldBlobs...)
				wrapped.err = errors.New("SKU lookup unavailable")
			case "64 changed", "65 changed":
				count := 64
				expectedSKUQueries = 64
				if mode == "65 changed" {
					count, expectedField = 65, "variants"
					expectedSKUQueries = 0
				}
				for i := range count {
					name := "variant-" + strconv.Itoa(i)
					tree.ProposedBlobs = append(tree.ProposedBlobs, blob(name, name))
				}
			}
			response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
				RepositoryId: testRepoID, Trees: trees,
			})
			require.NoError(t, err)
			require.EqualValues(t, expectedSKUQueries, wrapped.calls.Load())
			if expectedField == "" {
				require.True(t, response.Accepted, "%v", response.Errors)
			} else {
				require.False(t, response.Accepted)
				require.Len(t, response.Errors, 1)
				require.Equal(t, expectedField, response.Errors[0].Field)
				if mode == "many unchanged siblings" {
					require.Equal(t, "variants/other.md", response.Errors[0].FilePath)
				}
			}
		})
	}
}

func TestVariantCommittedClaimCollisionsRefuseBeforeAnyProjection(t *testing.T) {
	for _, field := range []string{"spec.sku", "spec.selectedOptions"} {
		t.Run(field, func(t *testing.T) {
			store := newTestDatastore(t)
			current := strings.Repeat("a", 40)
			one, two := makeProductVariant("one", "SKU"), makeProductVariant("two", "SKU")
			parent := makeProduct("widget")
			if field == "spec.selectedOptions" {
				parent = productWithOfferedChoice("red")
				one, two = makeProductVariant("one", ""), makeProductVariant("two", "")
				one = []byte(strings.Replace(string(one), "  title: one", "  selectedOptions: [{optionKey: color, valueKey: red}]\n  title: one", 1))
				two = []byte(strings.Replace(string(two), "  title: two", "  selectedOptions: [{optionKey: color, valueKey: red}]\n  title: two", 1))
			}
			git := newTreeGitReader(&current, map[string]map[string][]byte{
				current: {"product.md": parent, "variants/one.md": one, "variants/two.md": two},
			})
			server := newCatalogServer(t, store, git)
			response, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID, OldCommitSha: strings.Repeat("0", 40), NewCommitSha: current, RefName: "refs/heads/main",
			})
			require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
			require.Nil(t, response)
			require.ErrorContains(t, err, field)
			_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
			require.ErrorIs(t, err, datastore.ErrNotFound)
			for _, name := range []string{"one", "two"} {
				_, err = store.GetProductVariantByName(t.Context(), "gitstore", name)
				require.ErrorIs(t, err, datastore.ErrNotFound)
			}
			_, err = store.GetProductVariantBySKU(t.Context(), "gitstore", "SKU")
			require.ErrorIs(t, err, datastore.ErrNotFound)
		})
	}
}

func TestVariantPreflightRejectsCandidateClaimCollisions(t *testing.T) {
	const red = "{optionKey: color, valueKey: red}"
	const blue = "{optionKey: color, valueKey: blue}"
	const small = "{optionKey: size, valueKey: small}"
	parent := string(productWithOfferedChoice("red"))
	parent = strings.Replace(parent, "values: [{key: red, title: Offered}]",
		"values: [{key: red, title: Red}, {key: blue, title: Blue}]", 1)
	twoAxes := strings.Replace(parent, "\n---\n", "\n  - key: size\n    inline:\n      title: Size\n      dataType: Choice\n      values: [{key: small, title: Small}]\n---\n", 1)
	for _, test := range []struct {
		name, parent, storedParent, firstSKU, secondSKU, firstSelection, secondSelection, field string
		unchanged, differentParent                                                              bool
	}{
		{name: "duplicate assigned SKU", firstSKU: "SKU", secondSKU: "SKU", field: "spec.sku"},
		{name: "SKU collision with unchanged sibling", firstSKU: "SKU", secondSKU: "SKU", unchanged: true, field: "spec.sku"},
		{name: "case sensitive SKU", firstSKU: "SKU", secondSKU: "sku"},
		{name: "whitespace significant SKU", firstSKU: "SKU", secondSKU: " SKU "},
		{name: "unassigned SKU"},
		{name: "duplicate complete combination", parent: parent, firstSelection: red, secondSelection: red, field: "spec.selectedOptions"},
		{name: "proposed parent defines completeness", storedParent: twoAxes, parent: parent, firstSelection: red, secondSelection: red, field: "spec.selectedOptions"},
		{name: "combination ignores pair order", parent: twoAxes, firstSelection: red + "," + small, secondSelection: small + "," + red, field: "spec.selectedOptions"},
		{name: "combination collision with unchanged sibling", parent: parent, firstSelection: red, secondSelection: red, unchanged: true, field: "spec.selectedOptions"},
		{name: "different complete combination", parent: parent, firstSelection: red, secondSelection: blue},
		{name: "different parents", parent: parent, firstSelection: red, secondSelection: red, differentParent: true},
		{name: "incomplete combinations remain deferred", parent: twoAxes, firstSelection: red, secondSelection: red},
		{name: "no axis policy remains deferred", parent: string(makeProduct("widget"))},
		{name: "unresolved combinations remain deferred", firstSelection: red, secondSelection: red},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(test.name+"/reverse="+strconv.FormatBool(reverse), func(t *testing.T) {
				store := newTestDatastore(t)
				server := newCatalogServer(t, store, nil)
				var oldParent *catalogv1.ResourceBlob
				if test.storedParent != "" {
					current := strings.Repeat("a", 40)
					git := newTreeGitReader(&current, map[string]map[string][]byte{
						current: {"products/widget.md": []byte(test.storedParent)},
					})
					admitDelta(t, newCatalogServer(t, store, git), strings.Repeat("0", 40), current)
					oldParent = &catalogv1.ResourceBlob{Path: "products/widget.md", Content: []byte(test.storedParent)}
				}
				variant := func(name, sku, selection, parent string) *catalogv1.ResourceBlob {
					content := string(makeProductVariantWithProductRef(name, strconv.Quote(sku), parent))
					content = strings.Replace(content, "  title: "+name,
						"  selectedOptions: ["+selection+"]\n  title: "+name, 1)
					return &catalogv1.ResourceBlob{Path: "variants/" + name + ".md", Content: []byte(content)}
				}
				first := variant("one", test.firstSKU, test.firstSelection, "widget")
				parentName := "widget"
				if test.differentParent {
					parentName = "other"
				}
				second := variant("two", test.secondSKU, test.secondSelection, parentName)
				tree := &catalogv1.ResourceValidationTree{ProposedBlobs: []*catalogv1.ResourceBlob{first, second}}
				if test.unchanged {
					tree.OldBlobs = []*catalogv1.ResourceBlob{first}
				}
				if oldParent != nil {
					tree.OldBlobs = append(tree.OldBlobs, oldParent)
				}
				if test.parent != "" {
					tree.ProposedBlobs = append(tree.ProposedBlobs, &catalogv1.ResourceBlob{Path: "products/widget.md", Content: []byte(test.parent)})
					if test.differentParent {
						tree.ProposedBlobs = append(tree.ProposedBlobs, &catalogv1.ResourceBlob{
							Path: "products/other.md", Content: []byte(strings.Replace(test.parent, "name: widget", "name: other", 1)),
						})
					}
				}
				if reverse {
					tree.ProposedBlobs[0], tree.ProposedBlobs[1] = tree.ProposedBlobs[1], tree.ProposedBlobs[0]
				}
				response, err := server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{
					RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{tree},
				})
				require.NoError(t, err)
				if test.field == "" {
					require.True(t, response.Accepted, "%v", response.Errors)
					require.Empty(t, response.Errors)
				} else {
					require.False(t, response.Accepted)
					require.Len(t, response.Errors, 1)
					require.Equal(t, test.field, response.Errors[0].Field)
					if test.unchanged {
						require.Equal(t, second.Path, response.Errors[0].FilePath, "attribute a conflict to the changed submission")
					}
				}
				for _, name := range []string{"one", "two"} {
					_, err = store.GetProductVariantByName(t.Context(), "gitstore", name)
					require.ErrorIs(t, err, datastore.ErrNotFound, "preflight cannot reserve or publish")
				}
			})
		}
	}
}

// Replacing the combination of a bound variant is not implemented. The push
// must be rejected, not retried by the datastore indefinitely.
func TestVariantBoundSelectionChangeIsRejected(t *testing.T) {
	store := newTestDatastore(t)
	first, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	current := first
	product := []byte(strings.Replace(string(productWithOfferedChoice("red")),
		"values: [{key: red, title: Offered}]", "values: [{key: red, title: Red}, {key: blue, title: Blue}]", 1))
	require.Contains(t, string(product), "key: blue", "fixture must offer both choices")
	select_ := func(value string) []byte {
		return []byte(strings.Replace(string(makeProductVariant("red", "SKU-1")), "  title: red",
			"  selectedOptions: [{optionKey: color, valueKey: "+value+"}]\n  title: red", 1))
	}
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		first: {"products/widget.md": product, "variants/red.md": select_("red")},
		next:  {"products/widget.md": product, "variants/red.md": select_("blue")},
	})
	server := newCatalogServer(t, store, git)
	admitDelta(t, server, strings.Repeat("0", 40), first)
	original, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.NoError(t, err)
	current = next
	response, err := server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, OldCommitSha: first, NewCommitSha: next, RefName: "refs/heads/main",
	})
	require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
	require.Nil(t, response)
	require.ErrorContains(t, err, "spec.selectedOptions cannot change once the ProductVariant is bound")
	retained, err := store.GetProductVariant(t.Context(), original.UID)
	require.NoError(t, err)
	require.Equal(t, original, retained)
}
