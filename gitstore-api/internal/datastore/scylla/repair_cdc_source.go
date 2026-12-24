// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gocql/gocql"
	scyllacdc "github.com/scylladb/scylla-cdc-go"
)

const (
	repairCDCFamily      = "ProductVariant"
	repairCDCTable       = "product_variants_by_key"
	repairCDCTimeout     = 15 * time.Second
	repairCDCFrameLimit  = 256
	repairCDCConcurrency = 8
)

// RepairCDCChange identifies authoritative work, not a historical resource image.
// Apply must reread authority and independently guard its identity and version.
type RepairCDCChange struct {
	Family, Table     string
	Generation        time.Time
	StreamID          string
	Position          gocql.UUID
	Namespace         string
	CreationTimestamp time.Time
	UID               string
}

type RepairCDCSink interface {
	// Success means guarded effects or pending work are durable before checkpointing.
	ApplyRepairChange(context.Context, RepairCDCChange) error
	InvalidateRepairCoverage(ctx context.Context, family, reason string) error
}

type RepairCDCProgressManager interface {
	scyllacdc.ProgressManagerWithStartTime
	// CheckRetention must reject positions approaching the verified retention bound,
	// not merely positions that have already expired.
	CheckRetention(ctx context.Context, position time.Time) error
}

// RepairCDCQueryObserver is optional per-stream catch-up evidence. Its owner must
// verify the complete generation inventory before using it to declare readiness.
type RepairCDCQueryObserver interface {
	OnRepairCDCQueryCompleted(ctx context.Context, generation time.Time, table, streamID string, queriedEnd gocql.UUID) error
}

// RepairCDCGenerationObserver supplies the inventory needed to interpret
// per-stream query completion. Neither callback certifies projection coverage.
type RepairCDCGenerationObserver interface {
	OnRepairCDCGeneration(ctx context.Context, generation time.Time, table string, streamIDs []string) error
}

// RepairCDCSourceMetadata is also available before constructing durable progress.
// The caller must bind its progress to SourceID and the verified Retention.
type RepairCDCSourceMetadata struct {
	Family, Table, SourceID, SchemaVersion string
	Retention                              time.Duration
}

func (s *scyllaDatastore) VerifyRepairCDCSource(ctx context.Context) (RepairCDCSourceMetadata, error) {
	if s.session.Session == nil || s.keyspace == "" {
		return RepairCDCSourceMetadata{}, errors.New("repair CDC requires a Scylla session and keyspace")
	}
	queryCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
	defer cancel()
	var id gocql.UUID
	var extensions map[string][]byte
	err := s.session.Session.Query(
		"SELECT id,extensions FROM system_schema.tables WHERE keyspace_name=? AND table_name=?",
		s.keyspace, repairCDCTable,
	).WithContext(queryCtx).Consistency(gocql.Quorum).Scan(&id, &extensions)
	if err != nil {
		return RepairCDCSourceMetadata{}, fmt.Errorf("verify authoritative repair CDC metadata: %w", err)
	}
	retention, err := repairCDCRetention(extensions["cdc"])
	if err != nil {
		return RepairCDCSourceMetadata{}, err
	}
	if id == (gocql.UUID{}) {
		return RepairCDCSourceMetadata{}, errors.New("repair CDC authority has no table identity")
	}
	currentID, version, err := s.readProductVariantRetainedTableIdentity(queryCtx, repairCDCTable)
	if err != nil {
		return RepairCDCSourceMetadata{}, fmt.Errorf("verify repair CDC source schema identity: %w", err)
	}
	if currentID != id || version == (gocql.UUID{}) {
		return RepairCDCSourceMetadata{}, errors.New("repair CDC authority identity changed or has no schema version")
	}
	return RepairCDCSourceMetadata{
		Family: repairCDCFamily, Table: s.keyspace + "." + repairCDCTable,
		SourceID: id.String(), SchemaVersion: version.String(), Retention: retention,
	}, nil
}

