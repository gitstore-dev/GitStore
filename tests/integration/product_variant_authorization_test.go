// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package integration

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The in-process harness (memdb, static users, namespace-owner AuthZ provider)
// proves the owner/denied boundary of the Admin ProductVariant surface in two
// namespaces. Its test AuthZ provider only keys on resource owner, so it cannot
// express status/purge grants, revocation or expiry; those run against an owned
// native-RBAC deployment (TestProductVariantAuthorizationNativeRBAC).

const variantAuthSelection = `id metadata { namespace name resourceVersion } status { observedGeneration }`

func variantAuthCreate(h *namespaceContractHarness, token, namespace, name, product string) gqlResponse {
	return h.gqlWithToken(token, `
		mutation($namespace: String!, $name: String!, $product: String!) {
			createProductVariant(input: {
				metadata: {namespace: $namespace, name: $name}
				spec: {title: "Authorization variant", sku: $name, productRef: {name: $product}}
			}) { productVariant { `+variantAuthSelection+` } }
		}`, map[string]any{"namespace": namespace, "name": name, "product": product})
}

func variantAuthID(t *testing.T, response gqlResponse) (id, version string) {
	t.Helper()
	require.Empty(t, response.Errors, namespaceContractErrors(response.Errors))
	var data struct {
		Create struct {
			Variant struct {
				ID       string `json:"id"`
				Metadata struct {
					ResourceVersion string `json:"resourceVersion"`
				} `json:"metadata"`
			} `json:"productVariant"`
		} `json:"createProductVariant"`
	}
	require.NoError(t, json.Unmarshal(response.Data, &data))
	require.NotEmpty(t, data.Create.Variant.ID)
	return data.Create.Variant.ID, data.Create.Variant.Metadata.ResourceVersion
}

func variantAuthCode(response gqlResponse) string {
	text := namespaceContractErrors(response.Errors)
	for _, code := range []string{"FORBIDDEN", "NOT_FOUND", "UNAUTHENTICATED"} {
		if strings.Contains(text, `"code":"`+code+`"`) {
			return code
		}
	}
	return text
}

