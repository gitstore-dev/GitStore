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
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type translationTargetFenceRecord struct {
	Name, Token, Phase, Evidence, Intent *string
	CreationTimestamp                    *time.Time
}

func (s *scyllaDatastore) GetTranslationTargetFence(ctx context.Context, target datastore.TranslationTargetKey) (*datastore.TranslationTargetFence, error) {
	fence, _, err := s.readTranslationTargetFence(ctx, target)
	return fence, err
}

func (s *scyllaDatastore) readTranslationTargetFence(ctx context.Context, target datastore.TranslationTargetKey) (*datastore.TranslationTargetFence, translationTargetFenceRecord, error) {
	var row translationTargetFenceRecord
	if err := ctx.Err(); err != nil {
		return nil, row, err
	}
	key, err := datastore.TranslationTargetFenceID(target)
	if err != nil {
		return nil, row, err
	}
	fence := &datastore.TranslationTargetFence{Target: target}
	err = s.session.Session.Query(
		"SELECT target_name,fence_token,phase,evidence,write_intent,target_creation_timestamp FROM translation_target_fences_by_name WHERE namespace_uid=? AND api_version=? AND kind=? AND name=?",
		mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
	).WithContext(ctx).Consistency(gocql.Serial).Scan(&row.Name, &row.Token, &row.Phase, &row.Evidence, &row.Intent, &row.CreationTimestamp)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, row, datastore.ErrNotFound
	}
	if err != nil {
		return nil, row, err
	}
	if row.Name == nil || row.Token == nil || row.Phase == nil || row.Evidence == nil {
		return nil, row, datastore.ErrRepairRequired
	}
	fence.Token, fence.Phase = *row.Token, datastore.TranslationTargetPhase(*row.Phase)
	if row.CreationTimestamp != nil {
		fence.CreationTimestamp = *row.CreationTimestamp
	}
	intent := ""
	if row.Intent != nil {
		intent = *row.Intent
	}
	if *row.Name != target.Name || len(*row.Evidence) > 2<<20 || json.Unmarshal([]byte(*row.Evidence), &fence.Evidence) != nil ||
		len(intent) > datastore.MaxTranslationTargetIntentBytes ||
		(intent != "" && json.Unmarshal([]byte(intent), &fence.Intent) != nil) || datastore.ValidateTranslationTargetFence(fence) != nil {
		return nil, row, datastore.ErrRepairRequired
	}
	return fence, row, nil
}

func validateProductVariantTranslationTargetPermission(permission datastore.ProductVariantTranslationTargetPermission) error {
	if permission.Target.Kind != "ProductVariant" {
		return datastore.ErrInvalidArgument
	}
	if _, err := datastore.TranslationTargetFenceID(permission.Target); err != nil {
		return datastore.ErrInvalidArgument
	}
	id, err := uuid.Parse(permission.RevocationToken)
	if err != nil || id == uuid.Nil || id.String() != permission.RevocationToken {
		return datastore.ErrInvalidArgument
	}
	if before := permission.Before; before != nil {
		if before.Target != permission.Target || before.Phase != datastore.TranslationTargetStable ||
			datastore.ValidateTranslationTargetFence(before) != nil || before.Token == permission.RevocationToken ||
			(!before.CreationTimestamp.IsZero() && !before.CreationTimestamp.Equal(before.CreationTimestamp.UTC().Truncate(time.Millisecond))) {
			return datastore.ErrInvalidArgument
		}
	}
	raw, err := json.Marshal(permission)
	if err != nil || len(raw) > datastore.MaxProductVariantIntentBytes {
		return datastore.ErrInvalidArgument
	}
	return nil
}

func (s *scyllaDatastore) CloseProductVariantUnstartedTranslationTarget(ctx context.Context, permission datastore.ProductVariantTranslationTargetPermission) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateProductVariantTranslationTargetPermission(permission); err != nil {
		return err
	}
	permission.Before = datastore.CloneTranslationTargetFence(permission.Before)
	ctx, cancel, err := s.variantOperationBudget.Begin(ctx, namespaceCatalogReservationTimeout)
	if err != nil {
		return err
	}
	defer cancel()
	target := permission.Target
	key, _ := datastore.TranslationTargetFenceID(target)
	current, row, err := s.readTranslationTargetFence(ctx, target)
	if err != nil && !errors.Is(err, datastore.ErrNotFound) {
		return err
	}
	if productVariantTranslationTargetClosed(current, permission) {
		return nil
	}
	if !reflect.DeepEqual(current, permission.Before) {
		return datastore.ErrConflict
	}
	var applied bool
	if current == nil {
		applied, err = s.translationIndexCAS(ctx,
			"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence) VALUES (?,?,?,?,?,?,'STABLE','null') IF NOT EXISTS",
			mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, permission.RevocationToken)
	} else {
		applied, err = s.translationIndexCAS(ctx,
			"UPDATE translation_target_fences_by_name SET fence_token=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF target_name=? AND fence_token=? AND phase=? AND evidence=? AND write_intent=? AND target_creation_timestamp=?",
			permission.RevocationToken, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key,
			row.Name, row.Token, row.Phase, row.Evidence, row.Intent, row.CreationTimestamp)
	}
	if err != nil || applied {
		return err
	}
	current, _, err = s.readTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	if productVariantTranslationTargetClosed(current, permission) {
		return nil
	}
	return datastore.ErrConflict
}

