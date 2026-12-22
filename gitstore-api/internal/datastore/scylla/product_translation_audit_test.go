// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

package scylla

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type productTranslationAuditCoverageFixture struct {
	progress datastore.TranslationAuditProgress
}

func (f *productTranslationAuditCoverageFixture) GetTranslationTargetAuditProgress(context.Context, string) (datastore.TranslationAuditProgress, error) {
	return f.progress, nil
}

func (f *productTranslationAuditCoverageFixture) ReadTranslationTargetCoverageEpoch(context.Context, string) (string, error) {
	return f.progress.TargetMutationEpoch, nil
}

func (*productTranslationAuditCoverageFixture) TranslationTargetCoverageVerificationDigest() string {
	return (&scyllaDatastore{}).TranslationTargetCoverageVerificationDigest()
}

func TestProductTranslationAuditCursor(t *testing.T) {
	shard, state, err := decodeProductTranslationAuditCursor(nil)
	require.NoError(t, err)
	require.Zero(t, shard)
	require.Empty(t, state)

	for _, index := range []int8{0, productNamespaceShardCount - 1} {
		pageState := []byte{0, 1, 2, 255}
		encoded := encodeProductTranslationAuditCursor(index, pageState)
		shard, state, err = decodeProductTranslationAuditCursor(encoded)
		require.NoError(t, err)
		require.Equal(t, index, shard)
		require.Equal(t, pageState, state)
	}

	for _, invalid := range [][]byte{
		[]byte("legacy-projection-page"),
		append([]byte(nil), productTranslationAuditCursor...),
		append(bytes.Clone(productTranslationAuditCursor), byte(productNamespaceShardCount)),
	} {
		_, _, err := decodeProductTranslationAuditCursor(invalid)
		require.ErrorIs(t, err, datastore.ErrInvalidArgument)
	}
}

func TestProductTranslationAuditInvalidatesLegacyCoverage(t *testing.T) {
	old := sha256.Sum256([]byte("gitstore-scylla-target-coverage-material/v3\n" + translation.CapabilityDigest()))
	namespace, epoch := uuid.NewString(), uuid.NewString()
	store := &productTranslationAuditCoverageFixture{progress: datastore.TranslationAuditProgress{
		NamespaceUID: namespace, RunID: uuid.NewString(), ResourceVersion: "1", Phase: "Verified",
		TargetMutationEpoch: epoch, DescriptorDigest: hex.EncodeToString(old[:]),
	}}
	_, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), store, namespace)
	require.ErrorIs(t, err, datastore.ErrRepairRequired)
	store.progress.DescriptorDigest = store.TranslationTargetCoverageVerificationDigest()
	observed, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), store, namespace)
	require.NoError(t, err)
	require.Equal(t, epoch, observed)
}
