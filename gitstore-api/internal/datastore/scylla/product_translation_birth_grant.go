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
	"github.com/google/uuid"
)

func planProductTranslationBirth(row *productRow) (*datastore.TranslationTargetFence, *datastore.TranslationTargetWriteIntent, error) {
	var source translationTargetSourceRecord
	if row == nil || json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil ||
		source.NamespaceUID != row.NamespaceUID.String() || source.MutationID != row.MutationOperationID {
		return nil, nil, datastore.ErrRepairRequired
	}
	target := datastore.TranslationTargetKey{
		NamespaceUID: source.NamespaceUID, APIVersion: row.APIVersion, Kind: "Product", Name: row.Name,
	}
	proof, err := json.Marshal(translationTargetSourceProof{Namespace: row.Namespace})
	if err != nil {
		return nil, nil, err
	}
	intent := datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), NextUID: row.UID.String(), SourceDigest: source.ContentDigest,
		CreationTimestamp: row.CreationTimestamp.UTC().Truncate(time.Millisecond), SourceProof: string(proof),
		SourcePath: row.SourcePath, GitCommitSHA: row.GitCommitSHA, GitRef: row.GitRef,
	}
	if row.RepositoryID != nil {
		intent.RepositoryID = row.RepositoryID.String()
	}
	// Match the existing unproved-source path when this Product cannot
	// produce qualifying Translation evidence.
	planned, err := datastore.PlanTranslationTargetWrite(nil, target, intent, "")
	if errors.Is(err, datastore.ErrInvalidArgument) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	evidence := &catalog.TranslationTargetEvidence{
		APIVersion: row.APIVersion, Kind: row.Kind, Namespace: row.Namespace, Name: row.Name,
		UID: row.UID.String(), Generation: row.Generation, ResourceVersion: row.ResourceVersion,
		Revision: row.Revision, ContentDigest: source.ContentDigest,
	}
	if _, err := datastore.PlanTranslationTargetCompletion(planned, planned.Token, evidence); err != nil {
		if errors.Is(err, datastore.ErrInvalidArgument) || errors.Is(err, datastore.ErrConflict) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	return planned, &intent, nil
}

func productTranslationBirthQualifies(row *productRow) (bool, error) {
	planned, _, err := planProductTranslationBirth(row)
	return planned != nil, err
}

func (s *scyllaDatastore) prepareProductTranslationBirthGrant(ctx context.Context, row *productRow) (*productTranslationTargetGrant, error) {
	planned, intent, err := planProductTranslationBirth(row)
	if err != nil || planned == nil {
		return nil, err
	}
	target := planned.Target
	before, err := s.GetTranslationTargetFence(ctx, target)
	if errors.Is(err, datastore.ErrNotFound) {
		before, err = nil, nil
	}
	if err != nil {
		return nil, err
	}
	expected := ""
	if before != nil {
		if before.Phase != datastore.TranslationTargetStable {
			return nil, datastore.ErrConflict
		}
		if before.Evidence != nil {
			return nil, datastore.ErrRepairRequired
		}
		expected = before.Token
	}
	future, err := datastore.PlanTranslationTargetWrite(before, target, *intent, expected)
	if err != nil {
		return nil, err
	}
	return &productTranslationTargetGrant{
		Before: datastore.CloneTranslationTargetFence(before), Future: future,
		Intent: *intent, RevocationToken: uuid.NewString(),
	}, nil
}

func validateProductTranslationBirthGrantPayload(ctx context.Context, intent productMutationIntent, payload productMutationPayload) error {
	grant, row := payload.BirthGrant, payload.Next
	if intent.Operation != "create" || payload.Previous != nil || row == nil || grant == nil || grant.Future == nil ||
		grant.Future.Target.NamespaceUID != intent.NamespaceUID.String() || grant.Future.Target.Kind != "Product" ||
		grant.Future.Target.APIVersion != row.APIVersion || grant.Future.Target.Name != row.Name ||
		row.MutationOperationID != intent.OperationID || grant.Intent.PreviousUID != "" ||
		grant.Intent.NextUID != intent.ProductUID.String() || grant.Intent.Deleting || grant.Intent.Backfilling ||
		grant.Intent.Invalidating || !scyllaTimestampEqual(grant.Intent.CreationTimestamp, row.CreationTimestamp) {
		return datastore.ErrRepairRequired
	}
	id, err := uuid.Parse(grant.RevocationToken)
	if err != nil || id == uuid.Nil || id.String() != grant.RevocationToken || grant.RevocationToken == grant.Future.Token {
		return datastore.ErrRepairRequired
	}
	expected := ""
	if grant.Before != nil {
		if datastore.ValidateTranslationTargetFence(grant.Before) != nil ||
			grant.Before.Phase != datastore.TranslationTargetStable || grant.Before.Evidence != nil ||
			grant.Before.Target != grant.Future.Target || grant.Before.Token == grant.RevocationToken {
			return datastore.ErrRepairRequired
		}
		expected = grant.Before.Token
	}
	planned, err := datastore.PlanTranslationTargetWrite(grant.Before, grant.Future.Target, grant.Intent, expected)
	if err != nil {
		return datastore.ErrRepairRequired
	}
	planned.Token = grant.Future.Token
	futureID, err := uuid.Parse(grant.Future.Token)
	if err != nil || futureID == uuid.Nil || futureID.String() != grant.Future.Token ||
		datastore.ValidateTranslationTargetFence(grant.Future) != nil ||
		grant.Future.Token == expected || !reflect.DeepEqual(planned, grant.Future) {
		return datastore.ErrRepairRequired
	}
	var source translationTargetSourceRecord
	var proof translationTargetSourceProof
	if json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil ||
		source.NamespaceUID != intent.NamespaceUID.String() || source.MutationID != intent.OperationID ||
		source.WriteToken != "" || source.Canceled || source.Invalidated || source.ContentDigest != grant.Intent.SourceDigest ||
		json.Unmarshal([]byte(grant.Intent.SourceProof), &proof) != nil || proof.Namespace != row.Namespace ||
		proof.PreviousIdentity != nil {
		return datastore.ErrRepairRequired
	}
	evidence := &catalog.TranslationTargetEvidence{
		APIVersion: row.APIVersion, Kind: row.Kind, Namespace: row.Namespace, Name: row.Name,
		UID: row.UID.String(), Generation: row.Generation, ResourceVersion: row.ResourceVersion,
		Revision: row.Revision, ContentDigest: source.ContentDigest,
	}
	if err := verifyTranslationTargetRecoveryMaterial(ctx, evidence, row.Spec, row.Body); err != nil {
		return err
	}
	if _, err := datastore.PlanTranslationTargetCompletion(grant.Future, grant.Future.Token, evidence); err != nil {
		return datastore.ErrRepairRequired
	}
	return nil
}

