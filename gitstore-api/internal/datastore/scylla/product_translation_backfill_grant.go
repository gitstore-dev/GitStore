// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/google/uuid"
)

func planProductTranslationBackfill(
	ctx context.Context, previous *productRow, operation string, before *datastore.TranslationTargetFence,
) (*productRow, *productTranslationTargetGrant, error) {
	id, err := uuid.Parse(operation)
	if err != nil || id == uuid.Nil || id.String() != operation || previous == nil ||
		previous.NamespaceUID.String() == uuid.Nil.String() || previous.UID.String() == uuid.Nil.String() ||
		previous.Shard != productNamespaceShard(previous.UID.String()) ||
		previous.NamespaceState != "ACTIVE" || previous.FenceGeneration < 1 ||
		previous.Namespace == "" || previous.Name == "" || previous.Kind != "Product" ||
		previous.ResourceVersion == "" || previous.CreationTimestamp.IsZero() ||
		previous.MutationOperationID != "" || previous.TranslationRetired != nil || previous.DeletionTimestamp != nil {
		return nil, nil, datastore.ErrRepairRequired
	}
	var old translationTargetSourceRecord
	if previous.TranslationSourceIdentity != "" {
		if len(previous.TranslationSourceIdentity) > 512 ||
			json.Unmarshal([]byte(previous.TranslationSourceIdentity), &old) != nil ||
			old.NamespaceUID != previous.NamespaceUID.String() || old.MutationID == operation ||
			(old.WriteToken != "" && !old.Invalidated) {
			return nil, nil, datastore.ErrRepairRequired
		}
	}
	target := datastore.TranslationTargetKey{
		NamespaceUID: previous.NamespaceUID.String(), APIVersion: previous.APIVersion, Kind: "Product", Name: previous.Name,
	}
	expected := ""
	if before != nil {
		if datastore.ValidateTranslationTargetFence(before) != nil || before.Target != target ||
			before.Phase != datastore.TranslationTargetStable || before.Evidence != nil {
			return nil, nil, datastore.ErrRepairRequired
		}
		expected = before.Token
	}
	digest, err := translation.TargetContentDigestStringSpec(ctx, previous.APIVersion, previous.Kind, previous.Spec, previous.Body)
	if err != nil {
		return nil, nil, err
	}
	proof, err := json.Marshal(translationTargetSourceProof{
		Namespace: previous.Namespace, PreviousIdentity: productBackfillPreviousIdentity(previous),
	})
	if err != nil {
		return nil, nil, err
	}
	write := datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), PreviousUID: previous.UID.String(), NextUID: previous.UID.String(),
		ExpectedResourceVersion: previous.ResourceVersion, SourceDigest: digest, SourceProof: string(proof),
		CreationTimestamp: previous.CreationTimestamp.UTC().Truncate(time.Millisecond), Backfilling: true,
	}
	future, err := datastore.PlanTranslationTargetWrite(before, target, write, expected)
	if err != nil {
		return nil, nil, err
	}
	evidence := &catalog.TranslationTargetEvidence{
		APIVersion: previous.APIVersion, Kind: previous.Kind, Namespace: previous.Namespace, Name: previous.Name,
		UID: previous.UID.String(), Generation: previous.Generation, ResourceVersion: previous.ResourceVersion,
		Revision: previous.Revision, ContentDigest: digest,
	}
	if _, err := datastore.PlanTranslationTargetCompletion(future, future.Token, evidence); err != nil {
		return nil, nil, err
	}
	next := *previous
	next.MutationOperationID = operation
	raw, err := json.Marshal(translationTargetSourceRecord{
		TranslationTargetSourceIdentity: datastore.TranslationTargetSourceIdentity{
			NamespaceUID: previous.NamespaceUID.String(), WriteToken: future.Token, ContentDigest: digest,
		},
		MutationID: operation,
	})
	if err != nil || len(raw) > 512 {
		return nil, nil, datastore.ErrRepairRequired
	}
	next.TranslationSourceIdentity = string(raw)
	return &next, &productTranslationTargetGrant{
		Before: datastore.CloneTranslationTargetFence(before), Future: future,
		Intent: write, RevocationToken: uuid.NewString(),
	}, nil
}

