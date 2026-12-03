// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const (
	productVariantRelationParentStatus    datastore.ProductVariantRelationPhase = "PARENT_STATUS"
	productVariantRelationParentUpdate    datastore.ProductVariantRelationPhase = "PARENT_UPDATE"
	productVariantRelationParentLifecycle datastore.ProductVariantRelationPhase = "PARENT_LIFECYCLE"
	productVariantRelationParentRemove    datastore.ProductVariantRelationPhase = "PARENT_REMOVE"
)

func isProductVariantParentMutationPhase(phase datastore.ProductVariantRelationPhase) bool {
	return phase == productVariantRelationParentStatus || phase == productVariantRelationParentUpdate ||
		phase == productVariantRelationParentLifecycle || phase == productVariantRelationParentRemove
}

type productVariantParentMutationIntent struct {
	Key                datastore.ProductVariantRelationKey
	OperationID        string
	Namespace, Name    string
	CreationTimestamp  time.Time
	ExpectedVersion    string
	NextVersion        string
	PreviousDigest     string
	NextDigest         string
	SourceIdentity     string
	NextSourceIdentity string `json:",omitempty"`
	PreviousPhase      datastore.ProductVariantRelationPhase
	NextPhase          datastore.ProductVariantRelationPhase `json:",omitempty"`
}

// Closed removal authority survives cleanup without keeping an active operation.
type productVariantParentRetirement struct {
	Version int
	Epoch   uint64
	Removal productVariantParentMutationIntent
}

type productVariantParentMaintenanceCursor struct {
	Version int
	Shard   int
	After   *datastore.ProductVariantRelationKey
}

func (s *scyllaDatastore) recoverProductVariantParentMaintenanceTurn(ctx context.Context) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer release()
	control, err := s.readProductVariantRetainedControl(ctx)
	if err != nil {
		return err
	}
	if control != nil {
		if control.Phase == "QUIESCING" {
			return s.recoverProductVariantRetainedRelationDrainTurn(ctx)
		}
		return nil
	}
	const scope = "VariantParentMutations"
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 4096)
	reset := func() error {
		return s.advanceProductVariantParentMaintenanceCursor(ctx, previous, productVariantParentMaintenanceCursor{Version: 1})
	}
	if err != nil {
		if errors.Is(err, datastore.ErrRepairRequired) && previous != nil {
			return errors.Join(err, reset())
		}
		return err
	}
	current := productVariantParentMaintenanceCursor{Version: 1}
	if previous != nil {
		decoder := json.NewDecoder(strings.NewReader(*previous))
		decoder.DisallowUnknownFields()
		if !json.Valid([]byte(*previous)) || decoder.Decode(&current) != nil ||
			current.Version != 1 || current.Shard < 0 || current.Shard >= 64 {
			return errors.Join(datastore.ErrRepairRequired, reset())
		}
	}
	rows, err := s.readPendingProductVariantRelationDiscovery(ctx, current.Shard, current.After, 1)
	if errors.Is(err, datastore.ErrInvalidArgument) {
		return errors.Join(datastore.ErrRepairRequired, reset())
	}
	if err != nil {
		return err
	}
	var held error
	if len(rows) > 0 {
		head, err := s.readPendingProductVariantRelationCandidate(ctx, rows[0])
		if err == nil && isProductVariantParentMutationPhase(head.Phase) {
			err = s.mutations.injector.Inject("recover-variant-parent-mutation", failureBefore)
			if err == nil {
				_, err = s.recoverProductVariantRelation(ctx, head.Key, head.Epoch, head.OperationID)
			}
		}
		held = err
	}
	// Discovery keys permit continuation, never release of unqualified authority.
	current.After = nil
	if len(rows) > 1 {
		key := rows[0].key
		current.After = &key
	} else {
		current.Shard = (current.Shard + 1) % 64
	}
	return errors.Join(held, s.advanceProductVariantParentMaintenanceCursor(ctx, previous, current))
}

func (s *scyllaDatastore) advanceProductVariantParentMaintenanceCursor(ctx context.Context, previous *string, current productVariantParentMaintenanceCursor) error {
	raw, err := json.Marshal(current)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("advance-variant-parent-mutations", failureBefore); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, "VariantParentMutations", translationTargetMaintenanceRoot, previous, string(raw)); err != nil {
		return err
	}
	return s.mutations.injector.Inject("advance-variant-parent-mutations", failureAfter)
}

const productVariantRetainedRelationDrainScope = "ProductVariantRetainedRelationDrain"

type productVariantRetainedRelationCheckpoint struct {
	productVariantRetainedCopyCheckpoint
	productVariantRetainedScanObservation
	HeadID, HeadVersion string
	Key                 *datastore.ProductVariantRelationKey `json:",omitempty"`
}

