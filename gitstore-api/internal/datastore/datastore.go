// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
)

// Sentinel errors returned by all backends.
var (
	ErrNotFound        = errors.New("datastore: not found")
	ErrAlreadyExists   = errors.New("datastore: already exists")
	ErrInvalidArgument = errors.New("datastore: invalid argument")
	// ErrConflict is returned by status-only partial-merge writes when the
	// caller's resourceVersion precondition does not match the resource's
	// current value (optimistic concurrency, spec 040 FR-009).
	ErrConflict = errors.New("datastore: resourceVersion conflict")
	// ErrNamespaceNotActive means a repository creation lost the durable
	// race with Namespace termination.
	ErrNamespaceNotActive = errors.New("datastore: namespace is not active")
	// ErrNamespaceNotEmpty means a Namespace deletion mark observed a
	// committed or in-flight repository creation.
	ErrNamespaceNotEmpty = errors.New("datastore: namespace is not empty")
	// ErrStaleWatchLease rejects materializer writes from a lost lease owner.
	ErrStaleWatchLease = errors.New("datastore: stale Namespace watch lease")
	// ErrWatchCursorEpoch rejects reads from another journal epoch.
	ErrWatchCursorEpoch = errors.New("datastore: Namespace watch cursor epoch mismatch")
	// ErrWatchRetentionExpired rejects reads whose next sequence has already
	// expired from the retained journal.
	ErrWatchRetentionExpired = errors.New("datastore: Namespace watch retention expired")
	// ErrNamespaceWatchDiscontinuity stops automatic CDC restarts when global
	// ordering can no longer be proven. Operator repair is required before a
	// materializer may safely resume.
	ErrNamespaceWatchDiscontinuity = errors.New("datastore: Namespace watch CDC ordering discontinuity")
	// ErrProjectionNotReady prevents serving an incomplete rebuilt projection
	// during a rolling deployment.
	ErrProjectionNotReady = errors.New("datastore: projection not ready")
	// ErrProductRegistryRecoverySuspended prevents acquiring an unreleasable
	// recovery barrier until registry cutover and release are implemented.
	ErrProductRegistryRecoverySuspended = errors.New("datastore: product registry recovery suspended pending safe cutover")
	// ErrProductRegistryCleanupPending permits unrelated recovery to continue
	// while a previous shadow-import barrier is being rolled back.
	ErrProductRegistryCleanupPending = errors.New("datastore: product registry barrier cleanup pending")
)

// DefaultPageSize is used when First/Last is zero.
const DefaultPageSize = 100

// MaxProductPageSize bounds Product connections before backend allocation.
const MaxProductPageSize = 250

// MaxOwnerDependentPageSize is the hard upper bound for reverse-owner pages.
// It prevents a caller from turning a controller continuation into an
// unbounded datastore read.
const MaxOwnerDependentPageSize = 100

// ResourceWatchJournal is an optional datastore capability. Keeping it
// separate from Datastore avoids forcing resource-only test doubles to own
// watch infrastructure while allowing both production backends to expose the
// same durable contract. Source and streamID identify independent CDC
// adapters, so a slow or repaired source cannot overwrite another kind's
// checkpoint.
type ResourceWatchJournal interface {
	Bounds(ctx context.Context) (ResourceWatchBounds, error)
	Append(ctx context.Context, lease ResourceWatchLease, event ResourceWatchEvent, ttl time.Duration) (ResourceWatchEvent, error)
	ReadAfter(ctx context.Context, cursor ResourceWatchCursor, limit int) ([]ResourceWatchEvent, error)
	AcquireLease(ctx context.Context, holder string, now time.Time, ttl time.Duration) (ResourceWatchLease, bool, error)
	RenewLease(ctx context.Context, lease ResourceWatchLease, now time.Time, ttl time.Duration) (ResourceWatchLease, bool, error)
	ReleaseLease(ctx context.Context, lease ResourceWatchLease) error
	// streamID is a canonical source-qualified checkpoint key. Adapters must
	// use Source/StreamID together when constructing it (for example
	// "Repository/<cdc-stream>") so kind-local sources cannot collide.
	LoadProgress(ctx context.Context, streamID string) (ResourceCDCProgress, error)
	SaveProgress(ctx context.Context, lease ResourceWatchLease, progress ResourceCDCProgress) error
}

// NamespaceWatchCapable is implemented by datastores that can serve the
// Namespace watch journal.
type ResourceWatchCapable interface {
	ResourceWatchJournal() ResourceWatchJournal
}

// Deprecated compatibility aliases for the Namespace-only API. Backends can
// expose both accessors during the migration, but new callers use the generic
// capability above.
type NamespaceWatchJournal = ResourceWatchJournal
type NamespaceWatchCapable interface{ NamespaceWatchJournal() ResourceWatchJournal }

// CategoryTaxonomyForegroundDeletionFinalizer holds a CategoryTaxonomy while
// its controller rechecks blocking dependents and decouples Products.
const CategoryTaxonomyForegroundDeletionFinalizer = "gitstore.dev/foreground-deletion"

