// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package app

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/gitstore-dev/gitstore/api/internal/discovery"
)

const discoveryPath = "/.well-known/gitstore"

var errDiscoveryNotMounted = errors.New("discovery is not mounted")
var errDiscoveryAuthReload = errors.New("authentication reload failed")
var errSelfReviewProviderUnsupported = errors.New("api.discovery.required_features includes admin.self-access-review@1, but the selected authorization provider does not support self-review; configure a supporting provider such as opa or remove the requirement")
var errSelfReviewCapabilitiesInvalid = errors.New("selected authorization provider self-review capability description is invalid")
var errSelfReviewCapabilitiesConflict = errors.New("selected authorization provider self-review capability has conflicting context requirements")

const selfAccessReviewFeature = discovery.SelfAccessReviewFeatureID

// registeredDiscoveryCapabilities is sourced from implementation owners, not
// operator publication settings.
func registeredDiscoveryCapabilities() discovery.Registry {
	return discovery.Registry{}
}

type discoveryRuntime struct {
	handler    *discovery.Handler
	metadata   *discovery.MetadataManager
	advertised config.AdvertisedEndpoints
	roles      []string
	authChain  []string
	registered discovery.Registry
	oidc       config.OIDCConfig
	providers  *auth.ProviderRegistry
	selfReview *discovery.SelfAccessReview

	mu                   sync.RWMutex
	reloadEpoch          uint64
	settings             config.DiscoveryConfig
	err                  error
	configReloadFailed   bool
	authReloadFailed     bool
	authReloadEpoch      uint64
	authReloadSuperseded bool
	authReloadFallback   bool
	authBaseline         config.DiscoveryConfig
	authBaselineLogin    *discovery.PasswordLogin
}

func newDiscoveryRuntime(settings config.DiscoveryConfig, advertised config.AdvertisedEndpoints, authChain []string, registered discovery.Registry, verifier ...config.OIDCConfig) (*discoveryRuntime, error) {
	return newDiscoveryRuntimeForRoles(settings, advertised, authChain, config.DefaultRoles(), registered, nil, verifier...)
}

func newDiscoveryRuntimeWithProviders(settings config.DiscoveryConfig, advertised config.AdvertisedEndpoints, authChain []string, registered discovery.Registry, providers *auth.ProviderRegistry, verifier ...config.OIDCConfig) (*discoveryRuntime, error) {
	return newDiscoveryRuntimeForRoles(settings, advertised, authChain, config.DefaultRoles(), registered, providers, verifier...)
}

func newDiscoveryRuntimeForRoles(settings config.DiscoveryConfig, advertised config.AdvertisedEndpoints, authChain, roles []string, registered discovery.Registry, providers *auth.ProviderRegistry, verifier ...config.OIDCConfig) (*discoveryRuntime, error) {
	if roles == nil {
		roles = config.DefaultRoles()
	}
	handler, _ := discovery.New(discovery.Config{})
	runtime := &discoveryRuntime{
		handler: handler, advertised: advertised, roles: slices.Clone(roles), authChain: append([]string(nil), authChain...),
		registered: registered, metadata: discovery.NewMetadataManager(nil), providers: providers,
	}
	if len(verifier) > 0 {
		runtime.oidc = verifier[0]
	}
	return runtime, runtime.Update(settings)
}

func (r *discoveryRuntime) Update(settings config.DiscoveryConfig) error {
	epoch := r.beginConfigReload()
	_, err := r.updateIfCurrent(epoch, settings)
	return err
}

func (r *discoveryRuntime) beginConfigReload() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reloadEpoch++
	return r.reloadEpoch
}

func (r *discoveryRuntime) updateIfCurrent(epoch uint64, settings config.DiscoveryConfig) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch != r.reloadEpoch {
		return false, nil
	}
	err := r.updateLocked(settings)
	if err == nil || errors.Is(err, errDiscoveryAuthReload) {
		r.configReloadFailed = false
	}
	return true, err
}

func (r *discoveryRuntime) updateWithAuthChainIfCurrent(epoch uint64, settings config.DiscoveryConfig, chain []string, verifier ...config.OIDCConfig) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch != r.reloadEpoch {
		return false, nil
	}
	r.authChain = slices.Clone(chain)
	if len(verifier) > 0 {
		r.oidc = verifier[0]
	}
	err := r.updateLocked(settings)
	if err == nil || errors.Is(err, errDiscoveryAuthReload) {
		r.configReloadFailed = false
	}
	return true, err
}

