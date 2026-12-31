// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestHumanActorMetadataUIDMatchesTypedNodeIDWithoutMutatingProfile(t *testing.T) {
	for _, test := range []struct {
		name    string
		kind    auth.ProfileKind
		node    string
		subject string
		uid     string
	}{
		{name: "staff", kind: auth.ProfileStaff, node: nodeKindStaff, subject: "alice", uid: "staff-actor-id"},
		{name: "customer", kind: auth.ProfileCustomer, node: nodeKindCustomer, subject: "bob", uid: "customer-actor-id"},
	} {
		t.Run(test.name, func(t *testing.T) {
			profile := &auth.UserProfile{
				Subject: test.subject, Kind: test.kind, Lifecycle: auth.ActorActive,
				Metadata: &auth.DirectoryMetadata{UID: test.uid, Generation: 1},
			}

			actor, err := humanActorToModel(profile)
			require.NoError(t, err)
			var id, metadataUID string
			switch typed := actor.(type) {
			case *model.Staff:
				id, metadataUID = typed.ID, typed.Metadata.UID
			case *model.Customer:
				id, metadataUID = typed.ID, typed.Metadata.UID
			default:
				t.Fatalf("unexpected actor type %T", actor)
			}
			require.Equal(t, id, metadataUID)
			kind, subject, err := DecodeNodeID(metadataUID)
			require.NoError(t, err)
			require.Equal(t, test.node, kind)
			require.Equal(t, test.uid, subject)
			require.Equal(t, test.uid, profile.Metadata.UID)
			require.Equal(t, test.subject, profile.Subject)
		})
	}
}

func TestHumanActorGraphQLMetadataUIDMatchesID(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	directory := &actorContractDirectory{}
	h.resolver.registry = auth.NewProviderRegistry(nil, h.authz, directory)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: h.resolver}))
	authorizer := security.NewAuthorizeWithStore(h.resolver.registry, h.store, zap.NewNop())
	server.AroundFields(authorizer.GraphQLFieldAuthorizer)

	for _, test := range []struct {
		username string
		profile  *auth.UserProfile
		kind     string
		nodeKind string
	}{
		{
			username: "alice", kind: "Staff", nodeKind: nodeKindStaff,
			profile: &auth.UserProfile{
				Subject: "alice", Username: "alice", Kind: auth.ProfileStaff, Lifecycle: auth.ActorActive,
				Metadata: &auth.DirectoryMetadata{UID: "raw-staff-subject", Name: "alice", Generation: 1, ResourceVersion: "1"},
			},
		},
		{
			username: "bob", kind: "Customer", nodeKind: nodeKindCustomer,
			profile: &auth.UserProfile{
				Subject: "bob", Username: "bob", Kind: auth.ProfileCustomer, Lifecycle: auth.ActorActive,
				Metadata: &auth.DirectoryMetadata{UID: "raw-customer-subject", Name: "bob", Generation: 1, ResourceVersion: "1"},
			},
		},
	} {
		directory.profiles = []*auth.UserProfile{test.profile}
		id := mustEncodeNodeID(test.nodeKind, test.profile.Metadata.UID)
		query := fmt.Sprintf(`{actor(by:{username:%q}){... on %s{id metadata{uid}}}}`, test.username, test.kind)
		body, err := json.Marshal(map[string]string{"query": query})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)

		require.NotContains(t, response.Body.String(), `"errors"`)
		require.Contains(t, response.Body.String(), `"id":"`+id+`"`)
		require.Contains(t, response.Body.String(), `"uid":"`+id+`"`)
		require.NotContains(t, response.Body.String(), `"uid":"`+test.profile.Metadata.UID+`"`)
		require.Equal(t, test.username, test.profile.Subject)
	}
}