// RunRepairCDC is private to automatic repair and never uses watch journal state.
// It does not declare coverage ready: completed queries alone do not prove a
// complete generation's stream inventory or authoritative reconciliation.
func (s *scyllaDatastore) RunRepairCDC(ctx context.Context, sink RepairCDCSink, progress RepairCDCProgressManager) error {
	if sink == nil || progress == nil {
		return errors.New("repair CDC requires a durable sink and progress manager")
	}
	metadata, err := s.VerifyRepairCDCSource(ctx)
	if err != nil {
		return repairCDCInvalidate(ctx, sink, err)
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	guard := &repairCDCProgressGuard{
		RepairCDCProgressManager: progress,
		positions:                make(map[string]time.Time), table: metadata.Table,
		invalidate: func(ctx context.Context, reason string) error {
			invalidateCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
			defer cancel()
			return sink.InvalidateRepairCoverage(invalidateCtx, repairCDCFamily, reason)
		},
		inventory: func(ctx context.Context, generation time.Time) ([]string, error) {
			queryCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
			defer cancel()
			// This helper reads generation metadata only, never journal state.
			streams, err := s.resourceCDCGenerationStreams(queryCtx, generation, repairCDCTable, repairCDCFamily)
			if err != nil {
				return nil, err
			}
			for i, encoded := range streams {
				raw, err := base64.RawURLEncoding.DecodeString(encoded)
				if err != nil {
					return nil, fmt.Errorf("decode repair CDC generation stream: %w", err)
				}
				if len(raw) == 0 {
					return nil, errors.New("repair CDC generation contains an empty stream ID")
				}
				streams[i] = scyllacdc.StreamID(raw).String()
			}
			return streams, nil
		},
	}
	guard.observer, _ = sink.(RepairCDCGenerationObserver)
	factory := &repairCDCConsumerFactory{
		sink: sink, progress: guard, table: metadata.Table,
		slots: make(chan struct{}, repairCDCConcurrency),
	}
	reader, err := scyllacdc.NewReader(runCtx, &scyllacdc.ReaderConfig{
		Session: s.session.Session, TableNames: []string{metadata.Table},
		Consistency: gocql.Quorum, ChangeConsumerFactory: factory,
		ProgressManager: guard,
		Logger:          repairCDCLogger{cancel: cancel},
		Advanced: scyllacdc.AdvancedReaderConfig{
			MaxStreamsPerBatch:          repairCDCConcurrency,
			ChangeAgeLimit:              time.Minute,
			ConfidenceWindowSize:        repairCDCConfidenceWindow,
			QueryTimeWindowSize:         repairCDCQueryWindow,
			MaxEmptyQueryTimeWindowSize: time.Hour,
			PostEmptyQueryDelay:         100 * time.Millisecond,
			PostNonEmptyQueryDelay:      100 * time.Millisecond,
			TableMissingRetryLimit:      1,
		},
	})
	if err != nil {
		return repairCDCInvalidate(ctx, sink, fmt.Errorf("create authoritative repair CDC reader: %w", err))
	}
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		metadataTicker := time.NewTicker(time.Minute)
		defer metadataTicker.Stop()
		topologyTicker := time.NewTicker(5 * time.Second)
		defer topologyTicker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := guard.checkStalled(runCtx); err != nil {
					cancel(err)
					return
				}
			case <-metadataTicker.C:
				// Also catch live table recreation or retention-policy changes.
				current, err := s.VerifyRepairCDCSource(runCtx)
				if err != nil {
					cancel(err)
					return
				}
				if current != metadata {
					cancel(errors.New("repair CDC source identity or retention metadata changed"))
					return
				}
			case <-topologyTicker.C:
				if err := guard.checkTopology(runCtx); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	err = reader.Run(runCtx)
	cause := context.Cause(runCtx)
	cancel(nil)
	<-monitorDone
	if cause != nil && !errors.Is(cause, context.Canceled) {
		err = cause
	}
	if err != nil && ctx.Err() == nil {
		return repairCDCInvalidate(ctx, sink, fmt.Errorf("authoritative repair CDC stopped: %w", err))
	}
	return err
}

func repairCDCInvalidate(ctx context.Context, sink RepairCDCSink, cause error) error {
	invalidateCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
	defer cancel()
	if err := sink.InvalidateRepairCoverage(invalidateCtx, repairCDCFamily, cause.Error()); err != nil {
		return errors.Join(cause, fmt.Errorf("invalidate repair coverage: %w", err))
	}
	return cause
}

// The shared reader retries query/metadata failures internally. Surface those
// failures rather than letting repair coverage look healthy during retries.
type repairCDCLogger struct{ cancel context.CancelCauseFunc }

func (l repairCDCLogger) Printf(format string, args ...interface{}) {
	message := fmt.Sprintf(format, args...)
	if strings.Contains(message, "error while") || strings.Contains(message, "an error occurred") ||
		strings.Contains(message, "failed to fetch TTL") || strings.Contains(message, "table not found") {
		l.cancel(fmt.Errorf("repair CDC reader failure: %s", message))
	}
}

type repairCDCProgressGuard struct {
	RepairCDCProgressManager
	mu sync.Mutex

	generation time.Time
	readStart  time.Time
	first      bool
	positions  map[string]time.Time
	streams    []string
	table      string
	inventory  func(context.Context, time.Time) ([]string, error)
	observer   RepairCDCGenerationObserver
	invalidate func(context.Context, string) error
}

func (p *repairCDCProgressGuard) CheckRetention(ctx context.Context, position time.Time) error {
	checkCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
	defer cancel()
	return p.RepairCDCProgressManager.CheckRetention(checkCtx, position)
}

func (p *repairCDCProgressGuard) GetApplicationReadStartTime(ctx context.Context) (time.Time, error) {
	start, err := p.RepairCDCProgressManager.GetApplicationReadStartTime(ctx)
	if err == nil {
		p.mu.Lock()
		p.readStart = start
		p.mu.Unlock()
	}
	return start, err
}

func (p *repairCDCProgressGuard) SaveApplicationReadStartTime(ctx context.Context, start time.Time) error {
	if err := p.CheckRetention(ctx, start); err != nil {
		return err
	}
	if err := p.RepairCDCProgressManager.SaveApplicationReadStartTime(ctx, start); err != nil {
		return err
	}
	p.mu.Lock()
	p.readStart = start
	p.mu.Unlock()
	return nil
}

func (p *repairCDCProgressGuard) StartGeneration(ctx context.Context, generation time.Time) error {
	p.mu.Lock()
	first, start, previous := !p.first, p.readStart, p.generation
	p.mu.Unlock()
	if !first && !generation.After(previous) {
		return errors.New("repair CDC generation did not advance")
	}
	if first {
		saved, err := p.GetCurrentGeneration(ctx)
		if err != nil {
			return err
		}
		// The library otherwise silently starts at the first surviving generation.
		if (!saved.IsZero() && !saved.Equal(generation)) ||
			(saved.IsZero() && !start.IsZero() && generation.After(start)) {
			return errors.New("repair CDC generation metadata gap: requested starting generation is unavailable")
		}
	}
	// Surviving generation timestamps cannot prove that no intermediate
	// generation disappeared. Require authoritative reconciliation at transitions
	// instead of silently preserving coverage across an unprovable interval.
	if !first && p.invalidate != nil {
		if err := p.invalidate(ctx, "repair CDC generation transition: metadata cannot prove uninterrupted history; authoritative reconciliation required"); err != nil {
			return err
		}
	}
	var generationStreams []string
	if p.inventory != nil {
		streams, err := p.inventory(ctx, generation)
		if err != nil {
			return err
		}
		if len(streams) == 0 {
			return errors.New("repair CDC generation metadata contains no streams")
		}
		generationStreams = append([]string(nil), streams...)
		slices.Sort(generationStreams)
		if p.observer != nil {
			observeCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
			err := p.observer.OnRepairCDCGeneration(observeCtx, generation, p.table, streams)
			cancel()
			if err != nil {
				return err
			}
		}
	}
	if err := p.RepairCDCProgressManager.StartGeneration(ctx, generation); err != nil {
		return err
	}
	p.mu.Lock()
	p.generation, p.first = generation, true
	p.positions = make(map[string]time.Time)
	p.streams = generationStreams
	p.mu.Unlock()
	return nil
}

func (p *repairCDCProgressGuard) checkTopology(ctx context.Context) error {
	p.mu.Lock()
	generation := p.generation
	expected := append([]string(nil), p.streams...)
	p.mu.Unlock()
	if generation.IsZero() || p.inventory == nil {
		return nil
	}
	queryCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
	defer cancel()
	actual, err := p.inventory(queryCtx, generation)
	p.mu.Lock()
	stillCurrent := p.generation.Equal(generation)
	p.mu.Unlock()
	if !stillCurrent {
		return nil
	}
	if err != nil {
		return fmt.Errorf("verify live repair CDC stream topology: %w", err)
	}
	slices.Sort(actual)
	if !slices.Equal(actual, expected) {
		return fmt.Errorf("%w: repair CDC stream topology changed within generation", ErrRepairCDCGap)
	}
	return nil
}

func (p *repairCDCProgressGuard) GetProgress(ctx context.Context, generation time.Time, table string, stream scyllacdc.StreamID) (scyllacdc.Progress, error) {
	position, err := p.RepairCDCProgressManager.GetProgress(ctx, generation, table, stream)
	if err != nil {
		return position, err
	}
	p.mu.Lock()
	start := p.readStart
	p.mu.Unlock()
	if generation.After(start) {
		start = generation
	}
	if position.LastProcessedRecordTime != (gocql.UUID{}) {
		if position.LastProcessedRecordTime.Version() != 1 {
			return position, errors.New("repair CDC checkpoint is not a timeuuid")
		}
		start = position.LastProcessedRecordTime.Time()
	}
	if err := p.CheckRetention(ctx, start); err != nil {
		return position, err
	}
	p.observe(table, stream, start)
	return position, nil
}

func (p *repairCDCProgressGuard) SaveProgress(ctx context.Context, generation time.Time, table string, stream scyllacdc.StreamID, position scyllacdc.Progress) error {
	if err := p.RepairCDCProgressManager.SaveProgress(ctx, generation, table, stream, position); err != nil {
		return err
	}
	p.observe(table, stream, position.LastProcessedRecordTime.Time())
	return nil
}

func (p *repairCDCProgressGuard) observe(table string, stream scyllacdc.StreamID, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.positions[table+":"+stream.String()] = at
}

func (p *repairCDCProgressGuard) checkStalled(ctx context.Context) error {
	p.mu.Lock()
	var oldest time.Time
	for _, position := range p.positions {
		if oldest.IsZero() || position.Before(oldest) {
			oldest = position
		}
	}
	p.mu.Unlock()
	if oldest.IsZero() {
		return nil
	}
	checkCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
	defer cancel()
	return p.CheckRetention(checkCtx, oldest)
}

type repairCDCProgressReporter interface {
	MarkProgress(context.Context, scyllacdc.Progress) error
}

type repairCDCConsumerFactory struct {
	sink     RepairCDCSink
	progress *repairCDCProgressGuard
	table    string
	slots    chan struct{}
}

func (f *repairCDCConsumerFactory) CreateChangeConsumer(_ context.Context, input scyllacdc.CreateChangeConsumerInput) (scyllacdc.ChangeConsumer, error) {
	// This library version stores a nil consumer even if the factory returns an
	// error. Return an error-reporting consumer to avoid its shutdown nil panic.
	if input.ProgressReporter == nil || input.TableName != f.table || len(input.StreamID) == 0 {
		return repairCDCFailedConsumer{err: errors.New("invalid authoritative repair CDC consumer input")}, nil
	}
	f.progress.mu.Lock()
	generation := f.progress.generation
	f.progress.mu.Unlock()
	return &repairCDCConsumer{
		sink: f.sink, progress: f.progress, reporter: input.ProgressReporter,
		generation: generation, table: f.table, stream: input.StreamID.String(), slots: f.slots,
	}, nil
}

type repairCDCConsumer struct {
	sink       RepairCDCSink
	progress   RepairCDCProgressManager
	reporter   repairCDCProgressReporter
	generation time.Time
	table      string
	stream     string
	slots      chan struct{}
}

type repairCDCFailedConsumer struct{ err error }

func (c repairCDCFailedConsumer) Consume(context.Context, scyllacdc.Change) error { return c.err }
func (c repairCDCFailedConsumer) QueryCompleted(context.Context, gocql.UUID) error {
	return c.err
}
func (c repairCDCFailedConsumer) End() error { return c.err }

func (c *repairCDCConsumer) Consume(ctx context.Context, change scyllacdc.Change) error {
	if change.StreamID.String() != c.stream || change.Time == (gocql.UUID{}) || change.Time.Version() != 1 {
		return errors.New("invalid authoritative repair CDC stream or position")
	}
	keys, err := repairCDCDecode(change)
	if err != nil {
		return err
	}
	// A frame with no keys is a repair-only discovery toggle: it still advances
	// retention-checked progress but schedules no work.
	return c.apply(ctx, change.Time, keys)
}

func (c *repairCDCConsumer) apply(ctx context.Context, position gocql.UUID, keys []RepairCDCChange) error {
	effectCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
	defer cancel()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-effectCtx.Done():
		return effectCtx.Err()
	}
	if err := c.progress.CheckRetention(effectCtx, position.Time()); err != nil {
		return err
	}
	for _, key := range keys {
		key.Family, key.Table, key.Generation = repairCDCFamily, c.table, c.generation
		key.StreamID, key.Position = c.stream, position
		if err := c.sink.ApplyRepairChange(effectCtx, key); err != nil {
			return err
		}
	}
	if err := effectCtx.Err(); err != nil {
		return err
	}
	return c.reporter.MarkProgress(effectCtx, scyllacdc.Progress{LastProcessedRecordTime: position})
}

