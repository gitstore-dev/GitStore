// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type productVariantProjectionVerification struct {
	Version                        int
	Keyspace, Generation, Coverage string
	Shard                          int
	Pending                        productVariantProjectionCandidate
	Attempts                       int
	Outcome                        string
	CheckedAt, NextAttempt         time.Time
	ResourceVersion, WriteFence    string
	View                           string `json:",omitempty"`
}

func productVariantProjectionFence(fence *string) string {
	if fence == nil {
		return "null"
	}
	return *fence
}

func (v *productVariantProjectionVerification) matched() bool {
	return v.Outcome == "MATCH" || v.Outcome == "RETIRED_MATCH"
}

func (v *productVariantProjectionVerification) observedSource() bool {
	return v.matched() || v.View == "" && v.Outcome == "CANCELED_MATCH"
}

func (v *productVariantProjectionVerification) finished() bool {
	return v.observedSource() || v.View != "" && v.Outcome == "VIEW_GONE"
}

func productVariantProjectionRetryDelay(attempts int) time.Duration {
	if attempts >= 7 {
		return time.Minute
	}
	return time.Second << (max(attempts, 1) - 1)
}

func decodeProductVariantProjectionVerification(raw, keyspace string, shard int) (*productVariantProjectionVerification, error) {
	return decodeProductVariantProjectionVerificationDirection(raw, keyspace, shard, "")
}

func decodeProductVariantProjectionVerificationDirection(raw, keyspace string, shard int, view string) (*productVariantProjectionVerification, error) {
	var result productVariantProjectionVerification
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	limit := 4096
	if view != "" {
		limit = 8192
	}
	if len(raw) > limit || !json.Valid([]byte(raw)) || decoder.Decode(&result) != nil || result.View != view ||
		result.Shard != shard || result.CheckedAt.IsZero() ||
		!result.CheckedAt.Equal(result.CheckedAt.UTC().Truncate(time.Millisecond)) {
		return nil, datastore.ErrRepairRequired
	}
	scope := productVariantProjectionForwardCheckpoint{
		Version: result.Version, Keyspace: result.Keyspace, Generation: result.Generation,
		Coverage: result.Coverage, Shard: result.Shard, Pending: &result.Pending, View: result.View,
	}
	encoded, err := json.Marshal(scope)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantProjectionCheckpoint(string(encoded), keyspace, false, view != ""); err != nil {
		return nil, err
	}
	if result.observedSource() {
		if result.Attempts != 0 || !result.NextAttempt.IsZero() || result.ResourceVersion == "" || len(result.ResourceVersion) > 256 ||
			(result.WriteFence == "null" && result.Outcome == "CANCELED_MATCH") {
			return nil, datastore.ErrRepairRequired
		}
		if result.WriteFence != "null" {
			id, err := uuid.Parse(result.WriteFence)
			if err != nil || id == uuid.Nil || id.String() != result.WriteFence {
				return nil, datastore.ErrRepairRequired
			}
		}
	} else if result.finished() {
		if result.Attempts != 0 || !result.NextAttempt.IsZero() || result.ResourceVersion != "" || result.WriteFence != "" {
			return nil, datastore.ErrRepairRequired
		}
	} else {
		switch result.Outcome {
		case "SOURCE_MISSING", "SOURCE_INVALID", "SOURCE_BUSY", "SOURCE_UNFENCED", "UID_UNVERIFIED",
			"BUCKET_MISMATCH", "VIEW_MISSING", "VIEW_UNEXPECTED", "SOURCE_CHANGED", "READ_FAILED",
			"CLAIM_MISSING", "CLAIM_MISMATCH", "CLAIM_VIEW_MISSING", "CLAIM_UNRELEASED":
		default:
			return nil, datastore.ErrRepairRequired
		}
		if result.Attempts < 1 || result.Attempts > 7 || result.ResourceVersion != "" || result.WriteFence != "" ||
			!result.NextAttempt.Equal(result.CheckedAt.Add(productVariantProjectionRetryDelay(result.Attempts))) {
			return nil, datastore.ErrRepairRequired
		}
	}
	return &result, nil
}

