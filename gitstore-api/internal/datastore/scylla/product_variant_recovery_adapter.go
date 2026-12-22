// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/repair"
	"github.com/gocql/gocql"
)

const productVariantRepairFamily = repairCDCFamily

var productVariantRepairDirections = []string{"claims", "forward", "reverse"}

type productVariantRepairAdapter struct {
	store *scyllaDatastore
}

type productVariantRepairCursor struct {
	Version    int
	Generation string
	Coverage   string
	Shard      int
	View       int
	Family     int
	Paging     []byte
	Attempt    uint64
	Done       bool
}

type productVariantRepairCandidate struct {
	Direction  string
	Generation string
	Coverage   string
	Shard      int
	View       string
	Source     *productVariantProjectionCandidate
	Family     int
	Claim      *productVariantClaimProjectionKey
}

type productVariantRepairBuildStatus struct {
	View   string
	Host   string
	Status string
}

type productVariantRepairCoverageProof struct {
	Version         int
	Generation      string
	Coverage        string
	SchemaDigest    string
	DiscoveryDigest string
	SourceDigest    string
	ViewCount       int
	HostCount       int
	DirectionCount  int
	SourceCount     int
}

type productVariantRepairSourceProof struct {
	Key, Generation, Cursor, PendingNextCursor, InvalidReason string
	PendingCount                                              int
	CaughtUp                                                  bool
}

var _ repair.Adapter = (*productVariantRepairAdapter)(nil)

func (s *scyllaDatastore) RepairAdapters() []repair.Adapter {
	if s == nil {
		return nil
	}
	return []repair.Adapter{&productVariantRepairAdapter{store: s}}
}

func (s *scyllaDatastore) reconcileProductVariantRepairFeedChange(ctx context.Context, namespace string,
	created time.Time, uid string) error {
	if namespace == "" || created.IsZero() {
		return datastore.ErrInvalidArgument
	}
	control, err := (&productVariantRepairAdapter{store: s}).currentGeneration(ctx)
	if err != nil {
		return err
	}
	work := productVariantRepairCandidate{
		Direction: "forward", Generation: control.Generation, Coverage: control.Coverage, Shard: 0,
		Source: &productVariantProjectionCandidate{
			Namespace: namespace, CreationTimestamp: created.UTC().Truncate(time.Millisecond), UID: uid,
		},
	}
	if err := validateProductVariantRepairCandidate(work, s.keyspace); err != nil {
		return err
	}
	key, err := productVariantRepairCandidateKey(work)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(work)
	if err != nil {
		return err
	}
	outcome, err := (&productVariantRepairAdapter{store: s}).Reconcile(ctx, repair.Candidate{Key: key, Payload: payload})
	if err != nil {
		return err
	}
	switch outcome {
	case repair.OutcomeApplied, repair.OutcomeUnchanged:
		return nil
	case repair.OutcomeConflict, repair.OutcomePending:
		return datastore.ErrConflict
	default:
		return datastore.ErrRepairRequired
	}
}

func (a *productVariantRepairAdapter) Name() string {
	return productVariantRepairFamily
}

func (a *productVariantRepairAdapter) Directions() []string {
	return append([]string(nil), productVariantRepairDirections...)
}

