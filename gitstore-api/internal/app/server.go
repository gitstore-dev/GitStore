// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
	catalogv1 "github.com/gitstore-dev/gitstore/api/gen/gitstore/catalog/v1"
	"github.com/gitstore-dev/gitstore/api/internal/admin/graph/resolver"
	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/anonymous"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/kratos"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/oidcjwt"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/opa"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/rbaclocal"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountassertion"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/serviceaccountjwt"
	"github.com/gitstore-dev/gitstore/api/internal/auth/provider/staticusers"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	dsfactory "github.com/gitstore-dev/gitstore/api/internal/datastore/factory"
	"github.com/gitstore-dev/gitstore/api/internal/gitclient"
	"github.com/gitstore-dev/gitstore/api/internal/githttp"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/gitstore-dev/gitstore/api/internal/notification"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gitstore-dev/gitstore/api/internal/wsregistry"
	"github.com/gitstore-dev/gitstore/observability"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

const version = "0.1.0-alpha.13" // x-release-please-version

// defaultRateLimitPerSecond/defaultRateLimitBurst mirror config.Load's
// api.rate_limit.per_second/api.rate_limit.burst defaults, used as a
// fallback when NewGraphQLHandler is called directly with a zero value
// (e.g. by tests that don't go through config.Load).
const (
	defaultRateLimitPerSecond = 500
	defaultRateLimitBurst     = 1000
	namespaceWatchStopTimeout = 5 * time.Second
)

// authReloader validates and reloads the complete configured auth provider set.
type authReloader interface {
	Reload() error
}

// providerShutdowner is implemented by auth providers and runtimes that own resources.
type providerShutdowner interface {
	Shutdown()
}

// Server is the composed API runtime.
type Server struct {
	cfg                                       *config.Config
	log                                       *zap.Logger
	store                                     datastore.Datastore
	gitClient                                 *gitclient.Client
	httpServers                               []httpEndpoint
	connections                               *wsregistry.Registry
	grpcServer                                *grpc.Server
	grpcListener                              net.Listener
	authReloader                              authReloader
	providerShutdown                          []providerShutdowner
	namespaceWatch                            *namespaceWatchRuntime
	endpointCleanup                           []func()
	bootstrap                                 *bootstrapRuntime
	discovery                                 *discoveryRuntime
	discoveryLoader                           func() (*config.Config, error)
	roleReady                                 *roleReadiness
	runtimeCancel                             context.CancelFunc
	targetMaintenanceDone                     chan struct{}
	reportMaintenanceDone                     chan struct{}
	serviceAccountProjectionMaintenanceDone   chan struct{}
	categoryAncestorProjectionMaintenanceDone chan struct{}
	categoryProductProjectionMaintenanceDone  chan struct{}
	categoryTaxonomyLocatorMaintenanceDone    chan struct{}
	repairEngine                              *repair.Engine
	repairMetrics                             *repair.Metrics
	repairFeedRunners                         []repair.FeedRunner
	repairDone                                chan struct{}
	repairFeedDone                            []chan struct{}
	rbacEvidence                              *rbacRuntimeEvidence
}

type namespaceCDCRunner interface {
	RunNamespaceCDC(context.Context, *watchjournal.Materializer, datastore.NamespaceWatchLease, time.Duration, time.Duration, func()) error
}

// repositoryCDCRunner is optional during the rolling upgrade: older
// datastores continue serving Namespace CDC, while Scylla implementations
// with the Repository authoritative source join the same lease and journal.
type repositoryCDCRunner interface {
	RunRepositoryCDC(context.Context, *watchjournal.Materializer, datastore.ResourceWatchLease, time.Duration, time.Duration, func()) error
}

// catalogCDCRunner serves every registered namespaced catalog kind (Product,
// File, CategoryTaxonomy, ...) from its authoritative table into the shared
// journal, one reader per kind.
type catalogCDCRunner interface {
	CatalogCDCKinds() []string
	RunCatalogCDC(context.Context, string, *watchjournal.Materializer, datastore.ResourceWatchLease, time.Duration, time.Duration, func()) error
}

type namespaceWatchRuntime struct {
	journal          datastore.NamespaceWatchJournal
	materializer     *watchjournal.Materializer
	leaseManager     *watchjournal.LeaseManager
	metrics          *watchjournal.Metrics
	runner           namespaceCDCRunner
	repositoryRunner repositoryCDCRunner
	catalogRunner    catalogCDCRunner
	cfg              config.WatchJournalConfig
	log              *zap.Logger
	cancel           context.CancelFunc
	done             chan struct{}
}

func namespaceWatchMetrics(runtime *namespaceWatchRuntime) *watchjournal.Metrics {
	if runtime == nil {
		return nil
	}
	return runtime.metrics
}

func buildRepairRuntime(store any, holder string) (*repair.Engine, []repair.FeedRunner, *repair.Metrics, error) {
	var engine *repair.Engine
	var metrics *repair.Metrics
	var feeds []repair.FeedRunner
	if provider, ok := store.(repair.Provider); ok {
		checkpoints := provider.RepairCheckpointStore()
		adapters := provider.RepairAdapters()
		if checkpoints == nil || len(adapters) == 0 {
			return nil, nil, nil, errors.New("datastore repair provider has no checkpoint store or adapters")
		}
		registry := &repair.Registry{}
		for _, adapter := range adapters {
			if err := registry.Register(adapter); err != nil {
				return nil, nil, nil, fmt.Errorf("register repair adapter: %w", err)
			}
		}
		var err error
		engine, err = repair.NewEngine(checkpoints, registry, repair.DefaultConfig(holder))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("create repair engine: %w", err)
		}
		metrics, err = repair.NewMetrics(otel.Meter("gitstore/repair"), engine)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("register repair metrics: %w", err)
		}
	}
	if feedProvider, ok := store.(repair.FeedProvider); ok {
		feeds = append(feeds, feedProvider.RepairFeedRunners()...)
	}
	if engine == nil && len(feeds) > 0 {
		return nil, nil, nil, errors.New("datastore repair feed has no repair engine")
	}
	seen := make(map[string]struct{}, len(feeds))
	feedFamilies := make(map[string]struct{}, len(feeds))
	if engine != nil {
		for _, family := range engine.Families() {
			feedFamilies[family] = struct{}{}
		}
	}
	for _, runner := range feeds {
		if runner == nil || strings.TrimSpace(runner.Name()) == "" {
			if metrics != nil {
				_ = metrics.Close()
			}
			return nil, nil, nil, errors.New("datastore provided an invalid repair feed runner")
		}
		if _, exists := feedFamilies[runner.Name()]; !exists {
			if metrics != nil {
				_ = metrics.Close()
			}
			return nil, nil, nil, fmt.Errorf("repair feed %q has no registered repair family", runner.Name())
		}
		if _, exists := seen[runner.Name()]; exists {
			if metrics != nil {
				_ = metrics.Close()
			}
			return nil, nil, nil, fmt.Errorf("duplicate repair feed runner %q", runner.Name())
		}
		seen[runner.Name()] = struct{}{}
	}
	if provider, ok := store.(repair.CoverageGuardProvider); ok && engine != nil {
		provider.SetRepairCoverageGuard(engine)
	}
	return engine, feeds, metrics, nil
}

func registerIdentityMailRoute(router *gin.Engine, cfg config.ApiConfig, runtime *providerRegistryRuntime) error {
	if err := cfg.Notification.Validate(); err != nil {
		return err
	}
	if cfg.Notification.Provider != "simple" {
		return nil
	}
	provider, err := notification.NewDevelopment(cfg.Notification.Development.SMTPURI, cfg.Notification.Development.Sender, cfg.Notification.MaxConcurrent)
	if err != nil {
		return err
	}
	bodyBytes := cfg.Notification.MaxBodyBytes
	endpointBytes := cfg.Admin.Limits.BodyBytes
	if endpointBytes == 0 {
		endpointBytes = config.DefaultEndpoint("admin").Limits.BodyBytes
	}
	if endpointBytes < bodyBytes {
		bodyBytes = endpointBytes
	}
	handler, err := notification.NewMailHandler(provider, cfg.Notification.APIKey, bodyBytes, cfg.Notification.MaxConcurrent, cfg.Notification.Timeout)
	if err != nil {
		return err
	}
	router.Any("/internal/notifications/mail", gin.WrapH(handler))
	runtime.setInvitationSender(func(ctx context.Context, profile *auth.UserProfile, link string) error {
		ctx, cancel := context.WithTimeout(ctx, cfg.Notification.Timeout)
		defer cancel()
		return provider.Send(ctx, notification.Message{Recipient: profile.Email, Subject: "Set up your GitStore account",
			Body: "Complete your GitStore account setup:\n\n" + link, TemplateType: "invitation"})
	})
	return nil
}

