// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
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

type namespaceCatalogPageCursor struct {
	Version  int
	Keyspace string
	Shard    int
	State    []byte
}

func (s *scyllaDatastore) ListProductVariantNamespaceFences(ctx context.Context, shard, limit int, cursor string) (*datastore.ProductVariantNamespaceFencePage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if shard < 0 || shard >= 64 || limit < 1 || limit > 250 || len(cursor) > 16384 {
		return nil, datastore.ErrInvalidArgument
	}
	var state []byte
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || !json.Valid(raw) {
			return nil, datastore.ErrInvalidArgument
		}
		var saved namespaceCatalogPageCursor
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&saved) != nil || saved.Version != 1 || saved.Keyspace != s.keyspace ||
			saved.Shard != shard || len(saved.State) == 0 {
			return nil, datastore.ErrInvalidArgument
		}
		state = saved.State
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	var partitioner string
	if err := s.session.Session.Query("SELECT partitioner FROM system.local").WithContext(ctx).Scan(&partitioner); err != nil {
		return nil, err
	}
	if partitioner != "org.apache.cassandra.dht.Murmur3Partitioner" {
		return nil, datastore.ErrProjectionNotReady
	}
	lower := int64((uint64(shard) << 58) ^ (uint64(1) << 63))
	upper := int64(((uint64(shard+1) << 58) ^ (uint64(1) << 63)) - 1)
	// PageState(nil) also disables automatic paging on the initial turn.
	iter := s.session.Session.Query("SELECT uid,epoch,pending FROM "+namespaceCatalogFencesTable+
		" WHERE token(uid)>=? AND token(uid)<=?", lower, upper).
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(limit).PageState(state).Iter()
	result := &datastore.ProductVariantNamespaceFencePage{}
	var uid gocql.UUID
	var epoch, pending *int64
	for iter.Scan(&uid, &epoch, &pending) {
		item := datastore.ProductVariantNamespaceFenceMetadata{NamespaceUID: uid.String()}
		if epoch != nil {
			item.Epoch = *epoch
		}
		if pending != nil {
			item.Pending = *pending
		}
		item.Invalid = uid == (gocql.UUID{}) || epoch == nil || pending == nil ||
			item.Epoch < 0 || item.Pending < 0 || item.Pending > 1
		result.Items = append(result.Items, item)
		if len(result.Items) > limit {
			_ = iter.Close()
			return nil, datastore.ErrRepairRequired
		}
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("scylla: discover Namespace catalog fences: %w", err)
	}
	if len(next) != 0 {
		raw, err := json.Marshal(namespaceCatalogPageCursor{Version: 1, Keyspace: s.keyspace, Shard: shard, State: next})
		if err != nil {
			return nil, err
		}
		result.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
		if len(result.NextCursor) > 16384 || result.NextCursor == cursor {
			return nil, datastore.ErrRepairRequired
		}
	}
	return result, nil
}

func (s *scyllaDatastore) GetProductVariantNamespaceOperation(ctx context.Context, namespaceUID string) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	uid, err := uuid.Parse(namespaceUID)
	if err != nil || uid == uuid.Nil || uid.String() != namespaceUID {
		return nil, datastore.ErrInvalidArgument
	}
	fence, err := s.readNamespaceCatalogFence(ctx, gocql.UUID(uid))
	if err != nil {
		return nil, err
	}
	if fence.OwnerOperation == nil {
		if fence.Pending != 0 {
			return nil, datastore.ErrRepairRequired
		}
		return nil, nil
	}
	owner, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	return &owner, nil
}

func (s *scyllaDatastore) RecoverProductVariantNamespaceFences(ctx context.Context, shard, limit int, cursor string) (*datastore.ProductVariantNamespaceFenceRecoveryPage, error) {
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	return datastore.RecoverProductVariantNamespaceFencePage(ctx, shard, limit, cursor, s, s)
}

type namespaceCatalogMaintenanceCursor struct {
	Version int
	Shard   int
	Cursor  string
}

