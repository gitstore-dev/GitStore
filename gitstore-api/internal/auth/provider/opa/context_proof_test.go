// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package opa

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestCreateContextProofUsesAuthoritativeOPAInputs(t *testing.T) {
	engine, err := NewEngine(t.Context())
	require.NoError(t, err)
	create := func(conditions ...rbac.Condition) rbac.Rule {
		return rbac.Rule{Resources: []string{"product"}, Verbs: []string{"create"}, When: conditions}
	}
	owner := rbac.Condition{Token: "owner"}
	visibility := rbac.Condition{Attr: "visibility", Op: "eq", Value: new("public")}
	named := create()
	named.ResourceNames = []string{"widget"}
	for _, tc := range []struct {
		name    string
		rules   []rbac.Rule
		owner   string
		subject string
		cluster bool
		allow   bool
		unknown bool
	}{
		{name: "no candidates"},
		{name: "different action", rules: []rbac.Rule{{Resources: []string{"product"}, Verbs: []string{"read"}}}},
		{name: "different resource", rules: []rbac.Rule{{Resources: []string{"productVariant"}, Verbs: []string{"create"}}}},
		{name: "different subject", rules: []rbac.Rule{create()}, subject: "bob"},
		{name: "namespace unconditional", rules: []rbac.Rule{create()}, allow: true},
		{name: "cluster unconditional", rules: []rbac.Rule{create()}, cluster: true, allow: true},
		{name: "known owner true", rules: []rbac.Rule{create(owner)}, owner: "alice", allow: true},
		{name: "known owner false", rules: []rbac.Rule{create(owner)}, owner: "bob"},
		{name: "known absent owner", rules: []rbac.Rule{create(owner)}},
		{name: "unknown visibility", rules: []rbac.Rule{create(visibility)}, unknown: true},
		{name: "unknown name", rules: []rbac.Rule{named}, unknown: true},
		{name: "known namespace true", rules: []rbac.Rule{create(rbac.Condition{Attr: "namespace", Op: "eq", Value: new("shop")})}, allow: true},
		{name: "known namespace false", rules: []rbac.Rule{create(rbac.Condition{Attr: "namespace", Op: "eq", Value: new("other")})}},
		{name: "owner true visibility unknown", rules: []rbac.Rule{create(owner, visibility)}, owner: "alice", unknown: true},
		{name: "owner false visibility unknown", rules: []rbac.Rule{create(owner, visibility)}, owner: "bob"},
		{name: "mixed conditional and unconditional witnesses", rules: []rbac.Rule{create(visibility), create(owner), create()}, owner: "alice", allow: true},
		{name: "false owner and possible named witness", rules: []rbac.Rule{create(owner), named}, owner: "bob", unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, namespace := coverageFixture(t, tc.cluster, tc.rules)
			subject := tc.subject
			if subject == "" {
				subject = "alice"
			}
			principal := &auth.Principal{Subject: subject, AuthMethod: "static-users"}
			resource := auth.ResourceContext{Kind: "product", OwnerSub: tc.owner, Attrs: map[string]any{"namespace": "shop"}}
			proof, err := engine.evaluate(t.Context(), cluster, namespace, principal, "product.create", resource, true)
			if tc.unknown {
				require.ErrorIs(t, err, auth.ErrSelfReviewContextRequired)
				require.NotEqual(t, auth.OutcomeAllow, proof.Outcome)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.allow, proof.Outcome == auth.OutcomeAllow)
				require.Len(t, proof.PolicyDigest, 64)
			}
			// Actual evaluations use the same rules and inputs. Every definitive
			// proof must survive materially different missing proposal fields.
			outcomes := map[auth.Outcome]bool{}
			for _, proposal := range []struct{ name, visibility, tier string }{
				{"widget", "public", "USER"}, {"other", "private", "ORGANIZATION"}, {"", "", ""},
			} {
				resource.Name = proposal.name
				resource.Attrs["visibility"], resource.Attrs["tier"] = proposal.visibility, proposal.tier
				decision, actualErr := engine.Evaluate(t.Context(), cluster, namespace, principal, "product.create", resource)
				require.NoError(t, actualErr)
				outcomes[decision.Outcome] = true
				if !tc.unknown {
					require.Equal(t, proof.Outcome, decision.Outcome)
				}
				again, proofErr := engine.evaluate(t.Context(), cluster, namespace, principal, "product.create", resource, true)
				if tc.unknown {
					require.ErrorIs(t, proofErr, auth.ErrSelfReviewContextRequired)
				} else {
					require.NoError(t, proofErr)
					require.Equal(t, proof.Outcome, again.Outcome)
				}
			}
			if tc.unknown {
				require.Len(t, outcomes, 2, "unknown proposal facts actually change enforcement")
			}
		})
	}
}