// NewServer builds the API, Git HTTP, and catalog gRPC servers from config.
func NewServer(cfg *config.Config, log *zap.Logger) (*Server, error) {
	return newServer(cfg, log)
}

func newServer(cfg *config.Config, log *zap.Logger, runtimeOptions ...rbacRuntimeOptions) (*Server, error) {
	if cfg == nil {
		return nil, fmt.Errorf("app: config is required")
	}
	if log == nil {
		return nil, fmt.Errorf("app: logger is required")
	}
	translationActivation := cataloggrpc.TranslationActivation{
		DescriptorDigest: cfg.Api.Translation.DescriptorDigest,
	}
	if err := translationActivation.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.Api.ValidateRuntime(); err != nil {
		return nil, err
	}
	if err := cfg.Api.ValidatePorts(); err != nil {
		return nil, err
	}
	if err := cfg.Api.ValidateRoleBudgets(); err != nil {
		return nil, err
	}
	if len(cfg.Api.Roles) == 1 && cfg.Api.HasRole(config.RoleStorefront) {
		return newStorefrontServer(cfg, log)
	}
	if err := cfg.Api.Auth.OPA.ValidateProvider(cfg.Api.Auth.AuthZ.Provider); err != nil {
		return nil, err
	}
	if cfg.Api.Auth.OPA.EvidenceDirectory != "" && len(runtimeOptions) > 0 && runtimeOptions[0].observeSnapshot != nil {
		return nil, errors.New("configured RBAC evidence and an injected snapshot observer cannot both be selected")
	}
	constructed := false
	var prepared *opa.Provider
	defer func() {
		if !constructed && prepared != nil {
			prepared.Close()
		}
	}()
	if cfg.Api.Auth.AuthZ.Provider == "opa" {
		if err := cfg.Api.Auth.OPA.Validate("opa"); err != nil {
			return nil, err
		}
		var err error
		prepared, err = opa.NewProviderWithMemoryLimit(context.Background(), cfg.Api.Auth.OPA.SnapshotMemoryBytes)
		if err != nil {
			return nil, err
		}
	}
	for kind, endpoint := range map[string]config.EndpointConfig{"admin": cfg.Api.Admin, "storefront": cfg.Api.Storefront} {
		if endpoint.Limits.BodyBytes != 0 {
			if err := endpoint.Validate(); err != nil {
				return nil, fmt.Errorf("%s profile: %w", kind, err)
			}
		}
	}
	evidence, log, err := newRBACRuntimeEvidence(cfg.Api.Auth.OPA.EvidenceDirectory, log)
	if err != nil {
		return nil, fmt.Errorf("open private RBAC evidence: %w", err)
	}
	defer func() {
		if !constructed && evidence != nil {
			_ = evidence.close()
		}
	}()
	clock := apiruntime.SystemClock{}
	instanceID := uuid.NewString()

	rawStore, err := dsfactory.NewDatastore(cfg.Api.Datastore, log, cfg.Api.Watch.Journal)
	if err != nil {
		return nil, fmt.Errorf("create datastore: %w", err)
	}
	repairEngine, repairFeedRunners, repairMetrics, err := buildRepairRuntime(rawStore, instanceID)
	if err != nil {
		_ = rawStore.Close()
		return nil, err
	}
	defer func() {
		if !constructed && repairMetrics != nil {
			_ = repairMetrics.Close()
		}
	}()
	if cfg.Api.Datastore.Provider == "scylla" {
		if repairEngine == nil || len(repairFeedRunners) == 0 {
			_ = rawStore.Close()
			return nil, errors.New("scylla datastore must provide durable repair adapters, checkpoints, and a private change feed")
		}
		seenFeeds := make(map[string]struct{}, len(repairFeedRunners))
		for _, runner := range repairFeedRunners {
			if runner == nil || strings.TrimSpace(runner.Name()) == "" {
				_ = rawStore.Close()
				return nil, errors.New("scylla datastore provided an invalid repair feed runner")
			}
			if _, exists := seenFeeds[runner.Name()]; exists {
				_ = rawStore.Close()
				return nil, fmt.Errorf("duplicate repair feed runner %q", runner.Name())
			}
			seenFeeds[runner.Name()] = struct{}{}
		}
	}
	var namespaceWatch *namespaceWatchRuntime
	var resourceJournal datastore.ResourceWatchJournal
	{
		journal, journalErr := dsfactory.ResourceWatchJournal(rawStore)
		if journalErr != nil {
			_ = rawStore.Close()
			return nil, fmt.Errorf("create resource watch journal: %w", journalErr)
		}
		resourceJournal = journal
	}
	// Authentication may consume the journal in any authoring role, but only
	// management roles own its CDC materializer and associated metrics.
	if cfg.Api.HasRole(config.RoleCatalog) || cfg.Api.HasRole(config.RoleAdmin) {
		metrics, metricsErr := watchjournal.NewMetrics(otel.Meter("gitstore/watchjournal"))
		if metricsErr != nil {
			_ = rawStore.Close()
			return nil, fmt.Errorf("register Namespace watch metrics: %w", metricsErr)
		}
		defer func() {
			if !constructed {
				_ = metrics.Close()
			}
		}()
		clock := apiruntime.SystemClock{}
		namespaceWatch = &namespaceWatchRuntime{
			journal: resourceJournal,
			materializer: watchjournal.NewMaterializer(resourceJournal, watchjournal.MaterializerConfig{
				EventTTL:         cfg.Api.Watch.Journal.Retention,
				BookmarkInterval: cfg.Api.Watch.Journal.BookmarkInterval,
				Clock:            clock,
				Metrics:          metrics,
			}),
			leaseManager: watchjournal.NewLeaseManager(
				resourceJournal,
				instanceID,
				cfg.Api.Watch.Journal.Materializer.LeaseTTL,
				cfg.Api.Watch.Journal.Materializer.LeaseRenewInterval,
				clock,
			),
			metrics: metrics,
			cfg:     cfg.Api.Watch.Journal,
			log:     log,
		}
		if runner, ok := rawStore.(namespaceCDCRunner); ok {
			namespaceWatch.runner = runner
		}
		if runner, ok := rawStore.(repositoryCDCRunner); ok {
			namespaceWatch.repositoryRunner = runner
		}
		if runner, ok := rawStore.(catalogCDCRunner); ok {
			namespaceWatch.catalogRunner = runner
		}
	}
	store := datastore.NewInstrumentedDatastore(rawStore, cfg.Api.Datastore.Provider, log)
	ids := apiruntime.UUIDGenerator{}

	gitClient, err := gitclient.NewClientWithAddr(cfg.Api.GitService.Uri, cfg.GrpcAuth.HmacSecret)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("connect git-service: %w", err)
	}
	revocations, ok := rawStore.(staticusers.RevocationStore)
	if !ok {
		_ = gitClient.Close()
		_ = store.Close()
		return nil, fmt.Errorf("datastore does not implement shared session revocations")
	}
	registry, authReloader, providerShutdowns, err := buildProviderRegistryWithOPA(cfg, store, log, revocations, prepared, resourceJournal)
	if err != nil {
		_ = gitClient.Close()
		_ = store.Close()
		return nil, fmt.Errorf("build auth provider registry: %w", err)
	}
	defer func() {
		if !constructed {
			for _, provider := range providerShutdowns {
				provider.Shutdown()
			}
			_ = gitClient.Close()
			_ = store.Close()
		}
	}()
	if err := provisionLocalServiceAccounts(context.Background(), rawStore, authReloader.localServiceAccounts); err != nil {
		return nil, fmt.Errorf("provision configured ServiceAccounts: %w", err)
	}
	log.Info("auth providers ready",
		zap.Strings("authn_chain", cfg.Api.Auth.AuthN.Chain),
		zap.String("authz_provider", cfg.Api.Auth.AuthZ.Provider),
		zap.String("userdir_provider", cfg.Api.Auth.UserDir.Provider),
	)
	gitClient.Registry = registry
	gitClient.Store = store
	var dynamic *rbacRuntime
	var validator *admission.RBACValidator
	var recoveryReader rbac.OriginGitReader
	var provisionNamespace func(context.Context, string) error
	var preparedBootstrap atomic.Bool
	if prepared != nil {
		recovery := &rbacRecoveryGit{store: store, client: gitClient}
		recoveryReader = recovery
		provisionNamespace = recovery.provisionNamespace
		option := rbacRuntimeOptions{provider: prepared, prepare: func(ctx context.Context) error {
			err := ensureBootstrapResources(ctx, store, recovery, clock, ids, log)
			if err == nil {
				preparedBootstrap.Store(true)
			}
			return err
		}, observeOnly: !cfg.Api.HasRole(config.RoleAdmin) && !cfg.Api.HasRole(config.RoleCatalog)}
		if evidence != nil {
			option.observeSnapshot = evidence.source.observe
		} else if len(runtimeOptions) > 0 {
			option.observeSnapshot = runtimeOptions[0].observeSnapshot
		}
		dynamic, err = newInitializedCanonicalRBACRuntime(context.Background(), store, resourceJournal, recovery, cfg.Api.Auth.OPA, log,
			option)
		if err != nil {
			return nil, fmt.Errorf("initialize RBAC runtime: %w", err)
		}
		providerShutdowns = append([]providerShutdowner{dynamic}, providerShutdowns...)
		prepared.ConfigureSelfAccessReview(dynamic.validationCapture(registry), dynamic.Ready)
		if cfg.Api.Auth.OPA.WritesEnabled {
			builtins, err := rbac.ReleaseBuiltins()
			if err != nil {
				return nil, err
			}
			validator = &admission.RBACValidator{Capture: dynamic.validationCapture(registry),
				Builtins: builtins, Ready: dynamic.Ready, Clock: clock, IDGenerator: ids,
				ManagedStore: store, ControllerSubject: cfg.Api.Admin.ControllerSubject}
		}
	}
	var bootstrap *bootstrapRuntime
	if prepared == nil && (cfg.Api.HasRole(config.RoleCatalog) || cfg.Api.HasRole(config.RoleAdmin)) {
		bootstrap = newBootstrapRuntime(func(ctx context.Context) error {
			return ensureBootstrapResources(ctx, store, gitClient, clock, ids, log)
		}, log)
	}
	roleReady := &roleReadiness{cfg: cfg.Api, store: store, git: gitClient, bootstrap: bootstrap}
	if dynamic != nil {
		roleReady.authorization = dynamic.Ready
	}
	if namespaceWatch != nil {
		roleReady.journal = func(ctx context.Context) error {
			return namespaceWatchReadiness(ctx, namespaceWatch, clock.Now())
		}
	}
	if repairEngine != nil {
		journalReady := roleReady.journal
		roleReady.journal = func(ctx context.Context) error {
			if journalReady != nil {
				if err := journalReady(ctx); err != nil {
					return err
				}
			}
			return repairEngine.CheckReady(ctx)
		}
	}

	// The same admission runtime serves post-receive batches and synchronous
	// GraphQL committed-manifest convergence. Build it before the GraphQL schema
	// so resolvers never acquire a datastore-only authoring path.
	var catalogServer *cataloggrpc.Server
	if cfg.Api.HasRole(config.RoleCatalog) || cfg.Api.HasRole(config.RoleAdmin) {
		catalogServer, err = cataloggrpc.NewServer(cataloggrpc.ServerDeps{
			Registry:              registry,
			ServiceSecret:         cfg.GrpcAuth.HmacSecret,
			ServiceSecretPrevious: cfg.GrpcAuth.HmacSecretPrevious,
			Store:                 store,
			GitClient:             gitClient,
			RBACValidator:         validator,
			RBACGitReader:         recoveryReader,
			Logger:                log,
			Clock:                 clock,
			TranslationActivation: translationActivation,
		})
		if err != nil {
			return nil, err
		}
	}
	var connections *wsregistry.Registry
	if cfg.Api.HasRole(config.RoleAdmin) {
		connections = wsregistry.New()
		authReloader.setInvalidationHandler(connections.Invalidate)
	}
	var endpointCleanup []func()
	registerCleanup := func(close func()) { endpointCleanup = append(endpointCleanup, close) }
	defer func() {
		if !constructed {
			if connections != nil {
				connections.Close()
			}
			for _, close := range endpointCleanup {
				close()
			}
		}
	}()
	var httpEndpoints []httpEndpoint
	discoveryRuntime, discoveryErr := newDiscoveryRuntimeForRoles(
		cfg.Api.Discovery, cfg.Api.Advertised, cfg.Api.Auth.AuthN.Chain, cfg.Api.Roles,
		registeredDiscoveryCapabilities(), registry, cfg.Api.Auth.OIDC)
	if discoveryErr != nil {
		log.Warn("Discovery publication invalid", zap.Error(discoveryErr))
	}
	roleReady.discovery = discoveryRuntime.Ready
	if cfg.Api.HasRole(config.RoleAdmin) {
		gqlRouter, err := NewGraphQLHandler(GraphQLHandlerDeps{
			ProvisionNamespaceRepository: provisionNamespace,
			RegisterCleanup:              registerCleanup,
			ConnectionRegistry:           connections,
			Endpoint:                     cfg.Api.Admin,
			TrustedProxies:               cfg.Api.TrustedProxies,
			Store:                        store,
			GitWriter:                    gitClient,
			Logger:                       log,
			Registry:                     registry,
			Clock:                        clock,
			IDs:                          ids,
			CommittedManifestAdmitter:    catalogServer,
			TranslationActivation:        translationActivation,
			RBACValidator:                validator,
			ResourceJournal:              resourceJournal,
			ResourceWatchReady:           roleReady.journal,
			AuthorizationReady:           roleReady.authorization,
			ConfigurationObservation: func() resolver.ConfigurationObservation {
				return deploymentConfigurationObservation(discoveryRuntime, cfg.Api.Notification)
			},
			PublicationRevision:         discoveryRuntime.handler.PublicationRevision,
			MetadataRefresh:             discoveryRuntime.metadataRefreshSummary,
			GitTransportReady:           gitClient.TransportReady,
			NamespaceWatch:              cfg.Api.Watch.Journal,
			NamespaceMetrics:            namespaceWatchMetrics(namespaceWatch),
			ServiceAccountAudience:      cfg.Api.Auth.ServiceAccount.Audience,
			ServiceAccountDeletionGuard: authReloader.guardServiceAccountDeletion,
			RateLimitPerSecond:          cfg.Api.RateLimit.PerSecond,
			RateLimitBurst:              cfg.Api.RateLimit.Burst,
			PushLimits:                  cfg.PushLimits,
		})
		if err != nil {
			return nil, err
		}

		if err := registerIdentityMailRoute(gqlRouter, cfg.Api, authReloader); err != nil {
			return nil, err
		}
		router := gqlRouter
		healthMetrics := health.NewHandler(health.HandlerDeps{Store: store, Logger: log, Clock: clock,
			Version: version, InstanceID: instanceID, RegisterCleanup: registerCleanup})
		router.GET("/metrics", healthMetrics.Metrics)
		var graphQlHandler http.Handler = router
		if dynamic != nil {
			graphQlHandler = rbacServingHandler(graphQlHandler, dynamic.Ready)
		}
		if bootstrap != nil {
			graphQlHandler = bootstrapServingHandler(graphQlHandler, bootstrap.ready)
		}
		graphQlHandler = runtimeHTTPHandler(graphQlHandler, roleReady)
		var discoveryBootstrap func(context.Context) error
		if bootstrap != nil {
			discoveryBootstrap = bootstrap.ready
		} else if dynamic != nil {
			discoveryBootstrap = func(context.Context) error {
				if !preparedBootstrap.Load() {
					return errRoleUnavailable
				}
				return nil
			}
		}
		graphQlHandler = adminDiscoveryHandler(graphQlHandler, discoveryRuntime, discoveryRuntime.AdmissionHandler, discoveryBootstrap)

		httpServer := &http.Server{
			Addr:         cfg.Api.BindAddress(config.RoleAdmin),
			Handler:      graphQlHandler,
			ReadTimeout:  15 * time.Second,
			WriteTimeout: 15 * time.Second,
			IdleTimeout:  60 * time.Second,
		}
		httpEndpoints = append(httpEndpoints, httpEndpoint{name: "admin", server: httpServer})
	}

	if cfg.Api.HasRole(config.RoleSmartHTTP) {
		gitHttpHandler := githttp.NewMux(githttp.SmartHttpDeps{
			GitClient: gitClient,
			Store:     store,
			Logger:    log,
			Ids:       ids,
			Registry:  registry,
		})
		if dynamic != nil {
			gitHttpHandler = rbacServingHandler(gitHttpHandler, dynamic.Ready)
		}
		gitHttpServer := &http.Server{
			Addr:              cfg.Api.BindAddress(config.RoleSmartHTTP),
			Handler:           boundedHTTP(observability.HTTPHandler(gitHttpHandler, log), cfg.Api.SmartHTTP),
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       cfg.Api.SmartHTTP.Deadline,
			WriteTimeout:      cfg.Api.SmartHTTP.Deadline,
			IdleTimeout:       60 * time.Second,
		}
		gitHttpServer.Handler = runtimeHTTPHandler(gitHttpServer.Handler, roleReady)
		httpEndpoints = append(httpEndpoints, httpEndpoint{name: "git-http", server: gitHttpServer})
	}

	var grpcListener net.Listener
	var grpcServer *grpc.Server
	if cfg.Api.HasRole(config.RoleCatalog) {
		grpcListener, err = net.Listen("tcp", cfg.Api.BindAddress(config.RoleCatalog))
		if err != nil {
			return nil, fmt.Errorf("listen on catalog gRPC port %d: %w", cfg.Api.GrpcPort, err)
		}
		defer func() {
			if !constructed {
				_ = grpcListener.Close()
			}
		}()
		grpcServer = grpc.NewServer(grpc.MaxRecvMsgSize(96<<20), grpc.ChainUnaryInterceptor(catalogTelemetry, boundedCatalog(cfg.Api.Catalog)))
		catalogv1.RegisterCatalogServiceServer(grpcServer, catalogServer)
		registerCatalogHealth(grpcServer, roleReady)
	}
	if cfg.Api.HasRole(config.RoleStorefront) {
		publicRouter, err := NewStorefrontHandler(cfg.Api.Storefront, cfg.Api.StorefrontRateLimit, cfg.Api.TrustedProxies, registerCleanup)
		if err != nil {
			return nil, err
		}
		publicServer := &http.Server{Addr: cfg.Api.BindAddress(config.RoleStorefront), Handler: runtimeHTTPHandler(publicRouter, roleReady), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
		if cfg.Api.GraphQLLayout == "shared" && cfg.Api.HasRole(config.RoleAdmin) {
			admin := httpEndpoints[0].server
			mux := http.NewServeMux()
			mux.Handle("/storefront/", publicRouter)
			mux.Handle("/", admin.Handler)
			admin.Handler = mux
		} else {
			httpEndpoints = append(httpEndpoints, httpEndpoint{name: "storefront", server: publicServer})
		}
	}
	if cfg.Api.HasRole(config.RoleAdmin) {
		webhooks, err := kratosWebhookServer(cfg.Api.Auth.Kratos, registry)
		if err != nil {
			return nil, err
		}
		if webhooks != nil {
			httpEndpoints = append(httpEndpoints, httpEndpoint{name: "kratos-webhooks", server: webhooks})
		}
	}
	endpoints, err := bindHTTPServers(httpEndpoints)
	if err != nil {
		return nil, err
	}
	constructed = true

	return &Server{
		cfg:               cfg,
		log:               log,
		store:             store,
		gitClient:         gitClient,
		httpServers:       endpoints,
		connections:       connections,
		grpcServer:        grpcServer,
		grpcListener:      grpcListener,
		authReloader:      authReloader,
		providerShutdown:  providerShutdowns,
		namespaceWatch:    namespaceWatch,
		repairEngine:      repairEngine,
		repairMetrics:     repairMetrics,
		repairFeedRunners: repairFeedRunners,
		endpointCleanup:   endpointCleanup,
		bootstrap:         bootstrap,
		discovery:         discoveryRuntime,
		discoveryLoader:   discoveryConfigLoader(os.Args[1:], cfg),
		roleReady:         roleReady,
		rbacEvidence:      evidence,
	}, nil
}