func decodeProductVariantRetainedRelationCheckpoint(raw, keyspace string, anchor bool) (*productVariantRetainedRelationCheckpoint, error) {
	var work productVariantRetainedRelationCheckpoint
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 24<<10 || !utf8.ValidString(raw) || !json.Valid([]byte(raw)) || decoder.Decode(&work) != nil ||
		work.Pending != nil || anchor && work.Key != nil {
		return nil, datastore.ErrRepairRequired
	}
	for _, value := range []string{work.HeadID, work.HeadVersion} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return nil, datastore.ErrRepairRequired
		}
	}
	if work.Key != nil && validateProductVariantRelationKey(*work.Key) != nil {
		return nil, datastore.ErrRepairRequired
	}
	if err := work.productVariantRetainedScanObservation.validate(work.productVariantProjectionForwardCheckpoint, work.Key != nil, anchor); err != nil {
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

func (s *scyllaDatastore) recoverProductVariantRetainedRelationDrainTurn(ctx context.Context) error {
	frame, err := s.readProductVariantRetainedWindow(ctx, "QUIESCING")
	if err != nil {
		return err
	}
	headID, headVersion, err := s.readProductVariantRetainedTableIdentity(ctx, productVariantRelationTable)
	if err != nil {
		return err
	}
	guard := func(ctx context.Context) error {
		if err := s.checkProductVariantRetainedControlWindow(ctx, frame); err != nil {
			return err
		}
		id, version, err := s.readProductVariantRetainedTableIdentity(ctx, productVariantRelationTable)
		if err != nil {
			return err
		}
		if id != headID || version != headVersion {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := guard(ctx); err != nil {
		return err
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(frame.ControlRaw)))
	fresh := func(shard int) *productVariantRetainedRelationCheckpoint {
		return &productVariantRetainedRelationCheckpoint{
			productVariantRetainedCopyCheckpoint: productVariantRetainedCopyCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: s.keyspace, Generation: frame.Generation.Generation,
					Coverage: frame.Generation.Coverage, Shard: shard,
				}, WindowDigest: digest,
			}, productVariantRetainedScanObservation: productVariantRetainedScanObservation{ObservationVersion: 1},
			HeadID: headID.String(), HeadVersion: headVersion.String(),
		}
	}
	matches := func(work *productVariantRetainedRelationCheckpoint) bool {
		return work.ObservationVersion == 1 && work.WindowDigest == digest && work.Generation == frame.Generation.Generation &&
			work.Coverage == frame.Generation.Coverage && work.HeadID == headID.String() && work.HeadVersion == headVersion.String()
	}
	read := func(scope string, shard int, anchor bool) (*string, *productVariantRetainedRelationCheckpoint, error) {
		raw, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 24<<10)
		next := fresh(shard)
		if err != nil || raw == nil {
			return raw, next, err
		}
		stored, err := decodeProductVariantRetainedRelationCheckpoint(*raw, s.keyspace, anchor)
		if err != nil || !anchor && stored.Shard != shard {
			return raw, nil, errors.Join(err, datastore.ErrRepairRequired)
		}
		if matches(stored) {
			next = stored
		}
		return raw, next, nil
	}
	save := func(scope string, previous *string, next *productVariantRetainedRelationCheckpoint, anchor bool,
		check func(context.Context) error) error {
		raw, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if _, err := decodeProductVariantRetainedRelationCheckpoint(string(raw), s.keyspace, anchor); err != nil {
			return err
		}
		if !matches(next) {
			return datastore.ErrConflict
		}
		step := "advance-retained-variant-relation-drain-lane"
		if anchor {
			step = "advance-retained-variant-relation-drain-anchor"
		}
		return s.advanceProductVariantRetainedCursor(ctx, scope, previous, string(raw), step, check)
	}
	previous, anchor, err := read(productVariantRetainedRelationDrainScope, 0, true)
	if err != nil {
		return err
	}
	if previous == nil {
		return save(productVariantRetainedRelationDrainScope, previous, anchor, true, guard)
	}
	stored, err := decodeProductVariantRetainedRelationCheckpoint(*previous, s.keyspace, true)
	if err != nil {
		return err
	}
	if !matches(stored) {
		return save(productVariantRetainedRelationDrainScope, previous, anchor, true, guard)
	}
	shard := anchor.Shard
	anchor.Shard = (shard + 1) % 64
	if err := save(productVariantRetainedRelationDrainScope, previous, anchor, true, guard); err != nil {
		return err
	}
	scope := fmt.Sprintf("%s/%02d", productVariantRetainedRelationDrainScope, shard)
	laneRaw, lane, err := read(scope, shard, false)
	if err != nil {
		return err
	}
	if lane.Key != nil {
		key := *lane.Key
		if err := guard(ctx); err != nil {
			return err
		}
		head, row, err := s.readProductVariantRelationHead(ctx, key)
		if errors.Is(err, datastore.ErrNotFound) {
			return datastore.ErrRepairRequired
		}
		if err != nil {
			return err
		}
		if head.OperationID != "" {
			if err := guard(ctx); err != nil {
				return err
			}
			_, recoveryErr := s.recoverProductVariantRelation(ctx, key, head.Epoch, head.OperationID)
			if err := guard(ctx); err != nil {
				return errors.Join(recoveryErr, err)
			}
			if recoveryErr != nil {
				return recoveryErr
			}
			head, row, err = s.readProductVariantRelationHead(ctx, key)
			if err != nil {
				return err
			}
			if head.OperationID != "" {
				return datastore.ErrProjectionNotReady
			}
		}
		quietGuard := func(ctx context.Context) error {
			if err := guard(ctx); err != nil {
				return err
			}
			current, currentRow, err := s.readProductVariantRelationHead(ctx, key)
			if err == nil && (!sameProductVariantRelationHead(current, head) || !reflect.DeepEqual(currentRow, row)) {
				return datastore.ErrConflict
			}
			return err
		}
		if lane.Observations == ^uint64(0) {
			return datastore.ErrRepairRequired
		}
		observation, err := json.Marshal([]any{
			"product-variant-retained-relation-observation/v1", lane.ObservationDigest,
			digest, headID.String(), headVersion.String(), shard, key, row,
		})
		if err != nil {
			return err
		}
		lane.Observations++
		lane.ObservationDigest = fmt.Sprintf("%x", sha256.Sum256(observation))
		lane.Key = nil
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
	key, cursor, err := s.readProductVariantClaimProjectionPhysicalPage(ctx,
		productVariantClaimProjectionFamily{table: productVariantRelationTable, tokens: "namespace_uid,product_uid", head: true},
		shard, lane.Cursor)
	if invalidProductVariantPagingState(err, lane.Cursor) {
		return errors.Join(datastore.ErrRepairRequired, err, save(scope, laneRaw, fresh(shard), false, guard))
	}
	if err != nil {
		return err
	}
	if key != nil {
		lane.Key = &datastore.ProductVariantRelationKey{NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID}
	}
	lane.Cursor, lane.Exhausted = cursor, len(cursor) == 0
	if lane.Exhausted {
		lane.LastScan = time.Now().UTC().Truncate(time.Millisecond)
	}
	return save(scope, laneRaw, lane, false, guard)
}

