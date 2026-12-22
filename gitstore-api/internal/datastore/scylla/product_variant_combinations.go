// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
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

type productVariantCombinationClaim struct {
	CanonicalBytes []byte
	Owner          productVariantClaimOwner
}

func validateProductVariantCombinationClaimPermission(permission datastore.ProductVariantCombinationClaimEvidence) error {
	key := datastore.ProductVariantRelationKey{NamespaceUID: permission.NamespaceUID, ProductUID: permission.ProductUID}
	if err := validateProductVariantRelationKey(key); err != nil {
		return err
	}
	id, err := uuid.Parse(permission.VariantUID)
	if err != nil || id == uuid.Nil || id.String() != permission.VariantUID {
		return datastore.ErrInvalidArgument
	}
	operation, err := uuid.Parse(permission.OperationID)
	if err != nil || operation == uuid.Nil || operation.String() != permission.OperationID ||
		permission.CreationTimestamp.IsZero() || permission.WriteFence == "" ||
		len(permission.CanonicalBytes)+len(permission.OperationID)+len(permission.WriteFence) >
			datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
		return datastore.ErrInvalidArgument
	}
	pairs, err := catalog.DecodeCanonicalProductVariantOptions(permission.CanonicalBytes, permission.Hash)
	if err != nil || len(pairs) == 0 {
		return datastore.ErrInvalidArgument
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantUnstartedCombinationClaim(ctx context.Context, permission datastore.ProductVariantCombinationClaimEvidence) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateProductVariantCombinationClaimPermission(permission); err != nil {
		return false, err
	}
	owner := productVariantClaimOwner{
		VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp.UTC().Truncate(time.Millisecond),
		OperationID: permission.OperationID, WriteFence: permission.WriteFence,
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// A retained row fences delayed IF NOT EXISTS grants; a DELETE cannot.
	applied, err := s.session.Session.Query(`INSERT INTO product_variant_combinations_by_key
		(namespace_uid,product_uid,combination_hash,canonical_bytes,variant_uid,creation_timestamp,operation_id,write_fence,claim_bucket)
		VALUES (?,?,?,?,?,?,?,?,?) IF NOT EXISTS`,
		mustParseUUID(permission.NamespaceUID), mustParseUUID(permission.ProductUID), permission.Hash, permission.CanonicalBytes,
		mustParseUUID(permission.VariantUID), owner.CreationTimestamp, productVariantClosedClaimPrefix+owner.OperationID,
		owner.WriteFence, productVariantClaimBucket(uuid.MustParse(permission.VariantUID))).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: close unstarted ProductVariant combination: %w", err)
	}
	if applied {
		return true, nil
	}
	current, err := s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, datastore.ErrRepairRequired
	}
	if err != nil {
		return false, err
	}
	if current.Owner.Closed && productVariantClaimOwnerMatches(&current.Owner, owner) &&
		bytes.Equal(current.CanonicalBytes, permission.CanonicalBytes) {
		return false, nil
	}
	return false, datastore.ErrConflict
}