func healthHandler(router *gin.Engine, store datastore.Datastore, log *zap.Logger, clock apiruntime.Clock, namespaceWatch *namespaceWatchRuntime, instanceID string, registerCleanup func(func()), authorizationReady ...func(context.Context) error) *gin.Engine {
	var resourceWatchReady func(context.Context) error
	if namespaceWatch != nil {
		resourceWatchReady = func(ctx context.Context) error {
			return namespaceWatchReadiness(ctx, namespaceWatch, clock.Now())
		}
	}
	deps := health.HandlerDeps{
		Store:              store,
		Logger:             log,
		Version:            version,
		Clock:              clock,
		ResourceWatchReady: resourceWatchReady,
		InstanceID:         instanceID,
		RegisterCleanup:    registerCleanup,
	}
	if len(authorizationReady) > 0 {
		deps.AuthorizationReady = authorizationReady[0]
	}
	healthHandler := health.NewHandler(deps)

	router.GET("/health", healthHandler.Health)
	router.GET("/ready", healthHandler.Ready)
	router.GET("/metrics", healthHandler.Metrics)
	return router
}

func namespaceWatchReadiness(ctx context.Context, runtime *namespaceWatchRuntime, now time.Time) error {
	bounds, err := runtime.journal.Bounds(ctx)
	if err != nil {
		return err
	}
	// Bounds are shared durable state. Refreshing metrics here keeps follower
	// replicas aligned with the leader even though they do not receive the
	// materializer's process-local observation callbacks.
	runtime.metrics.SetBounds(bounds, now)
	maxLag := runtime.cfg.Materializer.MaxLag
	if bounds.ProgressAt.IsZero() || now.Sub(bounds.ProgressAt) > maxLag {
		return watchjournal.ErrMaterializerNotReady
	}
	return nil
}

