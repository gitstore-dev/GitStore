// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors

//go:build scylla

package scylla_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/catalog"
	"github.com/gitstore-dev/gitstore/api/internal/datastore"
	"github.com/gitstore-dev/gitstore/api/internal/datastore/scylla"
	"github.com/gitstore-dev/gitstore/translation"
	"github.com/gocql/gocql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type nativeAuditVariant struct {
	key     datastore.TranslationTargetKey
	uid     string
	created time.Time
	spec    string
	body    string
}

// Seed the actual native authority and its target head, without a legacy
// product_variants_by_namespace row or a mocked discovery hint.
func seedNativeAuditVariant(t *testing.T, store datastore.Datastore, raw *gocql.Session, namespace *datastore.Namespace, name string) nativeAuditVariant {
	t.Helper()
	v := nativeAuditVariant{
		key: datastore.TranslationTargetKey{NamespaceUID: namespace.UID, APIVersion: "catalog.gitstore.dev/v1beta1", Kind: "ProductVariant", Name: name},
		uid: uuid.NewString(), created: time.Now().UTC().Truncate(time.Millisecond),
		spec: `{"productRef":{"name":"parent"}}`, body: "original",
	}
	digest, err := translation.TargetContentDigestStringSpec(t.Context(), v.key.APIVersion, v.key.Kind, v.spec, v.body)
	require.NoError(t, err)
	fences := store.(datastore.TranslationTargetWriteFenceStore)
	pending, err := fences.BeginTranslationTargetWrite(t.Context(), v.key, datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), NextUID: v.uid, SourceDigest: digest, CreationTimestamp: v.created,
	}, "")
	require.NoError(t, err)
	identity, err := json.Marshal(datastore.TranslationTargetSourceIdentity{
		NamespaceUID: namespace.UID, WriteToken: pending.Token, ContentDigest: digest,
	})
	require.NoError(t, err)
	scope := datastore.ProductVariantCursorScope{Namespace: namespace.Name, NamespaceUID: namespace.UID, Kind: "metadata"}
	require.NoError(t, raw.Query(`INSERT INTO product_variants_by_key
		(namespace,namespace_uid,creation_timestamp,uid,name,api_version,kind,generation,resource_version,
		product_ref_name,namespace_bucket,spec,body,translation_source_identity)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, namespace.Name, mustTranslationUUID(t, namespace.UID), v.created,
		mustTranslationUUID(t, v.uid), name, v.key.APIVersion, v.key.Kind, int64(1), "1", "parent",
		scylla.VariantDiscoveryBucketForTest(scope, mustTranslationUUID(t, v.uid)), v.spec, v.body, string(identity)).Exec())
	require.NoError(t, fences.CompleteTranslationTargetWrite(t.Context(), v.key, pending.Token, &catalog.TranslationTargetEvidence{
		APIVersion: v.key.APIVersion, Kind: v.key.Kind, Namespace: namespace.Name, Name: name,
		UID: v.uid, Generation: 1, ResourceVersion: "1", ContentDigest: digest,
	}))
	return v
}

func nativeAuditNamespace(t *testing.T, store datastore.Datastore) *datastore.Namespace {
	t.Helper()
	ns := &datastore.Namespace{UID: uuid.NewString(), Name: "variant-audit-" + uuid.NewString(), ResourceVersion: "1"}
	require.NoError(t, store.CreateNamespace(t.Context(), ns))
	return ns
}

func nativeAuditHints(t *testing.T, auditor datastore.TranslationTargetAuditStore, ns *datastore.Namespace) map[string]datastore.TranslationTargetSourceAuditHint {
	t.Helper()
	hints := make(map[string]datastore.TranslationTargetSourceAuditHint)
	cursor := ""
	for range 200 {
		page, err := auditor.ListTranslationTargetSourceAudit(t.Context(), ns.UID, cursor, 1)
		require.NoError(t, err)
		require.LessOrEqual(t, page.Scanned, 1)
		for _, hint := range page.Items {
			require.NotContains(t, hints, hint.UID)
			hints[hint.UID] = hint
		}
		if page.Next == "" {
			return hints
		}
		require.NotEqual(t, cursor, page.Next)
		cursor = page.Next
	}
	t.Fatal("native source traversal did not terminate")
	return nil
}

func verifyNativeAudit(t *testing.T, auditor datastore.TranslationTargetAuditStore, ns *datastore.Namespace) datastore.TranslationAuditProgress {
	t.Helper()
	for range 400 {
		progress, err := auditor.RepairTranslationTargetAuditTurn(t.Context(), ns.UID, 1)
		require.NoError(t, err)
		if progress.Phase == "Verified" {
			return progress
		}
	}
	t.Fatal("native target audit did not finish")
	return datastore.TranslationAuditProgress{}
}

func TestTranslationNativeVariantAuditPagesAndCoverage(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ns := nativeAuditNamespace(t, first)
	variants := make([]nativeAuditVariant, 3)
	for i := range variants {
		variants[i] = seedNativeAuditVariant(t, first, raw, ns, fmt.Sprintf("variant-%d", i))
	}
	auditor := second.(datastore.TranslationTargetAuditStore)
	hints := nativeAuditHints(t, auditor, ns)
	require.Len(t, hints, len(variants), "native-only sources must not disappear behind an empty legacy table")
	for _, v := range variants {
		hint, ok := hints[v.uid]
		require.True(t, ok)
		require.Equal(t, v.key, hint.Target)
		require.Equal(t, v.created, hint.CreationTimestamp)
		require.Equal(t, "1", hint.ResourceVersion)
		require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
	}
	progress := verifyNativeAudit(t, auditor, ns)
	require.GreaterOrEqual(t, progress.Scanned, int64(6), "repair and verification both traverse native records")
	epoch, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, ns.UID)
	require.NoError(t, err)
	require.Equal(t, progress.TargetMutationEpoch, epoch)
	missing := datastore.TranslationTargetKey{NamespaceUID: ns.UID, APIVersion: variants[0].key.APIVersion, Kind: "ProductVariant", Name: "missing"}
	fences := second.(datastore.TranslationTargetWriteFenceStore)
	require.ErrorIs(t, datastore.ReadTranslationTargetAbsence(t.Context(), missing, auditor, fences.GetTranslationTargetFence), datastore.ErrRepairRequired)
}

func TestTranslationNativeVariantAuditRejectsUncoveredMutationAndReplacement(t *testing.T) {
	first, second, raw := newIsolatedTestStores(t)
	ns := nativeAuditNamespace(t, first)
	v := seedNativeAuditVariant(t, first, raw, ns, "variant")
	auditor := second.(datastore.TranslationTargetAuditStore)
	hint := nativeAuditHints(t, auditor, ns)[v.uid]
	require.Equal(t, v.uid, hint.UID)
	require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
	verifyNativeAudit(t, auditor, ns)

	// A status-only version advance must be rediscovered, not accepted from
	// the stale observation; unchanged material remains covered.
	require.NoError(t, raw.Query(`UPDATE product_variants_by_key SET status=?,resource_version=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, `{"ready":true}`, "2",
		ns.Name, v.created, mustTranslationUUID(t, v.uid)).Exec())
	require.ErrorIs(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint), datastore.ErrConflict)
	hint = nativeAuditHints(t, auditor, ns)[v.uid]
	require.Equal(t, "2", hint.ResourceVersion)
	require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))

	// A direct unparticipating writer changes real native material without
	// advancing the coverage epoch or refreshing the source identity.
	require.NoError(t, raw.Query(`UPDATE product_variants_by_key SET body=?,resource_version=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, "uncovered", "3",
		ns.Name, v.created, mustTranslationUUID(t, v.uid)).Exec())
	var body string
	require.NoError(t, raw.Query(`SELECT body FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		ns.Name, v.created, mustTranslationUUID(t, v.uid)).Consistency(gocql.Serial).Scan(&body))
	require.Equal(t, "uncovered", body)
	require.ErrorIs(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint), datastore.ErrRepairRequired)
	fences := second.(datastore.TranslationTargetWriteFenceStore)
	require.ErrorIs(t, datastore.ReadTranslationTargetAbsence(t.Context(), v.key, auditor, fences.GetTranslationTargetFence), datastore.ErrConflict)

	// A same-name native replacement cannot inherit coverage from the old UID.
	replacement := uuid.NewString()
	require.NoError(t, raw.Query(`DELETE FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?`,
		ns.Name, v.created, mustTranslationUUID(t, v.uid)).Exec())
	scope := datastore.ProductVariantCursorScope{Namespace: ns.Name, NamespaceUID: ns.UID, Kind: "metadata"}
	require.NoError(t, raw.Query(`INSERT INTO product_variants_by_key
		(namespace,namespace_uid,creation_timestamp,uid,name,api_version,kind,generation,resource_version,product_ref_name,namespace_bucket,spec,body)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`, ns.Name, mustTranslationUUID(t, ns.UID), v.created,
		mustTranslationUUID(t, replacement), v.key.Name, v.key.APIVersion, v.key.Kind, int64(1), "1",
		"parent", scylla.VariantDiscoveryBucketForTest(scope, mustTranslationUUID(t, replacement)), v.spec, v.body).Exec())
	hints := nativeAuditHints(t, auditor, ns)
	replaced, ok := hints[replacement]
	require.True(t, ok)
	require.NotContains(t, hints, v.uid)
	require.Error(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), replaced))
	require.Error(t, auditor.RecoverTranslationTargetSourceAudit(t.Context(), replaced))
	require.ErrorIs(t, datastore.ReadTranslationTargetAbsence(t.Context(), v.key, auditor, fences.GetTranslationTargetFence), datastore.ErrConflict)

	old, err := fences.GetTranslationTargetFence(t.Context(), v.key)
	require.NoError(t, err)
	digest, err := translation.TargetContentDigestStringSpec(t.Context(), v.key.APIVersion, v.key.Kind, v.spec, v.body)
	require.NoError(t, err)
	pending, err := fences.BeginTranslationTargetWrite(t.Context(), v.key, datastore.TranslationTargetWriteIntent{
		ID: uuid.NewString(), PreviousUID: v.uid, NextUID: replacement, ExpectedResourceVersion: "1",
		SourceDigest: digest, CreationTimestamp: v.created,
	}, old.Token)
	require.NoError(t, err)
	identity, err := json.Marshal(datastore.TranslationTargetSourceIdentity{
		NamespaceUID: ns.UID, WriteToken: pending.Token, ContentDigest: digest,
	})
	require.NoError(t, err)
	require.NoError(t, raw.Query(`UPDATE product_variants_by_key SET translation_source_identity=?
		WHERE namespace=? AND creation_timestamp=? AND uid=?`, string(identity),
		ns.Name, v.created, mustTranslationUUID(t, replacement)).Exec())
	require.NoError(t, fences.CompleteTranslationTargetWrite(t.Context(), v.key, pending.Token, &catalog.TranslationTargetEvidence{
		APIVersion: v.key.APIVersion, Kind: v.key.Kind, Namespace: ns.Name, Name: v.key.Name,
		UID: replacement, Generation: 1, ResourceVersion: "1", ContentDigest: digest,
	}))
	require.NoError(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), replaced))
	require.ErrorIs(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint), datastore.ErrConflict)
}

