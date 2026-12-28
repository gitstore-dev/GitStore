// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productVariantClaimProjectionScope = "ProductVariantProjectionClaims"

type productVariantClaimProjectionFamily struct {
	table, column, tokens                                     string
	reverse, combination, head, contributor, parent, children bool
	domain                                                    bool
}

func (f productVariantClaimProjectionFamily) uidAuthority() bool {
	return f.table == "product_variants_by_uid" || f.receipt()
}

func (f productVariantClaimProjectionFamily) receipt() bool {
	return f.table == "translation_target_tombstones_by_uid"
}

func (f productVariantClaimProjectionFamily) clock() bool {
	return f.table == translationTargetMutationClockTable
}

var productVariantClaimProjectionFamilies = [...]productVariantClaimProjectionFamily{
	{"product_variant_names_by_key", "name", "namespace,name", false, false, false, false, false, false, false},
	{"product_variant_skus_by_key", "sku", "namespace,sku", false, false, false, false, false, false, false},
	{"product_variant_names_by_bucket", "name", "claim_bucket", true, false, false, false, false, false, false},
	{"product_variant_skus_by_bucket", "sku", "claim_bucket", true, false, false, false, false, false, false},
	{"product_variant_combinations_by_key", "combination_hash", "namespace_uid,product_uid,combination_hash", false, true, false, false, false, false, false},
	{"product_variant_combinations_by_bucket", "combination_hash", "claim_bucket", true, true, false, false, false, false, false},
	{productVariantRelationTable, "", "namespace_uid,product_uid", false, false, true, false, false, false, false},
	{"product_variant_relation_heads_by_pending", "", "pending_bucket", true, false, true, false, false, false, false},
	{"product_variant_names_by_key", "name", "namespace,name", false, false, false, true, false, false, false},
	{"product_variant_skus_by_key", "sku", "namespace,sku", false, false, false, true, false, false, false},
	{"product_variant_combinations_by_key", "combination_hash", "namespace_uid,product_uid,combination_hash", false, true, false, true, false, false, false},
	{productVariantRelationTable, "", "namespace_uid,product_uid", false, false, true, false, true, false, false},
	{productVariantRelationTable, "", "namespace_uid,product_uid", false, false, true, false, false, true, false},
	{"product_variants_by_uid", "", "uid", false, false, false, false, false, false, false},
	{"translation_target_tombstones_by_uid", "", "kind,uid", false, false, false, false, false, false, false},
	{"product_variants_by_uid", "", "uid", false, false, false, false, false, false, true},
	// Reserve the removed retained-source lane index for durable root checkpoints.
	{"", "", "", false, false, false, false, false, false, false},
}

type productVariantClaimProjectionKey struct {
	NamespaceUID, Value, Bucket string
	ProductUID                  string    `json:",omitempty"`
	UID, Kind                   string    `json:",omitempty"`
	Namespace                   string    `json:",omitempty"`
	CreationTimestamp           time.Time `json:",omitzero"`
}

type productVariantClaimProjectionCheckpoint struct {
	productVariantProjectionForwardCheckpoint
	Family int
	Claim  *productVariantClaimProjectionKey
}

func decodeProductVariantClaimProjectionCheckpoint(raw, keyspace string, anchor bool) (*productVariantClaimProjectionCheckpoint, error) {
	work := productVariantClaimProjectionCheckpoint{Family: -1}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 64<<10 || !json.Valid([]byte(raw)) || decoder.Decode(&work) != nil ||
		work.Family < 0 || work.Family >= len(productVariantClaimProjectionFamilies) || work.Pending != nil ||
		anchor && work.Claim != nil {
		return nil, datastore.ErrRepairRequired
	}
	base, err := json.Marshal(work.productVariantProjectionForwardCheckpoint)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantProjectionForwardCheckpoint(string(base), keyspace, anchor); err != nil {
		return nil, err
	}
	if productVariantClaimProjectionFamilies[work.Family].table == "" && (!anchor || work.Claim != nil) {
		return nil, datastore.ErrRepairRequired
	}
	if key := work.Claim; key != nil {
		layout := productVariantClaimProjectionFamilies[work.Family]
		if layout.table == "" {
			return nil, datastore.ErrRepairRequired
		}
		if key.Namespace != "" || !key.CreationTimestamp.IsZero() {
			return nil, datastore.ErrRepairRequired
		}
		if layout.uidAuthority() {
			id, err := uuid.Parse(key.UID)
			if err != nil || id == uuid.Nil || id.String() != key.UID ||
				key.NamespaceUID != "" || key.ProductUID != "" || key.Value != "" || key.Bucket != "" ||
				!layout.receipt() && key.Kind != "" || layout.receipt() && strings.TrimSpace(key.Kind) == "" ||
				len(key.Kind) > 256 || !utf8.ValidString(key.Kind) || strings.ContainsRune(key.Kind, 0) {
				return nil, datastore.ErrRepairRequired
			}
			return &work, nil
		}
		id, err := uuid.Parse(key.NamespaceUID)
		if err != nil || id == uuid.Nil || id.String() != key.NamespaceUID || key.UID != "" || key.Kind != "" ||
			!layout.head && strings.TrimSpace(key.Value) == "" || len(key.Value) > 4096 ||
			!utf8.ValidString(key.Value) || strings.ContainsRune(key.Value, 0) ||
			len(key.Bucket) > 4096 || !utf8.ValidString(key.Bucket) || strings.ContainsRune(key.Bucket, 0) ||
			layout.reverse && key.Bucket == "" {
			return nil, datastore.ErrRepairRequired
		}
		if layout.combination || layout.head {
			product, err := uuid.Parse(key.ProductUID)
			if err != nil || product == uuid.Nil || product.String() != key.ProductUID ||
				layout.combination && !validProductVariantCombinationHash(key.Value) || layout.head && key.Value != "" {
				return nil, datastore.ErrRepairRequired
			}
		} else if key.ProductUID != "" {
			return nil, datastore.ErrRepairRequired
		}
	}
	return &work, nil
}

func (s *scyllaDatastore) saveProductVariantClaimProjectionCheckpoint(ctx context.Context, generation *productVariantProjectionControl,
	scope string, previous *string, next *productVariantClaimProjectionCheckpoint, anchor bool) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantClaimProjectionCheckpoint(string(raw), s.keyspace, anchor); err != nil {
		return err
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return err
	}
	step := "advance-variant-claim-projection-lane"
	if anchor {
		step = "advance-variant-claim-projection-anchor"
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	if err := s.advanceTranslationTargetMaintenanceCursor(ctx, scope, translationTargetMaintenanceRoot, previous, string(raw)); err != nil {
		return err
	}
	return s.mutations.injector.Inject(step, failureAfter)
}

func (s *scyllaDatastore) recoverProductVariantClaimProjectionTurn(ctx context.Context, generation *productVariantProjectionControl) error {
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, productVariantClaimProjectionScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	next := &productVariantClaimProjectionCheckpoint{productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
		Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage,
	}}
	if previous != nil {
		next, err = decodeProductVariantClaimProjectionCheckpoint(*previous, s.keyspace, true)
		if err != nil {
			return err
		}
	}
	if previous == nil || next.Generation != generation.Generation || next.Coverage != generation.Coverage {
		next.Generation, next.Coverage, next.Shard, next.Family = generation.Generation, generation.Coverage, 0, 0
		return s.saveProductVariantClaimProjectionCheckpoint(ctx, generation, productVariantClaimProjectionScope, previous, next, true)
	}
	workErr := s.discoverProductVariantClaimProjectionLane(ctx, generation, next.Family, next.Shard)
	// Scheduling another lane neither consumes this lane's work nor certifies coverage.
	next.Shard = (next.Shard + 1) % 64
	if next.Shard == 0 {
		next.Family = (next.Family + 1) % len(productVariantClaimProjectionFamilies)
	}
	return errors.Join(workErr,
		s.saveProductVariantClaimProjectionCheckpoint(ctx, generation, productVariantClaimProjectionScope, previous, next, true))
}

