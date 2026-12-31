// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"encoding/json"
	"time"
)

// NamespaceTier is the enumeration of allowed namespace tiers.
type NamespaceTier string

const (
	NamespaceTierUser         NamespaceTier = "user"
	NamespaceTierOrganization NamespaceTier = "organisation"
)

// Namespace is the cluster-scoped isolation boundary for repositories.
type Namespace struct {
	APIVersion string
	Kind       string
	UID        string
	Name       string

	Generation      int64
	ResourceVersion string
	Revision        string

	CreationTimestamp time.Time
	CreationActor     string
	UpdateTimestamp   time.Time
	UpdateActor       string

	Labels          map[string]string
	Annotations     map[string]string
	OwnerReferences json.RawMessage
	Finalizers      []string

	DeletionTimestamp *time.Time

	SourcePath   string
	GitCommitSHA string
	GitRef       string

	Spec   json.RawMessage
	Body   string
	Status json.RawMessage

	Title string
	Tier  NamespaceTier

	// ID is retained during the datastore naming migration. New code uses UID.
	ID string
}

// Translation retains accepted source independently of controller observations.
type Translation struct {
	APIVersion string
	Kind       string
	UID        string
	Namespace  string
	Name       string

	Generation      int64
	ResourceVersion string
	Revision        string

	CreationTimestamp time.Time
	CreationActor     string
	UpdateTimestamp   time.Time
	UpdateActor       string

	Labels          map[string]string
	Annotations     map[string]string
	OwnerReferences json.RawMessage
	Finalizers      []string

	DeletionTimestamp *time.Time

	NamespaceID  string
	RepositoryID string
	SourcePath   string
	GitCommitSHA string
	GitRef       string

	SourceBlobOID string
	SourceDigest  string
	RawSource     []byte

	Spec   json.RawMessage
	Body   string
	Status json.RawMessage
}

// ResourceWatchEventType is the normalized durable resource transition. A
// single journal is deliberately shared by all GitStore resource kinds: its
// cursor establishes a total order across kinds, while Kind and Namespace
// make per-kind and per-namespace projections lossless.
type ResourceWatchEventType string

const (
	ResourceWatchAdded    ResourceWatchEventType = "ADDED"
	ResourceWatchModified ResourceWatchEventType = "MODIFIED"
	ResourceWatchDeleted  ResourceWatchEventType = "DELETED"
	ResourceWatchBookmark ResourceWatchEventType = "BOOKMARK"
	// ResourceWatchProgress is internal source progress, not an API resource.
	// Public subscribers project it to an opaque, payload-free bookmark.
	ResourceWatchProgress ResourceWatchEventType = "PROGRESS"
)

// ResourceWatchCursor identifies one ordered event inside a journal epoch.
// Its external encoding is owned by internal/watchjournal.
type ResourceWatchCursor struct {
	Epoch    string
	Sequence uint64
}

// ResourceWatchEvent is the backend-neutral durable journal record. Payload
// is a full committed resource postimage for ADDED/MODIFIED, source-supplied
// identity for DELETED, internal progress for PROGRESS and nil for BOOKMARK.
// SelectorLabels preserves the postimage labels (or the
// last-known labels for DELETED), while PreviousSelectorLabels preserves the
// MODIFIED preimage labels. Together they let filtered watches express a
// resource entering or leaving a selector without exposing deleted payloads.
type ResourceWatchEvent struct {
	Epoch    string
	Sequence uint64
	Type     ResourceWatchEventType
	// ReplayComplete marks a synthetic subscriber bookmark, never a journal row.
	ReplayComplete bool
	// Kind is the canonical API kind (for example Namespace or Repository).
	Kind string
	// Namespace is empty only for cluster-scoped resources.
	Namespace              string
	Name                   string
	Payload                json.RawMessage
	SelectorLabels         map[string]string
	PreviousSelectorLabels map[string]string
	DeduplicationKey       string
	FencingToken           uint64
	At                     time.Time
}

// ResourceWatchBounds is the retained interval in one journal epoch.
type ResourceWatchBounds struct {
	Epoch     string
	Oldest    uint64
	HighWater uint64
	UpdatedAt time.Time
	// BookmarkAt is the timestamp of the latest actual durable BOOKMARK.
	// Unlike UpdatedAt, ordinary data events do not advance it.
	BookmarkAt time.Time
	// ProgressAt is the last time the CDC reader consumed a change or
	// successfully advanced an empty query window. Durable bookmarks do not
	// advance it.
	ProgressAt time.Time
}

