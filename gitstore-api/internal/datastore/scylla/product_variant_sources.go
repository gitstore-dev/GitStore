// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type productVariantSourceRow struct {
	productVariantRow
	NamespaceUID     gocql.UUID `db:"namespace_uid"`
	WriteFence       *string    `db:"write_fence"`
	MutationIntent   *string    `db:"mutation_intent"`
	CombinationHash  *string    `db:"combination_hash"`
	NamespaceBucket  *string    `db:"namespace_bucket"`
	GlobalBucket     *string    `db:"global_bucket"`
	ParentNameBucket *string    `db:"parent_name_bucket"`
	ParentUIDBucket  *string    `db:"parent_uid_bucket"`
	PendingBucket    *string    `db:"pending_bucket"`
}

func (row *productVariantSourceRow) source() (*datastore.ProductVariant, error) {
	if row == nil {
		return nil, datastore.ErrRepairRequired
	}
	if row.TranslationRetired != nil && *row.TranslationRetired {
		return nil, datastore.ErrNotFound
	}
	if row.NamespaceUID == (gocql.UUID{}) || row.UID == (gocql.UUID{}) || row.Namespace == "" || row.Name == "" ||
		row.CreationTimestamp.IsZero() || row.ResourceVersion == "" {
		return nil, datastore.ErrRepairRequired
	}
	var proof translationTargetSourceRecord
	if row.TranslationSourceIdentity == "" || json.Unmarshal([]byte(row.TranslationSourceIdentity), &proof) != nil ||
		proof.NamespaceUID != row.NamespaceUID.String() {
		return nil, datastore.ErrRepairRequired
	}
	source := fromProductVariantRow(&row.productVariantRow)
	source.TranslationTargetSource = proof.TranslationTargetSourceIdentity
	if row.CombinationHash != nil && *row.CombinationHash != "" {
		if !validProductVariantCombinationHash(*row.CombinationHash) {
			return nil, datastore.ErrRepairRequired
		}
		bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
		if err != nil || bound == "" {
			return nil, datastore.ErrRepairRequired
		}
		pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
		if err != nil || len(pairs) == 0 {
			return nil, datastore.ErrRepairRequired
		}
		canonical, err := catalog.EncodeProductVariantOptions(pairs)
		if err != nil || canonical.Hash != *row.CombinationHash {
			return nil, datastore.ErrRepairRequired
		}
	}
	if err := datastore.ValidateProductVariantSourceIndexes(source); err != nil {
		return nil, datastore.ErrRepairRequired
	}
	if row.WriteFence != nil {
		source.WriteFence = *row.WriteFence
	}
	if row.MutationIntent != nil {
		source.MutationIntent = jsonOrNil(*row.MutationIntent)
	}
	if len(source.MutationIntent) != 0 {
		identity := datastore.ProductVariantIdentity{Namespace: source.Namespace, Name: source.Name, UID: source.UID}
		if err := datastore.CheckProductVariantMutation(source, identity, source.ResourceVersion, source.WriteFence); err != nil {
			return nil, datastore.ErrRepairRequired
		}
		if row.PendingBucket == nil || *row.PendingBucket != variantPendingBucket(row.NamespaceUID, row.UID) {
			return nil, datastore.ErrRepairRequired
		}
	} else if row.PendingBucket != nil {
		return nil, datastore.ErrRepairRequired
	}
	return source, nil
}

func variantPendingBucket(namespaceUID, uid gocql.UUID) string {
	return fmt.Sprintf("pv-pending-v1/%s/%02d", namespaceUID.String(), crc32.ChecksumIEEE(uid[:])%64)
}

func (s *scyllaDatastore) readProductVariantSource(ctx context.Context, namespace string, created time.Time, uid string) (*productVariantSourceRow, error) {
	row, err := s.readProductVariantSourceAuthority(ctx, namespace, created, uid)
	if err != nil {
		return nil, err
	}
	if _, err := row.source(); err != nil {
		return nil, err
	}
	return row, nil
}

func (s *scyllaDatastore) readProductVariantSourceAuthority(ctx context.Context, namespace string, created time.Time, uid string) (*productVariantSourceRow, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(uid)
	if err != nil || id == uuid.Nil || id.String() != uid || created.IsZero() ||
		namespace == "" || len(namespace) > 253 || !utf8.ValidString(namespace) {
		return nil, datastore.ErrInvalidArgument
	}
	var row productVariantSourceRow
	err = s.session.Query(`SELECT * FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		[]string{"namespace", "creation_timestamp", "uid"}).
		WithContext(ctx).Consistency(gocql.Serial).BindMap(map[string]any{
		"namespace": namespace, "creation_timestamp": created.UTC().Truncate(time.Millisecond), "uid": gocql.UUID(id),
	}).GetRelease(&row)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read ProductVariant source: %w", err)
	}
	return &row, nil
}

func productVariantRetiredSource(row *productVariantSourceRow) (*datastore.ProductVariant, error) {
	if row == nil || row.TranslationRetired == nil || !*row.TranslationRetired ||
		row.MutationIntent != nil || row.PendingBucket != nil || row.NamespaceBucket != nil ||
		row.GlobalBucket != nil || row.ParentNameBucket != nil || row.ParentUIDBucket != nil ||
		len(row.OwnerReferences) > translation.MaxDocumentBytes {
		return nil, datastore.ErrRepairRequired
	}
	image := *row
	image.TranslationRetired = nil
	source, err := image.source()
	if err != nil {
		return nil, err
	}
	if err := datastore.ValidateProductVariantRetirementEvidence(&datastore.ProductVariantRetirementEvidence{
		Source: source, Retired: true, DiscoveryClosed: true,
	}); err != nil {
		return nil, err
	}
	return source, nil
}

// Claim absence is usable only after the caller verifies converted authority coverage.
func (s *scyllaDatastore) readProductVariantSourceByClaim(ctx context.Context, namespace, namespaceUID, value string, sku bool) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scope, err := uuid.Parse(namespaceUID)
	if err != nil || scope == uuid.Nil || scope.String() != namespaceUID ||
		namespace == "" || len(namespace) > 253 || !utf8.ValidString(namespace) || strings.ContainsRune(namespace, 0) ||
		value == "" || strings.TrimSpace(value) == "" || len(value) > datastore.MaxProductVariantIntentBytes || !utf8.ValidString(value) {
		return nil, datastore.ErrInvalidArgument
	}
	owner, err := s.readProductVariantClaimOwner(ctx, scope.String(), value, sku)
	if err != nil {
		return nil, err
	}
	if owner.Closed {
		return nil, datastore.ErrProjectionNotReady
	}
	row, err := s.readProductVariantSource(ctx, namespace, owner.CreationTimestamp, owner.VariantUID)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, err
	}
	source, err := row.source()
	if err != nil {
		return nil, err
	}
	if row.NamespaceUID != gocql.UUID(scope) || (!sku && source.Name != value) || (sku && source.SKU != value) {
		return nil, datastore.ErrRepairRequired
	}
	return source, nil
}

func (s *scyllaDatastore) readProductVariantSourceForIdentity(ctx context.Context, identity datastore.ProductVariantIdentity) (*datastore.ProductVariant, error) {
	row, err := s.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return nil, err
	}
	return row.source()
}

func (s *scyllaDatastore) readProductVariantSourceRowForIdentity(ctx context.Context, identity datastore.ProductVariantIdentity) (*productVariantSourceRow, error) {
	row, _, err := s.readProductVariantSourceRowAndLocator(ctx, identity)
	return row, err
}

func (s *scyllaDatastore) readProductVariantSourceRowAndLocator(ctx context.Context, identity datastore.ProductVariantIdentity) (*productVariantSourceRow, *productVariantProjectionUIDSnapshot, error) {
	locator, err := s.readProductVariantIdentityLocatorSnapshot(ctx, identity)
	if err != nil {
		return nil, nil, err
	}
	row, err := s.readProductVariantSource(ctx, identity.Namespace,
		locator.CreationTimestamp.UTC().Truncate(time.Millisecond), identity.UID)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, nil, err
	}
	if row.Name != identity.Name || locator.NamespaceUID != nil && *locator.NamespaceUID != row.NamespaceUID {
		return nil, nil, datastore.ErrRepairRequired
	}
	return row, locator, nil
}

func (s *scyllaDatastore) readProductVariantIdentityLocator(ctx context.Context, identity datastore.ProductVariantIdentity) (time.Time, error) {
	locator, err := s.readProductVariantIdentityLocatorSnapshot(ctx, identity)
	if err != nil {
		return time.Time{}, err
	}
	return locator.CreationTimestamp.UTC().Truncate(time.Millisecond), nil
}

func (s *scyllaDatastore) readProductVariantIdentityLocatorSnapshot(ctx context.Context, identity datastore.ProductVariantIdentity) (*productVariantProjectionUIDSnapshot, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	uid, err := uuid.Parse(identity.UID)
	if err != nil || uid == uuid.Nil || uid.String() != identity.UID ||
		identity.Namespace == "" || len(identity.Namespace) > 253 || !utf8.ValidString(identity.Namespace) || strings.ContainsRune(identity.Namespace, 0) ||
		identity.Name == "" || len(identity.Name) > 253 || !utf8.ValidString(identity.Name) || strings.ContainsRune(identity.Name, 0) {
		return nil, datastore.ErrInvalidArgument
	}
	locator, err := s.readProductVariantProjectionUIDAuthority(ctx, 13, productVariantClaimProjectionKey{UID: identity.UID})
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read ProductVariant identity locator: %w", err)
	}
	if locator.Namespace != identity.Namespace || locator.CreationTimestamp.IsZero() ||
		locator.Name != nil && *locator.Name != identity.Name {
		return nil, datastore.ErrRepairRequired
	}
	return locator, nil
}

func (s *scyllaDatastore) readProductVariantRetirementEvidence(ctx context.Context, identity datastore.ProductVariantIdentity) (*datastore.ProductVariantRetirementEvidence, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer release()
	locator, err := s.readProductVariantIdentityLocatorSnapshot(ctx, identity)
	if err != nil {
		return nil, err
	}
	var row productVariantSourceRow
	err = s.session.Query(`SELECT namespace,namespace_uid,creation_timestamp,uid,name,sku,resource_version,product_ref_name,
		owner_references,translation_source_identity,translation_retired,deletion_timestamp,finalizers,write_fence,mutation_intent,
		namespace_bucket,global_bucket,parent_name_bucket,parent_uid_bucket,pending_bucket
		FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		[]string{"namespace", "creation_timestamp", "uid"}).
		WithContext(ctx).Consistency(gocql.Serial).BindMap(map[string]any{
		"namespace": identity.Namespace, "creation_timestamp": locator.CreationTimestamp.UTC().Truncate(time.Millisecond), "uid": mustParseUUID(identity.UID),
	}).GetRelease(&row)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read ProductVariant retirement evidence: %w", err)
	}
	if row.Name != identity.Name || row.NamespaceUID == (gocql.UUID{}) || row.ResourceVersion == "" ||
		locator.NamespaceUID != nil && *locator.NamespaceUID != row.NamespaceUID {
		return nil, datastore.ErrRepairRequired
	}
	var proof translationTargetSourceRecord
	if row.TranslationSourceIdentity == "" || json.Unmarshal([]byte(row.TranslationSourceIdentity), &proof) != nil ||
		proof.NamespaceUID != row.NamespaceUID.String() {
		return nil, datastore.ErrRepairRequired
	}
	if row.TranslationRetired == nil || !*row.TranslationRetired {
		return nil, datastore.ErrProjectionNotReady
	}
	if row.WriteFence == nil || *row.WriteFence == "" || row.MutationIntent != nil ||
		row.NamespaceBucket != nil || row.GlobalBucket != nil || row.ParentNameBucket != nil ||
		row.ParentUIDBucket != nil || row.PendingBucket != nil {
		return nil, datastore.ErrRepairRequired
	}
	source := fromProductVariantRow(&row.productVariantRow)
	source.TranslationTargetSource = proof.TranslationTargetSourceIdentity
	source.WriteFence = *row.WriteFence
	return &datastore.ProductVariantRetirementEvidence{Source: source, Retired: true, DiscoveryClosed: true}, nil
}

