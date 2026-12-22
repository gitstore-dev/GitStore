// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/google/uuid"
)

func (*scyllaDatastore) TranslationTargetCoverageVerificationDigest() string {
	digest := sha256.Sum256([]byte("gitstore-scylla-target-coverage-material/v4\n" + translation.CapabilityDigest()))
	return hex.EncodeToString(digest[:])
}

// This checks the observed authority, not writer exclusion. An old or direct
// datastore writer can still mutate it after verification without advancing the
// coverage epoch, so this prerequisite must not activate absence proofs.
func validateTranslationTargetCoverageMaterial(ctx context.Context, hint datastore.TranslationTargetSourceAuditHint, source datastore.TranslationTargetSourceIdentity, spec, body string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if datastore.ValidateTranslationTargetSourceAuditHint(hint) != nil ||
		source.NamespaceUID != hint.Target.NamespaceUID {
		return datastore.ErrRepairRequired
	}
	token, err := uuid.Parse(source.WriteToken)
	if err != nil || token == uuid.Nil || token.String() != source.WriteToken {
		return datastore.ErrRepairRequired
	}
	return verifyTranslationTargetRecoveryMaterial(ctx, &catalog.TranslationTargetEvidence{
		APIVersion: hint.Target.APIVersion, Kind: hint.Target.Kind, ContentDigest: source.ContentDigest,
	}, spec, body)
}

var _ datastore.TranslationTargetCoverageVerificationDigestStore = (*scyllaDatastore)(nil)