func TestProductVariantAuthorization_TwoNamespaceOwnerIsolation(t *testing.T) {
	h := newNamespaceContractHarness(t)
	aliceToken := namespaceContractLogin(t, h, "alice", "admin123")
	bobToken := namespaceContractLogin(t, h, "bob", "admin123")
	createNamespaceAsUser(t, h, aliceToken, "alice")
	createNamespaceAsUser(t, h, bobToken, "bob")
	t.Cleanup(func() {
		h.cleanupNamespace("alice")
		h.cleanupNamespace("bob")
	})
	aliceProduct, bobProduct := uniqueName("auth-p-alice"), uniqueName("auth-p-bob")
	createProductAsUser(t, h, aliceToken, "alice", aliceProduct)
	createProductAsUser(t, h, bobToken, "bob", bobProduct)

	aliceVariant, bobVariant := uniqueName("auth-v-alice"), uniqueName("auth-v-bob")
	aliceID, _ := variantAuthID(t, variantAuthCreate(h, aliceToken, "alice", aliceVariant, aliceProduct))
	bobID, _ := variantAuthID(t, variantAuthCreate(h, bobToken, "bob", bobVariant, bobProduct))

	t.Run("owners_read_author_and_list_their_own", func(t *testing.T) {
		for _, tc := range []struct{ token, ns, name, id string }{
			{aliceToken, "alice", aliceVariant, aliceID}, {bobToken, "bob", bobVariant, bobID},
		} {
			byName := h.gqlWithToken(tc.token, `query($n: String!, $m: String!) {
				productVariant(by: {namespacePath: {namespace: $n, name: $m}}) { id } }`,
				map[string]any{"n": tc.ns, "m": tc.name})
			require.Empty(t, byName.Errors, namespaceContractErrors(byName.Errors))
			byID := h.gqlWithToken(tc.token, `query($id: ID!) { productVariant(by: {id: $id}) { id } }`, map[string]any{"id": tc.id})
			require.Empty(t, byID.Errors, namespaceContractErrors(byID.Errors))
			list := h.gqlWithToken(tc.token, `query($n: String!) {
				productVariants(namespace: $n, first: 10) { edges { node { id } } } }`, map[string]any{"n": tc.ns})
			require.Empty(t, list.Errors, namespaceContractErrors(list.Errors))
			assert.Contains(t, string(list.Data), tc.id)
		}
	})

	// A denied caller must not receive content, names or IDs. Whether a denied
	// read is indistinguishable from an absent one is a known platform gap, see
	// TestProductVariantAuthorization_KnownGapDeniedReadDisclosesExistence.
	t.Run("denied_reads_hide_content", func(t *testing.T) {
		query := `query($n: String!, $m: String!) {
			productVariant(by: {namespacePath: {namespace: $n, name: $m}}) { id } }`
		existing := h.gqlWithToken(bobToken, query, map[string]any{"n": "alice", "m": aliceVariant})
		require.NotEmpty(t, existing.Errors)
		assert.NotContains(t, namespaceContractErrors(existing.Errors), aliceVariant)
		assert.NotContains(t, namespaceContractErrors(existing.Errors), aliceID)

		list := h.gqlWithToken(bobToken, `query($n: String!) {
			productVariants(namespace: $n, first: 10) { edges { cursor node { id } } } }`, map[string]any{"n": "alice"})
		require.NotEmpty(t, list.Errors)
		assert.Equal(t, "FORBIDDEN", variantAuthCode(list))
		assert.NotContains(t, string(list.Data), aliceID)

		byID := h.gqlWithToken(bobToken, `query($id: ID!) { productVariant(by: {id: $id}) { id } }`, map[string]any{"id": aliceID})
		require.NotEmpty(t, byID.Errors)
		assert.NotContains(t, namespaceContractErrors(byID.Errors), aliceVariant)

		// A forged cursor must not be distinguishable from a real one.
		cursor := h.gqlWithToken(bobToken, `query($n: String!) {
			productVariants(namespace: $n, first: 1, after: "bm90LWEtcmVhbC1jdXJzb3I") { edges { cursor } } }`,
			map[string]any{"n": "alice"})
		assert.Equal(t, "FORBIDDEN", variantAuthCode(cursor))
	})

	t.Run("denied_writes", func(t *testing.T) {
		create := variantAuthCreate(h, bobToken, "alice", uniqueName("auth-v-intruder"), aliceProduct)
		require.NotEmpty(t, create.Errors)
		assert.Equal(t, "FORBIDDEN", variantAuthCode(create))

		update := h.gqlWithToken(bobToken, `mutation($n: String!, $m: String!, $p: String!) {
			updateProductVariant(input: {
				metadata: {namespace: $n, name: $m}
				spec: {title: "hijacked", productRef: {name: $p}}
			}) { productVariant { id } } }`, map[string]any{"n": "alice", "m": aliceVariant, "p": aliceProduct})
		require.NotEmpty(t, update.Errors)
		assert.Equal(t, "FORBIDDEN", variantAuthCode(update))

		del := h.gqlWithToken(bobToken, `mutation($id: ID!) { deleteProductVariant(input: {id: $id}) { outcome } }`,
			map[string]any{"id": aliceID})
		require.NotEmpty(t, del.Errors)
		assert.Equal(t, "FORBIDDEN", variantAuthCode(del))

		// The owner still sees the untouched variant.
		still := h.gqlWithToken(aliceToken, `query($id: ID!) { productVariant(by: {id: $id}) { id spec { title } } }`,
			map[string]any{"id": aliceID})
		require.Empty(t, still.Errors, namespaceContractErrors(still.Errors))
		assert.NotContains(t, string(still.Data), "hijacked")
	})

	t.Run("unauthenticated_and_invalid_credentials_are_denied", func(t *testing.T) {
		query := `query($id: ID!) { productVariant(by: {id: $id}) { id } }`
		anon := h.gqlAnonymous(query, map[string]any{"id": aliceID})
		require.NotEmpty(t, anon.Errors)
		assert.NotContains(t, namespaceContractErrors(anon.Errors), aliceVariant)
		invalid := h.gqlWithToken("not-a-valid-token", query, map[string]any{"id": aliceID})
		assert.True(t, invalid.Status == 401 || len(invalid.Errors) > 0, "an invalid token must not read a variant")
		assert.NotContains(t, string(invalid.Data), aliceID)
	})

	t.Run("administrator_reads_both_namespaces", func(t *testing.T) {
		for _, id := range []string{aliceID, bobID} {
			response := h.gql(`query($id: ID!) { productVariant(by: {id: $id}) { id } }`, map[string]any{"id": id})
			require.Empty(t, response.Errors, namespaceContractErrors(response.Errors))
		}
	})
}

// TestProductVariantAuthorization_KnownGapDeniedReadDisclosesExistence records
// a pre-existing platform behaviour that is not fixed here: the Admin field
// authorizer (gitstore-api/internal/middleware/security/graphql.go, lines
// 1312-1330) loads the resource before authorizing, so a denied by-name read of
// an existing ProductVariant, Collection, Product or Namespace returns FORBIDDEN
// while an absent one returns NOT_FOUND. Remove the skip once the authorizer
// checks before it loads and assert that both codes are equal.
func TestProductVariantAuthorization_KnownGapDeniedReadDisclosesExistence(t *testing.T) {
	t.Skip("known gap: denied by-name read of an existing resource returns FORBIDDEN, an absent one NOT_FOUND (middleware/security/graphql.go:1312-1330)")
}

