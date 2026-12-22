// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"errors"
	"reflect"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
)

// Only the frozen native lifecycle owner can settle a native target write.
// In particular, a missing or empty target head cannot establish historical
// ownership or exclude an older direct writer.
func nativeVariantAuditOwnerMatches(hint datastore.TranslationTargetSourceAuditHint, target *datastore.TranslationTargetFence, owner datastore.ProductVariantNamespaceOperation, epoch int64) bool {
	return target != nil && target.Intent != nil &&
		owner.Epoch == epoch && owner.Epoch > 0 && owner.OperationID == target.Intent.ID &&
		owner.Phase != datastore.ProductVariantNamespaceClosed &&
		owner.Source.NamespaceUID == hint.Target.NamespaceUID &&
		owner.Source.Identity.Namespace == hint.Namespace &&
		owner.Source.Identity.Name == hint.Target.Name &&
		owner.Source.Identity.UID == hint.UID &&
		owner.Source.CreationTimestamp.Equal(hint.CreationTimestamp) &&
		owner.TargetPermission != nil && owner.TargetPermission.Target == hint.Target &&
		owner.TargetWritePermission != nil && reflect.DeepEqual(owner.TargetWritePermission, target)
}

func (s *scyllaDatastore) recoverNativeVariantTranslationAudit(ctx context.Context, hint datastore.TranslationTargetSourceAuditHint, target *datastore.TranslationTargetFence) error {
	fence, err := s.readNamespaceCatalogFence(ctx, mustParseUUID(hint.Target.NamespaceUID))
	if errors.Is(err, gocql.ErrNotFound) {
		return datastore.ErrProjectionNotReady
	}
	if err != nil {
		return err
	}
	if fence.Pending != 1 || fence.OwnerOperation == nil {
		return datastore.ErrProjectionNotReady
	}
	owner, err := decodeNamespaceCatalogOwner(*fence.OwnerOperation)
	if err != nil {
		return err
	}
	if !nativeVariantAuditOwnerMatches(hint, target, owner, fence.Epoch) {
		return datastore.ErrProjectionNotReady
	}
	if err := s.RecoverProductVariantNamespaceOperation(ctx, hint.Target.NamespaceUID, owner.Epoch, owner.OperationID); err != nil {
		return err
	}
	// Recovery may have committed or revoked the frozen write. Re-discover the
	// source and target instead of certifying the stale hint.
	return datastore.ErrConflict
}
