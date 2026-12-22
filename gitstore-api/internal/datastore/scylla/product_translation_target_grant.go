// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"reflect"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

// The target preimage must be published in the Product intent before a writer
// can attempt its target CAS. The revocation token closes that exact grant.
type productTranslationTargetGrant struct {
	Before          *datastore.TranslationTargetFence      `json:"before"`
	Intent          datastore.TranslationTargetWriteIntent `json:"intent"`
	Future          *datastore.TranslationTargetFence      `json:"future"`
	RevocationToken string                                 `json:"revocationToken"`
}

func (s *scyllaDatastore) prepareProductTranslationTargetGrant(
	ctx context.Context,
	previous, next *productRow,
) (*productTranslationTargetGrant, error) {
	if previous == nil || next == nil || previous.UID != next.UID || previous.NamespaceUID != next.NamespaceUID ||
		previous.Namespace != next.Namespace || previous.Name != next.Name || next.MutationOperationID == "" {
		return nil, datastore.ErrRepairRequired
	}
	var before, desired translationTargetSourceRecord
	if json.Unmarshal([]byte(previous.TranslationSourceIdentity), &before) != nil ||
		json.Unmarshal([]byte(next.TranslationSourceIdentity), &desired) != nil ||
		before.NamespaceUID != previous.NamespaceUID.String() || desired.NamespaceUID != before.NamespaceUID ||
		before.WriteToken == "" || before.Invalidated || desired.MutationID != next.MutationOperationID {
		return nil, datastore.ErrRepairRequired
	}
	target := datastore.TranslationTargetKey{
		NamespaceUID: before.NamespaceUID, APIVersion: "catalog.gitstore.dev/v1beta1",
		Kind: "Product", Name: previous.Name,
	}
	current, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return nil, err
	}
	if current.Phase != datastore.TranslationTargetStable || current.Token != before.WriteToken ||
		current.Evidence == nil || current.Evidence.UID != previous.UID.String() ||
		current.Evidence.Namespace != previous.Namespace || current.Evidence.ContentDigest != before.ContentDigest ||
		!scyllaTimestampEqual(current.CreationTimestamp, previous.CreationTimestamp) {
		return nil, datastore.ErrProjectionNotReady
	}
	proof, err := json.Marshal(translationTargetSourceProof{Namespace: previous.Namespace, PreviousIdentity: &previous.TranslationSourceIdentity})
	if err != nil {
		return nil, err
	}
	beforeVersion, beforeOK := new(big.Int).SetString(previous.ResourceVersion, 10)
	nextVersion, nextOK := new(big.Int).SetString(next.ResourceVersion, 10)
	invalidating := desired.ContentDigest == "" || next.APIVersion != target.APIVersion || next.Kind != target.Kind ||
		!beforeOK || !nextOK || nextVersion.Cmp(beforeVersion) <= 0
	intent := datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), PreviousUID: previous.UID.String(), NextUID: next.UID.String(),
		ExpectedResourceVersion: previous.ResourceVersion, SourceDigest: desired.ContentDigest,
		SourceProof: string(proof), Invalidating: invalidating,
		CreationTimestamp: previous.CreationTimestamp.UTC().Truncate(time.Millisecond),
		SourcePath:        next.SourcePath, GitCommitSHA: next.GitCommitSHA, GitRef: next.GitRef,
	}
	if next.RepositoryID != nil {
		intent.RepositoryID = next.RepositoryID.String()
	}
	planned, err := datastore.PlanTranslationTargetWrite(current, target, intent, current.Token)
	if err == nil && !invalidating {
		evidence := &catalog.TranslationTargetEvidence{
			APIVersion: next.APIVersion, Kind: next.Kind, Namespace: next.Namespace, Name: next.Name,
			UID: next.UID.String(), Generation: next.Generation, ResourceVersion: next.ResourceVersion,
			Revision: next.Revision, ContentDigest: desired.ContentDigest,
		}
		_, err = datastore.PlanTranslationTargetCompletion(planned, planned.Token, evidence)
	}
	if invalidating || errors.Is(err, datastore.ErrInvalidArgument) || errors.Is(err, datastore.ErrConflict) {
		intent.Invalidating = true
		intent.RepositoryID, intent.SourcePath, intent.GitCommitSHA, intent.GitRef = "", "", "", ""
		planned, err = datastore.PlanTranslationTargetWrite(current, target, intent, current.Token)
		if err == nil {
			_, err = datastore.PlanTranslationTargetCompletion(planned, planned.Token, nil)
		}
	}
	if err != nil {
		return nil, err
	}
	grant := &productTranslationTargetGrant{
		Before: datastore.CloneTranslationTargetFence(current), Intent: intent,
		Future: datastore.CloneTranslationTargetFence(planned), RevocationToken: uuid.NewString(),
	}
	if err := validateProductTranslationTargetGrant(grant, previous.TranslationSourceIdentity); err != nil {
		return nil, err
	}
	return grant, nil
}

