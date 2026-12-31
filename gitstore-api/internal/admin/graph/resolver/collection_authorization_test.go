// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/rbaclocal"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

// The Collection authorization matrix runs the real GraphQL schema, the
// security middleware and the real resolvers against the shipped RBAC policy
// (translated by the rbac-local provider) and against the release builtins
// (translated by the OPA provider). GitStore never evaluates policy itself:
// every expectation below is a decision the provider returned.

const collectionMatrixNamespace = lifecycleNamespace

// collectionMatrixPrincipals are the identities of the matrix. They are bound
// by collectionMatrixProvider; the principals carry no authorization of their
// own.
func collectionMatrixPrincipals() map[string]*auth.Principal {
	user := func(name string) *auth.Principal {
		return &auth.Principal{Subject: name, AuthMethod: "static-users", Groups: []string{"system:authenticated"}}
	}
	return map[string]*auth.Principal{
		"anonymous":        auth.Anonymous(),
		"reader":           user("reader"),
		"author":           user("author"),
		"watcher":          user("watcher"),
		"collectionReader": user("collection-reader"),
		"admin":            user("admin"),
		"outsider":         user("outsider"),
		"controller": {
			Subject: "system:serviceaccount:gitstore-controller-manager", AuthMethod: "serviceaccount-jwt",
			ServiceAccountUID: "enrolled-uid", Groups: []string{"system:authenticated", "system:serviceaccounts"},
		},
	}
}

// collectionMatrixProvider loads the shipped policy, keeps its roles and
// replaces its bindings with the matrix identities. Two narrower roles
// separate capabilities the builtin roles bundle together.
func collectionMatrixProvider(t *testing.T) auth.AuthZProvider {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "config", "policy.yaml"))
	require.NoError(t, err)
	var policy map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &policy))
	rule := func(verbs ...string) map[string]any {
		return map[string]any{"rules": []any{map[string]any{"resources": []any{"collection"}, "verbs": verbs}}}
	}
	roles := policy["clusterRoles"].(map[string]any)
	roles["collection-watcher"] = rule("watch")
	roles["collection-reader"] = rule("read", "list")
	bind := func(namespace, role, subject string) map[string]any {
		return map[string]any{
			"namespace": namespace, "roleRef": map[string]any{"kind": "ClusterRole", "name": role},
			"subjects": []any{map[string]any{"kind": "User", "name": subject}},
		}
	}
	policy["roleBindings"] = []any{
		bind(collectionMatrixNamespace, "view", "reader"),
		bind(collectionMatrixNamespace, "edit", "author"),
		bind(collectionMatrixNamespace, "collection-watcher", "watcher"),
		bind(collectionMatrixNamespace, "collection-reader", "collection-reader"),
		bind(collectionMatrixNamespace, "admin", "admin"),
		bind("other", "edit", "outsider"),
	}
	policy["clusterRoleBindings"] = []any{map[string]any{
		"roleRef":  map[string]any{"kind": "ClusterRole", "name": "controller"},
		"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "gitstore-controller-manager"}},
	}}
	out, err := yaml.Marshal(policy)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "policy.yaml")
	require.NoError(t, os.WriteFile(path, out, 0o600))
	provider, err := rbaclocal.New(config.RBACConfig{PolicyFile: path}, zap.NewNop())
	require.NoError(t, err)
	return provider
}

// collectionMatrixFixture is a Collection with a published two-member
// evaluation, a further allocated attempt and, when terminating, a started
// foreground deletion.
type collectionMatrixFixture struct {
	env        *categoryLifecycleEnv
	root       *Resolver
	collection *datastore.Collection
	members    []string
	extra      *datastore.Product
}