func (a *productVariantRepairAdapter) currentGeneration(ctx context.Context) (*productVariantProjectionControl, error) {
	raw, err := a.store.readTranslationTargetMaintenanceCursorBound(ctx, productVariantProjectionScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	control, err := decodeProductVariantProjectionControl(*raw, a.store.keyspace)
	if err != nil {
		return nil, err
	}
	if control.Phase != "VERIFYING" {
		return nil, datastore.ErrProjectionNotReady
	}
	return control, nil
}

func initialProductVariantRepairCursor(direction string, control *productVariantProjectionControl) productVariantRepairCursor {
	cursor := productVariantRepairCursor{
		Version: 1, Generation: control.Generation, Coverage: control.Coverage,
	}
	if direction == "reverse" {
		cursor.View = 0
	}
	return cursor
}

func decodeProductVariantRepairCursor(raw, direction string, control *productVariantProjectionControl) (productVariantRepairCursor, error) {
	if raw == "" {
		return initialProductVariantRepairCursor(direction, control), nil
	}
	var cursor productVariantRepairCursor
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 4096 || !json.Valid([]byte(raw)) || decoder.Decode(&cursor) != nil ||
		cursor.Version != 1 || cursor.Shard < 0 || cursor.Shard > 64 ||
		cursor.View < 0 || cursor.View > len(productVariantProjectionReverseViews) ||
		cursor.Family < 0 || cursor.Family > len(productVariantClaimProjectionFamilies) ||
		len(cursor.Paging) > 2048 || cursor.Generation == "" || cursor.Coverage == "" {
		return productVariantRepairCursor{}, datastore.ErrRepairRequired
	}
	if cursor.Generation != control.Generation || cursor.Coverage != control.Coverage {
		return initialProductVariantRepairCursor(direction, control), nil
	}
	switch direction {
	case "forward":
		if cursor.View != 0 || cursor.Family != 0 || cursor.Attempt != 0 ||
			cursor.Shard == 64 && !cursor.Done {
			return productVariantRepairCursor{}, datastore.ErrRepairRequired
		}
	case "reverse":
		if cursor.Family != 0 || cursor.Attempt != 0 ||
			cursor.View == len(productVariantProjectionReverseViews) && (!cursor.Done || cursor.Shard != 0) {
			return productVariantRepairCursor{}, datastore.ErrRepairRequired
		}
	case "claims":
		if cursor.View != 0 || len(cursor.Paging) != 0 ||
			cursor.Family == len(productVariantClaimProjectionFamilies) && (!cursor.Done || cursor.Shard != 0) {
			return productVariantRepairCursor{}, datastore.ErrRepairRequired
		}
	default:
		return productVariantRepairCursor{}, datastore.ErrInvalidArgument
	}
	return cursor, nil
}

func encodeProductVariantRepairCursor(cursor productVariantRepairCursor) (string, error) {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return "", err
	}
	if len(raw) > 4096 {
		return "", datastore.ErrRepairRequired
	}
	return string(raw), nil
}