func decodeProductVariantParentRetirement(head *datastore.ProductVariantRelationHead) (*productVariantParentRetirement, error) {
	var retired productVariantParentRetirement
	if head == nil || head.Phase != datastore.ProductVariantRelationRemoved || head.OperationID != "" ||
		head.Epoch < 2 || head.Epoch > math.MaxInt64 || len(head.Intent) == 0 || len(head.Intent) > 8<<10 || !json.Valid(head.Intent) {
		return nil, datastore.ErrRepairRequired
	}
	decoder := json.NewDecoder(bytes.NewReader(head.Intent))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&retired) != nil || retired.Version != 1 || retired.Epoch != head.Epoch {
		return nil, datastore.ErrRepairRequired
	}
	pending := *head
	pending.Epoch--
	pending.Phase, pending.OperationID = productVariantRelationParentRemove, retired.Removal.OperationID
	var err error
	pending.Intent, err = json.Marshal(retired.Removal)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantParentMutation(&pending); err != nil ||
		!utf8.ValidString(retired.Removal.Namespace) || strings.ContainsRune(retired.Removal.Namespace, 0) ||
		!utf8.ValidString(retired.Removal.Name) || strings.ContainsRune(retired.Removal.Name, 0) ||
		!retired.Removal.CreationTimestamp.Equal(retired.Removal.CreationTimestamp.UTC().Truncate(time.Millisecond)) {
		return nil, datastore.ErrRepairRequired
	}
	coverage, err := uuid.Parse(head.CoverageEpoch)
	if err != nil || coverage == uuid.Nil || coverage.String() != head.CoverageEpoch {
		return nil, datastore.ErrRepairRequired
	}
	return &retired, nil
}

func decodeProductVariantParentMutation(head *datastore.ProductVariantRelationHead) (productVariantParentMutationIntent, error) {
	var intent productVariantParentMutationIntent
	if head == nil || !isProductVariantParentMutationPhase(head.Phase) ||
		len(head.Intent) == 0 || len(head.Intent) > 4<<10 || !json.Valid(head.Intent) {
		return intent, datastore.ErrRepairRequired
	}
	decoder := json.NewDecoder(bytes.NewReader(head.Intent))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&intent) != nil {
		return intent, datastore.ErrRepairRequired
	}
	if head.Phase == productVariantRelationParentLifecycle {
		if intent.NextPhase != datastore.ProductVariantRelationTerminating {
			return intent, datastore.ErrRepairRequired
		}
	} else if head.Phase == productVariantRelationParentRemove {
		if intent.PreviousPhase != datastore.ProductVariantRelationTerminating || intent.NextPhase != datastore.ProductVariantRelationRemoved ||
			head.BlockingCount != 0 || head.CoveragePhase != datastore.ProductVariantRelationServing || head.CoverageEpoch == "" ||
			intent.NextVersion != intent.ExpectedVersion || intent.NextDigest != intent.PreviousDigest {
			return intent, datastore.ErrRepairRequired
		}
	} else if intent.NextPhase != "" {
		return intent, datastore.ErrRepairRequired
	}
	if head.Phase == productVariantRelationParentUpdate {
		var next translationTargetSourceRecord
		if intent.PreviousPhase != datastore.ProductVariantRelationStable || intent.NextSourceIdentity == "" ||
			len(intent.NextSourceIdentity) > 512 || intent.NextSourceIdentity == intent.SourceIdentity ||
			json.Unmarshal([]byte(intent.NextSourceIdentity), &next) != nil || next.NamespaceUID != intent.Key.NamespaceUID ||
			next.ContentDigest == "" || next.MutationID == "" || next.WriteToken != "" || next.Canceled || next.Invalidated {
			return intent, datastore.ErrRepairRequired
		}
		id, err := uuid.Parse(next.MutationID)
		if err != nil || id == uuid.Nil || id.String() != next.MutationID {
			return intent, datastore.ErrRepairRequired
		}
	} else if intent.NextSourceIdentity != "" {
		return intent, datastore.ErrRepairRequired
	}
	id, err := uuid.Parse(intent.OperationID)
	version, versionErr := strconv.ParseUint(intent.ExpectedVersion, 10, 64)
	var source translationTargetSourceRecord
	if err != nil || id == uuid.Nil || id.String() != intent.OperationID ||
		intent.OperationID != head.OperationID || intent.Key != head.Key ||
		validateProductVariantRelationKey(intent.Key) != nil ||
		intent.Namespace == "" || len(intent.Namespace) > 253 || intent.Name == "" || len(intent.Name) > 253 ||
		intent.CreationTimestamp.IsZero() || intent.ExpectedVersion != head.ResourceVersion ||
		versionErr != nil || version == 0 || strconv.FormatUint(version, 10) != intent.ExpectedVersion ||
		(head.Phase != productVariantRelationParentRemove && (version == math.MaxUint64 || strconv.FormatUint(version+1, 10) != intent.NextVersion)) ||
		(intent.PreviousPhase != datastore.ProductVariantRelationStable && intent.PreviousPhase != datastore.ProductVariantRelationTerminating) ||
		len(intent.SourceIdentity) == 0 || len(intent.SourceIdentity) > 512 ||
		json.Unmarshal([]byte(intent.SourceIdentity), &source) != nil || source.NamespaceUID != head.Key.NamespaceUID {
		return intent, datastore.ErrRepairRequired
	}
	for _, digest := range []string{intent.PreviousDigest, intent.NextDigest} {
		value, err := hex.DecodeString(digest)
		if err != nil || len(value) != sha256.Size || hex.EncodeToString(value) != digest {
			return intent, datastore.ErrRepairRequired
		}
	}
	return intent, nil
}