func (s *scyllaDatastore) FreezeProductVariantNamespaceCombinationClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariantNamespaceOperation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	acquiring := operation.Kind == datastore.ProductVariantMutationUpdate
	if operation.Phase != datastore.ProductVariantNamespacePreparing ||
		(operation.Kind != datastore.ProductVariantMutationAttach && !acquiring &&
			!(operation.Kind == datastore.ProductVariantMutationCreate && operation.InitialCreate != nil)) ||
		operation.RelationPermission == nil {
		return nil, datastore.ErrInvalidArgument
	}
	before, err := encodeNamespaceCatalogOwner(operation)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(operation.Source.NamespaceUID))
	if err != nil {
		return nil, err
	}
	if fence.Epoch != operation.Epoch || fence.Pending != 1 || fence.OwnerOperation == nil {
		return nil, datastore.ErrConflict
	}
	current, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return nil, err
	}
	if current.CombinationClaimPermission != nil {
		base := current
		base.CombinationClaimPermission = operation.CombinationClaimPermission
		base.CombinationClaimBefore = operation.CombinationClaimBefore
		raw, err := encodeNamespaceCatalogOwner(base)
		if err != nil || raw != before {
			return nil, datastore.ErrConflict
		}
		return &current, nil
	}
	if operation.CombinationClaimPermission != nil || *fence.OwnerOperation != before {
		return nil, datastore.ErrConflict
	}
	var source *datastore.ProductVariant
	if operation.Kind == datastore.ProductVariantMutationCreate {
		source = operation.InitialCreate.Candidate
		if err := datastore.ValidateProductVariantSourceIndexes(source); err != nil {
			return nil, err
		}
	} else {
		row, err := s.readProductVariantSource(ctx, operation.Source.Identity.Namespace,
			operation.Source.CreationTimestamp, operation.Source.Identity.UID)
		if err != nil {
			return nil, err
		}
		source, err = row.source()
		if err != nil {
			return nil, err
		}
		if source.Name != operation.Source.Identity.Name || source.ResourceVersion != operation.Source.ResourceVersion ||
			source.TranslationTargetSource.NamespaceUID != operation.Source.NamespaceUID ||
			source.WriteFence != operation.Source.BeforeWriteFence || len(source.MutationIntent) != 0 ||
			source.DeletionTimestamp != nil {
			return nil, datastore.ErrConflict
		}
		if row.CombinationHash == nil || *row.CombinationHash != "" {
			return nil, datastore.ErrProjectionNotReady
		}
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, err
	}
	if operation.Kind == datastore.ProductVariantMutationAttach && bound != "" ||
		(operation.Kind == datastore.ProductVariantMutationCreate || acquiring) && bound != operation.RelationPermission.Key.ProductUID {
		return nil, datastore.ErrProjectionNotReady
	}
	if operation.Kind == datastore.ProductVariantMutationAttach {
		if err := datastore.RequireUnresolvedProductVariantStatus(source); err != nil {
			return nil, err
		}
	}
	head := operation.RelationPermission
	parent, err := s.readProductVariantRelationParentOptions(ctx, source.Namespace, source.ProductRefName,
		head.Key, head.ResourceVersion)
	if err != nil {
		return nil, err
	}
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return nil, datastore.ErrRepairRequired
	}
	combination, _, err := catalog.ResolveProductVariantOptionKeys(parent.Options, selected)
	if err != nil || combination == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	actual, _, err := s.readProductVariantRelationHead(ctx, head.Key)
	if err != nil {
		return nil, err
	}
	if !sameProductVariantRelationHead(actual, head) {
		return nil, datastore.ErrConflict
	}
	next := operation
	claim, err := s.readProductVariantCombinationSlot(ctx, head.Key.NamespaceUID, head.Key.ProductUID, combination.Hash)
	if err == nil {
		if !claim.Owner.Closed {
			return nil, datastore.ErrAlreadyExists
		}
		next.CombinationClaimBefore = &datastore.ProductVariantCombinationClaimEvidence{
			NamespaceUID: head.Key.NamespaceUID, ProductUID: head.Key.ProductUID,
			Hash: combination.Hash, CanonicalBytes: bytes.Clone(claim.CanonicalBytes),
			VariantUID: claim.Owner.VariantUID, CreationTimestamp: claim.Owner.CreationTimestamp,
			OperationID: claim.Owner.OperationID, WriteFence: claim.Owner.WriteFence,
		}
	} else if !errors.Is(err, datastore.ErrNotFound) {
		return nil, err
	}
	next.CombinationClaimPermission = &datastore.ProductVariantCombinationClaimEvidence{
		NamespaceUID: head.Key.NamespaceUID, ProductUID: head.Key.ProductUID,
		Hash: combination.Hash, CanonicalBytes: combination.Bytes, VariantUID: source.UID,
		CreationTimestamp: source.CreationTimestamp, OperationID: operation.OperationID, WriteFence: operation.ReservationWriteFence,
	}
	after, err := encodeNamespaceCatalogOwner(next)
	if err != nil {
		return nil, err
	}
	applied, err := s.session.Query("UPDATE "+namespaceCatalogFencesTable+
		" SET owner_operation=? WHERE uid=? IF epoch=? AND pending=? AND owner_operation=?", nil).
		WithContext(ctx).Idempotent(false).RetryPolicy(&gocql.SimpleRetryPolicy{}).
		Bind(after, mustParseUUID(operation.Source.NamespaceUID), operation.Epoch, int64(1), before).ExecCASRelease()
	if err != nil {
		return nil, fmt.Errorf("scylla: freeze Namespace combination permission: %w", err)
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	return &next, nil
}

func (s *scyllaDatastore) closeProductVariantNamespaceUnstartedCombinationClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	permission := *operation.CombinationClaimPermission
	before := operation.CombinationClaimBefore
	if before == nil {
		_, err := s.CloseProductVariantUnstartedCombinationClaim(ctx, permission)
		return err
	}
	return s.transitionProductVariantRetainedCombinationClaim(ctx, permission, *before, true)
}