func verifyProductVariantRepairLaneCursor(raw, direction string, control *productVariantProjectionControl) error {
	cursor, err := decodeProductVariantRepairCursor(raw, direction, control)
	if err != nil {
		return datastore.ErrProjectionNotReady
	}
	var persisted productVariantRepairCursor
	if json.Unmarshal([]byte(raw), &persisted) != nil {
		return datastore.ErrProjectionNotReady
	}
	if persisted.Generation != control.Generation || persisted.Coverage != control.Coverage {
		return repair.ErrCoverageChanged
	}
	if !cursor.Done {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func productVariantRepairCandidateKey(candidate productVariantRepairCandidate) (string, error) {
	switch candidate.Direction {
	case "forward":
		if candidate.Source == nil {
			return "", datastore.ErrRepairRequired
		}
		return fmt.Sprintf("forward/%02d/%s", candidate.Shard, candidate.Source.UID), nil
	case "reverse":
		if candidate.Source == nil || candidate.View == "" {
			return "", datastore.ErrRepairRequired
		}
		bucket := sha256.Sum256([]byte(candidate.Source.Bucket))
		return fmt.Sprintf("reverse/%s/%02d/%s/%x", candidate.View, candidate.Shard,
			candidate.Source.UID, bucket), nil
	case "claims":
		if candidate.Claim == nil {
			return "", datastore.ErrRepairRequired
		}
		raw, err := json.Marshal(candidate.Claim)
		if err != nil {
			return "", err
		}
		digest := sha256.Sum256(raw)
		return fmt.Sprintf("claims/%02d/%02d/%x", candidate.Family, candidate.Shard, digest), nil
	default:
		return "", datastore.ErrInvalidArgument
	}
}

func (a *productVariantRepairAdapter) Discover(ctx context.Context, direction, rawCursor string, limit int) (repair.Page, error) {
	if limit <= 0 || limit > 256 {
		return repair.Page{}, datastore.ErrInvalidArgument
	}
	control, err := a.currentGeneration(ctx)
	if err != nil {
		return repair.Page{}, err
	}
	cursor, err := decodeProductVariantRepairCursor(rawCursor, direction, control)
	if err != nil {
		return repair.Page{}, err
	}
	if cursor.Done {
		return repair.Page{}, datastore.ErrInvalidArgument
	}

	candidate, cursor, err := discoverProductVariantRepairBatch(ctx, cursor, limit,
		func(ctx context.Context, cursor productVariantRepairCursor) (*productVariantRepairCandidate, productVariantRepairCursor, error) {
			return a.discoverOne(ctx, direction, control, cursor)
		})
	if err != nil {
		return repair.Page{}, err
	}
	next, err := encodeProductVariantRepairCursor(cursor)
	if err != nil {
		return repair.Page{}, err
	}
	page := repair.Page{NextCursor: next, Done: cursor.Done}
	if candidate != nil {
		key, err := productVariantRepairCandidateKey(*candidate)
		if err != nil {
			return repair.Page{}, err
		}
		payload, err := json.Marshal(candidate)
		if err != nil {
			return repair.Page{}, err
		}
		page.Candidates = []repair.Candidate{{Key: key, Payload: payload}}
	}
	return page, nil
}

func discoverProductVariantRepairBatch(ctx context.Context, cursor productVariantRepairCursor, limit int,
	discover func(context.Context, productVariantRepairCursor) (*productVariantRepairCandidate, productVariantRepairCursor, error),
) (*productVariantRepairCandidate, productVariantRepairCursor, error) {
	var stopAt time.Time
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		// Leave time for the engine to persist the continuation before its turn expires.
		stopAt = deadline.Add(-remaining / 3)
	}
	for probes := range limit {
		if err := ctx.Err(); err != nil {
			return nil, cursor, err
		}
		if probes > 0 && !stopAt.IsZero() && !time.Now().Before(stopAt) {
			return nil, cursor, nil
		}
		candidate, next, err := discover(ctx, cursor)
		if err != nil {
			return nil, cursor, err
		}
		cursor = next
		if candidate != nil || cursor.Done {
			return candidate, cursor, nil
		}
	}
	return nil, cursor, nil
}

func (a *productVariantRepairAdapter) discoverOne(ctx context.Context, direction string,
	control *productVariantProjectionControl, cursor productVariantRepairCursor) (*productVariantRepairCandidate, productVariantRepairCursor, error) {
	switch direction {
	case "forward":
		if cursor.Shard >= 64 {
			cursor.Done = true
			return nil, cursor, nil
		}
		source, paging, err := a.store.readProductVariantProjectionForwardPage(ctx, cursor.Shard, cursor.Paging)
		if err != nil {
			return nil, cursor, err
		}
		candidate := (*productVariantRepairCandidate)(nil)
		if source != nil {
			candidate = &productVariantRepairCandidate{
				Direction: direction, Generation: control.Generation, Coverage: control.Coverage,
				Shard: cursor.Shard, Source: source,
			}
		}
		cursor.Paging = paging
		if len(paging) == 0 {
			cursor.Shard++
			cursor.Paging = nil
			if cursor.Shard == 64 {
				cursor.Done = true
			}
		}
		return candidate, cursor, nil
	case "reverse":
		if cursor.View >= len(productVariantProjectionReverseViews) {
			cursor.Done = true
			return nil, cursor, nil
		}
		view := productVariantProjectionReverseViews[cursor.View]
		source, paging, err := a.store.readProductVariantProjectionKeyPage(ctx, view.view, view.column,
			view.column, cursor.Shard, cursor.Paging)
		if err != nil {
			return nil, cursor, err
		}
		candidate := (*productVariantRepairCandidate)(nil)
		if source != nil {
			candidate = &productVariantRepairCandidate{
				Direction: direction, Generation: control.Generation, Coverage: control.Coverage,
				Shard: cursor.Shard, View: view.view, Source: source,
			}
		}
		cursor.Paging = paging
		if len(paging) == 0 {
			cursor.Shard++
			cursor.Paging = nil
			if cursor.Shard == 64 {
				cursor.Shard = 0
				cursor.View++
				if cursor.View == len(productVariantProjectionReverseViews) {
					cursor.Done = true
				}
			}
		}
		return candidate, cursor, nil
	case "claims":
		return a.discoverClaim(ctx, control, cursor)
	default:
		return nil, cursor, datastore.ErrInvalidArgument
	}
}

func (a *productVariantRepairAdapter) discoverClaim(ctx context.Context, control *productVariantProjectionControl,
	cursor productVariantRepairCursor) (*productVariantRepairCandidate, productVariantRepairCursor, error) {
	for cursor.Family < len(productVariantClaimProjectionFamilies) &&
		productVariantClaimProjectionFamilies[cursor.Family].table == "" {
		cursor.Family++
		cursor.Shard = 0
	}
	if cursor.Family == len(productVariantClaimProjectionFamilies) {
		cursor.Done = true
		return nil, cursor, nil
	}
	scope := fmt.Sprintf("%s/%d/%02d", productVariantClaimProjectionScope, cursor.Family, cursor.Shard)
	previous, err := a.store.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return nil, cursor, err
	}
	next := &productVariantClaimProjectionCheckpoint{
		productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
			Version: 1, Keyspace: a.store.keyspace, Generation: control.Generation,
			Coverage: control.Coverage, Shard: cursor.Shard,
		},
		Family: cursor.Family,
	}
	if previous != nil {
		next, err = decodeProductVariantClaimProjectionCheckpoint(*previous, a.store.keyspace, false)
		if err != nil {
			return nil, cursor, err
		}
		if next.Family != cursor.Family || next.Shard != cursor.Shard {
			return nil, cursor, datastore.ErrRepairRequired
		}
		if next.Generation != control.Generation || next.Coverage != control.Coverage {
			next = &productVariantClaimProjectionCheckpoint{
				productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
					Version: 1, Keyspace: a.store.keyspace, Generation: control.Generation,
					Coverage: control.Coverage, Shard: cursor.Shard,
				},
				Family: cursor.Family,
			}
			if err := a.store.saveProductVariantClaimProjectionCheckpoint(ctx, control, scope, previous, next, true); err != nil {
				return nil, cursor, err
			}
			cursor.Attempt++
			return nil, cursor, nil
		}
	}
	if next.Claim == nil {
		if next.Exhausted {
			if cursor.Attempt > 0 {
				cursor.advanceClaimLane()
				return nil, cursor, nil
			}
			next.Cursor, next.Exhausted, next.LastScan = nil, false, time.Time{}
		}
		claim, paging, err := a.store.readProductVariantClaimProjectionPage(ctx, cursor.Family, cursor.Shard, next.Cursor)
		if err != nil {
			if invalidProductVariantPagingState(err, next.Cursor) {
				next.Cursor = nil
				return nil, cursor, errors.Join(err,
					a.store.saveProductVariantClaimProjectionCheckpoint(ctx, control, scope, previous, next, false))
			}
			return nil, cursor, err
		}
		next.Claim, next.Cursor, next.Exhausted = claim, paging, len(paging) == 0
		if next.Exhausted {
			next.LastScan = time.Now().UTC().Truncate(time.Millisecond)
		}
		if err := a.store.saveProductVariantClaimProjectionCheckpoint(ctx, control, scope, previous, next, false); err != nil {
			return nil, cursor, err
		}
		if claim == nil {
			if next.Exhausted {
				cursor.advanceClaimLane()
			} else {
				cursor.Attempt++
			}
			return nil, cursor, nil
		}
	}
	claim := &productVariantRepairCandidate{
		Direction: "claims", Generation: control.Generation, Coverage: control.Coverage,
		Shard: cursor.Shard, Family: cursor.Family, Claim: next.Claim,
	}
	if cursor.Attempt == ^uint64(0) {
		return nil, cursor, datastore.ErrRepairRequired
	}
	cursor.Attempt++
	return claim, cursor, nil
}