// TestProductVariantAuthorization_StorefrontBoundary verifies the checked-in
// Storefront contract exposes no variant management surface or Admin IDs.
func TestProductVariantAuthorization_StorefrontSchemaHasNoVariantSurface(t *testing.T) {
	body, err := os.ReadFile("../../shared/schemas/storefront/schema.graphqls")
	require.NoError(t, err)
	schema := strings.ToLower(string(body))
	for _, forbidden := range []string{"variant", "mutation", "subscription", "resourceversion", "finalizer", "ownerreference", "status", "purge", "deletiontimestamp"} {
		assert.NotContains(t, schema, forbidden, "Storefront must not expose %q", forbidden)
	}
}

// TestProductVariantAuthorization_StorefrontEndpointRejectsAdminIDs targets a
// running Storefront endpoint (STOREFRONT_TEST_URL, e.g. http://127.0.0.1:8081)
// and an Admin variant ID (PRODUCT_VARIANT_AUTH_ADMIN_ID). It is skipped
// unless both are provided.
func TestProductVariantAuthorization_StorefrontEndpointRejectsAdminIDs(t *testing.T) {
	base, id := os.Getenv("STOREFRONT_TEST_URL"), os.Getenv("PRODUCT_VARIANT_AUTH_ADMIN_ID")
	if base == "" || id == "" {
		t.Skip("set STOREFRONT_TEST_URL and PRODUCT_VARIANT_AUTH_ADMIN_ID to probe a running Storefront")
	}
	absent := gqlQueryWithURL(t, base, "", `query($id: ID!) { node(id: $id) { id } }`, map[string]any{"id": id})
	unknown := gqlQueryWithURL(t, base, "", `query($id: ID!) { node(id: $id) { id } }`, map[string]any{"id": "bm90LWEtcmVhbC1pZA"})
	assert.Equal(t, unknown.Status, absent.Status, "an Admin ID must be indistinguishable from an unknown ID")
	assert.Equal(t, namespaceContractErrors(unknown.Errors), namespaceContractErrors(absent.Errors))
	assert.NotContains(t, string(absent.Data), id)
	for _, field := range []string{"productVariant", "productVariants", "watchProductVariants"} {
		response := gqlQueryWithURL(t, base, "", `{ `+field+` { id } }`, nil)
		require.NotEmpty(t, response.Errors, field)
		// The query must fail GraphQL validation because the field is unknown,
		// not for an unrelated reason.
		assert.Contains(t, namespaceContractErrors(response.Errors), "Cannot query field", field)
		assert.NotContains(t, string(response.Data), `"id"`, field)
	}
}

