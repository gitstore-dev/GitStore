// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
)

func productTranslationBackfillMutation(previous, next *productRow, grant *productTranslationTargetGrant) translationTargetMutation {
	return translationTargetMutation{
		NamespaceUID: previous.NamespaceUID.String(), Namespace: previous.Namespace,
		Kind: "Product", Name: previous.Name, APIVersion: previous.APIVersion,
		UID: previous.UID.String(), CreationTimestamp: previous.CreationTimestamp,
		PreviousIdentity: productBackfillPreviousIdentity(previous), NextIdentity: next.TranslationSourceIdentity,
		CancellationToken: grant.Future.Token, Backfilling: true,
	}
}

func productBackfillPreviousIdentity(previous *productRow) *string {
	if previous.TranslationSourceIdentity == "" {
		return nil
	}
	value := previous.TranslationSourceIdentity
	return &value
}

func (s *scyllaDatastore) closeProductBackfillClock(
	ctx context.Context, payload productMutationPayload, ensureLease func() error,
) error {
	expected := productTranslationBackfillMutation(payload.Previous, payload.Next, payload.BackfillGrant)
	clock, err := s.readTranslationTargetMutationClock(ctx, expected.Namespace)
	if err != nil || clock.Owner == "" {
		return err
	}
	owner, err := decodeTranslationTargetMutation(expected.Namespace, clock.Owner)
	if err != nil {
		return err
	}
	var source translationTargetSourceRecord
	if json.Unmarshal([]byte(owner.NextIdentity), &source) != nil {
		return datastore.ErrRepairRequired
	}
	if source.MutationID != payload.Next.MutationOperationID {
		return nil
	}
	owner.Revoked = false
	if !reflect.DeepEqual(owner, expected) {
		return datastore.ErrRepairRequired
	}
	if err := ensureLease(); err != nil {
		return err
	}
	return s.releaseTranslationTargetMutation(ctx, expected.Namespace, clock)
}

func (s *scyllaDatastore) abortFrozenProductTranslationBackfill(
	ctx context.Context, intent productMutationIntent, payload productMutationPayload, ensureLease func() error,
) error {
	if ensureLease == nil ||
		validateProductTranslationBackfillGrant(ctx, payload.Previous, payload.Next, intent.OperationID, payload.BackfillGrant) != nil {
		return datastore.ErrRepairRequired
	}
	grant := payload.BackfillGrant
	closed := &datastore.TranslationTargetFence{Target: grant.Future.Target, Token: grant.RevocationToken, Phase: datastore.TranslationTargetStable}
	if grant.Before != nil {
		closed = datastore.CloneTranslationTargetFence(grant.Before)
		closed.Token = grant.RevocationToken
	}
	if err := ensureLease(); err != nil {
		return err
	}
	current, record, err := s.readTranslationTargetFence(ctx, grant.Future.Target)
	if errors.Is(err, datastore.ErrNotFound) {
		current, err = nil, nil
	}
	if err != nil {
		return err
	}
	aborted, err := datastore.PlanTranslationTargetAbort(grant.Future, grant.Future.Token, nil)
	if err != nil {
		return err
	}
	began := reflect.DeepEqual(current, grant.Future)
	if !began && !reflect.DeepEqual(current, aborted) && !reflect.DeepEqual(current, closed) {
		if !reflect.DeepEqual(current, grant.Before) {
			if !productBackfillHeadSuperseded(current, grant) {
				return datastore.ErrConflict
			}
			if err := s.closeFrozenProductTargetPending(ctx, grant, ensureLease); err != nil {
				return err
			}
			return s.closeFrozenProductTargetDiscovery(ctx, grant, ensureLease)
		}
		if err := ensureLease(); err != nil {
			return err
		}
		target := grant.Future.Target
		key, err := datastore.TranslationTargetFenceID(target)
		if err != nil {
			return err
		}
		var applied bool
		if grant.Before == nil {
			applied, err = s.translationIndexCAS(ctx,
				"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence) VALUES (?,?,?,?,?,?,'STABLE','null') IF NOT EXISTS",
				mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, grant.RevocationToken)
		} else {
			applied, err = s.translationIndexCAS(ctx,
				"UPDATE translation_target_fences_by_name SET fence_token=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
				grant.RevocationToken, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
				record.Name, record.Token, record.Phase, record.Evidence, record.Intent, record.CreationTimestamp)
		}
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
	}
	if err := s.closeFrozenProductTargetPending(ctx, grant, ensureLease); err != nil {
		return err
	}
	if began {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.abortTranslationTargetWrite(ctx, grant.Future, nil); err != nil {
			return err
		}
	}
	return s.closeFrozenProductTargetDiscovery(ctx, grant, ensureLease)
}

