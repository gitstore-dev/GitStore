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
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

const productVariantRelationTable = "product_variant_relation_heads_by_product"

type productVariantRelationRecord struct {
	Epoch                        int64
	Phase                        string
	BlockingCount                int64
	OperationID, Intent          *string
	ResourceVersion              string
	CoverageEpoch, CoveragePhase *string
	PendingBucket                *string
}

func pendingProductVariantRelationShard(key datastore.ProductVariantRelationKey) int {
	uid := mustParseUUID(key.ProductUID)
	return int(crc32.ChecksumIEEE(uid[:]) % 64)
}

func pendingProductVariantRelationBucket(head *datastore.ProductVariantRelationHead) string {
	if head.Phase != datastore.ProductVariantRelationUpdating && !isProductVariantParentMutationPhase(head.Phase) {
		return ""
	}
	return fmt.Sprintf("pv-relation-pending-v1/%02d", pendingProductVariantRelationShard(head.Key))
}

func validateProductVariantRelationKey(key datastore.ProductVariantRelationKey) error {
	for _, value := range []string{key.NamespaceUID, key.ProductUID} {
		id, err := uuid.Parse(value)
		if err != nil || id == uuid.Nil || id.String() != value {
			return datastore.ErrInvalidArgument
		}
	}
	return nil
}

func validateProductVariantRelationHead(head *datastore.ProductVariantRelationHead) error {
	if head == nil || head.Epoch == 0 || head.Epoch > math.MaxInt64 || head.BlockingCount < 0 || head.ResourceVersion == "" {
		return datastore.ErrInvalidArgument
	}
	if err := validateProductVariantRelationKey(head.Key); err != nil {
		return err
	}
	switch head.Phase {
	case productVariantRelationParentStatus, productVariantRelationParentUpdate, productVariantRelationParentLifecycle, productVariantRelationParentRemove:
		if _, err := decodeProductVariantParentMutation(head); err != nil {
			return datastore.ErrInvalidArgument
		}
	case datastore.ProductVariantRelationUpdating:
		if _, err := datastore.DecodeProductVariantRelationIntent(head, head.Key, head.Epoch, head.OperationID); err != nil {
			return datastore.ErrInvalidArgument
		}
	case datastore.ProductVariantRelationStable, datastore.ProductVariantRelationTerminating, datastore.ProductVariantRelationRemoved:
		if head.OperationID != "" {
			return datastore.ErrInvalidArgument
		}
		if len(head.Intent) != 0 {
			if _, err := decodeProductVariantParentRetirement(head); err != nil {
				return datastore.ErrInvalidArgument
			}
		}
		if head.Phase == datastore.ProductVariantRelationRemoved && head.BlockingCount != 0 {
			return datastore.ErrInvalidArgument
		}
	default:
		return datastore.ErrInvalidArgument
	}
	if head.CoveragePhase == datastore.ProductVariantRelationServing && head.CoverageEpoch == "" {
		return datastore.ErrInvalidArgument
	}
	remaining := datastore.MaxProductVariantIntentBytes
	for _, field := range []string{head.ResourceVersion, head.CoverageEpoch, head.CoveragePhase} {
		if len(field) > remaining {
			return datastore.ErrInvalidArgument
		}
		remaining -= len(field)
	}
	return nil
}

func sameProductVariantRelationHead(first, second *datastore.ProductVariantRelationHead) bool {
	return first != nil && second != nil && first.Key == second.Key &&
		first.Epoch == second.Epoch && first.Phase == second.Phase && first.BlockingCount == second.BlockingCount &&
		first.OperationID == second.OperationID && bytes.Equal(first.Intent, second.Intent) &&
		first.ResourceVersion == second.ResourceVersion && first.CoverageEpoch == second.CoverageEpoch && first.CoveragePhase == second.CoveragePhase
}

