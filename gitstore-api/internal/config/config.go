// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package config

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	units "github.com/docker/go-units"
	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/observability"
	"github.com/go-playground/validator/v10"
	"github.com/go-viper/mapstructure/v2"
	"github.com/joho/godotenv"
	"github.com/spf13/viper"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Config holds the complete application configuration, grouped by owning
// service. gitstore-api owns everything under [api]; [log], [grpc_auth] and
// [push_limits] are shared with gitstore-git-service (and, for log, every
// service reading this file).
type Config struct {
	ConfigFileUsed string               `mapstructure:"-"`
	Api            ApiConfig            `mapstructure:"api"`
	GrpcAuth       GrpcAuthConfig       `mapstructure:"grpc_auth"`
	PushLimits     PushLimitsConfig     `mapstructure:"push_limits"`
	Log            LogConfig            `mapstructure:"log"`
	Observability  observability.Config `mapstructure:"observability"`
}

// ApiConfig holds HTTP API server settings and everything gitstore-api owns.
type ApiConfig struct {
	Roles               []string             `mapstructure:"roles"`
	GraphQLLayout       string               `mapstructure:"graphql_layout"`
	Advertised          AdvertisedEndpoints  `mapstructure:"advertised"`
	Discovery           DiscoveryConfig      `mapstructure:"discovery"`
	SmartHTTP           RoleBudget           `mapstructure:"smart_http"`
	Catalog             RoleBudget           `mapstructure:"catalog"`
	Authentication      AuthenticationConfig `mapstructure:"authentication"`
	Authorization       AuthorizationConfig  `mapstructure:"authorization"`
	UserDir             UserDirConfig        `mapstructure:"userdir"`
	AdminPort           int                  `mapstructure:"admin_port" validate:"min=1,max=65535"`
	StorefrontPort      int                  `mapstructure:"storefront_port" validate:"min=1,max=65535"`
	Admin               EndpointConfig       `mapstructure:"admin"`
	Storefront          EndpointConfig       `mapstructure:"storefront"`
	StorefrontRateLimit RateLimitConfig      `mapstructure:"storefront_rate_limit"`
	TrustedProxies      []string             `mapstructure:"trusted_proxies"`
	GitPort             int                  `mapstructure:"git_port"  validate:"min=1,max=65535"`
	GrpcPort            int                  `mapstructure:"grpc_port" validate:"min=1,max=65535"`

	RateLimit    RateLimitConfig               `mapstructure:"rate_limit"`
	GitService   GitServiceEndpointConfig      `mapstructure:"git_service"`
	Auth         AuthConfig                    `mapstructure:"-"`
	Notification NotificationConfig            `mapstructure:"notification"`
	Datastore    DatastoreConfig               `mapstructure:"datastore"`
	Watch        WatchConfig                   `mapstructure:"watch"`
	Translation  TranslationConfig             `mapstructure:"translation"`
	Profiling    observability.ProfilingConfig `mapstructure:"profiling"`
}

type TranslationConfig struct {
	DescriptorDigest string `mapstructure:"descriptor_digest"`
}

// OPAConfig holds the OPA provider's dynamic-RBAC rollout and runtime bounds.
type OPAConfig struct {
	WritesEnabled       bool          `mapstructure:"writes_enabled"`
	InitialAdminSubject string        `mapstructure:"initial_admin_subject"`
	EvidenceDirectory   string        `mapstructure:"evidence_directory"`
	MaxStaleness        time.Duration `mapstructure:"max_staleness"`
	ValidationTimeout   time.Duration `mapstructure:"validation_timeout"`
	RebuildWorkers      int           `mapstructure:"rebuild_workers"`
	DirtyQueueCapacity  int           `mapstructure:"dirty_queue_capacity"` // Distinct dirty-tier entries, not bytes.
	SnapshotRetries     int           `mapstructure:"snapshot_retries"`
	SnapshotMemorySize  string        `mapstructure:"snapshot_memory_size"`
	SnapshotMemoryBytes int64         `mapstructure:"-"`
	RebuildMemorySize   string        `mapstructure:"rebuild_memory_size"`
	RebuildMemoryBytes  int64         `mapstructure:"-"`
}

func (c OPAConfig) ValidateProvider(provider string) error {
	if c.EvidenceDirectory != "" {
		if provider != "opa" {
			return errors.New("api.authorization.opa.evidence_directory requires the opa authz provider")
		}
		if !filepath.IsAbs(c.EvidenceDirectory) || filepath.Clean(c.EvidenceDirectory) != c.EvidenceDirectory || c.EvidenceDirectory == "/" {
			return errors.New("api.authorization.opa.evidence_directory requires a clean absolute private directory")
		}
	}
	if c.WritesEnabled && provider != "opa" {
		return errors.New("api.authorization.opa.writes_enabled requires the opa authz provider")
	}
	if c.InitialAdminSubject != "" && provider != "opa" {
		return errors.New("api.authorization.opa.initial_admin_subject requires the opa authz provider")
	}
	if c.InitialAdminSubject != "" && !auth.ValidTrustedPrincipal(&auth.Principal{Subject: c.InitialAdminSubject, AuthMethod: "bootstrap"}) {
		return errors.New("api.authorization.opa.initial_admin_subject must be a non-reserved authenticated User subject")
	}
	return nil
}

func (c *OPAConfig) Validate(provider string) error {
	if err := c.ValidateProvider(provider); err != nil {
		return err
	}
	for _, limit := range []struct {
		key        string
		value, max time.Duration
	}{
		{"max_staleness", c.MaxStaleness, 5 * time.Second},
		{"validation_timeout", c.ValidationTimeout, 30 * time.Second},
	} {
		if limit.value <= 0 || limit.value > limit.max {
			return fmt.Errorf("api.authorization.opa.%s must be positive and at most %s", limit.key, limit.max)
		}
	}
	for _, limit := range []struct {
		key        string
		value, max int
	}{
		{"rebuild_workers", c.RebuildWorkers, 4},
		{"dirty_queue_capacity", c.DirtyQueueCapacity, 1024},
		{"snapshot_retries", c.SnapshotRetries, 3},
	} {
		if limit.value < 1 || limit.value > limit.max {
			return fmt.Errorf("api.authorization.opa.%s must be between 1 and %d", limit.key, limit.max)
		}
	}
	for _, limit := range []struct {
		key, value string
		bytes      *int64
		max        int64
	}{
		{"snapshot_memory_size", c.SnapshotMemorySize, &c.SnapshotMemoryBytes, 512 << 20},
		{"rebuild_memory_size", c.RebuildMemorySize, &c.RebuildMemoryBytes, 64 << 20},
	} {
		bytes, err := ParseIECBytes(limit.value)
		if err != nil {
			return fmt.Errorf("invalid api.authorization.opa.%s: %w", limit.key, err)
		}
		if bytes < 1 || bytes > limit.max {
			return fmt.Errorf("api.authorization.opa.%s must be positive and at most %d bytes", limit.key, limit.max)
		}
		*limit.bytes = bytes
	}
	if c.RebuildMemoryBytes > c.SnapshotMemoryBytes {
		return errors.New("api.authorization.opa.rebuild_memory_size must not exceed snapshot_memory_size")
	}
	return nil
}

type NotificationConfig struct {
	Provider      string                        `mapstructure:"provider"`
	Timeout       time.Duration                 `mapstructure:"timeout"`
	MaxConcurrent int                           `mapstructure:"max_concurrent"`
	MaxBodySize   string                        `mapstructure:"max_body_size"`
	MaxBodyBytes  int64                         `mapstructure:"-"`
	Simple        SimpleNotificationConfig      `mapstructure:"simple"`
	APIKey        string                        `mapstructure:"-"`
	Development   DevelopmentNotificationConfig `mapstructure:"-"`
}

type SimpleNotificationConfig struct {
	APIKey  string `mapstructure:"api_key"`
	SMTPURI string `mapstructure:"smtp_uri"`
	Sender  string `mapstructure:"sender"`
}

type DevelopmentNotificationConfig struct {
	SMTPURI string `mapstructure:"-"`
	Sender  string `mapstructure:"-"`
}