func (s *scyllaDatastore) closeProductVariantNamespaceInitialCombination(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	if !productVariantNamespaceRecoveringInitialCreate(operation) || operation.CombinationClaimPermission == nil {
		return datastore.ErrInvalidArgument
	}
	permission := *operation.CombinationClaimPermission
	current, err := s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		if operation.CombinationClaimBefore != nil {
			return datastore.ErrProjectionNotReady
		}
		_, err = s.CloseProductVariantUnstartedCombinationClaim(ctx, permission)
		return err
	}
	if err != nil {
		return err
	}
	owner := productVariantClaimOwner{VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: permission.OperationID, WriteFence: permission.WriteFence}
	if before := operation.CombinationClaimBefore; before != nil && current.Owner.Closed &&
		productVariantClaimOwnerMatches(&current.Owner, productVariantClaimOwner{VariantUID: before.VariantUID,
			CreationTimestamp: before.CreationTimestamp, OperationID: before.OperationID, WriteFence: before.WriteFence}) {
		return s.closeProductVariantNamespaceUnstartedCombinationClaim(ctx, operation)
	}
	if !productVariantClaimOwnerMatches(&current.Owner, owner) || !bytes.Equal(current.CanonicalBytes, permission.CanonicalBytes) {
		return datastore.ErrConflict
	}
	if current.Owner.Closed {
		return nil
	}
	if !current.Owner.Owned || current.Owner.DiscoveryBucket == nil {
		return datastore.ErrConflict
	}
	applied, err := s.session.Session.Query(`UPDATE product_variant_combinations_by_key SET operation_id=?
		WHERE namespace_uid=? AND product_uid=? AND combination_hash=?
		IF variant_uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND canonical_bytes=? AND claim_bucket=?`,
		productVariantClosedClaimPrefix+permission.OperationID, mustParseUUID(permission.NamespaceUID),
		mustParseUUID(permission.ProductUID), permission.Hash, mustParseUUID(permission.VariantUID),
		permission.CreationTimestamp, productVariantOwnedClaimPrefix+permission.OperationID, permission.WriteFence,
		permission.CanonicalBytes, *current.Owner.DiscoveryBucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return err
	}
	if applied {
		return nil
	}
	current, err = s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
	if err != nil {
		return err
	}
	if current.Owner.Closed && productVariantClaimOwnerMatches(&current.Owner, owner) &&
		bytes.Equal(current.CanonicalBytes, permission.CanonicalBytes) {
		return nil
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) transitionProductVariantRetainedCombinationClaim(ctx context.Context, permission, before datastore.ProductVariantCombinationClaimEvidence, closed bool) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	prefix := productVariantOwnedClaimPrefix
	if closed {
		prefix = productVariantClosedClaimPrefix
	}
	applied, err := s.session.Session.Query(`UPDATE product_variant_combinations_by_key
		SET variant_uid=?,creation_timestamp=?,operation_id=?,write_fence=?,claim_bucket=?
		WHERE namespace_uid=? AND product_uid=? AND combination_hash=?
		IF variant_uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND canonical_bytes=? AND claim_bucket=?`,
		mustParseUUID(permission.VariantUID), permission.CreationTimestamp.UTC().Truncate(time.Millisecond),
		prefix+permission.OperationID, permission.WriteFence,
		productVariantClaimBucket(uuid.MustParse(permission.VariantUID)),
		mustParseUUID(permission.NamespaceUID), mustParseUUID(permission.ProductUID), permission.Hash,
		mustParseUUID(before.VariantUID), before.CreationTimestamp, productVariantClosedClaimPrefix+before.OperationID,
		before.WriteFence, before.CanonicalBytes, productVariantClaimBucket(uuid.MustParse(before.VariantUID))).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: consume frozen retained ProductVariant combination permission: %w", err)
	}
	if applied {
		if closed {
			return s.mutations.injector.Inject("close-owned-variant-retained-combination", failureAfter)
		}
		return nil
	}
	current, err := s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if current.Owner.Closed != closed || !current.Owner.Owned || !productVariantClaimOwnerMatches(&current.Owner, productVariantClaimOwner{
		VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: permission.OperationID, WriteFence: permission.WriteFence,
	}) || !bytes.Equal(current.CanonicalBytes, permission.CanonicalBytes) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantNamespaceCombinationSource(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (*productVariantSourceRow, *datastore.ProductVariant, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if operation.CombinationClaimPermission == nil {
		return nil, nil, datastore.ErrInvalidArgument
	}
	row, source, err := s.readProductVariantNamespaceSource(ctx, operation)
	if err != nil {
		return nil, nil, err
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return nil, nil, err
	}
	// ATTACH claims for an unbound, unresolved source; an acquiring UPDATE for
	// a source already bound to the claim's Product without an assignment.
	expectedBound := ""
	if operation.Kind == datastore.ProductVariantMutationUpdate {
		expectedBound = operation.CombinationClaimPermission.ProductUID
	}
	if bound != expectedBound || source.DeletionTimestamp != nil || row.CombinationHash == nil || *row.CombinationHash != "" {
		return nil, nil, datastore.ErrConflict
	}
	if expectedBound == "" {
		if err := datastore.RequireUnresolvedProductVariantStatus(source); err != nil {
			return nil, nil, err
		}
	}
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return nil, nil, datastore.ErrRepairRequired
	}
	canonical, err := catalog.EncodeProductVariantOptions(selected)
	if err != nil || canonical.Hash != operation.CombinationClaimPermission.Hash ||
		!bytes.Equal(canonical.Bytes, operation.CombinationClaimPermission.CanonicalBytes) {
		return nil, nil, datastore.ErrConflict
	}
	return row, source, nil
}

func (s *scyllaDatastore) ReserveProductVariantNamespaceCombinationClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	grant, err := s.prepareProductVariantNamespaceCombinationClaim(ctx, operation)
	if err != nil {
		return err
	}
	return grant()
}

