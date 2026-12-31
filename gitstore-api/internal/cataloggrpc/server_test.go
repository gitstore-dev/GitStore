// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package cataloggrpc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// testRepoID is a fixed UUID used as the repository ID in AdmitResources tests.
// The memdb UUIDFieldIndex requires exactly 36 characters.
const testRepoID = "00000000-0000-0000-0000-000000000001"
const wrongNamespaceRepoID = "00000000-0000-0000-0000-000000000002"

// Domain tests supply an authenticated fixture actor. Security/wire tests use
// the embedded Server directly; never register this fixture wrapper on gRPC.
type catalogTestServer struct {
	*cataloggrpc.Server
	serviceSecret string
}

func fixtureCallbackActor() *catalogv1.CallbackActor {
	return &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users", Groups: []string{"system:authenticated"}}
}
func (s *catalogTestServer) fixtureContext(ctx context.Context, request proto.Message) context.Context {
	method := "/gitstore.catalog.v1.CatalogService/" + strings.TrimSuffix(string(request.ProtoReflect().Descriptor().Name()), "Request")
	envelope, err := auth.SignRPC(s.serviceSecret, "gitstore-api", method, request)
	if err != nil {
		panic(err)
	}
	return metadata.NewIncomingContext(ctx, metadata.Pairs(auth.RPCSignatureMetadata, envelope))
}
func fixtureValidationEnvelope(repositoryID string, trees []*catalogv1.ResourceValidationTree) *catalogv1.CallbackAuthorization {
	refs := make([]*catalogv1.ReceiveRef, 0, len(trees))
	for i, tree := range trees {
		if tree.Ref == nil {
			tree.Ref = &catalogv1.ReceiveRef{RefName: fmt.Sprintf("refs/heads/fixture-%d", i), OldCommitSha: strings.Repeat("0", 40), NewCommitSha: strings.Repeat("a", 40)}
		}
		refs = append(refs, proto.Clone(tree.Ref).(*catalogv1.ReceiveRef))
	}
	return &catalogv1.CallbackAuthorization{RepositoryId: repositoryID, ReceiveId: "domain-test-receive", Actor: fixtureCallbackActor(), Refs: refs}
}
func (s *catalogTestServer) ValidateResources(ctx context.Context, request *catalogv1.ValidateResourcesRequest) (*catalogv1.ValidateResourcesResponse, error) {
	req := proto.Clone(request).(*catalogv1.ValidateResourcesRequest)
	req.Authorization = fixtureValidationEnvelope(req.RepositoryId, req.Trees)
	return s.Server.ValidateResources(s.fixtureContext(ctx, req), req)
}
func (s *catalogTestServer) ValidateRBACReceive(ctx context.Context, request *catalogv1.ValidateResourcesRequest) (*catalogv1.ValidateResourcesResponse, error) {
	cloned := proto.Clone(request).(*catalogv1.ValidateResourcesRequest)
	req := &catalogv1.ValidateRBACReceiveRequest{RepositoryId: cloned.RepositoryId, Trees: cloned.Trees,
		Authorization: fixtureValidationEnvelope(cloned.RepositoryId, cloned.Trees)}
	signature, err := auth.SignRPC(s.serviceSecret, "gitstore-api", catalogv1.CatalogService_ValidateRBACReceive_FullMethodName, req)
	if err != nil {
		return nil, err
	}
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(auth.RPCSignatureMetadata, signature))
	response, err := s.Server.ValidateRBACReceive(ctx, req)
	if err != nil {
		return nil, err
	}
	return &catalogv1.ValidateResourcesResponse{Accepted: response.Accepted, Errors: response.Errors}, nil
}
func (s *catalogTestServer) ValidateResourceDeletions(ctx context.Context, request *catalogv1.ValidateResourceDeletionsRequest) (*catalogv1.ValidateResourceDeletionsResponse, error) {
	req := proto.Clone(request).(*catalogv1.ValidateResourceDeletionsRequest)
	req.Authorization = fixtureValidationEnvelope(req.RepositoryId, req.Trees)
	return s.Server.ValidateResourceDeletions(s.fixtureContext(ctx, req), req)
}
func (s *catalogTestServer) AdmitResources(ctx context.Context, request *catalogv1.AdmitResourcesRequest) (*catalogv1.AdmitResourcesResponse, error) {
	req := proto.Clone(request).(*catalogv1.AdmitResourcesRequest)
	actor := req.GetAuthorization().GetActor()
	if actor == nil {
		actor = fixtureCallbackActor()
	}
	if req.OldCommitSha == "" {
		req.OldCommitSha = strings.Repeat("0", 40)
	}
	if req.RefName == "" {
		req.RefName = "refs/heads/main"
	}
	req.Authorization = &catalogv1.CallbackAuthorization{RepositoryId: req.RepositoryId, ReceiveId: "domain-test-receive", Actor: actor, Refs: []*catalogv1.ReceiveRef{{RefName: req.RefName, OldCommitSha: req.OldCommitSha, NewCommitSha: req.NewCommitSha}}}
	return s.Server.AdmitResources(s.fixtureContext(ctx, req), req)
}
func (s *catalogTestServer) AdmitCommittedManifest(ctx context.Context, req admission.CommittedManifestRequest) (*admission.CommittedManifestResult, error) {
	ctx = auth.ContextWithPrincipal(ctx, &auth.Principal{Subject: req.ActorSubject, AuthMethod: "static-users", Groups: []string{"system:authenticated"}})
	return s.Server.AdmitCommittedManifest(ctx, req)
}

func (s *catalogTestServer) ValidateManifest(ctx context.Context, req admission.ManifestValidationRequest) ([]admission.Diagnostic, error) {
	ctx = auth.ContextWithPrincipal(ctx, &auth.Principal{Subject: "test-admission-actor", AuthMethod: "static-users", Groups: []string{"system:authenticated"}})
	return s.Server.ValidateManifest(ctx, req)
}

func newCatalogServer(t *testing.T, store datastore.Datastore, git cataloggrpc.GitReader, opts ...func(*cataloggrpc.ServerDeps)) *catalogTestServer {
	t.Helper()
	if store == nil {
		store = newTestDatastore(t)
	}
	deps := cataloggrpc.ServerDeps{
		Registry:      auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil),
		ServiceSecret: "domain-fixture-service-secret",
		Store:         store,
		GitReader:     git,
		Logger:        zap.NewNop(),
	}
	for _, opt := range opts {
		opt(&deps)
	}
	srv, err := cataloggrpc.NewServer(deps)
	require.NoError(t, err)
	return &catalogTestServer{Server: srv, serviceSecret: deps.ServiceSecret}
}

type callbackIdentityDirectory struct {
	auth.UserDirProvider
	resolve func(*auth.Principal) (*auth.UserProfile, error)
}

func (d callbackIdentityDirectory) ResolvePrincipal(_ context.Context, principal *auth.Principal) (*auth.UserProfile, error) {
	return d.resolve(principal)
}

func (callbackIdentityDirectory) ListActors(context.Context, auth.ActorPageRequest) (*auth.ActorPage, error) {
	return nil, auth.ErrNotSupported
}

func TestCallbackPreservesWinningAuthenticationForDirectoryResolution(t *testing.T) {
	for _, method := range []string{"oidc-jwt", "static-users"} {
		t.Run(method, func(t *testing.T) {
			allow := testutil.NewAllowAllAuthZ()
			resolved := false
			directory := callbackIdentityDirectory{resolve: func(principal *auth.Principal) (*auth.UserProfile, error) {
				require.Equal(t, "authenticated-name", principal.Subject)
				require.Equal(t, "trusted-issuer", principal.Issuer)
				require.Equal(t, method, principal.AuthMethod)
				resolved = true
				return &auth.UserProfile{Subject: "directory-uid", Username: "directory-name",
					Kind: auth.ProfileStaff, Active: true, Lifecycle: auth.ActorActive}, nil
			}}
			srv := newCatalogServer(t, newTestDatastore(t), nil, func(deps *cataloggrpc.ServerDeps) {
				deps.Registry = auth.NewProviderRegistry(nil, allow, directory)
			})
			ref := &catalogv1.ReceiveRef{RefName: "refs/heads/main", OldCommitSha: strings.Repeat("0", 40), NewCommitSha: strings.Repeat("a", 40)}
			req := &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID,
				Trees: []*catalogv1.ResourceValidationTree{{Ref: ref,
					ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: makeProduct("widget")}}}},
				Authorization: &catalogv1.CallbackAuthorization{RepositoryId: testRepoID, ReceiveId: "identity-receive",
					Refs: []*catalogv1.ReceiveRef{ref}, Actor: &catalogv1.CallbackActor{
						Subject: "authenticated-name", AuthMethod: method, Issuer: "trusted-issuer",
					}}}
			signed := srv.fixtureContext(t.Context(), req)
			tampered := proto.Clone(req).(*catalogv1.ValidateResourcesRequest)
			tampered.Authorization.Actor.Issuer = "forged-issuer"
			_, err := srv.Server.ValidateResources(signed, tampered)
			require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
			require.False(t, resolved)

			response, err := srv.Server.ValidateResources(srv.fixtureContext(t.Context(), req), req)
			require.NoError(t, err)
			require.True(t, response.Accepted)
			require.True(t, resolved, "directory resolution must retain the signed AuthN facts")
			require.NotEmpty(t, allow.Calls)
			for _, call := range allow.Calls {
				require.Equal(t, "authenticated-name", call.Subject)
			}
		})
	}
}

func TestCallbackBindingAndLiveSemanticPolicy(t *testing.T) {
	allow := testutil.NewAllowAllAuthZ()
	registry := auth.NewProviderRegistry(nil, allow, nil)
	srv := newCatalogServer(t, newTestDatastore(t), nil, func(deps *cataloggrpc.ServerDeps) {
		deps.Registry = registry
		deps.ServiceSecret = "callback-test-secret"
	})
	ref := &catalogv1.ReceiveRef{RefName: "refs/heads/main", OldCommitSha: strings.Repeat("0", 40), NewCommitSha: strings.Repeat("a", 40)}
	req := &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{Ref: ref, ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: makeProduct("widget")}}}}, Authorization: &catalogv1.CallbackAuthorization{RepositoryId: testRepoID, ReceiveId: "test-receive", Refs: []*catalogv1.ReceiveRef{ref}, Actor: &catalogv1.CallbackActor{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"}}}}
	ctx := srv.fixtureContext(t.Context(), req)
	for _, mutate := range []func(*catalogv1.ValidateResourcesRequest){
		func(r *catalogv1.ValidateResourcesRequest) { r.Authorization.RepositoryId = "other" },
		func(r *catalogv1.ValidateResourcesRequest) {
			r.Authorization.Refs[0].NewCommitSha = strings.Repeat("b", 40)
		},
		func(r *catalogv1.ValidateResourcesRequest) { r.Authorization.ReceiveId = "" },
		func(r *catalogv1.ValidateResourcesRequest) { r.Authorization.Actor.Subject = "system:api" },
	} {
		candidate := proto.Clone(req).(*catalogv1.ValidateResourcesRequest)
		mutate(candidate)
		_, err := srv.Server.ValidateResources(srv.fixtureContext(t.Context(), candidate), candidate)
		require.Error(t, err)
	}
	response, err := srv.Server.ValidateResources(ctx, req)
	require.NoError(t, err)
	require.True(t, response.Accepted)
	require.NotEmpty(t, allow.Calls)
	require.Equal(t, "product.create", allow.Action)
	require.Equal(t, "product", allow.Resource.Kind)
	require.Equal(t, "gitstore", allow.Resource.Attrs["namespace"])
	_, err = srv.Server.ValidateResources(ctx, req)
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err), "captured callback must not execute twice")
	deny := testutil.NewDenyAllAuthZ(t)
	registry.Swap(nil, deny, nil)
	_, err = srv.Server.ValidateResources(srv.fixtureContext(t.Context(), req), req)
	require.Equal(t, codes.PermissionDenied, grpcstatus.Code(err))
	require.Equal(t, "product.create", deny.Action)
}

func TestCallbackReceiveMetadataCompatibility(t *testing.T) {
	srv := newCatalogServer(t, nil, nil)
	for _, tc := range []struct {
		name   string
		mutate func(*catalogv1.ValidateResourcesRequest)
		code   codes.Code
	}{
		{"missing trees", func(r *catalogv1.ValidateResourcesRequest) { r.Trees = nil }, codes.InvalidArgument},
		{"missing envelope", func(r *catalogv1.ValidateResourcesRequest) { r.Authorization = nil }, codes.PermissionDenied},
		{"missing actor", func(r *catalogv1.ValidateResourcesRequest) { r.Authorization.Actor = nil }, codes.Unauthenticated},
		{"missing receive", func(r *catalogv1.ValidateResourcesRequest) { r.Authorization.ReceiveId = "" }, codes.PermissionDenied},
		{"missing old oid", func(r *catalogv1.ValidateResourcesRequest) { r.Trees[0].Ref.OldCommitSha = "" }, codes.PermissionDenied},
		{"missing new oid", func(r *catalogv1.ValidateResourcesRequest) { r.Trees[0].Ref.NewCommitSha = "" }, codes.PermissionDenied},
		{"mismatched ref", func(r *catalogv1.ValidateResourcesRequest) { r.Authorization.Refs[0].RefName = "refs/heads/other" }, codes.PermissionDenied},
		{"partial receive", func(r *catalogv1.ValidateResourcesRequest) { r.Authorization.Refs = nil }, codes.PermissionDenied},
		{"too many groups", func(r *catalogv1.ValidateResourcesRequest) {
			r.Authorization.Actor.Groups = make([]string, auth.MaxPrincipalGroups+1)
		}, codes.Unauthenticated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trees := []*catalogv1.ResourceValidationTree{{}}
			req := &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: trees, Authorization: fixtureValidationEnvelope(testRepoID, trees)}
			req = proto.Clone(req).(*catalogv1.ValidateResourcesRequest)
			tc.mutate(req)
			_, err := srv.Server.ValidateResources(srv.fixtureContext(t.Context(), req), req)
			require.Equal(t, tc.code, grpcstatus.Code(err))
		})
	}
}

func TestCallbackSignatureBindsCandidateBytesAndObjectIdentity(t *testing.T) {
	srv := newCatalogServer(t, nil, nil)
	for _, mutate := range []func(*catalogv1.ResourceBlob){
		func(b *catalogv1.ResourceBlob) { b.Path = "rbac/roles/other.yaml" },
		func(b *catalogv1.ResourceBlob) { b.BlobOid = strings.Repeat("b", 40) },
		func(b *catalogv1.ResourceBlob) { b.Content = []byte("different candidate") },
	} {
		trees := []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "rbac/roles/editor.yaml", BlobOid: strings.Repeat("a", 40), Content: []byte("candidate")}}}}
		req := &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: trees, Authorization: fixtureValidationEnvelope(testRepoID, trees)}
		ctx := srv.fixtureContext(t.Context(), req)
		mutate(req.Trees[0].ProposedBlobs[0])
		_, err := srv.Server.ValidateResources(ctx, req)
		require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	}
}