func (s *scyllaDatastore) publishProductVariantUIDRetirement(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion string) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	if expectedVersion == "" || len(expectedVersion) > datastore.MaxProductVariantIntentBytes {
		return datastore.ErrInvalidArgument
	}
	evidence, err := s.readProductVariantRetirementEvidence(ctx, identity)
	if err != nil {
		return err
	}
	if err := datastore.ValidateProductVariantRetirementEvidence(evidence); err != nil {
		return err
	}
	source := evidence.Source
	if source.ResourceVersion != expectedVersion {
		return datastore.ErrConflict
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return err
	}
	if err := s.prepareTranslationTargetRetirement(ctx, "ProductVariant", source.Namespace, source.CreationTimestamp, source.UID); err != nil {
		return err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return err
	}
	applied, err := s.translationIndexCAS(ctx,
		"UPDATE translation_target_tombstones_by_uid SET retired=true WHERE kind=? AND uid=? IF namespace=? AND creation_timestamp=?",
		"ProductVariant", mustParseUUID(source.UID), source.Namespace, source.CreationTimestamp)
	if err == nil && !applied {
		return datastore.ErrConflict
	}
	return err
}

func (s *scyllaDatastore) reserveProductVariantSource(ctx context.Context, namespace string, created time.Time, uid string, intent datastore.ProductVariantMutationIntent) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if intent.Kind == datastore.ProductVariantMutationCreate {
		return nil, datastore.ErrInvalidArgument
	}
	if _, err := datastore.EncodeProductVariantMutationIntent(intent); err != nil {
		return nil, err
	}
	row, err := s.readProductVariantSource(ctx, namespace, created, uid)
	if err != nil {
		return nil, err
	}
	source, err := row.source()
	if err != nil {
		return nil, err
	}
	next := *source
	next.MutationIntent = nil
	if err := datastore.ReserveProductVariantMutation(&next, intent, uuid.NewString()); err != nil {
		return nil, err
	}
	if len(source.MutationIntent) != 0 {
		if bytes.Equal(source.MutationIntent, next.MutationIntent) {
			return source, nil
		}
		return nil, datastore.ErrConflict
	}
	bucket := variantPendingBucket(row.NamespaceUID, row.UID)
	applied, err := s.compareProductVariantSourceToken(ctx, row, &next, &bucket)
	if err != nil {
		return nil, err
	}
	if applied {
		return &next, nil
	}
	current, err := s.readProductVariantSource(ctx, namespace, created, uid)
	if err != nil {
		return nil, err
	}
	retained, err := current.source()
	if err != nil {
		return nil, err
	}
	if current.NamespaceUID == row.NamespaceUID && current.TranslationSourceIdentity == row.TranslationSourceIdentity &&
		retained.ResourceVersion == intent.ExpectedResourceVersion && bytes.Equal(retained.MutationIntent, next.MutationIntent) {
		return retained, nil
	}
	return nil, datastore.ErrConflict
}

func (s *scyllaDatastore) closeProductVariantSource(ctx context.Context, namespace string, created time.Time, uid string, identity datastore.ProductVariantIdentity, expectedVersion, fence string, committed bool) error {
	row, err := s.readProductVariantSource(ctx, namespace, created, uid)
	if err != nil {
		return err
	}
	source, err := row.source()
	if err != nil {
		return err
	}
	if err := datastore.CloseProductVariantMutation(source, identity, expectedVersion, fence, uuid.NewString(), committed); err != nil {
		return err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, source, source.DeletionTimestamp != nil)
	if err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

type productVariantInitialSource struct {
	Row   productVariantSourceRow
	Owner productVariantClaimOwner
}

func (s *scyllaDatastore) prepareProductVariantInitialSource(ctx context.Context, candidate *datastore.ProductVariant, owner productVariantClaimOwner) (*productVariantInitialSource, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if candidate == nil || candidate.Generation != 1 || candidate.ResourceVersion != "1" || len(candidate.Name) > 253 ||
		candidate.APIVersion != "catalog.gitstore.dev/v1beta1" || candidate.Kind != "ProductVariant" ||
		candidate.CreationTimestamp.IsZero() || candidate.DeletionTimestamp != nil ||
		len(candidate.MutationIntent) != 0 || candidate.WriteFence != "" ||
		candidate.UID != owner.VariantUID || !scyllaTimestampEqual(candidate.CreationTimestamp, owner.CreationTimestamp) ||
		!validProductVariantClaimReleaseValue(candidate.Name, owner) || owner.WriteFence == "" || owner.OperationID == "" {
		return nil, datastore.ErrInvalidArgument
	}
	namespaceUID, err := uuid.Parse(candidate.TranslationTargetSource.NamespaceUID)
	if err != nil || namespaceUID == uuid.Nil || namespaceUID.String() != candidate.TranslationTargetSource.NamespaceUID {
		return nil, datastore.ErrInvalidArgument
	}
	uid, err := uuid.Parse(candidate.UID)
	if err != nil || uid == uuid.Nil || uid.String() != candidate.UID {
		return nil, datastore.ErrInvalidArgument
	}
	if candidate.RepositoryID != "" {
		if id, err := uuid.Parse(candidate.RepositoryID); err != nil || id == uuid.Nil {
			return nil, datastore.ErrInvalidArgument
		}
	}
	if err := datastore.ValidateProductVariantSourceIndexes(candidate); err != nil {
		return nil, err
	}
	bound, err := datastore.ProductVariantBoundProductUID(candidate.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if bound != "" {
		return nil, datastore.ErrProjectionNotReady
	}
	if err := datastore.RequireUnresolvedProductVariantStatus(candidate); err != nil {
		return nil, err
	}
	if candidate.TranslationTargetSource.WriteToken == "" || candidate.TranslationTargetSource.ContentDigest == "" {
		return nil, datastore.ErrProjectionNotReady
	}
	scope := datastore.ProductVariantCursorScope{Namespace: candidate.Namespace, NamespaceUID: namespaceUID.String(), Kind: "metadata"}
	if _, _, err := variantDiscoveryLayout(scope); err != nil {
		return nil, err
	}
	row := productVariantSourceRow{productVariantRow: *toProductVariantRow(candidate), NamespaceUID: gocql.UUID(namespaceUID),
		WriteFence: optionalRelationText(owner.WriteFence)}
	row.CreationTimestamp = row.CreationTimestamp.UTC().Truncate(time.Millisecond)
	proof, err := json.Marshal(candidate.TranslationTargetSource)
	if err != nil {
		return nil, err
	}
	row.TranslationSourceIdentity = string(proof)
	row.NamespaceBucket = optionalRelationText(variantDiscoveryBucket(scope, gocql.UUID(uid)))
	scope.Kind, scope.Parent = "parent-name", candidate.ProductRefName
	row.ParentNameBucket = optionalRelationText(variantDiscoveryBucket(scope, gocql.UUID(uid)))
	row.GlobalBucket = optionalRelationText(variantDiscoveryBucket(datastore.ProductVariantCursorScope{Kind: "metadata"}, gocql.UUID(uid)))
	frame := &productVariantInitialSource{Row: row, Owner: owner}
	if err := s.qualifyProductVariantInitialClaims(ctx, frame); err != nil {
		return nil, err
	}
	return frame, nil
}

func (s *scyllaDatastore) qualifyProductVariantInitialClaims(ctx context.Context, frame *productVariantInitialSource) error {
	for _, claim := range []struct {
		value string
		sku   bool
	}{{value: frame.Row.Name}, {value: frame.Row.SKU, sku: true}} {
		if claim.sku && claim.value == "" {
			continue
		}
		current, err := s.readProductVariantClaimOwner(ctx, frame.Row.NamespaceUID.String(), claim.value, claim.sku)
		if err != nil {
			return err
		}
		owner := frame.Owner
		if current.VariantUID != owner.VariantUID || !scyllaTimestampEqual(current.CreationTimestamp, owner.CreationTimestamp) ||
			current.OperationID != owner.OperationID || current.WriteFence != owner.WriteFence {
			return datastore.ErrConflict
		}
		if current.Closed || current.DiscoveryBucket == nil {
			return datastore.ErrProjectionNotReady
		}
		if *current.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(owner.VariantUID)) {
			return datastore.ErrRepairRequired
		}
	}
	return nil
}

func (s *scyllaDatastore) checkProductVariantInitialUID(ctx context.Context, frame *productVariantInitialSource) error {
	receipt, err := s.readProductVariantUIDReceipt(ctx, &frame.Row, false)
	if errors.Is(err, datastore.ErrProjectionNotReady) {
		return datastore.ErrNotFound
	}
	if err != nil {
		return err
	}
	if receipt == nil {
		return nil
	}
	if err := s.qualifyProductVariantInitialIdentity(ctx, frame); err != nil {
		return err
	}
	// A live receipt proves prior acceptance, not permission to rebuild missing authority.
	current, err := s.readProductVariantSourceAuthority(ctx, frame.Row.Namespace, frame.Row.CreationTimestamp, frame.Owner.VariantUID)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if current.NamespaceUID != frame.Row.NamespaceUID {
		return datastore.ErrRepairRequired
	}
	_, err = current.source()
	return err
}

func (s *scyllaDatastore) reserveProductVariantInitialIdentity(ctx context.Context, frame *productVariantInitialSource) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return err
	}
	defer release()
	row, owner := &frame.Row, frame.Owner
	if err := s.checkProductVariantInitialUID(ctx, frame); err != nil {
		return err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(`INSERT INTO product_variants_by_uid
		(uid,namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence)
		VALUES (?,?,?,?,?,?,?) IF NOT EXISTS`, row.UID, row.Namespace, row.CreationTimestamp, row.NamespaceUID, row.Name, owner.OperationID, owner.WriteFence).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: reserve initial ProductVariant identity: %w", err)
	}
	if applied {
		return nil
	}
	return s.qualifyProductVariantInitialIdentity(ctx, frame)
}