func (s *scyllaDatastore) prepareProductVariantNamespaceCombinationClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) (func() error, error) {
	var source *datastore.ProductVariant
	if operation.Kind == datastore.ProductVariantMutationCreate {
		if operation.InitialCreate == nil || operation.CombinationClaimPermission == nil || operation.RelationPermission == nil {
			return nil, datastore.ErrInvalidArgument
		}
		if err := s.validateProductVariantNamespaceInitialGrant(ctx, operation); err != nil {
			return nil, err
		}
		source = operation.InitialCreate.Candidate
	} else {
		var err error
		_, source, err = s.readProductVariantNamespaceCombinationSource(ctx, operation)
		if err != nil {
			return nil, err
		}
		if err := s.validateProductVariantNamespacePendingSource(ctx, operation, source, true); err != nil {
			return nil, err
		}
	}
	head, _, err := s.readProductVariantRelationHead(ctx, operation.RelationPermission.Key)
	if err != nil {
		return nil, err
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, head.Key, head.Epoch, operation.OperationID)
	if err != nil {
		return nil, err
	}
	// Attaching adds this variant as a blocking dependent; acquiring keeps it.
	wasBlocking, delta := false, int64(1)
	if operation.Kind == datastore.ProductVariantMutationUpdate {
		wasBlocking, delta = true, 0
	}
	if intent.WasBlocking != wasBlocking || intent.BlockingDelta != delta || intent.ParentTerminating {
		return nil, datastore.ErrConflict
	}
	if operation.Kind == datastore.ProductVariantMutationCreate {
		expected, err := productVariantNamespaceAttachmentRelationGrant(operation)
		if err != nil {
			return nil, err
		}
		if !sameProductVariantRelationHead(head, expected) {
			return nil, datastore.ErrConflict
		}
	}
	parent, err := s.readProductVariantRelationParentOptions(ctx, source.Namespace, source.ProductRefName,
		head.Key, operation.RelationPermission.ResourceVersion)
	if err != nil {
		return nil, err
	}
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return nil, datastore.ErrRepairRequired
	}
	combination, _, err := catalog.ResolveProductVariantOptionKeys(parent.Options, selected)
	if err != nil || combination == nil || combination.Hash != operation.CombinationClaimPermission.Hash ||
		!bytes.Equal(combination.Bytes, operation.CombinationClaimPermission.CanonicalBytes) {
		return nil, datastore.ErrProjectionNotReady
	}
	permission := *operation.CombinationClaimPermission
	permission.CanonicalBytes = bytes.Clone(permission.CanonicalBytes)
	var before *datastore.ProductVariantCombinationClaimEvidence
	if operation.CombinationClaimBefore != nil {
		captured := *operation.CombinationClaimBefore
		captured.CanonicalBytes = bytes.Clone(captured.CanonicalBytes)
		before = &captured
	}
	return func() error {
		if before != nil {
			return s.transitionProductVariantRetainedCombinationClaim(ctx, permission, *before, false)
		}
		return s.reserveProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID,
			&catalog.CanonicalProductVariantOptions{Hash: permission.Hash, Bytes: permission.CanonicalBytes},
			productVariantClaimOwner{VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
				OperationID: permission.OperationID, WriteFence: permission.WriteFence, Owned: true})
	}, nil
}

func (s *scyllaDatastore) CloseProductVariantNamespaceCombinationClaim(ctx context.Context, operation datastore.ProductVariantNamespaceOperation) error {
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	_, source, err := s.readProductVariantNamespaceCombinationSource(ctx, operation)
	if err != nil {
		return err
	}
	if source.WriteFence != operation.Source.RevocationFence || len(source.MutationIntent) != 0 {
		return datastore.ErrConflict
	}
	permission := *operation.CombinationClaimPermission
	current, err := s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		if operation.CombinationClaimBefore != nil {
			return datastore.ErrProjectionNotReady
		}
		_, err = s.CloseProductVariantUnstartedCombinationClaim(ctx, permission)
		return err
	}
	if err != nil {
		return err
	}
	if before := operation.CombinationClaimBefore; before != nil && current.Owner.Closed &&
		productVariantClaimOwnerMatches(&current.Owner, productVariantClaimOwner{VariantUID: before.VariantUID,
			CreationTimestamp: before.CreationTimestamp, OperationID: before.OperationID, WriteFence: before.WriteFence}) {
		return s.closeProductVariantNamespaceUnstartedCombinationClaim(ctx, operation)
	}
	owner := productVariantClaimOwner{VariantUID: permission.VariantUID, CreationTimestamp: permission.CreationTimestamp,
		OperationID: permission.OperationID, WriteFence: permission.WriteFence}
	if !productVariantClaimOwnerMatches(&current.Owner, owner) || !bytes.Equal(current.CanonicalBytes, permission.CanonicalBytes) {
		return datastore.ErrConflict
	}
	if current.Owner.Closed {
		return nil
	}
	if !current.Owner.Owned {
		return datastore.ErrProjectionNotReady
	}
	if err := s.mutations.injector.Inject("close-owned-variant-combination", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(`UPDATE product_variant_combinations_by_key SET operation_id=?
		WHERE namespace_uid=? AND product_uid=? AND combination_hash=?
		IF variant_uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND canonical_bytes=? AND claim_bucket=?`,
		productVariantClosedClaimPrefix+permission.OperationID, mustParseUUID(permission.NamespaceUID),
		mustParseUUID(permission.ProductUID), permission.Hash, mustParseUUID(permission.VariantUID),
		permission.CreationTimestamp, productVariantOwnedClaimPrefix+permission.OperationID, permission.WriteFence,
		permission.CanonicalBytes, *current.Owner.DiscoveryBucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: close Namespace-owned ProductVariant combination: %w", err)
	}
	if applied {
		return s.mutations.injector.Inject("close-owned-variant-combination", failureAfter)
	}
	current, err = s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrConflict
	}
	if err != nil {
		return err
	}
	if !current.Owner.Closed || !productVariantClaimOwnerMatches(&current.Owner, owner) {
		return datastore.ErrConflict
	}
	return nil
}