func (c NotificationConfig) Validate() error {
	if c.Provider == "" || c.Provider == "none" {
		return nil
	}
	if c.Provider != "simple" {
		return errors.New("api.notification.provider must be none or simple")
	}
	apiKey := c.APIKey
	if apiKey == "" {
		apiKey = c.Simple.APIKey
	}
	if len(apiKey) < 32 || strings.ContainsAny(apiKey, "\r\n") {
		return errors.New("api.notification.simple.api_key must contain at least 32 characters without header control characters")
	}
	if c.Timeout <= 0 || c.Timeout > 10*time.Second || c.MaxConcurrent < 1 || c.MaxConcurrent > 128 || c.MaxBodyBytes < 1 || c.MaxBodyBytes > 1<<20 {
		return errors.New("api.notification requires bounded timeout, concurrency and body limits")
	}
	smtpURI := c.Simple.SMTPURI
	if smtpURI == "" {
		smtpURI = c.Development.SMTPURI
	}
	endpoint, err := url.Parse(smtpURI)
	if err != nil || (endpoint.Scheme != "smtp" && endpoint.Scheme != "smtps") || endpoint.Hostname() == "" || endpoint.Port() == "" ||
		endpoint.User != nil || (endpoint.Path != "" && endpoint.Path != "/") || endpoint.Fragment != "" {
		return errors.New("api.notification.simple.smtp_uri must name an unauthenticated development mail-catcher SMTP endpoint")
	}
	query, err := url.ParseQuery(endpoint.RawQuery)
	if err != nil || len(query) > 1 || (len(query) != 0 && (endpoint.Scheme != "smtps" ||
		(query.Get("skip_ssl_verify") != "true" && query.Get("skip_ssl_verify") != "false"))) {
		return errors.New("api.notification.simple.smtp_uri contains an unsupported TLS setting")
	}
	senderAddress := c.Simple.Sender
	if senderAddress == "" {
		senderAddress = c.Development.Sender
	}
	sender, err := mail.ParseAddress(senderAddress)
	if err != nil || sender.Address != senderAddress {
		return errors.New("api.notification.simple.sender must be an email address")
	}
	return nil
}

// RateLimitConfig is the sustained per-client-IP request rate allowed on
// /admin/graphql before responses are rejected with HTTP 429, plus the token-bucket
// burst size layered on top of it.
type RateLimitConfig struct {
	PerSecond float64 `mapstructure:"per_second" validate:"gt=0"`
	Burst     int     `mapstructure:"burst" validate:"min=1"`
}

// GitServiceEndpointConfig holds the git-service gRPC endpoint URI, in
// dns:///host:port form.
type GitServiceEndpointConfig struct {
	Uri string `mapstructure:"uri" validate:"required"`
}

// AuthenticationConfig holds top-level authentication provider selection.
type AuthenticationConfig struct {
	Provider       AuthenticationProviderConfig `mapstructure:"provider"`
	Simple         StaticUsersConfig            `mapstructure:"simple"`
	ServiceAccount ServiceAccountConfig         `mapstructure:"serviceaccount"`
	OIDC           OIDCConfig                   `mapstructure:"oidc"`
}

// AuthenticationProviderConfig holds the ordered authentication provider chain.
type AuthenticationProviderConfig struct {
	Chain []string `mapstructure:"chain"`
}

// AuthorizationConfig holds top-level authorization provider selection.
type AuthorizationConfig struct {
	Provider string     `mapstructure:"provider"`
	Simple   RBACConfig `mapstructure:"simple"`
	OPA      OPAConfig  `mapstructure:"opa"`
}

// AuthConfig holds authentication, authorization and user-directory settings.
type AuthConfig struct {
	StaticUsers StaticUsersConfig   `mapstructure:"-"`
	AuthN       AuthNConfig         `mapstructure:"-"`
	AuthZ       AuthZConfig         `mapstructure:"-"`
	UserDir     UserDirConfig       `mapstructure:"-"`
	RBACLocal   RBACConfig          `mapstructure:"-"`
	OPA         OPAConfig           `mapstructure:"-"`
	Kratos      KratosUserDirConfig `mapstructure:"-"`

	// ServiceAccount configures the serviceaccount-assertion/serviceaccount-jwt
	// AuthN providers (spec 061). SigningKey is required only when one of
	// those providers is present in AuthN.Chain (see
	// validateAuthChainConfig), not via a struct `validate:"required"` tag.
	ServiceAccount ServiceAccountConfig `mapstructure:"-"`

	// OIDC configures the oidc AuthN provider: a generic,
	// issuer-agnostic OIDC Relying Party. IssuerURI and ClientID are
	// required only when "oidc" is present in AuthN.Chain (see
	// validateOIDCAuthChainConfig).
	OIDC OIDCConfig `mapstructure:"-"`
}

// OIDCConfig holds settings for the oidc-jwt AuthN provider: bearer JWTs are
// verified via OIDC Discovery + JWKS against the configured issuer.
type OIDCConfig struct {
	IssuerURI string `mapstructure:"issuer_uri"`
	// ClientID is optional for a pure resource server: it only serves as the
	// default for Audience. Operators who set Audience explicitly need not
	// configure a client_id at all.
	ClientID string `mapstructure:"client_id"`
	// Audience expected in the aud claim. Defaults to ClientID when empty.
	// At least one of Audience/ClientID is required when oidc is chained.
	Audience string `mapstructure:"audience"`
	// ClockSkew is a duration string restricted to ms|s|m|h.
	ClockSkew time.Duration `mapstructure:"clock_skew"`
	// UsernameClaim selects which token/userinfo claim becomes
	// Principal.Subject (the identity used for role bindings, ownership traits,
	// and audit logs) — the Kubernetes --oidc-username-claim / Spring Security
	// user-name-attribute pattern. Defaults to "sub" (unique and immutable per
	// issuer); "email" or "preferred_username" give human-readable bindings at
	// the cost of stability if the trait changes. The raw sub is always
	// preserved in Principal.Claims["sub"].
	UsernameClaim string `mapstructure:"username_claim"`
}

// ServiceAccountConfig holds settings for GitStore-issued service-account
// identities: JWT assertion verification (proof of possession) and
// short-lived access-token issuance/verification.
type ServiceAccountConfig struct {
	Issuer            string `mapstructure:"issuer"`
	Audience          string `mapstructure:"audience"`
	AssertionAudience string `mapstructure:"assertion_audience"`
	// SigningKey is a PEM-encoded Ed25519 or ECDSA P-256 private key used to
	// sign/verify access tokens. Required only when "serviceaccount" is
	// chained in (FR-015c: it must never be
	// resolvable from a config file shared across services).
	SigningKey string        `mapstructure:"signing_key"`
	DefaultTTL time.Duration `mapstructure:"default_ttl"`
	MaxTTL     time.Duration `mapstructure:"max_ttl"`
	ClockSkew  time.Duration `mapstructure:"clock_skew"`
}

// GrpcAuthConfig holds inter-service gRPC authentication settings, shared
// between gitstore-api and gitstore-git-service via the top-level
// [grpc_auth] table.
type GrpcAuthConfig struct {
	HmacSecret         string `mapstructure:"hmac_secret" validate:"required"`
	HmacSecretPrevious string `mapstructure:"hmac_secret_previous"`
}

// AuthNConfig controls the authentication provider chain.
type AuthNConfig struct {
	// Chain is the ordered list of AuthN provider names. Defaults to ["simple","anonymous"].
	Chain []string `mapstructure:"chain"`
}

// EffectiveAuthNChain returns the runtime provider chain, including the
// default used when configuration explicitly supplies an empty list.
func EffectiveAuthNChain(chain []string) []string {
	if len(chain) == 0 {
		return []string{"simple", "anonymous"}
	}
	return append([]string(nil), chain...)
}

// AuthZConfig selects the active authorization provider.
type AuthZConfig struct {
	// Provider is the AuthZ provider name. Defaults to "simple".
	Provider string `mapstructure:"provider"`
}

// UserDirConfig selects the active user-directory provider.
type UserDirConfig struct {
	// Provider is the UserDir provider name. Defaults to "simple".
	Provider string              `mapstructure:"provider"`
	Kratos   KratosUserDirConfig `mapstructure:"kratos"`
}

type SubjectMapping struct {
	Provider string `mapstructure:"provider"`
	Issuer   string `mapstructure:"issuer"`
	Mode     string `mapstructure:"mode"`
	Prefix   string `mapstructure:"prefix"`
}

type KratosUserDirConfig struct {
	AdminURI         string           `mapstructure:"admin_uri"`
	WebhookURI       string           `mapstructure:"webhook_uri"`
	AdminToken       string           `mapstructure:"admin_token"`
	Timeout          time.Duration    `mapstructure:"timeout"`
	MaxConcurrent    int              `mapstructure:"max_concurrent"`
	MaxResponseSize  string           `mapstructure:"max_response_size"`
	MaxResponseBytes int64            `mapstructure:"-"`
	CacheEntries     int              `mapstructure:"cache_entries"`
	CacheTTL         time.Duration    `mapstructure:"cache_ttl"`
	Mappings         []SubjectMapping `mapstructure:"mappings"`
	CustomerGroups   []string         `mapstructure:"customer_groups"`
}

