// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/watchjournal"
	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

// catalogCDCSource is one kind or discriminated authoritative table which
// feeds the shared resource watch journal. New kinds (including future
// custom resources) register here instead of adding a dedicated runner.
type catalogCDCSource struct {
	table         string
	clusterScoped bool
	// payload converts a decoded CDC image into the kind's datastore JSON.
	payload func(rows []*scyllacdc.ChangeRow) (json.RawMessage, error)
	// Discriminated tables decode a complete frame once, rather than running
	// competing per-kind readers against the same authoritative partition.
	changes         func(string, scyllacdc.Change) ([]watchjournal.Change, error)
	maxFrameChanges int
}

var catalogCDCSources = map[string]catalogCDCSource{
	"AdmissionReport": {table: "admission_reports_by_uid", changes: admissionReportCDCChanges},
	"RBAC":            {table: "rbac_resources_by_scope", changes: rbacCDCChanges, maxFrameChanges: rbacCDCMaxFrameChanges},
	"Translation":     {table: "translations_by_key", changes: translationCDCChanges},
	"ServiceAccount": {table: "service_accounts_by_cluster_name", clusterScoped: true, payload: func(rows []*scyllacdc.ChangeRow) (json.RawMessage, error) {
		return marshalServiceAccountCDC(serviceAccountCDCRow(rows))
	}},
	"Product": {table: "products_by_namespace_uid_shard", payload: func(rows []*scyllacdc.ChangeRow) (json.RawMessage, error) {
		return marshalCDCImage(catalogCDCRow(rows), fromProductRow)
	}},
	"ProductVariant": {table: "product_variants_by_namespace", payload: func(rows []*scyllacdc.ChangeRow) (json.RawMessage, error) {
		return marshalCDCImage(productVariantCDCRow(rows), fromProductVariantRow)
	}},
	"Collection": {table: "collections_by_namespace", payload: func(rows []*scyllacdc.ChangeRow) (json.RawMessage, error) {
		return marshalCDCImage(collectionRowFromProductRow(catalogCDCRow(rows)), fromCollectionRow)
	}},
	"File": {table: "files_by_namespace", payload: func(rows []*scyllacdc.ChangeRow) (json.RawMessage, error) {
		// Both authoritative tables share the same column layout. Convert
		// through fileRow so File payloads keep their own representation.
		return marshalCDCImage(fileRowFromProductRow(catalogCDCRow(rows)), fromFileRow)
	}},
	"CategoryTaxonomy": {table: "category_taxonomies_by_namespace", payload: func(rows []*scyllacdc.ChangeRow) (json.RawMessage, error) {
		return marshalCDCImage(categoryTaxonomyCDCRow(rows), fromCategoryTaxonomyRow)
	}},
}

// CatalogCDCKinds lists the registered catalog CDC sources in stable order.
func (s *scyllaDatastore) CatalogCDCKinds() []string {
	return slices.Sorted(maps.Keys(catalogCDCSources))
}

// RunCatalogCDC consumes one registered catalog kind's authoritative table.
// Catalog rows are list-visible in that same table, so a postimage can enter
// the shared journal without a secondary projection fence. ServiceAccount
// images remain hidden until their authoritative enrollment marker confirms
// the UID reservation and listing projection have committed.
func (s *scyllaDatastore) RunCatalogCDC(ctx context.Context, kind string, materializer *watchjournal.Materializer, lease datastore.ResourceWatchLease, changeAgeLimit, confidenceWindow time.Duration, ready func()) error {
	source, ok := catalogCDCSources[kind]
	if !ok {
		return fmt.Errorf("unsupported catalog CDC kind %q", kind)
	}
	return s.runCatalogResourceCDC(ctx, materializer, lease, changeAgeLimit, confidenceWindow, ready, kind, source)
}