func (r *discoveryRuntime) updateLocked(settings config.DiscoveryConfig) error {
	return r.updateLockedMode(settings, false)
}

func (r *discoveryRuntime) updateLockedMode(settings config.DiscoveryConfig, metadataOnly bool) error {
	settings = cloneDiscoverySettings(settings)
	effective := settings.DerivedForRoles(r.advertised, r.authChain, r.oidc, r.roles)
	var selfReview *discovery.SelfAccessReview
	var err error
	if slices.Contains(settings.RequiredFeatures, selfAccessReviewFeature) {
		selfReview, err = selectedSelfAccessReview(r.selectedAuthZ())
	}
	var publication discovery.Config
	if err == nil {
		publication, err = settings.PublicationForRoles(r.advertised, r.authChain, r.registered, r.roles, r.oidc)
	}
	if err == nil {
		features := slices.Clone(publication.Features)
		if selfReview != nil && !slices.Contains(features, selfAccessReviewFeature) {
			features = append(features, selfAccessReviewFeature)
		}
		publication.Features = features
		publication.SelfAccessReview = selfReview
		err = validateDiscoveryFloor(settings.RequiredFeatures, features, selfReview)
	}
	if err == nil && r.authReloadFailed && r.hasProviderBoundPublication(settings) {
		err = errDiscoveryAuthReload
	}
	if err == nil && r.authReloadFallback && !withinAuthBaseline(effective, r.authBaseline) {
		err = errDiscoveryAuthReload
	}
	if err == nil && r.authReloadFallback {
		if login := publicationLogin(publication); login != nil &&
			(r.authBaselineLogin == nil || *login != *r.authBaselineLogin) {
			err = errDiscoveryAuthReload
		}
	}
	if err == nil {
		sources := make([]discovery.MetadataSource, 0, len(publication.Providers))
		for _, provider := range publication.Providers {
			if provider.MetadataSource != nil {
				sources = append(sources, *provider.MetadataSource)
			}
		}
		err = r.metadata.Configure(sources)
	}
	if err == nil {
		for i := range publication.Providers {
			provider := &publication.Providers[i]
			if provider.MetadataSource == nil {
				continue
			}
			observation := r.metadata.Observation(provider.ID)
			provider.Metadata = observation.Metadata
			provider.MetadataFreshUntil = observation.FreshUntil
		}
	}
	if err != nil {
		r.updateHandler(discovery.Config{Enabled: settings.Enabled}, metadataOnly)
		_ = r.metadata.Configure(nil)
	} else {
		err = r.updateHandler(publication, metadataOnly)
		if err != nil {
			_ = r.metadata.Configure(nil)
		}
	}
	r.settings, r.err = settings, err
	if err != nil {
		r.selfReview = nil
	} else {
		r.selfReview = selfReview
	}
	if err == nil && !r.authReloadFailed {
		r.authBaseline = cloneDiscoverySettings(effective)
		r.authBaselineLogin = publicationLogin(publication)
	}
	return err
}

func (r *discoveryRuntime) selectedAuthZ() auth.AuthZProvider {
	if r.providers == nil {
		return nil
	}
	return r.providers.AuthZ()
}

func (r *discoveryRuntime) hasProviderBoundPublication(settings config.DiscoveryConfig) bool {
	settings = settings.DerivedForRoles(r.advertised, r.authChain, r.oidc, r.roles)
	return settings.Enabled && (hasConfiguredAuthProvider(settings) || r.selfReview != nil ||
		slices.Contains(settings.RequiredFeatures, selfAccessReviewFeature))
}

