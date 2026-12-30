// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/99designs/gqlgen/graphql"

	gqlhandler "github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/lru"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/gin-gonic/gin"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/generated"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/admissionreport"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/gitstore-dev/gitstore/api/internal/middleware"
	"github.com/gitstore-dev/gitstore/api/internal/middleware/security"
	"github.com/gitstore-dev/gitstore/api/internal/query"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/storefront"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gitstore-dev/gitstore/api/internal/wsregistry"
	"github.com/gitstore-dev/gitstore/observability"
	"github.com/gorilla/websocket"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

// GraphQLHandlerDeps are the dependencies for NewGraphQLHandler.
type GraphQLHandlerDeps struct {
	ProvisionNamespaceRepository func(context.Context, string) error
	RegisterCleanup              func(func())
	Endpoint                     config.EndpointConfig
	TrustedProxies               []string
	Store                        datastore.Datastore
	GitWriter                    resolver.GitWriter
	Logger                       *zap.Logger
	Registry                     *auth.ProviderRegistry
	Clock                        apiruntime.Clock
	IDs                          apiruntime.IDGenerator
	CommittedManifestAdmitter    admission.CommittedManifestAdmitter
	RBACValidator                *admission.RBACValidator
	TranslationActivation        cataloggrpc.TranslationActivation
	ResourceJournal              datastore.ResourceWatchJournal
	ResourceWatchReady           func(context.Context) error
	AuthorizationReady           func(context.Context) error
	GitTransportReady            func(context.Context) error
	ConfigurationObservation     func() resolver.ConfigurationObservation
	PublicationRevision          func() (string, bool)
	MetadataRefresh              func() (discovery.MetadataRefreshSummary, bool)
	NamespaceWatch               config.WatchJournalConfig
	NamespaceMetrics             *watchjournal.Metrics
	// PushLimits is the shared static platform push-size ceiling; see
	// config.PushLimitsConfig.
	PushLimits config.PushLimitsConfig
	// ServiceAccountAudience is the configured audience value that the server
	// issues tokens for. Must be provided to the resolver (spec 061).
	ServiceAccountAudience      string
	ServiceAccountDeletionGuard func(*datastore.ServiceAccount, func() error) error
	// RateLimitPerSecond/RateLimitBurst configure the per-client-IP token
	// bucket guarding /admin/graphql. A zero RateLimitPerSecond falls back to
	// defaultRateLimitPerSecond/defaultRateLimitBurst (the same defaults
	// config.Load applies), so callers that leave this zero-valued (e.g.
	// tests) keep working unchanged.
	RateLimitPerSecond float64
	RateLimitBurst     int
	// ConnectionRegistry tracks authenticated ServiceAccount WebSockets for
	// immediate local revocation. A fresh registry is created when omitted.
	ConnectionRegistry *wsregistry.Registry
}

func deploymentConfigurationObservation(runtime *discoveryRuntime, notification config.NotificationConfig) resolver.ConfigurationObservation {
	runtime.mu.RLock()
	defer runtime.mu.RUnlock()
	settings := runtime.settings
	advertised := runtime.advertised
	return resolver.ConfigurationObservation{
		DiscoveryEnabled: settings.Enabled, DiscoveryProfilePresent: settings.ProfileID != "", DiscoveryValid: runtime.err == nil,
		AdminDisclosed: advertised.Admin.Disclose, AdminAddressPresent: advertised.Admin.URI != "",
		GitDisclosed: advertised.GitHTTP.Disclose, GitAddressPresent: advertised.GitHTTP.URI != "",
		StorefrontDisclosed: advertised.Storefront.Disclose, StorefrontAddressPresent: advertised.Storefront.URI != "",
		NotificationEnabled:            notification.Provider != "" && notification.Provider != "none",
		NotificationSenderPresent:      notification.Simple.Sender != "" || notification.Development.Sender != "",
		NotificationTransportPresent:   notification.Simple.SMTPURI != "" || notification.Development.SMTPURI != "",
		NotificationCredentialsPresent: notification.APIKey != "" || notification.Simple.APIKey != "",
		OptionalFeatures:               registeredOptionalFeatures(settings, runtime.registered),
	}
}