func newCollectionMatrixFixture(t *testing.T, provider auth.AuthZProvider, terminating bool) *collectionMatrixFixture {
	t.Helper()
	env := newCategoryLifecycleEnv(t)
	collection := newCollectionForDeletion(t, env, "summer")
	f := &collectionMatrixFixture{env: env}
	for range 2 {
		f.members = append(f.members, seedProduct(t, env.store, collectionMatrixNamespace, "p-"+uuid.NewString()[:8]).UID)
	}
	f.extra = seedProduct(t, env.store, collectionMatrixNamespace, "p-"+uuid.NewString()[:8])
	patch := func(p datastore.CollectionStatusPatch) {
		p.ResourceVersion = collection.ResourceVersion
		updated, err := env.store.UpdateCollectionStatus(t.Context(), collection.Namespace, collection.Name, p)
		require.NoError(t, err)
		collection = updated
	}
	attempt := func(n int64) { patch(datastore.CollectionStatusPatch{MembershipAttempt: &n}) }
	attempt(1)
	_, err := env.store.(datastore.CollectionMembershipCapable).CollectionMembership().ApplyCollectionMembership(t.Context(),
		datastore.CollectionMembershipBatch{CollectionUID: collection.UID, Evaluation: 1, Add: f.members})
	require.NoError(t, err)
	patch(datastore.CollectionStatusPatch{
		Resolved:   &datastore.CollectionResolvedStatus{MemberCount: 2, Evaluation: 1},
		Conditions: []catalog.Condition{{Type: catalog.ConditionMembersResolved, Status: "True", Reason: "Evaluated"}},
	})
	attempt(2)
	if terminating {
		collection = startCollectionDeletion(t, env, collection)
	}
	f.collection = collection
	f.root = env.mut.Resolver
	f.root.clock = apiruntime.SystemClock{}
	f.root.registry = auth.NewProviderRegistry(nil, provider, nil)
	return f
}

func (f *collectionMatrixFixture) current(t *testing.T) *datastore.Collection {
	t.Helper()
	c, err := f.env.store.GetCollection(t.Context(), f.collection.UID)
	require.NoError(t, err)
	return c
}

// snapshot captures everything a denied request must leave untouched.
func (f *collectionMatrixFixture) snapshot(t *testing.T) string {
	t.Helper()
	var state struct {
		Collection *datastore.Collection
		Members    map[int64][]string
		Commits    int
		Deletes    int
	}
	if c, err := f.env.store.GetCollection(t.Context(), f.collection.UID); err == nil {
		state.Collection = c
	}
	state.Members = map[int64][]string{}
	for _, evaluation := range []int64{1, 2} {
		page, err := f.env.store.(datastore.CollectionMembershipCapable).CollectionMembership().
			ListCollectionMembership(t.Context(), f.collection.UID, evaluation, "", datastore.CollectionMembershipPageMax)
		require.NoError(t, err)
		state.Members[evaluation] = page.ProductUIDs
	}
	state.Commits, state.Deletes = f.env.git.commitCount(), len(f.env.git.deletes)
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	return string(raw)
}

func collectionMatrixRequest(t *testing.T, root *Resolver, principal *auth.Principal, query string, variables map[string]any) managedGraphQLResponse {
	t.Helper()
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	require.NoError(t, err)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: root}))
	guard := security.NewAuthorizeWithStore(root.registry, root.store, zap.NewNop())
	server.AroundOperations(guard.GraphQLAuthorizer)
	server.AroundFields(guard.GraphQLFieldAuthorizer)
	server.AroundResponses(guard.GraphQLResponseAuthorizer)
	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(auth.ContextWithPrincipal(request.Context(), principal))
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	var response managedGraphQLResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	return response
}