func (c KratosUserDirConfig) Validate() error {
	if err := c.ValidateWebhookURI(); err != nil {
		return err
	}
	endpoint, err := url.Parse(c.AdminURI)
	if err != nil || endpoint.Hostname() == "" || (endpoint.Scheme != "https" && endpoint.Scheme != "http") ||
		endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return errors.New("api.userdir.kratos.admin_uri must be an HTTP(S) endpoint without credentials, query or fragment")
	}
	if strings.ContainsAny(c.AdminToken, "\r\n") {
		return errors.New("api.userdir.kratos.admin_token must not contain header control characters")
	}
	if c.Timeout <= 0 || c.Timeout > 2*time.Second {
		return errors.New("api.userdir.kratos.timeout must be positive and at most 2s")
	}
	if c.CacheTTL <= 0 || c.CacheTTL > 5*time.Minute || c.CacheEntries < 1 || c.CacheEntries > 100000 {
		return errors.New("api.userdir.kratos cache requires 1..100000 entries and a positive TTL at most 5m")
	}
	if c.MaxConcurrent < 1 || c.MaxConcurrent > 256 || c.MaxResponseBytes < 1 || c.MaxResponseBytes > 4<<20 {
		return errors.New("api.userdir.kratos requires 1..256 concurrent requests and a response bound at most 4MiB")
	}
	if len(c.Mappings) == 0 || len(c.Mappings) > 128 {
		return errors.New("api.userdir.kratos requires 1..128 explicitly qualified subject mappings")
	}
	seen := make(map[string]bool, len(c.Mappings))
	for _, mapping := range c.Mappings {
		if strings.TrimSpace(mapping.Provider) == "" || strings.TrimSpace(mapping.Issuer) == "" {
			return errors.New("api.userdir.kratos mappings require provider and issuer qualification")
		}
		key := mapping.Provider + "\x00" + mapping.Issuer
		if seen[key] {
			return errors.New("api.userdir.kratos mappings contain duplicate provider/issuer qualification")
		}
		seen[key] = true
		switch mapping.Mode {
		case "uid", "username", "serviceaccount_uid":
		case "external_id":
			if mapping.Prefix == "" {
				return errors.New("api.userdir.kratos external_id mappings require an explicit prefix")
			}
		default:
			return errors.New("api.userdir.kratos mapping mode must be uid, username, external_id or serviceaccount_uid")
		}
	}
	for _, group := range c.CustomerGroups {
		if strings.TrimSpace(group) == "" || strings.HasPrefix(group, "system:") {
			return errors.New("api.userdir.kratos customer groups must be nonempty ordinary group names")
		}
	}
	return nil
}

func (c KratosUserDirConfig) ValidateWebhookURI() error {
	if c.WebhookURI == "" {
		return nil
	}
	endpoint, err := url.Parse(c.WebhookURI)
	if err != nil || endpoint.Scheme != "http" || endpoint.User != nil || endpoint.Port() == "" ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") {
		return errors.New("api.userdir.kratos.webhook_uri must be an internal HTTP listener URI")
	}
	host := net.ParseIP(endpoint.Hostname())
	if host == nil || (!host.IsPrivate() && !host.IsLoopback() && !host.IsUnspecified()) {
		return errors.New("api.userdir.kratos.webhook_uri must bind a private, loopback or container address")
	}
	return nil
}

// RBACConfig holds rbac-local provider settings.
type RBACConfig struct {
	// PolicyFile is the path to the YAML policy file. Defaults to "policy.yaml".
	PolicyFile string `mapstructure:"policy_file"`
}

// JWTConfig holds simple-provider session token settings.
type JWTConfig struct {
	Secret       string        `mapstructure:"secret"`
	TTL          time.Duration `mapstructure:"ttl"`
	Issuer       string        `mapstructure:"issuer"`
	RefreshGrace time.Duration `mapstructure:"refresh_grace"`
}

// StaticUsersConfig configures the local user list and simple-provider sessions.
type StaticUsersConfig struct {
	UsersFile string    `mapstructure:"users_file"`
	JWT       JWTConfig `mapstructure:"jwt"`
}

// WatchConfig holds durable-watch-journal settings shared by every watched
// kind (Namespace, Repository, Product, File, CategoryTaxonomy).
type WatchConfig struct {
	Journal WatchJournalConfig `mapstructure:"journal"`
}

// WatchJournalConfig bounds the CDC-backed durable watch journal and its
// materializer. Durable readers and the materializer are always on — there
// is no watch mechanism besides the journal (eventbus was removed) — so
// every bound here is a hard operational limit, not a feature toggle.
// cdc_retention (14 days) and bucket_size (4096) are fixed by the baseline
// Scylla schema and are not configurable; see JournalCDCRetention and
// JournalBucketSize.
type WatchJournalConfig struct {
	// Retention is how long the journal keeps bookmarks/catalog-up-to-date
	// state before a subscriber must cold-list. Duration string, ms|s|m|h.
	Retention        time.Duration           `mapstructure:"retention" validate:"required"`
	BookmarkInterval time.Duration           `mapstructure:"bookmark_interval" validate:"required"`
	CDC              CDCWatchConfig          `mapstructure:"cdc"`
	Read             ReadWatchConfig         `mapstructure:"read"`
	Poll             PollWatchConfig         `mapstructure:"poll"`
	Subscriber       SubscriberWatchConfig   `mapstructure:"subscriber"`
	Materializer     MaterializerWatchConfig `mapstructure:"materializer"`
}

// CDCWatchConfig bounds how long an event's postimage is awaited before it
// is considered a confirmed CDC delete (vs a reordering artifact).
type CDCWatchConfig struct {
	ConfidenceWindow time.Duration `mapstructure:"confidence_window" validate:"required"`
}

// ReadWatchConfig bounds a single journal read.
type ReadWatchConfig struct {
	BatchSize       int `mapstructure:"batch_size" validate:"min=1"`
	MaxReplayEvents int `mapstructure:"max_replay_events" validate:"min=1,max=100000"`
}

// PollWatchConfig bounds the subscriber's adaptive poll interval.
type PollWatchConfig struct {
	Min time.Duration `mapstructure:"min" validate:"required"`
	Max time.Duration `mapstructure:"max" validate:"required"`
}

// SubscriberWatchConfig bounds a single subscriber's buffered channel.
type SubscriberWatchConfig struct {
	Buffer       int           `mapstructure:"buffer" validate:"min=1,max=256"`
	Backpressure time.Duration `mapstructure:"backpressure" validate:"required"`
}

// MaterializerWatchConfig bounds the CDC materializer's leader lease and
// staleness budget.
type MaterializerWatchConfig struct {
	LeaseTTL           time.Duration `mapstructure:"lease_ttl" validate:"required"`
	LeaseRenewInterval time.Duration `mapstructure:"lease_renew_interval" validate:"required"`
	MaxLag             time.Duration `mapstructure:"max_lag" validate:"required"`
}

// JournalCDCRetention is the fixed Scylla CDC retention window for every
// watched table's full-preimage/postimage CDC log. Not configurable.
const JournalCDCRetention = 14 * 24 * time.Hour

// JournalBucketSize is the fixed journal sequence bucket width, persisted on
// first init of the resource_watch_clock row. Not configurable.
const JournalBucketSize = 4096

// LogConfig holds logger settings.
type LogConfig struct {
	Level  string `mapstructure:"level"`
	Format string `mapstructure:"format"`
}

// PushLimitsConfig is the shared static platform push-size ceiling enforced
// by both gitstore-api (admission) and gitstore-git-service (the actual
// clamp during receive-pack). Size strings use IEC units (KiB/MiB/GiB) or
// plain bytes ("B").
type PushLimitsConfig struct {
	MaxPackSize string `mapstructure:"max_pack_size" validate:"required"`
	MaxFileSize string `mapstructure:"max_file_size" validate:"required"`

	// MaxPackSizeBytes/MaxFileSizeBytes are resolved from the strings above
	// during validation; not populated from config sources directly.
	MaxPackSizeBytes int64 `mapstructure:"-"`
	MaxFileSizeBytes int64 `mapstructure:"-"`
}

// DatastoreConfig selects the active datastore provider.
type DatastoreConfig struct {
	Provider string       `mapstructure:"provider"`
	Scylla   ScyllaConfig `mapstructure:"scylla"`
}

// ScyllaConfig holds ScyllaDB connection parameters.
// Credentials and TLS are optional (FR-013).
type ScyllaConfig struct {
	AutoMigrate           bool     `mapstructure:"auto_migrate"`
	Hosts                 []string `mapstructure:"hosts"`
	Keyspace              string   `mapstructure:"keyspace"`
	Username              string   `mapstructure:"username"`
	Password              string   `mapstructure:"password"`
	TLS                   bool     `mapstructure:"tls"`
	DisableShardAwarePort bool     `mapstructure:"disable_shard_aware_port"`
	AddressTranslations   []string `mapstructure:"address_translations"`
}