func (s *scyllaDatastore) recoverProductVariantNamespaceMaintenanceTurn(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer release()
	control, err := s.readProductVariantRetainedControl(ctx)
	if err != nil {
		return err
	}
	if control != nil && control.Phase == "QUIESCING" {
		return s.recoverProductVariantRetainedNamespaceDrainTurn(ctx)
	}
	const scope = "NamespaceCatalog"
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 17<<10)
	if err != nil {
		if errors.Is(err, datastore.ErrRepairRequired) && previous != nil {
			return errors.Join(err,
				s.advanceProductVariantNamespaceMaintenanceCursor(ctx, previous, namespaceCatalogMaintenanceCursor{Version: 1}))
		}
		return err
	}
	current := namespaceCatalogMaintenanceCursor{Version: 1}
	if previous != nil {
		decoder := json.NewDecoder(bytes.NewReader([]byte(*previous)))
		decoder.DisallowUnknownFields()
		if !json.Valid([]byte(*previous)) || decoder.Decode(&current) != nil || current.Version != 1 ||
			current.Shard < 0 || current.Shard >= 64 || len(current.Cursor) > 16384 {
			return errors.Join(datastore.ErrRepairRequired,
				s.advanceProductVariantNamespaceMaintenanceCursor(ctx, previous, namespaceCatalogMaintenanceCursor{Version: 1}))
		}
	}
	page, err := s.RecoverProductVariantNamespaceFences(ctx, current.Shard, 1, current.Cursor)
	var protocolError interface {
		GetCode() int
		GetMessage() string
	}
	rejectedPage := errors.As(err, &protocolError) &&
		(protocolError.GetCode() == gocql.ErrCodeProtocol || protocolError.GetCode() == gocql.ErrCodeInvalid) &&
		strings.Contains(strings.ToLower(protocolError.GetMessage()), "paging state")
	if current.Cursor != "" && (errors.Is(err, datastore.ErrInvalidArgument) ||
		rejectedPage) {
		return errors.Join(datastore.ErrRepairRequired, err,
			s.advanceProductVariantNamespaceMaintenanceCursor(ctx, previous, namespaceCatalogMaintenanceCursor{Version: 1}))
	}
	if err != nil {
		return err
	}
	current.Cursor = page.NextCursor
	if current.Cursor == "" {
		current.Shard = (current.Shard + 1) % 64
	}
	if err := s.advanceProductVariantNamespaceMaintenanceCursor(ctx, previous, current); err != nil {
		return err
	}
	var held error
	for _, item := range page.Items {
		if item.Err != nil {
			held = errors.Join(held, fmt.Errorf("scylla: owned Namespace %s recovery held: %w", item.Fence.NamespaceUID, item.Err))
		}
	}
	return held
}

func (s *scyllaDatastore) advanceProductVariantNamespaceMaintenanceCursor(ctx context.Context, previous *string, current namespaceCatalogMaintenanceCursor) error {
	next, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("advance-owned-namespace-recovery", failureBefore); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, "NamespaceCatalog", translationTargetMaintenanceRoot, previous, string(next)); err != nil {
		return err
	}
	return s.mutations.injector.Inject("advance-owned-namespace-recovery", failureAfter)
}

const productVariantRetainedNamespaceDrainScope = "ProductVariantRetainedNamespaceDrain"

type productVariantRetainedNamespaceCheckpoint struct {
	productVariantRetainedCopyCheckpoint
	productVariantRetainedScanObservation
	FenceID, FenceVersion string
	NamespaceUID          string `json:",omitempty"`
}