func TestCallbacksRequireServiceAuthenticationAndBoundActor(t *testing.T) {
	srv := newCatalogServer(t, newTestDatastore(t), nil)
	_, err := srv.Server.ValidateResources(t.Context(), &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{}}})
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err), "a nonempty validation tree is not callback authority")
	_, err = srv.Server.ValidateResourceDeletions(t.Context(), &catalogv1.ValidateResourceDeletionsRequest{RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{}}})
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	_, err = srv.Server.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{RepositoryId: testRepoID, NewCommitSha: strings.Repeat("a", 40), RefName: "refs/heads/main"})
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
}

func TestCallbackSemanticActionsForEveryCatalogKind(t *testing.T) {
	for _, tc := range []struct {
		kind, path string
		content    []byte
	}{
		{"product", "products/widget.md", makeProduct("widget")},
		{"categoryTaxonomy", "categories/widget.md", makeCategoryTaxonomy("widget")},
		{"collection", "collections/widget.md", []byte(strings.Replace(string(makeProduct("widget")), "kind: Product", "kind: Collection", 1))},
		{"productVariant", "variants/widget.md", makeProductVariant("widget", "semantic-sku")},
		{"file", "files/widget.md", makeFile("widget")},
	} {
		for _, verb := range []string{"create", "update", "delete"} {
			t.Run(tc.kind+"/"+verb, func(t *testing.T) {
				allow := testutil.NewAllowAllAuthZ()
				registry := auth.NewProviderRegistry(nil, allow, nil)
				srv := newCatalogServer(t, newTestDatastore(t), nil, func(deps *cataloggrpc.ServerDeps) { deps.Registry = registry })
				blob := &catalogv1.ResourceBlob{Path: tc.path, Content: tc.content}
				tree := &catalogv1.ResourceValidationTree{}
				switch verb {
				case "create":
					tree.ProposedBlobs = []*catalogv1.ResourceBlob{blob}
				case "update":
					tree.OldBlobs = []*catalogv1.ResourceBlob{blob}
					tree.ProposedBlobs = []*catalogv1.ResourceBlob{{Path: tc.path, Content: append(append([]byte{}, tc.content...), []byte("\nChanged body\n")...)}}
				case "delete":
					tree.OldBlobs = []*catalogv1.ResourceBlob{blob}
				}
				req := &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{tree}}
				req.Authorization = fixtureValidationEnvelope(req.RepositoryId, req.Trees)
				req.Authorization.Actor.Subject = "alice"
				response, err := srv.Server.ValidateResources(srv.fixtureContext(t.Context(), req), req)
				require.NoError(t, err)
				require.True(t, response.Accepted, "%v", response.Errors)
				expectedCalls := 1
				if tc.kind == "productVariant" && verb != "delete" {
					expectedCalls++
				}
				require.Len(t, allow.Calls, expectedCalls)
				if tc.kind == "productVariant" && verb != "delete" {
					require.Equal(t, auth.ActionProductRead, allow.Calls[1].Action)
					require.Equal(t, "product", allow.Calls[1].Resource.Kind)
					require.Equal(t, "widget", allow.Calls[1].Resource.Name)
					require.Equal(t, "gitstore", allow.Calls[1].Resource.Attrs["namespace"])
				}
				call := allow.Calls[0]
				require.Equal(t, "alice", call.Subject)
				require.Equal(t, tc.kind+"."+verb, call.Action)
				require.Equal(t, tc.kind, call.Resource.Kind)
				require.Equal(t, "widget", call.Resource.Name)
				require.Equal(t, "gitstore", call.Resource.Attrs["namespace"])
				if verb == "create" {
					require.Equal(t, "test", call.Resource.OwnerSub, "create uses the stored namespace owner")
				}
				deny := testutil.NewDenyAllAuthZ(t)
				registry.Swap(nil, deny, nil)
				_, err = srv.Server.ValidateResources(srv.fixtureContext(t.Context(), req), req)
				require.Equal(t, codes.PermissionDenied, grpcstatus.Code(err))
				require.Equal(t, tc.kind+"."+verb, deny.Action, "live revocation must affect the same signed semantic operation")
			})
		}
	}
}

func TestSignedCallbackReplaySharedAcrossReplicasAndReplacement(t *testing.T) {
	store := newTestDatastore(t)
	first := newCatalogServer(t, store, nil)
	req := &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{}}}
	req.Authorization = fixtureValidationEnvelope(req.RepositoryId, req.Trees)
	ctx := first.fixtureContext(t.Context(), req)
	_, err := first.Server.ValidateResources(ctx, req)
	require.NoError(t, err)
	for range 2 {
		replica := newCatalogServer(t, store, nil)
		_, err := replica.Server.ValidateResources(ctx, req)
		require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
		_, err = replica.Server.ValidateResources(replica.fixtureContext(t.Context(), req), req)
		require.NoError(t, err, "fresh signed callback remains valid")
	}
}

func TestCallbackTransportAuthenticatesEveryRPCAndRechecksLivePolicy(t *testing.T) {
	registry := auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil)
	fixture := newCatalogServer(t, newTestDatastore(t), nil, func(deps *cataloggrpc.ServerDeps) { deps.Registry = registry })
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	catalogv1.RegisterCatalogServiceServer(server, fixture.Server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { server.Stop(); _ = listener.Close() })
	conn, err := grpc.NewClient("passthrough:///catalog-test", grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	client := catalogv1.NewCatalogServiceClient(conn)
	ref := &catalogv1.ReceiveRef{RefName: "refs/heads/main", OldCommitSha: strings.Repeat("0", 40), NewCommitSha: strings.Repeat("a", 40)}
	envelope := &catalogv1.CallbackAuthorization{RepositoryId: testRepoID, ReceiveId: "wire-test-receive", Actor: fixtureCallbackActor(), Refs: []*catalogv1.ReceiveRef{ref}}
	trees := []*catalogv1.ResourceValidationTree{{Ref: ref, ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: makeProduct("widget")}}}}
	validation := &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: trees, Authorization: envelope}
	_, err = client.ValidateResources(t.Context(), validation)
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	_, err = client.ValidateResourceDeletions(t.Context(), &catalogv1.ValidateResourceDeletionsRequest{RepositoryId: testRepoID, Trees: trees, Authorization: envelope})
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	_, err = client.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{RepositoryId: testRepoID, RefName: ref.RefName, OldCommitSha: ref.OldCommitSha, NewCommitSha: ref.NewCommitSha, Authorization: envelope})
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	md, _ := metadata.FromIncomingContext(fixture.fixtureContext(t.Context(), validation))
	ctx := metadata.NewOutgoingContext(t.Context(), md)
	response, err := client.ValidateResources(ctx, validation)
	require.NoError(t, err)
	require.True(t, response.Accepted)
	_, err = client.ValidateResources(ctx, validation)
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	registry.Swap(nil, testutil.NewDenyAllAuthZ(t), nil)
	md, _ = metadata.FromIncomingContext(fixture.fixtureContext(t.Context(), validation))
	ctx = metadata.NewOutgoingContext(t.Context(), md)
	_, err = client.ValidateResources(ctx, validation)
	require.Equal(t, codes.PermissionDenied, grpcstatus.Code(err), "same authenticated callback must not retain an old grant")
}

func TestCommittedAdmissionRequiresMatchingAuthenticatedActor(t *testing.T) {
	srv := newCatalogServer(t, newTestDatastore(t), nil)
	req := admission.CommittedManifestRequest{ActorSubject: "alice"}
	_, err := srv.Server.AdmitCommittedManifest(t.Context(), req)
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	ctx := auth.ContextWithPrincipal(t.Context(), &auth.Principal{Subject: "bob", AuthMethod: "static-users"})
	_, err = srv.Server.AdmitCommittedManifest(ctx, req)
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
}

func TestNewServerRequiresDatastore(t *testing.T) {
	_, err := cataloggrpc.NewServer(cataloggrpc.ServerDeps{Logger: zap.NewNop()})
	require.ErrorContains(t, err, "datastore is required")
}

func TestValidateResourcesRequiresTrees(t *testing.T) {
	srv := newCatalogServer(t, newTestDatastore(t), nil)
	response, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
	})
	require.Nil(t, response)
	require.Equal(t, codes.InvalidArgument, grpcstatus.Code(err))
}

func TestAdmitResourcesRequiresActorSubject(t *testing.T) {
	store := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(context.Context, string, string, string) ([]string, error) {
			t.Fatal("missing actor must be rejected before reading the Git tree")
			return nil, nil
		},
	}
	srv := newCatalogServer(t, store, git)
	for _, actor := range []string{"", " \t\n"} {
		response, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
			RepositoryId:  testRepoID,
			NewCommitSha:  strings.Repeat("a", 40),
			RefName:       "refs/heads/main",
			Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: actor, AuthMethod: "static-users"}},
		})
		require.Nil(t, response)
		require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err))
	}
	assert.Empty(t, journalEvents(t, store, "Product"))
}

func TestNewServerRequiresLogger(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	defer store.Close()

	_, err = cataloggrpc.NewServer(cataloggrpc.ServerDeps{Store: store})
	require.ErrorContains(t, err, "logger is required")
}

func TestNewServerDefaultsOptionalDependencies(t *testing.T) {
	store, err := memdb.New()
	require.NoError(t, err)
	defer store.Close()

	srv, err := cataloggrpc.NewServer(cataloggrpc.ServerDeps{
		Store:  store,
		Logger: zap.NewNop(),
	})
	require.NoError(t, err)

	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "products/widget.md", BlobOid: "abc", Content: []byte(validProduct)},
		}}},
	})
	require.Equal(t, codes.Unauthenticated, grpcstatus.Code(err), "optional parser dependencies must not create an authentication bypass")
	assert.Nil(t, resp)
}

// validProduct is a minimal valid product YAML frontmatter blob.
const validProduct = `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: widget
  namespace: gitstore
spec:
  title: Widget
---

A test product.
`

func namespaceManifest(name, title, tier string) []byte {
	return []byte(fmt.Sprintf(`---
apiVersion: gitstore.dev/v1beta1
kind: Namespace
metadata:
  name: %s
spec:
  title: %s
  tier: %s
---
`, name, title, tier))
}

func TestValidateResources_NamespaceRepositoryPolicy(t *testing.T) {
	store := newNamespacePolicyDatastore(t)
	srv := newCatalogServer(t, store, nil)

	t.Run("accepts system repository path", func(t *testing.T) {
		resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
			RepositoryId: testRepoID,
			Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{
				Path:    "namespaces/acme-store.md",
				Content: namespaceManifest("acme-store", "Acme Store", "ORGANIZATION"),
			}}}},
		})
		require.NoError(t, err)
		assert.True(t, resp.Accepted)
	})

	t.Run("rejects other repository", func(t *testing.T) {
		resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
			RepositoryId: wrongNamespaceRepoID,
			Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{
				Path:    "namespaces/acme-store.md",
				Content: namespaceManifest("acme-store", "Acme Store", "ORGANIZATION"),
			}}}},
		})
		require.NoError(t, err)
		assert.False(t, resp.Accepted)
		require.NotEmpty(t, resp.Errors)
		assert.Contains(t, resp.Errors[0].Message, "gitstore-system/gitstore-system")
	})

	t.Run("rejects wrong path", func(t *testing.T) {
		resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
			RepositoryId: testRepoID,
			Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{
				Path:    "catalog/acme-store.md",
				Content: namespaceManifest("acme-store", "Acme Store", "ORGANIZATION"),
			}}}},
		})
		require.NoError(t, err)
		assert.False(t, resp.Accepted)
		require.NotEmpty(t, resp.Errors)
		assert.Contains(t, resp.Errors[0].Message, "namespaces/acme-store.md")
	})
}

func TestAdmitResources_NamespaceCreateUpdateAndTierDemotion(t *testing.T) {
	store := newNamespacePolicyDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	c := strings.Repeat("c", 40)
	current := a
	path := "namespaces/acme-store.md"
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {path: namespaceManifest("acme-store", "Acme Store", "ORGANIZATION")},
		b: {path: namespaceManifest("acme-store", "Acme Store Updated", "ORGANIZATION")},
		c: {path: namespaceManifest("acme-store", "Demoted", "USER")},
	})
	srv := newCatalogServer(t, store, git)

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID,
		OldCommitSha: zero,
		NewCommitSha: a,

		RefName:       "refs/heads/main",
		ChangedPaths:  []string{path},
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "alice", AuthMethod: "static-users"}},
	})
	require.NoError(t, err)
	created, err := store.GetNamespaceByName(context.Background(), "acme-store")
	require.NoError(t, err)
	assert.Equal(t, "Acme Store", created.Title)
	assert.Equal(t, datastore.NamespaceTierOrganization, created.Tier)
	assert.Equal(t, int64(1), created.Generation)
	assert.Equal(t, "1", created.ResourceVersion)
	assert.Equal(t, "gitstore.dev/v1beta1", created.APIVersion)
	assert.Equal(t, "Namespace", created.Kind)
	assert.Equal(t, "alice", created.CreationActor)
	assert.NotEmpty(t, created.UID)
	assert.Equal(t, "main@sha1:"+a, created.Revision)
	assert.Equal(t, path, created.SourcePath)
	assert.Equal(t, a, created.GitCommitSHA)
	assert.Equal(t, "refs/heads/main", created.GitRef)
	assert.JSONEq(t, `{"title":"Acme Store","tier":"ORGANIZATION"}`, string(created.Spec))
	assert.Equal(t, "", created.Body)
	assert.Contains(t, string(created.Status), "AdmissionAccepted")

	current = b
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  a,
		NewCommitSha:  b,

		RefName:      "refs/heads/main",
		ChangedPaths: []string{path},
	})
	require.NoError(t, err)
	updated, err := store.GetNamespaceByName(context.Background(), "acme-store")
	require.NoError(t, err)
	assert.Equal(t, "Acme Store Updated", updated.Title)
	assert.Equal(t, datastore.NamespaceTierOrganization, updated.Tier)
	assert.Equal(t, int64(2), updated.Generation)
	assert.Equal(t, "2", updated.ResourceVersion)
	assert.Equal(t, "main@sha1:"+b, updated.Revision)
	assert.Equal(t, b, updated.GitCommitSHA)

	current = c
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  b,
		NewCommitSha:  c,

		RefName:      "refs/heads/main",
		ChangedPaths: []string{path},
	})
	require.NoError(t, err)
	notDemoted, err := store.GetNamespaceByName(context.Background(), "acme-store")
	require.NoError(t, err)
	assert.Equal(t, "Acme Store Updated", notDemoted.Title)
	assert.Equal(t, datastore.NamespaceTierOrganization, notDemoted.Tier)
	assert.Equal(t, int64(2), notDemoted.Generation)
}