func registeredOptionalFeatures(settings config.DiscoveryConfig, registered discovery.Registry) []resolver.OptionalFeatureObservation {
	extensionFeatures := map[string]resolver.ConfigurationFeature{
		"admin":           resolver.ConfigurationFeatureAdmin,
		"oidc-bridge":     resolver.ConfigurationFeatureOIDCBridge,
		"recommendations": resolver.ConfigurationFeatureRecommendations,
		"hooks":           resolver.ConfigurationFeatureHooks,
	}
	features := make([]resolver.OptionalFeatureObservation, 0, len(extensionFeatures)+1)
	seen := make(map[resolver.ConfigurationFeature]bool, len(extensionFeatures)+1)
	for _, owner := range registered.Extensions {
		feature, allowed := extensionFeatures[owner.ID]
		if !allowed || seen[feature] {
			continue
		}
		seen[feature] = true
		enabled := false
		for _, configured := range settings.Extensions {
			if configured.ID == owner.ID && configured.Version == owner.Version {
				enabled = owner.Enabled && configured.Enabled
				break
			}
		}
		features = append(features, resolver.OptionalFeatureObservation{Feature: feature, Enabled: enabled})
	}
	for _, owner := range registered.Search {
		if owner.Kind != query.AdmissionReportKind || seen[resolver.ConfigurationFeatureSearch] {
			continue
		}
		seen[resolver.ConfigurationFeatureSearch] = true
		enabled := false
		for _, configured := range settings.Search {
			if configured.Kind == owner.Kind {
				enabled = true
				break
			}
		}
		features = append(features, resolver.OptionalFeatureObservation{Feature: resolver.ConfigurationFeatureSearch, Enabled: enabled})
	}
	slices.SortFunc(features, func(a, b resolver.OptionalFeatureObservation) int {
		return strings.Compare(string(a.Feature), string(b.Feature))
	})
	return features
}

func (deps GraphQLHandlerDeps) rateLimitConfig() config.RateLimitConfig {
	limits := config.RateLimitConfig{PerSecond: deps.RateLimitPerSecond, Burst: deps.RateLimitBurst}
	if limits.PerSecond <= 0 {
		limits.PerSecond = defaultRateLimitPerSecond
	}
	if limits.Burst <= 0 {
		limits.Burst = defaultRateLimitBurst
	}
	return limits
}