// ResourceWatchLease carries the materializer fencing token. Leases fence the
// shared journal materializer, not one resource kind.
type ResourceWatchLease struct {
	Holder       string
	FencingToken uint64
	ExpiresAt    time.Time
}

// ResourceCDCProgress stores a source checkpoint or the published frontier's
// bounded recovery manifest after its journal append.
type ResourceCDCProgress struct {
	// Source identifies the resource-kind CDC adapter which owns this position.
	// StreamID is source-local, so both values form the durable progress key.
	Source    string
	StreamID  string
	Position  []byte
	UpdatedAt time.Time
}

// Namespace watch aliases are retained while the Namespace GraphQL adapter is
// migrated onto ResourceWatchJournal. New code must use ResourceWatch*.
// They are aliases rather than wrappers so existing durable backends remain
// source-compatible during the alpha-only migration.
type NamespaceWatchEventType = ResourceWatchEventType

const (
	NamespaceWatchAdded    = ResourceWatchAdded
	NamespaceWatchModified = ResourceWatchModified
	NamespaceWatchDeleted  = ResourceWatchDeleted
	NamespaceWatchBookmark = ResourceWatchBookmark
)

type NamespaceWatchCursor = ResourceWatchCursor
type NamespaceWatchEvent = ResourceWatchEvent
type NamespaceWatchBounds = ResourceWatchBounds
type NamespaceWatchLease = ResourceWatchLease
type NamespaceCDCProgress = ResourceCDCProgress

// Product is the fully hydrated catalogue product record stored in the
// datastore. It merges author-supplied frontmatter (APIVersion, Kind,
// Namespace, Name, Labels, Annotations, Spec, Body) with system-assigned
// metadata (UID, ResourceVersion, Generation, CreationTimestamp, Revision)
// and system-written status (Status JSON). Git is the authoritative source
// for what the author wrote; the datastore is the authoritative source for
// what consumers read.
type Product struct {
	// Identity (primary key: Namespace + Name)
	UID       string // UUID assigned on first admission
	Namespace string
	Name      string

	// Resource envelope
	APIVersion string
	Kind       string

	// Versioning
	Generation        int64
	ResourceVersion   string
	CreationTimestamp time.Time
	CreationActor     string
	UpdateTimestamp   time.Time
	UpdateActor       string
	Revision          string // e.g. "main@sha1:abc123"

	// Author-supplied classification
	Labels      map[string]string
	Annotations map[string]string

	// Ownership and lifecycle
	OwnerReferences   json.RawMessage
	Finalizers        []string
	DeletionTimestamp *time.Time

	// Git provenance
	RepositoryID string
	SourcePath   string
	GitCommitSHA string
	GitRef       string

	// Spec and body — stored as JSON blob and raw Markdown respectively
	Spec json.RawMessage
	Body string

	// Status — system-only JSON blob
	Status                  json.RawMessage
	TranslationTargetSource TranslationTargetSourceIdentity `json:"-" yaml:"-"`
}

type File struct {
	UID                     string
	Namespace               string
	Name                    string
	APIVersion              string
	Kind                    string
	Generation              int64
	ResourceVersion         string
	CreationTimestamp       time.Time
	CreationActor           string
	UpdateTimestamp         time.Time
	UpdateActor             string
	Revision                string
	Labels                  map[string]string
	Annotations             map[string]string
	OwnerReferences         json.RawMessage
	Finalizers              []string
	DeletionTimestamp       *time.Time
	RepositoryID            string
	SourcePath              string
	GitCommitSHA            string
	GitRef                  string
	Spec                    json.RawMessage
	Body                    string
	Status                  json.RawMessage
	TranslationTargetSource TranslationTargetSourceIdentity `json:"-" yaml:"-"`
}

// CategoryTaxonomy is the git-backed Kubernetes-style category resource.
// Mirrors the Product entity structure. Distinct from the legacy Category entity.
type CategoryTaxonomy struct {
	// Identity (primary key: Namespace + Name)
	UID       string
	Namespace string
	Name      string

	// Resource envelope
	APIVersion string
	Kind       string

	// Versioning
	Generation        int64
	ResourceVersion   string
	CreationTimestamp time.Time
	CreationActor     string
	UpdateTimestamp   time.Time
	UpdateActor       string
	Revision          string // e.g. "main@sha1:abc123"

	// Author-supplied classification
	Labels      map[string]string
	Annotations map[string]string

	// Ownership and lifecycle
	OwnerReferences   json.RawMessage
	Finalizers        []string
	DeletionTimestamp *time.Time

	// Hierarchy — adjacency pointer + materialized path
	ParentName   string // spec.parentRef.name; empty string for root categories
	AncestorPath string // slash-separated from root to self, e.g. "electronics/computers/laptops"

	// Git provenance
	RepositoryID string
	SourcePath   string
	GitCommitSHA string
	GitRef       string

	// Spec and body
	Spec json.RawMessage // JSON-encoded CategoryTaxonomySpec
	Body string          // Markdown description

	// Status — system-only JSON blob (written at admission; controller fills Resolved fields)
	Status                  json.RawMessage
	TranslationTargetSource TranslationTargetSourceIdentity `json:"-" yaml:"-"`
}

