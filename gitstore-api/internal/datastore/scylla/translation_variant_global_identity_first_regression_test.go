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

type nativeGlobalIdentityAuthoritySnapshot struct {
	NamespaceUID *gocql.UUID
	Name         string
	Body         string
	Identity     string
	Version      string
	Retired      *bool
}

func readNativeGlobalIdentityAuthority(t *testing.T, raw *gocql.Session, namespace string, variant nativeAuditVariant) nativeGlobalIdentityAuthoritySnapshot {
	t.Helper()
	var row nativeGlobalIdentityAuthoritySnapshot
	require.NoError(t, raw.Query(`SELECT namespace_uid,name,body,translation_source_identity,resource_version,translation_retired
		FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		namespace, variant.created, mustTranslationUUID(t, variant.uid)).Consistency(gocql.Serial).
		Scan(&row.NamespaceUID, &row.Name, &row.Body, &row.Identity, &row.Version, &row.Retired))
	return row
}

func TestTranslationNativeGlobalIdentityFirstRejectsUnknownAndMisnamedOwnership(t *testing.T) {
	for _, ownership := range []string{"null", "zero", "current-uid-wrong-name"} {
		t.Run(ownership, func(t *testing.T) {
			writer, reader, raw := newIsolatedTestStores(t)
			ns := nativeAuditNamespace(t, writer)
			other := nativeAuditNamespace(t, writer)
			seedNativeAuditVariant(t, writer, raw, ns, "current")
			variant := seedNativeAuditVariant(t, writer, raw, other, "foreign")
			auditor := reader.(datastore.TranslationTargetAuditStore)
			hint := nativeAuditHints(t, auditor, other)[variant.uid]
			require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
			fences := reader.(datastore.TranslationTargetFenceStore)
			originalHead, err := fences.GetTranslationTargetFence(t.Context(), variant.key)
			require.NoError(t, err)

			var namespaceUID any
			switch ownership {
			case "zero":
				namespaceUID = mustTranslationUUID(t, uuid.Nil.String())
			case "current-uid-wrong-name":
				namespaceUID = mustTranslationUUID(t, ns.UID)
			}
			require.NoError(t, raw.Query(`UPDATE product_variants_by_key SET namespace_uid=?
				WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				namespaceUID, other.Name, variant.created, mustTranslationUUID(t, variant.uid)).Exec())
			before := readNativeGlobalIdentityAuthority(t, raw, other.Name, variant)
			if ownership == "null" {
				require.Nil(t, before.NamespaceUID)
			} else {
				require.NotNil(t, before.NamespaceUID)
				require.Equal(t, namespaceUID, *before.NamespaceUID)
			}

			cursor, failed := "", false
			for range 200 {
				page, err := auditor.ListTranslationTargetSourceAudit(t.Context(), ns.UID, cursor, 1)
				if err != nil {
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
					require.Equal(t, datastore.TranslationTargetSourceAuditPage{}, page)
					failed = true
					break
				}
				require.LessOrEqual(t, page.Scanned, 1)
				require.NotEmpty(t, page.Next, "malformed foreign-named authority must not be omitted")
				cursor = page.Next
			}
			require.True(t, failed, "global scan must reject ownership before namespace name filtering")

			var previous datastore.TranslationAuditProgress
			failed = false
			for range 200 {
				progress, err := auditor.RepairTranslationTargetAuditTurn(t.Context(), ns.UID, 1)
				if err != nil {
					require.ErrorIs(t, err, datastore.ErrRepairRequired)
					failed = true
					break
				}
				require.NotEqual(t, "Verified", progress.Phase)
				previous = progress
			}
			require.True(t, failed)
			require.NotEmpty(t, previous.ResourceVersion)
			stored, err := auditor.GetTranslationTargetAuditProgress(t.Context(), ns.UID)
			require.NoError(t, err)
			require.Equal(t, previous, stored, "rejected ownership must not advance durable progress")
			_, err = datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, ns.UID)
			require.Error(t, err)
			missing := variant.key
			missing.NamespaceUID, missing.Name = ns.UID, "missing"
			require.Error(t, datastore.ReadTranslationTargetAbsence(t.Context(), missing, auditor, fences.GetTranslationTargetFence))

			require.Error(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
			require.Error(t, auditor.RecoverTranslationTargetSourceAudit(t.Context(), hint))
			hint.Target.NamespaceUID = ns.UID
			require.ErrorIs(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint), datastore.ErrRepairRequired)
			require.ErrorIs(t, auditor.RecoverTranslationTargetSourceAudit(t.Context(), hint), datastore.ErrRepairRequired)
			require.Equal(t, before, readNativeGlobalIdentityAuthority(t, raw, other.Name, variant),
				"rejection must preserve authoritative material, identity and retirement state")
			head, err := fences.GetTranslationTargetFence(t.Context(), variant.key)
			require.NoError(t, err)
			require.Equal(t, originalHead, head, "failed validation must not rewrite the target head")
		})
	}
}

func TestTranslationNativeGlobalIdentityFirstExcludesValidOtherNamespaceAcrossPages(t *testing.T) {
	writer, reader, raw := newIsolatedTestStores(t)
	ns := nativeAuditNamespace(t, writer)
	other := nativeAuditNamespace(t, writer)
	current := []nativeAuditVariant{
		seedNativeAuditVariant(t, writer, raw, ns, "shared-name"),
		seedNativeAuditVariant(t, writer, raw, ns, "current-only"),
	}
	foreign := []nativeAuditVariant{
		seedNativeAuditVariant(t, writer, raw, other, "shared-name"),
		seedNativeAuditVariant(t, writer, raw, other, "foreign-only"),
	}
	before := make([]nativeGlobalIdentityAuthoritySnapshot, len(foreign))
	for i, variant := range foreign {
		before[i] = readNativeGlobalIdentityAuthority(t, raw, other.Name, variant)
	}
	auditor := reader.(datastore.TranslationTargetAuditStore)
	hints := nativeAuditHints(t, auditor, ns)
	require.Len(t, hints, len(current))
	for _, variant := range current {
		hint, ok := hints[variant.uid]
		require.True(t, ok)
		require.Equal(t, variant.key, hint.Target)
		require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
	}
	for _, variant := range foreign {
		require.NotContains(t, hints, variant.uid)
	}
	progress := verifyNativeAudit(t, auditor, ns)
	require.GreaterOrEqual(t, progress.Scanned, int64(2*(len(current)+len(foreign))))
	_, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, ns.UID)
	require.NoError(t, err)
	fences := reader.(datastore.TranslationTargetFenceStore)
	foreignOnly := foreign[1].key
	foreignOnly.NamespaceUID = ns.UID
	_, err = fences.GetTranslationTargetFence(t.Context(), foreignOnly)
	require.ErrorIs(t, err, datastore.ErrNotFound)
	for i, variant := range foreign {
		require.Equal(t, before[i], readNativeGlobalIdentityAuthority(t, raw, other.Name, variant))
		head, err := fences.GetTranslationTargetFence(t.Context(), variant.key)
		require.NoError(t, err)
		require.NotNil(t, head.Evidence)
		require.Equal(t, variant.uid, head.Evidence.UID)
	}
}