func (s *scyllaDatastore) verifyProductVariantProjectionForwardCandidate(ctx context.Context, generation *productVariantProjectionControl,
	scope string, previous *string, lane *productVariantProjectionForwardCheckpoint) (resultErr error) {
	verificationScope := scope + "/verification"
	limit := 4096
	if lane.View != "" {
		limit = 8192
	}
	prior, err := s.readTranslationTargetMaintenanceCursorBound(ctx, verificationScope, translationTargetMaintenanceRoot, limit)
	if err != nil {
		return err
	}
	result := &productVariantProjectionVerification{
		Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage,
		Shard: lane.Shard, Pending: *lane.Pending, View: lane.View,
	}
	if prior != nil {
		stored, err := decodeProductVariantProjectionVerificationDirection(*prior, s.keyspace, lane.Shard, lane.View)
		if err != nil {
			return err
		}
		if stored.Generation == generation.Generation && stored.Coverage == generation.Coverage && stored.Pending == *lane.Pending {
			result.Attempts = stored.Attempts
			delay := time.Until(stored.NextAttempt)
			if time.Since(stored.CheckedAt) >= 0 && delay > 0 && delay <= time.Minute {
				return nil
			}
		}
	}
	var row *productVariantSourceRow
	var outcome string
	var workErr error
	if lane.View == "" {
		row, outcome, workErr = s.checkProductVariantProjectionSource(ctx, generation, *lane.Pending)
	} else {
		row, outcome, workErr = s.checkProductVariantProjectionReverseEntry(ctx, generation, lane.View, *lane.Pending)
	}
	defer func() { resultErr = errors.Join(workErr, resultErr) }()
	result.Outcome, result.CheckedAt = outcome, time.Now().UTC().Truncate(time.Millisecond)
	if result.finished() {
		result.Attempts = 0
		if result.observedSource() {
			result.ResourceVersion, result.WriteFence = row.ResourceVersion, productVariantProjectionFence(row.WriteFence)
		}
	} else {
		result.Attempts = min(result.Attempts+1, 7)
		result.NextAttempt = result.CheckedAt.Add(productVariantProjectionRetryDelay(result.Attempts))
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantProjectionVerificationDirection(string(raw), s.keyspace, lane.Shard, lane.View); err != nil {
		return err
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return err
	}
	step := "advance-variant-projection-forward-verification"
	if lane.View != "" {
		step = "advance-variant-projection-reverse-verification"
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, verificationScope, translationTargetMaintenanceRoot, prior, string(raw)); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject(step, failureAfter); err != nil {
		return err
	}
	if !result.finished() {
		return nil
	}
	// This is an observation of one source version, not serving coverage or
	// permission to release lifecycle ownership. Lost acknowledgements recheck.
	lane.Pending = nil
	if lane.Exhausted {
		lane.LastScan = result.CheckedAt
	}
	return s.saveProductVariantProjectionForwardCheckpoint(ctx, generation, scope, previous, lane, false)
}

func (s *scyllaDatastore) checkProductVariantProjectionReverseEntry(ctx context.Context, generation *productVariantProjectionControl,
	view string, candidate productVariantProjectionCandidate) (*productVariantSourceRow, string, error) {
	column := productVariantProjectionReverseColumn(view)
	if column == "" {
		return nil, "VIEW_UNEXPECTED", datastore.ErrRepairRequired
	}
	present := func() (bool, error) {
		if err := s.mutations.injector.Inject("verify-variant-projection-reverse-view", failureBefore); err != nil {
			return false, err
		}
		var found gocql.UUID
		err := s.session.Session.Query(fmt.Sprintf(`SELECT uid FROM %s
			WHERE %s=? AND creation_timestamp=? AND uid=? AND namespace=?`, view, column),
			candidate.Bucket, candidate.CreationTimestamp, mustParseUUID(candidate.UID), candidate.Namespace).
			WithContext(ctx).Consistency(gocql.Quorum).Scan(&found)
		if injected := s.mutations.injector.Inject("verify-variant-projection-reverse-view-result", failureBefore); injected != nil {
			return false, errors.Join(err, injected)
		}
		if errors.Is(err, gocql.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	exists, err := present()
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if !exists {
		return nil, "VIEW_GONE", nil
	}
	row, outcome, err := s.checkProductVariantProjectionSource(ctx, generation, candidate)
	if err != nil || outcome != "MATCH" && outcome != "RETIRED_MATCH" && outcome != "CANCELED_MATCH" {
		return nil, outcome, err
	}
	exists, err = present()
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if !exists {
		return nil, "VIEW_GONE", nil
	}
	if outcome == "CANCELED_MATCH" {
		return nil, "VIEW_UNEXPECTED", nil
	}
	var bucket *string
	switch column {
	case "namespace_bucket":
		bucket = row.NamespaceBucket
	case "global_bucket":
		bucket = row.GlobalBucket
	case "parent_name_bucket":
		bucket = row.ParentNameBucket
	case "parent_uid_bucket":
		bucket = row.ParentUIDBucket
	case "pending_bucket":
		bucket = row.PendingBucket
	}
	if bucket == nil || *bucket != candidate.Bucket {
		if generation != nil && generation.Phase == "VERIFYING" &&
			(outcome == "RETIRED_MATCH" || outcome == "MATCH" && column != "pending_bucket") {
			discovery := productVariantSourceDiscovery{}
			retired := outcome == "RETIRED_MATCH"
			if !retired {
				discovery = productVariantSourceDiscovery{
					Namespace: row.NamespaceBucket, Global: row.GlobalBucket, ParentName: row.ParentNameBucket,
					ParentUID: row.ParentUIDBucket, Pending: row.PendingBucket,
				}
			}
			switch column {
			case "namespace_bucket":
				discovery.Namespace = &candidate.Bucket
			case "global_bucket":
				discovery.Global = &candidate.Bucket
			case "parent_name_bucket":
				discovery.ParentName = &candidate.Bucket
			case "parent_uid_bucket":
				discovery.ParentUID = &candidate.Bucket
			case "pending_bucket":
				discovery.Pending = &candidate.Bucket
			}
			guard := func() error {
				if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
					return err
				}
				return s.checkProductVariantProjectionUID(ctx, row, retired, true)
			}
			var repairErr error
			if retired {
				repairErr = s.refreshProductVariantProjectionRetiredDiscovery(ctx, row, discovery, guard)
			} else {
				source, err := row.source()
				if err != nil {
					return nil, "SOURCE_INVALID", nil
				}
				repairErr = s.refreshProductVariantProjectionLiveDiscovery(ctx, row, source, discovery, guard)
			}
			if repairErr != nil {
				outcome, err := productVariantProjectionRepairFailure(repairErr, "VIEW_UNEXPECTED")
				return nil, outcome, err
			}
			exists, err = present()
			if err != nil {
				return nil, "READ_FAILED", err
			}
			if !exists {
				return nil, "VIEW_GONE", nil
			}
		}
		return nil, "VIEW_UNEXPECTED", nil
	}
	return row, outcome, nil
}

func (s *scyllaDatastore) checkProductVariantProjectionSource(ctx context.Context, generation *productVariantProjectionControl,
	candidate productVariantProjectionCandidate) (*productVariantSourceRow, string, error) {
	return s.qualifyProductVariantProjectionSource(ctx, generation, candidate, true)
}

func (s *scyllaDatastore) qualifyProductVariantProjectionSource(ctx context.Context, generation *productVariantProjectionControl,
	candidate productVariantProjectionCandidate, repairDerived bool) (*productVariantSourceRow, string, error) {
	row, err := s.readProductVariantSourceAuthority(ctx, candidate.Namespace, candidate.CreationTimestamp, candidate.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, "SOURCE_MISSING", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if row.Kind == "" && row.APIVersion == "" {
		return s.checkProductVariantProjectionCanceledSource(ctx, row)
	}
	retired := row.TranslationRetired != nil && *row.TranslationRetired
	source, err := row.source()
	if retired {
		// Qualify the closed target image, not observed discovery closure.
		// Permanent UID proof, exact repair and actual thin absence follow.
		closed := *row
		closed.NamespaceBucket, closed.GlobalBucket, closed.ParentNameBucket, closed.ParentUIDBucket, closed.PendingBucket = nil, nil, nil, nil, nil
		source, err = productVariantRetiredSource(&closed)
	}
	if err != nil ||
		source.Kind != "ProductVariant" || source.APIVersion != "catalog.gitstore.dev/v1beta1" {
		return nil, "SOURCE_INVALID", nil
	}
	var frozen translationTargetSourceRecord
	if json.Unmarshal([]byte(row.TranslationSourceIdentity), &frozen) != nil || frozen.WriteToken == "" ||
		(!retired && (frozen.Canceled || frozen.Invalidated)) {
		return nil, "SOURCE_INVALID", nil
	}
	if row.MutationIntent != nil || (!retired && row.PendingBucket != nil) {
		return nil, "SOURCE_BUSY", nil
	}
	if len(row.ResourceVersion) > 256 {
		return nil, "SOURCE_UNFENCED", nil
	}
	if row.WriteFence != nil {
		id, err := uuid.Parse(*row.WriteFence)
		if err != nil || id == uuid.Nil || id.String() != *row.WriteFence {
			return nil, "SOURCE_UNFENCED", nil
		}
	}
	protectedUIDError := func(err error) (*productVariantSourceRow, string, error) {
		if errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrProjectionNotReady) {
			return nil, "UID_UNVERIFIED", nil
		}
		return nil, "READ_FAILED", err
	}
	if err := s.checkProductVariantProjectionUID(ctx, row, retired, false); err != nil {
		return protectedUIDError(err)
	}
	parentUID, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, "SOURCE_INVALID", nil
	}
	discovery := productVariantSourceDiscovery{}
	if !retired {
		discovery = productVariantExpectedSourceDiscovery(row, source.ProductRefName, parentUID)
	}
	guard := func() error {
		if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
			return err
		}
		return s.checkProductVariantProjectionUID(ctx, row, retired, true)
	}
	if !discovery.matches(row) {
		if !repairDerived {
			return nil, "BUCKET_MISMATCH", nil
		}
		var repairErr error
		if retired {
			repairErr = s.compareProductVariantSourceDiscovery(ctx, row, discovery, "repair-variant-projection-retired", guard)
		} else {
			repairErr = s.repairProductVariantProjectionLive(ctx, row, source, discovery, guard)
		}
		if repairErr != nil {
			outcome, err := productVariantProjectionRepairFailure(repairErr, "BUCKET_MISMATCH")
			return nil, outcome, err
		}
		row.NamespaceBucket, row.GlobalBucket = discovery.Namespace, discovery.Global
		row.ParentNameBucket, row.ParentUIDBucket, row.PendingBucket = discovery.ParentName, discovery.ParentUID, discovery.Pending
	}
	claims, outcome, err := s.checkProductVariantProjectionSourceClaims(ctx, row, parentUID, retired, false)
	if err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	outcome, err = s.checkProductVariantSourceViews(ctx, row, source, parentUID, retired)
	if err == nil && outcome == "VIEW_MISSING" && !retired && repairDerived &&
		generation != nil && generation.Phase == "VERIFYING" {
		if err := s.refreshProductVariantProjectionLive(ctx, row, source, discovery, guard); err != nil {
			outcome, err := productVariantProjectionRepairFailure(err, "VIEW_MISSING")
			return nil, outcome, err
		}
		outcome, err = s.checkProductVariantSourceViews(ctx, row, source, parentUID, false)
	}
	if err == nil && outcome == "VIEW_UNEXPECTED" && retired && repairDerived &&
		generation != nil && generation.Phase == "VERIFYING" {
		if err := s.refreshProductVariantProjectionRetired(ctx, row, source, parentUID, guard); err != nil {
			outcome, err := productVariantProjectionRepairFailure(err, "VIEW_UNEXPECTED")
			return nil, outcome, err
		}
		outcome, err = s.checkProductVariantSourceViews(ctx, row, source, parentUID, true)
	}
	if err != nil || outcome != "MATCH" && outcome != "RETIRED_MATCH" {
		return nil, outcome, err
	}
	if err := s.mutations.injector.Inject("verify-variant-projection-claims", failureBefore); err != nil {
		return nil, "READ_FAILED", err
	}
	currentClaims, outcome, err := s.checkProductVariantProjectionSourceClaims(ctx, row, parentUID, retired, true)
	if err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	if !reflect.DeepEqual(claims, currentClaims) {
		return nil, "SOURCE_CHANGED", nil
	}
	outcome, err = s.checkProductVariantProjectionSourceCurrent(ctx, row, retired)
	if err != nil || outcome != "MATCH" && outcome != "RETIRED_MATCH" {
		return nil, outcome, err
	}
	return row, outcome, nil
}