// Callers supply verified complete parent selections under domain/head guards.
// Canonical encoding and ownership alone do not establish completeness/readiness.
func (s *scyllaDatastore) reserveProductVariantCombination(ctx context.Context, namespaceUID, productUID string, combination *catalog.CanonicalProductVariantOptions, owner productVariantClaimOwner) error {
	if owner.Owned {
		return datastore.ErrInvalidArgument
	}
	return s.reserveProductVariantCombinationSlot(ctx, namespaceUID, productUID, combination, owner)
}

func (s *scyllaDatastore) reserveProductVariantCombinationSlot(ctx context.Context, namespaceUID, productUID string, combination *catalog.CanonicalProductVariantOptions, owner productVariantClaimOwner) error {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return err
	}
	if owner.Closed || strings.HasPrefix(owner.OperationID, productVariantClosedClaimFormat) ||
		strings.HasPrefix(owner.OperationID, productVariantOwnedClaimFormat) {
		return datastore.ErrInvalidArgument
	}
	namespace, err := uuid.Parse(namespaceUID)
	if err != nil || namespace == uuid.Nil || namespace.String() != namespaceUID {
		return datastore.ErrInvalidArgument
	}
	product, err := uuid.Parse(productUID)
	if err != nil || product == uuid.Nil || product.String() != productUID {
		return datastore.ErrInvalidArgument
	}
	id, err := uuid.Parse(owner.VariantUID)
	if err != nil || id == uuid.Nil || id.String() != owner.VariantUID || combination == nil ||
		owner.CreationTimestamp.IsZero() || owner.OperationID == "" || owner.WriteFence == "" ||
		len(owner.OperationID) > datastore.MaxProductVariantIntentBytes ||
		len(owner.WriteFence) > datastore.MaxProductVariantIntentBytes-len(owner.OperationID) ||
		len(combination.Bytes) > datastore.MaxProductVariantIntentBytes-len(owner.OperationID)-len(owner.WriteFence) {
		return datastore.ErrInvalidArgument
	}
	pairs, err := catalog.DecodeCanonicalProductVariantOptions(combination.Bytes, combination.Hash)
	if err != nil {
		return datastore.ErrInvalidArgument
	}
	if len(pairs) == 0 {
		return datastore.ErrProjectionNotReady
	}
	storedOperation := owner.OperationID
	if owner.Owned {
		operation, err := uuid.Parse(owner.OperationID)
		if err != nil || operation == uuid.Nil || operation.String() != owner.OperationID ||
			len(combination.Bytes)+len(owner.OperationID)+len(owner.WriteFence) >
				datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
			return datastore.ErrInvalidArgument
		}
		storedOperation = productVariantOwnedClaimPrefix + owner.OperationID
	}
	created := owner.CreationTimestamp.UTC().Truncate(time.Millisecond)
	bucket := productVariantClaimBucket(id)
	applied, err := s.session.Session.Query(`INSERT INTO product_variant_combinations_by_key
		(namespace_uid,product_uid,combination_hash,canonical_bytes,variant_uid,creation_timestamp,operation_id,write_fence,claim_bucket)
		VALUES (?,?,?,?,?,?,?,?,?) IF NOT EXISTS`,
		gocql.UUID(namespace), gocql.UUID(product), combination.Hash, combination.Bytes, gocql.UUID(id), created,
		storedOperation, owner.WriteFence, bucket).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: reserve ProductVariant combination: %w", err)
	}
	if applied {
		return nil
	}
	current, err := s.readProductVariantCombinationSlot(ctx, namespaceUID, productUID, combination.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrRepairRequired
	}
	if err != nil {
		return err
	}
	if current.Owner.Closed {
		if current.Owner.VariantUID == owner.VariantUID {
			return datastore.ErrConflict
		}
		return datastore.ErrProjectionNotReady
	}
	if !bytes.Equal(current.CanonicalBytes, combination.Bytes) {
		return datastore.ErrRepairRequired
	}
	if current.Owner.VariantUID != owner.VariantUID || !scyllaTimestampEqual(current.Owner.CreationTimestamp, created) ||
		current.Owner.OperationID != owner.OperationID || current.Owner.WriteFence != owner.WriteFence {
		return datastore.ErrConflict
	}
	if owner.Owned && !current.Owner.Owned {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func (s *scyllaDatastore) readProductVariantCombination(ctx context.Context, namespaceUID, productUID, hash string) (*productVariantCombinationClaim, error) {
	claim, err := s.readProductVariantCombinationSlot(ctx, namespaceUID, productUID, hash)
	if err != nil {
		return nil, err
	}
	if claim.Owner.Closed {
		return nil, datastore.ErrProjectionNotReady
	}
	return claim, nil
}

func (s *scyllaDatastore) readProductVariantCombinationSlot(ctx context.Context, namespaceUID, productUID, hash string) (*productVariantCombinationClaim, error) {
	claim, err := s.readProductVariantCombinationRecord(ctx, namespaceUID, productUID, hash)
	if err != nil {
		return nil, err
	}
	if claim.Owner.DiscoveryBucket == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	if *claim.Owner.DiscoveryBucket != productVariantClaimBucket(uuid.MustParse(claim.Owner.VariantUID)) {
		return nil, datastore.ErrRepairRequired
	}
	return claim, nil
}

func (s *scyllaDatastore) readProductVariantCombinationRecord(ctx context.Context, namespaceUID, productUID, hash string) (*productVariantCombinationClaim, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	namespace, err := uuid.Parse(namespaceUID)
	if err != nil || namespace == uuid.Nil || namespace.String() != namespaceUID {
		return nil, datastore.ErrInvalidArgument
	}
	product, err := uuid.Parse(productUID)
	if err != nil || product == uuid.Nil || product.String() != productUID || !validProductVariantCombinationHash(hash) {
		return nil, datastore.ErrInvalidArgument
	}
	var claim productVariantCombinationClaim
	var id gocql.UUID
	err = s.session.Session.Query(`SELECT canonical_bytes,variant_uid,creation_timestamp,operation_id,write_fence,claim_bucket
		FROM product_variant_combinations_by_key WHERE namespace_uid=? AND product_uid=? AND combination_hash=?`,
		gocql.UUID(namespace), gocql.UUID(product), hash).
		WithContext(ctx).Consistency(gocql.Serial).Scan(&claim.CanonicalBytes, &id, &claim.Owner.CreationTimestamp,
		&claim.Owner.OperationID, &claim.Owner.WriteFence, &claim.Owner.DiscoveryBucket)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, datastore.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("scylla: read ProductVariant combination: %w", err)
	}
	if id == (gocql.UUID{}) || claim.Owner.CreationTimestamp.IsZero() || claim.Owner.OperationID == "" || claim.Owner.WriteFence == "" ||
		len(claim.Owner.OperationID) > datastore.MaxProductVariantIntentBytes ||
		len(claim.Owner.WriteFence) > datastore.MaxProductVariantIntentBytes-len(claim.Owner.OperationID) ||
		len(claim.CanonicalBytes) > datastore.MaxProductVariantIntentBytes-len(claim.Owner.OperationID)-len(claim.Owner.WriteFence) {
		return nil, datastore.ErrRepairRequired
	}
	pairs, err := catalog.DecodeCanonicalProductVariantOptions(claim.CanonicalBytes, hash)
	if err != nil || len(pairs) == 0 {
		return nil, datastore.ErrRepairRequired
	}
	claim.Owner.VariantUID = id.String()
	if err := decodeProductVariantClaimOperation(&claim.Owner, uuid.UUID(id)); err != nil {
		return nil, err
	}
	return &claim, nil
}

