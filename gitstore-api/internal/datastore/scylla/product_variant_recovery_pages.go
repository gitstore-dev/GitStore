// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productVariantProjectionForwardScope = "ProductVariantProjectionForward"
const productVariantProjectionReverseScope = "ProductVariantProjectionReverse"

var productVariantProjectionReverseViews = [...]struct{ view, column string }{
	{"product_variants_by_namespace_v2", "namespace_bucket"},
	{"product_variants_by_global", "global_bucket"},
	{"product_variants_by_parent_name", "parent_name_bucket"},
	{"product_variants_by_product_uid", "parent_uid_bucket"},
	{"product_variants_by_pending", "pending_bucket"},
}

func productVariantProjectionReverseColumn(view string) string {
	for _, projection := range productVariantProjectionReverseViews {
		if projection.view == view {
			return projection.column
		}
	}
	return ""
}

type productVariantProjectionCandidate struct {
	Namespace         string
	CreationTimestamp time.Time
	UID               string
	Bucket            string `json:",omitempty"`
}

type productVariantProjectionForwardCheckpoint struct {
	Version                        int
	Keyspace, Generation, Coverage string
	Shard                          int
	Cursor                         []byte
	Pending                        *productVariantProjectionCandidate
	Exhausted                      bool
	LastScan                       time.Time
	View                           string `json:",omitempty"`
}

func decodeProductVariantProjectionForwardCheckpoint(raw, keyspace string, anchor bool) (*productVariantProjectionForwardCheckpoint, error) {
	return decodeProductVariantProjectionCheckpoint(raw, keyspace, anchor, false)
}

func decodeProductVariantProjectionCheckpoint(raw, keyspace string, anchor, reverse bool) (*productVariantProjectionForwardCheckpoint, error) {
	var checkpoint productVariantProjectionForwardCheckpoint
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	limit := 24 << 10
	if reverse {
		limit = 32 << 10
	}
	if len(raw) > limit || !json.Valid([]byte(raw)) || decoder.Decode(&checkpoint) != nil ||
		checkpoint.Version != 1 || checkpoint.Keyspace != keyspace || checkpoint.Shard < 0 || checkpoint.Shard >= 64 ||
		(reverse && productVariantProjectionReverseColumn(checkpoint.View) == "") || (!reverse && checkpoint.View != "") ||
		len(checkpoint.Cursor) > 16384 ||
		checkpoint.Exhausted && len(checkpoint.Cursor) != 0 ||
		!checkpoint.Exhausted && !checkpoint.LastScan.IsZero() ||
		anchor && (len(checkpoint.Cursor) != 0 || checkpoint.Pending != nil || checkpoint.Exhausted || !checkpoint.LastScan.IsZero()) {
		return nil, datastore.ErrRepairRequired
	}
	for _, value := range []string{checkpoint.Generation, checkpoint.Coverage} {
		if id, err := uuid.Parse(value); err != nil || id == uuid.Nil || id.String() != value {
			return nil, datastore.ErrRepairRequired
		}
	}
	if checkpoint.Generation == checkpoint.Coverage {
		return nil, datastore.ErrRepairRequired
	}
	if pending := checkpoint.Pending; pending != nil {
		if err := validateProductVariantProjectionCandidate(*pending, reverse); err != nil {
			return nil, err
		}
	}
	return &checkpoint, nil
}

func validateProductVariantProjectionCandidate(pending productVariantProjectionCandidate, reverse bool) error {
	id, err := uuid.Parse(pending.UID)
	if (reverse && (pending.Bucket == "" || len(pending.Bucket) > 4096 ||
		!utf8.ValidString(pending.Bucket) || strings.ContainsRune(pending.Bucket, 0))) || (!reverse && pending.Bucket != "") ||
		pending.Namespace == "" || len(pending.Namespace) > 253 || !utf8.ValidString(pending.Namespace) ||
		strings.ContainsRune(pending.Namespace, 0) || pending.CreationTimestamp.IsZero() ||
		!pending.CreationTimestamp.Equal(pending.CreationTimestamp.UTC().Truncate(time.Millisecond)) ||
		err != nil || id == uuid.Nil || id.String() != pending.UID {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) saveProductVariantProjectionForwardCheckpoint(ctx context.Context, generation *productVariantProjectionControl,
	scope string, previous *string, next *productVariantProjectionForwardCheckpoint, anchor bool) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantProjectionCheckpoint(string(raw), s.keyspace, anchor, next.View != ""); err != nil {
		return err
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return err
	}
	step := "advance-variant-projection-forward-lane"
	if anchor {
		step = "advance-variant-projection-forward-anchor"
	}
	if next.View != "" {
		step = strings.Replace(step, "-forward-", "-reverse-", 1)
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, scope, translationTargetMaintenanceRoot, previous, string(raw)); err != nil {
		return err
	}
	return s.mutations.injector.Inject(step, failureAfter)
}

