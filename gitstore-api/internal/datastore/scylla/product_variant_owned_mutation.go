// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"fmt"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

// runProductVariantSourceMutation commits candidate over the live source
// current through one owned Namespace operation. It is the only Scylla writer
// for UPDATE and TERMINATE: every guard (Namespace owner, relation head, first
// SKU claim, source clock and translation target) is frozen before the
// coordinating handoff and reserved after it, so owned recovery can always
// prove commit or abort without an ownerless Namespace fence.
func (s *scyllaDatastore) runProductVariantSourceMutation(ctx context.Context, current, candidate *datastore.ProductVariant,
	kind datastore.ProductVariantMutationKind) (result error) {
	if current == nil || candidate == nil {
		return datastore.ErrInvalidArgument
	}
	if kind != datastore.ProductVariantMutationUpdate && kind != datastore.ProductVariantMutationTerminate &&
		kind != datastore.ProductVariantMutationStatus {
		return datastore.ErrInvalidArgument
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	identity := datastore.ProductVariantIdentity{Namespace: current.Namespace, Name: current.Name, UID: current.UID}
	label := "owned ProductVariant " + string(kind)
	step := func(name string, err error) error { return fmt.Errorf("%s %s: %w", label, name, err) }
	owner, err := s.ReserveProductVariantNamespaceOperation(ctx, datastore.ProductVariantNamespaceRequest{
		Identity: identity, CreationTimestamp: current.CreationTimestamp, ResourceVersion: current.ResourceVersion,
		OperationID: uuid.NewString(), Kind: kind,
	})
	if err != nil {
		return step("reserve-operation", err)
	}
	reserved := *owner
	defer func() {
		if result == nil {
			return
		}
		recoveryCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
		defer stop()
		if err := s.recoverProductVariantNamespaceOperation(recoveryCtx, reserved.Source.NamespaceUID, reserved.Epoch, reserved.OperationID); err != nil {
			result = datastore.NewRepairRequiredError(datastore.MutationStep{
				Operation: string(kind), ResourceKind: "ProductVariant", ResourceUID: identity.UID,
				Projection: namespaceCatalogFencesTable, Action: "recover_owned_mutation",
			}, result, err)
		}
	}()

	// A STATUS parent observation binds the candidate's Product owner; every
	// other kind keeps the current binding.
	bindings := current.OwnerReferences
	if kind == datastore.ProductVariantMutationStatus {
		bindings = candidate.OwnerReferences
	}
	bound, err := datastore.ProductVariantBoundProductUID(bindings)
	if err != nil {
		return step("bound-product", err)
	}
	if bound != "" {
		head, err := s.ensureProductVariantRelationHead(ctx, datastore.ProductVariantRelationKey{
			NamespaceUID: owner.Source.NamespaceUID, ProductUID: bound,
		})
		if err != nil {
			return step("read-relation-head", err)
		}
		if owner, err = s.FreezeProductVariantNamespaceRelation(ctx, *owner, head); err != nil {
			return step("freeze-relation", err)
		}
	}
	firstSKU := kind == datastore.ProductVariantMutationUpdate && current.SKU == "" && candidate.SKU != ""
	if firstSKU {
		if owner, err = s.FreezeProductVariantNamespaceSKUClaim(ctx, *owner, candidate.SKU); err != nil {
			return step("freeze-sku-claim", err)
		}
	}
	digest, err := productVariantCandidateDigest(kind, candidate)
	if err != nil {
		return step("digest", err)
	}
	intent := datastore.ProductVariantMutationIntent{
		OperationID: owner.OperationID, Identity: identity, Kind: kind,
		ExpectedResourceVersion: current.ResourceVersion, NextResourceVersion: candidate.ResourceVersion,
		CandidateDigest: digest,
	}
	if permission := owner.RelationPermission; permission != nil {
		intent.ParentUID, intent.ParentEpoch = permission.Key.ProductUID, permission.Epoch+1
	}
	if firstSKU {
		intent.NewClaimKeys = []string{"sku:" + candidate.SKU}
	}
	if owner, err = s.FreezeProductVariantNamespaceMutation(ctx, *owner, intent); err != nil {
		return step("freeze-mutation", err)
	}
	if owner, err = s.FreezeProductVariantNamespaceSourceClock(ctx, *owner); err != nil {
		return step("freeze-source-clock", err)
	}
	if owner, err = s.FreezeProductVariantNamespaceTarget(ctx, *owner); err != nil {
		return step("freeze-target", err)
	}
	contentDigest, err := translation.TargetContentDigestStringSpec(ctx, candidate.APIVersion, candidate.Kind, string(candidate.Spec), candidate.Body)
	if err != nil {
		return step("content-digest", err)
	}
	before := owner.TargetPermission.Before
	if owner, err = s.FreezeProductVariantNamespaceTargetWrite(ctx, *owner, datastore.TranslationTargetWriteIntent{
		ID: owner.OperationID, PreviousUID: identity.UID, NextUID: identity.UID,
		ExpectedResourceVersion: current.ResourceVersion, SourceDigest: contentDigest,
		Backfilling: before == nil || before.Evidence == nil, CreationTimestamp: current.CreationTimestamp,
	}); err != nil {
		return step("freeze-target-write", err)
	}
	if owner, err = s.AdvanceProductVariantNamespaceOperation(ctx, *owner); err != nil {
		return step("advance", err)
	}

	if permission := owner.RelationPermission; permission != nil {
		if _, err := s.ReserveProductVariantNamespaceRelation(ctx, *owner, datastore.ProductVariantRelationIntent{
			Mutation: *owner.MutationPermission, ParentResourceVersion: permission.ResourceVersion,
		}); err != nil {
			return step("reserve-relation", err)
		}
	}
	source, err := s.ReserveProductVariantNamespaceSource(ctx, *owner, *owner.MutationPermission)
	if err != nil {
		return step("reserve-source", err)
	}
	if firstSKU {
		if err := s.ReserveProductVariantNamespaceSKUClaim(ctx, *owner); err != nil {
			return step("reserve-sku-claim", err)
		}
	}
	if permission := owner.RelationPermission; permission != nil {
		// Bind the parent intent to this source fence, after re-qualifying the
		// parent at the frozen head version. A terminating parent still admits
		// status and termination of its variants, never authored updates.
		if _, err := s.readProductVariantRelationParent(ctx, current.Namespace, current.ProductRefName,
			permission.Key, permission.ResourceVersion, kind != datastore.ProductVariantMutationUpdate); err != nil {
			return step("qualify-parent", err)
		}
		if err := s.bindProductVariantRelationSource(ctx, permission.Key, owner.MutationPermission.ParentEpoch, owner.OperationID); err != nil {
			return step("bind-relation", err)
		}
	}
	if err := s.ReserveProductVariantNamespaceSourceClock(ctx, *owner); err != nil {
		return step("reserve-source-clock", err)
	}
	if _, err := s.ReserveProductVariantNamespaceTarget(ctx, *owner); err != nil {
		return step("reserve-target", err)
	}
	if err := s.publishProductVariantNamespaceSource(ctx, *owner, source, candidate); err != nil {
		return step("publish-source product_variants_by_key", err)
	}
	if err := s.recoverProductVariantNamespaceOperation(ctx, owner.Source.NamespaceUID, owner.Epoch, owner.OperationID); err != nil {
		return step("recover", err)
	}
	verified, err := s.verifyProductVariantMutation(ctx, *owner)
	if err != nil {
		return step("verify", err)
	}
	*candidate = *verified
	return nil
}

// publishProductVariantNamespaceSource is the owned commit point: one CAS from
// the reserved source (expected version, reservation fence and intent) to the
// candidate at the next version. Fence, intent and source identity are kept so
// owned recovery, not this writer, closes the token and settles every guard.
func (s *scyllaDatastore) publishProductVariantNamespaceSource(ctx context.Context, owner datastore.ProductVariantNamespaceOperation,
	reserved, candidate *datastore.ProductVariant) error {
	if owner.Phase != datastore.ProductVariantNamespaceCoordinating || owner.MutationPermission == nil || reserved == nil {
		return datastore.ErrInvalidArgument
	}
	mutation := *owner.MutationPermission
	var (
		next *datastore.ProductVariant
		err  error
	)
	if owner.Kind == datastore.ProductVariantMutationTerminate || owner.Kind == datastore.ProductVariantMutationStatus {
		// Termination and status keep authored content; the candidate already
		// carries the lifecycle or controller-owned status change.
		if candidate.ResourceVersion != mutation.NextResourceVersion ||
			(owner.Kind == datastore.ProductVariantMutationTerminate) != (candidate.DeletionTimestamp != nil) {
			return datastore.ErrInvalidArgument
		}
		terminated := *candidate
		terminated.WriteFence, terminated.MutationIntent = reserved.WriteFence, reserved.MutationIntent
		terminated.TranslationTargetSource = reserved.TranslationTargetSource
		next = &terminated
	} else if claim := owner.SKUClaimPermission; claim != nil {
		next, _, err = datastore.PrepareProductVariantMutationCommitWithSKUClaim(reserved, candidate, mutation.ExpectedResourceVersion,
			owner.ReservationWriteFence, datastore.ProductVariantSKUClaimEvidence{
				NamespaceUID: claim.NamespaceUID, SKU: claim.SKU, VariantUID: claim.VariantUID,
				CreationTimestamp: claim.CreationTimestamp, OperationID: claim.OperationID, WriteFence: claim.WriteFence,
			})
	} else {
		next, _, err = datastore.PrepareProductVariantMutationCommit(reserved, candidate, mutation.ExpectedResourceVersion, owner.ReservationWriteFence)
	}
	if err != nil {
		return err
	}
	row, err := s.readProductVariantSource(ctx, owner.Source.Identity.Namespace, owner.Source.CreationTimestamp, owner.Source.Identity.UID)
	if err != nil {
		return err
	}
	image := toProductVariantRow(next)
	image.CreationTimestamp = row.CreationTimestamp
	image.TranslationSourceIdentity = row.TranslationSourceIdentity
	if err := setProductVariantDiscovery(image); err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("publish-owned-variant-source", failureBefore); err != nil {
		return err
	}
	applied, err := s.session.Session.Query(`UPDATE product_variants_by_key SET generation=?,resource_version=?,revision=?,
		update_timestamp=?,update_actor=?,labels=?,annotations=?,owner_references=?,finalizers=?,deletion_timestamp=?,
		source_path=?,git_commit_sha=?,git_ref=?,spec=?,body=?,status=?,sku=?,
		namespace_bucket=?,global_bucket=?,parent_name_bucket=?,parent_uid_bucket=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?
		IF namespace_uid=? AND name=? AND resource_version=? AND write_fence=? AND mutation_intent=?
		AND translation_source_identity=? AND translation_retired=?`,
		image.Generation, image.ResourceVersion, image.Revision,
		image.UpdateTimestamp, image.UpdateActor, image.Labels, image.Annotations, image.OwnerReferences, image.Finalizers, image.DeletionTimestamp,
		image.SourcePath, image.GitCommitSHA, image.GitRef, image.Spec, image.Body, image.Status, image.SKU,
		image.NamespaceBucket, image.GlobalBucket, image.ParentNameBucket, image.ParentUIDBucket,
		row.Namespace, row.CreationTimestamp, row.UID,
		row.NamespaceUID, row.Name, mutation.ExpectedResourceVersion, owner.ReservationWriteFence, row.MutationIntent,
		row.TranslationSourceIdentity, row.TranslationRetired).
		WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).MapScanCAS(make(map[string]any))
	if err != nil {
		return fmt.Errorf("scylla: publish owned ProductVariant source: %w", err)
	}
	if !applied {
		// A lost acknowledgement leaves the exact candidate published.
		current, readErr := s.readProductVariantSource(ctx, row.Namespace, row.CreationTimestamp, row.UID.String())
		if readErr == nil {
			if published, sourceErr := current.source(); sourceErr == nil && published.ResourceVersion == mutation.NextResourceVersion &&
				published.WriteFence == owner.ReservationWriteFence {
				if got, digestErr := productVariantCandidateDigest(owner.Kind, published); digestErr == nil && got == mutation.CandidateDigest {
					return s.mutations.injector.Inject("publish-owned-variant-source", failureAfter)
				}
			}
		}
		return datastore.ErrConflict
	}
	return s.mutations.injector.Inject("publish-owned-variant-source", failureAfter)
}