// MarkCategoryTaxonomyTerminating writes the lifecycle condition that makes a
// foreground deletion visible before a controller observes the next watch
// event. It does not advance resourceVersion; callers include it in their
// atomic deletion-mark transition.
func MarkCategoryTaxonomyTerminating(category *CategoryTaxonomy, at time.Time) error {
	var status catalog.CategoryTaxonomyStatus
	if len(category.Status) > 0 {
		if err := json.Unmarshal(category.Status, &status); err != nil {
			return fmt.Errorf("datastore: unmarshal category taxonomy status: %w", err)
		}
	}
	condition := catalog.Condition{
		Type:               catalog.ConditionTerminating,
		Status:             catalog.ConditionTrue,
		ObservedGeneration: category.Generation,
		LastTransitionTime: at,
		Reason:             "DeletionRequested",
		Message:            "CategoryTaxonomy is awaiting foreground deletion completion.",
	}
	replaced := false
	for index := range status.Conditions {
		if status.Conditions[index].Type == catalog.ConditionTerminating {
			status.Conditions[index] = condition
			replaced = true
			break
		}
	}
	if !replaced {
		status.Conditions = append(status.Conditions, condition)
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("datastore: marshal terminating category taxonomy status: %w", err)
	}
	category.Status = raw
	return nil
}

// PageParams defines keyset pagination parameters for any list operation.
type PageParams struct {
	First        int    // forward page size (0 = DefaultPageSize)
	After        string // opaque cursor for forward pagination (items older than this)
	Last         int    // backward page size (0 = unused)
	Before       string // opaque cursor for backward pagination (items newer than this)
	NamespaceUID string // immutable Namespace incarnation for Product listing
}

// Limit returns the effective page size.
func (p PageParams) Limit() int {
	if p.Last > 0 {
		return p.Last
	}
	if p.First > 0 {
		return p.First
	}
	return DefaultPageSize
}

// BoundedProductPage validates and bounds both pagination directions.
func (p PageParams) BoundedProductPage() (PageParams, error) {
	if p.First < 0 || p.Last < 0 {
		return PageParams{}, ErrInvalidArgument
	}
	p.First = min(p.First, MaxProductPageSize)
	p.Last = min(p.Last, MaxProductPageSize)
	return p, nil
}

// PageCursor is a decoded keyset cursor position.
type PageCursor struct {
	CreatedAt    time.Time
	ID           string
	NamespaceUID string
	Inclusive    bool
}

// EncodeCategoryProductPosition preserves the complete physical key and seek mode.
func EncodeCategoryProductPosition(p *PageCursor) string {
	if !p.Inclusive {
		return base64.StdEncoding.EncodeToString([]byte("keyset|" + p.CreatedAt.Format(time.RFC3339Nano) + "|" + p.ID))
	}
	return base64.StdEncoding.EncodeToString([]byte("product-position-v1|" + p.CreatedAt.Format(time.RFC3339Nano) + "|" + base64.RawURLEncoding.EncodeToString([]byte(p.ID))))
}

func DecodeCategoryProductPosition(encoded string) (*PageCursor, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, ErrInvalidArgument
	}
	parts := strings.SplitN(string(raw), "|", 3)
	if len(parts) != 3 {
		return nil, ErrInvalidArgument
	}
	created, err := time.Parse(time.RFC3339Nano, parts[1])
	if err != nil || created.IsZero() {
		return nil, ErrInvalidArgument
	}
	id := parts[2]
	inclusive := parts[0] == "product-position-v1"
	if inclusive {
		decoded, err := base64.RawURLEncoding.Strict().DecodeString(id)
		if err != nil {
			return nil, ErrInvalidArgument
		}
		id = string(decoded)
	} else if parts[0] != "keyset" {
		return nil, ErrInvalidArgument
	}
	if !strings.Contains(id, "|") {
		return nil, ErrInvalidArgument
	}
	return &PageCursor{CreatedAt: created, ID: id, Inclusive: inclusive}, nil
}

// PageResult wraps a paginated result from the datastore.
type PageResult[T any] struct {
	Items []*T
	// ItemCursors, when present, are aligned with Items.
	ItemCursors []*PageCursor
	HasNext     bool
	HasPrevious bool
	StartCursor *PageCursor
	EndCursor   *PageCursor
}

// OwnerReferenceScope restricts dependent lookups to the owner's repository.
// Dependents may be authored in another repository in the same namespace;
// their system-managed owner reference carries this owner scope.
type OwnerReferenceScope struct {
	Namespace    string
	RepositoryID string
}

// OwnerDependent is the minimal, stable record returned by a reverse
// owner-reference query. Its cursor is DependentUID, ordered ascending.
type OwnerDependent struct {
	DependentUID    string
	DependentKind   string
	Name            string
	ResourceVersion string
}

// OwnerDependentPage is a bounded, keyset-paginated dependent page.
type OwnerDependentPage struct {
	Items      []OwnerDependent
	NextCursor string
}

// OwnerReferenceStore is implemented by durable stores that maintain the
// reverse owner-reference projection. It intentionally remains additive to
// Datastore so older test stores and rolling-upgrade readers continue to work.
type OwnerReferenceStore interface {
	HasBlockingOwnerDependents(ctx context.Context, scope OwnerReferenceScope, ownerUID string) (bool, error)
	ListBlockingOwnerDependents(ctx context.Context, scope OwnerReferenceScope, ownerUID, after string, limit int) (OwnerDependentPage, error)
	ListNonBlockingProductOwnerDependents(ctx context.Context, scope OwnerReferenceScope, ownerUID, after string, limit int) (OwnerDependentPage, error)
}

