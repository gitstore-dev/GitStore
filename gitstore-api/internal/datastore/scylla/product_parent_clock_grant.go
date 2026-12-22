// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
)

type productParentClockGrant struct {
	Epoch string `json:"epoch"`
}

func validateProductParentClockGrant(grant *productParentClockGrant) error {
	if grant == nil {
		return datastore.ErrRepairRequired
	}
	id, err := uuid.Parse(grant.Epoch)
	if err != nil || id == uuid.Nil || id.String() != grant.Epoch {
		return datastore.ErrRepairRequired
	}
	return nil
}

func validateFrozenProductClockMutation(intent productMutationIntent, grant *productParentClockGrant, mutation translationTargetMutation) error {
	var source translationTargetSourceRecord
	parentOperation := mutation.productVariantParentOperation()
	id, err := uuid.Parse(intent.OperationID)
	if err != nil || id == uuid.Nil || id.String() != intent.OperationID ||
		validateProductParentClockGrant(grant) != nil || mutation.Kind != "Product" ||
		mutation.Backfilling != (intent.Operation == "translation-backfill") ||
		(parentOperation != "" && parentOperation != intent.OperationID) ||
		(mutation.ParentStatusOperation != "" && !mutation.Retiring && intent.Operation != "update") ||
		json.Unmarshal([]byte(mutation.NextIdentity), &source) != nil ||
		((parentOperation == "" || mutation.ParentUpdateOperation != "" || mutation.Retiring) && source.MutationID != intent.OperationID) ||
		mutation.NamespaceUID != intent.NamespaceUID.String() ||
		mutation.UID != intent.ProductUID.String() {
		return datastore.ErrRepairRequired
	}
	raw, err := json.Marshal(mutation)
	if err != nil {
		return err
	}
	if _, err := decodeTranslationTargetMutation(mutation.Namespace, string(raw)); err != nil {
		return err
	}
	return nil
}

func (s *scyllaDatastore) reserveFrozenProductParentClock(ctx context.Context, intent productMutationIntent, grant *productParentClockGrant, mutation translationTargetMutation) (translationTargetMutationClock, error) {
	if err := validateFrozenProductClockMutation(intent, grant, mutation); err != nil {
		return translationTargetMutationClock{}, err
	}
	raw, err := json.Marshal(mutation)
	if err != nil {
		return translationTargetMutationClock{}, err
	}
	current, err := s.readTranslationTargetMutationClock(ctx, mutation.Namespace)
	if err != nil {
		return translationTargetMutationClock{}, err
	}
	if current.Epoch != grant.Epoch || current.Owner != "" {
		return translationTargetMutationClock{}, datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("reserve-target-source", failureBefore); err != nil {
		return translationTargetMutationClock{}, err
	}
	next, err := gocql.RandomUUID()
	if err != nil {
		return translationTargetMutationClock{}, err
	}
	applied, err := s.translationIndexCAS(ctx,
		"UPDATE "+translationTargetMutationClockTable+" SET translation_epoch=?,translation_owner=? WHERE namespace=? IF translation_epoch=? AND translation_owner=''",
		next.String(), string(raw), mutation.Namespace, grant.Epoch)
	if err != nil {
		return translationTargetMutationClock{}, err
	}
	if !applied {
		return translationTargetMutationClock{}, datastore.ErrConflict
	}
	if err := s.mutations.injector.Inject("reserve-target-source", failureAfter); err != nil {
		return translationTargetMutationClock{}, err
	}
	return translationTargetMutationClock{Epoch: next.String(), Owner: string(raw), CoverageEpoch: current.CoverageEpoch}, nil
}

func (s *scyllaDatastore) fenceProductParentClock(ctx context.Context, intent productMutationIntent, payload productMutationPayload, ensureLease func() error) error {
	if payload.ParentClock == nil {
		return nil
	}
	row := payload.Previous
	if row == nil {
		row = payload.Next
	}
	if validateProductParentClockGrant(payload.ParentClock) != nil || row == nil || ensureLease == nil {
		return datastore.ErrRepairRequired
	}
	for range 4 {
		if err := ensureLease(); err != nil {
			return err
		}
		current, err := s.readTranslationTargetMutationClock(ctx, row.Namespace)
		if err != nil {
			return err
		}
		if current.Epoch != payload.ParentClock.Epoch {
			if current.Owner == "" {
				return nil
			}
			owner, err := decodeTranslationTargetMutation(row.Namespace, current.Owner)
			if err != nil {
				return err
			}
			if owner.productVariantParentOperation() == intent.OperationID &&
				(owner.Kind != "Product" || owner.NamespaceUID != intent.NamespaceUID.String() || owner.UID != intent.ProductUID.String()) {
				return datastore.ErrRepairRequired
			}
			return nil
		}
		if current.Owner != "" {
			return datastore.ErrRepairRequired
		}
		next, err := gocql.RandomUUID()
		if err != nil {
			return err
		}
		applied, err := s.translationIndexCAS(ctx,
			"UPDATE "+translationTargetMutationClockTable+" SET translation_epoch=? WHERE namespace=? IF translation_epoch=? AND translation_owner=''",
			next.String(), row.Namespace, payload.ParentClock.Epoch)
		if err != nil {
			return err
		}
		if applied {
			return nil
		}
	}
	return datastore.ErrConflict
}