func TestConfiguredServiceAccountExplicitDeletionAndReplacement(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	manager := h.store.(datastore.LocalServiceAccountManager)
	account := &datastore.ServiceAccount{
		UID: uuid.NewString(), Name: "local-controller", CreationActor: datastore.LocalServiceAccountActor,
		Generation: 1, ResourceVersion: "1", CreationTimestamp: time.Now().UTC(),
		PublicKeys: []datastore.ServiceAccountPublicKey{{KeyID: "one", Algorithm: "Ed25519", PublicKey: []byte("public")}},
	}
	require.NoError(t, manager.ProvisionLocalServiceAccounts(t.Context(), []*datastore.ServiceAccount{account}))
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: h.resolver}))
	authorizer := security.NewAuthorizeWithStore(h.resolver.registry, h.store, zap.NewNop())
	server.AroundFields(authorizer.GraphQLFieldAuthorizer)
	body, err := json.Marshal(map[string]string{"query": `mutation {deleteServiceAccount(input:{metadata:{name:"local-controller"}}){serviceAccount{id}}}`})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body))).WithContext(serviceAccountAdminContext())
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	require.NotContains(t, response.Body.String(), `"errors"`)
	require.Contains(t, response.Body.String(), mustEncodeNodeID(nodeKindServiceAccount, account.UID))
	require.ErrorIs(t, manager.ProvisionLocalServiceAccounts(t.Context(), []*datastore.ServiceAccount{account}), datastore.ErrConflict)
	account.UID = uuid.NewString()
	require.NoError(t, manager.ProvisionLocalServiceAccounts(t.Context(), []*datastore.ServiceAccount{account}))
}

type actorUIDMismatchDirectory struct {
	auth.UserDirProvider
	profile *auth.UserProfile
}

func (d actorUIDMismatchDirectory) GetBySubject(_ context.Context, _ string) (*auth.UserProfile, error) {
	return d.profile, nil
}