func productVariantTranslationTargetClosed(current *datastore.TranslationTargetFence, permission datastore.ProductVariantTranslationTargetPermission) bool {
	next := datastore.CloneTranslationTargetFence(permission.Before)
	if next == nil {
		next = &datastore.TranslationTargetFence{Target: permission.Target, Phase: datastore.TranslationTargetStable}
	}
	next.Token = permission.RevocationToken
	return reflect.DeepEqual(current, next)
}

func (s *scyllaDatastore) BeginTranslationTargetWrite(ctx context.Context, target datastore.TranslationTargetKey, intent datastore.TranslationTargetWriteIntent, expected string) (*datastore.TranslationTargetFence, error) {
	for range 4 {
		current, err := s.GetTranslationTargetFence(ctx, target)
		if err != nil && !errors.Is(err, datastore.ErrNotFound) {
			return nil, err
		}
		if err := s.holdNamespaceProductVariantTarget(ctx, target); err != nil {
			return nil, err
		}
		next, err := datastore.PlanTranslationTargetWrite(current, target, intent, expected)
		if err != nil {
			return nil, err
		}
		if current != nil && current.Token == next.Token {
			return next, nil
		}
		next, err = s.prepareTranslationTargetPending(ctx, next, expected)
		if err != nil {
			return nil, err
		}
		if err := s.mutations.injector.Inject("reserve-target-head", failureBefore); err != nil {
			return nil, err
		}
		key, _ := datastore.TranslationTargetFenceID(target)
		rawIntent, err := json.Marshal(next.Intent)
		if err != nil {
			return nil, err
		}
		var applied bool
		if current == nil {
			applied, err = s.translationIndexCAS(ctx,
				"INSERT INTO translation_target_fences_by_name (namespace_uid,api_version,kind,name,target_name,fence_token,phase,evidence,write_intent) VALUES (?,?,?,?,?,?,'UPDATING','null',?) IF NOT EXISTS",
				mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, target.Name, next.Token, string(rawIntent))
		} else {
			applied, err = s.translationIndexCAS(ctx,
				"UPDATE translation_target_fences_by_name SET fence_token=?,phase='UPDATING',write_intent=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF phase='STABLE' AND fence_token=?",
				next.Token, string(rawIntent), mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, current.Token)
		}
		if err != nil {
			return nil, err
		}
		if applied {
			return next, nil
		}
	}
	return nil, datastore.ErrConflict
}

func (s *scyllaDatastore) CompleteTranslationTargetWrite(ctx context.Context, target datastore.TranslationTargetKey, token string, evidence *catalog.TranslationTargetEvidence) error {
	current, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	next, err := datastore.PlanTranslationTargetCompletion(current, token, evidence)
	if err != nil || current.Phase == datastore.TranslationTargetStable {
		return err
	}
	key, _ := datastore.TranslationTargetFenceID(target)
	raw, err := json.Marshal(next.Evidence)
	if err != nil {
		return err
	}
	var createdAt *time.Time
	if !next.CreationTimestamp.IsZero() {
		createdAt = &next.CreationTimestamp
	}
	applied, err := s.translationIndexCAS(ctx,
		"UPDATE translation_target_fences_by_name SET phase='STABLE',evidence=?,write_intent=null,target_creation_timestamp=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF phase='UPDATING' AND fence_token=?",
		string(raw), createdAt, mustParseUUID(target.NamespaceUID), target.APIVersion, target.Kind, key, token)
	if err != nil {
		return err
	}
	if applied {
		return s.closeTranslationTargetPending(ctx, current, current.Intent.Deleting)
	}
	latest, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	_, err = datastore.PlanTranslationTargetCompletion(latest, token, evidence)
	return err
}

func (s *scyllaDatastore) abortTranslationTargetWrite(ctx context.Context, current *datastore.TranslationTargetFence, evidence *catalog.TranslationTargetEvidence) error {
	next, err := datastore.PlanTranslationTargetAbort(current, current.Token, evidence)
	if err != nil {
		return err
	}
	if err := s.mutations.injector.Inject("publish-target-abort", failureBefore); err != nil {
		return err
	}
	key, _ := datastore.TranslationTargetFenceID(current.Target)
	raw, err := json.Marshal(next.Evidence)
	if err != nil {
		return err
	}
	var createdAt *time.Time
	if !next.CreationTimestamp.IsZero() {
		createdAt = &next.CreationTimestamp
	}
	applied, err := s.translationIndexCAS(ctx,
		"UPDATE translation_target_fences_by_name SET phase='STABLE',evidence=?,write_intent=null,target_creation_timestamp=? WHERE namespace_uid=? AND api_version=? AND kind=? AND name=? IF phase='UPDATING' AND fence_token=?",
		string(raw), createdAt, mustParseUUID(current.Target.NamespaceUID), current.Target.APIVersion,
		current.Target.Kind, key, current.Token)
	if err != nil {
		return err
	}
	if applied {
		return s.closeTranslationTargetPending(ctx, current, current.Intent.PreviousUID == "" && evidence == nil)
	}
	latest, err := s.GetTranslationTargetFence(ctx, current.Target)
	if err != nil {
		return err
	}
	_, err = datastore.PlanTranslationTargetAbort(latest, current.Token, evidence)
	return err
}
