// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"strings"
	"testing"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
)

type selfContractStore struct {
	datastore.Datastore
	namespaceReads int
}

func (s *selfContractStore) GetNamespaceByName(ctx context.Context, name string) (*datastore.Namespace, error) {
	s.namespaceReads++
	return s.Datastore.GetNamespaceByName(ctx, name)
}

type selfContractDirectory struct {
	*selfReviewTestDirectory
	calls int
}

func (d *selfContractDirectory) GetBySubject(ctx context.Context, subject string) (*auth.UserProfile, error) {
	d.calls++
	return d.selfReviewTestDirectory.GetBySubject(ctx, subject)
}

func (d *selfContractDirectory) ListGroups(ctx context.Context, subject string) ([]string, error) {
	d.calls++
	return d.selfReviewTestDirectory.ListGroups(ctx, subject)
}

type selfContractProvider struct {
	*selfReviewTestProvider
	capabilityCalls int
	beginCalls      int
}

func (p *selfContractProvider) SelfAccessReviewCapabilities() []auth.SelfAccessReviewCapability {
	p.capabilityCalls++
	return p.selfReviewTestProvider.SelfAccessReviewCapabilities()
}

func (p *selfContractProvider) BeginSelfAccessReview(_ context.Context, _ *auth.Principal, _ auth.SelfReviewScope, _ []auth.SelfReviewCheck) (auth.SelfReviewEvaluation, error) {
	p.beginCalls++
	return selfContractEvaluation{}, nil
}

type selfContractEvaluation struct{}

func (selfContractEvaluation) Authorize(context.Context, int) (auth.SelfReviewEvidence, error) {
	return selfReviewFixtureEvidence(auth.Allow("contract-test", "allowed")), nil
}

func (selfContractEvaluation) Close() {}

func selfContractFixture(t *testing.T) (*Resolver, *selfContractProvider, *selfContractDirectory, *selfContractStore) {
	t.Helper()
	root, _, _ := newRBACResourceFixture(t)
	base := configureSelfReviewTestProvider(t, root, []auth.SelfAccessReviewCapability{{
		Action: "product.list", Selectors: []auth.SelfReviewSelector{auth.SelfReviewSelectorInNamespace},
	}})
	provider := &selfContractProvider{selfReviewTestProvider: base}
	directory := &selfContractDirectory{selfReviewTestDirectory: &selfReviewTestDirectory{}}
	store := &selfContractStore{Datastore: root.store}
	root.store = store
	root.service.store = store
	root.service.store = store
	root.registry = auth.NewProviderRegistry(nil, provider, directory)
	root.rbacValidator.Capture.Registry = root.registry
	return root, provider, directory, store
}

func selfContractInput() *model.SelfSubjectAccessReviewInput {
	return &model.SelfSubjectAccessReviewInput{
		APIVersion: accessReviewAPIVersion,
		Kind:       "SelfSubjectAccessReview",
		Spec: &model.SelfSubjectAccessReviewSpecInput{
			Action: "product.list",
			Target: &model.SelfAccessReviewTargetInput{InNamespace: &model.NamespaceBy{Name: new("shop")}},
		},
	}
}