func productVariantParentStatusDigest(product *datastore.Product) (string, error) {
	if product == nil {
		return "", datastore.ErrInvalidArgument
	}
	// Candidate timestamps must compare at the precision stored by Scylla.
	image := *product
	image.CreationTimestamp = image.CreationTimestamp.UTC().Truncate(time.Millisecond)
	image.UpdateTimestamp = image.UpdateTimestamp.UTC().Truncate(time.Millisecond)
	if image.DeletionTimestamp != nil {
		when := image.DeletionTimestamp.UTC().Truncate(time.Millisecond)
		image.DeletionTimestamp = &when
	}
	raw, err := json.Marshal(&image)
	if err != nil {
		return "", datastore.ErrRepairRequired
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func (intent productVariantParentMutationIntent) mutation() translationTargetMutation {
	mutation := translationTargetMutation{
		NamespaceUID: intent.Key.NamespaceUID, Namespace: intent.Namespace, Kind: "Product",
		Name: intent.Name, UID: intent.Key.ProductUID, CreationTimestamp: intent.CreationTimestamp,
		PreviousIdentity: &intent.SourceIdentity, NextIdentity: intent.SourceIdentity,
		ParentStatusOperation: intent.OperationID,
		Retiring:              intent.NextPhase == datastore.ProductVariantRelationRemoved,
	}
	if intent.NextSourceIdentity != "" {
		mutation.NextIdentity, mutation.ParentUpdateOperation = intent.NextSourceIdentity, intent.OperationID
		mutation.ParentStatusOperation = ""
	}
	return mutation
}

func (s *scyllaDatastore) productVariantParentHead(ctx context.Context, namespace, uid, namespaceUID string) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	if namespaceUID == "" {
		domain, err := s.GetNamespaceByName(ctx, namespace)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		namespaceUID = domain.UID
	}
	head, _, err := s.readProductVariantRelationHead(ctx, datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID, ProductUID: uid})
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil
	}
	return head, err
}

func (s *scyllaDatastore) prepareProductVariantParentStatus(ctx context.Context, previous, candidate *datastore.Product) (*datastore.ProductVariantRelationHead, error) {
	return s.prepareProductVariantParentMutation(ctx, previous, candidate, productVariantRelationParentStatus)
}

func (s *scyllaDatastore) prepareProductVariantParentUpdate(ctx context.Context, previous, candidate *datastore.Product) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if previous == nil || candidate == nil {
		return nil, datastore.ErrInvalidArgument
	}
	// Authored publication cannot smuggle system/lifecycle or domain membership changes.
	protected := *candidate
	protected.ResourceVersion, protected.Generation = previous.ResourceVersion, previous.Generation
	protected.Revision, protected.UpdateTimestamp, protected.UpdateActor = previous.Revision, previous.UpdateTimestamp, previous.UpdateActor
	protected.Labels, protected.Annotations = previous.Labels, previous.Annotations
	protected.SourcePath, protected.GitCommitSHA, protected.GitRef = previous.SourcePath, previous.GitCommitSHA, previous.GitRef
	protected.Spec, protected.Body = previous.Spec, previous.Body
	digest, err := productVariantParentStatusDigest(&protected)
	before, beforeErr := productVariantParentStatusDigest(previous)
	generation := previous.Generation
	if !bytes.Equal(previous.Spec, candidate.Spec) || previous.Body != candidate.Body {
		if generation == math.MaxInt64 {
			return nil, datastore.ErrRepairRequired
		}
		generation++
	}
	if err != nil || beforeErr != nil || digest != before || previous.DeletionTimestamp != nil ||
		previous.Generation < 1 || candidate.Generation != generation {
		return nil, datastore.ErrProjectionNotReady
	}
	if _, err := catalog.DecodeProductOptionKeySets(previous.Spec); err != nil {
		return nil, datastore.ErrProjectionNotReady
	}
	if _, err := catalog.DecodeProductOptionKeySets(candidate.Spec); err != nil {
		return nil, datastore.ErrProjectionNotReady
	}
	return s.prepareProductVariantParentMutation(ctx, previous, candidate, productVariantRelationParentUpdate)
}

func (s *scyllaDatastore) prepareProductVariantParentTermination(ctx context.Context, previous, candidate *datastore.Product) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if previous == nil || candidate == nil {
		return nil, datastore.ErrInvalidArgument
	}
	if candidate.DeletionTimestamp == nil || candidate.DeletionTimestamp.IsZero() {
		return nil, datastore.ErrConflict
	}
	if previous.DeletionTimestamp != nil {
		if !previous.DeletionTimestamp.Equal(*candidate.DeletionTimestamp) {
			return nil, datastore.ErrConflict
		}
	} else {
		for _, finalizer := range previous.Finalizers {
			if !containsFinalizer(candidate.Finalizers, finalizer) {
				return nil, datastore.ErrConflict
			}
		}
	}
	protected := *candidate
	protected.ResourceVersion, protected.UpdateTimestamp, protected.UpdateActor = previous.ResourceVersion, previous.UpdateTimestamp, previous.UpdateActor
	protected.Finalizers, protected.DeletionTimestamp = previous.Finalizers, previous.DeletionTimestamp
	digest, err := productVariantParentStatusDigest(&protected)
	before, beforeErr := productVariantParentStatusDigest(previous)
	if err != nil || beforeErr != nil || digest != before {
		return nil, datastore.ErrConflict
	}
	return s.prepareProductVariantParentMutation(ctx, previous, candidate, productVariantRelationParentLifecycle)
}