// NewGraphQLHandler builds a GraphQL HTTP handler.
func NewGraphQLHandler(deps GraphQLHandlerDeps) (*gin.Engine, error) {
	if deps.Endpoint.Limits.BodyBytes == 0 {
		policy := deps.Endpoint.CORS
		deps.Endpoint = config.DefaultEndpoint("admin")
		if policy.AllowedOrigins != nil {
			deps.Endpoint.CORS = policy
		}
	}
	if err := deps.Endpoint.Validate(); err != nil {
		return nil, err
	}
	if deps.Registry == nil || deps.Registry.AuthN() == nil || deps.Registry.AuthZ() == nil {
		return nil, fmt.Errorf("app: authn and authz provider registry is required")
	}
	adminSchema := generated.NewExecutableSchema(generated.Config{}).Schema()
	diagnosticsHealth := health.NewHandler(health.HandlerDeps{
		Store:              deps.Store,
		Logger:             deps.Logger,
		Version:            version,
		Clock:              deps.Clock,
		ResourceWatchReady: deps.ResourceWatchReady,
		AuthorizationReady: deps.AuthorizationReady,
		GitTransportReady:  deps.GitTransportReady,
	})
	connectionRegistry := deps.ConnectionRegistry
	if connectionRegistry == nil {
		connectionRegistry = wsregistry.New()
	}
	rootResolver, err := resolver.NewResolver(resolver.ResolverDeps{
		ProvisionNamespaceRepository: deps.ProvisionNamespaceRepository,
		Store:                        deps.Store,
		GitWriter:                    deps.GitWriter,
		Registry:                     deps.Registry,
		Logger:                       deps.Logger,
		Clock:                        deps.Clock,
		IDGenerator:                  deps.IDs,
		CommittedManifestAdmitter:    deps.CommittedManifestAdmitter,
		RBACValidator:                deps.RBACValidator,
		TranslationActivation:        deps.TranslationActivation,
		TranslationControllerSubject: deps.Endpoint.ControllerSubject,
		ResourceJournal:              deps.ResourceJournal,
		NamespaceWatch:               deps.NamespaceWatch,
		NamespaceMetrics:             deps.NamespaceMetrics,
		PushLimits:                   deps.PushLimits,
		ServiceAccountAudience:       deps.ServiceAccountAudience,
		ServiceAccountDeletionGuard:  deps.ServiceAccountDeletionGuard,
		SoftwareVersion:              version,
		AdminSchemaDigest:            adminSchemaDigest(adminSchema),
		DiagnosticsHealth:            diagnosticsHealth.Diagnostics,
		ConfigurationObservation:     deps.ConfigurationObservation,
		PublicationRevision:          deps.PublicationRevision,
		MetadataRefresh:              deps.MetadataRefresh,
		ConnectionRegistry:           connectionRegistry,
	})
	if err != nil {
		return nil, err
	}
	schema := generated.NewExecutableSchema(generated.Config{Resolvers: rootResolver})
	limits := deps.Endpoint.Limits
	gqlServer := gqlhandler.New(security.LimitSchema(schema, limits))
	gqlServer.SetParserTokenLimit(limits.ParserTokens)
	gqlServer.SetValidationRulesFn(security.BoundedValidationRules(limits.ValidationErrors))

	gqlServer.AddTransport(transport.Websocket{
		InitTimeout: deps.Endpoint.Limits.Deadline,
		Upgrader: websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			return deps.Endpoint.CORS.Allows(r.Header.Get("Origin"), scheme+"://"+r.Host)
		}},
		KeepAlivePingInterval: 10 * time.Second,
		InitFunc:              webSocketInitFunc(deps.Registry, connectionRegistry, deps.Store),
		CloseFunc: func(ctx context.Context, _ int) {
			cancelWebSocketLifetime(ctx)
			connectionRegistry.Unregister(ctx)
		},
	})
	gqlServer.AddTransport(transport.Options{})
	gqlServer.AddTransport(transport.GET{})
	gqlServer.AddTransport(transport.POST{})
	gqlServer.AddTransport(transport.MultipartForm{})

	gqlServer.SetQueryCache(lru.New[*ast.QueryDocument](1000))

	gqlServer.Use(extension.Introspection{})
	gqlServer.Use(admissionreport.Extension{})
	gqlServer.Use(rootResolver.ProvenanceExtension())
	gqlServer.Use(extension.AutomaticPersistedQuery{
		Cache: lru.New[string](100),
	})
	gqlServer.Use(security.OperationBounds{Limits: limits})
	gqlServer.Use(extension.FixedComplexityLimit(limits.Complexity, security.ComplexityOptions(schema.Schema())...))

	authenticateMiddleware := security.NewAuthenticate(deps.Registry, deps.Logger)
	authorizeMiddleware := security.NewAuthorizeWithStore(deps.Registry, deps.Store, deps.Logger)
	gqlServer.AroundOperations(authenticateMiddleware.GraphQLAuthenticator)
	control := newOperationAdmission(deps.Endpoint)
	gqlServer.AroundOperations(control.middleware)
	gqlServer.AroundOperations(func(ctx context.Context, next graphql.OperationHandler) graphql.ResponseHandler {
		principal := auth.PrincipalFromContext(ctx)
		if principal == nil || principal.AuthMethod == "none" {
			graphql.GetOperationContext(ctx).DisableIntrospection = true
		}
		return next(ctx)
	})
	gqlServer.AroundOperations(authorizeMiddleware.GraphQLAuthorizer)
	gqlServer.AroundFields(authorizeMiddleware.GraphQLFieldAuthorizer)
	gqlServer.AroundFields(func(ctx context.Context, next graphql.Resolver) (any, error) {
		field := graphql.GetFieldContext(ctx)
		principal := auth.PrincipalFromContext(ctx)
		if field != nil && field.Object == "Query" && (field.Field.Name == "__schema" || field.Field.Name == "__type") && (principal == nil || principal.AuthMethod == "none") {
			return nil, &gqlerror.Error{Message: "authentication is required for introspection", Extensions: map[string]any{"code": "UNAUTHENTICATED"}}
		}
		return next(ctx)
	})
	gqlServer.AroundResponses(authorizeMiddleware.GraphQLResponseAuthorizer)

	operationHandler := observability.HTTPHandler(gqlServer, deps.Logger)
	gqlHandler := gin.HandlerFunc(func(c *gin.Context) {
		if c.Request.Method == http.MethodGet && !websocket.IsWebSocketUpgrade(c.Request) {
			c.AbortWithStatus(http.StatusMethodNotAllowed)
			return
		}
		if !authenticateMiddleware.AuthenticateWebSocketUpgrade(c) {
			return
		}
		ctx := security.ContextWithRemoteAddr(c.Request.Context(), c.RemoteIP())
		c.Request = c.Request.WithContext(ctx)
		operationHandler.ServeHTTP(c.Writer, c.Request)
	})

	rateLimit := deps.rateLimitConfig()
	rateLimitMiddleware := security.NewBoundedRateLimit(rateLimit.PerSecond, rateLimit.Burst, limits.LimiterKeys, limits.IdleTTL)
	if deps.RegisterCleanup != nil {
		deps.RegisterCleanup(rateLimitMiddleware.Close)
		deps.RegisterCleanup(control.budget.Close)
		stop, err := observeEndpointResources("admin", limits, rateLimitMiddleware, control.budget, connectionRegistry)
		if err != nil {
			return nil, err
		}
		deps.RegisterCleanup(stop)
	}
	admission := newEndpointAdmission("admin", limits)
	requestIdMiddleware := middleware.NewRequestId(deps.IDs)

	r := gin.New()
	if err := r.SetTrustedProxies(deps.TrustedProxies); err != nil {
		return nil, err
	}
	r.Use(adminGraphQLCacheControl)
	r.Use(gin.Recovery())
	r.Use(requestIdMiddleware.RequestIdInserter)
	r.Use(admission.observeIngress())
	r.Use(security.EndpointCORS(deps.Endpoint.CORS, "/admin/graphql"))
	r.Use(rateLimitMiddleware.RateLimiter)
	r.GET("/admin/playground", playgroundHandler)
	r.POST("/admin/graphql", security.SecureHeaders, admission.middleware(), gqlHandler)
	// GET /admin/graphql serves the graphql-transport-ws WebSocket upgrade for
	// subscriptions (spec 040) — transport.Websocket handles the upgrade
	// itself; a plain GET without the Upgrade header falls through to
	// gqlgen's own "must be POST" response.
	r.GET("/admin/graphql", security.SecureHeaders, admission.middleware(), gqlHandler)
	r.OPTIONS("/admin/graphql", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	return r, nil
}