// serviceAccountStore is the narrow datastore seam shared by the
// ServiceAccount AuthN providers. Assertion authentication additionally needs
// the durable replay operation while JWT authentication uses only the lookup.
type serviceAccountStore interface {
	GetServiceAccountBySubject(ctx context.Context, name string) (*datastore.ServiceAccount, error)
	TryConsumeServiceAccountAssertion(ctx context.Context, jtiDigest string, expiresAt time.Time) (bool, error)
}

// buildProviderRegistry constructs a ProviderRegistry from the application config.
// It reads authn chain, authz provider, and userdir provider from the resolved config.
// The second return value validates and atomically swaps the complete auth set on
// SIGHUP. The third return value lists resources that must be shut down with the server.
func buildProviderRegistry(cfg *config.Config, store serviceAccountStore, log *zap.Logger, revocations staticusers.RevocationStore, journals ...datastore.ResourceWatchJournal) (*auth.ProviderRegistry, *providerRegistryRuntime, []providerShutdowner, error) {
	return buildProviderRegistryWithOPA(cfg, store, log, revocations, nil, journals...)
}

func buildProviderRegistryWithOPA(cfg *config.Config, store serviceAccountStore, log *zap.Logger, revocations staticusers.RevocationStore,
	prepared *opa.Provider, journals ...datastore.ResourceWatchJournal) (*auth.ProviderRegistry, *providerRegistryRuntime, []providerShutdowner, error) {
	registry, shutdowns, err := constructProviderRegistryWithOPA(cfg, store, log, revocations, prepared, journals...)
	if err != nil {
		return nil, nil, nil, err
	}
	runtime := &providerRegistryRuntime{
		cfg: cfg, store: store, log: log, revocations: revocations, registry: registry, shutdowns: shutdowns, preparedOPA: prepared,
		evidenceDirectory: cfg.Api.Auth.OPA.EvidenceDirectory,
		activeAuthN:       append([]string(nil), cfg.Api.Auth.AuthN.Chain...), activeStatic: cfg.Api.Auth.StaticUsers,
		activeUserDir: cfg.Api.Auth.UserDir.Provider, activeKratos: cloneKratosConfig(cfg.Api.Auth.Kratos),
		activeOIDC: cfg.Api.Auth.OIDC, activeServiceAccount: cfg.Api.Auth.ServiceAccount,
		startupServiceAccountAudience:   cfg.Api.Auth.ServiceAccount.Audience,
		startupServiceAccountSigningKey: cfg.Api.Auth.ServiceAccount.SigningKey,
		startupWebhookURI:               cfg.Api.Auth.Kratos.WebhookURI,
		localServiceAccounts:            configuredServiceAccounts(shutdowns),
		declaredServiceAccounts:         declaredServiceAccounts(shutdowns),
	}
	if len(journals) > 0 {
		runtime.journal = journals[0]
	}
	return registry, runtime, []providerShutdowner{runtime}, nil
}

type providerRegistryRuntime struct {
	mu                              sync.Mutex
	reloadMu                        sync.Mutex
	generation                      uint64
	reloadConfigInvalid             bool
	cfg                             *config.Config
	store                           serviceAccountStore
	log                             *zap.Logger
	revocations                     staticusers.RevocationStore
	registry                        *auth.ProviderRegistry
	shutdowns                       []providerShutdowner
	closed                          bool
	journal                         datastore.ResourceWatchJournal
	invalidateConnections           func()
	sendInvitation                  func(context.Context, *auth.UserProfile, string) error
	preparedOPA                     *opa.Provider
	evidenceDirectory               string
	activeAuthN                     []string
	activeStatic                    config.StaticUsersConfig
	activeUserDir                   string
	activeKratos                    config.KratosUserDirConfig
	activeOIDC                      config.OIDCConfig
	activeServiceAccount            config.ServiceAccountConfig
	startupServiceAccountAudience   string
	startupServiceAccountSigningKey string
	startupWebhookURI               string
	localServiceAccounts            []staticusers.LocalServiceAccount
	declaredServiceAccounts         []staticusers.LocalServiceAccount
}