func (s *scyllaDatastore) prepareProductVariantParentMutation(ctx context.Context, previous, candidate *datastore.Product, phase datastore.ProductVariantRelationPhase) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if previous == nil || candidate == nil {
		return nil, datastore.ErrInvalidArgument
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	head, err := s.productVariantParentHead(ctx, previous.Namespace, previous.UID, previous.TranslationTargetSource.NamespaceUID)
	if err != nil || head == nil {
		if err == nil && phase != productVariantRelationParentStatus {
			return nil, datastore.ErrProjectionNotReady
		}
		return nil, err
	}
	if head.Phase != datastore.ProductVariantRelationStable && head.Phase != datastore.ProductVariantRelationTerminating {
		return nil, datastore.ErrConflict
	}
	if head.ResourceVersion != previous.ResourceVersion {
		return nil, datastore.ErrProjectionNotReady
	}
	if previous.Kind != "Product" || previous.APIVersion != "catalog.gitstore.dev/v1beta1" ||
		(head.Phase == datastore.ProductVariantRelationTerminating) != (previous.DeletionTimestamp != nil) {
		return nil, datastore.ErrProjectionNotReady
	}
	if !bytes.Equal(previous.OwnerReferences, candidate.OwnerReferences) {
		return nil, datastore.ErrProjectionNotReady
	}
	if phase == productVariantRelationParentUpdate && head.Phase != datastore.ProductVariantRelationStable {
		return nil, datastore.ErrConflict
	}
	if phase == productVariantRelationParentRemove &&
		(head.Phase != datastore.ProductVariantRelationTerminating || datastore.ProductVariantRelationBlocksDeletion(head)) {
		return nil, datastore.ErrProjectionNotReady
	}
	if head.Epoch >= math.MaxInt64-1 {
		return nil, datastore.ErrRepairRequired
	}
	if err := s.checkProductVariantRetainedWriteAdmission(ctx); err != nil {
		return nil, err
	}
	var identity *string
	var retired *bool
	err = s.session.Session.Query(
		"SELECT translation_source_identity,translation_retired FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		previous.Namespace, previous.CreationTimestamp, mustParseUUID(previous.UID),
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&identity, &retired)
	if err != nil {
		return nil, err
	}
	if identity == nil || retired != nil {
		return nil, datastore.ErrProjectionNotReady
	}
	before, err := productVariantParentStatusDigest(previous)
	if err != nil {
		return nil, err
	}
	if phase != productVariantRelationParentStatus {
		current, err := s.getProductByKey(ctx, previous.Namespace, previous.CreationTimestamp, mustParseUUID(previous.UID))
		if err != nil {
			return nil, err
		}
		actual, err := productVariantParentStatusDigest(current)
		if err != nil || actual != before {
			return nil, datastore.ErrConflict
		}
	}
	after, err := productVariantParentStatusDigest(candidate)
	if err != nil {
		return nil, err
	}
	intent := productVariantParentMutationIntent{
		Key: head.Key, OperationID: uuid.NewString(), Namespace: previous.Namespace, Name: previous.Name,
		CreationTimestamp: previous.CreationTimestamp.UTC().Truncate(time.Millisecond), ExpectedVersion: previous.ResourceVersion, NextVersion: candidate.ResourceVersion,
		PreviousDigest: before, NextDigest: after, SourceIdentity: *identity, PreviousPhase: head.Phase,
	}
	if phase == productVariantRelationParentLifecycle {
		intent.NextPhase = datastore.ProductVariantRelationTerminating
	}
	if phase == productVariantRelationParentRemove {
		intent.NextPhase = datastore.ProductVariantRelationRemoved
	}
	if phase == productVariantRelationParentUpdate {
		row := toProductRow(candidate)
		captured, err := s.prepareTranslationTargetSourceIdentity(ctx, row, false)
		if err != nil {
			return nil, err
		}
		if captured == nil || *captured != *identity {
			return nil, datastore.ErrConflict
		}
		intent.NextSourceIdentity = row.TranslationSourceIdentity
	}
	next := *head
	next.Epoch++
	next.Phase, next.OperationID = phase, intent.OperationID
	next.Intent, err = json.Marshal(intent)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantParentMutation(&next); err != nil {
		return nil, err
	}
	if err := s.mutations.injector.Inject("reserve-variant-parent-mutation", failureBefore); err != nil {
		return nil, err
	}
	if err := s.compareProductVariantRelationHead(ctx, head, &next); err != nil {
		return nil, err
	}
	return &next, nil
}

func (s *scyllaDatastore) compareProductVariantParentStatus(ctx context.Context, head *datastore.ProductVariantRelationHead, candidate *datastore.Product) (bool, error) {
	return s.compareProductVariantParentMutation(ctx, head, candidate, productVariantRelationParentStatus)
}

func (s *scyllaDatastore) compareProductVariantParentUpdate(ctx context.Context, head *datastore.ProductVariantRelationHead, candidate *datastore.Product) (bool, error) {
	return s.compareProductVariantParentMutation(ctx, head, candidate, productVariantRelationParentUpdate)
}

func (s *scyllaDatastore) compareProductVariantParentTermination(ctx context.Context, head *datastore.ProductVariantRelationHead, candidate *datastore.Product) (bool, error) {
	return s.compareProductVariantParentMutation(ctx, head, candidate, productVariantRelationParentLifecycle)
}