func (s *scyllaDatastore) qualifyProductVariantInitialIdentity(ctx context.Context, frame *productVariantInitialSource) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return err
	}
	defer release()
	row, owner := &frame.Row, frame.Owner
	var current struct {
		Namespace         string      `db:"namespace"`
		CreationTimestamp time.Time   `db:"creation_timestamp"`
		NamespaceUID      *gocql.UUID `db:"namespace_uid"`
		Name              *string     `db:"initial_name"`
		OperationID       *string     `db:"initial_operation_id"`
		WriteFence        *string     `db:"initial_write_fence"`
	}
	err = s.session.Query(`SELECT namespace,creation_timestamp,namespace_uid,initial_name,initial_operation_id,initial_write_fence
		FROM product_variants_by_uid WHERE uid=?`, nil).WithContext(ctx).Consistency(gocql.Serial).Bind(row.UID).GetRelease(&current)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return fmt.Errorf("scylla: qualify initial ProductVariant identity: %w", err)
	}
	if current.Namespace != row.Namespace || !scyllaTimestampEqual(current.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrConflict
	}
	if current.NamespaceUID == nil && current.Name == nil && current.OperationID == nil && current.WriteFence == nil {
		return datastore.ErrProjectionNotReady
	}
	if current.NamespaceUID == nil || current.Name == nil || current.OperationID == nil || current.WriteFence == nil ||
		*current.NamespaceUID == (gocql.UUID{}) || *current.Name == "" || *current.OperationID == "" || *current.WriteFence == "" {
		return datastore.ErrRepairRequired
	}
	if *current.NamespaceUID != row.NamespaceUID || *current.Name != row.Name ||
		*current.OperationID != owner.OperationID || *current.WriteFence != owner.WriteFence {
		return datastore.ErrConflict
	}
	return nil
}

// Namespace/Repository/Translation guards remain the caller's responsibility.
func (s *scyllaDatastore) compareProductVariantInitialSource(ctx context.Context, frame *productVariantInitialSource) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if frame == nil {
		return false, datastore.ErrInvalidArgument
	}
	if err := s.qualifyProductVariantInitialClaims(ctx, frame); err != nil {
		return false, err
	}
	if err := s.reserveProductVariantInitialIdentity(ctx, frame); err != nil {
		return false, err
	}
	if err := s.qualifyProductVariantInitialClaims(ctx, frame); err != nil {
		return false, err
	}
	row := &frame.Row
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(`INSERT INTO product_variants_by_key
		(namespace,namespace_uid,creation_timestamp,uid,name,api_version,kind,generation,resource_version,revision,
		creation_actor,update_timestamp,update_actor,labels,annotations,owner_references,finalizers,deletion_timestamp,
		repository_id,source_path,git_commit_sha,git_ref,spec,body,status,sku,product_ref_name,
		translation_source_identity,translation_retired,write_fence,namespace_bucket,parent_name_bucket,global_bucket)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) IF NOT EXISTS`,
		row.Namespace, row.NamespaceUID, row.CreationTimestamp, row.UID, row.Name, row.APIVersion, row.Kind, row.Generation, row.ResourceVersion, row.Revision,
		row.CreationActor, row.UpdateTimestamp, row.UpdateActor, row.Labels, row.Annotations, optionalRelationText(row.OwnerReferences), row.Finalizers, row.DeletionTimestamp,
		row.RepositoryID, row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body, optionalRelationText(row.Status), row.SKU, row.ProductRefName,
		row.TranslationSourceIdentity, false, row.WriteFence, row.NamespaceBucket, row.ParentNameBucket, row.GlobalBucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: insert initial ProductVariant source: %w", err)
	}
	return applied, nil
}

// Domain ownership and target material qualification remain the caller's responsibility.
func (s *scyllaDatastore) compareProductVariantInitialSourceWithTranslation(ctx context.Context, frame *productVariantInitialSource) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if frame == nil || frame.Owner.OperationID == "" || len(frame.Owner.OperationID) > 256 ||
		frame.Owner.WriteFence == "" || len(frame.Owner.WriteFence) > 256 {
		return false, datastore.ErrInvalidArgument
	}
	if err := s.qualifyProductVariantInitialClaims(ctx, frame); err != nil {
		return false, err
	}
	if err := s.reserveProductVariantInitialIdentity(ctx, frame); err != nil {
		return false, err
	}
	row := &frame.Row
	mutation := translationTargetMutation{Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String(),
		Kind: "ProductVariant", Name: row.Name, APIVersion: row.APIVersion, UID: row.UID.String(), CreationTimestamp: row.CreationTimestamp,
		NextIdentity: row.TranslationSourceIdentity, CancellationToken: frame.Owner.WriteFence, Creating: true,
		VariantAuthority: true, VariantInitialOperation: frame.Owner.OperationID}
	return s.executeTranslationTargetCAS(ctx, mutation, func() (bool, error) {
		return s.compareProductVariantInitialSource(ctx, frame)
	})
}

func (s *scyllaDatastore) cancelProductVariantInitialTranslationMutation(ctx context.Context, mutation translationTargetMutation) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return err
	}
	defer release()
	identity := datastore.ProductVariantIdentity{Namespace: mutation.Namespace, Name: mutation.Name, UID: mutation.UID}
	owner := productVariantClaimOwner{VariantUID: mutation.UID, CreationTimestamp: mutation.CreationTimestamp,
		OperationID: mutation.VariantInitialOperation, WriteFence: mutation.CancellationToken}
	for range 4 {
		var row productVariantSourceRow
		err := s.session.Query(`SELECT * FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`, nil).
			WithContext(ctx).Consistency(gocql.Serial).Bind(mutation.Namespace, mutation.CreationTimestamp, mustParseUUID(mutation.UID)).GetRelease(&row)
		if errors.Is(err, gocql.ErrNotFound) {
			if _, err := s.sealProductVariantInitialSource(ctx, mutation.Namespace, mutation.NamespaceUID, mutation.Name, owner); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if row.TranslationRetired != nil && *row.TranslationRetired {
			return validateProductVariantInitialCancellation(&row, identity, mutation.NamespaceUID, owner.WriteFence)
		}
		if _, err := row.source(); err != nil {
			return err
		}
		if row.NamespaceUID.String() != mutation.NamespaceUID || row.Name != mutation.Name ||
			row.TranslationSourceIdentity != mutation.NextIdentity || row.WriteFence == nil || *row.WriteFence != owner.WriteFence ||
			row.MutationIntent != nil {
			return datastore.ErrRepairRequired
		}
		return nil
	}
	return datastore.ErrConflict
}