func TestCreateContextProofCombinesClusterAndNamespaceWitnesses(t *testing.T) {
	engine, err := NewEngine(t.Context())
	require.NoError(t, err)
	conditional := rbac.Rule{Resources: []string{"product"}, Verbs: []string{"create"}, When: []rbac.Condition{{Attr: "visibility", Op: "eq", Value: new("public")}}}
	unconditional := rbac.Rule{Resources: []string{"product"}, Verbs: []string{"create"}}
	for _, clusterUniversal := range []bool{false, true} {
		clusterRule, namespaceRule := conditional, unconditional
		if clusterUniversal {
			clusterRule, namespaceRule = unconditional, conditional
		}
		cluster, _ := coverageFixture(t, true, []rbac.Rule{clusterRule})
		_, namespace := coverageFixture(t, false, []rbac.Rule{namespaceRule})
		principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
		resource := auth.ResourceContext{Kind: "product", Attrs: map[string]any{"namespace": "shop"}}
		proof, err := engine.evaluate(t.Context(), cluster, namespace, principal, "product.create", resource, true)
		require.NoError(t, err)
		require.Equal(t, auth.OutcomeAllow, proof.Outcome)
	}
}

func TestNamespaceCreateProofKeepsProposalUnknownAndClusterScope(t *testing.T) {
	engine, err := NewEngine(t.Context())
	require.NoError(t, err)
	for _, tc := range []struct {
		name    string
		rules   []rbac.Rule
		allow   bool
		unknown bool
	}{
		{name: "no candidate"},
		{name: "unconditional", rules: []rbac.Rule{{Resources: []string{"namespace"}, Verbs: []string{"create"}}}, allow: true},
		{name: "tier unknown", rules: []rbac.Rule{{Resources: []string{"namespace"}, Verbs: []string{"create"}, When: []rbac.Condition{{Attr: "tier", Op: "eq", Value: new("USER")}}}}, unknown: true},
		{name: "owner unknown", rules: []rbac.Rule{{Resources: []string{"namespace"}, Verbs: []string{"create"}, When: []rbac.Condition{{Token: "owner"}}}}, unknown: true},
		{name: "username needs name", rules: []rbac.Rule{{Resources: []string{"namespace"}, Verbs: []string{"create"}, When: []rbac.Condition{{Token: "subjectUsername"}}}}, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster, namespace := coverageFixture(t, true, tc.rules)
			principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users", Username: "alice", ProfileKind: auth.ProfileStaff}
			resource := auth.ResourceContext{Kind: "namespace", Name: "alice", OwnerSub: "alice", Attrs: map[string]any{"tier": "USER"}}
			proof, err := engine.evaluate(t.Context(), cluster, nil, principal, "namespace.create", resource, true)
			if tc.unknown {
				require.ErrorIs(t, err, auth.ErrSelfReviewContextRequired)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.allow, proof.Outcome == auth.OutcomeAllow)
			}
			_, err = engine.evaluate(t.Context(), cluster, namespace, principal, "namespace.create", resource, true)
			require.ErrorIs(t, err, ErrUnavailable)
		})
	}
}

func TestContextProofBindingIdentityLifecycleAndSubjectSpecificity(t *testing.T) {
	engine, err := NewEngine(t.Context())
	require.NoError(t, err)
	for _, mode := range []string{"renamed role", "deleted binding", "deleted role", "group subject", "service account subject", "inactive namespace", "wrong namespace"} {
		t.Run(mode, func(t *testing.T) {
			tier := Tier{ID: testUID("shop"), Namespace: "shop", Active: true}
			role := &rbac.Resource{APIVersion: rbac.APIVersion, Kind: rbac.Role, NamespaceUID: tier.ID,
				Metadata: rbac.Metadata{Name: "creator", Namespace: "shop", UID: testUID("creator")},
				Spec:     json.RawMessage(`{"rules":[{"resources":["product"],"verbs":["create"]}]}`)}
			subject := rbac.Subject{Kind: "User", Name: "alice"}
			principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
			if mode == "group subject" {
				subject.Kind = "Group" // Same text as the username must not match.
			}
			if mode == "service account subject" {
				subject.Kind = "ServiceAccount"
				principal = &auth.Principal{Subject: "system:serviceaccount:alice", ServiceAccountUID: testUID("sa"), AuthMethod: "serviceaccount-jwt"}
			}
			spec, err := json.Marshal(rbac.BindingSpec{RoleRef: rbac.RoleRef{Kind: rbac.Role, Name: "creator"}, Subjects: []rbac.Subject{subject}})
			require.NoError(t, err)
			binding := &rbac.Resource{APIVersion: rbac.APIVersion, Kind: rbac.RoleBinding, NamespaceUID: tier.ID,
				Metadata: rbac.Metadata{Name: "binding", Namespace: "shop", UID: testUID("binding")}, Spec: spec,
				Status: json.RawMessage(`{"resolved":{"roleRef":{"uid":"` + role.Metadata.UID + `"}}}`)}
			now := time.Now()
			switch mode {
			case "renamed role":
				role.Metadata.Name = "renamed"
			case "deleted binding":
				binding.Metadata.DeletionTimestamp = &now
			case "deleted role":
				role.Metadata.DeletionTimestamp = &now
			case "inactive namespace":
				tier.Active = false
			}
			tier.Resources = []*rbac.Resource{role, binding}
			namespace, err := Translate(tier)
			require.NoError(t, err)
			cluster, err := Translate(Tier{ID: rbac.ClusterTierID, Active: true})
			require.NoError(t, err)
			resource := auth.ResourceContext{Kind: "product", Attrs: map[string]any{"namespace": "shop"}}
			if mode == "wrong namespace" {
				resource.Attrs["namespace"] = "other"
			}
			proof, err := engine.evaluate(t.Context(), cluster, namespace, principal, "product.create", resource, true)
			if mode == "inactive namespace" || mode == "wrong namespace" {
				require.ErrorIs(t, err, ErrUnavailable)
				return
			}
			require.NoError(t, err)
			require.Equal(t, mode == "service account subject", proof.Outcome == auth.OutcomeAllow)
			if mode == "group subject" {
				principal.Groups = []string{"alice"}
				proof, err = engine.evaluate(t.Context(), cluster, namespace, principal, "product.create", resource, true)
				require.NoError(t, err)
				require.Equal(t, auth.OutcomeAllow, proof.Outcome)
			}
		})
	}
}