func (s *scyllaDatastore) compareProductVariantParentMutation(ctx context.Context, head *datastore.ProductVariantRelationHead, candidate *datastore.Product, phase datastore.ProductVariantRelationPhase) (bool, error) {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return false, err
	}
	defer cancel()
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return false, err
	}
	if head.Phase != phase {
		return false, datastore.ErrRepairRequired
	}
	digest, err := productVariantParentStatusDigest(candidate)
	if err != nil || digest != intent.NextDigest {
		return false, datastore.ErrRepairRequired
	}
	if phase == productVariantRelationParentUpdate {
		var proof translationTargetSourceRecord
		if json.Unmarshal([]byte(intent.NextSourceIdentity), &proof) != nil {
			return false, datastore.ErrRepairRequired
		}
		content, err := translation.TargetContentDigestStringSpec(ctx, candidate.APIVersion, candidate.Kind, string(candidate.Spec), candidate.Body)
		if err != nil {
			return false, err
		}
		if content != proof.ContentDigest {
			return false, datastore.ErrRepairRequired
		}
	}
	return s.executeTranslationTargetCAS(ctx, intent.mutation(), func() (bool, error) {
		var applied bool
		var err error
		step := "finish-parent-status"
		switch phase {
		case productVariantRelationParentUpdate:
			step = "finish-parent-update"
			applied, err = s.publishProductVariantParentUpdate(ctx, intent, candidate)
		case productVariantRelationParentLifecycle:
			step = "finish-parent-termination"
			applied, err = s.publishProductVariantParentTermination(ctx, intent, candidate)
		case productVariantRelationParentRemove:
			step = "finish-parent-removal"
			applied, err = s.publishProductVariantParentRemoval(ctx, intent)
		default:
			applied, err = s.publishProductVariantParentStatus(ctx, intent, candidate)
		}
		if err != nil || !applied {
			return applied, err
		}
		if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
			return true, err
		}
		if phase == productVariantRelationParentRemove {
			return s.finishProductVariantParentRemoval(ctx, head)
		}
		source, err := s.getProductByKey(ctx, intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID))
		if err != nil {
			return true, err
		}
		return true, s.finishProductVariantParentMutation(ctx, head, source)
	})
}

func (s *scyllaDatastore) publishProductVariantParentStatus(ctx context.Context, intent productVariantParentMutationIntent, candidate *datastore.Product) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return false, err
	}
	defer release()
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	return s.session.Query(
		"UPDATE products_by_key SET resource_version=?,status=?,owner_references=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null AND translation_source_identity=?", nil,
	).WithContext(ctx).Bind(candidate.ResourceVersion, candidate.Status, candidate.OwnerReferences,
		intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID), intent.ExpectedVersion, intent.SourceIdentity).ExecCASRelease()
}

func (s *scyllaDatastore) publishProductVariantParentUpdate(ctx context.Context, intent productVariantParentMutationIntent, candidate *datastore.Product) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return false, err
	}
	defer release()
	current, err := s.qualifyProductVariantParentPreimage(ctx, intent)
	if err != nil || current == nil {
		return false, err
	}
	// Retained intents may predate keyed option validation.
	if _, err := catalog.DecodeProductOptionKeySets(current.Spec); err != nil {
		return false, datastore.ErrProjectionNotReady
	}
	if _, err := catalog.DecodeProductOptionKeySets(candidate.Spec); err != nil {
		return false, datastore.ErrProjectionNotReady
	}
	row := toProductRow(candidate)
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	return s.session.Query(
		"UPDATE products_by_key SET generation=?,resource_version=?,revision=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,"+
			"source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,translation_source_identity=? "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null AND translation_source_identity=?", nil,
	).WithContext(ctx).Bind(
		row.Generation, row.ResourceVersion, row.Revision, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations,
		row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, intent.NextSourceIdentity,
		intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID), intent.ExpectedVersion, intent.SourceIdentity,
	).ExecCASRelease()
}

func (s *scyllaDatastore) qualifyProductVariantParentPreimage(ctx context.Context, intent productVariantParentMutationIntent) (*datastore.Product, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	current, err := s.getProductByKey(ctx, intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID))
	if err != nil {
		return nil, err
	}
	if current.ResourceVersion != intent.ExpectedVersion {
		return nil, nil
	}
	digest, err := productVariantParentStatusDigest(current)
	if err != nil || digest != intent.PreviousDigest {
		return nil, datastore.ErrRepairRequired
	}
	return current, nil
}

func (s *scyllaDatastore) publishProductVariantParentTermination(ctx context.Context, intent productVariantParentMutationIntent, candidate *datastore.Product) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return false, err
	}
	defer release()
	current, err := s.qualifyProductVariantParentPreimage(ctx, intent)
	if err != nil || current == nil {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	return s.session.Query(
		"UPDATE products_by_key SET resource_version=?,deletion_timestamp=?,finalizers=?,update_timestamp=?,update_actor=? "+
			"WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND translation_retired=null "+
			"AND translation_source_identity=? AND deletion_timestamp=? AND finalizers=?", nil,
	).WithContext(ctx).Bind(
		candidate.ResourceVersion, candidate.DeletionTimestamp, candidate.Finalizers, candidate.UpdateTimestamp, candidate.UpdateActor,
		intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID), intent.ExpectedVersion, intent.SourceIdentity,
		current.DeletionTimestamp, current.Finalizers,
	).ExecCASRelease()
}

func (s *scyllaDatastore) finishProductVariantParentMutation(ctx context.Context, head *datastore.ProductVariantRelationHead, source *datastore.Product) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer release()
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return err
	}
	if source == nil {
		return datastore.ErrRepairRequired
	}
	if head.Phase == productVariantRelationParentRemove {
		return datastore.ErrRepairRequired
	}
	if source.UID != intent.Key.ProductUID || source.Namespace != intent.Namespace || source.Name != intent.Name ||
		!source.CreationTimestamp.Equal(intent.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	digest, err := productVariantParentStatusDigest(source)
	if err != nil {
		return err
	}
	if (source.ResourceVersion != intent.NextVersion || digest != intent.NextDigest) &&
		(source.ResourceVersion != intent.ExpectedVersion || digest != intent.PreviousDigest) {
		return datastore.ErrRepairRequired
	}
	phase := intent.PreviousPhase
	if source.ResourceVersion == intent.NextVersion && intent.NextPhase != "" {
		phase = intent.NextPhase
	}
	if (phase == datastore.ProductVariantRelationTerminating) != (source.DeletionTimestamp != nil) ||
		(source.DeletionTimestamp != nil && source.DeletionTimestamp.IsZero()) {
		return datastore.ErrRepairRequired
	}
	if err := s.advanceProductVariantParentOwnerReferences(ctx, source); err != nil {
		return err
	}
	next := *head
	next.Epoch++
	next.Phase, next.OperationID, next.Intent = phase, "", nil
	next.ResourceVersion = source.ResourceVersion
	return s.compareProductVariantRelationHead(ctx, head, &next)
}