func (s *scyllaDatastore) checkProductVariantProjectionGeneration(ctx context.Context, generation *productVariantProjectionControl) error {
	currentRaw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	if currentRaw == nil {
		return datastore.ErrConflict
	}
	current, err := decodeProductVariantProjectionControl(*currentRaw, s.keyspace)
	if err != nil {
		return err
	}
	if current.Phase != "VERIFYING" || current.Generation != generation.Generation || current.Coverage != generation.Coverage {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) recoverProductVariantProjectionForwardTurn(ctx context.Context, generation *productVariantProjectionControl) error {
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionForwardScope, translationTargetMaintenanceRoot, 24<<10)
	if err != nil {
		return err
	}
	next := &productVariantProjectionForwardCheckpoint{
		Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage,
	}
	if previous != nil {
		next, err = decodeProductVariantProjectionForwardCheckpoint(*previous, s.keyspace, true)
		if err != nil {
			return err
		}
	}
	if previous == nil || next.Generation != generation.Generation || next.Coverage != generation.Coverage {
		next.Generation, next.Coverage, next.Shard = generation.Generation, generation.Coverage, 0
		return s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, productVariantProjectionForwardScope, previous, next, true)
	}
	workErr := s.discoverProductVariantProjectionForwardLane(ctx, generation, next.Shard)
	if workErr != nil && !errors.Is(workErr, datastore.ErrRepairRequired) &&
		!errors.Is(workErr, datastore.ErrProjectionNotReady) && !errors.Is(workErr, datastore.ErrConflict) {
		return workErr
	}
	next.Shard = (next.Shard + 1) % 64
	return errors.Join(workErr,
		s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, productVariantProjectionForwardScope, previous, next, true))
}

func (s *scyllaDatastore) discoverProductVariantProjectionForwardLane(ctx context.Context, generation *productVariantProjectionControl, shard int) error {
	scope := fmt.Sprintf("%s/%02d", productVariantProjectionForwardScope, shard)
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 24<<10)
	if err != nil {
		return err
	}
	next := &productVariantProjectionForwardCheckpoint{
		Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage, Shard: shard,
	}
	if previous != nil {
		next, err = decodeProductVariantProjectionForwardCheckpoint(*previous, s.keyspace, false)
		if err != nil {
			return err
		}
		if next.Shard != shard {
			return datastore.ErrRepairRequired
		}
		if next.Generation != generation.Generation || next.Coverage != generation.Coverage {
			next = &productVariantProjectionForwardCheckpoint{
				Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage, Shard: shard,
			}
		}
	}
	if next.Pending != nil {
		return s.verifyProductVariantProjectionForwardCandidate(ctx, generation, scope, previous, next)
	}
	if next.Exhausted {
		age := time.Since(next.LastScan)
		if age >= 0 && age < time.Minute {
			return nil
		}
		next.Cursor, next.Exhausted, next.LastScan = nil, false, time.Time{}
	}
	pending, cursor, err := s.readProductVariantProjectionForwardPage(ctx, shard, next.Cursor)
	if err != nil {
		var protocolError interface {
			GetCode() int
			GetMessage() string
		}
		rejected := errors.As(err, &protocolError) &&
			(protocolError.GetCode() == gocql.ErrCodeProtocol || protocolError.GetCode() == gocql.ErrCodeInvalid) &&
			strings.Contains(strings.ToLower(protocolError.GetMessage()), "paging state")
		if len(next.Cursor) != 0 && rejected {
			next.Cursor = nil
			return errors.Join(datastore.ErrRepairRequired, err,
				s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, scope, previous, next, false))
		}
		return err
	}
	next.Pending, next.Cursor, next.Exhausted = pending, cursor, len(cursor) == 0
	if next.Exhausted {
		next.LastScan = time.Now().UTC().Truncate(time.Millisecond)
	}
	return s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, scope, previous, next, false)
}

func (s *scyllaDatastore) readProductVariantProjectionForwardPage(ctx context.Context, shard int, cursor []byte) (*productVariantProjectionCandidate, []byte, error) {
	return s.readProductVariantProjectionKeyPage(ctx, "product_variants_by_key", "namespace,creation_timestamp,uid", "", shard, cursor)
}