// The caller owns/proves abandoned creation and holds domain/Translation guards; live authority is never retired here.
func (s *scyllaDatastore) sealProductVariantInitialSource(ctx context.Context, namespace, namespaceUID, name string, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	scope := datastore.ProductVariantCursorScope{Namespace: namespace, NamespaceUID: namespaceUID, Kind: "metadata"}
	if _, _, err := variantDiscoveryLayout(scope); err != nil {
		return false, err
	}
	uid, err := uuid.Parse(owner.VariantUID)
	if err != nil || uid == uuid.Nil || uid.String() != owner.VariantUID ||
		owner.CreationTimestamp.IsZero() || !validProductVariantClaimReleaseValue(name, owner) ||
		owner.WriteFence == "" || owner.OperationID == "" {
		return false, datastore.ErrInvalidArgument
	}
	frame := &productVariantInitialSource{Row: productVariantSourceRow{
		productVariantRow: productVariantRow{Name: name}, NamespaceUID: mustParseUUID(namespaceUID)}, Owner: owner}
	if err := s.qualifyProductVariantInitialClaims(ctx, frame); err != nil {
		return false, err
	}
	return s.insertProductVariantInitialSeal(ctx, namespace, namespaceUID, name, owner, uuid.NewString())
}

func (s *scyllaDatastore) insertProductVariantInitialSeal(ctx context.Context, namespace, namespaceUID, name string, owner productVariantClaimOwner, token string) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	proof, err := json.Marshal(translationTargetSourceRecord{TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
		NamespaceUID: namespaceUID, WriteToken: token}, Canceled: true, Invalidated: true})
	if err != nil {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	return s.translationIndexCAS(ctx, `INSERT INTO product_variants_by_key
		(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,translation_source_identity,translation_retired,write_fence)
		VALUES (?,?,?,?,?,?,?,true,?) IF NOT EXISTS`, namespace, mustParseUUID(namespaceUID), owner.CreationTimestamp.UTC().Truncate(time.Millisecond),
		mustParseUUID(owner.VariantUID), name, uuid.NewString(), string(proof), token)
}

// The caller holds domain guards and closes the source token before releasing claims or parent coordination.
func (s *scyllaDatastore) compareProductVariantSourcePublicationWithTranslation(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if row == nil || candidate == nil {
		return false, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return false, err
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return false, err
	}
	combination := false
	for _, key := range intent.NewClaimKeys {
		if strings.HasPrefix(key, "combination:") {
			combination = true
		}
	}
	replacement := len(intent.OldClaimKeys) != 0
	attach := intent.Kind == datastore.ProductVariantMutationAttach
	firstSKU := current.SKU == "" && candidate.SKU != ""
	if attach {
		_, _, err = s.prepareProductVariantSourceOptionAttachment(ctx, row, candidate, expectedVersion, fence, combination)
	} else if combination {
		_, _, err = s.prepareProductVariantSourceCombination(ctx, row, candidate, expectedVersion, fence, replacement)
	} else if firstSKU {
		_, err = s.prepareProductVariantSourceFirstSKU(ctx, row, candidate, expectedVersion, fence)
	} else {
		_, intent, err = datastore.PrepareProductVariantMutationCommit(current, candidate, expectedVersion, fence)
	}
	if err != nil {
		return false, err
	}
	if intent.Kind != datastore.ProductVariantMutationUpdate && !attach {
		return false, datastore.ErrProjectionNotReady
	}
	if !attach {
		if err := s.qualifyProductVariantSourceMutationHead(ctx, row, current, intent, fence); err != nil {
			return false, err
		}
	}
	previous := row.TranslationSourceIdentity
	mutation := translationTargetMutation{
		Namespace: row.Namespace, Kind: "ProductVariant", Name: row.Name, APIVersion: row.APIVersion,
		UID: row.UID.String(), CreationTimestamp: row.CreationTimestamp, PreviousIdentity: &previous,
		NextIdentity: previous, CancellationToken: fence, VariantAuthority: true,
	}
	return s.executeTranslationTargetCAS(ctx, mutation, func() (bool, error) {
		if attach {
			return s.compareProductVariantSourceOptionAttachment(ctx, row, candidate, expectedVersion, fence, combination)
		}
		if err := s.qualifyProductVariantSourceMutationHead(ctx, row, current, intent, fence); err != nil {
			return false, err
		}
		if combination {
			return s.compareProductVariantSourceCombination(ctx, row, candidate, expectedVersion, fence, replacement)
		}
		if firstSKU {
			return s.compareProductVariantSourceFirstSKU(ctx, row, candidate, expectedVersion, fence)
		}
		return s.compareProductVariantSourcePublication(ctx, row, candidate, expectedVersion, fence)
	})
}

func (s *scyllaDatastore) compareProductVariantSourcePublication(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if row == nil || candidate == nil {
		return false, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return false, err
	}
	if current.SKU == "" && candidate.SKU != "" {
		return false, datastore.ErrProjectionNotReady
	}
	next, intent, err := datastore.PrepareProductVariantMutationCommit(current, candidate, expectedVersion, fence)
	if err != nil {
		return false, err
	}
	if intent.Kind != datastore.ProductVariantMutationUpdate {
		return false, datastore.ErrProjectionNotReady
	}
	return s.compareProductVariantAuthoredSource(ctx, row, next, productVariantSelectionFactsChanged(current.Spec, next.Spec), row.CombinationHash)
}

func productVariantSelectionFactsChanged(previous, next json.RawMessage) bool {
	if bytes.Equal(previous, next) {
		return false
	}
	encode := func(spec json.RawMessage) ([]byte, error) {
		var pairs []catalog.ProductOptionKeyPair
		if len(spec) != 0 {
			var err error
			pairs, err = catalog.DecodeProductVariantOptionKeyPairs(spec)
			if err != nil {
				return nil, err
			}
		}
		canonical, err := catalog.EncodeProductVariantOptions(pairs)
		if err != nil {
			return nil, err
		}
		return canonical.Bytes, nil
	}
	before, beforeErr := encode(previous)
	after, afterErr := encode(next)
	return beforeErr != nil || afterErr != nil || !bytes.Equal(before, after)
}

// Namespace/repository, current-parent and Translation guards remain the caller's
// responsibility. This slice proves exact claim/head ownership and source fencing.
func (s *scyllaDatastore) compareProductVariantSourceFirstSKU(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string) (bool, error) {
	next, err := s.prepareProductVariantSourceFirstSKU(ctx, row, candidate, expectedVersion, fence)
	if err != nil {
		return false, err
	}
	return s.compareProductVariantAuthoredSource(ctx, row, next, true, row.CombinationHash)
}

func (s *scyllaDatastore) prepareProductVariantSourceFirstSKU(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if row == nil || candidate == nil || candidate.SKU == "" {
		return nil, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return nil, err
	}
	identity := datastore.ProductVariantIdentity{Namespace: candidate.Namespace, Name: candidate.Name, UID: candidate.UID}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return nil, err
	}
	mutation, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, err
	}
	value, err := provisionalProductVariantSKUClaim(mutation, fence)
	if err != nil {
		return nil, err
	}
	if value == "" {
		return nil, datastore.ErrProjectionNotReady
	}
	if value != candidate.SKU || current.SKU != "" {
		return nil, datastore.ErrConflict
	}
	if mutation.ParentUID == "" {
		boundUID, err := datastore.ProductVariantBoundProductUID(current.OwnerReferences)
		if err != nil {
			return nil, err
		}
		if boundUID != "" {
			return nil, datastore.ErrProjectionNotReady
		}
		if err := datastore.RequireUnresolvedProductVariantStatus(current); err != nil {
			return nil, err
		}
		claim, err := s.readProductVariantSKUClaimEvidence(ctx, row.NamespaceUID.String(), value)
		if err != nil {
			return nil, err
		}
		next, _, err := datastore.PrepareProductVariantMutationCommitWithSKUClaim(current, candidate, expectedVersion, fence, *claim)
		return next, err
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: row.NamespaceUID.String(), ProductUID: mutation.ParentUID}
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, mutation.ParentEpoch, mutation.OperationID)
	if err != nil {
		return nil, err
	}
	if intent.VariantWriteFence != fence || !reflect.DeepEqual(intent.Mutation, mutation) {
		return nil, datastore.ErrConflict
	}
	if !intent.WasBlocking {
		return nil, datastore.ErrProjectionNotReady
	}
	claim, err := s.readProductVariantSKUClaimEvidence(ctx, key.NamespaceUID, value)
	if err != nil {
		return nil, err
	}
	next, _, err := datastore.PrepareProductVariantMutationCommitWithSKUClaim(current, candidate, expectedVersion, fence, *claim)
	if err != nil {
		return nil, err
	}
	closed := *next
	closed.WriteFence, closed.MutationIntent = fence+"/preflight", nil
	proof := *head
	if err := datastore.FinishProductVariantRelation(&proof, key, mutation.ParentEpoch, mutation.OperationID, &closed, true); err != nil {
		return nil, err
	}
	return next, nil
}

// Complete Namespace/Repository/Translation guard ownership remains the caller's
// responsibility. Publication retains the source token and both pending claims.
func (s *scyllaDatastore) compareProductVariantSourceFirstCombination(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string) (bool, error) {
	return s.compareProductVariantSourceCombination(ctx, row, candidate, expectedVersion, fence, false)
}

func (s *scyllaDatastore) compareProductVariantSourceCombination(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string, replacement bool) (bool, error) {
	next, hash, err := s.prepareProductVariantSourceCombination(ctx, row, candidate, expectedVersion, fence, replacement)
	if err != nil {
		return false, err
	}
	return s.compareProductVariantAuthoredSource(ctx, row, next, true, hash)
}