// Membership is unchanged by cooperating publishers; monotonic metadata prevents
// an interrupted publisher from overwriting a newer cooperating write.
func (s *scyllaDatastore) advanceProductVariantParentOwnerReferences(ctx context.Context, source *datastore.Product) error {
	references, err := decodeOwnerReferences(source.OwnerReferences)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	nextVersion, err := strconv.ParseUint(source.ResourceVersion, 10, 64)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	for _, ref := range references {
		if ref.UID == "" {
			continue
		}
		repository := ref.RepositoryID
		if repository == "" {
			repository = source.RepositoryID
		}
		key := []any{source.Namespace, repository, ref.UID, ref.BlockOwnerDeletion, "Product", source.UID}
		settled := false
		for range 4 {
			var version, name *string
			err := s.session.Session.Query(
				"SELECT resource_version,name FROM owner_reference_dependents WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? AND dependent_kind=? AND dependent_uid=?", key...,
			).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &name)
			statement := "INSERT INTO owner_reference_dependents (namespace,repository_id,owner_uid,block_owner_deletion,dependent_kind,dependent_uid,name,resource_version) VALUES (?,?,?,?,?,?,?,?) IF NOT EXISTS"
			args := append(append([]any(nil), key...), source.Name, source.ResourceVersion)
			if err == nil {
				var currentVersion uint64
				parseErr := datastore.ErrInvalidArgument
				if version != nil {
					currentVersion, parseErr = strconv.ParseUint(*version, 10, 64)
				}
				if parseErr == nil && (currentVersion > nextVersion || (currentVersion == nextVersion && name != nil && *name == source.Name)) {
					settled = true
					break
				}
				statement = "UPDATE owner_reference_dependents SET name=?,resource_version=? WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? AND dependent_kind=? AND dependent_uid=? IF resource_version=? AND name=?"
				args = append([]any{source.Name, source.ResourceVersion}, key...)
				args = append(args, version, name)
			} else if !errors.Is(err, gocql.ErrNotFound) {
				return err
			}
			if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
				return err
			}
			applied, err := s.translationIndexCAS(ctx, statement, args...)
			if err != nil {
				return err
			}
			if applied {
				settled = true
				break
			}
		}
		if !settled {
			return datastore.ErrConflict
		}
	}
	return nil
}

// The caller must own this operation or prove abandonment before invoking recovery.
func (s *scyllaDatastore) recoverProductVariantParentMutation(ctx context.Context, head *datastore.ProductVariantRelationHead) (bool, error) {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return false, err
	}
	defer cancel()
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return false, err
	}
	if head.Phase == productVariantRelationParentRemove {
		if _, err := s.readProductVariantParentRemovalSource(ctx, intent); err != nil {
			return false, err
		}
		if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
			return false, err
		}
		if err := s.prepareTranslationTargetRetirement(ctx, "Product", intent.Namespace, intent.CreationTimestamp, intent.Key.ProductUID); err != nil {
			return false, err
		}
		if err := s.closeProductVariantParentMutationClock(ctx, intent); err != nil {
			return false, err
		}
		return s.finishProductVariantParentRemoval(ctx, head)
	}
	source, err := s.getProductByKey(ctx, intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID))
	if err != nil {
		return false, err
	}
	if source.Namespace != intent.Namespace || source.Name != intent.Name || !source.CreationTimestamp.Equal(intent.CreationTimestamp) {
		return false, datastore.ErrRepairRequired
	}
	if err := s.closeProductVariantParentMutationClock(ctx, intent); err != nil {
		return false, err
	}
	source, err = s.getProductByKey(ctx, intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID))
	if err != nil {
		return false, err
	}
	if err := s.finishProductVariantParentMutation(ctx, head, source); err != nil {
		return false, err
	}
	return source.ResourceVersion == intent.NextVersion, nil
}

func (s *scyllaDatastore) closeProductVariantParentMutationClock(ctx context.Context, intent productVariantParentMutationIntent) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer release()
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return err
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, intent.Namespace)
	if err != nil {
		return err
	}
	if clock.Owner != "" {
		owner, err := decodeTranslationTargetMutation(intent.Namespace, clock.Owner)
		if err != nil {
			return err
		}
		if owner.productVariantParentOperation() != intent.OperationID || owner.UID != intent.Key.ProductUID {
			return datastore.ErrConflict
		}
		return s.recoverTranslationTargetMutation(ctx, intent.Namespace, false)
	}
	return s.cancelTranslationTargetMutation(ctx, intent.mutation())
}

func (s *scyllaDatastore) guardProductVariantParentMutation(ctx context.Context, mutation translationTargetMutation) error {
	if mutation.Kind != "Product" {
		return nil
	}
	head, err := s.productVariantParentHead(ctx, mutation.Namespace, mutation.UID, mutation.NamespaceUID)
	if err != nil {
		return err
	}
	if head == nil {
		if mutation.productVariantParentOperation() != "" {
			return datastore.ErrProjectionNotReady
		}
		return nil
	}
	if mutation.productVariantParentOperation() == "" {
		return datastore.ErrProjectionNotReady
	}
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil {
		return datastore.ErrConflict
	}
	expected := intent.mutation()
	if intent.OperationID != mutation.productVariantParentOperation() || intent.Key.NamespaceUID != mutation.NamespaceUID ||
		intent.Namespace != mutation.Namespace || intent.Name != mutation.Name ||
		!intent.CreationTimestamp.Equal(mutation.CreationTimestamp) ||
		mutation.PreviousIdentity == nil || *mutation.PreviousIdentity != intent.SourceIdentity || mutation.NextIdentity != expected.NextIdentity ||
		mutation.ParentStatusOperation != expected.ParentStatusOperation || mutation.ParentUpdateOperation != expected.ParentUpdateOperation ||
		mutation.Retiring != expected.Retiring {
		return datastore.ErrConflict
	}
	return nil
}

