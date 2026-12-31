// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

type productVariantProjectionChildren struct {
	Parent          productVariantProjectionParent
	HeadDigest      string
	Epoch           uint64
	Phase           datastore.ProductVariantRelationPhase
	Count, Expected int64
	Shard           int
	Cursor, Pending *productVariantProjectionCandidate
}

func productVariantProjectionChildrenPhase(phase datastore.ProductVariantRelationPhase, retired bool, expected int64) bool {
	if retired {
		return phase == datastore.ProductVariantRelationRemoved && expected == 0
	}
	return phase == datastore.ProductVariantRelationStable || phase == datastore.ProductVariantRelationTerminating
}

func validateProductVariantProjectionChildren(observation *productVariantClaimProjectionObservation, keyspace string, shard int) error {
	progress := observation.Children
	if progress.Epoch == 0 || progress.Epoch > math.MaxInt64 ||
		!productVariantProjectionChildrenPhase(progress.Phase, progress.Parent.Retired, progress.Expected) ||
		progress.Count < 0 || progress.Expected < progress.Count || progress.Shard < 0 || progress.Shard > 64 ||
		progress.Shard == 64 && (progress.Pending != nil || progress.Cursor != nil) ||
		observation.Outcome == "CHILDREN_MATCH" && (progress.Shard != 64 || progress.Count != progress.Expected ||
			observation.OwnerDigest != progress.HeadDigest) {
		return datastore.ErrRepairRequired
	}
	parent := *observation
	parent.Work.Family = 11
	parent.Outcome, parent.OwnerDigest, parent.Parent = "PARENT_MATCH", progress.HeadDigest, &progress.Parent
	parent.Children, parent.Attempts, parent.NextAttempt = nil, 0, time.Time{}
	// Parent evidence has the same exact head key but a distinct observation role.
	raw, err := json.Marshal(parent)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantClaimProjectionObservation(string(raw), keyspace, 11, shard); err != nil {
		return err
	}
	scope := productVariantProjectionChildrenScope(observation.Work.Claim, progress.Parent.Source.Namespace)
	for _, candidate := range []*productVariantProjectionCandidate{progress.Cursor, progress.Pending} {
		if candidate == nil {
			continue
		}
		if progress.Shard == 64 || candidate.Namespace != scope.Namespace ||
			candidate.Bucket != variantDiscoveryShardBucket(scope, progress.Shard) {
			return datastore.ErrRepairRequired
		}
		base := observation.Work.productVariantProjectionForwardCheckpoint
		copy := *candidate
		copy.Bucket = ""
		base.Pending = &copy
		raw, err := json.Marshal(base)
		if err != nil {
			return err
		}
		if _, err := decodeProductVariantProjectionForwardCheckpoint(string(raw), keyspace, false); err != nil {
			return err
		}
		if variantDiscoveryBucket(scope, mustParseUUID(candidate.UID)) != candidate.Bucket {
			return datastore.ErrRepairRequired
		}
	}
	return nil
}

func productVariantProjectionChildrenScope(key *productVariantClaimProjectionKey, namespace string) datastore.ProductVariantCursorScope {
	return datastore.ProductVariantCursorScope{
		Kind: "product-uid", Namespace: namespace, NamespaceUID: key.NamespaceUID, Parent: key.ProductUID,
	}
}

