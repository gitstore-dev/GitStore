// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"errors"
	"testing"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/stretchr/testify/require"
)

func TestTranslationExplicitTargetRecoveryLostAcknowledgmentAndReplacement(t *testing.T) {
	first, _, open := newRestartableNamespaceProjectionStore(t)
	namespace := createNamespaceProjectionFixtures(t, first, 1)[0]
	auditor := first.(datastore.TranslationTargetAuditStore)

	restore := scylla.FailMutationAfterForTest(first, "advance-target-audit")
	_, err := auditor.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 8)
	restore()
	require.Error(t, err, "a committed progress write can lose its response")
	committed, err := auditor.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.NotEmpty(t, committed.ResourceVersion)

	replacement := open()
	replacementAuditor := replacement.(datastore.TranslationTargetAuditStore)
	progress, err := replacementAuditor.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.Equal(t, committed, progress)
	var epoch string
	for range 200 {
		_, err = replacementAuditor.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 8)
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "maintenance: %v", err)
		epoch, err = datastore.ReadTranslationTargetAuditCoverage(t.Context(), replacementAuditor, namespace.UID)
		if err == nil {
			break
		}
		require.True(t, errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrRepairRequired), "coverage: %v", err)
	}
	require.NotEmpty(t, epoch)
}

func TestTranslationExplicitTargetRecoveryFencesLateWriter(t *testing.T) {
	first, _, open := newRestartableNamespaceProjectionStore(t)
	replacement := open()
	namespace := createNamespaceProjectionFixtures(t, first, 1)[0]
	worker := first.(datastore.TranslationTargetAuditStore)
	auditor := replacement.(datastore.TranslationTargetAuditStore)
	ready := false
	for range 200 {
		_, err := worker.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 8)
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "maintenance: %v", err)
		progress, err := auditor.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
		if errors.Is(err, datastore.ErrNotFound) {
			continue
		}
		require.NoError(t, err)
		layout, _, err := datastore.DecodeTranslationTargetSourceAuditCursor(namespace.UID, "scylla", progress.Cursor, 8)
		require.NoError(t, err)
		if progress.Phase == "Verifying" && layout == 4 {
			page, err := auditor.ListTranslationTargetSourceAudit(t.Context(), namespace.UID, progress.Cursor, 8)
			require.NoError(t, err)
			if page.Next == "" {
				ready = true
				break
			}
		}
	}
	require.True(t, ready, "verification should reach its final page")

	target := newProduct(namespace.Name, "racing-file")
	target.Kind, target.APIVersion = "File", "storage.gitstore.dev/v1beta1"
	target.Generation, target.ResourceVersion = 0, ""
	injected := false
	restore := scylla.RunMutationBeforeForTest(first, "advance-target-audit", func() {
		injected = true
		require.NoError(t, writeNativeTranslationTarget(t.Context(), replacement, target, true, ""))
		target.Generation, target.ResourceVersion, target.Body = 1, "1", "retained writer data"
		require.NoError(t, writeNativeTranslationTarget(t.Context(), replacement, target, false, ""))
	})
	for range 20 {
		_, err := worker.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 8)
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "maintenance: %v", err)
		if injected {
			break
		}
	}
	restore()
	require.True(t, injected)
	stale, err := auditor.GetTranslationTargetAuditProgress(t.Context(), namespace.UID)
	require.NoError(t, err)
	require.Equal(t, "Verified", stale.Phase)
	_, err = datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, namespace.UID)
	require.ErrorIs(t, err, datastore.ErrConflict, "saved Verified progress must not certify a later writer")

	restarted := replacement.(datastore.TranslationTargetAuditStore)
	var epoch string
	for range 200 {
		_, err = restarted.RepairTranslationTargetAuditTurn(t.Context(), namespace.UID, 8)
		require.True(t, err == nil || errors.Is(err, datastore.ErrConflict), "maintenance: %v", err)
		epoch, err = datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, namespace.UID)
		if err == nil {
			break
		}
		require.True(t, errors.Is(err, datastore.ErrConflict) || errors.Is(err, datastore.ErrRepairRequired), "coverage: %v", err)
	}
	require.NotEmpty(t, epoch)
	require.NotEqual(t, stale.TargetMutationEpoch, epoch)
	retained, err := replacement.GetFile(t.Context(), target.UID)
	require.NoError(t, err)
	require.Equal(t, target.Body, retained.Body)
	require.Equal(t, target.ResourceVersion, retained.ResourceVersion)
}