func (s *scyllaDatastore) releaseRetiredProductVariantCombination(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion, namespaceUID, productUID, hash string, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateProductVariantClaimRelease(identity, expectedVersion, owner); err != nil {
		return false, err
	}
	namespace, err := uuid.Parse(namespaceUID)
	if err != nil || namespace == uuid.Nil || namespace.String() != namespaceUID {
		return false, datastore.ErrInvalidArgument
	}
	product, err := uuid.Parse(productUID)
	if err != nil || product == uuid.Nil || product.String() != productUID || !validProductVariantCombinationHash(hash) {
		return false, datastore.ErrInvalidArgument
	}
	source, err := s.readRetiredProductVariantClaimSource(ctx, identity, expectedVersion, owner)
	if err != nil {
		return false, err
	}
	if source.TranslationTargetSource.NamespaceUID != namespaceUID {
		return false, datastore.ErrConflict
	}
	return s.compareProductVariantCombinationRelease(ctx, namespaceUID, productUID, hash, owner)
}

// The original UPDATE image must have empty selections or durable non-assignment
// authority. A closed, non-reused token fences its provisional publication.
func (s *scyllaDatastore) releaseAbortedProductVariantCombination(ctx context.Context, identity datastore.ProductVariantIdentity, expectedVersion string, key datastore.ProductVariantRelationKey, hash, previousHash string, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateProductVariantClaimRelease(identity, expectedVersion, owner); err != nil {
		return false, err
	}
	if err := validateProductVariantRelationKey(key); err != nil || !validProductVariantCombinationHash(hash) ||
		(previousHash != "" && (!validProductVariantCombinationHash(previousHash) || previousHash == hash)) {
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
	if source.TranslationTargetSource.NamespaceUID != key.NamespaceUID ||
		!scyllaTimestampEqual(source.CreationTimestamp, owner.CreationTimestamp) {
		return false, datastore.ErrConflict
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return false, err
	}
	if bound != key.ProductUID || source.ResourceVersion != expectedVersion || source.DeletionTimestamp != nil ||
		source.WriteFence == "" || source.WriteFence == owner.WriteFence || len(source.MutationIntent) != 0 {
		return false, datastore.ErrRepairRequired
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return false, datastore.ErrRepairRequired
	}
	if previousHash != "" {
		if row.CombinationHash == nil || *row.CombinationHash != previousHash {
			return false, datastore.ErrRepairRequired
		}
	} else if len(pairs) != 0 && (row.CombinationHash == nil || *row.CombinationHash != "") {
		return false, datastore.ErrRepairRequired
	}
	return s.compareProductVariantCombinationRelease(ctx, key.NamespaceUID, key.ProductUID, hash, owner)
}

func (s *scyllaDatastore) releaseSupersededProductVariantCombination(ctx context.Context, head *datastore.ProductVariantRelationHead, previousHash, nextHash string) (bool, error) {
	if head == nil || !validProductVariantCombinationHash(previousHash) || !validProductVariantCombinationHash(nextHash) || previousHash == nextHash {
		return false, datastore.ErrInvalidArgument
	}
	intent, err := datastore.DecodeProductVariantRelationIntent(head, head.Key, head.Epoch, head.OperationID)
	if err != nil {
		return false, err
	}
	row, err := s.readProductVariantSourceRowForIdentity(ctx, intent.Mutation.Identity)
	if err != nil {
		return false, err
	}
	source, err := row.source()
	if err != nil {
		return false, err
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil {
		return false, err
	}
	if row.NamespaceUID.String() != head.Key.NamespaceUID || bound != head.Key.ProductUID ||
		source.ResourceVersion != intent.Mutation.NextResourceVersion || source.DeletionTimestamp != nil ||
		row.CombinationHash == nil || *row.CombinationHash != nextHash || source.WriteFence == "" ||
		source.WriteFence == intent.VariantWriteFence || len(source.MutationIntent) != 0 {
		return false, datastore.ErrRepairRequired
	}
	old, err := s.readProductVariantCombinationSlot(ctx, head.Key.NamespaceUID, head.Key.ProductUID, previousHash)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return false, err
	}
	if old.Owner.VariantUID != source.UID || !scyllaTimestampEqual(old.Owner.CreationTimestamp, source.CreationTimestamp) {
		return false, nil
	}
	// Read ownership before checking the head so a later operation cannot turn
	// a newly acquired same-UID claim into this operation's cleanup target.
	actual, _, err := s.readProductVariantRelationHead(ctx, head.Key)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(actual, head) {
		return false, datastore.ErrConflict
	}
	return s.compareProductVariantCombinationRelease(ctx, head.Key.NamespaceUID, head.Key.ProductUID, previousHash, old.Owner)
}

func (s *scyllaDatastore) releaseAbortedProductVariantAttachmentCombination(ctx context.Context, mutation datastore.ProductVariantMutationIntent, key datastore.ProductVariantRelationKey, hash string, owner productVariantClaimOwner) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := validateProductVariantClaimRelease(mutation.Identity, mutation.ExpectedResourceVersion, owner); err != nil {
		return false, err
	}
	if mutation.Kind != datastore.ProductVariantMutationAttach || mutation.ParentUID != key.ProductUID ||
		mutation.OperationID != owner.OperationID || len(mutation.OldClaimKeys) != 0 ||
		len(mutation.NewClaimKeys) != 1 || mutation.NewClaimKeys[0] != "combination:"+hash {
		return false, datastore.ErrInvalidArgument
	}
	if err := validateProductVariantRelationKey(key); err != nil || !validProductVariantCombinationHash(hash) {
		return false, datastore.ErrInvalidArgument
	}
	source, err := s.readProductVariantSourceForIdentity(ctx, mutation.Identity)
	if err != nil {
		return false, err
	}
	if source.TranslationTargetSource.NamespaceUID != key.NamespaceUID ||
		!scyllaTimestampEqual(source.CreationTimestamp, owner.CreationTimestamp) {
		return false, datastore.ErrConflict
	}
	if source.ResourceVersion != mutation.ExpectedResourceVersion || source.DeletionTimestamp != nil ||
		source.WriteFence == "" || source.WriteFence == owner.WriteFence || len(source.MutationIntent) != 0 {
		return false, datastore.ErrRepairRequired
	}
	if err := datastore.ValidateProductVariantAttachment(source, mutation); err != nil {
		return false, err
	}
	pairs, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil || len(pairs) == 0 {
		return false, datastore.ErrRepairRequired
	}
	canonical, err := catalog.EncodeProductVariantOptions(pairs)
	if err != nil || canonical.Hash != hash {
		return false, datastore.ErrRepairRequired
	}
	return s.compareProductVariantCombinationRelease(ctx, key.NamespaceUID, key.ProductUID, hash, owner)
}