func selectedSelfAccessReview(provider auth.AuthZProvider) (*discovery.SelfAccessReview, error) {
	capabilityProvider, ok := provider.(auth.SelfAccessReviewProvider)
	if !ok {
		return nil, errSelfReviewProviderUnsupported
	}
	capabilities := capabilityProvider.SelfAccessReviewCapabilities()
	if len(capabilities) == 0 {
		return nil, errSelfReviewProviderUnsupported
	}
	if len(capabilities) > 128 {
		return nil, errSelfReviewCapabilitiesInvalid
	}
	checks := make(map[string]discovery.SelfAccessReviewCheck)
	for _, capability := range capabilities {
		if _, ok := auth.LookupAction(capability.Action); !ok || len(capability.Selectors) == 0 || len(capability.Selectors) > 4 {
			return nil, errSelfReviewCapabilitiesInvalid
		}
		for _, selector := range capability.Selectors {
			var publicSelector string
			switch selector {
			case auth.SelfReviewSelectorID:
				publicSelector = "id"
			case auth.SelfReviewSelectorNamespacePath:
				publicSelector = "namespace_path"
			case auth.SelfReviewSelectorInNamespace:
				publicSelector = "in_namespace"
			case auth.SelfReviewSelectorOmitted:
				publicSelector = "omitted"
			default:
				return nil, errSelfReviewCapabilitiesInvalid
			}
			key := capability.Action + "\x00" + string(selector)
			check, exists := checks[key]
			if exists {
				if check.ContextRequired != capability.ContextRequired {
					return nil, errSelfReviewCapabilitiesConflict
				}
				continue
			}
			checks[key] = discovery.SelfAccessReviewCheck{
				Action: capability.Action, Selector: publicSelector, ContextRequired: capability.ContextRequired,
			}
		}
	}
	if len(checks) == 0 || len(checks) > 256 {
		return nil, errSelfReviewCapabilitiesInvalid
	}
	supported := make([]discovery.SelfAccessReviewCheck, 0, len(checks))
	for _, check := range checks {
		supported = append(supported, check)
	}
	sort.Slice(supported, func(i, j int) bool {
		if supported[i].Action == supported[j].Action {
			return supported[i].Selector < supported[j].Selector
		}
		return supported[i].Action < supported[j].Action
	})
	return &discovery.SelfAccessReview{
		Feature: selfAccessReviewFeature, SupportedChecks: supported,
	}, nil
}

func (r *discoveryRuntime) updateHandler(publication discovery.Config, preserveAdmission bool) error {
	if preserveAdmission {
		return r.handler.UpdateMetadata(publication)
	}
	return r.handler.Update(publication)
}

func (r *discoveryRuntime) Start(ctx context.Context) {
	r.metadata.Start(ctx, func() {
		r.refreshMetadata()
	})
}

func (r *discoveryRuntime) metadataRefreshSummary() (discovery.MetadataRefreshSummary, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.err != nil || r.configReloadFailed {
		return discovery.MetadataRefreshSummary{}, false
	}
	return r.metadata.RefreshSummary(), true
}

func (r *discoveryRuntime) refreshMetadata() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settings.Enabled && !r.configReloadFailed {
		_ = r.updateLockedMode(r.settings, true)
	}
}

func (r *discoveryRuntime) Close() {
	if r.metadata != nil {
		r.metadata.Close()
	}
}