func (s *scyllaDatastore) runCatalogResourceCDC(ctx context.Context, materializer *watchjournal.Materializer, lease datastore.ResourceWatchLease, changeAgeLimit, confidenceWindow time.Duration, ready func(), kind string, source catalogCDCSource) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sequencer := newNamespaceCDCSequencer(materializer, lease)
	sequencer.progressTable = s.keyspace + "." + source.table
	sequencer.persistProgress = func(ctx context.Context, progress map[string]gocql.UUID) error {
		return s.saveCDCProgressBatch(ctx, lease, kind, progress)
	}
	if kind == "RBAC" || kind == "ServiceAccount" || kind == "Translation" || kind == "ProductVariant" || kind == "Product" {
		var err error
		if kind == "ProductVariant" {
			sequencer.persistReadProgress, err = s.productVariantTableReadProgress(runCtx, lease, source.table)
		} else {
			sequencer.persistReadProgress, err = s.sourceReadProgress(runCtx, lease, kind)
		}
		if err != nil {
			return err
		}
	}
	if source.maxFrameChanges > 0 {
		sequencer.maxFrameChanges = source.maxFrameChanges
	}
	progress := &repositoryCDCProgressManager{journal: s, lease: lease, source: kind}
	progress.beginGeneration = func(generationCtx context.Context, generation time.Time) error {
		streams, err := s.resourceCDCGenerationStreams(generationCtx, generation, source.table, kind)
		if err != nil {
			return err
		}
		return sequencer.BeginGeneration(generationCtx, generation, streams)
	}
	sequencerErr := make(chan error, 1)
	go func() { sequencerErr <- sequencer.Run(runCtx); cancel() }()
	factory := &catalogCDCConsumerFactory{sequencer: sequencer, onReady: ready, kind: kind, payload: source.payload, clusterScoped: source.clusterScoped, decodeChanges: source.changes}
	reader, err := scyllacdc.NewReader(runCtx, &scyllacdc.ReaderConfig{
		Session: s.session.Session, TableNames: []string{s.keyspace + "." + source.table}, Consistency: gocql.Quorum,
		ChangeConsumerFactory: factory, ProgressManager: progress, Logger: zapCDCLogger{s.log},
		Advanced: scyllacdc.AdvancedReaderConfig{ChangeAgeLimit: changeAgeLimit, ConfidenceWindowSize: confidenceWindow,
			MaxStreamsPerBatch:          namespaceCDCStreamsPerBatch,
			MaxEmptyQueryTimeWindowSize: namespaceCDCEmptyProbeWindow,
			PostEmptyQueryDelay:         100 * time.Millisecond, PostNonEmptyQueryDelay: 100 * time.Millisecond,
			PostFailedQueryDelay: 100 * time.Millisecond, MaxPostFailedQueryDelay: 2 * time.Second, TableMissingRetryLimit: 30},
	})
	if err != nil {
		return fmt.Errorf("create %s CDC reader: %w", kind, err)
	}
	readerErr := reader.Run(runCtx)
	cancel()
	sequenceErr := <-sequencerErr
	if readerErr != nil && !errors.Is(readerErr, context.Canceled) {
		return readerErr
	}
	if sequenceErr != nil && !errors.Is(sequenceErr, context.Canceled) {
		return sequenceErr
	}
	return readerErr
}

const productVariantTableReadFrontierStream = "__variant_table_read_frontier__"

type productVariantTableReadFrontier struct {
	Version                                   int
	Keyspace, Table, ID, SchemaVersion, Epoch string
}

