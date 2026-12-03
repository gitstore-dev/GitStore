// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productVariantRetainedCopyScope = "ProductVariantRetainedCopy"

func (s *scyllaDatastore) legacyProductVariantWrite(ctx context.Context, write func(context.Context) error) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := s.checkProductVariantRetainedWriteAdmission(ctx); err != nil {
		return err
	}
	return write(ctx)
}

func (s *scyllaDatastore) checkProductVariantRetainedWriteAdmission(ctx context.Context) error {
	control, err := s.readProductVariantRetainedControl(ctx)
	if err != nil {
		return err
	}
	if control != nil {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) checkProductVariantRetainedRecoveryAdmission(ctx context.Context) error {
	control, err := s.readProductVariantRetainedControl(ctx)
	if err != nil {
		return err
	}
	if control != nil && control.Phase == "COPYING" {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantRetainedControl(ctx context.Context) (*productVariantRetainedCopyControl, error) {
	raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedCopyScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		return decodeProductVariantRetainedCopyControl(*raw, s.keyspace)
	}
	return nil, nil
}

var productVariantRetainedCopyNativeColumns = [...]string{
	"namespace_uid", "write_fence", "mutation_intent", "combination_hash", "namespace_bucket",
	"global_bucket", "parent_name_bucket", "parent_uid_bucket", "pending_bucket",
}

type productVariantRetainedCopyControl struct {
	Version                               int
	Keyspace, Generation, Coverage, Epoch string
	Phase, DrainDigest                    string
	QuiescedAt, DrainedAt                 time.Time
	SourceID, SourceVersion               string
	TargetID, TargetVersion               string
}

type productVariantRetainedSourceCopy struct {
	Control    productVariantRetainedCopyControl
	ControlRaw string
	Generation *productVariantProjectionControl
	Source     productVariantProjectionCandidate
	Original   map[string]any
	Shadow     map[string]any
	UID        *productVariantProjectionUIDSnapshot
	Payload    string
}

func decodeProductVariantRetainedCopyControl(raw, keyspace string) (*productVariantRetainedCopyControl, error) {
	var control productVariantRetainedCopyControl
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 64<<10 || !json.Valid([]byte(raw)) || decoder.Decode(&control) != nil ||
		control.Version != 1 || control.Keyspace != keyspace {
		return nil, datastore.ErrRepairRequired
	}
	switch control.Phase {
	case "QUIESCING":
		if !control.QuiescedAt.IsZero() || !control.DrainedAt.IsZero() || control.DrainDigest != "" {
			return nil, datastore.ErrRepairRequired
		}
	case "COPYING":
		if !validProductVariantProjectionDigest(control.DrainDigest) ||
			control.QuiescedAt.IsZero() || control.DrainedAt.Before(control.QuiescedAt) ||
			control.DrainedAt.After(time.Now()) ||
			!control.QuiescedAt.Equal(control.QuiescedAt.UTC().Truncate(time.Millisecond)) ||
			!control.DrainedAt.Equal(control.DrainedAt.UTC().Truncate(time.Millisecond)) {
			return nil, datastore.ErrRepairRequired
		}
	default:
		return nil, datastore.ErrRepairRequired
	}
	for _, raw := range []string{control.Generation, control.Coverage, control.Epoch,
		control.SourceID, control.SourceVersion, control.TargetID, control.TargetVersion} {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil || id.String() != raw {
			return nil, datastore.ErrRepairRequired
		}
	}
	if control.Generation == control.Coverage || control.SourceID == control.TargetID {
		return nil, datastore.ErrRepairRequired
	}
	return &control, nil
}

func (s *scyllaDatastore) beginProductVariantRetainedQuiescence(ctx context.Context, raw string) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	control, err := decodeProductVariantRetainedCopyControl(raw, s.keyspace)
	if err != nil || control.Phase != "QUIESCING" {
		return datastore.ErrInvalidArgument
	}
	generationRaw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, "ProductVariantProjection", translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	if generationRaw == nil {
		return datastore.ErrProjectionNotReady
	}
	generation, err := decodeProductVariantProjectionControl(*generationRaw, s.keyspace)
	if err != nil {
		return err
	}
	if generation.Phase != "VERIFYING" || control.Generation != generation.Generation || control.Coverage != generation.Coverage {
		return datastore.ErrConflict
	}
	frame := &productVariantRetainedSourceCopy{Control: *control, ControlRaw: raw, Generation: generation}
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedCopyScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	if previous != nil {
		stored, err := decodeProductVariantRetainedCopyControl(*previous, s.keyspace)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(*control, *stored) {
			return datastore.ErrConflict
		}
		frame.ControlRaw = *previous
		return s.checkProductVariantRetainedControlWindow(ctx, frame)
	}
	guard := func() error {
		if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
			return err
		}
		if err := s.checkProductVariantRetainedCopySchema(ctx, control); err != nil {
			return err
		}
		current, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedCopyScope, translationTargetMaintenanceRoot, 64<<10)
		if err != nil {
			return err
		}
		if current != nil {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := guard(); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("begin-retained-variant-quiescence", failureBefore); err != nil {
		return err
	}
	if err := guard(); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, productVariantRetainedCopyScope, translationTargetMaintenanceRoot, nil, raw); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("begin-retained-variant-quiescence", failureAfter); err != nil {
		return err
	}
	return s.checkProductVariantRetainedControlWindow(ctx, frame)
}

