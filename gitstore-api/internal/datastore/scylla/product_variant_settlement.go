// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

func (s *scyllaDatastore) settleUnattachedProductVariantStatus(ctx context.Context, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if operationID == "" || len(operationID) > datastore.MaxProductVariantIntentBytes {
		return false, datastore.ErrInvalidArgument
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return false, err
	}
	source, err := row.source()
	if err != nil {
		return false, err
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(source.MutationIntent)
	if err != nil {
		return false, err
	}
	if intent.OperationID != operationID {
		return false, datastore.ErrConflict
	}
	if intent.Kind != datastore.ProductVariantMutationStatus || intent.CandidateDigest == "" || intent.ParentUID != "" ||
		len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 0 || source.DeletionTimestamp != nil {
		return false, datastore.ErrProjectionNotReady
	}
	if err := s.qualifyProductVariantSourceMutationHead(ctx, row, source, intent, source.WriteFence); err != nil {
		return false, err
	}
	committed := source.ResourceVersion == intent.NextResourceVersion
	if committed {
		if err := validateProductVariantStatusCompletion(source, intent); err != nil {
			return false, err
		}
	} else if source.ResourceVersion != intent.ExpectedResourceVersion {
		return false, datastore.ErrRepairRequired
	}
	next := *source
	if err := datastore.CloseProductVariantMutation(&next, identity, source.ResourceVersion, source.WriteFence, uuid.NewString(), committed); err != nil {
		return false, err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, &next, false)
	if err != nil {
		return false, err
	}
	if !applied {
		return false, datastore.ErrConflict
	}
	return committed, nil
}

// The caller owns the operation or proves abandonment while holding domain guards.
func (s *scyllaDatastore) settleUnattachedProductVariantUpdate(ctx context.Context, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if operationID == "" || len(operationID) > datastore.MaxProductVariantIntentBytes {
		return false, datastore.ErrInvalidArgument
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return false, err
	}
	source, err := row.source()
	if err != nil {
		return false, err
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(source.MutationIntent)
	if err != nil {
		return false, err
	}
	if intent.OperationID != operationID {
		return false, datastore.ErrConflict
	}
	if intent.Kind != datastore.ProductVariantMutationUpdate || intent.CandidateDigest == "" || intent.ParentUID != "" ||
		source.DeletionTimestamp != nil {
		return false, datastore.ErrProjectionNotReady
	}
	provisionalSKU, err := provisionalProductVariantSKUClaim(intent, source.WriteFence)
	if err != nil {
		return false, err
	}
	if err := s.qualifyProductVariantSourceMutationHead(ctx, row, source, intent, source.WriteFence); err != nil {
		return false, err
	}
	if err := datastore.RequireUnresolvedProductVariantStatus(source); err != nil {
		return false, err
	}
	committed := source.ResourceVersion == intent.NextResourceVersion
	if committed {
		digest, err := datastore.ProductVariantMutationDigest(source)
		if err != nil || digest != intent.CandidateDigest {
			return false, datastore.ErrRepairRequired
		}
	} else if source.ResourceVersion != intent.ExpectedResourceVersion {
		return false, datastore.ErrRepairRequired
	}
	if provisionalSKU != "" {
		if (committed && source.SKU != provisionalSKU) || (!committed && source.SKU != "") {
			return false, datastore.ErrRepairRequired
		}
		if committed {
			claim, err := s.readProductVariantSKUClaimEvidence(ctx, row.NamespaceUID.String(), provisionalSKU)
			if err != nil {
				return false, err
			}
			if claim.VariantUID != source.UID || !scyllaTimestampEqual(claim.CreationTimestamp, source.CreationTimestamp) ||
				claim.OperationID != intent.OperationID || claim.WriteFence != source.WriteFence {
				return false, datastore.ErrConflict
			}
		}
	}
	next := *source
	if err := datastore.CloseProductVariantMutation(&next, identity, source.ResourceVersion, source.WriteFence, uuid.NewString(), committed); err != nil {
		return false, err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, &next, false)
	if err != nil {
		return false, err
	}
	if !applied {
		return false, datastore.ErrConflict
	}
	if !committed && provisionalSKU != "" {
		_, err := s.releaseAbortedProductVariantSKUClaim(ctx, identity, intent.ExpectedResourceVersion, provisionalSKU, productVariantClaimOwner{
			VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp, OperationID: intent.OperationID, WriteFence: source.WriteFence,
		})
		if err != nil {
			return false, err
		}
	}
	return committed, nil
}

// Closing an owned headless operation does not release claims or certify retirement.
func (s *scyllaDatastore) settleUnattachedProductVariantTermination(ctx context.Context, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if operationID == "" || len(operationID) > datastore.MaxProductVariantIntentBytes {
		return false, datastore.ErrInvalidArgument
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return false, err
	}
	source, err := row.source()
	if err != nil {
		return false, err
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(source.MutationIntent)
	if err != nil {
		return false, err
	}
	if intent.OperationID != operationID {
		return false, datastore.ErrConflict
	}
	if intent.Kind != datastore.ProductVariantMutationTerminate || intent.ParentUID != "" ||
		len(intent.OldClaimKeys) != 0 || len(intent.NewClaimKeys) != 0 {
		return false, datastore.ErrProjectionNotReady
	}
	boundUID, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return false, err
	}
	if boundUID != "" {
		return false, datastore.ErrProjectionNotReady
	}
	if err := datastore.RequireUnresolvedProductVariantStatus(source); err != nil {
		return false, err
	}
	committed := source.ResourceVersion == intent.NextResourceVersion
	if committed {
		if err := validateProductVariantTerminationCompletion(source, intent); err != nil {
			return false, err
		}
	} else if source.ResourceVersion != intent.ExpectedResourceVersion {
		return false, datastore.ErrRepairRequired
	}
	next := *source
	if err := datastore.CloseProductVariantMutation(&next, identity, source.ResourceVersion, source.WriteFence, uuid.NewString(), committed); err != nil {
		return false, err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, &next, true)
	if err != nil {
		return false, err
	}
	if !applied {
		return false, datastore.ErrConflict
	}
	return committed, nil
}

// The caller must own this operation or prove abandonment and hold domain guards.
func (s *scyllaDatastore) settleUnattachedProductVariantSKU(ctx context.Context, identity datastore.ProductVariantIdentity, operationID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if operationID == "" || len(operationID) > datastore.MaxProductVariantIntentBytes {
		return false, datastore.ErrInvalidArgument
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, identity)
	if err != nil {
		return false, err
	}
	source, err := row.source()
	if err != nil {
		return false, err
	}
	intent, err := datastore.DecodeProductVariantMutationIntent(source.MutationIntent)
	if err != nil {
		return false, err
	}
	if intent.OperationID != operationID {
		return false, datastore.ErrConflict
	}
	value, err := provisionalProductVariantSKUClaim(intent, source.WriteFence)
	if err != nil {
		return false, err
	}
	if intent.ParentUID != "" {
		return false, datastore.ErrProjectionNotReady
	}
	boundUID, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return false, err
	}
	if boundUID != "" || source.DeletionTimestamp != nil {
		return false, datastore.ErrProjectionNotReady
	}
	if err := datastore.RequireUnresolvedProductVariantStatus(source); err != nil {
		return false, err
	}
	owner := productVariantClaimOwner{
		VariantUID: source.UID, CreationTimestamp: source.CreationTimestamp,
		OperationID: operationID, WriteFence: source.WriteFence,
	}
	committed := source.ResourceVersion == intent.NextResourceVersion
	if committed {
		if source.SKU != value {
			return false, datastore.ErrRepairRequired
		}
		digest, err := datastore.ProductVariantMutationDigest(source)
		if err != nil || digest != intent.CandidateDigest {
			return false, datastore.ErrRepairRequired
		}
		claim, err := s.readProductVariantSKUClaimEvidence(ctx, row.NamespaceUID.String(), value)
		if err != nil {
			return false, err
		}
		if claim.VariantUID != owner.VariantUID || !scyllaTimestampEqual(claim.CreationTimestamp, owner.CreationTimestamp) ||
			claim.OperationID != owner.OperationID || claim.WriteFence != owner.WriteFence {
			return false, datastore.ErrConflict
		}
	} else if source.ResourceVersion != intent.ExpectedResourceVersion || source.SKU != "" {
		return false, datastore.ErrRepairRequired
	}
	next := *source
	if err := datastore.CloseProductVariantMutation(&next, identity, source.ResourceVersion, source.WriteFence, uuid.NewString(), committed); err != nil {
		return false, err
	}
	applied, err := s.compareProductVariantSourceClosure(ctx, row, &next, false)
	if err != nil {
		return false, err
	}
	if !applied {
		return false, datastore.ErrConflict
	}
	if !committed {
		_, err := s.reconcileFencedProductVariantSKUClaim(ctx, row.NamespaceUID.String(), value, owner)
		if err != nil {
			return false, err
		}
	}
	return committed, nil
}

func (s *scyllaDatastore) compareProductVariantSourceClosure(ctx context.Context, row *productVariantSourceRow, next *datastore.ProductVariant, pinFinalizers bool) (bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return false, err
	}
	defer release()
	owners, status, unchanged, err := s.readProductVariantSourceProtected(ctx, row)
	if err != nil || !unchanged {
		return false, err
	}
	authoredPredicate, authoredValues, unchanged, err := s.readProductVariantSourceClosureFacts(ctx, row)
	if err != nil || !unchanged {
		return false, err
	}
	query := `UPDATE product_variants_by_key SET write_fence=?,mutation_intent=null,pending_bucket=null
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=? AND pending_bucket=?
		AND owner_references=? AND status=? AND deletion_timestamp=?`
	values := []any{
		next.WriteFence, row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, row.ResourceVersion, row.WriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired, row.PendingBucket, owners, status, row.DeletionTimestamp,
	}
	if pinFinalizers {
		query += ` AND finalizers=?`
		values = append(values, row.Finalizers)
	}
	query += authoredPredicate
	values = append(values, authoredValues...)
	if err := s.checkProductVariantRetainedRecoveryAdmission(ctx); err != nil {
		return false, err
	}
	applied, err := s.session.Session.Query(query, values...).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: close unattached ProductVariant operation: %w", err)
	}
	return applied, nil
}