func (c *productVariantRepairCursor) advanceClaimLane() {
	c.Attempt = 0
	c.Shard++
	if c.Shard == 64 {
		c.Shard = 0
		c.Family++
		for c.Family < len(productVariantClaimProjectionFamilies) &&
			productVariantClaimProjectionFamilies[c.Family].table == "" {
			c.Family++
		}
	}
	if c.Family == len(productVariantClaimProjectionFamilies) {
		c.Done = true
	}
}

func (a *productVariantRepairAdapter) Reconcile(ctx context.Context, candidate repair.Candidate) (repair.Outcome, error) {
	var work productVariantRepairCandidate
	decoder := json.NewDecoder(bytes.NewReader(candidate.Payload))
	decoder.DisallowUnknownFields()
	if len(candidate.Payload) == 0 || len(candidate.Payload) > 64<<10 || decoder.Decode(&work) != nil {
		return 0, datastore.ErrRepairRequired
	}
	if err := validateProductVariantRepairCandidate(work, a.store.keyspace); err != nil {
		return 0, err
	}
	key, err := productVariantRepairCandidateKey(work)
	if err != nil {
		return 0, err
	}
	if candidate.Key != key {
		return 0, datastore.ErrRepairRequired
	}
	control, err := a.currentGeneration(ctx)
	if err != nil {
		return 0, err
	}
	if work.Generation != control.Generation || work.Coverage != control.Coverage {
		if err := a.rereadObsoleteCandidate(ctx, work); err != nil {
			return 0, err
		}
		return repair.OutcomeUnchanged, nil
	}
	switch work.Direction {
	case "forward":
		if work.Source == nil {
			return 0, datastore.ErrRepairRequired
		}
		_, outcome, err := a.store.checkProductVariantProjectionSource(ctx, control, *work.Source)
		if err != nil {
			return 0, err
		}
		switch outcome {
		case "MATCH", "RETIRED_MATCH", "CANCELED_MATCH", "SOURCE_MISSING":
			return repair.OutcomeUnchanged, nil
		default:
			return repair.OutcomeConflict, nil
		}
	case "reverse":
		if work.Source == nil || productVariantProjectionReverseColumn(work.View) == "" {
			return 0, datastore.ErrRepairRequired
		}
		_, outcome, err := a.store.checkProductVariantProjectionReverseEntry(ctx, control, work.View, *work.Source)
		if err != nil {
			return 0, err
		}
		switch outcome {
		case "MATCH", "RETIRED_MATCH", "VIEW_GONE":
			return repair.OutcomeUnchanged, nil
		default:
			return repair.OutcomeConflict, nil
		}
	case "claims":
		return a.reconcileClaim(ctx, control, work)
	default:
		return 0, datastore.ErrInvalidArgument
	}
}