// Load reads configuration from all sources (defaults → config file → env vars)
// and returns the resolved, validated Config.
func Load() (*Config, error) {
	return load(nil, false)
}

// LoadFrom loads configuration from path. Unlike Load's current-directory
// discovery, an explicitly selected file is required to exist and be readable.
func LoadFrom(path string) (*Config, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("config file path must not be empty")
	}
	return load([]string{path}, false)
}

// LoadFromFiles loads configuration by reading paths[0] and additively
// merging each subsequent path on top (a later file's keys win), so an
// overlay only needs to specify the deltas from the base file. Each path
// is required to exist and be readable.
func LoadFromFiles(paths []string) (*Config, error) {
	return loadRequiredFiles(paths, false)
}

// LoadDiscovery loads only publication settings and their runtime dependencies.
// If publication decoding fails after authentication validates, it returns
// the validated authentication config alongside the error. Conversely,
// ErrDiscoveryAuthenticationConfig permits only a separately decoded withdrawal.
func LoadDiscovery() (*Config, error) {
	return load(nil, true)
}

// LoadDiscoveryFromFiles uses the same ordered sources as LoadFromFiles.
func LoadDiscoveryFromFiles(paths []string) (*Config, error) {
	return loadRequiredFiles(paths, true)
}

func loadRequiredFiles(paths []string, discoveryOnly bool) (*Config, error) {
	if len(paths) == 0 {
		return nil, errors.New("config file path must not be empty")
	}
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			return nil, errors.New("config file path must not be empty")
		}
	}
	return load(paths, discoveryOnly)
}

func load(paths []string, discoveryOnly bool) (*Config, error) {
	// .env file is optional; ignore error if absent
	_ = godotenv.Load()

	v := viper.New()

	// Defaults — all known keys must have a default so AutomaticEnv populates them
	// during Unmarshal, even if the default is an empty string.
	setEndpointDefaults(v)
	v.SetDefault("api.git_port", 9000)
	v.SetDefault("api.grpc_port", 6000)
	v.SetDefault("api.translation.descriptor_digest", "")
	v.SetDefault("api.rate_limit.per_second", 500)
	v.SetDefault("api.rate_limit.burst", 1000)
	v.SetDefault("api.discovery.enabled", false)
	v.SetDefault("api.discovery.profile_id", "")
	v.SetDefault("api.discovery.required_features", []string{})
	v.SetDefault("api.discovery.allowed_origins", []string{})
	v.SetDefault("api.discovery.allow_local_http", false)
	v.SetDefault("api.discovery.max_age", "60s")
	v.SetDefault("api.discovery.rate_per_second", 200)
	v.SetDefault("api.discovery.burst", 400)
	v.SetDefault("api.discovery.max_concurrent", 128)
	v.SetDefault("api.git_service.uri", "dns:///localhost:50051")
	v.SetDefault("log.level", "info")
	v.SetDefault("log.format", "json")
	v.SetDefault("observability.otlp.uri", "")
	v.SetDefault("observability.otlp.trace_sample_ratio", 0.05)
	v.SetDefault("api.profiling.uri", "")
	v.SetDefault("api.profiling.token", "")
	v.SetDefault("grpc_auth.hmac_secret", "")
	v.SetDefault("grpc_auth.hmac_secret_previous", "")
	v.SetDefault("push_limits.max_pack_size", "512MiB")
	v.SetDefault("push_limits.max_file_size", "100MiB")
	v.SetDefault("api.authentication.simple.users_file", "users.yaml")
	v.SetDefault("api.authentication.simple.jwt.secret", "")
	v.SetDefault("api.authentication.simple.jwt.ttl", "24h")
	v.SetDefault("api.authentication.simple.jwt.issuer", "gitstore")
	v.SetDefault("api.authentication.simple.jwt.refresh_grace", "60s")
	v.SetDefault("api.authentication.provider.chain", []string{"simple", "anonymous"})
	v.SetDefault("api.authorization.provider", "simple")
	v.SetDefault("api.authorization.opa.writes_enabled", false)
	v.SetDefault("api.authorization.opa.initial_admin_subject", "")
	v.SetDefault("api.authorization.opa.evidence_directory", "")
	v.SetDefault("api.authorization.opa.max_staleness", "5s")
	v.SetDefault("api.authorization.opa.validation_timeout", "30s")
	v.SetDefault("api.authorization.opa.rebuild_workers", 4)
	v.SetDefault("api.authorization.opa.dirty_queue_capacity", 1024)
	v.SetDefault("api.authorization.opa.snapshot_retries", 3)
	v.SetDefault("api.authorization.opa.snapshot_memory_size", "512MiB")
	v.SetDefault("api.authorization.opa.rebuild_memory_size", "64MiB")
	v.SetDefault("api.userdir.provider", "simple")
	v.SetDefault("api.userdir.kratos.admin_uri", "")
	v.SetDefault("api.userdir.kratos.webhook_uri", "")
	v.SetDefault("api.userdir.kratos.admin_token", "")
	v.SetDefault("api.userdir.kratos.timeout", "2s")
	v.SetDefault("api.userdir.kratos.max_concurrent", 16)
	v.SetDefault("api.userdir.kratos.max_response_size", "1MiB")
	v.SetDefault("api.userdir.kratos.cache_entries", 4096)
	v.SetDefault("api.userdir.kratos.cache_ttl", "5m")
	v.SetDefault("api.notification.provider", "none")
	v.SetDefault("api.notification.simple.api_key", "")
	v.SetDefault("api.notification.timeout", "2s")
	v.SetDefault("api.notification.max_concurrent", 16)
	v.SetDefault("api.notification.max_body_size", "64KiB")
	v.SetDefault("api.notification.simple.smtp_uri", "")
	v.SetDefault("api.notification.simple.sender", "noreply@gitstore.local")
	v.SetDefault("api.userdir.kratos.mappings", []SubjectMapping{})
	v.SetDefault("api.userdir.kratos.customer_groups", []string{})
	v.SetDefault("api.authorization.simple.policy_file", "policy.yaml")
	v.SetDefault("api.authentication.serviceaccount.issuer", "gitstore")
	v.SetDefault("api.authentication.serviceaccount.audience", "gitstore-api")
	v.SetDefault("api.authentication.serviceaccount.assertion_audience", "gitstore-api/serviceaccount-token")
	v.SetDefault("api.authentication.serviceaccount.signing_key", "")
	v.SetDefault("api.authentication.serviceaccount.default_ttl", "10m")
	v.SetDefault("api.authentication.serviceaccount.max_ttl", "1h")
	v.SetDefault("api.authentication.serviceaccount.clock_skew", "2m")
	v.SetDefault("api.authentication.oidc.issuer_uri", "")
	v.SetDefault("api.authentication.oidc.client_id", "")
	v.SetDefault("api.authentication.oidc.audience", "")
	v.SetDefault("api.authentication.oidc.clock_skew", "2m")
	v.SetDefault("api.authentication.oidc.username_claim", "sub")
	v.SetDefault("api.datastore.provider", "simple")
	v.SetDefault("api.datastore.scylla.hosts", []string{"localhost:9042"})
	v.SetDefault("api.datastore.scylla.auto_migrate", true)
	v.SetDefault("api.datastore.scylla.keyspace", "gitstore")
	v.SetDefault("api.datastore.scylla.username", "")
	v.SetDefault("api.datastore.scylla.password", "")
	v.SetDefault("api.datastore.scylla.tls", false)
	v.SetDefault("api.datastore.scylla.disable_shard_aware_port", false)
	v.SetDefault("api.datastore.scylla.address_translations", []string{})
	v.SetDefault("api.watch.journal.retention", "168h")
	v.SetDefault("api.watch.journal.bookmark_interval", "30s")
	v.SetDefault("api.watch.journal.cdc.confidence_window", "500ms")
	v.SetDefault("api.watch.journal.read.batch_size", "256")
	v.SetDefault("api.watch.journal.read.max_replay_events", "100000")
	v.SetDefault("api.watch.journal.subscriber.buffer", "64")
	v.SetDefault("api.watch.journal.subscriber.backpressure", "30s")
	v.SetDefault("api.watch.journal.poll.min", "100ms")
	v.SetDefault("api.watch.journal.poll.max", "2s")
	v.SetDefault("api.watch.journal.materializer.lease_ttl", "30s")
	v.SetDefault("api.watch.journal.materializer.lease_renew_interval", "10s")
	v.SetDefault("api.watch.journal.materializer.max_lag", "60s")

	// Config discovery is optional for compatibility; explicit paths are not.
	// Each path after the first is additively merged on top of the previous
	// ones, so later files only need to specify the keys they override.
	if len(paths) == 0 {
		v.SetConfigName("config")
		v.SetConfigType("toml")
		v.AddConfigPath(".")
		if err := v.ReadInConfig(); err != nil {
			var notFound viper.ConfigFileNotFoundError
			if !errors.As(err, &notFound) {
				return nil, err
			}
		}
	} else {
		for i, p := range paths {
			v.SetConfigFile(p)
			if i == 0 {
				if err := v.ReadInConfig(); err != nil {
					return nil, err
				}
			} else if err := v.MergeInConfig(); err != nil {
				return nil, err
			}
		}
	}

	// Read independently of the merge above: a later overlay that sets
	// api.authentication.serviceaccount.signing_key = "" would otherwise erase the shared
	// file's value from v before it's inspected, letting key material that
	// physically still sits in the shared mount (read directly by git-service
	// and controller-manager, bypassing this process's merge order) slip past
	// validateServiceAccountSigningKeySource undetected.
	sharedFileServiceAccountSigningKey, err := signingKeyInFile(paths, sharedServiceConfigMountPath)
	if err != nil {
		return nil, err
	}

	// Environment variables
	v.SetEnvPrefix("GITSTORE")
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "__"))
	v.AutomaticEnv()
	if err := rejectRemovedLegacyAPIConfigPaths(v); err != nil {
		return nil, err
	}
	if err := rejectRemovedAuthConfigPaths(v); err != nil {
		return nil, err
	}
	if err := rejectRemovedEndpointLimitConfigPaths(v); err != nil {
		return nil, err
	}

	// Explicit file, overlay and environment values override this provider-aware default.
	v.SetDefault("api.authorization.opa.writes_enabled", v.GetString("api.authorization.provider") == "opa")
	var cfg Config
	decodeHook := mapstructure.ComposeDecodeHookFunc(
		strictDurationHookFunc,
		mapstructure.StringToSliceHookFunc(","),
	)
	var discoveryKeys DiscoveryConfig
	discoveryErr := v.UnmarshalKey("api.discovery", &discoveryKeys, viper.DecodeHook(decodeHook), func(dc *mapstructure.DecoderConfig) {
		dc.ErrorUnused = true
	})
	if discoveryErr != nil {
		discoveryErr = fmt.Errorf("api.discovery: %w", discoveryErr)
	}
	if discoveryOnly {
		var publication struct {
			Api struct {
				Roles      []string            `mapstructure:"roles"`
				Advertised AdvertisedEndpoints `mapstructure:"advertised"`
				Discovery  DiscoveryConfig     `mapstructure:"discovery"`
			} `mapstructure:"api"`
		}
		publicationErr := v.Unmarshal(&publication, viper.DecodeHook(decodeHook))
		if publicationErr == nil {
			publicationErr = discoveryErr
		}
		cfg.Api.Roles = publication.Api.Roles
		cfg.Api.Advertised = publication.Api.Advertised
		cfg.Api.Discovery = publication.Api.Discovery
		authFailure := func() (*Config, error) {
			if publicationErr != nil {
				return nil, errors.Join(ErrDiscoveryAuthenticationConfig, publicationErr)
			}
			return &cfg, ErrDiscoveryAuthenticationConfig
		}
		var selected struct {
			Api struct {
				Authentication AuthenticationConfig `mapstructure:"authentication"`
				UserDir        UserDirConfig        `mapstructure:"userdir"`
			} `mapstructure:"api"`
		}
		if err := v.Unmarshal(&selected, viper.DecodeHook(decodeHook)); err != nil {
			return authFailure()
		}
		cfg.Api.Authentication = selected.Api.Authentication
		cfg.Api.UserDir = selected.Api.UserDir
		resolveAuthConfig(&cfg.Api)
		cfg.Api.Auth.Kratos.MaxResponseBytes, err = ParseIECBytes(cfg.Api.Auth.Kratos.MaxResponseSize)
		if err != nil || cfg.Api.Auth.Kratos.MaxResponseBytes < 1 || cfg.Api.Auth.Kratos.MaxResponseBytes > 4<<20 {
			return authFailure()
		}
		for _, validate := range []func() error{
			func() error { return validateAuthChainConfig(&cfg) },
			func() error { return validateServiceAccountAuthChainConfig(&cfg.Api.Auth) },
			func() error { return validateOIDCAuthChainConfig(&cfg.Api.Auth) },
			func() error {
				return validateServiceAccountSigningKeySource(&cfg, paths, sharedFileServiceAccountSigningKey)
			},
		} {
			if err := validate(); err != nil {
				return authFailure()
			}
		}
		if cfg.Api.Auth.UserDir.Provider == "kratos" {
			if err := cfg.Api.Auth.Kratos.Validate(); err != nil {
				return authFailure()
			}
		}
		if publicationErr != nil {
			// The independently validated authentication plane remains usable.
			return &cfg, publicationErr
		}
		cfg.Api.Roles = publication.Api.Roles
		cfg.Api.Advertised = publication.Api.Advertised
		cfg.Api.Discovery = publication.Api.Discovery
		return &cfg, nil
	}
	if discoveryErr != nil {
		return nil, discoveryErr
	}
	if err := v.Unmarshal(&cfg, viper.DecodeHook(decodeHook)); err != nil {
		return nil, err
	}
	if len(paths) == 0 && v.ConfigFileUsed() != "" {
		cfg.ConfigFileUsed, err = filepath.Abs(v.ConfigFileUsed())
		if err != nil {
			return nil, err
		}
	}
	if err := resolveEndpointByteLimits(&cfg.Api); err != nil {
		return nil, err
	}

	// Resolve the approved top-level provider paths into the application-facing
	// Auth configuration consumed by provider registries and validators.
	resolveAuthConfig(&cfg.Api)
	cfg.Api.Notification.APIKey = cfg.Api.Notification.Simple.APIKey
	cfg.Api.Notification.Development = DevelopmentNotificationConfig{
		SMTPURI: cfg.Api.Notification.Simple.SMTPURI,
		Sender:  cfg.Api.Notification.Simple.Sender,
	}

	cfg.Api.Auth.Kratos.MaxResponseBytes, err = ParseIECBytes(cfg.Api.Auth.Kratos.MaxResponseSize)
	if err != nil {
		return nil, fmt.Errorf("invalid api.userdir.kratos.max_response_size: %w", err)
	}
	if cfg.Api.Auth.Kratos.MaxResponseBytes < 1 || cfg.Api.Auth.Kratos.MaxResponseBytes > 4<<20 {
		return nil, errors.New("api.userdir.kratos.max_response_size must be positive and at most 4MiB")
	}
	cfg.Api.Notification.MaxBodyBytes, err = ParseIECBytes(cfg.Api.Notification.MaxBodySize)
	if err != nil {
		return nil, fmt.Errorf("invalid api.notification.max_body_size: %w", err)
	}
	if cfg.Api.Notification.MaxBodyBytes < 1 || cfg.Api.Notification.MaxBodyBytes > 1<<20 {
		return nil, errors.New("api.notification.max_body_size must be positive and at most 1MiB")
	}

	if err := validateConfig(&cfg); err != nil {
		return nil, err
	}
	if err := validateServiceAccountSigningKeySource(&cfg, paths, sharedFileServiceAccountSigningKey); err != nil {
		return nil, err
	}

	logger, _ := zap.NewProduction()
	defer logger.Sync() //nolint:errcheck

	logger.Info("Configuration loaded", zap.Object("config", &cfg))

	return &cfg, nil
}