func (s *scyllaDatastore) prepareProductVariantSourceCombination(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string, replacement bool) (*datastore.ProductVariant, *string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if row == nil || candidate == nil {
		return nil, nil, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return nil, nil, err
	}
	identity := datastore.ProductVariantIdentity{Namespace: candidate.Namespace, Name: candidate.Name, UID: candidate.UID}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return nil, nil, err
	}
	mutation, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, nil, err
	}
	if mutation.Kind != datastore.ProductVariantMutationUpdate || mutation.ParentUID == "" ||
		(!replacement && len(mutation.OldClaimKeys) != 0) {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: row.NamespaceUID.String(), ProductUID: mutation.ParentUID}
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, mutation.ParentEpoch, mutation.OperationID)
	if err != nil {
		return nil, nil, err
	}
	if intent.VariantWriteFence != fence || !reflect.DeepEqual(intent.Mutation, mutation) {
		return nil, nil, datastore.ErrConflict
	}
	if !intent.WasBlocking {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	parent, err := s.readProductVariantRelationParentOptions(ctx, current.Namespace, current.ProductRefName, key, intent.ParentResourceVersion)
	if err != nil {
		return nil, nil, err
	}
	parent.RelationEpoch = mutation.ParentEpoch
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(candidate.Spec)
	if err != nil {
		return nil, nil, datastore.ErrInvalidArgument
	}
	canonical, _, err := catalog.ResolveProductVariantOptionKeys(parent.Options, selected)
	if err != nil {
		return nil, nil, datastore.ErrConflict
	}
	if canonical == nil {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	held, err := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, canonical.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, nil, err
	}
	claim := datastore.ProductVariantCombinationClaimEvidence{
		NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: canonical.Hash, CanonicalBytes: held.CanonicalBytes,
		VariantUID: held.Owner.VariantUID, CreationTimestamp: held.Owner.CreationTimestamp,
		OperationID: held.Owner.OperationID, WriteFence: held.Owner.WriteFence,
	}
	var sku *datastore.ProductVariantSKUClaimEvidence
	if current.SKU == "" && candidate.SKU != "" {
		sku, err = s.readProductVariantSKUClaimEvidence(ctx, key.NamespaceUID, candidate.SKU)
		if err != nil {
			return nil, nil, err
		}
	}
	previous, err := catalog.DecodeProductVariantOptionKeyPairs(current.Spec)
	if err != nil {
		return nil, nil, datastore.ErrRepairRequired
	}
	var next *datastore.ProductVariant
	if replacement {
		if row.CombinationHash == nil || *row.CombinationHash == "" {
			return nil, nil, datastore.ErrProjectionNotReady
		}
		old, readErr := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, *row.CombinationHash)
		if errors.Is(readErr, datastore.ErrNotFound) {
			return nil, nil, datastore.ErrProjectionNotReady
		}
		if readErr != nil {
			return nil, nil, readErr
		}
		assigned := datastore.ProductVariantCombinationAssignmentEvidence{
			Claim: datastore.ProductVariantCombinationClaimEvidence{
				NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: *row.CombinationHash, CanonicalBytes: old.CanonicalBytes,
				VariantUID: old.Owner.VariantUID, CreationTimestamp: old.Owner.CreationTimestamp,
				OperationID: old.Owner.OperationID, WriteFence: old.Owner.WriteFence,
			},
			ResourceVersion: current.ResourceVersion, OperationID: mutation.OperationID, WriteFence: fence, SourceAssigned: true,
		}
		next, _, err = datastore.PrepareProductVariantReplacementCombinationCommit(current, candidate, expectedVersion, fence, *parent, assigned, claim, sku)
	} else if len(previous) == 0 {
		next, _, err = datastore.PrepareProductVariantFirstCombinationCommit(current, candidate, expectedVersion, fence, *parent, claim, sku)
	} else {
		if row.CombinationHash == nil || *row.CombinationHash != "" {
			return nil, nil, datastore.ErrProjectionNotReady
		}
		old, encodeErr := catalog.EncodeProductVariantOptions(previous)
		if encodeErr != nil {
			return nil, nil, datastore.ErrRepairRequired
		}
		if old.Hash == canonical.Hash {
			proof := datastore.ProductVariantCombinationUnassignedSourceEvidence{
				NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: old.Hash, VariantUID: current.UID,
				ResourceVersion: current.ResourceVersion, OperationID: mutation.OperationID, WriteFence: fence,
				CreationTimestamp: current.CreationTimestamp, SourceUnassigned: true,
			}
			next, _, err = datastore.PrepareProductVariantSelectionAssignmentCommit(current, candidate, expectedVersion, fence, *parent, proof, claim, sku)
		} else {
			_, readErr := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, old.Hash)
			if readErr == nil {
				return nil, nil, datastore.ErrRepairRequired
			}
			if !errors.Is(readErr, datastore.ErrNotFound) {
				return nil, nil, readErr
			}
			absent := datastore.ProductVariantCombinationAbsenceEvidence{
				NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: old.Hash, VariantUID: current.UID,
				ResourceVersion: current.ResourceVersion, OperationID: mutation.OperationID, WriteFence: fence,
				CreationTimestamp: current.CreationTimestamp, SourceUnassigned: true,
			}
			next, _, err = datastore.PrepareProductVariantUnassignedCombinationCommit(current, candidate, expectedVersion, fence, *parent, absent, claim, sku)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	closed := *next
	closed.WriteFence, closed.MutationIntent = fence+"/preflight", nil
	proof := *head
	if err := datastore.FinishProductVariantRelation(&proof, key, mutation.ParentEpoch, mutation.OperationID, &closed, true); err != nil {
		return nil, nil, err
	}
	actual, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	if !reflect.DeepEqual(actual, head) {
		return nil, nil, datastore.ErrConflict
	}
	return next, &canonical.Hash, nil
}

func (s *scyllaDatastore) compareProductVariantAuthoredSource(ctx context.Context, row *productVariantSourceRow, next *datastore.ProductVariant, pinProtected bool, combinationHash *string) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	authored := toProductVariantRow(next)
	statement := `UPDATE product_variants_by_key
		SET resource_version=?,generation=?,revision=?,update_timestamp=?,update_actor=?,labels=?,annotations=?,
		sku=?,source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,combination_hash=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=? AND deletion_timestamp=? AND combination_hash=?`
	values := []any{
		authored.ResourceVersion, authored.Generation, authored.Revision, authored.UpdateTimestamp, authored.UpdateActor,
		authored.Labels, authored.Annotations, authored.SKU, authored.SourcePath, authored.GitCommitSHA, authored.GitRef,
		authored.Spec, authored.Body, combinationHash, row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, row.DeletionTimestamp, row.CombinationHash,
	}
	if pinProtected {
		owners, status, unchanged, err := s.readProductVariantSourceProtected(ctx, row)
		if err != nil {
			return false, err
		}
		if !unchanged {
			return false, nil
		}
		statement += " AND owner_references=? AND status=?"
		values = append(values, owners, status)
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(statement, values...).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: compare ProductVariant source publication: %w", err)
	}
	return applied, nil
}

// The caller must hold current parent/claim/Translation guards. This source-side
// CAS is not cross-partition acquisition and retains the pending token.
func (s *scyllaDatastore) compareProductVariantSourceAttachment(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, parent *datastore.Product, expectedVersion, fence string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if row == nil || candidate == nil || parent == nil {
		return false, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return false, err
	}
	mutation, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return false, err
	}
	if len(mutation.NewClaimKeys) != 0 {
		return s.compareProductVariantSourceCombinationAttachment(ctx, row, candidate, expectedVersion, fence)
	}
	if len(current.Spec) != 0 {
		selected, err := catalog.DecodeProductVariantOptionKeyPairs(current.Spec)
		if err != nil {
			return false, datastore.ErrRepairRequired
		}
		if len(selected) != 0 {
			return s.compareProductVariantSourceOptionAttachment(ctx, row, candidate, expectedVersion, fence, false)
		}
	}
	next, err := datastore.PrepareProductVariantAttachment(current, candidate, parent, expectedVersion, fence)
	if err != nil {
		return false, err
	}
	return s.compareProductVariantPreparedAttachment(ctx, row, next, parent.UID, "")
}

func (s *scyllaDatastore) compareProductVariantSourceCombinationAttachment(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string) (bool, error) {
	return s.compareProductVariantSourceOptionAttachment(ctx, row, candidate, expectedVersion, fence, true)
}

func (s *scyllaDatastore) compareProductVariantSourceOptionAttachment(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string, withCombination bool) (bool, error) {
	next, assignment, err := s.prepareProductVariantSourceOptionAttachment(ctx, row, candidate, expectedVersion, fence, withCombination)
	if err != nil {
		return false, err
	}
	parentUID, err := datastore.ProductVariantBoundProductUID(next.OwnerReferences)
	if err != nil {
		return false, err
	}
	return s.compareProductVariantPreparedAttachment(ctx, row, next, parentUID, assignment)
}