func (s *scyllaDatastore) productVariantTableReadProgress(ctx context.Context, lease datastore.ResourceWatchLease,
	table string) (func(context.Context, time.Time) error, error) {
	bounds, err := s.Bounds(ctx)
	if err != nil || bounds.Epoch == "" {
		return nil, errors.Join(err, datastore.ErrNamespaceWatchDiscontinuity)
	}
	id, version, err := s.readProductVariantRetainedTableIdentity(ctx, table)
	if err != nil {
		return nil, err
	}
	evidence := productVariantTableReadFrontier{
		Version: 1, Keyspace: s.keyspace, Table: table, ID: id.String(), SchemaVersion: version.String(), Epoch: bounds.Epoch,
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return nil, err
	}
	guard := func(ctx context.Context) error {
		currentID, currentVersion, err := s.readProductVariantRetainedTableIdentity(ctx, table)
		if err != nil {
			return err
		}
		if currentID != id || currentVersion != version {
			return datastore.ErrNamespaceWatchDiscontinuity
		}
		current, err := s.Bounds(ctx)
		if err != nil {
			return err
		}
		if current.Epoch != bounds.Epoch {
			return datastore.ErrNamespaceWatchDiscontinuity
		}
		return nil
	}
	return func(ctx context.Context, through time.Time) error {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		if err := guard(ctx); err != nil {
			return err
		}
		if err := s.SaveProgress(ctx, lease, datastore.ResourceCDCProgress{
			Source: "ProductVariant", StreamID: watchjournal.SourceReadFrontier,
			Position: []byte(bounds.Epoch), UpdatedAt: through,
		}); err != nil {
			return err
		}
		if err := guard(ctx); err != nil {
			return err
		}
		if err := s.SaveProgress(ctx, lease, datastore.ResourceCDCProgress{
			Source: "ProductVariant", StreamID: productVariantTableReadFrontierStream, Position: raw, UpdatedAt: through,
		}); err != nil {
			return err
		}
		return guard(ctx)
	}, nil
}

type catalogCDCConsumerFactory struct {
	sequencer     *namespaceCDCSequencer
	onReady       func()
	readyOnce     sync.Once
	kind          string
	payload       func([]*scyllacdc.ChangeRow) (json.RawMessage, error)
	clusterScoped bool
	decodeChanges func(string, scyllacdc.Change) ([]watchjournal.Change, error)
}

func (f *catalogCDCConsumerFactory) CreateChangeConsumer(ctx context.Context, input scyllacdc.CreateChangeConsumerInput) (scyllacdc.ChangeConsumer, error) {
	if f.sequencer == nil || input.ProgressReporter == nil {
		return catalogCDCFailedConsumer{fmt.Errorf("%s CDC consumer is not configured", f.kind)}, nil
	}
	streamID := encodeCDCStreamID(input.StreamID)
	if err := f.sequencer.Register(ctx, streamID); err != nil {
		return catalogCDCFailedConsumer{err}, nil
	}
	return &catalogCDCConsumer{
		sequencer:     f.sequencer,
		streamID:      streamID,
		reporter:      input.ProgressReporter,
		onReady:       f.markReady,
		kind:          f.kind,
		payload:       f.payload,
		clusterScoped: f.clusterScoped,
		decodeChanges: f.decodeChanges,
	}, nil
}

func (f *catalogCDCConsumerFactory) markReady() {
	if f.onReady != nil {
		f.readyOnce.Do(f.onReady)
	}
}

type catalogCDCFailedConsumer struct{ err error }

func (c catalogCDCFailedConsumer) Consume(context.Context, scyllacdc.Change) error { return c.err }
func (c catalogCDCFailedConsumer) Empty(context.Context, gocql.UUID) error         { return c.err }
func (catalogCDCFailedConsumer) End() error                                        { return nil }

type catalogCDCConsumer struct {
	sequencer     *namespaceCDCSequencer
	streamID      string
	reporter      *scyllacdc.ProgressReporter
	onReady       func()
	kind          string
	payload       func([]*scyllacdc.ChangeRow) (json.RawMessage, error)
	clusterScoped bool
	decodeChanges func(string, scyllacdc.Change) ([]watchjournal.Change, error)
}

func (c *catalogCDCConsumer) Consume(ctx context.Context, change scyllacdc.Change) error {
	changes, err := c.changes(change)
	if err != nil {
		return err
	}
	// Checkpoint the source position only after every row in its frame publishes.
	ackTime := change.Time
	err = c.sequencer.Submit(ctx, namespaceCDCSequenceRequest{cdcTime: change.Time, streamID: c.streamID,
		changes: changes, progressOnly: len(changes) == 0,
		markProgress: func(markCtx context.Context) error {
			return c.reporter.MarkProgress(markCtx, scyllacdc.Progress{LastProcessedRecordTime: ackTime})
		},
	})
	if err == nil && c.onReady != nil {
		c.onReady()
	}
	return err
}