// CategoryTaxonomyDeletionStore provides the durable foreground-deletion
// lifecycle used by both Git admission and the existing deleteCategory API.
type CategoryTaxonomyDeletionStore interface {
	MarkCategoryTaxonomyDeletion(ctx context.Context, namespace, name, expectedResourceVersion string, at time.Time) (*CategoryTaxonomy, error)
	// Completion must compare the observed UID and resource version at the
	// destructive boundary, never finalizing a same-name replacement.
	CompleteCategoryTaxonomyDeletion(ctx context.Context, namespace, name, expectedResourceVersion, expectedUID string) (*CategoryTaxonomy, error)
}

// MaxCategoryHierarchyDepth is the deepest relative depth an ancestor index
// row can hold. The controller resolves paths of at most 128 categories, so
// depth (len(path)-1) is at most 127, which is also the range of the
// status.resolved.depth field and the index's tinyint depth column.
const MaxCategoryHierarchyDepth = 127

// CategoryDescendant is one row of an ancestor's subtree.
type CategoryDescendant struct {
	Name  string
	UID   string
	Depth int // relative to the ancestor; 0 = the ancestor itself
}

// CategoryDescendantQuery selects an ancestor's subtree from the ancestor
// closure index, ordered by (Depth, Name). Page cursors are closure cursors
// (EncodeClosureCursor); keyset cursors fail with ErrInvalidArgument.
type CategoryDescendantQuery struct {
	Namespace   string
	Ancestor    string // category name
	IncludeSelf bool
	MaxDepth    int // 0 = unbounded (<= MaxCategoryHierarchyDepth)
	Page        PageParams
}

// CategoryAncestorIndex is implemented by stores that maintain the derived
// ancestor closure index. The index is maintained inside
// UpdateCategoryTaxonomyStatus (when the patch carries Resolved) and the
// category delete paths; there is no direct write method.
type CategoryAncestorIndex interface {
	ListCategoryDescendants(ctx context.Context, q CategoryDescendantQuery) (*PageResult[CategoryDescendant], error)
}

// CategoryAncestorIndexReadiness fences a filtered read against a concurrent
// Category hierarchy update while its ancestor projection is being rebuilt.
type CategoryAncestorIndexReadiness interface {
	BeginCategoryAncestorRead(ctx context.Context, namespace string) (string, error)
	ValidateCategoryAncestorRead(ctx context.Context, namespace, epoch string) error
}

// GlobalRepositoryLister is the optional contract for backends that provide a
// globally ordered Repository connection.
type GlobalRepositoryLister interface {
	ListRepositories(ctx context.Context, page PageParams) (*PageResult[Repository], error)
}

// RepositoryNamespaceLookup is the canonical reverse Repository mapping
// contract. LookupNamespaceByRepoID remains on Datastore during migration.
type RepositoryNamespaceLookup interface {
	LookupNamespaceByRepositoryID(ctx context.Context, repositoryID string) (*NamespaceMapping, error)
}

// CategoryTaxonomyStatusPatch is a partial-merge update to a
// CategoryTaxonomy's .status sub-resource (spec 040 FR-008). Only non-nil
// fields are applied; ResourceVersion is always required and checked
// against the resource's current value before any field is written.
type CategoryTaxonomyStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition // nil = unchanged; non-nil = full replacement
	Resolved            *catalog.ResolvedCategoryTaxonomy
}

type FileStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition
	Resolved            *catalog.ResolvedFileDefinition
}

func ApplyFileStatusPatch(f *File, patch FileStatusPatch) error {
	if patch.ResourceVersion != f.ResourceVersion {
		return ErrConflict
	}
	var status catalog.FileStatus
	if len(f.Status) > 0 {
		if err := json.Unmarshal(f.Status, &status); err != nil {
			return fmt.Errorf("datastore: unmarshal file status: %w", err)
		}
	}
	if patch.ObservedGeneration != nil {
		status.ObservedGeneration = *patch.ObservedGeneration
	}
	if patch.LastAppliedRevision != nil {
		status.LastAppliedRevision = *patch.LastAppliedRevision
	}
	if patch.Conditions != nil {
		if err := catalog.ValidateFileConditions(patch.Conditions); err != nil {
			return err
		}
		status.Conditions = patch.Conditions
	}
	if patch.Resolved != nil {
		status.Resolved = patch.Resolved
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	f.Status = raw
	f.ResourceVersion = nextResourceVersion(f.ResourceVersion)
	return nil
}

type NamespaceStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition
}

// RepositoryStatusPatch is the controller-only partial status write for a
// Repository. It deliberately mirrors Namespace status semantics: controller
// retries use ResourceVersion, while author-owned generation is unchanged.
type RepositoryStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition
	Resolved            *catalog.ResolvedRepositoryDefinition
}

