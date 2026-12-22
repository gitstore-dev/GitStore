// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestNativeVariantAuditMissingHeadDoesNotInventHistoricalEvidence(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ns := nativeAuditNamespace(t, first)
	v := seedNativeAuditVariant(t, first, raw, ns, "unowned")
	auditor := second.(datastore.TranslationTargetAuditStore)
	hint := nativeAuditHints(t, auditor, ns)[v.uid]
	key, err := datastore.TranslationTargetFenceID(v.key)
	require.NoError(t, err)
	var before string
	require.NoError(t, raw.Query(`SELECT translation_source_identity FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, ns.Name, v.created, mustTranslationUUID(t, v.uid)).
		Consistency(gocql.Serial).Scan(&before))
	require.NoError(t, raw.Query(`DELETE FROM translation_target_fences_by_name
		WHERE namespace_uid=? AND api_version=? AND kind=? AND name=?`,
		mustTranslationUUID(t, ns.UID), v.key.APIVersion, v.key.Kind, key).Exec())
	require.ErrorIs(t, auditor.RecoverTranslationTargetSourceAudit(t.Context(), hint), datastore.ErrRepairRequired)
	var after string
	require.NoError(t, raw.Query(`SELECT translation_source_identity FROM product_variants_by_key
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, ns.Name, v.created, mustTranslationUUID(t, v.uid)).
		Consistency(gocql.Serial).Scan(&after))
	require.Equal(t, before, after)
	_, err = second.(datastore.TranslationTargetFenceStore).GetTranslationTargetFence(t.Context(), v.key)
	require.ErrorIs(t, err, datastore.ErrNotFound)
}

func TestNativeVariantAuditUnownedPendingTargetIsNotCancelled(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ns := nativeAuditNamespace(t, first)
	v := seedNativeAuditVariant(t, first, raw, ns, "pending")
	auditor := second.(datastore.TranslationTargetAuditStore)
	hint := nativeAuditHints(t, auditor, ns)[v.uid]
	fences := first.(datastore.TranslationTargetWriteFenceStore)
	stable, err := fences.GetTranslationTargetFence(t.Context(), v.key)
	require.NoError(t, err)
	pending, err := fences.BeginTranslationTargetWrite(t.Context(), v.key, datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), PreviousUID: v.uid, NextUID: v.uid,
		ExpectedResourceVersion: hint.ResourceVersion, SourceDigest: stable.Evidence.ContentDigest,
		CreationTimestamp: v.created,
	}, stable.Token)
	require.NoError(t, err)
	require.ErrorIs(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint), datastore.ErrRepairRequired)
	require.ErrorIs(t, auditor.RecoverTranslationTargetSourceAudit(t.Context(), hint), datastore.ErrProjectionNotReady)
	actual, err := fences.GetTranslationTargetFence(t.Context(), v.key)
	require.NoError(t, err)
	require.Equal(t, pending, actual)
}