func productVariantProjectionRepairFailure(err error, held string) (string, error) {
	if errors.Is(err, datastore.ErrConflict) {
		return "SOURCE_CHANGED", nil
	}
	if errors.Is(err, datastore.ErrProjectionNotReady) || errors.Is(err, datastore.ErrRepairRequired) ||
		errors.Is(err, datastore.ErrNotFound) || errors.Is(err, gocql.ErrNotFound) {
		return held, nil
	}
	return "READ_FAILED", err
}

func (s *scyllaDatastore) refreshProductVariantProjectionLive(ctx context.Context, row *productVariantSourceRow,
	source *datastore.ProductVariant, discovery productVariantSourceDiscovery, guard func() error) error {
	// A same-value CAS need not rebuild a view row. Interrupted clearing leaves
	// only derived drift for the existing durable candidate to repair.
	if err := s.repairProductVariantProjectionLive(ctx, row, source, productVariantSourceDiscovery{}, guard); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("refresh-variant-projection-view-cleared", failureBefore); err != nil {
		return err
	}
	cleared := *row
	cleared.NamespaceBucket, cleared.GlobalBucket, cleared.ParentNameBucket, cleared.ParentUIDBucket, cleared.PendingBucket = nil, nil, nil, nil, nil
	return s.repairProductVariantProjectionLive(ctx, &cleared, source, discovery, guard)
}