func TestAdmitResources_ObjectMetaAndBodyAdvanceGeneration(t *testing.T) {
	store := newNamespacePolicyDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	path := "namespaces/body-store.md"
	manifest := func(label, body string) []byte {
		return []byte(fmt.Sprintf(`---
apiVersion: gitstore.dev/v1beta1
kind: Namespace
metadata:
  name: body-store
  labels:
    channel: %s
  annotations:
    owner: platform
spec:
  title: Body Store
  tier: ORGANIZATION
---
%s`, label, body))
	}
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {path: manifest("stable", "Initial namespace body.\n")},
		b: {path: manifest("preview", "Updated namespace body.\n")},
	})
	srv := newCatalogServer(t, store, git)

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  zero,
		NewCommitSha:  a,

		RefName:      "refs/heads/main",
		ChangedPaths: []string{path},
	})
	require.NoError(t, err)
	created, err := store.GetNamespaceByName(context.Background(), "body-store")
	require.NoError(t, err)
	assert.Equal(t, "Initial namespace body.\n", created.Body)
	assert.Equal(t, map[string]string{"channel": "stable"}, created.Labels)
	assert.Equal(t, map[string]string{"owner": "platform"}, created.Annotations)
	assert.Equal(t, int64(1), created.Generation)

	current = b
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  a,
		NewCommitSha:  b,

		RefName:      "refs/heads/main",
		ChangedPaths: []string{path},
	})
	require.NoError(t, err)
	updated, err := store.GetNamespaceByName(context.Background(), "body-store")
	require.NoError(t, err)
	assert.Equal(t, "Updated namespace body.\n", updated.Body)
	assert.Equal(t, map[string]string{"channel": "preview"}, updated.Labels)
	assert.Equal(t, int64(2), updated.Generation)
	assert.Equal(t, "2", updated.ResourceVersion)
	assert.Equal(t, created.UID, updated.UID)
}

func TestAdmitResources_NamespaceOlderCommitCannotOverwriteNewerAdmission(t *testing.T) {
	store := newNamespacePolicyDatastore(t)
	initial := strings.Repeat("c", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	path := "namespaces/race-store.md"
	seedNamespaceForReplicaRace(t, store, "race-store", "Initial Revision", initial, path)
	files := map[string]map[string][]byte{
		initial: {path: namespaceManifest("race-store", "Initial Revision", "ORGANIZATION")},
		a:       {path: namespaceManifest("race-store", "Older Revision", "ORGANIZATION")},
		b:       {path: namespaceManifest("race-store", "Newer Revision", "ORGANIZATION")},
	}

	var mu sync.Mutex
	current := a
	blockFirstARead := true
	olderReadStarted := make(chan struct{})
	releaseOlder := make(chan struct{})
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, ref string) ([]string, error) {
			mu.Lock()
			tree := files[ref]
			mu.Unlock()
			paths := make([]string, 0, len(tree))
			for filePath := range tree {
				paths = append(paths, filePath)
			}
			sort.Strings(paths)
			return paths, nil
		},
		readFileFunc: func(_ context.Context, _, path, ref string) ([]byte, error) {
			mu.Lock()
			block := ref == a && blockFirstARead
			if block {
				blockFirstARead = false
			}
			content := files[ref][path]
			mu.Unlock()
			if block {
				close(olderReadStarted)
				<-releaseOlder
			}
			return content, nil
		},
		resolveRefFunc: func(_ context.Context, _, _ string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			return current, nil
		},
	}
	olderServer := newCatalogServer(t, store, git)
	newerServer := newCatalogServer(t, store, git)
	olderDone := make(chan error, 1)
	go func() {
		_, err := olderServer.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
			Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
			RepositoryId:  testRepoID,
			OldCommitSha:  initial,
			NewCommitSha:  a,

			RefName:      "refs/heads/main",
			ChangedPaths: []string{path},
		})
		olderDone <- err
	}()

	select {
	case <-olderReadStarted:
	case <-time.After(time.Second):
		t.Fatal("older admission did not verify and begin reading its commit")
	}

	mu.Lock()
	current = b
	mu.Unlock()
	_, err := newerServer.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  a,
		NewCommitSha:  b,

		RefName:      "refs/heads/main",
		ChangedPaths: []string{path},
	})
	require.NoError(t, err)

	close(releaseOlder)
	select {
	case err := <-olderDone:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("older admission did not finish")
	}

	namespace, err := store.GetNamespaceByName(context.Background(), "race-store")
	require.NoError(t, err)
	assert.Equal(t, "Newer Revision", namespace.Title)
	assert.Equal(t, b, namespace.GitCommitSHA)
	assert.Equal(t, "main@sha1:"+b, namespace.Revision)
}

func TestAdmitResources_NamespaceBootstrapNameRejected(t *testing.T) {
	store := newNamespacePolicyDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	current := a
	path := "namespaces/default.md"
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {path: namespaceManifest("default", "Changed Default", "ORGANIZATION")},
	})
	srv := newCatalogServer(t, store, git)

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  zero,
		NewCommitSha:  a,

		RefName:      "refs/heads/main",
		ChangedPaths: []string{path},
	})
	require.NoError(t, err)

	bootstrap, err := store.GetNamespaceByName(context.Background(), "default")
	require.NoError(t, err)
	assert.NotEqual(t, "Changed Default", bootstrap.Title)
	assert.Equal(t, datastore.NamespaceTierOrganization, bootstrap.Tier)
}

// T011a: blob with valid frontmatter → accepted=true, empty errors
func TestValidateResources_ValidBlob_Accepted(t *testing.T) {
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "products/widget.md", BlobOid: "abc", Content: []byte(validProduct)},
		}}},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted, "expected accepted=true for valid blob")
	assert.Empty(t, resp.Errors, "expected no errors for valid blob")
}

// T011b: blob with `status:` key → accepted=false, error names `status` and `system-managed`
func TestValidateResources_StatusKey_Rejected(t *testing.T) {
	content := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: bad
  namespace: gitstore
spec:
  title: Bad
status:
  phase: ready
---
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "products/bad.md", BlobOid: "abc", Content: []byte(content)},
		}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted, "expected accepted=false for status key")
	require.NotEmpty(t, resp.Errors)
	msgs := collectMessages(resp.Errors)
	assert.True(t, containsSubstring(msgs, "status"), "expected 'status' in error message")
	assert.True(t, containsSubstring(msgs, "system-managed"), "expected 'system-managed' in error message")
}

// T011c: blob with `spec.title` > 200 chars → accepted=false, error names `spec.title` and limit
func TestValidateResources_TitleTooLong_Rejected(t *testing.T) {
	longTitle := strings.Repeat("x", 201)
	content := "---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Product\nmetadata:\n  name: long\n  namespace: gitstore\nspec:\n  title: " + longTitle + "\n---\n"
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "products/long.md", BlobOid: "abc", Content: []byte(content)},
		}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	require.NotEmpty(t, resp.Errors)
	msgs := collectMessages(resp.Errors)
	assert.True(t, containsSubstring(msgs, "spec.title") || containsSubstring(msgs, "title"), "expected title in error")
	assert.True(t, containsSubstring(msgs, "200") || containsSubstring(msgs, "maximum"), "expected length limit in error")
}

// T011d: two blobs one valid one invalid → accepted=false, only invalid blob produces errors
func TestValidateResources_TwoBlobsOneInvalid_AllProcessed(t *testing.T) {
	badContent := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: bad
  namespace: gitstore
spec:
  title: Bad
status:
  phase: ready
---
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "products/widget.md", BlobOid: "aaa", Content: []byte(validProduct)},
			{Path: "products/bad.md", BlobOid: "bbb", Content: []byte(badContent)},
		}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted, "expected rejected because one blob is invalid")
	// All errors should reference the invalid blob path
	for _, e := range resp.Errors {
		assert.Equal(t, "products/bad.md", e.FilePath, "error should reference the bad blob")
	}
}

// T011e: blob without `---` prefix → treated as no-op, no error
func TestValidateResources_NonfrontmatterBlob_NoError(t *testing.T) {
	content := []byte("This is a plain README without frontmatter.\n")
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "README.md", BlobOid: "abc", Content: content},
		}}},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted, "non-frontmatter blobs must be no-ops")
	assert.Empty(t, resp.Errors)
}

// ---- helpers ----

func collectMessages(errs []*catalogv1.ValidationError) []string {
	msgs := make([]string, len(errs))
	for i, e := range errs {
		msgs[i] = e.Message + " " + e.Field + " " + e.Constraint
	}
	return msgs
}

func containsSubstring(msgs []string, sub string) bool {
	for _, m := range msgs {
		if strings.Contains(strings.ToLower(m), strings.ToLower(sub)) {
			return true
		}
	}
	return false
}

// TestValidateResources_EmptyBlobs ensures empty input is accepted with no errors.
func TestValidateResources_EmptyBlobs_Accepted(t *testing.T) {
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: nil}},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Empty(t, resp.Errors)
}

// ---------------------------------------------------------------------------
// T020: AdmitResources tests
// ---------------------------------------------------------------------------

// mockGitReader is a test double for the GitReader interface used by AdmitResources.
type mockGitReader struct {
	listFilesFunc  func(ctx context.Context, repositoryID, prefix, ref string) ([]string, error)
	readFileFunc   func(ctx context.Context, repositoryID, path, ref string) ([]byte, error)
	resolveRefFunc func(ctx context.Context, repositoryID, ref string) (string, error)
}

func (m *mockGitReader) ListFiles(ctx context.Context, repositoryID, prefix, ref string) ([]string, error) {
	return m.listFilesFunc(ctx, repositoryID, prefix, ref)
}

func (m *mockGitReader) ReadFile(ctx context.Context, repositoryID, path, ref string) ([]byte, error) {
	return m.readFileFunc(ctx, repositoryID, path, ref)
}

func (m *mockGitReader) ResolveRef(ctx context.Context, repositoryID, ref string) (string, error) {
	if m.resolveRefFunc != nil {
		return m.resolveRefFunc(ctx, repositoryID, ref)
	}
	return "", nil
}

// makeProduct builds a valid product blob for a given name.
func makeProduct(name string) []byte {
	return []byte("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Product\nmetadata:\n  name: " + name + "\n  namespace: gitstore\nspec:\n  title: " + name + "\n---\n")
}

func makeFile(name string) []byte {
	return []byte("---\napiVersion: storage.gitstore.dev/v1beta1\nkind: File\nmetadata:\n  namespace: gitstore\n  name: " + name + "\nspec:\n  contentType: image/jpeg\n  provider: s3\n  source:\n    uri: s3://bucket/" + name + ".jpg\n---\nAlt text")
}

func makeFileWithContentType(name, contentType string) []byte {
	return []byte("---\napiVersion: storage.gitstore.dev/v1beta1\nkind: File\nmetadata:\n  namespace: gitstore\n  name: " + name + "\nspec:\n  contentType: " + contentType + "\n  provider: s3\n  source:\n    uri: s3://bucket/" + name + "\n---\nAlt text")
}

func TestValidateAndAdmitResources_File(t *testing.T) {
	store := newTestDatastore(t)
	commit := strings.Repeat("f", 40)
	git := &mockGitReader{
		listFilesFunc: func(context.Context, string, string, string) ([]string, error) {
			return []string{"files/hero.md"}, nil
		},
		readFileFunc: func(context.Context, string, string, string) ([]byte, error) {
			return makeFile("hero"), nil
		},
	}

	srv := newCatalogServer(t, store, git, func(deps *cataloggrpc.ServerDeps) {
		deps.IDGenerator = apiruntime.NewSequenceIDGenerator("11111111-1111-7111-8111-111111111113")
	})
	validation, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "files/hero.md", Content: makeFile("hero")}}}},
	})
	require.NoError(t, err)
	require.True(t, validation.Accepted)
	invalid, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "files/bad.md", Content: []byte("---\napiVersion: storage.gitstore.dev/v1beta1\nkind: File\nmetadata:\n  namespace: gitstore\n  name: bad\nspec:\n  contentType: image/jpeg\n  provider: unsupported\n  source:\n    uri: s3://bucket/bad\n---\n")}}}},
	})
	require.NoError(t, err)
	require.False(t, invalid.Accepted)
	require.NotEmpty(t, invalid.Errors)
	assert.Contains(t, invalid.Errors[0].Message, "spec.provider")
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID, NewCommitSha: commit, RefName: "refs/heads/main",
	})
	require.NoError(t, err)
	file, err := store.GetFileByName(context.Background(), "gitstore", "hero")
	require.NoError(t, err)
	require.Equal(t, "Alt text", file.Body)
	var status catalog.FileStatus
	require.NoError(t, json.Unmarshal(file.Status, &status))
	require.Len(t, status.Conditions, 2)
	require.Equal(t, catalog.ConditionAdmissionAccepted, status.Conditions[0].Type)
	require.Equal(t, catalog.ConditionReady, status.Conditions[1].Type)
}

func TestValidateResources_FileDuplicateIdentityRejected(t *testing.T) {
	srv := newCatalogServer(t, newTestDatastore(t), nil)
	content := []byte("---\napiVersion: storage.gitstore.dev/v1beta1\nkind: File\nmetadata:\n  name: hero\n  namespace: gitstore\nspec:\n  contentType: image/jpeg\n  provider: s3\n  source:\n    uri: s3://bucket/hero\n---\n")
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "files/hero.md", Content: content},
			{Path: "files/hero-copy.md", Content: content},
		}}},
	})
	require.NoError(t, err)
	require.False(t, resp.Accepted)
	require.NotEmpty(t, resp.Errors)
	assert.Contains(t, resp.Errors[0].Message, "duplicate resource identity")
}

func TestValidateResources_FileAggregatesVariantAndCredentialsErrors(t *testing.T) {
	srv := newCatalogServer(t, newTestDatastore(t), nil)
	content := []byte("---\napiVersion: storage.gitstore.dev/v1beta1\nkind: File\nmetadata:\n  name: broken\n  namespace: gitstore\nspec:\n  contentType: image/jpeg\n  provider: s3\n  source:\n    uri: s3://bucket/broken\n    credentialsRef:\n      kind: CredentialsRef\n      type: aws-access-key/v1\n      secretRef:\n        kind: SecretRef\n        name: cloud\n        namespace: other\n  processing:\n    image:\n      variants:\n        - name: \"\"\n---\n")
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "files/broken.md", Content: content}}}},
	})
	require.NoError(t, err)
	require.False(t, resp.Accepted)
	require.GreaterOrEqual(t, len(resp.Errors), 2)
	messages := collectMessages(resp.Errors)
	assert.Contains(t, strings.Join(messages, "\n"), "credentialsRef.secretRef.namespace")
	assert.Contains(t, strings.Join(messages, "\n"), "variants[0].name")
}