func (s *scyllaDatastore) prepareProductVariantSourceOptionAttachment(ctx context.Context, row *productVariantSourceRow, candidate *datastore.ProductVariant, expectedVersion, fence string, withCombination bool) (*datastore.ProductVariant, string, error) {
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if row == nil || candidate == nil {
		return nil, "", datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return nil, "", err
	}
	identity := datastore.ProductVariantIdentity{Namespace: candidate.Namespace, Name: candidate.Name, UID: candidate.UID}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return nil, "", err
	}
	mutation, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, "", err
	}
	if mutation.Kind != datastore.ProductVariantMutationAttach || mutation.ParentUID == "" || len(mutation.OldClaimKeys) != 0 ||
		(!withCombination && len(mutation.NewClaimKeys) != 0) {
		return nil, "", datastore.ErrProjectionNotReady
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: row.NamespaceUID.String(), ProductUID: mutation.ParentUID}
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, "", err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, mutation.ParentEpoch, mutation.OperationID)
	if err != nil {
		return nil, "", err
	}
	if intent.VariantWriteFence != fence || !reflect.DeepEqual(intent.Mutation, mutation) {
		return nil, "", datastore.ErrConflict
	}
	if intent.WasBlocking || intent.BlockingDelta != 1 {
		return nil, "", datastore.ErrProjectionNotReady
	}
	parent, err := s.readProductVariantRelationParentOptions(ctx, current.Namespace, current.ProductRefName, key, intent.ParentResourceVersion)
	if err != nil {
		return nil, "", err
	}
	parent.RelationEpoch = mutation.ParentEpoch
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(current.Spec)
	if err != nil {
		return nil, "", datastore.ErrRepairRequired
	}
	canonical, _, err := catalog.ResolveProductVariantOptionKeys(parent.Options, selected)
	var claim datastore.ProductVariantCombinationClaimEvidence
	if withCombination {
		if err != nil {
			return nil, "", datastore.ErrConflict
		}
		if canonical == nil {
			return nil, "", datastore.ErrProjectionNotReady
		}
		held, err := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, canonical.Hash)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, "", datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, "", err
		}
		claim = datastore.ProductVariantCombinationClaimEvidence{
			NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: canonical.Hash, CanonicalBytes: held.CanonicalBytes,
			VariantUID: held.Owner.VariantUID, CreationTimestamp: held.Owner.CreationTimestamp,
			OperationID: held.Owner.OperationID, WriteFence: held.Owner.WriteFence,
		}
	} else if err == nil && canonical != nil {
		return nil, "", datastore.ErrProjectionNotReady
	}
	if current.SKU != "" {
		sku, err := s.readProductVariantSKUClaimEvidence(ctx, key.NamespaceUID, current.SKU)
		if err != nil {
			return nil, "", err
		}
		if sku.VariantUID != current.UID || !sku.CreationTimestamp.Equal(current.CreationTimestamp) {
			return nil, "", datastore.ErrConflict
		}
	}
	var next *datastore.ProductVariant
	if withCombination {
		next, err = datastore.PrepareProductVariantAttachmentWithCombination(current, candidate, *parent, claim, expectedVersion, fence)
	} else {
		next, err = datastore.PrepareProductVariantAttachment(current, candidate, parent.Parent, expectedVersion, fence)
	}
	if err != nil {
		return nil, "", err
	}
	closed := *next
	closed.WriteFence, closed.MutationIntent = fence+"/preflight", nil
	proof := *head
	if err := datastore.FinishProductVariantRelation(&proof, key, mutation.ParentEpoch, mutation.OperationID, &closed, true); err != nil {
		return nil, "", err
	}
	actual, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, "", err
	}
	if !reflect.DeepEqual(actual, head) {
		return nil, "", datastore.ErrConflict
	}
	assignment := ""
	if withCombination {
		assignment = canonical.Hash
	}
	return next, assignment, nil
}

func (s *scyllaDatastore) compareProductVariantPreparedAttachment(ctx context.Context, row *productVariantSourceRow, next *datastore.ProductVariant, parentUID, combinationHash string) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	if row.ParentUIDBucket != nil {
		return false, datastore.ErrRepairRequired
	}
	owners, status, matched, err := s.readProductVariantSourceProtected(ctx, row)
	if err != nil || !matched {
		return false, err
	}
	authoredPredicate, authoredValues, matched, err := s.readProductVariantSourceClosureFacts(ctx, row)
	if err != nil || !matched {
		return false, err
	}
	bucket := variantDiscoveryBucket(datastore.ProductVariantCursorScope{
		Kind: "product-uid", Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String(), Parent: parentUID,
	}, row.UID)
	query := `UPDATE product_variants_by_key
		SET resource_version=?,owner_references=?,parent_uid_bucket=?,combination_hash=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=? AND deletion_timestamp=?
		AND owner_references=? AND status=? AND parent_uid_bucket=? AND combination_hash=? AND finalizers=?`
	values := []any{
		next.ResourceVersion, string(next.OwnerReferences), bucket, combinationHash, row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, row.DeletionTimestamp,
		owners, status, row.ParentUIDBucket, row.CombinationHash, row.Finalizers,
	}
	query += authoredPredicate
	values = append(values, authoredValues...)
	if err := s.mutations.injector.Inject("publish-variant-attachment-source", failureBefore); err != nil {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(query, values...).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: compare ProductVariant source attachment: %w", err)
	}
	return applied, nil
}

func (s *scyllaDatastore) readProductVariantSourceProtected(ctx context.Context, row *productVariantSourceRow) (*string, *string, bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, nil, false, err
	}
	defer release()
	var owners, status *string
	err = s.session.Session.Query(`SELECT owner_references,status FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, row.Namespace, row.CreationTimestamp, row.UID).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&owners, &status)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil, false, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("scylla: read ProductVariant protected metadata: %w", err)
	}
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	if text(owners) != row.OwnerReferences || text(status) != row.Status {
		return nil, nil, false, nil
	}
	return owners, status, true, nil
}

type productVariantSourceDiscovery struct {
	Namespace, Global, ParentName, ParentUID, Pending *string
}

func productVariantExpectedSourceDiscovery(row *productVariantSourceRow, productName, productUID string) productVariantSourceDiscovery {
	scope := datastore.ProductVariantCursorScope{Kind: "metadata", Namespace: row.Namespace, NamespaceUID: row.NamespaceUID.String()}
	namespace := variantDiscoveryBucket(scope, row.UID)
	global := variantDiscoveryBucket(datastore.ProductVariantCursorScope{Kind: "metadata"}, row.UID)
	scope.Kind, scope.Parent = "parent-name", productName
	parentName := variantDiscoveryBucket(scope, row.UID)
	result := productVariantSourceDiscovery{Namespace: &namespace, Global: &global, ParentName: &parentName}
	if productUID != "" {
		scope.Kind, scope.Parent = "product-uid", productUID
		parentUID := variantDiscoveryBucket(scope, row.UID)
		result.ParentUID = &parentUID
	}
	return result
}

func (d productVariantSourceDiscovery) matches(row *productVariantSourceRow) bool {
	return reflect.DeepEqual(d, productVariantSourceDiscovery{
		Namespace: row.NamespaceBucket, Global: row.GlobalBucket, ParentName: row.ParentNameBucket, ParentUID: row.ParentUIDBucket,
		Pending: row.PendingBucket,
	})
}

// Callers qualify lifecycle ownership; this CAS changes only derived discovery.
func (s *scyllaDatastore) compareProductVariantSourceDiscovery(ctx context.Context, row *productVariantSourceRow,
	discovery productVariantSourceDiscovery, step string, guard func() error) error {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return err
	}
	defer release()
	owners, status, matched, err := s.readProductVariantSourceProtected(ctx, row)
	if err != nil {
		return err
	}
	if !matched {
		return datastore.ErrConflict
	}
	var sku, kind, apiVersion *string
	err = s.session.Session.Query(`SELECT sku,kind,api_version FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, row.Namespace, row.CreationTimestamp, row.UID).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&sku, &kind, &apiVersion)
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrConflict
	}
	if err != nil {
		return fmt.Errorf("scylla: read ProductVariant discovery source proof: %w", err)
	}
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	if text(sku) != row.SKU || text(kind) != row.Kind || text(apiVersion) != row.APIVersion {
		return datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	if guard != nil {
		if err := guard(); err != nil {
			return err
		}
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(`UPDATE product_variants_by_key
		SET namespace_bucket=?,global_bucket=?,parent_name_bucket=?,parent_uid_bucket=?,pending_bucket=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=? AND deletion_timestamp=?
		AND owner_references=? AND status=? AND finalizers=? AND spec=? AND product_ref_name=? AND combination_hash=?
		AND repository_id=? AND sku=? AND kind=? AND api_version=?
		AND namespace_bucket=? AND global_bucket=? AND parent_name_bucket=? AND parent_uid_bucket=?`,
		discovery.Namespace, discovery.Global, discovery.ParentName, discovery.ParentUID, discovery.Pending, row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, row.DeletionTimestamp,
		owners, status, row.Finalizers, row.Spec, row.ProductRefName, row.CombinationHash, row.RepositoryID, sku, kind, apiVersion,
		row.NamespaceBucket, row.GlobalBucket, row.ParentNameBucket, row.ParentUIDBucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: repair ProductVariant source discovery: %w", err)
	}
	if !applied {
		return datastore.ErrConflict
	}
	return s.mutations.injector.Inject(step, failureAfter)
}

// This grant arbitrates one source CAS, not the full domain/target-head operation.
func (s *scyllaDatastore) compareProductVariantSourceStatusWithTranslation(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch, fence string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, _, changed, err := s.prepareProductVariantSourceStatus(ctx, row, identity, patch, fence)
	if err != nil || !changed {
		return false, err
	}
	previous := row.TranslationSourceIdentity
	mutation := translationTargetMutation{
		Namespace: row.Namespace, Kind: "ProductVariant", Name: row.Name, APIVersion: row.APIVersion,
		UID: row.UID.String(), CreationTimestamp: row.CreationTimestamp, PreviousIdentity: &previous,
		NextIdentity: previous, CancellationToken: fence, VariantAuthority: true,
	}
	return s.executeTranslationTargetCAS(ctx, mutation, func() (bool, error) {
		return s.compareProductVariantSourceStatus(ctx, row, identity, patch, fence)
	})
}

// Domain/target material guards remain the caller's responsibility.
func (s *scyllaDatastore) compareProductVariantSourceStatus(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch, fence string) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	current, _, changed, err := s.prepareProductVariantSourceStatus(ctx, row, identity, patch, fence)
	if err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	owners, status, matched, err := s.readProductVariantSourceProtected(ctx, row)
	if err != nil || !matched {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(`UPDATE product_variants_by_key SET resource_version=?,status=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=? AND deletion_timestamp=?
		AND owner_references=? AND status=? AND combination_hash=?`,
		current.ResourceVersion, string(current.Status), row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, row.DeletionTimestamp, owners, status, row.CombinationHash).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: compare ProductVariant source status: %w", err)
	}
	return applied, nil
}