func TestTranslationNativeVariantAuditMalformedSourceDoesNotAdvance(t *testing.T) {
	for _, corrupt := range []struct {
		name, column, value string
	}{
		{"identity", "translation_source_identity", "not-json"},
		{"material", "spec", "{"},
	} {
		t.Run(corrupt.name, func(t *testing.T) {
			first, second, raw := newIsolatedTestStores(t)
			ns := nativeAuditNamespace(t, first)
			v := seedNativeAuditVariant(t, first, raw, ns, "variant")
			auditor := second.(datastore.TranslationTargetAuditStore)
			hint := nativeAuditHints(t, auditor, ns)[v.uid]
			require.Equal(t, v.uid, hint.UID)
			require.NoError(t, raw.Query("UPDATE product_variants_by_key SET "+corrupt.column+"=? WHERE namespace=? AND creation_timestamp=? AND uid=?",
				corrupt.value, ns.Name, v.created, mustTranslationUUID(t, v.uid)).Exec())
			var actual string
			require.NoError(t, raw.Query("SELECT "+corrupt.column+" FROM product_variants_by_key WHERE namespace=? AND creation_timestamp=? AND uid=?",
				ns.Name, v.created, mustTranslationUUID(t, v.uid)).Consistency(gocql.Serial).Scan(&actual))
			require.Equal(t, corrupt.value, actual)
			require.Error(t, auditor.VerifyTranslationTargetSourceCoverage(t.Context(), hint))
			var last datastore.TranslationAuditProgress
			var auditErr error
			for range 200 {
				last, auditErr = auditor.RepairTranslationTargetAuditTurn(t.Context(), ns.UID, 1)
				if auditErr != nil {
					break
				}
				require.NotEqual(t, "Verified", last.Phase)
			}
			require.Error(t, auditErr, "malformed native authority must prevent a completed audit")
			_, err := datastore.ReadTranslationTargetAuditCoverage(t.Context(), auditor, ns.UID)
			require.Error(t, err)
			fences := second.(datastore.TranslationTargetWriteFenceStore)
			missing := v.key
			missing.Name = "missing"
			require.Error(t, datastore.ReadTranslationTargetAbsence(t.Context(), missing, auditor, fences.GetTranslationTargetFence))
		})
	}
}
