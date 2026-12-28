// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
)

// InstrumentedDatastore wraps any Datastore with per-operation OpenTelemetry
// metrics (latency histogram, error counter) and structured zap error logs.
// Variant calls share a bounded API operation budget; native providers also
// share that admission with their direct claim primitives.
type InstrumentedDatastore struct {
	next              Datastore
	backend           string
	log               *zap.Logger
	metrics           *datastoreMetrics
	variantOperations *ProductVariantOperationBudget
}

// NewInstrumentedDatastore returns a Datastore that records metrics and logs
// errors for every operation on next. Metrics are recorded through the shared SDK meter provider.
func NewInstrumentedDatastore(next Datastore, backend string, log *zap.Logger) Datastore {
	return NewInstrumentedDatastoreWithMeter(next, backend, log, otel.Meter("gitstore/datastore"))
}

// NewInstrumentedDatastoreWithMeter is like NewInstrumentedDatastore but
// uses an explicit meter, enabling isolated SDK providers in tests.
func NewInstrumentedDatastoreWithMeter(next Datastore, backend string, log *zap.Logger, meter metric.Meter) Datastore {
	var budget *ProductVariantOperationBudget
	if provider, ok := next.(ProductVariantOperationBudgetProvider); ok {
		budget = provider.ProductVariantOperationBudget()
	}
	if budget == nil {
		budget = &ProductVariantOperationBudget{}
	}
	return &InstrumentedDatastore{next: next, backend: backend, log: log, metrics: newMetrics(meter),
		variantOperations: budget}
}

func (d *InstrumentedDatastore) ProductVariantOperationBudget() *ProductVariantOperationBudget {
	return d.variantOperations
}

func (d *InstrumentedDatastore) observe(op string, start time.Time, err error) {
	elapsed := time.Since(start)
	d.metrics.duration.Record(context.Background(), elapsed.Seconds(), metric.WithAttributes(attribute.String("operation", op), attribute.String("backend", d.backend)))
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return
		}
		d.metrics.errors.Add(context.Background(), 1, metric.WithAttributes(attribute.String("operation", op), attribute.String("backend", d.backend)))
		var repair *RepairRequiredError
		if errors.As(err, &repair) {
			kind := repair.Step.ResourceKind
			projection := repair.Step.Projection
			operation := repair.Step.Operation
			d.metrics.projectionFailures.Add(context.Background(), 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("backend", d.backend), attribute.String("resource_kind", kind), attribute.String("projection", projection)))
			d.metrics.compensationAttempts.Add(context.Background(), 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("backend", d.backend), attribute.String("resource_kind", kind), attribute.String("projection", projection)))
			if repair.Compensation != nil {
				d.metrics.compensationFailures.Add(context.Background(), 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("backend", d.backend), attribute.String("resource_kind", kind), attribute.String("projection", projection)))
			}
		}
		if repair == nil && errors.Is(err, ErrConflict) {
			// Optimistic-concurrency conflicts are expected and retried by callers.
			d.log.Debug("datastore operation conflicted",
				zap.String("operation", op),
				zap.String("backend", d.backend),
				zap.Error(err),
				zap.Int64("duration_ms", elapsed.Milliseconds()),
			)
			return
		}
		d.log.Error("datastore operation failed",
			zap.String("operation", op),
			zap.String("backend", d.backend),
			zap.Error(err),
			zap.Int64("duration_ms", elapsed.Milliseconds()),
		)
	}
}

func (d *InstrumentedDatastore) observeFinding(finding ProjectionFinding) {
	d.metrics.findings.Add(context.Background(), 1, metric.WithAttributes(attribute.String("operation", finding.Operation), attribute.String("backend", d.backend), attribute.String("resource_kind", finding.ResourceKind), attribute.String("projection", finding.Projection), attribute.String("finding_type", string(finding.Type))))
	d.log.Warn("datastore projection inconsistency",
		zap.String("operation", finding.Operation),
		zap.String("backend", d.backend),
		zap.String("resource_kind", finding.ResourceKind),
		zap.String("resource_uid", finding.ResourceUID),
		zap.String("projection", finding.Projection),
		zap.String("lookup_key", finding.LookupKey),
		zap.String("finding_type", string(finding.Type)),
	)
}

func (d *InstrumentedDatastore) GetProductVariantMutation(ctx context.Context, identity ProductVariantIdentity) (result *ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("GetProductVariantMutation", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantMutationStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant mutations", ErrProjectionNotReady)
	}
	return store.GetProductVariantMutation(d.withFindingObserver(ctx), identity)
}

func (d *InstrumentedDatastore) BeginProductVariantMutation(ctx context.Context, intent ProductVariantMutationIntent) (result *ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("BeginProductVariantMutation", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantMutationStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant mutations", ErrProjectionNotReady)
	}
	return store.BeginProductVariantMutation(d.withFindingObserver(ctx), intent)
}