func ApplyRepositoryStatusPatch(repository *Repository, patch RepositoryStatusPatch) error {
	if patch.ResourceVersion != repository.ResourceVersion {
		return ErrConflict
	}
	var status catalog.RepositoryStatus
	if len(repository.Status) > 0 {
		if err := json.Unmarshal(repository.Status, &status); err != nil {
			return fmt.Errorf("datastore: unmarshal existing Repository status: %w", err)
		}
	}
	if patch.ObservedGeneration != nil {
		status.ObservedGeneration = *patch.ObservedGeneration
	}
	if patch.LastAppliedRevision != nil {
		status.LastAppliedRevision = *patch.LastAppliedRevision
	}
	if patch.Conditions != nil {
		status.Conditions = patch.Conditions
	}
	if patch.Resolved != nil {
		status.Resolved = patch.Resolved
	}
	data, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("datastore: marshal updated Repository status: %w", err)
	}
	data, err = PreserveDeletionStatus(repository.Status, data)
	if err != nil {
		return err
	}
	repository.Status = data
	AdvanceRepositorySystemVersion(repository)
	return nil
}

func ApplyNamespaceStatusPatch(namespace *Namespace, patch NamespaceStatusPatch) error {
	if patch.ResourceVersion != namespace.ResourceVersion {
		return ErrConflict
	}
	var status catalog.NamespaceStatus
	if len(namespace.Status) > 0 {
		if err := json.Unmarshal(namespace.Status, &status); err != nil {
			return fmt.Errorf("datastore: unmarshal existing Namespace status: %w", err)
		}
	}
	if patch.ObservedGeneration != nil {
		status.ObservedGeneration = *patch.ObservedGeneration
	}
	if patch.LastAppliedRevision != nil {
		status.LastAppliedRevision = *patch.LastAppliedRevision
	}
	if patch.Conditions != nil {
		status.Conditions = patch.Conditions
	}
	data, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("datastore: marshal updated Namespace status: %w", err)
	}
	data, err = PreserveDeletionStatus(namespace.Status, data)
	if err != nil {
		return err
	}
	namespace.Status = data
	AdvanceNamespaceSystemVersion(namespace)
	return nil
}

// ApplyCategoryTaxonomyStatusPatch merges patch into c's status field
// in place: it checks the resourceVersion precondition (returning
// ErrConflict on mismatch), applies only non-nil patch fields to the
// existing status JSON, re-marshals it back into c.Status, and advances
// c.ResourceVersion. Shared by every backend so the merge/precondition
// semantics are identical across memdb and scylla (spec 040 FR-008,
// FR-009; research.md R6).
func ApplyCategoryTaxonomyStatusPatch(c *CategoryTaxonomy, patch CategoryTaxonomyStatusPatch) error {
	if patch.ResourceVersion != c.ResourceVersion {
		return ErrConflict
	}

	var status catalog.CategoryTaxonomyStatus
	if len(c.Status) > 0 {
		if err := json.Unmarshal(c.Status, &status); err != nil {
			return fmt.Errorf("datastore: unmarshal existing status: %w", err)
		}
	}

	if patch.ObservedGeneration != nil {
		status.ObservedGeneration = *patch.ObservedGeneration
	}
	if patch.LastAppliedRevision != nil {
		status.LastAppliedRevision = *patch.LastAppliedRevision
	}
	if patch.Conditions != nil {
		status.Conditions = patch.Conditions
	}
	if patch.Resolved != nil {
		status.Resolved = patch.Resolved
	}

	b, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("datastore: marshal updated status: %w", err)
	}
	c.Status = b
	c.ResourceVersion = nextResourceVersion(c.ResourceVersion)
	return nil
}

// FileStore persists File resources.
type FileStore interface {
	// File operations
	CreateFile(ctx context.Context, f *File) error
	GetFile(ctx context.Context, uid string) (*File, error)
	GetFileByName(ctx context.Context, namespace, name string) (*File, error)
	ListFiles(ctx context.Context, namespace string, page PageParams) (*PageResult[File], error)
	// UpdateFile replaces a File only when expectedResourceVersion still
	// matches the durable row, returning ErrConflict otherwise.
	UpdateFile(ctx context.Context, f *File, expectedResourceVersion string) error
	DeleteFile(ctx context.Context, uid string) error
	DeleteFileWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error

	// UpdateFileStatus applies a partial status update.
	UpdateFileStatus(ctx context.Context, namespace, name string, patch FileStatusPatch) (*File, error)
}

// ProductStore persists Product resources.
type ProductStore interface {
	CreateProduct(ctx context.Context, p *Product) error
	GetProduct(ctx context.Context, uid string) (*Product, error)
	GetProductByName(ctx context.Context, namespace, name string) (*Product, error)
	// ListProducts requires a nonempty namespace name; a UID alone is insufficient.
	// An empty namespace returns ErrInvalidArgument.
	ListProducts(ctx context.Context, namespace string, page PageParams) (*PageResult[Product], error)
	// UpdateProduct replaces only the authorized snapshot. The expected version
	// must match the durable row and the replacement must advance it once.
	UpdateProduct(ctx context.Context, p *Product, expectedResourceVersion string) error
	// UpdateProductStatus applies a CAS patch to status and optional
	// controller-managed category owner references, without replacing author fields.
	UpdateProductStatus(ctx context.Context, namespace, name string, patch ProductStatusPatch) (*Product, error)
	DeleteProduct(ctx context.Context, uid string) error
	DeleteProductWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error
}