func (s *scyllaDatastore) recoverProductVariantProjectionReverseTurn(ctx context.Context, generation *productVariantProjectionControl) error {
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionReverseScope, translationTargetMaintenanceRoot, 32<<10)
	if err != nil {
		return err
	}
	next := &productVariantProjectionForwardCheckpoint{
		Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage,
		View: productVariantProjectionReverseViews[0].view,
	}
	if previous != nil {
		next, err = decodeProductVariantProjectionCheckpoint(*previous, s.keyspace, true, true)
		if err != nil {
			return err
		}
	}
	if previous == nil || next.Generation != generation.Generation || next.Coverage != generation.Coverage {
		next.Generation, next.Coverage, next.Shard, next.View = generation.Generation, generation.Coverage, 0, productVariantProjectionReverseViews[0].view
		return s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, productVariantProjectionReverseScope, previous, next, true)
	}
	workErr := s.discoverProductVariantProjectionReverseLane(ctx, generation, next.View, next.Shard)
	if workErr != nil && !errors.Is(workErr, datastore.ErrRepairRequired) &&
		!errors.Is(workErr, datastore.ErrProjectionNotReady) && !errors.Is(workErr, datastore.ErrConflict) {
		return workErr
	}
	next.Shard = (next.Shard + 1) % 64
	if next.Shard == 0 {
		for i, projection := range productVariantProjectionReverseViews {
			if next.View == projection.view {
				next.View = productVariantProjectionReverseViews[(i+1)%len(productVariantProjectionReverseViews)].view
				break
			}
		}
	}
	return errors.Join(workErr,
		s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, productVariantProjectionReverseScope, previous, next, true))
}

func (s *scyllaDatastore) discoverProductVariantProjectionReverseLane(ctx context.Context, generation *productVariantProjectionControl, view string, shard int) error {
	scope := fmt.Sprintf("%s/%s/%02d", productVariantProjectionReverseScope, view, shard)
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 32<<10)
	if err != nil {
		return err
	}
	next := &productVariantProjectionForwardCheckpoint{
		Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage, Shard: shard, View: view,
	}
	if previous != nil {
		stored, err := decodeProductVariantProjectionCheckpoint(*previous, s.keyspace, false, true)
		if err != nil {
			return err
		}
		if stored.Shard != shard || stored.View != view {
			return datastore.ErrRepairRequired
		}
		if stored.Generation == generation.Generation && stored.Coverage == generation.Coverage {
			next = stored
		}
	}
	if next.Pending != nil {
		return s.verifyProductVariantProjectionForwardCandidate(ctx, generation, scope, previous, next)
	}
	if next.Exhausted {
		age := time.Since(next.LastScan)
		if age >= 0 && age < time.Minute {
			return nil
		}
		next.Cursor, next.Exhausted, next.LastScan = nil, false, time.Time{}
	}
	column := productVariantProjectionReverseColumn(view)
	if column == "" {
		return datastore.ErrRepairRequired
	}
	pending, cursor, err := s.readProductVariantProjectionKeyPage(ctx, view, column, column, shard, next.Cursor)
	if err != nil {
		var protocolError interface {
			GetCode() int
			GetMessage() string
		}
		if len(next.Cursor) != 0 && errors.As(err, &protocolError) &&
			(protocolError.GetCode() == gocql.ErrCodeProtocol || protocolError.GetCode() == gocql.ErrCodeInvalid) &&
			strings.Contains(strings.ToLower(protocolError.GetMessage()), "paging state") {
			next.Cursor = nil
			return errors.Join(datastore.ErrRepairRequired, err,
				s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, scope, previous, next, false))
		}
		return err
	}
	next.Pending, next.Cursor, next.Exhausted = pending, cursor, len(cursor) == 0
	if next.Exhausted {
		next.LastScan = time.Now().UTC().Truncate(time.Millisecond)
	}
	return s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, scope, previous, next, false)
}

func (s *scyllaDatastore) readProductVariantProjectionKeyPage(ctx context.Context, table, tokenColumns, bucketColumn string, shard int, cursor []byte) (*productVariantProjectionCandidate, []byte, error) {
	var partitioner string
	if err := s.session.Session.Query("SELECT partitioner FROM system.local").
		WithContext(ctx).Consistency(gocql.One).Scan(&partitioner); err != nil {
		return nil, nil, err
	}
	if partitioner != "org.apache.cassandra.dht.Murmur3Partitioner" {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	lower := int64((uint64(shard) << 58) ^ (uint64(1) << 63))
	upper := int64(((uint64(shard+1) << 58) ^ (uint64(1) << 63)) - 1)
	columns := "namespace,creation_timestamp,uid"
	if bucketColumn != "" {
		columns += "," + bucketColumn
	}
	iter := s.session.Session.Query(fmt.Sprintf(`SELECT %s FROM %s WHERE token(%s)>=? AND token(%s)<=?`,
		columns, table, tokenColumns, tokenColumns), lower, upper).
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(1).PageState(cursor).Iter()
	var pending *productVariantProjectionCandidate
	var namespace string
	var created time.Time
	var uid gocql.UUID
	var bucket string
	destinations := []any{&namespace, &created, &uid}
	if bucketColumn != "" {
		destinations = append(destinations, &bucket)
	}
	for iter.Scan(destinations...) {
		if pending != nil {
			_ = iter.Close()
			return nil, nil, datastore.ErrRepairRequired
		}
		pending = &productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: created, UID: uid.String(), Bucket: bucket}
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, nil, err
	}
	if len(next) > 16384 {
		return nil, nil, datastore.ErrRepairRequired
	}
	return pending, next, nil
}