const (
	collectionMatrixLookup = `query($by: CollectionBy!) {
		result: collection(by: $by) { id status { resolved { memberCount evaluation } } }
	}`
	collectionMatrixNode = `query($id: ID!) {
		result: node(id: $id) { id ... on Collection { status { resolved { memberCount } } } }
	}`
	collectionMatrixList = `query($namespace: String!) {
		result: collections(namespace: $namespace, first: 10) { edges { cursor node { id status { resolved { memberCount } } } } }
	}`
	collectionMatrixProducts = `query($by: CollectionBy!, $first: Int, $after: String) {
		result: collection(by: $by) { products(first: $first, after: $after) {
			totalCount state evaluation edges { cursor node { id } } pageInfo { endCursor hasNextPage }
		} }
	}`
	collectionMatrixStatusMutation = `mutation($input: UpdateCollectionStatusInput!) {
		result: updateCollectionStatus(input: $input) { collection { id } }
	}`
	collectionMatrixMembershipMutation = `mutation($input: ApplyCollectionMembershipInput!) {
		result: applyCollectionMembership(input: $input) { rowsWritten }
	}`
)

// collectionMatrixOperation is one operation of the matrix and the identities
// the shipped policy allows to run it.
type collectionMatrixOperation struct {
	name        string
	terminating bool
	allowed     []string
	run         func(t *testing.T, f *collectionMatrixFixture, principal *auth.Principal) managedGraphQLResponse
}

func collectionMatrixOperations() []collectionMatrixOperation {
	by := func(f *collectionMatrixFixture) map[string]any {
		return map[string]any{"by": map[string]any{"namespacePath": map[string]any{"namespace": f.collection.Namespace, "name": f.collection.Name}}}
	}
	graphqlMutation := func(query string, input func(*collectionMatrixFixture) map[string]any) func(*testing.T, *collectionMatrixFixture, *auth.Principal) managedGraphQLResponse {
		return func(t *testing.T, f *collectionMatrixFixture, principal *auth.Principal) managedGraphQLResponse {
			return collectionMatrixRequest(t, f.root, principal, query, map[string]any{"input": input(f)})
		}
	}
	readers := []string{"reader", "author", "collectionReader", "controller", "admin"}
	authors := []string{"author", "admin"}
	return []collectionMatrixOperation{
		{name: "lookup", allowed: readers, run: func(t *testing.T, f *collectionMatrixFixture, p *auth.Principal) managedGraphQLResponse {
			return collectionMatrixRequest(t, f.root, p, collectionMatrixLookup, by(f))
		}},
		{name: "node", allowed: readers, run: func(t *testing.T, f *collectionMatrixFixture, p *auth.Principal) managedGraphQLResponse {
			return collectionMatrixRequest(t, f.root, p, collectionMatrixNode, map[string]any{"id": mustEncodeNodeID(nodeKindCollection, f.collection.UID)})
		}},
		{name: "list", allowed: readers, run: func(t *testing.T, f *collectionMatrixFixture, p *auth.Principal) managedGraphQLResponse {
			return collectionMatrixRequest(t, f.root, p, collectionMatrixList, map[string]any{"namespace": collectionMatrixNamespace})
		}},
		// Members need collection.read to reach the Collection and product.list
		// for the page: a parent read never grants enumeration.
		{name: "products", allowed: []string{"reader", "author", "controller", "admin"}, run: func(t *testing.T, f *collectionMatrixFixture, p *auth.Principal) managedGraphQLResponse {
			variables := by(f)
			variables["first"] = 1
			return collectionMatrixRequest(t, f.root, p, collectionMatrixProducts, variables)
		}},
		{name: "create", allowed: authors, run: graphqlMutation(collectionCreateMutation, func(*collectionMatrixFixture) map[string]any {
			return collectionInputEnvelope("fresh")
		})},
		{name: "update", allowed: authors, run: graphqlMutation(collectionUpdateMutation, func(*collectionMatrixFixture) map[string]any {
			return collectionInputEnvelope("summer")
		})},
		{name: "delete", allowed: authors, run: graphqlMutation(collectionDeleteMutation, func(f *collectionMatrixFixture) map[string]any {
			return map[string]any{"id": mustEncodeNodeID(nodeKindCollection, f.collection.UID)}
		})},
		{name: "status", allowed: []string{"controller"}, run: graphqlMutation(collectionMatrixStatusMutation, func(f *collectionMatrixFixture) map[string]any {
			return map[string]any{
				"namespace": f.collection.Namespace, "name": f.collection.Name, "resourceVersion": f.collection.ResourceVersion,
				"conditions": []any{map[string]any{"type": "Ready", "status": "TRUE", "reason": "Evaluated", "observedGeneration": 1, "lastTransitionTime": "2026-01-01T00:00:00.000Z"}},
			}
		})},
		{name: "membership", allowed: []string{"controller"}, run: graphqlMutation(collectionMatrixMembershipMutation, func(f *collectionMatrixFixture) map[string]any {
			return map[string]any{
				"namespace": f.collection.Namespace, "name": f.collection.Name, "uid": mustEncodeNodeID(nodeKindCollection, f.collection.UID),
				"evaluation": 2, "add": []any{mustEncodeNodeID(nodeKindProduct, f.extra.UID)}, "remove": []any{},
			}
		})},
		{name: "complete deletion", terminating: true, allowed: []string{"controller", "admin"}, run: graphqlMutation(collectionCompleteMutation, func(f *collectionMatrixFixture) map[string]any {
			return map[string]any{
				"id": mustEncodeNodeID(nodeKindCollection, f.collection.UID), "namespace": f.collection.Namespace,
				"name": f.collection.Name, "resourceVersion": f.collection.ResourceVersion,
			}
		})},
	}
}