// Domain and external target/dependent qualification remain caller obligations.
// This private primitive retains authority and routing for subsequent guarded cleanup.
func (s *scyllaDatastore) prepareProductVariantParentRemoval(ctx context.Context, source *datastore.Product) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if source == nil {
		return nil, datastore.ErrInvalidArgument
	}
	if source.DeletionTimestamp == nil || source.DeletionTimestamp.IsZero() || len(source.Finalizers) != 0 {
		return nil, datastore.ErrConflict
	}
	return s.prepareProductVariantParentMutation(ctx, source, source, productVariantRelationParentRemove)
}

func (s *scyllaDatastore) compareProductVariantParentRemoval(ctx context.Context, head *datastore.ProductVariantRelationHead, source *datastore.Product) (bool, error) {
	return s.compareProductVariantParentMutation(ctx, head, source, productVariantRelationParentRemove)
}

func (s *scyllaDatastore) publishProductVariantParentRemoval(ctx context.Context, intent productVariantParentMutationIntent) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return false, err
	}
	defer release()
	current, err := s.qualifyProductVariantParentPreimage(ctx, intent)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, nil
	}
	if err != nil || current == nil {
		return false, err
	}
	if intent.NextPhase != datastore.ProductVariantRelationRemoved || current.DeletionTimestamp == nil ||
		current.DeletionTimestamp.IsZero() || len(current.Finalizers) != 0 {
		return false, datastore.ErrRepairRequired
	}
	// This is an additional positive blocker check, not certification of legacy coverage.
	var blocker string
	err = s.session.Session.Query(
		"SELECT dependent_uid FROM owner_reference_dependents WHERE namespace=? AND repository_id=? AND owner_uid=? AND block_owner_deletion=? AND dependent_kind > '' LIMIT 1",
		current.Namespace, current.RepositoryID, current.UID, true,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&blocker)
	if err == nil {
		return false, datastore.ErrConflict
	}
	if !errors.Is(err, gocql.ErrNotFound) {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	if err := s.prepareTranslationTargetRetirement(ctx, "Product", intent.Namespace, intent.CreationTimestamp, intent.Key.ProductUID); err != nil {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	return s.session.Query(
		"UPDATE products_by_key SET translation_retired=true WHERE namespace=? AND creation_timestamp=? AND uid=? "+
			"IF resource_version=? AND translation_retired=null AND translation_source_identity=? AND deletion_timestamp=? AND finalizers=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(
		intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID), intent.ExpectedVersion, intent.SourceIdentity,
		current.DeletionTimestamp, current.Finalizers,
	).ExecCASRelease()
}

func (s *scyllaDatastore) readProductVariantParentRemovalSource(ctx context.Context, intent productVariantParentMutationIntent) (*productRow, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer release()
	var row productRow
	columns := strings.Join(s.productByNamespaceTable.Metadata().Columns, ",")
	err = s.session.Query(
		"SELECT "+columns+" FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?", nil,
	).WithContext(ctx).Consistency(gocql.Serial).Bind(intent.Namespace, intent.CreationTimestamp, mustParseUUID(intent.Key.ProductUID)).GetRelease(&row)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, err
	}
	source := fromProductRow(&row)
	digest, err := productVariantParentStatusDigest(source)
	var proof translationTargetSourceRecord
	if err != nil || digest != intent.PreviousDigest || source.ResourceVersion != intent.ExpectedVersion ||
		source.Namespace != intent.Namespace || source.Name != intent.Name || source.UID != intent.Key.ProductUID ||
		!source.CreationTimestamp.Equal(intent.CreationTimestamp) || source.DeletionTimestamp == nil ||
		source.DeletionTimestamp.IsZero() || len(source.Finalizers) != 0 ||
		len(row.TranslationSourceIdentity) == 0 || len(row.TranslationSourceIdentity) > 512 ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &proof) != nil || proof.NamespaceUID != intent.Key.NamespaceUID ||
		(row.TranslationRetired != nil && (!*row.TranslationRetired || row.TranslationSourceIdentity != intent.SourceIdentity)) {
		return nil, datastore.ErrRepairRequired
	}
	return &row, nil
}

func (s *scyllaDatastore) finishProductVariantParentRemoval(ctx context.Context, head *datastore.ProductVariantRelationHead) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return false, err
	}
	defer release()
	intent, err := decodeProductVariantParentMutation(head)
	if err != nil || head.Phase != productVariantRelationParentRemove {
		return false, datastore.ErrRepairRequired
	}
	row, err := s.readProductVariantParentRemovalSource(ctx, intent)
	if err != nil {
		return false, err
	}
	next := *head
	next.Epoch++
	next.Phase, next.OperationID, next.Intent = intent.PreviousPhase, "", nil
	committed := row.TranslationRetired != nil
	if committed {
		if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
			return false, err
		}
		if err := s.prepareTranslationTargetRetirement(ctx, "Product", intent.Namespace, intent.CreationTimestamp, intent.Key.ProductUID); err != nil {
			return false, err
		}
		if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
			return false, err
		}
		if err := s.retireTranslationTargetUID(ctx, "Product", intent.Key.ProductUID); err != nil {
			return false, err
		}
		next.Phase = datastore.ProductVariantRelationRemoved
		next.Intent, err = json.Marshal(productVariantParentRetirement{Version: 1, Epoch: next.Epoch, Removal: intent})
		if err != nil {
			return false, err
		}
	} else {
		retired, err := translationTargetUIDRetired(ctx, s.session.Session, "Product", row.UID)
		if err != nil {
			return false, err
		}
		if row.TranslationSourceIdentity == intent.SourceIdentity || retired {
			return false, datastore.ErrRepairRequired
		}
	}
	if err := s.mutations.injector.Inject("finish-parent-removal-head", failureBefore); err != nil {
		return committed, err
	}
	return committed, s.compareProductVariantRelationHead(ctx, head, &next)
}