// TestProductVariantAuthorizationNativeRBAC exercises native Git-backed RBAC on
// an owned two-API deployment: reader (view), author (edit), a second
// namespace, typed revocation and an expired credential. It is skipped unless
// the owned-deployment variables of TestRBACNativeRuntimeGrantRevoke are set
// (RBAC_TEST_RUN=1, RBAC_TEST_OWNED_DEPLOYMENT=1, RBAC_TEST_API_A/B,
// RBAC_TEST_GIT_URL, RBAC_TEST_NAMESPACE, RBAC_TEST_TOKEN_FILE,
// RBAC_TEST_ACTOR_TOKEN_FILE, RBAC_TEST_GROUP). RBAC_TEST_EXPIRED_TOKEN_FILE
// optionally names an already expired credential.
func TestProductVariantAuthorizationNativeRBAC(t *testing.T) {
	admin := ownedRBACNativeFixture(t)
	actor := admin
	actor.token = rbacNativeToken(t, os.Getenv("RBAC_TEST_ACTOR_TOKEN_FILE"))
	group := os.Getenv("RBAC_TEST_GROUP")
	require.NotEmpty(t, group, "the actor's trusted UserDir group is required")
	api := admin.apis[0]

	product, variant := uniqueName("auth-native-p"), uniqueName("auth-native-v")
	response := admin.query(t, api, `mutation($input: CreateProductInput!) { createProduct(input: $input) { product { id } } }`,
		map[string]any{"input": map[string]any{
			"apiVersion": "catalog.gitstore.dev/v1beta1", "kind": "Product",
			"metadata": map[string]any{"namespace": admin.namespace, "name": product},
			"spec":     map[string]any{"title": product},
		}})
	require.Empty(t, response.Errors, namespaceContractErrors(response.Errors))
	response = admin.query(t, api, `mutation($input: CreateProductVariantInput!) {
		createProductVariant(input: $input) { productVariant { id metadata { resourceVersion } } } }`,
		map[string]any{"input": map[string]any{
			"metadata": map[string]any{"namespace": admin.namespace, "name": variant},
			"spec":     map[string]any{"title": variant, "sku": variant, "productRef": map[string]any{"name": product}},
		}})
	id, version := variantAuthID(t, response)

	read := `query($id: ID!) { productVariant(by: {id: $id}) { id } }`
	list := `query($n: String!) { productVariants(namespace: $n, first: 1) { edges { node { id } } } }`
	update := `mutation($input: UpdateProductVariantInput!) { updateProductVariant(input: $input) { productVariant { id } } }`
	updateInput := map[string]any{"input": map[string]any{
		"metadata": map[string]any{"namespace": admin.namespace, "name": variant},
		"spec":     map[string]any{"title": "authored", "productRef": map[string]any{"name": product}},
	}}
	status := `mutation($input: UpdateProductVariantStatusInput!) { updateProductVariantStatus(input: $input) { productVariant { id } } }`
	statusInput := map[string]any{"input": map[string]any{
		"id": id, "namespace": admin.namespace, "name": variant, "resourceVersion": version, "observedGeneration": 1,
	}}
	purge := `mutation($input: CompleteProductVariantDeletionInput!) { completeProductVariantDeletion(input: $input) { id } }`
	purgeInput := map[string]any{"input": map[string]any{
		"id": id, "namespace": admin.namespace, "name": variant, "resourceVersion": version,
	}}

	forbidden := func(query string, vars map[string]any, message string) {
		for _, a := range admin.apis {
			rbacNativeEventually(t, func() bool {
				r := actor.query(t, a, query, vars)
				return len(r.Errors) == 1 && graphqlErrorHasCode(r.Errors, "FORBIDDEN")
			}, message)
		}
	}
	allowed := func(query string, vars map[string]any, message string) {
		for _, a := range admin.apis {
			rbacNativeEventually(t, func() bool {
				return len(actor.query(t, a, query, vars).Errors) == 0
			}, message)
		}
	}
	bind := func(role string) (string, map[string]any, *string) {
		name := uniqueName("auth-native-" + role)
		binding := admin.manifest("RoleBinding", name)
		binding["spec"] = map[string]any{
			"roleRef":  map[string]any{"kind": "ClusterRole", "name": role},
			"subjects": []any{map[string]any{"kind": "Group", "name": group}},
		}
		uid := new(string)
		t.Cleanup(func() { admin.revokeBinding(t, "RoleBinding", name, binding["spec"], uid) })
		*uid = admin.create(t, "RoleBinding", binding).Metadata.UID
		return name, binding, uid
	}

	forbidden(read, map[string]any{"id": id}, "an ungranted actor must be denied reads")
	forbidden(list, map[string]any{"n": admin.namespace}, "an ungranted actor must be denied lists")

	viewName, viewBinding, viewUID := bind("view")
	allowed(read, map[string]any{"id": id}, "view must read variants")
	allowed(list, map[string]any{"n": admin.namespace}, "view must list variants")
	forbidden(update, updateInput, "view must not author variants")
	forbidden(status, statusInput, "view must not write status")
	forbidden(purge, purgeInput, "view must not purge")

	admin.revokeBinding(t, "RoleBinding", viewName, viewBinding["spec"], viewUID)
	forbidden(read, map[string]any{"id": id}, "revoking view must deny reads")

	bind("edit")
	allowed(update, updateInput, "edit must author variants")
	forbidden(status, statusInput, "authoring must not imply status write")
	forbidden(purge, purgeInput, "authoring must not imply purge")

	other := uniqueName("auth-native-other")
	response = admin.query(t, api, `mutation($input: CreateNamespaceInput!) { createNamespace(input: $input) { namespace { metadata { uid } } } }`,
		map[string]any{"input": map[string]any{
			"apiVersion": "gitstore.dev/v1beta1", "kind": "Namespace",
			"metadata": map[string]any{"name": other},
			"spec":     map[string]any{"title": other, "tier": "ORGANIZATION"},
		}})
	require.Empty(t, response.Errors, namespaceContractErrors(response.Errors))
	forbidden(list, map[string]any{"n": other}, "a namespace-scoped grant must not cross namespaces")

	if path := os.Getenv("RBAC_TEST_EXPIRED_TOKEN_FILE"); path != "" {
		expired := admin
		expired.token = rbacNativeToken(t, path)
		for _, a := range admin.apis {
			r := expired.query(t, a, read, map[string]any{"id": id})
			require.NotEmpty(t, r.Errors, "an expired credential must not read variants")
			assert.NotContains(t, string(r.Data), id)
		}
	}
}