func configuredServiceAccounts(providers []providerShutdowner) []staticusers.LocalServiceAccount {
	for _, provider := range providers {
		if _, ok := provider.(*serviceaccountjwt.Provider); ok {
			return declaredServiceAccounts(providers)
		}
	}
	return nil
}

func declaredServiceAccounts(providers []providerShutdowner) []staticusers.LocalServiceAccount {
	for _, provider := range providers {
		if local, ok := provider.(*staticusers.StaticUsersProvider); ok {
			accounts := local.LocalServiceAccounts()
			if len(accounts) != 0 {
				return accounts
			}
		}
	}
	return nil
}

func (r *providerRegistryRuntime) guardServiceAccountDeletion(account *datastore.ServiceAccount, deleteAccount func() error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, declared := range r.declaredServiceAccounts {
		if declared.Name == account.Name || declared.ID == account.UID {
			return fmt.Errorf("%w: ServiceAccount is declared in active local configuration; remove it and reload before deletion", datastore.ErrConflict)
		}
	}
	return deleteAccount()
}

func onlyRemovedServiceAccounts(current, next []staticusers.LocalServiceAccount) bool {
	byName := make(map[string]staticusers.LocalServiceAccount, len(current))
	for _, account := range current {
		byName[account.Name] = account
	}
	for _, account := range next {
		previous, found := byName[account.Name]
		if !found || !reflect.DeepEqual(previous, account) {
			return false
		}
	}
	return true
}

func (r *providerRegistryRuntime) InvalidatePendingReload() {
	r.mu.Lock()
	r.generation++
	r.reloadConfigInvalid = true
	r.mu.Unlock()
}

// ApplyReloadConfig makes the newly loaded configuration available to the
// provider registry before the SIGHUP reload is constructed.
func (r *providerRegistryRuntime) ApplyReloadConfig(cfg *config.Config) {
	r.mu.Lock()
	// Discovery-only loading intentionally leaves authorization settings
	// unresolved so malformed AuthZ cannot invalidate public discovery. Merge
	// only the authentication and UserDir plane into the retained runtime config.
	r.cfg.Api.Authentication = cfg.Api.Authentication
	r.cfg.Api.UserDir = cfg.Api.UserDir
	r.cfg.Api.Auth.AuthN = cfg.Api.Auth.AuthN
	r.cfg.Api.Auth.StaticUsers = cfg.Api.Auth.StaticUsers
	r.cfg.Api.Auth.UserDir = cfg.Api.Auth.UserDir
	r.cfg.Api.Auth.Kratos = cfg.Api.Auth.Kratos
	r.cfg.Api.Auth.OIDC = cfg.Api.Auth.OIDC
	r.cfg.Api.Auth.ServiceAccount = cfg.Api.Auth.ServiceAccount
	r.generation++
	r.reloadConfigInvalid = false
	r.mu.Unlock()
}

func (r *providerRegistryRuntime) setInvalidationHandler(handler func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.invalidateConnections = handler
	if directory, ok := r.registry.UserDir().(interface{ SetInvalidationHandler(func()) }); ok {
		directory.SetInvalidationHandler(handler)
	}
}

func (r *providerRegistryRuntime) setInvitationSender(sender func(context.Context, *auth.UserProfile, string) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sendInvitation = sender
	if directory, ok := r.registry.UserDir().(interface {
		SetInvitationSender(func(context.Context, *auth.UserProfile, string) error)
	}); ok {
		directory.SetInvitationSender(sender)
	}
}

func (r *providerRegistryRuntime) Reload() (err error) {
	started := time.Now()
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	defer func() {
		auth.ObserveProviderRegistryReload(err == nil)
		diagnostics := r.registry.Diagnostics()
		fields := []zap.Field{
			zap.String("catalog_digest", diagnostics.CatalogDigest),
			zap.String("authz_provider", diagnostics.AuthZ),
			zap.Duration("duration", time.Since(started)),
		}
		if diagnostics.Policy != nil {
			fields = append(fields, zap.String("policy_digest", diagnostics.Policy.Digest))
		}
		if err != nil {
			r.log.Warn("auth provider registry reload rejected", fields...)
		} else {
			r.log.Info("auth provider registry reload accepted", fields...)
		}
	}()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return errors.New("auth provider registry is closed")
	}
	if r.reloadConfigInvalid {
		r.mu.Unlock()
		return errors.New("authentication configuration reload failed")
	}
	if r.cfg.Api.Auth.OPA.EvidenceDirectory != r.evidenceDirectory {
		err := r.authzFailure(errors.New("changing private RBAC evidence capture requires a controlled restart"))
		r.mu.Unlock()
		return err
	}
	current := r.registry.AuthZ()
	if current != nil && current.Name() != r.cfg.Api.Auth.AuthZ.Provider &&
		(current.Name() == "opa" || r.cfg.Api.Auth.AuthZ.Provider == "opa") {
		err := r.authzFailure(errors.New("changing the opa authz provider requires a controlled restart with write freeze and traffic drain"))
		r.mu.Unlock()
		return err
	}
	activeOIDCChain := slices.Contains(config.EffectiveAuthNChain(r.activeAuthN), "oidc")
	nextOIDCChain := slices.Contains(config.EffectiveAuthNChain(r.cfg.Api.Auth.AuthN.Chain), "oidc")
	if r.activeOIDC.Audience != r.cfg.Api.Auth.OIDC.Audience {
		if activeOIDCChain && nextOIDCChain {
			r.mu.Unlock()
			return fmt.Errorf("%w: changing the oidc audience requires a restart", errUnchangedAuthN)
		}
	}
	if r.cfg.Api.Auth.ServiceAccount.Audience != r.startupServiceAccountAudience {
		r.mu.Unlock()
		return errors.New("changing the service account audience requires a restart")
	}
	if r.cfg.Api.Auth.ServiceAccount.SigningKey != r.startupServiceAccountSigningKey {
		r.mu.Unlock()
		return errors.New("changing the service account signing key requires a restart")
	}
	if r.cfg.Api.Auth.Kratos.WebhookURI != r.startupWebhookURI {
		r.mu.Unlock()
		return errors.New("changing the Kratos webhook URI requires a restart")
	}
	candidate := &config.Config{}
	candidate.Api.Auth = r.cfg.Api.Auth
	candidate.Api.Auth.AuthN.Chain = slices.Clone(candidate.Api.Auth.AuthN.Chain)
	candidate.Api.Auth.Kratos = cloneKratosConfig(candidate.Api.Auth.Kratos)
	generation := r.generation
	r.mu.Unlock()
	newRegistry, newShutdowns, err := constructProviderRegistryWithOPA(candidate, r.store, r.log, r.revocations, r.preparedOPA, r.journal)
	r.mu.Lock()
	if r.closed || generation != r.generation {
		r.mu.Unlock()
		for _, provider := range newShutdowns {
			provider.Shutdown()
		}
		return errors.New("auth provider reload superseded or closed")
	}
	if err != nil {
		if errors.Is(err, errAuthzReload) {
			err = r.authzFailure(err)
		} else {
			err = r.unchangedAuthenticationFailure(err, errUnchangedAuthN)
		}
		r.mu.Unlock()
		return err
	}
	newDeclared := declaredServiceAccounts(newShutdowns)
	newConfigured := configuredServiceAccounts(newShutdowns)
	if !onlyRemovedServiceAccounts(r.localServiceAccounts, newConfigured) {
		for _, provider := range newShutdowns {
			provider.Shutdown()
		}
		r.mu.Unlock()
		return errors.New("changing configured ServiceAccounts requires a controlled restart")
	}
	oldShutdowns := r.shutdowns
	if directory, ok := newRegistry.UserDir().(interface{ SetInvalidationHandler(func()) }); ok {
		directory.SetInvalidationHandler(r.invalidateConnections)
	}
	if directory, ok := newRegistry.UserDir().(interface {
		SetInvitationSender(func(context.Context, *auth.UserProfile, string) error)
	}); ok {
		directory.SetInvitationSender(r.sendInvitation)
	}
	changed := !r.sameAuthenticationConfig(candidate.Api.Auth) ||
		!reflect.DeepEqual(r.registry.Diagnostics(), newRegistry.Diagnostics())
	if active, ok := r.registry.AuthN().Provider("simple").(*staticusers.StaticUsersProvider); ok {
		next, _ := newRegistry.AuthN().Provider("simple").(*staticusers.StaticUsersProvider)
		changed = changed || !active.SameAuthentication(next)
	}
	if active, ok := r.registry.UserDir().(*staticusers.StaticUsersProvider); ok {
		next, _ := newRegistry.UserDir().(*staticusers.StaticUsersProvider)
		changed = changed || !active.SameAuthentication(next)
	}
	changed = changed || len(newDeclared) < len(r.declaredServiceAccounts)
	invalidate := r.invalidateConnections
	r.registry.Swap(newRegistry.AuthN(), newRegistry.AuthZ(), newRegistry.UserDir())
	r.shutdowns = newShutdowns
	r.activeAuthN = append([]string(nil), r.cfg.Api.Auth.AuthN.Chain...)
	r.activeStatic = r.cfg.Api.Auth.StaticUsers
	r.activeUserDir = r.cfg.Api.Auth.UserDir.Provider
	r.activeKratos = cloneKratosConfig(r.cfg.Api.Auth.Kratos)
	r.activeOIDC = r.cfg.Api.Auth.OIDC
	r.activeServiceAccount = r.cfg.Api.Auth.ServiceAccount
	r.declaredServiceAccounts = newDeclared
	r.localServiceAccounts = newConfigured
	r.mu.Unlock()
	if changed && invalidate != nil {
		// Swap precedes the generation fence, so old handshakes either get
		// cancelled here or fail their generation-checked registration.
		invalidate()
	}
	for _, provider := range oldShutdowns {
		provider.Shutdown()
	}
	return nil
}

