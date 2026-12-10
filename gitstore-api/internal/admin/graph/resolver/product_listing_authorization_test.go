// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"encoding/json"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestProductListingAuthorizationIsNamespaceScoped(t *testing.T) {
	builtins, err := rbac.ReleaseBuiltins()
	require.NoError(t, err)
	cluster, err := opa.Translate(opa.Tier{ID: rbac.ClusterTierID, Active: true, Builtins: builtins})
	require.NoError(t, err)
	engine, err := opa.NewEngine(t.Context())
	require.NoError(t, err)
	role, err := builtins.Get(rbac.ClusterRole, "view")
	require.NoError(t, err)

	namespaceUID := uuid.NewString()
	spec, err := json.Marshal(rbac.BindingSpec{
		RoleRef:  rbac.RoleRef{Kind: rbac.ClusterRole, Name: "view"},
		Subjects: []rbac.Subject{{Kind: "User", Name: "author"}},
	})
	require.NoError(t, err)
	status, err := json.Marshal(map[string]any{"resolved": map[string]any{
		"roleRef": map[string]string{"uid": role.Metadata.UID},
	}})
	require.NoError(t, err)
	binding := &rbac.Resource{
		APIVersion: rbac.APIVersion, Kind: rbac.RoleBinding, NamespaceUID: namespaceUID,
		Metadata: rbac.Metadata{Name: "product-view", Namespace: "shop", UID: uuid.NewString()},
		Spec:     spec, Status: status,
	}
	shop, err := opa.Translate(opa.Tier{ID: namespaceUID, Namespace: "shop", Active: true, Resources: []*rbac.Resource{binding}})
	require.NoError(t, err)
	other, err := opa.Translate(opa.Tier{ID: uuid.NewString(), Namespace: "other", Active: true})
	require.NoError(t, err)
	author := &auth.Principal{Subject: "author", AuthMethod: "static-users"}

	for _, test := range []struct {
		name        string
		tier        *opa.Translation
		namespace   string
		allow       bool
		unavailable bool
	}{
		{name: "authorized namespace", tier: shop, namespace: "shop", allow: true},
		{name: "cross namespace through authorized tier", tier: shop, namespace: "other", unavailable: true},
		{name: "unbound namespace", tier: other, namespace: "other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			decision, err := engine.Evaluate(t.Context(), cluster, test.tier, author, auth.ActionProductList,
				auth.ResourceContext{Kind: "product", Attrs: map[string]any{"namespace": test.namespace}})
			if test.unavailable {
				require.Error(t, err)
				require.NotContains(t, err.Error(), namespaceUID)
				require.NotContains(t, err.Error(), "shop")
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.allow, decision.Outcome == auth.OutcomeAllow)
		})
	}
}