// Collection is the git-backed Kubernetes-style collection resource.
// Membership is determined at query time via label selector evaluation,
// not by a stored product list.
type Collection struct {
	// Identity (primary key: Namespace + Name)
	UID       string
	Namespace string
	Name      string

	// Resource envelope
	APIVersion string
	Kind       string

	// Versioning
	Generation        int64
	ResourceVersion   string
	CreationTimestamp time.Time
	CreationActor     string
	UpdateTimestamp   time.Time
	UpdateActor       string
	Revision          string // e.g. "main@sha1:abc123"

	// Author-supplied classification
	Labels      map[string]string
	Annotations map[string]string

	// Ownership and lifecycle
	OwnerReferences   json.RawMessage
	Finalizers        []string
	DeletionTimestamp *time.Time

	// Git provenance
	RepositoryID string
	SourcePath   string
	GitCommitSHA string
	GitRef       string

	// Spec and body
	Spec json.RawMessage // JSON-encoded CollectionSpec
	Body string          // Markdown description

	// Status — system-only JSON blob
	Status                  json.RawMessage
	TranslationTargetSource TranslationTargetSourceIdentity `json:"-" yaml:"-"`
}

// ProductVariant is an offering with an optional SKU. A Product is the non-sellable
// parent descriptor; each ProductVariant carries its own pricing, inventory,
// and selected option combination.
//
// SKU and ProductRefName are denormalised from Spec to support memdb
// field-based indexing without JSON parsing on every lookup.
type ProductVariant struct {
	// Identity (primary key: Namespace + Name)
	UID       string
	Namespace string
	Name      string

	// Resource envelope
	APIVersion string
	Kind       string

	// Versioning
	Generation        int64
	ResourceVersion   string
	CreationTimestamp time.Time
	CreationActor     string
	UpdateTimestamp   time.Time
	UpdateActor       string
	Revision          string // e.g. "main@sha1:abc123"

	// Author-supplied classification
	Labels      map[string]string
	Annotations map[string]string

	// Ownership and lifecycle
	OwnerReferences   json.RawMessage `json:",omitempty"` // nil round-trips as nil, never JSON null
	Finalizers        []string
	DeletionTimestamp *time.Time

	// Denormalised index fields (always kept in sync with Spec)
	SKU            string // spec.sku
	ProductRefName string // spec.productRef.name

	// Git provenance
	RepositoryID string
	SourcePath   string
	GitCommitSHA string
	GitRef       string

	// Spec and body
	Spec json.RawMessage `json:",omitempty"` // JSON-encoded ProductVariantSpec
	Body string          // Markdown description

	// Status — system-only JSON blob
	Status                  json.RawMessage                 `json:",omitempty"`
	TranslationTargetSource TranslationTargetSourceIdentity `json:"-" yaml:"-"`
	WriteFence              string                          `json:"-" yaml:"-"`
	MutationIntent          json.RawMessage                 `json:"-" yaml:"-"`
}

// ProductVariantMetadata supports bounded discovery without authored bodies,
// monetary projections or related-resource aggregate hydration.
type ProductVariantMetadata struct {
	UID                string
	Namespace          string
	Name               string
	RepositoryID       string
	ResourceVersion    string
	Generation         int64
	CreationTimestamp  time.Time
	DeletionTimestamp  *time.Time
	ProductRefName     string
	ResolvedProductUID string
}