func (r *providerRegistryRuntime) Shutdown() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	shutdowns := r.shutdowns
	r.shutdowns = nil
	r.mu.Unlock()
	for _, provider := range shutdowns {
		provider.Shutdown()
	}
}

var errAuthzReload = errors.New("authorization provider reload failed")
var errAuthzUnchangedAuthN = errors.New("authorization reload failed with unchanged authentication")
var errUnchangedAuthN = errors.New("provider reload failed with unchanged authentication")

func cloneKratosConfig(cfg config.KratosUserDirConfig) config.KratosUserDirConfig {
	cfg.Mappings = slices.Clone(cfg.Mappings)
	cfg.CustomerGroups = slices.Clone(cfg.CustomerGroups)
	return cfg
}

func (r *providerRegistryRuntime) authzFailure(cause error) error {
	err := fmt.Errorf("%w: %w", errAuthzReload, cause)
	return r.unchangedAuthenticationFailure(err, errAuthzUnchangedAuthN)
}

func (r *providerRegistryRuntime) unchangedAuthenticationFailure(err, unchanged error) error {
	if !r.sameAuthenticationConfig(r.cfg.Api.Auth) {
		return err
	}
	chain := r.activeAuthN
	chain = config.EffectiveAuthNChain(chain)
	simpleCount := 0
	for _, name := range chain {
		if name == "simple" {
			simpleCount++
		}
	}
	if simpleCount != 1 {
		return err
	}
	active, ok := r.registry.AuthN().Provider("simple").(*staticusers.StaticUsersProvider)
	if !ok {
		return err
	}
	candidate, candidateErr := staticusers.NewWithRevocationStore(r.cfg.Api.Auth, r.log, r.revocations)
	if candidateErr != nil || !active.SameAuthentication(candidate) {
		return err
	}
	return fmt.Errorf("%w: %w", unchanged, err)
}

func (r *providerRegistryRuntime) sameAuthenticationConfig(cfg config.AuthConfig) bool {
	return slices.Equal(r.activeAuthN, cfg.AuthN.Chain) &&
		r.activeStatic == cfg.StaticUsers &&
		r.activeUserDir == cfg.UserDir.Provider &&
		reflect.DeepEqual(r.activeKratos, cfg.Kratos) &&
		r.activeOIDC == cfg.OIDC &&
		r.activeServiceAccount == cfg.ServiceAccount
}

func constructProviderRegistryWithOPA(cfg *config.Config, store serviceAccountStore, log *zap.Logger, revocations staticusers.RevocationStore,
	prepared *opa.Provider, journals ...datastore.ResourceWatchJournal) (*auth.ProviderRegistry, []providerShutdowner, error) {
	if err := cfg.Api.Auth.OPA.ValidateProvider(cfg.Api.Auth.AuthZ.Provider); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", errAuthzReload, err)
	}
	// Build AuthN providers in chain order.
	chain := config.EffectiveAuthNChain(cfg.Api.Auth.AuthN.Chain)

	var authnProviders []auth.AuthNProvider
	var shutdowns []providerShutdowner
	cleanup := func() {
		for _, provider := range shutdowns {
			provider.Shutdown()
		}
	}
	var staticUsersProvider *staticusers.StaticUsersProvider
	localLookup := &configuredServiceAccountLookup{serviceAccountStore: store}
	for _, name := range chain {
		switch name {
		case "simple":
			p, err := staticusers.NewWithRevocationStore(cfg.Api.Auth, log, revocations)
			if err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("init simple provider: %w", err)
			}
			staticUsersProvider = p
			authnProviders = append(authnProviders, p)
			shutdowns = append(shutdowns, p)
		case "anonymous":
			authnProviders = append(authnProviders, anonymous.New())
		case "serviceaccount":
			assertion, err := serviceaccountassertion.New(cfg.Api.Auth.ServiceAccount, localLookup, log)
			if err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("init serviceaccount assertion provider: %w", err)
			}
			jwt, err := serviceaccountjwt.New(cfg.Api.Auth.ServiceAccount, localLookup, log)
			if err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("init serviceaccount JWT provider: %w", err)
			}
			authnProviders = append(authnProviders, assertion, jwt)
			shutdowns = append(shutdowns, jwt)
		case "oidc":
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			p, err := oidcjwt.New(ctx, cfg.Api.Auth.OIDC, log)
			cancel()
			if err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("init oidc provider: %w", err)
			}
			authnProviders = append(authnProviders, p)
			shutdowns = append(shutdowns, p)
		default:
			cleanup()
			return nil, nil, fmt.Errorf("unknown authn provider %q", name)
		}
	}

	// Build AuthZ provider.
	var authzProvider auth.AuthZProvider
	var rbacProvider *rbaclocal.RBACLocalProvider
	switch cfg.Api.Auth.AuthZ.Provider {
	case "simple":
		p, err := rbaclocal.New(cfg.Api.Auth.RBACLocal, log)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("%w: init simple authz provider: %w", errAuthzReload, err)
		}
		authzProvider = p
		rbacProvider = p
	case "opa":
		if prepared == nil {
			cleanup()
			return nil, nil, fmt.Errorf("%w: opa authz provider is unavailable: initialized runtime is required", errAuthzReload)
		}
		authzProvider = prepared
	default:
		cleanup()
		return nil, nil, fmt.Errorf("%w: unknown authz provider %q", errAuthzReload, cfg.Api.Auth.AuthZ.Provider)
	}
	// DecisionLogger is the required middleware that keeps every AuthZ decision
	// consistent with the pluggable auth architecture audit contract.
	authzProvider = auth.NewDecisionLogger(authzProvider, log)

	// Build UserDir provider.
	var userdirProvider auth.UserDirProvider
	userdirName := cfg.Api.Auth.UserDir.Provider
	if userdirName == "" {
		userdirName = "simple"
	}
	switch userdirName {
	case "simple":
		if staticUsersProvider == nil {
			p, err := staticusers.NewDirectory(cfg.Api.Auth.StaticUsers, log)
			if err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("init simple user directory: %w", err)
			}
			staticUsersProvider = p
			shutdowns = append(shutdowns, p)
		}
		userdirProvider = staticUsersProvider
	case "kratos":
		p, err := kratos.New(cfg.Api.Auth.Kratos, log)
		if err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("init kratos userdir provider: %w", err)
		}
		shutdowns = append(shutdowns, p)
		if len(journals) > 0 && journals[0] != nil {
			source, ok := store.(kratos.ServiceAccountSource)
			if !ok {
				cleanup()
				return nil, nil, fmt.Errorf("workload mirror source does not support UID lookup")
			}
			if err := p.StartServiceAccountConsumer(journals[0], source); err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("start workload directory consumer: %w", err)
			}
		}
		userdirProvider = p
	default:
		cleanup()
		return nil, nil, fmt.Errorf("unknown userdir provider %q", cfg.Api.Auth.UserDir.Provider)
	}

	if staticUsersProvider != nil {
		localLookup.setAccounts(staticUsersProvider.LocalServiceAccounts())
	}
	if staticUsersProvider != nil && rbacProvider != nil {
		profiles := make([]*auth.UserProfile, 0)
		for _, username := range staticUsersProvider.Usernames() {
			profile, err := staticUsersProvider.GetBySubject(context.Background(), username)
			if err != nil {
				cleanup()
				return nil, nil, fmt.Errorf("validate local user: %w", err)
			}
			profiles = append(profiles, profile)
		}
		if err := rbacProvider.SetActiveUsers(profiles); err != nil {
			cleanup()
			return nil, nil, fmt.Errorf("%w: startup failed: %w (policy %s)", errAuthzReload, err, cfg.Api.Auth.RBACLocal.PolicyFile)
		}
	}
	if err := validateServiceAccountKeySeparation(authnProviders, staticUsersProvider); err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("startup failed: %w", err)
	}
	return auth.NewProviderRegistry(auth.NewChainedAuthN(authnProviders...), authzProvider, userdirProvider), shutdowns, nil
}