func TestStaticActorGraphQLLookupAndMutationAuthorizationByID(t *testing.T) {
	const staffID = "11111111-1111-4111-8111-111111111111"
	const customerID = "22222222-2222-4222-8222-222222222222"
	users := `apiVersion: authentication.gitstore.dev/v1beta1
kind: SimpleAuthenticationConfiguration
users:
  a-alice:
    id: 33333333-3333-4333-8333-333333333333
    kind: Staff
    passwordHash: "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
    fullName: Another Alice
    primaryEmail: another@example.test
    groups: []
  alice:
    id: ` + staffID + `
    kind: Staff
    passwordHash: "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
    fullName: Alice
    primaryEmail: alice@example.test
    groups: []
  bob:
    id: ` + customerID + `
    kind: Customer
    passwordHash: "$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"
    fullName: Bob
    primaryEmail: bob@example.test
    groups: []
`
	path := filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(path, []byte(users), 0o600))
	directory, err := staticusers.NewDirectory(config.StaticUsersConfig{UsersFile: path}, zap.NewNop())
	require.NoError(t, err)
	h := newServiceAccountResolverHarness(t)
	h.resolver.registry = auth.NewProviderRegistry(nil, h.authz, directory)
	server := handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: h.resolver}))
	authorizer := security.NewAuthorizeWithStore(h.resolver.registry, h.store, zap.NewNop())
	server.AroundFields(authorizer.GraphQLFieldAuthorizer)
	execute := func(query string) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{"query": query})
		require.NoError(t, err)
		request := httptest.NewRequest(http.MethodPost, "/admin/graphql", strings.NewReader(string(body))).WithContext(serviceAccountAdminContext())
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		return response.Body.String()
	}
	for _, actor := range []struct {
		name, kind, uid string
	}{
		{"alice", nodeKindStaff, staffID},
		{"bob", nodeKindCustomer, customerID},
	} {
		t.Run(actor.kind, func(t *testing.T) {
			id := mustEncodeNodeID(actor.kind, actor.uid)
			for _, selector := range []string{
				fmt.Sprintf(`actor(by:{id:%q})`, id),
				fmt.Sprintf(`actor(by:{username:%q})`, actor.name),
				fmt.Sprintf(`node(id:%q)`, id),
				fmt.Sprintf(`nodes(ids:[%q])`, id),
			} {
				response := execute(fmt.Sprintf(`{%s {... on %s {id metadata{uid name}}}}`, selector, actor.kind))
				require.NotContains(t, response, `"errors"`, selector)
				require.Contains(t, response, `"id":"`+id+`"`, selector)
				require.Contains(t, response, `"uid":"`+id+`"`, selector)
				require.Contains(t, response, `"name":"`+actor.name+`"`, selector)
			}
			for _, mutation := range []string{
				fmt.Sprintf(`mutation {updateUser(input:{id:%q,fullName:"Changed"}){actor{id}}}`, id),
				fmt.Sprintf(`mutation {assignUserGroup(input:{id:%q,group:"team"}){actor{id}}}`, id),
			} {
				require.Contains(t, execute(mutation), "UNSUPPORTED_OPERATION")
			}
			h.authz.denyAction = auth.ActionUserRead
			require.Contains(t, execute(fmt.Sprintf(`{actor(by:{id:%q}){id}}`, id)), "FORBIDDEN")
			h.authz.denyAction = ""
			wrongKind := nodeKindCustomer
			if actor.kind == nodeKindCustomer {
				wrongKind = nodeKindStaff
			}
			response := execute(fmt.Sprintf(`{actor(by:{id:%q}){id}}`, mustEncodeNodeID(wrongKind, actor.uid)))
			require.Contains(t, response, `"errors"`)
			require.NotContains(t, response, `"id":"`+id+`"`)
			require.Contains(t, execute(fmt.Sprintf(`{actor(by:{id:%q}){id}}`, actor.uid)), "INVALID_GLOBAL_ID")
		})
	}
	t.Run("mismatched-directory-identity-fails-closed", func(t *testing.T) {
		id := mustEncodeNodeID(nodeKindStaff, staffID)
		for _, metadata := range []*auth.DirectoryMetadata{nil, {UID: customerID}} {
			directory := actorUIDMismatchDirectory{
				UserDirProvider: directory,
				profile: &auth.UserProfile{
					Subject: staffID, Username: "alice", Kind: auth.ProfileStaff,
					Lifecycle: auth.ActorActive, Metadata: metadata,
				},
			}
			registry := auth.NewProviderRegistry(nil, h.authz, directory)
			h.resolver.registry = registry
			server = handler.NewDefaultServer(generated.NewExecutableSchema(generated.Config{Resolvers: h.resolver}))
			authorizer := security.NewAuthorizeWithStore(registry, h.store, zap.NewNop())
			server.AroundFields(authorizer.GraphQLFieldAuthorizer)
			response := execute(fmt.Sprintf(`{actor(by:{id:%q}){id}}`, id))
			require.Contains(t, response, `"errors"`)
			require.NotContains(t, response, `"id":"`+id+`"`)
			response = execute(fmt.Sprintf(`mutation {updateUser(input:{id:%q,fullName:"Changed"}){actor{id}}}`, id))
			require.Contains(t, response, `"errors"`)
			require.NotContains(t, response, "UNSUPPORTED_OPERATION")
		}
	})
}

func TestHumanActorMutationRejectsRawAndWrongKindIDs(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	profile := &auth.UserProfile{
		Subject: "raw-staff-subject", Username: "alice", Kind: auth.ProfileStaff, Lifecycle: auth.ActorActive,
		Metadata: &auth.DirectoryMetadata{UID: "raw-staff-subject", Name: "alice", Generation: 1, ResourceVersion: "1"},
	}
	directory := &actorMutationDirectory{actorContractDirectory: &actorContractDirectory{profiles: []*auth.UserProfile{profile}}}
	h.resolver.registry = auth.NewProviderRegistry(nil, h.authz, directory)
	mutation := &mutationResolver{h.resolver}
	ctx := serviceAccountAdminContext()

	_, err := mutation.UpdateUser(ctx, model.UpdateUserInput{ID: profile.Subject, FullName: new("Changed")})
	require.Error(t, err, "raw profile subjects must not be accepted as GraphQL IDs")

	wrongKindID := mustEncodeNodeID(nodeKindCustomer, profile.Subject)
	_, err = mutation.UpdateUser(ctx, model.UpdateUserInput{ID: wrongKindID, FullName: new("Changed")})
	require.Error(t, err, "a customer ID must not resolve a Staff profile")
	require.Zero(t, directory.writes)
}