func (s *scyllaDatastore) beginFrozenProductTranslationBirth(ctx context.Context, intent productMutationIntent, payload productMutationPayload, row *productRow) (*datastore.TranslationTargetFence, error) {
	frozen := payload.Next
	if row == nil || frozen == nil || validateProductTranslationBirthGrantPayload(ctx, intent, payload) != nil ||
		row.NamespaceUID != frozen.NamespaceUID || row.UID != frozen.UID || row.Namespace != frozen.Namespace ||
		row.Name != frozen.Name || row.APIVersion != frozen.APIVersion || row.Kind != frozen.Kind ||
		row.ResourceVersion != frozen.ResourceVersion || row.MutationOperationID != frozen.MutationOperationID ||
		row.TranslationSourceIdentity != frozen.TranslationSourceIdentity ||
		!scyllaTimestampEqual(row.CreationTimestamp, frozen.CreationTimestamp) {
		return nil, datastore.ErrRepairRequired
	}
	grant := payload.BirthGrant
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
	if !reflect.DeepEqual(current, grant.Future) {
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
	}
	var source translationTargetSourceRecord
	if json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil {
		return nil, datastore.ErrRepairRequired
	}
	source.WriteToken = pending.Token
	raw, err := json.Marshal(source)
	if err != nil {
		return nil, err
	}
	row.TranslationSourceIdentity = string(raw)
	return pending, nil
}

func (s *scyllaDatastore) abortFrozenProductTranslationBirth(ctx context.Context, intent productMutationIntent, payload productMutationPayload, ensureLease func() error) error {
	if ensureLease == nil || validateProductTranslationBirthGrantPayload(ctx, intent, payload) != nil {
		return datastore.ErrRepairRequired
	}
	grant, row := payload.BirthGrant, payload.Next
	target := grant.Future.Target
	closed := &datastore.TranslationTargetFence{Target: target, Token: grant.RevocationToken, Phase: datastore.TranslationTargetStable}
	if grant.Before != nil {
		closed = datastore.CloneTranslationTargetFence(grant.Before)
		closed.Token = grant.RevocationToken
	}
	if err := ensureLease(); err != nil {
		return err
	}
	current, record, err := s.readTranslationTargetFence(ctx, target)
	if errors.Is(err, datastore.ErrNotFound) {
		current, err = nil, nil
	}
	if err != nil {
		return err
	}
	began := reflect.DeepEqual(current, grant.Future)
	aborted, err := datastore.PlanTranslationTargetAbort(grant.Future, grant.Future.Token, nil)
	if err != nil {
		return err
	}
	if reflect.DeepEqual(current, aborted) {
		began = true
	} else if !began && !reflect.DeepEqual(current, closed) {
		if !reflect.DeepEqual(current, grant.Before) {
			return datastore.ErrConflict
		}
		if err := ensureLease(); err != nil {
			return err
		}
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
	if began && !reflect.DeepEqual(current, aborted) {
		if err := ensureLease(); err != nil {
			return err
		}
		if err := s.abortTranslationTargetWrite(ctx, grant.Future, nil); err != nil {
			return err
		}
	}
	clock, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
	if err != nil {
		return err
	}
	if clock.Owner != "" {
		owner, err := decodeTranslationTargetMutation(row.Namespace, clock.Owner)
		if err != nil {
			return err
		}
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(owner.NextIdentity), &source) != nil {
			return datastore.ErrRepairRequired
		}
		if source.MutationID == intent.OperationID {
			if json.Unmarshal([]byte(row.TranslationSourceIdentity), &source) != nil {
				return datastore.ErrRepairRequired
			}
			source.WriteToken = grant.Future.Token
			raw, err := json.Marshal(source)
			if err != nil {
				return err
			}
			next := *row
			next.TranslationSourceIdentity = string(raw)
			expected := translationTargetRowMutation(&next, nil, true, grant.Future)
			owner.Revoked = false
			if !reflect.DeepEqual(owner, expected) {
				return datastore.ErrRepairRequired
			}
			if err := ensureLease(); err != nil {
				return err
			}
			if err := s.releaseTranslationTargetMutation(ctx, row.Namespace, clock); err != nil {
				return err
			}
		}
	}
	return s.closeFrozenProductTargetDiscovery(ctx, grant, ensureLease)
}