func (s *scyllaDatastore) discoverProductVariantClaimProjectionLane(ctx context.Context, generation *productVariantProjectionControl, family, shard int) error {
	if productVariantClaimProjectionFamilies[family].table == "" {
		return nil
	}
	scope := fmt.Sprintf("%s/%d/%02d", productVariantClaimProjectionScope, family, shard)
	previous, err := s.readTranslationTargetMaintenanceCursorBound(ctx, scope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	next := &productVariantClaimProjectionCheckpoint{
		productVariantProjectionForwardCheckpoint: productVariantProjectionForwardCheckpoint{
			Version: 1, Keyspace: s.keyspace, Generation: generation.Generation, Coverage: generation.Coverage, Shard: shard,
		}, Family: family,
	}
	if previous != nil {
		stored, err := decodeProductVariantClaimProjectionCheckpoint(*previous, s.keyspace, false)
		if err != nil {
			return err
		}
		if stored.Family != family || stored.Shard != shard {
			return datastore.ErrRepairRequired
		}
		if stored.Generation == generation.Generation && stored.Coverage == generation.Coverage {
			next = stored
		}
	}
	if next.Claim != nil {
		return s.verifyProductVariantClaimProjectionCandidate(ctx, generation, scope, previous, next)
	}
	if next.Exhausted {
		age := time.Since(next.LastScan)
		if age >= 0 && age < time.Minute {
			return nil
		}
		next.Cursor, next.Exhausted, next.LastScan = nil, false, time.Time{}
	}
	key, cursor, err := s.readProductVariantClaimProjectionPage(ctx, family, shard, next.Cursor)
	if err != nil {
		if invalidProductVariantPagingState(err, next.Cursor) {
			next.Cursor = nil
			return errors.Join(datastore.ErrRepairRequired, err,
				s.saveProductVariantClaimProjectionCheckpoint(ctx, generation, scope, previous, next, false))
		}
		return err
	}
	next.Claim, next.Cursor, next.Exhausted = key, cursor, len(cursor) == 0
	if next.Exhausted {
		next.LastScan = time.Now().UTC().Truncate(time.Millisecond)
	}
	return s.saveProductVariantClaimProjectionCheckpoint(ctx, generation, scope, previous, next, false)
}

func invalidProductVariantPagingState(err error, cursor []byte) bool {
	var protocolError interface {
		GetCode() int
		GetMessage() string
	}
	return len(cursor) != 0 && errors.As(err, &protocolError) &&
		(protocolError.GetCode() == gocql.ErrCodeProtocol || protocolError.GetCode() == gocql.ErrCodeInvalid) &&
		strings.Contains(strings.ToLower(protocolError.GetMessage()), "paging state")
}

func (s *scyllaDatastore) readProductVariantClaimProjectionPage(ctx context.Context, family, shard int, cursor []byte) (*productVariantClaimProjectionKey, []byte, error) {
	if family < 0 || family >= len(productVariantClaimProjectionFamilies) {
		return nil, nil, datastore.ErrInvalidArgument
	}
	if productVariantClaimProjectionFamilies[family].table == "" {
		return nil, nil, datastore.ErrRepairRequired
	}
	return s.readProductVariantClaimProjectionPhysicalPage(ctx, productVariantClaimProjectionFamilies[family], shard, cursor)
}

func (s *scyllaDatastore) readProductVariantClaimProjectionPhysicalPage(ctx context.Context, layout productVariantClaimProjectionFamily,
	shard int, cursor []byte) (*productVariantClaimProjectionKey, []byte, error) {
	if shard < 0 || shard >= 64 || len(cursor) > 16384 {
		return nil, nil, datastore.ErrInvalidArgument
	}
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
	columns := "namespace," + layout.column + ",claim_bucket"
	if layout.combination {
		columns = "namespace_uid,product_uid,combination_hash,claim_bucket"
	} else if layout.head {
		columns = "namespace_uid,product_uid,pending_bucket"
	} else if layout.uidAuthority() {
		columns = "uid"
		if layout.receipt() {
			columns = "kind,uid"
		}
	} else if layout.clock() {
		columns = "namespace"
	}
	iter := s.session.Session.Query(fmt.Sprintf(`SELECT %s FROM %s
		WHERE token(%s)>=? AND token(%s)<=?`, columns, layout.table, layout.tokens, layout.tokens), lower, upper).
		WithContext(ctx).Consistency(gocql.Quorum).PageSize(1).PageState(cursor).Iter()
	var key *productVariantClaimProjectionKey
	var current productVariantClaimProjectionKey
	destinations := []any{&current.NamespaceUID, &current.Value, &current.Bucket}
	if layout.combination {
		destinations = []any{&current.NamespaceUID, &current.ProductUID, &current.Value, &current.Bucket}
	} else if layout.head {
		destinations = []any{&current.NamespaceUID, &current.ProductUID, &current.Bucket}
	} else if layout.uidAuthority() {
		destinations = []any{&current.UID}
		if layout.receipt() {
			destinations = []any{&current.Kind, &current.UID}
		}
	} else if layout.clock() {
		destinations = []any{&current.Namespace}
	}
	for iter.Scan(destinations...) {
		if key != nil {
			_ = iter.Close()
			return nil, nil, datastore.ErrRepairRequired
		}
		copy := current
		key = &copy
	}
	next := append([]byte(nil), iter.PageState()...)
	if err := iter.Close(); err != nil {
		return nil, nil, err
	}
	if layout.clock() && key != nil && (key.Namespace == "" || len(key.Namespace) > 253 ||
		!utf8.ValidString(key.Namespace) || strings.ContainsRune(key.Namespace, 0)) {
		return nil, nil, datastore.ErrRepairRequired
	}
	if len(next) > 16384 {
		return nil, nil, datastore.ErrRepairRequired
	}
	return key, next, nil
}

type productVariantClaimProjectionObservation struct {
	Work                   productVariantClaimProjectionCheckpoint
	Outcome, OwnerDigest   string
	Attempts               int
	CheckedAt, NextAttempt time.Time
	Contributor            *productVariantProjectionContributor
	Parent                 *productVariantProjectionParent
	Children               *productVariantProjectionChildren
	UID                    *productVariantProjectionUID              `json:",omitempty"`
	Domain                 *productVariantProjectionDomain           `json:",omitempty"`
	ClosedPermission       *productVariantProjectionClosedPermission `json:",omitempty"`
}

type productVariantProjectionClosedPermission struct {
	UID, OperationID, WriteFenceDigest string
	CreationTimestamp                  time.Time
}

type productVariantProjectionContributor struct {
	Source                      productVariantProjectionCandidate
	ResourceVersion, WriteFence string
	Retired                     bool
	Bound                       bool
	Child                       *productVariantProjectionChild
}

type productVariantProjectionChild struct {
	Key           datastore.ProductVariantRelationKey
	Epoch         uint64
	Phase         datastore.ProductVariantRelationPhase
	Blocking      bool
	BlockingCount int64
	HeadDigest    string
	Parent        productVariantProjectionParent
}

type productVariantProjectionParent struct {
	Source                                productVariantProjectionCandidate
	Name, ResourceVersion, MetadataDigest string
	Retired                               bool
	SourceAbsent                          bool
}

func (o *productVariantClaimProjectionObservation) finished() bool {
	return o.Outcome == "ENTRY_MATCH" || o.Outcome == "ENTRY_GONE" ||
		o.Outcome == "CONTRIBUTOR_MATCH" || o.Outcome == "PARENT_MATCH" || o.Outcome == "CHILDREN_MATCH" ||
		o.Outcome == "UID_MATCH" || o.Outcome == "ENTRY_OUT_OF_SCOPE" ||
		o.Outcome == "DOMAIN_MATCH" || o.Outcome == "DOMAIN_NOT_LIVE" || o.Outcome == "CLOSED_PERMISSION"
}

func decodeProductVariantClaimProjectionObservation(raw, keyspace string, family, shard int) (*productVariantClaimProjectionObservation, error) {
	observation := productVariantClaimProjectionObservation{Work: productVariantClaimProjectionCheckpoint{Family: -1}}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) > 64<<10 || !json.Valid([]byte(raw)) || decoder.Decode(&observation) != nil ||
		observation.Work.Family != family || observation.Work.Shard != shard || observation.Work.Claim == nil ||
		len(observation.Work.Cursor) != 0 || observation.Work.Exhausted || !observation.Work.LastScan.IsZero() ||
		observation.CheckedAt.IsZero() || !observation.CheckedAt.Equal(observation.CheckedAt.UTC().Truncate(time.Millisecond)) {
		return nil, datastore.ErrRepairRequired
	}
	work, err := json.Marshal(observation.Work)
	if err != nil {
		return nil, err
	}
	if _, err := decodeProductVariantClaimProjectionCheckpoint(string(work), keyspace, false); err != nil {
		return nil, err
	}
	layout := productVariantClaimProjectionFamilies[family]
	if observation.Outcome == "ENTRY_MATCH" && (layout.contributor || layout.parent || layout.children || layout.uidAuthority()) ||
		observation.Outcome == "CONTRIBUTOR_MATCH" && !layout.contributor ||
		observation.Outcome == "CLOSED_PERMISSION" && !layout.contributor ||
		(observation.ClosedPermission != nil) != (observation.Outcome == "CLOSED_PERMISSION") ||
		observation.Outcome == "PARENT_MATCH" && !layout.parent ||
		(observation.Outcome == "CHILDREN_MATCH" || observation.Outcome == "COUNTING") && (!layout.children || observation.Children == nil) ||
		observation.Children != nil && (!layout.children ||
			observation.Outcome != "COUNTING" && observation.Outcome != "CHILDREN_MATCH" &&
				observation.Outcome != "CHILDREN_UNVERIFIED" && observation.Outcome != "READ_FAILED") ||
		(observation.Contributor != nil) != (observation.Outcome == "CONTRIBUTOR_MATCH") ||
		(observation.Parent != nil) != (observation.Outcome == "PARENT_MATCH") ||
		(observation.UID != nil) != (observation.Outcome == "UID_MATCH" || observation.Outcome == "DOMAIN_MATCH" || observation.Outcome == "DOMAIN_NOT_LIVE") ||
		observation.UID != nil && !layout.uidAuthority() ||
		observation.Outcome == "UID_MATCH" && layout.domain ||
		(observation.Outcome == "DOMAIN_MATCH" || observation.Outcome == "DOMAIN_NOT_LIVE") && !layout.domain ||
		(observation.Domain != nil) != (observation.Outcome == "DOMAIN_MATCH") ||
		observation.Outcome == "ENTRY_OUT_OF_SCOPE" && (!layout.receipt() || observation.Work.Claim.Kind == "ProductVariant") {
		return nil, datastore.ErrRepairRequired
	}
	if proof := observation.ClosedPermission; proof != nil {
		for _, raw := range []string{proof.UID, proof.OperationID} {
			id, err := uuid.Parse(raw)
			if err != nil || id == uuid.Nil || id.String() != raw {
				return nil, datastore.ErrRepairRequired
			}
		}
		if proof.CreationTimestamp.IsZero() ||
			!proof.CreationTimestamp.Equal(proof.CreationTimestamp.UTC().Truncate(time.Millisecond)) ||
			!validProductVariantProjectionDigest(proof.WriteFenceDigest) {
			return nil, datastore.ErrRepairRequired
		}
	}
	if proof := observation.UID; proof != nil {
		if proof.Source.UID != observation.Work.Claim.UID ||
			proof.State != "MATCH" && proof.State != "RETIRED_MATCH" && proof.State != "CANCELED_MATCH" ||
			observation.Outcome == "DOMAIN_MATCH" && proof.State != "MATCH" ||
			observation.Outcome == "DOMAIN_NOT_LIVE" && proof.State == "MATCH" ||
			layout.receipt() && (observation.Work.Claim.Kind != "ProductVariant" || proof.State == "CANCELED_MATCH") {
			return nil, datastore.ErrRepairRequired
		}
		verification := productVariantProjectionVerification{
			Version: observation.Work.Version, Keyspace: observation.Work.Keyspace,
			Generation: observation.Work.Generation, Coverage: observation.Work.Coverage, Shard: shard,
			Pending: proof.Source, Outcome: proof.State, CheckedAt: observation.CheckedAt,
			ResourceVersion: proof.ResourceVersion, WriteFence: proof.WriteFence,
		}
		raw, err := json.Marshal(verification)
		if err != nil {
			return nil, err
		}
		if _, err := decodeProductVariantProjectionVerification(string(raw), keyspace, shard); err != nil {
			return nil, err
		}
	}
	if proof := observation.Domain; proof != nil {
		id, err := uuid.Parse(proof.NamespaceUID)
		if err != nil || id == uuid.Nil || id.String() != proof.NamespaceUID || proof.NamespaceEpoch < 0 ||
			proof.RepositoryEpoch < 0 || proof.RepositoryEpoch > proof.NamespaceEpoch {
			return nil, datastore.ErrRepairRequired
		}
		if proof.RepositoryUID == "" {
			if proof.RepositoryEpoch != 0 {
				return nil, datastore.ErrRepairRequired
			}
		} else {
			id, err := uuid.Parse(proof.RepositoryUID)
			if err != nil || id == uuid.Nil || id.String() != proof.RepositoryUID || proof.RepositoryEpoch == 0 {
				return nil, datastore.ErrRepairRequired
			}
		}
	}
	if proof := observation.Contributor; proof != nil {
		if proof.Retired && !layout.combination || proof.Bound != (proof.Child != nil) ||
			proof.Bound && (layout.column != "name" || proof.Retired) {
			return nil, datastore.ErrRepairRequired
		}
		verification := productVariantProjectionVerification{
			Version: observation.Work.Version, Keyspace: observation.Work.Keyspace,
			Generation: observation.Work.Generation, Coverage: observation.Work.Coverage, Shard: shard,
			Pending: proof.Source, Outcome: "MATCH", CheckedAt: observation.CheckedAt,
			ResourceVersion: proof.ResourceVersion, WriteFence: proof.WriteFence,
		}
		raw, err := json.Marshal(verification)
		if err != nil {
			return nil, err
		}
		if _, err := decodeProductVariantProjectionVerification(string(raw), keyspace, shard); err != nil {
			return nil, err
		}
		if child := proof.Child; child != nil {
			if validateProductVariantRelationKey(child.Key) != nil ||
				child.Key.NamespaceUID != observation.Work.Claim.NamespaceUID ||
				child.Epoch == 0 || child.Epoch > math.MaxInt64 || child.BlockingCount < 0 ||
				child.Blocking && child.BlockingCount == 0 ||
				child.Phase != datastore.ProductVariantRelationStable && child.Phase != datastore.ProductVariantRelationTerminating ||
				child.Parent.Retired ||
				child.Parent.Source.Namespace != proof.Source.Namespace {
				return nil, datastore.ErrRepairRequired
			}
			parent := productVariantClaimProjectionObservation{
				Work: productVariantClaimProjectionCheckpoint{
					productVariantProjectionForwardCheckpoint: observation.Work.productVariantProjectionForwardCheckpoint,
					Family: 11, Claim: &productVariantClaimProjectionKey{
						NamespaceUID: child.Key.NamespaceUID, ProductUID: child.Key.ProductUID,
					},
				},
				Outcome: "PARENT_MATCH", OwnerDigest: child.HeadDigest, Parent: &child.Parent, CheckedAt: observation.CheckedAt,
			}
			raw, err := json.Marshal(parent)
			if err != nil {
				return nil, err
			}
			if _, err := decodeProductVariantClaimProjectionObservation(string(raw), keyspace, 11, shard); err != nil {
				return nil, err
			}
		}
	}
	if proof := observation.Parent; proof != nil {
		if proof.SourceAbsent && !proof.Retired || proof.Source.UID != observation.Work.Claim.ProductUID ||
			proof.Name == "" && !proof.SourceAbsent || len(proof.Name) > 253 || !utf8.ValidString(proof.Name) || strings.ContainsRune(proof.Name, 0) ||
			proof.ResourceVersion == "" || len(proof.ResourceVersion) > 256 || !validProductVariantProjectionDigest(proof.MetadataDigest) {
			return nil, datastore.ErrRepairRequired
		}
		source := observation.Work.productVariantProjectionForwardCheckpoint
		source.Pending = &proof.Source
		raw, err := json.Marshal(source)
		if err != nil {
			return nil, err
		}
		if _, err := decodeProductVariantProjectionForwardCheckpoint(string(raw), keyspace, false); err != nil {
			return nil, err
		}
	}
	if observation.Children != nil {
		if err := validateProductVariantProjectionChildren(&observation, keyspace, shard); err != nil {
			return nil, err
		}
	}
	if observation.finished() {
		if observation.Attempts != 0 || !observation.NextAttempt.IsZero() ||
			(observation.Outcome == "ENTRY_GONE" || observation.Outcome == "ENTRY_OUT_OF_SCOPE") && observation.OwnerDigest != "" ||
			observation.Outcome != "ENTRY_GONE" && observation.Outcome != "ENTRY_OUT_OF_SCOPE" && !validProductVariantProjectionDigest(observation.OwnerDigest) {
			return nil, datastore.ErrRepairRequired
		}
	} else if observation.Outcome == "COUNTING" {
		if observation.Attempts != 0 || !observation.NextAttempt.IsZero() || observation.OwnerDigest != "" {
			return nil, datastore.ErrRepairRequired
		}
	} else {
		switch observation.Outcome {
		case "OWNER_MISSING", "OWNER_INVALID", "OWNER_CHANGED", "BUCKET_MISMATCH", "VIEW_MISSING", "VIEW_UNEXPECTED", "READ_FAILED":
		case "SOURCE_MISSING", "SOURCE_MISMATCH", "SOURCE_UNVERIFIED":
			if !layout.contributor && !layout.uidAuthority() {
				return nil, datastore.ErrRepairRequired
			}
		case "DOMAIN_UNVERIFIED", "DOMAIN_CHANGED":
			if !layout.domain {
				return nil, datastore.ErrRepairRequired
			}
		case "PARENT_MISSING", "PARENT_UNVERIFIED":
			if !layout.parent {
				return nil, datastore.ErrRepairRequired
			}
		case "CHILD_UNVERIFIED":
			if !layout.contributor || layout.column != "name" {
				return nil, datastore.ErrRepairRequired
			}
		case "CHILDREN_UNVERIFIED":
			if !layout.children {
				return nil, datastore.ErrRepairRequired
			}
		default:
			return nil, datastore.ErrRepairRequired
		}
		if observation.OwnerDigest != "" || observation.Attempts < 1 || observation.Attempts > 7 ||
			!observation.NextAttempt.Equal(observation.CheckedAt.Add(productVariantProjectionRetryDelay(observation.Attempts))) {
			return nil, datastore.ErrRepairRequired
		}
	}
	return &observation, nil
}

