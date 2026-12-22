// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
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
	if kind != datastore.ProductVariantMutationUpdate && kind != datastore.ProductVariantMutationTerminate {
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
		if err := s.RecoverProductVariantNamespaceOperation(recoveryCtx, reserved.Source.NamespaceUID, reserved.Epoch, reserved.OperationID); err != nil {
			result = datastore.NewRepairRequiredError(datastore.MutationStep{
				Operation: string(kind), ResourceKind: "ProductVariant", ResourceUID: identity.UID,
				Projection: namespaceCatalogFencesTable, Action: "recover_owned_mutation",
			}, result, err)
		}
	}()

	bound, err := datastore.ProductVariantBoundProductUID(current.OwnerReferences)
	if err != nil {
		return step("bound-product", err)
	}
	if bound != "" {
		head, _, err := s.readProductVariantRelationHead(ctx, datastore.ProductVariantRelationKey{
			NamespaceUID: owner.Source.NamespaceUID, ProductUID: bound,
		})
		if err != nil {
			return step("read-relation-head", err)
		}
		if owner, err = s.FreezeProductVariantNamespaceRelation(ctx, *owner, head); err != nil {
			return step("freeze-relation", err)
		}
	}
	firstSKU := current.SKU == "" && candidate.SKU != ""
	if firstSKU {
		if owner, err = s.FreezeProductVariantNamespaceSKUClaim(ctx, *owner, candidate.SKU); err != nil {
			return step("freeze-sku-claim", err)
		}
	}
	digest, err := datastore.ProductVariantMutationDigest(candidate)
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
	if err := s.ReserveProductVariantNamespaceSourceClock(ctx, *owner); err != nil {
		return step("reserve-source-clock", err)
	}
	if _, err := s.ReserveProductVariantNamespaceTarget(ctx, *owner); err != nil {
		return step("reserve-target", err)
	}
	if err := s.publishProductVariantNamespaceSource(ctx, *owner, source, candidate); err != nil {
		return step("publish-source", err)
	}
	if err := s.RecoverProductVariantNamespaceOperation(ctx, owner.Source.NamespaceUID, owner.Epoch, owner.OperationID); err != nil {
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
	if claim := owner.SKUClaimPermission; claim != nil {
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
				if got, digestErr := datastore.ProductVariantMutationDigest(published); digestErr == nil && got == mutation.CandidateDigest {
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
	digest, err := datastore.ProductVariantMutationDigest(current)
	if err != nil {
		return nil, err
	}
	if current.ResourceVersion != mutation.NextResourceVersion || digest != mutation.CandidateDigest ||
		len(current.MutationIntent) != 0 || current.WriteFence == owner.ReservationWriteFence {
		return nil, fmt.Errorf("%w: ProductVariant %s %s did not commit the frozen candidate", datastore.ErrConflict, current.UID, owner.Kind)
	}
	return current, nil
}