func (c *repairCDCConsumer) Empty(ctx context.Context, queriedEnd gocql.UUID) error {
	if queriedEnd == (gocql.UUID{}) || queriedEnd.Version() != 1 {
		return errors.New("repair CDC query completed without an end position")
	}
	return c.apply(ctx, queriedEnd, nil)
}

// The library invokes this only after every delivered effect and iterator Close
// succeeded, including empty streams in nonempty multi-stream queries.
func (c *repairCDCConsumer) QueryCompleted(ctx context.Context, queriedEnd gocql.UUID) error {
	if err := c.Empty(ctx, queriedEnd); err != nil {
		return err
	}
	observer, ok := c.sink.(RepairCDCQueryObserver)
	if !ok {
		return nil
	}
	observeCtx, cancel := context.WithTimeout(ctx, repairCDCTimeout)
	defer cancel()
	select {
	case c.slots <- struct{}{}:
		defer func() { <-c.slots }()
	case <-observeCtx.Done():
		return observeCtx.Err()
	}
	return observer.OnRepairCDCQueryCompleted(observeCtx, c.generation, c.table, c.stream, queriedEnd)
}

func (*repairCDCConsumer) End() error { return nil }

type repairCDCRow interface {
	GetOperation() scyllacdc.OperationType
	GetValue(string) (interface{}, bool)
}