const catalogCDCMaxRowsPerChange = 16

func (c *catalogCDCConsumer) changes(change scyllacdc.Change) ([]watchjournal.Change, error) {
	if c.decodeChanges != nil {
		return c.decodeChanges(c.streamID, change)
	}
	if c.kind == "CategoryTaxonomy" && len(change.Delta) > 0 && len(change.PreImage) == 0 && len(change.PostImage) == 0 {
		return nil, fmt.Errorf("%w: CategoryTaxonomy CDC delta has no full images", datastore.ErrNamespaceWatchDiscontinuity)
	}
	if c.kind == "Product" && len(change.Delta) > 0 && len(change.PreImage) == 0 && len(change.PostImage) == 0 {
		if len(change.Delta) > catalogCDCMaxRowsPerChange {
			return nil, fmt.Errorf("%w: Product CDC frame exceeds %d deltas", datastore.ErrNamespaceWatchDiscontinuity, catalogCDCMaxRowsPerChange)
		}
		for _, row := range change.Delta {
			if !catalogCDCProductStaticDelta(row) {
				return nil, fmt.Errorf("%w: Product CDC delta has no full images", datastore.ErrNamespaceWatchDiscontinuity)
			}
		}
	}
	if len(change.PreImage) > catalogCDCMaxRowsPerChange || len(change.PostImage) > catalogCDCMaxRowsPerChange {
		return nil, fmt.Errorf("%w: %s CDC frame exceeds %d row images", datastore.ErrNamespaceWatchDiscontinuity, c.kind, catalogCDCMaxRowsPerChange)
	}
	type image struct {
		before, after                 *scyllacdc.ChangeRow
		beforeEnvelope, afterEnvelope *productRow
		envelope                      *productRow
	}
	images := make(map[gocql.UUID]*image)
	for side, rows := range [][]*scyllacdc.ChangeRow{change.PreImage, change.PostImage} {
		for _, row := range rows {
			envelope := catalogCDCRow([]*scyllacdc.ChangeRow{row})
			if c.kind == "Product" && catalogCDCProductFenceOnlyImage(envelope) {
				continue
			}
			if !catalogCDCImageHasIdentity(envelope, c.clusterScoped, c.kind) {
				return nil, fmt.Errorf("%w: %s CDC image has no authoritative identity", datastore.ErrNamespaceWatchDiscontinuity, c.kind)
			}
			pair := images[envelope.UID]
			if pair == nil {
				if len(images) == catalogCDCMaxRowsPerChange {
					return nil, fmt.Errorf("%w: %s CDC frame exceeds %d resources", datastore.ErrNamespaceWatchDiscontinuity, c.kind, catalogCDCMaxRowsPerChange)
				}
				pair = &image{envelope: envelope}
				images[envelope.UID] = pair
			}
			if !catalogCDCSameImmutableKey(c.kind, c.clusterScoped, pair.envelope, envelope) {
				return nil, fmt.Errorf("%w: %s CDC images disagree on immutable key", datastore.ErrNamespaceWatchDiscontinuity, c.kind)
			}
			if side == 0 {
				if pair.before != nil {
					return nil, fmt.Errorf("%w: %s CDC frame repeats a preimage", datastore.ErrNamespaceWatchDiscontinuity, c.kind)
				}
				pair.before, pair.beforeEnvelope = row, envelope
			} else {
				if pair.after != nil {
					return nil, fmt.Errorf("%w: %s CDC frame repeats a postimage", datastore.ErrNamespaceWatchDiscontinuity, c.kind)
				}
				pair.after, pair.afterEnvelope, pair.envelope = row, envelope, envelope
			}
		}
	}
	ids := slices.Collect(maps.Keys(images))
	slices.SortFunc(ids, func(a, b gocql.UUID) int { return bytes.Compare(a[:], b[:]) })
	changes := make([]watchjournal.Change, 0, len(ids))
	for _, uid := range ids {
		pair := images[uid]
		var before, after json.RawMessage
		beforeLive, afterLive, err := catalogCDCLiveImages(pair.beforeEnvelope, pair.afterEnvelope)
		if err != nil {
			return nil, fmt.Errorf("%s CDC retirement: %w", c.kind, err)
		}
		if c.kind == "Product" && beforeLive && afterLive &&
			pair.beforeEnvelope.ResourceVersion == pair.afterEnvelope.ResourceVersion {
			continue
		}
		if beforeLive {
			before, err = c.payload([]*scyllacdc.ChangeRow{pair.before})
			if err != nil {
				return nil, err
			}
		}
		if afterLive {
			after, err = c.payload([]*scyllacdc.ChangeRow{pair.after})
			if err != nil {
				return nil, err
			}
			if len(before) == 0 && len(after) == 0 {
				continue
			}
		}
		key := c.streamID + ":" + change.Time.String()
		if len(ids) > 1 {
			key += ":" + uid.String()
		}
		var deletionPayload json.RawMessage
		if c.clusterScoped && len(before) > 0 && len(after) == 0 {
			deletionPayload, err = json.Marshal(map[string]string{"UID": uid.String()})
			if err != nil {
				return nil, err
			}
		}
		changes = append(changes, watchjournal.Change{
			Kind: c.kind, Namespace: pair.envelope.Namespace, StreamID: c.streamID, Position: change.Time.Bytes(),
			DeduplicationKey: key, Name: pair.envelope.Name, Before: before, After: after, At: change.Time.Time().UTC(),
			DeletionPayload: deletionPayload,
		})
	}
	return changes, nil
}