func (s *scyllaDatastore) verifyProductVariantClaimProjectionCandidate(ctx context.Context, generation *productVariantProjectionControl,
	scope string, previous *string, lane *productVariantClaimProjectionCheckpoint) (resultErr error) {
	verificationScope := scope + "/verification"
	prior, err := s.readTranslationTargetMaintenanceCursorBound(ctx, verificationScope, translationTargetMaintenanceRoot, 64<<10)
	if err != nil {
		return err
	}
	result := &productVariantClaimProjectionObservation{Work: *lane}
	result.Work.Cursor, result.Work.Exhausted, result.Work.LastScan = nil, false, time.Time{}
	var children *productVariantProjectionChildren
	if prior != nil {
		stored, err := decodeProductVariantClaimProjectionObservation(*prior, s.keyspace, lane.Family, lane.Shard)
		if err != nil {
			return err
		}
		if stored.Work.Generation == generation.Generation && stored.Work.Coverage == generation.Coverage && *stored.Work.Claim == *lane.Claim {
			result.Attempts = stored.Attempts
			if !stored.finished() {
				children = stored.Children
			}
			delay := time.Until(stored.NextAttempt)
			if time.Since(stored.CheckedAt) >= 0 && delay > 0 && delay <= time.Minute {
				return nil
			}
		}
	}
	var digest, outcome string
	var workErr error
	if productVariantClaimProjectionFamilies[lane.Family].domain {
		result.UID, result.Domain, digest, outcome, workErr = s.checkProductVariantProjectionDomain(ctx, generation, lane.Family, *lane.Claim)
	} else if productVariantClaimProjectionFamilies[lane.Family].uidAuthority() {
		result.UID, digest, outcome, workErr = s.checkProductVariantProjectionUIDAuthority(ctx, generation, lane.Family, *lane.Claim)
	} else {
		var attempted bool
		if lane.Family == 0 || lane.Family == 1 || lane.Family == 4 {
			attempted, workErr = s.refreshProductVariantLegacyClaimBucket(ctx, generation, lane.Family, *lane.Claim)
		} else if lane.Family == 6 {
			attempted, workErr = s.refreshProductVariantHeadDiscovery(ctx, generation, *lane.Claim)
		}
		if workErr != nil {
			outcome = "READ_FAILED"
		} else if attempted {
			outcome = "OWNER_CHANGED"
		} else {
			digest, outcome, workErr = s.checkProductVariantClaimProjectionEntry(ctx, lane.Family, *lane.Claim)
		}
	}
	if outcome == "ENTRY_MATCH" && productVariantClaimProjectionFamilies[lane.Family].contributor {
		result.Contributor, outcome, workErr = s.checkProductVariantProjectionContributor(ctx, generation, lane.Family, *lane.Claim, digest)
		if workErr == nil && (outcome == "SOURCE_MISSING" || outcome == "SOURCE_MISMATCH" ||
			outcome == "SOURCE_UNVERIFIED" || outcome == "CHILD_UNVERIFIED") {
			result.ClosedPermission, outcome, workErr = s.checkProductVariantProjectionClosedPermission(ctx, lane.Family, *lane.Claim, digest, outcome)
		}
		if outcome != "CONTRIBUTOR_MATCH" && outcome != "CLOSED_PERMISSION" {
			digest = ""
		}
	}
	if outcome == "ENTRY_MATCH" && productVariantClaimProjectionFamilies[lane.Family].parent {
		result.Parent, outcome, workErr = s.checkProductVariantProjectionHeadParent(ctx, lane.Family, *lane.Claim, digest)
		if outcome != "PARENT_MATCH" {
			digest = ""
		}
	}
	if outcome == "ENTRY_MATCH" && productVariantClaimProjectionFamilies[lane.Family].children {
		result.Children, outcome, workErr = s.advanceProductVariantProjectionChildren(ctx, generation, lane.Family, *lane.Claim, digest, children)
		if outcome != "CHILDREN_MATCH" {
			digest = ""
		}
	}
	defer func() { resultErr = errors.Join(workErr, resultErr) }()
	result.OwnerDigest, result.Outcome, result.CheckedAt = digest, outcome, time.Now().UTC().Truncate(time.Millisecond)
	if result.finished() || outcome == "COUNTING" {
		result.Attempts = 0
	} else {
		result.Attempts = min(result.Attempts+1, 7)
		result.NextAttempt = result.CheckedAt.Add(productVariantProjectionRetryDelay(result.Attempts))
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	if _, err := decodeProductVariantClaimProjectionObservation(string(raw), s.keyspace, lane.Family, lane.Shard); err != nil {
		return err
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return err
	}
	const step = "advance-variant-claim-projection-verification"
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
	// Consuming an independently scoped observation does not certify serving coverage.
	lane.Claim = nil
	if lane.Exhausted {
		lane.LastScan = result.CheckedAt
	}
	return s.saveProductVariantClaimProjectionCheckpoint(ctx, generation, scope, previous, lane, false)
}

type productVariantProjectionHeadSnapshot struct {
	// Fingerprint nullable stored fields, not normalized RawMessage values.
	Head   *datastore.ProductVariantRelationHead `json:"-"`
	Record productVariantRelationRecord
}

func (s *scyllaDatastore) refreshProductVariantLegacyClaimBucket(ctx context.Context,
	generation *productVariantProjectionControl, family int, key productVariantClaimProjectionKey) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if family != 0 && family != 1 && family != 4 {
		return false, datastore.ErrInvalidArgument
	}
	var claim *productVariantCombinationClaim
	var owner *productVariantClaimOwner
	if family == 4 {
		claim, err = s.readProductVariantCombinationRecord(ctx, key.NamespaceUID, key.ProductUID, key.Value)
		if err == nil {
			owner = &claim.Owner
		}
	} else {
		owner, err = s.readProductVariantClaimOwner(ctx, key.NamespaceUID, key.Value, family == 1)
	}
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	bucket := productVariantClaimBucket(uuid.MustParse(owner.VariantUID))
	if owner.Owned || owner.Closed || owner.DiscoveryBucket != nil && *owner.DiscoveryBucket == bucket {
		return false, nil
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return false, err
	}
	step := "refresh-variant-claim-bucket"
	if family == 4 {
		step = "refresh-variant-combination-bucket"
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return false, err
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return false, err
	}
	// The bucket is derived; compare every grant cell without upgrading its owner format.
	layout := productVariantClaimProjectionFamilies[family]
	statement := fmt.Sprintf(`UPDATE %s SET claim_bucket=? WHERE namespace=? AND %s=?
		IF uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND claim_bucket=?`, layout.table, layout.column)
	values := []any{bucket, key.NamespaceUID, key.Value, mustParseUUID(owner.VariantUID),
		owner.CreationTimestamp, owner.OperationID, owner.WriteFence, owner.DiscoveryBucket}
	if family == 4 {
		statement = `UPDATE product_variant_combinations_by_key SET claim_bucket=?
			WHERE namespace_uid=? AND product_uid=? AND combination_hash=?
			IF canonical_bytes=? AND variant_uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND claim_bucket=?`
		values = []any{bucket, mustParseUUID(key.NamespaceUID), mustParseUUID(key.ProductUID), key.Value,
			claim.CanonicalBytes, mustParseUUID(owner.VariantUID), owner.CreationTimestamp,
			owner.OperationID, owner.WriteFence, owner.DiscoveryBucket}
	}
	_, err = s.session.Session.Query(statement, values...).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return true, err
	}
	return true, s.mutations.injector.Inject(step, failureAfter)
}