func (s *scyllaDatastore) prepareProductVariantSourceStatus(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch, fence string) (*datastore.ProductVariant, datastore.ProductVariantMutationIntent, bool, error) {
	var mutation datastore.ProductVariantMutationIntent
	if err := ctx.Err(); err != nil {
		return nil, mutation, false, err
	}
	if patch.Parent == nil {
		current, mutation, changed, err := prepareProductVariantSourceStatus(row, identity, patch, fence)
		if err == nil {
			err = s.qualifyProductVariantSourceMutationHead(ctx, row, current, mutation, fence)
		}
		return current, mutation, changed, err
	}
	if row == nil {
		return nil, mutation, false, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return nil, mutation, false, err
	}
	if err := datastore.CheckProductVariantMutation(current, identity, patch.ResourceVersion, fence); err != nil {
		return nil, mutation, false, err
	}
	mutation, err = datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, mutation, false, err
	}
	if mutation.Kind != datastore.ProductVariantMutationStatus || mutation.CandidateDigest == "" ||
		len(mutation.OldClaimKeys) != 0 || len(mutation.NewClaimKeys) != 0 || current.DeletionTimestamp != nil {
		return nil, mutation, false, datastore.ErrProjectionNotReady
	}
	patch, err = s.qualifyProductVariantSourceParentStatus(ctx, row, current, mutation, patch)
	if err != nil {
		return nil, mutation, false, err
	}
	changed, err := datastore.ApplyProductVariantStatusPatch(current, identity, patch)
	if err != nil || !changed {
		return current, mutation, false, err
	}
	digest, err := datastore.ProductVariantStatusMutationDigest(current)
	if err != nil {
		return nil, mutation, false, err
	}
	if current.ResourceVersion != mutation.NextResourceVersion || digest != mutation.CandidateDigest {
		return nil, mutation, false, datastore.ErrConflict
	}
	return current, mutation, true, nil
}

func (s *scyllaDatastore) qualifyProductVariantSourceParentStatus(ctx context.Context, row *productVariantSourceRow, current *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent, patch datastore.ProductVariantStatusPatch) (datastore.ProductVariantStatusPatch, error) {
	if mutation.ParentUID == "" {
		return patch, datastore.ErrProjectionNotReady
	}
	if current.APIVersion != "catalog.gitstore.dev/v1beta1" || current.Kind != "ProductVariant" {
		return patch, datastore.ErrRepairRequired
	}
	if err := validateProductVariantMutationBinding(current, mutation); err != nil {
		return patch, err
	}
	if _, err := s.readProductVariantParentReadUID(ctx, row); err != nil {
		return patch, err
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: row.NamespaceUID.String(), ProductUID: mutation.ParentUID}
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return patch, err
	}
	relation, err := datastore.DecodeProductVariantRelationIntent(head, key, mutation.ParentEpoch, mutation.OperationID)
	if err != nil {
		return patch, err
	}
	if !reflect.DeepEqual(relation.Mutation, mutation) || relation.VariantWriteFence == "" || relation.ParentTerminating ||
		!relation.WasBlocking || relation.BlockingDelta != 0 || head.BlockingCount == 0 ||
		head.CoveragePhase != datastore.ProductVariantRelationServing || head.CoverageEpoch == "" || head.Epoch == math.MaxInt64 {
		return patch, datastore.ErrProjectionNotReady
	}
	if len(current.MutationIntent) != 0 {
		actual, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
		if err != nil || !reflect.DeepEqual(actual, mutation) || current.WriteFence != relation.VariantWriteFence {
			return patch, datastore.ErrConflict
		}
	} else if current.WriteFence == "" || current.WriteFence == relation.VariantWriteFence {
		return patch, datastore.ErrRepairRequired
	}
	parent, err := s.readProductVariantRelationParentImage(ctx, current.Namespace, current.ProductRefName, key, relation.ParentResourceVersion, false, true)
	if err != nil {
		return patch, err
	}
	facts := datastore.ProductVariantParentStatusEvidence{Parent: parent, AssignmentHash: row.CombinationHash}
	if row.CombinationHash != nil && *row.CombinationHash != "" {
		claim, err := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, *row.CombinationHash)
		if err != nil {
			return patch, err
		}
		facts.Combination = &datastore.ProductVariantCombinationClaimEvidence{
			NamespaceUID: key.NamespaceUID, ProductUID: key.ProductUID, Hash: *row.CombinationHash,
			VariantUID: claim.Owner.VariantUID, CreationTimestamp: claim.Owner.CreationTimestamp,
			OperationID: claim.Owner.OperationID, WriteFence: claim.Owner.WriteFence, CanonicalBytes: claim.CanonicalBytes,
		}
	}
	if current.SKU != "" {
		claim, err := s.readProductVariantSKUClaimEvidence(ctx, key.NamespaceUID, current.SKU)
		if err != nil {
			return patch, err
		}
		if claim.VariantUID != current.UID || !scyllaTimestampEqual(claim.CreationTimestamp, current.CreationTimestamp) {
			return patch, datastore.ErrConflict
		}
	}
	// This owned reservation excludes parent changes until settlement. Bind
	// evidence to its exact completion epoch, not the transient pending epoch.
	completed := *head
	completed.Epoch++
	completed.Phase, completed.OperationID, completed.Intent = datastore.ProductVariantRelationStable, "", nil
	facts.Head = &completed
	source := *current
	source.MutationIntent = nil
	return datastore.QualifyProductVariantParentStatus(&source, patch, facts)
}

func prepareProductVariantSourceStatus(row *productVariantSourceRow, identity datastore.ProductVariantIdentity, patch datastore.ProductVariantStatusPatch, fence string) (*datastore.ProductVariant, datastore.ProductVariantMutationIntent, bool, error) {
	var mutation datastore.ProductVariantMutationIntent
	if row == nil {
		return nil, mutation, false, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return nil, mutation, false, err
	}
	if err := datastore.CheckProductVariantMutation(current, identity, patch.ResourceVersion, fence); err != nil {
		return nil, mutation, false, err
	}
	mutation, err = datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, mutation, false, err
	}
	if mutation.Kind != datastore.ProductVariantMutationStatus || mutation.CandidateDigest == "" ||
		len(mutation.OldClaimKeys) != 0 || len(mutation.NewClaimKeys) != 0 || patch.Parent != nil || current.DeletionTimestamp != nil {
		return nil, mutation, false, datastore.ErrProjectionNotReady
	}
	if err := validateProductVariantMutationBinding(current, mutation); err != nil {
		return nil, mutation, false, err
	}
	changed, err := datastore.ApplyProductVariantStatusPatch(current, identity, patch)
	if err != nil || !changed {
		return current, mutation, false, err
	}
	if err := datastore.RequireUnresolvedProductVariantStatus(current); err != nil {
		return nil, mutation, false, err
	}
	if current.ResourceVersion != mutation.NextResourceVersion {
		return nil, mutation, false, datastore.ErrConflict
	}
	digest, err := datastore.ProductVariantStatusMutationDigest(current)
	if err != nil {
		return nil, mutation, false, err
	}
	if digest != mutation.CandidateDigest {
		return nil, mutation, false, datastore.ErrConflict
	}
	return current, mutation, true, nil
}

func (s *scyllaDatastore) compareProductVariantSourceTerminationWithTranslation(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, expectedVersion, fence string, at time.Time) (bool, error) {
	_, changed, err := s.prepareProductVariantSourceTermination(ctx, row, identity, expectedVersion, fence, at)
	if err != nil || !changed {
		return false, err
	}
	previous := row.TranslationSourceIdentity
	mutation := translationTargetMutation{
		Namespace: row.Namespace, Kind: "ProductVariant", Name: row.Name, APIVersion: row.APIVersion,
		UID: row.UID.String(), CreationTimestamp: row.CreationTimestamp, PreviousIdentity: &previous,
		NextIdentity: previous, CancellationToken: fence, VariantAuthority: true,
	}
	return s.executeTranslationTargetCAS(ctx, mutation, func() (bool, error) {
		return s.compareProductVariantSourceTermination(ctx, row, identity, expectedVersion, fence, at)
	})
}

func (s *scyllaDatastore) prepareProductVariantSourceTermination(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, expectedVersion, fence string, at time.Time) (*datastore.ProductVariant, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if row == nil {
		return nil, false, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return nil, false, err
	}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return nil, false, err
	}
	mutation, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, false, err
	}
	if mutation.Kind != datastore.ProductVariantMutationTerminate {
		return nil, false, datastore.ErrProjectionNotReady
	}
	if len(mutation.OldClaimKeys) != 0 || len(mutation.NewClaimKeys) != 0 {
		return nil, false, datastore.ErrProjectionNotReady
	}
	if err := s.qualifyProductVariantSourceMutationHead(ctx, row, current, mutation, fence); err != nil {
		return nil, false, err
	}
	if mutation.ParentUID == "" {
		if err := datastore.RequireUnresolvedProductVariantStatus(current); err != nil {
			return nil, false, err
		}
	}
	changed, err := datastore.ApplyProductVariantTermination(current, identity, expectedVersion, at)
	if err != nil || !changed {
		return current, false, err
	}
	if current.ResourceVersion != mutation.NextResourceVersion {
		return nil, false, datastore.ErrConflict
	}
	return current, true, nil
}

// Namespace/repository and Translation guards remain the caller's responsibility.
// Visible termination retains claims, discovery, ownership and the pending token.
func (s *scyllaDatastore) compareProductVariantSourceTermination(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, expectedVersion, fence string, at time.Time) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	current, changed, err := s.prepareProductVariantSourceTermination(ctx, row, identity, expectedVersion, fence, at)
	if err != nil || !changed {
		return false, err
	}
	owners, status, matched, err := s.readProductVariantSourceProtected(ctx, row)
	if err != nil || !matched {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(`UPDATE product_variants_by_key
		SET resource_version=?,deletion_timestamp=?,finalizers=?,status=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=? AND deletion_timestamp=?
		AND owner_references=? AND status=? AND finalizers=?`,
		current.ResourceVersion, current.DeletionTimestamp, current.Finalizers, string(current.Status),
		row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, row.DeletionTimestamp,
		owners, status, row.Finalizers).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: compare ProductVariant source termination: %w", err)
	}
	return applied, nil
}