// verifyProductVariantMutation is the post-close verifier: after owned recovery
// released the Namespace, the source must carry the frozen candidate at the
// next version with the token closed.
func (s *scyllaDatastore) verifyProductVariantMutation(ctx context.Context, owner datastore.ProductVariantNamespaceOperation) (*datastore.ProductVariant, error) {
	mutation := owner.MutationPermission
	if mutation == nil {
		return nil, datastore.ErrProjectionNotReady
	}
	row, err := s.readProductVariantSource(ctx, owner.Source.Identity.Namespace, owner.Source.CreationTimestamp, owner.Source.Identity.UID)
	if err != nil {
		return nil, err
	}
	current, err := row.source()
	if err != nil {
		return nil, err
	}
	digest, err := productVariantCandidateDigest(owner.Kind, current)
	if err != nil {
		return nil, err
	}
	if current.ResourceVersion != mutation.NextResourceVersion || digest != mutation.CandidateDigest ||
		len(current.MutationIntent) != 0 || current.WriteFence == owner.ReservationWriteFence {
		return nil, fmt.Errorf("%w: ProductVariant %s %s did not commit the frozen candidate", datastore.ErrConflict, current.UID, owner.Kind)
	}
	return current, nil
}

// runProductVariantRemoval retires a terminating source through one owned
// REMOVE operation: the frozen retirement releases the name, SKU and
// combination claims, closes discovery and retires the UID only after owned
// recovery proves the source retired.
func (s *scyllaDatastore) runProductVariantRemoval(ctx context.Context, current *datastore.ProductVariant) (result error) {
	if current == nil || current.DeletionTimestamp == nil {
		return datastore.ErrConflict
	}
	ctx, cancel := context.WithTimeout(ctx, namespaceCatalogReservationTimeout)
	defer cancel()
	kind := datastore.ProductVariantMutationRemove
	identity := datastore.ProductVariantIdentity{Namespace: current.Namespace, Name: current.Name, UID: current.UID}
	step := func(name string, err error) error { return fmt.Errorf("owned ProductVariant REMOVE %s: %w", name, err) }
	owner, err := s.ReserveProductVariantNamespaceOperation(ctx, datastore.ProductVariantNamespaceRequest{
		Identity: identity, CreationTimestamp: current.CreationTimestamp, ResourceVersion: current.ResourceVersion,
		OperationID: uuid.NewString(), Kind: kind,
	})
	if err != nil {
		return step("reserve-operation", err)
	}
	reserved := *owner
	defer func() {
		if result == nil {
			return
		}
		recoveryCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), namespaceRepositoryReleaseTimeout)
		defer stop()
		if err := s.recoverProductVariantNamespaceOperation(recoveryCtx, reserved.Source.NamespaceUID, reserved.Epoch, reserved.OperationID); err != nil {
			result = datastore.NewRepairRequiredError(datastore.MutationStep{
				Operation: string(kind), ResourceKind: "ProductVariant", ResourceUID: identity.UID,
				Projection: namespaceCatalogFencesTable, Action: "recover_owned_removal",
			}, result, err)
		}
	}()
	bound, err := datastore.ProductVariantBoundProductUID(current.OwnerReferences)
	if err != nil {
		return step("bound-product", err)
	}
	if bound != "" {
		head, err := s.ensureProductVariantRelationHead(ctx, datastore.ProductVariantRelationKey{
			NamespaceUID: owner.Source.NamespaceUID, ProductUID: bound,
		})
		if err != nil {
			return step("read-relation-head", err)
		}
		if owner, err = s.FreezeProductVariantNamespaceRelation(ctx, *owner, head); err != nil {
			return step("freeze-relation", err)
		}
	}
	if owner, err = s.FreezeProductVariantNamespaceRetirement(ctx, *owner); err != nil {
		return step("freeze-retirement", err)
	}
	intent := datastore.ProductVariantMutationIntent{
		OperationID: owner.OperationID, Kind: kind, Identity: identity,
		ExpectedResourceVersion: current.ResourceVersion,
	}
	if permission := owner.RelationPermission; permission != nil {
		intent.ParentUID, intent.ParentEpoch = permission.Key.ProductUID, permission.Epoch+1
	}
	if owner, err = s.FreezeProductVariantNamespaceMutation(ctx, *owner, intent); err != nil {
		return step("freeze-mutation", err)
	}
	if owner, err = s.FreezeProductVariantNamespaceSourceClock(ctx, *owner); err != nil {
		return step("freeze-source-clock", err)
	}
	if owner, err = s.FreezeProductVariantNamespaceTarget(ctx, *owner); err != nil {
		return step("freeze-target", err)
	}
	if owner, err = s.FreezeProductVariantNamespaceTargetWrite(ctx, *owner, datastore.TranslationTargetWriteIntent{
		ID: owner.OperationID, PreviousUID: identity.UID, ExpectedResourceVersion: current.ResourceVersion,
		CreationTimestamp: current.CreationTimestamp, Deleting: true,
	}); err != nil {
		return step("freeze-target-write", err)
	}
	if owner, err = s.AdvanceProductVariantNamespaceOperation(ctx, *owner); err != nil {
		return step("advance", err)
	}
	if permission := owner.RelationPermission; permission != nil {
		if _, err := s.ReserveProductVariantNamespaceRelation(ctx, *owner, datastore.ProductVariantRelationIntent{
			Mutation: *owner.MutationPermission, ParentResourceVersion: permission.ResourceVersion, BlockingDelta: -1,
		}); err != nil {
			return step("reserve-relation", err)
		}
	}
	if _, err := s.ReserveProductVariantNamespaceSource(ctx, *owner, *owner.MutationPermission); err != nil {
		return step("reserve-source", err)
	}
	if err := s.BindProductVariantNamespaceRetirementRelation(ctx, *owner); err != nil {
		return step("bind-retirement-relation", err)
	}
	if err := s.ReserveProductVariantNamespaceSourceClock(ctx, *owner); err != nil {
		return step("reserve-source-clock", err)
	}
	if _, err := s.ReserveProductVariantNamespaceTarget(ctx, *owner); err != nil {
		return step("reserve-target", err)
	}
	if err := s.PublishProductVariantNamespaceRetirement(ctx, *owner); err != nil {
		return step("publish-retirement product_variants_by_key", err)
	}
	if err := s.recoverProductVariantNamespaceOperation(ctx, owner.Source.NamespaceUID, owner.Epoch, owner.OperationID); err != nil {
		return step("recover", err)
	}
	if _, err := s.getProductVariantByKey(ctx, identity.Namespace, current.CreationTimestamp, mustParseUUID(identity.UID)); !errors.Is(err, datastore.ErrNotFound) {
		if err == nil {
			err = fmt.Errorf("%w: ProductVariant %s is still live after REMOVE", datastore.ErrConflict, identity.UID)
		}
		return step("verify", err)
	}
	return nil
}

// recoverProductVariantNamespaceOperation drives owned recovery to a terminal
// result. A recovery pass that saves bounded owner-projection progress returns
// ErrProjectionNotReady so the next pass reloads it; each pass advances at least
// one page, so the retry budget bounds the work.
func (s *scyllaDatastore) recoverProductVariantNamespaceOperation(ctx context.Context, namespaceUID string, epoch int64, operationID string) error {
	const passes = 16
	var err error
	for range passes {
		err = s.RecoverProductVariantNamespaceOperation(ctx, namespaceUID, epoch, operationID)
		if !errors.Is(err, datastore.ErrProjectionNotReady) {
			return err
		}
	}
	return err
}

// productVariantCandidateDigest is the digest owned recovery compares for kind:
// STATUS binds controller-owned status, every other kind the authored envelope.
func productVariantCandidateDigest(kind datastore.ProductVariantMutationKind, variant *datastore.ProductVariant) (string, error) {
	if kind == datastore.ProductVariantMutationStatus {
		return datastore.ProductVariantStatusMutationDigest(variant)
	}
	return datastore.ProductVariantMutationDigest(variant)
}