func repairCDCDecode(change scyllacdc.Change) ([]RepairCDCChange, error) {
	if len(change.Delta) > 0 {
		delta := make([]repairCDCRow, 0, len(change.Delta))
		for _, row := range change.Delta {
			if row == nil {
				return nil, errors.New("nil authoritative repair CDC frame")
			}
			delta = append(delta, row)
		}
		if repairCDCBookkeepingOnlyDelta(delta) {
			return nil, nil
		}
	}
	rows := make([]repairCDCRow, 0, len(change.PreImage)+len(change.Delta)+len(change.PostImage))
	for side, group := range [][]*scyllacdc.ChangeRow{change.PreImage, change.Delta, change.PostImage} {
		for _, row := range group {
			if row == nil {
				return nil, errors.New("nil authoritative repair CDC frame")
			}
			if side == 0 && row.GetOperation() != scyllacdc.PreImage ||
				side == 2 && row.GetOperation() != scyllacdc.PostImage ||
				side == 1 && (row.GetOperation() == scyllacdc.PreImage || row.GetOperation() == scyllacdc.PostImage) {
				return nil, errors.New("invalid authoritative repair CDC image operation")
			}
			rows = append(rows, row)
		}
	}
	return repairCDCKeys(rows)
}

// repairCDCBookkeepingColumns are written by the owned writer protocol and by
// repair itself without changing what a projection must contain: the derived
// discovery buckets plus the operation fence and intent that bracket every
// write. Content columns (spec, sku, status, retirement, ...) are absent, so
// any frame that carries one is still verified.
var repairCDCBookkeepingColumns = map[string]bool{
	"namespace_bucket": true, "global_bucket": true, "parent_name_bucket": true,
	"parent_uid_bucket": true, "pending_bucket": true,
	"write_fence": true, "mutation_intent": true,
}

