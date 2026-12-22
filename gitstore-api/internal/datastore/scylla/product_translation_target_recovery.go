// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/google/uuid"
)

type productTranslationRecoveryKey struct{}

func (s *scyllaDatastore) recoverProductTranslationIntents(ctx context.Context) error {
	if ctx.Value(productTranslationRecoveryKey{}) != nil {
		return datastore.ErrProjectionNotReady
	}
	_, err := s.RecoverProductMutationIntents(context.WithValue(ctx, productTranslationRecoveryKey{}, true), 32)
	return err
}

// Product source writes are fenced and recovered by their durable Product
// intent, not by the legacy namespace/name keyed source projection.
func (s *scyllaDatastore) recoverProductTranslationTargetWrite(ctx context.Context, target datastore.TranslationTargetKey) error {
	fence, err := s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return err
	}
	if fence.Phase == datastore.TranslationTargetStable {
		return nil
	}
	recoveryErr := s.recoverProductTranslationIntents(ctx)
	fence, err = s.GetTranslationTargetFence(ctx, target)
	if err != nil {
		return errors.Join(recoveryErr, err)
	}
	if fence.Phase == datastore.TranslationTargetStable {
		return nil
	}
	return errors.Join(datastore.ErrProjectionNotReady, recoveryErr)
}

func productTranslationClockOperation(mutation translationTargetMutation) string {
	operation := mutation.productVariantParentOperation()
	if operation == "" {
		var source translationTargetSourceRecord
		if json.Unmarshal([]byte(mutation.NextIdentity), &source) != nil {
			return ""
		}
		operation = source.MutationID
	}
	id, err := uuid.Parse(operation)
	if err != nil || id == uuid.Nil || id.String() != operation {
		return ""
	}
	return operation
}

func (s *scyllaDatastore) recoverProductTranslationClock(ctx context.Context, mutation translationTargetMutation) error {
	operation := productTranslationClockOperation(mutation)
	if operation == "" {
		return datastore.ErrProjectionNotReady
	}
	recoveryErr := s.recoverProductTranslationIntents(ctx)
	current, err := s.readTranslationTargetMutationClock(ctx, mutation.Namespace)
	if err != nil {
		return errors.Join(recoveryErr, err)
	}
	if current.Owner == "" {
		return nil
	}
	owner, err := decodeTranslationTargetMutation(mutation.Namespace, current.Owner)
	if err != nil {
		return errors.Join(recoveryErr, err)
	}
	if productTranslationClockOperation(owner) != operation {
		return nil
	}
	return errors.Join(datastore.ErrProjectionNotReady, recoveryErr)
}