func (s *scyllaDatastore) refreshProductVariantHeadDiscovery(ctx context.Context,
	generation *productVariantProjectionControl, key productVariantClaimProjectionKey) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	head, row, err := s.readProductVariantRelationHeadRecord(ctx, datastore.ProductVariantRelationKey{
		NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID,
	})
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	bucket := optionalRelationText(pendingProductVariantRelationBucket(head))
	if reflect.DeepEqual(bucket, row.PendingBucket) {
		return false, nil
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return false, err
	}
	const step = "refresh-variant-head-discovery"
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return false, err
	}
	if err := s.checkProductVariantProjectionGeneration(ctx, generation); err != nil {
		return false, err
	}
	_, err = s.session.Session.Query(`UPDATE product_variant_relation_heads_by_product SET pending_bucket=?
		WHERE namespace_uid=? AND product_uid=?
		IF epoch=? AND phase=? AND blocking_count=? AND operation_id=? AND intent=? AND resource_version=?
		AND coverage_epoch=? AND coverage_phase=? AND pending_bucket=?`,
		bucket, mustParseUUID(key.NamespaceUID), mustParseUUID(key.ProductUID), row.Epoch, row.Phase,
		row.BlockingCount, row.OperationID, row.Intent, row.ResourceVersion,
		row.CoverageEpoch, row.CoveragePhase, row.PendingBucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return true, err
	}
	return true, s.mutations.injector.Inject(step, failureAfter)
}