func catalogCDCImageHasIdentity(envelope *productRow, clusterScoped bool, kind string) bool {
	requiresCreationTimestamp := kind == "Product" || kind == "CategoryTaxonomy"
	if envelope == nil || envelope.UID == (gocql.UUID{}) || envelope.Name == "" {
		return false
	}
	if kind == "Product" && (envelope.NamespaceUID == (gocql.UUID{}) ||
		envelope.Shard < 0 || int(envelope.Shard) >= productNamespaceShardCount ||
		productNamespaceShard(envelope.UID.String()) != envelope.Shard) {
		return false
	}
	return ((!clusterScoped && envelope.Namespace != "") || (clusterScoped && envelope.Namespace == "")) &&
		(!requiresCreationTimestamp || !envelope.CreationTimestamp.IsZero())
}

func catalogCDCProductFenceOnlyImage(envelope *productRow) bool {
	return envelope != nil && envelope.UID == (gocql.UUID{}) && envelope.CreationTimestamp.IsZero() &&
		envelope.NamespaceUID != (gocql.UUID{}) && envelope.Shard >= 0 &&
		int(envelope.Shard) < productNamespaceShardCount && envelope.NamespaceState != "" &&
		envelope.Namespace == "" && envelope.Name == ""
}

func catalogCDCProductStaticDelta(row *scyllacdc.ChangeRow) bool {
	if row == nil {
		return false
	}
	for _, column := range []string{"namespace_uid", "shard"} {
		if _, ok := row.GetValue(column); !ok {
			return false
		}
	}
	uid, ok := row.GetValue("uid")
	if !ok {
		return false
	}
	if uid != nil {
		value, ok := uid.(*gocql.UUID)
		if !ok || value != nil {
			return false
		}
	}
	created, ok := row.GetValue("creation_timestamp")
	if !ok {
		return false
	}
	if created != nil {
		value, ok := created.(*time.Time)
		if !ok || value != nil {
			return false
		}
	}
	return catalogCDCProductStaticDeltaIdentity(row.GetOperation(), catalogCDCRow([]*scyllacdc.ChangeRow{row}))
}