var repairCDCKeyColumns = map[string]bool{"namespace": true, "creation_timestamp": true, "uid": true}

// repairCDCBookkeepingOnlyDelta reports whether every delta row is an Update
// that writes or nulls only repairCDCBookkeepingColumns. Repair rewrites the
// buckets itself and every owned operation, including an aborted status write,
// reserves and settles through the fence and intent, so such frames must not
// feed repair back to itself and restart verification. Forward and reverse
// scans still detect external drift. Rows that cannot enumerate their columns,
// and any other operation or column, are not ignored.
func repairCDCBookkeepingOnlyDelta(rows []repairCDCRow) bool {
	if len(rows) == 0 {
		return false
	}
	touched := false
	for _, row := range rows {
		columns, ok := row.(interface{ GetRawMapData() map[string]interface{} })
		if !ok || row.GetOperation() != scyllacdc.Update {
			return false
		}
		for name, value := range columns.GetRawMapData() {
			column, deleted := strings.CutPrefix(name, "cdc$deleted_")
			switch {
			case deleted:
				if strings.HasPrefix(column, "elements_") {
					if !repairCDCNilValue(value) {
						return false
					}
					continue
				}
				if flag, _ := value.(*bool); flag == nil || !*flag {
					continue
				}
			case strings.HasPrefix(name, "cdc$"), repairCDCKeyColumns[name]:
				continue
			default:
				if repairCDCNilValue(value) {
					continue
				}
				column = name
			}
			if !repairCDCBookkeepingColumns[column] {
				return false
			}
			touched = true
		}
	}
	return touched
}

