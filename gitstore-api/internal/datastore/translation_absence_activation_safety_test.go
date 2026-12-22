// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package datastore_test

import (
	"context"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTranslationAbsenceCannotActivateFromCoverageAndVacancyAlone(t *testing.T) {
	fence, _ := targetReadFixture()
	store := &targetAbsenceCoverage{epoch: uuid.NewString()}
	store.progress = datastore.TranslationAuditProgress{
		NamespaceUID: fence.Target.NamespaceUID, RunID: uuid.NewString(), ResourceVersion: "1",
		Phase: "Verified", DescriptorDigest: translation.CapabilityDigest(), TargetMutationEpoch: store.epoch,
	}

	err := datastore.ReadTranslationTargetAbsence(t.Context(), fence.Target, store,
		func(context.Context, datastore.TranslationTargetKey) (*datastore.TranslationTargetFence, error) {
			return nil, datastore.ErrNotFound
		})
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
}

func TestTranslationCoverageRejectsLegacyOrUncoveredSource(t *testing.T) {
	fence, metadata := targetReadFixture()
	hint := datastore.TranslationTargetSourceAuditHint{
		Target: fence.Target, Namespace: metadata.Evidence.Namespace, UID: metadata.Evidence.UID,
		CreationTimestamp: fence.CreationTimestamp, ResourceVersion: metadata.Evidence.ResourceVersion,
	}
	require.NoError(t, datastore.ValidateTranslationTargetSourceCoverage(hint, metadata.SourceIdentity, fence))

	for _, tc := range []struct {
		name   string
		mutate func(*datastore.TranslationTargetSourceAuditHint, *datastore.TranslationTargetSourceIdentity, **datastore.TranslationTargetFence)
		want   error
	}{
		{"legacy missing namespace", func(_ *datastore.TranslationTargetSourceAuditHint, source *datastore.TranslationTargetSourceIdentity, _ **datastore.TranslationTargetFence) {
			source.NamespaceUID = ""
		}, datastore.ErrRepairRequired},
		{"legacy missing write token", func(_ *datastore.TranslationTargetSourceAuditHint, source *datastore.TranslationTargetSourceIdentity, _ **datastore.TranslationTargetFence) {
			source.WriteToken = ""
		}, datastore.ErrRepairRequired},
		{"legacy missing content digest", func(_ *datastore.TranslationTargetSourceAuditHint, source *datastore.TranslationTargetSourceIdentity, _ **datastore.TranslationTargetFence) {
			source.ContentDigest = ""
		}, datastore.ErrRepairRequired},
		{"different namespace incarnation", func(_ *datastore.TranslationTargetSourceAuditHint, source *datastore.TranslationTargetSourceIdentity, _ **datastore.TranslationTargetFence) {
			source.NamespaceUID = uuid.NewString()
		}, datastore.ErrRepairRequired},
		{"missing head", func(_ *datastore.TranslationTargetSourceAuditHint, _ *datastore.TranslationTargetSourceIdentity, head **datastore.TranslationTargetFence) {
			*head = nil
		}, datastore.ErrRepairRequired},
		{"source not covered by head", func(hint *datastore.TranslationTargetSourceAuditHint, _ *datastore.TranslationTargetSourceIdentity, _ **datastore.TranslationTargetFence) {
			hint.UID = uuid.NewString()
		}, datastore.ErrConflict},
		{"source incarnation not covered", func(hint *datastore.TranslationTargetSourceAuditHint, _ *datastore.TranslationTargetSourceIdentity, _ **datastore.TranslationTargetFence) {
			hint.CreationTimestamp = hint.CreationTimestamp.Add(time.Second)
		}, datastore.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			currentHint, source := hint, metadata.SourceIdentity
			head := datastore.CloneTranslationTargetFence(fence)
			tc.mutate(&currentHint, &source, &head)
			require.ErrorIs(t, datastore.ValidateTranslationTargetSourceCoverage(currentHint, source, head), tc.want)
		})
	}
}
