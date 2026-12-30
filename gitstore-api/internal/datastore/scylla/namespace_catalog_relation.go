// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

func (s *scyllaDatastore) FreezeProductVariantNamespaceRelation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, before *datastore.ProductVariantRelationHead) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.Phase != datastore.ProductVariantNamespacePreparing {
		return nil, datastore.ErrInvalidArgument
	}
	if err := validateProductVariantUnstartedRelation(before); err != nil {
		return nil, err
	}
	if before.Key.NamespaceUID != operation.Source.NamespaceUID {
		return nil, datastore.ErrInvalidArgument
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.OwnerOperation == nil || fence.Epoch != operation.Epoch || fence.Pending != 1 {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.RelationPermission != nil {
		base := current
		base.RelationPermission = operation.RelationPermission
		encoded, err := encodeNamespaceCatalogOwner(base)
		if err != nil || encoded != raw || !sameProductVariantRelationHead(current.RelationPermission, before) {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if *fence.OwnerOperation != raw || operation.RelationPermission != nil {
		return nil, datastore.ErrConflict
	}
	head, _, err := s.readProductVariantRelationHead(ctx, before.Key)
	if err != nil {
		return nil, err
	}
	if !sameProductVariantRelationHead(head, before) {
		return nil, datastore.ErrConflict
	}
	permission := operation.Source
	var source *datastore.ProductVariant
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if operation.InitialCreate == nil {
			return nil, datastore.ErrProjectionNotReady
		}
		source = operation.InitialCreate.Candidate
		if err := datastore.ValidateProductVariantSourceIndexes(source); err != nil {
			return nil, err
		}
	} else {
		row, err := s.readProductVariantSource(ctx, permission.Identity.Namespace, permission.CreationTimestamp, permission.Identity.UID)
		if err != nil {
			return nil, err
		}
		source, err = row.source()
		if err != nil {
			return nil, err
		}
		if source.Name != permission.Identity.Name || source.ResourceVersion != permission.ResourceVersion ||
			source.TranslationTargetSource.NamespaceUID != permission.NamespaceUID ||
			source.WriteFence != permission.BeforeWriteFence || len(source.MutationIntent) != 0 {
			return nil, datastore.ErrConflict
		}
	}
	boundUID, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if boundUID != "" && boundUID != before.Key.ProductUID ||
		operation.Kind == datastore.ProductVariantMutationCreate && boundUID != before.Key.ProductUID {
		return nil, datastore.ErrConflict
	}
	cleanup := operation.Kind == datastore.ProductVariantMutationStatus || operation.Kind == datastore.ProductVariantMutationTerminate ||
		operation.Kind == datastore.ProductVariantMutationRemove
	if _, err := s.readProductVariantRelationParent(ctx, source.Namespace, source.ProductRefName, before.Key, head.ResourceVersion, cleanup); err != nil {
		return nil, err
	}
	next := operation
	frozen := *head
	frozen.Intent = nil
	next.RelationPermission = &frozen
	encoded, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(encoded, mustParseUUID(permission.NamespaceUID), operation.Epoch, int64(1), raw).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze Namespace Product-head permission: %w", err)
	}
	if !applied {
		current, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(permission.NamespaceUID))
		if err != nil {
			return nil, err
		}
		if current.OwnerOperation == nil || *current.OwnerOperation != encoded {
			return nil, datastore.ErrConflict
		}
	}
	return &next, nil
}

func (s *scyllaDatastore) ReserveProductVariantNamespaceRelation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantRelationIntent) (*datastore.ProductVariantRelationHead, error) {
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	reserve, err := s.prepareProductVariantNamespaceRelationReservation(ctx, operation, intent)
	if err != nil {
		return nil, err
	}
	return reserve()
}