func (s *scyllaDatastore) advanceProductVariantProjectionChildren(ctx context.Context, generation *productVariantProjectionControl,
	family int, key productVariantClaimProjectionKey, digest string, progress *productVariantProjectionChildren,
) (*productVariantProjectionChildren, string, error) {
	parent, outcome, err := s.checkProductVariantProjectionHeadParent(ctx, family, key, digest)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if outcome != "PARENT_MATCH" {
		return nil, "CHILDREN_UNVERIFIED", nil
	}
	snapshot, _, err := s.readProductVariantClaimProjectionOwner(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
		errors.Is(err, datastore.ErrProjectionNotReady) {
		return nil, "CHILDREN_UNVERIFIED", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	actual, err := productVariantProjectionOwnerDigest(snapshot)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	head := snapshot.(productVariantProjectionHeadSnapshot).Head
	if actual != digest || !productVariantProjectionChildrenPhase(head.Phase, parent.Retired, head.BlockingCount) {
		return nil, "CHILDREN_UNVERIFIED", nil
	}
	if progress == nil || progress.HeadDigest != digest || progress.Epoch != head.Epoch ||
		progress.Phase != head.Phase || progress.Expected != head.BlockingCount || !reflect.DeepEqual(progress.Parent, *parent) {
		return &productVariantProjectionChildren{
			Parent: *parent, HeadDigest: digest, Epoch: head.Epoch, Phase: head.Phase, Expected: head.BlockingCount,
		}, "COUNTING", nil
	}
	fresh := func() (bool, error) {
		current, outcome, err := s.checkProductVariantProjectionHeadParent(ctx, family, key, digest)
		return outcome == "PARENT_MATCH" && reflect.DeepEqual(current, parent), err
	}
	if progress.Pending != nil {
		candidate := *progress.Pending
		candidate.Bucket = ""
		row, outcome, err := s.checkProductVariantProjectionSource(ctx, generation, candidate)
		if err != nil {
			return progress, "READ_FAILED", err
		}
		if outcome != "MATCH" && outcome != "RETIRED_MATCH" || row.NamespaceUID.String() != key.NamespaceUID {
			return progress, "CHILDREN_UNVERIFIED", nil
		}
		retired := outcome == "RETIRED_MATCH"
		blocking, matches := productVariantProjectionChildBinding(row, parent)
		if !matches {
			return progress, "CHILDREN_UNVERIFIED", nil
		}
		if err := s.mutations.injector.Inject("verify-variant-head-children-source", failureBefore); err != nil {
			return progress, "READ_FAILED", err
		}
		matches, err = fresh()
		if err != nil {
			return progress, "READ_FAILED", err
		}
		if !matches {
			return nil, "CHILDREN_UNVERIFIED", nil
		}
		outcome, err = s.checkProductVariantProjectionSourceCurrent(ctx, row, retired)
		if err != nil {
			return progress, "READ_FAILED", err
		}
		if !retired && outcome != "MATCH" || retired && outcome != "RETIRED_MATCH" {
			return progress, "CHILDREN_UNVERIFIED", nil
		}
		if blocking && !retired {
			if progress.Count == progress.Expected {
				return nil, "CHILDREN_UNVERIFIED", nil
			}
			progress.Count++
		}
		progress.Cursor, progress.Pending = progress.Pending, nil
		return progress, "COUNTING", nil
	}
	scope := productVariantProjectionChildrenScope(&key, parent.Source.Namespace)
	for reads := 0; progress.Shard < 64 && reads < 16; reads++ {
		candidate, err := s.readProductVariantProjectionChildKey(ctx, scope, progress.Shard, progress.Cursor)
		if errors.Is(err, datastore.ErrRepairRequired) {
			return progress, "CHILDREN_UNVERIFIED", nil
		}
		if err != nil {
			return progress, "READ_FAILED", err
		}
		if candidate != nil {
			progress.Pending = candidate
			return progress, "COUNTING", nil
		}
		progress.Shard++
		progress.Cursor = nil
	}
	if progress.Shard < 64 {
		return progress, "COUNTING", nil
	}
	matches, err := fresh()
	if err != nil {
		return progress, "READ_FAILED", err
	}
	if !matches || progress.Count != progress.Expected {
		return nil, "CHILDREN_UNVERIFIED", nil
	}
	return progress, "CHILDREN_MATCH", nil
}

func (s *scyllaDatastore) readProductVariantProjectionChildKey(ctx context.Context, scope datastore.ProductVariantCursorScope,
	shard int, position *productVariantProjectionCandidate,
) (*productVariantProjectionCandidate, error) {
	bucket := variantDiscoveryShardBucket(scope, shard)
	statement := `SELECT namespace,creation_timestamp,uid FROM product_variants_by_product_uid WHERE parent_uid_bucket=?`
	args := []any{bucket}
	if position != nil {
		statement += ` AND (creation_timestamp,uid,namespace) < (?,?,?)`
		args = append(args, position.CreationTimestamp, mustParseUUID(position.UID), position.Namespace)
	}
	statement += ` ORDER BY creation_timestamp DESC,uid DESC,namespace DESC LIMIT 1`
	candidate := &productVariantProjectionCandidate{Bucket: bucket}
	var uid gocql.UUID
	err := s.session.Session.Query(statement, args...).WithContext(ctx).Consistency(gocql.Quorum).
		Scan(&candidate.Namespace, &candidate.CreationTimestamp, &uid)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	candidate.UID = uid.String()
	if candidate.Namespace != scope.Namespace || uid == (gocql.UUID{}) || candidate.CreationTimestamp.IsZero() ||
		variantDiscoveryBucket(scope, uid) != bucket {
		return nil, datastore.ErrRepairRequired
	}
	return candidate, nil
}