// Start starts all servers in background goroutines.
func (s *Server) Start() {
	runCtx, runCancel := context.WithCancel(context.Background())
	s.runtimeCancel = runCancel
	if s.discovery != nil && s.cfg.Api.HasRole(config.RoleAdmin) {
		s.discovery.Start(runCtx)
	}
	if s.repairEngine != nil {
		s.repairDone = make(chan struct{})
		go func() {
			defer close(s.repairDone)
			if err := s.repairEngine.Run(runCtx, func(err error) {
				s.log.Warn("automatic repair turn failed", zap.Error(err))
			}); err != nil && !errors.Is(err, context.Canceled) {
				s.log.Error("automatic repair scheduler stopped", zap.Error(err))
			}
		}()
		for _, runner := range s.repairFeedRunners {
			runner := runner
			done := make(chan struct{})
			s.repairFeedDone = append(s.repairFeedDone, done)
			go func() {
				defer close(done)
				runRepairFeed(runCtx, runner, s.repairEngine, s.log)
			}()
		}
	}
	if capable, ok := s.store.(datastore.ServiceAccountProjectionMaintenanceCapable); ok {
		if maintenance := capable.ServiceAccountProjectionMaintenanceStore(); maintenance != nil {
			s.serviceAccountProjectionMaintenanceDone = make(chan struct{})
			go func() {
				defer close(s.serviceAccountProjectionMaintenanceDone)
				runServiceAccountProjectionMaintenance(runCtx, maintenance, s.log)
			}()
		}
	}
	if capable, ok := s.store.(datastore.CategoryAncestorProjectionMaintenanceCapable); ok {
		if maintenance := capable.CategoryAncestorProjectionMaintenanceStore(); maintenance != nil {
			s.categoryAncestorProjectionMaintenanceDone = make(chan struct{})
			go func() {
				defer close(s.categoryAncestorProjectionMaintenanceDone)
				runCategoryAncestorProjectionMaintenance(runCtx, maintenance, s.log)
			}()
		}
	}
	if capable, ok := s.store.(datastore.CategoryProductProjectionMaintenanceCapable); ok {
		if maintenance := capable.CategoryProductProjectionMaintenanceStore(); maintenance != nil {
			s.categoryProductProjectionMaintenanceDone = make(chan struct{})
			go func() {
				defer close(s.categoryProductProjectionMaintenanceDone)
				runCategoryProductProjectionMaintenance(runCtx, maintenance, s.log)
			}()
		}
	}
	if capable, ok := s.store.(datastore.CategoryTaxonomyLocatorMaintenanceCapable); ok {
		if maintenance := capable.CategoryTaxonomyLocatorMaintenanceStore(); maintenance != nil {
			s.categoryTaxonomyLocatorMaintenanceDone = make(chan struct{})
			go func() {
				defer close(s.categoryTaxonomyLocatorMaintenanceDone)
				runCategoryTaxonomyLocatorMaintenance(runCtx, maintenance, s.log)
			}()
		}
	}
	if maintenance, ok := s.store.(datastore.AdmissionReportMaintenanceCapable); ok {
		s.reportMaintenanceDone = make(chan struct{})
		go func() {
			defer close(s.reportMaintenanceDone)
			runAdmissionReportMaintenance(runCtx, maintenance, s.log)
		}()
	}
	if capable, ok := s.store.(datastore.TranslationTargetMaintenanceCapable); ok {
		if maintenance := capable.TranslationTargetMaintenanceStore(); maintenance != nil {
			s.targetMaintenanceDone = make(chan struct{})
			go func() {
				defer close(s.targetMaintenanceDone)
				runTranslationTargetMaintenance(runCtx, maintenance, s.log)
			}()
		}
	}
	if s.bootstrap != nil {
		s.bootstrap.start()
	}
	// The CDC materializer is always on — there is no watch mechanism besides
	// the durable journal.
	if s.namespaceWatch != nil {
		ctx, cancel := context.WithCancel(context.Background())
		s.namespaceWatch.cancel = cancel
		s.namespaceWatch.done = make(chan struct{})
		go func() {
			defer close(s.namespaceWatch.done)
			s.namespaceWatch.run(ctx)
		}()
	}
	// SIGHUP reloads authentication and the independently validated publication.
	if s.authReloader != nil || s.discovery != nil {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGHUP)
		var authRequests chan uint64
		if s.authReloader != nil {
			authRequests = make(chan uint64, 1)
			go s.runAuthReloads(runCtx, authRequests)
		}
		go func() {
			defer signal.Stop(sigCh)
			for {
				select {
				case <-runCtx.Done():
					return
				case <-sigCh:
					s.reloadOnSignal(authRequests)
				}
			}
		}()
	}

	for _, endpoint := range s.httpServers {
		go func() {
			s.log.Info("HTTP listener starting", zap.String("listener", endpoint.name), zap.String("address", endpoint.listener.Addr().String()))
			if err := endpoint.server.Serve(endpoint.listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				s.log.Error("HTTP server stopped", zap.String("listener", endpoint.name), zap.Error(err))
			}
		}()
	}
	if s.grpcServer != nil {
		go func() {
			s.log.Info("CatalogService gRPC server starting", zap.Int("port", s.cfg.Api.GrpcPort))
			if err := s.grpcServer.Serve(s.grpcListener); err != nil {
				s.log.Error("CatalogService gRPC server error", zap.Error(err))
			}
		}()
	}
	s.log.Info("Selected runtime listeners started; dependencies may still be recovering")
}

func channelsAsReadOnly(channels []chan struct{}) []<-chan struct{} {
	result := make([]<-chan struct{}, len(channels))
	for i, channel := range channels {
		result[i] = channel
	}
	return result
}

func runRepairFeed(ctx context.Context, runner repair.FeedRunner, engine *repair.Engine, log *zap.Logger) {
	delay := time.Second
	for {
		err := runner.RunRepairCDC(ctx, engine.Invalidate)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			log.Warn("private repair change feed exited; restarting", zap.String("feed", runner.Name()))
		} else {
			_ = engine.FeedFailed(runner.Name(), err)
			feedError := err.Error()
			if len(feedError) > 1024 {
				feedError = feedError[:1024]
			}
			reason := "private repair feed stopped: " + feedError
			for {
				if invalidateErr := engine.Invalidate(ctx, runner.Name(), reason); invalidateErr == nil {
					engine.FeedFailurePersisted(runner.Name())
					break
				} else if ctx.Err() != nil {
					return
				} else {
					log.Warn("private repair change feed invalidation failed; readiness remains blocked",
						zap.String("feed", runner.Name()), zap.Error(invalidateErr))
				}
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				delay = min(30*time.Second, delay*2)
			}
			log.Warn("private repair change feed stopped; restarting after invalidation",
				zap.String("feed", runner.Name()), zap.Error(err))
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(30*time.Second, delay*2)
	}
}

// Shutdown gracefully stops all network servers.
func (s *Server) Shutdown(ctx context.Context) {
	if s.connections != nil {
		s.connections.Close()
	}
	var workers sync.WaitGroup
	for _, endpoint := range s.httpServers {
		workers.Go(func() {
			if err := endpoint.server.Shutdown(ctx); err != nil {
				_ = endpoint.server.Close()
				s.log.Error("HTTP shutdown", zap.String("listener", endpoint.name), zap.Error(err))
			}
		})
	}
	if s.grpcServer != nil {
		done := make(chan struct{})
		go func() { s.grpcServer.GracefulStop(); close(done) }()
		select {
		case <-done:
		case <-ctx.Done():
			s.grpcServer.Stop()
			<-done
		}
	}
	workers.Wait()
}

