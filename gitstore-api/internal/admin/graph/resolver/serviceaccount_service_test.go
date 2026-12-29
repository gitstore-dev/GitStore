// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package resolver

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/model"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountjwt"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/memdb"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

func TestNormalizeServiceAccountPublicKey_Ed25519(t *testing.T) {
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	require.NoError(t, err)
	publicKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})

	key, err := normalizeServiceAccountPublicKey(&model.ServiceAccountPublicKeyInput{
		Kid:          "key-1",
		Algorithm:    "Ed25519",
		PublicKeyPem: string(publicKeyPEM),
	})
	require.NoError(t, err)
	assert.Equal(t, der, key.PublicKey)
	assert.Equal(t, "Ed25519", key.Algorithm)
	assert.Equal(t, "key-1", key.KeyID)
}

func TestNormalizeServiceAccountPublicKey_RejectsInvalidInput(t *testing.T) {
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	require.NoError(t, err)
	validEd25519PEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))

	tests := []struct {
		name  string
		input *model.ServiceAccountPublicKeyInput
	}{
		{
			name: "malformed PEM",
			input: &model.ServiceAccountPublicKeyInput{
				Kid: "key-1", Algorithm: "Ed25519", PublicKeyPem: "not a PEM block",
			},
		},
		{
			name: "wrong algorithm",
			input: &model.ServiceAccountPublicKeyInput{
				Kid: "key-1", Algorithm: "ECDSA-P256",
				PublicKeyPem: validEd25519PEM,
			},
		},
		{name: "nil key", input: nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := normalizeServiceAccountPublicKey(test.input)
			require.Error(t, err)
		})
	}
}

type serviceAccountTestAuthz struct {
	denyAction string
}

func (*serviceAccountTestAuthz) Name() string { return "service-account-test" }

func (a *serviceAccountTestAuthz) Authorize(_ context.Context, _ *auth.Principal, action string, _ auth.ResourceContext) (auth.Decision, error) {
	if action == a.denyAction {
		return auth.Deny(a.Name(), "test deny"), nil
	}
	return auth.Allow(a.Name(), "test allow"), nil
}

type serviceAccountResolverHarness struct {
	resolver *Resolver
	store    datastore.Datastore
	provider *serviceaccountjwt.Provider
	authz    *serviceAccountTestAuthz
}

func newServiceAccountResolverHarness(t *testing.T) *serviceAccountResolverHarness {
	t.Helper()
	store, err := memdb.New()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })

	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	privateDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)
	provider, err := serviceaccountjwt.New(config.ServiceAccountConfig{
		Audience:   "gitstore-api",
		SigningKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})),
		DefaultTTL: 10 * time.Minute,
		MaxTTL:     1 * time.Hour,
	}, store, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(provider.Shutdown)

	authz := &serviceAccountTestAuthz{}
	root, err := NewResolver(ResolverDeps{
		Store:                  store,
		Registry:               auth.NewProviderRegistry(auth.NewChainedAuthN(provider), authz, nil),
		Logger:                 zap.NewNop(),
		ServiceAccountAudience: "gitstore-api",
	})
	require.NoError(t, err)
	return &serviceAccountResolverHarness{resolver: root, store: store, provider: provider, authz: authz}
}

func serviceAccountAdminContext() context.Context {
	return auth.ContextWithPrincipal(context.Background(), &auth.Principal{
		Subject:    "admin",
		AuthMethod: "static-admin",
	})
}

func serviceAccountPublicKeyInput(t *testing.T, keyID string) *model.ServiceAccountPublicKeyInput {
	t.Helper()
	publicKey, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKIXPublicKey(publicKey)
	require.NoError(t, err)
	return &model.ServiceAccountPublicKeyInput{
		Kid:          keyID,
		Algorithm:    "Ed25519",
		PublicKeyPem: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})),
	}
}

func serviceAccountCreateInput(t *testing.T, namespace, name, keyID string) *model.CreateServiceAccountInput {
	t.Helper()
	return &model.CreateServiceAccountInput{
		APIVersion: "authentication.gitstore.dev/v1beta1",
		Kind:       "ServiceAccount",
		Metadata:   &model.ObjectMetaInput{Namespace: serviceAccountTestNamespace(namespace), Name: name},
		PublicKeys: []*model.ServiceAccountPublicKeyInput{serviceAccountPublicKeyInput(t, keyID)},
	}
}