// A failed registry replacement may preserve previously published static
// bindings, but cannot authorize new credential delivery or login surfaces.
func withinAuthBaseline(current, baseline config.DiscoveryConfig) bool {
	if !current.Enabled {
		return true
	}
	if !baseline.Enabled && len(current.Providers) != 0 {
		return false
	}
	for _, provider := range current.Providers {
		var previous *config.DiscoveryProvider
		for i := range baseline.Providers {
			if baseline.Providers[i].Kind == provider.Kind {
				previous = &baseline.Providers[i]
				break
			}
		}
		if previous == nil {
			return false
		}
	}
	for _, endpoint := range current.Endpoints {
		for _, credential := range endpoint.Authentication.Credentials {
			found := false
			for _, old := range baseline.Endpoints {
				if !sameAuthEndpoint(endpoint, old) {
					continue
				}
				for _, oldCredential := range old.Authentication.Credentials {
					// Provider IDs can be renamed, but both must resolve to
					// the same validated provider kind.
					if providerKind(current, credential.ProviderID) == providerKind(baseline, oldCredential.ProviderID) &&
						providerKind(current, credential.ProviderID) != "" &&
						credential.Scheme == oldCredential.Scheme && slices.Equal(credential.Deliveries, oldCredential.Deliveries) &&
						slices.Equal(credential.ClientProfileIDs, oldCredential.ClientProfileIDs) &&
						slices.Equal(credential.AcceptedAudiences, oldCredential.AcceptedAudiences) {
						found = true
					}
				}
			}
			if !found {
				return false
			}
		}
	}
	for _, provider := range current.Providers {
		if provider.Kind != "oidc" {
			continue
		}
		matched := false
		for _, old := range baseline.Providers {
			if old.ID == provider.ID && reflect.DeepEqual(old, provider) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func publicationLogin(publication discovery.Config) *discovery.PasswordLogin {
	for _, provider := range publication.Providers {
		if provider.Login != nil {
			login := *provider.Login
			return &login
		}
	}
	return nil
}

func sameAuthEndpoint(a, b config.DiscoveryEndpoint) bool {
	return a.ID == b.ID && a.Role == b.Role && a.Protocol == b.Protocol
}

func providerKind(settings config.DiscoveryConfig, id string) string {
	for _, provider := range settings.Providers {
		if provider.ID == id {
			return provider.Kind
		}
	}
	return ""
}

func cloneDiscoverySettings(settings config.DiscoveryConfig) config.DiscoveryConfig {
	settings.RequiredFeatures = slices.Clone(settings.RequiredFeatures)
	settings.AllowedOrigins = slices.Clone(settings.AllowedOrigins)
	settings.Providers = slices.Clone(settings.Providers)
	for i := range settings.Providers {
		provider := &settings.Providers[i]
		provider.Profiles = slices.Clone(provider.Profiles)
		for j := range provider.Profiles {
			profile := &provider.Profiles[j]
			profile.Scopes = slices.Clone(profile.Scopes)
			profile.Flows = slices.Clone(profile.Flows)
			profile.Callbacks = slices.Clone(profile.Callbacks)
			if profile.ResourceTarget != nil {
				target := *profile.ResourceTarget
				target.Grants = slices.Clone(target.Grants)
				profile.ResourceTarget = &target
			}
		}
	}
	settings.Endpoints = slices.Clone(settings.Endpoints)
	for i := range settings.Endpoints {
		endpoint := &settings.Endpoints[i]
		endpoint.Authentication.Credentials = slices.Clone(endpoint.Authentication.Credentials)
		for j := range endpoint.Authentication.Credentials {
			credential := &endpoint.Authentication.Credentials[j]
			credential.Deliveries = slices.Clone(credential.Deliveries)
			credential.ClientProfileIDs = slices.Clone(credential.ClientProfileIDs)
			credential.AcceptedAudiences = slices.Clone(credential.AcceptedAudiences)
		}
	}
	settings.Extensions = slices.Clone(settings.Extensions)
	return settings
}

func validateDiscoveryFloor(required, features []string, selfReview *discovery.SelfAccessReview) error {
	_, err := discovery.New(discovery.Config{
		Enabled: true, ProfileID: "floor", Features: features, RequiredFeatures: required, SelfAccessReview: selfReview,
	})
	return err
}

func (r *discoveryRuntime) invalidateConfig() {
	epoch := r.beginConfigReload()
	r.invalidateIfCurrent(epoch)
}

func (r *discoveryRuntime) invalidateIfCurrent(epoch uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch != r.reloadEpoch {
		return false
	}
	_ = r.handler.Update(discovery.Config{Enabled: true})
	r.err = errors.New("discovery configuration reload failed")
	r.configReloadFailed = true
	return true
}

func hasConfiguredAuthProvider(settings config.DiscoveryConfig) bool {
	if settings.Enabled {
		for _, provider := range settings.Providers {
			if provider.Kind == "simple" || provider.Kind == "oidc" {
				return true
			}
		}
	}
	return false
}

// A signal invalidates bindings before either configuration or auth is reloaded.
func (r *discoveryRuntime) beginAuthReload() uint64 {
	_, epoch := r.beginSignalReload(true)
	return epoch
}

func (r *discoveryRuntime) beginSignalReload(withAuth bool) (uint64, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reloadEpoch++
	reloadEpoch := r.reloadEpoch
	var authEpoch uint64
	if withAuth {
		r.authReloadEpoch++
		authEpoch = r.authReloadEpoch
		r.authReloadFailed = true
		if r.hasProviderBoundPublication(r.settings) && r.err == nil {
			_ = r.handler.Update(discovery.Config{Enabled: true})
			r.err = errDiscoveryAuthReload
		}
	}
	return reloadEpoch, authEpoch
}

func (r *discoveryRuntime) authReloadResult(epoch uint64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if epoch != r.authReloadEpoch {
		if err == nil {
			// A stale success swapped the registry after a newer signal.
			r.authReloadSuperseded = true
		}
		return
	}
	if err == nil {
		r.authReloadSuperseded = false
	}
	unchanged := (errors.Is(err, errUnchangedAuthN) || errors.Is(err, errAuthzUnchangedAuthN)) && !r.authReloadSuperseded
	r.authReloadFailed = err != nil && !unchanged
	r.authReloadFallback = unchanged
	if !r.configReloadFailed && (err == nil || unchanged) && (errors.Is(r.err, errDiscoveryAuthReload) || r.err == nil) {
		_ = r.updateLocked(r.settings)
	}
}

func (r *discoveryRuntime) Withdraw() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reloadEpoch++
	settings := cloneDiscoverySettings(r.settings)
	settings.Enabled = false
	err := r.updateLocked(settings)
	if r.configReloadFailed {
		r.err = errors.New("discovery configuration reload failed")
		return r.err
	}
	return err
}

func (r *discoveryRuntime) Ready() error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.err
}

func (r *discoveryRuntime) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	r.handler.ServeHTTP(w, request)
}