func (s *scyllaDatastore) qualifyProductVariantSourceMutationHead(ctx context.Context, row *productVariantSourceRow, current *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent, fence string) error {
	if err := validateProductVariantMutationBinding(current, mutation); err != nil {
		return err
	}
	if mutation.ParentUID != "" {
		key := datastore.ProductVariantRelationKey{NamespaceUID: row.NamespaceUID.String(), ProductUID: mutation.ParentUID}
		head, _, err := s.readProductVariantRelationHead(ctx, key)
		if err != nil {
			return err
		}
		relation, err := datastore.DecodeProductVariantRelationIntent(head, key, mutation.ParentEpoch, mutation.OperationID)
		if err != nil {
			return err
		}
		if relation.VariantWriteFence != fence || !reflect.DeepEqual(relation.Mutation, mutation) {
			return datastore.ErrConflict
		}
		delta, wasBlocking := int64(0), true
		switch mutation.Kind {
		case datastore.ProductVariantMutationRemove:
			delta = -1
		case datastore.ProductVariantMutationAttach:
			delta, wasBlocking = 1, false
		}
		if relation.WasBlocking != wasBlocking || relation.BlockingDelta != delta {
			return datastore.ErrProjectionNotReady
		}
	}
	return nil
}

func validateProductVariantMutationBinding(current *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent) error {
	return validateProductVariantProductBinding(current, mutation.ParentUID)
}

func validateProductVariantProductBinding(current *datastore.ProductVariant, parentUID string) error {
	return datastore.ValidateProductVariantProductBinding(current, parentUID)
}

func validateProductVariantStatusCompletion(source *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent) error {
	if source == nil || source.DeletionTimestamp != nil || source.ResourceVersion != mutation.NextResourceVersion {
		return datastore.ErrRepairRequired
	}
	if err := validateProductVariantMutationBinding(source, mutation); err != nil {
		return err
	}
	if mutation.ParentUID == "" {
		if err := datastore.RequireUnresolvedProductVariantStatus(source); err != nil {
			return datastore.ErrRepairRequired
		}
	}
	digest, err := datastore.ProductVariantStatusMutationDigest(source)
	if err != nil || digest != mutation.CandidateDigest {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) validateProductVariantSourceStatusCompletion(ctx context.Context, row *productVariantSourceRow, source *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent) error {
	if err := validateProductVariantStatusCompletion(source, mutation); err != nil {
		return err
	}
	if datastore.RequireUnresolvedProductVariantStatus(source) == nil {
		return nil
	}
	var status catalog.ProductVariantStatus
	if json.Unmarshal(source.Status, &status) != nil || status.ParentEvidence == nil {
		return datastore.ErrRepairRequired
	}
	patch, err := s.qualifyProductVariantSourceParentStatus(ctx, row, source, mutation, datastore.ProductVariantStatusPatch{
		ResourceVersion: source.ResourceVersion,
		Parent: &datastore.ProductVariantParentObservation{
			Name: source.ProductRefName, UID: mutation.ParentUID, ResourceVersion: status.ParentEvidence.ParentResourceVersion,
		},
	})
	if err != nil {
		return err
	}
	if !datastore.ProductVariantParentStatusEvidenceMatches(source, patch) {
		return datastore.ErrRepairRequired
	}
	return nil
}

func validateProductVariantTerminationCompletion(source *datastore.ProductVariant, mutation datastore.ProductVariantMutationIntent) error {
	if source == nil || source.DeletionTimestamp == nil || source.ResourceVersion != mutation.NextResourceVersion {
		return datastore.ErrRepairRequired
	}
	proof := *source
	changed, err := datastore.ApplyProductVariantTermination(&proof, mutation.Identity, mutation.NextResourceVersion, *source.DeletionTimestamp)
	if err != nil || changed {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) compareProductVariantSourceRetirementWithTranslation(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, expectedVersion, fence string) (bool, error) {
	current, intent, err := prepareProductVariantSourceRetirement(ctx, row, identity, expectedVersion, fence)
	if err != nil {
		return false, err
	}
	if err := s.qualifyProductVariantSourceMutationHead(ctx, row, current, intent, fence); err != nil {
		return false, err
	}
	previous := row.TranslationSourceIdentity
	mutation := translationTargetMutation{
		Namespace: row.Namespace, Kind: "ProductVariant", Name: row.Name, APIVersion: row.APIVersion,
		UID: row.UID.String(), CreationTimestamp: row.CreationTimestamp, PreviousIdentity: &previous,
		NextIdentity: previous, CancellationToken: fence, VariantAuthority: true,
	}
	// This closes native source discovery, not Translation target material or
	// permanent UID retirement. Recovery must retain the retired authority row.
	return s.executeTranslationTargetCAS(ctx, mutation, func() (bool, error) {
		if err := s.qualifyProductVariantSourceMutationHead(ctx, row, current, intent, fence); err != nil {
			return false, err
		}
		return s.compareProductVariantSourceRetirement(ctx, row, identity, expectedVersion, fence)
	})
}

func prepareProductVariantSourceRetirement(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, expectedVersion, fence string) (*datastore.ProductVariant, datastore.ProductVariantMutationIntent, error) {
	var mutation datastore.ProductVariantMutationIntent
	if err := ctx.Err(); err != nil {
		return nil, mutation, err
	}
	if row == nil {
		return nil, mutation, datastore.ErrInvalidArgument
	}
	current, err := row.source()
	if err != nil {
		return nil, mutation, err
	}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return nil, mutation, err
	}
	mutation, err = datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, mutation, err
	}
	if mutation.Kind != datastore.ProductVariantMutationRemove || current.DeletionTimestamp == nil {
		return nil, mutation, datastore.ErrConflict
	}
	if len(mutation.OldClaimKeys) != 0 || len(mutation.NewClaimKeys) != 0 {
		return nil, mutation, datastore.ErrProjectionNotReady
	}
	for _, finalizer := range current.Finalizers {
		if finalizer != datastore.ProductVariantForegroundDeletionFinalizer {
			return nil, mutation, datastore.ErrConflict
		}
	}
	if err := validateProductVariantMutationBinding(current, mutation); err != nil {
		return nil, mutation, err
	}
	if mutation.ParentUID == "" {
		if err := datastore.RequireUnresolvedProductVariantStatus(current); err != nil {
			return nil, mutation, err
		}
	}
	return current, mutation, nil
}

// Complete parent/dependent/Translation authorization belongs to the caller.
// Retained authority is retirement evidence, not permission to release claims.
func (s *scyllaDatastore) compareProductVariantSourceRetirement(ctx context.Context, row *productVariantSourceRow, identity datastore.ProductVariantIdentity, expectedVersion, fence string) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	if _, _, err := prepareProductVariantSourceRetirement(ctx, row, identity, expectedVersion, fence); err != nil {
		return false, err
	}
	owners, status, matched, err := s.readProductVariantSourceProtected(ctx, row)
	if err != nil || !matched {
		return false, err
	}
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(`UPDATE product_variants_by_key
		SET translation_retired=true,write_fence=?,mutation_intent=null,namespace_bucket=null,global_bucket=null,
		parent_name_bucket=null,parent_uid_bucket=null,pending_bucket=null
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=? AND deletion_timestamp=?
		AND owner_references=? AND status=? AND finalizers=? AND namespace_bucket=? AND global_bucket=?
		AND parent_name_bucket=? AND parent_uid_bucket=?`,
		uuid.NewString(), row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, row.DeletionTimestamp,
		owners, status, row.Finalizers, row.NamespaceBucket, row.GlobalBucket, row.ParentNameBucket, row.ParentUIDBucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: compare ProductVariant source retirement: %w", err)
	}
	return applied, nil
}

func (s *scyllaDatastore) CloseProductVariantUnstartedMutation(ctx context.Context, closure datastore.ProductVariantUnstartedMutationClosure) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 5*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	closeSource, err := s.prepareProductVariantUnstartedSourceClosure(ctx, closure)
	if err != nil {
		return false, err
	}
	return closeSource()
}

func (s *scyllaDatastore) prepareProductVariantUnstartedSourceClosure(ctx context.Context, closure datastore.ProductVariantUnstartedMutationClosure) (func() (bool, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := closure.Validate(); err != nil {
		return nil, err
	}
	row, err := s.readProductVariantSource(ctx, closure.Identity.Namespace, closure.CreationTimestamp, closure.Identity.UID)
	if err != nil {
		return nil, err
	}
	next, err := row.source()
	if err != nil {
		return nil, err
	}
	changed, err := datastore.CloseProductVariantUnstartedMutation(next, closure)
	if err != nil {
		return nil, err
	}
	return func() (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if !changed {
			return false, nil
		}
		applied, err := s.compareProductVariantSourceToken(ctx, row, next, nil)
		if err != nil {
			return false, err
		}
		if !applied {
			return false, datastore.ErrConflict
		}
		return true, nil
	}, nil
}

func (s *scyllaDatastore) compareProductVariantSourceToken(ctx context.Context, row *productVariantSourceRow, next *datastore.ProductVariant, pending *string) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(`UPDATE product_variants_by_key SET write_fence=?,mutation_intent=?,pending_bucket=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=? AND deletion_timestamp=?`,
		next.WriteFence, optionalRelationText(string(next.MutationIntent)), pending,
		row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, row.DeletionTimestamp).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: compare ProductVariant source token: %w", err)
	}
	return applied, nil
}