func TestAdmissionReportOpaqueUIDProjection(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	executionID, batchID := uuid.NewString(), uuid.NewString()
	repositoryUID, namespaceUID, ownerUID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	base := datastore.AdmissionReportSpec{
		ExecutionID: executionID, BatchID: batchID,
		RepositoryRef: datastore.AdmissionReportRepository{Namespace: "shop", NamespaceUID: namespaceUID, Name: "catalog", UID: repositoryUID},
		Phase:         "POST_RECEIVE", Producer: datastore.AdmissionReportProducer{Name: "catalog", Version: "1"},
		Target: datastore.AdmissionReportTarget{Origin: "COMMITTED_TRANSITION", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40), InputDigest: strings.Repeat("b", 64), ScopeDigest: strings.Repeat("c", 64)},
	}
	previousSpec := base
	previousSpec.Attempt = 1
	previous, err := datastore.NewAdmissionReport(previousSpec, "admission", ownerUID, now, 0)
	require.NoError(t, err)

	currentSpec := base
	currentSpec.Attempt = 2
	currentSpec.PreviousAttemptUID = previous.UID
	current, err := datastore.NewAdmissionReport(currentSpec, "admission", ownerUID, now.Add(time.Millisecond), 0)
	require.NoError(t, err)

	got := admissionReportToGraphQL(current)
	reportID := mustEncodeNodeID(nodeKindAdmissionReport, current.UID)
	repositoryID := mustEncodeNodeID(nodeKindRepository, repositoryUID)
	previousID := mustEncodeNodeID(nodeKindAdmissionReport, previous.UID)
	require.Equal(t, reportID, got.ID)
	require.Equal(t, reportID, got.Metadata.UID)
	require.Equal(t, repositoryID, *got.Spec.RepositoryRef.UID)
	require.NotNil(t, got.Spec.PreviousAttemptRef)
	require.Equal(t, previousID, *got.Spec.PreviousAttemptRef.UID)
	require.Equal(t, "admission-"+previous.UID, got.Spec.PreviousAttemptRef.Name)
	require.NotEqual(t, current.UID, got.Metadata.UID)
	require.NotEqual(t, repositoryUID, *got.Spec.RepositoryRef.UID)
	require.NotEqual(t, previous.UID, *got.Spec.PreviousAttemptRef.UID)
	for _, test := range []struct {
		id   string
		kind string
		raw  string
	}{
		{id: got.ID, kind: nodeKindAdmissionReport, raw: current.UID},
		{id: *got.Spec.RepositoryRef.UID, kind: nodeKindRepository, raw: repositoryUID},
		{id: *got.Spec.PreviousAttemptRef.UID, kind: nodeKindAdmissionReport, raw: previous.UID},
	} {
		kind, raw, err := DecodeNodeID(test.id)
		require.NoError(t, err)
		require.Equal(t, test.kind, kind)
		require.Equal(t, test.raw, raw)
	}
}

func TestOwnerRefsFromJSONStrictRejectsUnknownKinds(t *testing.T) {
	raw := json.RawMessage(`[{"kind":"UnrecognizedOwner","name":"owner","uid":"raw-owner-uid"}]`)
	refs, err := ownerRefsFromJSONStrict(raw)
	require.ErrorContains(t, err, `unsupported owner reference kind "UnrecognizedOwner"`)
	require.Nil(t, refs)
	require.JSONEq(t, `[{"kind":"UnrecognizedOwner","name":"owner","uid":"raw-owner-uid"}]`, string(raw))
}

func TestOwnerRefsFromJSONStrictEncodesKnownKindUID(t *testing.T) {
	rawUID := "collection-uid"
	raw := json.RawMessage(`[{"kind":"Collection","name":"owner","uid":"` + rawUID + `"}]`)
	refs, err := ownerRefsFromJSONStrict(raw)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	expected := mustEncodeNodeID(nodeKindCollection, rawUID)
	require.Equal(t, expected, refs[0].UID)
	kind, uid, err := DecodeNodeID(refs[0].UID)
	require.NoError(t, err)
	require.Equal(t, nodeKindCollection, kind)
	require.Equal(t, rawUID, uid)
}