// Repository represents a git repository with a stable internal identity.
// The physical storage path is derived from UID using the fanout formula and is never stored.
type Repository struct {
	APIVersion string
	Kind       string
	UID        string
	Namespace  string
	Name       string

	Generation      int64
	ResourceVersion string
	Revision        string

	CreationTimestamp time.Time
	CreationActor     string
	UpdateTimestamp   time.Time
	UpdateActor       string

	Labels          map[string]string
	Annotations     map[string]string
	OwnerReferences json.RawMessage
	Finalizers      []string

	DeletionTimestamp *time.Time

	RepositoryID string
	SourcePath   string
	GitCommitSHA string
	GitRef       string

	Spec   json.RawMessage
	Body   string
	Status json.RawMessage

	DefaultBranch string
	StorageClass  string

	// Push policy limits. Zero means no limit enforced (FR-015).
	MaxPackSizeBytes int64
	MaxFileSizeBytes int64

	// ID and NamespaceID are retained during the datastore naming migration.
	// New code uses UID and Namespace.
	ID          string
	NamespaceID string
}

// NamespaceMapping is the join record binding (Namespace, Name) → RepositoryID.
type NamespaceMapping struct {
	Namespace    string
	Name         string
	RepositoryID string

	// NamespaceID and RepoID are retained during the datastore naming migration.
	NamespaceID string
	RepoID      string
}

// ServiceAccount is a cluster-scoped non-human identity. Assertions and access
// tokens bind both the global name and UID to the current enrolled keys.
type ServiceAccount struct {
	// Subject is derived as "system:serviceaccount:<Name>".
	UID  string // stable until delete/recreate
	Name string // globally unique process identity

	Disabled bool // true blocks new assertion exchange and new access-token authentication immediately

	Generation      int64  // advances only on PublicKeys change (author-controlled state)
	ResourceVersion string // advances on every persisted change, including Disabled toggles

	CreationTimestamp time.Time
	CreationActor     string // subject of the admin principal that created this record
	UpdateTimestamp   time.Time
	UpdateActor       string

	PublicKeys []ServiceAccountPublicKey

	DeletionTimestamp *time.Time // set on deleteServiceAccount; hard-delete is immediate in Phase 1 (no finalizer/Terminating lifecycle)
}

// ServiceAccountPublicKey is one enrolled public key, supporting an overlap
// window during rotation (multiple entries may be simultaneously valid).
type ServiceAccountPublicKey struct {
	KeyID      string // "kid" — protected-header value an assertion's kid must match
	Algorithm  string // "Ed25519" (preferred) or "ECDSA-P256"
	PublicKey  []byte // raw public key bytes (PEM-decoded at load, stored decoded)
	EnrolledAt time.Time
}

// EffectiveOwnerSub returns the resource's current owner subject: the
// reserved OwnerAnnotationKey if the author (or a transfer) has set one,
// else the immutable CreationActor (ADR-0010 §14 default).
func (n *Namespace) EffectiveOwnerSub() string {
	return effectiveOwnerSub(n.Annotations, n.CreationActor)
}

// EffectiveOwnerSub returns the resource's current owner subject (see
// Namespace.EffectiveOwnerSub).
func (r *Repository) EffectiveOwnerSub() string {
	return effectiveOwnerSub(r.Annotations, r.CreationActor)
}

// EffectiveOwnerSub returns the resource's current owner subject (see
// Namespace.EffectiveOwnerSub).
func (c *CategoryTaxonomy) EffectiveOwnerSub() string {
	return effectiveOwnerSub(c.Annotations, c.CreationActor)
}

// EffectiveOwnerSub returns the resource's current owner subject (see
// Namespace.EffectiveOwnerSub).
func (p *Product) EffectiveOwnerSub() string {
	return effectiveOwnerSub(p.Annotations, p.CreationActor)
}

// EffectiveOwnerSub returns the resource's current owner subject (see
// Namespace.EffectiveOwnerSub).
func (v *ProductVariant) EffectiveOwnerSub() string {
	return effectiveOwnerSub(v.Annotations, v.CreationActor)
}

// EffectiveOwnerSub returns the resource's current owner subject (see
// Namespace.EffectiveOwnerSub).
func (c *Collection) EffectiveOwnerSub() string {
	return effectiveOwnerSub(c.Annotations, c.CreationActor)
}

// EffectiveOwnerSub returns the resource's current owner subject (see
// Namespace.EffectiveOwnerSub).
func (f *File) EffectiveOwnerSub() string {
	return effectiveOwnerSub(f.Annotations, f.CreationActor)
}

func (t *Translation) EffectiveOwnerSub() string {
	return effectiveOwnerSub(t.Annotations, t.CreationActor)
}

func effectiveOwnerSub(annotations map[string]string, creationActor string) string {
	if v, ok := annotations[OwnerAnnotationKey]; ok && v != "" {
		return v
	}
	return creationActor
}