// ValidateProductMutationIdentity preserves the immutable Namespace incarnation
// and prevents one completed operation token from authorizing a second update.
func ValidateProductMutationIdentity(current, candidate *Product) error {
	if current == nil || candidate == nil {
		return ErrInvalidArgument
	}
	if current.UID != candidate.UID || current.Namespace != candidate.Namespace || current.NamespaceUID != candidate.NamespaceUID {
		return ErrConflict
	}
	if current.MutationOperationID != "" &&
		(candidate.MutationOperationID == "" || candidate.MutationOperationID == current.MutationOperationID) {
		return ErrConflict
	}
	return nil
}

// CategoryProductIndex is the materialized membership projection used by
// Category.products.  It is deliberately separate from ProductStore: callers
// must never implement this field by scanning products in a namespace.
// CategoryUIDs contains the resolved category and every resolved ancestor.
type CategoryProductIndex interface {
	ReplaceCategoryProductMembership(ctx context.Context, product *Product, categoryUIDs []string) error
	ListCategoryProducts(ctx context.Context, namespace, categoryUID string, page PageParams) (*PageResult[Product], error)
}

// ProductStatusPatch is a partial-merge update to a Product's status.
// Conditions is a full replacement only when non-nil.
type ProductStatusPatch struct {
	ResourceVersion     string
	ObservedGeneration  *int64
	LastAppliedRevision *string
	Conditions          []catalog.Condition
	Resolved            *catalog.ResolvedProductDefinition
	OwnerReferences     json.RawMessage // nil = unchanged; non-nil = controller-managed replacement
}

func ApplyProductStatusPatch(product *Product, patch ProductStatusPatch) error {
	if patch.ResourceVersion != product.ResourceVersion {
		return ErrConflict
	}
	var status catalog.ProductStatus
	if len(product.Status) > 0 {
		if err := json.Unmarshal(product.Status, &status); err != nil {
			return fmt.Errorf("datastore: unmarshal existing Product status: %w", err)
		}
	}
	if patch.ObservedGeneration != nil {
		status.ObservedGeneration = *patch.ObservedGeneration
	}
	if patch.LastAppliedRevision != nil {
		status.LastAppliedRevision = *patch.LastAppliedRevision
	}
	if patch.Conditions != nil {
		status.Conditions = patch.Conditions
	}
	if patch.Resolved != nil {
		status.Resolved = patch.Resolved
	}
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	product.Status = raw
	if patch.OwnerReferences != nil {
		product.OwnerReferences = append(json.RawMessage(nil), patch.OwnerReferences...)
	}
	AdvanceProductSystemVersion(product)
	return nil
}

// ProductLifecycleStore provides the compare-and-swap transitions used by
// foreground Product deletion. It is additive while the Scylla rollout lands;
// callers must require it before starting a terminating transition.
type ProductLifecycleStore interface {
	MarkProductTerminating(ctx context.Context, uid, expectedResourceVersion, finalizer string, deletionTimestamp time.Time) (*Product, error)
	CompleteProductDeletion(ctx context.Context, uid, expectedResourceVersion string) error
}

// CategoryTaxonomyStore persists CategoryTaxonomy resources.
type CategoryTaxonomyStore interface {
	CreateCategoryTaxonomy(ctx context.Context, c *CategoryTaxonomy) error
	GetCategoryTaxonomy(ctx context.Context, uid string) (*CategoryTaxonomy, error)
	GetCategoryTaxonomyByName(ctx context.Context, namespace, name string) (*CategoryTaxonomy, error)
	ListCategoryTaxonomies(ctx context.Context, namespace string, page PageParams) (*PageResult[CategoryTaxonomy], error)
	// UpdateCategoryTaxonomy has the same strict CAS contract as UpdateProduct.
	UpdateCategoryTaxonomy(ctx context.Context, c *CategoryTaxonomy, expectedResourceVersion string) error
	DeleteCategoryTaxonomy(ctx context.Context, uid string) error
	// UpdateCategoryTaxonomyStatus applies a partial-merge status-only
	// write, distinct from UpdateCategoryTaxonomy (which replaces the full
	// object). Returns the updated CategoryTaxonomy on success, ErrConflict
	// if patch.ResourceVersion does not match the current value, or
	// ErrNotFound if no resource matches namespace/name (spec 040 FR-009,
	// FR-010, FR-012; research.md R6).
	UpdateCategoryTaxonomyStatus(ctx context.Context, namespace, name string, patch CategoryTaxonomyStatusPatch) (*CategoryTaxonomy, error)
}

// ProductVariantStore persists ProductVariant resources.
type ProductVariantStore interface {
	CreateProductVariant(ctx context.Context, v *ProductVariant) error
	GetProductVariant(ctx context.Context, uid string) (*ProductVariant, error)
	GetProductVariantByName(ctx context.Context, namespace, name string) (*ProductVariant, error)
	GetProductVariantBySKU(ctx context.Context, namespace, sku string) (*ProductVariant, error)
	ListProductVariants(ctx context.Context, namespace string, page PageParams) (*PageResult[ProductVariant], error)
	ListProductVariantsByProductRef(ctx context.Context, namespace, productRefName string) ([]*ProductVariant, error)
	// UpdateProductVariant has the same strict CAS contract as UpdateProduct.
	UpdateProductVariant(ctx context.Context, v *ProductVariant, expectedResourceVersion string) error
	DeleteProductVariant(ctx context.Context, uid string) error
	DeleteProductVariantWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error
}