// Enforce the policy at emission: ingress and operation admission may replace
// Cache-Control while rejecting a request, before the GraphQL handler runs.
func adminGraphQLCacheControl(c *gin.Context) {
	if c.Request.URL.Path == "/admin/graphql" {
		c.Writer = &adminGraphQLResponseWriter{ResponseWriter: c.Writer}
		c.Header("Cache-Control", "private,no-store")
	}
	c.Next()
}

type adminGraphQLResponseWriter struct{ gin.ResponseWriter }

func (w *adminGraphQLResponseWriter) WriteHeader(status int) {
	w.Header().Set("Cache-Control", "private,no-store")
	w.ResponseWriter.WriteHeader(status)
}

func (w *adminGraphQLResponseWriter) WriteHeaderNow() {
	w.Header().Set("Cache-Control", "private,no-store")
	w.ResponseWriter.WriteHeaderNow()
}

func (w *adminGraphQLResponseWriter) Write(body []byte) (int, error) {
	w.WriteHeaderNow()
	return w.ResponseWriter.Write(body)
}

func (w *adminGraphQLResponseWriter) WriteString(body string) (int, error) {
	w.WriteHeaderNow()
	return w.ResponseWriter.WriteString(body)
}

func (w *adminGraphQLResponseWriter) Flush() {
	w.WriteHeaderNow()
	w.ResponseWriter.Flush()
}

func adminSchemaDigest(schema *ast.Schema) string {
	if schema == nil {
		return ""
	}
	var serialized bytes.Buffer
	formatter.NewFormatter(&serialized, formatter.WithComments()).FormatSchema(schema)
	digest := sha256.Sum256(serialized.Bytes())
	return hex.EncodeToString(digest[:])
}

type webSocketLifetimeCancelContextKey struct{}

