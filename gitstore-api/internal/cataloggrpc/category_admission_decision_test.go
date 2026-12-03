// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// denyCategoryTitlePolicy denies any CategoryTaxonomy whose title is "Denied".
type denyCategoryTitlePolicy struct{}

func (denyCategoryTitlePolicy) Name() string { return "test-deny-category-title" }

func (denyCategoryTitlePolicy) Validate(_ context.Context, req admission.AdmissionRequest) admission.AdmissionDecision {
	if req.Kind != "CategoryTaxonomy" {
		return admission.DecisionAllow()
	}
	if res, ok := req.Object.(*catalog.CategoryTaxonomyResource); ok && res.Spec.Title == "Denied" {
		return admission.DecisionDeny("title Denied is not allowed", "spec.title")
	}
	return admission.DecisionAllow()
}

type failingCategoryWriteStore struct {
	datastore.Datastore
}

func (failingCategoryWriteStore) CreateCategoryTaxonomy(context.Context, *datastore.CategoryTaxonomy) error {
	return errors.New("store unavailable")
}

func categoryManifest(name, title string) string {
	return "---\n" +
		"apiVersion: catalog.gitstore.dev/v1beta1\n" +
		"kind: CategoryTaxonomy\n" +
		"metadata:\n" +
		"  name: " + name + "\n" +
		"  namespace: gitstore\n" +
		"spec:\n" +
		"  title: " + title + "\n" +
		"---\n"
}

type decisionGitReader struct{}

func (decisionGitReader) ResolveRef(context.Context, string, string) (string, error) {
	return strings.Repeat("a", 40), nil
}
func (decisionGitReader) ListFiles(context.Context, string, string, string) ([]string, error) {
	return nil, errors.New("unexpected listing in entry-decision test")
}
func (decisionGitReader) ReadFile(context.Context, string, string, string) ([]byte, error) {
	return nil, errors.New("unexpected read in entry-decision test")
}

func newDecisionServer(t *testing.T, store datastore.Datastore) *Server {
	t.Helper()
	require.NoError(t, store.CreateNamespace(t.Context(), &datastore.Namespace{UID: "00000000-0000-0000-0000-000000000002", Name: "gitstore"}))
	require.NoError(t, store.CreateRepository(t.Context(), &datastore.Repository{
		UID: "00000000-0000-0000-0000-000000000001", Namespace: "gitstore", Name: "catalog",
	}))
	srv, err := NewServer(ServerDeps{
		Store:                   store,
		GitReader:               decisionGitReader{},
		Logger:                  zap.NewNop(),
		ExtraValidatingPolicies: []admission.ValidatingAdmissionPolicy{denyCategoryTitlePolicy{}},
	})
	require.NoError(t, err)
	return srv
}

type failedAdmissionPolicy struct {
	cause error
	calls int
}

func (*failedAdmissionPolicy) Name() string { return "test-failed-admission" }

func (p *failedAdmissionPolicy) Validate(context.Context, admission.AdmissionRequest) admission.AdmissionDecision {
	p.calls++
	return admission.DecisionError(p.cause)
}

func TestAdmissionOperationalFailurePreventsEveryProjection(t *testing.T) {
	for _, kind := range []string{"Product", "Collection", "ProductVariant", "CategoryTaxonomy", "Translation"} {
		t.Run(kind, func(t *testing.T) {
			f := newTranslationProjectionFixture(t)
			cause := errors.New("validator temporarily unavailable")
			policy := &failedAdmissionPolicy{cause: cause}
			f.server.chain.RegisterValidatingPolicy(policy)
			meta := catalog.ObjectMeta{Name: "candidate", Namespace: "gitstore"}
			var failure, lookup error
			switch kind {
			case "Product":
				decision := f.server.admitProduct(f.ctx, &catalog.ProductResource{
					Kind: kind, Metadata: meta, Spec: catalog.ProductSpec{Title: "Candidate"},
				}, nil, f.admCtx, "products/candidate.md", admission.OperationCreate, nil)
				require.Equal(t, admission.EntryFailed, decision.Outcome)
				failure = decision.Err
				_, lookup = f.store.GetProductByName(f.ctx, meta.Namespace, meta.Name)
			case "Collection":
				failure = f.server.admitCollection(f.ctx, &catalog.CollectionResource{
					Kind: kind, Metadata: meta,
				}, nil, f.admCtx, "collections/candidate.md", admission.OperationCreate, nil)
				_, lookup = f.store.GetCollectionByName(f.ctx, meta.Namespace, meta.Name)
			case "ProductVariant":
				failure = f.server.admitProductVariant(f.ctx, &catalog.ProductVariantResource{
					Kind: kind, Metadata: meta, Spec: catalog.ProductVariantSpec{
						SKU: "candidate", ProductRef: &catalog.ObjectReference{Name: "missing-parent"},
					},
				}, nil, f.admCtx, "variants/candidate.md", admission.OperationCreate, nil)
				_, lookup = f.store.GetProductVariantByName(f.ctx, meta.Namespace, meta.Name)
			case "CategoryTaxonomy":
				decision := f.server.admitCategoryTaxonomyWithContext(f.ctx, &catalog.CategoryTaxonomyResource{
					Kind: kind, Metadata: meta, Spec: catalog.CategoryTaxonomySpec{Title: "Candidate"},
				}, nil, f.admCtx, "categories/candidate.md", admission.OperationCreate, nil, nil, nil)
				require.Equal(t, admission.EntryFailed, decision.Outcome)
				failure = decision.Err
				_, lookup = f.store.GetCategoryTaxonomyByName(f.ctx, meta.Namespace, meta.Name)
			case "Translation":
				decision := f.server.admitTranslation(f.ctx, f.entry, f.admCtx, nil)
				require.Equal(t, admission.EntryFailed, decision.Outcome)
				failure = decision.Err
				_, lookup = f.store.GetTranslationByName(f.ctx, f.entry.identity.Namespace, f.entry.identity.Name)
			}
			require.Equal(t, 1, policy.calls)
			require.ErrorIs(t, failure, cause)
			require.ErrorIs(t, lookup, datastore.ErrNotFound)
		})
	}
}

