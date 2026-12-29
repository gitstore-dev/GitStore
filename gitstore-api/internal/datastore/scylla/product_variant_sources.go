// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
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
	"github.com/gitstore-dev/gitstore/api/internal/diagnostic"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

type productVariantSourceRow struct {
	productVariantRow
	WriteFence      *string `db:"write_fence"`
	MutationIntent  *string `db:"mutation_intent"`
	CombinationHash *string `db:"combination_hash"`
	PendingBucket   *string `db:"pending_bucket"`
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
	operation, err := beginProductVariantSourceRead(ctx, &s.variantOperationBudget)
	if err != nil {
		return nil, err
	}
	defer operation.release()
	if err := operation.childCtx.Err(); err != nil {
		return nil, err
	}
	id, err := uuid.Parse(uid)
	if err != nil || id == uuid.Nil || id.String() != uid || created.IsZero() ||
		namespace == "" || len(namespace) > 253 || !utf8.ValidString(namespace) {
		return nil, datastore.ErrInvalidArgument
	}
	var row productVariantSourceRow
	err = runProductVariantSourceReadQuery(s.log, operation, func() error {
		return s.session.Query(`SELECT * FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			[]string{"namespace", "creation_timestamp", "uid"}).
			WithContext(operation.childCtx).Consistency(gocql.Serial).BindMap(map[string]any{
			"namespace": namespace, "creation_timestamp": created.UTC().Truncate(time.Millisecond), "uid": gocql.UUID(id),
		}).GetRelease(&row)
	})
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, productVariantSourceQueryError(err)
	}
	return &row, nil
}

type productVariantSourceReadOperation struct {
	parentCtx              context.Context
	childCtx               context.Context
	release                func()
	startedAt              time.Time
	parentHasDeadline      bool
	parentDeadline         time.Time
	parentRemainingAtStart time.Duration
	childHasDeadline       bool
	childDeadline          time.Time
}

type productVariantSourceReadDeadlineClass int

const (
	productVariantSourceReadDeadlineAmbiguous productVariantSourceReadDeadlineClass = iota
	productVariantSourceReadDeadlineReadBudget
	productVariantSourceReadDeadlineCaller
)

func beginProductVariantSourceRead(ctx context.Context, budget *datastore.ProductVariantOperationBudget) (productVariantSourceReadOperation, error) {
	operation := productVariantSourceReadOperation{parentCtx: ctx, startedAt: time.Now()}
	operation.parentDeadline, operation.parentHasDeadline = ctx.Deadline()
	if operation.parentHasDeadline {
		operation.parentRemainingAtStart = operation.parentDeadline.Sub(operation.startedAt)
	}
	childCtx, release, err := budget.Begin(ctx, 2*time.Second)
	if err != nil {
		return operation, err
	}
	operation.childCtx, operation.release = childCtx, release
	operation.childDeadline, operation.childHasDeadline = childCtx.Deadline()
	return operation, nil
}

func classifyProductVariantSourceReadDeadline(parentHasDeadline bool, parentDeadline time.Time, parentErr error, childHasDeadline bool, childDeadline time.Time, childErr error) productVariantSourceReadDeadlineClass {
	if !errors.Is(childErr, context.DeadlineExceeded) {
		return productVariantSourceReadDeadlineAmbiguous
	}
	if parentErr == context.DeadlineExceeded && parentHasDeadline && childHasDeadline && childDeadline.Equal(parentDeadline) {
		return productVariantSourceReadDeadlineCaller
	}
	if parentErr != nil {
		return productVariantSourceReadDeadlineAmbiguous
	}
	if childHasDeadline && (!parentHasDeadline || childDeadline.Before(parentDeadline)) {
		return productVariantSourceReadDeadlineReadBudget
	}
	return productVariantSourceReadDeadlineAmbiguous
}

func logProductVariantSourceReadDeadline(logger *zap.Logger, operation productVariantSourceReadOperation, parentErr, childErr error, queryElapsed time.Duration) {
	if classifyProductVariantSourceReadDeadline(operation.parentHasDeadline, operation.parentDeadline, parentErr,
		operation.childHasDeadline, operation.childDeadline, childErr) != productVariantSourceReadDeadlineReadBudget {
		return
	}
	diagnostic.LogProductVariantSourceReadBudget(logger,
		zap.Bool("parent_has_deadline", operation.parentHasDeadline),
		zap.Duration("parent_remaining_at_start", operation.parentRemainingAtStart),
		zap.Duration("read_budget", operation.childDeadline.Sub(operation.startedAt)),
		zap.Duration("query_elapsed", queryElapsed),
	)
}

func runProductVariantSourceReadQuery(logger *zap.Logger, operation productVariantSourceReadOperation, query func() error) error {
	queryStarted := time.Now()
	err := query()
	if errors.Is(err, context.DeadlineExceeded) {
		parentErr := operation.parentCtx.Err()
		childErr := operation.childCtx.Err()
		queryElapsed := time.Since(queryStarted)
		logProductVariantSourceReadDeadline(logger, operation, parentErr, childErr, queryElapsed)
	}
	return err
}

func productVariantSourceQueryError(err error) error {
	return fmt.Errorf("scylla: read ProductVariant source: %w", err)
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
	if err := s.prepareTranslationTargetRetirement(ctx, "ProductVariant", source.Namespace, source.CreationTimestamp, source.UID); err != nil {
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

type productVariantInitialSource struct {
	Row   productVariantSourceRow
	Owner productVariantClaimOwner
}

// PublishProductVariantNamespaceInitialSource consumes the frozen CREATE source
// permission. The namespace owner remains held until every guard is settled.
func (s *scyllaDatastore) PublishProductVariantNamespaceInitialSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if operation.InitialCreate == nil || operation.MutationPermission == nil || operation.SourceClockPermission == nil ||
		operation.TargetPermission == nil || operation.TargetWritePermission == nil {
		return datastore.ErrInvalidArgument
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return err
	}
	operation, err = decodeNamespaceCatalogOwner(raw)
	if err != nil {
		return err
	}
	if err := s.validateProductVariantNamespaceInitialGrant(ctx, operation); err != nil {
		if !errors.Is(err, datastore.ErrConflict) {
			return err
		}
		fence, readErr := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
		if readErr != nil {
			return readErr
		}
		if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil || *fence.OwnerOperation != raw {
			return datastore.ErrConflict
		}
		if _, _, readErr := s.readProductVariantNamespaceInitialCommittedSource(ctx, operation); readErr == nil {
			return nil
		} else if !errors.Is(readErr, datastore.ErrNotFound) && !errors.Is(readErr, datastore.ErrConflict) {
			return readErr
		}
		return datastore.ErrConflict
	}
	candidate := operation.InitialCreate.Candidate
	if candidate.Kind != "ProductVariant" || candidate.APIVersion != operation.TargetPermission.Target.APIVersion {
		return datastore.ErrInvalidArgument
	}
	if err := datastore.ValidateProductVariantSourceIndexes(candidate); err != nil {
		return err
	}
	bound, err := datastore.ProductVariantBoundProductUID(candidate.OwnerReferences)
	if err != nil {
		return err
	}
	if candidate.DeletionTimestamp != nil {
		return datastore.ErrProjectionNotReady
	}
	if bound != "" {
		if err := s.qualifyProductVariantNamespaceBoundInitial(ctx, operation, candidate); err != nil {
			return err
		}
	}
	row := toProductVariantRow(candidate)
	digest, err := translation.TargetContentDigestStringSpec(ctx, row.APIVersion, row.Kind, row.Spec, row.Body)
	if err != nil || digest != operation.TargetWritePermission.Intent.SourceDigest {
		return datastore.ErrConflict
	}
	identity, err := json.Marshal(datastore.TranslationTargetSourceIdentity{NamespaceUID: operation.Source.NamespaceUID,
		WriteToken: operation.TargetWritePermission.Token, ContentDigest: digest})
	if err != nil {
		return err
	}
	row.TranslationSourceIdentity = string(identity)
	retired := false
	row.TranslationRetired = &retired
	if err := setProductVariantDiscovery(row); err != nil {
		return err
	}
	frame := &productVariantInitialSource{Row: productVariantSourceRow{productVariantRow: *row},
		Owner: productVariantClaimOwner{VariantUID: candidate.UID, CreationTimestamp: candidate.CreationTimestamp,
			OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence}}
	if err := s.reserveProductVariantInitialIdentity(ctx, frame); err != nil {
		return err
	}
	if err := s.qualifyProductVariantInitialClaims(ctx, frame); err != nil {
		return err
	}
	if err := s.qualifyProductVariantNamespaceTargetClock(ctx, operation, nil); err != nil {
		return err
	}
	target, err := s.GetTranslationTargetFence(ctx, operation.TargetPermission.Target)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(target, operation.TargetWritePermission) {
		return datastore.ErrConflict
	}
	pending, closed, err := s.readTranslationTargetPendingRecord(ctx, operation.OperationID, true)
	if err != nil {
		return err
	}
	expected := ""
	if operation.TargetPermission.Before != nil {
		expected = operation.TargetPermission.Before.Token
	}
	if closed || pending.Expected != expected || !reflect.DeepEqual(&pending.Fence, operation.TargetWritePermission) {
		return datastore.ErrConflict
	}
	// A source without a combination claim (unbound, or selections that resolve
	// to no combination) is assessed as holding none (""); NULL is reserved for
	// unassessed legacy rows.
	hash := ""
	if claim := operation.CombinationClaimPermission; bound != "" && claim != nil {
		hash = claim.Hash
	}
	frame.Row.CombinationHash = &hash
	columns := append(append([]string(nil), productVariantByKeyTable.Metadata().Columns...), "write_fence", "combination_hash")
	values := strings.TrimSuffix(strings.Repeat("?,", len(columns)), ",")
	statement := "INSERT INTO product_variants_by_key (" + strings.Join(columns, ",") + ") VALUES (" + values + ") IF NOT EXISTS"
	frame.Row.WriteFence = &operation.ReservationWriteFence
	if err := s.mutations.injector.Inject("publish-owned-variant-initial-source", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Query(statement, columns).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		BindStruct(&frame.Row).ExecCASRelease()
	if err != nil {
		return fmt.Errorf("scylla: publish frozen initial ProductVariant source: %w", err)
	}
	if !applied {
		_, _, err := s.readProductVariantNamespaceInitialCommittedSource(ctx, operation)
		if errors.Is(err, datastore.ErrNotFound) {
			return datastore.ErrConflict
		}
		return err
	}
	return s.mutations.injector.Inject("publish-owned-variant-initial-source", failureAfter)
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
		productVariantRow: productVariantRow{Name: name, NamespaceUID: mustParseUUID(namespaceUID)}}, Owner: owner}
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
	return s.translationIndexCAS(ctx, `INSERT INTO product_variants_by_key
		(namespace,namespace_uid,creation_timestamp,uid,name,resource_version,translation_source_identity,translation_retired,write_fence)
		VALUES (?,?,?,?,?,?,?,true,?) IF NOT EXISTS`, namespace, mustParseUUID(namespaceUID), owner.CreationTimestamp.UTC().Truncate(time.Millisecond),
		mustParseUUID(owner.VariantUID), name, uuid.NewString(), string(proof), token)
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
		return fmt.Errorf("scylla: ProductVariant protected metadata changed: %w", datastore.ErrConflict)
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
		return fmt.Errorf("scylla: ProductVariant discovery identity changed: %w", datastore.ErrConflict)
	}
	if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
		return err
	}
	if guard != nil {
		if err := guard(); err != nil {
			return err
		}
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
		return fmt.Errorf("scylla: ProductVariant discovery CAS changed: %w", datastore.ErrConflict)
	}
	return s.mutations.injector.Inject(step, failureAfter)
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
	// Status keeps the deletion state the owned fence froze; terminating
	// variants still accept controller status (ResumeCleanup).
	if source == nil || source.ResourceVersion != mutation.NextResourceVersion {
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
	if json.Unmarshal(source.Status, &status) != nil {
		return datastore.ErrRepairRequired
	}
	// A parent-qualified write always stores its evidence. A status without it
	// came from a non-parent patch (admission or pricing conditions), which no
	// parent proof covers; the candidate digest already bound its content.
	if status.ParentEvidence == nil {
		return nil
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