func resolveAuthConfig(api *ApiConfig) {
	api.Auth.AuthN.Chain = api.Authentication.Provider.Chain
	api.Auth.AuthZ.Provider = api.Authorization.Provider
	api.Auth.UserDir.Provider = api.UserDir.Provider
	api.Auth.StaticUsers = api.Authentication.Simple
	api.Auth.ServiceAccount = api.Authentication.ServiceAccount
	api.Auth.OIDC = api.Authentication.OIDC
	api.Auth.RBACLocal = api.Authorization.Simple
	api.Auth.OPA = api.Authorization.OPA
	api.Auth.Kratos = api.UserDir.Kratos
}

func resolveEndpointByteLimits(api *ApiConfig) error {
	for _, endpoint := range []struct {
		name   string
		config *EndpointConfig
	}{
		{"admin", &api.Admin},
		{"storefront", &api.Storefront},
	} {
		for _, limit := range []struct {
			name  string
			value string
			bytes *int64
		}{
			{"body_size", endpoint.config.Limits.BodySize, &endpoint.config.Limits.BodyBytes},
			{"document_size", endpoint.config.Limits.DocumentSize, &endpoint.config.Limits.DocumentBytes},
		} {
			key := "api." + endpoint.name + ".limits." + limit.name
			bytes, err := ParseIECBytes(limit.value)
			if err != nil {
				parsedInteger, integerErr := strconv.ParseInt(strings.TrimSpace(limit.value), 10, 64)
				if integerErr != nil {
					return fmt.Errorf("invalid %s: %w", key, err)
				}
				bytes = parsedInteger
			}
			if bytes <= 0 {
				return fmt.Errorf("invalid %s: must be greater than zero", key)
			}
			*limit.bytes = bytes
		}
	}
	return nil
}

