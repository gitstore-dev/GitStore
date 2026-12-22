// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTranslationNativeVariantGlobalAuditNamespaceLifetimePages(t *testing.T) {
	writer, reader, raw := newIsolatedTestStores(t)
	ns := nativeAuditNamespace(t, writer)
	oldNamespaceUID := uuid.NewString()
	current := []nativeAuditVariant{
		seedNativeAuditVariant(t, writer, raw, ns, "shared-name"),
		seedNativeAuditVariant(t, writer, raw, ns, "current-only"),
	}

	type oldRow struct {
		uid, name, identity string
		created             time.Time
	}
	old := []oldRow{
		{uid: uuid.NewString(), name: "shared-name", created: current[0].created.Add(-time.Second)},
		{uid: uuid.NewString(), name: "old-only", created: current[0].created.Add(-2 * time.Second)},
	}
	for i := range old {
		row := &old[i]
		row.identity = fmt.Sprintf(`{"NamespaceUID":%q,"WriteToken":"old-token","ContentDigest":"old-digest"}`, oldNamespaceUID)
		scope := datastore.ProductVariantCursorScope{Namespace: ns.Name, NamespaceUID: oldNamespaceUID, Kind: "metadata"}
		require.NoError(t, raw.Query(`INSERT INTO product_variants_by_key
			(namespace,namespace_uid,creation_timestamp,uid,name,api_version,kind,generation,resource_version,
			product_ref_name,namespace_bucket,spec,body,translation_source_identity)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, ns.Name, mustTranslationUUID(t, oldNamespaceUID), row.created,
			mustTranslationUUID(t, row.uid), row.name, current[0].key.APIVersion, "ProductVariant", int64(1), "7",
			"parent", scylla.VariantDiscoveryBucketForTest(scope, mustTranslationUUID(t, row.uid)),
			current[0].spec, "old-body", row.identity).Exec())
	}

	auditor := reader.(datastore.TranslationTargetAuditStore)
	hints := make(map[string]datastore.TranslationTargetSourceAuditHint)
	cursor, scanned, pages := "", 0, 0
	for range 200 {
		page, err := auditor.ListTranslationTargetSourceAudit(t.Context(), ns.UID, cursor, 1)
		require.NoError(t, err)
		require.LessOrEqual(t, page.Scanned, 1)
		scanned += page.Scanned
		pages++
		for _, hint := range page.Items {
			require.NotContains(t, hints, hint.UID)
			hints[hint.UID] = hint
		}
		if page.Next == "" {
			cursor = ""
			break
		}
		require.NotEqual(t, cursor, page.Next)
		cursor = page.Next
	}
	require.Empty(t, cursor, "global traversal must terminate")
	require.GreaterOrEqual(t, scanned, len(old)+len(current))
	require.Greater(t, pages, 1)
	require.Len(t, hints, len(current))
	for _, row := range old {
		require.NotContains(t, hints, row.uid, "a prior namespace lifetime is not current evidence")
	}
	for _, variant := range current {
		hint, ok := hints[variant.uid]
		require.True(t, ok)
		require.Equal(t, variant.key, hint.Target)
		require.Equal(t, ns.Name, hint.Namespace)
		require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
	}

	progress := verifyNativeAudit(t, auditor, ns)
	require.GreaterOrEqual(t, progress.Scanned, int64(2*(len(old)+len(current))))
	_, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, ns.UID)
	require.NoError(t, err)
	fences := reader.(datastore.TranslationTargetFenceStore)
	head, err := fences.GetTranslationTargetFence(t.Context(), current[0].key)
	require.NoError(t, err)
	require.NotNil(t, head.Evidence)
	require.Equal(t, current[0].uid, head.Evidence.UID)
	oldOnly := current[0].key
	oldOnly.Name = "old-only"
	_, err = fences.GetTranslationTargetFence(t.Context(), oldOnly)
	require.ErrorIs(t, err, datastore.ErrNotFound)

	for _, row := range old {
		var namespaceUID gocql.UUID
		var name, body, identity, version string
		require.NoError(t, raw.Query(`SELECT namespace_uid,name,body,translation_source_identity,resource_version
			FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
			ns.Name, row.created, mustTranslationUUID(t, row.uid)).Consistency(gocql.Serial).
			Scan(&namespaceUID, &name, &body, &identity, &version))
		require.Equal(t, oldNamespaceUID, namespaceUID.String())
		require.Equal(t, row.name, name)
		require.Equal(t, "old-body", body)
		require.Equal(t, row.identity, identity)
		require.Equal(t, "7", version)
	}
}

func TestTranslationNativeVariantGlobalAuditMissingNamespaceUIDFailsClosed(t *testing.T) {
	for _, corrupt := range []string{"null", "zero"} {
		t.Run(corrupt, func(t *testing.T) {
			writer, reader, raw := newIsolatedTestStores(t)
			ns := nativeAuditNamespace(t, writer)
			variant := seedNativeAuditVariant(t, writer, raw, ns, "unknown-lifetime")
			if corrupt == "null" {
				require.NoError(t, raw.Query(`UPDATE product_variants_by_key SET namespace_uid=null
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					ns.Name, variant.created, mustTranslationUUID(t, variant.uid)).Exec())
			} else {
				require.NoError(t, raw.Query(`UPDATE product_variants_by_key SET namespace_uid=?
					WHERE namespace=? AND creation_timestamp=? AND uid=?`,
					mustTranslationUUID(t, uuid.Nil.String()), ns.Name, variant.created, mustTranslationUUID(t, variant.uid)).Exec())
			}

			auditor := reader.(datastore.TranslationTargetAuditStore)
			var previous datastore.TranslationAuditProgress
			var auditErr error
			for range 200 {
				progress, err := auditor.RepairTranslationTargetAuditTurn(t.Context(), ns.UID, 1)
				if err != nil {
					auditErr = err
					break
				}
				require.NotEqual(t, "Verified", progress.Phase)
				previous = progress
			}
			require.Error(t, auditErr, "unknown namespace ownership must not certify coverage")
			if previous.ResourceVersion != "" {
				stored, err := auditor.GetTranslationTargetAuditProgress(t.Context(), ns.UID)
				require.NoError(t, err)
				require.Equal(t, previous, stored, "a failed page must not advance progress")
			}
			_, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, ns.UID)
			require.Error(t, err)
			var uid gocql.UUID
			require.NoError(t, raw.Query(`SELECT uid FROM product_variants_by_key
				WHERE namespace=? AND creation_timestamp=? AND uid=?`,
				ns.Name, variant.created, mustTranslationUUID(t, variant.uid)).Consistency(gocql.Serial).Scan(&uid))
			require.Equal(t, variant.uid, uid.String())
		})
	}
}
