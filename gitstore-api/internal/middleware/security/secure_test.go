// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package security

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/99designs/gqlgen/graphql"
	"github.com/gin-gonic/gin"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/rbaclocal"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	"github.com/gitstore-dev/gitstore/api/internal/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

func TestDeniedReadPresentationUsesFactsNotReason(t *testing.T) {
	deny := testutil.NewDenyAllAuthZ(t)
	for _, action := range []string{"repository.read", "repository.contents.read", "product.management.read", "product.read", "repository.list", "repository.watch", "repository.update"} {
		for _, fact := range []any{nil, "public", "private", "internal", true, []string{"private"}} {
			resource := auth.ResourceContext{Kind: strings.Split(action, ".")[0], Name: "secret", Attrs: map[string]any{}}
			if fact != nil {
				resource.Attrs["visibility"] = fact
			}
			err := authorizeCategoryAction(t.Context(), deny, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}, action, resource)
			var gqlErr *gqlerror.Error
			require.ErrorAs(t, err, &gqlErr)
			want := "FORBIDDEN"
			if strings.HasSuffix(action, ".read") && (fact == "private" || fact == "internal") {
				want = "NOT_FOUND"
			}
			require.Equal(t, want, gqlErr.Extensions["code"], "%s %#v", action, fact)
		}
	}
}

func TestManagementGrantIsIndependentlySufficient(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.yaml")
	require.NoError(t, os.WriteFile(path, []byte("apiVersion: rbac.authorization.gitstore.dev/v1beta1\nkind: RbacLocalConfiguration\nclusterRoles:\n  manager:\n    rules: [{resources: [product/management, productVariant/management], verbs: [read, list]}]\nclusterRoleBindings:\n  - roleRef: {kind: ClusterRole, name: manager}\n    subjects: [{kind: User, name: alice}]\n"), 0600))
	provider, err := rbaclocal.New(config.RBACConfig{PolicyFile: path}, zap.NewNop())
	require.NoError(t, err)
	for _, kind := range []string{"product", "productVariant"} {
		for _, verb := range []string{"read", "list"} {
			resource := auth.ResourceContext{Kind: kind, Name: "widget", Attrs: map[string]any{"namespace": "acme"}}
			require.NoError(t, authorizeCategoryAction(t.Context(), provider, &auth.Principal{Subject: "alice", AuthMethod: "static-users"}, kind+"."+verb, resource))
			require.Error(t, authorizeCategoryAction(t.Context(), provider, &auth.Principal{Subject: "bob", AuthMethod: "static-users"}, kind+"."+verb, resource))
		}
	}
}

func TestRepositoryAuthorizationPassesFactsWithoutOwnerActionSelection(t *testing.T) {
	for _, subject := range []string{"owner", "outsider"} {
		for _, operation := range []string{"read", "list", "create", "update", "delete", "contents.read", "contents.write"} {
			recorder := testutil.NewAllowAllAuthZ()
			mw := NewAuthorize(auth.NewProviderRegistry(nil, recorder, nil), zap.NewNop())
			repo := &datastore.Repository{Name: "catalog", CreationActor: "resource-owner"}
			ns := &datastore.Namespace{Name: "acme", CreationActor: "owner"}
			action, err := mw.authorizeRepositoryTenant(t.Context(), &auth.Principal{Subject: subject, AuthMethod: "static-users"}, operation, repo, ns)
			require.NoError(t, err)
			require.Equal(t, "repository."+operation, action)
			require.Len(t, recorder.Calls, 1)
			owner := "resource-owner"
			if operation == "create" || operation == "list" {
				owner = "owner"
			}
			require.Equal(t, owner, recorder.Resource.OwnerSub)
			require.Equal(t, "acme", recorder.Resource.Attrs["namespace"])
		}
	}
}

func TestRateLimiterIsolatesOperationalEndpointsWithoutExemptingThem(t *testing.T) {
	router := gin.New()
	limiter := NewRateLimit(0.000001, 1)
	router.Use(limiter.RateLimiter)
	handler := func(c *gin.Context) { c.Status(http.StatusNoContent) }
	router.POST("/admin/graphql", handler)
	router.GET("/admin/graphql", handler)
	router.GET("/playground", handler)
	for _, path := range []string{"/metrics", "/health", "/ready"} {
		router.GET(path, handler)
	}
	request := func(method, path string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "192.0.2.1:12345"
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		require.Equal(t, want, response.Code, "%s %s", method, path)
	}
	request(http.MethodPost, "/admin/graphql", http.StatusNoContent)
	request(http.MethodGet, "/admin/graphql", http.StatusTooManyRequests)
	request(http.MethodGet, "/playground", http.StatusTooManyRequests)
	for _, path := range []string{"/metrics", "/health", "/ready"} {
		request(http.MethodGet, path, http.StatusNoContent)
		request(http.MethodGet, path, http.StatusTooManyRequests)
	}
	request(http.MethodPost, "/admin/graphql", http.StatusTooManyRequests)
}