func productBackfillHeadSuperseded(current *datastore.TranslationTargetFence, grant *productTranslationTargetGrant) bool {
	if current == nil || grant == nil || grant.Future == nil ||
		datastore.ValidateTranslationTargetFence(current) != nil || current.Target != grant.Future.Target ||
		current.Token == grant.Future.Token || current.Token == grant.RevocationToken {
		return false
	}
	return grant.Before == nil || current.Token != grant.Before.Token
}

func (s *scyllaDatastore) recoverProductTranslationBackfill(
	ctx context.Context, intent productMutationIntent, payload productMutationPayload, ensureLease func() error,
) error {
	if ensureLease == nil ||
		validateProductTranslationBackfillGrant(ctx, payload.Previous, payload.Next, intent.OperationID, payload.BackfillGrant) != nil {
		return datastore.ErrRepairRequired
	}
	if err := ensureLease(); err != nil {
		return err
	}
	decision, err := resolveProductRegistryMutation(ctx, scyllaProductRegistryRecoveryStore{store: s}, intent, payload)
	if err != nil {
		return err
	}
	current, err := s.readProductCanonicalRow(ctx, payload.Previous.Namespace, intent.NamespaceUID, intent.CreationTimestamp, intent.ProductUID)
	if errors.Is(err, datastore.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	committed, err := classifyProductTranslationBackfill(current, payload.Previous, payload.Next, intent.OperationID)
	if err != nil {
		return err
	}
	if decision.Committed && !committed {
		if err := ensureLease(); err != nil {
			return err
		}
		applied, err := s.executeProductMutationCAS(ctx, payload.Previous,
			"UPDATE products_by_namespace_uid_shard SET translation_source_identity=? "+
				"WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? "+
				"IF resource_version=? AND mutation_operation_id=? AND translation_retired=null AND translation_source_identity=?",
			[]any{payload.Next.TranslationSourceIdentity, intent.NamespaceUID, intent.ProductShard,
				intent.CreationTimestamp, intent.ProductUID, intent.ExpectedResourceVersion,
				intent.OperationID, productBackfillPreviousIdentity(payload.Previous)})
		if err != nil {
			return err
		}
		if !applied {
			return datastore.ErrConflict
		}
		current, err = s.readProductCanonicalRow(ctx, payload.Previous.Namespace, intent.NamespaceUID, intent.CreationTimestamp, intent.ProductUID)
		if err != nil {
			return err
		}
		committed, err = classifyProductTranslationBackfill(current, payload.Previous, payload.Next, intent.OperationID)
		if err != nil || !committed {
			return datastore.ErrConflict
		}
	}
	if committed != decision.Committed {
		return datastore.ErrConflict
	}
	if !committed {
		if err := s.abortFrozenProductTranslationBackfill(ctx, intent, payload, ensureLease); err != nil {
			return err
		}
	} else {
		if err := s.closeProductBackfillClock(ctx, payload, ensureLease); err != nil {
			return err
		}
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.CompleteTranslationTargetWrite(ctx, payload.BackfillGrant.Future.Target, payload.BackfillGrant.Future.Token,
			productTranslationBackfillEvidence(payload.Next, payload.BackfillGrant)); err != nil {
			return err
		}
		if err := s.closeFrozenProductTargetPending(ctx, payload.BackfillGrant, ensureLease); err != nil {
			return err
		}
		if err := s.closeFrozenProductTargetDiscovery(ctx, payload.BackfillGrant, ensureLease); err != nil {
			return err
		}
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.convergeProductBackfillLegacySource(ctx, payload.Previous, payload.Next); err != nil {
			if !errors.Is(err, datastore.ErrConflict) {
				return err
			}
			if err := s.reconstructMissingProductLegacyProjection(ctx, current, ensureLease); err != nil {
				return err
			}
		}
	}
	if err := s.closeProductBackfillClock(ctx, payload, ensureLease); err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	if err := s.clearProductMutationPending(ctx, payload.Previous, intent.OperationID); err != nil {
		return err
	}
	if err := s.clearProductCreateNamespaceShard(ctx, payload.Previous, intent.OperationID); err != nil {
		return err
	}
	return s.finishProductMutationIntent(ctx, intent)
}

func classifyProductTranslationBackfill(current, previous, next *productRow, operation string) (bool, error) {
	if current == nil || previous == nil || next == nil ||
		(current.MutationOperationID != "" && current.MutationOperationID != operation) {
		return false, datastore.ErrConflict
	}
	before, after := *previous, *next
	before.MutationOperationID, after.MutationOperationID = current.MutationOperationID, current.MutationOperationID
	if sameProductRecoveryAuthority(current, &before) {
		return false, nil
	}
	if sameProductRecoveryAuthority(current, &after) {
		return true, nil
	}
	return false, datastore.ErrConflict
}