func (s *scyllaDatastore) refreshProductVariantProjectionLiveDiscovery(ctx context.Context, row *productVariantSourceRow,
	source *datastore.ProductVariant, discovery productVariantSourceDiscovery, guard func() error) error {
	// Never open live pending discovery: an interrupted pulse would look like
	// unowned mutation work, unlike ordinary repairable listing-bucket drift.
	if discovery.Pending != nil {
		return datastore.ErrProjectionNotReady
	}
	expected := productVariantSourceDiscovery{
		Namespace: row.NamespaceBucket, Global: row.GlobalBucket, ParentName: row.ParentNameBucket,
		ParentUID: row.ParentUIDBucket, Pending: row.PendingBucket,
	}
	if err := s.repairProductVariantProjectionLive(ctx, row, source, discovery, guard); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("refresh-variant-projection-live-opened", failureBefore); err != nil {
		return err
	}
	opened := *row
	opened.NamespaceBucket, opened.GlobalBucket = discovery.Namespace, discovery.Global
	opened.ParentNameBucket, opened.ParentUIDBucket, opened.PendingBucket = discovery.ParentName, discovery.ParentUID, discovery.Pending
	return s.repairProductVariantProjectionLive(ctx, &opened, source, expected, guard)
}

func (s *scyllaDatastore) refreshProductVariantProjectionRetired(ctx context.Context, row *productVariantSourceRow,
	source *datastore.ProductVariant, parentUID string, guard func() error) error {
	// Closing already-null buckets need not delete orphan keys. Pulse only
	// derived discovery; permanent retirement and accepted authority stay closed.
	discovery := productVariantExpectedSourceDiscovery(row, source.ProductRefName, parentUID)
	pending := variantDiscoveryBucket(datastore.ProductVariantCursorScope{
		Kind: "pending", Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String(),
	}, row.UID)
	discovery.Pending = &pending
	return s.refreshProductVariantProjectionRetiredDiscovery(ctx, row, discovery, guard)
}