func (s *scyllaDatastore) readProductVariantSourceClosureFacts(ctx context.Context, row *productVariantSourceRow) (string, []any, bool, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return "", nil, false, err
	}
	defer release()
	columns := []string{"api_version", "kind", "revision", "creation_actor", "update_actor", "sku",
		"product_ref_name", "source_path", "git_commit_sha", "git_ref", "spec", "body"}
	expected := []string{row.APIVersion, row.Kind, row.Revision, row.CreationActor, row.UpdateActor, row.SKU,
		row.ProductRefName, row.SourcePath, row.GitCommitSHA, row.GitRef, row.Spec, row.Body}
	actual := make([]*string, len(columns))
	destinations := make([]any, len(columns))
	for i := range actual {
		destinations[i] = &actual[i]
	}
	var labels, annotations map[string]string
	var repositoryID *gocql.UUID
	var updated *time.Time
	var generation *int64
	destinations = append(destinations, &labels, &annotations, &repositoryID, &updated, &generation)
	err = s.session.Session.Query(`SELECT `+strings.Join(columns, ",")+`,labels,annotations,repository_id,update_timestamp,generation
		FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		row.Namespace, row.CreationTimestamp, row.UID).
		WithContext(ctx).Consistency(gocql.Serial).Scan(destinations...)
	if errors.Is(err, gocql.ErrNotFound) {
		return "", nil, false, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return "", nil, false, fmt.Errorf("scylla: read ProductVariant closure facts: %w", err)
	}
	values := make([]any, 0, len(destinations))
	predicates := make([]string, 0, len(destinations))
	for i, column := range columns {
		text := ""
		if actual[i] != nil {
			text = *actual[i]
		}
		if text != expected[i] {
			return "", nil, false, nil
		}
		predicates = append(predicates, column+"=?")
		values = append(values, actual[i])
	}
	var timestamp time.Time
	if updated != nil {
		timestamp = *updated
	}
	var counter int64
	if generation != nil {
		counter = *generation
	}
	if !reflect.DeepEqual(labels, row.Labels) || !reflect.DeepEqual(annotations, row.Annotations) ||
		!reflect.DeepEqual(repositoryID, row.RepositoryID) || !timestamp.Equal(row.UpdateTimestamp) || counter != row.Generation {
		return "", nil, false, nil
	}
	predicates = append(predicates, "labels=?", "annotations=?", "repository_id=?", "update_timestamp=?", "generation=?")
	values = append(values, labels, annotations, repositoryID, updated, generation)
	return " AND " + strings.Join(predicates, " AND "), values, true, nil
}

// Native tokens are never reused and first-SKU publication requires exact claim
// token ownership. A different authority token fences this owner's delayed write,
// even after intent closure, later source versions or late claim reservation.
func (s *scyllaDatastore) reconcileFencedProductVariantSKUClaim(ctx context.Context, namespaceUID, value string, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	scope, err := uuid.Parse(namespaceUID)
	if err != nil || scope == uuid.Nil || scope.String() != namespaceUID || !validProductVariantClaimReleaseValue(value, owner) {
		return false, datastore.ErrInvalidArgument
	}
	if owner.CreationTimestamp.IsZero() || owner.OperationID == "" || owner.WriteFence == "" {
		return false, datastore.ErrInvalidArgument
	}
	id, err := uuid.Parse(owner.VariantUID)
	if err != nil || id == uuid.Nil || id.String() != owner.VariantUID {
		return false, datastore.ErrInvalidArgument
	}
	claim, err := s.readProductVariantClaimOwner(ctx, namespaceUID, value, true)
	if errors.Is(err, datastore.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if claim.DiscoveryBucket == nil {
		return false, datastore.ErrProjectionNotReady
	}
	if *claim.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(claim.VariantUID)) {
		return false, datastore.ErrRepairRequired
	}
	if claim.VariantUID != owner.VariantUID || !scyllaTimestampEqual(claim.CreationTimestamp, owner.CreationTimestamp) ||
		claim.OperationID != owner.OperationID || claim.WriteFence != owner.WriteFence {
		return false, nil
	}
	source, err := s.readProductVariantClaimInventorySource(ctx, gocql.UUID(scope), owner)
	if err != nil {
		return false, err
	}
	if source.SKU == value || source.WriteFence == owner.WriteFence {
		return false, nil
	}
	if source.WriteFence == "" {
		return false, datastore.ErrProjectionNotReady
	}
	return s.compareProductVariantClaimRelease(ctx, namespaceUID, value, true, owner)
}

func (s *scyllaDatastore) readProductVariantClaimInventorySource(ctx context.Context, namespaceUID gocql.UUID, owner productVariantClaimOwner) (*datastore.ProductVariant, error) {
	row, err := s.readProductVariantClaimInventorySourceRow(ctx, namespaceUID, owner)
	if err != nil {
		return nil, err
	}
	return row.source()
}

func (s *scyllaDatastore) readProductVariantClaimInventorySourceRow(ctx context.Context, namespaceUID gocql.UUID, owner productVariantClaimOwner) (*productVariantSourceRow, error) {
	ctx, release, err := s.variantOperationBudget.Begin(ctx, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer release()
	var namespace string
	var created time.Time
	err = s.session.Session.Query(`SELECT namespace,creation_timestamp FROM product_variants_by_uid WHERE uid=?`, mustParseUUID(owner.VariantUID)).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&namespace, &created)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: locate ProductVariant claim authority: %w", err)
	}
	if !scyllaTimestampEqual(created, owner.CreationTimestamp) {
		return nil, datastore.ErrRepairRequired
	}
	row, err := s.readProductVariantSource(ctx, namespace, created, owner.VariantUID)
	if errors.Is(err, datastore.ErrNotFound) {
		return nil, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return nil, err
	}
	if row.NamespaceUID != namespaceUID {
		return nil, datastore.ErrRepairRequired
	}
	return row, nil
}