// ProductVariantLifecycleStore is required before activating lifecycle writers.
type ProductVariantLifecycleStore interface {
	MarkProductVariantTerminating(ctx context.Context, uid, expectedResourceVersion, finalizer string, at time.Time) (*ProductVariant, error)
	UpdateProductVariantStatus(ctx context.Context, namespace, name, exactUID string, patch ProductVariantStatusPatch) (*ProductVariant, error)
	CompleteProductVariantDeletion(ctx context.Context, uid, expectedResourceVersion string) error
}

// ProductVariantRetirementStore certifies exact-UID guarded removal and discovery
// closure. Source absence or an ordinary legacy deletion is not positive proof.
type ProductVariantRetirementStore interface {
	ReadProductVariantRetirement(ctx context.Context, namespace, uid string) (bool, error)
}

// ProductVariantMutationStore exposes private coordination, never authored input.
type ProductVariantMutationStore interface {
	GetProductVariantMutation(ctx context.Context, identity ProductVariantIdentity) (*ProductVariant, error)
	BeginProductVariantMutation(ctx context.Context, intent ProductVariantMutationIntent) (*ProductVariant, error)
	CommitProductVariantMutation(ctx context.Context, variant *ProductVariant, expectedResourceVersion, writeFence string) error
	AbortProductVariantMutation(ctx context.Context, identity ProductVariantIdentity, expectedResourceVersion, writeFence string) error
}

// ProductVariantSourceClosureStore revokes captured unstarted source permission.
// The caller must retain proved upstream ownership until closure completes;
// this capability alone does not authorize releasing that owner. False without
// error means the exact revocation was already observed, not a lost source CAS.
type ProductVariantSourceClosureStore interface {
	CloseProductVariantUnstartedMutation(ctx context.Context, closure ProductVariantUnstartedMutationClosure) (bool, error)
}

// The preparing owner must advance durably before acquiring any downstream
// coordination. Coordinating owners require full downstream cleanup, not the
// pre-source recovery path.
type ProductVariantNamespaceStore interface {
	ReserveProductVariantNamespaceOperation(ctx context.Context, request ProductVariantNamespaceRequest) (*ProductVariantNamespaceOperation, error)
	AdvanceProductVariantNamespaceOperation(ctx context.Context, operation ProductVariantNamespaceOperation) (*ProductVariantNamespaceOperation, error)
	// Consumes frozen source permission, not downstream publication authority.
	ReserveProductVariantNamespaceSource(ctx context.Context, operation ProductVariantNamespaceOperation, intent ProductVariantMutationIntent) (*ProductVariant, error)
	RecoverProductVariantNamespaceOperation(ctx context.Context, namespaceUID string, epoch int64, operationID string) error
}

// Discovery returns bounded scalar observations, not owner or absence proof.
type ProductVariantNamespaceDiscoveryStore interface {
	ListProductVariantNamespaceFences(ctx context.Context, shard, limit int, cursor string) (*ProductVariantNamespaceFencePage, error)
	GetProductVariantNamespaceOperation(ctx context.Context, namespaceUID string) (*ProductVariantNamespaceOperation, error)
}

type ProductVariantNamespaceRecoveryStore interface {
	RecoverProductVariantNamespaceFences(ctx context.Context, shard, limit int, cursor string) (*ProductVariantNamespaceFenceRecoveryPage, error)
}

// The upstream owner freezes this head before any downstream grant.
type ProductVariantRelationPermissionStore interface {
	CloseProductVariantUnstartedRelation(ctx context.Context, before *ProductVariantRelationHead) (*ProductVariantRelationHead, error)
}

// The upstream owner must persist this exact idle-clock permission before grant.
type ProductVariantSourceClockClosureStore interface {
	CloseProductVariantUnstartedSourceClock(ctx context.Context, permission ProductVariantSourceClockPermission) error
}

type ProductVariantTranslationTargetClosureStore interface {
	// The upstream owner persists this permission; target pending-work cleanup is separate.
	CloseProductVariantUnstartedTranslationTarget(ctx context.Context, permission ProductVariantTranslationTargetPermission) error
}

// This revokes only captured absent-slot INSERT permission. The upstream owner
// must persist the exact descriptor before granting and remain held until all
// downstream permissions close. Started claims require separate settlement.
type ProductVariantSKUClaimClosureStore interface {
	CloseProductVariantUnstartedSKUClaim(ctx context.Context, permission ProductVariantSKUClaimEvidence) (bool, error)
}

// Like SKU closure, this revokes only an exact unstarted permission and retains
// negative evidence; it does not release the enclosing lifecycle operation.
type ProductVariantCombinationClaimClosureStore interface {
	CloseProductVariantUnstartedCombinationClaim(ctx context.Context, permission ProductVariantCombinationClaimEvidence) (bool, error)
}