func TestSelfReviewDirectValidationPrecedesAllBatchEffects(t *testing.T) {
	cases := []struct {
		name   string
		change func(*model.SelfSubjectAccessReviewInput)
	}{
		{"wrong version", func(in *model.SelfSubjectAccessReviewInput) { in.APIVersion = "wrong" }},
		{"missing version", func(in *model.SelfSubjectAccessReviewInput) { in.APIVersion = "" }},
		{"wrong kind", func(in *model.SelfSubjectAccessReviewInput) { in.Kind = "SubjectAccessReview" }},
		{"missing kind", func(in *model.SelfSubjectAccessReviewInput) { in.Kind = "" }},
		{"missing spec", func(in *model.SelfSubjectAccessReviewInput) { in.Spec = nil }},
		{"unknown action", func(in *model.SelfSubjectAccessReviewInput) { in.Spec.Action = "product.unknown" }},
		{"oversized action", func(in *model.SelfSubjectAccessReviewInput) { in.Spec.Action = strings.Repeat("x", 129) }},
		{"empty selector", func(in *model.SelfSubjectAccessReviewInput) { in.Spec.Target = &model.SelfAccessReviewTargetInput{} }},
		{"multiple selectors", func(in *model.SelfSubjectAccessReviewInput) { in.Spec.Target.ID = new("id") }},
		{"empty namespace selector", func(in *model.SelfSubjectAccessReviewInput) { in.Spec.Target.InNamespace = &model.NamespaceBy{} }},
		{"multiple namespace selectors", func(in *model.SelfSubjectAccessReviewInput) { in.Spec.Target.InNamespace.ID = new("id") }},
		{"malformed namespace id", func(in *model.SelfSubjectAccessReviewInput) {
			in.Spec.Target.InNamespace = &model.NamespaceBy{ID: new("not-a-global-id")}
		}},
		{"wrong namespace id kind", func(in *model.SelfSubjectAccessReviewInput) {
			in.Spec.Target.InNamespace = &model.NamespaceBy{ID: new(mustEncodeNodeID("Product", "123"))}
		}},
		{"malformed resource id", func(in *model.SelfSubjectAccessReviewInput) {
			in.Spec.Action = "product.read"
			in.Spec.Target = &model.SelfAccessReviewTargetInput{ID: new("not-a-global-id")}
		}},
		{"wrong resource id kind", func(in *model.SelfSubjectAccessReviewInput) {
			in.Spec.Action = "product.read"
			in.Spec.Target = &model.SelfAccessReviewTargetInput{ID: new(mustEncodeNodeID("Namespace", "123"))}
		}},
		{"missing namespaced target", func(in *model.SelfSubjectAccessReviewInput) { in.Spec.Target = nil }},
		{"resource version", func(in *model.SelfSubjectAccessReviewInput) {
			in.Metadata = &model.ObjectMetaInput{Name: "request", ResourceVersion: new("1")}
		}},
		{"cluster metadata namespace", func(in *model.SelfSubjectAccessReviewInput) {
			in.Spec.Action = "namespace.create"
			in.Spec.Target = nil
			in.Metadata = &model.ObjectMetaInput{Namespace: new("shop")}
		}},
		{"non-string label", func(in *model.SelfSubjectAccessReviewInput) {
			in.Metadata = &model.ObjectMetaInput{Name: "request", Labels: map[string]any{"team": 42}}
		}},
		{"oversized label value", func(in *model.SelfSubjectAccessReviewInput) {
			in.Metadata = &model.ObjectMetaInput{Name: "request", Labels: map[string]any{"team": strings.Repeat("x", 64)}}
		}},
		{"non-string annotation", func(in *model.SelfSubjectAccessReviewInput) {
			in.Metadata = &model.ObjectMetaInput{Name: "request", Annotations: map[string]any{"note": false}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, provider, directory, store := selfContractFixture(t)
			invalid := selfContractInput()
			tc.change(invalid)
			ctx := graphql.WithResponseContext(t.Context(), graphql.DefaultErrorPresenter, graphql.DefaultRecover)
			ctx = auth.ContextWithPrincipal(ctx, selfReviewIngress(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))
			_, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{selfContractInput(), invalid})
			var gqlErr *gqlerror.Error
			require.ErrorAs(t, err, &gqlErr)
			require.Equal(t, "BAD_USER_INPUT", gqlErr.Extensions["code"])
			require.Zero(t, directory.calls, "validation must precede directory enrichment")
			require.Zero(t, provider.capabilityCalls, "validation must precede provider checks")
			require.Zero(t, provider.beginCalls, "validation must precede provider evaluation")
			require.Zero(t, provider.pinCalls, "validation must precede capture")
			require.Zero(t, store.namespaceReads, "validation must precede target lookup")
		})
	}
}

func TestSelfReviewDirectValidationAllowsEmptyMetadataName(t *testing.T) {
	root, provider, directory, store := selfContractFixture(t)
	input := selfContractInput()
	input.Metadata = &model.ObjectMetaInput{Namespace: new("shop")}
	ctx := graphql.WithResponseContext(t.Context(), graphql.DefaultErrorPresenter, graphql.DefaultRecover)
	ctx = auth.ContextWithPrincipal(ctx, selfReviewIngress(t, root, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}))

	results, err := root.selfAccessReviews(ctx, []*model.SelfSubjectAccessReviewInput{input})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Positive(t, directory.calls)
	require.Positive(t, provider.capabilityCalls)
	require.Equal(t, 1, provider.beginCalls)
	require.Positive(t, store.namespaceReads)
}

func TestSelfReviewHTTPEnvelopeDefaultsAndInvalidInputs(t *testing.T) {
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"}}
	for _, tc := range []struct {
		name    string
		fields  map[string]any
		invalid bool
	}{
		{"omitted defaults", nil, false},
		{"explicit envelope", map[string]any{"apiVersion": accessReviewAPIVersion, "kind": "SelfSubjectAccessReview", "metadata": map[string]any{"name": "request", "namespace": "shop", "labels": map[string]any{"team": "store"}}}, false},
		{"metadata without request name", map[string]any{"metadata": map[string]any{"name": "", "namespace": "shop"}}, false},
		{"wrong version", map[string]any{"apiVersion": "wrong"}, true},
		{"wrong kind", map[string]any{"kind": "SubjectAccessReview"}, true},
		{"resource version", map[string]any{"metadata": map[string]any{"name": "request", "resourceVersion": "1"}}, true},
		{"invalid label", map[string]any{"metadata": map[string]any{"name": "request", "labels": map[string]any{"team": 42}}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, provider, directory, store := selfContractFixture(t)
			input := map[string]any{"spec": map[string]any{"action": "product.list", "target": map[string]any{"inNamespace": map[string]any{"name": "shop"}}}}
			for key, value := range tc.fields {
				input[key] = value
			}
			data, errs := selfReviewGraphQLRequest(t, root, principal, []any{input})
			if tc.invalid {
				require.Len(t, errs, 1)
				require.Equal(t, "BAD_USER_INPUT", errs[0]["extensions"].(map[string]any)["code"])
				require.Zero(t, directory.calls)
				require.Zero(t, provider.capabilityCalls)
				require.Zero(t, provider.beginCalls)
				require.Zero(t, provider.pinCalls)
				require.Zero(t, store.namespaceReads)
				return
			}
			require.Empty(t, errs)
			review := data["me"].(map[string]any)["selfAccessReviews"].([]any)[0].(map[string]any)
			require.Equal(t, accessReviewAPIVersion, review["apiVersion"])
			require.Equal(t, "SelfSubjectAccessReview", review["kind"])
			require.Positive(t, directory.calls)
			require.Positive(t, provider.capabilityCalls)
			require.Equal(t, 1, provider.beginCalls)
			require.Positive(t, store.namespaceReads)
		})
	}
}