func TestCollectionAuthorizationMatrix(t *testing.T) {
	provider := collectionMatrixProvider(t)
	principals := collectionMatrixPrincipals()
	names := make([]string, 0, len(principals))
	for name := range principals {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, operation := range collectionMatrixOperations() {
		for _, name := range names {
			t.Run(operation.name+"/"+name, func(t *testing.T) {
				f := newCollectionMatrixFixture(t, provider, operation.terminating)
				before := f.snapshot(t)
				response := operation.run(t, f, principals[name])
				if slices.Contains(operation.allowed, name) {
					require.Empty(t, response.Errors)
					require.NotNil(t, response.Data["result"], "an authorized caller receives the payload")
					return
				}
				require.NotEmpty(t, response.Errors, "denied callers fail")
				if response.Errors[0].Message != "authentication required" {
					assert.Contains(t, []any{"FORBIDDEN", "NOT_FOUND"}, response.Errors[0].Extensions["code"], response.Errors[0].Message)
				}
				assert.Nil(t, response.Data["result"], "a denied caller receives no protected payload, count or cursor")
				assert.Equal(t, before, f.snapshot(t), "a denied request has no side effect")
			})
		}
	}
}

func TestCollectionWatchAuthorizationMatrix(t *testing.T) {
	provider := collectionMatrixProvider(t)
	allowed := []string{"reader", "author", "watcher", "controller", "admin"}
	for name, principal := range collectionMatrixPrincipals() {
		for _, field := range []struct {
			name string
			args map[string]any
		}{
			{"watchCollections", map[string]any{"namespace": collectionMatrixNamespace}},
			{"watchResources", map[string]any{"kind": "Collection", "namespace": collectionMatrixNamespace}},
		} {
			t.Run(field.name+"/"+name, func(t *testing.T) {
				recorder := &collectionMatrixRecorder{AuthZProvider: provider}
				guard := security.NewAuthorizeWithStore(auth.NewProviderRegistry(nil, recorder, nil), nil, zap.NewNop())
				ctx := auth.ContextWithPrincipal(t.Context(), principal)
				ctx = graphql.WithFieldContext(ctx, &graphql.FieldContext{Object: "Subscription", Field: graphql.CollectedField{Field: &ast.Field{Name: field.name}}, Args: field.args})
				opened := false
				_, err := guard.GraphQLFieldAuthorizer(ctx, func(context.Context) (any, error) { opened = true; return nil, nil })
				assert.Equal(t, slices.Contains(allowed, name), opened, "the stream opens only after collection.watch is allowed")
				assert.Equal(t, opened, err == nil)
				require.Equal(t, []string{"collection.watch"}, recorder.actions)
			})
		}
	}
}

// collectionMatrixRecorder records the actions a provider was asked about.
type collectionMatrixRecorder struct {
	auth.AuthZProvider
	actions []string
}

func (r *collectionMatrixRecorder) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	r.actions = append(r.actions, action)
	return r.AuthZProvider.Authorize(ctx, principal, action, resource)
}