func (s *scyllaDatastore) checkProductVariantClaimProjectionEntry(ctx context.Context, family int, key productVariantClaimProjectionKey) (string, string, error) {
	layout := productVariantClaimProjectionFamilies[family]
	view := productVariantClaimProjectionFamilies[2+family%2].table
	if layout.combination {
		view = "product_variant_combinations_by_bucket"
	} else if layout.head {
		view = "product_variant_relation_heads_by_pending"
	}
	var projectedEpoch int64
	var projectedOperation *string
	present := func(bucket string) (bool, error) {
		if err := s.mutations.injector.Inject("verify-variant-claim-projection-view", failureBefore); err != nil {
			return false, err
		}
		var found string
		destinations := []any{&found}
		statement := fmt.Sprintf(`SELECT namespace FROM %s WHERE claim_bucket=? AND namespace=? AND %s=?`, view, layout.column)
		values := []any{bucket, key.NamespaceUID, key.Value}
		if layout.combination {
			statement = `SELECT namespace_uid FROM product_variant_combinations_by_bucket
				WHERE claim_bucket=? AND namespace_uid=? AND product_uid=? AND combination_hash=?`
			values = []any{bucket, mustParseUUID(key.NamespaceUID), mustParseUUID(key.ProductUID), key.Value}
		} else if layout.head {
			statement = `SELECT namespace_uid,epoch,operation_id FROM product_variant_relation_heads_by_pending
				WHERE pending_bucket=? AND namespace_uid=? AND product_uid=?`
			values = []any{bucket, mustParseUUID(key.NamespaceUID), mustParseUUID(key.ProductUID)}
			destinations = []any{&found, &projectedEpoch, &projectedOperation}
		}
		err := s.session.Session.Query(statement, values...).
			WithContext(ctx).Consistency(gocql.Quorum).Scan(destinations...)
		if errors.Is(err, gocql.ErrNotFound) {
			return false, nil
		}
		return err == nil, err
	}
	if layout.reverse {
		exists, err := present(key.Bucket)
		if err != nil {
			return "", "READ_FAILED", err
		}
		if !exists {
			return "", "ENTRY_GONE", nil
		}
	}
	snapshot, owner, err := s.readProductVariantClaimProjectionOwner(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) {
		if layout.reverse {
			return "", "OWNER_MISSING", nil
		}
		return "", "ENTRY_GONE", nil
	}
	if errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrProjectionNotReady) {
		return "", "OWNER_INVALID", nil
	}
	if err != nil {
		return "", "READ_FAILED", err
	}
	var bucket string
	if layout.head {
		bucket = pendingProductVariantRelationBucket(snapshot.(productVariantProjectionHeadSnapshot).Head)
	} else {
		if owner.DiscoveryBucket == nil || *owner.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(owner.VariantUID)) {
			return "", "BUCKET_MISMATCH", nil
		}
		bucket = *owner.DiscoveryBucket
	}
	if layout.reverse && key.Bucket != bucket {
		return "", "VIEW_UNEXPECTED", nil
	}
	if bucket != "" {
		if layout.head {
			if err := s.mutations.injector.Inject("verify-variant-head-projection-view", failureBefore); err != nil {
				return "", "READ_FAILED", err
			}
		}
		exists, err := present(bucket)
		if err != nil {
			return "", "READ_FAILED", err
		}
		if !exists {
			return "", "VIEW_MISSING", nil
		}
		if layout.head {
			head := snapshot.(productVariantProjectionHeadSnapshot).Head
			if projectedEpoch != int64(head.Epoch) || projectedOperation == nil || *projectedOperation != head.OperationID {
				return "", "VIEW_UNEXPECTED", nil
			}
		}
	}
	if err := s.mutations.injector.Inject("verify-variant-claim-projection-owner", failureBefore); err != nil {
		return "", "READ_FAILED", err
	}
	current, _, err := s.readProductVariantClaimProjectionOwner(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
		errors.Is(err, datastore.ErrProjectionNotReady) || err == nil && !reflect.DeepEqual(snapshot, current) {
		return "", "OWNER_CHANGED", nil
	}
	if err != nil {
		return "", "READ_FAILED", err
	}
	digest, err := productVariantProjectionOwnerDigest(snapshot)
	if err != nil {
		return "", "READ_FAILED", err
	}
	return digest, "ENTRY_MATCH", nil
}