// rejectRemovedLegacyAPIConfigPaths reports API-owned configuration paths
// retired by the config migrations instead of allowing them to fall back to
// current defaults. It intentionally checks only paths the API used to own;
// config is shared across services, so service-owned legacy paths stay with
// their respective loaders.
func rejectRemovedLegacyAPIConfigPaths(v *viper.Viper) error {
	legacyPaths := []struct {
		path        string
		replacement string
	}{
		{"api.datastore.backend", "api.datastore.provider"},
		{"api.rate_limit_per_second", "api.rate_limit.per_second"},
		{"api.rate_limit_burst", "api.rate_limit.burst"},
		{"datastore.backend", "api.datastore.provider"},
		{"datastore.scylla", "api.datastore.scylla"},
		{"git.grpc", "api.git_service.uri"},
		{"git.repo.max_file_size", "push_limits.max_file_size"},
		{"git.repo.max_pack_size_bytes", "push_limits.max_pack_size"},
	}
	keys := v.AllKeys()
	slices.Sort(keys)
	for _, key := range keys {
		key = strings.ToLower(key)
		if key == "features.namespace_repository_fence" {
			return fmt.Errorf("configuration key %q has been removed; namespace repository fencing is always enabled", key)
		}
		for _, legacy := range legacyPaths {
			if key == legacy.path || strings.HasPrefix(key, legacy.path+".") {
				return fmt.Errorf("configuration key %q has been removed; use %q", key, legacy.replacement)
			}
		}
	}

	legacyEnvironment := map[string]string{
		"GITSTORE_API__DATASTORE__BACKEND":              "GITSTORE_API__DATASTORE__PROVIDER",
		"GITSTORE_API__RATE_LIMIT_PER_SECOND":           "GITSTORE_API__RATE_LIMIT__PER_SECOND",
		"GITSTORE_API__RATE_LIMIT_BURST":                "GITSTORE_API__RATE_LIMIT__BURST",
		"GITSTORE_GIT__GRPC__URI":                       "GITSTORE_API__GIT_SERVICE__URI",
		"GITSTORE_GIT__REPO__MAX_FILE_SIZE":             "GITSTORE_PUSH_LIMITS__MAX_FILE_SIZE",
		"GITSTORE_GIT__REPO__MAX_PACK_SIZE_BYTES":       "GITSTORE_PUSH_LIMITS__MAX_PACK_SIZE",
		"GITSTORE_DATASTORE__BACKEND":                   "GITSTORE_API__DATASTORE__PROVIDER",
		"GITSTORE_FEATURES__NAMESPACE_REPOSITORY_FENCE": "",
	}
	var retiredEnvironment []string
	environment := os.Environ()
	slices.Sort(environment)
	for _, entry := range environment {
		name, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		normalizedName := strings.ToUpper(name)
		if replacement, retired := legacyEnvironment[normalizedName]; retired {
			if replacement == "" {
				return fmt.Errorf("environment variable %q has been removed; namespace repository fencing is always enabled", name)
			}
			return fmt.Errorf("environment variable %q has been removed; use %q", name, replacement)
		}
		if normalizedName == "GITSTORE_DATASTORE__SCYLLA" || strings.HasPrefix(normalizedName, "GITSTORE_DATASTORE__SCYLLA__") {
			retiredEnvironment = append(retiredEnvironment, name)
		}
	}
	if len(retiredEnvironment) > 0 {
		slices.Sort(retiredEnvironment)
		return fmt.Errorf("environment variable %q has been removed; use the current GITSTORE_API__DATASTORE__SCYLLA__ path", retiredEnvironment[0])
	}
	return nil
}

// rejectRemovedEndpointLimitConfigPaths reports the retired endpoint limit keys
// explicitly instead of allowing Viper to ignore them.
func rejectRemovedEndpointLimitConfigPaths(v *viper.Viper) error {
	keys := v.AllKeys()
	slices.Sort(keys)
	for _, key := range keys {
		key = strings.ToLower(key)
		for _, endpoint := range []string{"admin", "storefront"} {
			prefix := "api." + endpoint + ".limits."
			if strings.HasPrefix(key, prefix) {
				field := strings.TrimPrefix(key, prefix)
				if field == "body_bytes" || field == "document_bytes" {
					canonical := prefix + map[string]string{
						"body_bytes":     "body_size",
						"document_bytes": "document_size",
					}[field]
					return fmt.Errorf("configuration key %q has been removed; use %q", key, canonical)
				}
			}
		}
	}

	for _, endpoint := range []string{"admin", "storefront"} {
		for _, field := range []string{"body_bytes", "document_bytes"} {
			envSuffix := "__" + strings.ToUpper(endpoint) + "__LIMITS__" + strings.ToUpper(field)
			for _, entry := range os.Environ() {
				name, _, ok := strings.Cut(entry, "=")
				if ok && strings.EqualFold(name, "GITSTORE_API"+envSuffix) {
					canonicalField := map[string]string{
						"body_bytes":     "BODY_SIZE",
						"document_bytes": "DOCUMENT_SIZE",
					}[field]
					canonical := "GITSTORE_API__" + strings.ToUpper(endpoint) + "__LIMITS__" + canonicalField
					return fmt.Errorf("environment variable %q has been removed; use %q", name, canonical)
				}
			}
		}
	}
	return nil
}

// rejectRemovedAuthConfigPaths reports only the retired api.auth namespace.
// Other unknown config keys retain Viper's warning-only behavior.
func rejectRemovedAuthConfigPaths(v *viper.Viper) error {
	keys := v.AllKeys()
	slices.Sort(keys)
	for _, key := range keys {
		key = strings.ToLower(key)
		if key == "api.auth" || strings.HasPrefix(key, "api.auth.") {
			return fmt.Errorf("configuration key %q has been removed; use the current api.authentication, api.authorization, or api.userdir path", key)
		}
	}

	const retiredEnvPrefix = "GITSTORE_API__AUTH__"
	var retiredEnv []string
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		normalizedName := strings.ToUpper(name)
		if ok && (normalizedName == "GITSTORE_API__AUTH" || strings.HasPrefix(normalizedName, retiredEnvPrefix)) {
			retiredEnv = append(retiredEnv, name)
		}
	}
	slices.Sort(retiredEnv)
	if len(retiredEnv) > 0 {
		return fmt.Errorf("environment variable %q has been removed; use the current GITSTORE_API__AUTHENTICATION__, GITSTORE_API__AUTHORIZATION__, or GITSTORE_API__USERDIR__ path", retiredEnv[0])
	}
	return nil
}

// validateConfig runs all struct validations and returns a combined error.
func validateConfig(cfg *Config) error {
	if err := cfg.Api.ValidateRuntime(); err != nil {
		return err
	}
	if err := cfg.Api.ValidateRoleBudgets(); err != nil {
		return err
	}
	if err := cfg.Api.ValidateRates(); err != nil {
		return err
	}
	if err := cfg.Api.ValidatePorts(); err != nil {
		return err
	}
	for _, policy := range []EndpointConfig{cfg.Api.Admin, cfg.Api.Storefront} {
		if err := policy.Validate(); err != nil {
			return err
		}
	}
	if err := cfg.Api.Profiling.Validate(); err != nil {
		return fmt.Errorf("api.%w", err)
	}
	if err := cfg.Observability.OTLP.Validate(); err != nil {
		return err
	}
	validate := validator.New()
	if len(cfg.Api.Roles) == 1 && cfg.Api.HasRole(RoleStorefront) {
		if err := validate.Struct(cfg.Log); err != nil {
			return err
		}
		return validateLogFormat(&cfg.Log)
	}
	if err := validate.Struct(cfg); err != nil {
		var ve validator.ValidationErrors
		if errors.As(err, &ve) {
			msgs := make([]string, 0, len(ve))
			for _, fe := range ve {
				msgs = append(msgs, fmt.Sprintf(
					"%s: constraint %q violated (value: %q)",
					fe.StructNamespace(), fe.Tag(), fe.Value(),
				))
			}
			return fmt.Errorf("invalid configuration (%d error(s)):\n  %s", len(msgs), strings.Join(msgs, "\n  "))
		}
		return err
	}
	if err := validateDatastoreConfig(&cfg.Api.Datastore); err != nil {
		return err
	}
	if err := validateAuthChainConfig(cfg); err != nil {
		return err
	}
	if err := cfg.Api.Auth.OPA.Validate(cfg.Api.Auth.AuthZ.Provider); err != nil {
		return err
	}
	if err := validatePushLimitsConfig(&cfg.PushLimits); err != nil {
		return err
	}
	if err := validateWatchJournalConfig(&cfg.Api.Watch.Journal); err != nil {
		return err
	}
	if err := validateServiceAccountAuthChainConfig(&cfg.Api.Auth); err != nil {
		return err
	}
	if err := validateOIDCAuthChainConfig(&cfg.Api.Auth); err != nil {
		return err
	}
	if cfg.Api.Auth.UserDir.Provider == "kratos" {
		if err := cfg.Api.Auth.Kratos.Validate(); err != nil {
			return err
		}
	}
	if err := cfg.Api.Notification.Validate(); err != nil {
		return err
	}
	return validateLogFormat(&cfg.Log)
}