func TestAdmissionOperationalFailureStopsBatchBeforeLaterEntries(t *testing.T) {
	for _, kind := range []string{"Product", "CategoryTaxonomy"} {
		t.Run(kind, func(t *testing.T) {
			f := newTranslationProjectionFixture(t)
			policy := &failedAdmissionPolicy{cause: errors.New("validation unavailable")}
			f.server.chain.RegisterValidatingPolicy(policy)
			entry := mustParsedEntry(t, "products/candidate.md", productDoc("candidate", "Candidate", ""))
			if kind == "CategoryTaxonomy" {
				entry = mustParsedEntry(t, "categories/candidate.md", categoryManifest("candidate", "Candidate"))
			}
			decisions, err := f.server.admitParsedEntries(f.ctx, []*parsedEntry{entry, f.entry}, f.admCtx, nil)
			require.ErrorIs(t, err, policy.cause)
			require.Len(t, decisions, 1)
			require.Equal(t, admission.EntryFailed, decisions[0].Outcome)
			require.Equal(t, 1, policy.calls, "later entries must not hide an operational failure")
		})
	}
}

func admitCategoryForTest(t *testing.T, srv *Server, content string) admission.EntryDecision {
	t.Helper()
	ctx := context.Background()
	parsed, body, err := validate.NewParser().ParseResource(bytes.NewReader([]byte(content)))
	require.NoError(t, err)
	category := parsed.CategoryTaxonomy
	existing, lookupErr := srv.store.GetCategoryTaxonomyByName(ctx, "gitstore", category.Metadata.Name)
	var raw any
	op := admission.OperationCreate
	if lookupErr == nil {
		raw, op = existing, admission.OperationUpdate
	}
	admCtx := AdmissionContext{
		RepositoryID: "00000000-0000-0000-0000-000000000001",
		Namespace:    "gitstore",
		ActorSubject: "alice",
		CommitSHA:    strings.Repeat("a", 40),
		RefName:      "refs/heads/main",
		Revision:     "main@sha1:" + strings.Repeat("a", 40),
		Now:          time.Now().UTC(),
	}
	return srv.admitCategoryTaxonomyWithContext(ctx, category, body, admCtx, "categories/"+category.Metadata.Name+".md", op, raw, map[string]string{}, nil)
}

func TestAdmitCategoryTaxonomyReturnsEntryDecision(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		store, err := memdb.New()
		require.NoError(t, err)
		srv := newDecisionServer(t, store)
		decision := admitCategoryForTest(t, srv, categoryManifest("electronics", "Electronics"))
		assert.Equal(t, admission.EntryAccepted, decision.Outcome)
		assert.Equal(t, "CategoryTaxonomy", decision.Kind)
		assert.Equal(t, "gitstore", decision.Namespace)
		assert.Equal(t, "electronics", decision.Name)
		assert.Equal(t, "categories/electronics.md", decision.Path)
	})

	t.Run("no-op on identical re-admission", func(t *testing.T) {
		store, err := memdb.New()
		require.NoError(t, err)
		srv := newDecisionServer(t, store)
		require.Equal(t, admission.EntryAccepted, admitCategoryForTest(t, srv, categoryManifest("electronics", "Electronics")).Outcome)
		decision := admitCategoryForTest(t, srv, categoryManifest("electronics", "Electronics"))
		assert.Equal(t, admission.EntryNoOp, decision.Outcome)
	})

	t.Run("denied with diagnostics", func(t *testing.T) {
		store, err := memdb.New()
		require.NoError(t, err)
		srv := newDecisionServer(t, store)
		decision := admitCategoryForTest(t, srv, categoryManifest("electronics", "Denied"))
		assert.Equal(t, admission.EntryDenied, decision.Outcome)
		require.Len(t, decision.Diagnostics, 1)
		assert.Equal(t, "POLICY_DENIED", decision.Diagnostics[0].Reason)
		assert.Equal(t, "title Denied is not allowed", decision.Diagnostics[0].Message)
		assert.Equal(t, "categories/electronics.md", decision.Diagnostics[0].File)
		assert.Equal(t, "spec.title", decision.Diagnostics[0].Field)
		assert.Equal(t, admission.LevelFailure, decision.Diagnostics[0].Level)
		_, err = store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
		assert.ErrorIs(t, err, datastore.ErrNotFound, "a denied create leaves no record")
	})

	t.Run("failed when the store write fails", func(t *testing.T) {
		base, err := memdb.New()
		require.NoError(t, err)
		srv := newDecisionServer(t, failingCategoryWriteStore{Datastore: base})
		decision := admitCategoryForTest(t, srv, categoryManifest("electronics", "Electronics"))
		assert.Equal(t, admission.EntryFailed, decision.Outcome)
		assert.ErrorContains(t, decision.Err, "store unavailable")
	})
}