type ProductVariantNamespaceSKUClaimStore interface {
	FreezeProductVariantNamespaceSKUClaim(ctx context.Context, operation ProductVariantNamespaceOperation, sku string) (*ProductVariantNamespaceOperation, error)
	ReserveProductVariantNamespaceSKUClaim(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceCombinationClaimStore interface {
	FreezeProductVariantNamespaceCombinationClaim(ctx context.Context, operation ProductVariantNamespaceOperation) (*ProductVariantNamespaceOperation, error)
	ReserveProductVariantNamespaceCombinationClaim(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceCombinationClaimRecoveryStore interface {
	ProductVariantNamespaceSourceRecoveryStore
	CloseProductVariantNamespaceCombinationClaim(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceMutationStore interface {
	FreezeProductVariantNamespaceMutation(ctx context.Context, operation ProductVariantNamespaceOperation, intent ProductVariantMutationIntent) (*ProductVariantNamespaceOperation, error)
}

type ProductVariantNamespaceSourceClockStore interface {
	FreezeProductVariantNamespaceSourceClock(ctx context.Context, operation ProductVariantNamespaceOperation) (*ProductVariantNamespaceOperation, error)
	ReserveProductVariantNamespaceSourceClock(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceTargetStore interface {
	FreezeProductVariantNamespaceTarget(ctx context.Context, operation ProductVariantNamespaceOperation) (*ProductVariantNamespaceOperation, error)
}

type ProductVariantNamespaceTargetWriteStore interface {
	FreezeProductVariantNamespaceTargetWrite(ctx context.Context, operation ProductVariantNamespaceOperation, intent TranslationTargetWriteIntent) (*ProductVariantNamespaceOperation, error)
	ReserveProductVariantNamespaceTarget(ctx context.Context, operation ProductVariantNamespaceOperation) (*TranslationTargetFence, error)
}

type ProductVariantNamespaceTargetRecoveryStore interface {
	ProductVariantNamespaceSourceRecoveryStore
	CloseProductVariantNamespaceTarget(ctx context.Context, operation ProductVariantNamespaceOperation) error
	CompleteProductVariantNamespaceStatusTarget(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceTargetPendingRecoveryStore interface {
	ProductVariantNamespaceTargetRecoveryStore
	CloseProductVariantNamespaceTargetPending(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceTargetDiscoveryRecoveryStore interface {
	ProductVariantNamespaceTargetPendingRecoveryStore
	CloseProductVariantNamespaceTargetDiscovery(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceSourceClockRecoveryStore interface {
	ProductVariantNamespaceSourceRecoveryStore
	CloseProductVariantNamespaceSourceClock(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

// Source revocation does not certify other coordinating guards.
type ProductVariantNamespaceSourceRecoveryStore interface {
	AbortProductVariantNamespaceSource(ctx context.Context, operation ProductVariantNamespaceOperation) error
	// Closes only a proved committed STATUS source; downstream guards remain held.
	CloseProductVariantNamespaceStatusSource(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

// This closes the owned source/claim slice, not every coordinating guard.
type ProductVariantNamespaceSKUClaimRecoveryStore interface {
	ProductVariantNamespaceSourceRecoveryStore
	CloseProductVariantNamespaceSKUClaim(ctx context.Context, operation ProductVariantNamespaceOperation) error
}

type ProductVariantNamespaceRelationStore interface {
	FreezeProductVariantNamespaceRelation(ctx context.Context, operation ProductVariantNamespaceOperation, before *ProductVariantRelationHead) (*ProductVariantNamespaceOperation, error)
	ReserveProductVariantNamespaceRelation(ctx context.Context, operation ProductVariantNamespaceOperation, intent ProductVariantRelationIntent) (*ProductVariantRelationHead, error)
}

type ProductVariantNamespaceRelationRecoveryStore interface {
	CloseProductVariantNamespaceRelation(ctx context.Context, operation ProductVariantNamespaceOperation) (*ProductVariantRelationHead, error)
}

// ProductVariantRelationStore reads authority itself when binding or finishing;
// callers cannot supply a cached Variant as completion evidence.
type ProductVariantRelationStore interface {
	GetProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey) (*ProductVariantRelationHead, error)
	ReserveProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey, expectedEpoch uint64, intent ProductVariantRelationIntent) (*ProductVariantRelationHead, error)
	BindProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey, epoch uint64, operationID string) (*ProductVariantRelationHead, error)
	FinishProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey, epoch uint64, operationID string, committed bool) (*ProductVariantRelationHead, error)
}

// ProductVariantPageStore never falls back to whole-family hydration.
type ProductVariantPageStore interface {
	ListProductVariantMetadata(ctx context.Context, namespace string, page PageParams) (*ProductVariantMetadataPage, error)
	ListProductVariantsByParentName(ctx context.Context, namespace, parentName string, page PageParams) (*ProductVariantPage, error)
	ListProductVariantsByProductUID(ctx context.Context, namespace, productUID string, page PageParams) (*ProductVariantPage, error)
}

// CollectionStore persists Collection resources and product selector queries.
type CollectionStore interface {
	CreateCollection(ctx context.Context, c *Collection) error
	GetCollection(ctx context.Context, uid string) (*Collection, error)
	GetCollectionByName(ctx context.Context, namespace, name string) (*Collection, error)
	ListCollections(ctx context.Context, namespace string, page PageParams) (*PageResult[Collection], error)
	// UpdateCollection has the same strict CAS contract as UpdateProduct.
	UpdateCollection(ctx context.Context, c *Collection, expectedResourceVersion string) error
	DeleteCollection(ctx context.Context, uid string) error
	DeleteCollectionWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error
	ListProductsByLabelSelector(ctx context.Context, namespace string, selector catalog.LabelSelector) ([]*Product, error)
}

// NamespaceStore persists Namespace resources.
type NamespaceStore interface {
	// CreateNamespace assigns a creation timestamp when omitted, while
	// preserving an explicitly supplied timestamp.
	CreateNamespace(ctx context.Context, ns *Namespace) error
	GetNamespace(ctx context.Context, uid string) (*Namespace, error)
	GetNamespaceByName(ctx context.Context, name string) (*Namespace, error)
	ListNamespaces(ctx context.Context, page PageParams) (*PageResult[Namespace], error)
	UpdateNamespace(ctx context.Context, ns *Namespace, expectedResourceVersion string) error
	// MarkNamespaceDeletion checks the deletion-specific blockers (allowing
	// one empty provisioned system repository) and fences repository creation
	// across the transition. Catalog admissions participate in the child fence.
	MarkNamespaceDeletion(ctx context.Context, ns *Namespace, expectedResourceVersion string) error
	DeleteNamespace(ctx context.Context, uid string) error
	// DeleteNamespaceWithResourceVersion completes only a terminating Namespace
	// with no repositories and no finalizers owned by another controller.
	DeleteNamespaceWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error
	// HasRepositories reports whether at least one Repository record
	// currently belongs to namespace. Used by DeleteNamespace to
	// enforce FR-001 (reject deletion while repositories remain). Must be
	// an existence check (LIMIT 1 / equivalent), not a full count.
	HasRepositories(ctx context.Context, namespace string) (bool, error)
}

// RepositoryStore persists Repository resources. Repository routing is kept
// separate because it is the (namespace, name) <-> repository identity relation,
// rather than Namespace lifecycle state.
type RepositoryStore interface {
	CreateRepository(ctx context.Context, r *Repository) error
	// CreateRepositoryInActiveNamespace atomically or conditionally proves the
	// owning Namespace is active before the repository can commit.
	CreateRepositoryInActiveNamespace(ctx context.Context, r *Repository) error
	GetRepository(ctx context.Context, uid string) (*Repository, error)
	ListRepositoriesByNamespace(ctx context.Context, namespace string, page PageParams) (*PageResult[Repository], error)
	// UpdateRepository replaces a repository only when its persisted
	// resourceVersion matches expectedResourceVersion. It returns ErrConflict
	// when another writer has advanced the record since it was read.
	UpdateRepository(ctx context.Context, r *Repository, expectedResourceVersion string) error
	DeleteRepository(ctx context.Context, uid string) error
	// HasCatalogResources reports whether at least one Product,
	// ProductVariant, CategoryTaxonomy, or Collection record currently has
	// RepositoryID == repositoryID. Used by DeleteRepository to enforce FR-004
	// (reject deletion while catalog resources remain). Must be an
	// existence check (LIMIT 1 / equivalent), not a full count.
	HasCatalogResources(ctx context.Context, repositoryID string) (bool, error)
}

// RepositoryRoutingStore resolves and maintains the repository routing relation.
type RepositoryRoutingStore interface {
	CreateNamespaceMapping(ctx context.Context, m *NamespaceMapping) error
	LookupRepository(ctx context.Context, namespace, name string) (*NamespaceMapping, error)
	LookupNamespaceByRepoID(ctx context.Context, repositoryID string) (*NamespaceMapping, error)
	RenameRepository(ctx context.Context, namespace, oldName, newName string) error
	DeleteNamespaceMapping(ctx context.Context, namespace, name string) error
}

// ServiceAccountStore persists non-human ServiceAccount identities.
type ServiceAccountStore interface {
	CreateServiceAccount(ctx context.Context, sa *ServiceAccount) error
	GetServiceAccountByUID(ctx context.Context, uid string) (*ServiceAccount, error)
	GetServiceAccountBySubject(ctx context.Context, name string) (*ServiceAccount, error)
	ListServiceAccounts(ctx context.Context, page PageParams) (*PageResult[ServiceAccount], error)
	// UpdateServiceAccountKeys adds/removes public keys and advances
	// Generation; fails with ErrConflict if expectedResourceVersion is stale
	// (optimistic concurrency, matching UpdateFile/UpdateRepository's
	// existing contract).
	UpdateServiceAccountKeys(ctx context.Context, uid string, add []ServiceAccountPublicKey, removeKeyIDs []string, expectedResourceVersion string) (*ServiceAccount, error)
	// SetServiceAccountDisabled toggles Disabled without touching PublicKeys
	// or Generation.
	SetServiceAccountDisabled(ctx context.Context, uid string, disabled bool) error
	DeleteServiceAccount(ctx context.Context, uid string) error
	// TryConsumeServiceAccountAssertion atomically records an assertion JTI
	// digest until expiresAt. It returns true exactly once for a digest and
	// false on every replay before expiry.
	TryConsumeServiceAccountAssertion(ctx context.Context, jtiDigest string, expiresAt time.Time) (bool, error)
}

// Closer releases backend resources.
type Closer interface {
	Close() error
}

// Datastore is the aggregate persistence contract used only for backend
// construction and application wiring. Consumers should depend on the smallest
// focused contract above.
//
// All implementations must be safe for concurrent use. The abstraction never
// retries or reconnects internally; storage errors are propagated immediately.
type Datastore interface {
	FileStore
	ProductStore
	CategoryTaxonomyStore
	ProductVariantStore
	CollectionStore
	NamespaceStore
	RepositoryStore
	RepositoryRoutingStore
	ServiceAccountStore
	Closer
}