// Close releases non-server resources.
func (s *Server) Close() {
	if s.runtimeCancel != nil {
		s.runtimeCancel()
	}
	if s.discovery != nil {
		s.discovery.Close()
	}
	categoryMaintenanceTimedOut := false
	var categoryMaintenanceWait []<-chan struct{}
	if s.serviceAccountProjectionMaintenanceDone != nil {
		timer := time.NewTimer(namespaceWatchStopTimeout)
		select {
		case <-s.serviceAccountProjectionMaintenanceDone:
		case <-timer.C:
			s.log.Warn("ServiceAccount projection maintenance shutdown timed out")
		}
		timer.Stop()
	}
	for _, done := range append([]<-chan struct{}{s.repairDone}, channelsAsReadOnly(s.repairFeedDone)...) {
		if done == nil {
			continue
		}
		timer := time.NewTimer(namespaceWatchStopTimeout)
		select {
		case <-done:
		case <-timer.C:
			s.log.Warn("automatic repair shutdown timed out")
			categoryMaintenanceTimedOut = true
			categoryMaintenanceWait = append(categoryMaintenanceWait, done)
		}
		timer.Stop()
	}
	if s.categoryAncestorProjectionMaintenanceDone != nil {
		timer := time.NewTimer(namespaceWatchStopTimeout)
		select {
		case <-s.categoryAncestorProjectionMaintenanceDone:
		case <-timer.C:
			s.log.Warn("Category ancestor projection maintenance shutdown timed out")
			categoryMaintenanceTimedOut = true
			categoryMaintenanceWait = append(categoryMaintenanceWait, s.categoryAncestorProjectionMaintenanceDone)
		}
		timer.Stop()
	}
	if s.categoryProductProjectionMaintenanceDone != nil {
		timer := time.NewTimer(namespaceWatchStopTimeout)
		select {
		case <-s.categoryProductProjectionMaintenanceDone:
		case <-timer.C:
			s.log.Warn("Category product projection maintenance shutdown timed out")
			categoryMaintenanceTimedOut = true
			categoryMaintenanceWait = append(categoryMaintenanceWait, s.categoryProductProjectionMaintenanceDone)
		}
		timer.Stop()
	}
	if s.categoryTaxonomyLocatorMaintenanceDone != nil {
		timer := time.NewTimer(namespaceWatchStopTimeout)
		select {
		case <-s.categoryTaxonomyLocatorMaintenanceDone:
		case <-timer.C:
			s.log.Warn("CategoryTaxonomy locator maintenance shutdown timed out")
			categoryMaintenanceTimedOut = true
			categoryMaintenanceWait = append(categoryMaintenanceWait, s.categoryTaxonomyLocatorMaintenanceDone)
		}
		timer.Stop()
	}
	if s.reportMaintenanceDone != nil {
		timer := time.NewTimer(namespaceWatchStopTimeout)
		select {
		case <-s.reportMaintenanceDone:
		case <-timer.C:
			s.log.Warn("AdmissionReport maintenance shutdown timed out")
		}
		timer.Stop()
	}
	if s.targetMaintenanceDone != nil {
		timer := time.NewTimer(namespaceWatchStopTimeout)
		select {
		case <-s.targetMaintenanceDone:
		case <-timer.C:
			s.log.Warn("Translation target maintenance shutdown timed out")
		}
		timer.Stop()
	}
	if s.bootstrap != nil {
		s.bootstrap.close()
	}
	for _, close := range s.endpointCleanup {
		close()
	}
	if s.grpcServer != nil {
		s.grpcServer.Stop()
	}
	if s.connections != nil {
		s.connections.Close()
	}
	for _, endpoint := range s.httpServers {
		_ = endpoint.server.Close()
		_ = endpoint.listener.Close()
	}
	if s.namespaceWatch != nil && s.namespaceWatch.cancel != nil {
		s.namespaceWatch.cancel()
		if s.namespaceWatch.done != nil {
			timer := time.NewTimer(namespaceWatchStopTimeout)
			defer timer.Stop()
			select {
			case <-s.namespaceWatch.done:
			case <-timer.C:
				s.log.Warn("Resource watch materializer shutdown timed out")
			}
		}
	}
	if s.namespaceWatch != nil && s.namespaceWatch.metrics != nil {
		_ = s.namespaceWatch.metrics.Close()
	}
	if s.repairMetrics != nil {
		if err := s.repairMetrics.Close(); err != nil {
			s.log.Warn("automatic repair metrics shutdown failed", zap.Error(err))
		}
	}
	for _, p := range s.providerShutdown {
		p.Shutdown()
	}
	if s.grpcListener != nil {
		_ = s.grpcListener.Close()
	}
	if s.gitClient != nil {
		_ = s.gitClient.Close()
	}
	if s.store != nil {
		if categoryMaintenanceTimedOut {
			store, done := s.store, categoryMaintenanceWait
			go func() {
				for _, maintenanceDone := range done {
					<-maintenanceDone
				}
				_ = store.Close()
			}()
		} else {
			_ = s.store.Close()
		}
	}
	if s.rbacEvidence != nil {
		if err := s.rbacEvidence.close(); err != nil {
			s.log.Warn("private RBAC evidence failed to seal", zap.Error(err))
		}
	}
}

func (r *namespaceWatchRuntime) run(ctx context.Context) {
	retry := time.NewTicker(time.Second)
	defer retry.Stop()
	for {
		lease, acquired, err := r.leaseManager.Acquire(ctx)
		if err != nil {
			r.log.Error("Resource watch materializer lease acquisition failed", zap.Error(err))
		} else if acquired {
			err = r.runAsLeader(ctx, lease)
			if errors.Is(err, datastore.ErrNamespaceWatchDiscontinuity) {
				r.log.Error("Resource watch materializer stopped after an ordering discontinuity; operator repair is required", zap.Error(err))
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
		}
	}
}

func (r *namespaceWatchRuntime) runAsLeader(parent context.Context, lease datastore.NamespaceWatchLease) error {
	ctx, cancel := context.WithCancel(parent)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	r.metrics.SetLeader(true)
	defer r.metrics.SetLeader(false)

	var catalogKinds []string
	if r.catalogRunner != nil {
		catalogKinds = r.catalogRunner.CatalogCDCKinds()
	}
	sources := len(catalogKinds) + 2
	errCh := make(chan error, sources+1)
	workers.Go(func() {
		errCh <- r.leaseManager.Maintain(ctx, lease)
	})
	if r.runner != nil || r.repositoryRunner != nil || len(catalogKinds) > 0 {
		ready := make(chan struct{}, sources)
		readyCount := 0
		changeAgeLimit := config.JournalCDCRetention
		confidenceWindow := r.cfg.CDC.ConfidenceWindow
		markReady := func() { ready <- struct{}{} }
		if r.runner != nil {
			readyCount++
			workers.Go(func() {
				errCh <- r.runner.RunNamespaceCDC(ctx, r.materializer, lease, changeAgeLimit, confidenceWindow, markReady)
			})
		}
		if r.repositoryRunner != nil {
			readyCount++
			workers.Go(func() {
				errCh <- r.repositoryRunner.RunRepositoryCDC(ctx, r.materializer, lease, changeAgeLimit, confidenceWindow, markReady)
			})
		}
		for _, kind := range catalogKinds {
			readyCount++
			workers.Go(func() {
				errCh <- r.catalogRunner.RunCatalogCDC(ctx, kind, r.materializer, lease, changeAgeLimit, confidenceWindow, markReady)
			})
		}
		for range readyCount {
			select {
			case <-parent.Done():
				return parent.Err()
			case err := <-errCh:
				if err != nil && !errors.Is(err, context.Canceled) {
					r.log.Warn("Resource watch materializer failed before CDC readiness", zap.Error(err))
				}
				return err
			case <-ready:
			}
		}
	}
	if _, err := r.materializer.AppendBookmark(ctx, lease); err != nil {
		// Shutdown releases the lease (LeaseManager.Maintain), so a bookmark
		// racing cancellation fails as a stale lease; report the cancellation.
		if parent.Err() != nil {
			return parent.Err()
		}
		r.log.Error("Resource watch materializer initial bookmark failed", zap.Error(err))
		return err
	}
	bookmark := time.NewTicker(r.cfg.BookmarkInterval)
	defer bookmark.Stop()
	for {
		select {
		case <-parent.Done():
			return parent.Err()
		case err := <-errCh:
			if err != nil && !errors.Is(err, context.Canceled) {
				r.log.Warn("Resource watch materializer leadership ended", zap.Error(err))
			}
			return err
		case <-bookmark.C:
			if _, err := r.materializer.AppendBookmark(ctx, lease); err != nil {
				if parent.Err() != nil {
					return parent.Err()
				}
				r.log.Error("Resource watch materializer bookmark failed", zap.Error(err))
				return err
			}
		}
	}
}