func (a *productVariantRepairAdapter) reconcileClaim(ctx context.Context, control *productVariantProjectionControl,
	work productVariantRepairCandidate) (repair.Outcome, error) {
	if work.Claim == nil || work.Family < 0 || work.Family >= len(productVariantClaimProjectionFamilies) ||
		work.Shard < 0 || work.Shard >= 64 {
		return 0, datastore.ErrRepairRequired
	}
	scope := fmt.Sprintf("%s/%d/%02d", productVariantClaimProjectionScope, work.Family, work.Shard)
	raw, err := a.store.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return 0, err
	}
	if raw == nil {
		return repair.OutcomeUnchanged, nil
	}
	lane, err := decodeProductVariantClaimProjectionCheckpoint(*raw, a.store.keyspace, false)
	if err != nil {
		return 0, err
	}
	if lane.Generation != control.Generation || lane.Coverage != control.Coverage ||
		lane.Claim == nil || !reflect.DeepEqual(lane.Claim, work.Claim) {
		return repair.OutcomeUnchanged, nil
	}
	if err := a.store.verifyProductVariantClaimProjectionCandidate(ctx, control, scope, raw, lane); err != nil {
		return 0, err
	}
	current, err := a.store.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return 0, err
	}
	if current == nil {
		return 0, datastore.ErrRepairRequired
	}
	remaining, err := decodeProductVariantClaimProjectionCheckpoint(*current, a.store.keyspace, false)
	if err != nil {
		return 0, err
	}
	if remaining.Claim != nil && reflect.DeepEqual(remaining.Claim, work.Claim) {
		return repair.OutcomePending, nil
	}
	return repair.OutcomeUnchanged, nil
}

func (a *productVariantRepairAdapter) rereadObsoleteCandidate(ctx context.Context, work productVariantRepairCandidate) error {
	switch work.Direction {
	case "forward", "reverse":
		if work.Source == nil {
			return datastore.ErrRepairRequired
		}
		_, err := a.store.readProductVariantSourceAuthority(ctx, work.Source.Namespace,
			work.Source.CreationTimestamp, work.Source.UID)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil
		}
		return err
	case "claims":
		if work.Claim == nil || work.Family < 0 || work.Family >= len(productVariantClaimProjectionFamilies) {
			return datastore.ErrRepairRequired
		}
		_, _, err := a.store.readProductVariantClaimProjectionOwner(ctx, work.Family, *work.Claim)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil
		}
		return err
	default:
		return datastore.ErrInvalidArgument
	}
}