func catalogCDCProductStaticDeltaIdentity(operation scyllacdc.OperationType, envelope *productRow) bool {
	return (operation == scyllacdc.Insert || operation == scyllacdc.Update) &&
		envelope != nil && envelope.NamespaceUID != (gocql.UUID{}) && envelope.Shard >= 0 &&
		int(envelope.Shard) < productNamespaceShardCount &&
		envelope.UID == (gocql.UUID{}) && envelope.CreationTimestamp.IsZero()
}

func catalogCDCSameImmutableKey(kind string, clusterScoped bool, before, after *productRow) bool {
	if before == nil || after == nil || before.Namespace != after.Namespace ||
		!before.CreationTimestamp.Equal(after.CreationTimestamp) ||
		(clusterScoped && before.Name != after.Name) {
		return false
	}
	return kind != "Product" ||
		(before.NamespaceUID == after.NamespaceUID && before.Shard == after.Shard)
}

func catalogCDCLiveImages(before, after *productRow) (bool, bool, error) {
	for _, row := range []*productRow{before, after} {
		if row != nil && row.TranslationRetired != nil && !*row.TranslationRetired {
			return false, false, fmt.Errorf("%w: invalid retirement marker", datastore.ErrNamespaceWatchDiscontinuity)
		}
	}
	beforeLive := before != nil && before.TranslationRetired == nil
	afterLive := after != nil && after.TranslationRetired == nil
	if before != nil && !beforeLive && afterLive {
		return false, false, fmt.Errorf("%w: retirement reversed", datastore.ErrNamespaceWatchDiscontinuity)
	}
	return beforeLive, afterLive, nil
}

func (c *catalogCDCConsumer) Empty(ctx context.Context, ackTime gocql.UUID) error {
	err := c.sequencer.Submit(ctx, namespaceCDCSequenceRequest{cdcTime: ackTime, streamID: c.streamID, progressOnly: true,
		markProgress: func(markCtx context.Context) error {
			return c.reporter.MarkProgress(markCtx, scyllacdc.Progress{LastProcessedRecordTime: ackTime})
		},
	})
	if err == nil && c.onReady != nil {
		c.onReady()
	}
	return err
}
func (c *catalogCDCConsumer) QueryCompleted(ctx context.Context, ackTime gocql.UUID) error {
	return c.Empty(ctx, ackTime)
}

func (c *catalogCDCConsumer) End() error { return c.sequencer.Unregister(c.streamID) }

func catalogCDCRow(rows []*scyllacdc.ChangeRow) *productRow {
	if len(rows) == 0 || rows[0] == nil {
		return nil
	}
	row := rows[0]
	scyllaRow := &productRow{}
	scyllaRow.TranslationRetired = optionalCDCBool(row, "translation_retired")
	assignCDC(row, "namespace_uid", &scyllaRow.NamespaceUID)
	assignCDC(row, "shard", &scyllaRow.Shard)
	assignCDC(row, "namespace", &scyllaRow.Namespace)
	assignCDC(row, "creation_timestamp", &scyllaRow.CreationTimestamp)
	assignCDC(row, "uid", &scyllaRow.UID)
	assignCDC(row, "name", &scyllaRow.Name)
	assignCDC(row, "api_version", &scyllaRow.APIVersion)
	assignCDC(row, "kind", &scyllaRow.Kind)
	assignCDC(row, "generation", &scyllaRow.Generation)
	assignCDC(row, "resource_version", &scyllaRow.ResourceVersion)
	assignCDC(row, "revision", &scyllaRow.Revision)
	assignCDC(row, "creation_actor", &scyllaRow.CreationActor)
	assignCDC(row, "update_timestamp", &scyllaRow.UpdateTimestamp)
	assignCDC(row, "update_actor", &scyllaRow.UpdateActor)
	assignCDC(row, "labels", &scyllaRow.Labels)
	assignCDC(row, "annotations", &scyllaRow.Annotations)
	assignCDC(row, "owner_references", &scyllaRow.OwnerReferences)
	assignCDC(row, "finalizers", &scyllaRow.Finalizers)
	assignCDC(row, "deletion_timestamp", &scyllaRow.DeletionTimestamp)
	assignCDC(row, "repository_id", &scyllaRow.RepositoryID)
	assignCDC(row, "source_path", &scyllaRow.SourcePath)
	assignCDC(row, "git_commit_sha", &scyllaRow.GitCommitSHA)
	assignCDC(row, "git_ref", &scyllaRow.GitRef)
	assignCDC(row, "spec", &scyllaRow.Spec)
	assignCDC(row, "body", &scyllaRow.Body)
	assignCDC(row, "status", &scyllaRow.Status)
	assignCDC(row, "mutation_operation_id", &scyllaRow.MutationOperationID)
	assignCDC(row, "namespace_state", &scyllaRow.NamespaceState)
	assignCDC(row, "fence_generation", &scyllaRow.FenceGeneration)
	assignCDC(row, "lifecycle_operation_id", &scyllaRow.LifecycleOperationID)
	return scyllaRow
}