func decodeProductVariantRetainedNamespaceCheckpoint(raw, keyspace string, anchor bool) (*productVariantRetainedNamespaceCheckpoint, error) {
	var work productVariantRetainedNamespaceCheckpoint
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 24<<10 || !utf8.ValidString(raw) || !json.Valid([]byte(raw)) || decoder.Decode(&work) != nil ||
		work.Pending != nil || anchor && work.NamespaceUID != "" {
		return nil, datastore.ErrRepairRequired
	}
	for _, value := range []string{work.FenceID, work.FenceVersion} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return nil, datastore.ErrRepairRequired
		}
	}
	if work.NamespaceUID != "" {
		id, err := uuid.Parse(work.NamespaceUID)
		if err != nil || id == uuid.Nil || id.String() != work.NamespaceUID {
			return nil, datastore.ErrRepairRequired
		}
	}
	if err := work.productVariantRetainedScanObservation.validate(work.productVariantProjectionForwardCheckpoint, work.NamespaceUID != "", anchor); err != nil {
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

func (s *scyllaDatastore) recoverProductVariantRetainedNamespaceDrainTurn(ctx context.Context) error {
	frame, err := s.readProductVariantRetainedWindow(ctx, "QUIESCING")
	if err != nil {
		return err
	}
	fenceID, fenceVersion, err := s.readProductVariantRetainedTableIdentity(ctx, namespaceCatalogFencesTable)
	if err != nil {
		return err
	}
	guard := func(ctx context.Context) error {
		if err := s.checkProductVariantRetainedControlWindow(ctx, frame); err != nil {
			return err
		}
		id, version, err := s.readProductVariantRetainedTableIdentity(ctx, namespaceCatalogFencesTable)
		if err != nil {
			return err
		}
		if id != fenceID || version != fenceVersion {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := guard(ctx); err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(frame.ControlRaw)))
	fresh := func(shard int) *productVariantRetainedNamespaceCheckpoint {
		return &productVariantRetainedNamespaceCheckpoint{
			productVariantRetainedCopyCheckpoint: productVariantRetainedCopyCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: s.keyspace, Generation: frame.Generation.Generation,
					Coverage: frame.Generation.Coverage, Shard: shard,
				}, WindowDigest: digest,
			}, productVariantRetainedScanObservation: productVariantRetainedScanObservation{ObservationVersion: 1},
			FenceID: fenceID.String(), FenceVersion: fenceVersion.String(),
		}
	}
	matches := func(work *productVariantRetainedNamespaceCheckpoint) bool {
		return work.ObservationVersion == 1 && work.WindowDigest == digest && work.Generation == frame.Generation.Generation &&
			work.Coverage == frame.Generation.Coverage && work.FenceID == fenceID.String() && work.FenceVersion == fenceVersion.String()
	}
	read := func(scope string, shard int, anchor bool) (*string, *productVariantRetainedNamespaceCheckpoint, error) {
		raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 24<<10)
		next := fresh(shard)
		if err != nil || raw == nil {
			return raw, next, err
		}
		stored, err := decodeProductVariantRetainedNamespaceCheckpoint(*raw, s.keyspace, anchor)
		if err != nil || !anchor && stored.Shard != shard {
			return raw, nil, errors.Join(err, datastore.ErrRepairRequired)
		}
		if matches(stored) {
			next = stored
		}
		return raw, next, nil
	}
	save := func(scope string, previous *string, next *productVariantRetainedNamespaceCheckpoint, anchor bool,
		check func(context.Context) error) error {
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if _, err := decodeProductVariantRetainedNamespaceCheckpoint(string(raw), s.keyspace, anchor); err != nil {
			return err
		}
		if !matches(next) {
			return datastore.ErrConflict
		}
		step := "advance-retained-variant-namespace-drain-lane"
		if anchor {
			step = "advance-retained-variant-namespace-drain-anchor"
		}
		return s.advanceProductVariantRetainedCursor(ctx, scope, previous, string(raw), step, check)
	}
	previous, anchor, err := read(productVariantRetainedNamespaceDrainScope, 0, true)
	if err != nil {
		return err
	}
	if previous == nil {
		return save(productVariantRetainedNamespaceDrainScope, previous, anchor, true, guard)
	}
	stored, err := decodeProductVariantRetainedNamespaceCheckpoint(*previous, s.keyspace, true)
	if err != nil {
		return err
	}
	if !matches(stored) {
		return save(productVariantRetainedNamespaceDrainScope, previous, anchor, true, guard)
	}
	shard := anchor.Shard
	anchor.Shard = (shard + 1) % 64
	if err := save(productVariantRetainedNamespaceDrainScope, previous, anchor, true, guard); err != nil {
		return err
	}
	scope := fmt.Sprintf("%s/%02d", productVariantRetainedNamespaceDrainScope, shard)
	laneRaw, lane, err := read(scope, shard, false)
	if err != nil {
		return err
	}
	if lane.NamespaceUID != "" {
		namespaceUID := mustParseUUID(lane.NamespaceUID)
		if err := guard(ctx); err != nil {
			return err
		}
		fence, err := s.readNamespaceCatalogFence(ctx, namespaceUID)
		if errors.Is(err, gocql.ErrNotFound) {
			return datastore.ErrRepairRequired
		}
		if err != nil {
			return err
		}
		if fence.Pending != 0 {
			if fence.OwnerOperation == nil {
				return datastore.ErrRepairRequired
			}
			owner, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
			if err != nil {
				return err
			}
			if err := guard(ctx); err != nil {
				return err
			}
			recoveryErr := s.RecoverProductVariantNamespaceOperation(ctx, lane.NamespaceUID, owner.Epoch, owner.OperationID)
			if err := guard(ctx); err != nil {
				return errors.Join(recoveryErr, err)
			}
			if recoveryErr != nil {
				return recoveryErr
			}
			fence, err = s.readNamespaceCatalogFence(ctx, namespaceUID)
			if err != nil {
				return err
			}
			if fence.Pending != 0 {
				return datastore.ErrProjectionNotReady
			}
		}
		quietGuard := func(ctx context.Context) error {
			if err := guard(ctx); err != nil {
				return err
			}
			current, err := s.readNamespaceCatalogFence(ctx, namespaceUID)
			if err == nil && !reflect.DeepEqual(current, fence) {
				return datastore.ErrConflict
			}
			return err
		}
		if lane.Observations == ^uint64(0) {
			return datastore.ErrRepairRequired
		}
		observation, err := json.Marshal([]any{
			"product-variant-retained-namespace-observation/v1", lane.ObservationDigest,
			digest, fenceID.String(), fenceVersion.String(), shard, lane.NamespaceUID,
			fence.Epoch, fence.Pending, fence.OwnerOperation,
		})
		if err != nil {
			return err
		}
		lane.Observations++
		lane.ObservationDigest = fmt.Sprintf("%x", sha256.Sum256(observation))
		lane.NamespaceUID = ""
		if lane.Exhausted {
			lane.LastScan = time.Now().UTC().Truncate(time.Millisecond)
			if lane.LastScan.Before(lane.ScanStartedAt) {
				return datastore.ErrProjectionNotReady
			}
		}
		return save(scope, laneRaw, lane, false, quietGuard)
	}
	if lane.Exhausted && time.Since(lane.LastScan) >= 0 && time.Since(lane.LastScan) < time.Minute {
		return nil
	}
	if lane.Exhausted {
		lane = fresh(shard)
	}
	if lane.ScanStartedAt.IsZero() {
		lane.ScanStartedAt = time.Now().UTC().Truncate(time.Millisecond)
	}
	page, err := s.ListProductVariantNamespaceFences(ctx, shard, 1, string(lane.Cursor))
	if len(lane.Cursor) != 0 && errors.Is(err, datastore.ErrInvalidArgument) || invalidProductVariantPagingState(err, lane.Cursor) {
		return errors.Join(datastore.ErrRepairRequired, err, save(scope, laneRaw, fresh(shard), false, guard))
	}
	if err != nil {
		return err
	}
	if len(page.Items) != 0 {
		lane.NamespaceUID = page.Items[0].NamespaceUID
	}
	lane.Cursor, lane.Exhausted = []byte(page.NextCursor), page.NextCursor == ""
	if lane.Exhausted {
		lane.LastScan = time.Now().UTC().Truncate(time.Millisecond)
	}
	return save(scope, laneRaw, lane, false, guard)
}