// TestCollectionActionsTranslateIdenticallyUnderOPA proves the matrix is not a
// property of one provider: the release builtins, translated to OPA, grant
// each Collection action to exactly the roles the rbac-local policy does, and
// only inside the bound namespace.
func TestCollectionActionsTranslateIdenticallyUnderOPA(t *testing.T) {
	builtins, err := rbac.ReleaseBuiltins()
	require.NoError(t, err)
	cluster, err := opa.Translate(opa.Tier{ID: rbac.ClusterTierID, Active: true, Builtins: builtins})
	require.NoError(t, err)
	engine, err := opa.NewEngine(t.Context())
	require.NoError(t, err)
	other, err := opa.Translate(opa.Tier{ID: uuid.NewString(), Namespace: "other", Active: true})
	require.NoError(t, err)

	controller := &auth.Principal{Subject: "system:serviceaccount:gitstore-controller-manager", ServiceAccountUID: uuid.NewString(), AuthMethod: "serviceaccount-jwt"}
	actions := []string{
		"collection.read", "collection.list", "collection.watch", "collection.create", "collection.update", "collection.delete",
		"collection.status.write", "collection.membership.write", "collection.purge", "product.list",
	}
	allowedBy := map[string][]string{
		"controller": {"collection.read", "collection.list", "collection.watch", "collection.status.write", "collection.membership.write", "collection.purge", "product.list"},
		"view":       {"collection.read", "collection.list", "collection.watch", "product.list"},
		"edit":       {"collection.read", "collection.list", "collection.watch", "collection.create", "collection.update", "collection.delete", "product.list"},
		"admin":      {"collection.read", "collection.list", "collection.watch", "collection.create", "collection.update", "collection.delete", "collection.purge", "product.list"},
	}
	evaluate := func(tier *opa.Translation, principal *auth.Principal, action, namespace string) bool {
		kind := "collection"
		if action == "product.list" {
			kind = "product"
		}
		decision, err := engine.Evaluate(t.Context(), cluster, tier, principal, action, auth.ResourceContext{Kind: kind, Name: "summer", Attrs: map[string]any{"namespace": namespace}})
		require.NoError(t, err)
		return decision.Outcome == auth.OutcomeAllow
	}
	shop := func(namespaceUID string, resources ...*rbac.Resource) *opa.Translation {
		tier, err := opa.Translate(opa.Tier{ID: namespaceUID, Namespace: collectionMatrixNamespace, Active: true, Resources: resources})
		require.NoError(t, err)
		return tier
	}
	for _, action := range actions {
		assert.Equal(t, slices.Contains(allowedBy["controller"], action), evaluate(shop(uuid.NewString()), controller, action, collectionMatrixNamespace), "controller "+action)
	}
	for _, roleName := range []string{"view", "edit", "admin"} {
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
			Metadata: rbac.Metadata{Name: "author-access", Namespace: collectionMatrixNamespace, UID: uuid.NewString()},
			Spec:     spec, Status: status,
		}
		bound := shop(namespaceUID, binding)
		subject := &auth.Principal{Subject: "author", AuthMethod: "static-users"}
		for _, action := range actions {
			assert.Equal(t, slices.Contains(allowedBy[roleName], action), evaluate(bound, subject, action, collectionMatrixNamespace), roleName+" "+action)
			assert.False(t, evaluate(other, subject, action, "other"), roleName+" "+action+" in a namespace it is not bound in")
		}
	}
	for _, action := range actions {
		assert.False(t, evaluate(shop(uuid.NewString()), auth.Anonymous(), action, collectionMatrixNamespace), "anonymous "+action)
	}
}