func productVariantCDCRow(rows []*scyllacdc.ChangeRow) *productVariantRow {
	base := catalogCDCRow(rows)
	if base == nil {
		return nil
	}
	row := &productVariantRow{
		TranslationRetired: base.TranslationRetired,
		Namespace:          base.Namespace, CreationTimestamp: base.CreationTimestamp, UID: base.UID, Name: base.Name,
		APIVersion: base.APIVersion, Kind: base.Kind, Generation: base.Generation, ResourceVersion: base.ResourceVersion,
		Revision: base.Revision, CreationActor: base.CreationActor, UpdateTimestamp: base.UpdateTimestamp, UpdateActor: base.UpdateActor,
		Labels: base.Labels, Annotations: base.Annotations, OwnerReferences: base.OwnerReferences, Finalizers: base.Finalizers,
		DeletionTimestamp: base.DeletionTimestamp, RepositoryID: base.RepositoryID, SourcePath: base.SourcePath,
		GitCommitSHA: base.GitCommitSHA, GitRef: base.GitRef, Spec: base.Spec, Body: base.Body, Status: base.Status,
	}
	assignCDC(rows[0], "sku", &row.SKU)
	assignCDC(rows[0], "product_ref_name", &row.ProductRefName)
	return row
}

// categoryTaxonomyCDCRow decodes the CategoryTaxonomy image, which carries
// the hierarchy columns on top of the shared catalog envelope.
func categoryTaxonomyCDCRow(rows []*scyllacdc.ChangeRow) *categoryTaxonomyRow {
	base := catalogCDCRow(rows)
	if base == nil {
		return nil
	}
	row := &categoryTaxonomyRow{
		Namespace: base.Namespace, CreationTimestamp: base.CreationTimestamp, UID: base.UID, Name: base.Name,
		APIVersion: base.APIVersion, Kind: base.Kind, Generation: base.Generation, ResourceVersion: base.ResourceVersion,
		Revision: base.Revision, CreationActor: base.CreationActor, UpdateTimestamp: base.UpdateTimestamp, UpdateActor: base.UpdateActor,
		Labels: base.Labels, Annotations: base.Annotations, OwnerReferences: base.OwnerReferences, Finalizers: base.Finalizers,
		DeletionTimestamp: base.DeletionTimestamp, RepositoryID: base.RepositoryID, SourcePath: base.SourcePath,
		GitCommitSHA: base.GitCommitSHA, GitRef: base.GitRef, Spec: base.Spec, Body: base.Body, Status: base.Status,
	}
	assignCDC(rows[0], "parent_name", &row.ParentName)
	assignCDC(rows[0], "ancestor_path", &row.AncestorPath)
	return row
}

func marshalCDCImage[R any, T any](row *R, convert func(*R) *T) (json.RawMessage, error) {
	if row == nil {
		return nil, nil
	}
	raw, err := json.Marshal(convert(row))
	if err != nil {
		return nil, fmt.Errorf("marshal CDC image: %w", err)
	}
	return raw, nil
}