func (s *scyllaDatastore) compareProductVariantCombinationRelease(ctx context.Context, namespaceUID, productUID, hash string, owner productVariantClaimOwner) (bool, error) {
	ctx, release, err := s.beginProductVariantClaim(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	claim, err := s.readProductVariantCombinationSlot(ctx, namespaceUID, productUID, hash)
	if errors.Is(err, datastore.ErrNotFound) {
		// Absence does not revoke a previously captured IF NOT EXISTS grant.
		return false, datastore.ErrProjectionNotReady
	}
	if err != nil {
		return false, err
	}
	if claim.Owner.VariantUID != owner.VariantUID || !scyllaTimestampEqual(claim.Owner.CreationTimestamp, owner.CreationTimestamp) ||
		claim.Owner.OperationID != owner.OperationID || claim.Owner.WriteFence != owner.WriteFence {
		return false, nil
	}
	if claim.Owner.Closed {
		return true, nil
	}
	operation, parseErr := uuid.Parse(owner.OperationID)
	if parseErr != nil || operation == uuid.Nil || operation.String() != owner.OperationID ||
		len(claim.CanonicalBytes)+len(owner.OperationID)+len(owner.WriteFence) >
			datastore.MaxProductVariantIntentBytes-len(productVariantClosedClaimPrefix) {
		return false, datastore.ErrRepairRequired
	}
	// Retain a closed row so delayed grants cannot recreate either pending or owned claims.
	statement := `UPDATE product_variant_combinations_by_key SET operation_id=?
		WHERE namespace_uid=? AND product_uid=? AND combination_hash=?
		IF variant_uid=? AND creation_timestamp=? AND operation_id=? AND write_fence=? AND canonical_bytes=? AND claim_bucket=?`
	storedOperation := owner.OperationID
	if claim.Owner.Owned {
		storedOperation = productVariantOwnedClaimPrefix + owner.OperationID
	}
	values := []any{
		productVariantClosedClaimPrefix + owner.OperationID, mustParseUUID(namespaceUID), mustParseUUID(productUID), hash, mustParseUUID(owner.VariantUID),
		owner.CreationTimestamp.UTC().Truncate(time.Millisecond), storedOperation, owner.WriteFence,
		claim.CanonicalBytes, *claim.Owner.DiscoveryBucket,
	}
	applied, err := s.session.Session.Query(statement, values...).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return false, fmt.Errorf("scylla: release qualified ProductVariant combination: %w", err)
	}
	if applied {
		return true, nil
	}
	current, err := s.readProductVariantCombinationSlot(ctx, namespaceUID, productUID, hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return false, datastore.ErrProjectionNotReady
	}
	if err == nil && current.Owner.Closed && productVariantClaimOwnerMatches(&current.Owner, owner) {
		return true, nil
	}
	return false, err
}

func validProductVariantCombinationHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for i := range hash {
		if (hash[i] < '0' || hash[i] > '9') && (hash[i] < 'a' || hash[i] > 'f') {
			return false
		}
	}
	return true
}

// qualifyProductVariantNamespaceAcquiredCombination proves a committed
// acquiring UPDATE: the source, still bound to the claim's Product, records
// the claimed hash its unchanged selections encode, and the claim is owned by
// this operation's grant.
func (s *scyllaDatastore) qualifyProductVariantNamespaceAcquiredCombination(ctx context.Context, operation datastore.ProductVariantNamespaceOperation,
	row *productVariantSourceRow, source *datastore.ProductVariant) error {
	permission := operation.CombinationClaimPermission
	if permission == nil || operation.RelationPermission == nil || row.CombinationHash == nil || *row.CombinationHash != permission.Hash {
		return datastore.ErrRepairRequired
	}
	bound, err := datastore.ProductVariantBoundProductUID(source.OwnerReferences)
	if err != nil || bound != permission.ProductUID || bound != operation.RelationPermission.Key.ProductUID {
		return datastore.ErrRepairRequired
	}
	selected, err := catalog.DecodeProductVariantOptionKeyPairs(source.Spec)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	canonical, err := catalog.EncodeProductVariantOptions(selected)
	if err != nil || canonical.Hash != permission.Hash || !bytes.Equal(canonical.Bytes, permission.CanonicalBytes) {
		return datastore.ErrRepairRequired
	}
	claim, err := s.readProductVariantCombinationSlot(ctx, permission.NamespaceUID, permission.ProductUID, permission.Hash)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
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
	return nil
}