func validateProductTranslationBackfillGrant(
	ctx context.Context, previous, next *productRow, operation string, grant *productTranslationTargetGrant,
) error {
	if previous == nil || next == nil || grant == nil || grant.Future == nil {
		return datastore.ErrRepairRequired
	}
	expectedNext := *previous
	expectedNext.MutationOperationID, expectedNext.TranslationSourceIdentity = operation, next.TranslationSourceIdentity
	if !reflect.DeepEqual(expectedNext, *next) {
		return datastore.ErrRepairRequired
	}
	plannedNext, plannedGrant, err := planProductTranslationBackfill(ctx, previous, operation, grant.Before)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	token, err := uuid.Parse(grant.Future.Token)
	if err != nil || token == uuid.Nil || token.String() != grant.Future.Token ||
		(grant.Before != nil && grant.Before.Token == grant.Future.Token) {
		return datastore.ErrRepairRequired
	}
	revoke, err := uuid.Parse(grant.RevocationToken)
	if err != nil || revoke == uuid.Nil || revoke.String() != grant.RevocationToken ||
		grant.RevocationToken == grant.Future.Token || (grant.Before != nil && grant.RevocationToken == grant.Before.Token) {
		return datastore.ErrRepairRequired
	}
	var old translationTargetSourceRecord
	if previous.TranslationSourceIdentity != "" &&
		(json.Unmarshal([]byte(previous.TranslationSourceIdentity), &old) != nil ||
			(old.WriteToken != "" && (old.WriteToken == grant.Future.Token || old.WriteToken == grant.RevocationToken))) {
		return datastore.ErrRepairRequired
	}
	// Planning allocates fresh tokens; compare against the frozen identities
	// after replacing only those nondeterministic allocations.
	plannedGrant.Intent.ID = grant.Intent.ID
	plannedGrant.Future.Token = grant.Future.Token
	plannedGrant.Future.Intent = &plannedGrant.Intent
	plannedGrant.RevocationToken = grant.RevocationToken
	var source translationTargetSourceRecord
	if json.Unmarshal([]byte(plannedNext.TranslationSourceIdentity), &source) != nil {
		return datastore.ErrRepairRequired
	}
	source.WriteToken = grant.Future.Token
	raw, err := json.Marshal(source)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	plannedNext.TranslationSourceIdentity = string(raw)
	intentID, err := uuid.Parse(grant.Intent.ID)
	if err != nil || intentID == uuid.Nil || intentID.String() != grant.Intent.ID ||
		!reflect.DeepEqual(plannedGrant, grant) || !reflect.DeepEqual(plannedNext, next) {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) beginFrozenProductTranslationBackfill(
	ctx context.Context, intent productMutationIntent, payload productMutationPayload,
) (*datastore.TranslationTargetFence, error) {
	grant := payload.BackfillGrant
	if intent.Operation != "translation-backfill" || intent.LeaseOwner != nil ||
		payload.Previous == nil || payload.Next == nil ||
		payload.Previous.NamespaceUID != intent.NamespaceUID || payload.Previous.UID != intent.ProductUID ||
		intent.ExpectedResourceVersion != payload.Previous.ResourceVersion ||
		intent.TargetResourceVersion != intent.ExpectedResourceVersion ||
		validateProductTranslationBackfillGrant(ctx, payload.Previous, payload.Next, intent.OperationID, grant) != nil {
		return nil, datastore.ErrRepairRequired
	}
	expected := ""
	if grant.Before != nil {
		expected = grant.Before.Token
	}
	pending, err := s.prepareTranslationTargetPendingToken(ctx, grant.Future, expected, false)
	if err != nil {
		return nil, err
	}
	current, record, err := s.readTranslationTargetFence(ctx, grant.Future.Target)
	if errors.Is(err, datastore.ErrNotFound) {
		current, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	if reflect.DeepEqual(current, grant.Future) {
		return pending, nil
	}

	if !reflect.DeepEqual(current, grant.Before) {
		return nil, datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("reserve-target-head", failureBefore); err != nil {
		return nil, err
	}
	target := grant.Future.Target
	key, err := datastore.TranslationTargetFenceID(target)
	if err != nil {
		return nil, err
	}
	rawIntent, err := json.Marshal(grant.Intent)
	if err != nil {
		return nil, err
	}
	var applied bool
	if grant.Before == nil {
		applied, err = s.translationIndexCAS(ctx,
			"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence,write_intent) VALUES (?,?,?,?,?,?,'UPDATING','null',?) IF NOT EXISTS",
			mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, grant.Future.Token, string(rawIntent))
	} else {
		applied, err = s.translationIndexCAS(ctx,
			"UPDATE translation_target_fences_by_name SET fence_token=?,phase='UPDATING',write_intent=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
			grant.Future.Token, string(rawIntent), mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
			record.Name, record.Token, record.Phase, record.Evidence, record.Intent, record.CreationTimestamp)
	}
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("reserve-target-head", failureAfter); err != nil {
		return nil, err
	}
	return pending, nil
}