func TestAdmitResources_FileContentTypeIsImmutable(t *testing.T) {
	store := newTestDatastore(t)
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	current := a
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"files/hero.md": makeFileWithContentType("hero", "image/jpeg")},
		b: {"files/hero.md": makeFileWithContentType("hero", "image/png")},
		c: {"files/hero.md": []byte("---\napiVersion: storage.gitstore.dev/v1beta1\nkind: File\nmetadata:\n  namespace: gitstore\n  name: hero\nspec:\n  contentType: image/jpeg\n  provider: s3\n  source:\n    uri: s3://bucket/hero\n---\nUpdated alt text")},
	})
	srv := newCatalogServer(t, store, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID, NewCommitSha: a, RefName: "refs/heads/main",
	})
	require.NoError(t, err)
	current = b
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID, OldCommitSha: a, NewCommitSha: b, RefName: "refs/heads/main",
	})
	require.NoError(t, err)
	file, err := store.GetFileByName(context.Background(), "gitstore", "hero")
	require.NoError(t, err)
	assert.Contains(t, string(file.Spec), `"ContentType":"image/jpeg"`)
	current = c
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID, OldCommitSha: b, NewCommitSha: c, RefName: "refs/heads/main",
	})
	require.NoError(t, err)
	file, err = store.GetFileByName(context.Background(), "gitstore", "hero")
	require.NoError(t, err)
	assert.Equal(t, "Updated alt text", file.Body)
}

func TestValidateResources_FileContentTypeIsImmutable(t *testing.T) {
	srv := newCatalogServer(t, newTestDatastore(t), nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{
			OldBlobs:      []*catalogv1.ResourceBlob{{Path: "files/hero.md", Content: makeFileWithContentType("hero", "image/jpeg")}},
			ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "files/hero.md", Content: makeFileWithContentType("hero", "image/png")}},
		}},
	})
	require.NoError(t, err)
	require.False(t, resp.Accepted)
	require.Len(t, resp.Errors, 1)
	assert.Equal(t, "spec.contentType", resp.Errors[0].Field)
	assert.Contains(t, resp.Errors[0].Message, "immutable")
}

// T020a: valid commit_sha with one product file → CreateProduct called with correct spec fields
func TestAdmitResources_NewProduct_Created(t *testing.T) {
	memStore := newTestDatastore(t)
	now := time.Date(2026, 6, 11, 12, 0, 0, 0, time.UTC)
	const uid = "11111111-1111-7111-8111-111111111111"
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			return makeProduct("widget"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git, func(deps *cataloggrpc.ServerDeps) {
		deps.Clock = apiruntime.NewFixedClock(now)
		deps.IDGenerator = apiruntime.NewSequenceIDGenerator(uid)
	})
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "alice", AuthMethod: "static-users"}},
	})
	require.NoError(t, err)

	p, err := memStore.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	assert.Equal(t, "widget", p.Name)
	assert.Equal(t, int64(1), p.Generation)
	assert.Equal(t, uid, p.UID)
	assert.Equal(t, now, p.CreationTimestamp)
	assert.Equal(t, "alice", p.CreationActor)
	assert.Equal(t, now, p.UpdateTimestamp)
	assert.Equal(t, "alice", p.UpdateActor)
	assert.Equal(t, "main@sha1:"+strings.Repeat("a", 40), p.Revision)
	var spec catalog.ProductSpec
	require.NoError(t, json.Unmarshal(p.Spec, &spec))
	assert.Equal(t, "ACTIVE", spec.Lifecycle.State)

	var status catalog.ProductStatus
	require.NoError(t, json.Unmarshal(p.Status, &status))
	assert.Equal(t, int64(1), status.ObservedGeneration)
	assert.Equal(t, p.Revision, status.LastAppliedRevision)
	require.Len(t, status.Conditions, 1)
	assert.Equal(t, catalog.ConditionAdmissionAccepted, status.Conditions[0].Type)
	assert.Equal(t, catalog.ConditionTrue, status.Conditions[0].Status)
	assert.Equal(t, now, status.Conditions[0].LastTransitionTime)
}

// makeProductWithCategoryRef builds a valid product blob for a given name
// and categoryRef.
func makeProductWithCategoryRef(name, categoryRef string) []byte {
	return []byte("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Product\nmetadata:\n  name: " + name + "\n  namespace: gitstore\nspec:\n  title: " + name + "\n  categoryRef:\n    name: " + categoryRef + "\n---\n")
}

// journalEvents returns the committed durable-journal events of kind, in
// journal order. Admission no longer publishes to a process-local bus: every
// committed write reaches watchers through the shared journal.
func journalEvents(t *testing.T, store datastore.Datastore, kind string) []datastore.ResourceWatchEvent {
	t.Helper()
	journal := store.(datastore.ResourceWatchCapable).ResourceWatchJournal()
	all, err := journal.ReadAfter(context.Background(), datastore.ResourceWatchCursor{}, 1000)
	require.NoError(t, err)
	var out []datastore.ResourceWatchEvent
	for _, event := range all {
		if event.Kind == kind {
			out = append(out, event)
		}
	}
	return out
}

// T006 (spec 042): a product created with a categoryRef is journaled as
// Added with the correct Namespace/Name.
func TestAdmitResources_NewProductWithCategoryRef_JournalsAddedEvent(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			return makeProductWithCategoryRef("widget", "electronics"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git)

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	events := journalEvents(t, memStore, "Product")
	require.Len(t, events, 1)
	assert.Equal(t, datastore.ResourceWatchAdded, events[0].Type)
	assert.Equal(t, "gitstore", events[0].Namespace)
	assert.Equal(t, "widget", events[0].Name)
}

// T025 (spec 042): every committed Product update, whether it changes the
// categoryRef or only other spec fields, is journaled as Modified so
// downstream category counts and generic watchers observe it.
func TestAdmitResources_UpdateProduct_JournalsModifiedEvents(t *testing.T) {
	memStore := newTestDatastore(t)
	ref, title := "electronics", "Widget"
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return []byte("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Product\nmetadata:\n  name: widget\n  namespace: gitstore\nspec:\n  title: " + title + "\n  categoryRef:\n    name: " + ref + "\n---\n"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git)
	admit := func(sha string) {
		t.Helper()
		_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
			Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
			RepositoryId:  testRepoID,
			NewCommitSha:  strings.Repeat(sha, 40),
			RefName:       "refs/heads/main",
		})
		require.NoError(t, err)
	}

	admit("a")
	ref = "computers"
	admit("b")
	title = "Widget Deluxe"
	admit("c")

	events := journalEvents(t, memStore, "Product")
	require.Len(t, events, 3)
	assert.Equal(t, datastore.ResourceWatchAdded, events[0].Type)
	for _, event := range events[1:] {
		assert.Equal(t, datastore.ResourceWatchModified, event.Type)
		assert.Equal(t, "widget", event.Name)
	}

	p, err := memStore.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	assert.Contains(t, string(p.Spec), "Widget Deluxe", "the non-categoryRef change must still be persisted")
}

// T020b: product already exists → UpdateProduct called; uid and creationTimestamp preserved,
// generation and resourceVersion incremented
func TestAdmitResources_ExistingProduct_Updated(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, ref string) ([]byte, error) {
			if strings.HasPrefix(ref, "b") {
				return append(makeProduct("widget"), []byte("updated body")...), nil
			}
			return makeProduct("widget"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)

	// First admission — creates the product
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "alice", AuthMethod: "static-users"}},
	})
	require.NoError(t, err)

	p1, err := memStore.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	uid1 := p1.UID
	ts1 := p1.CreationTimestamp
	gen1 := p1.Generation

	// Second admission — updates the product
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("b", 40),
		RefName:       "refs/heads/main",
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "bob", AuthMethod: "static-users"}},
	})
	require.NoError(t, err)

	p2, err := memStore.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	assert.Equal(t, uid1, p2.UID, "UID must be preserved on update")
	assert.Equal(t, ts1, p2.CreationTimestamp, "creationTimestamp must be preserved on update")
	assert.Greater(t, p2.Generation, gen1, "generation must be incremented")
	assert.Equal(t, "alice", p2.CreationActor, "updates must preserve the original author")
	assert.Equal(t, "bob", p2.UpdateActor, "updates must retain the admitted actor for audit")
}

// T020c: two product files in one commit → both stored independently
func TestAdmitResources_TwoProducts_BothStored(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/alpha.md", "products/beta.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			if strings.Contains(path, "alpha") {
				return makeProduct("alpha"), nil
			}
			return makeProduct("beta"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	_, err = memStore.GetProductByName(context.Background(), "gitstore", "alpha")
	require.NoError(t, err, "alpha must be stored")
	_, err = memStore.GetProductByName(context.Background(), "gitstore", "beta")
	require.NoError(t, err, "beta must be stored")
}

// T020d: one file parse failure in multi-product commit → failure logged, other product stored (FR-011)
func TestAdmitResources_OneParseFailure_OtherStored(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/good.md", "products/bad.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			if strings.Contains(path, "good") {
				return makeProduct("good"), nil
			}
			// bad product has status key — will fail parse
			return []byte("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Product\nmetadata:\n  name: bad\n  namespace: gitstore\nspec:\n  title: Bad\nstatus:\n  phase: ready\n---\n"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err, "AdmitResources must not fail even when one product parse fails")

	_, err = memStore.GetProductByName(context.Background(), "gitstore", "good")
	require.NoError(t, err, "good product must be stored despite bad product failure")

	_, err = memStore.GetProductByName(context.Background(), "gitstore", "bad")
	assert.Error(t, err, "bad product must not be stored")
}

// T020e: stored product has AdmissionAccepted: True condition (FR-009)
func TestAdmitResources_AdmissionAcceptedConditionSet(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeProduct("widget"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	p, err := memStore.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	require.NotEmpty(t, p.Status, "status must be set")

	// Decode status JSON and check AdmissionAccepted condition
	var status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	}
	require.NoError(t, json.Unmarshal(p.Status, &status))
	var found bool
	for _, c := range status.Conditions {
		if c.Type == "AdmissionAccepted" && c.Status == "True" {
			found = true
			break
		}
	}
	assert.True(t, found, "AdmissionAccepted: True condition must be set")
}

// ---------------------------------------------------------------------------
// T019: ValidateResources — CategoryTaxonomy schema validation
// ---------------------------------------------------------------------------

const validCategoryTaxonomy = `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  name: electronics
  namespace: gitstore
spec:
  title: Electronics
---

A category for electronic products.
`

func TestValidateResources_CategoryTaxonomy_Accepted(t *testing.T) {
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "categories/electronics.md", BlobOid: "abc", Content: []byte(validCategoryTaxonomy)},
		}}},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Empty(t, resp.Errors)
}

func TestValidateResources_CategoryTaxonomy_MissingTitle_Rejected(t *testing.T) {
	content := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  name: electronics
  namespace: gitstore
spec: {}
---
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "categories/electronics.md", BlobOid: "abc", Content: []byte(content)},
		}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	require.NotEmpty(t, resp.Errors)
	msgs := collectMessages(resp.Errors)
	assert.True(t, containsSubstring(msgs, "spec.title"), "expected spec.title in error")
}

func TestValidateResources_CategoryTaxonomy_MissingName_Rejected(t *testing.T) {
	content := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata: {}
spec:
  title: Electronics
---
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "categories/electronics.md", BlobOid: "abc", Content: []byte(content)},
		}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	require.NotEmpty(t, resp.Errors)
	msgs := collectMessages(resp.Errors)
	assert.True(t, containsSubstring(msgs, "metadata.name"), "expected metadata.name in error")
}

func TestValidateResources_CategoryTaxonomy_StatusKey_Rejected(t *testing.T) {
	content := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  namespace: gitstore
  name: electronics
spec:
  title: Electronics
status:
  phase: ready
---
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "categories/electronics.md", BlobOid: "abc", Content: []byte(content)},
		}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	msgs := collectMessages(resp.Errors)
	assert.True(t, containsSubstring(msgs, "status"), "expected 'status' in error message")
}

func TestValidateResources_UnknownKind_Rejected(t *testing.T) {
	content := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: UnknownKind
metadata:
  name: foo
spec:
  title: Foo
---
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "things/foo.md", BlobOid: "abc", Content: []byte(content)},
		}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	msgs := collectMessages(resp.Errors)
	assert.True(t, containsSubstring(msgs, "not a recognized"), "expected 'not a recognized' in error")
}

func TestValidateResources_ProductAndCategoryTaxonomy_BothValidated(t *testing.T) {
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{
			{Path: "products/widget.md", BlobOid: "abc", Content: []byte(validProduct)},
			{Path: "categories/electronics.md", BlobOid: "def", Content: []byte(validCategoryTaxonomy)},
		}}},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Empty(t, resp.Errors)
}

func TestValidateResources_ProductLifecycleState(t *testing.T) {
	srv := newCatalogServer(t, nil, nil)
	for _, tc := range []struct {
		name, state string
		accepted    bool
	}{
		{name: "active", state: "ACTIVE", accepted: true},
		{name: "retired", state: "RETIRED", accepted: true},
		{name: "invalid", state: "ARCHIVED", accepted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := strings.Replace(string(makeProduct("widget")), "  title: widget", "  title: widget\n  lifecycle:\n    state: "+tc.state, 1)
			response, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{RepositoryId: testRepoID, Trees: []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: []byte(content)}}}}})
			require.NoError(t, err)
			assert.Equal(t, tc.accepted, response.Accepted)
		})
	}
}

// ---------------------------------------------------------------------------
// T020: AdmitResources — CategoryTaxonomy admission
// ---------------------------------------------------------------------------

func makeCategoryTaxonomy(name string) []byte {
	return []byte(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  name: ` + name + `
  namespace: gitstore
spec:
  title: ` + strings.ToUpper(name[:1]) + name[1:] + `
---

Category body.
`)
}

func TestAdmitResources_CategoryTaxonomy_Created(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, ref string) ([]byte, error) {
			if strings.HasPrefix(ref, "b") {
				return append(makeCategoryTaxonomy("electronics"), []byte("updated body")...), nil
			}
			return makeCategoryTaxonomy("electronics"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	got, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	assert.Equal(t, "electronics", got.Name)
	assert.Equal(t, int64(1), got.Generation)
	assert.NotEmpty(t, got.UID)
	assert.False(t, got.CreationTimestamp.IsZero())
}

func TestAdmitResources_CategoryTaxonomy_Updated(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, ref string) ([]byte, error) {
			if strings.HasPrefix(ref, "b") {
				return append(makeCategoryTaxonomy("electronics"), []byte("updated body")...), nil
			}
			return makeCategoryTaxonomy("electronics"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)

	// First admission
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c1, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	uid1 := c1.UID
	gen1 := c1.Generation

	// Second admission — update
	_, err = srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("b", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c2, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	assert.Equal(t, uid1, c2.UID, "UID must be preserved on update")
	assert.Greater(t, c2.Generation, gen1, "generation must be incremented")
}

func TestAdmitResources_CategoryTaxonomy_AdmissionAcceptedCondition(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeCategoryTaxonomy("electronics"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)

	var status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	}
	require.NoError(t, json.Unmarshal(c.Status, &status))
	var found bool
	for _, cond := range status.Conditions {
		if cond.Type == "AdmissionAccepted" && cond.Status == "True" {
			found = true
			break
		}
	}
	assert.True(t, found, "AdmissionAccepted: True condition must be set")
}

func TestAdmitResources_CategoryTaxonomy_RootAncestorPath(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeCategoryTaxonomy("electronics"), nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	assert.Equal(t, "electronics", c.AncestorPath, "root category AncestorPath must equal its own name")
	assert.Equal(t, "", c.ParentName, "root category ParentName must be empty")
}

// ---------------------------------------------------------------------------
// T029: Cycle detection
// ---------------------------------------------------------------------------

func makeCategoryTaxonomyWithParent(name, parentName string) []byte {
	return []byte(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  name: ` + name + `
  namespace: gitstore
spec:
  title: ` + name + `
  parentRef:
    name: ` + parentName + `
---
`)
}