func validateAuthChainConfig(cfg *Config) error {
	for _, provider := range cfg.Api.Auth.AuthN.Chain {
		if strings.EqualFold(strings.TrimSpace(provider), "simple") && cfg.Api.Auth.StaticUsers.JWT.Secret == "" {
			return errors.New("startup failed: api.authentication.simple.jwt.secret is required\n\n  Problem: simple is present in api.authentication.provider.chain, but api.authentication.simple.jwt.secret (env: GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET) is empty. simple cannot issue or verify session tokens without it\n\n  To fix, do ONE of the following:\n    1. Set GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET to a random string (32+ chars). You can generate one with: make secret TARGET=jwt\n    2. If you don't intend to use simple, remove it from api.authentication.provider.chain (GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN)\n\n  See specs/060-local-multiuser-authn/quickstart.md, step 4, for a worked example")
		}
	}
	return nil
}

// validateOIDCAuthChainConfig enforces that api.authentication.oidc.issuer_uri and
// api.authentication.oidc.client_id are configured when "oidc" is present in
// api.authentication.provider.chain, mirroring validateAuthChainConfig's
// conditional-requirement pattern.
func validateOIDCAuthChainConfig(auth *AuthConfig) error {
	chained := false
	for _, provider := range auth.AuthN.Chain {
		if strings.EqualFold(strings.TrimSpace(provider), "oidc") {
			chained = true
			break
		}
	}
	if !chained {
		return nil
	}
	if strings.TrimSpace(auth.OIDC.IssuerURI) == "" {
		return errors.New("startup failed: api.authentication.oidc.issuer_uri is required\n\n  Problem: oidc is present in api.authentication.provider.chain, but api.authentication.oidc.issuer_uri (env: GITSTORE_API__AUTHENTICATION__OIDC__ISSUER_URI) is empty. oidc cannot verify bearer tokens without an OIDC issuer to run discovery against\n\n  To fix, do ONE of the following:\n    1. Point api.authentication.oidc.issuer_uri at any standards-compliant OIDC issuer (e.g. the optional reference stack from `make compose IDENTITY=oidc`, Keycloak, Auth0)\n    2. If you don't intend to use OIDC, remove oidc from api.authentication.provider.chain (GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN)\n\n  See specs/059-optional-oidc-provider/quickstart.md for a worked example")
	}
	if strings.TrimSpace(auth.OIDC.Audience) == "" && strings.TrimSpace(auth.OIDC.ClientID) == "" {
		return errors.New("startup failed: api.authentication.oidc.audience or api.authentication.oidc.client_id is required\n\n  Problem: oidc is present in api.authentication.provider.chain, but neither api.authentication.oidc.audience nor api.authentication.oidc.client_id is set. gitstore-api is a resource server: it must know which aud value to expect — set api.authentication.oidc.audience explicitly, or set api.authentication.oidc.client_id and the audience defaults to it\n\n  To fix, do ONE of the following:\n    1. Set GITSTORE_API__AUTHENTICATION__OIDC__AUDIENCE to the audience your clients request (e.g. gitstore)\n    2. Set GITSTORE_API__AUTHENTICATION__OIDC__CLIENT_ID to the registered client id (audience defaults to it)\n    3. If you don't intend to use OIDC, remove oidc from api.authentication.provider.chain (GITSTORE_API__AUTHENTICATION__PROVIDER__CHAIN)")
	}
	return nil
}

// serviceAccountChainProviders are the api.authentication.provider.chain entries that
// require api.authentication.serviceaccount.signing_key to be configured.
var serviceAccountChainProviders = map[string]bool{"serviceaccount": true}

// chainRequiresServiceAccountSigningKey reports whether chain includes a
// service-account AuthN provider.
func chainRequiresServiceAccountSigningKey(chain []string) bool {
	for _, name := range chain {
		if serviceAccountChainProviders[strings.ToLower(strings.TrimSpace(name))] {
			return true
		}
	}
	return false
}

// validateServiceAccountAuthChainConfig enforces conditional requirements driven by
// api.authentication.provider.chain membership: api.authentication.serviceaccount.signing_key is
// required only when "serviceaccount" is
// chained in, not via a struct `validate:"required"` tag (which would force
// every deployment to set it even when no service-account provider is in use).
func validateServiceAccountAuthChainConfig(auth *AuthConfig) error {
	if chainRequiresServiceAccountSigningKey(auth.AuthN.Chain) && strings.TrimSpace(auth.ServiceAccount.SigningKey) == "" {
		return errors.New(
			"api.authentication.serviceaccount.signing_key is required when \"serviceaccount\" is present in api.authentication.provider.chain",
		)
	}
	if chainRequiresServiceAccountSigningKey(auth.AuthN.Chain) {
		sa := auth.ServiceAccount
		if sa.DefaultTTL <= 0 {
			return errors.New("api.authentication.serviceaccount.default_ttl must be positive")
		}
		if sa.MaxTTL <= 0 {
			return errors.New("api.authentication.serviceaccount.max_ttl must be positive")
		}
		if sa.ClockSkew < 0 {
			return errors.New("api.authentication.serviceaccount.clock_skew must not be negative")
		}
	}
	return nil
}

// sharedServiceConfigMountPath is the container path GitStore's local/dev
// compose profile (compose.local.yml) mounts a single host config file into
// git-service, api, and controller-manager alike, read-only. Per FR-015c,
// api.authentication.serviceaccount.signing_key must never be resolvable from that
// file: doing so would let any of those three services mint or forge a
// service-account access token for the others, bypassing the
// assertion/proof-of-possession flow and every least-privilege guarantee in
// User Story 3.
// A var (not const) so tests can safely override it to a temp path instead
// of writing to the real /config directory on the host.
var sharedServiceConfigMountPath = "/etc/gitstore/gitstore.toml"

// signingKeyInFile reads api.authentication.serviceaccount.signing_key from path on its
// own, independent of any other file in paths, if path appears in paths.
// Used instead of inspecting the final merged viper state, because a later
// overlay that sets the key to "" would otherwise erase evidence that the
// shared file itself carries key material — material git-service and
// controller-manager would still read directly from that same file on disk,
// regardless of what this process's merge order computes.
func signingKeyInFile(paths []string, path string) (string, error) {
	if !slices.Contains(paths, path) {
		return "", nil
	}
	single := viper.New()
	single.SetConfigFile(path)
	if err := single.ReadInConfig(); err != nil {
		return "", err
	}
	return single.GetString("api.authentication.serviceaccount.signing_key"), nil
}

// validateServiceAccountSigningKeySource enforces FR-015c: refuses startup
// if a service-account AuthN provider is chained in and its signing key was
// sourced from fileSigningKey — the value read from the config file at path
// before environment variables were applied. This specifically targets
// compose.local.yml's shared /etc/gitstore/gitstore.toml mount; an
// env-var-sourced key (even in a container that also mounts that shared file
// for other settings) is unaffected, since the file itself never carries the
// secret.
func validateServiceAccountSigningKeySource(cfg *Config, paths []string, fileSigningKey string) error {
	if !chainRequiresServiceAccountSigningKey(cfg.Api.Auth.AuthN.Chain) {
		return nil
	}
	if !slices.Contains(paths, sharedServiceConfigMountPath) {
		return nil
	}
	if strings.TrimSpace(fileSigningKey) == "" {
		return nil
	}
	return fmt.Errorf(
		"api.authentication.serviceaccount.signing_key must not be set in %q: this file is mounted read-only "+
			"into git-service, api, and controller-manager alike (see compose.local.yml), so any "+
			"of those services could forge a service-account access token; instead, mount a "+
			"per-service file containing only the signing key (e.g. "+
			"./config/api/serviceaccount-signing-key.toml -> /config/serviceaccount-signing-key.toml, "+
			"mounted into the api service alone, read-only) and set "+
			"GITSTORE_API__AUTHENTICATION__SERVICEACCOUNT__SIGNING_KEY from it, or resolve it from a per-service "+
			"secret store instead",
		sharedServiceConfigMountPath,
	)
}