func (s *scyllaDatastore) beginFrozenProductTranslationTarget(
	ctx context.Context,
	grant *productTranslationTargetGrant,
	previousIdentity string,
	next *productRow,
) (*datastore.TranslationTargetFence, error) {
	if next == nil || validateProductTranslationTargetGrant(grant, previousIdentity) != nil {
		return nil, datastore.ErrRepairRequired
	}
	var desired translationTargetSourceRecord
	if json.Unmarshal([]byte(next.TranslationSourceIdentity), &desired) != nil ||
		desired.NamespaceUID != grant.Before.Target.NamespaceUID || desired.MutationID != next.MutationOperationID ||
		desired.ContentDigest != grant.Intent.SourceDigest {
		return nil, datastore.ErrRepairRequired
	}
	pending, err := s.prepareTranslationTargetPendingToken(ctx, grant.Future, grant.Before.Token, false)
	if err != nil {
		return nil, err
	}
	current, row, err := s.readTranslationTargetFence(ctx, grant.Before.Target)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(current, grant.Future) {
		if !reflect.DeepEqual(current, grant.Before) {
			return nil, datastore.ErrConflict
		}
		if err := s.mutations.injector.Inject("reserve-target-head", failureBefore); err != nil {
			return nil, err
		}
		key, err := datastore.TranslationTargetFenceID(grant.Before.Target)
		if err != nil {
			return nil, err
		}
		rawIntent, err := json.Marshal(grant.Intent)
		if err != nil {
			return nil, err
		}
		applied, err := s.translationIndexCAS(ctx,
			"UPDATE translation_target_fences_by_name SET fence_token=?,phase='UPDATING',write_intent=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
			grant.Future.Token, string(rawIntent), mustParseUUID(grant.Before.Target.NamespaceUID),
			grant.Before.Target.APIVersion, grant.Before.Target.Kind, key,
			row.Name, row.Token, row.Phase, row.Evidence, row.Intent, row.CreationTimestamp)
		if err != nil {
			return nil, err
		}
		if !applied {
			return nil, datastore.ErrConflict
		}
		if err := s.mutations.injector.Inject("reserve-target-head", failureAfter); err != nil {
			return nil, err
		}
	}
	desired.WriteToken, desired.Invalidated = pending.Token, grant.Intent.Invalidating
	raw, err := json.Marshal(desired)
	if err != nil || len(raw) > 512 {
		return nil, datastore.ErrRepairRequired
	}
	next.TranslationSourceIdentity = string(raw)
	return pending, nil
}