func (s *scyllaDatastore) refreshProductVariantProjectionRetiredDiscovery(ctx context.Context, row *productVariantSourceRow,
	discovery productVariantSourceDiscovery, guard func() error) error {
	if err := s.compareProductVariantSourceDiscovery(ctx, row, discovery, "refresh-variant-projection-retired", guard); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("refresh-variant-projection-retired-opened", failureBefore); err != nil {
		return err
	}
	opened := *row
	opened.NamespaceBucket, opened.GlobalBucket = discovery.Namespace, discovery.Global
	opened.ParentNameBucket, opened.ParentUIDBucket, opened.PendingBucket = discovery.ParentName, discovery.ParentUID, discovery.Pending
	return s.compareProductVariantSourceDiscovery(ctx, &opened, productVariantSourceDiscovery{}, "repair-variant-projection-retired", guard)
}

func productVariantProjectionCanceledNameClaimMatches(row *productVariantSourceRow, owner *productVariantClaimOwner, operation, fence string) bool {
	return productVariantProjectionClosedClaimMatches(row, owner) &&
		owner.OperationID == operation && owner.WriteFence == fence
}

func (s *scyllaDatastore) checkProductVariantProjectionCanceledSource(ctx context.Context, row *productVariantSourceRow) (*productVariantSourceRow, string, error) {
	identity := datastore.ProductVariantIdentity{Namespace: row.Namespace, Name: row.Name, UID: row.UID.String()}
	owner := productVariantClaimOwner{VariantUID: identity.UID, CreationTimestamp: row.CreationTimestamp}
	canonicalUUID := func(value string) bool {
		id, err := uuid.Parse(value)
		return err == nil && id != uuid.Nil && id.String() == value
	}
	if row.NamespaceUID == (gocql.UUID{}) || !validProductVariantClaimReleaseValue(row.Name, owner) ||
		validateProductVariantInitialCancellation(row, identity, row.NamespaceUID.String(), "") != nil ||
		len(row.ResourceVersion) > 256 || !canonicalUUID(*row.WriteFence) {
		return nil, "SOURCE_INVALID", nil
	}
	var proof translationTargetSourceRecord
	decoder := json.NewDecoder(strings.NewReader(row.TranslationSourceIdentity))
	decoder.DisallowUnknownFields()
	if len(row.TranslationSourceIdentity) > 4096 || decoder.Decode(&proof) != nil ||
		!reflect.DeepEqual(proof, translationTargetSourceRecord{
			TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
				NamespaceUID: row.NamespaceUID.String(), WriteToken: *row.WriteFence,
			},
			Canceled: true, Invalidated: true,
		}) {
		return nil, "SOURCE_INVALID", nil
	}
	type allocation struct {
		Namespace         string      `db:"namespace"`
		CreationTimestamp time.Time   `db:"creation_timestamp"`
		NamespaceUID      *gocql.UUID `db:"namespace_uid"`
		Name              *string     `db:"initial_name"`
		OperationID       *string     `db:"initial_operation_id"`
		WriteFence        *string     `db:"initial_write_fence"`
	}
	type boundary struct {
		Allocation *allocation
		Name       *productVariantClaimOwner
	}
	readBoundary := func() (*boundary, string, error) {
		var retired *bool
		err := s.session.Session.Query(`SELECT retired FROM translation_target_tombstones_by_uid
			WHERE kind='ProductVariant' AND uid=?`, row.UID).WithContext(ctx).Consistency(gocql.Serial).Scan(&retired)
		if err == nil {
			// Any accepted-UID receipt contradicts an unpublished cancellation.
			return nil, "UID_UNVERIFIED", nil
		}
		if !errors.Is(err, gocql.ErrNotFound) {
			return nil, "READ_FAILED", err
		}
		current := &allocation{}
		err = s.session.Query(`SELECT namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence
			FROM product_variants_by_uid WHERE uid=?`, nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(row.UID).GetRelease(current)
		if errors.Is(err, gocql.ErrNotFound) {
			current = nil
		} else if err != nil {
			return nil, "READ_FAILED", err
		} else if current.Namespace != row.Namespace || !scyllaTimestampEqual(current.CreationTimestamp, row.CreationTimestamp) ||
			current.NamespaceUID == nil || *current.NamespaceUID != row.NamespaceUID || current.Name == nil || *current.Name != row.Name ||
			current.OperationID == nil || !canonicalUUID(*current.OperationID) ||
			current.WriteFence == nil || !canonicalUUID(*current.WriteFence) || *current.WriteFence == *row.WriteFence {
			return nil, "UID_UNVERIFIED", nil
		}
		name, err := s.readProductVariantClaimOwner(ctx, row.NamespaceUID.String(), row.Name, false)
		if errors.Is(err, datastore.ErrNotFound) {
			name = nil
		} else if errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrProjectionNotReady) {
			return nil, "CLAIM_MISMATCH", nil
		} else if err != nil {
			return nil, "READ_FAILED", err
		} else if name.VariantUID == identity.UID {
			if current == nil || !productVariantProjectionCanceledNameClaimMatches(row, name, *current.OperationID, *current.WriteFence) {
				return nil, "CLAIM_UNRELEASED", nil
			}
			var found string
			err = s.session.Session.Query(`SELECT namespace FROM product_variant_names_by_bucket
				WHERE claim_bucket=? AND namespace=? AND name=?`,
				*name.DiscoveryBucket, row.NamespaceUID.String(), row.Name).
				WithContext(ctx).Consistency(gocql.Quorum).Scan(&found)
			if errors.Is(err, gocql.ErrNotFound) {
				return nil, "CLAIM_VIEW_MISSING", nil
			}
			if err != nil {
				return nil, "READ_FAILED", err
			}
			if found != row.NamespaceUID.String() {
				return nil, "CLAIM_MISMATCH", nil
			}
		}
		return &boundary{Allocation: current, Name: name}, "MATCH", nil
	}
	before, outcome, err := readBoundary()
	if err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	if err := s.mutations.injector.Inject("verify-variant-projection-cancellation", failureBefore); err != nil {
		return nil, "READ_FAILED", err
	}
	current, err := s.readProductVariantSourceAuthority(ctx, row.Namespace, row.CreationTimestamp, row.UID.String())
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, "SOURCE_MISSING", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if !reflect.DeepEqual(row, current) {
		return nil, "SOURCE_CHANGED", nil
	}
	after, outcome, err := readBoundary()
	if err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	if !reflect.DeepEqual(before, after) {
		return nil, "SOURCE_CHANGED", nil
	}
	return row, "CANCELED_MATCH", nil
}