func validateProductVariantRepairCandidate(candidate productVariantRepairCandidate, keyspace string) error {
	if candidate.Direction == "" || candidate.Generation == "" || candidate.Coverage == "" {
		return datastore.ErrRepairRequired
	}
	switch candidate.Direction {
	case "forward", "reverse":
		if candidate.Source == nil || candidate.Shard < 0 || candidate.Shard >= 64 {
			return datastore.ErrRepairRequired
		}
		checkpoint := productVariantProjectionForwardCheckpoint{
			Version: 1, Keyspace: keyspace, Generation: candidate.Generation,
			Coverage: candidate.Coverage, Shard: candidate.Shard, Pending: candidate.Source,
			View: candidate.View,
		}
		raw, err := json.Marshal(checkpoint)
		if err != nil {
			return err
		}
		_, err = decodeProductVariantProjectionCheckpoint(string(raw), keyspace, false, candidate.Direction == "reverse")
		return err
	case "claims":
		if candidate.Claim == nil || candidate.Family < 0 || candidate.Family >= len(productVariantClaimProjectionFamilies) ||
			candidate.Shard < 0 || candidate.Shard >= 64 {
			return datastore.ErrRepairRequired
		}
		checkpoint := productVariantClaimProjectionCheckpoint{
			productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
				Version: 1, Keyspace: keyspace, Generation: candidate.Generation,
				Coverage: candidate.Coverage, Shard: candidate.Shard,
			},
			Family: candidate.Family, Claim: candidate.Claim,
		}
		raw, err := json.Marshal(checkpoint)
		if err != nil {
			return err
		}
		_, err = decodeProductVariantClaimProjectionCheckpoint(string(raw), keyspace, false)
		return err
	default:
		return datastore.ErrInvalidArgument
	}
}

func (a *productVariantRepairAdapter) VerifyCoverage(ctx context.Context, lanes map[string]repair.LaneProgress) (repair.CoverageEvidence, error) {
	control, err := a.currentGeneration(ctx)
	if err != nil {
		return repair.CoverageEvidence{}, err
	}
	type laneEvidence struct {
		Direction string
		Cursor    string
	}
	laneProof := make([]laneEvidence, 0, len(productVariantRepairDirections))
	for _, direction := range productVariantRepairDirections {
		lane, ok := lanes[direction]
		if !ok || !lane.Done || len(lane.Pending) != 0 || lane.PendingNextCursor != "" ||
			lane.PendingPageDone || lane.ConsecutiveRetries != 0 || !lane.RetryAfter.IsZero() {
			return repair.CoverageEvidence{}, datastore.ErrProjectionNotReady
		}
		if err := verifyProductVariantRepairLaneCursor(lane.Cursor, direction, control); err != nil {
			return repair.CoverageEvidence{}, err
		}
		laneProof = append(laneProof, laneEvidence{Direction: direction, Cursor: lane.Cursor})
	}
	sourceDigest, sourceCount, err := a.privateSourceProof(ctx)
	if err != nil {
		return repair.CoverageEvidence{}, err
	}
	schemas, err := a.store.readProductVariantProjectionSchemas(ctx)
	if err != nil {
		return repair.CoverageEvidence{}, err
	}
	hosts, err := a.store.readProductVariantProjectionHosts(ctx)
	if err != nil {
		return repair.CoverageEvidence{}, err
	}
	if !reflect.DeepEqual(control.Schemas, schemas) || !reflect.DeepEqual(control.Hosts, hosts) {
		return repair.CoverageEvidence{}, datastore.ErrProjectionNotReady
	}
	buildProof := make([]productVariantRepairBuildStatus, 0, len(control.Schemas)*len(control.Hosts))
	for _, schema := range control.Schemas {
		iter := a.store.session.Session.Query(`SELECT host_id,status FROM system_distributed.view_build_status
			WHERE keyspace_name=? AND view_name=? LIMIT 251`, a.store.keyspace, schema.View).
			WithContext(ctx).Consistency(gocql.One).PageSize(251).PageState(nil).Iter()
		statuses := make(map[string]string, len(control.Hosts))
		var host gocql.UUID
		var status string
		for iter.Scan(&host, &status) {
			if len(statuses) >= 250 {
				_ = iter.Close()
				return repair.CoverageEvidence{}, datastore.ErrProjectionNotReady
			}
			statuses[host.String()] = status
		}
		if err := iter.Close(); err != nil {
			return repair.CoverageEvidence{}, err
		}
		if !productVariantProjectionBuildComplete(control.Hosts, statuses) {
			return repair.CoverageEvidence{}, datastore.ErrProjectionNotReady
		}
		for _, hostID := range control.Hosts {
			buildProof = append(buildProof, productVariantRepairBuildStatus{
				View: schema.View, Host: hostID, Status: statuses[hostID],
			})
		}
	}
	if err := a.store.checkProductVariantProjectionGeneration(ctx, control); err != nil {
		return repair.CoverageEvidence{}, err
	}
	schemaRaw, err := json.Marshal(struct {
		Schemas []productVariantProjectionSchema
		Hosts   []string
		Builds  []productVariantRepairBuildStatus
	}{Schemas: schemas, Hosts: hosts, Builds: buildProof})
	if err != nil {
		return repair.CoverageEvidence{}, err
	}
	schemaDigest := sha256.Sum256(schemaRaw)
	laneRaw, err := json.Marshal(laneProof)
	if err != nil {
		return repair.CoverageEvidence{}, err
	}
	laneDigest := sha256.Sum256(laneRaw)
	verifiedAt := time.Now().UTC()
	proof, err := json.Marshal(productVariantRepairCoverageProof{
		Version: 1, Generation: control.Generation, Coverage: control.Coverage,
		SchemaDigest: fmt.Sprintf("%x", schemaDigest), DiscoveryDigest: fmt.Sprintf("%x", laneDigest),
		SourceDigest: sourceDigest, ViewCount: len(schemas), HostCount: len(hosts),
		DirectionCount: len(laneProof), SourceCount: sourceCount,
	})
	if err != nil {
		return repair.CoverageEvidence{}, err
	}
	return repair.CoverageEvidence{
		Epoch:      control.Generation + "/" + control.Coverage,
		Directions: append([]string(nil), productVariantRepairDirections...),
		VerifiedAt: verifiedAt,
		Proof:      proof,
	}, nil
}