func (s *scyllaDatastore) checkProductVariantRetainedCopySchema(ctx context.Context, control *productVariantRetainedCopyControl) error {
	for _, source := range []struct{ table, id, version string }{
		{"product_variants_by_namespace", control.SourceID, control.SourceVersion},
		{"product_variants_by_key", control.TargetID, control.TargetVersion},
	} {
		id, version, err := s.readProductVariantRetainedTableIdentity(ctx, source.table)
		if err != nil {
			return err
		}
		if id.String() != source.id || version.String() != source.version {
			return datastore.ErrConflict
		}
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantRetainedTableIdentity(ctx context.Context, table string) (gocql.UUID, gocql.UUID, error) {
	var id, version gocql.UUID
	if err := s.session.Session.Query(`SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?`,
		s.keyspace, table).WithContext(ctx).Consistency(gocql.One).Scan(&id); err != nil {
		return id, version, err
	}
	err := s.session.Session.Query(`SELECT version FROM system_schema.scylla_tables WHERE keyspace_name=? AND table_name=?`,
		s.keyspace, table).WithContext(ctx).Consistency(gocql.One).Scan(&version)
	return id, version, err
}

func (s *scyllaDatastore) readProductVariantRetainedCopyRow(ctx context.Context, table string,
	key productVariantProjectionCandidate) (string, map[string]any, error) {
	var raw string
	err := s.session.Session.Query(`SELECT JSON * FROM `+table+
		` WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		key.Namespace, key.CreationTimestamp, mustParseUUID(key.UID)).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&raw)
	if err != nil {
		return "", nil, fmt.Errorf("scylla: read retained copy %s: %w", table, err)
	}
	row, err := decodeProductVariantStoredEnvelope(raw)
	return raw, row, err
}

func (s *scyllaDatastore) checkProductVariantRetainedSourceCopy(ctx context.Context, frame *productVariantRetainedSourceCopy) error {
	if err := s.checkProductVariantRetainedCopyWindow(ctx, frame); err != nil {
		return err
	}
	uid, err := s.readProductVariantProjectionUIDAuthority(ctx, 13, productVariantClaimProjectionKey{UID: frame.Source.UID})
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
		err == nil && !reflect.DeepEqual(frame.UID, uid) {
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	_, original, err := s.readProductVariantRetainedCopyRow(ctx, "product_variants_by_namespace", frame.Source)
	if errors.Is(err, gocql.ErrNotFound) || err == nil && !reflect.DeepEqual(frame.Original, original) {
		return datastore.ErrConflict
	}
	return err
}

func (s *scyllaDatastore) checkProductVariantRetainedCopyWindow(ctx context.Context, frame *productVariantRetainedSourceCopy) error {
	if frame.Control.Phase != "COPYING" {
		return datastore.ErrProjectionNotReady
	}
	return s.checkProductVariantRetainedControlWindow(ctx, frame)
}

func (s *scyllaDatastore) checkProductVariantRetainedControlWindow(ctx context.Context, frame *productVariantRetainedSourceCopy) error {
	raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedCopyScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	if raw == nil || *raw != frame.ControlRaw {
		return datastore.ErrConflict
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, frame.Generation); err != nil {
		return err
	}
	return s.checkProductVariantRetainedCopySchema(ctx, &frame.Control)
}

func (s *scyllaDatastore) readProductVariantRetainedCopyWindow(ctx context.Context) (*productVariantRetainedSourceCopy, error) {
	return s.readProductVariantRetainedWindow(ctx, "COPYING")
}

func (s *scyllaDatastore) readProductVariantRetainedWindow(ctx context.Context, phase string) (*productVariantRetainedSourceCopy, error) {
	if phase != "COPYING" && phase != "QUIESCING" {
		return nil, datastore.ErrInvalidArgument
	}
	raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedCopyScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	control, err := decodeProductVariantRetainedCopyControl(*raw, s.keyspace)
	if err != nil {
		return nil, err
	}
	if control.Phase != phase {
		return nil, datastore.ErrProjectionNotReady
	}
	generationRaw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, "ProductVariantProjection", translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return nil, err
	}
	if generationRaw == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	generation, err := decodeProductVariantProjectionControl(*generationRaw, s.keyspace)
	if err != nil {
		return nil, err
	}
	if generation.Phase != "VERIFYING" || control.Generation != generation.Generation || control.Coverage != generation.Coverage {
		return nil, datastore.ErrConflict
	}
	return &productVariantRetainedSourceCopy{Control: *control, ControlRaw: *raw, Generation: generation}, nil
}

func (s *scyllaDatastore) prepareProductVariantRetainedSourceCopy(ctx context.Context,
	source productVariantProjectionCandidate) (*productVariantRetainedSourceCopy, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	frame, err := s.readProductVariantRetainedCopyWindow(ctx)
	if err != nil {
		return nil, err
	}
	checkpoint := productVariantProjectionForwardCheckpoint{
		Version: 1, Keyspace: s.keyspace, Generation: frame.Generation.Generation, Coverage: frame.Generation.Coverage, Pending: &source,
	}
	candidateRaw, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantProjectionForwardCheckpoint(string(candidateRaw), s.keyspace, false); err != nil {
		return nil, datastore.ErrInvalidArgument
	}
	frame.Source = source
	frame.UID, err = s.readProductVariantProjectionUIDAuthority(ctx, 13, productVariantClaimProjectionKey{UID: source.UID})
	if err != nil {
		return nil, err
	}
	if frame.UID.Namespace != source.Namespace || !frame.UID.CreationTimestamp.Equal(source.CreationTimestamp) {
		return nil, datastore.ErrConflict
	}
	if frame.UID.NamespaceUID != nil || frame.UID.Name != nil || frame.UID.OperationID != nil || frame.UID.Fence != nil {
		return nil, datastore.ErrRepairRequired
	}
	originalRaw, original, err := s.readProductVariantRetainedCopyRow(ctx, "product_variants_by_namespace", source)
	if err != nil {
		return nil, err
	}
	frame.Original = original
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(originalRaw), &payload); err != nil {
		return nil, err
	}
	columns := ProductVariantByNamespace.Metadata().Columns
	if len(payload) != len(columns) {
		return nil, datastore.ErrRepairRequired
	}
	for _, column := range columns {
		if _, ok := payload[column]; !ok {
			return nil, datastore.ErrRepairRequired
		}
	}
	for _, column := range productVariantRetainedCopyNativeColumns {
		payload[column] = json.RawMessage("null")
	}
	key, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	fence := uuid.NewSHA1(uuid.MustParse(frame.Control.Epoch), key).String()
	payload["write_fence"], err = json.Marshal(fence)
	if err != nil {
		return nil, err
	}
	bytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	frame.Payload = string(bytes)
	if err := s.checkProductVariantRetainedSourceCopy(ctx, frame); err != nil {
		return nil, err
	}
	_, shadow, err := s.readProductVariantRetainedCopyRow(ctx, "product_variants_by_key", source)
	if err != nil && !errors.Is(err, gocql.ErrNotFound) {
		return nil, err
	}
	if err == nil {
		expected, err := decodeProductVariantStoredEnvelope(frame.Payload)
		if err != nil {
			return nil, err
		}
		if len(expected) != len(shadow) {
			return nil, datastore.ErrConflict
		}
		for column := range expected {
			if _, ok := shadow[column]; !ok {
				return nil, datastore.ErrConflict
			}
		}
		for _, column := range append([]string{"namespace", "creation_timestamp", "uid"}, productVariantRetainedCopyNativeColumns[:]...) {
			if !reflect.DeepEqual(expected[column], shadow[column]) {
				return nil, datastore.ErrConflict
			}
		}
		frame.Shadow = shadow
	}
	return frame, nil
}

func (s *scyllaDatastore) compareProductVariantRetainedSourceCopy(ctx context.Context, frame *productVariantRetainedSourceCopy) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if frame == nil {
		return false, datastore.ErrInvalidArgument
	}
	if err := s.checkProductVariantRetainedSourceCopy(ctx, frame); err != nil {
		return false, err
	}
	const step = "copy-retained-variant-source"
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return false, err
	}
	if err := s.checkProductVariantRetainedSourceCopy(ctx, frame); err != nil {
		return false, err
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(frame.Payload), &payload); err != nil {
		return false, err
	}
	columns := append(append([]string(nil), ProductVariantByNamespace.Metadata().Columns...),
		productVariantRetainedCopyNativeColumns[:]...)
	expressions := make([]string, len(columns))
	values := make([]any, len(columns))
	// Column-bound CAS preserves nullable cells and integer tokens without typed-row normalization.
	for i, column := range columns {
		expressions[i], values[i] = "fromJson(?)", string(payload[column])
	}
	statement := `INSERT INTO product_variants_by_key (` + strings.Join(columns, ",") +
		`) VALUES (` + strings.Join(expressions, ",") + `) IF NOT EXISTS`
	expected, err := decodeProductVariantStoredEnvelope(frame.Payload)
	if err != nil {
		return false, err
	}
	if frame.Shadow != nil && !reflect.DeepEqual(frame.Shadow, expected) {
		var assignments, conditions []string
		values = nil
		for _, column := range ProductVariantByNamespace.Metadata().Columns {
			if column == "namespace" || column == "creation_timestamp" || column == "uid" {
				continue
			}
			assignments = append(assignments, column+"=fromJson(?)")
			values = append(values, string(payload[column]))
		}
		values = append(values, frame.Source.Namespace, frame.Source.CreationTimestamp, mustParseUUID(frame.Source.UID))
		// Every old cell participates, including the copy fence and null native authority.
		for _, column := range columns {
			if column == "namespace" || column == "creation_timestamp" || column == "uid" {
				continue
			}
			old, err := json.Marshal(frame.Shadow[column])
			if err != nil {
				return false, err
			}
			conditions = append(conditions, column+"=fromJson(?)")
			values = append(values, string(old))
		}
		statement = `UPDATE product_variants_by_key SET ` + strings.Join(assignments, ",") +
			` WHERE namespace=? AND creation_timestamp=? AND uid=? IF ` + strings.Join(conditions, " AND ")
	}
	applied, err := s.session.Session.Query(statement, values...).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, err
	}
	if err := s.mutations.injector.Inject(step, failureAfter); err != nil {
		return applied, err
	}
	if err := s.checkProductVariantRetainedSourceCopy(ctx, frame); err != nil {
		return applied, err
	}
	_, shadow, err := s.readProductVariantRetainedCopyRow(ctx, "product_variants_by_key", frame.Source)
	if errors.Is(err, gocql.ErrNotFound) {
		return applied, datastore.ErrConflict
	}
	if err != nil {
		return applied, err
	}
	if !reflect.DeepEqual(expected, shadow) {
		return applied, datastore.ErrConflict
	}
	return applied, nil
}

const productVariantRetainedCopyTraversalScope = "ProductVariantRetainedCopyTraversal"
const productVariantRetainedIdentityTraversalScope = "ProductVariantRetainedIdentityTraversal"
const productVariantRetainedLifecycleTraversalScope = "ProductVariantRetainedLifecycleTraversal"
const productVariantRetainedClaimsTraversalScope = "ProductVariantRetainedClaimsTraversal"
const productVariantRetainedClockDrainScope = "ProductVariantRetainedClockDrain"

type productVariantRetainedCopyCheckpoint struct {
	productVariantProjectionForwardCheckpoint
	WindowDigest string
}

type productVariantRetainedClockCheckpoint struct {
	productVariantRetainedCopyCheckpoint
	productVariantRetainedScanObservation
	ClockID, ClockVersion string
	Namespace             string `json:",omitempty"`
}

type productVariantRetainedScanObservation struct {
	ObservationVersion int
	Observations       uint64
	ObservationDigest  string
	ScanStartedAt      time.Time
}

func (work productVariantRetainedScanObservation) validate(base productVariantProjectionForwardCheckpoint, pending, anchor bool) error {
	switch work.ObservationVersion {
	case 0:
		if work.Observations != 0 || work.ObservationDigest != "" || !work.ScanStartedAt.IsZero() {
			return datastore.ErrRepairRequired
		}
	case 1:
		if anchor && (work.Observations != 0 || work.ObservationDigest != "" || !work.ScanStartedAt.IsZero()) ||
			work.Observations == 0 && work.ObservationDigest != "" ||
			work.Observations != 0 && !validProductVariantProjectionDigest(work.ObservationDigest) ||
			!work.ScanStartedAt.IsZero() && !work.ScanStartedAt.Equal(work.ScanStartedAt.UTC().Truncate(time.Millisecond)) ||
			!anchor && (pending || len(base.Cursor) != 0 || base.Exhausted || work.Observations != 0) && work.ScanStartedAt.IsZero() ||
			base.Exhausted && (base.LastScan.IsZero() || base.LastScan.Before(work.ScanStartedAt)) {
			return datastore.ErrRepairRequired
		}
	default:
		return datastore.ErrRepairRequired
	}
	return nil
}

func decodeProductVariantRetainedClockCheckpoint(raw, keyspace string, anchor bool) (*productVariantRetainedClockCheckpoint, error) {
	var work productVariantRetainedClockCheckpoint
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 24<<10 || !utf8.ValidString(raw) || !json.Valid([]byte(raw)) || decoder.Decode(&work) != nil ||
		work.Pending != nil || anchor && work.Namespace != "" || len(work.Namespace) > 253 ||
		!utf8.ValidString(work.Namespace) || strings.ContainsRune(work.Namespace, 0) {
		return nil, datastore.ErrRepairRequired
	}
	for _, value := range []string{work.ClockID, work.ClockVersion} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return nil, datastore.ErrRepairRequired
		}
	}
	if err := work.productVariantRetainedScanObservation.validate(work.productVariantProjectionForwardCheckpoint, work.Namespace != "", anchor); err != nil {
		return nil, err
	}
	base, err := json.Marshal(work.productVariantRetainedCopyCheckpoint)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantRetainedCopyCheckpoint(string(base), keyspace, anchor); err != nil {
		return nil, err
	}
	return &work, nil
}

func decodeProductVariantRetainedCopyCheckpoint(raw, keyspace string, anchor bool) (*productVariantRetainedCopyCheckpoint, error) {
	var work productVariantRetainedCopyCheckpoint
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 24<<10 || !json.Valid([]byte(raw)) || decoder.Decode(&work) != nil ||
		!validProductVariantProjectionDigest(work.WindowDigest) {
		return nil, datastore.ErrRepairRequired
	}
	base, err := json.Marshal(work.productVariantProjectionForwardCheckpoint)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantProjectionForwardCheckpoint(string(base), keyspace, anchor); err != nil {
		return nil, err
	}
	return &work, nil
}

func (s *scyllaDatastore) saveProductVariantRetainedCopyCheckpoint(ctx context.Context, frame *productVariantRetainedSourceCopy,
	scope string, previous *string, next *productVariantRetainedCopyCheckpoint, anchor bool, guards ...func(context.Context) error) error {
	if len(guards) > 1 || len(guards) == 1 && guards[0] == nil {
		return datastore.ErrInvalidArgument
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantRetainedCopyCheckpoint(string(raw), s.keyspace, anchor); err != nil {
		return err
	}
	if next.WindowDigest != fmt.Sprintf("%x", sha256.Sum256([]byte(frame.ControlRaw))) ||
		next.Generation != frame.Generation.Generation || next.Coverage != frame.Generation.Coverage {
		return datastore.ErrConflict
	}
	check := s.checkProductVariantRetainedCopyWindow
	if frame.UID != nil {
		check = s.checkProductVariantRetainedSourceCopy
	}
	guard := func(ctx context.Context) error { return check(ctx, frame) }
	if len(guards) == 1 {
		guard = guards[0]
	}
	step := "advance-retained-variant-copy-lane"
	if anchor {
		step = "advance-retained-variant-copy-anchor"
	}
	if strings.HasPrefix(scope, productVariantRetainedIdentityTraversalScope) {
		step = strings.Replace(step, "-copy-", "-identity-", 1)
	} else if strings.HasPrefix(scope, productVariantRetainedLifecycleTraversalScope) {
		step = strings.Replace(step, "-copy-", "-lifecycle-", 1)
	} else if strings.HasPrefix(scope, productVariantRetainedClaimsTraversalScope) {
		step = strings.Replace(step, "-copy-", "-claims-", 1)
	}
	return s.advanceProductVariantRetainedCursor(ctx, scope, previous, string(raw), step, guard)
}

func (s *scyllaDatastore) advanceProductVariantRetainedCursor(ctx context.Context, scope string, previous *string,
	raw, step string, guard func(context.Context) error) error {
	if err := guard(ctx); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	if err := guard(ctx); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, scope, translationTargetMaintenanceRoot, previous, raw); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject(step, failureAfter); err != nil {
		return err
	}
	return guard(ctx)
}

type productVariantRetainedLookupEvidence struct {
	Table, Column, Value string
	ID, Version          gocql.UUID
	Row                  map[string]any
}

type productVariantRetainedIdentityEvidence struct {
	Copy    *productVariantRetainedSourceCopy
	Lookups []productVariantRetainedLookupEvidence
}

func productVariantRetainedIdentityLookups(original map[string]any) ([]productVariantRetainedLookupEvidence, error) {
	name, ok := original["name"].(string)
	if !ok || name == "" || len(name) > 253 || !utf8.ValidString(name) || strings.ContainsRune(name, 0) {
		return nil, datastore.ErrRepairRequired
	}
	lookups := []productVariantRetainedLookupEvidence{{Table: "product_variants_by_name", Column: "name", Value: name}}
	if original["sku"] != nil {
		sku, ok := original["sku"].(string)
		if !ok || len(sku) > 4096 || !utf8.ValidString(sku) || strings.ContainsRune(sku, 0) {
			return nil, datastore.ErrRepairRequired
		}
		if sku != "" {
			lookups = append(lookups, productVariantRetainedLookupEvidence{Table: "product_variants_by_sku", Column: "sku", Value: sku})
		}
	}
	return lookups, nil
}

func (s *scyllaDatastore) readProductVariantRetainedLookup(ctx context.Context, copy *productVariantRetainedSourceCopy,
	table, column, value string) (*productVariantRetainedLookupEvidence, error) {
	if table != "product_variants_by_name" || column != "name" {
		if table != "product_variants_by_sku" || column != "sku" {
			return nil, datastore.ErrInvalidArgument
		}
	}
	evidence := &productVariantRetainedLookupEvidence{Table: table, Column: column, Value: value}
	id, version, err := s.readProductVariantRetainedTableIdentity(ctx, table)
	if err != nil {
		return nil, err
	}
	evidence.ID, evidence.Version = id, version
	var raw string
	err = s.session.Session.Query(`SELECT JSON * FROM `+table+` WHERE namespace=? AND `+column+`=?`,
		copy.Source.Namespace, value).WithContext(ctx).Consistency(gocql.Serial).Scan(&raw)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrRepairRequired
	}
	if err != nil {
		return nil, err
	}
	evidence.Row, err = decodeProductVariantStoredEnvelope(raw)
	if err != nil {
		return nil, err
	}
	if len(evidence.Row) != 4 {
		return nil, datastore.ErrRepairRequired
	}
	for _, key := range []string{"namespace", "creation_timestamp", "uid", column} {
		actual, ok := evidence.Row[key]
		if !ok {
			return nil, datastore.ErrRepairRequired
		}
		if !reflect.DeepEqual(actual, copy.Original[key]) {
			return nil, datastore.ErrConflict
		}
	}
	return evidence, nil
}

func (s *scyllaDatastore) checkProductVariantRetainedIdentitySource(ctx context.Context, copy *productVariantRetainedSourceCopy) error {
	if err := s.checkProductVariantRetainedSourceCopy(ctx, copy); err != nil {
		return err
	}
	_, shadow, err := s.readProductVariantRetainedCopyRow(ctx, "product_variants_by_key", copy.Source)
	if errors.Is(err, gocql.ErrNotFound) || err == nil && !reflect.DeepEqual(shadow, copy.Shadow) {
		return datastore.ErrConflict
	}
	return err
}

func (s *scyllaDatastore) checkProductVariantRetainedIdentity(ctx context.Context, frame *productVariantRetainedIdentityEvidence) error {
	if err := s.checkProductVariantRetainedIdentitySource(ctx, frame.Copy); err != nil {
		return err
	}
	for _, expected := range frame.Lookups {
		current, err := s.readProductVariantRetainedLookup(ctx, frame.Copy, expected.Table, expected.Column, expected.Value)
		if errors.Is(err, datastore.ErrRepairRequired) {
			return datastore.ErrConflict
		}
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(&expected, current) {
			return datastore.ErrConflict
		}
	}
	return s.checkProductVariantRetainedIdentitySource(ctx, frame.Copy)
}

func (s *scyllaDatastore) prepareProductVariantRetainedIdentity(ctx context.Context,
	source productVariantProjectionCandidate) (*productVariantRetainedIdentityEvidence, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	copy, err := s.prepareProductVariantRetainedSourceCopy(ctx, source)
	if err != nil {
		return nil, err
	}
	if copy.Shadow == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	expected, err := decodeProductVariantStoredEnvelope(copy.Payload)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(expected, copy.Shadow) {
		return nil, datastore.ErrConflict
	}
	lookups, err := productVariantRetainedIdentityLookups(copy.Original)
	if err != nil {
		return nil, err
	}
	frame := &productVariantRetainedIdentityEvidence{Copy: copy}
	for _, lookup := range lookups {
		evidence, err := s.readProductVariantRetainedLookup(ctx, copy, lookup.Table, lookup.Column, lookup.Value)
		if err != nil {
			return nil, err
		}
		frame.Lookups = append(frame.Lookups, *evidence)
	}
	if err := s.checkProductVariantRetainedIdentity(ctx, frame); err != nil {
		return nil, err
	}
	return frame, nil
}

func (s *scyllaDatastore) verifyProductVariantRetainedIdentity(ctx context.Context, frame *productVariantRetainedIdentityEvidence) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	if frame == nil || frame.Copy == nil || frame.Copy.Shadow == nil || len(frame.Lookups) < 1 || len(frame.Lookups) > 2 {
		return datastore.ErrInvalidArgument
	}
	lookups, err := productVariantRetainedIdentityLookups(frame.Copy.Original)
	if err != nil {
		return err
	}
	if len(lookups) != len(frame.Lookups) {
		return datastore.ErrInvalidArgument
	}
	for i, expected := range lookups {
		actual := frame.Lookups[i]
		if actual.Table != expected.Table || actual.Column != expected.Column || actual.Value != expected.Value ||
			actual.ID == (gocql.UUID{}) || actual.Version == (gocql.UUID{}) {
			return datastore.ErrInvalidArgument
		}
	}
	if err := s.checkProductVariantRetainedIdentity(ctx, frame); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("verify-retained-variant-identity", failureBefore); err != nil {
		return err
	}
	// Locator correspondence is not exclusive ownership or permission to adopt native claims.
	return s.checkProductVariantRetainedIdentity(ctx, frame)
}

type productVariantRetainedReceiptEvidence struct {
	ID, Version gocql.UUID
	Row         map[string]any
}

type productVariantRetainedClaimProof struct {
	Copy  *productVariantRetainedSourceCopy
	Check func(context.Context) error
}

// Reservations remain provisional; this does not adopt source or UID authority.
func (s *scyllaDatastore) stageProductVariantRetainedClaims(ctx context.Context, namespaceUID string, source productVariantProjectionCandidate) error {
	_, err := s.stageProductVariantRetainedClaimsWithProof(ctx, namespaceUID, source, "")
	return err
}

func (s *scyllaDatastore) stageProductVariantRetainedClaimsWithProof(ctx context.Context, namespaceUID string,
	source productVariantProjectionCandidate, window string) (*productVariantRetainedClaimProof, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	namespace, err := uuid.Parse(namespaceUID)
	if err != nil || namespace == uuid.Nil || namespace.String() != namespaceUID {
		return nil, datastore.ErrInvalidArgument
	}
	identity, err := s.prepareProductVariantRetainedIdentity(ctx, source)
	if err != nil {
		return nil, err
	}
	if window != "" && identity.Copy.ControlRaw != window {
		return nil, datastore.ErrConflict
	}
	receipt, err := s.readProductVariantRetainedReceipt(ctx, identity.Copy)
	if err != nil {
		return nil, err
	}
	if identity.Copy.Original["translation_retired"] != false {
		return nil, datastore.ErrProjectionNotReady
	}
	lifecycle := &productVariantRetainedLifecycleEvidence{Copy: identity.Copy, Receipt: *receipt}
	repositoryUID := ""
	if value := identity.Copy.Original["repository_id"]; value != nil {
		var ok bool
		repositoryUID, ok = value.(string)
		if !ok {
			return nil, datastore.ErrRepairRequired
		}
	}
	checkNamespace := func(ctx context.Context) error {
		current, err := s.getNamespaceUIDByName(ctx, source.Namespace)
		if errors.Is(err, datastore.ErrNotFound) {
			return datastore.ErrProjectionNotReady
		}
		if err != nil {
			return err
		}
		if current.String() != namespaceUID {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := checkNamespace(ctx); err != nil {
		return nil, err
	}
	domain, err := s.readProductVariantParentReadDomain(ctx, source.Namespace, namespaceUID, repositoryUID, false)
	if err != nil {
		return nil, err
	}
	targets := make([]productVariantRetainedLookupEvidence, len(identity.Lookups))
	for i, lookup := range identity.Lookups {
		table := "product_variant_names_by_key"
		if lookup.Column == "sku" {
			table = "product_variant_skus_by_key"
		}
		id, version, err := s.readProductVariantRetainedTableIdentity(ctx, table)
		if err != nil {
			return nil, err
		}
		iter := s.session.Session.Query(`SELECT column_name,type,kind FROM system_schema.columns
			WHERE keyspace_name=? AND table_name=? LIMIT 8`, s.keyspace, table).
			WithContext(ctx).Consistency(gocql.One).PageSize(8).Iter()
		columns := make(map[string]string, 8)
		kinds := make(map[string]string, 8)
		var column, kind, position string
		for iter.Scan(&column, &kind, &position) {
			columns[column] = kind
			kinds[column] = position
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
		if len(columns) != 7 {
			return nil, datastore.ErrRepairRequired
		}
		for column, kind := range map[string]string{
			"namespace": "text", lookup.Column: "text", "uid": "uuid", "creation_timestamp": "timestamp",
			"operation_id": "text", "write_fence": "text", "claim_bucket": "text",
		} {
			position := "regular"
			if column == "namespace" || column == lookup.Column {
				position = "partition_key"
			}
			if columns[column] != kind || kinds[column] != position {
				return nil, datastore.ErrRepairRequired
			}
		}
		currentID, currentVersion, err := s.readProductVariantRetainedTableIdentity(ctx, table)
		if err != nil {
			return nil, err
		}
		if currentID != id || currentVersion != version {
			return nil, datastore.ErrConflict
		}
		targets[i] = productVariantRetainedLookupEvidence{Table: table, ID: id, Version: version}
	}
	check := func(ctx context.Context) error {
		if err := s.checkProductVariantRetainedIdentity(ctx, identity); err != nil {
			return err
		}
		if err := s.checkProductVariantRetainedLifecycle(ctx, lifecycle); err != nil {
			return err
		}
		if err := checkNamespace(ctx); err != nil {
			return err
		}
		current, err := s.readProductVariantParentReadDomain(ctx, source.Namespace, namespaceUID, repositoryUID, true)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(domain, current) {
			return datastore.ErrConflict
		}
		for _, target := range targets {
			id, version, err := s.readProductVariantRetainedTableIdentity(ctx, target.Table)
			if err != nil {
				return err
			}
			if id != target.ID || version != target.Version {
				return datastore.ErrConflict
			}
		}
		return s.checkProductVariantRetainedCopyWindow(ctx, identity.Copy)
	}
	key, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	fence, ok := identity.Copy.Shadow["write_fence"].(string)
	if !ok || fence == "" {
		return nil, datastore.ErrRepairRequired
	}
	owner := productVariantClaimOwner{
		VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp, WriteFence: fence,
		OperationID: uuid.NewSHA1(uuid.MustParse(identity.Copy.Control.Epoch),
			[]byte("product-variant-retained-claims/v1/"+namespaceUID+"/"+string(key))).String(),
	}
	for _, lookup := range identity.Lookups {
		step := "stage-retained-variant-" + lookup.Column
		if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
			return nil, err
		}
		if err := check(ctx); err != nil {
			return nil, err
		}
		current, err := s.readProductVariantClaimOwner(ctx, namespaceUID, lookup.Value, lookup.Column == "sku")
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return nil, err
		}
		if err == nil && current.Owned {
			return nil, datastore.ErrConflict
		}
		// COPY staging uses its captured window proof, not native recovery admission.
		if err := s.reserveProductVariantClaimSlotWithAdmission(ctx, namespaceUID, lookup.Value, lookup.Column == "sku", owner, check); err != nil {
			return nil, err
		}
		if err := s.mutations.injector.Inject(step, failureAfter); err != nil {
			return nil, err
		}
		current, err = s.readProductVariantClaimOwner(ctx, namespaceUID, lookup.Value, lookup.Column == "sku")
		if err != nil {
			return nil, err
		}
		if current.Owned || current.Closed || !productVariantClaimOwnerMatches(current, owner) ||
			current.DiscoveryBucket == nil || *current.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(source.UID)) {
			return nil, datastore.ErrConflict
		}
		if err := check(ctx); err != nil {
			return nil, err
		}
	}
	proof := &productVariantRetainedClaimProof{Copy: identity.Copy}
	proof.Check = func(ctx context.Context) error {
		if err := check(ctx); err != nil {
			return err
		}
		for _, lookup := range identity.Lookups {
			current, err := s.readProductVariantClaimOwner(ctx, namespaceUID, lookup.Value, lookup.Column == "sku")
			if errors.Is(err, datastore.ErrNotFound) {
				return datastore.ErrConflict
			}
			if err != nil {
				return err
			}
			if current.Owned || current.Closed || !productVariantClaimOwnerMatches(current, owner) ||
				current.DiscoveryBucket == nil || *current.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(source.UID)) {
				return datastore.ErrConflict
			}
		}
		return check(ctx)
	}
	return proof, nil
}

type productVariantRetainedLifecycleEvidence struct {
	Copy    *productVariantRetainedSourceCopy
	Receipt productVariantRetainedReceiptEvidence
}

func validateProductVariantRetainedReceipt(original, receipt map[string]any) error {
	retired, ok := original["translation_retired"].(bool)
	if !ok || original["kind"] != "ProductVariant" || original["api_version"] != "catalog.gitstore.dev/v1beta1" ||
		len(receipt) != 5 || receipt["kind"] != "ProductVariant" {
		return datastore.ErrRepairRequired
	}
	state, ok := receipt["retired"].(bool)
	if !ok {
		return datastore.ErrRepairRequired
	}
	if state != retired {
		return datastore.ErrConflict
	}
	for _, column := range []string{"namespace", "creation_timestamp", "uid"} {
		value, ok := receipt[column]
		if !ok || value == nil {
			return datastore.ErrRepairRequired
		}
		if !reflect.DeepEqual(value, original[column]) {
			return datastore.ErrConflict
		}
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantRetainedReceipt(ctx context.Context, copy *productVariantRetainedSourceCopy) (*productVariantRetainedReceiptEvidence, error) {
	id, version, err := s.readProductVariantRetainedTableIdentity(ctx, "translation_target_tombstones_by_uid")
	if err != nil {
		return nil, err
	}
	var raw string
	err = s.session.Session.Query(`SELECT JSON * FROM translation_target_tombstones_by_uid
		WHERE kind='ProductVariant' AND uid=?`, mustParseUUID(copy.Source.UID)).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&raw)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrRepairRequired
	}
	if err != nil {
		return nil, err
	}
	row, err := decodeProductVariantStoredEnvelope(raw)
	if err != nil {
		return nil, err
	}
	if err := validateProductVariantRetainedReceipt(copy.Original, row); err != nil {
		return nil, err
	}
	return &productVariantRetainedReceiptEvidence{ID: id, Version: version, Row: row}, nil
}

func (s *scyllaDatastore) checkProductVariantRetainedLifecycle(ctx context.Context, frame *productVariantRetainedLifecycleEvidence) error {
	if err := s.checkProductVariantRetainedIdentitySource(ctx, frame.Copy); err != nil {
		return err
	}
	current, err := s.readProductVariantRetainedReceipt(ctx, frame.Copy)
	if errors.Is(err, datastore.ErrRepairRequired) {
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(&frame.Receipt, current) {
		return datastore.ErrConflict
	}
	return s.checkProductVariantRetainedIdentitySource(ctx, frame.Copy)
}

func (s *scyllaDatastore) prepareProductVariantRetainedLifecycle(ctx context.Context, source productVariantProjectionCandidate) (*productVariantRetainedLifecycleEvidence, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	copy, err := s.prepareProductVariantRetainedSourceCopy(ctx, source)
	if err != nil {
		return nil, err
	}
	if copy.Shadow == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	expected, err := decodeProductVariantStoredEnvelope(copy.Payload)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(expected, copy.Shadow) {
		return nil, datastore.ErrConflict
	}
	if _, ok := copy.Original["translation_retired"].(bool); !ok ||
		copy.Original["kind"] != "ProductVariant" || copy.Original["api_version"] != "catalog.gitstore.dev/v1beta1" {
		return nil, datastore.ErrRepairRequired
	}
	receipt, err := s.readProductVariantRetainedReceipt(ctx, copy)
	if err != nil {
		return nil, err
	}
	frame := &productVariantRetainedLifecycleEvidence{Copy: copy, Receipt: *receipt}
	if err := s.checkProductVariantRetainedLifecycle(ctx, frame); err != nil {
		return nil, err
	}
	return frame, nil
}

func (s *scyllaDatastore) verifyProductVariantRetainedLifecycle(ctx context.Context, frame *productVariantRetainedLifecycleEvidence) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	if frame == nil || frame.Copy == nil || frame.Copy.Shadow == nil ||
		frame.Receipt.ID == (gocql.UUID{}) || frame.Receipt.Version == (gocql.UUID{}) {
		return datastore.ErrInvalidArgument
	}
	if err := validateProductVariantRetainedReceipt(frame.Copy.Original, frame.Receipt.Row); err != nil {
		return err
	}
	if err := s.checkProductVariantRetainedLifecycle(ctx, frame); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("verify-retained-variant-lifecycle", failureBefore); err != nil {
		return err
	}
	return s.checkProductVariantRetainedLifecycle(ctx, frame)
}

const productVariantRetainedScheduleScope = "ProductVariantRetainedCopySchedule"

type productVariantRetainedScheduleCheckpoint struct {
	Version, Next                  int
	Keyspace, Generation, Coverage string
	WindowDigest                   string
}

func decodeProductVariantRetainedScheduleCheckpoint(raw, keyspace string) (*productVariantRetainedScheduleCheckpoint, error) {
	var work productVariantRetainedScheduleCheckpoint
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 24<<10 || !json.Valid([]byte(raw)) || decoder.Decode(&work) != nil ||
		(work.Version != 1 && work.Version != 2) || work.Keyspace != keyspace || work.Next < 0 ||
		work.Next >= 4 || work.Version == 1 && work.Next >= 3 ||
		!validProductVariantProjectionDigest(work.WindowDigest) {
		return nil, datastore.ErrRepairRequired
	}
	for _, value := range []string{work.Generation, work.Coverage} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return nil, datastore.ErrRepairRequired
		}
	}
	if work.Generation == work.Coverage {
		return nil, datastore.ErrRepairRequired
	}
	return &work, nil
}

func (s *scyllaDatastore) recoverProductVariantRetainedMaintenanceTurn(ctx context.Context) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	handoff, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedCopyScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil || handoff == nil {
		return err
	}
	control, err := decodeProductVariantRetainedCopyControl(*handoff, s.keyspace)
	if err != nil {
		return err
	}
	if control.Phase == "QUIESCING" {
		return errors.Join(datastore.ErrProjectionNotReady, s.recoverProductVariantRetainedClockDrainTurn(ctx),
			s.observeProductVariantRetainedCDCTurn(ctx))
	}
	frame, err := s.readProductVariantRetainedCopyWindow(ctx)
	if err != nil {
		return err
	}
	if frame.ControlRaw != *handoff {
		return datastore.ErrConflict
	}
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedScheduleScope, translationTargetMaintenanceRoot, 24<<10)
	if err != nil {
		return err
	}
	current := &productVariantRetainedScheduleCheckpoint{
		Version: 2, Keyspace: s.keyspace, Generation: frame.Generation.Generation,
		Coverage: frame.Generation.Coverage, WindowDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(frame.ControlRaw))),
	}
	selected := -1
	if previous != nil {
		stored, err := decodeProductVariantRetainedScheduleCheckpoint(*previous, s.keyspace)
		if err != nil {
			return err
		}
		if stored.Generation == current.Generation && stored.Coverage == current.Coverage && stored.WindowDigest == current.WindowDigest {
			selected = stored.Next
			current.Next = (selected + 1) % 4
		}
	}
	raw, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("schedule-retained-variant-traversal", failureBefore); err != nil {
		return err
	}
	if err := s.checkProductVariantRetainedCopyWindow(ctx, frame); err != nil {
		return err
	}
	// Advance before work so a timed-out or interrupted lane cannot monopolize scheduling.
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, productVariantRetainedScheduleScope, translationTargetMaintenanceRoot, previous, string(raw)); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("schedule-retained-variant-traversal", failureAfter); err != nil {
		return err
	}
	if err := s.checkProductVariantRetainedCopyWindow(ctx, frame); err != nil {
		return err
	}
	switch selected {
	case 0:
		return s.recoverProductVariantRetainedCopyTurn(ctx)
	case 1:
		return s.recoverProductVariantRetainedIdentityTurn(ctx)
	case 2:
		return s.recoverProductVariantRetainedLifecycleTurn(ctx)
	case 3:
		return s.recoverProductVariantRetainedClaimsTurn(ctx)
	default:
		return nil
	}
}

func (s *scyllaDatastore) recoverProductVariantRetainedCopyTurn(ctx context.Context) error {
	return s.recoverProductVariantRetainedSourceTurn(ctx, productVariantRetainedCopyTraversalScope,
		func(ctx context.Context, window *productVariantRetainedSourceCopy, source productVariantProjectionCandidate) (*productVariantRetainedSourceCopy, func(context.Context) error, error) {
			copy, err := s.prepareProductVariantRetainedSourceCopy(ctx, source)
			if err != nil {
				return nil, nil, err
			}
			if copy.ControlRaw != window.ControlRaw {
				return nil, nil, datastore.ErrConflict
			}
			_, err = s.compareProductVariantRetainedSourceCopy(ctx, copy)
			return copy, nil, err
		})
}

func (s *scyllaDatastore) recoverProductVariantRetainedIdentityTurn(ctx context.Context) error {
	return s.recoverProductVariantRetainedSourceTurn(ctx, productVariantRetainedIdentityTraversalScope,
		func(ctx context.Context, window *productVariantRetainedSourceCopy, source productVariantProjectionCandidate) (*productVariantRetainedSourceCopy, func(context.Context) error, error) {
			evidence, err := s.prepareProductVariantRetainedIdentity(ctx, source)
			if err != nil {
				return nil, nil, err
			}
			if evidence.Copy.ControlRaw != window.ControlRaw {
				return nil, nil, datastore.ErrConflict
			}
			guard := func(ctx context.Context) error { return s.checkProductVariantRetainedIdentity(ctx, evidence) }
			return evidence.Copy, guard, s.verifyProductVariantRetainedIdentity(ctx, evidence)
		})
}

func (s *scyllaDatastore) recoverProductVariantRetainedLifecycleTurn(ctx context.Context) error {
	return s.recoverProductVariantRetainedSourceTurn(ctx, productVariantRetainedLifecycleTraversalScope,
		func(ctx context.Context, window *productVariantRetainedSourceCopy, source productVariantProjectionCandidate) (*productVariantRetainedSourceCopy, func(context.Context) error, error) {
			evidence, err := s.prepareProductVariantRetainedLifecycle(ctx, source)
			if err != nil {
				return nil, nil, err
			}
			if evidence.Copy.ControlRaw != window.ControlRaw {
				return nil, nil, datastore.ErrConflict
			}
			guard := func(ctx context.Context) error { return s.checkProductVariantRetainedLifecycle(ctx, evidence) }
			return evidence.Copy, guard, s.verifyProductVariantRetainedLifecycle(ctx, evidence)
		})
}

func (s *scyllaDatastore) recoverProductVariantRetainedClaimsTurn(ctx context.Context) error {
	return s.recoverProductVariantRetainedSourceTurn(ctx, productVariantRetainedClaimsTraversalScope,
		func(ctx context.Context, window *productVariantRetainedSourceCopy, source productVariantProjectionCandidate) (*productVariantRetainedSourceCopy, func(context.Context) error, error) {
			evidence, err := s.prepareProductVariantRetainedLifecycle(ctx, source)
			if err != nil {
				return nil, nil, err
			}
			if evidence.Copy.ControlRaw != window.ControlRaw {
				return nil, nil, datastore.ErrConflict
			}
			if evidence.Copy.Original["translation_retired"] == true {
				guard := func(ctx context.Context) error { return s.checkProductVariantRetainedLifecycle(ctx, evidence) }
				return evidence.Copy, guard, s.verifyProductVariantRetainedLifecycle(ctx, evidence)
			}
			namespaceUID, err := s.getNamespaceUIDByName(ctx, source.Namespace)
			if err != nil {
				return nil, nil, err
			}
			proof, err := s.stageProductVariantRetainedClaimsWithProof(ctx, namespaceUID.String(), source, window.ControlRaw)
			if err != nil {
				return nil, nil, err
			}
			return proof.Copy, proof.Check, proof.Check(ctx)
		})
}

func (s *scyllaDatastore) recoverProductVariantRetainedSourceTurn(ctx context.Context, rootScope string,
	consume func(context.Context, *productVariantRetainedSourceCopy, productVariantProjectionCandidate) (*productVariantRetainedSourceCopy, func(context.Context) error, error)) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	if (rootScope != productVariantRetainedCopyTraversalScope && rootScope != productVariantRetainedIdentityTraversalScope &&
		rootScope != productVariantRetainedLifecycleTraversalScope && rootScope != productVariantRetainedClaimsTraversalScope) || consume == nil {
		return datastore.ErrInvalidArgument
	}
	frame, err := s.readProductVariantRetainedCopyWindow(ctx)
	if err != nil {
		return err
	}
	if err := s.checkProductVariantRetainedCopyWindow(ctx, frame); err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(frame.ControlRaw)))
	fresh := func(shard int) *productVariantRetainedCopyCheckpoint {
		return &productVariantRetainedCopyCheckpoint{
			productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
				Version: 1, Keyspace: s.keyspace, Generation: frame.Generation.Generation, Coverage: frame.Generation.Coverage, Shard: shard,
			}, WindowDigest: digest,
		}
	}
	read := func(scope string, shard int, anchor bool) (*string, *productVariantRetainedCopyCheckpoint, error) {
		raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 24<<10)
		next := fresh(shard)
		if err != nil || raw == nil {
			return raw, next, err
		}
		stored, err := decodeProductVariantRetainedCopyCheckpoint(*raw, s.keyspace, anchor)
		if err != nil {
			return raw, nil, err
		}
		if !anchor && stored.Shard != shard {
			return raw, nil, datastore.ErrRepairRequired
		}
		if stored.WindowDigest == digest && stored.Generation == frame.Generation.Generation && stored.Coverage == frame.Generation.Coverage {
			next = stored
		}
		return raw, next, nil
	}
	previous, anchor, err := read(rootScope, 0, true)
	if err != nil {
		return err
	}
	if previous == nil {
		return s.saveProductVariantRetainedCopyCheckpoint(ctx, frame, rootScope, previous, anchor, true)
	}
	stored, err := decodeProductVariantRetainedCopyCheckpoint(*previous, s.keyspace, true)
	if err != nil {
		return err
	}
	if stored.WindowDigest != digest || stored.Generation != frame.Generation.Generation || stored.Coverage != frame.Generation.Coverage {
		return s.saveProductVariantRetainedCopyCheckpoint(ctx, frame, rootScope, previous, anchor, true)
	}
	scope := fmt.Sprintf("%s/%02d", rootScope, anchor.Shard)
	laneRaw, lane, workErr := read(scope, anchor.Shard, false)
	if workErr == nil {
		if lane.Pending != nil {
			copy, guard, err := consume(ctx, frame, *lane.Pending)
			workErr = err
			if err == nil {
				lane.Pending = nil
				if guard == nil {
					workErr = s.saveProductVariantRetainedCopyCheckpoint(ctx, copy, scope, laneRaw, lane, false)
				} else {
					workErr = s.saveProductVariantRetainedCopyCheckpoint(ctx, copy, scope, laneRaw, lane, false, guard)
				}
			}
		} else if !lane.Exhausted || time.Since(lane.LastScan) >= time.Minute || time.Since(lane.LastScan) < 0 {
			if lane.Exhausted {
				lane.Cursor, lane.Exhausted, lane.LastScan = nil, false, time.Time{}
			}
			key, cursor, err := s.readProductVariantClaimProjectionPage(ctx, 16, anchor.Shard, lane.Cursor)
			workErr = err
			if invalidProductVariantPagingState(err, lane.Cursor) {
				lane.Cursor = nil
				workErr = errors.Join(datastore.ErrRepairRequired, err,
					s.saveProductVariantRetainedCopyCheckpoint(ctx, frame, scope, laneRaw, lane, false))
			}
			if err == nil {
				if key != nil {
					lane.Pending = &productVariantProjectionCandidate{
						Namespace: key.Namespace, CreationTimestamp: key.CreationTimestamp, UID: key.UID,
					}
				}
				lane.Cursor, lane.Exhausted = cursor, len(cursor) == 0
				if lane.Exhausted {
					lane.LastScan = time.Now().UTC().Truncate(time.Millisecond)
				}
				workErr = s.saveProductVariantRetainedCopyCheckpoint(ctx, frame, scope, laneRaw, lane, false)
			}
		}
	}
	// Other shards still make progress when this source remains held; scheduling is not census proof.
	anchor.Shard = (anchor.Shard + 1) % 64
	return errors.Join(workErr, s.saveProductVariantRetainedCopyCheckpoint(ctx, frame,
		rootScope, previous, anchor, true))
}

const productVariantRetainedCDCObservationScope = "ProductVariantRetainedCDCObservation"

type productVariantRetainedCDCObservation struct {
	Version                               int
	Keyspace, Generation, Coverage        string
	WindowDigest, SourceID, SourceVersion string
	Epoch                                 string
	ReadThrough                           time.Time
}

func decodeProductVariantRetainedCDCObservation(raw, keyspace string) (*productVariantRetainedCDCObservation, error) {
	var observation productVariantRetainedCDCObservation
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 4096 || !utf8.ValidString(raw) || !json.Valid([]byte(raw)) || decoder.Decode(&observation) != nil ||
		observation.Version != 1 || observation.Keyspace != keyspace || !validProductVariantProjectionDigest(observation.WindowDigest) ||
		observation.ReadThrough.IsZero() || !observation.ReadThrough.Equal(observation.ReadThrough.UTC().Truncate(time.Millisecond)) {
		return nil, datastore.ErrRepairRequired
	}
	for _, value := range []string{observation.Generation, observation.Coverage, observation.SourceID, observation.SourceVersion, observation.Epoch} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return nil, datastore.ErrRepairRequired
		}
	}
	return &observation, nil
}

func decodeProductVariantTableReadFrontier(raw []byte) (*productVariantTableReadFrontier, error) {
	var frontier productVariantTableReadFrontier
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if len(raw) > 4096 || !utf8.Valid(raw) || !json.Valid(raw) || decoder.Decode(&frontier) != nil ||
		frontier.Version != 1 || frontier.Keyspace == "" || frontier.Table != "product_variants_by_namespace" {
		return nil, datastore.ErrRepairRequired
	}
	for _, value := range []string{frontier.ID, frontier.SchemaVersion, frontier.Epoch} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return nil, datastore.ErrRepairRequired
		}
	}
	return &frontier, nil
}

func (s *scyllaDatastore) observeProductVariantRetainedCDCTurn(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	frame, err := s.readProductVariantRetainedWindow(ctx, "QUIESCING")
	if err != nil {
		return err
	}
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantRetainedCDCObservationScope, translationTargetMaintenanceRoot, 4096)
	if err != nil {
		return err
	}
	var prior *productVariantRetainedCDCObservation
	if previous != nil {
		prior, err = decodeProductVariantRetainedCDCObservation(*previous, s.keyspace)
		if err != nil {
			return err
		}
	}
	read := func(ctx context.Context) (*productVariantRetainedCDCObservation, error) {
		if err := s.checkProductVariantRetainedControlWindow(ctx, frame); err != nil {
			return nil, err
		}
		bounds, err := s.Bounds(ctx)
		if err != nil {
			return nil, err
		}
		progress, err := s.LoadProgress(ctx, "ProductVariant:"+productVariantTableReadFrontierStream)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, err
		}
		frontier, err := decodeProductVariantTableReadFrontier(progress.Position)
		if err != nil {
			return nil, err
		}
		if frontier.Keyspace != s.keyspace || frontier.ID != frame.Control.SourceID || frontier.SchemaVersion != frame.Control.SourceVersion ||
			frontier.Epoch != bounds.Epoch || progress.UpdatedAt.IsZero() || progress.UpdatedAt.After(time.Now().UTC()) {
			return nil, datastore.ErrProjectionNotReady
		}
		return &productVariantRetainedCDCObservation{
			Version: 1, Keyspace: s.keyspace, Generation: frame.Generation.Generation, Coverage: frame.Generation.Coverage,
			WindowDigest: fmt.Sprintf("%x", sha256.Sum256([]byte(frame.ControlRaw))),
			SourceID:     frontier.ID, SourceVersion: frontier.SchemaVersion, Epoch: frontier.Epoch, ReadThrough: progress.UpdatedAt,
		}, nil
	}
	next, err := read(ctx)
	if err != nil {
		return err
	}
	guard := func(ctx context.Context) error {
		current, err := read(ctx)
		if err != nil {
			return err
		}
		currentThrough := current.ReadThrough
		current.ReadThrough = next.ReadThrough
		if *current != *next || currentThrough.Before(next.ReadThrough) {
			return datastore.ErrConflict
		}
		return nil
	}
	if prior != nil && *prior == *next {
		return guard(ctx)
	}
	if prior != nil {
		before, current := *prior, *next
		before.ReadThrough, current.ReadThrough = time.Time{}, time.Time{}
		if before == current && next.ReadThrough.Before(prior.ReadThrough) {
			return datastore.ErrProjectionNotReady
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantRetainedCDCObservation(string(raw), s.keyspace); err != nil {
		return err
	}
	return s.advanceProductVariantRetainedCursor(ctx, productVariantRetainedCDCObservationScope, previous, string(raw),
		"advance-retained-variant-cdc-observation", guard)
}

func (s *scyllaDatastore) recoverProductVariantRetainedClockDrainTurn(ctx context.Context) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	frame, err := s.readProductVariantRetainedWindow(ctx, "QUIESCING")
	if err != nil {
		return err
	}
	clockID, clockVersion, err := s.readProductVariantRetainedTableIdentity(ctx, translationTargetMutationClockTable)
	if err != nil {
		return err
	}
	guard := func(ctx context.Context) error {
		if err := s.checkProductVariantRetainedControlWindow(ctx, frame); err != nil {
			return err
		}
		id, version, err := s.readProductVariantRetainedTableIdentity(ctx, translationTargetMutationClockTable)
		if err != nil {
			return err
		}
		if id != clockID || version != clockVersion {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := guard(ctx); err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(frame.ControlRaw)))
	fresh := func(shard int) *productVariantRetainedClockCheckpoint {
		return &productVariantRetainedClockCheckpoint{
			productVariantRetainedCopyCheckpoint: productVariantRetainedCopyCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: s.keyspace, Generation: frame.Generation.Generation,
					Coverage: frame.Generation.Coverage, Shard: shard,
				}, WindowDigest: digest,
			}, productVariantRetainedScanObservation: productVariantRetainedScanObservation{ObservationVersion: 1},
			ClockID: clockID.String(), ClockVersion: clockVersion.String(),
		}
	}
	matches := func(work *productVariantRetainedClockCheckpoint) bool {
		return work.ObservationVersion == 1 && work.WindowDigest == digest && work.Generation == frame.Generation.Generation &&
			work.Coverage == frame.Generation.Coverage && work.ClockID == clockID.String() && work.ClockVersion == clockVersion.String()
	}
	read := func(scope string, shard int, anchor bool) (*string, *productVariantRetainedClockCheckpoint, error) {
		raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 24<<10)
		next := fresh(shard)
		if err != nil || raw == nil {
			return raw, next, err
		}
		stored, err := decodeProductVariantRetainedClockCheckpoint(*raw, s.keyspace, anchor)
		if err != nil || !anchor && stored.Shard != shard {
			return raw, nil, errors.Join(err, datastore.ErrRepairRequired)
		}
		if matches(stored) {
			next = stored
		}
		return raw, next, nil
	}
	save := func(scope string, previous *string, next *productVariantRetainedClockCheckpoint, anchor bool,
		check func(context.Context) error) error {
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if _, err := decodeProductVariantRetainedClockCheckpoint(string(raw), s.keyspace, anchor); err != nil {
			return err
		}
		if !matches(next) {
			return datastore.ErrConflict
		}
		step := "advance-retained-variant-drain-lane"
		if anchor {
			step = "advance-retained-variant-drain-anchor"
		}
		return s.advanceProductVariantRetainedCursor(ctx, scope, previous, string(raw), step, check)
	}
	previous, anchor, err := read(productVariantRetainedClockDrainScope, 0, true)
	if err != nil {
		return err
	}
	if previous == nil {
		return save(productVariantRetainedClockDrainScope, previous, anchor, true, guard)
	}
	stored, err := decodeProductVariantRetainedClockCheckpoint(*previous, s.keyspace, true)
	if err != nil {
		return err
	}
	if !matches(stored) {
		return save(productVariantRetainedClockDrainScope, previous, anchor, true, guard)
	}
	shard := anchor.Shard
	anchor.Shard = (shard + 1) % 64
	if err := save(productVariantRetainedClockDrainScope, previous, anchor, true, guard); err != nil {
		return err
	}
	scope := fmt.Sprintf("%s/%02d", productVariantRetainedClockDrainScope, shard)
	laneRaw, lane, workErr := read(scope, shard, false)
	if workErr == nil {
		if lane.Namespace != "" {
			namespace := lane.Namespace
			clock, err := s.loadTranslationTargetMutationClock(ctx, namespace, false)
			if err == nil && clock.Owner != "" {
				var mutation translationTargetMutation
				decoder := json.NewDecoder(strings.NewReader(clock.Owner))
				decoder.DisallowUnknownFields()
				if decoder.Decode(&mutation) != nil {
					err = datastore.ErrRepairRequired
				} else if _, err = decodeTranslationTargetMutation(namespace, clock.Owner); err == nil {
					if mutation.Kind != "ProductVariant" {
						err = datastore.ErrProjectionNotReady
					} else {
						err = s.recoverTranslationTargetMutationKind(ctx, namespace, false, "ProductVariant", guard)
					}
				}
			}
			if err == nil {
				clock, err = s.loadTranslationTargetMutationClock(ctx, namespace, false)
				if err == nil && clock.Owner != "" {
					err = datastore.ErrConflict
				}
			}
			workErr = err
			if err == nil {
				quietGuard := func(ctx context.Context) error {
					if err := guard(ctx); err != nil {
						return err
					}
					current, err := s.loadTranslationTargetMutationClock(ctx, namespace, false)
					if err == nil && current != clock {
						return datastore.ErrConflict
					}
					return err
				}
				if lane.Observations == ^uint64(0) {
					return datastore.ErrRepairRequired
				}
				observation, err := json.Marshal([]string{
					"product-variant-retained-clock-observation/v1", lane.ObservationDigest,
					digest, clockID.String(), clockVersion.String(), fmt.Sprint(shard),
					namespace, clock.Epoch, clock.CoverageEpoch,
				})
				if err != nil {
					return err
				}
				lane.Observations++
				lane.ObservationDigest = fmt.Sprintf("%x", sha256.Sum256(observation))
				lane.Namespace = ""
				if lane.Exhausted {
					lane.LastScan = time.Now().UTC().Truncate(time.Millisecond)
					if lane.LastScan.Before(lane.ScanStartedAt) {
						return datastore.ErrProjectionNotReady
					}
				}
				workErr = save(scope, laneRaw, lane, false, quietGuard)
			}
		} else if !lane.Exhausted || time.Since(lane.LastScan) >= time.Minute || time.Since(lane.LastScan) < 0 {
			if lane.Exhausted {
				lane = fresh(shard)
			}
			if lane.ScanStartedAt.IsZero() {
				lane.ScanStartedAt = time.Now().UTC().Truncate(time.Millisecond)
			}
			key, cursor, err := s.readProductVariantClaimProjectionPhysicalPage(ctx,
				productVariantClaimProjectionFamily{table: translationTargetMutationClockTable, tokens: "namespace"}, shard, lane.Cursor)
			workErr = err
			if invalidProductVariantPagingState(err, lane.Cursor) {
				lane = fresh(shard)
				workErr = errors.Join(datastore.ErrRepairRequired, err, save(scope, laneRaw, lane, false, guard))
			}
			if err == nil {
				if key != nil {
					lane.Namespace = key.Namespace
				}
				lane.Cursor, lane.Exhausted = cursor, len(cursor) == 0
				if lane.Exhausted {
					lane.LastScan = time.Now().UTC().Truncate(time.Millisecond)
				}
				workErr = save(scope, laneRaw, lane, false, guard)
			}
		}
	}
	return workErr
}