func TestServiceAccountOperationsRejectNamespace(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	ctx := serviceAccountAdminContext()
	_, err := h.resolver.CreateServiceAccount(ctx, serviceAccountCreateInput(t, "legacy", "manager", "key"))
	require.ErrorContains(t, err, "cluster-scoped")
	metadata := &model.ObjectMetaInput{Namespace: new("legacy"), Name: "manager"}
	_, err = h.resolver.RotateServiceAccountKey(ctx, &model.RotateServiceAccountKeyInput{Metadata: metadata})
	require.ErrorContains(t, err, "cluster-scoped")
	_, err = h.resolver.DeleteServiceAccount(ctx, &model.DeleteServiceAccountInput{Metadata: metadata})
	require.ErrorContains(t, err, "cluster-scoped")
	_, err = h.resolver.IssueServiceAccountToken(ctx, &model.IssueServiceAccountTokenInput{Metadata: metadata, Spec: &model.TokenRequestSpecInput{}})
	require.ErrorContains(t, err, "cluster-scoped")
}

func TestCreateServiceAccountValidatesKeysAndDuplicates(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	ctx := serviceAccountAdminContext()
	input := serviceAccountCreateInput(t, "", "manager", "key-1")

	created, err := h.resolver.CreateServiceAccount(ctx, input)
	require.NoError(t, err)
	require.NotNil(t, created)
	assert.Equal(t, []string{"key-1"}, created.ServiceAccount.KeyIDs)
	assert.NotEmpty(t, created.ServiceAccount.Metadata.UID)
	assert.Empty(t, created.ServiceAccount.Metadata.Namespace)
	assert.Equal(t, "manager", created.ServiceAccount.Metadata.Name)
	assert.NotNil(t, created.ServiceAccount.Metadata.OwnerReferences)
	assert.Empty(t, created.ServiceAccount.Metadata.OwnerReferences)
	require.NotNil(t, created.ServiceAccount.Lifecycle)
	assert.Equal(t, model.ActorLifecycleStateActive, created.ServiceAccount.Lifecycle.State)

	persisted, err := h.store.GetServiceAccountBySubject(ctx, "manager")
	require.NoError(t, err)
	assert.Equal(t, "admin", persisted.CreationActor)
	assert.Equal(t, created.ServiceAccount.ID, created.ServiceAccount.Metadata.UID)
	assert.Equal(t, mustEncodeNodeID(nodeKindServiceAccount, persisted.UID), created.ServiceAccount.Metadata.UID)
	assert.NotEqual(t, persisted.UID, created.ServiceAccount.Metadata.UID)

	_, err = h.resolver.CreateServiceAccount(ctx, input)
	require.ErrorContains(t, err, "already exists")

	_, err = h.resolver.CreateServiceAccount(ctx, &model.CreateServiceAccountInput{
		Metadata:   &model.ObjectMetaInput{Name: "without-key"},
		PublicKeys: nil,
	})
	require.ErrorContains(t, err, "at least one public key")

}

func TestServiceAccountOperationsRejectInvalidEnvelopesBeforeEffects(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	ctx := serviceAccountAdminContext()
	input := serviceAccountCreateInput(t, "", "manager", "key")
	created, err := h.resolver.CreateServiceAccount(ctx, input)
	require.NoError(t, err)
	for _, operation := range []struct {
		name string
		kind string
		run  func(string, string) error
	}{
		{"create", "ServiceAccount", func(version, kind string) error {
			_, err := h.resolver.CreateServiceAccount(ctx, &model.CreateServiceAccountInput{
				APIVersion: version, Kind: kind, Metadata: &model.ObjectMetaInput{Name: "must-not-create"}, PublicKeys: input.PublicKeys,
			})
			return err
		}},
		{"rotate", "ServiceAccount", func(version, kind string) error {
			_, err := h.resolver.RotateServiceAccountKey(ctx, &model.RotateServiceAccountKeyInput{
				APIVersion: version, Kind: kind, Metadata: input.Metadata, Add: input.PublicKeys,
			})
			return err
		}},
		{"delete", "ServiceAccount", func(version, kind string) error {
			_, err := h.resolver.DeleteServiceAccount(ctx, &model.DeleteServiceAccountInput{
				APIVersion: version, Kind: kind, Metadata: input.Metadata,
			})
			return err
		}},
		{"issue", "TokenRequest", func(version, kind string) error {
			_, err := h.resolver.IssueServiceAccountToken(ctx, &model.IssueServiceAccountTokenInput{
				APIVersion: version, Kind: kind, Metadata: input.Metadata, Spec: &model.TokenRequestSpecInput{},
			})
			return err
		}},
	} {
		t.Run(operation.name, func(t *testing.T) {
			for _, envelope := range [][2]string{
				{"gitstore.dev/v1alpha1", operation.kind},
				{"gitstore.dev/v1beta1", operation.kind},
				{"authentication.gitstore.dev/v1beta1", "Staff"},
				{"", operation.kind},
				{"authentication.gitstore.dev/v1beta1", ""},
			} {
				err := operation.run(envelope[0], envelope[1])
				var structured *gqlerror.Error
				require.ErrorAs(t, err, &structured)
				require.Equal(t, "BAD_USER_INPUT", structured.Extensions["code"])
				require.Contains(t, err.Error(), "apiVersion must be")
				current, err := h.store.GetServiceAccountBySubject(ctx, "manager")
				require.NoError(t, err)
				require.Equal(t, created.ServiceAccount.Metadata.ResourceVersion, current.ResourceVersion)
				require.Len(t, current.PublicKeys, 1)
				_, err = h.store.GetServiceAccountBySubject(ctx, "must-not-create")
				require.ErrorIs(t, err, datastore.ErrNotFound)
			}
		})
	}
}