// revocableAuthZ withdraws one action from a provider, as a role binding
// removal would between two requests of the same traversal.
type revocableAuthZ struct {
	auth.AuthZProvider
	revoked atomic.Pointer[[]string]
}

func (p *revocableAuthZ) Authorize(ctx context.Context, principal *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	if revoked := p.revoked.Load(); revoked != nil && slices.Contains(*revoked, action) {
		return auth.Decision{Outcome: auth.OutcomeDeny}, nil
	}
	return p.AuthZProvider.Authorize(ctx, principal, action, resource)
}

// Access is decided on every page request, so revoking product.list in the
// middle of a traversal ends it with no member, count or cursor, and a cursor
// minted before the revocation is never honored without the permission. The
// authorized scope of a traversal is the whole Collection membership
// (all-or-nothing, nothing is filtered after paging), so a restored grant
// continues the same pinned traversal.
func TestCollectionProductsCursorContinuationAfterRevocation(t *testing.T) {
	revocable := &revocableAuthZ{AuthZProvider: collectionMatrixProvider(t)}
	f := newCollectionMatrixFixture(t, revocable, false)
	author := collectionMatrixPrincipals()["author"]
	page := func(after any) managedGraphQLResponse {
		variables := map[string]any{"by": map[string]any{"namespacePath": map[string]any{"namespace": f.collection.Namespace, "name": f.collection.Name}}, "first": 1}
		if after != nil {
			variables["after"] = after
		}
		return collectionMatrixRequest(t, f.root, author, collectionMatrixProducts, variables)
	}
	first := page(nil)
	require.Empty(t, first.Errors)
	connection := first.Data["result"]["products"].(map[string]any)
	cursor := connection["pageInfo"].(map[string]any)["endCursor"].(string)
	require.NotEmpty(t, cursor)

	// Product reads have an ordinary and a management grant; revoke both.
	revoked := []string{"product.list", "product.management.list"}
	revocable.revoked.Store(&revoked)
	denied := page(cursor)
	require.NotEmpty(t, denied.Errors)
	assert.Equal(t, "FORBIDDEN", denied.Errors[0].Extensions["code"])
	assert.Nil(t, denied.Data["result"], "a revoked caller learns neither a member, a count nor a cursor")
	// A revoked grant is also refused for a first page: no cursor can be minted.
	assert.NotEmpty(t, page(nil).Errors)

	revocable.revoked.Store(nil)
	resumed := page(cursor)
	require.Empty(t, resumed.Errors)
	assert.EqualValues(t, 1, resumed.Data["result"]["products"].(map[string]any)["evaluation"])

	collectionRead := []string{"collection.read"}
	revocable.revoked.Store(&collectionRead)
	assert.Nil(t, page(cursor).Data["result"], "losing collection.read ends the traversal too")
}