func deletionValidationTree(oldResources, proposedResources map[string][]byte) *catalogv1.ResourceValidationTree {
	toBlobs := func(resources map[string][]byte) []*catalogv1.ResourceBlob {
		blobs := make([]*catalogv1.ResourceBlob, 0, len(resources))
		for path, content := range resources {
			blobs = append(blobs, &catalogv1.ResourceBlob{
				Path:    path,
				BlobOid: path,
				Content: content,
			})
		}
		return blobs
	}
	return &catalogv1.ResourceValidationTree{
		OldBlobs:      toBlobs(oldResources),
		ProposedBlobs: toBlobs(proposedResources),
	}
}

func TestValidateResourceDeletionsCategoryTaxonomyUsesProposedTree(t *testing.T) {
	srv := newCatalogServer(t, newTestDatastore(t), nil)
	parent := makeCategoryTaxonomy("parent")
	child := makeCategoryTaxonomyWithParent("child", "parent")
	reparentedChild := makeCategoryTaxonomyWithParent("child", "other-parent")
	implicitParent := []byte(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  namespace: gitstore
  name: implicit-parent
spec:
  title: Parent
---
`)
	implicitChild := []byte(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  namespace: gitstore
  name: implicit-child
spec:
  title: Child
  parentRef:
    name: implicit-parent
---
`)
	productWithCategory := []byte(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: widget
  namespace: gitstore
spec:
  title: Widget
  categoryRef:
    name: parent
---
`)

	tests := []struct {
		name     string
		tree     *catalogv1.ResourceValidationTree
		accepted bool
	}{
		{
			name: "parent only deletion is rejected",
			tree: deletionValidationTree(
				map[string][]byte{
					"categories/parent.md": parent,
					"categories/child.md":  child,
				},
				map[string][]byte{"categories/child.md": child},
			),
			accepted: false,
		},
		{
			name: "implicit namespace parent deletion is rejected",
			tree: deletionValidationTree(
				map[string][]byte{
					"categories/parent.md": implicitParent,
					"categories/child.md":  implicitChild,
				},
				map[string][]byte{"categories/child.md": implicitChild},
			),
			accepted: false,
		},
		{
			name: "atomic parent and child deletion is accepted",
			tree: deletionValidationTree(
				map[string][]byte{
					"categories/parent.md": parent,
					"categories/child.md":  child,
				},
				map[string][]byte{},
			),
			accepted: true,
		},
		{
			name: "atomic child reparenting is accepted",
			tree: deletionValidationTree(
				map[string][]byte{
					"categories/parent.md": parent,
					"categories/child.md":  child,
				},
				map[string][]byte{"categories/child.md": reparentedChild},
			),
			accepted: true,
		},
		{
			name: "product only dependency is accepted",
			tree: deletionValidationTree(
				map[string][]byte{
					"categories/parent.md": parent,
					"products/widget.md":   productWithCategory,
				},
				map[string][]byte{"products/widget.md": productWithCategory},
			),
			accepted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, err := srv.ValidateResourceDeletions(context.Background(),
				&catalogv1.ValidateResourceDeletionsRequest{
					RepositoryId: testRepoID,
					Trees:        []*catalogv1.ResourceValidationTree{tt.tree},
				})
			require.NoError(t, err)
			assert.Equal(t, tt.accepted, response.Accepted)
			if !tt.accepted {
				assert.Equal(t, "child categories present", response.Reason)
			}
		})
	}
}

func TestValidateResourceDeletionsCategoryTaxonomyRejectsIndexedChildOutsideProposedTree(t *testing.T) {
	store := newTestDatastore(t)
	ctx := context.Background()
	require.NoError(t, store.CreateRepository(ctx, &datastore.Repository{
		UID: wrongNamespaceRepoID, Namespace: "gitstore", Name: "other-catalog",
	}))
	parent := &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000311", Namespace: "gitstore", Name: "parent",
		RepositoryID: testRepoID, ResourceVersion: "1", APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy",
	}
	child := &datastore.CategoryTaxonomy{
		UID: "00000000-0000-0000-0000-000000000312", Namespace: "gitstore", Name: "child",
		RepositoryID: wrongNamespaceRepoID, ResourceVersion: "1", APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy",
		OwnerReferences: []byte(`[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"CategoryTaxonomy","name":"parent","uid":"00000000-0000-0000-0000-000000000311","repositoryID":"00000000-0000-0000-0000-000000000001","blockOwnerDeletion":true}]`),
	}
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, parent))
	require.NoError(t, store.CreateCategoryTaxonomy(ctx, child))

	srv := newCatalogServer(t, store, nil)
	response, err := srv.ValidateResourceDeletions(ctx, &catalogv1.ValidateResourceDeletionsRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{deletionValidationTree(
			map[string][]byte{"categories/parent.md": makeCategoryTaxonomy("parent")},
			map[string][]byte{},
		)},
	})
	require.NoError(t, err)
	assert.False(t, response.Accepted)
	assert.Equal(t, "child categories present", response.Reason)
}

func TestValidateResourceDeletionsRejectsProductOnlyTreeWithBlockingVariant(t *testing.T) {
	store := newTestDatastore(t)
	ctx := context.Background()
	product := &datastore.Product{
		UID: "00000000-0000-0000-0000-000000000401", Namespace: "gitstore", Name: "widget",
		RepositoryID: testRepoID, ResourceVersion: "1", APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
	}
	variant := &datastore.ProductVariant{
		UID: "00000000-0000-0000-0000-000000000402", Namespace: "gitstore", Name: "red", SKU: "SKU-RED",
		RepositoryID: testRepoID, ResourceVersion: "1", APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant",
		ProductRefName:  "widget",
		OwnerReferences: []byte(`[{"apiVersion":"catalog.gitstore.dev/v1beta1","kind":"Product","name":"widget","uid":"00000000-0000-0000-0000-000000000401","repositoryID":"00000000-0000-0000-0000-000000000001","blockOwnerDeletion":true}]`),
	}
	require.NoError(t, store.CreateProduct(ctx, product))
	require.NoError(t, store.CreateProductVariant(ctx, testutil.ProductVariantSource(variant)))

	srv := newCatalogServer(t, store, nil)
	response, err := srv.ValidateResourceDeletions(ctx, &catalogv1.ValidateResourceDeletionsRequest{
		RepositoryId: testRepoID,
		Trees: []*catalogv1.ResourceValidationTree{{
			OldBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", BlobOid: "widget", Content: makeProduct("widget")}},
		}},
	})
	require.NoError(t, err)
	assert.False(t, response.Accepted)
	assert.Equal(t, "ProductVariants present", response.Reason)
}

func TestAdmitResources_IntraPushCycle_BothStoredWithAcyclicFalse(t *testing.T) {
	memStore := newTestDatastore(t)
	files := map[string][]byte{
		"categories/a.md": makeCategoryTaxonomyWithParent("a", "b"),
		"categories/b.md": makeCategoryTaxonomyWithParent("b", "a"),
	}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/a.md", "categories/b.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			return files[path], nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	for _, name := range []string{"a", "b"} {
		c, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", name)
		require.NoError(t, err, "category %q must be stored", name)

		var status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		}
		require.NoError(t, json.Unmarshal(c.Status, &status))
		var acyclicCond *struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		}
		for i := range status.Conditions {
			if status.Conditions[i].Type == "Acyclic" {
				acyclicCond = &status.Conditions[i]
				break
			}
		}
		require.NotNil(t, acyclicCond, "category %q must have Acyclic condition", name)
		assert.Equal(t, "False", acyclicCond.Status, "category %q in a cycle must have Acyclic=False", name)
	}
}

func TestAdmitResources_ValidChain_BothStoredWithAcyclicTrue(t *testing.T) {
	memStore := newTestDatastore(t)
	files := map[string][]byte{
		"categories/a.md": makeCategoryTaxonomy("a"),
		"categories/b.md": makeCategoryTaxonomyWithParent("b", "a"),
	}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/a.md", "categories/b.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			return files[path], nil
		},
	}

	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	for _, name := range []string{"a", "b"} {
		c, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", name)
		require.NoError(t, err)

		var status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		}
		require.NoError(t, json.Unmarshal(c.Status, &status))
		var acyclicCond *struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		}
		for i := range status.Conditions {
			if status.Conditions[i].Type == "Acyclic" {
				acyclicCond = &status.Conditions[i]
				break
			}
		}
		require.NotNil(t, acyclicCond, "category %q must have Acyclic condition", name)
		assert.Equal(t, "True", acyclicCond.Status, "category %q in valid chain must have Acyclic=True", name)
	}
}

// ---------------------------------------------------------------------------
// T030: Ancestor path computation
// ---------------------------------------------------------------------------

func TestAdmitResources_RootCategory_AncestorPathEqualsName(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeCategoryTaxonomy("electronics"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	assert.Equal(t, "electronics", c.AncestorPath)
}

func TestAdmitResources_ChildWithStoredParent_AncestorPathInherited(t *testing.T) {
	memStore := newTestDatastore(t)

	// First push: store parent
	git1 := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeCategoryTaxonomy("electronics"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git1)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	// Second push: child references stored parent
	git2 := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/computers.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeCategoryTaxonomyWithParent("computers", "electronics"), nil
		},
	}
	srv2 := newCatalogServer(t, memStore, git2)
	_, err = srv2.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("b", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	child, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "computers")
	require.NoError(t, err)
	assert.Equal(t, "electronics/computers", child.AncestorPath)
	assert.Equal(t, "electronics", child.ParentName)
	parent, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	var references []catalog.OwnerReference
	require.NoError(t, json.Unmarshal(child.OwnerReferences, &references))
	require.Len(t, references, 2)
	assert.Contains(t, references, catalog.OwnerReference{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy",
		Name: parent.Name, UID: parent.UID, BlockOwnerDeletion: true,
		RepositoryID: parent.RepositoryID,
	})
	assert.Contains(t, references, catalog.OwnerReference{
		APIVersion: "gitstore.dev/v1beta1", Kind: "Repository",
		Name: "catalog", UID: testRepoID, BlockOwnerDeletion: true, RepositoryID: testRepoID,
	})
}

func TestAdmitResources_CoCreation_ParentAndChildInSamePush(t *testing.T) {
	memStore := newTestDatastore(t)
	files := map[string][]byte{
		"categories/electronics.md": makeCategoryTaxonomy("electronics"),
		"categories/computers.md":   makeCategoryTaxonomyWithParent("computers", "electronics"),
	}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md", "categories/computers.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			return files[path], nil
		},
	}
	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	child, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "computers")
	require.NoError(t, err)
	assert.Equal(t, "electronics/computers", child.AncestorPath)
}

func TestAdmitResources_ChildWithMissingParent_TentativeRoot_ParentResolvedFalse(t *testing.T) {
	memStore := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/computers.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeCategoryTaxonomyWithParent("computers", "electronics"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "computers")
	require.NoError(t, err)
	// Parent not found → tentative root, AncestorPath == name
	assert.Equal(t, "computers", c.AncestorPath)

	var status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	}
	require.NoError(t, json.Unmarshal(c.Status, &status))
	for _, cond := range status.Conditions {
		if cond.Type == "ParentResolved" {
			assert.Equal(t, "False", cond.Status)
			return
		}
	}
	t.Fatal("ParentResolved condition not found")
}

func TestAdmitResources_DeepCoCreation_GrandchildAncestorPath(t *testing.T) {
	// Issue 3 regression: root→child→grandchild all in one push must produce
	// a three-segment AncestorPath for the grandchild, not just "child/grandchild".
	memStore := newTestDatastore(t)
	files := map[string][]byte{
		"categories/root.md":       makeCategoryTaxonomy("root"),
		"categories/child.md":      makeCategoryTaxonomyWithParent("child", "root"),
		"categories/grandchild.md": makeCategoryTaxonomyWithParent("grandchild", "child"),
	}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{
				"categories/root.md",
				"categories/child.md",
				"categories/grandchild.md",
			}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			return files[path], nil
		},
	}
	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	child, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "child")
	require.NoError(t, err)
	assert.Equal(t, "root/child", child.AncestorPath)

	grandchild, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", "grandchild")
	require.NoError(t, err)
	assert.Equal(t, "root/child/grandchild", grandchild.AncestorPath)
}

func TestAdmitResources_TailCycle_AllMembersMarkedAcyclicFalse(t *testing.T) {
	// Issue 6 regression: in the graph A→B→C→B (A is not in the cycle, B and C are),
	// both B and C must have Acyclic=False. Previously only one was flagged.
	memStore := newTestDatastore(t)
	files := map[string][]byte{
		"categories/a.md": makeCategoryTaxonomyWithParent("a", "b"),
		"categories/b.md": makeCategoryTaxonomyWithParent("b", "c"),
		"categories/c.md": makeCategoryTaxonomyWithParent("c", "b"),
	}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/a.md", "categories/b.md", "categories/c.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			return files[path], nil
		},
	}
	srv := newCatalogServer(t, memStore, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	getAcyclic := func(name string) string {
		t.Helper()
		c, err := memStore.GetCategoryTaxonomyByName(context.Background(), "gitstore", name)
		require.NoError(t, err, "category %q must be stored", name)
		var status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		}
		require.NoError(t, json.Unmarshal(c.Status, &status))
		for _, cond := range status.Conditions {
			if cond.Type == "Acyclic" {
				return cond.Status
			}
		}
		t.Fatalf("category %q missing Acyclic condition", name)
		return ""
	}

	assert.Equal(t, "True", getAcyclic("a"), "a is not in the cycle and must be Acyclic=True")
	assert.Equal(t, "False", getAcyclic("b"), "b is in the cycle and must be Acyclic=False")
	assert.Equal(t, "False", getAcyclic("c"), "c is in the cycle and must be Acyclic=False")
}

// ---------------------------------------------------------------------------
// T035: ValidateResources — Product single-category constraint
// ---------------------------------------------------------------------------

func TestValidateResources_Product_SingleCategoryRef_Accepted(t *testing.T) {
	blob := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: widget
  namespace: gitstore
spec:
  title: Widget
  categoryRef:
    name: electronics
    kind: CategoryTaxonomy
---

body
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: []byte(blob)}}}},
	})
	require.NoError(t, err)
	assert.True(t, resp.Accepted)
	assert.Empty(t, resp.Errors)
}

func TestValidateResources_Product_CategoryRefArray_Rejected(t *testing.T) {
	// YAML sequence cannot unmarshal into *ObjectReference — type mismatch.
	blob := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: widget
  namespace: gitstore
spec:
  categoryRef:
    - name: electronics
    - name: computers
---
body
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: []byte(blob)}}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	assert.NotEmpty(t, resp.Errors)
}

func TestValidateResources_Product_CategoryRefEmptyName_Rejected(t *testing.T) {
	blob := `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: Product
metadata:
  name: widget
  namespace: gitstore
spec:
  title: Widget
  categoryRef:
    kind: CategoryTaxonomy
---
body
`
	srv := newCatalogServer(t, nil, nil)
	resp, err := srv.ValidateResources(context.Background(), &catalogv1.ValidateResourcesRequest{
		RepositoryId: testRepoID,
		Trees:        []*catalogv1.ResourceValidationTree{{ProposedBlobs: []*catalogv1.ResourceBlob{{Path: "products/widget.md", Content: []byte(blob)}}}},
	})
	require.NoError(t, err)
	assert.False(t, resp.Accepted)
	require.NotEmpty(t, resp.Errors)
	assert.Contains(t, strings.ToLower(resp.Errors[0].Message), "categoryref.name")
}

// ---------------------------------------------------------------------------
// T038: AdmitResources — CategoryTaxonomy media admission
// ---------------------------------------------------------------------------

func TestAdmitResources_CategoryTaxonomy_MediaPreservedInSpec(t *testing.T) {
	const blob = `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  namespace: gitstore
  name: electronics
spec:
  title: Electronics
  media:
    - fileRef:
        name: electronics-hero
        kind: ImageFile
---
body
`
	store := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _ string, _ string) ([]byte, error) {
			return []byte(blob), nil
		},
	}
	srv := newCatalogServer(t, store, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  "abc123",
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c, err := store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	require.NotNil(t, c)

	// Media must be present in the stored Spec JSON blob.
	var spec struct {
		Media []struct {
			FileRef struct {
				Name string `json:"name"`
				Kind string `json:"kind"`
			} `json:"fileRef"`
		} `json:"media"`
	}
	require.NoError(t, json.Unmarshal(c.Spec, &spec))
	require.Len(t, spec.Media, 1)
	assert.Equal(t, "electronics-hero", spec.Media[0].FileRef.Name)
	assert.Equal(t, "ImageFile", spec.Media[0].FileRef.Kind)
}

func TestAdmitResources_CategoryTaxonomy_RequiredMediaAdmitted(t *testing.T) {
	// optional:false media is admitted without push rejection — File existence
	// check is deferred to controller (GH#244).
	const blob = `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  namespace: gitstore
  name: electronics
spec:
  title: Electronics
  media:
    - fileRef:
        name: required-hero
        kind: ImageFile
        optional: false
---
body
`
	store := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _ string, _ string) ([]byte, error) {
			return []byte(blob), nil
		},
	}
	srv := newCatalogServer(t, store, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  "abc123",
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c, err := store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	assert.NotNil(t, c)
}

func TestAdmitResources_CategoryTaxonomy_OptionalMediaAdmitted(t *testing.T) {
	const blob = `---
apiVersion: catalog.gitstore.dev/v1beta1
kind: CategoryTaxonomy
metadata:
  namespace: gitstore
  name: electronics
spec:
  title: Electronics
  media:
    - fileRef:
        name: optional-hero
        kind: ImageFile
        optional: true
---
body
`
	store := newTestDatastore(t)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"categories/electronics.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _ string, _ string) ([]byte, error) {
			return []byte(blob), nil
		},
	}
	srv := newCatalogServer(t, store, git)
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  "abc123",
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	c, err := store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	assert.NotNil(t, c)
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// newTestDatastore creates a fresh in-memory store pre-seeded with a namespace
// (identifier "gitstore") and a repository (ID "00000000-0000-0000-0000-000000000001") so that
// AdmitResources can resolve the namespace identifier from the push context.
func newTestDatastore(t *testing.T) datastore.Datastore {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	now := time.Now()
	ns := &datastore.Namespace{
		ID:                uuid.New().String(),
		Name:              "gitstore",
		Title:             "GitStore Test",
		Tier:              datastore.NamespaceTierOrganization,
		CreationTimestamp: now,
		CreationActor:     "test",
		UpdateTimestamp:   now,
		UpdateActor:       "test",
	}
	require.NoError(t, store.CreateNamespace(ctx, ns))

	repo := &datastore.Repository{
		UID:               testRepoID,
		Namespace:         ns.Name,
		Name:              "catalog",
		DefaultBranch:     "main",
		StorageClass:      "local",
		CreationTimestamp: now,
		CreationActor:     "test",
		UpdateTimestamp:   now,
		UpdateActor:       "test",
	}
	require.NoError(t, store.CreateRepository(ctx, repo))
	return store
}

func newNamespacePolicyDatastore(t *testing.T) datastore.Datastore {
	t.Helper()
	return testutil.NewNamespacePolicyDatastore(t, testRepoID, wrongNamespaceRepoID)
}

// ensure bytes import is used
var _ = bytes.NewReader

// ---------------------------------------------------------------------------
// T021: ExtraValidatingPolicies — injected policies run during AdmitResources
// ---------------------------------------------------------------------------

// recordingPolicy is a stub ValidatingAdmissionPolicy that records every
// AdmissionRequest it receives so tests can assert it was called.
type recordingPolicy struct {
	calls []admission.AdmissionRequest
}

func (p *recordingPolicy) Name() string { return "RecordingPolicy" }

func (p *recordingPolicy) Validate(_ context.Context, req admission.AdmissionRequest) admission.AdmissionDecision {
	p.calls = append(p.calls, req)
	return admission.DecisionAllow()
}

func makeProductVariant(name, sku string) []byte {
	return makeProductVariantWithProductRef(name, sku, "widget")
}

func makeProductVariantWithProductRef(name, sku, productRef string) []byte {
	return []byte(`---
apiVersion: catalog.gitstore.dev/v1beta1
kind: ProductVariant
metadata:
  name: ` + name + `
  namespace: gitstore
spec:
  title: ` + name + `
  sku: ` + sku + `
  productRef:
    name: ` + productRef + `
---
`)
}

func newTreeGitReader(current *string, files map[string]map[string][]byte) *mockGitReader {
	return &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, ref string) ([]string, error) {
			tree := files[ref]
			paths := make([]string, 0, len(tree))
			for path := range tree {
				paths = append(paths, path)
			}
			sort.Strings(paths)
			return paths, nil
		},
		readFileFunc: func(_ context.Context, _, path, ref string) ([]byte, error) {
			content, ok := files[ref][path]
			if !ok {
				return nil, grpcstatus.Error(codes.NotFound, "file not found")
			}
			return content, nil
		},
		resolveRefFunc: func(_ context.Context, _, _ string) (string, error) {
			return *current, nil
		},
	}
}

func admitDelta(t *testing.T, srv *catalogTestServer, oldCommit, newCommit string) {
	t.Helper()
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  oldCommit,
		NewCommitSha:  newCommit,
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)
}

type concurrentProductDeleteStore struct {
	datastore.Datastore
}

func (s *concurrentProductDeleteStore) DeleteProductWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error {
	current, err := s.GetProduct(ctx, uid)
	if err != nil {
		return err
	}
	snapshotVersion := current.ResourceVersion
	datastore.AdvanceProductSystemVersion(current)
	if err := s.UpdateProduct(ctx, current, snapshotVersion); err != nil {
		return err
	}
	return s.Datastore.DeleteProductWithResourceVersion(ctx, uid, expectedResourceVersion)
}

func (s *concurrentProductDeleteStore) MarkProductTerminating(ctx context.Context, uid, expectedResourceVersion, finalizer string, at time.Time) (*datastore.Product, error) {
	current, err := s.GetProduct(ctx, uid)
	if err != nil {
		return nil, err
	}
	snapshotVersion := current.ResourceVersion
	datastore.AdvanceProductSystemVersion(current)
	if err := s.UpdateProduct(ctx, current, snapshotVersion); err != nil {
		return nil, err
	}
	return s.Datastore.(datastore.ProductLifecycleStore).MarkProductTerminating(ctx, uid, expectedResourceVersion, finalizer, at)
}

func (s *concurrentProductDeleteStore) CompleteProductDeletion(ctx context.Context, uid, expectedResourceVersion string) error {
	return s.Datastore.(datastore.ProductLifecycleStore).CompleteProductDeletion(ctx, uid, expectedResourceVersion)
}

func (s *concurrentProductDeleteStore) HasBlockingOwnerDependents(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID string) (bool, error) {
	return s.Datastore.(datastore.OwnerReferenceStore).HasBlockingOwnerDependents(ctx, scope, ownerUID)
}

func (s *concurrentProductDeleteStore) ListBlockingOwnerDependents(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID, after string, limit int) (datastore.OwnerDependentPage, error) {
	return s.Datastore.(datastore.OwnerReferenceStore).ListBlockingOwnerDependents(ctx, scope, ownerUID, after, limit)
}

func (s *concurrentProductDeleteStore) ListNonBlockingProductOwnerDependents(ctx context.Context, scope datastore.OwnerReferenceScope, ownerUID, after string, limit int) (datastore.OwnerDependentPage, error) {
	return s.Datastore.(datastore.OwnerReferenceStore).ListNonBlockingProductOwnerDependents(ctx, scope, ownerUID, after, limit)
}

func TestAdmitResources_DeleteRejectsConcurrentReownership(t *testing.T) {
	base := newTestDatastore(t)
	store := &concurrentProductDeleteStore{Datastore: base}
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"products/widget.md": makeProduct("widget")},
		b: {},
	})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, a)

	current = b
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  a,
		NewCommitSha:  b,
		RefName:       "refs/heads/main",
	})
	require.Equal(t, codes.Internal, grpcstatus.Code(err))
	require.ErrorContains(t, err, datastore.ErrConflict.Error())

	product, getErr := base.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, getErr)
	assert.Equal(t, "2", product.ResourceVersion)
}

func TestAdmitResources_OperationAwareDeleteTerminatesProductVariant(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"variants/red.md": makeProductVariant("red", "SKU-1")},
		b: {},
	})
	srv := newCatalogServer(t, store, git)

	admitDelta(t, srv, zero, a)
	source, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)

	current = b
	admitDelta(t, srv, a, b)

	terminating, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	require.Contains(t, terminating.Finalizers, datastore.ProductVariantForegroundDeletionFinalizer)
	require.Equal(t, source.UID, terminating.UID)
	require.Equal(t, source.SKU, terminating.SKU)
	require.Equal(t, source.Generation, terminating.Generation)
	require.Equal(t, source.Spec, terminating.Spec)
	require.NoError(t, store.(datastore.ProductVariantLifecycleStore).CompleteProductVariantDeletion(t.Context(),
		terminating.UID, terminating.ResourceVersion))
	_, err = store.GetProductVariantByName(context.Background(), "gitstore", "red")
	assert.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestAdmitResources_ProductVariantProjectsBlockingProductOwner(t *testing.T) {
	store := newTestDatastore(t)
	zero, commit := strings.Repeat("0", 40), strings.Repeat("a", 40)
	current := commit
	git := newTreeGitReader(&current, map[string]map[string][]byte{commit: {
		"products/widget.md": makeProduct("widget"),
		"variants/red.md":    makeProductVariant("red", "SKU-1"),
	}})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, commit)
	product, err := store.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	variant, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)
	var refs []catalog.OwnerReference
	require.NoError(t, json.Unmarshal(variant.OwnerReferences, &refs))
	require.Len(t, refs, 2)
	assert.Contains(t, refs, catalog.OwnerReference{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "Product",
		Name: product.Name, UID: product.UID, BlockOwnerDeletion: true,
		RepositoryID: product.RepositoryID,
	})
	assert.Contains(t, refs, catalog.OwnerReference{
		APIVersion: "gitstore.dev/v1beta1", Kind: "Repository",
		Name: "catalog", UID: testRepoID, BlockOwnerDeletion: true, RepositoryID: testRepoID,
	})
}

func TestAdmitResources_ProductDeletionRetainsBlockingVariantUntilFinalization(t *testing.T) {
	store := newTestDatastore(t)
	zero, a, b := strings.Repeat("0", 40), strings.Repeat("a", 40), strings.Repeat("b", 40)
	current := a
	variantManifest := makeProductVariant("red", "SKU-1")
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"products/widget.md": makeProduct("widget"), "variants/red.md": variantManifest},
		b: {"variants/red.md": variantManifest},
	})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, a)
	product, err := store.GetProductByName(t.Context(), "gitstore", "widget")
	require.NoError(t, err)
	variant, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.NoError(t, err)

	current = b
	admitDelta(t, srv, a, b)
	terminating, err := store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	require.Contains(t, terminating.Finalizers, "gitstore.dev/foreground-deletion")
	retained, err := store.GetProductVariant(t.Context(), variant.UID)
	require.NoError(t, err)
	require.Equal(t, variant, retained)
	err = store.(datastore.ProductLifecycleStore).CompleteProductDeletion(t.Context(), product.UID, terminating.ResourceVersion)
	require.Error(t, err, "manifest deletion must not orphan retained blocking Variants")
	afterRefusal, err := store.GetProduct(t.Context(), product.UID)
	require.NoError(t, err)
	require.Equal(t, terminating, afterRefusal)
	blocked, err := store.(datastore.OwnerReferenceStore).HasBlockingOwnerDependents(t.Context(),
		datastore.OwnerReferenceScope{Namespace: product.Namespace, RepositoryID: product.RepositoryID}, product.UID)
	require.NoError(t, err)
	require.True(t, blocked, "failed final removal must roll back indexed ownership changes")
}

func TestAdmitResources_ProjectsRepositoryOwnerForCatalogResources(t *testing.T) {
	store := newTestDatastore(t)
	repository, err := store.GetRepository(t.Context(), testRepoID)
	require.NoError(t, err)

	zero, commit := strings.Repeat("0", 40), strings.Repeat("a", 40)
	current := commit
	git := newTreeGitReader(&current, map[string]map[string][]byte{commit: {
		"products/widget.md":  makeProductWithCategoryRef("widget", "root"),
		"variants/red.md":     makeProductVariant("red", "SKU-1"),
		"categories/root.md":  makeCategoryTaxonomy("root"),
		"collections/sale.md": []byte(strings.Replace(string(makeProduct("sale")), "kind: Product", "kind: Collection", 1)),
		"files/manual.md":     makeFile("manual"),
	}})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, commit)

	for _, resource := range []struct {
		kind, name string
		get        func() (json.RawMessage, error)
	}{
		{kind: "Product", name: "widget", get: func() (json.RawMessage, error) {
			got, getErr := store.GetProductByName(t.Context(), "gitstore", "widget")
			if getErr != nil {
				return nil, getErr
			}
			return got.OwnerReferences, nil
		}},
		{kind: "ProductVariant", name: "red", get: func() (json.RawMessage, error) {
			got, getErr := store.GetProductVariantByName(t.Context(), "gitstore", "red")
			if getErr != nil {
				return nil, getErr
			}
			return got.OwnerReferences, nil
		}},
		{kind: "CategoryTaxonomy", name: "root", get: func() (json.RawMessage, error) {
			got, getErr := store.GetCategoryTaxonomyByName(t.Context(), "gitstore", "root")
			if getErr != nil {
				return nil, getErr
			}
			return got.OwnerReferences, nil
		}},
		{kind: "Collection", name: "sale", get: func() (json.RawMessage, error) {
			got, getErr := store.GetCollectionByName(t.Context(), "gitstore", "sale")
			if getErr != nil {
				return nil, getErr
			}
			return got.OwnerReferences, nil
		}},
		{kind: "File", name: "manual", get: func() (json.RawMessage, error) {
			got, getErr := store.GetFileByName(t.Context(), "gitstore", "manual")
			if getErr != nil {
				return nil, getErr
			}
			return got.OwnerReferences, nil
		}},
	} {
		t.Run(resource.kind, func(t *testing.T) {
			raw, getErr := resource.get()
			require.NoError(t, getErr)
			var references []catalog.OwnerReference
			if len(raw) > 0 {
				require.NoError(t, json.Unmarshal(raw, &references))
			}
			require.Contains(t, references, catalog.OwnerReference{
				APIVersion: "gitstore.dev/v1beta1", Kind: "Repository",
				Name: repository.Name, UID: repository.UID, BlockOwnerDeletion: true,
				RepositoryID: repository.UID,
			})
		})
	}

	product, err := store.GetProductByName(t.Context(), "gitstore", "widget")
	require.NoError(t, err)
	category, err := store.GetCategoryTaxonomyByName(t.Context(), "gitstore", "root")
	require.NoError(t, err)
	var productReferences []catalog.OwnerReference
	require.NoError(t, json.Unmarshal(product.OwnerReferences, &productReferences))
	require.Contains(t, productReferences, catalog.OwnerReference{
		APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "CategoryTaxonomy",
		Name: category.Name, UID: category.UID,
		BlockOwnerDeletion: false, RepositoryID: repository.UID,
	})
}

func TestAdmitResources_UpdateRepairsMissingRepositoryOwnerReference(t *testing.T) {
	store := newTestDatastore(t)
	zero, firstCommit, secondCommit := strings.Repeat("0", 40), strings.Repeat("a", 40), strings.Repeat("b", 40)
	firstBody := makeProduct("widget")
	secondBody := []byte(strings.Replace(string(firstBody), "title: widget", "title: updated", 1))
	current := firstCommit
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		zero:         {},
		firstCommit:  {"products/widget.md": firstBody},
		secondCommit: {"products/widget.md": secondBody},
	})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, firstCommit)

	product, err := store.GetProductByName(t.Context(), "gitstore", "widget")
	require.NoError(t, err)
	expectedResourceVersion := product.ResourceVersion
	product.OwnerReferences = nil
	datastore.AdvanceProductSystemVersion(product)
	require.NoError(t, store.UpdateProduct(t.Context(), product, expectedResourceVersion))

	current = secondCommit
	admitDelta(t, srv, firstCommit, secondCommit)

	repaired, err := store.GetProductByName(t.Context(), "gitstore", "widget")
	require.NoError(t, err)
	var references []catalog.OwnerReference
	require.NoError(t, json.Unmarshal(repaired.OwnerReferences, &references))
	require.Len(t, references, 1)
	assert.Equal(t, catalog.OwnerReference{
		APIVersion: "gitstore.dev/v1beta1", Kind: "Repository",
		Name: "catalog", UID: testRepoID, BlockOwnerDeletion: true,
		RepositoryID: testRepoID,
	}, references[0])
}

func TestAdmitResources_ProductVariantUpdateRejectsTerminatingProductTarget(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {
			"products/widget.md": makeProduct("widget"),
			"products/other.md":  makeProduct("other"),
			"variants/red.md":    makeProductVariantWithProductRef("red", "SKU-1", "other"),
		},
		b: {
			"products/widget.md": makeProduct("widget"),
			"products/other.md":  makeProduct("other"),
			"variants/red.md":    makeProductVariantWithProductRef("red", "SKU-1", "widget"),
		},
	})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, a)

	widget, err := store.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	_, err = store.(datastore.ProductLifecycleStore).MarkProductTerminating(
		context.Background(), widget.UID, widget.ResourceVersion, "gitstore.dev/foreground-deletion", time.Now().UTC(),
	)
	require.NoError(t, err)

	current = b
	response, err := srv.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, OldCommitSha: a, NewCommitSha: b, RefName: "refs/heads/main",
	})
	require.Nil(t, response)
	require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
	require.ErrorContains(t, err, "terminating Product")

	variant, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)
	assert.Equal(t, "other", variant.ProductRefName)
	assert.Equal(t, a, variant.GitCommitSHA)
}

func TestAdmitResources_ReparentChildBeforeDeletingFormerParent(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {
			"categories/parent.md": makeCategoryTaxonomy("parent"),
			"categories/other.md":  makeCategoryTaxonomy("other"),
			"categories/child.md":  makeCategoryTaxonomyWithParent("child", "parent"),
		},
		b: {
			"categories/other.md": makeCategoryTaxonomy("other"),
			"categories/child.md": makeCategoryTaxonomyWithParent("child", "other"),
		},
	})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, a)

	current = b
	admitDelta(t, srv, a, b)

	child, err := store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "child")
	require.NoError(t, err)
	assert.Equal(t, "other", child.ParentName)
	parent, err := store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "parent")
	require.NoError(t, err)
	assert.NotNil(t, parent.DeletionTimestamp)
}

// T017 (spec 042): deleting a product with a categoryRef journals the
// Terminating transition as Modified with the product's last-known
// namespace/name, which is what the downstream category consumer needs.
func TestAdmitResources_DeleteProductWithCategoryRef_JournalsTerminatingEvent(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"products/widget.md": makeProductWithCategoryRef("widget", "electronics")},
		b: {},
	})
	srv := newCatalogServer(t, store, git)

	admitDelta(t, srv, zero, a)
	current = b
	admitDelta(t, srv, a, b)

	events := journalEvents(t, store, "Product")
	require.Len(t, events, 2)
	assert.Equal(t, datastore.ResourceWatchAdded, events[0].Type)
	assert.Equal(t, datastore.ResourceWatchModified, events[1].Type)
	assert.Equal(t, "gitstore", events[1].Namespace)
	assert.Equal(t, "widget", events[1].Name)
	var terminating datastore.Product
	require.NoError(t, json.Unmarshal(events[1].Payload, &terminating))
	assert.NotNil(t, terminating.DeletionTimestamp)
}

func TestAdmitResources_MovePreservesUIDAndGeneration(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	blob := makeProductVariant("red", "SKU-1")
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"variants/red.md": blob},
		b: {"catalog/variants/red.md": blob},
	})
	srv := newCatalogServer(t, store, git)

	admitDelta(t, srv, zero, a)
	v1, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)

	current = b
	admitDelta(t, srv, a, b)
	v2, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)

	assert.Equal(t, v1.UID, v2.UID)
	assert.Equal(t, int64(1), v2.Generation)
	assert.Equal(t, "2", v2.ResourceVersion)
	assert.Equal(t, "catalog/variants/red.md", v2.SourcePath)
	assert.Equal(t, b, v2.GitCommitSHA)
}

func TestAdmitResources_DeleteReaddAllocatesNewUID(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	c := strings.Repeat("c", 40)
	current := a
	blob := makeProductVariant("red", "SKU-1")
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"variants/red.md": blob},
		b: {},
		c: {"variants/red.md": blob},
	})
	srv := newCatalogServer(t, store, git)

	admitDelta(t, srv, zero, a)
	v1, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)

	current = b
	admitDelta(t, srv, a, b)
	terminating, err := store.GetProductVariant(t.Context(), v1.UID)
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	require.NoError(t, store.(datastore.ProductVariantLifecycleStore).CompleteProductVariantDeletion(t.Context(),
		terminating.UID, terminating.ResourceVersion))
	current = c
	admitDelta(t, srv, b, c)

	v2, err := store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)
	assert.NotEqual(t, v1.UID, v2.UID)
	assert.Equal(t, int64(1), v2.Generation)
	assert.Equal(t, "1", v2.ResourceVersion)
}

func TestAdmitResources_IdenticalReaddCannotReviveTerminatingVariant(t *testing.T) {
	store := newTestDatastore(t)
	zero, a, b, c := strings.Repeat("0", 40), strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	current := a
	blob := makeProductVariant("red", "SKU-1")
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"variants/red.md": blob}, b: {}, c: {"variants/red.md": blob},
	})
	srv := newCatalogServer(t, store, git)
	admitDelta(t, srv, zero, a)
	current = b
	admitDelta(t, srv, a, b)
	terminating, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.NoError(t, err)
	require.NotNil(t, terminating.DeletionTimestamp)
	current = c
	_, err = srv.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID, OldCommitSha: b, NewCommitSha: c, RefName: "refs/heads/main",
	})
	require.ErrorContains(t, err, "terminating")
	retained, err := store.GetProductVariant(t.Context(), terminating.UID)
	require.NoError(t, err)
	require.Equal(t, terminating, retained, "identical authoring must not bypass termination")
}

func TestAdmitResources_UnassignedVariantsAdmitted(t *testing.T) {
	store := newTestDatastore(t)
	commit := strings.Repeat("a", 40)
	current := commit
	files := map[string][]byte{}
	for i, field := range []string{"", "  sku: null\n", "  sku: \"\"\n"} {
		name := fmt.Sprintf("unassigned-%d", i)
		files["variants/"+name+".md"] = []byte(fmt.Sprintf("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: ProductVariant\nmetadata: {name: %s, namespace: gitstore}\nspec:\n  title: Variant\n  productRef: {name: absent-parent}\n%s---\nBody\n", name, field))
	}
	srv := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{commit: files}))
	admitDelta(t, srv, strings.Repeat("0", 40), commit)
	uids := map[string]bool{}
	for i := range 3 {
		variant, err := store.GetProductVariantByName(t.Context(), "gitstore", fmt.Sprintf("unassigned-%d", i))
		require.NoError(t, err)
		require.Empty(t, variant.SKU)
		require.Equal(t, commit, variant.GitCommitSHA)
		require.False(t, uids[variant.UID])
		uids[variant.UID] = true
	}
	_, err := store.GetProductVariantBySKU(t.Context(), "gitstore", "")
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
}

func TestAdmitResources_DuplicateSKUCreateRejected(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	current := a
	red := makeProductVariant("red", "SKU-1")
	blue := makeProductVariant("blue", "SKU-1")
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		a: {"variants/red.md": red},
		b: {
			"variants/red.md":  red,
			"variants/blue.md": blue,
		},
	})
	srv := newCatalogServer(t, store, git)

	admitDelta(t, srv, zero, a)
	current = b
	response, err := srv.AdmitResources(t.Context(), &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, OldCommitSha: a, NewCommitSha: b, RefName: "refs/heads/main",
	})
	require.Equal(t, codes.FailedPrecondition, grpcstatus.Code(err))
	require.Nil(t, response)
	require.ErrorContains(t, err, "SKU")

	_, err = store.GetProductVariantByName(context.Background(), "gitstore", "red")
	require.NoError(t, err)
	_, err = store.GetProductVariantByName(context.Background(), "gitstore", "blue")
	assert.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestAdmitResources_RefReadFailuresAreRetryable(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code codes.Code
	}{
		{"transport", grpcstatus.Error(codes.Unavailable, "Git unavailable"), codes.Unavailable},
		{"authorization", auth.ErrAuthorizationUnavailable, codes.Unavailable},
		{"deleted ref", grpcstatus.Error(codes.NotFound, "ref deleted"), codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestDatastore(t)
			current := strings.Repeat("a", 40)
			git := newTreeGitReader(&current, map[string]map[string][]byte{
				current: {"products/widget.md": makeProduct("widget")},
			})
			healthy, reads := false, 0
			git.resolveRefFunc = func(context.Context, string, string) (string, error) {
				reads++
				if !healthy {
					return "", tc.err
				}
				return current, nil
			}
			server := newCatalogServer(t, store, git)
			req := &catalogv1.AdmitResourcesRequest{
				RepositoryId: testRepoID,
				NewCommitSha: current,
				ChangedPaths: []string{"products/widget.md"},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			_, err := server.AdmitResources(ctx, req)
			require.Equal(t, tc.code, grpcstatus.Code(err))
			require.NoError(t, ctx.Err(), "provider failures must not wait for the caller deadline")
			require.LessOrEqual(t, reads, 3)
			_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
			require.ErrorIs(t, err, datastore.ErrNotFound)
			if tc.code == codes.OK {
				return
			}
			healthy = true
			_, err = server.AdmitResources(t.Context(), req)
			require.NoError(t, err)
			_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
			require.NoError(t, err, "retry the unchanged accepted snapshot after dependency recovery")
		})
	}
}

type admissionNamespaceFailureStore struct {
	datastore.Datastore
	err error
}

func (s *admissionNamespaceFailureStore) GetNamespaceByName(ctx context.Context, name string) (*datastore.Namespace, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.Datastore.GetNamespaceByName(ctx, name)
}

func TestAdmitResources_NamespaceResolutionFailureIsRetryable(t *testing.T) {
	store := &admissionNamespaceFailureStore{
		Datastore: newTestDatastore(t),
		err:       grpcstatus.Error(codes.Unavailable, "namespace store unavailable"),
	}
	current := strings.Repeat("a", 40)
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		current: {"products/widget.md": makeProduct("widget")},
	})
	server := newCatalogServer(t, store, git)
	req := &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, NewCommitSha: current, ChangedPaths: []string{"products/widget.md"},
	}
	_, err := server.AdmitResources(t.Context(), req)
	require.Equal(t, codes.Unavailable, grpcstatus.Code(err))
	_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
	require.ErrorIs(t, err, datastore.ErrNotFound)
	store.err = nil
	_, err = server.AdmitResources(t.Context(), req)
	require.NoError(t, err)
	_, err = store.GetProductByName(t.Context(), "gitstore", "widget")
	require.NoError(t, err)
}

func TestAdmitResources_ConvergenceExhaustionIsRetryable(t *testing.T) {
	store := newTestDatastore(t)
	first, next := strings.Repeat("a", 40), strings.Repeat("b", 40)
	current := first
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		first: {"files/hero.md": makeFile("hero")},
		next:  {"files/hero.md": makeFile("hero")},
	})
	healthy, reads := false, 0
	git.resolveRefFunc = func(context.Context, string, string) (string, error) {
		reads++
		if !healthy && reads%2 == 0 {
			return next, nil
		}
		return first, nil
	}
	server := newCatalogServer(t, store, git)
	req := &catalogv1.AdmitResourcesRequest{
		RepositoryId: testRepoID, NewCommitSha: first, ChangedPaths: []string{"files/hero.md"},
	}
	_, err := server.AdmitResources(t.Context(), req)
	require.Equal(t, codes.Aborted, grpcstatus.Code(err))
	_, err = store.GetFileByName(t.Context(), "gitstore", "hero")
	require.ErrorIs(t, err, datastore.ErrNotFound)
	healthy = true
	_, err = server.AdmitResources(t.Context(), req)
	require.NoError(t, err)
	_, err = store.GetFileByName(t.Context(), "gitstore", "hero")
	require.NoError(t, err)
}

// A delayed callback may not use the original actor's authority for content
// changed by a later push. Only unchanged surviving manifests can converge.
func TestAdmitResources_StaleChangedManifestSkipped(t *testing.T) {
	store := newTestDatastore(t)
	first, newer := strings.Repeat("a", 40), strings.Repeat("c", 40)
	current := newer
	git := newTreeGitReader(&current, map[string]map[string][]byte{
		first: {"variants/red.md": makeProductVariant("red", "SKU-1")},
		newer: {"variants/red.md": makeProductVariant("red", "SKU-2")},
	})
	server := newCatalogServer(t, store, git)
	admitDelta(t, server, strings.Repeat("0", 40), first)
	_, err := store.GetProductVariantByName(t.Context(), "gitstore", "red")
	require.ErrorIs(t, err, datastore.ErrNotFound, "neither stale nor another actor's changed content may be applied")
}

// TestAdmitResources_EmptySHAFromResolveRef_AdmissionProceeds verifies that when
// ResolveRef returns an empty SHA (e.g. an unimplemented backend), the staleness
// guard is skipped and the push is admitted rather than silently dropped.
func TestAdmitResources_EmptySHAFromResolveRef_AdmissionProceeds(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, ref string) ([]string, error) {
			if isZeroRef(ref) {
				return nil, nil
			}
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeProduct("widget"), nil
		},
		resolveRefFunc: func(_ context.Context, _, _ string) (string, error) {
			// Backend does not implement ResolveRef — returns empty string without error.
			return "", nil
		},
	}
	srv := newCatalogServer(t, store, git)

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  zero,
		NewCommitSha:  a,

		RefName: "refs/heads/main",
	})
	require.NoError(t, err)

	_, err = store.GetProductByName(context.Background(), "gitstore", "widget")
	assert.NoError(t, err, "admission must proceed when ResolveRef returns empty SHA")
}

// TestExtraValidatingPolicies_CalledForAdmittedResources verifies that an extra
// policy registered via ServerDeps.ExtraValidatingPolicies is invoked for every
// resource admitted through AdmitResources.
func TestExtraValidatingPolicies_CalledForAdmittedResources(t *testing.T) {
	memStore := newTestDatastore(t)
	policy := &recordingPolicy{}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeProduct("widget"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git, func(deps *cataloggrpc.ServerDeps) {
		deps.ExtraValidatingPolicies = []admission.ValidatingAdmissionPolicy{policy}
	})

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	require.NotEmpty(t, policy.calls, "extra policy must be called at least once")
	assert.Equal(t, "Product", policy.calls[0].Kind)
	assert.Equal(t, "widget", policy.calls[0].Name)
}

// denyingPolicy is a ValidatingAdmissionPolicy that always returns Denied.
type denyingPolicy struct {
	calls []admission.AdmissionRequest
}

func (p *denyingPolicy) Name() string { return "DenyingPolicy" }

func (p *denyingPolicy) Validate(_ context.Context, req admission.AdmissionRequest) admission.AdmissionDecision {
	p.calls = append(p.calls, req)
	return admission.DecisionDeny("TestDenied", "")
}

// TestDeniedAdmission_BlocksStorage verifies that a Denied decision from the
// admission chain prevents the resource from being written to the datastore.
func TestDeniedAdmission_BlocksStorage(t *testing.T) {
	memStore := newTestDatastore(t)
	policy := &denyingPolicy{}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeProduct("widget"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git, func(deps *cataloggrpc.ServerDeps) {
		deps.ExtraValidatingPolicies = []admission.ValidatingAdmissionPolicy{policy}
	})

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)

	require.NotEmpty(t, policy.calls, "denying policy must be called")
	ctx := context.Background()
	p, getErr := memStore.GetProductByName(ctx, "gitstore", "widget")
	assert.Error(t, getErr, "denied product must not be stored")
	assert.Nil(t, p)
}

// TestAdmitResources_BranchDeleteRecreated_SkipsDeleteAdmission verifies that a
// zero-OID delete push is treated as stale when the branch has already been
// recreated before the admission runs (fix for Issue #2 stale-branch-delete).
func TestAdmitResources_BranchDeleteRecreated_SkipsDeleteAdmission(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40) // branch was recreated at this commit
	listCalled := false
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			listCalled = true
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeProduct("widget"), nil
		},
		resolveRefFunc: func(_ context.Context, _, _ string) (string, error) {
			// Branch exists at 'b' — it was recreated after the delete.
			return b, nil
		},
	}
	srv := newCatalogServer(t, store, git)

	// Simulate a branch-delete admission: newCommit is all zeros.
	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  a,
		NewCommitSha:  zero,

		RefName: "refs/heads/main",
	})
	require.NoError(t, err)

	// Because the ref now points to 'b' (recreated), the delete must be skipped.
	assert.False(t, listCalled, "ListFiles must not be called for a stale branch-delete admission")
}

// TestAdmitResources_BranchDeleteRefGone_ProceedsWithDeletion verifies that a
// zero-OID delete push proceeds normally when the branch no longer exists
// (the ref was truly deleted and not recreated).
func TestAdmitResources_BranchDeleteRefGone_ProceedsWithDeletion(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	blob := makeProduct("widget")

	// Seed step: use a simple git reader that resolves the ref correctly.
	seedGit := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return blob, nil
		},
		resolveRefFunc: func(_ context.Context, _, _ string) (string, error) {
			return a, nil // ref exists at 'a'
		},
	}
	seedSrv := newCatalogServer(t, store, seedGit)
	_, err := seedSrv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  a,
		RefName:       "refs/heads/main",
	})
	require.NoError(t, err)
	_, err = store.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err, "widget must exist after first admission")

	// Delete step: ref is gone — zero-OID push with NotFound from ResolveRef must proceed.
	deleteGit := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, ref string) ([]string, error) {
			if isZeroRef(ref) {
				return nil, nil
			}
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return blob, nil
		},
		resolveRefFunc: func(_ context.Context, _, _ string) (string, error) {
			return "", grpcstatus.Error(codes.NotFound, "ref not found")
		},
	}
	deleteSrv := newCatalogServer(t, store, deleteGit)
	_, err = deleteSrv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  a,
		NewCommitSha:  zero,

		RefName: "refs/heads/main",
	})
	require.NoError(t, err)
	// Git deletion starts foreground termination. The Product remains visible
	// until its controller observes an empty blocker index and completes its
	// finalizer.
	product, err := store.GetProductByName(context.Background(), "gitstore", "widget")
	require.NoError(t, err)
	assert.NotNil(t, product.DeletionTimestamp)
}

func isZeroRef(ref string) bool {
	for _, r := range ref {
		if r != '0' {
			return false
		}
	}
	return ref != ""
}

// spyDatastore wraps a real Datastore and counts GetProductByName calls.
type spyDatastore struct {
	datastore.Datastore
	getProductByNameCalled int
}

func (s *spyDatastore) GetProductByName(ctx context.Context, namespace, name string) (*datastore.Product, error) {
	s.getProductByNameCalled++
	return s.Datastore.GetProductByName(ctx, namespace, name)
}

// T015: after legacy-path removal, old_commit_sha="" with changed_paths must filter reads.
// Before T019: legacy path ignores changed_paths → both resources created → test FAILS.
// After T019: diff path respects changed_paths → only widget created → test PASSES.
func TestAdmitResourcesLegacyPathAbsent(t *testing.T) {
	store := newTestDatastore(t)
	a := strings.Repeat("a", 40)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md", "products/other.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			if strings.Contains(path, "widget") {
				return makeProduct("widget"), nil
			}
			return makeProduct("other"), nil
		},
	}
	srv := newCatalogServer(t, store, git)

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  a,

		// OldCommitSha is intentionally empty — was the legacy trigger.
		OldCommitSha: "",
		RefName:      "refs/heads/main",
		ChangedPaths: []string{"products/widget.md"},
	})
	require.NoError(t, err)

	// widget must be stored (it is in changed_paths).
	_, err = store.GetProductByName(context.Background(), "gitstore", "widget")
	assert.NoError(t, err, "widget must be stored")

	// other must NOT be stored (not in changed_paths).
	// Before T019, the legacy path ignores changed_paths and stores both.
	_, err = store.GetProductByName(context.Background(), "gitstore", "other")
	assert.ErrorIs(t, err, datastore.ErrNotFound, "other must NOT be stored (not in changed_paths)")
}

// T016: when changed_paths is set, ReadFile is called only for files in changed_paths.
func TestAdmitResourcesChangedPathsFastPath(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)

	readCalls := make(map[string]int)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md", "products/other.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, path, _ string) ([]byte, error) {
			readCalls[path]++
			if strings.Contains(path, "widget") {
				return makeProduct("widget"), nil
			}
			return makeProduct("other"), nil
		},
	}
	srv := newCatalogServer(t, store, git)

	// Seed first commit.
	admitDelta(t, srv, zero, a)
	// Clear recorded calls; now do a delta push with changed_paths.
	readCalls = make(map[string]int)

	_, err := srv.AdmitResources(context.Background(), &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		OldCommitSha:  a,
		NewCommitSha:  b,
		RefName:       "refs/heads/main",
		ChangedPaths:  []string{"products/widget.md"},
	})
	require.NoError(t, err)

	assert.Equal(t, 2, readCalls["products/widget.md"], "widget.md must be read for old and new commit")
	assert.Zero(t, readCalls["products/other.md"], "other.md must NOT be read when not in changed_paths")
}

// T017: on Update, the OldObject passed to the admission chain is the stored resource.
// This verifies operationForEntry returns the existing object so admit functions
// can supply it as OldObject without a second DB lookup.
func TestOperationForEntryReturnsCachedObject(t *testing.T) {
	store := newTestDatastore(t)
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, ref string) ([]byte, error) {
			if strings.HasPrefix(ref, "b") {
				return append(makeProduct("widget"), []byte(" updated")...), nil
			}
			return makeProduct("widget"), nil
		},
	}
	policy := &recordingPolicy{}
	srv := newCatalogServer(t, store, git, func(deps *cataloggrpc.ServerDeps) {
		deps.ExtraValidatingPolicies = []admission.ValidatingAdmissionPolicy{policy}
	})

	admitDelta(t, srv, zero, a)
	require.Len(t, policy.calls, 1)
	assert.Equal(t, admission.OperationCreate, policy.calls[0].Operation)
	assert.Nil(t, policy.calls[0].OldObject, "first push: OldObject must be nil")

	policy.calls = nil
	admitDelta(t, srv, a, b)
	require.Len(t, policy.calls, 1)
	assert.Equal(t, admission.OperationUpdate, policy.calls[0].Operation)
	assert.NotNil(t, policy.calls[0].OldObject, "second push: OldObject must be the stored product")
}

// T018: for a delta push of an existing product, GetProductByName is called exactly once.
// Before T020-T021: admitProduct calls GetProductByName internally (after operationForEntry
// may also call it) → potentially 2 calls. After refactor: exactly 1 call total.
func TestAdmitProductSingleDBRead(t *testing.T) {
	store := newTestDatastore(t)
	spy := &spyDatastore{Datastore: store}
	zero := strings.Repeat("0", 40)
	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, ref string) ([]byte, error) {
			if strings.HasPrefix(ref, "b") {
				return append(makeProduct("widget"), []byte(" updated")...), nil
			}
			return makeProduct("widget"), nil
		},
	}
	srv := newCatalogServer(t, spy, git)

	// Seed: create the product.
	admitDelta(t, srv, zero, a)
	spy.getProductByNameCalled = 0 // reset counter after seed

	// Update: delta push for existing product.
	admitDelta(t, srv, a, b)

	assert.Equal(t, 1, spy.getProductByNameCalled,
		"GetProductByName must be called exactly once per resource per admission cycle")
}

// TestAdmitResources_OperationSetCorrectly verifies that the second push of the
// same resource sends OperationUpdate (not OperationCreate) and populates OldObject.
func TestAdmitResources_OperationSetCorrectly(t *testing.T) {
	memStore := newTestDatastore(t)
	policy := &recordingPolicy{}
	git := &mockGitReader{
		listFilesFunc: func(_ context.Context, _, _, _ string) ([]string, error) {
			return []string{"products/widget.md"}, nil
		},
		readFileFunc: func(_ context.Context, _, _, _ string) ([]byte, error) {
			return makeProduct("widget"), nil
		},
	}
	srv := newCatalogServer(t, memStore, git, func(deps *cataloggrpc.ServerDeps) {
		deps.ExtraValidatingPolicies = []admission.ValidatingAdmissionPolicy{policy}
	})

	req := &catalogv1.AdmitResourcesRequest{
		Authorization: &catalogv1.CallbackAuthorization{Actor: &catalogv1.CallbackActor{Subject: "test-admission-actor", AuthMethod: "static-users"}},
		RepositoryId:  testRepoID,
		NewCommitSha:  strings.Repeat("a", 40),
		RefName:       "refs/heads/main",
	}

	_, err := srv.AdmitResources(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, policy.calls, 1)
	assert.Equal(t, admission.OperationCreate, policy.calls[0].Operation, "first push must be OperationCreate")
	assert.Nil(t, policy.calls[0].OldObject, "first push must have nil OldObject")

	policy.calls = nil
	_, err = srv.AdmitResources(context.Background(), req)
	require.NoError(t, err)
	require.Len(t, policy.calls, 1)
	assert.Equal(t, admission.OperationUpdate, policy.calls[0].Operation, "second push must be OperationUpdate")
	assert.NotNil(t, policy.calls[0].OldObject, "second push must have non-nil OldObject")
}

func TestAdmitResources_CategoryTaxonomyDenialIsRecordedOnTheCategory(t *testing.T) {
	store := newTestDatastore(t)
	accepted, denied := strings.Repeat("a", 40), strings.Repeat("b", 40)
	current := accepted
	srv := newCatalogServer(t, store, newTreeGitReader(&current, map[string]map[string][]byte{
		accepted: {"categories/electronics.md": categoryManifestTitled("electronics", "Electronics")},
		denied: {
			"categories/electronics.md": categoryManifestTitled("electronics", "Denied"),
			"categories/new.md":         categoryManifestTitled("new", "Denied"),
		},
	}), withDenyCategoryTitle)
	admitDelta(t, srv, "", accepted)
	before, err := store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)

	current = denied
	admitDelta(t, srv, accepted, denied)

	after, err := store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "electronics")
	require.NoError(t, err)
	assert.Equal(t, before.Generation, after.Generation)
	assert.Equal(t, before.Spec, after.Spec)
	assert.Equal(t, before.Body, after.Body)
	assert.Equal(t, accepted, after.GitCommitSHA)
	condition := categoryCondition(t, after, catalog.ConditionAdmissionAccepted)
	require.NotNil(t, condition)
	assert.Equal(t, catalog.ConditionFalse, condition.Status)
	assert.Equal(t, "AdmissionReportFailed", condition.Reason)
	assert.Contains(t, condition.Message, "title Denied is not allowed")

	_, err = store.GetCategoryTaxonomyByName(context.Background(), "gitstore", "new")
	assert.ErrorIs(t, err, datastore.ErrNotFound, "a denied create leaves no record")
}