func (d *InstrumentedDatastore) CommitProductVariantMutation(ctx context.Context, variant *ProductVariant, expectedVersion, fence string) (err error) {
	start := time.Now()
	defer func() { d.observe("CommitProductVariantMutation", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return err
	}
	defer release()
	store, ok := d.next.(ProductVariantMutationStore)
	if !ok {
		return fmt.Errorf("%w: backend does not support ProductVariant mutations", ErrProjectionNotReady)
	}
	return store.CommitProductVariantMutation(d.withFindingObserver(ctx), variant, expectedVersion, fence)
}

func (d *InstrumentedDatastore) AbortProductVariantMutation(ctx context.Context, identity ProductVariantIdentity, expectedVersion, fence string) (err error) {
	start := time.Now()
	defer func() { d.observe("AbortProductVariantMutation", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return err
	}
	defer release()
	store, ok := d.next.(ProductVariantMutationStore)
	if !ok {
		return fmt.Errorf("%w: backend does not support ProductVariant mutations", ErrProjectionNotReady)
	}
	return store.AbortProductVariantMutation(d.withFindingObserver(ctx), identity, expectedVersion, fence)
}

func (d *InstrumentedDatastore) MarkProductVariantTerminating(ctx context.Context, uid, expectedVersion, finalizer string, at time.Time) (result *ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("MarkProductVariantTerminating", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantLifecycleStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant lifecycle", ErrProjectionNotReady)
	}
	return store.MarkProductVariantTerminating(d.withFindingObserver(ctx), uid, expectedVersion, finalizer, at)
}

func (d *InstrumentedDatastore) UpdateProductVariantStatus(ctx context.Context, namespace, name, exactUID string, patch ProductVariantStatusPatch) (result *ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("UpdateProductVariantStatus", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantLifecycleStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant lifecycle", ErrProjectionNotReady)
	}
	return store.UpdateProductVariantStatus(d.withFindingObserver(ctx), namespace, name, exactUID, patch)
}

func (d *InstrumentedDatastore) ReadProductVariantParentPageStatus(ctx context.Context, requests []ProductVariantParentReadRequest) (result []ProductVariantParentReadResult, err error) {
	start := time.Now()
	defer func() { d.observe("ReadProductVariantParentPageStatus", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantParentReadTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := ValidateProductVariantParentPageReadRequests(requests); err != nil {
		return nil, err
	}
	store, ok := d.next.(ProductVariantParentPageReadStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant parent page proof", ErrProjectionNotReady)
	}
	return store.ReadProductVariantParentPageStatus(d.withFindingObserver(ctx), requests)
}

func (d *InstrumentedDatastore) ReadProductVariantParentStatus(ctx context.Context, request ProductVariantParentReadRequest) (result ProductVariantParentReadResult, err error) {
	start := time.Now()
	defer func() { d.observe("ReadProductVariantParentStatus", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantParentReadTimeout)
	if err != nil {
		return result, err
	}
	defer release()
	store, ok := d.next.(ProductVariantParentReadStore)
	if !ok {
		return result, fmt.Errorf("%w: backend does not support guarded ProductVariant parent reads", ErrProjectionNotReady)
	}
	return store.ReadProductVariantParentStatus(d.withFindingObserver(ctx), request)
}

func (d *InstrumentedDatastore) CompleteProductVariantDeletion(ctx context.Context, uid, expectedVersion string) (err error) {
	start := time.Now()
	defer func() { d.observe("CompleteProductVariantDeletion", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return err
	}
	defer release()
	store, ok := d.next.(ProductVariantLifecycleStore)
	if !ok {
		return fmt.Errorf("%w: backend does not support ProductVariant lifecycle", ErrProjectionNotReady)
	}
	return store.CompleteProductVariantDeletion(d.withFindingObserver(ctx), uid, expectedVersion)
}

func (d *InstrumentedDatastore) ReadProductVariantRetirement(ctx context.Context, namespace, uid string) (proved bool, err error) {
	start := time.Now()
	defer func() { d.observe("ReadProductVariantRetirement", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return false, err
	}
	defer release()
	store, ok := d.next.(ProductVariantRetirementStore)
	if !ok {
		return false, fmt.Errorf("%w: backend does not support ProductVariant retirement proof", ErrProjectionNotReady)
	}
	return store.ReadProductVariantRetirement(d.withFindingObserver(ctx), namespace, uid)
}

func (d *InstrumentedDatastore) GetProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey) (result *ProductVariantRelationHead, err error) {
	start := time.Now()
	defer func() { d.observe("GetProductVariantRelationHead", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantRelationStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant relations", ErrProjectionNotReady)
	}
	return store.GetProductVariantRelationHead(d.withFindingObserver(ctx), key)
}

func (d *InstrumentedDatastore) ReserveProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey, epoch uint64, intent ProductVariantRelationIntent) (result *ProductVariantRelationHead, err error) {
	start := time.Now()
	defer func() { d.observe("ReserveProductVariantRelationHead", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantRelationStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant relations", ErrProjectionNotReady)
	}
	return store.ReserveProductVariantRelationHead(d.withFindingObserver(ctx), key, epoch, intent)
}

func (d *InstrumentedDatastore) BindProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey, epoch uint64, operationID string) (result *ProductVariantRelationHead, err error) {
	start := time.Now()
	defer func() { d.observe("BindProductVariantRelationHead", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantRelationStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant relations", ErrProjectionNotReady)
	}
	return store.BindProductVariantRelationHead(d.withFindingObserver(ctx), key, epoch, operationID)
}

func (d *InstrumentedDatastore) FinishProductVariantRelationHead(ctx context.Context, key ProductVariantRelationKey, epoch uint64, operationID string, committed bool) (result *ProductVariantRelationHead, err error) {
	start := time.Now()
	defer func() { d.observe("FinishProductVariantRelationHead", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantRelationStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant relations", ErrProjectionNotReady)
	}
	return store.FinishProductVariantRelationHead(d.withFindingObserver(ctx), key, epoch, operationID, committed)
}

func (d *InstrumentedDatastore) ListProductVariantMetadata(ctx context.Context, namespace string, page PageParams) (result *ProductVariantMetadataPage, err error) {
	start := time.Now()
	defer func() { d.observe("ListProductVariantMetadata", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantPageStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant pages", ErrProjectionNotReady)
	}
	return store.ListProductVariantMetadata(d.withFindingObserver(ctx), namespace, page)
}

func (d *InstrumentedDatastore) ListProductVariantsByParentName(ctx context.Context, namespace, parentName string, page PageParams) (result *ProductVariantPage, err error) {
	start := time.Now()
	defer func() { d.observe("ListProductVariantsByParentName", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantPageStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant pages", ErrProjectionNotReady)
	}
	return store.ListProductVariantsByParentName(d.withFindingObserver(ctx), namespace, parentName, page)
}

func (d *InstrumentedDatastore) ListProductVariantsByProductUID(ctx context.Context, namespace, productUID string, page PageParams) (result *ProductVariantPage, err error) {
	start := time.Now()
	defer func() { d.observe("ListProductVariantsByProductUID", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	store, ok := d.next.(ProductVariantPageStore)
	if !ok {
		return nil, fmt.Errorf("%w: backend does not support ProductVariant pages", ErrProjectionNotReady)
	}
	return store.ListProductVariantsByProductUID(d.withFindingObserver(ctx), namespace, productUID, page)
}

func (d *InstrumentedDatastore) withFindingObserver(ctx context.Context) context.Context {
	return WithProjectionFindingObserver(ctx, d.observeFinding)
}

// ── Product ────────────────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateProduct(ctx context.Context, p *Product) error {
	start := time.Now()
	err := d.next.CreateProduct(d.withFindingObserver(ctx), p)
	d.observe("CreateProduct", start, err)
	return err
}

func (d *InstrumentedDatastore) GetProduct(ctx context.Context, id string) (*Product, error) {
	start := time.Now()
	v, err := d.next.GetProduct(d.withFindingObserver(ctx), id)
	d.observe("GetProduct", start, err)
	return v, err
}

func (d *InstrumentedDatastore) GetProductByName(ctx context.Context, namespace, name string) (*Product, error) {
	start := time.Now()
	v, err := d.next.GetProductByName(d.withFindingObserver(ctx), namespace, name)
	d.observe("GetProductByName", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListProducts(ctx context.Context, namespace string, params PageParams) (*PageResult[Product], error) {
	start := time.Now()
	v, err := d.next.ListProducts(d.withFindingObserver(ctx), namespace, params)
	d.observe("ListProducts", start, err)
	return v, err
}

func (d *InstrumentedDatastore) UpdateProduct(ctx context.Context, p *Product, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.UpdateProduct(d.withFindingObserver(ctx), p, expectedResourceVersion)
	d.observe("UpdateProduct", start, err)
	return err
}

func (d *InstrumentedDatastore) UpdateProductStatus(ctx context.Context, namespace, name string, patch ProductStatusPatch) (*Product, error) {
	start := time.Now()
	p, err := d.next.UpdateProductStatus(d.withFindingObserver(ctx), namespace, name, patch)
	d.observe("UpdateProductStatus", start, err)
	return p, err
}

func (d *InstrumentedDatastore) DeleteProduct(ctx context.Context, id string) error {
	start := time.Now()
	err := d.next.DeleteProduct(d.withFindingObserver(ctx), id)
	d.observe("DeleteProduct", start, err)
	return err
}

func (d *InstrumentedDatastore) DeleteProductWithResourceVersion(ctx context.Context, id, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.DeleteProductWithResourceVersion(d.withFindingObserver(ctx), id, expectedResourceVersion)
	d.observe("DeleteProductWithResourceVersion", start, err)
	return err
}

// MarkProductTerminating and CompleteProductDeletion are deliberately
// forwarded by the instrumentation decorator. Production wiring wraps the
// Scylla backend before it reaches CatalogService; omitting these additive
// lifecycle capabilities made a healthy backend appear unsupported only on
// the Git-backed deletion path.
func (d *InstrumentedDatastore) MarkProductTerminating(ctx context.Context, uid, expectedResourceVersion, finalizer string, deletionTimestamp time.Time) (*Product, error) {
	start := time.Now()
	lifecycle, ok := d.next.(ProductLifecycleStore)
	if !ok {
		err := fmt.Errorf("product lifecycle datastore is unavailable")
		d.observe("MarkProductTerminating", start, err)
		return nil, err
	}
	product, err := lifecycle.MarkProductTerminating(d.withFindingObserver(ctx), uid, expectedResourceVersion, finalizer, deletionTimestamp)
	d.observe("MarkProductTerminating", start, err)
	return product, err
}

func (d *InstrumentedDatastore) CompleteProductDeletion(ctx context.Context, uid, expectedResourceVersion string) error {
	start := time.Now()
	lifecycle, ok := d.next.(ProductLifecycleStore)
	if !ok {
		err := fmt.Errorf("product lifecycle datastore is unavailable")
		d.observe("CompleteProductDeletion", start, err)
		return err
	}
	err := lifecycle.CompleteProductDeletion(d.withFindingObserver(ctx), uid, expectedResourceVersion)
	d.observe("CompleteProductDeletion", start, err)
	return err
}

func (d *InstrumentedDatastore) CreateFile(ctx context.Context, f *File) error {
	start := time.Now()
	err := d.next.CreateFile(d.withFindingObserver(ctx), f)
	d.observe("CreateFile", start, err)
	return err
}
func (d *InstrumentedDatastore) GetFile(ctx context.Context, id string) (*File, error) {
	start := time.Now()
	v, err := d.next.GetFile(d.withFindingObserver(ctx), id)
	d.observe("GetFile", start, err)
	return v, err
}
func (d *InstrumentedDatastore) GetFileByName(ctx context.Context, namespace, name string) (*File, error) {
	start := time.Now()
	v, err := d.next.GetFileByName(d.withFindingObserver(ctx), namespace, name)
	d.observe("GetFileByName", start, err)
	return v, err
}
func (d *InstrumentedDatastore) ListFiles(ctx context.Context, namespace string, p PageParams) (*PageResult[File], error) {
	start := time.Now()
	v, err := d.next.ListFiles(d.withFindingObserver(ctx), namespace, p)
	d.observe("ListFiles", start, err)
	return v, err
}
func (d *InstrumentedDatastore) UpdateFile(ctx context.Context, f *File, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.UpdateFile(d.withFindingObserver(ctx), f, expectedResourceVersion)
	d.observe("UpdateFile", start, err)
	return err
}
func (d *InstrumentedDatastore) DeleteFile(ctx context.Context, id string) error {
	start := time.Now()
	err := d.next.DeleteFile(d.withFindingObserver(ctx), id)
	d.observe("DeleteFile", start, err)
	return err
}
func (d *InstrumentedDatastore) DeleteFileWithResourceVersion(ctx context.Context, id, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.DeleteFileWithResourceVersion(d.withFindingObserver(ctx), id, expectedResourceVersion)
	d.observe("DeleteFileWithResourceVersion", start, err)
	return err
}
func (d *InstrumentedDatastore) UpdateFileStatus(ctx context.Context, namespace, name string, p FileStatusPatch) (*File, error) {
	start := time.Now()
	v, err := d.next.UpdateFileStatus(d.withFindingObserver(ctx), namespace, name, p)
	d.observe("UpdateFileStatus", start, err)
	return v, err
}

// ── CategoryTaxonomy ───────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateCategoryTaxonomy(ctx context.Context, c *CategoryTaxonomy) error {
	start := time.Now()
	err := d.next.CreateCategoryTaxonomy(d.withFindingObserver(ctx), c)
	d.observe("CreateCategoryTaxonomy", start, err)
	return err
}

func (d *InstrumentedDatastore) GetCategoryTaxonomy(ctx context.Context, uid string) (*CategoryTaxonomy, error) {
	start := time.Now()
	v, err := d.next.GetCategoryTaxonomy(d.withFindingObserver(ctx), uid)
	d.observe("GetCategoryTaxonomy", start, err)
	return v, err
}

func (d *InstrumentedDatastore) GetCategoryTaxonomyByName(ctx context.Context, namespace, name string) (*CategoryTaxonomy, error) {
	start := time.Now()
	v, err := d.next.GetCategoryTaxonomyByName(d.withFindingObserver(ctx), namespace, name)
	d.observe("GetCategoryTaxonomyByName", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListCategoryTaxonomies(ctx context.Context, namespace string, params PageParams) (*PageResult[CategoryTaxonomy], error) {
	start := time.Now()
	v, err := d.next.ListCategoryTaxonomies(d.withFindingObserver(ctx), namespace, params)
	d.observe("ListCategoryTaxonomies", start, err)
	return v, err
}

func (d *InstrumentedDatastore) UpdateCategoryTaxonomy(ctx context.Context, c *CategoryTaxonomy, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.UpdateCategoryTaxonomy(d.withFindingObserver(ctx), c, expectedResourceVersion)
	d.observe("UpdateCategoryTaxonomy", start, err)
	return err
}

func (d *InstrumentedDatastore) UpdateCategoryTaxonomyStatus(ctx context.Context, namespace, name string, patch CategoryTaxonomyStatusPatch) (*CategoryTaxonomy, error) {
	start := time.Now()
	c, err := d.next.UpdateCategoryTaxonomyStatus(d.withFindingObserver(ctx), namespace, name, patch)
	d.observe("UpdateCategoryTaxonomyStatus", start, err)
	return c, err
}

func (d *InstrumentedDatastore) DeleteCategoryTaxonomy(ctx context.Context, uid string) error {
	start := time.Now()
	err := d.next.DeleteCategoryTaxonomy(d.withFindingObserver(ctx), uid)
	d.observe("DeleteCategoryTaxonomy", start, err)
	return err
}

// ── ProductVariant ────────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateProductVariant(ctx context.Context, v *ProductVariant) (err error) {
	start := time.Now()
	defer func() { d.observe("CreateProductVariant", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return err
	}
	defer release()
	return d.next.CreateProductVariant(d.withFindingObserver(ctx), v)
}

func (d *InstrumentedDatastore) GetProductVariant(ctx context.Context, uid string) (result *ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("GetProductVariant", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	return d.next.GetProductVariant(d.withFindingObserver(ctx), uid)
}

func (d *InstrumentedDatastore) GetProductVariantByName(ctx context.Context, namespace, name string) (result *ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("GetProductVariantByName", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	return d.next.GetProductVariantByName(d.withFindingObserver(ctx), namespace, name)
}

func (d *InstrumentedDatastore) GetProductVariantBySKU(ctx context.Context, namespace, sku string) (result *ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("GetProductVariantBySKU", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	return d.next.GetProductVariantBySKU(d.withFindingObserver(ctx), namespace, sku)
}

func (d *InstrumentedDatastore) ListProductVariants(ctx context.Context, namespace string, params PageParams) (result *PageResult[ProductVariant], err error) {
	start := time.Now()
	defer func() { d.observe("ListProductVariants", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	return d.next.ListProductVariants(d.withFindingObserver(ctx), namespace, params)
}

func (d *InstrumentedDatastore) ListProductVariantsByProductRef(ctx context.Context, namespace, productRefName string) (result []*ProductVariant, err error) {
	start := time.Now()
	defer func() { d.observe("ListProductVariantsByProductRef", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	return d.next.ListProductVariantsByProductRef(d.withFindingObserver(ctx), namespace, productRefName)
}

func (d *InstrumentedDatastore) UpdateProductVariant(ctx context.Context, v *ProductVariant, expectedResourceVersion string) (err error) {
	start := time.Now()
	defer func() { d.observe("UpdateProductVariant", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return err
	}
	defer release()
	return d.next.UpdateProductVariant(d.withFindingObserver(ctx), v, expectedResourceVersion)
}

func (d *InstrumentedDatastore) DeleteProductVariant(ctx context.Context, uid string) (err error) {
	start := time.Now()
	defer func() { d.observe("DeleteProductVariant", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return err
	}
	defer release()
	return d.next.DeleteProductVariant(d.withFindingObserver(ctx), uid)
}

func (d *InstrumentedDatastore) DeleteProductVariantWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) (err error) {
	start := time.Now()
	defer func() { d.observe("DeleteProductVariantWithResourceVersion", start, err) }()
	ctx, release, err := d.beginProductVariantOperation(ctx, productVariantOperationTimeout)
	if err != nil {
		return err
	}
	defer release()
	return d.next.DeleteProductVariantWithResourceVersion(d.withFindingObserver(ctx), uid, expectedResourceVersion)
}

// ── Collection ─────────────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateCollection(ctx context.Context, c *Collection) error {
	start := time.Now()
	err := d.next.CreateCollection(d.withFindingObserver(ctx), c)
	d.observe("CreateCollection", start, err)
	return err
}

func (d *InstrumentedDatastore) GetCollection(ctx context.Context, uid string) (*Collection, error) {
	start := time.Now()
	v, err := d.next.GetCollection(d.withFindingObserver(ctx), uid)
	d.observe("GetCollection", start, err)
	return v, err
}

func (d *InstrumentedDatastore) GetCollectionByName(ctx context.Context, namespace, name string) (*Collection, error) {
	start := time.Now()
	v, err := d.next.GetCollectionByName(d.withFindingObserver(ctx), namespace, name)
	d.observe("GetCollectionByName", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListCollections(ctx context.Context, namespace string, params PageParams) (*PageResult[Collection], error) {
	start := time.Now()
	v, err := d.next.ListCollections(d.withFindingObserver(ctx), namespace, params)
	d.observe("ListCollections", start, err)
	return v, err
}

func (d *InstrumentedDatastore) UpdateCollection(ctx context.Context, c *Collection, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.UpdateCollection(d.withFindingObserver(ctx), c, expectedResourceVersion)
	d.observe("UpdateCollection", start, err)
	return err
}

func (d *InstrumentedDatastore) UpdateCollectionStatus(ctx context.Context, namespace, name string, patch CollectionStatusPatch) (*Collection, error) {
	start := time.Now()
	c, err := d.next.UpdateCollectionStatus(d.withFindingObserver(ctx), namespace, name, patch)
	d.observe("UpdateCollectionStatus", start, err)
	return c, err
}

func (d *InstrumentedDatastore) DeleteCollection(ctx context.Context, uid string) error {
	start := time.Now()
	err := d.next.DeleteCollection(d.withFindingObserver(ctx), uid)
	d.observe("DeleteCollection", start, err)
	return err
}

func (d *InstrumentedDatastore) DeleteCollectionWithResourceVersion(ctx context.Context, uid, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.DeleteCollectionWithResourceVersion(d.withFindingObserver(ctx), uid, expectedResourceVersion)
	d.observe("DeleteCollectionWithResourceVersion", start, err)
	return err
}

func (d *InstrumentedDatastore) ListProductsByLabelSelector(ctx context.Context, namespace string, selector catalog.LabelSelector) ([]*Product, error) {
	start := time.Now()
	v, err := d.next.ListProductsByLabelSelector(d.withFindingObserver(ctx), namespace, selector)
	d.observe("ListProductsByLabelSelector", start, err)
	return v, err
}

// ── Namespace ─────────────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateNamespace(ctx context.Context, ns *Namespace) error {
	start := time.Now()
	err := d.next.CreateNamespace(d.withFindingObserver(ctx), ns)
	d.observe("CreateNamespace", start, err)
	return err
}

func (d *InstrumentedDatastore) GetNamespace(ctx context.Context, id string) (*Namespace, error) {
	start := time.Now()
	v, err := d.next.GetNamespace(d.withFindingObserver(ctx), id)
	d.observe("GetNamespace", start, err)
	return v, err
}

func (d *InstrumentedDatastore) GetNamespaceByName(ctx context.Context, name string) (*Namespace, error) {
	start := time.Now()
	v, err := d.next.GetNamespaceByName(d.withFindingObserver(ctx), name)
	d.observe("GetNamespaceByName", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListNamespaces(ctx context.Context, params PageParams) (*PageResult[Namespace], error) {
	start := time.Now()
	v, err := d.next.ListNamespaces(d.withFindingObserver(ctx), params)
	d.observe("ListNamespaces", start, err)
	return v, err
}

func (d *InstrumentedDatastore) UpdateNamespace(ctx context.Context, ns *Namespace, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.UpdateNamespace(d.withFindingObserver(ctx), ns, expectedResourceVersion)
	d.observe("UpdateNamespace", start, err)
	return err
}

func (d *InstrumentedDatastore) MarkNamespaceDeletion(ctx context.Context, ns *Namespace, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.MarkNamespaceDeletion(d.withFindingObserver(ctx), ns, expectedResourceVersion)
	d.observe("MarkNamespaceDeletion", start, err)
	return err
}

func (d *InstrumentedDatastore) DeleteNamespace(ctx context.Context, id string) error {
	start := time.Now()
	err := d.next.DeleteNamespace(d.withFindingObserver(ctx), id)
	d.observe("DeleteNamespace", start, err)
	return err
}

func (d *InstrumentedDatastore) DeleteNamespaceWithResourceVersion(ctx context.Context, id, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.DeleteNamespaceWithResourceVersion(d.withFindingObserver(ctx), id, expectedResourceVersion)
	d.observe("DeleteNamespaceWithResourceVersion", start, err)
	return err
}

func (d *InstrumentedDatastore) HasRepositories(ctx context.Context, namespaceID string) (bool, error) {
	start := time.Now()
	v, err := d.next.HasRepositories(d.withFindingObserver(ctx), namespaceID)
	d.observe("HasRepositories", start, err)
	return v, err
}

// ── Repository ────────────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateRepository(ctx context.Context, r *Repository) error {
	start := time.Now()
	err := d.next.CreateRepository(d.withFindingObserver(ctx), r)
	d.observe("CreateRepository", start, err)
	return err
}

func (d *InstrumentedDatastore) CreateRepositoryInActiveNamespace(ctx context.Context, r *Repository) error {
	start := time.Now()
	err := d.next.CreateRepositoryInActiveNamespace(d.withFindingObserver(ctx), r)
	d.observe("CreateRepositoryInActiveNamespace", start, err)
	return err
}

func (d *InstrumentedDatastore) GetRepository(ctx context.Context, id string) (*Repository, error) {
	start := time.Now()
	v, err := d.next.GetRepository(d.withFindingObserver(ctx), id)
	d.observe("GetRepository", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListRepositoriesByNamespace(ctx context.Context, namespaceID string, params PageParams) (*PageResult[Repository], error) {
	start := time.Now()
	v, err := d.next.ListRepositoriesByNamespace(d.withFindingObserver(ctx), namespaceID, params)
	d.observe("ListRepositoriesByNamespace", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListRepositories(ctx context.Context, params PageParams) (*PageResult[Repository], error) {
	start := time.Now()
	lister, ok := d.next.(GlobalRepositoryLister)
	if !ok {
		err := fmt.Errorf("%w: backend does not support global repository listing", ErrInvalidArgument)
		d.observe("ListRepositories", start, err)
		return nil, err
	}
	v, err := lister.ListRepositories(d.withFindingObserver(ctx), params)
	d.observe("ListRepositories", start, err)
	return v, err
}

func (d *InstrumentedDatastore) UpdateRepository(ctx context.Context, r *Repository, expectedResourceVersion string) error {
	start := time.Now()
	err := d.next.UpdateRepository(d.withFindingObserver(ctx), r, expectedResourceVersion)
	d.observe("UpdateRepository", start, err)
	return err
}

func (d *InstrumentedDatastore) DeleteRepository(ctx context.Context, id string) error {
	start := time.Now()
	err := d.next.DeleteRepository(d.withFindingObserver(ctx), id)
	d.observe("DeleteRepository", start, err)
	return err
}

func (d *InstrumentedDatastore) HasCatalogResources(ctx context.Context, repoID string) (bool, error) {
	start := time.Now()
	v, err := d.next.HasCatalogResources(d.withFindingObserver(ctx), repoID)
	d.observe("HasCatalogResources", start, err)
	return v, err
}

func (d *InstrumentedDatastore) CompleteRepositoryDeletion(ctx context.Context, uid, expectedResourceVersion string) error {
	start := time.Now()
	store, ok := d.next.(RepositoryDeletionStore)
	if !ok {
		return ErrInvalidArgument
	}
	err := store.CompleteRepositoryDeletion(d.withFindingObserver(ctx), uid, expectedResourceVersion)
	d.observe("CompleteRepositoryDeletion", start, err)
	return err
}

// ── NamespaceMapping ──────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateNamespaceMapping(ctx context.Context, m *NamespaceMapping) error {
	start := time.Now()
	err := d.next.CreateNamespaceMapping(d.withFindingObserver(ctx), m)
	d.observe("CreateNamespaceMapping", start, err)
	return err
}

func (d *InstrumentedDatastore) LookupRepository(ctx context.Context, namespaceID, name string) (*NamespaceMapping, error) {
	start := time.Now()
	v, err := d.next.LookupRepository(d.withFindingObserver(ctx), namespaceID, name)
	d.observe("LookupRepository", start, err)
	return v, err
}

func (d *InstrumentedDatastore) LookupNamespaceByRepoID(ctx context.Context, repoID string) (*NamespaceMapping, error) {
	start := time.Now()
	v, err := d.next.LookupNamespaceByRepoID(d.withFindingObserver(ctx), repoID)
	d.observe("LookupNamespaceByRepoID", start, err)
	return v, err
}

func (d *InstrumentedDatastore) LookupNamespaceByRepositoryID(ctx context.Context, repositoryID string) (*NamespaceMapping, error) {
	start := time.Now()
	lookup, ok := d.next.(RepositoryNamespaceLookup)
	if !ok {
		err := fmt.Errorf("%w: backend does not support canonical repository namespace lookup", ErrInvalidArgument)
		d.observe("LookupNamespaceByRepositoryID", start, err)
		return nil, err
	}
	v, err := lookup.LookupNamespaceByRepositoryID(d.withFindingObserver(ctx), repositoryID)
	d.observe("LookupNamespaceByRepositoryID", start, err)
	return v, err
}

func (d *InstrumentedDatastore) RenameRepository(ctx context.Context, namespaceID, oldName, newName string) error {
	start := time.Now()
	err := d.next.RenameRepository(d.withFindingObserver(ctx), namespaceID, oldName, newName)
	d.observe("RenameRepository", start, err)
	return err
}

func (d *InstrumentedDatastore) DeleteNamespaceMapping(ctx context.Context, namespaceID, name string) error {
	start := time.Now()
	err := d.next.DeleteNamespaceMapping(d.withFindingObserver(ctx), namespaceID, name)
	d.observe("DeleteNamespaceMapping", start, err)
	return err
}

// ── OwnerReferenceStore ──────────────────────────────────────────────────────
//
// OwnerReferenceStore and CategoryTaxonomyDeletionStore below are additive to
// Datastore (see their doc comments in datastore.go), so InstrumentedDatastore
// must forward them explicitly rather than relying on method promotion:
// wrapping next in this decorator would otherwise make every backend look
// like it doesn't implement these interfaces to a type assertion on the
// wrapper, even though the concrete backend (memdb, Scylla) does.

func (d *InstrumentedDatastore) HasBlockingOwnerDependents(ctx context.Context, scope OwnerReferenceScope, ownerUID string) (bool, error) {
	start := time.Now()
	owners, ok := d.next.(OwnerReferenceStore)
	if !ok {
		err := fmt.Errorf("%w: backend does not support owner-reference queries", ErrInvalidArgument)
		d.observe("HasBlockingOwnerDependents", start, err)
		return false, err
	}
	v, err := owners.HasBlockingOwnerDependents(d.withFindingObserver(ctx), scope, ownerUID)
	d.observe("HasBlockingOwnerDependents", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListBlockingOwnerDependents(ctx context.Context, scope OwnerReferenceScope, ownerUID, after string, limit int) (OwnerDependentPage, error) {
	start := time.Now()
	owners, ok := d.next.(OwnerReferenceStore)
	if !ok {
		err := fmt.Errorf("%w: backend does not support owner-reference queries", ErrInvalidArgument)
		d.observe("ListBlockingOwnerDependents", start, err)
		return OwnerDependentPage{}, err
	}
	v, err := owners.ListBlockingOwnerDependents(d.withFindingObserver(ctx), scope, ownerUID, after, limit)
	d.observe("ListBlockingOwnerDependents", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ListNonBlockingProductOwnerDependents(ctx context.Context, scope OwnerReferenceScope, ownerUID, after string, limit int) (OwnerDependentPage, error) {
	start := time.Now()
	owners, ok := d.next.(OwnerReferenceStore)
	if !ok {
		err := fmt.Errorf("%w: backend does not support owner-reference queries", ErrInvalidArgument)
		d.observe("ListNonBlockingProductOwnerDependents", start, err)
		return OwnerDependentPage{}, err
	}
	v, err := owners.ListNonBlockingProductOwnerDependents(d.withFindingObserver(ctx), scope, ownerUID, after, limit)
	d.observe("ListNonBlockingProductOwnerDependents", start, err)
	return v, err
}

func (d *InstrumentedDatastore) CloseOwner(ctx context.Context, scope OwnerReferenceScope, ownerUID string) (bool, error) {
	start := time.Now()
	fence, ok := d.next.(OwnerReferenceFence)
	if !ok {
		err := fmt.Errorf("%w: backend does not support the owner-reference fence", ErrInvalidArgument)
		d.observe("CloseOwner", start, err)
		return false, err
	}
	v, err := fence.CloseOwner(d.withFindingObserver(ctx), scope, ownerUID)
	d.observe("CloseOwner", start, err)
	return v, err
}

func (d *InstrumentedDatastore) ReleaseOwnerFence(ctx context.Context, scope OwnerReferenceScope, ownerUID string) error {
	start := time.Now()
	fence, ok := d.next.(OwnerReferenceFence)
	if !ok {
		err := fmt.Errorf("%w: backend does not support the owner-reference fence", ErrInvalidArgument)
		d.observe("ReleaseOwnerFence", start, err)
		return err
	}
	err := fence.ReleaseOwnerFence(d.withFindingObserver(ctx), scope, ownerUID)
	d.observe("ReleaseOwnerFence", start, err)
	return err
}

// ── CategoryAncestorIndex ────────────────────────────────────────────────────

func (d *InstrumentedDatastore) ListCategoryDescendants(ctx context.Context, q CategoryDescendantQuery) (*PageResult[CategoryDescendant], error) {
	start := time.Now()
	index, ok := d.next.(CategoryAncestorIndex)
	if !ok {
		err := fmt.Errorf("%w: backend does not support category ancestor index queries", ErrInvalidArgument)
		d.observe("ListCategoryDescendants", start, err)
		return nil, err
	}
	v, err := index.ListCategoryDescendants(d.withFindingObserver(ctx), q)
	d.observe("ListCategoryDescendants", start, err)
	return v, err
}

// ── CategoryTaxonomyDeletionStore ────────────────────────────────────────────

func (d *InstrumentedDatastore) MarkCategoryTaxonomyDeletion(ctx context.Context, namespace, name, expectedResourceVersion string, at time.Time) (*CategoryTaxonomy, error) {
	start := time.Now()
	lifecycle, ok := d.next.(CategoryTaxonomyDeletionStore)
	if !ok {
		err := fmt.Errorf("%w: backend does not support category taxonomy deletion lifecycle", ErrInvalidArgument)
		d.observe("MarkCategoryTaxonomyDeletion", start, err)
		return nil, err
	}
	v, err := lifecycle.MarkCategoryTaxonomyDeletion(d.withFindingObserver(ctx), namespace, name, expectedResourceVersion, at)
	d.observe("MarkCategoryTaxonomyDeletion", start, err)
	return v, err
}

func (d *InstrumentedDatastore) CompleteCategoryTaxonomyDeletion(ctx context.Context, namespace, name, expectedResourceVersion, expectedUID string) (*CategoryTaxonomy, error) {
	start := time.Now()
	lifecycle, ok := d.next.(CategoryTaxonomyDeletionStore)
	if !ok {
		err := fmt.Errorf("%w: backend does not support category taxonomy deletion lifecycle", ErrInvalidArgument)
		d.observe("CompleteCategoryTaxonomyDeletion", start, err)
		return nil, err
	}
	v, err := lifecycle.CompleteCategoryTaxonomyDeletion(d.withFindingObserver(ctx), namespace, name, expectedResourceVersion, expectedUID)
	d.observe("CompleteCategoryTaxonomyDeletion", start, err)
	return v, err
}

// ── ServiceAccount ─────────────────────────────────────────────────────────

func (d *InstrumentedDatastore) CreateServiceAccount(ctx context.Context, sa *ServiceAccount) error {
	start := time.Now()
	err := d.next.CreateServiceAccount(d.withFindingObserver(ctx), sa)
	d.observe("CreateServiceAccount", start, err)
	return err
}
func (d *InstrumentedDatastore) GetServiceAccountByUID(ctx context.Context, uid string) (*ServiceAccount, error) {
	start := time.Now()
	v, err := d.next.GetServiceAccountByUID(d.withFindingObserver(ctx), uid)
	d.observe("GetServiceAccountByUID", start, err)
	return v, err
}
func (d *InstrumentedDatastore) GetServiceAccountBySubject(ctx context.Context, name string) (*ServiceAccount, error) {
	start := time.Now()
	v, err := d.next.GetServiceAccountBySubject(d.withFindingObserver(ctx), name)
	d.observe("GetServiceAccountBySubject", start, err)
	return v, err
}
func (d *InstrumentedDatastore) ListServiceAccounts(ctx context.Context, page PageParams) (*PageResult[ServiceAccount], error) {
	start := time.Now()
	v, err := d.next.ListServiceAccounts(d.withFindingObserver(ctx), page)
	d.observe("ListServiceAccounts", start, err)
	return v, err
}
func (d *InstrumentedDatastore) UpdateServiceAccountKeys(ctx context.Context, uid string, add []ServiceAccountPublicKey, removeKeyIDs []string, expectedResourceVersion string) (*ServiceAccount, error) {
	start := time.Now()
	v, err := d.next.UpdateServiceAccountKeys(d.withFindingObserver(ctx), uid, add, removeKeyIDs, expectedResourceVersion)
	d.observe("UpdateServiceAccountKeys", start, err)
	return v, err
}
func (d *InstrumentedDatastore) SetServiceAccountDisabled(ctx context.Context, uid string, disabled bool) error {
	start := time.Now()
	err := d.next.SetServiceAccountDisabled(d.withFindingObserver(ctx), uid, disabled)
	d.observe("SetServiceAccountDisabled", start, err)
	return err
}
func (d *InstrumentedDatastore) DeleteServiceAccount(ctx context.Context, uid string) error {
	start := time.Now()
	err := d.next.DeleteServiceAccount(d.withFindingObserver(ctx), uid)
	d.observe("DeleteServiceAccount", start, err)
	return err
}
func (d *InstrumentedDatastore) TryConsumeServiceAccountAssertion(ctx context.Context, jtiDigest string, expiresAt time.Time) (bool, error) {
	start := time.Now()
	v, err := d.next.TryConsumeServiceAccountAssertion(d.withFindingObserver(ctx), jtiDigest, expiresAt)
	d.observe("TryConsumeServiceAccountAssertion", start, err)
	return v, err
}

// ── Lifecycle ──────────────────────────────────────────────────────────────

func (d *InstrumentedDatastore) Close() error {
	return d.next.Close()
}