func validateProductVariantUnstartedRelation(before *datastore.ProductVariantRelationHead) error {
	if err := validateProductVariantRelationHead(before); err != nil {
		return err
	}
	if (before.Phase != datastore.ProductVariantRelationStable && before.Phase != datastore.ProductVariantRelationTerminating) ||
		len(before.Intent) != 0 || before.OperationID != "" {
		return datastore.ErrInvalidArgument
	}
	if before.Epoch == math.MaxInt64 {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantUnstartedRelation(ctx context.Context, before *datastore.ProductVariantRelationHead) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateProductVariantUnstartedRelation(before); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	next := *before
	next.Epoch++
	// The same-row epoch CAS closes the frozen grant, not a later head image.
	if err := s.compareProductVariantRelationHead(ctx, before, &next); err != nil {
		return nil, err
	}
	return &next, nil
}

func optionalRelationText(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func (s *scyllaDatastore) readProductVariantRelationHead(ctx context.Context, key datastore.ProductVariantRelationKey) (*datastore.ProductVariantRelationHead, productVariantRelationRecord, error) {
	head, row, err := s.readProductVariantRelationHeadRecord(ctx, key)
	if err != nil {
		return nil, row, err
	}
	if !reflect.DeepEqual(row.PendingBucket, optionalRelationText(pendingProductVariantRelationBucket(head))) {
		return nil, row, datastore.ErrRepairRequired
	}
	return head, row, nil
}

func (s *scyllaDatastore) readProductVariantRelationHeadRecord(ctx context.Context, key datastore.ProductVariantRelationKey) (*datastore.ProductVariantRelationHead, productVariantRelationRecord, error) {
	var row productVariantRelationRecord
	if err := ctx.Err(); err != nil {
		return nil, row, err
	}
	if err := validateProductVariantRelationKey(key); err != nil {
		return nil, row, err
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, row, err
	}
	defer release()
	err = s.session.Session.Query(
		"SELECT epoch,phase,blocking_count,operation_id,intent,resource_version,coverage_epoch,coverage_phase,pending_bucket FROM "+productVariantRelationTable+" WHERE namespace_uid=? AND product_uid=?",
		mustParseUUID(key.NamespaceUID), mustParseUUID(key.ProductUID),
	).WithContext(ctx).Consistency(gocql.Serial).Scan(
		&row.Epoch, &row.Phase, &row.BlockingCount, &row.OperationID, &row.Intent,
		&row.ResourceVersion, &row.CoverageEpoch, &row.CoveragePhase, &row.PendingBucket)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, row, datastore.ErrNotFound
	}
	if err != nil {
		return nil, row, fmt.Errorf("scylla: read ProductVariant relation head: %w", err)
	}
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	head := &datastore.ProductVariantRelationHead{
		Key: key, Epoch: uint64(row.Epoch), Phase: datastore.ProductVariantRelationPhase(row.Phase),
		BlockingCount: row.BlockingCount, ResourceVersion: row.ResourceVersion,
		OperationID: text(row.OperationID), Intent: []byte(text(row.Intent)),
		CoverageEpoch: text(row.CoverageEpoch), CoveragePhase: text(row.CoveragePhase),
	}
	if err := validateProductVariantRelationHead(head); err != nil {
		return nil, row, datastore.ErrRepairRequired
	}
	return head, row, nil
}

type productVariantParentOptionSnapshot = datastore.ProductVariantParentOptionsEvidence

// Same-row metadata/options pins are not domain/Translation/relation guard acquisition.
func (s *scyllaDatastore) readProductVariantRelationParentOptions(ctx context.Context, namespace, name string, key datastore.ProductVariantRelationKey, expectedVersion string) (*productVariantParentOptionSnapshot, error) {
	parent, err := s.readProductVariantRelationParentImage(ctx, namespace, name, key, expectedVersion, false, true)
	if err != nil {
		return nil, err
	}
	options, err := catalog.DecodeProductOptionKeySets(parent.Spec)
	if err != nil {
		return nil, fmt.Errorf("scylla: invalid Variant parent option facts: %w", datastore.ErrRepairRequired)
	}
	_, compatibility, err := catalog.EncodeProductOptionsCompatibility(options)
	if err != nil {
		return nil, datastore.ErrRepairRequired
	}
	parent.Spec = nil
	return &productVariantParentOptionSnapshot{Parent: parent, Options: options, CompatibilityHash: compatibility}, nil
}

func (s *scyllaDatastore) readProductVariantRelationParent(ctx context.Context, namespace, name string, key datastore.ProductVariantRelationKey, expectedVersion string, allowTerminating bool) (*datastore.Product, error) {
	return s.readProductVariantRelationParentImage(ctx, namespace, name, key, expectedVersion, allowTerminating, false)
}

func (s *scyllaDatastore) readProductVariantRelationParentImage(ctx context.Context, namespace, name string, key datastore.ProductVariantRelationKey, expectedVersion string, allowTerminating, includeOptions bool) (*datastore.Product, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateProductVariantRelationKey(key); err != nil {
		return nil, err
	}
	for _, value := range []string{namespace, name} {
		if value == "" || len(value) > 253 || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
			return nil, datastore.ErrInvalidArgument
		}
	}
	if expectedVersion == "" || len(expectedVersion) > datastore.MaxProductVariantIntentBytes {
		return nil, datastore.ErrInvalidArgument
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer release()
	namespaceUID, err := s.readVariantPageNamespaceUID(ctx, namespace)
	if err != nil {
		return nil, err
	}
	if namespaceUID != key.NamespaceUID {
		return nil, datastore.ErrConflict
	}
	uid := mustParseUUID(key.ProductUID)
	var locatedNamespace string
	var created time.Time
	err = s.session.Session.Query(`SELECT namespace,creation_timestamp FROM products_by_uid WHERE uid=?`, uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&locatedNamespace, &created)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read Variant parent UID locator: %w", err)
	}
	if locatedNamespace != namespace || created.IsZero() {
		return nil, datastore.ErrRepairRequired
	}
	var namedUID gocql.UUID
	var namedCreated time.Time
	err = s.session.Session.Query(`SELECT uid,creation_timestamp FROM products_by_identity WHERE namespace=? AND name=?`, namespace, name).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namedUID, &namedCreated)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read Variant parent name reservation: %w", err)
	}
	if namedUID != uid || !namedCreated.Equal(created) {
		return nil, datastore.ErrRepairRequired
	}
	parent := &datastore.Product{UID: key.ProductUID, Namespace: namespace, CreationTimestamp: created}
	var repositoryUID *gocql.UUID
	var proof string
	var retired *bool
	var spec *string
	columns := "name,api_version,kind,resource_version,repository_id,deletion_timestamp,translation_source_identity,translation_retired"
	destinations := []any{&parent.Name, &parent.APIVersion, &parent.Kind, &parent.ResourceVersion,
		&repositoryUID, &parent.DeletionTimestamp, &proof, &retired}
	if includeOptions {
		columns += ",spec"
		destinations = append(destinations, &spec)
	}
	err = s.session.Session.Query("SELECT "+columns+` FROM products_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, namespace, created, uid).
		WithContext(ctx).Consistency(gocql.Serial).Scan(destinations...)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read Variant parent authority metadata: %w", err)
	}
	var frozen translationTargetSourceRecord
	if parent.Name != name || parent.APIVersion != "catalog.gitstore.dev/v1beta1" || parent.Kind != "Product" ||
		json.Unmarshal([]byte(proof), &frozen) != nil || frozen.NamespaceUID != key.NamespaceUID {
		return nil, datastore.ErrRepairRequired
	}
	if err := s.checkLiveTranslationTargetUID(ctx, "Product", uid, retired); err != nil {
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrProjectionNotReady
		}
		return nil, err
	}
	if parent.ResourceVersion != expectedVersion || (!allowTerminating && parent.DeletionTimestamp != nil) {
		return nil, datastore.ErrConflict
	}
	parent.RepositoryID = uuidString(repositoryUID)
	parent.TranslationTargetSource = frozen.TranslationTargetSourceIdentity
	if includeOptions {
		if spec == nil {
			return nil, datastore.ErrProjectionNotReady
		}
		parent.Spec = json.RawMessage(*spec)
	}
	return parent, nil
}

// Read-only preparation is not acquisition or publication authorization.
func (s *scyllaDatastore) prepareProductVariantSourceAttachment(ctx context.Context, candidate *datastore.ProductVariant, expectedVersion, fence string) (*datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if candidate == nil || expectedVersion == "" || fence == "" ||
		len(expectedVersion) > datastore.MaxProductVariantIntentBytes || len(fence) > datastore.MaxProductVariantIntentBytes {
		return nil, datastore.ErrInvalidArgument
	}
	identity := datastore.ProductVariantIdentity{Namespace: candidate.Namespace, Name: candidate.Name, UID: candidate.UID}
	current, err := s.readProductVariantSourceForIdentity(ctx, identity)
	if err != nil {
		return nil, err
	}
	if err := datastore.CheckProductVariantMutation(current, identity, expectedVersion, fence); err != nil {
		return nil, err
	}
	mutation, err := datastore.DecodeProductVariantMutationIntent(current.MutationIntent)
	if err != nil {
		return nil, err
	}
	if mutation.Kind != datastore.ProductVariantMutationAttach {
		return nil, datastore.ErrProjectionNotReady
	}
	key := datastore.ProductVariantRelationKey{NamespaceUID: current.TranslationTargetSource.NamespaceUID, ProductUID: mutation.ParentUID}
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, err
	}
	relation, err := datastore.DecodeProductVariantRelationIntent(head, key, mutation.ParentEpoch, mutation.OperationID)
	if err != nil {
		return nil, err
	}
	if relation.VariantWriteFence == "" {
		return nil, datastore.ErrProjectionNotReady
	}
	if err := datastore.BindProductVariantRelation(head, key, mutation.ParentEpoch, mutation.OperationID, current); err != nil {
		return nil, err
	}
	parent, err := s.readProductVariantRelationParent(ctx, current.Namespace, current.ProductRefName, key, relation.ParentResourceVersion, false)
	if err != nil {
		return nil, err
	}
	return datastore.PrepareProductVariantAttachment(current, candidate, parent, expectedVersion, fence)
}

func (s *scyllaDatastore) bindProductVariantRelationSource(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) error {
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return err
	}
	source, err := s.readProductVariantSourceForIdentity(ctx, intent.Mutation.Identity)
	if err != nil {
		return err
	}
	next := *head
	if err := datastore.BindProductVariantRelation(&next, key, epoch, operationID, source); err != nil {
		return err
	}
	return s.compareProductVariantRelationHead(ctx, head, &next)
}

func (s *scyllaDatastore) finishProductVariantRelationSource(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string, committed bool) error {
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return err
	}
	next := *head
	if committed && intent.Mutation.Kind == datastore.ProductVariantMutationRemove {
		evidence, err := s.readProductVariantRetirementEvidence(ctx, intent.Mutation.Identity)
		if err != nil {
			return err
		}
		if err := datastore.FinishProductVariantRelationRetirement(&next, key, epoch, operationID, evidence); err != nil {
			return err
		}
	} else {
		row, err := s.readProductVariantSourceRowForIdentity(ctx, intent.Mutation.Identity)
		if err != nil {
			return err
		}
		source, err := row.source()
		if err != nil {
			return err
		}
		if intent.Mutation.Kind == datastore.ProductVariantMutationTerminate || intent.Mutation.Kind == datastore.ProductVariantMutationStatus {
			if intent.Mutation.Kind == datastore.ProductVariantMutationStatus &&
				(intent.Mutation.CandidateDigest == "" || len(intent.Mutation.OldClaimKeys) != 0 || len(intent.Mutation.NewClaimKeys) != 0) {
				return datastore.ErrProjectionNotReady
			}
			if !intent.WasBlocking || intent.BlockingDelta != 0 {
				return datastore.ErrProjectionNotReady
			}
			if committed {
				if intent.Mutation.Kind == datastore.ProductVariantMutationStatus {
					err = s.validateProductVariantSourceStatusCompletion(ctx, row, source, intent.Mutation)
				} else {
					err = validateProductVariantTerminationCompletion(source, intent.Mutation)
				}
				if err != nil {
					return err
				}
			}
		}
		if err := datastore.FinishProductVariantRelation(&next, key, epoch, operationID, source, committed); err != nil {
			return err
		}
	}
	if next.Epoch == math.MaxInt64 {
		return datastore.ErrRepairRequired
	}
	next.Epoch++
	return s.compareProductVariantRelationHead(ctx, head, &next)
}

func (s *scyllaDatastore) prepareUnboundProductVariantRelation(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return nil, nil, err
	}
	mutation := intent.Mutation
	removing := mutation.Kind == datastore.ProductVariantMutationRemove
	terminating := mutation.Kind == datastore.ProductVariantMutationTerminate
	statusOnly := mutation.Kind == datastore.ProductVariantMutationStatus
	if statusOnly && (mutation.CandidateDigest == "" || len(mutation.OldClaimKeys) != 0 || len(mutation.NewClaimKeys) != 0) {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	if intent.VariantWriteFence != "" ||
		(mutation.Kind != datastore.ProductVariantMutationUpdate && mutation.Kind != datastore.ProductVariantMutationAttach && !removing && !terminating && !statusOnly) {
		return nil, nil, datastore.ErrProjectionNotReady
	}
	provisionalSKU, err := provisionalProductVariantSKUClaim(mutation, "")
	if err != nil {
		return nil, nil, err
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, mutation.Identity)
	if err != nil {
		return nil, nil, err
	}
	source, err := row.source()
	if err != nil {
		return nil, nil, err
	}
	if source.TranslationTargetSource.NamespaceUID != key.NamespaceUID {
		return nil, nil, datastore.ErrConflict
	}
	if source.ResourceVersion != mutation.ExpectedResourceVersion ||
		(removing && source.DeletionTimestamp == nil) || (!removing && !terminating && source.DeletionTimestamp != nil) {
		return nil, nil, datastore.ErrRepairRequired
	}
	if provisionalSKU != "" && source.SKU != "" {
		return nil, nil, datastore.ErrRepairRequired
	}
	reserving := len(source.MutationIntent) == 0
	if reserving {
		if err := datastore.ReserveProductVariantMutation(source, mutation, uuid.NewString()); err != nil {
			return nil, nil, err
		}
	}
	proof := *head
	if err := datastore.BindProductVariantRelation(&proof, key, epoch, operationID, source); err != nil {
		return nil, nil, err
	}
	if terminating || statusOnly {
		bound, err := datastore.DecodeProductVariantRelationIntent(&proof, key, epoch, operationID)
		if err != nil {
			return nil, nil, err
		}
		if !bound.WasBlocking || bound.BlockingDelta != 0 {
			return nil, nil, datastore.ErrProjectionNotReady
		}
	}
	// Capture source before the head recheck; CAS must use that same snapshot
	// so a delayed recovery cannot reserve from a newly closed source.
	current, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	if !sameProductVariantRelationHead(head, current) {
		return nil, nil, datastore.ErrConflict
	}
	if !reserving {
		return row, nil, nil
	}
	return row, source, nil
}

// Operation ownership/abandonment permission belongs to the caller, not discovery.
func (s *scyllaDatastore) recoverProductVariantRelation(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) (bool, error) {
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return false, err
	}
	if isProductVariantParentMutationPhase(head.Phase) {
		if head.Epoch != epoch || head.OperationID != operationID {
			return false, datastore.ErrConflict
		}
		return s.recoverProductVariantParentMutation(ctx, head)
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return false, err
	}
	if intent.VariantWriteFence == "" {
		row, next, err := s.prepareUnboundProductVariantRelation(ctx, key, epoch, operationID)
		if err != nil {
			return false, err
		}
		if next != nil {
			bucket := variantPendingBucket(row.NamespaceUID, row.UID)
			applied, err := s.compareProductVariantSourceToken(ctx, row, next, &bucket)
			if err != nil {
				return false, err
			}
			if !applied {
				return false, datastore.ErrConflict
			}
		}
		if err := s.bindProductVariantRelationSource(ctx, key, epoch, operationID); err != nil {
			return false, err
		}
	}
	return s.settleBoundProductVariantRelation(ctx, key, epoch, operationID)
}

// The caller must own this operation or prove abandonment; discovery alone
// does not authorize aborting an active writer.
func (s *scyllaDatastore) settleBoundProductVariantRelation(ctx context.Context, key datastore.ProductVariantRelationKey, epoch uint64, operationID string) (bool, error) {
	head, _, err := s.readProductVariantRelationHead(ctx, key)
	if err != nil {
		return false, err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, key, epoch, operationID)
	if err != nil {
		return false, err
	}
	mutation := intent.Mutation
	removing := mutation.Kind == datastore.ProductVariantMutationRemove
	attaching := mutation.Kind == datastore.ProductVariantMutationAttach
	terminating := mutation.Kind == datastore.ProductVariantMutationTerminate
	statusOnly := mutation.Kind == datastore.ProductVariantMutationStatus
	if statusOnly && (mutation.CandidateDigest == "" || len(mutation.OldClaimKeys) != 0 || len(mutation.NewClaimKeys) != 0) {
		return false, datastore.ErrProjectionNotReady
	}
	if (terminating || statusOnly) && (!intent.WasBlocking || intent.BlockingDelta != 0) {
		return false, datastore.ErrProjectionNotReady
	}
	provisionalSKU, combinationHash, err := boundProductVariantProvisionalClaims(mutation, intent.VariantWriteFence)
	if err != nil {
		return false, err
	}
	previousHash := ""
	if combinationHash != "" && len(mutation.OldClaimKeys) == 1 {
		previousHash = strings.TrimPrefix(mutation.OldClaimKeys[0], "combination:")
	}
	if combinationHash != "" {
		if attaching {
			if intent.WasBlocking || intent.BlockingDelta != 1 {
				return false, datastore.ErrProjectionNotReady
			}
		} else if !intent.WasBlocking || intent.BlockingDelta != 0 {
			return false, datastore.ErrProjectionNotReady
		}
	}
	if (mutation.Kind != datastore.ProductVariantMutationUpdate && mutation.Kind != datastore.ProductVariantMutationAttach && !removing && !terminating && !statusOnly) ||
		intent.VariantWriteFence == "" {
		return false, datastore.ErrProjectionNotReady
	}
	if removing {
		_, err := s.readProductVariantRetirementEvidence(ctx, mutation.Identity)
		if err == nil {
			if err := s.finishProductVariantRelationSource(ctx, key, epoch, operationID, true); err != nil {
				return false, err
			}
			return true, nil
		}
		if !errors.Is(err, datastore.ErrProjectionNotReady) {
			return false, err
		}
		// Missing retirement proof permits abort only after a fresh live source
		// proves this exact operation; locator/authority loss is not absence.
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, mutation.Identity)
	if err != nil {
		return false, err
	}
	source, err := row.source()
	if err != nil {
		return false, err
	}
	if source.TranslationTargetSource.NamespaceUID != key.NamespaceUID {
		return false, datastore.ErrConflict
	}
	if (removing && source.DeletionTimestamp == nil) || (!removing && !terminating && source.DeletionTimestamp != nil) ||
		(source.ResourceVersion != mutation.ExpectedResourceVersion && source.ResourceVersion != mutation.NextResourceVersion) {
		return false, datastore.ErrRepairRequired
	}
	committed := !removing && source.ResourceVersion == mutation.NextResourceVersion
	if terminating && committed {
		if err := validateProductVariantTerminationCompletion(source, mutation); err != nil {
			return false, err
		}
	}
	if statusOnly && committed {
		if err := s.validateProductVariantSourceStatusCompletion(ctx, row, source, mutation); err != nil {
			return false, err
		}
	}
	if combinationHash != "" {
		pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
		if err != nil {
			return false, datastore.ErrRepairRequired
		}
		if committed {
			if row.CombinationHash == nil || *row.CombinationHash != combinationHash {
				return false, datastore.ErrRepairRequired
			}
			canonical, err := catalog.EncodeProductVariantOptions(pairs)
			if err != nil || len(pairs) == 0 || canonical.Hash != combinationHash {
				return false, datastore.ErrRepairRequired
			}
			claim, err := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, combinationHash)
			if errors.Is(err, datastore.ErrNotFound) {
				return false, datastore.ErrProjectionNotReady
			}
			if err != nil {
				return false, err
			}
			if !bytes.Equal(claim.CanonicalBytes, canonical.Bytes) {
				return false, datastore.ErrRepairRequired
			}
			if claim.Owner.VariantUID != source.UID || !scyllaTimestampEqual(claim.Owner.CreationTimestamp, source.CreationTimestamp) ||
				claim.Owner.OperationID != mutation.OperationID || claim.Owner.WriteFence != intent.VariantWriteFence {
				return false, datastore.ErrConflict
			}
		} else if attaching {
			if err := datastore.ValidateProductVariantAttachment(source, mutation); err != nil {
				return false, err
			}
			canonical, err := catalog.EncodeProductVariantOptions(pairs)
			if err != nil || len(pairs) == 0 || canonical.Hash != combinationHash {
				return false, datastore.ErrRepairRequired
			}
		} else if previousHash != "" {
			if row.CombinationHash == nil || *row.CombinationHash != previousHash {
				return false, datastore.ErrRepairRequired
			}
			old, err := s.readProductVariantCombination(ctx, key.NamespaceUID, key.ProductUID, previousHash)
			if errors.Is(err, datastore.ErrNotFound) {
				return false, datastore.ErrProjectionNotReady
			}
			if err != nil {
				return false, err
			}
			if old.Owner.VariantUID != source.UID || !scyllaTimestampEqual(old.Owner.CreationTimestamp, source.CreationTimestamp) {
				return false, datastore.ErrConflict
			}
		} else if len(pairs) != 0 && (row.CombinationHash == nil || *row.CombinationHash != "") {
			return false, datastore.ErrRepairRequired
		}
	}
	if attaching && committed && combinationHash != "" && source.SKU != "" {
		claim, err := s.readProductVariantSKUClaimEvidence(ctx, key.NamespaceUID, source.SKU)
		if err != nil {
			return false, err
		}
		if claim.VariantUID != source.UID || !claim.CreationTimestamp.Equal(source.CreationTimestamp) {
			return false, datastore.ErrConflict
		}
	}
	if provisionalSKU != "" {
		if committed {
			if source.SKU != provisionalSKU {
				return false, datastore.ErrRepairRequired
			}
			claim, err := s.readProductVariantSKUClaimEvidence(ctx, key.NamespaceUID, provisionalSKU)
			if err != nil {
				return false, err
			}
			if claim.VariantUID != source.UID || !claim.CreationTimestamp.Equal(source.CreationTimestamp) ||
				claim.OperationID != mutation.OperationID || claim.WriteFence != intent.VariantWriteFence {
				return false, datastore.ErrConflict
			}
		} else if source.SKU != "" {
			return false, datastore.ErrRepairRequired
		}
	}
	proof := *source
	if len(source.MutationIntent) != 0 {
		if source.WriteFence != intent.VariantWriteFence {
			return false, datastore.ErrConflict
		}
		actual, err := datastore.DecodeProductVariantMutationIntent(source.MutationIntent)
		if err != nil {
			return false, err
		}
		if !reflect.DeepEqual(actual, mutation) {
			return false, datastore.ErrConflict
		}
		proof.WriteFence, proof.MutationIntent = intent.VariantWriteFence+"/preflight", nil
	}
	// Prove the ownership/version outcome before closing an active token.
	// Completion below still re-reads actual closed authority before head CAS.
	next := *head
	if err := datastore.FinishProductVariantRelation(&next, key, epoch, operationID, &proof, committed); err != nil {
		return false, err
	}
	if len(source.MutationIntent) != 0 {
		closed := *source
		if err := datastore.CloseProductVariantMutation(&closed, mutation.Identity, source.ResourceVersion,
			source.WriteFence, uuid.NewString(), committed); err != nil {
			return false, err
		}
		applied, err := s.compareProductVariantSourceClosure(ctx, row, &closed, terminating || removing)
		if err != nil {
			return false, err
		}
		if !applied {
			return false, datastore.ErrConflict
		}
	}
	if !committed && (provisionalSKU != "" || combinationHash != "") {
		owner := productVariantClaimOwner{
			VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp,
			OperationID: mutation.OperationID, WriteFence: intent.VariantWriteFence,
		}
		// A replacement is not our provisional acquisition. The closed source
		// token fences publication; compensation must preserve that winner.
		if combinationHash != "" {
			var err error
			if attaching {
				_, err = s.releaseAbortedProductVariantAttachmentCombination(ctx, mutation, key, combinationHash, owner)
			} else {
				_, err = s.releaseAbortedProductVariantCombination(ctx, mutation.Identity,
					mutation.ExpectedResourceVersion, key, combinationHash, previousHash, owner)
			}
			if err != nil {
				return false, err
			}
		}
		if provisionalSKU != "" {
			if _, err := s.releaseAbortedProductVariantSKUClaim(ctx, mutation.Identity,
				mutation.ExpectedResourceVersion, provisionalSKU, owner); err != nil {
				return false, err
			}
		}
	}
	if committed && previousHash != "" {
		if _, err := s.releaseSupersededProductVariantCombination(ctx, head, previousHash, combinationHash); err != nil {
			return false, err
		}
	}
	if err := s.finishProductVariantRelationSource(ctx, key, epoch, operationID, committed); err != nil {
		return false, err
	}
	return committed, nil
}

func boundProductVariantProvisionalClaims(mutation datastore.ProductVariantMutationIntent, fence string) (string, string, error) {
	if len(mutation.NewClaimKeys) == 0 || !strings.HasPrefix(mutation.NewClaimKeys[0], "combination:") {
		sku, err := provisionalProductVariantSKUClaim(mutation, fence)
		return sku, "", err
	}
	hash := strings.TrimPrefix(mutation.NewClaimKeys[0], "combination:")
	if (mutation.Kind != datastore.ProductVariantMutationUpdate && mutation.Kind != datastore.ProductVariantMutationAttach) ||
		(mutation.Kind == datastore.ProductVariantMutationAttach && (len(mutation.NewClaimKeys) != 1 || len(mutation.OldClaimKeys) != 0)) ||
		len(mutation.OldClaimKeys) > 1 ||
		len(mutation.NewClaimKeys) > 2 || mutation.ParentUID == "" || fence == "" || !validProductVariantCombinationHash(hash) {
		return "", "", datastore.ErrProjectionNotReady
	}
	if len(mutation.OldClaimKeys) == 1 {
		old, found := strings.CutPrefix(mutation.OldClaimKeys[0], "combination:")
		if !found || !validProductVariantCombinationHash(old) || old == hash {
			return "", "", datastore.ErrProjectionNotReady
		}
	}
	if len(mutation.NewClaimKeys) == 1 {
		return "", hash, nil
	}
	skuMutation := mutation
	skuMutation.OldClaimKeys = nil
	skuMutation.NewClaimKeys = mutation.NewClaimKeys[1:]
	sku, err := provisionalProductVariantSKUClaim(skuMutation, fence)
	return sku, hash, err
}

func provisionalProductVariantSKUClaim(mutation datastore.ProductVariantMutationIntent, fence string) (string, error) {
	if len(mutation.OldClaimKeys) == 0 && len(mutation.NewClaimKeys) == 0 {
		return "", nil
	}
	if mutation.Kind != datastore.ProductVariantMutationUpdate || len(mutation.OldClaimKeys) != 0 || len(mutation.NewClaimKeys) != 1 {
		return "", datastore.ErrProjectionNotReady
	}
	value, found := strings.CutPrefix(mutation.NewClaimKeys[0], "sku:")
	if !found || !validProductVariantClaimReleaseValue(value, productVariantClaimOwner{
		OperationID: mutation.OperationID, WriteFence: fence,
	}) {
		return "", datastore.ErrProjectionNotReady
	}
	return value, nil
}

func (s *scyllaDatastore) compareProductVariantRelationHead(ctx context.Context, previous, next *datastore.ProductVariantRelationHead) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateProductVariantRelationHead(next); err != nil {
		return err
	}
	if previous == nil {
		if next.Epoch != 1 || next.Phase != datastore.ProductVariantRelationStable || next.BlockingCount != 0 ||
			next.CoverageEpoch != "" || next.CoveragePhase != "" {
			return datastore.ErrInvalidArgument
		}
	} else {
		if err := validateProductVariantRelationHead(previous); err != nil {
			return err
		}
		if previous.Key != next.Key || next.Epoch < previous.Epoch || next.Epoch > previous.Epoch+1 {
			return datastore.ErrInvalidArgument
		}
		if previous.Phase == datastore.ProductVariantRelationRemoved && !sameProductVariantRelationHead(previous, next) {
			return datastore.ErrInvalidArgument
		}
		if previous.Phase == datastore.ProductVariantRelationUpdating && next.Phase == datastore.ProductVariantRelationUpdating && next.Epoch != previous.Epoch {
			return datastore.ErrInvalidArgument
		}
		if previous.Phase == datastore.ProductVariantRelationTerminating && next.Phase != datastore.ProductVariantRelationTerminating && next.Phase != datastore.ProductVariantRelationRemoved {
			if next.Phase == datastore.ProductVariantRelationUpdating {
				intent, err := datastore.DecodeProductVariantRelationIntent(next, next.Key, next.Epoch, next.OperationID)
				if err != nil || !intent.ParentTerminating {
					return datastore.ErrInvalidArgument
				}
				intent.ParentTerminating = false
				expected := *previous
				if err := datastore.ReserveProductVariantRelation(&expected, previous.Key, previous.Epoch, intent); err != nil ||
					!sameProductVariantRelationHead(&expected, next) {
					return datastore.ErrInvalidArgument
				}
			} else {
				intent, err := decodeProductVariantParentMutation(next)
				if err != nil || intent.PreviousPhase != datastore.ProductVariantRelationTerminating {
					return datastore.ErrInvalidArgument
				}
			}
		}
		if previous.Phase == datastore.ProductVariantRelationUpdating && next.Phase != datastore.ProductVariantRelationUpdating {
			intent, err := datastore.DecodeProductVariantRelationIntent(previous, previous.Key, previous.Epoch, previous.OperationID)
			phase := datastore.ProductVariantRelationStable
			if intent.ParentTerminating {
				phase = datastore.ProductVariantRelationTerminating
			}
			if err != nil || next.Phase != phase {
				return datastore.ErrInvalidArgument
			}
		}
		if isProductVariantParentMutationPhase(previous.Phase) {
			intent, err := decodeProductVariantParentMutation(previous)
			if err != nil || (next.Phase != previous.Phase && next.Phase != intent.PreviousPhase && next.Phase != intent.NextPhase) ||
				(next.Phase == previous.Phase && !sameProductVariantRelationHead(previous, next)) {
				return datastore.ErrInvalidArgument
			}
		}
		if next.Phase == datastore.ProductVariantRelationRemoved && len(next.Intent) != 0 &&
			previous.Phase != datastore.ProductVariantRelationRemoved {
			retired, err := decodeProductVariantParentRetirement(next)
			intent, intentErr := decodeProductVariantParentMutation(previous)
			if err != nil || intentErr != nil || previous.Phase != productVariantRelationParentRemove ||
				next.Epoch != previous.Epoch+1 || !reflect.DeepEqual(retired.Removal, intent) {
				return datastore.ErrInvalidArgument
			}
		}
		if next.Epoch == previous.Epoch && (next.Phase != previous.Phase || next.BlockingCount != previous.BlockingCount ||
			next.OperationID != previous.OperationID || next.ResourceVersion != previous.ResourceVersion ||
			next.CoverageEpoch != previous.CoverageEpoch || next.CoveragePhase != previous.CoveragePhase) {
			return datastore.ErrInvalidArgument
		}
		if next.Epoch == previous.Epoch && !bytes.Equal(next.Intent, previous.Intent) {
			before, err := datastore.DecodeProductVariantRelationIntent(previous, previous.Key, previous.Epoch, previous.OperationID)
			if err != nil {
				return datastore.ErrInvalidArgument
			}
			after, err := datastore.DecodeProductVariantRelationIntent(next, next.Key, next.Epoch, next.OperationID)
			if err != nil || before.VariantWriteFence != "" || after.VariantWriteFence == "" {
				return datastore.ErrInvalidArgument
			}
			after.VariantWriteFence, after.WasBlocking = "", false
			if !reflect.DeepEqual(before, after) {
				return datastore.ErrInvalidArgument
			}
		}
	}
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return err
	}
	defer release()
	values := []any{int64(next.Epoch), string(next.Phase), next.BlockingCount,
		optionalRelationText(next.OperationID), optionalRelationText(string(next.Intent)), next.ResourceVersion,
		optionalRelationText(next.CoverageEpoch), optionalRelationText(next.CoveragePhase),
		optionalRelationText(pendingProductVariantRelationBucket(next)),
		mustParseUUID(next.Key.NamespaceUID), mustParseUUID(next.Key.ProductUID)}
	statement := "INSERT INTO " + productVariantRelationTable +
		" (epoch,phase,blocking_count,operation_id,intent,resource_version,coverage_epoch,coverage_phase,pending_bucket,namespace_uid,product_uid) VALUES (?,?,?,?,?,?,?,?,?,?,?) IF NOT EXISTS"
	if previous != nil {
		current, row, err := s.readProductVariantRelationHead(ctx, next.Key)
		if errors.Is(err, datastore.ErrNotFound) {
			return datastore.ErrRepairRequired
		}
		if err != nil {
			return err
		}
		if sameProductVariantRelationHead(current, next) {
			return nil
		}
		if !sameProductVariantRelationHead(current, previous) {
			return datastore.ErrConflict
		}
		statement = "UPDATE " + productVariantRelationTable +
			" SET epoch=?,phase=?,blocking_count=?,operation_id=?,intent=?,resource_version=?,coverage_epoch=?,coverage_phase=?,pending_bucket=? WHERE namespace_uid=? AND product_uid=?" +
			" IF epoch=? AND phase=? AND blocking_count=? AND operation_id=? AND intent=? AND resource_version=? AND coverage_epoch=? AND coverage_phase=? AND pending_bucket=?"
		values = append(values, row.Epoch, row.Phase, row.BlockingCount, row.OperationID, row.Intent,
			row.ResourceVersion, row.CoverageEpoch, row.CoveragePhase, row.PendingBucket)
	}
	admission := s.checkProductVariantRetainedRecoveryAdmission
	if isProductVariantParentMutationPhase(next.Phase) &&
		(previous == nil || !isProductVariantParentMutationPhase(previous.Phase)) {
		admission = s.checkProductVariantRetainedWriteAdmission
	}
	if err := admission(ctx); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(statement, values...).WithContext(ctx).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: compare ProductVariant relation head: %w", err)
	}
	if applied {
		return nil
	}
	current, _, err := s.readProductVariantRelationHead(ctx, next.Key)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if sameProductVariantRelationHead(current, next) {
		return nil
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) readPendingProductVariantRelationShard(ctx context.Context, shard int, after *datastore.ProductVariantRelationKey, limit int) ([]*datastore.ProductVariantRelationHead, *datastore.ProductVariantRelationKey, error) {
	rows, err := s.readPendingProductVariantRelationDiscovery(ctx, shard, after, limit)
	if err != nil {
		return nil, nil, err
	}
	output := make([]*datastore.ProductVariantRelationHead, 0, min(len(rows), limit))
	for _, row := range rows {
		head, err := s.readPendingProductVariantRelationCandidate(ctx, row)
		if err != nil {
			return nil, nil, err
		}
		if len(output) < limit {
			output = append(output, head)
		}
	}
	if len(rows) > limit {
		key := output[len(output)-1].Key
		return output, &key, nil
	}
	return output, nil, nil
}

type productVariantPendingRelationDiscovery struct {
	key         datastore.ProductVariantRelationKey
	epoch       int64
	operationID string
}

func (s *scyllaDatastore) readPendingProductVariantRelationCandidate(ctx context.Context, row productVariantPendingRelationDiscovery) (*datastore.ProductVariantRelationHead, error) {
	head, _, err := s.readProductVariantRelationHead(ctx, row.key)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, err
	}
	if (head.Phase != datastore.ProductVariantRelationUpdating && !isProductVariantParentMutationPhase(head.Phase)) || row.epoch != int64(head.Epoch) || row.operationID != head.OperationID {
		return nil, datastore.ErrProjectionNotReady
	}
	return head, nil
}

func (s *scyllaDatastore) readPendingProductVariantRelationDiscovery(ctx context.Context, shard int, after *datastore.ProductVariantRelationKey, limit int) ([]productVariantPendingRelationDiscovery, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if shard < 0 || shard >= 64 || limit <= 0 || limit > 250 {
		return nil, datastore.ErrInvalidArgument
	}
	if after != nil {
		if err := validateProductVariantRelationKey(*after); err != nil {
			return nil, err
		}
		if pendingProductVariantRelationShard(*after) != shard {
			return nil, datastore.ErrInvalidArgument
		}
	}
	statement := `SELECT namespace_uid,product_uid,epoch,operation_id FROM product_variant_relation_heads_by_pending WHERE pending_bucket=?`
	args := []any{fmt.Sprintf("pv-relation-pending-v1/%02d", shard)}
	if after != nil {
		statement += ` AND (product_uid,namespace_uid) > (?,?)`
		args = append(args, mustParseUUID(after.ProductUID), mustParseUUID(after.NamespaceUID))
	}
	statement += ` ORDER BY product_uid ASC,namespace_uid ASC LIMIT ?`
	args = append(args, limit+1)
	rows := make([]productVariantPendingRelationDiscovery, 0, limit+1)
	iter := s.session.Session.Query(statement, args...).WithContext(ctx).Consistency(gocql.Quorum).Iter()
	var namespaceUID, productUID gocql.UUID
	var epoch int64
	var operationID string
	for iter.Scan(&namespaceUID, &productUID, &epoch, &operationID) {
		rows = append(rows, productVariantPendingRelationDiscovery{
			key:   datastore.ProductVariantRelationKey{NamespaceUID: namespaceUID.String(), ProductUID: productUID.String()},
			epoch: epoch, operationID: operationID,
		})
	}
	if err := iter.Close(); err != nil {
		return nil, fmt.Errorf("scylla: read pending ProductVariant relation shard: %w", err)
	}
	for _, row := range rows {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if validateProductVariantRelationKey(row.key) != nil || pendingProductVariantRelationShard(row.key) != shard {
			return nil, datastore.ErrRepairRequired
		}
	}
	return rows, nil
}
