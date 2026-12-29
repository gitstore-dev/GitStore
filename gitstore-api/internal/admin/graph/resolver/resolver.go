// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

// Base GraphQL resolver

package resolver

import (
	"context"
	"errors"
	"sync"

	"github.com/gitstore-dev/gitstore/api/internal/admission"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/cataloggrpc"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
	"github.com/gitstore-dev/gitstore/api/internal/health"
	"github.com/gitstore-dev/gitstore/api/internal/rbac"
	apiruntime "github.com/gitstore-dev/gitstore/api/internal/runtime"
	"github.com/gitstore-dev/gitstore/api/internal/validate"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gitstore-dev/gitstore/api/internal/wsregistry"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"go.uber.org/zap"
)

var errMissingLogger = errors.New("resolver: logger is required")

func rbacUnavailableError() error {
	return &gqlerror.Error{
		Message:    "dynamic authorization is unavailable",
		Extensions: map[string]any{"code": "AUTHORIZATION_UNAVAILABLE", "retryable": true},
	}
}

// Resolver is the root GraphQL resolver
type Resolver struct {
	logger                       *zap.Logger
	store                        datastore.Datastore
	service                      *Service
	registry                     *auth.ProviderRegistry
	storageDataDir               string // data_dir used to build storagePath in responses; defaults to "/data"
	clock                        apiruntime.Clock
	resourceJournal              datastore.ResourceWatchJournal
	namespaceSubscriber          *watchjournal.Subscriber
	namespaceWatch               config.WatchJournalConfig
	namespaceMetrics             *watchjournal.Metrics
	serviceAccountAudience       string
	serviceAccountDeletionGuard  func(*datastore.ServiceAccount, func() error) error
	softwareVersion              string
	adminSchemaDigest            string
	diagnosticsHealth            func(context.Context) map[string]health.Check
	metadataRefresh              func() (discovery.MetadataRefreshSummary, bool)
	publicationRevision          func() (string, bool)
	diagnosticsMu                sync.Mutex
	diagnosticsReady             diagnosticObservation
	diagnosticsComponents        map[string]diagnosticObservation
	configurationObservation     func() ConfigurationObservation
	configurationCondition       diagnosticObservation
	connectionRegistry           *wsregistry.Registry
	rbacBuiltinsResources        []*rbac.Resource
	rbacBuiltinDigest            string
	rbacValidator                *admission.RBACValidator
	watchRechecks                chan struct{}
	rbacSourceReads              chan struct{}
	translationActivation        cataloggrpc.TranslationActivation
	translationControllerSubject string
	translationMetrics           *translationReadMetrics
	pricingValidator             validate.PricingStaticValidator
}

// ResolverDeps contains dependencies for the root GraphQL resolver.
type ResolverDeps struct {
	ProvisionNamespaceRepository func(context.Context, string) error
	Store                        datastore.Datastore
	GitWriter                    GitWriter
	Registry                     *auth.ProviderRegistry
	Logger                       *zap.Logger
	Clock                        apiruntime.Clock
	IDGenerator                  apiruntime.IDGenerator
	CommittedManifestAdmitter    admission.CommittedManifestAdmitter
	ResourceJournal              datastore.ResourceWatchJournal
	NamespaceWatch               config.WatchJournalConfig
	NamespaceMetrics             *watchjournal.Metrics
	// PushLimits is the shared static platform push-size ceiling; see
	// config.PushLimitsConfig.
	PushLimits config.PushLimitsConfig
	// ServiceAccountAudience is the configured audience value for service
	// account token issuance (spec 061).
	ServiceAccountAudience       string
	ServiceAccountDeletionGuard  func(*datastore.ServiceAccount, func() error) error
	SoftwareVersion              string
	AdminSchemaDigest            string
	DiagnosticsHealth            func(context.Context) map[string]health.Check
	MetadataRefresh              func() (discovery.MetadataRefreshSummary, bool)
	PublicationRevision          func() (string, bool)
	ConfigurationObservation     func() ConfigurationObservation
	ConnectionRegistry           *wsregistry.Registry
	RBACValidator                *admission.RBACValidator
	TranslationActivation        cataloggrpc.TranslationActivation
	TranslationControllerSubject string
	PricingValidator             validate.PricingStaticValidator
}