func (s *scyllaDatastore) checkProductVariantProjectionUID(ctx context.Context, row *productVariantSourceRow, retired, reverse bool) error {
	checkLocator := func() error {
		locator, err := s.readProductVariantIdentityLocatorSnapshot(ctx, datastore.ProductVariantIdentity{
			Namespace: row.Namespace, Name: row.Name, UID: row.UID.String(),
		})
		if err == nil && (!locator.CreationTimestamp.Equal(row.CreationTimestamp) ||
			locator.NamespaceUID != nil && *locator.NamespaceUID != row.NamespaceUID) {
			err = datastore.ErrRepairRequired
		}
		return err
	}
	checkReceipt := func() error {
		receipt, err := s.readProductVariantUIDReceipt(ctx, row, retired)
		if err == nil && receipt == nil {
			err = datastore.ErrProjectionNotReady
		}
		return err
	}
	if reverse {
		if err := checkReceipt(); err != nil {
			return err
		}
		return checkLocator()
	}
	if err := checkLocator(); err != nil {
		return err
	}
	return checkReceipt()
}

func (s *scyllaDatastore) checkProductVariantProjectionSourceCurrent(ctx context.Context, row *productVariantSourceRow, retired bool) (string, error) {
	if err := s.checkProductVariantProjectionUID(ctx, row, retired, true); err != nil {
		if errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrProjectionNotReady) {
			return "UID_UNVERIFIED", nil
		}
		return "READ_FAILED", err
	}
	if err := s.mutations.injector.Inject("verify-variant-projection-forward-source", failureBefore); err != nil {
		return "READ_FAILED", err
	}
	var current productVariantSourceRow
	err := s.session.Query(`SELECT namespace_uid,name,resource_version,product_ref_name,translation_source_identity,
		deletion_timestamp,finalizers,owner_references,repository_id,sku,kind,api_version,
		translation_retired,write_fence,mutation_intent,combination_hash,namespace_bucket,global_bucket,
		parent_name_bucket,parent_uid_bucket,pending_bucket FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, []string{"namespace", "creation_timestamp", "uid"}).
		WithContext(ctx).Consistency(gocql.Serial).BindMap(map[string]any{
		"namespace": row.Namespace, "creation_timestamp": row.CreationTimestamp, "uid": row.UID,
	}).GetRelease(&current)
	if errors.Is(err, gocql.ErrNotFound) {
		return "SOURCE_CHANGED", nil
	}
	if err != nil {
		return "READ_FAILED", err
	}
	expected := *row
	expected.productVariantRow = productVariantRow{
		Name: row.Name, ResourceVersion: row.ResourceVersion, ProductRefName: row.ProductRefName,
		NamespaceUID: row.NamespaceUID, NamespaceBucket: row.NamespaceBucket, GlobalBucket: row.GlobalBucket,
		ParentNameBucket: row.ParentNameBucket, ParentUIDBucket: row.ParentUIDBucket,
		TranslationSourceIdentity: row.TranslationSourceIdentity, TranslationRetired: row.TranslationRetired,
		DeletionTimestamp: row.DeletionTimestamp, Finalizers: row.Finalizers, OwnerReferences: row.OwnerReferences,
		RepositoryID: row.RepositoryID, SKU: row.SKU,
		Kind: row.Kind, APIVersion: row.APIVersion,
	}
	if !reflect.DeepEqual(&expected, &current) {
		return "SOURCE_CHANGED", nil
	}
	if retired {
		return "RETIRED_MATCH", nil
	}
	return "MATCH", nil
}

type productVariantProjectionSourceClaims struct {
	Keys        []*productVariantClaimOwner
	Combination *productVariantCombinationClaim
}

func productVariantProjectionLiveClaimMatches(row *productVariantSourceRow, owner *productVariantClaimOwner) bool {
	return row != nil && owner != nil && owner.Owned && !owner.Closed &&
		owner.VariantUID == row.UID.String() && scyllaTimestampEqual(owner.CreationTimestamp, row.CreationTimestamp) &&
		owner.DiscoveryBucket != nil && *owner.DiscoveryBucket == productVariantClaimBucket(uuid.UUID(row.UID))
}

func productVariantProjectionClosedClaimMatches(row *productVariantSourceRow, owner *productVariantClaimOwner) bool {
	return row != nil && owner != nil && owner.Owned && owner.Closed &&
		owner.VariantUID == row.UID.String() && scyllaTimestampEqual(owner.CreationTimestamp, row.CreationTimestamp) &&
		owner.DiscoveryBucket != nil && *owner.DiscoveryBucket == productVariantClaimBucket(uuid.UUID(row.UID))
}

func (s *scyllaDatastore) checkProductVariantProjectionSourceClaims(ctx context.Context, row *productVariantSourceRow,
	parentUID string, retired, reverse bool) (*productVariantProjectionSourceClaims, string, error) {
	values := []string{row.Name}
	if row.SKU != "" {
		values = append(values, row.SKU)
	}
	observed := &productVariantProjectionSourceClaims{Keys: make([]*productVariantClaimOwner, len(values))}
	if reverse {
		claim, outcome, err := s.checkProductVariantProjectionSourceCombination(ctx, row, parentUID, retired)
		if err != nil || outcome != "MATCH" {
			return nil, outcome, err
		}
		observed.Combination = claim
	}
	for index := range values {
		i := index
		if reverse {
			i = len(values) - 1 - index
		}
		owner, err := s.readProductVariantClaimOwner(ctx, row.NamespaceUID.String(), values[i], i == 1)
		if errors.Is(err, datastore.ErrNotFound) {
			if retired {
				continue
			}
			return nil, "CLAIM_MISSING", nil
		}
		if errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrProjectionNotReady) {
			return nil, "CLAIM_MISMATCH", nil
		}
		if err != nil {
			return nil, "READ_FAILED", err
		}
		observed.Keys[i] = owner
		if retired {
			if owner.VariantUID != row.UID.String() {
				continue
			}
			if !productVariantProjectionClosedClaimMatches(row, owner) {
				return nil, "CLAIM_UNRELEASED", nil
			}
		} else if !productVariantProjectionLiveClaimMatches(row, owner) {
			return nil, "CLAIM_MISMATCH", nil
		}
		table, column := "product_variant_names_by_bucket", "name"
		if i == 1 {
			table, column = "product_variant_skus_by_bucket", "sku"
		}
		if err := s.mutations.injector.Inject("verify-variant-projection-claim-view", failureBefore); err != nil {
			return nil, "READ_FAILED", err
		}
		var found string
		err = s.session.Session.Query(fmt.Sprintf(`SELECT namespace FROM %s WHERE claim_bucket=? AND namespace=? AND %s=?`,
			table, column), *owner.DiscoveryBucket, row.NamespaceUID.String(), values[i]).
			WithContext(ctx).Consistency(gocql.Quorum).Scan(&found)
		if errors.Is(err, gocql.ErrNotFound) {
			return nil, "CLAIM_VIEW_MISSING", nil
		}
		if err != nil {
			return nil, "READ_FAILED", err
		}
	}
	if !reverse {
		claim, outcome, err := s.checkProductVariantProjectionSourceCombination(ctx, row, parentUID, retired)
		if err != nil || outcome != "MATCH" {
			return nil, outcome, err
		}
		observed.Combination = claim
	}
	return observed, "MATCH", nil
}

func (s *scyllaDatastore) checkProductVariantProjectionSourceCombination(ctx context.Context, row *productVariantSourceRow,
	parentUID string, retired bool) (*productVariantCombinationClaim, string, error) {
	if row.CombinationHash == nil || *row.CombinationHash == "" {
		return nil, "MATCH", nil
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(json.RawMessage(row.Spec))
	if err != nil || len(pairs) == 0 || parentUID == "" {
		return nil, "CLAIM_MISMATCH", nil
	}
	canonical, err := catalog.EncodeProductVariantOptions(pairs)
	if err != nil || canonical.Hash != *row.CombinationHash {
		return nil, "CLAIM_MISMATCH", nil
	}
	claim, err := s.readProductVariantCombinationSlot(ctx, row.NamespaceUID.String(), parentUID, canonical.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, "CLAIM_MISSING", nil
	}
	if errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrProjectionNotReady) ||
		errors.Is(err, datastore.ErrInvalidArgument) {
		return nil, "CLAIM_MISMATCH", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if !bytes.Equal(claim.CanonicalBytes, canonical.Bytes) {
		return nil, "CLAIM_MISMATCH", nil
	}
	sameUID := claim.Owner.VariantUID == row.UID.String()
	sameBirth := scyllaTimestampEqual(claim.Owner.CreationTimestamp, row.CreationTimestamp)
	if !retired && (!sameUID || !sameBirth || claim.Owner.Closed) ||
		retired && sameUID && (!sameBirth || !claim.Owner.Closed || !claim.Owner.Owned) {
		return nil, "CLAIM_MISMATCH", nil
	}
	if err := s.mutations.injector.Inject("verify-variant-projection-combination-view", failureBefore); err != nil {
		return nil, "READ_FAILED", err
	}
	var hash string
	err = s.session.Session.Query(`SELECT combination_hash FROM product_variant_combinations_by_bucket
		WHERE claim_bucket=? AND namespace_uid=? AND product_uid=? AND combination_hash=?`,
		*claim.Owner.DiscoveryBucket, row.NamespaceUID, mustParseUUID(parentUID), canonical.Hash).
		WithContext(ctx).Consistency(gocql.Quorum).Scan(&hash)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "CLAIM_VIEW_MISSING", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	return claim, "MATCH", nil
}

func (s *scyllaDatastore) checkProductVariantSourceViews(ctx context.Context, row *productVariantSourceRow,
	source *datastore.ProductVariant, parentUID string, retired bool) (string, error) {
	scopes := []datastore.ProductVariantCursorScope{
		{Kind: "metadata"},
		{Kind: "metadata", Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String()},
		{Kind: "parent-name", Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String(), Parent: source.ProductRefName},
	}
	if parentUID != "" {
		scopes = append(scopes, datastore.ProductVariantCursorScope{
			Kind: "product-uid", Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String(), Parent: parentUID,
		})
	}
	if retired {
		scopes = append(scopes, datastore.ProductVariantCursorScope{
			Kind: "pending", Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String(),
		})
	}
	for _, projection := range scopes {
		bucket := variantDiscoveryBucket(projection, row.UID)
		table, column, err := variantDiscoveryLayout(projection)
		if err != nil {
			return "SOURCE_INVALID", nil
		}
		if err := s.mutations.injector.Inject("verify-variant-projection-forward-view", failureBefore); err != nil {
			return "READ_FAILED", err
		}
		var found gocql.UUID
		err = s.session.Session.Query(fmt.Sprintf(`SELECT uid FROM %s
			WHERE %s=? AND creation_timestamp=? AND uid=? AND namespace=?`, table, column),
			bucket, row.CreationTimestamp, row.UID, row.Namespace).WithContext(ctx).Consistency(gocql.Quorum).Scan(&found)
		if injected := s.mutations.injector.Inject("verify-variant-projection-forward-view-result", failureBefore); injected != nil {
			return "READ_FAILED", errors.Join(err, injected)
		}
		if errors.Is(err, gocql.ErrNotFound) {
			if retired {
				continue
			}
			return "VIEW_MISSING", nil
		}
		if err != nil {
			return "READ_FAILED", err
		}
		if retired {
			return "VIEW_UNEXPECTED", nil
		}
		if found != row.UID {
			return "VIEW_MISSING", nil
		}
	}
	if retired {
		return "RETIRED_MATCH", nil
	}
	return "MATCH", nil
}

func (s *scyllaDatastore) repairProductVariantProjectionLive(ctx context.Context, row *productVariantSourceRow,
	source *datastore.ProductVariant, discovery productVariantSourceDiscovery, guard func() error) error {
	var identity translationTargetSourceRecord
	if (row.TranslationRetired != nil && *row.TranslationRetired) || source.Kind != "ProductVariant" || source.APIVersion != "catalog.gitstore.dev/v1beta1" ||
		json.Unmarshal([]byte(row.TranslationSourceIdentity), &identity) != nil ||
		identity.Canceled || identity.Invalidated || identity.WriteToken == "" {
		return datastore.ErrProjectionNotReady
	}
	type proof struct {
		Fence  namespaceCatalogFence
		Name   *productVariantClaimOwner
		SKU    *productVariantClaimOwner
		Domain productVariantParentReadDomain
	}
	read := func(reverse bool) (*proof, error) {
		namespace, err := s.readVariantPageNamespaceUID(ctx, row.Namespace)
		if err != nil {
			return nil, err
		}
		if namespace != row.NamespaceUID.String() {
			return nil, datastore.ErrRepairRequired
		}
		fence, err := s.readNamespaceCatalogFence(ctx, row.NamespaceUID)
		if err != nil {
			return nil, err
		}
		if fence.Pending != 0 {
			return nil, datastore.ErrProjectionNotReady
		}
		claim := func(value string, sku bool) (*productVariantClaimOwner, error) {
			owner, err := s.readProductVariantClaimOwner(ctx, namespace, value, sku)
			if err != nil {
				return nil, err
			}
			if owner.VariantUID != row.UID.String() || !owner.CreationTimestamp.Equal(row.CreationTimestamp) {
				return nil, datastore.ErrRepairRequired
			}
			return owner, nil
		}
		result := &proof{Fence: fence}
		result.Name, err = claim(row.Name, false)
		if err == nil && row.SKU != "" {
			result.SKU, err = claim(row.SKU, true)
		}
		if err == nil && source.RepositoryID != "" {
			result.Domain, err = s.readProductVariantParentReadDomain(ctx, row.Namespace, namespace, source.RepositoryID, reverse)
		}
		return result, err
	}
	before, err := read(false)
	if err != nil {
		return err
	}
	return s.compareProductVariantSourceDiscovery(ctx, row, discovery, "repair-variant-projection-live", func() error {
		after, err := read(true)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(before, after) {
			return datastore.ErrConflict
		}
		return guard()
	})
}