func TestServiceAccountLifecycleStateReflectsDisabledState(t *testing.T) {
	active := serviceAccountToModel(&datastore.ServiceAccount{UID: "source-uid"})
	require.NotNil(t, active.Lifecycle)
	assert.Equal(t, model.ActorLifecycleStateActive, active.Lifecycle.State)

	inactive := serviceAccountToModel(&datastore.ServiceAccount{UID: "source-uid", Disabled: true})
	require.NotNil(t, inactive.Lifecycle)
	assert.Equal(t, model.ActorLifecycleStateInactive, inactive.Lifecycle.State)
}

func TestRotateServiceAccountKeyPreservesOverlapAndRejectsEmptyRotation(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	ctx := serviceAccountAdminContext()
	created, err := h.resolver.CreateServiceAccount(ctx, serviceAccountCreateInput(t, "", "manager", "old"))
	require.NoError(t, err)

	overlap, err := h.resolver.RotateServiceAccountKey(ctx, &model.RotateServiceAccountKeyInput{
		APIVersion: "authentication.gitstore.dev/v1beta1",
		Kind:       "ServiceAccount",
		Metadata:   &model.ObjectMetaInput{Name: "manager"},
		Add:        []*model.ServiceAccountPublicKeyInput{serviceAccountPublicKeyInput(t, "new")},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"old", "new"}, overlap.ServiceAccount.KeyIDs)
	assert.Equal(t, created.ServiceAccount.Metadata.UID, overlap.ServiceAccount.Metadata.UID)

	rotated, err := h.resolver.RotateServiceAccountKey(ctx, &model.RotateServiceAccountKeyInput{
		APIVersion: "authentication.gitstore.dev/v1beta1",
		Kind:       "ServiceAccount",
		Metadata:   &model.ObjectMetaInput{Name: "manager"},
		RemoveKids: []string{"old"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"new"}, rotated.ServiceAccount.KeyIDs)
	assert.Equal(t, created.ServiceAccount.Metadata.UID, rotated.ServiceAccount.Metadata.UID)

	_, err = h.resolver.RotateServiceAccountKey(ctx, &model.RotateServiceAccountKeyInput{
		APIVersion: "authentication.gitstore.dev/v1beta1",
		Kind:       "ServiceAccount",
		Metadata:   &model.ObjectMetaInput{Name: "manager"},
		RemoveKids: []string{"new"},
	})
	require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	persisted, err := h.store.GetServiceAccountBySubject(ctx, "manager")
	require.NoError(t, err)
	require.Len(t, persisted.PublicKeys, 1)
	assert.Equal(t, "new", persisted.PublicKeys[0].KeyID)

}

func TestDeleteServiceAccountIsIdempotentAndRevokesAuthentication(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	ctx := serviceAccountAdminContext()
	created, err := h.resolver.CreateServiceAccount(ctx, serviceAccountCreateInput(t, "", "manager", "key-1"))
	require.NoError(t, err)
	account, err := h.store.GetServiceAccountBySubject(ctx, "manager")
	require.NoError(t, err)
	token, _, err := h.provider.IssueAccessToken(account, "gitstore-api", time.Minute)
	require.NoError(t, err)

	_, decision, err := h.resolver.registry.AuthN().Authenticate(ctx, auth.AuthRequest{
		Header: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeAllow, decision.Outcome)

	deleted, err := h.resolver.DeleteServiceAccount(ctx, &model.DeleteServiceAccountInput{
		APIVersion: "authentication.gitstore.dev/v1beta1",
		Kind:       "ServiceAccount",
		Metadata:   &model.ObjectMetaInput{Name: "manager"},
	})
	require.NoError(t, err)
	assert.Equal(t, created.ServiceAccount.Metadata.UID, deleted.ServiceAccount.Metadata.UID)

	_, decision, err = h.resolver.registry.AuthN().Authenticate(ctx, auth.AuthRequest{
		Header: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeDeny, decision.Outcome)

	deleted, err = h.resolver.DeleteServiceAccount(ctx, &model.DeleteServiceAccountInput{
		APIVersion: "authentication.gitstore.dev/v1beta1",
		Kind:       "ServiceAccount",
		Metadata:   &model.ObjectMetaInput{Name: "manager"},
	})
	require.NoError(t, err)
	assert.Nil(t, deleted.ServiceAccount, "deleting an absent account returns a null serviceAccount")
}

func TestIssueServiceAccountTokenRequiresMatchingAssertionIdentityAndClampsTTL(t *testing.T) {
	h := newServiceAccountResolverHarness(t)
	adminCtx := serviceAccountAdminContext()
	created, err := h.resolver.CreateServiceAccount(adminCtx, serviceAccountCreateInput(t, "", "manager", "key-1"))
	require.NoError(t, err)
	account, err := h.store.GetServiceAccountBySubject(adminCtx, "manager")
	require.NoError(t, err)
	ttl := int32(7200)
	input := &model.IssueServiceAccountTokenInput{
		APIVersion: "authentication.gitstore.dev/v1beta1",
		Kind:       "TokenRequest",
		Metadata:   &model.ObjectMetaInput{Name: "manager"},
		Spec:       &model.TokenRequestSpecInput{Audiences: []string{"gitstore-api"}, ExpirationSeconds: &ttl},
	}
	assertionCtx := auth.ContextWithPrincipal(context.Background(), &auth.Principal{
		Subject:           datastore.ServiceAccountSubject("manager"),
		AuthMethod:        "serviceaccount-assertion",
		ServiceAccountUID: account.UID,
	})
	before := time.Now()
	issued, err := h.resolver.IssueServiceAccountToken(assertionCtx, input)
	require.NoError(t, err)
	assert.NotEmpty(t, issued.TokenRequest.Status.Token)
	var claims jwt.MapClaims
	_, _, err = jwt.NewParser().ParseUnverified(issued.TokenRequest.Status.Token, &claims)
	require.NoError(t, err)
	assert.Equal(t, account.UID, claims["sa_uid"])
	assert.Equal(t, created.ServiceAccount.Metadata.UID, issued.TokenRequest.Metadata.UID)
	assert.WithinDuration(t, before.Add(time.Hour), issued.TokenRequest.Status.ExpirationTimestamp, 2*time.Second)
	// spec.expirationSeconds echoes the effective (clamped) lifetime, not the 7200s request.
	require.NotNil(t, issued.TokenRequest.Spec.ExpirationSeconds)
	assert.InDelta(t, 3600, *issued.TokenRequest.Spec.ExpirationSeconds, 2)

	principal, decision, err := h.resolver.registry.AuthN().Authenticate(assertionCtx, auth.AuthRequest{
		Header: http.Header{"Authorization": []string{"Bearer " + issued.TokenRequest.Status.Token}},
	})
	require.NoError(t, err)
	assert.Equal(t, auth.OutcomeAllow, decision.Outcome)
	assert.Equal(t, account.UID, principal.ServiceAccountUID)

	for _, principal := range []*auth.Principal{
		{Subject: datastore.ServiceAccountSubject("other"), AuthMethod: "serviceaccount-assertion", ServiceAccountUID: account.UID},
		{Subject: datastore.ServiceAccountSubject("manager"), AuthMethod: "serviceaccount-assertion", ServiceAccountUID: created.ServiceAccount.Metadata.UID},
		{Subject: datastore.ServiceAccountSubject("manager"), AuthMethod: "serviceaccount-assertion", ServiceAccountUID: "other-uid"},
		{Subject: "admin", AuthMethod: "static-admin"},
	} {
		_, err := h.resolver.IssueServiceAccountToken(auth.ContextWithPrincipal(context.Background(), principal), input)
		require.Error(t, err)
	}
}

func serviceAccountTestNamespace(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