func productVariantProjectionOwnerDigest(snapshot any) (string, error) {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func validProductVariantProjectionDigest(value string) bool {
	digest, err := hex.DecodeString(value)
	return err == nil && len(digest) == sha256.Size && hex.EncodeToString(digest) == value
}

func (s *scyllaDatastore) readProductVariantClaimProjectionOwner(ctx context.Context, family int, key productVariantClaimProjectionKey) (any, *productVariantClaimOwner, error) {
	layout := productVariantClaimProjectionFamilies[family]
	if layout.head {
		head, row, err := s.readProductVariantRelationHead(ctx, datastore.ProductVariantRelationKey{
			NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID,
		})
		if err != nil {
			return nil, nil, err
		}
		return productVariantProjectionHeadSnapshot{Head: head, Record: row}, nil, nil
	}
	if layout.combination {
		claim, err := s.readProductVariantCombinationSlot(ctx, key.NamespaceUID, key.ProductUID, key.Value)
		if err != nil {
			return nil, nil, err
		}
		return claim, &claim.Owner, nil
	}
	owner, err := s.readProductVariantClaimOwner(ctx, key.NamespaceUID, key.Value, family%2 == 1)
	return owner, owner, err
}

func (s *scyllaDatastore) readProductVariantClaimProjectionOwnerUnchanged(ctx context.Context, family int,
	key productVariantClaimProjectionKey, digest string) (*productVariantClaimOwner, string, error) {
	snapshot, owner, err := s.readProductVariantClaimProjectionOwner(ctx, family, key)
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
		errors.Is(err, datastore.ErrProjectionNotReady) {
		return nil, "OWNER_CHANGED", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	currentDigest, err := productVariantProjectionOwnerDigest(snapshot)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if currentDigest != digest {
		return nil, "OWNER_CHANGED", nil
	}
	return owner, "MATCH", nil
}

func (s *scyllaDatastore) checkProductVariantProjectionContributor(ctx context.Context, generation *productVariantProjectionControl,
	family int, key productVariantClaimProjectionKey, digest string) (*productVariantProjectionContributor, string, error) {
	readOwner := func() (*productVariantClaimOwner, string, error) {
		return s.readProductVariantClaimProjectionOwnerUnchanged(ctx, family, key, digest)
	}
	owner, outcome, err := readOwner()
	if err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	var namespace string
	var created time.Time
	err = s.session.Session.Query(`SELECT namespace,creation_timestamp FROM product_variants_by_uid WHERE uid=?`,
		mustParseUUID(owner.VariantUID)).WithContext(ctx).Consistency(gocql.Serial).Scan(&namespace, &created)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "SOURCE_MISSING", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if namespace == "" || len(namespace) > 253 || !utf8.ValidString(namespace) || strings.ContainsRune(namespace, 0) ||
		!scyllaTimestampEqual(created, owner.CreationTimestamp) {
		return nil, "SOURCE_MISMATCH", nil
	}
	candidate := productVariantProjectionCandidate{Namespace: namespace, CreationTimestamp: created, UID: owner.VariantUID}
	row, outcome, err := s.checkProductVariantProjectionSource(ctx, generation, candidate)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if outcome == "SOURCE_MISSING" {
		return nil, outcome, nil
	}
	if outcome != "MATCH" && outcome != "RETIRED_MATCH" {
		return nil, "SOURCE_UNVERIFIED", nil
	}
	retired := outcome == "RETIRED_MATCH"
	layout := productVariantClaimProjectionFamilies[family]
	if row.NamespaceUID.String() != key.NamespaceUID ||
		!layout.combination && (retired || layout.column == "name" && row.Name != key.Value ||
			layout.column == "sku" && row.SKU != key.Value) {
		return nil, "SOURCE_MISMATCH", nil
	}
	if layout.combination {
		parentUID, err := datastore.ProductVariantBoundProductUID(json.RawMessage(row.OwnerReferences))
		if err != nil || parentUID != key.ProductUID || row.CombinationHash == nil || *row.CombinationHash != key.Value ||
			retired != owner.Closed {
			return nil, "SOURCE_MISMATCH", nil
		}
	}
	var child *productVariantProjectionChild
	if layout.column == "name" {
		child, outcome, err = s.checkProductVariantProjectionChild(ctx, row)
		if err != nil || outcome != "MATCH" {
			return nil, outcome, err
		}
	}
	if err := s.mutations.injector.Inject("verify-variant-contributor-owner", failureBefore); err != nil {
		return nil, "READ_FAILED", err
	}
	if _, outcome, err := readOwner(); err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	if child != nil {
		current, outcome, err := s.checkProductVariantProjectionChild(ctx, row)
		if err != nil || outcome != "MATCH" {
			return nil, outcome, err
		}
		if !reflect.DeepEqual(child, current) {
			return nil, "CHILD_UNVERIFIED", nil
		}
	}
	outcome, err = s.checkProductVariantProjectionSourceCurrent(ctx, row, retired)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if outcome != "MATCH" && outcome != "RETIRED_MATCH" {
		return nil, "SOURCE_UNVERIFIED", nil
	}
	return &productVariantProjectionContributor{
		Source: candidate, ResourceVersion: row.ResourceVersion, WriteFence: productVariantProjectionFence(row.WriteFence), Retired: retired,
		Bound: child != nil, Child: child,
	}, "CONTRIBUTOR_MATCH", nil
}

func (s *scyllaDatastore) checkProductVariantProjectionClosedPermission(ctx context.Context, family int,
	key productVariantClaimProjectionKey, digest, unverified string) (*productVariantProjectionClosedPermission, string, error) {
	owner, outcome, err := s.readProductVariantClaimProjectionOwnerUnchanged(ctx, family, key, digest)
	if err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	if !owner.Closed || !owner.Owned {
		return nil, unverified, nil
	}
	if err := s.mutations.injector.Inject("verify-variant-closed-permission-owner", failureBefore); err != nil {
		return nil, "READ_FAILED", err
	}
	if _, outcome, err := s.readProductVariantClaimProjectionOwnerUnchanged(ctx, family, key, digest); err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	fence := sha256.Sum256([]byte(owner.WriteFence))
	return &productVariantProjectionClosedPermission{
		UID: owner.VariantUID, CreationTimestamp: owner.CreationTimestamp,
		OperationID: owner.OperationID, WriteFenceDigest: hex.EncodeToString(fence[:]),
	}, "CLOSED_PERMISSION", nil
}

func (s *scyllaDatastore) checkProductVariantProjectionChild(ctx context.Context,
	row *productVariantSourceRow) (*productVariantProjectionChild, string, error) {
	productUID, err := datastore.ProductVariantBoundProductUID(json.RawMessage(row.OwnerReferences))
	if err != nil {
		return nil, "CHILD_UNVERIFIED", nil
	}
	if productUID == "" {
		return nil, "MATCH", nil
	}
	key := productVariantClaimProjectionKey{NamespaceUID: row.NamespaceUID.String(), ProductUID: productUID}
	digest, outcome, err := s.checkProductVariantClaimProjectionEntry(ctx, 11, key)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if outcome != "ENTRY_MATCH" {
		return nil, "CHILD_UNVERIFIED", nil
	}
	snapshot, _, err := s.readProductVariantClaimProjectionOwner(ctx, 11, key)
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
		errors.Is(err, datastore.ErrProjectionNotReady) {
		return nil, "CHILD_UNVERIFIED", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	currentDigest, err := productVariantProjectionOwnerDigest(snapshot)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	head := snapshot.(productVariantProjectionHeadSnapshot).Head
	if currentDigest != digest ||
		head.Phase != datastore.ProductVariantRelationStable && head.Phase != datastore.ProductVariantRelationTerminating {
		return nil, "CHILD_UNVERIFIED", nil
	}
	parent, outcome, err := s.checkProductVariantProjectionHeadParent(ctx, 11, key, digest)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if outcome != "PARENT_MATCH" || parent.Source.Namespace != row.Namespace || parent.Name != row.ProductRefName {
		return nil, "CHILD_UNVERIFIED", nil
	}
	blocking, matches := productVariantProjectionChildBinding(row, parent)
	if !matches || blocking && head.BlockingCount == 0 {
		return nil, "CHILD_UNVERIFIED", nil
	}
	return &productVariantProjectionChild{
		Key: head.Key, Epoch: head.Epoch, Phase: head.Phase, Blocking: blocking,
		BlockingCount: head.BlockingCount, HeadDigest: digest, Parent: *parent,
	}, "MATCH", nil
}

func productVariantProjectionChildBinding(row *productVariantSourceRow, parent *productVariantProjectionParent) (bool, bool) {
	if row.Namespace != parent.Source.Namespace || row.ProductRefName != parent.Name {
		return false, false
	}
	var owners []catalog.OwnerReference
	if json.Unmarshal([]byte(row.OwnerReferences), &owners) != nil {
		return false, false
	}
	var blocking, found bool
	for _, owner := range owners {
		if owner.Kind != "Product" {
			continue
		}
		if found || owner.UID != parent.Source.UID || owner.APIVersion != "catalog.gitstore.dev/v1beta1" || owner.Name != parent.Name {
			return false, false
		}
		blocking, found = owner.BlockOwnerDeletion, true
	}
	return blocking, found
}

func (s *scyllaDatastore) checkProductVariantProjectionHeadParent(ctx context.Context, family int,
	key productVariantClaimProjectionKey, digest string) (*productVariantProjectionParent, string, error) {
	readHead := func() (*datastore.ProductVariantRelationHead, string, error) {
		snapshot, _, err := s.readProductVariantClaimProjectionOwner(ctx, family, key)
		if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrRepairRequired) ||
			errors.Is(err, datastore.ErrProjectionNotReady) {
			return nil, "OWNER_CHANGED", nil
		}
		if err != nil {
			return nil, "READ_FAILED", err
		}
		currentDigest, err := productVariantProjectionOwnerDigest(snapshot)
		if err != nil {
			return nil, "READ_FAILED", err
		}
		if currentDigest != digest {
			return nil, "OWNER_CHANGED", nil
		}
		return snapshot.(productVariantProjectionHeadSnapshot).Head, "MATCH", nil
	}
	head, outcome, err := readHead()
	if err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	readParent := func() (*productVariantProjectionParent, string, error) {
		parent, outcome, err := s.readProductVariantProjectionHeadParent(ctx, head)
		if err == nil && outcome == "PARENT_MISSING" && head.Phase == datastore.ProductVariantRelationRemoved {
			return s.readProductVariantProjectionClosedParent(ctx, head)
		}
		if err != nil || outcome != "MATCH" && outcome != "RETIRED_MATCH" {
			return nil, outcome, err
		}
		parentDigest, err := productVariantProjectionOwnerDigest(parent)
		if err != nil {
			return nil, "READ_FAILED", err
		}
		return &productVariantProjectionParent{
			Source: productVariantProjectionCandidate{
				Namespace: parent.Namespace, CreationTimestamp: parent.CreationTimestamp, UID: parent.UID,
			},
			Name: parent.Name, ResourceVersion: parent.ResourceVersion, MetadataDigest: parentDigest,
			Retired: outcome == "RETIRED_MATCH",
		}, "PARENT_MATCH", nil
	}
	parent, outcome, err := readParent()
	if err != nil || outcome != "PARENT_MATCH" {
		return nil, outcome, err
	}
	if err := s.mutations.injector.Inject("verify-variant-head-parent-owner", failureBefore); err != nil {
		return nil, "READ_FAILED", err
	}
	if _, outcome, err := readHead(); err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	current, currentOutcome, err := readParent()
	if err != nil || currentOutcome != "PARENT_MATCH" {
		return nil, currentOutcome, err
	}
	if currentOutcome != outcome || !reflect.DeepEqual(parent, current) {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if err := s.mutations.injector.Inject("verify-variant-head-parent-current", failureBefore); err != nil {
		return nil, "READ_FAILED", err
	}
	if _, outcome, err := readHead(); err != nil || outcome != "MATCH" {
		return nil, outcome, err
	}
	return parent, "PARENT_MATCH", nil
}

func (s *scyllaDatastore) readProductVariantProjectionClosedParent(ctx context.Context,
	head *datastore.ProductVariantRelationHead) (*productVariantProjectionParent, string, error) {
	closed, err := decodeProductVariantParentRetirement(head)
	if err != nil {
		return s.readProductVariantProjectionDirectlyRetiredParent(ctx, head)
	}
	intent := closed.Removal
	var namespace string
	var birth time.Time
	var retired *bool
	err = s.session.Session.Query(`SELECT namespace,creation_timestamp,retired FROM translation_target_tombstones_by_uid
		WHERE kind='Product' AND uid=?`, mustParseUUID(head.Key.ProductUID)).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespace, &birth, &retired)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if retired == nil || !*retired || namespace != intent.Namespace || !birth.Equal(intent.CreationTimestamp) {
		return nil, "PARENT_UNVERIFIED", nil
	}
	var uid gocql.UUID
	err = s.session.Session.Query(`SELECT uid FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		namespace, birth, mustParseUUID(head.Key.ProductUID)).WithContext(ctx).Consistency(gocql.Serial).Scan(&uid)
	if err == nil {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if !errors.Is(err, gocql.ErrNotFound) {
		return nil, "READ_FAILED", err
	}
	digest, err := productVariantProjectionOwnerDigest(closed)
	if err != nil {
		return nil, "READ_FAILED", err
	}
	return &productVariantProjectionParent{
		Source: productVariantProjectionCandidate{
			Namespace: namespace, CreationTimestamp: birth, UID: head.Key.ProductUID,
		},
		Name: intent.Name, ResourceVersion: intent.ExpectedVersion, MetadataDigest: digest,
		Retired: true, SourceAbsent: true,
	}, "PARENT_MATCH", nil
}

// readProductVariantProjectionDirectlyRetiredParent proves a Product gone when
// its head was closed by retireProductVariantRelationHead, which records no
// removal intent: a REMOVED, idle, unblocked, serving head, a retired tombstone
// and no Product row. Nothing can bind to the head or start a parent status, so
// the claim is a stale owner of a deleted parent. The Product name is no longer
// recoverable, hence the proof carries none.
func (s *scyllaDatastore) readProductVariantProjectionDirectlyRetiredParent(ctx context.Context,
	head *datastore.ProductVariantRelationHead) (*productVariantProjectionParent, string, error) {
	coverage, err := uuid.Parse(head.CoverageEpoch)
	if head.Phase != datastore.ProductVariantRelationRemoved || head.OperationID != "" || len(head.Intent) != 0 ||
		head.BlockingCount != 0 || head.CoveragePhase != datastore.ProductVariantRelationServing ||
		err != nil || coverage == uuid.Nil || coverage.String() != head.CoverageEpoch || head.ResourceVersion == "" {
		return nil, "PARENT_MISSING", nil
	}
	productUID := mustParseUUID(head.Key.ProductUID)
	var namespace string
	var birth time.Time
	var retired *bool
	err = s.session.Session.Query(`SELECT namespace,creation_timestamp,retired FROM translation_target_tombstones_by_uid
		WHERE kind='Product' AND uid=?`, productUID).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespace, &birth, &retired)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if retired == nil || !*retired || namespace == "" || len(namespace) > 253 || !utf8.ValidString(namespace) ||
		strings.ContainsRune(namespace, 0) || birth.IsZero() {
		return nil, "PARENT_UNVERIFIED", nil
	}
	var uid gocql.UUID
	err = s.session.Session.Query(`SELECT uid FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		namespace, birth, productUID).WithContext(ctx).Consistency(gocql.Serial).Scan(&uid)
	if err == nil {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if !errors.Is(err, gocql.ErrNotFound) {
		return nil, "READ_FAILED", err
	}
	digest, err := productVariantProjectionOwnerDigest(struct {
		Key             datastore.ProductVariantRelationKey
		Epoch           int64
		ResourceVersion string
		CoverageEpoch   string
		Namespace       string
		Birth           time.Time
	}{head.Key, int64(head.Epoch), head.ResourceVersion, head.CoverageEpoch, namespace, birth})
	if err != nil {
		return nil, "READ_FAILED", err
	}
	return &productVariantProjectionParent{
		Source: productVariantProjectionCandidate{
			Namespace: namespace, CreationTimestamp: birth, UID: head.Key.ProductUID,
		},
		ResourceVersion: head.ResourceVersion, MetadataDigest: digest, Retired: true, SourceAbsent: true,
	}, "PARENT_MATCH", nil
}

func (s *scyllaDatastore) readProductVariantProjectionHeadParent(ctx context.Context,
	head *datastore.ProductVariantRelationHead) (*datastore.Product, string, error) {
	if len(head.ResourceVersion) > 256 {
		return nil, "PARENT_UNVERIFIED", nil
	}
	terminating := head.Phase == datastore.ProductVariantRelationTerminating
	var frozenNamespace string
	switch head.Phase {
	case datastore.ProductVariantRelationStable, datastore.ProductVariantRelationTerminating:
	case datastore.ProductVariantRelationRemoved:
		return s.readProductVariantProjectionRemovedParent(ctx, head)
	case datastore.ProductVariantRelationUpdating:
		intent, err := datastore.DecodeProductVariantRelationIntent(head, head.Key, head.Epoch, head.OperationID)
		if err != nil {
			return nil, "PARENT_UNVERIFIED", nil
		}
		terminating, frozenNamespace = intent.ParentTerminating, intent.Mutation.Identity.Namespace
	default:
		return nil, "PARENT_UNVERIFIED", nil
	}
	var namespace string
	var created time.Time
	uid := mustParseUUID(head.Key.ProductUID)
	err := s.session.Session.Query(`SELECT namespace,creation_timestamp FROM products_by_uid WHERE uid=?`, uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespace, &created)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "PARENT_MISSING", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if namespace == "" || len(namespace) > 253 || !utf8.ValidString(namespace) ||
		strings.ContainsRune(namespace, 0) || created.IsZero() || frozenNamespace != "" && namespace != frozenNamespace {
		return nil, "PARENT_UNVERIFIED", nil
	}
	var name string
	err = s.session.Session.Query(`SELECT name FROM products_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, created, uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&name)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "PARENT_MISSING", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	parent, err := s.readProductVariantRelationParent(ctx, namespace, name, head.Key, head.ResourceVersion, terminating)
	if errors.Is(err, datastore.ErrNotFound) || errors.Is(err, datastore.ErrProjectionNotReady) ||
		errors.Is(err, datastore.ErrRepairRequired) || errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrInvalidArgument) {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if !parent.CreationTimestamp.Equal(created) || (parent.DeletionTimestamp != nil) != terminating {
		return nil, "PARENT_UNVERIFIED", nil
	}
	return parent, "MATCH", nil
}

func (s *scyllaDatastore) readProductVariantProjectionRemovedParent(ctx context.Context,
	head *datastore.ProductVariantRelationHead) (*datastore.Product, string, error) {
	coverage, err := uuid.Parse(head.CoverageEpoch)
	if head.BlockingCount != 0 || head.CoveragePhase != datastore.ProductVariantRelationServing ||
		err != nil || coverage == uuid.Nil || coverage.String() != head.CoverageEpoch || head.ResourceVersion == "" {
		return nil, "PARENT_UNVERIFIED", nil
	}
	parent := &datastore.Product{UID: head.Key.ProductUID}
	var retired *bool
	err = s.session.Session.Query(`SELECT namespace,creation_timestamp,retired FROM translation_target_tombstones_by_uid
		WHERE kind='Product' AND uid=?`, mustParseUUID(head.Key.ProductUID)).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&parent.Namespace, &parent.CreationTimestamp, &retired)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	if retired == nil || !*retired || parent.Namespace == "" || len(parent.Namespace) > 253 ||
		!utf8.ValidString(parent.Namespace) || strings.ContainsRune(parent.Namespace, 0) || parent.CreationTimestamp.IsZero() {
		return nil, "PARENT_UNVERIFIED", nil
	}
	var repository *gocql.UUID
	var proof string
	retired = nil
	err = s.session.Session.Query(`SELECT name,api_version,kind,resource_version,repository_id,deletion_timestamp,
		finalizers,translation_source_identity,translation_retired FROM products_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, parent.Namespace, parent.CreationTimestamp,
		mustParseUUID(parent.UID)).WithContext(ctx).Consistency(gocql.Serial).
		Scan(&parent.Name, &parent.APIVersion, &parent.Kind, &parent.ResourceVersion, &repository,
			&parent.DeletionTimestamp, &parent.Finalizers, &proof, &retired)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, "PARENT_MISSING", nil
	}
	if err != nil {
		return nil, "READ_FAILED", err
	}
	var frozen translationTargetSourceRecord
	if parent.Name == "" || len(parent.Name) > 253 || !utf8.ValidString(parent.Name) || strings.ContainsRune(parent.Name, 0) ||
		parent.Kind != "Product" || parent.APIVersion != "catalog.gitstore.dev/v1beta1" ||
		parent.ResourceVersion != head.ResourceVersion || parent.DeletionTimestamp == nil || parent.DeletionTimestamp.IsZero() ||
		len(parent.Finalizers) != 0 || retired == nil || !*retired || len(proof) > 512 ||
		json.Unmarshal([]byte(proof), &frozen) != nil || frozen.NamespaceUID != head.Key.NamespaceUID {
		return nil, "PARENT_UNVERIFIED", nil
	}
	if len(head.Intent) != 0 {
		closed, err := decodeProductVariantParentRetirement(head)
		if err != nil || parent.Namespace != closed.Removal.Namespace || parent.Name != closed.Removal.Name ||
			!parent.CreationTimestamp.Equal(closed.Removal.CreationTimestamp) {
			return nil, "PARENT_UNVERIFIED", nil
		}
	}
	parent.RepositoryID = uuidString(repository)
	parent.TranslationTargetSource = frozen.TranslationTargetSourceIdentity
	return parent, "RETIRED_MATCH", nil
}