func validateWatchJournalConfig(w *WatchJournalConfig) error {
	if w.Retention > JournalCDCRetention {
		return fmt.Errorf("invalid api.watch.journal.retention: the baseline schema limits journal retention to %s", JournalCDCRetention)
	}
	if w.Materializer.MaxLag >= JournalCDCRetention {
		return fmt.Errorf("invalid api.watch.journal bounds: materializer.max_lag must be less than the fixed CDC retention of %s", JournalCDCRetention)
	}
	if w.CDC.ConfidenceWindow >= w.Materializer.MaxLag {
		return fmt.Errorf("invalid api.watch.journal bounds: cdc.confidence_window must be less than materializer.max_lag")
	}
	if w.Read.BatchSize > JournalBucketSize {
		return fmt.Errorf("invalid api.watch.journal bounds: read.batch_size must not exceed %d", JournalBucketSize)
	}
	if w.Poll.Min > w.Poll.Max {
		return fmt.Errorf("invalid api.watch.journal bounds: poll.min must not exceed poll.max")
	}
	if w.Poll.Max >= w.Retention {
		return fmt.Errorf("invalid api.watch.journal bounds: poll.max must be less than retention")
	}
	if w.Materializer.LeaseRenewInterval >= w.Materializer.LeaseTTL {
		return fmt.Errorf("invalid api.watch.journal bounds: materializer.lease_renew_interval must be less than materializer.lease_ttl")
	}
	return nil
}

// validateDatastoreConfig validates provider selection and ScyllaDB settings.
func validateDatastoreConfig(ds *DatastoreConfig) error {
	switch provider := strings.ToLower(ds.Provider); provider {
	case "simple", "scylla":
		ds.Provider = provider
	default:
		return fmt.Errorf("invalid datastore provider %q; valid values: simple, scylla", ds.Provider)
	}
	if _, err := ds.Scylla.Endpoints(); err != nil {
		return fmt.Errorf("invalid api.datastore.scylla configuration: %w", err)
	}
	return nil
}

// iecSizePattern restricts size strings to IEC-unit byte counts (plain bytes,
// or binary-multiple units) so values are portable between Go
// (github.com/docker/go-units) and Rust (bytesize) without the ambiguity of
// decimal (KB/MB/GB) units.
var iecSizePattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(B|KiB|MiB|GiB|TiB)$`)

// ParseIECBytes parses a size string restricted to IEC units (plain "B" or
// binary-multiple KiB/MiB/GiB/TiB), returning the resolved byte count.
func ParseIECBytes(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if !iecSizePattern.MatchString(trimmed) {
		return 0, fmt.Errorf("%q is not a valid size: expected IEC units (B, KiB, MiB, GiB, TiB), e.g. \"512KiB\"", raw)
	}
	bytes, err := units.RAMInBytes(trimmed)
	if err != nil {
		return 0, fmt.Errorf("%q is not a valid size: %w", raw, err)
	}
	return bytes, nil
}

// durationPattern restricts duration strings to a single magnitude with one
// of the ms|s|m|h units (rejecting humantime/Go's ns/us and any multi-unit
// compound form such as "1h30m") so values are portable between Go
// (time.ParseDuration) and Rust (humantime-serde, gated the same way).
var durationPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(ms|s|m|h)$`)

// strictDurationHookFunc is a viper/mapstructure DecodeHookFuncType that
// converts a config string into time.Duration, restricted to the ms|s|m|h
// grammar. Used in place of mapstructure's default
// StringToTimeDurationHookFunc, which also accepts ns/us and compound
// expressions like "1h30m".
func strictDurationHookFunc(from reflect.Type, to reflect.Type, data any) (any, error) {
	if from.Kind() != reflect.String || to != reflect.TypeFor[time.Duration]() {
		return data, nil
	}
	raw, _ := data.(string)
	if !durationPattern.MatchString(strings.TrimSpace(raw)) {
		return nil, fmt.Errorf("%q is not a valid duration: expected a single magnitude with unit ms, s, m, or h, e.g. \"30s\"", raw)
	}
	return time.ParseDuration(raw)
}

// validatePushLimitsConfig parses and bounds-checks the shared push-size
// ceiling, resolving MaxPackSizeBytes/MaxFileSizeBytes for callers.
func validatePushLimitsConfig(p *PushLimitsConfig) error {
	packBytes, err := ParseIECBytes(p.MaxPackSize)
	if err != nil {
		return fmt.Errorf("invalid push_limits.max_pack_size: %w", err)
	}
	fileBytes, err := ParseIECBytes(p.MaxFileSize)
	if err != nil {
		return fmt.Errorf("invalid push_limits.max_file_size: %w", err)
	}
	if packBytes <= 0 {
		return errors.New("invalid push_limits.max_pack_size: must be greater than zero")
	}
	if fileBytes <= 0 {
		return errors.New("invalid push_limits.max_file_size: must be greater than zero")
	}
	p.MaxPackSizeBytes = packBytes
	p.MaxFileSizeBytes = fileBytes
	return nil
}

// validateLogFormat validates and normalizes the configured log encoding.
func validateLogFormat(log *LogConfig) error {
	switch strings.ToLower(log.Format) {
	case "json":
		log.Format = "json"
		return nil
	case "text":
		log.Format = "text"
		return nil
	default:
		return fmt.Errorf("invalid log format %q; valid values: json, text", log.Format)
	}
}

// MarshalLogObject implements zap.ObjectMarshaler for structured startup logging.
// Sensitive fields are always redacted.
func (c *Config) MarshalLogObject(enc zapcore.ObjectEncoder) error {
	enc.AddInt("api.admin_port", c.Api.AdminPort)
	enc.AddInt("api.storefront_port", c.Api.StorefrontPort)
	enc.AddInt("api.git_port", c.Api.GitPort)
	enc.AddInt("api.grpc_port", c.Api.GrpcPort)
	enc.AddString("api.git_service.uri", c.Api.GitService.Uri)
	enc.AddReflected("api.authentication.provider.chain", c.Api.Auth.AuthN.Chain)
	enc.AddString("api.authorization.provider", c.Api.Auth.AuthZ.Provider)
	enc.AddString("api.userdir.provider", c.Api.Auth.UserDir.Provider)
	enc.AddString("api.userdir.kratos.admin_token", redact(c.Api.Auth.Kratos.AdminToken))
	enc.AddString("api.notification.provider", c.Api.Notification.Provider)
	enc.AddString("api.notification.simple.api_key", redact(c.Api.Notification.APIKey))
	enc.AddString("api.authentication.simple.users_file", c.Api.Auth.StaticUsers.UsersFile)
	enc.AddString("api.authentication.simple.jwt.secret", redact(c.Api.Auth.StaticUsers.JWT.Secret))
	enc.AddDuration("api.authentication.simple.jwt.ttl", c.Api.Auth.StaticUsers.JWT.TTL)
	enc.AddString("api.authentication.simple.jwt.issuer", c.Api.Auth.StaticUsers.JWT.Issuer)
	enc.AddDuration("api.authentication.simple.jwt.refresh_grace", c.Api.Auth.StaticUsers.JWT.RefreshGrace)
	enc.AddString("grpc_auth.hmac_secret", redact(c.GrpcAuth.HmacSecret))
	enc.AddString("grpc_auth.hmac_secret_previous", redact(c.GrpcAuth.HmacSecretPrevious))
	enc.AddString("api.authentication.serviceaccount.issuer", c.Api.Auth.ServiceAccount.Issuer)
	enc.AddString("api.authentication.serviceaccount.audience", c.Api.Auth.ServiceAccount.Audience)
	enc.AddString("api.authentication.serviceaccount.assertion_audience", c.Api.Auth.ServiceAccount.AssertionAudience)
	enc.AddString("api.authentication.serviceaccount.signing_key", redact(c.Api.Auth.ServiceAccount.SigningKey))
	enc.AddDuration("api.authentication.serviceaccount.default_ttl", c.Api.Auth.ServiceAccount.DefaultTTL)
	enc.AddDuration("api.authentication.serviceaccount.max_ttl", c.Api.Auth.ServiceAccount.MaxTTL)
	enc.AddDuration("api.authentication.serviceaccount.clock_skew", c.Api.Auth.ServiceAccount.ClockSkew)
	enc.AddString("log.level", c.Log.Level)
	enc.AddString("log.format", c.Log.Format)
	enc.AddString("api.datastore.provider", c.Api.Datastore.Provider)
	enc.AddString("api.datastore.scylla.password", redact(c.Api.Datastore.Scylla.Password))
	enc.AddString("push_limits.max_pack_size", c.PushLimits.MaxPackSize)
	enc.AddString("push_limits.max_file_size", c.PushLimits.MaxFileSize)
	return nil
}

// redact returns "<redacted>" if the value is non-empty, "<unset>" if empty.
func redact(s string) string {
	if s == "" {
		return "<unset>"
	}
	return "<redacted>"
}