func (a *productVariantRepairAdapter) privateSourceProof(ctx context.Context) (string, int, error) {
	store := a.store.RepairCheckpointStore()
	if store == nil {
		return "", 0, datastore.ErrProjectionNotReady
	}
	checkpoint, err := store.Load(ctx, productVariantRepairFamily)
	if err != nil {
		return "", 0, err
	}
	global, ok := checkpoint.Sources[repairCDCSourceKey]
	if !ok || global.Generation == "" || global.InvalidReason != "" || len(global.Pending) != 0 ||
		global.PendingNextCursor != "" || !global.CaughtUp {
		return "", 0, datastore.ErrProjectionNotReady
	}
	keys := make([]string, 0, len(checkpoint.Sources))
	for key := range checkpoint.Sources {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	hash := sha256.New()
	streamCount := 0
	for _, key := range keys {
		source := checkpoint.Sources[key]
		if source.Generation == "" || source.InvalidReason != "" || len(source.Pending) != 0 {
			return "", 0, datastore.ErrProjectionNotReady
		}
		if strings.HasPrefix(key, repairCDCStreamKey) {
			streamCount++
			if source.Generation != global.Generation || source.Cursor == "" ||
				source.PendingNextCursor != "" || !source.CaughtUp {
				return "", 0, datastore.ErrProjectionNotReady
			}
		} else if key == repairCDCSourceKey {
			if source.PendingNextCursor != "" || !source.CaughtUp {
				return "", 0, datastore.ErrProjectionNotReady
			}
		} else {
			return "", 0, datastore.ErrRepairRequired
		}
		raw, err := json.Marshal(productVariantRepairSourceProof{
			Key: key, Generation: source.Generation, Cursor: source.Cursor,
			PendingNextCursor: source.PendingNextCursor, InvalidReason: source.InvalidReason,
			PendingCount: len(source.Pending), CaughtUp: source.CaughtUp,
		})
		if err != nil {
			return "", 0, err
		}
		if _, err := hash.Write(raw); err != nil {
			return "", 0, err
		}
		if _, err := hash.Write([]byte{'\n'}); err != nil {
			return "", 0, err
		}
	}
	if streamCount == 0 {
		return "", 0, datastore.ErrProjectionNotReady
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), len(keys), nil
}