func webSocketInitFunc(registry *auth.ProviderRegistry, connectionRegistry *wsregistry.Registry, store datastore.Datastore) transport.WebsocketInitFunc {
	return func(ctx context.Context, initPayload transport.InitPayload) (context.Context, *transport.InitPayload, error) {
		generation := connectionRegistry.Generation()
		if registry == nil || registry.AuthN() == nil {
			return nil, nil, errors.New("unauthorized")
		}
		authorization := initPayload.Authorization()
		if authorization == "" {
			return nil, nil, errors.New("unauthorized")
		}
		headers := make(http.Header)
		headers.Set("Authorization", authorization)

		authCtx := ctx
		if bearer, ok := strings.CutPrefix(authorization, "Bearer "); ok {
			authCtx = auth.ContextWithRawToken(authCtx, bearer)
		}
		principal, decision, err := registry.AuthN().Authenticate(authCtx, auth.AuthRequest{
			Header:     headers,
			RemoteAddr: security.RemoteAddrFromContext(authCtx),
		})
		if err != nil || decision.Outcome != auth.OutcomeAllow || principal == nil || principal.AuthMethod == "none" {
			return nil, nil, errors.New("unauthorized")
		}
		if !principal.ExpiresAt.IsZero() && !principal.ExpiresAt.After(time.Now()) {
			return nil, nil, errors.New("unauthorized")
		}

		principal, err = auth.EnrichPrincipal(authCtx, registry.UserDir(), principal)
		if err != nil {
			return nil, nil, errors.New("directory admission failed")
		}
		deadline := principal.ExpiresAt
		if directory := registry.UserDir(); directory != nil && directory.Name() != "none" {
			lease := 5*time.Minute - time.Second
			if provider, ok := directory.(interface{ ProfileLeaseDuration() time.Duration }); ok {
				lease = min(lease, provider.ProfileLeaseDuration())
			}
			if lease <= 0 {
				return nil, nil, errors.New("invalid directory lease")
			}
			expiry := time.Now().Add(lease)
			if !principal.ProfileExpiresAt.IsZero() && principal.ProfileExpiresAt.Before(expiry) {
				expiry = principal.ProfileExpiresAt
			}
			if deadline.IsZero() || expiry.Before(deadline) {
				deadline = expiry
			}
		}
		{
			var cancel context.CancelFunc
			if deadline.IsZero() {
				authCtx, cancel = context.WithCancel(authCtx)
			} else {
				authCtx, cancel = context.WithDeadline(authCtx, deadline)
			}
			authCtx = context.WithValue(authCtx, webSocketLifetimeCancelContextKey{}, cancel)
			key := principal.ServiceAccountUID
			if key == "" {
				key = "principal:" + principalKey(principal)
			}
			authCtx = connectionRegistry.RegisterGeneration(authCtx, key, cancel, generation)
			if authCtx.Err() != nil {
				return nil, nil, errors.New("unauthorized")
			}
		}
		if principal.ServiceAccountUID != "" {
			if store == nil {
				cancelWebSocketLifetime(authCtx)
				connectionRegistry.Unregister(authCtx)
				return nil, nil, errors.New("unauthorized")
			}
			account, err := store.GetServiceAccountByUID(authCtx, principal.ServiceAccountUID)
			if err != nil || account == nil || account.Disabled || account.DeletionTimestamp != nil {
				cancelWebSocketLifetime(authCtx)
				connectionRegistry.Unregister(authCtx)
				return nil, nil, errors.New("unauthorized")
			}
		}
		if replayBookmark, _ := initPayload["replayBookmark"].(bool); replayBookmark {
			authCtx = watchjournal.WithReplayBookmark(authCtx)
		}
		return auth.ContextWithPrincipal(authCtx, principal), nil, nil
	}
}

func cancelWebSocketLifetime(ctx context.Context) {
	if cancel, ok := ctx.Value(webSocketLifetimeCancelContextKey{}).(context.CancelFunc); ok {
		cancel()
	}
}

func playgroundHandler(c *gin.Context) { endpointPlayground("admin").ServeHTTP(c.Writer, c.Request) }

// NewStorefrontHandler mounts only the fixed public endpoint. It never constructs
// a management resolver or accepts datastore/Git dependencies.
func NewStorefrontHandler(options config.EndpointConfig, limits config.RateLimitConfig, trusted []string, cleanup ...func(func())) (*gin.Engine, error) {
	if options.Limits.BodyBytes == 0 {
		options = config.DefaultEndpoint("storefront")
	}
	if err := options.Validate(); err != nil {
		return nil, err
	}
	r := gin.New()
	if err := r.SetTrustedProxies(trusted); err != nil {
		return nil, err
	}
	r.Use(gin.Recovery())
	admission := newEndpointAdmission("storefront", options.Limits)
	r.Use(admission.observeIngress())
	r.Use(security.EndpointCORS(options.CORS, "/storefront/graphql"))
	if limits.PerSecond <= 0 {
		limits.PerSecond = 200
		limits.Burst = 400
	}
	limiter := security.NewBoundedRateLimit(limits.PerSecond, limits.Burst, options.Limits.LimiterKeys, options.Limits.IdleTTL)
	for _, register := range cleanup {
		register(limiter.Close)
		stop, err := observeEndpointResources("storefront", options.Limits, limiter, nil, nil)
		if err != nil {
			return nil, err
		}
		register(stop)
	}
	r.Use(limiter.RateLimiter)
	unavailable := gin.WrapH(storefront.NewHandler())
	r.POST("/storefront/graphql", admission.middleware(), unavailable)
	r.GET("/storefront/graphql", admission.middleware(), unavailable)
	r.OPTIONS("/storefront/graphql", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	r.GET("/storefront/playground", gin.WrapH(endpointPlayground("storefront")))
	return r, nil
}