func TestPinnedContextProofRetainsEvidenceAndFailsClosed(t *testing.T) {
	engine, err := NewEngine(t.Context())
	require.NoError(t, err)
	cluster, namespace := coverageFixture(t, false, []rbac.Rule{{Resources: []string{"product"}, Verbs: []string{"create"}, When: []rbac.Condition{{Token: "owner"}}}})
	pin := &pinnedEvaluation{engine: engine, cluster: cluster, namespace: namespace, snapshot: auth.AuthorizationSnapshot{Loaded: true, Digest: "captured"}}
	var provider auth.AuthorizationContextProofProvider = pin
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:masters"}}
	resource := auth.ResourceContext{Kind: "product", OwnerSub: "alice", Attrs: map[string]any{"namespace": "shop"}}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			decision, err := provider.AuthorizeWithoutProposal(t.Context(), principal, "product.create", resource)
			if err != nil || decision.Outcome != auth.OutcomeAllow || decision.PolicyDigest != "captured" || decision.AuthorizationSnapshot == nil {
				t.Errorf("pinned proof: %v, %v", decision, err)
			}

		})
	}
	wg.Wait()
	_, err = provider.AuthorizeWithoutProposal(t.Context(), principal, "product.read", resource)
	require.ErrorIs(t, err, auth.ErrNotSupported)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = provider.AuthorizeWithoutProposal(ctx, principal, "product.create", resource)
	require.ErrorIs(t, err, ErrUnavailable)
	_, err = provider.AuthorizeWithoutProposal(t.Context(), nil, "product.create", resource)
	require.NoError(t, err) // Identical invalid-identity DENY semantics to enforcement.
	pin.Close()
	_, err = provider.AuthorizeWithoutProposal(t.Context(), principal, "product.create", resource)
	require.ErrorIs(t, err, ErrUnavailable)
}

func TestProviderAndLoggerExposeCapturedContextProof(t *testing.T) {
	provider, err := NewProvider(t.Context())
	require.NoError(t, err)
	t.Cleanup(provider.Close)
	model := auth.AuthorizationModel{
		ModelVersion: rbac.ModelVersion,
		Cluster:      servingTier(t, rbac.ClusterTierID, "", 1, false),
	}
	require.NoError(t, provider.PublishTier(t.Context(), model.Cluster))
	reserved := provider.MemoryUsage().Reserved
	namespace := servingTier(t, testUID("shop"), "shop", 1, true)
	model.Namespace = &namespace
	logger := auth.NewDecisionLogger(provider, zap.NewNop())
	for _, capture := range []auth.AuthorizationPinProvider{provider, logger} {
		pin, err := capture.PinAuthorization(t.Context(), model)
		require.NoError(t, err)
		proofProvider, ok := pin.(auth.AuthorizationContextProofProvider)
		require.True(t, ok)
		principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users"}
		resource := auth.ResourceContext{Kind: "product", OwnerSub: "alice", Attrs: map[string]any{"namespace": "shop"}}
		proof, err := proofProvider.AuthorizeWithoutProposal(t.Context(), principal, "product.create", resource)
		require.NoError(t, err)
		require.Equal(t, auth.OutcomeDeny, proof.Outcome)
		snapshot, ok := pin.AuthorizationSnapshot()
		require.True(t, ok)
		require.Equal(t, snapshot.Digest, proof.PolicyDigest)
		require.Equal(t, snapshot, *proof.AuthorizationSnapshot)
		pin.Close()
		_, err = proofProvider.AuthorizeWithoutProposal(t.Context(), principal, "product.create", resource)
		require.ErrorIs(t, err, ErrUnavailable)
	}
	require.Equal(t, reserved, provider.MemoryUsage().Reserved)
}