// NewResolver creates a new GraphQL resolver.
func NewResolver(deps ResolverDeps) (*Resolver, error) {
	if deps.Logger == nil {
		return nil, errMissingLogger
	}
	if err := deps.TranslationActivation.Validate(); err != nil {
		return nil, err
	}
	if deps.RBACValidator != nil && deps.RBACValidator.Capture.Registry != deps.Registry {
		return nil, errors.New("resolver: RBAC validator must use the selected provider registry")
	}
	builtins, err := rbac.ReleaseBuiltins()
	if err != nil {
		return nil, err
	}
	builtinResources, err := builtins.Resources()
	if err != nil {
		return nil, err
	}
	var namespaceSubscriber *watchjournal.Subscriber
	if deps.ResourceJournal != nil {
		namespaceSubscriber = watchjournal.NewSubscriber(deps.ResourceJournal, watchjournal.SubscriberConfig{
			ReadBatchSize:       deps.NamespaceWatch.Read.BatchSize,
			MaxReplayEvents:     deps.NamespaceWatch.Read.MaxReplayEvents,
			BufferSize:          deps.NamespaceWatch.Subscriber.Buffer,
			BackpressureTimeout: deps.NamespaceWatch.Subscriber.Backpressure,
			PollMin:             deps.NamespaceWatch.Poll.Min,
			PollMax:             deps.NamespaceWatch.Poll.Max,
			MaxMaterializerLag:  deps.NamespaceWatch.Materializer.MaxLag,
			Metrics:             deps.NamespaceMetrics,
		})
	}
	SetConverterLogger(deps.Logger)
	svc, err := NewService(ServiceDeps{
		EnableRBACNamespaceCleanup:   deps.RBACValidator != nil,
		ProvisionNamespaceRepository: deps.ProvisionNamespaceRepository,
		Store:                        deps.Store,
		GitWriter:                    deps.GitWriter,
		Logger:                       deps.Logger,
		Clock:                        deps.Clock,
		IDGenerator:                  deps.IDGenerator,
		CommittedManifestAdmitter:    deps.CommittedManifestAdmitter,
		PushLimits:                   deps.PushLimits,
	})
	if err != nil {
		return nil, err
	}
	clock := deps.Clock
	if clock == nil {
		clock = apiruntime.SystemClock{}
	}
	pricingValidator := deps.PricingValidator
	if pricingValidator == nil {
		pricingValidator, err = validate.NewPricingValidator()
		if err != nil {
			return nil, err
		}
	}
	return &Resolver{
		logger:                       deps.Logger,
		store:                        deps.Store,
		service:                      svc,
		registry:                     deps.Registry,
		storageDataDir:               "/data",
		clock:                        clock,
		resourceJournal:              deps.ResourceJournal,
		namespaceSubscriber:          namespaceSubscriber,
		namespaceWatch:               deps.NamespaceWatch,
		namespaceMetrics:             deps.NamespaceMetrics,
		serviceAccountAudience:       deps.ServiceAccountAudience,
		serviceAccountDeletionGuard:  deps.ServiceAccountDeletionGuard,
		softwareVersion:              deps.SoftwareVersion,
		adminSchemaDigest:            deps.AdminSchemaDigest,
		diagnosticsHealth:            deps.DiagnosticsHealth,
		metadataRefresh:              deps.MetadataRefresh,
		publicationRevision:          deps.PublicationRevision,
		configurationObservation:     deps.ConfigurationObservation,
		connectionRegistry:           deps.ConnectionRegistry,
		rbacBuiltinsResources:        builtinResources,
		rbacBuiltinDigest:            builtins.Digest(),
		rbacValidator:                deps.RBACValidator,
		watchRechecks:                make(chan struct{}, 32),
		rbacSourceReads:              make(chan struct{}, 4),
		translationActivation:        deps.TranslationActivation,
		translationControllerSubject: deps.TranslationControllerSubject,
		translationMetrics:           defaultTranslationReadMetrics,
		pricingValidator:             pricingValidator,
	}, nil
}

// WithStorageDataDir sets the data directory for deriving storage paths.
func (r *Resolver) WithStorageDataDir(dir string) *Resolver {
	r.storageDataDir = dir
	return r
}
