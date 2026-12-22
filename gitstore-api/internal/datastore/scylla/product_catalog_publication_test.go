// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/metadata"
)

type productCatalogConflictStore struct {
	datastore.Datastore
	failure   error
	lookupErr error
	winner    bool
	creates   int
}

func (s *productCatalogConflictStore) CreateProduct(ctx context.Context, product *datastore.Product) error {
	s.creates++
	if s.winner {
		if err := s.Datastore.CreateProduct(ctx, product); err != nil {
			return err
		}
	}
	if s.failure == nil {
		return s.Datastore.CreateProduct(ctx, product)
	}
	return s.failure
}

func (s *productCatalogConflictStore) GetProductByName(ctx context.Context, namespace, name string) (*datastore.Product, error) {
	if s.creates > 0 && s.lookupErr != nil {
		return nil, s.lookupErr
	}
	return s.Datastore.GetProductByName(ctx, namespace, name)
}

type productCatalogDelayedGit struct {
	tip     string
	content []byte
}

func (g productCatalogDelayedGit) ResolveRef(context.Context, string, string) (string, error) {
	return g.tip, nil
}

func (g productCatalogDelayedGit) ReadFile(context.Context, string, string, string) ([]byte, error) {
	return g.content, nil
}

func (g productCatalogDelayedGit) ListFiles(context.Context, string, string, string) ([]string, error) {
	return nil, errors.New("unexpected tree listing")
}

func TestCatalogDelayedProductCreateDistinguishesPublicationConflict(t *testing.T) {
	publication, intent := newProductPublicationTestStore(t)
	publication.name.Generation++
	publicationErr := clearProductMutationPending(productIntentContext(t.Context(), intent), publication, publication.row, intent.OperationID)
	require.ErrorIs(t, publicationErr, datastore.ErrProjectionNotReady)
	require.NotErrorIs(t, publicationErr, datastore.ErrConflict)
	require.True(t, productRegistryRecoveryRetryOnly(publicationErr))

	_, busyErr := planProductMutationParentClock(translationTargetMutationClock{Owner: "other"})
	cleanupErr := finishRejectedProductIntent(datastore.ErrConflict,
		func() error { return errors.New("private cleanup failure") },
		func() (bool, error) { t.Fatal("cannot delete intent after failed cleanup"); return false, nil })
	deleteErr := finishRejectedProductIntent(datastore.ErrConflict,
		func() error { return nil },
		func() (bool, error) { return false, errors.New("private deletion failure") })
	unappliedErr := finishRejectedProductIntent(datastore.ErrConflict,
		func() error { return nil },
		func() (bool, error) { return false, nil })
	cleanConflict := finishRejectedProductIntent(datastore.ErrConflict,
		func() error { return nil },
		func() (bool, error) { return true, nil })
	require.ErrorIs(t, cleanConflict, datastore.ErrConflict)
	for _, failure := range []error{busyErr, cleanupErr, deleteErr, unappliedErr} {
		require.ErrorIs(t, failure, datastore.ErrProjectionNotReady)
		require.NotErrorIs(t, failure, datastore.ErrConflict)
		require.NotContains(t, failure.Error(), "private")
	}
	require.True(t, productRegistryRecoveryRetryOnly(busyErr))
	require.False(t, productRegistryRecoveryRetryOnly(cleanupErr))
	require.False(t, productRegistryRecoveryRetryOnly(deleteErr))

	for _, tc := range []struct {
		name      string
		failure   error
		wantErr   bool
		winner    bool
		lookupErr error
	}{
		{name: "publication conflict", failure: publicationErr, wantErr: true},
		{name: "publication conflict with existing product", failure: publicationErr, wantErr: true, winner: true},
		{name: "busy namespace clock", failure: busyErr, wantErr: true},
		{name: "failed claim cleanup", failure: cleanupErr, wantErr: true, winner: true},
		{name: "failed intent deletion", failure: deleteErr, wantErr: true, winner: true},
		{name: "unapplied intent deletion", failure: unappliedErr, wantErr: true},
		{name: "unverified create conflict", failure: cleanConflict, wantErr: true},
		{name: "unverified already exists", failure: datastore.ErrAlreadyExists, wantErr: true},
		{name: "winner lookup fails", failure: cleanConflict, winner: true, lookupErr: errors.New("private lookup failure"), wantErr: true},
		{name: "actual create conflict", failure: cleanConflict, winner: true},
		{name: "actual existing product", winner: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := memdb.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = base.Close() })
			now := time.Now().UTC()
			require.NoError(t, base.CreateNamespace(t.Context(), &datastore.Namespace{
				ID: "00000000-0000-0000-0000-000000000002", Name: "gitstore", Tier: datastore.NamespaceTierOrganization,
				CreationTimestamp: now, UpdateTimestamp: now,
			}))
			const repository = "00000000-0000-0000-0000-000000000001"
			require.NoError(t, base.CreateRepository(t.Context(), &datastore.Repository{
				UID: repository, Namespace: "gitstore", Name: "catalog", DefaultBranch: "main",
				StorageClass: "local", CreationTimestamp: now, UpdateTimestamp: now,
			}))
			store := &productCatalogConflictStore{Datastore: base, failure: tc.failure, winner: tc.winner, lookupErr: tc.lookupErr}
			first, tip := strings.Repeat("a", 40), strings.Repeat("b", 40)
			git := productCatalogDelayedGit{tip: tip, content: []byte("---\napiVersion: catalog.gitstore.dev/v1beta1\nkind: Product\nmetadata:\n  name: widget\n  namespace: gitstore\nspec:\n  title: widget\n---\n")}
			const secret = "product-catalog-test-secret"
			server, err := cataloggrpc.NewServer(cataloggrpc.ServerDeps{
				Store: store, GitReader: git, Logger: zap.NewNop(), ServiceSecret: secret,
				Registry: auth.NewProviderRegistry(nil, testutil.NewAllowAllAuthZ(), nil),
			})
			require.NoError(t, err)
			ref := &catalogv1.ReceiveRef{RefName: "refs/heads/main", OldCommitSha: strings.Repeat("0", 40), NewCommitSha: first}
			req := &catalogv1.AdmitResourcesRequest{
				RepositoryId: repository, RefName: ref.RefName, OldCommitSha: ref.OldCommitSha, NewCommitSha: first,
				ChangedPaths: []string{"products/widget.md"},
				Authorization: &catalogv1.CallbackAuthorization{RepositoryId: repository, ReceiveId: "test-receive",
					Actor: &catalogv1.CallbackActor{Subject: "alice", AuthMethod: "static-users", Groups: []string{"system:authenticated"}},
					Refs:  []*catalogv1.ReceiveRef{ref}},
			}
			signature, err := auth.SignRPC(secret, "gitstore-api", catalogv1.CatalogService_AdmitResources_FullMethodName, req)
			require.NoError(t, err)
			ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(auth.RPCSignatureMetadata, signature))
			_, err = server.AdmitResources(ctx, req)
			require.Equal(t, 1, store.creates, "the delayed create must reach the datastore")
			if tc.wantErr {
				require.Error(t, err, "an unfinished intent must not become a successful no-op")
				require.NotContains(t, err.Error(), "private")
			} else {
				require.NoError(t, err, "a genuine create conflict is a no-op")
			}
		})
	}
}