func newTestRegistry(t *testing.T) (*auth.ProviderRegistry, *staticusers.StaticUsersProvider) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("admin123"), bcrypt.MinCost)
	require.NoError(t, err)

	usersFile := filepath.Join(t.TempDir(), "users.yaml")
	require.NoError(t, os.WriteFile(usersFile, []byte("apiVersion: authentication.gitstore.dev/v1beta1\nkind: SimpleAuthenticationConfiguration\nusers:\n  admin:\n    id: 11111111-1111-4111-8111-111111111111\n    kind: Staff\n    passwordHash: \""+string(hash)+"\"\n    fullName: Admin\n    primaryEmail: admin@example.test\n    groups: []\n"), 0600))
	cfg := config.AuthConfig{
		StaticUsers: config.StaticUsersConfig{
			UsersFile: usersFile,
			JWT: config.JWTConfig{
				Secret: "dev-secret-change-in-production",
				Issuer: "gitstore",
				TTL:    24 * time.Hour,
			},
		},
	}

	staticUsers, err := staticusers.New(cfg, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(staticUsers.Shutdown)

	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(staticUsers, anonymous.New()),
		nil,
		nil,
	)
	return registry, staticUsers
}

func TestAuthenticatorValidBearerSetsPrincipal(t *testing.T) {
	registry, staticUsers := newTestRegistry(t)
	token, _, err := staticUsers.IssueSession(t.Context(), "admin")
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/admin/graphql", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	authMiddleware := NewAuthenticate(registry, zap.NewNop())
	authMiddleware.Authenticator(c)

	var captured = auth.PrincipalFromContext(c.Request.Context())

	require.Equal(t, http.StatusOK, w.Code)
	require.NotNil(t, captured)
	assert.Equal(t, "admin", captured.Subject)
	assert.Equal(t, "static-users", captured.AuthMethod)

	assert.NotEmpty(t, captured.TokenID)
}

type orchestrationDirectory struct {
	auth.UserDirProvider
	profile  *auth.UserProfile
	err      error
	groupErr error
	calls    int
}

func (d *orchestrationDirectory) GetBySubject(context.Context, string) (*auth.UserProfile, error) {
	d.calls++
	return d.profile, d.err
}

func (d *orchestrationDirectory) ListGroups(context.Context, string) ([]string, error) {
	return d.profile.Groups, d.groupErr
}