func (r *discoveryRuntime) AdmissionHandler(next http.Handler) http.Handler {
	return r.handler.AdmissionHandler(next)
}

// ReloadDiscovery atomically replaces the public document or withdraws it on
// invalid configuration. The caller supplies the newly loaded discovery block.
func (s *Server) ReloadDiscovery(settings config.DiscoveryConfig) error {
	if s.discovery == nil {
		return errDiscoveryNotMounted
	}
	return s.discovery.Update(settings)
}

// WithdrawDiscovery waits for active discovery responses before replacing the
// local snapshot, so no old 200 or 304 is written after it returns.
func (s *Server) WithdrawDiscovery() error {
	if s.discovery == nil {
		return errDiscoveryNotMounted
	}
	return s.discovery.Withdraw()
}

// discoveryConfigLoader captures the same ordered configuration files selected
// by the server CLI. Other startup settings remain unchanged until restart.
func discoveryConfigLoader(args []string, startup *config.Config) func() (*config.Config, error) {
	var paths []string
	for i := 0; i < len(args); i++ {
		arg := strings.TrimLeft(args[i], "-")
		if arg == "config-file" && i+1 < len(args) {
			i++
			paths = append(paths, args[i])
		} else if strings.HasPrefix(arg, "config-file=") {
			paths = append(paths, strings.TrimPrefix(arg, "config-file="))
		}
	}
	if len(paths) == 0 && startup != nil && startup.ConfigFileUsed != "" {
		paths = append(paths, startup.ConfigFileUsed)
	}
	for i, path := range paths {
		if absolute, err := filepath.Abs(path); err == nil {
			paths[i] = absolute
		}
	}
	return func() (*config.Config, error) {
		if len(paths) == 0 {
			return config.LoadDiscovery()
		}
		return config.LoadDiscoveryFromFiles(paths)
	}
}

func (s *Server) reloadDiscoveryConfig() error {
	epoch := s.discovery.beginConfigReload()
	_, err := s.reloadDiscoveryConfigAt(epoch)
	return err
}