func validateProductTranslationTargetGrant(grant *productTranslationTargetGrant, previousIdentity string) error {
	if grant == nil || grant.Before == nil || grant.Future == nil || grant.Before.Target.Kind != "Product" ||
		grant.Before.Phase != datastore.TranslationTargetStable || grant.Before.Evidence == nil ||
		datastore.ValidateTranslationTargetFence(grant.Before) != nil ||
		grant.Before.CreationTimestamp.IsZero() ||
		!grant.Before.CreationTimestamp.Equal(grant.Before.CreationTimestamp.UTC().Truncate(time.Millisecond)) {
		return datastore.ErrRepairRequired
	}
	id, err := uuid.Parse(grant.RevocationToken)
	if err != nil || id == uuid.Nil || id.String() != grant.RevocationToken || grant.RevocationToken == grant.Before.Token {
		return datastore.ErrRepairRequired
	}
	futureID, err := uuid.Parse(grant.Future.Token)
	expected := datastore.CloneTranslationTargetFence(grant.Before)
	expected.Token, expected.Phase, expected.Intent = grant.Future.Token, datastore.TranslationTargetUpdating, &grant.Intent
	if err != nil || futureID == uuid.Nil || futureID.String() != grant.Future.Token ||
		grant.Future.Token == grant.Before.Token || grant.Future.Token == grant.RevocationToken ||
		!reflect.DeepEqual(grant.Future, expected) {
		return datastore.ErrRepairRequired
	}
	var source translationTargetSourceRecord
	var proof translationTargetSourceProof
	if json.Unmarshal([]byte(previousIdentity), &source) != nil || source.Invalidated ||
		source.NamespaceUID != grant.Before.Target.NamespaceUID || source.WriteToken != grant.Before.Token ||
		source.ContentDigest == "" || source.ContentDigest != grant.Before.Evidence.ContentDigest ||
		json.Unmarshal([]byte(grant.Intent.SourceProof), &proof) != nil || proof.PreviousIdentity == nil ||
		*proof.PreviousIdentity != previousIdentity || proof.Namespace != grant.Before.Evidence.Namespace ||
		grant.Intent.PreviousUID != grant.Before.Evidence.UID || grant.Intent.NextUID != grant.Before.Evidence.UID ||
		grant.Intent.Deleting || grant.Intent.Backfilling ||
		!grant.Intent.CreationTimestamp.Equal(grant.Before.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	if _, err := datastore.PlanTranslationTargetWrite(grant.Before, grant.Before.Target, grant.Intent, grant.Before.Token); err != nil {
		return datastore.ErrRepairRequired
	}
	return nil
}

func validateProductTranslationTargetGrantPayload(ctx context.Context, intent productMutationIntent, payload productMutationPayload) error {
	if payload.Previous == nil || payload.Next == nil ||
		validateProductTranslationTargetGrant(payload.TargetGrant, payload.Previous.TranslationSourceIdentity) != nil {
		return datastore.ErrRepairRequired
	}
	grant, previous, next := payload.TargetGrant, payload.Previous, payload.Next
	var source translationTargetSourceRecord
	if grant.Before.Target.NamespaceUID != intent.NamespaceUID.String() || grant.Before.Target.Name != previous.Name ||
		grant.Intent.ExpectedResourceVersion != intent.ExpectedResourceVersion ||
		grant.Intent.PreviousUID != intent.ProductUID.String() ||
		next.MutationOperationID != intent.OperationID ||
		json.Unmarshal([]byte(next.TranslationSourceIdentity), &source) != nil ||
		source.NamespaceUID != intent.NamespaceUID.String() || source.MutationID != intent.OperationID ||
		source.WriteToken != "" || source.Canceled || source.Invalidated ||
		source.ContentDigest != grant.Intent.SourceDigest {
		return datastore.ErrRepairRequired
	}
	evidence := &catalog.TranslationTargetEvidence{APIVersion: next.APIVersion, Kind: next.Kind, ContentDigest: source.ContentDigest}
	if grant.Intent.Invalidating && source.ContentDigest == "" {
		return nil
	}
	return verifyTranslationTargetRecoveryMaterial(ctx, evidence, next.Spec, next.Body)
}

// Returns the revocation token for an unstarted grant, or the pending token
// when the exact frozen target intent won its CAS.
func (s *scyllaDatastore) closeProductUnstartedTranslationTarget(
	ctx context.Context,
	grant *productTranslationTargetGrant,
	previousIdentity string,
	ensureLease func() error,
) (string, bool, error) {
	if ensureLease == nil || validateProductTranslationTargetGrant(grant, previousIdentity) != nil {
		return "", false, datastore.ErrRepairRequired
	}
	if err := ensureLease(); err != nil {
		return "", false, err
	}
	target := grant.Before.Target
	current, row, err := s.readTranslationTargetFence(ctx, target)
	if err != nil {
		return "", false, err
	}
	closed := datastore.CloneTranslationTargetFence(grant.Before)
	closed.Token = grant.RevocationToken
	if reflect.DeepEqual(current, closed) {
		return closed.Token, false, nil
	}
	if reflect.DeepEqual(current, grant.Future) {
		return current.Token, true, nil
	}
	if !reflect.DeepEqual(current, grant.Before) {
		return "", false, datastore.ErrConflict
	}
	if err := ensureLease(); err != nil {
		return "", false, err
	}
	key, err := datastore.TranslationTargetFenceID(target)
	if err != nil {
		return "", false, err
	}
	applied, err := s.translationIndexCAS(ctx,
		"UPDATE translation_target_fences_by_name SET fence_token=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
		grant.RevocationToken, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
		row.Name, row.Token, row.Phase, row.Evidence, row.Intent, row.CreationTimestamp)
	if err != nil {
		return "", false, err
	}
	if !applied {
		return "", false, datastore.ErrConflict
	}
	return closed.Token, false, nil
}

func (s *scyllaDatastore) closeFrozenProductTargetPending(ctx context.Context, grant *productTranslationTargetGrant, ensureLease func() error) error {
	expected := ""
	if grant.Before != nil {
		expected = grant.Before.Token
	}
	candidate := translationTargetPendingRecord{Fence: *datastore.CloneTranslationTargetFence(grant.Future), Expected: expected}
	encoded, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	id := mustParseUUID(grant.Intent.ID)
	for range 4 {
		if err := ensureLease(); err != nil {
			return err
		}
		var raw string
		var closed *bool
		err := s.session.Session.Query("SELECT record,closed FROM translation_target_write_intents_by_id WHERE id=?", id).
			WithContext(ctx).Consistency(gocql.Serial).Scan(&raw, &closed)
		if errors.Is(err, gocql.ErrNotFound) {
			applied, err := s.translationIndexCAS(ctx,
				"INSERT INTO translation_target_write_intents_by_id (id,record,closed) VALUES (?,?,true) IF NOT EXISTS", id, string(encoded))
			if err != nil || applied {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		record, nowClosed, err := decodeTranslationTargetPendingRecord(grant.Intent.ID, raw, closed, true)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(*record, candidate) {
			return datastore.ErrConflict
		}
		if nowClosed {
			return nil
		}
		applied, err := s.translationIndexCAS(ctx,
			"UPDATE translation_target_write_intents_by_id SET closed=true WHERE id=? IF record=? AND closed=false", id, raw)
		if err != nil || applied {
			return err
		}
	}
	return datastore.ErrConflict
}

func (s *scyllaDatastore) closeFrozenProductTargetDiscovery(ctx context.Context, grant *productTranslationTargetGrant, ensureLease func() error) error {
	if err := ensureLease(); err != nil {
		return err
	}
	record, closed, err := s.readTranslationTargetPendingRecord(ctx, grant.Intent.ID, true)
	if err != nil {
		return err
	}
	token := ""
	if grant.Before != nil {
		token = grant.Before.Token
	}
	expected := translationTargetPendingRecord{Fence: *grant.Future, Expected: token}
	if !closed || !reflect.DeepEqual(*record, expected) {
		return datastore.ErrConflict
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	shard, err := datastore.TranslationIndexShard(grant.Intent.ID)
	if err != nil {
		return err
	}
	index := datastore.TranslationIndexKey{Kind: datastore.TranslationTargetPendingIndex, NamespaceUID: grant.Future.Target.NamespaceUID, Shard: shard}
	entry := translationTargetMaintenanceEntry(grant.Intent.ID, grant.Intent.ID)
	placement, err := s.ReserveTranslationIndex(ctx, index, entry, grant.Intent.ID,
		int64(len(raw))+datastore.TranslationIndexPayloadBytes(index, entry))
	if err != nil {
		return err
	}
	if err := ensureLease(); err != nil {
		return err
	}
	return s.RemoveTranslationIndex(ctx, placement)
}

func (s *scyllaDatastore) abortFrozenProductTargetGrant(
	ctx context.Context,
	intent productMutationIntent,
	payload productMutationPayload,
	current *productRow,
	ensureLease func() error,
) error {
	grant, previous := payload.TargetGrant, payload.Previous
	if previous == nil || current == nil || ensureLease == nil ||
		validateProductTranslationTargetGrant(grant, previous.TranslationSourceIdentity) != nil ||
		current.UID != intent.ProductUID || current.NamespaceUID != intent.NamespaceUID ||
		current.Namespace != previous.Namespace || current.Name != previous.Name ||
		current.ResourceVersion != intent.ExpectedResourceVersion {
		return datastore.ErrRepairRequired
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, current.Namespace)
	if err != nil {
		return err
	}
	if clock.Owner != "" {
		owner, err := decodeTranslationTargetMutation(current.Namespace, clock.Owner)
		if err != nil {
			return err
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(owner.NextIdentity), &source) != nil {
			return datastore.ErrRepairRequired
		}
		if source.MutationID != intent.OperationID &&
			(owner.CancellationToken == grant.Future.Token || source.WriteToken == grant.Future.Token ||
				owner.CancellationToken == grant.RevocationToken || source.WriteToken == grant.RevocationToken) {
			return datastore.ErrProjectionNotReady
		}
	}
	var before translationTargetSourceRecord
	if json.Unmarshal([]byte(previous.TranslationSourceIdentity), &before) != nil {
		return datastore.ErrRepairRequired
	}
	evidence := &catalog.TranslationTargetEvidence{
		APIVersion: current.APIVersion, Kind: current.Kind, Namespace: current.Namespace, Name: current.Name,
		UID: current.UID.String(), Generation: current.Generation, ResourceVersion: current.ResourceVersion,
		Revision: current.Revision, ContentDigest: before.ContentDigest,
	}
	if err := verifyTranslationTargetRecoveryMaterial(ctx, evidence, current.Spec, current.Body); err != nil {
		return err
	}
	token, began, err := s.closeProductUnstartedTranslationTarget(ctx, grant, previous.TranslationSourceIdentity, ensureLease)
	if err != nil {
		var actual translationTargetSourceRecord
		if json.Unmarshal([]byte(current.TranslationSourceIdentity), &actual) != nil || !actual.Canceled ||
			actual.MutationID != intent.OperationID || (actual.WriteToken != grant.Future.Token && actual.WriteToken != grant.RevocationToken) {
			return err
		}
		expected := before
		expected.WriteToken, expected.Canceled, expected.MutationID = actual.WriteToken, true, intent.OperationID
		if !reflect.DeepEqual(actual, expected) {
			return datastore.ErrRepairRequired
		}
		target, readErr := s.GetTranslationTargetFence(ctx, grant.Before.Target)
		if readErr != nil {
			return readErr
		}
		if actual.WriteToken == grant.RevocationToken {
			closed := datastore.CloneTranslationTargetFence(grant.Before)
			closed.Token = grant.RevocationToken
			if !reflect.DeepEqual(target, closed) {
				return datastore.ErrConflict
			}
		} else {
			aborted, planErr := datastore.PlanTranslationTargetAbort(grant.Future, grant.Future.Token, evidence)
			if planErr != nil || (!reflect.DeepEqual(target, grant.Future) && !reflect.DeepEqual(target, aborted)) {
				return datastore.ErrConflict
			}
			began = true
		}
		token = actual.WriteToken
	}
	if err := s.closeFrozenProductTargetPending(ctx, grant, ensureLease); err != nil {
		return err
	}
	before.WriteToken, before.Canceled, before.MutationID = token, true, intent.OperationID
	raw, err := json.Marshal(before)
	if err != nil || len(raw) > 512 {
		return datastore.ErrRepairRequired
	}
	canceled := string(raw)
	if current.TranslationSourceIdentity != canceled {
		if current.TranslationSourceIdentity != previous.TranslationSourceIdentity {
			return datastore.ErrConflict
		}
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.markProductMutationPending(ctx, current, intent.OperationID); err != nil {
			return err
		}
		applied, err := s.executeProductMutationCAS(ctx, current,
			"UPDATE products_by_namespace_uid_shard SET translation_source_identity=? WHERE namespace_uid=? AND shard=? AND creation_timestamp=? AND uid=? IF resource_version=? AND mutation_operation_id=? AND translation_source_identity=?",
			[]any{canceled, intent.NamespaceUID, intent.ProductShard, intent.CreationTimestamp, intent.ProductUID,
				intent.ExpectedResourceVersion, intent.OperationID, previous.TranslationSourceIdentity})
		if err != nil {
			return err
		}
		if !applied {
			latest, err := s.readProductCanonicalRow(ctx, current.Namespace, intent.NamespaceUID, intent.CreationTimestamp, intent.ProductUID)
			if err != nil || latest.ResourceVersion != intent.ExpectedResourceVersion ||
				latest.MutationOperationID != intent.OperationID || latest.TranslationSourceIdentity != canceled {
				return datastore.ErrConflict
			}
		}
		current.TranslationSourceIdentity = canceled
	}
	if err := ensureLease(); err != nil {
		return err
	}
	fence, err := productCanonicalWriteFence(ctx, scyllaProductCanonicalFenceStore{s}, current)
	if err != nil {
		return err
	}
	_, err = s.session.Query(
		"UPDATE products_by_key SET translation_source_identity=? WHERE namespace=? AND creation_timestamp=? AND uid=? IF resource_version=? AND namespace_uid=? AND translation_source_identity=? AND product_canonical_fence=?", nil,
	).WithContext(ctx).Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).Bind(
		canceled, current.Namespace, current.CreationTimestamp, current.UID,
		intent.ExpectedResourceVersion, current.NamespaceUID, previous.TranslationSourceIdentity, fence,
	).ExecCASRelease()
	if err != nil {
		return err
	}
	var projected string
	if err := s.session.Session.Query(
		"SELECT translation_source_identity FROM products_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
		current.Namespace, current.CreationTimestamp, current.UID,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&projected); err != nil || projected != canceled {
		return datastore.ErrProjectionNotReady
	}
	if began {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.abortTranslationTargetWrite(ctx, grant.Future, evidence); err != nil {
			return err
		}
	}
	clock, err = s.readTranslationTargetMutationClock(ctx, current.Namespace)
	if err != nil {
		return err
	}
	if clock.Owner != "" {
		owner, err := decodeTranslationTargetMutation(current.Namespace, clock.Owner)
		if err != nil {
			return err
		}
		var ownedSource translationTargetSourceRecord
		if json.Unmarshal([]byte(owner.NextIdentity), &ownedSource) != nil {
			return datastore.ErrRepairRequired
		}
		if ownedSource.MutationID == intent.OperationID {
			var desired translationTargetSourceRecord
			if payload.Next == nil || json.Unmarshal([]byte(payload.Next.TranslationSourceIdentity), &desired) != nil {
				return datastore.ErrRepairRequired
			}
			desired.WriteToken, desired.Invalidated = grant.Future.Token, grant.Intent.Invalidating
			raw, err := json.Marshal(desired)
			if err != nil {
				return err
			}
			var expected translationTargetMutation
			if payload.ParentRelation != nil {
				expected = productVariantParentMutationIntent{
					Key: payload.ParentRelation.Key, OperationID: intent.OperationID, Namespace: current.Namespace,
					Name: current.Name, CreationTimestamp: current.CreationTimestamp,
					SourceIdentity: previous.TranslationSourceIdentity, NextSourceIdentity: string(raw),
				}.mutation()
			} else {
				row := *payload.Next
				row.TranslationSourceIdentity = string(raw)
				expected = translationTargetRowMutation(&row, &previous.TranslationSourceIdentity, false, grant.Future)
			}
			owner.Revoked = false
			if !reflect.DeepEqual(owner, expected) {
				return datastore.ErrRepairRequired
			}
			if err := ensureLease(); err != nil {
				return err
			}
			if err := s.releaseTranslationTargetMutation(ctx, current.Namespace, clock); err != nil {
				return err
			}
		}
	}
	return s.closeFrozenProductTargetDiscovery(ctx, grant, ensureLease)
}

func (s *scyllaDatastore) matchesCanceledProductTargetIdentity(ctx context.Context, intent productMutationIntent, payload productMutationPayload, identity string) (bool, error) {
	grant, previous := payload.TargetGrant, payload.Previous
	if previous == nil || validateProductTranslationTargetGrant(grant, previous.TranslationSourceIdentity) != nil {
		return false, datastore.ErrRepairRequired
	}
	var before, actual translationTargetSourceRecord
	if json.Unmarshal([]byte(previous.TranslationSourceIdentity), &before) != nil ||
		json.Unmarshal([]byte(identity), &actual) != nil || !actual.Canceled ||
		actual.MutationID != intent.OperationID ||
		(actual.WriteToken != grant.Future.Token && actual.WriteToken != grant.RevocationToken) {
		return false, nil
	}
	before.WriteToken, before.Canceled, before.MutationID = actual.WriteToken, true, intent.OperationID
	if !reflect.DeepEqual(before, actual) {
		return false, nil
	}
	target, err := s.GetTranslationTargetFence(ctx, grant.Before.Target)
	if err != nil {
		return false, err
	}
	return target.Phase == datastore.TranslationTargetStable && target.Token == actual.WriteToken &&
		target.Evidence != nil && target.Evidence.UID == previous.UID.String() &&
		target.Evidence.Namespace == previous.Namespace && target.Evidence.ContentDigest == before.ContentDigest, nil
}