func TestDirectoryEnrichmentPrecedesHTTPAndGraphQLAdmission(t *testing.T) {
	for _, transport := range []string{"bearer", "git", "graphql"} {
		for _, scenario := range []string{"staff", "unlinked", "unavailable", "inactive", "anonymous", "group-incapable"} {
			t.Run(transport+"/"+scenario, func(t *testing.T) {
				directory := &orchestrationDirectory{profile: &auth.UserProfile{
					Subject: "directory-id", Username: "alice", Kind: auth.ProfileStaff,
					Active: true, Lifecycle: auth.ActorActive,
					Groups: []string{"system:group:merchandiser", "system:staff"},
				}}
				principal := &auth.Principal{Subject: "authenticated-id", AuthMethod: "stub",
					Groups: []string{"system:authenticated", "system:group:forged"}}
				switch scenario {
				case "unlinked":
					directory.err = auth.ErrProfileNotFound
				case "unavailable":
					directory.err = auth.ErrDirectoryUnavailable
				case "inactive":
					directory.profile.Active = false
				case "anonymous":
					principal = auth.Anonymous()
				case "group-incapable":
					directory.groupErr = auth.ErrNotSupported
				}
				authenticator := auth.AuthNProvider(&stubAuthNProvider{
					principal: principal, decision: auth.Allow("stub", "trusted"),
				})
				if scenario == "anonymous" {
					authenticator = anonymous.New()
				}
				registry := auth.NewProviderRegistry(auth.NewChainedAuthN(authenticator), nil, directory)
				middleware := NewAuthenticate(registry, zap.NewNop())
				var admitted *auth.Principal
				if transport == "graphql" {
					ctx := graphql.WithOperationContext(t.Context(), &graphql.OperationContext{Headers: http.Header{}})
					response := middleware.GraphQLAuthenticator(ctx, func(ctx context.Context) graphql.ResponseHandler {
						admitted = auth.PrincipalFromContext(ctx)
						return graphql.OneShot(&graphql.Response{Data: []byte("{}")})
					})(ctx)
					if scenario == "unavailable" || scenario == "inactive" {
						require.Nil(t, admitted)
						require.NotEmpty(t, response.Errors)
						return
					}
				} else {
					router := gin.New()
					if transport == "git" {
						router.Use(middleware.BasicAuthenticator)
					} else {
						router.Use(middleware.Authenticator)
					}
					router.GET("/", func(c *gin.Context) {
						admitted = auth.PrincipalFromContext(c.Request.Context())
						c.Status(http.StatusNoContent)
					})
					result := httptest.NewRecorder()
					router.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/", nil))
					if scenario == "unavailable" || scenario == "inactive" {
						require.Nil(t, admitted)
						if scenario == "unavailable" {
							require.Equal(t, http.StatusServiceUnavailable, result.Code)
						} else {
							require.Equal(t, http.StatusForbidden, result.Code)
						}
						return
					}
					require.Equal(t, http.StatusNoContent, result.Code)
				}
				require.NotNil(t, admitted)
				require.NotContains(t, admitted.Groups, "system:group:forged")
				if scenario == "anonymous" {
					require.Zero(t, directory.calls)
				} else if scenario != "unlinked" {
					require.Equal(t, "alice", admitted.Username)
					if scenario == "staff" {
						require.Contains(t, admitted.Groups, "system:staff")
						require.Contains(t, admitted.Groups, "system:group:merchandiser")
					} else {
						require.NotContains(t, admitted.Groups, "system:staff")
					}
				}
			})
		}
	}
}

func TestAuthenticatorNoCredentialsSetsAnonymousPrincipal(t *testing.T) {
	registry, _ := newTestRegistry(t)

	req := httptest.NewRequest(http.MethodGet, "/admin/graphql", nil)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	authMiddleware := NewAuthenticate(registry, zap.NewNop())
	authMiddleware.Authenticator(c)

	var captured = auth.PrincipalFromContext(c.Request.Context())

	require.Equal(t, http.StatusOK, w.Code)
	require.NotNil(t, captured)
	assert.Equal(t, "anon", captured.Subject)
	assert.Equal(t, "none", captured.AuthMethod)
}

func TestAuthenticatorInvalidCredentialsReturnUnauthorized(t *testing.T) {
	registry, _ := newTestRegistry(t)

	req := httptest.NewRequest(http.MethodGet, "/admin/graphql", nil)
	req.Header.Set("Authorization", "Bearer invalid-token")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	authMiddleware := NewAuthenticate(registry, zap.NewNop())
	authMiddleware.Authenticator(c)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

// stubAuthNProvider is an AuthNProvider that returns a fixed outcome and optional error.
type stubAuthNProvider struct {
	principal *auth.Principal
	decision  auth.Decision
	err       error
}

func (s *stubAuthNProvider) Name() string { return "stub" }
func (s *stubAuthNProvider) Capabilities() auth.Capability {
	return auth.CapAuthenticate
}
func (s *stubAuthNProvider) Authenticate(_ context.Context, _ auth.AuthRequest) (*auth.Principal, auth.Decision, error) {
	return s.principal, s.decision, s.err
}
func (s *stubAuthNProvider) RevokeSession(_ context.Context, _ string, _ time.Time) error {
	return nil
}
func (s *stubAuthNProvider) RefreshSession(_ context.Context, _ string) (string, time.Time, error) {
	return "", time.Time{}, auth.ErrNotSupported
}
func (s *stubAuthNProvider) IssueSession(_ context.Context, _ string) (string, time.Time, error) {
	return "", time.Time{}, auth.ErrNotSupported
}

func newRegistryWithStub(stub *stubAuthNProvider) *auth.ProviderRegistry {
	return auth.NewProviderRegistry(
		auth.NewChainedAuthN(stub),
		nil,
		nil,
	)
}

// T011: transient auth-chain error returns 503 (not 401) with no WWW-Authenticate header.
func TestBasicAuthTransientError(t *testing.T) {
	stub := &stubAuthNProvider{
		principal: auth.Anonymous(),
		decision:  auth.Deny("stub", "internal error"),
		err:       errors.New("db connection refused"),
	}
	registry := newRegistryWithStub(stub)

	req := httptest.NewRequest(http.MethodGet, "/git-receive-pack", nil)
	req.SetBasicAuth("admin", "admin123")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	authMiddleware := NewAuthenticate(registry, zap.NewNop())
	authMiddleware.BasicAuthenticator(c)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "transient error must return 503")
	assert.Empty(t, w.Header().Get("WWW-Authenticate"), "503 must not set WWW-Authenticate")
}