func (s *Server) reloadDiscoveryConfigAt(epoch uint64) (bool, error) {
	cfg, err := s.discoveryLoader()
	if !s.discovery.isReloadCurrent(epoch) {
		return false, nil
	}
	reloader, canStageAuth := s.authReloader.(interface {
		ApplyReloadConfig(*config.Config)
	})
	if cfg != nil && canStageAuth && !errors.Is(err, config.ErrDiscoveryAuthenticationConfig) {
		reloader.ApplyReloadConfig(cfg)
	}
	if err == nil {
		// Authorization is an independent plane and does not affect the
		// credential bindings published by discovery. Authentication is
		// reloadable only when a real provider reloader is attached; otherwise
		// reject dependency changes instead of republishing stale credentials.
		currentAuth, nextAuth := s.cfg.Api.Auth, cfg.Api.Auth
		currentAuth.AuthZ, nextAuth.AuthZ = config.AuthZConfig{}, config.AuthZConfig{}
		currentAuth.RBACLocal, nextAuth.RBACLocal = config.RBACConfig{}, config.RBACConfig{}
		currentAuth.OPA, nextAuth.OPA = config.OPAConfig{}, config.OPAConfig{}
		if !reflect.DeepEqual(currentAuth, nextAuth) && !canStageAuth {
			err = errors.New("changes to discovery dependencies require a restart")
		}
	}
	if err == nil && (!reflect.DeepEqual(cfg.Api.Advertised, s.cfg.Api.Advertised) ||
		!reflect.DeepEqual(cfg.Api.Roles, s.cfg.Api.Roles)) {
		err = errors.New("changes to discovery dependencies require a restart")
	}
	if err != nil {
		if cfg != nil && errors.Is(err, config.ErrDiscoveryAuthenticationConfig) && !cfg.Api.Discovery.Enabled {
			// Withdrawal does not authorize new credential bindings.
			applied, _ := s.discovery.updateIfCurrent(epoch, cfg.Api.Discovery)
			if !applied {
				return false, nil
			}
			s.cfg.Api.Discovery = cloneDiscoverySettings(cfg.Api.Discovery)
			return true, errors.New("authentication reload rejected")
		}
		if !s.discovery.invalidateIfCurrent(epoch) {
			return false, nil
		}
		return true, errors.New("discovery reload rejected")
	}
	// A suspended static binding is still a valid configuration to stage.
	// Publication remains unavailable until the matching reload succeeds.
	applied, err := s.discovery.updateWithAuthChainIfCurrent(epoch, cfg.Api.Discovery, cfg.Api.Auth.AuthN.Chain, cfg.Api.Auth.OIDC)
	if !applied {
		return false, nil
	}
	if err != nil && !errors.Is(err, errDiscoveryAuthReload) {
		return true, err
	}
	s.cfg.Api.Roles = cfg.Api.Roles
	s.cfg.Api.Advertised = cfg.Api.Advertised
	s.cfg.Api.Discovery = cfg.Api.Discovery
	if !canStageAuth {
		s.cfg.Api.Authentication = cfg.Api.Authentication
		s.cfg.Api.UserDir = cfg.Api.UserDir
		s.cfg.Api.Auth.AuthN = cfg.Api.Auth.AuthN
		s.cfg.Api.Auth.StaticUsers = cfg.Api.Auth.StaticUsers
		s.cfg.Api.Auth.UserDir = cfg.Api.Auth.UserDir
		s.cfg.Api.Auth.Kratos = cfg.Api.Auth.Kratos
		s.cfg.Api.Auth.OIDC = cfg.Api.Auth.OIDC
		s.cfg.Api.Auth.ServiceAccount = cfg.Api.Auth.ServiceAccount
	}
	return true, err
}

func (s *Server) reloadOnSignal(authRequests chan uint64) {
	var epoch, reloadEpoch uint64
	if s.discovery != nil {
		reloadEpoch, epoch = s.discovery.beginSignalReload(authRequests != nil)
	}
	if s.discovery != nil {
		if reloader, ok := s.authReloader.(interface{ InvalidatePendingReload() }); ok {
			reloader.InvalidatePendingReload()
		}
	}
	if s.discovery != nil {
		applied, err := s.reloadDiscoveryConfigAt(reloadEpoch)
		if err != nil {
			s.log.Error("discovery configuration reload failed")
		} else if applied {
			s.log.Info("discovery configuration reloaded")
		} else {
			s.log.Debug("discovery configuration reload superseded")
		}
	}
	if authRequests != nil {
		// Keep only the newest queued reload; the in-flight generation cannot
		// publish after a newer signal.
		select {
		case <-authRequests:
		default:
		}
		authRequests <- epoch
	}
}

func (r *discoveryRuntime) isReloadCurrent(epoch uint64) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return epoch == r.reloadEpoch
}

func (s *Server) runAuthReloads(ctx context.Context, requests <-chan uint64) {
	for {
		select {
		case <-ctx.Done():
			return
		case epoch := <-requests:
			if err := s.authReloader.Reload(); err != nil {
				if s.discovery != nil {
					s.discovery.authReloadResult(epoch, err)
				}
				s.log.Error("auth provider reload failed; previous configuration remains active")
			} else {
				if s.discovery != nil {
					s.discovery.authReloadResult(epoch, nil)
				}
				s.log.Info("auth providers reloaded atomically")
			}
		}
	}
}

// adminDiscoveryHandler keeps discovery outside management authorization and
// readiness middleware, while retaining the bootstrap serving gate.
func adminDiscoveryHandler(management, discovery http.Handler, pendingAdmission func(http.Handler) http.Handler, bootstrapReady func(context.Context) error) http.Handler {
	pending := pendingAdmission(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(`{"code":"DISCOVERY_UNAVAILABLE"}`))
		}
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != discoveryPath {
			management.ServeHTTP(w, r)
			return
		}
		if bootstrapReady == nil || bootstrapReady(r.Context()) == nil {
			discovery.ServeHTTP(w, r)
			return
		}

		pending.ServeHTTP(w, r)
	})
}
