// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/rbaclocal"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductVariantLifecycleAuthorizationSeparatesCapabilities(t *testing.T) {
	for _, grant := range []struct{ action, resource, verb string }{
		{"productVariant.status.write", "productVariant/status", "write"},
		{"productVariant.purge", "productVariant", "purge"},
	} {
		definition, ok := auth.LookupAction(grant.action)
		require.True(t, ok, grant.action)
		require.Equal(t, "namespace", definition.Scope)
		projected, err := rbaclocal.ExpandActions([]string{grant.resource}, []string{grant.verb})
		require.NoError(t, err)
		require.Len(t, projected, 1)
		require.Equal(t, grant.action, projected[0].Action, "a lifecycle grant must not expand into authoring")
	}
}

func TestProductVariantLifecycleControllerAndScopedBuiltinGrants(t *testing.T) {
	builtins, err := rbac.ReleaseBuiltins()
	require.NoError(t, err)
	cluster, err := opa.Translate(opa.Tier{ID: rbac.ClusterTierID, Active: true, Builtins: builtins})
	require.NoError(t, err)
	engine, err := opa.NewEngine(t.Context())
	require.NoError(t, err)
	shop, err := opa.Translate(opa.Tier{ID: uuid.NewString(), Namespace: "shop", Active: true})
	require.NoError(t, err)
	other, err := opa.Translate(opa.Tier{ID: uuid.NewString(), Namespace: "other", Active: true})
	require.NoError(t, err)
	controller := &auth.Principal{
		Subject:           "system:serviceaccount:gitstore-controller-manager",
		ServiceAccountUID: uuid.NewString(), AuthMethod: "serviceaccount-jwt",
	}
	for _, action := range []struct {
		name  string
		allow bool
	}{
		{"productVariant.read", true}, {"productVariant.list", true}, {"productVariant.watch", true},
		{"productVariant.status.write", true}, {"productVariant.purge", true},
		{"productVariant.create", false}, {"productVariant.update", false}, {"productVariant.delete", false},
		{"productVariant.transfer", false},
	} {
		decision, err := engine.Evaluate(t.Context(), cluster, shop, controller, action.name,
			auth.ResourceContext{Kind: "productVariant", Name: "offering", Attrs: map[string]any{"namespace": "shop"}})
		require.NoError(t, err)
		require.Equal(t, action.allow, decision.Outcome == auth.OutcomeAllow, action.name)
	}
	for _, roleName := range []string{"view", "edit", "admin"} {
		t.Run(roleName, func(t *testing.T) {
			role, err := builtins.Get(rbac.ClusterRole, roleName)
			require.NoError(t, err)
			namespaceUID := uuid.NewString()
			spec, err := json.Marshal(rbac.BindingSpec{
				RoleRef:  rbac.RoleRef{Kind: rbac.ClusterRole, Name: roleName},
				Subjects: []rbac.Subject{{Kind: "User", Name: "author"}},
			})
			require.NoError(t, err)
			status, err := json.Marshal(map[string]any{"resolved": map[string]any{"roleRef": map[string]string{"uid": role.Metadata.UID}}})
			require.NoError(t, err)
			binding := &rbac.Resource{
				APIVersion: rbac.APIVersion, Kind: rbac.RoleBinding, NamespaceUID: namespaceUID,
				Metadata: rbac.Metadata{Name: "author-access", Namespace: "shop", UID: uuid.NewString()},
				Spec:     spec, Status: status,
			}
			namespace, err := opa.Translate(opa.Tier{ID: namespaceUID, Namespace: "shop", Active: true, Resources: []*rbac.Resource{binding}})
			require.NoError(t, err)
			for _, action := range []string{"productVariant.read", "productVariant.management.read", "productVariant.status.write", "productVariant.purge"} {
				for _, requestedNamespace := range []string{"shop", "other"} {
					tier := namespace
					if requestedNamespace == "other" {
						tier = other
					}
					decision, err := engine.Evaluate(t.Context(), cluster, tier, &auth.Principal{Subject: "author", AuthMethod: "static-users"},
						action, auth.ResourceContext{Kind: "productVariant", Name: "offering", Attrs: map[string]any{"namespace": requestedNamespace}})
					require.NoError(t, err)
					allow := requestedNamespace == "shop" && (action == "productVariant.read" || action == "productVariant.management.read" ||
						(roleName == "admin" && action == "productVariant.purge"))
					require.Equal(t, allow, decision.Outcome == auth.OutcomeAllow, roleName+" "+action+" "+requestedNamespace)
				}
			}
		})
	}
}
