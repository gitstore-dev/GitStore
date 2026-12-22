// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

type productParentRelationPreimageKey struct{}
type productParentNextSourceIdentityKey struct{}

func validateProductParentLifecycle(previous, candidate *datastore.Product) error {
	if previous == nil || candidate == nil || candidate.DeletionTimestamp == nil || candidate.DeletionTimestamp.IsZero() ||
		(previous.DeletionTimestamp != nil && !previous.DeletionTimestamp.Equal(*candidate.DeletionTimestamp)) {
		return datastore.ErrConflict
	}
	before, after := *previous, *candidate
	after.NamespaceUID = before.NamespaceUID
	after.CreationTimestamp = before.CreationTimestamp
	after.ResourceVersion = before.ResourceVersion
	after.DeletionTimestamp = before.DeletionTimestamp
	after.Finalizers = before.Finalizers
	after.UpdateTimestamp = before.UpdateTimestamp
	after.UpdateActor = before.UpdateActor
	before.MutationOperationID, after.MutationOperationID = "", ""
	if !reflect.DeepEqual(before, after) {
		return datastore.ErrProjectionNotReady
	}
	return nil
}

func withProductParentRelationPreimage(ctx context.Context, head *datastore.ProductVariantRelationHead) context.Context {
	if head == nil {
		return ctx
	}
	copy := *head
	copy.Intent = append([]byte(nil), head.Intent...)
	return context.WithValue(ctx, productParentRelationPreimageKey{}, &copy)
}

func productParentRelationPreimage(ctx context.Context) *datastore.ProductVariantRelationHead {
	head, _ := ctx.Value(productParentRelationPreimageKey{}).(*datastore.ProductVariantRelationHead)
	if head == nil {
		return nil
	}
	copy := *head
	copy.Intent = append([]byte(nil), head.Intent...)
	return &copy
}

// Product relation rows represent an empty intent as nil. Older frozen Product
// mutation payloads can contain the JSON bytes "null"; normalize only a local
// copy before comparing or using it as a CAS preimage.
func normalizedProductParentRelationHead(head *datastore.ProductVariantRelationHead) *datastore.ProductVariantRelationHead {
	if head == nil {
		return nil
	}
	copy := *head
	copy.Intent = append([]byte(nil), head.Intent...)
	if bytes.Equal(copy.Intent, []byte("null")) {
		copy.Intent = nil
	}
	return &copy
}

func validateProductParentIntentPreimage(intent productMutationIntent, frozen *datastore.ProductVariantRelationHead) error {
	frozen = normalizedProductParentRelationHead(frozen)
	if frozen == nil || intent.OperationID == "" || (intent.Operation != "update" && intent.Operation != "update-status" && intent.Operation != "delete") ||
		validateProductVariantUnstartedRelation(frozen) != nil || frozen.Epoch >= math.MaxInt64-1 ||
		frozen.Key.NamespaceUID != intent.NamespaceUID.String() || frozen.Key.ProductUID != intent.ProductUID.String() ||
		frozen.ResourceVersion != intent.ExpectedResourceVersion {
		return datastore.ErrRepairRequired
	}
	return nil
}

func productParentTargetVersion(intent productMutationIntent) string {
	if intent.Operation == "delete" {
		return intent.ExpectedResourceVersion
	}
	return intent.TargetResourceVersion
}

func productParentGrantSuperseded(intent productMutationIntent, frozen, current *datastore.ProductVariantRelationHead) bool {
	return current != nil && frozen != nil && current.Key == frozen.Key && current.Epoch > frozen.Epoch &&
		current.OperationID != intent.OperationID
}