// T012: OutcomeDeny with err == nil returns 401 with WWW-Authenticate header.
func TestBasicAuthCredentialRejection(t *testing.T) {
	stub := &stubAuthNProvider{
		principal: auth.Anonymous(),
		decision:  auth.Deny("stub", "bad credentials"),
		err:       nil,
	}
	registry := newRegistryWithStub(stub)

	req := httptest.NewRequest(http.MethodGet, "/git-receive-pack", nil)
	req.SetBasicAuth("admin", "wrong-password")
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = req

	authMiddleware := NewAuthenticate(registry, zap.NewNop())
	authMiddleware.BasicAuthenticator(c)

	assert.Equal(t, http.StatusUnauthorized, w.Code, "credential rejection must return 401")
	assert.Equal(t, `Basic realm="GitStore"`, w.Header().Get("WWW-Authenticate"))
}

// T035: PushContextInserter stores PushContext in request context with correct fields.
func TestPushContextInserter(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const repoID = "01960000-0000-7000-8000-000000000001"
	const nsID = "01960000-0000-7000-8000-000000000010"
	principal := &auth.Principal{Subject: "admin", Issuer: "static-users", AuthMethod: "basic"}

	store := &testutil.StubStore{
		GetRepositoryFunc: func(_ context.Context, id string) (*datastore.Repository, error) {
			if id != repoID {
				return nil, datastore.ErrNotFound
			}
			return &datastore.Repository{
				ID:               repoID,
				NamespaceID:      nsID,
				Name:             "catalog",
				MaxPackSizeBytes: 52428800,
				MaxFileSizeBytes: 10485760,
			}, nil
		},
	}

	registry := auth.NewProviderRegistry(
		auth.NewChainedAuthN(&stubAuthNProvider{
			principal: principal,
			decision:  auth.Allow("stub", "ok"),
		}),
		nil, nil,
	)

	var capturedCtx context.Context
	router := gin.New()
	authorizeMiddleware := NewAuthorizeWithStore(registry, store, zap.NewNop())
	router.POST("/:namespace/:repo/git-receive-pack",
		func(c *gin.Context) {
			// Inject principal into request context (normally done by BasicAuthenticator).
			ctx := auth.ContextWithPrincipal(c.Request.Context(), principal)
			c.Request = c.Request.WithContext(ctx)
			c.Set(repoIDKey, repoID)
			c.Set(approvedRepositoryActionKey, "repository.write.any")
			c.Next()
		},
		authorizeMiddleware.PushContextInserter,
		func(c *gin.Context) {
			capturedCtx = c.Request.Context()
			c.Status(http.StatusOK)
		},
	)

	req := httptest.NewRequest(http.MethodPost, "/gitstore/catalog/git-receive-pack", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.NotNil(t, capturedCtx)

	pc := gitclient.PushContextFromContext(capturedCtx)
	require.NotNil(t, pc, "PushContext must be set in request context")
	assert.Equal(t, repoID, pc.RepositoryId)
	require.NotNil(t, pc.Authorization)
	require.NotNil(t, pc.Authorization.Actor)
	assert.Equal(t, "admin", pc.Authorization.Actor.Subject)
	assert.Equal(t, int64(52428800), pc.Policy.MaxPackSizeBytes)
	assert.Equal(t, int64(10485760), pc.Policy.MaxFileSizeBytes)
}

// T013: OutcomeAllow passes through to the next handler.
func TestBasicAuthAllow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	stub := &stubAuthNProvider{
		principal: &auth.Principal{Subject: "admin", Issuer: "stub", AuthMethod: "basic"},
		decision:  auth.Allow("stub", "valid"),
		err:       nil,
	}
	registry := newRegistryWithStub(stub)

	reached := false
	router := gin.New()
	authMiddleware := NewAuthenticate(registry, zap.NewNop())
	router.GET("/git-upload-pack", authMiddleware.BasicAuthenticator, func(c *gin.Context) {
		reached = true
		c.Status(http.StatusOK)
	})

	req := httptest.NewRequest(http.MethodGet, "/git-upload-pack", nil)
	req.SetBasicAuth("admin", "admin123")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "request must reach next handler on allow")
	assert.True(t, reached, "next handler must be called on allow")
}