// A cursor is bound to the Collection incarnation, the namespace and the
// authorized scope it was minted for; any other presenter fails closed with a
// code and reads nothing.
func TestCollectionProductsCursorIsBoundToCollectionNamespaceAndScope(t *testing.T) {
	f := newCollectionMatrixFixture(t, collectionMatrixProvider(t), false)
	author := collectionMatrixPrincipals()["author"]
	byName := func(name string) map[string]any {
		return map[string]any{"by": map[string]any{"namespacePath": map[string]any{"namespace": f.collection.Namespace, "name": name}}}
	}
	first := byName(f.collection.Name)
	first["first"] = 1
	response := collectionMatrixRequest(t, f.root, author, collectionMatrixProducts, first)
	require.Empty(t, response.Errors)
	cursor := response.Data["result"]["products"].(map[string]any)["pageInfo"].(map[string]any)["endCursor"].(string)

	// Another Collection of the same namespace.
	other := newCollectionForDeletionIn(t, f, "winter")
	foreign := byName(other.Name)
	foreign["first"], foreign["after"] = 1, cursor
	response = collectionMatrixRequest(t, f.root, author, collectionMatrixProducts, foreign)
	require.NotEmpty(t, response.Errors)
	assert.Equal(t, "CURSOR_INVALIDATED", response.Errors[0].Extensions["code"])
	assert.Nil(t, response.Data["result"])

	// The same traversal under a different authorized scope.
	members := f.env.store.(datastore.CollectionMembershipCapable).CollectionMembership()
	_, err := PageCollectionMembership(t.Context(), members, CollectionMembershipRequest{
		Collection: f.current(t), Scope: "product.read", First: 1, After: cursor, Now: time.Now(),
	})
	require.ErrorIs(t, err, ErrCollectionCursorInvalidated)
	assert.Equal(t, "CURSOR_INVALIDATED", collectionCursorGraphQLError(err).(*gqlerror.Error).Extensions["code"])

	// A recreated Collection has a new UID, so the old traversal is dead.
	_, err = PageCollectionMembership(t.Context(), members, CollectionMembershipRequest{
		Collection: &datastore.Collection{UID: uuid.NewString(), Namespace: f.collection.Namespace, Name: f.collection.Name, Generation: 1},
		Scope:      collectionProductsScope, First: 1, After: cursor, Now: time.Now(),
	})
	require.ErrorIs(t, err, ErrCollectionCursorInvalidated)
}

func newCollectionForDeletionIn(t *testing.T, f *collectionMatrixFixture, name string) *datastore.Collection {
	t.Helper()
	return newCollectionForDeletion(t, f.env, name)
}

// collectionWatchGuardProvider allows collection.watch in one namespace until
// revoked and records every action it was asked about.
type collectionWatchGuardProvider struct {
	revoked atomic.Bool
	actions chan string
}

func (*collectionWatchGuardProvider) Name() string { return "opa" }
func (p *collectionWatchGuardProvider) Authorize(_ context.Context, _ *auth.Principal, action string, resource auth.ResourceContext) (auth.Decision, error) {
	select {
	case p.actions <- action + "@" + resource.Kind:
	default:
	}
	if p.revoked.Load() || action != "collection.watch" || resource.Attrs["namespace"] != collectionMatrixNamespace {
		return auth.Deny("opa", "denied"), nil
	}
	return auth.Allow("opa", "allowed"), nil
}

// A Collection watch is re-authorized as collection.watch in its namespace
// while it runs: revoking the grant ends the stream and drops buffered events.
func TestCollectionWatchGuardClosesTheStreamAfterRevocation(t *testing.T) {
	provider := &collectionWatchGuardProvider{actions: make(chan string, 16)}
	r := &Resolver{
		registry: auth.NewProviderRegistry(nil, provider, &watchGuardDirectory{}),
		clock:    apiruntime.SystemClock{}, watchRechecks: make(chan struct{}, 1),
	}
	principal := &auth.Principal{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"}}
	ctx, stop := context.WithCancel(auth.ContextWithPrincipal(t.Context(), principal))
	defer stop()
	source := make(chan int, 2)
	upstreamStopped := make(chan struct{})
	namespace := collectionMatrixNamespace
	out := guardWatch(ctx, r, "Collection", &namespace, source, func() { close(upstreamStopped) })
	source <- 1
	select {
	case value := <-out:
		require.Equal(t, 1, value)
	case <-time.After(time.Second):
		t.Fatal("authorized Collection watch did not deliver")
	}
	require.Equal(t, "collection.watch@collection", <-provider.actions)

	provider.revoked.Store(true)
	source <- 2
	select {
	case <-upstreamStopped:
	case <-time.After(3 * time.Second):
		t.Fatal("Collection watch was not closed after revocation")
	}
	for value := range out {
		require.NotEqual(t, 2, value, "an event after revocation must not escape the guard")
	}
}