func (s *scyllaDatastore) checkProductParentRelationReservation(ctx context.Context, expected *datastore.ProductVariantRelationHead) error {
	if expected == nil {
		return datastore.ErrInvalidArgument
	}
	current, _, err := s.readProductVariantRelationHead(ctx, expected.Key)
	if err != nil {
		return err
	}
	if !sameProductVariantRelationHead(current, expected) {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) checkProductParentAuthorityFence(ctx context.Context, row *productRow) error {
	if row == nil || row.FenceGeneration < 1 || row.MutationOperationID == "" {
		return datastore.ErrProjectionNotReady
	}
	state, generation, owner, err := s.readProductNamespaceShardFence(ctx, row.NamespaceUID, row.Shard)
	if err != nil {
		return err
	}
	if state != "ACTIVE" || generation != row.FenceGeneration || owner != row.MutationOperationID {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) updateProductParentIntentAuthority(
	ctx context.Context,
	intent productMutationIntent,
	frozen, reserved *datastore.ProductVariantRelationHead,
	row *productRow,
	pending *datastore.TranslationTargetFence,
	expected string,
	previousIdentity *string,
) error {
	parent, err := decodeProductVariantParentMutation(reserved)
	if err != nil || (reserved.Phase != productVariantRelationParentLifecycle && reserved.Phase != productVariantRelationParentUpdate) ||
		parent.OperationID != intent.OperationID ||
		(reserved.Phase == productVariantRelationParentUpdate && parent.NextSourceIdentity != row.TranslationSourceIdentity) ||
		(reserved.Phase == productVariantRelationParentLifecycle && parent.SourceIdentity != row.TranslationSourceIdentity) {
		return datastore.ErrRepairRequired
	}
	kind := "lifecycle"
	if reserved.Phase == productVariantRelationParentUpdate {
		kind = "update"
	}
	applied, err := s.executeTranslationTargetCAS(ctx, parent.mutation(), func() (bool, error) {
		if err := s.mutations.injector.Inject("commit-parent-"+kind+"-authority", failureBefore); err != nil {
			return false, err
		}
		if err := commitProductRegistryMutation(ctx, scyllaProductRegistryAuthorityStore{store: s}, intent, row); err != nil {
			return false, err
		}
		if err := s.updateProductNamespaceUIDAuthority(ctx, row, intent.NamespaceUID, expected, previousIdentity); err != nil {
			return true, err
		}
		if err := s.mutations.injector.Inject("commit-parent-"+kind+"-authority", failureAfter); err != nil {
			return true, err
		}
		if err := s.mutations.injector.Inject("finish-parent-"+kind+"-authority", failureBefore); err != nil {
			return true, err
		}
		ensureFence := func() error { return s.checkProductParentAuthorityFence(ctx, row) }
		if err := s.recoverProductParentRelation(ctx, intent, frozen, true, ensureFence); err != nil {
			return true, err
		}
		return true, s.convergeProductLegacyProjection(ctx, &productRow{ResourceVersion: expected}, row)
	})
	if err := s.finishTranslationTargetSourceUpdate(ctx, row, pending, applied, err); err != nil {
		return err
	}
	if !applied {
		return datastore.ErrConflict
	}
	return nil
}

func (s *scyllaDatastore) closeProductParentLifecycleClock(
	ctx context.Context,
	intent productMutationIntent,
	payload productMutationPayload,
	ensureLease func() error,
) error {
	if payload.ParentRelation == nil || payload.Previous == nil || payload.Next == nil ||
		validateProductParentLifecycle(fromProductRow(payload.Previous), fromProductRow(payload.Next)) != nil || ensureLease == nil {
		return datastore.ErrRepairRequired
	}
	expected := productVariantParentMutationIntent{
		Key: payload.ParentRelation.Key, OperationID: intent.OperationID, Namespace: payload.Previous.Namespace,
		Name: payload.Previous.Name, CreationTimestamp: payload.Previous.CreationTimestamp,
		SourceIdentity: payload.Previous.TranslationSourceIdentity,
	}.mutation()
	clock, err := s.readTranslationTargetMutationClock(ctx, payload.Previous.Namespace)
	if err != nil || clock.Owner == "" {
		return err
	}
	owner, err := decodeTranslationTargetMutation(payload.Previous.Namespace, clock.Owner)
	if err != nil {
		return err
	}
	if owner.productVariantParentOperation() != intent.OperationID {
		return nil
	}
	owner.Revoked = false
	if !reflect.DeepEqual(owner, expected) {
		return datastore.ErrRepairRequired
	}
	if err := ensureLease(); err != nil {
		return err
	}
	return s.releaseTranslationTargetMutation(ctx, payload.Previous.Namespace, clock)
}

// Closing an unstarted grant prevents a paused publisher from acquiring the
// original relation head after recovery has classified Product authority.
func (s *scyllaDatastore) fenceProductParentRelation(
	ctx context.Context,
	intent productMutationIntent,
	frozen *datastore.ProductVariantRelationHead,
	ensureLease func() error,
) error {
	if frozen == nil {
		return nil
	}
	if ensureLease == nil || validateProductParentIntentPreimage(intent, frozen) != nil {
		return datastore.ErrRepairRequired
	}
	preimage := normalizedProductParentRelationHead(frozen)
	if err := ensureLease(); err != nil {
		return err
	}
	current, _, err := s.readProductVariantRelationHead(ctx, preimage.Key)
	if err != nil {
		return err
	}
	if sameProductVariantRelationHead(current, preimage) {
		next := *preimage
		next.Epoch++
		if err := ensureLease(); err != nil {
			return err
		}
		return s.compareProductVariantRelationHead(ctx, preimage, &next)
	}
	if productParentGrantSuperseded(intent, preimage, current) {
		return nil
	}
	if isProductVariantParentMutationPhase(current.Phase) {
		parent, err := decodeProductVariantParentMutation(current)
		if err != nil || current.Epoch != preimage.Epoch+1 || parent.OperationID != intent.OperationID ||
			parent.PreviousPhase != preimage.Phase || parent.ExpectedVersion != intent.ExpectedResourceVersion ||
			parent.NextVersion != productParentTargetVersion(intent) || current.BlockingCount != preimage.BlockingCount ||
			current.CoverageEpoch != preimage.CoverageEpoch || current.CoveragePhase != preimage.CoveragePhase {
			return datastore.ErrRepairRequired
		}
		return nil
	}
	return datastore.ErrConflict
}

// Recovery may close only the frozen grant or the matching operation. The
// shard authority fence must already have been reclaimed before this is called.
func (s *scyllaDatastore) recoverProductParentRelation(
	ctx context.Context,
	intent productMutationIntent,
	frozen *datastore.ProductVariantRelationHead,
	committed bool,
	ensureLease func() error,
) error {
	if frozen == nil {
		return nil
	}
	if ensureLease == nil || validateProductParentIntentPreimage(intent, frozen) != nil {
		return datastore.ErrRepairRequired
	}
	preimage := normalizedProductParentRelationHead(frozen)
	payload, err := decodeProductIntentPayload(intent)
	if err != nil || payload.Previous == nil || (intent.Operation != "delete" && payload.Next == nil) ||
		(intent.Operation == "delete" && payload.Next != nil) {
		return datastore.ErrRepairRequired
	}
	before, err := productVariantParentStatusDigest(fromProductRow(payload.Previous))
	if err != nil {
		return err
	}
	after := before
	if payload.Next != nil {
		after, err = productVariantParentStatusDigest(fromProductRow(payload.Next))
		if err != nil {
			return err
		}
	}
	if err := ensureLease(); err != nil {
		return err
	}
	head, _, err := s.readProductVariantRelationHead(ctx, preimage.Key)
	if err != nil {
		return err
	}
	if sameProductVariantRelationHead(head, preimage) {
		if committed {
			return datastore.ErrRepairRequired
		}
		next := *preimage
		next.Epoch++
		if err := ensureLease(); err != nil {
			return err
		}
		return s.compareProductVariantRelationHead(ctx, preimage, &next)
	}
	if !committed && productParentGrantSuperseded(intent, preimage, head) &&
		head.Phase != datastore.ProductVariantRelationRemoved && head.ResourceVersion == intent.ExpectedResourceVersion {
		return nil
	}
	if isProductVariantParentMutationPhase(head.Phase) {
		parent, err := decodeProductVariantParentMutation(head)
		if err != nil || head.Epoch != preimage.Epoch+1 || head.BlockingCount != preimage.BlockingCount ||
			head.CoverageEpoch != preimage.CoverageEpoch || head.CoveragePhase != preimage.CoveragePhase ||
			parent.OperationID != intent.OperationID || parent.PreviousPhase != preimage.Phase ||
			parent.ExpectedVersion != intent.ExpectedResourceVersion || parent.NextVersion != productParentTargetVersion(intent) ||
			parent.PreviousDigest != before || parent.NextDigest != after ||
			(intent.Operation == "delete" && head.Phase != productVariantRelationParentRemove) ||
			(intent.Operation != "delete" && head.Phase == productVariantRelationParentRemove) ||
			(intent.Operation == "update" && head.Phase != productVariantRelationParentUpdate &&
				head.Phase != productVariantRelationParentLifecycle) ||
			(intent.Operation == "update-status" && head.Phase != productVariantRelationParentStatus &&
				head.Phase != productVariantRelationParentLifecycle) ||
			payload.Previous.Namespace != parent.Namespace || payload.Previous.Name != parent.Name ||
			(payload.Next != nil && (payload.Next.Namespace != parent.Namespace || payload.Next.Name != parent.Name)) {
			return datastore.ErrRepairRequired
		}
		if head.Phase == productVariantRelationParentLifecycle &&
			validateProductParentLifecycle(fromProductRow(payload.Previous), fromProductRow(payload.Next)) != nil {
			return datastore.ErrRepairRequired
		}
		row, err := s.readProductCanonicalRow(ctx, parent.Namespace, intent.NamespaceUID, intent.CreationTimestamp, intent.ProductUID)
		if intent.Operation == "delete" && committed {
			if err == nil {
				if row.TranslationRetired == nil || !*row.TranslationRetired ||
					row.MutationOperationID != intent.OperationID {
					return datastore.ErrRepairRequired
				}
			} else if !errors.Is(err, datastore.ErrNotFound) {
				return err
			}
			if payload.Previous.TranslationSourceIdentity != parent.SourceIdentity {
				return datastore.ErrRepairRequired
			}
			next := *head
			next.Epoch++
			next.Phase, next.OperationID = datastore.ProductVariantRelationRemoved, ""
			next.Intent, err = json.Marshal(productVariantParentRetirement{Version: 1, Epoch: next.Epoch, Removal: parent})
			if err != nil {
				return err
			}
			if _, err := decodeProductVariantParentRetirement(&next); err != nil {
				return err
			}
			if err := ensureLease(); err != nil {
				return err
			}
			return s.compareProductVariantRelationHead(ctx, head, &next)
		}
		if err != nil {
			return err
		}
		if row.Namespace != parent.Namespace || row.Name != parent.Name || row.NamespaceState != "ACTIVE" ||
			row.FenceGeneration < 1 || row.TranslationRetired != nil ||
			(row.MutationOperationID != "" && row.MutationOperationID != intent.OperationID) {
			return datastore.ErrProjectionNotReady
		}
		source := fromProductRow(row)
		digest, err := productVariantParentStatusDigest(source)
		if err != nil {
			return err
		}
		version, expectedDigest, phase := intent.ExpectedResourceVersion, before, preimage.Phase
		if committed {
			version, expectedDigest = intent.TargetResourceVersion, after
			if parent.NextPhase != "" {
				phase = parent.NextPhase
			}
		}
		expectedIdentity := parent.SourceIdentity
		if committed && parent.NextSourceIdentity != "" {
			expectedIdentity = parent.NextSourceIdentity
		}
		identityMatches := row.TranslationSourceIdentity == expectedIdentity
		if !committed && !identityMatches && payload.TargetGrant != nil {
			identityMatches, err = s.matchesCanceledProductTargetIdentity(ctx, intent, payload, row.TranslationSourceIdentity)
			if err != nil {
				return err
			}
		}
		if source.ResourceVersion != version || digest != expectedDigest ||
			!identityMatches ||
			(phase == datastore.ProductVariantRelationTerminating) != (source.DeletionTimestamp != nil) {
			return datastore.ErrRepairRequired
		}
		next := *head
		next.Epoch++
		next.Phase, next.OperationID, next.Intent, next.ResourceVersion = phase, "", nil, version
		if err := ensureLease(); err != nil {
			return err
		}
		return s.compareProductVariantRelationHead(ctx, head, &next)
	}
	expected := *preimage
	expected.Epoch++
	if !committed && sameProductVariantRelationHead(head, &expected) {
		return nil
	}
	expected.Epoch++
	if committed && intent.Operation == "delete" {
		retired, err := decodeProductVariantParentRetirement(head)
		if err != nil || head.Key != preimage.Key || head.Epoch != expected.Epoch ||
			head.ResourceVersion != intent.ExpectedResourceVersion ||
			head.BlockingCount != preimage.BlockingCount || head.CoverageEpoch != preimage.CoverageEpoch ||
			head.CoveragePhase != preimage.CoveragePhase || retired.Removal.OperationID != intent.OperationID ||
			retired.Removal.PreviousDigest != before || retired.Removal.NextDigest != before ||
			retired.Removal.SourceIdentity != payload.Previous.TranslationSourceIdentity {
			return datastore.ErrRepairRequired
		}
		return nil
	}
	if committed {
		expected.ResourceVersion = productParentTargetVersion(intent)
		if payload.Next != nil && payload.Next.DeletionTimestamp != nil {
			expected.Phase = datastore.ProductVariantRelationTerminating
		}
	}
	if sameProductVariantRelationHead(head, &expected) {
		return nil
	}
	return errors.Join(datastore.ErrProjectionNotReady, datastore.ErrConflict)
}