func (s *scyllaDatastore) CloseProductVariantNamespaceRelation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantRelationHead, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if operation.RelationPermission == nil || operation.MutationPermission == nil || operation.Phase != datastore.ProductVariantNamespaceCoordinating {
		return nil, datastore.ErrInvalidArgument
	}
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return nil, err
	}
	defer cancel()
	row, source, committed, err := s.readProductVariantNamespaceSettlementSource(ctx, operation)
	if err != nil {
		return nil, err
	}
	if row.Kind != "ProductVariant" {
		return nil, datastore.ErrRepairRequired
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return nil, datastore.ErrConflict
	}
	retired := committed && operation.Kind == datastore.ProductVariantMutationRemove
	attached := committed && operation.Kind == datastore.ProductVariantMutationAttach
	if retired {
		if err := s.qualifyProductVariantUIDRetirement(ctx, source); err != nil {
			return nil, err
		}
	}
	if permission := operation.SKUClaimPermission; permission != nil {
		if committed {
			if err := s.qualifyProductVariantNamespaceCommittedSKU(ctx, operation, source); err != nil {
				return nil, err
			}
		} else {
			if source.SKU != "" || source.DeletionTimestamp != nil {
				return nil, datastore.ErrConflict
			}
			claim, err := s.readProductVariantClaimOwner(ctx, permission.NamespaceUID, permission.SKU, true)
			if errors.Is(err, datastore.ErrNotFound) {
				return nil, datastore.ErrProjectionNotReady
			}
			if err != nil {
				return nil, err
			}
			if !claim.Closed || !productVariantClaimOwnerMatches(claim, productVariantClaimOwner{
				VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence,
			}) {
				return nil, datastore.ErrConflict
			}
		}
	}
	if permission := operation.CombinationClaimPermission; permission != nil {
		bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
		if err != nil {
			return nil, err
		}
		if source.DeletionTimestamp != nil || row.CombinationHash == nil ||
			(!committed && (bound != "" || *row.CombinationHash != "")) ||
			(committed && (bound != permission.ProductUID || *row.CombinationHash != permission.Hash)) {
			return nil, datastore.ErrConflict
		}
		claim, err := s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
		if errors.Is(err, datastore.ErrNotFound) {
			return nil, datastore.ErrProjectionNotReady
		}
		if err != nil {
			return nil, err
		}
		if claim.Owner.Closed == committed || !claim.Owner.Owned ||
			!bytes.Equal(claim.CanonicalBytes, permission.CanonicalBytes) ||
			!productVariantClaimOwnerMatches(&claim.Owner, productVariantClaimOwner{
				VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence,
			}) {
			return nil, datastore.ErrConflict
		}
	}
	if permission := operation.SourceClockPermission; permission != nil {
		clock, err := s.loadTranslationTargetMutationClock(ctx, permission.Namespace, false)
		if err != nil {
			return nil, err
		}
		if !productVariantNamespaceCommittedClockClosed(clock, operation, source) {
			if committed {
				return nil, datastore.ErrConflict
			}
			clockOwner, err := encodeProductVariantNamespaceSourceClock(operation, row)
			if err != nil {
				return nil, err
			}
			if !productVariantNamespaceSourceClockSuperseded(clock, clockOwner, *permission, operation) {
				return nil, datastore.ErrConflict
			}
		}
	}
	if permission := operation.TargetPermission; permission != nil {
		if committed {
			if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
				return nil, err
			}
		} else {
			target, err := s.GetTranslationTargetFence(ctx, permission.Target)
			if err != nil {
				return nil, err
			}
			if !productVariantTranslationTargetClosed(target, *permission) {
				return nil, datastore.ErrConflict
			}
		}
	}
	before := *operation.RelationPermission
	current, _, err := s.readProductVariantRelationHead(ctx, before.Key)
	if err != nil {
		return nil, err
	}
	if retired || attached {
		expected, err := productVariantNamespaceCommittedRelationImage(operation)
		if err != nil {
			return nil, err
		}
		if sameProductVariantRelationHead(current, expected) ||
			(attached && productVariantNamespaceAdvancedAttachmentHead(operation, source, current, expected)) ||
			(retired && productVariantNamespaceAdvancedRetiredHead(operation, source, current, expected)) {
			return current, nil
		}
	} else {
		unstarted := before
		unstarted.Epoch++
		started := unstarted
		started.Epoch++
		if sameProductVariantRelationHead(current, &unstarted) ||
			(before.Epoch < math.MaxInt64-1 && sameProductVariantRelationHead(current, &started)) {
			return current, nil
		}
		// The source is already revoked above. An independently advanced
		// Product head can no longer grant the stale exact-image CAS, and
		// must not be overwritten by compensation.
		if current.Epoch > before.Epoch &&
			(current.OperationID == "" || isProductVariantParentMutationPhase(current.Phase)) {
			return current, nil
		}
		if sameProductVariantRelationHead(current, &before) {
			if err := s.compareProductVariantRelationHead(ctx, current, &unstarted); err != nil {
				return nil, err
			}
			return &unstarted, nil
		}
	}
	if before.Epoch >= math.MaxInt64-1 {
		return nil, datastore.ErrRepairRequired
	}
	delta := int64(0)
	switch operation.Kind {
	case datastore.ProductVariantMutationAttach:
		delta = 1
	case datastore.ProductVariantMutationRemove:
		delta = -1
	}
	expected := before
	if err := datastore.ReserveProductVariantRelation(&expected, before.Key, before.Epoch, datastore.ProductVariantRelationIntent{
		Mutation: *operation.MutationPermission, ParentResourceVersion: before.ResourceVersion, BlockingDelta: delta,
	}); err != nil {
		return nil, err
	}
	bound := expected
	if attached {
		grant, err := productVariantNamespaceAttachmentRelationGrant(operation)
		if err != nil {
			return nil, err
		}
		bound = *grant
	} else {
		pending := *source
		if committed {
			// Committed recovery preserves binding; reconstruct only the saved head grant.
			pending.ResourceVersion = operation.Source.ResourceVersion
		}
		if err := datastore.ReserveProductVariantMutation(&pending, *operation.MutationPermission, operation.ReservationWriteFence); err != nil {
			return nil, err
		}
		if err := datastore.BindProductVariantRelation(&bound, before.Key, bound.Epoch, operation.OperationID, &pending); err != nil {
			return nil, err
		}
	}
	if !sameProductVariantRelationHead(current, &expected) && !sameProductVariantRelationHead(current, &bound) {
		return nil, datastore.ErrConflict
	}
	next := bound
	if retired {
		err = datastore.FinishProductVariantRelationRetirement(&next, before.Key, next.Epoch, operation.OperationID,
			&datastore.ProductVariantRetirementEvidence{Source: source, Retired: true, DiscoveryClosed: true})
	} else {
		err = datastore.FinishProductVariantRelation(&next, before.Key, next.Epoch, operation.OperationID, source, committed)
	}
	if err != nil {
		return nil, err
	}
	next.Epoch++
	step := ""
	if retired {
		step = "settle-owned-variant-retired-parent"
	} else if attached {
		step = "settle-owned-variant-attached-parent"
	}
	if step != "" {
		if err := s.mutations.injector.Inject(step, failureBefore); err != nil {
			return nil, err
		}
	}
	if err := s.compareProductVariantRelationHead(ctx, current, &next); err != nil {
		return nil, err
	}
	if step != "" {
		if err := s.mutations.injector.Inject(step, failureAfter); err != nil {
			return nil, err
		}
	}
	return &next, nil
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceAttachment(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, row *productVariantSourceRow, source *datastore.ProductVariant) error {
	if operation.SourceGeneration == 0 {
		return datastore.ErrProjectionNotReady
	}
	if source.Generation != operation.SourceGeneration {
		return datastore.ErrRepairRequired
	}
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	permission := operation.CombinationClaimPermission
	if row.CombinationHash == nil || (permission == nil && *row.CombinationHash != "") ||
		(permission != nil && *row.CombinationHash != permission.Hash) {
		return datastore.ErrRepairRequired
	}
	expected, err := productVariantNamespaceAttachmentRelationGrant(operation)
	if err != nil {
		return err
	}
	current, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
	if err != nil {
		return err
	}
	completed, err := productVariantNamespaceCommittedRelationImage(operation)
	if err != nil {
		return err
	}
	advanced := productVariantNamespaceAdvancedAttachmentHead(operation, source, current, completed)
	if !sameProductVariantRelationHead(current, expected) && !sameProductVariantRelationHead(current, completed) && !advanced {
		if err := s.mutations.injector.Inject("verify-owned-variant-attachment-parent-conflict", failureBefore); err != nil {
			return err
		}
		return datastore.ErrConflict
	}
	parentVersion := expected.ResourceVersion
	if advanced {
		parentVersion = current.ResourceVersion
	}
	parent, err := s.readProductVariantRelationParentOptions(ctx, source.Namespace, source.ProductRefName,
		expected.Key, parentVersion)
	if err != nil {
		return err
	}
	domain, err := s.readProductVariantParentReadDomain(ctx, source.Namespace, operation.Source.NamespaceUID, parent.Parent.RepositoryID, false)
	if err != nil {
		return err
	}
	combination, _, optionErr := catalog.ResolveProductVariantOptionKeys(parent.Options, selected)
	if permission == nil {
		// Incomplete or unoffered selections may bind without claiming
		// readiness; a resolving selection only when another variant holds it.
		if optionErr == nil && combination != nil {
			holder, err := s.readProductVariantCombination(ctx, operation.Source.NamespaceUID, expected.Key.ProductUID, combination.Hash)
			if errors.Is(err, datastore.ErrNotFound) {
				return datastore.ErrProjectionNotReady
			}
			if err != nil {
				return err
			}
			if !holder.Owner.Owned || holder.Owner.VariantUID == source.UID {
				return datastore.ErrProjectionNotReady
			}
		}
	} else {
		if optionErr != nil || combination == nil {
			return datastore.ErrProjectionNotReady
		}
		if combination.Hash != permission.Hash || !bytes.Equal(combination.Bytes, permission.CanonicalBytes) {
			return datastore.ErrConflict
		}
		claim, err := s.readProductVariantCombination(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
		if errors.Is(err, datastore.ErrNotFound) {
			return datastore.ErrProjectionNotReady
		}
		if err != nil {
			return err
		}
		if !claim.Owner.Owned || !bytes.Equal(claim.CanonicalBytes, permission.CanonicalBytes) ||
			!productVariantClaimOwnerMatches(&claim.Owner, productVariantClaimOwner{
				VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence,
			}) {
			return datastore.ErrConflict
		}
	}
	if err := s.mutations.injector.Inject("verify-owned-variant-attachment-parent", failureBefore); err != nil {
		return err
	}
	checked, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
	if err != nil {
		return err
	}
	if !sameProductVariantRelationHead(current, checked) {
		return datastore.ErrConflict
	}
	checkedDomain, err := s.readProductVariantParentReadDomain(ctx, source.Namespace, operation.Source.NamespaceUID, parent.Parent.RepositoryID, true)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(domain, checkedDomain) {
		return datastore.ErrConflict
	}
	if sameProductVariantRelationHead(current, expected) {
		return nil
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	clock, err := s.loadTranslationTargetMutationClock(ctx, operation.SourceClockPermission.Namespace, false)
	if err != nil {
		return err
	}
	if !productVariantNamespaceCommittedClockClosed(clock, operation, source) {
		return datastore.ErrConflict
	}
	return nil
}

func productVariantNamespaceAdvancedAttachmentHead(operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant, current, completed *datastore.ProductVariantRelationHead) bool {
	// A later settled writer fences the old grant by epoch, even when aborted
	// without a new resource version. The accepted source, count and coverage
	// must still qualify; callers independently pin the current parent.
	return productVariantNamespaceAdvancedRelationHead(current, completed) &&
		productVariantNamespaceClosedAttachmentSource(operation, source)
}

func productVariantNamespaceAdvancedRetiredHead(operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant, current, completed *datastore.ProductVariantRelationHead) bool {
	return productVariantNamespaceAdvancedRelationHead(current, completed) &&
		productVariantNamespaceClosedRetiredSource(operation, source)
}

func productVariantNamespaceAdvancedRelationHead(current, completed *datastore.ProductVariantRelationHead) bool {
	return current.Key == completed.Key && current.Epoch > completed.Epoch && current.Phase == completed.Phase &&
		current.BlockingCount == completed.BlockingCount && current.CoverageEpoch == completed.CoverageEpoch &&
		current.CoveragePhase == completed.CoveragePhase && current.OperationID == "" && len(current.Intent) == 0 &&
		current.ResourceVersion != ""
}

func (s *scyllaDatastore) repairProductVariantNamespaceCommittedDiscovery(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	initial := operation.Kind == datastore.ProductVariantMutationCreate
	if !initial && !productVariantNamespaceAttachmentRecovery(operation) {
		return datastore.ErrInvalidArgument
	}
	readSource := s.readProductVariantNamespaceCommittedSource
	if initial {
		readSource = s.readProductVariantNamespaceInitialCommittedSource
	}
	row, source, err := readSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	productUID := ""
	if operation.RelationPermission != nil {
		productUID = operation.RelationPermission.Key.ProductUID
	}
	discovery := productVariantExpectedSourceDiscovery(row, source.ProductRefName, productUID)
	if discovery.matches(row) {
		return nil
	}
	var guard func() error
	if initial {
		guard = func() error {
			_, _, err := readSource(ctx, operation)
			return err
		}
	}
	return s.compareProductVariantSourceDiscovery(ctx, row, discovery, "repair-owned-variant-discovery", guard)
}

func (s *scyllaDatastore) publishProductVariantNamespaceParentDependent(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if !productVariantNamespaceAttachmentRecovery(operation) {
		return datastore.ErrInvalidArgument
	}
	_, source, err := s.readProductVariantNamespaceCommittedSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	expected, err := productVariantNamespaceCommittedRelationImage(operation)
	if err != nil {
		return err
	}
	head, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
	if err != nil {
		return err
	}
	if !sameProductVariantRelationHead(head, expected) && !productVariantNamespaceAdvancedAttachmentHead(operation, source, head, expected) {
		return datastore.ErrConflict
	}
	if err := s.validateProductVariantNamespaceClosedTarget(ctx, operation); err != nil {
		return err
	}
	parent, err := s.readProductVariantRelationParent(ctx, source.Namespace, source.ProductRefName, expected.Key, head.ResourceVersion, false)
	if err != nil {
		return err
	}
	checked, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
	if err != nil {
		return err
	}
	if !sameProductVariantRelationHead(head, checked) {
		return datastore.ErrConflict
	}
	references, err := decodeOwnerReferences(source.OwnerReferences)
	if err != nil {
		return err
	}
	for _, reference := range references {
		if reference.Kind != "Product" {
			continue
		}
		repositoryID := reference.RepositoryID
		if repositoryID == "" {
			repositoryID = source.RepositoryID
		}
		if repositoryID != parent.RepositoryID {
			return datastore.ErrRepairRequired
		}
		if err := s.mutations.injector.Inject("publish-owned-variant-parent-dependent", failureBefore); err != nil {
			return err
		}
		if err := s.writeProductVariantNamespaceDependent(ctx, operation.Epoch, source, reference, false); err != nil {
			return err
		}
		if err := s.verifyProductVariantNamespaceDependent(ctx, operation.Epoch, source, reference, false); err != nil {
			return err
		}
		return s.mutations.injector.Inject("publish-owned-variant-parent-dependent", failureAfter)
	}
	return datastore.ErrRepairRequired
}

func (s *scyllaDatastore) writeProductVariantNamespaceDependent(ctx context.Context, epoch int64, source *datastore.ProductVariant, reference catalog.OwnerReference, retired bool) error {
	if epoch <= 0 {
		return datastore.ErrInvalidArgument
	}
	repositoryID := reference.RepositoryID
	if repositoryID == "" {
		repositoryID = source.RepositoryID
	}
	// Prefix the empty-kind marker identity so a Translation with the same UID
	// cannot share this Variant's retained Namespace-epoch fence.
	key := translationCellLocation{
		table: ownerReferenceDependentsTable,
		columns: []string{"namespace", "repository_id", "owner_uid", "block_owner_deletion",
			"dependent_kind", "dependent_uid"},
		values: []any{source.Namespace, repositoryID, reference.UID, reference.BlockOwnerDeletion, "", "ProductVariant:" + source.UID},
	}
	values := []any{source.Namespace, repositoryID, reference.UID, reference.BlockOwnerDeletion, "ProductVariant", source.UID}
	statement := "DELETE FROM " + key.table + " WHERE " + key.predicate()
	if !retired {
		statement = `INSERT INTO owner_reference_dependents
			(namespace,repository_id,owner_uid,block_owner_deletion,dependent_kind,dependent_uid,name,resource_version)
			VALUES (?,?,?,?,?,?,?,?)`
		values = append(values, source.Name, source.ResourceVersion)
	}
	return s.writeFencedSourceProjectionWithAdmission(ctx, key, strconv.FormatInt(epoch, 10), retired, statement, values, nil)
}

func (s *scyllaDatastore) verifyProductVariantNamespaceDependent(ctx context.Context, epoch int64, source *datastore.ProductVariant, reference catalog.OwnerReference, retired bool) error {
	repositoryID := reference.RepositoryID
	if repositoryID == "" {
		repositoryID = source.RepositoryID
	}
	key := translationCellLocation{
		table: ownerReferenceDependentsTable,
		columns: []string{"namespace", "repository_id", "owner_uid", "block_owner_deletion",
			"dependent_kind", "dependent_uid"},
		values: []any{source.Namespace, repositoryID, reference.UID, reference.BlockOwnerDeletion, "", "ProductVariant:" + source.UID},
	}
	checkMarker := func() error {
		var version string
		var closed *bool
		err := s.session.Session.Query(
			"SELECT translation_coordination_version,translation_projection_retired FROM "+key.table+" WHERE "+key.predicate(), key.values...,
		).WithContext(ctx).Consistency(gocql.Serial).Scan(&version, &closed)
		if errors.Is(err, gocql.ErrNotFound) {
			return datastore.ErrProjectionNotReady
		}
		if err != nil {
			return err
		}
		if _, err := datastore.AdvanceTranslationIndexVersion(version); err != nil || closed == nil {
			return datastore.ErrRepairRequired
		}
		if version != strconv.FormatInt(epoch, 10) || *closed != retired {
			return datastore.ErrConflict
		}
		return nil
	}
	if err := checkMarker(); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("verify-owned-variant-owner-reference", failureBefore); err != nil {
		return err
	}
	values := append([]any(nil), key.values...)
	values[4], values[5] = "ProductVariant", source.UID
	var name, resourceVersion string
	err := s.session.Session.Query("SELECT name,resource_version FROM "+key.table+" WHERE "+key.predicate(), values...).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&name, &resourceVersion)
	if errors.Is(err, gocql.ErrNotFound) {
		if retired {
			return checkMarker()
		}
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if retired || name != source.Name || resourceVersion != source.ResourceVersion {
		return datastore.ErrProjectionNotReady
	}
	return checkMarker()
}

func productVariantNamespaceAttachmentRelationGrant(operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantRelationHead, error) {
	before := *operation.RelationPermission
	expected := before
	if err := datastore.ReserveProductVariantRelation(&expected, before.Key, before.Epoch, datastore.ProductVariantRelationIntent{
		Mutation: *operation.MutationPermission, ParentResourceVersion: before.ResourceVersion, BlockingDelta: 1,
	}); err != nil {
		return nil, err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(&expected, before.Key, expected.Epoch, operation.OperationID)
	if err != nil {
		return nil, err
	}
	intent.VariantWriteFence = operation.ReservationWriteFence
	expected.Intent, err = json.Marshal(intent)
	if err != nil {
		return nil, err
	}
	return &expected, nil
}

func productVariantNamespaceCommittedRelationImage(operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantRelationHead, error) {
	before := operation.RelationPermission
	if before == nil || before.Epoch >= math.MaxInt64-1 || before.BlockingCount < 0 {
		return nil, datastore.ErrRepairRequired
	}
	next := *before
	next.Epoch += 2
	switch operation.Kind {
	case datastore.ProductVariantMutationRemove:
		if before.BlockingCount == 0 {
			return nil, datastore.ErrRepairRequired
		}
		next.BlockingCount--
	case datastore.ProductVariantMutationCreate, datastore.ProductVariantMutationAttach:
		if before.BlockingCount == math.MaxInt64 {
			return nil, datastore.ErrRepairRequired
		}
		next.BlockingCount++
	default:
		return nil, datastore.ErrInvalidArgument
	}
	return &next, nil
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceBoundInitial(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant) error {
	return retryProductVariantQualification(ctx, func() error {
		return s.qualifyProductVariantNamespaceBoundInitialOnce(ctx, operation, source)
	})
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceBoundInitialOnce(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, source *datastore.ProductVariant) error {
	if operation.RelationPermission == nil || operation.MutationPermission == nil {
		return datastore.ErrProjectionNotReady
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil || bound != operation.RelationPermission.Key.ProductUID {
		return datastore.ErrConflict
	}
	if err := datastore.ValidateProductVariantProductBinding(source, bound); err != nil {
		return err
	}
	references, err := decodeOwnerReferences(source.OwnerReferences)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	blocking, ownerRepository := false, ""
	for _, reference := range references {
		if reference.Kind == "Product" && reference.UID == bound {
			blocking = reference.BlockOwnerDeletion
			ownerRepository = reference.RepositoryID
		}
	}
	if !blocking {
		return datastore.ErrProjectionNotReady
	}
	expected, err := productVariantNamespaceAttachmentRelationGrant(operation)
	if err != nil {
		return err
	}
	completed, err := productVariantNamespaceCommittedRelationImage(operation)
	if err != nil {
		return err
	}
	head, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
	if err != nil {
		return err
	}
	// A parent status or update writer may settle after this create closes its
	// relation grant. The parent then legitimately differs from the frozen
	// image, so only the create's own committed state is qualified.
	advanced := !sameProductVariantRelationHead(head, expected) && !sameProductVariantRelationHead(head, completed) &&
		productVariantNamespaceAdvancedInitialHead(operation, source, head, completed)
	if !advanced && !sameProductVariantRelationHead(head, expected) && !sameProductVariantRelationHead(head, completed) {
		return datastore.ErrConflict
	}
	if advanced || sameProductVariantRelationHead(head, completed) {
		if source.WriteFence != operation.Source.RevocationFence || operation.SourceClockPermission == nil {
			return datastore.ErrConflict
		}
		clock, err := s.loadTranslationTargetMutationClock(ctx, operation.SourceClockPermission.Namespace, false)
		if err != nil {
			return err
		}
		if !productVariantNamespaceCommittedClockClosed(clock, operation, source) {
			return datastore.ErrConflict
		}
	}
	if !advanced {
		parent, err := s.readProductVariantRelationParentOptions(ctx, source.Namespace, source.ProductRefName,
			expected.Key, operation.RelationPermission.ResourceVersion)
		if err != nil {
			return err
		}
		if ownerRepository == "" {
			ownerRepository = source.RepositoryID
		}
		if ownerRepository != parent.Parent.RepositoryID {
			return datastore.ErrConflict
		}
		selected, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
		if err != nil {
			return datastore.ErrRepairRequired
		}
		combination, _, err := catalog.ResolveProductVariantOptionKeys(parent.Options, selected)
		if permission := operation.CombinationClaimPermission; permission == nil {
			// Selections that resolve to a combination require its claim.
			if err == nil && combination != nil {
				return datastore.ErrConflict
			}
		} else if err != nil || combination == nil || combination.Hash != permission.Hash ||
			!bytes.Equal(combination.Bytes, permission.CanonicalBytes) {
			return datastore.ErrConflict
		}
	}
	if permission := operation.CombinationClaimPermission; permission != nil {
		claim, err := s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
		if err != nil {
			return err
		}
		if claim.Owner.Closed || !claim.Owner.Owned || !bytes.Equal(claim.CanonicalBytes, permission.CanonicalBytes) ||
			!productVariantClaimOwnerMatches(&claim.Owner, productVariantClaimOwner{
				VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence,
			}) {
			return datastore.ErrConflict
		}
	}
	checked, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
	if err != nil {
		return err
	}
	if !sameProductVariantRelationHead(head, checked) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) closeProductVariantNamespaceInitialRelation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, committed bool) error {
	if !productVariantNamespaceRecoveringInitialCreate(operation) || operation.RelationPermission == nil ||
		operation.MutationPermission == nil {
		return datastore.ErrInvalidArgument
	}
	before := *operation.RelationPermission
	if before.Epoch >= math.MaxInt64-1 {
		return datastore.ErrRepairRequired
	}
	bound, err := productVariantNamespaceAttachmentRelationGrant(operation)
	if err != nil {
		return err
	}
	unstarted := before
	unstarted.Epoch++
	completed := before
	completed.Epoch += 2
	if committed {
		if completed.BlockingCount == math.MaxInt64 {
			return datastore.ErrRepairRequired
		}
		completed.BlockingCount++
	}
	settle := time.Now().Add(namespaceCatalogFenceRetryWindow)
	for attempts := 0; attempts < 2; {
		current, _, err := s.readProductVariantRelationHead(ctx, before.Key)
		if err != nil {
			return err
		}
		if foreignInflight := current.OperationID != "" && current.Epoch > before.Epoch &&
			!sameProductVariantRelationHead(current, bound) && !sameProductVariantRelationHead(current, &completed); foreignInflight {
			// A parent status writer holds the head for milliseconds; wait it out
			// instead of failing the compensation of this grant.
			if !time.Now().Before(settle) {
				return datastore.ErrConflict
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		attempts++
		if sameProductVariantRelationHead(current, &completed) ||
			(!committed && sameProductVariantRelationHead(current, &unstarted)) {
			return nil
		}
		// A settled parent writer may have advanced the head past this grant. The
		// grant is then already fenced by epoch (a reserve compares the exact
		// head image), and a committed create's own count is already included.
		if committed && productVariantNamespaceAdvancedRelationHead(current, &completed) ||
			!committed && current.Epoch > unstarted.Epoch && current.OperationID == "" && len(current.Intent) == 0 &&
				!sameProductVariantRelationHead(current, bound) {
			return nil
		}
		var next *datastore.ProductVariantRelationHead
		switch {
		case !committed && sameProductVariantRelationHead(current, &before):
			next = &unstarted
		case sameProductVariantRelationHead(current, bound):
			next = &completed
		default:
			return datastore.ErrConflict
		}
		if err := s.compareProductVariantRelationHead(ctx, current, next); err != nil {
			if errors.Is(err, datastore.ErrConflict) {
				continue
			}
			return err
		}
		return nil
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) qualifyProductVariantNamespaceRetiredRelation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, row *productVariantSourceRow, source *datastore.ProductVariant) error {
	if operation.RelationPermission != nil {
		expected, err := productVariantNamespaceCommittedRelationImage(operation)
		if err != nil {
			return err
		}
		current, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
		if err != nil {
			return err
		}
		advanced := productVariantNamespaceAdvancedRetiredHead(operation, source, current, expected)
		if sameProductVariantRelationHead(current, expected) || advanced {
			if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
				return datastore.ErrConflict
			}
			if advanced {
				if _, err := s.readProductVariantRelationParent(ctx, source.Namespace, source.ProductRefName,
					current.Key, current.ResourceVersion, true); err != nil {
					return err
				}
				checked, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
				if err != nil {
					return err
				}
				if !sameProductVariantRelationHead(current, checked) {
					return datastore.ErrConflict
				}
			}
			clock, err := s.loadTranslationTargetMutationClock(ctx, operation.SourceClockPermission.Namespace, false)
			if err != nil {
				return err
			}
			if !productVariantNamespaceCommittedClockClosed(clock, operation, source) {
				return datastore.ErrConflict
			}
			return s.qualifyProductVariantUIDRetirement(ctx, source)
		}
	}
	return s.qualifyProductVariantSourceMutationHead(ctx, row, source, *operation.MutationPermission, operation.ReservationWriteFence)
}

func (s *scyllaDatastore) prepareProductVariantNamespaceRelationReservation(ctx context.Context, operation datastore.ProductVariantNamespaceOperation, intent datastore.ProductVariantRelationIntent) (func() (*datastore.ProductVariantRelationHead, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	before := operation.RelationPermission
	if operation.Phase != datastore.ProductVariantNamespaceCoordinating || before == nil ||
		intent.Mutation.OperationID != operation.OperationID || intent.Mutation.Kind != operation.Kind ||
		intent.Mutation.Identity != operation.Source.Identity ||
		(operation.Kind != datastore.ProductVariantMutationCreate && intent.Mutation.ExpectedResourceVersion != operation.Source.ResourceVersion) ||
		intent.Mutation.ParentUID != before.Key.ProductUID || intent.Mutation.ParentEpoch != before.Epoch+1 {
		return nil, datastore.ErrInvalidArgument
	}
	raw, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	if err := matchNamespaceCatalogMutation(operation, intent.Mutation); err != nil {
		return nil, err
	}
	frozen := *before
	before = &frozen
	next := frozen
	if err := datastore.ReserveProductVariantRelation(&next, before.Key, before.Epoch, intent); err != nil {
		return nil, err
	}
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if operation.InitialCreate == nil || intent.BlockingDelta != 1 {
			return nil, datastore.ErrInvalidArgument
		}
		source := operation.InitialCreate.Candidate
		if _, err := s.readProductVariantRelationParent(ctx, source.Namespace, source.ProductRefName,
			before.Key, before.ResourceVersion, false); err != nil {
			return nil, err
		}
		bound, err := productVariantNamespaceAttachmentRelationGrant(operation)
		if err != nil {
			return nil, err
		}
		next = *bound
	}
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.OwnerOperation == nil || *fence.OwnerOperation != raw || fence.Epoch != operation.Epoch || fence.Pending != 1 {
		return nil, datastore.ErrConflict
	}
	return func() (*datastore.ProductVariantRelationHead, error) {
		if err := s.mutations.injector.Inject("reserve-owned-variant-relation", failureBefore); err != nil {
			return nil, err
		}
		if err := s.compareProductVariantRelationHead(ctx, before, &next); err != nil {
			if !errors.Is(err, datastore.ErrConflict) {
				return nil, err
			}
			current, _, readErr := s.readProductVariantRelationHead(ctx, before.Key)
			if readErr != nil {
				return nil, readErr
			}
			if sameProductVariantRelationHead(current, &next) {
				return current, nil
			}
			binding, readErr := datastore.DecodeProductVariantRelationIntent(current, before.Key, next.Epoch, operation.OperationID)
			if readErr != nil || binding.VariantWriteFence != operation.ReservationWriteFence {
				return nil, err
			}
			binding.VariantWriteFence, binding.WasBlocking = "", false
			intent, readErr := json.Marshal(binding)
			if readErr != nil {
				return nil, readErr
			}
			normalized := *current
			normalized.Intent = intent
			if !sameProductVariantRelationHead(&normalized, &next) {
				return nil, err
			}
			return current, nil
		}
		return &next, nil
	}, nil
}