func repairCDCNilValue(value interface{}) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface:
		return v.IsNil()
	case reflect.Map, reflect.Slice:
		return v.Len() == 0
	}
	return false
}

func repairCDCKeys(rows []repairCDCRow) ([]RepairCDCChange, error) {
	if len(rows) == 0 || len(rows) > repairCDCFrameLimit {
		return nil, errors.New("authoritative repair CDC frame is empty or exceeds its bound")
	}
	keys := make([]RepairCDCChange, 0, len(rows))
	seen := make(map[string]bool)
	for _, row := range rows {
		switch row.GetOperation() {
		case scyllacdc.PreImage, scyllacdc.Update, scyllacdc.Insert,
			scyllacdc.RowDelete, scyllacdc.PartitionDelete, scyllacdc.PostImage:
		default:
			return nil, fmt.Errorf("unsupported authoritative repair CDC operation: %v", row.GetOperation())
		}
		key, err := repairCDCKey(row)
		if err != nil {
			return nil, err
		}
		identity := key.Namespace + "\x00" + key.CreationTimestamp.Format(time.RFC3339Nano) + "\x00" + key.UID
		if !seen[identity] {
			seen[identity] = true
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func repairCDCKey(row repairCDCRow) (RepairCDCChange, error) {
	var key RepairCDCChange
	value, _ := row.GetValue("namespace")
	switch v := value.(type) {
	case string:
		key.Namespace = v
	case *string:
		if v != nil {
			key.Namespace = *v
		}
	}
	value, _ = row.GetValue("creation_timestamp")
	switch v := value.(type) {
	case time.Time:
		key.CreationTimestamp = v.UTC()
	case *time.Time:
		if v != nil {
			key.CreationTimestamp = v.UTC()
		}
	}
	value, _ = row.GetValue("uid")
	switch v := value.(type) {
	case gocql.UUID:
		if v != (gocql.UUID{}) {
			key.UID = v.String()
		}
	case *gocql.UUID:
		if v != nil && *v != (gocql.UUID{}) {
			key.UID = v.String()
		}
	case string:
		key.UID = v
	case *string:
		if v != nil {
			key.UID = *v
		}
	}
	uid, err := gocql.ParseUUID(key.UID)
	if key.Namespace == "" || key.CreationTimestamp.IsZero() || err != nil || uid == (gocql.UUID{}) {
		return RepairCDCChange{}, errors.New("authoritative repair CDC frame lacks a complete partition key")
	}
	key.UID = uid.String()
	return key, nil
}

func repairCDCRetention(raw []byte) (time.Duration, error) {
	readInt := func() (uint32, error) {
		if len(raw) < 4 {
			return 0, errors.New("truncated repair CDC schema extension")
		}
		n := binary.LittleEndian.Uint32(raw[:4])
		raw = raw[4:]
		return n, nil
	}
	readString := func() (string, error) {
		n, err := readInt()
		if err != nil || uint64(n) > uint64(len(raw)) {
			return "", errors.New("invalid repair CDC schema extension string")
		}
		value := string(raw[:n])
		raw = raw[n:]
		return value, nil
	}
	count, err := readInt()
	if err != nil || count > 64 {
		return 0, errors.New("missing or invalid repair CDC schema extension")
	}
	options := make(map[string]string, count)
	for i := uint32(0); i < count; i++ {
		key, err := readString()
		if err != nil {
			return 0, err
		}
		value, err := readString()
		if err != nil {
			return 0, err
		}
		if _, exists := options[key]; exists {
			return 0, errors.New("duplicate repair CDC schema option")
		}
		options[key] = value
	}
	if len(raw) != 0 || options["enabled"] != "true" ||
		options["preimage"] != "full" || options["postimage"] != "true" {
		return 0, errors.New("repair CDC authority requires enabled full preimages and postimages")
	}
	ttl, err := strconv.ParseInt(options["ttl"], 10, 64)
	if err != nil || ttl <= 0 || ttl > int64((time.Duration(1<<63-1))/time.Second) {
		return 0, errors.New("repair CDC authority requires a positive bounded retention TTL")
	}
	return time.Duration(ttl) * time.Second, nil
}

var (
	_ scyllacdc.ChangeConsumerFactory              = (*repairCDCConsumerFactory)(nil)
	_ scyllacdc.QueryCompletedNotificationConsumer = (*repairCDCConsumer)(nil)
)
